// Package auth implements AuthService (register, login, token refresh) and
// the gRPC interceptors that authenticate every other RPC. See design.md §9.
package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

const (
	minPasswordLen = 8
	maxPasswordLen = 1024
	maxDeviceName  = 100
)

var platforms = map[string]bool{"windows": true, "macos": true, "linux": true, "web": true}

// Service implements dbxv1.AuthServiceServer.
type Service struct {
	dbxv1.UnimplementedAuthServiceServer

	DB           *pgxpool.Pool
	Signer       *Signer
	Log          *slog.Logger
	DefaultQuota int64
	// WebURL is the web app's public URL; device authorization links
	// point at its /device page (design.md §9.2). Empty: only the path.
	WebURL string
}

func normalizeEmail(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || len(s) > 254 {
		return "", status.Error(codes.InvalidArgument, "invalid email")
	}
	return s, nil
}

// Register creates a user with a root namespace.
func (s *Service) Register(ctx context.Context, req *dbxv1.RegisterRequest) (*dbxv1.RegisterResponse, error) {
	email, err := normalizeEmail(req.GetEmail())
	if err != nil {
		return nil, err
	}
	if n := utf8.RuneCountInString(req.GetPassword()); n < minPasswordLen || len(req.GetPassword()) > maxPasswordLen {
		return nil, status.Errorf(codes.InvalidArgument, "password must be %d to %d characters", minPasswordLen, maxPasswordLen)
	}
	hash, err := HashPassword(req.GetPassword())
	if err != nil {
		return nil, err
	}

	var userID, nsID int64
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// users.root_ns_id and namespaces.owner_id point at each other, so
		// reserve the namespace id first.
		if err := tx.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('namespaces', 'ns_id'))`).Scan(&nsID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO users (email, password_hash, root_ns_id, quota_bytes)
			VALUES ($1, $2, $3, $4) RETURNING user_id`,
			email, hash, nsID, s.DefaultQuota).Scan(&userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO namespaces (ns_id, kind, owner_id) VALUES ($1, 'root', $2)`, nsID, userID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO namespace_members (ns_id, user_id, role) VALUES ($1, $2, 'owner')`, nsID, userID)
		return err
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, status.Error(codes.AlreadyExists, "email already registered")
		}
		return nil, err
	}
	s.Log.InfoContext(ctx, "user registered", "user_id", userID, "ns_id", nsID)
	return &dbxv1.RegisterResponse{UserId: userID, RootNsId: nsID}, nil
}

// Login verifies the password, registers a device and issues tokens.
func (s *Service) Login(ctx context.Context, req *dbxv1.LoginRequest) (*dbxv1.TokenResponse, error) {
	email, err := normalizeEmail(req.GetEmail())
	if err != nil {
		return nil, err
	}
	name, platform, err := checkDevice(req.GetDeviceName(), req.GetPlatform())
	if err != nil {
		return nil, err
	}

	var userID, rootNS int64
	var hash string
	err = s.DB.QueryRow(ctx, `SELECT user_id, root_ns_id, password_hash FROM users WHERE email = $1`, email).
		Scan(&userID, &rootNS, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		_, _ = CheckPassword(dummyHash, req.GetPassword())
		return nil, status.Error(codes.Unauthenticated, "wrong email or password")
	}
	if err != nil {
		return nil, err
	}
	ok, err := CheckPassword(hash, req.GetPassword())
	if err != nil {
		return nil, err
	}
	if !ok {
		s.Log.InfoContext(ctx, "login failed", "user_id", userID)
		return nil, status.Error(codes.Unauthenticated, "wrong email or password")
	}

	var resp *dbxv1.TokenResponse
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var err error
		resp, err = s.newDevice(ctx, tx, userID, rootNS, name, platform)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.Log.InfoContext(ctx, "device logged in", "user_id", userID, "device_id", resp.GetDeviceId())
	return resp, nil
}

// checkDevice validates and normalizes a new device's name and platform.
func checkDevice(name, platform string) (string, string, error) {
	platform = strings.ToLower(platform)
	if !platforms[platform] {
		return "", "", status.Error(codes.InvalidArgument, "platform must be windows, macos, linux or web")
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxDeviceName || !utf8.ValidString(name) {
		return "", "", status.Errorf(codes.InvalidArgument, "device name must be 1 to %d characters", maxDeviceName)
	}
	return name, platform, nil
}

// newDevice registers a device of userID and issues its first tokens.
func (s *Service) newDevice(ctx context.Context, tx pgx.Tx, userID, rootNS int64, name, platform string) (*dbxv1.TokenResponse, error) {
	deviceID := uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO devices (device_id, user_id, name, platform, last_seen_at)
		VALUES ($1, $2, $3, $4, now())`, deviceID, userID, name, platform); err != nil {
		return nil, err
	}
	return s.issue(ctx, tx, Principal{UserID: userID, DeviceID: deviceID}, rootNS)
}

// Refresh rotates a refresh token. Presenting an already rotated token
// means it leaked, so every token of that device is revoked.
func (s *Service) Refresh(ctx context.Context, req *dbxv1.RefreshRequest) (*dbxv1.TokenResponse, error) {
	if req.GetRefreshToken() == "" {
		return nil, status.Error(codes.Unauthenticated, "missing refresh token")
	}
	var resp *dbxv1.TokenResponse
	var reused bool
	var p Principal
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var rootNS int64
		var expires time.Time
		var rotated, revoked, deviceRevoked *time.Time
		err := tx.QueryRow(ctx, `
			SELECT t.user_id, t.device_id, u.root_ns_id, t.expires_at, t.rotated_at, t.revoked_at, d.revoked_at
			FROM refresh_tokens t
			JOIN users u ON u.user_id = t.user_id
			JOIN devices d ON d.device_id = t.device_id
			WHERE t.token_hash = $1
			FOR UPDATE OF t`, hashRefreshToken(req.GetRefreshToken())).
			Scan(&p.UserID, &p.DeviceID, &rootNS, &expires, &rotated, &revoked, &deviceRevoked)
		if errors.Is(err, pgx.ErrNoRows) {
			return errInvalidRefresh
		}
		if err != nil {
			return err
		}
		if rotated != nil && revoked == nil {
			reused = true
			_, err := tx.Exec(ctx, `UPDATE refresh_tokens SET revoked_at = now() WHERE device_id = $1 AND revoked_at IS NULL`, p.DeviceID)
			return err
		}
		if revoked != nil || deviceRevoked != nil || rotated != nil || time.Now().After(expires) {
			return errInvalidRefresh
		}
		if _, err := tx.Exec(ctx, `UPDATE refresh_tokens SET rotated_at = now() WHERE token_hash = $1`, hashRefreshToken(req.GetRefreshToken())); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE devices SET last_seen_at = now() WHERE device_id = $1`, p.DeviceID); err != nil {
			return err
		}
		resp, err = s.issue(ctx, tx, p, rootNS)
		return err
	})
	if reused {
		s.Log.WarnContext(ctx, "rotated refresh token reused, device tokens revoked", "user_id", p.UserID, "device_id", p.DeviceID)
		return nil, errInvalidRefresh
	}
	if err != nil {
		return nil, err
	}
	return resp, nil
}

var errInvalidRefresh = status.Error(codes.Unauthenticated, "invalid or expired refresh token")

func (s *Service) issue(ctx context.Context, tx pgx.Tx, p Principal, rootNS int64) (*dbxv1.TokenResponse, error) {
	access, exp, err := s.Signer.Issue(p)
	if err != nil {
		return nil, err
	}
	refresh, hash, err := newRefreshToken()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO refresh_tokens (token_hash, user_id, device_id, expires_at)
		VALUES ($1, $2, $3, $4)`, hash, p.UserID, p.DeviceID, time.Now().Add(RefreshTTL)); err != nil {
		return nil, err
	}
	return &dbxv1.TokenResponse{
		AccessToken:       access,
		RefreshToken:      refresh,
		AccessExpiresUnix: exp.Unix(),
		UserId:            p.UserID,
		RootNsId:          rootNS,
		DeviceId:          p.DeviceID.String(),
	}, nil
}
