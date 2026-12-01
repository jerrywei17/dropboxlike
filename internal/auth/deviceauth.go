package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

// OAuth2 Device Authorization Grant (design.md §9.2): a desktop client
// gets tokens after the user approves it in the web app, without typing
// a password into the client.
const (
	DeviceAuthTTL      = 10 * time.Minute
	DeviceAuthInterval = 5 * time.Second
	// A poll this much earlier than the interval is still accepted:
	// network jitter must not turn into SLOW_DOWN.
	pollSlack = time.Second
	// userCodeAlphabet has no vowels (no words) and no look-alikes.
	userCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"
	userCodeLen      = 8
	// DevicePage is the web route that approves devices.
	DevicePage = "/device"
)

// newUserCode returns 8 random letters of userCodeAlphabet (~2^34.6).
func newUserCode() (string, error) {
	b := make([]byte, userCodeLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, userCodeLen)
	for i, v := range b {
		// 256 % 20 != 0, so reject the tail to keep it uniform.
		for v >= 240 {
			var one [1]byte
			if _, err := rand.Read(one[:]); err != nil {
				return "", err
			}
			v = one[0]
		}
		out[i] = userCodeAlphabet[int(v)%len(userCodeAlphabet)]
	}
	return string(out), nil
}

// FormatUserCode shows a stored user code as "BCDF-GHJK".
func FormatUserCode(c string) string {
	if len(c) != userCodeLen {
		return c
	}
	return c[:4] + "-" + c[4:]
}

// NormalizeUserCode accepts what a user may type ("bcdf ghjk",
// "BCDF-GHJK"); ok is false if it cannot be a user code.
func NormalizeUserCode(s string) (string, bool) {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		switch {
		case r == '-' || r == ' ':
		case strings.ContainsRune(userCodeAlphabet, r):
			b.WriteRune(r)
		default:
			return "", false
		}
	}
	return b.String(), b.Len() == userCodeLen
}

func hashDeviceCode(code string) []byte {
	h := sha256.Sum256([]byte(code))
	return h[:]
}

// verificationURI is where the user approves; only the path when the
// server does not know its public URL.
func (s *Service) verificationURI() string {
	return strings.TrimRight(s.WebURL, "/") + DevicePage
}

// StartDeviceAuth creates a pending authorization for a new device.
func (s *Service) StartDeviceAuth(ctx context.Context, req *dbxv1.StartDeviceAuthRequest) (*dbxv1.StartDeviceAuthResponse, error) {
	name, platform, err := checkDevice(req.GetDeviceName(), req.GetPlatform())
	if err != nil {
		return nil, err
	}
	if platform == "web" {
		return nil, status.Error(codes.InvalidArgument, "web sessions log in with a password")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	deviceCode := base64.RawURLEncoding.EncodeToString(raw)
	// Old rows are only useful for a while after they expire (a late poll
	// gets NOT_FOUND either way).
	if _, err := s.DB.Exec(ctx, `DELETE FROM device_authorizations WHERE expires_at < now() - interval '1 day'`); err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		userCode, err := newUserCode()
		if err != nil {
			return nil, err
		}
		_, err = s.DB.Exec(ctx, `
			INSERT INTO device_authorizations (device_code_hash, user_code, device_name, platform, expires_at)
			VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5))`,
			hashDeviceCode(deviceCode), userCode, name, platform, DeviceAuthTTL.Seconds())
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && attempt < 5 {
			continue // user code taken
		}
		if err != nil {
			return nil, err
		}
		uri := s.verificationURI()
		return &dbxv1.StartDeviceAuthResponse{
			DeviceCode:              deviceCode,
			UserCode:                FormatUserCode(userCode),
			VerificationUri:         uri,
			VerificationUriComplete: uri + "?code=" + url.QueryEscape(FormatUserCode(userCode)),
			ExpiresIn:               int32(DeviceAuthTTL.Seconds()),
			Interval:                int32(DeviceAuthInterval.Seconds()),
		}, nil
	}
}

var errDeviceAuthGone = status.Error(codes.NotFound, "device authorization expired or already used; start again")

// PollDeviceAuth exchanges an approved device code for tokens, once.
func (s *Service) PollDeviceAuth(ctx context.Context, req *dbxv1.PollDeviceAuthRequest) (*dbxv1.PollDeviceAuthResponse, error) {
	if req.GetDeviceCode() == "" {
		return nil, status.Error(codes.InvalidArgument, "missing device_code")
	}
	hash := hashDeviceCode(req.GetDeviceCode())
	var resp *dbxv1.PollDeviceAuthResponse
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var name, platform string
		var expired bool
		var sincePoll *float64
		var approvedBy *int64
		var denied *time.Time
		var deviceID *uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT device_name, platform, expires_at < now(), extract(epoch FROM now() - last_poll_at),
			       approved_by, denied_at, device_id
			FROM device_authorizations WHERE device_code_hash = $1 FOR UPDATE`, hash).
			Scan(&name, &platform, &expired, &sincePoll, &approvedBy, &denied, &deviceID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errDeviceAuthGone
		}
		if err != nil {
			return err
		}
		if expired || deviceID != nil {
			return errDeviceAuthGone
		}
		if denied != nil {
			return status.Error(codes.PermissionDenied, "the device was denied access")
		}
		if _, err := tx.Exec(ctx, `UPDATE device_authorizations SET last_poll_at = now() WHERE device_code_hash = $1`, hash); err != nil {
			return err
		}
		if approvedBy == nil {
			st := dbxv1.PollDeviceAuthResponse_PENDING
			if sincePoll != nil && *sincePoll < (DeviceAuthInterval-pollSlack).Seconds() {
				st = dbxv1.PollDeviceAuthResponse_SLOW_DOWN
			}
			resp = &dbxv1.PollDeviceAuthResponse{Status: st}
			return nil
		}
		rootNS, err := rootNamespaceOf(ctx, tx, *approvedBy)
		if err != nil {
			return err
		}
		t, err := s.newDevice(ctx, tx, *approvedBy, rootNS, name, platform)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE device_authorizations SET device_id = $2 WHERE device_code_hash = $1`, hash, t.GetDeviceId()); err != nil {
			return err
		}
		resp = &dbxv1.PollDeviceAuthResponse{Status: dbxv1.PollDeviceAuthResponse_APPROVED, Token: t}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if t := resp.GetToken(); t != nil {
		s.Log.InfoContext(ctx, "device logged in", "user_id", t.GetUserId(), "device_id", t.GetDeviceId(), "grant", "device")
	}
	return resp, nil
}

func rootNamespaceOf(ctx context.Context, tx pgx.Tx, userID int64) (int64, error) {
	var ns int64
	err := tx.QueryRow(ctx, `SELECT root_ns_id FROM users WHERE user_id = $1`, userID).Scan(&ns)
	return ns, err
}

var errUnknownUserCode = status.Error(codes.NotFound, "unknown or expired code")

// GetDeviceAuth shows which device asks for access with a user code.
func (s *AccountService) GetDeviceAuth(ctx context.Context, req *dbxv1.GetDeviceAuthRequest) (*dbxv1.DeviceAuthInfo, error) {
	if _, err := MustFromContext(ctx); err != nil {
		return nil, err
	}
	code, ok := NormalizeUserCode(req.GetUserCode())
	if !ok {
		return nil, errUnknownUserCode
	}
	var info dbxv1.DeviceAuthInfo
	var created, expires time.Time
	err := s.DB.QueryRow(ctx, `
		SELECT device_name, platform, created_at, expires_at FROM device_authorizations
		WHERE user_code = $1 AND expires_at > now() AND approved_by IS NULL AND denied_at IS NULL`, code).
		Scan(&info.DeviceName, &info.Platform, &created, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errUnknownUserCode
	}
	if err != nil {
		return nil, err
	}
	info.CreatedUnixMs, info.ExpiresUnixMs = created.UnixMilli(), expires.UnixMilli()
	return &info, nil
}

// ApproveDeviceAuth approves the device for the caller's account, or
// denies it. A code can be answered once.
func (s *AccountService) ApproveDeviceAuth(ctx context.Context, req *dbxv1.ApproveDeviceAuthRequest) (*dbxv1.ApproveDeviceAuthResponse, error) {
	p, err := MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	code, ok := NormalizeUserCode(req.GetUserCode())
	if !ok {
		return nil, errUnknownUserCode
	}
	set := `denied_at = now()`
	args := []any{code}
	if req.GetApprove() {
		set = `approved_by = $2`
		args = append(args, p.UserID)
	}
	tag, err := s.DB.Exec(ctx, `
		UPDATE device_authorizations SET `+set+`
		WHERE user_code = $1 AND expires_at > now() AND approved_by IS NULL AND denied_at IS NULL`, args...)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, errUnknownUserCode
	}
	s.Log.InfoContext(ctx, "device authorization answered", "user_id", p.UserID, "approved", req.GetApprove())
	return &dbxv1.ApproveDeviceAuthResponse{}, nil
}
