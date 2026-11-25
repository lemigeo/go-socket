package gateway

import (
	"strings"
	"testing"
	"time"
)

func TestValidPlayerID(t *testing.T) {
	for _, id := range []string{"alice", "user_1", "a-b:c", strings.Repeat("a", 64)} {
		if !ValidPlayerID(id) {
			t.Errorf("%q should be valid", id)
		}
	}
	for _, id := range []string{"", "a.b", "a b", "한글", "a/b", strings.Repeat("a", 65)} {
		if ValidPlayerID(id) {
			t.Errorf("%q should be invalid", id)
		}
	}
}

func TestDevAuth(t *testing.T) {
	if id, err := (DevAuth{}).Authenticate("alice"); err != nil || id != "alice" {
		t.Fatalf("got %q, %v", id, err)
	}
	for _, tok := range []string{"", "a b", "a.b"} {
		if _, err := (DevAuth{}).Authenticate(tok); err == nil {
			t.Fatalf("token %q should fail", tok)
		}
	}
}

func TestHMACAuth(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	a := HMACAuth{Secret: []byte("s3cret"), Now: func() time.Time { return now }}
	token := a.Issue("alice", time.Minute)

	if id, err := a.Authenticate(token); err != nil || id != "alice" {
		t.Fatalf("valid token: got %q, %v", id, err)
	}

	// Expired.
	late := HMACAuth{Secret: a.Secret, Now: func() time.Time { return now.Add(2 * time.Minute) }}
	if _, err := late.Authenticate(token); err == nil {
		t.Fatal("expired token accepted")
	}
	// Wrong secret.
	other := HMACAuth{Secret: []byte("other"), Now: a.Now}
	if _, err := other.Authenticate(token); err == nil {
		t.Fatal("token signed with another secret accepted")
	}
	// Tampered player ID.
	if _, err := a.Authenticate(strings.Replace(token, "alice", "admin", 1)); err == nil {
		t.Fatal("tampered token accepted")
	}
	// Garbage.
	for _, tok := range []string{"", "a.b.c", "alice.123", "alice.x.y"} {
		if _, err := a.Authenticate(tok); err == nil {
			t.Fatalf("garbage token %q accepted", tok)
		}
	}
}
