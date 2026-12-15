// Package iam is the HTTP client of the IAM server (kotlin-iam).
//
// Every call is made with the access token of the player it is about, the way
// IAM expects services to call it: IAM decides from the token who the caller
// is, so a service cannot ask about, or charge, anybody but the token's owner.
// Access tokens are short-lived. The player's client gets a new one from IAM
// before the old one expires, and the gateway keeps the newest one.
package iam

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

var (
	// ErrUnauthorized: IAM does not accept the token (invalid, expired,
	// revoked by a logout or password reset, or the user is disabled).
	ErrUnauthorized = errors.New("iam: unauthorized")
	// ErrUnavailable: IAM could not be reached or answered with a server error.
	ErrUnavailable = errors.New("iam: unavailable")
)

// Error is a rejection from IAM: the HTTP status and the "error" code of the body.
type Error struct {
	Status int
	Code   string
}

func (e *Error) Error() string { return fmt.Sprintf("iam: %d %s", e.Status, e.Code) }

// QuotaExceededError: the plan's time quota does not allow the usage now.
// RetryAfter is how long to wait until it would be allowed.
type QuotaExceededError struct {
	Window     string // HOURLY or DAILY
	RetryAfter time.Duration
}

func (e *QuotaExceededError) Error() string {
	return fmt.Sprintf("iam: quota exceeded (%s), retry after %s", e.Window, e.RetryAfter)
}

// RequestTooLargeError: one usage is larger than the whole quota, so waiting never helps.
type RequestTooLargeError struct {
	Window       string
	QuotaSeconds int64
}

func (e *RequestTooLargeError) Error() string {
	return fmt.Sprintf("iam: request exceeds the %s quota of %d seconds", e.Window, e.QuotaSeconds)
}

// User is the account behind an access token (GET /api/auth/me).
type User struct {
	ID            string `json:"id"` // UUID
	Email         string `json:"email"`
	EmailVerified bool   `json:"emailVerified"`
}

// Access is the answer of the access check (GET /api/usage/services/{code}/access).
type Access struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"` // empty when allowed
	Service string `json:"serviceCode"`
	// Remaining seconds of the plan's quota now. nil: no limit.
	HourlyRemainingSeconds *int64 `json:"hourlyRemainingSeconds"`
	DailyRemainingSeconds  *int64 `json:"dailyRemainingSeconds"`
	// With a seconds check that the quota does not allow: seconds until it would.
	RetryAfterSeconds *int64 `json:"retryAfterSeconds"`
}

// Usage is a charged usage (POST /api/usage/services/{code}).
type Usage struct {
	UsageID                int64  `json:"usageId"`
	Service                string `json:"serviceCode"`
	Seconds                int64  `json:"seconds"`
	Duplicate              bool   `json:"duplicate"`
	HourlyRemainingSeconds *int64 `json:"hourlyRemainingSeconds"`
	DailyRemainingSeconds  *int64 `json:"dailyRemainingSeconds"`
}

// Client talks to one IAM server. It is safe for concurrent use.
type Client struct {
	// BaseURL is the IAM address without a trailing slash, e.g. http://iam:8080.
	BaseURL string
	// HTTP is the HTTP client; nil uses one with a 5 second timeout.
	HTTP *http.Client
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

var defaultHTTP = &http.Client{Timeout: 5 * time.Second}

// Me returns the account the token belongs to. IAM checks the token against
// its database on every call, so a logout, a password reset or a disabled
// account is seen at once.
func (c *Client) Me(ctx context.Context, token string) (User, error) {
	var u User
	if err := c.do(ctx, http.MethodGet, "/api/auth/me", token, nil, &u); err != nil {
		return User{}, err
	}
	if u.ID == "" {
		return User{}, fmt.Errorf("%w: no user id in the answer", ErrUnavailable)
	}
	return u, nil
}

// CheckAccess asks whether the token's user may use the service now, without
// charging anything. orgID may be empty unless the user belongs to several
// organizations. With seconds > 0 IAM also checks that the quota allows using
// that long now: it says no with reason quota_exceeded and RetryAfterSeconds,
// or request_exceeds_quota when one use is longer than the quota itself.
func (c *Client) CheckAccess(ctx context.Context, token, service, orgID string, seconds int64) (Access, error) {
	q := url.Values{}
	if orgID != "" {
		q.Set("orgId", orgID)
	}
	if seconds > 0 {
		q.Set("seconds", strconv.FormatInt(seconds, 10))
	}
	qs := ""
	if len(q) > 0 {
		qs = "?" + q.Encode()
	}
	var a Access
	err := c.do(ctx, http.MethodGet, "/api/usage/services/"+url.PathEscape(service)+"/access"+qs, token, nil, &a)
	return a, err
}

// Consume charges `seconds` of the service to the token's user, starting at
// startedAt. A quota that does not allow it gives *QuotaExceededError
// (RetryAfter says when) or *RequestTooLargeError. A requestKey makes a retry
// of the same request charge once.
func (c *Client) Consume(ctx context.Context, token, service, orgID string, startedAt time.Time, seconds int64, requestKey string) (Usage, error) {
	body := map[string]any{"startedAt": startedAt.UTC().Format(time.RFC3339Nano), "seconds": seconds}
	if orgID != "" {
		body["orgId"] = orgID
	}
	if requestKey != "" {
		body["requestKey"] = requestKey
	}
	var u Usage
	err := c.do(ctx, http.MethodPost, "/api/usage/services/"+url.PathEscape(service), token, body, &u)
	return u, err
}

// Refund gives back what a failed usage did not use: usedSeconds is what was
// really used (0 returns everything).
func (c *Client) Refund(ctx context.Context, token string, usageID, usedSeconds int64, reason string) error {
	body := map[string]any{"usedSeconds": usedSeconds}
	if reason != "" {
		body["reason"] = reason
	}
	return c.do(ctx, http.MethodPost, "/api/usage/"+strconv.FormatInt(usageID, 10)+"/refund", token, body, nil)
}

func (c *Client) do(ctx context.Context, method, path, token string, in, out any) error {
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		if out != nil && len(data) > 0 {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("%w: bad answer: %v", ErrUnavailable, err)
			}
		}
		return nil
	}

	var e struct {
		Error             string `json:"error"`
		Window            string `json:"window"`
		RetryAfterSeconds int64  `json:"retryAfterSeconds"`
		QuotaSeconds      int64  `json:"quotaSeconds"`
	}
	_ = json.Unmarshal(data, &e)
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return ErrUnauthorized
	case res.StatusCode == http.StatusTooManyRequests && e.Error == "quota_exceeded":
		retry := e.RetryAfterSeconds
		if h, err := strconv.ParseInt(res.Header.Get("Retry-After"), 10, 64); err == nil && retry == 0 {
			retry = h
		}
		return &QuotaExceededError{Window: e.Window, RetryAfter: time.Duration(retry) * time.Second}
	case res.StatusCode == http.StatusUnprocessableEntity && e.Error == "request_exceeds_quota":
		return &RequestTooLargeError{Window: e.Window, QuotaSeconds: e.QuotaSeconds}
	case res.StatusCode >= 500:
		return fmt.Errorf("%w: status %d", ErrUnavailable, res.StatusCode)
	}
	return &Error{Status: res.StatusCode, Code: e.Error}
}
