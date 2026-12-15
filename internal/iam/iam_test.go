package iam

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func fake(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL}
}

func TestMeSendsTheBearerToken(t *testing.T) {
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/me" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("request: %s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "u-1", "email": "a@b.c", "emailVerified": true})
	})
	u, err := c.Me(context.Background(), "tok")
	if err != nil || u.ID != "u-1" || u.Email != "a@b.c" || !u.EmailVerified {
		t.Fatalf("Me = %+v, %v", u, err)
	}
}

func TestUnauthorizedAndUnavailable(t *testing.T) {
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer bad" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	})
	if _, err := c.Me(context.Background(), "bad"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("bad token: %v", err)
	}
	if _, err := c.Me(context.Background(), "x"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("5xx: %v", err)
	}
	down := &Client{BaseURL: "http://127.0.0.1:1"}
	if _, err := down.Me(context.Background(), "x"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestCheckAccess(t *testing.T) {
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/usage/services/GAME/access" || r.URL.Query().Get("orgId") != "org-1" {
			t.Errorf("request: %s", r.URL.String())
		}
		w.Write([]byte(`{"allowed":false,"reason":"quota_exhausted","serviceCode":"GAME","hourlyRemainingSeconds":0,"dailyRemainingSeconds":900}`))
	})
	a, err := c.CheckAccess(context.Background(), "tok", "GAME", "org-1", 0)
	if err != nil || a.Allowed || a.Reason != "quota_exhausted" || a.HourlyRemainingSeconds == nil || *a.HourlyRemainingSeconds != 0 || *a.DailyRemainingSeconds != 900 {
		t.Fatalf("access = %+v, %v", a, err)
	}
}

func TestConsume(t *testing.T) {
	var got map[string]any
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{"usageId":7,"serviceCode":"GAME","seconds":180,"duplicate":false,"hourlyRemainingSeconds":null,"dailyRemainingSeconds":820}`))
	})
	at := time.Date(2026, 12, 14, 1, 2, 3, 0, time.UTC)
	u, err := c.Consume(context.Background(), "tok", "GAME", "", at, 180, "k1")
	if err != nil || u.UsageID != 7 || u.HourlyRemainingSeconds != nil || *u.DailyRemainingSeconds != 820 {
		t.Fatalf("usage = %+v, %v", u, err)
	}
	if got["startedAt"] != "2026-12-14T01:02:03Z" || got["seconds"] != float64(180) || got["requestKey"] != "k1" {
		t.Fatalf("body: %v", got)
	}
	if _, ok := got["orgId"]; ok {
		t.Fatalf("orgId must be left out when empty: %v", got)
	}
}

func TestConsumeRefusals(t *testing.T) {
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/usage/services/SLOW":
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":"quota_exceeded","window":"HOURLY","retryAfterSeconds":120}`))
		case "/api/usage/services/BIG":
			w.WriteHeader(http.StatusUnprocessableEntity)
			w.Write([]byte(`{"error":"request_exceeds_quota","window":"DAILY","quotaSeconds":100}`))
		default:
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":"no_seat"}`))
		}
	})
	ctx := context.Background()
	_, err := c.Consume(ctx, "t", "SLOW", "", time.Now(), 10, "")
	var q *QuotaExceededError
	if !errors.As(err, &q) || q.Window != "HOURLY" || q.RetryAfter != 2*time.Minute {
		t.Fatalf("quota: %v", err)
	}
	_, err = c.Consume(ctx, "t", "BIG", "", time.Now(), 10, "")
	var big *RequestTooLargeError
	if !errors.As(err, &big) || big.QuotaSeconds != 100 {
		t.Fatalf("too large: %v", err)
	}
	_, err = c.Consume(ctx, "t", "OTHER", "", time.Now(), 10, "")
	var e *Error
	if !errors.As(err, &e) || e.Status != 403 || e.Code != "no_seat" {
		t.Fatalf("denied: %v", err)
	}
}

func TestRefund(t *testing.T) {
	var got map[string]any
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/usage/7/refund" {
			t.Errorf("path %s", r.URL.Path)
		}
		json.NewDecoder(r.Body).Decode(&got)
		w.Write([]byte(`{}`))
	})
	if err := c.Refund(context.Background(), "tok", 7, 0, "enter_failed"); err != nil {
		t.Fatal(err)
	}
	if got["usedSeconds"] != float64(0) || got["reason"] != "enter_failed" {
		t.Fatalf("body: %v", got)
	}
}

func TestCheckAccessWithSeconds(t *testing.T) {
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("seconds") != "180" {
			t.Errorf("query: %s", r.URL.RawQuery)
		}
		w.Write([]byte(`{"allowed":false,"reason":"quota_exceeded","serviceCode":"GAME","retryAfterSeconds":1200}`))
	})
	a, err := c.CheckAccess(context.Background(), "tok", "GAME", "", 180)
	if err != nil || a.Allowed || a.Reason != "quota_exceeded" || a.RetryAfterSeconds == nil || *a.RetryAfterSeconds != 1200 {
		t.Fatalf("access = %+v, %v", a, err)
	}
}
