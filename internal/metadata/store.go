package metadata

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/dbxpath"
)

// querier is satisfied by *pgxpool.Pool and pgx.Tx.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// fileRow is a files row joined with its latest revision (if any).
type fileRow struct {
	FileID      uuid.UUID
	Path        string
	PathLower   string
	IsDir       bool
	LatestRev   int64
	Deleted     bool
	ContentHash []byte // nil for folders
	Size        int64
	DeletedAt   *time.Time
	DeletedSeq  int64 // delete batch (design.md §6.7); 0 if never deleted
	MountNS     int64 // a mount point of this namespace (design.md §8.1); 0 otherwise
}

const fileRowSelect = `
	SELECT f.file_id, f.path, f.path_lower, f.is_dir, coalesce(f.latest_rev, 0), f.is_deleted,
	       r.content_hash, coalesce(r.size, 0), f.deleted_at, coalesce(f.deleted_seq, 0),
	       coalesce(f.mount_ns_id, 0)
	FROM files f
	LEFT JOIN file_revisions r ON r.ns_id = f.ns_id AND r.file_id = f.file_id AND r.rev = f.latest_rev
	WHERE f.ns_id = $1 AND `

func scanFileRow(row pgx.Row) (*fileRow, error) {
	var f fileRow
	err := row.Scan(&f.FileID, &f.Path, &f.PathLower, &f.IsDir, &f.LatestRev, &f.Deleted, &f.ContentHash, &f.Size,
		&f.DeletedAt, &f.DeletedSeq, &f.MountNS)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// fileByID returns nil if there is no such file (live or deleted).
func fileByID(ctx context.Context, q querier, nsID int64, id uuid.UUID) (*fileRow, error) {
	return scanFileRow(q.QueryRow(ctx, fileRowSelect+`f.file_id = $2`, nsID, id))
}

// liveByPath returns the live entry at a clean path, or nil.
func liveByPath(ctx context.Context, q querier, nsID int64, path string) (*fileRow, error) {
	return scanFileRow(q.QueryRow(ctx, fileRowSelect+`f.path_lower = $2 AND NOT f.is_deleted`, nsID, dbxpath.Lower(path)))
}

// errUnderMount: nothing lives under a mount point; its contents are in
// the mounted namespace (design.md §8.1).
var errUnderMount = status.Error(codes.FailedPrecondition, "parent is a shared folder mount; write to its namespace")

// placeUnderParent checks that the parent of path is the root or a live
// folder (not a mount point) and returns path rebuilt on the parent's
// stored spelling, so a subtree always shares its folder's exact path
// prefix.
func placeUnderParent(ctx context.Context, q querier, nsID int64, path string) (string, error) {
	parent := dbxpath.Parent(path)
	if parent == dbxpath.Root {
		return path, nil
	}
	p, err := liveByPath(ctx, q, nsID, parent)
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", status.Error(codes.FailedPrecondition, "parent folder does not exist")
	}
	if !p.IsDir {
		return "", status.Error(codes.FailedPrecondition, "parent is a file")
	}
	if p.MountNS != 0 {
		return "", errUnderMount
	}
	return p.Path + "/" + dbxpath.Base(path), nil
}

// lockNamespace serializes writers of a namespace (design.md §5.3) and
// returns its owner, whose quota is charged.
func lockNamespace(ctx context.Context, tx pgx.Tx, nsID int64) (owner int64, err error) {
	err = tx.QueryRow(ctx, `SELECT owner_id FROM namespaces WHERE ns_id = $1 FOR UPDATE`, nsID).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, status.Error(codes.NotFound, "namespace not found")
	}
	return owner, err
}

// nextSeq allocates the next journal seq. Call only after lockNamespace.
func nextSeq(ctx context.Context, tx pgx.Tx, nsID int64) (int64, error) {
	var seq int64
	err := tx.QueryRow(ctx, `UPDATE namespaces SET next_seq = next_seq + 1 WHERE ns_id = $1 RETURNING next_seq - 1`, nsID).Scan(&seq)
	return seq, err
}

type journalEntry struct {
	FileID  uuid.UUID
	Op      string // add | modify | delete | move | restore
	Path    string
	OldPath *string
	Rev     *int64
}

func appendJournal(ctx context.Context, tx pgx.Tx, nsID, seq int64, e journalEntry) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO journal (ns_id, seq, file_id, op, path, old_path, rev)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, nsID, seq, e.FileID, e.Op, e.Path, e.OldPath, e.Rev)
	return err
}

// chargeQuota adds delta bytes to the owner's usage. A positive delta that
// would exceed the quota returns ok=false and changes nothing.
func chargeQuota(ctx context.Context, tx pgx.Tx, owner, delta int64) (ok bool, err error) {
	if delta == 0 {
		return true, nil
	}
	tag, err := tx.Exec(ctx, `
		UPDATE users SET used_bytes = greatest(used_bytes + $2, 0)
		WHERE user_id = $1 AND ($2 <= 0 OR used_bytes + $2 <= quota_bytes)`, owner, delta)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// quotaAllows is the read-only pre-check of chargeQuota.
func quotaAllows(ctx context.Context, q querier, owner, delta int64) (bool, error) {
	if delta <= 0 {
		return true, nil
	}
	var ok bool
	err := q.QueryRow(ctx, `SELECT used_bytes + $2 <= quota_bytes FROM users WHERE user_id = $1`, owner, delta).Scan(&ok)
	return ok, err
}

func namespaceOwner(ctx context.Context, q querier, nsID int64) (int64, error) {
	var owner int64
	err := q.QueryRow(ctx, `SELECT owner_id FROM namespaces WHERE ns_id = $1`, nsID).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, status.Error(codes.NotFound, "namespace not found")
	}
	return owner, err
}

func mtimeOrNil(ms int64) *time.Time {
	if ms <= 0 {
		return nil
	}
	t := time.UnixMilli(ms).UTC()
	return &t
}
