// Package clientapi connects the desktop client to the server: the gRPC
// connection, stored credentials and transparent access-token refresh.
package clientapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Credentials are what a logged-in client keeps between runs. The tokens
// are in the OS keychain when TokenStore says so; credentials.json then
// holds only the rest (design.md §9.3).
type Credentials struct {
	Server            string `json:"server"`
	TLS               bool   `json:"tls"`
	UserID            int64  `json:"user_id"`
	RootNSID          int64  `json:"root_ns_id"`
	DeviceID          string `json:"device_id"`
	AccessToken       string `json:"access_token,omitempty"`
	AccessExpiresUnix int64  `json:"access_expires_unix,omitempty"`
	RefreshToken      string `json:"refresh_token,omitempty"`
	// TokenStore is where the tokens are: "keychain", "file", or empty for
	// a file written before M5c.
	TokenStore string `json:"token_store,omitempty"`
	// NotifyURL is the notify role's base URL (ws:// or wss://).
	NotifyURL string `json:"notify_url,omitempty"`
	// DeviceName names this device in conflict copies.
	DeviceName string `json:"device_name,omitempty"`
}

const credentialsFile = "credentials.json"

// ErrNotLoggedIn is returned by LoadCredentials when there are none.
var ErrNotLoggedIn = errors.New("not logged in: run `client login` first")

// LoadCredentials reads credentials from dir.
func LoadCredentials(dir string) (*Credentials, error) {
	b, err := os.ReadFile(filepath.Join(dir, credentialsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotLoggedIn
	}
	if err != nil {
		return nil, err
	}
	var c Credentials
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	if c.TokenStore == TokenStoreKeychain {
		if err := loadSecret(dir, &c); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

// DeleteCredentials removes the stored credentials (logout), keychain
// entry included. Missing credentials are not an error.
func DeleteCredentials(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, credentialsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var c Credentials
	if json.Unmarshal(b, &c) == nil && c.TokenStore == TokenStoreKeychain {
		if err := deleteSecret(dir); err != nil {
			return err
		}
	}
	err = os.Remove(filepath.Join(dir, credentialsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// SaveCredentials writes credentials to dir atomically, readable only by
// the current user; the tokens go to the keychain if TokenStore says so
// (an error wraps ErrKeychain when that fails).
func SaveCredentials(dir string, c *Credentials) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	onDisk := *c
	if c.TokenStore == TokenStoreKeychain {
		if err := saveSecret(dir, c); err != nil {
			return err
		}
		onDisk.AccessToken, onDisk.AccessExpiresUnix, onDisk.RefreshToken = "", 0, ""
	}
	b, err := json.MarshalIndent(&onDisk, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, credentialsFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, credentialsFile))
}

// FromToken fills credentials from a Login or Refresh response.
func (c *Credentials) FromToken(t *dbxv1.TokenResponse) {
	c.UserID = t.GetUserId()
	c.RootNSID = t.GetRootNsId()
	c.DeviceID = t.GetDeviceId()
	c.AccessToken = t.GetAccessToken()
	c.AccessExpiresUnix = t.GetAccessExpiresUnix()
	c.RefreshToken = t.GetRefreshToken()
}

// Retry transient failures of unary calls. Every RPC is idempotent
// (design.md principle 2), so retrying UNAVAILABLE is safe.
const serviceConfig = `{
  "methodConfig": [{
    "name": [{"service": "dbx.v1.MetadataService"}, {"service": "dbx.v1.BlockService"}, {"service": "dbx.v1.AuthService"}],
    "retryPolicy": {
      "maxAttempts": 5,
      "initialBackoff": "0.5s",
      "maxBackoff": "10s",
      "backoffMultiplier": 2,
      "retryableStatusCodes": ["UNAVAILABLE"]
    }
  }]
}`

// Dial opens a connection. With a session, every call outside AuthService
// carries a fresh access token.
func Dial(server string, useTLS bool, sess *Session) (*grpc.ClientConn, error) {
	tc := insecure.NewCredentials() // local h2c; TLS terminates at the load balancer
	if useTLS {
		tc = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13})
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(tc),
		grpc.WithDefaultServiceConfig(serviceConfig),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 30 * time.Second, PermitWithoutStream: true}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64 << 20)),
	}
	if sess != nil {
		opts = append(opts,
			grpc.WithChainUnaryInterceptor(sess.unary),
			grpc.WithChainStreamInterceptor(sess.stream))
	}
	return grpc.NewClient(server, opts...)
}

// Session keeps the access token fresh and persists rotated tokens.
type Session struct {
	dir  string
	mu   sync.Mutex
	cred *Credentials
	auth dbxv1.AuthServiceClient
	now  func() time.Time
}

// Connect loads the credentials in dir and dials their server.
func Connect(dir string) (*Session, *grpc.ClientConn, error) {
	cred, err := LoadCredentials(dir)
	if err != nil {
		return nil, nil, err
	}
	s := &Session{dir: dir, cred: cred, now: time.Now}
	conn, err := Dial(cred.Server, cred.TLS, s)
	if err != nil {
		return nil, nil, err
	}
	s.auth = dbxv1.NewAuthServiceClient(conn)
	return s, conn, nil
}

// Credentials returns a copy of the current credentials.
func (s *Session) Credentials() Credentials {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.cred
}

// token returns a valid access token, refreshing it when it is about to
// expire or when force is set.
func (s *Session) token(ctx context.Context, force bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && s.cred.AccessToken != "" && s.now().Add(time.Minute).Unix() < s.cred.AccessExpiresUnix {
		return s.cred.AccessToken, nil
	}
	resp, err := s.auth.Refresh(ctx, &dbxv1.RefreshRequest{RefreshToken: s.cred.RefreshToken})
	if err != nil {
		if status.Code(err) == codes.Unauthenticated {
			return "", fmt.Errorf("session expired or revoked, log in again: %w", err)
		}
		return "", err
	}
	s.cred.FromToken(resp)
	// The old refresh token is dead now; losing the new one means logging
	// in again, so a failed save is an error. Credentials from before M5c
	// move to the keychain now if there is one.
	var err2 error
	if s.cred.TokenStore == tokenStoreLegacy {
		_, err2 = SaveNewCredentials(s.dir, s.cred, "auto")
	} else {
		err2 = SaveCredentials(s.dir, s.cred)
	}
	if err2 != nil {
		return "", fmt.Errorf("save refreshed credentials: %w", err2)
	}
	return s.cred.AccessToken, nil
}

// AccessToken returns a valid access token, refreshing it if needed; with
// force it is refreshed regardless (e.g. after the server rejected it).
func (s *Session) AccessToken(ctx context.Context, force bool) (string, error) {
	return s.token(ctx, force)
}

var authPrefix = "/" + dbxv1.AuthService_ServiceDesc.ServiceName + "/"

func (s *Session) withToken(ctx context.Context, force bool) (context.Context, error) {
	tok, err := s.token(ctx, force)
	if err != nil {
		return nil, err
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok), nil
}

func (s *Session) unary(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if strings.HasPrefix(method, authPrefix) {
		return invoker(ctx, method, req, reply, cc, opts...)
	}
	authed, err := s.withToken(ctx, false)
	if err != nil {
		return err
	}
	err = invoker(authed, method, req, reply, cc, opts...)
	if status.Code(err) != codes.Unauthenticated {
		return err
	}
	// The token may have been rejected early (e.g. clock skew): refresh once.
	if authed, err = s.withToken(ctx, true); err != nil {
		return err
	}
	return invoker(authed, method, req, reply, cc, opts...)
}

func (s *Session) stream(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	if strings.HasPrefix(method, authPrefix) {
		return streamer(ctx, desc, cc, method, opts...)
	}
	authed, err := s.withToken(ctx, false)
	if err != nil {
		return nil, err
	}
	return streamer(authed, desc, cc, method, opts...)
}
