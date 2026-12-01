package auth

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// RevokedChannel is the Redis channel on which revoked device ids are
// published (design.md §9.1).
const RevokedChannel = "dbx:revoked"

// reloadInterval bounds how late a revocation published while Redis was
// unreachable takes effect.
const reloadInterval = time.Minute

// Revocations is the set of devices revoked within the access-token
// lifetime: their tokens still verify, so the interceptor and the notify
// hub check this set too. Entries leave the set once every token issued
// before the revocation has expired.
type Revocations struct {
	mu  sync.Mutex
	m   map[uuid.UUID]time.Time // device → revoked at
	now func() time.Time
	// OnRevoke, if set, is called for every revocation received from
	// Redis (the notify hub closes the device's connections).
	OnRevoke func(uuid.UUID)
}

// NewRevocations returns an empty set.
func NewRevocations() *Revocations {
	return &Revocations{m: map[uuid.UUID]time.Time{}, now: time.Now}
}

// Add records a revocation.
func (r *Revocations) Add(device uuid.UUID, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.m[device]; !ok || at.Before(old) {
		r.m[device] = at
	}
}

// Revoked reports whether the device's access tokens must be rejected.
func (r *Revocations) Revoked(device uuid.UUID) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	at, ok := r.m[device]
	if !ok {
		return false
	}
	if r.now().Sub(at) > AccessTTL+time.Minute {
		delete(r.m, device) // every token it had has expired
		return false
	}
	return true
}

// Querier is satisfied by *pgxpool.Pool and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Load adds the devices revoked within the access-token lifetime.
func (r *Revocations) Load(ctx context.Context, db Querier) error {
	rows, err := db.Query(ctx, `
		SELECT device_id, revoked_at FROM devices
		WHERE revoked_at IS NOT NULL AND revoked_at > now() - make_interval(secs => $1)`,
		(AccessTTL + time.Minute).Seconds())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return err
		}
		r.Add(id, at)
	}
	return rows.Err()
}

// Run keeps the set current until ctx is done: it subscribes to
// RevokedChannel and reloads from the database every minute, which covers
// messages lost while Redis was unreachable. It returns nil at shutdown.
func (r *Revocations) Run(ctx context.Context, db Querier, rdb *redis.Client, log *slog.Logger) error {
	ps := rdb.Subscribe(ctx, RevokedChannel)
	defer ps.Close()
	msgs := ps.Channel()
	tick := time.NewTicker(reloadInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case m, ok := <-msgs:
			if !ok {
				return errors.New("revocation subscription closed")
			}
			id, err := uuid.Parse(m.Payload)
			if err != nil {
				continue
			}
			r.Add(id, r.now())
			if r.OnRevoke != nil {
				r.OnRevoke(id)
			}
		case <-tick.C:
			if err := r.Load(ctx, db); err != nil && ctx.Err() == nil {
				log.Warn("reloading revoked devices failed", "err", err)
			}
		}
	}
}

// ErrDeviceNotFound is returned by RevokeDevice for an unknown device, or
// one of another user when owner is set.
var ErrDeviceNotFound = errors.New("auth: device not found")

// RevokeDevice revokes a device and its refresh tokens, then publishes the
// revocation so every api and notify instance rejects the device at once
// (design.md §9.1). owner > 0 restricts it to that user's devices. rdb may
// be nil (then the revocation reaches other instances within a minute). It
// reports false if the device was already revoked.
func RevokeDevice(ctx context.Context, db TxBeginner, rdb *redis.Client, log *slog.Logger, owner int64, device uuid.UUID) (bool, error) {
	var revoked bool
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var user int64
		var at *time.Time
		err := tx.QueryRow(ctx, `SELECT user_id, revoked_at FROM devices WHERE device_id = $1 FOR UPDATE`, device).Scan(&user, &at)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && owner > 0 && user != owner {
			return ErrDeviceNotFound
		}
		if err != nil {
			return err
		}
		if at != nil {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE devices SET revoked_at = now() WHERE device_id = $1`, device); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE refresh_tokens SET revoked_at = now() WHERE device_id = $1 AND revoked_at IS NULL`, device); err != nil {
			return err
		}
		revoked = true
		return nil
	})
	if err != nil || !revoked {
		return false, err
	}
	if rdb != nil {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if err := rdb.Publish(pctx, RevokedChannel, device.String()).Err(); err != nil {
			log.WarnContext(ctx, "publishing device revocation failed; it takes effect within a minute", "device_id", device, "err", err)
		}
	}
	return true, nil
}

// TxBeginner is satisfied by *pgxpool.Pool.
type TxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}
