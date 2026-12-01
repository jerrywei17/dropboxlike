package worker

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"dropboxlike/internal/blobstore"
	"dropboxlike/internal/blockstore"
	"dropboxlike/internal/metrics"
)

const usersPage = 1000

// Reconcile compares the object store with the blocks table, user by user
// (design.md §10.3). Orphan objects older than PendingGrace are adopted
// as pending rows, so GC deletes them through its locked path. Rows
// without an object are deleted if nothing references them; a committed
// row without an object is data loss: it is logged, counted in
// dbx_reconcile_missing_blocks and left alone.
func (w *Worker) Reconcile(ctx context.Context) (Stats, error) {
	st := Stats{"users": 0, "objects": 0, "orphans_adopted": 0, "stale_rows_deleted": 0, "missing_blocks": 0}
	var after int64
	for {
		rows, err := w.DB.Query(ctx, `SELECT user_id FROM users WHERE user_id > $1 ORDER BY user_id LIMIT $2`, after, usersPage)
		if err != nil {
			return st, err
		}
		users, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return st, err
		}
		for _, u := range users {
			if err := w.reconcileUser(ctx, u, st); err != nil {
				return st, fmt.Errorf("user %d: %w", u, err)
			}
			st["users"]++
			after = u
		}
		if len(users) < usersPage {
			break
		}
	}
	metrics.ReconcileMissing.Set(float64(st["missing_blocks"]))
	metrics.ReconcileOrphans.Set(float64(st["orphans_adopted"]))
	return st, nil
}

func (w *Worker) reconcileUser(ctx context.Context, user int64, st Stats) error {
	rows, err := w.DB.Query(ctx, `SELECT hash FROM blocks WHERE user_id = $1`, user)
	if err != nil {
		return err
	}
	hashes, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return err
	}
	unseen := make(map[string]bool, len(hashes))
	for _, h := range hashes {
		unseen[string(h)] = true
	}

	type orphan struct {
		hash []byte
		info blobstore.BlobInfo
	}
	var orphans []orphan
	cut := w.now().Add(-PendingGrace)
	prefix := "blocks/" + strconv.FormatInt(user, 10) + "/"
	err = w.Blobs.List(ctx, prefix, func(info blobstore.BlobInfo) error {
		st["objects"]++
		h, err := hex.DecodeString(info.Key[strings.LastIndexByte(info.Key, '/')+1:])
		if err != nil || len(h) != 32 || blockstore.Key(user, h) != info.Key {
			w.Log.WarnContext(ctx, "unexpected object under the blocks prefix", "user_id", user)
			return nil
		}
		if unseen[string(h)] {
			delete(unseen, string(h))
			return nil
		}
		if info.ModTime.Before(cut) && info.Size > 0 && info.Size <= math.MaxInt32 {
			orphans = append(orphans, orphan{h, info})
		}
		return nil
	})
	if err != nil {
		return err
	}

	for _, o := range orphans {
		tag, err := w.DB.Exec(ctx, `
			INSERT INTO blocks (user_id, hash, size, stored_size, state, zero_since)
			VALUES ($1, $2, $3, $3, 'pending', $4) ON CONFLICT DO NOTHING`, user, o.hash, o.info.Size, o.info.ModTime)
		if err != nil {
			return err
		}
		st["orphans_adopted"] += tag.RowsAffected()
	}

	for h := range unseen {
		if err := w.checkMissing(ctx, user, []byte(h), st); err != nil {
			return err
		}
	}
	return nil
}

// checkMissing re-checks a row whose object was not listed, under the row
// lock: the listing may be older than a concurrent upload or GC.
func (w *Worker) checkMissing(ctx context.Context, user int64, hash []byte, st Stats) error {
	return pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		var state string
		err := tx.QueryRow(ctx, `SELECT state FROM blocks WHERE user_id = $1 AND hash = $2 FOR UPDATE`, user, hash).Scan(&state)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_, err = w.Blobs.Stat(sctx, blockstore.Key(user, hash))
		if err == nil {
			return nil
		}
		if !errors.Is(err, blobstore.ErrNotFound) {
			return err
		}
		if state == "committed" {
			st["missing_blocks"]++
			w.Log.ErrorContext(ctx, "block object missing: committed content is lost",
				"user_id", user, "hash", hex.EncodeToString(hash))
			return nil
		}
		// Nothing references it: drop the row so the next commit uploads.
		if _, err := tx.Exec(ctx, `DELETE FROM blocks WHERE user_id = $1 AND hash = $2`, user, hash); err != nil {
			return err
		}
		st["stale_rows_deleted"]++
		return nil
	})
}
