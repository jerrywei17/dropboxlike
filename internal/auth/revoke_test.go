package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestRevocations(t *testing.T) {
	s, err := NewSigner("0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	dev, other := uuid.New(), uuid.New()
	tok, _, err := s.Issue(Principal{UserID: 1, DeviceID: dev})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRevocations()
	now := time.Now()
	r.now = func() time.Time { return now }
	s.CheckRevocations(r)
	if _, err := s.Verify(tok); err != nil {
		t.Fatalf("before revocation: %v", err)
	}
	r.Add(dev, now)
	if _, err := s.Verify(tok); !errors.Is(err, ErrRevoked) {
		t.Fatalf("after revocation: %v", err)
	}
	if r.Revoked(other) {
		t.Fatal("another device is revoked")
	}
	// Once every token from before the revocation has expired, the entry
	// is no longer needed.
	now = now.Add(AccessTTL + 2*time.Minute)
	if r.Revoked(dev) {
		t.Fatal("entry kept past the token lifetime")
	}
	var nilSet *Revocations
	if nilSet.Revoked(dev) {
		t.Fatal("nil set revokes")
	}
}
