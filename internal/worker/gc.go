package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"dropboxlike/internal/blockstore"
	"dropboxlike/internal/metrics"
)

const (
	gcBatch      = 10000 // candidates per drift check (one scan of file_revisions)
	gcGroup      = 100   // blocks deleted per transaction
	gcParallel   = 16
	deleteTimout = 30 * time.Second
)

type candidate struct {
	user  int64
	hash  []byte
	size  int64
	state string
}

// GC deletes blocks nobody references (design.md §10.3): pending blocks
// older than PendingGrace and GC candidates older than CandidateGrace.
// Each is first checked against every revision (refcount drift is a bug;
// such blocks are repaired, never deleted), then deleted object first and
// row second while the row is locked, so a commit can never pick up a
// block whose object is gone.
func (w *Worker) GC(ctx context.Context) (Stats, error) {
	now := w.now()
	pendingCut, candidateCut := now.Add(-PendingGrace), now.Add(-CandidateGrace)
	st := Stats{"blocks_deleted": 0, "bytes_deleted": 0, "refcount_drift": 0}
	var afterUser int64
	afterHash := []byte{}
	for {
		rows, err := w.DB.Query(ctx, `
			SELECT user_id, hash, size, state FROM blocks
			WHERE ((state = 'pending' AND zero_since < $1) OR (state = 'gc_candidate' AND zero_since < $2))
			  AND (user_id, hash) > ($3, $4)
			ORDER BY user_id, hash
			LIMIT $5`, pendingCut, candidateCut, afterUser, afterHash, gcBatch)
		if err != nil {
			return st, err
		}
		cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
			var c candidate
			return c, r.Scan(&c.user, &c.hash, &c.size, &c.state)
		})
		if err != nil {
			return st, err
		}
		if len(cands) == 0 {
			break
		}
		last := cands[len(cands)-1]
		afterUser, afterHash = last.user, last.hash

		drift, err := w.repairDrift(ctx, cands)
		if err != nil {
			return st, err
		}
		st["refcount_drift"] += int64(len(drift))
		var free []candidate
		for _, c := range cands {
			if !drift[blockKey{c.user, string(c.hash)}] {
				free = append(free, c)
			}
		}
		for i := 0; i < len(free); i += gcGroup {
			n, bytes, err := w.deleteGroup(ctx, free[i:min(i+gcGroup, len(free))], pendingCut, candidateCut)
			st["blocks_deleted"] += n
			st["bytes_deleted"] += bytes
			if err != nil {
				return st, err
			}
		}
		if len(cands) < gcBatch {
			break
		}
	}
	if err := w.storageGauges(ctx); err != nil {
		return st, err
	}
	return st, nil
}

// repairDrift finds candidates that some revision still references, sets
// their refcount to the true count and marks them committed. It returns
// them; they must not be deleted.
func (w *Worker) repairDrift(ctx context.Context, cands []candidate) (map[blockKey]bool, error) {
	users := make([]int64, len(cands))
	hashes := make([][]byte, len(cands))
	for i, c := range cands {
		users[i], hashes[i] = c.user, c.hash
	}
	drift := map[blockKey]bool{}
	err := retryTx(ctx, w.DB, func(tx pgx.Tx) error {
		clear(drift)
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE gc_check (user_id BIGINT, hash BYTEA) ON COMMIT DROP`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO gc_check SELECT * FROM unnest($1::bigint[], $2::bytea[])`, users, hashes); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `ANALYZE gc_check`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT c.user_id, c.hash, count(DISTINCT (r.ns_id, r.file_id, r.rev))
			FROM file_revisions r
			CROSS JOIN LATERAL unnest(r.blocklist) AS h
			JOIN gc_check c ON c.user_id = r.block_owner_id AND c.hash = h
			GROUP BY c.user_id, c.hash`)
		if err != nil {
			return err
		}
		type ref struct {
			user  int64
			hash  []byte
			count int64
		}
		refs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ref, error) {
			var x ref
			return x, r.Scan(&x.user, &x.hash, &x.count)
		})
		if err != nil {
			return err
		}
		for _, x := range refs {
			drift[blockKey{x.user, string(x.hash)}] = true
			// A commit may have revived it meanwhile; then only the count
			// is corrected.
			if _, err := tx.Exec(ctx, `
				UPDATE blocks SET refcount = $3, state = 'committed', zero_since = NULL
				WHERE user_id = $1 AND hash = $2`, x.user, x.hash, x.count); err != nil {
				return err
			}
			w.Log.ErrorContext(ctx, "refcount drift: unreferenced block is still referenced; repaired",
				"user_id", x.user, "hash", fmt.Sprintf("%x", x.hash), "references", x.count)
		}
		return nil
	})
	metrics.GCRefcountDrift.Add(float64(len(drift)))
	return drift, err
}

// deleteGroup deletes the group's blocks that still qualify. Objects are
// deleted while their rows are locked; every row whose object deletion was
// attempted is deleted, even if the attempt failed (the object may be gone,
// and a row without an object could be committed against). A failure
// stops the run after the transaction commits: a leftover object is an
// orphan that reconcile collects.
func (w *Worker) deleteGroup(ctx context.Context, group []candidate, pendingCut, candidateCut time.Time) (n, bytes int64, err error) {
	users := make([]int64, len(group))
	hashes := make([][]byte, len(group))
	for i, c := range group {
		users[i], hashes[i] = c.user, c.hash
	}
	var objErr error
	txErr := pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		n, bytes, objErr = 0, 0, nil
		rows, err := tx.Query(ctx, `
			SELECT b.user_id, b.hash, b.size, b.state FROM blocks b
			JOIN unnest($1::bigint[], $2::bytea[]) AS x(user_id, hash) ON b.user_id = x.user_id AND b.hash = x.hash
			WHERE (b.state = 'pending' AND b.zero_since < $3) OR (b.state = 'gc_candidate' AND b.zero_since < $4)
			ORDER BY b.user_id, b.hash
			FOR UPDATE OF b SKIP LOCKED`, users, hashes, pendingCut, candidateCut)
		if err != nil {
			return err
		}
		locked, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
			var c candidate
			return c, r.Scan(&c.user, &c.hash, &c.size, &c.state)
		})
		if err != nil || len(locked) == 0 {
			return err
		}
		// Use a context of its own: abandoning deletes halfway because
		// the caller was cancelled would still be safe, but wasteful.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteTimout)
		defer cancel()
		var mu sync.Mutex
		var errs []error
		g := errgroup.Group{}
		g.SetLimit(gcParallel)
		for _, c := range locked {
			g.Go(func() error {
				if err := w.Blobs.Delete(dctx, blockstore.Key(c.user, c.hash)); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
				return nil
			})
		}
		_ = g.Wait()
		objErr = errors.Join(errs...)
		lu := make([]int64, len(locked))
		lh := make([][]byte, len(locked))
		for i, c := range locked {
			lu[i], lh[i] = c.user, c.hash
			bytes += c.size
			metrics.GCBlocksDeleted.WithLabelValues(c.state).Inc()
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM blocks b USING unnest($1::bigint[], $2::bytea[]) AS x(user_id, hash)
			WHERE b.user_id = x.user_id AND b.hash = x.hash`, lu, lh); err != nil {
			return err
		}
		n = int64(len(locked))
		return nil
	})
	if txErr != nil {
		return 0, 0, txErr
	}
	metrics.GCBytesDeleted.Add(float64(bytes))
	if objErr != nil {
		return n, bytes, fmt.Errorf("deleting block objects: %w", objErr)
	}
	return n, bytes, nil
}

// storageGauges updates the dedup-rate gauges (design.md §11.4).
func (w *Worker) storageGauges(ctx context.Context) error {
	var logical, physical int64
	if err := w.DB.QueryRow(ctx, `
		SELECT (SELECT coalesce(sum(used_bytes), 0) FROM users),
		       (SELECT coalesce(sum(size::bigint), 0) FROM blocks WHERE state = 'committed')`).Scan(&logical, &physical); err != nil {
		return err
	}
	metrics.StorageLogical.Set(float64(logical))
	metrics.StoragePhysical.Set(float64(physical))
	return nil
}
