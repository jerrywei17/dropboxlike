package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	AccessTTL  = 15 * time.Minute
	RefreshTTL = 90 * 24 * time.Hour
	issuer     = "dbx"
)

// Principal is the authenticated caller of an RPC.
type Principal struct {
	UserID   int64
	DeviceID uuid.UUID
}

type claims struct {
	DeviceID string `json:"did"`
	jwt.RegisteredClaims
}

// Signer issues and verifies access tokens (JWT, HS256).
type Signer struct {
	key     []byte
	now     func() time.Time
	revoked *Revocations
}

// CheckRevocations makes Verify reject tokens of devices in r, so a
// revoked device is shut out before its tokens expire (design.md §9.1).
// Call it before serving.
func (s *Signer) CheckRevocations(r *Revocations) { s.revoked = r }

// ErrRevoked is returned by Verify for a token of a revoked device.
var ErrRevoked = errors.New("auth: device revoked")

// MinKeyLen is the shortest accepted DBX_JWT_SIGNING_KEY.
const MinKeyLen = 16

// NewSigner returns a Signer for key.
func NewSigner(key string) (*Signer, error) {
	if len(key) < MinKeyLen {
		return nil, fmt.Errorf("auth: DBX_JWT_SIGNING_KEY must be at least %d bytes", MinKeyLen)
	}
	return &Signer{key: []byte(key), now: time.Now}, nil
}

// Issue returns an access token for p and its expiry.
func (s *Signer) Issue(p Principal) (string, time.Time, error) {
	now := s.now()
	exp := now.Add(AccessTTL)
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims{
		DeviceID: p.DeviceID.String(),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   strconv.FormatInt(p.UserID, 10),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
		},
	})
	signed, err := tok.SignedString(s.key)
	return signed, exp, err
}

// Verify checks an access token and returns its principal.
func (s *Signer) Verify(token string) (Principal, error) {
	p, _, err := s.VerifyExpiry(token)
	return p, err
}

// VerifyExpiry is Verify that also returns when the token expires, for
// long-lived connections that must end with their token (design.md §6.1).
func (s *Signer) VerifyExpiry(token string) (Principal, time.Time, error) {
	p, c, err := s.verify(token)
	if err != nil {
		return Principal{}, time.Time{}, err
	}
	if s.revoked.Revoked(p.DeviceID) {
		return Principal{}, time.Time{}, ErrRevoked
	}
	return p, c.ExpiresAt.Time, nil
}

func (s *Signer) verify(token string) (Principal, *claims, error) {
	var c claims
	_, err := jwt.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return s.key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(issuer),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(s.now),
	)
	if err != nil {
		return Principal{}, nil, err
	}
	uid, err := strconv.ParseInt(c.Subject, 10, 64)
	if err != nil || uid <= 0 {
		return Principal{}, nil, errors.New("auth: bad subject")
	}
	did, err := uuid.Parse(c.DeviceID)
	if err != nil {
		return Principal{}, nil, errors.New("auth: bad device id")
	}
	return Principal{UserID: uid, DeviceID: did}, &c, nil
}

// newRefreshToken returns a random opaque token and the hash stored in the
// database.
func newRefreshToken() (token string, hash []byte, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, hashRefreshToken(token), nil
}

func hashRefreshToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}
