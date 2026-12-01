package auth

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/metrics"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// AccountService implements dbxv1.AccountServiceServer: the caller's
// account and devices (design.md §9.1).
type AccountService struct {
	dbxv1.UnimplementedAccountServiceServer

	DB  *pgxpool.Pool
	Log *slog.Logger
	// Redis carries revocations to every instance; nil means they take
	// effect within a minute (the instances' periodic reload).
	Redis *redis.Client
	// Local, if set, is this instance's revocation set, updated directly
	// so the revoked device is rejected here even before Redis delivers.
	Local *Revocations
}

func unixMs(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixMilli()
}

// GetAccount returns the caller's account.
func (s *AccountService) GetAccount(ctx context.Context, _ *dbxv1.GetAccountRequest) (*dbxv1.Account, error) {
	p, err := MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	a := &dbxv1.Account{UserId: p.UserID}
	var created time.Time
	err = s.DB.QueryRow(ctx, `SELECT email, root_ns_id, quota_bytes, used_bytes, created_at FROM users WHERE user_id = $1`, p.UserID).
		Scan(&a.Email, &a.RootNsId, &a.QuotaBytes, &a.UsedBytes, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "account not found")
	}
	if err != nil {
		return nil, err
	}
	a.CreatedUnixMs = created.UnixMilli()
	return a, nil
}

// ListDevices lists the caller's devices, oldest first.
func (s *AccountService) ListDevices(ctx context.Context, _ *dbxv1.ListDevicesRequest) (*dbxv1.ListDevicesResponse, error) {
	p, err := MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(ctx, `
		SELECT device_id, name, platform, created_at, last_seen_at, revoked_at
		FROM devices WHERE user_id = $1
		ORDER BY created_at, device_id`, p.UserID)
	if err != nil {
		return nil, err
	}
	devices, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*dbxv1.Device, error) {
		var d dbxv1.Device
		var id uuid.UUID
		var created time.Time
		var seen, revoked *time.Time
		if err := r.Scan(&id, &d.Name, &d.Platform, &created, &seen, &revoked); err != nil {
			return nil, err
		}
		d.DeviceId, d.Current = id.String(), id == p.DeviceID
		d.CreatedUnixMs, d.LastSeenUnixMs, d.RevokedUnixMs = created.UnixMilli(), unixMs(seen), unixMs(revoked)
		return &d, nil
	})
	if err != nil {
		return nil, err
	}
	return &dbxv1.ListDevicesResponse{Devices: devices}, nil
}

// RevokeDevice revokes one of the caller's devices; the caller's own is
// logging out.
func (s *AccountService) RevokeDevice(ctx context.Context, req *dbxv1.RevokeDeviceRequest) (*dbxv1.RevokeDeviceResponse, error) {
	p, err := MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(req.GetDeviceId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid device_id")
	}
	revoked, err := RevokeDevice(ctx, s.DB, s.Redis, s.Log, p.UserID, id)
	if errors.Is(err, ErrDeviceNotFound) {
		return nil, status.Error(codes.NotFound, "device not found")
	}
	if err != nil {
		return nil, err
	}
	if revoked {
		if s.Local != nil {
			s.Local.Add(id, time.Now())
		}
		metrics.DeviceRevocations.Inc()
		s.Log.InfoContext(ctx, "device revoked", "user_id", p.UserID, "device_id", id, "self", id == p.DeviceID)
	}
	return &dbxv1.RevokeDeviceResponse{Revoked: revoked}, nil
}
