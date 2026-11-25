package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

var ErrUnauthorized = errors.New("unauthorized")

// Authenticator resolves the player behind the token of a LoginReq.
type Authenticator interface {
	Authenticate(token string) (playerID string, err error)
}

// ValidPlayerID reports whether id is 1-64 characters from [A-Za-z0-9_:-].
// '.' is excluded because HMACAuth uses it as a separator.
func ValidPlayerID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-', c == ':':
		default:
			return false
		}
	}
	return true
}

// DevAuth treats the token as the player ID. It performs NO verification and
// must only be used for local development.
type DevAuth struct{}

func (DevAuth) Authenticate(token string) (string, error) {
	if !ValidPlayerID(token) {
		return "", ErrUnauthorized
	}
	return token, nil
}

// HMACAuth accepts short-lived signed tokens of the form
//
//	<playerID>.<expiryUnix>.<hex(HMAC-SHA256(secret, "<playerID>.<expiryUnix>"))>
//
// issued by your login service (or Issue, for tools and tests) and sent in
// LoginReq.token.
type HMACAuth struct {
	Secret []byte
	Now    func() time.Time // defaults to time.Now
}

func (a HMACAuth) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a HMACAuth) sign(msg string) string {
	m := hmac.New(sha256.New, a.Secret)
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

// Issue creates a token for playerID that is valid for ttl.
func (a HMACAuth) Issue(playerID string, ttl time.Duration) string {
	msg := playerID + "." + strconv.FormatInt(a.now().Add(ttl).Unix(), 10)
	return msg + "." + a.sign(msg)
}

func (a HMACAuth) Authenticate(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || !ValidPlayerID(parts[0]) {
		return "", ErrUnauthorized
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || a.now().Unix() > exp {
		return "", ErrUnauthorized
	}
	got, err := hex.DecodeString(parts[2])
	if err != nil {
		return "", ErrUnauthorized
	}
	want, _ := hex.DecodeString(a.sign(parts[0] + "." + parts[1]))
	if !hmac.Equal(got, want) {
		return "", ErrUnauthorized
	}
	return parts[0], nil
}
