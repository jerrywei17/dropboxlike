package worker

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"dropboxlike/internal/metrics"
)

const (
	nsPage     = 500
	trashBatch = 1000
	revBatch   = 5000
)

// Versions empties expired trash and deletes expired revisions in every
// namespace (design.md §6.7): a trashed entry goes with all its revisions
// once it was deleted more than Retention ago, and a revision goes once
// the revision that replaced it is older than Retention. A file's latest
// revision always stays. Blocks lose one reference per deleted revision,
// and the namespace's journal floor rises past every journal entry that
// named a deleted revision (§5.3).
func (w *Worker) Versions(ctx context.Context) (Stats, error) {
	cutoff := w.now().Add(-Retention)
	st := Stats{"namespaces": 0, "trash_purged": 0, "revisions_deleted": 0, "blocks_unreferenced": 0}
	var after int64
	for {
		rows, err := w.DB.Query(ctx, `SELECT ns_id FROM namespaces WHERE ns_id > $1 ORDER BY ns_id LIMIT $2`, after, nsPage)
		if err != nil {
			return st, err
		}
		nss, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return st, err
		}
		for _, ns := range nss {
			if err := w.cleanNamespace(ctx, ns, cutoff, st); err != nil {
				return st, err
			}
			st["namespaces"]++
			after = ns
		}
		if len(nss) < nsPage {
			return st, nil
		}
	}
}

func (w *Worker) cleanNamespace(ctx context.Context, ns int64, cutoff time.Time, st Stats) error {
	for {
		n, err := w.purgeTrash(ctx, ns, cutoff, st)
		if err != nil || n < trashBatch {
			if err != nil {
				return err
			}
			break
		}
	}
	for {
		n, err := w.expireRevisions(ctx, ns, cutoff, st)
		if err != nil || n < revBatch {
			return err
		}
	}
}

// lockNS serializes with every metadata write of the namespace, RestoreRevision
// in particular, so a revision being restored cannot vanish midway.
func lockNS(ctx context.Context, tx pgx.Tx, ns int64) (bool, error) {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM namespaces WHERE ns_id = $1 FOR UPDATE`, ns).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// purgeTrash removes up to trashBatch entries deleted before cutoff,
// with their revisions. It returns how many it found.
func (w *Worker) purgeTrash(ctx context.Context, ns int64, cutoff time.Time, st Stats) (int, error) {
	var found, revs int
	var zeroed int64
	err := retryTx(ctx, w.DB, func(tx pgx.Tx) error {
		found, revs, zeroed = 0, 0, 0
		if ok, err := lockNS(ctx, tx, ns); !ok {
			return err
		}
		var ids []uuid.UUID
		var floor int64
		var unknown []uuid.UUID // deleted before deleted_seq existed
		rows, err := tx.Query(ctx, `
			SELECT file_id, coalesce(deleted_seq, 0) FROM files
			WHERE ns_id = $1 AND is_deleted AND deleted_at < $2
			LIMIT $3`, ns, cutoff, trashBatch)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id uuid.UUID
			var seq int64
			if err := rows.Scan(&id, &seq); err != nil {
				return err
			}
			ids = append(ids, id)
			if seq == 0 {
				unknown = append(unknown, id)
			}
			floor = max(floor, seq)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		if len(unknown) > 0 {
			// The entry's last journal record is its delete.
			var seq int64
			if err := tx.QueryRow(ctx, `
				SELECT coalesce(max(seq), 0) FROM journal WHERE ns_id = $1 AND file_id = ANY($2)`, ns, unknown).Scan(&seq); err != nil {
				return err
			}
			floor = max(floor, seq)
		}
		refs, n, err := deleteRevisions(ctx, tx, `
			DELETE FROM file_revisions WHERE ns_id = $1 AND file_id = ANY($2)
			RETURNING block_owner_id, blocklist`, ns, ids)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM files WHERE ns_id = $1 AND file_id = ANY($2)`, ns, ids); err != nil {
			return err
		}
		if zeroed, err = releaseBlocks(ctx, tx, refs, w.now()); err != nil {
			return err
		}
		if err := raiseFloor(ctx, tx, ns, floor); err != nil {
			return err
		}
		found, revs = len(ids), n
		return nil
	})
	if err != nil {
		return 0, err
	}
	st["trash_purged"] += int64(found)
	st["revisions_deleted"] += int64(revs)
	st["blocks_unreferenced"] += zeroed
	metrics.TrashPurged.Add(float64(found))
	metrics.RevisionsDeleted.Add(float64(revs))
	return found, nil
}

// expireRevisions deletes up to revBatch revisions whose successor was
// written before cutoff. It returns how many it deleted.
func (w *Worker) expireRevisions(ctx context.Context, ns int64, cutoff time.Time, st Stats) (int, error) {
	var deleted int
	var zeroed int64
	err := retryTx(ctx, w.DB, func(tx pgx.Tx) error {
		deleted, zeroed = 0, 0
		if ok, err := lockNS(ctx, tx, ns); !ok {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT file_id, rev, next_rev FROM (
				SELECT file_id, rev, lead(rev) OVER w AS next_rev, lead(created_at) OVER w AS next_at
				FROM file_revisions WHERE ns_id = $1
				WINDOW w AS (PARTITION BY file_id ORDER BY rev)) x
			WHERE next_at < $2
			LIMIT $3`, ns, cutoff, revBatch)
		if err != nil {
			return err
		}
		var ids []uuid.UUID
		var revs []int64
		var floor int64
		for rows.Next() {
			var id uuid.UUID
			var rev, next int64
			if err := rows.Scan(&id, &rev, &next); err != nil {
				return err
			}
			ids, revs = append(ids, id), append(revs, rev)
			floor = max(floor, next)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		refs, n, err := deleteRevisions(ctx, tx, `
			DELETE FROM file_revisions r
			USING unnest($2::uuid[], $3::bigint[]) AS x(file_id, rev)
			WHERE r.ns_id = $1 AND r.file_id = x.file_id AND r.rev = x.rev
			RETURNING r.block_owner_id, r.blocklist`, ns, ids, revs)
		if err != nil {
			return err
		}
		if zeroed, err = releaseBlocks(ctx, tx, refs, w.now()); err != nil {
			return err
		}
		if err := raiseFloor(ctx, tx, ns, floor); err != nil {
			return err
		}
		deleted = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	st["revisions_deleted"] += int64(deleted)
	st["blocks_unreferenced"] += zeroed
	metrics.RevisionsDeleted.Add(float64(deleted))
	return deleted, nil
}

func raiseFloor(ctx context.Context, tx pgx.Tx, ns, floor int64) error {
	if floor <= 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE namespaces SET journal_floor = greatest(journal_floor, $2) WHERE ns_id = $1`, ns, floor)
	return err
}

type blockKey struct {
	owner int64
	hash  string
}

// deleteRevisions runs a DELETE … RETURNING block_owner_id, blocklist and
// counts, per block, the deleted revisions that referenced it (each
// revision once per distinct hash, as refcounts are kept).
func deleteRevisions(ctx context.Context, tx pgx.Tx, sql string, args ...any) (map[blockKey]int64, int, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	refs := map[blockKey]int64{}
	n := 0
	for rows.Next() {
		var owner int64
		var blocklist [][]byte
		if err := rows.Scan(&owner, &blocklist); err != nil {
			return nil, 0, err
		}
		n++
		seen := map[string]bool{}
		for _, h := range blocklist {
			if !seen[string(h)] {
				seen[string(h)] = true
				refs[blockKey{owner, string(h)}]++
			}
		}
	}
	return refs, n, rows.Err()
}

// releaseBlocks takes the references away; blocks left with none become
// GC candidates as of now. It returns how many did.
func releaseBlocks(ctx context.Context, tx pgx.Tx, refs map[blockKey]int64, now time.Time) (int64, error) {
	if len(refs) == 0 {
		return 0, nil
	}
	keys := make([]blockKey, 0, len(refs))
	for k := range refs {
		keys = append(keys, k)
	}
	// A fixed order keeps concurrent updaters from deadlocking each other.
	slices.SortFunc(keys, func(a, b blockKey) int {
		return cmp.Or(cmp.Compare(a.owner, b.owner), cmp.Compare(a.hash, b.hash))
	})
	owners := make([]int64, len(keys))
	hashes := make([][]byte, len(keys))
	counts := make([]int64, len(keys))
	for i, k := range keys {
		owners[i], hashes[i], counts[i] = k.owner, []byte(k.hash), refs[k]
	}
	var zeroed int64
	err := tx.QueryRow(ctx, `
		WITH upd AS (
			UPDATE blocks b SET
				refcount   = greatest(b.refcount - x.n, 0),
				state      = CASE WHEN b.refcount - x.n <= 0 THEN 'gc_candidate' ELSE b.state END,
				zero_since = CASE WHEN b.refcount - x.n <= 0 THEN $4 ELSE b.zero_since END
			FROM unnest($1::bigint[], $2::bytea[], $3::bigint[]) AS x(user_id, hash, n)
			WHERE b.user_id = x.user_id AND b.hash = x.hash
			RETURNING b.refcount)
		SELECT count(*) FROM upd WHERE refcount = 0`, owners, hashes, counts, now).Scan(&zeroed)
	return zeroed, err
}
