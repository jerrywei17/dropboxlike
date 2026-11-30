package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestPassword(t *testing.T) {
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=65536,t=3,p=4$") {
		t.Errorf("hash format: %s", h)
	}
	if ok, err := CheckPassword(h, "correct horse"); !ok || err != nil {
		t.Errorf("right password: %v %v", ok, err)
	}
	if ok, _ := CheckPassword(h, "wrong horse"); ok {
		t.Error("wrong password accepted")
	}
	h2, _ := HashPassword("correct horse")
	if h == h2 {
		t.Error("salt not random")
	}
	if _, err := CheckPassword("$bcrypt$x", "a"); err == nil {
		t.Error("foreign hash format accepted")
	}
}

func TestSigner(t *testing.T) {
	if _, err := NewSigner("short"); err == nil {
		t.Error("short key accepted")
	}
	s, _ := NewSigner("0123456789abcdef0123")
	p := Principal{UserID: 7, DeviceID: uuid.New()}
	tok, exp, err := s.Issue(p)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(exp); d < 14*time.Minute || d > AccessTTL {
		t.Errorf("expiry in %v", d)
	}
	got, err := s.Verify(tok)
	if err != nil || got != p {
		t.Fatalf("Verify = %+v, %v", got, err)
	}

	other, _ := NewSigner("another key, also long")
	if _, err := other.Verify(tok); err == nil {
		t.Error("token from another key accepted")
	}
	if _, err := s.Verify(tok[:len(tok)-2] + "xx"); err == nil {
		t.Error("tampered token accepted")
	}
	s.now = func() time.Time { return time.Now().Add(AccessTTL + time.Minute) }
	if _, err := s.Verify(tok); err == nil {
		t.Error("expired token accepted")
	}
}

func TestInterceptor(t *testing.T) {
	s, _ := NewSigner("0123456789abcdef0123")
	p := Principal{UserID: 3, DeviceID: uuid.New()}
	tok, _, _ := s.Issue(p)
	handler := func(ctx context.Context, _ any) (any, error) {
		got, ok := FromContext(ctx)
		if !ok {
			return nil, status.Error(codes.Internal, "no principal")
		}
		return got, nil
	}
	call := func(method string, md metadata.MD) (any, error) {
		ctx := metadata.NewIncomingContext(context.Background(), md)
		return s.UnaryInterceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, handler)
	}

	if got, err := call("/dbx.v1.MetadataService/CommitFile", metadata.Pairs("authorization", "Bearer "+tok)); err != nil || got != p {
		t.Errorf("valid token: %v %v", got, err)
	}
	for _, md := range []metadata.MD{nil, metadata.Pairs("authorization", tok), metadata.Pairs("authorization", "Bearer junk")} {
		if _, err := call("/dbx.v1.MetadataService/CommitFile", md); status.Code(err) != codes.Unauthenticated {
			t.Errorf("md %v: err = %v, want Unauthenticated", md, err)
		}
	}
	// AuthService is public; the handler then sees no principal.
	if _, err := call("/dbx.v1.AuthService/Login", nil); status.Code(err) != codes.Internal {
		t.Errorf("public method: err = %v", err)
	}
}
