package metadata

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/access"
	"dropboxlike/internal/auth"
	"dropboxlike/internal/dbxpath"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// TrashRetention is how long deleted entries can be listed and restored
// (design.md §6.7, §14 R8).
const TrashRetention = 30 * 24 * time.Hour

const maxListed = 1000

func listLimit(n int32) int {
	if n <= 0 || n > maxListed {
		return maxListed
	}
	return int(n)
}

// resolveFile finds a file by id (live or deleted) or by live path.
func resolveFile(ctx context.Context, q querier, nsID int64, id, path string) (*fileRow, error) {
	var f *fileRow
	switch {
	case id != "":
		fid, err := parseFileID(id)
		if err != nil {
			return nil, err
		}
		if f, err = fileByID(ctx, q, nsID, fid); err != nil {
			return nil, err
		}
	case path != "":
		p, err := cleanPath(path, false)
		if err != nil {
			return nil, err
		}
		if f, err = liveByPath(ctx, q, nsID, p); err != nil {
			return nil, err
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "file_id or path is required")
	}
	if f == nil {
		return nil, status.Error(codes.NotFound, "file not found")
	}
	return f, nil
}

// ------------------------------------------------------------- ListRevisions

// ListRevisions lists a file's revisions, newest first (design.md §6.7).
func (s *Service) ListRevisions(ctx context.Context, req *dbxv1.ListRevisionsRequest) (*dbxv1.ListRevisionsResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	nsID := req.GetNsId()
	if _, err := access.Check(ctx, s.DB, p.UserID, nsID, false); err != nil {
		return nil, err
	}
	f, err := resolveFile(ctx, s.DB, nsID, req.GetFileId(), req.GetPath())
	if err != nil {
		return nil, err
	}
	if f.IsDir {
		return nil, status.Error(codes.InvalidArgument, "folders have no revisions")
	}
	rows, err := s.DB.Query(ctx, `
		SELECT r.rev, coalesce(j.op, ''), r.size, r.content_hash, r.client_mtime, r.created_at, coalesce(d.name, '')
		FROM file_revisions r
		LEFT JOIN journal j ON j.ns_id = r.ns_id AND j.seq = r.rev AND j.file_id = r.file_id
		LEFT JOIN devices d ON d.device_id = r.device_id
		WHERE r.ns_id = $1 AND r.file_id = $2
		ORDER BY r.rev DESC
		LIMIT $3`, nsID, f.FileID, listLimit(req.GetLimit()))
	if err != nil {
		return nil, err
	}
	revs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*dbxv1.Revision, error) {
		var v dbxv1.Revision
		var mtime *time.Time
		var created time.Time
		if err := r.Scan(&v.Rev, &v.Op, &v.Size, &v.ContentHash, &mtime, &created, &v.DeviceName); err != nil {
			return nil, err
		}
		if mtime != nil {
			v.ClientMtimeUnixMs = mtime.UnixMilli()
		}
		v.CreatedUnixMs = created.UnixMilli()
		return &v, nil
	})
	if err != nil {
		return nil, err
	}
	return &dbxv1.ListRevisionsResponse{FileId: f.FileID.String(), Path: f.Path, Deleted: f.Deleted,
		LatestRev: f.LatestRev, Revisions: revs}, nil
}

// --------------------------------------------------------------- ListDeleted

// ListDeleted lists the trash: the top entry of every delete batch of the
// last TrashRetention whose top is still deleted, newest first.
func (s *Service) ListDeleted(ctx context.Context, req *dbxv1.ListDeletedRequest) (*dbxv1.ListDeletedResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	nsID := req.GetNsId()
	if _, err := access.Check(ctx, s.DB, p.UserID, nsID, false); err != nil {
		return nil, err
	}
	dir := dbxpath.Root
	if req.GetPath() != "" {
		if dir, err = cleanPath(req.GetPath(), true); err != nil {
			return nil, err
		}
	}
	lo, hi := dbxpath.SubtreeRange(dbxpath.Lower(dir))
	// An entry is listed unless its parent folder is a still-deleted
	// member of the same batch: one line per delete, and the rest of a
	// batch stays visible after its folder came back as a parent. Listing
	// a deleted folder's path shows what it held.
	rows, err := s.DB.Query(ctx, `
		SELECT f.file_id, f.path, f.is_dir, coalesce(r.size, 0), coalesce(f.latest_rev, 0), f.deleted_at,
		       CASE WHEN f.deleted_seq IS NULL OR NOT f.is_dir THEN 1 ELSE 1 +
		         (SELECT count(*) FROM files c
		          WHERE c.ns_id = f.ns_id AND c.is_deleted AND c.deleted_seq = f.deleted_seq
		            AND c.path_lower COLLATE "C" >= f.path_lower || '/'
		            AND c.path_lower COLLATE "C" < f.path_lower || '0') END
		FROM files f
		LEFT JOIN file_revisions r ON r.ns_id = f.ns_id AND r.file_id = f.file_id AND r.rev = f.latest_rev
		WHERE f.ns_id = $1 AND f.is_deleted AND f.deleted_at > now() - make_interval(secs => $5)
		  AND ($2 = '/' OR (f.path_lower COLLATE "C" >= $3 AND f.path_lower COLLATE "C" < $4))
		  AND (f.deleted_seq IS NULL OR NOT EXISTS (
		        SELECT 1 FROM files pp
		        WHERE pp.ns_id = f.ns_id AND pp.is_deleted AND pp.deleted_seq = f.deleted_seq AND pp.is_dir
		          AND pp.path_lower = regexp_replace(f.path_lower, '/[^/]*$', '') AND pp.path_lower <> $2))
		ORDER BY f.deleted_at DESC, f.deleted_seq DESC, f.path_lower COLLATE "C"
		LIMIT $6`, nsID, dbxpath.Lower(dir), lo, hi, TrashRetention.Seconds(), listLimit(req.GetLimit()))
	if err != nil {
		return nil, err
	}
	entries, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*dbxv1.DeletedEntry, error) {
		var e dbxv1.DeletedEntry
		var id uuid.UUID
		var at time.Time
		if err := r.Scan(&id, &e.Path, &e.IsDir, &e.Size, &e.LatestRev, &at, &e.Entries); err != nil {
			return nil, err
		}
		e.FileId, e.DeletedUnixMs = id.String(), at.UnixMilli()
		return &e, nil
	})
	if err != nil {
		return nil, err
	}
	return &dbxv1.ListDeletedResponse{Entries: entries}, nil
}

// ----------------------------------------------------------- RestoreRevision

type restorer struct {
	s      *Service
	tx     pgx.Tx
	nsID   int64
	device uuid.UUID
	n      int32 // entries brought back
	last   int64 // last journal seq written
}

func (r *restorer) journal(ctx context.Context, id uuid.UUID, op, path string) (int64, error) {
	seq, err := nextSeq(ctx, r.tx, r.nsID)
	if err != nil {
		return 0, err
	}
	r.last = seq
	return seq, appendJournal(ctx, r.tx, r.nsID, seq, journalEntry{FileID: id, Op: op, Path: path, Rev: &seq})
}

// revive brings a deleted row back to path with a new rev; files get a
// new revision copied from rev (design.md §6.7).
func (r *restorer) revive(ctx context.Context, id uuid.UUID, isDir bool, rev int64, path string) (int64, error) {
	seq, err := r.journal(ctx, id, "restore", path)
	if err != nil {
		return 0, err
	}
	if !isDir {
		if err := copyRevision(ctx, r.tx, r.nsID, id, rev, seq, r.device); err != nil {
			return 0, err
		}
	}
	// deleted_seq is kept: a folder revived as a parent can still bring
	// back the rest of its batch later.
	if _, err := r.tx.Exec(ctx, `
		UPDATE files SET path = $3, path_lower = $4, is_deleted = false, deleted_at = NULL, latest_rev = $5
		WHERE ns_id = $1 AND file_id = $2`, r.nsID, id, path, dbxpath.Lower(path), seq); err != nil {
		return 0, err
	}
	r.n++
	return seq, nil
}

// ensureParents makes every ancestor of path a live folder: a deleted
// folder last seen at that path is revived (alone), otherwise a new one
// is created. It returns path rebuilt on the parents' stored spelling.
func (r *restorer) ensureParents(ctx context.Context, path string) (string, error) {
	canonical := ""
	parts := strings.Split(path[1:], "/")
	for _, name := range parts[:len(parts)-1] {
		next := canonical + "/" + name
		live, err := liveByPath(ctx, r.tx, r.nsID, next)
		if err != nil {
			return "", err
		}
		if live != nil {
			if !live.IsDir {
				return "", status.Error(codes.FailedPrecondition, "a parent of the restore path is a file")
			}
			if live.MountNS != 0 {
				return "", errUnderMount
			}
			canonical = live.Path
			continue
		}
		var id uuid.UUID
		err = r.tx.QueryRow(ctx, `
			SELECT file_id FROM files
			WHERE ns_id = $1 AND path_lower = $2 AND is_deleted AND is_dir
			ORDER BY deleted_at DESC LIMIT 1`, r.nsID, dbxpath.Lower(next)).Scan(&id)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			id = uuid.New()
			seq, err := r.journal(ctx, id, "add", next)
			if err != nil {
				return "", err
			}
			if _, err := r.tx.Exec(ctx, `
				INSERT INTO files (ns_id, file_id, path, path_lower, is_dir, latest_rev)
				VALUES ($1, $2, $3, $4, true, $5)`, r.nsID, id, next, dbxpath.Lower(next), seq); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		default:
			if _, err := r.revive(ctx, id, true, 0, next); err != nil {
				return "", err
			}
		}
		canonical = next
	}
	return canonical + "/" + parts[len(parts)-1], nil
}

type batchEntry struct {
	id    uuid.UUID
	path  string
	isDir bool
	rev   int64
	size  int64
}

// batchUnder returns the still-deleted entries of a delete batch that
// were under dir (path_lower at deletion), parents first.
func batchUnder(ctx context.Context, tx pgx.Tx, nsID, batch int64, dirLower string) ([]batchEntry, error) {
	lo, hi := dbxpath.SubtreeRange(dirLower)
	rows, err := tx.Query(ctx, `
		SELECT f.file_id, f.path, f.is_dir, coalesce(f.latest_rev, 0), coalesce(r.size, 0)
		FROM files f
		LEFT JOIN file_revisions r ON r.ns_id = f.ns_id AND r.file_id = f.file_id AND r.rev = f.latest_rev
		WHERE f.ns_id = $1 AND f.is_deleted AND f.deleted_seq = $2
		  AND f.path_lower COLLATE "C" >= $3 AND f.path_lower COLLATE "C" < $4
		ORDER BY f.path_lower COLLATE "C"`, nsID, batch, lo, hi)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (batchEntry, error) {
		var e batchEntry
		return e, r.Scan(&e.id, &e.path, &e.isDir, &e.rev, &e.size)
	})
}

// deletedPath is where a folder was when it was last deleted.
func deletedPath(ctx context.Context, tx pgx.Tx, nsID int64, id uuid.UUID) (string, error) {
	var p string
	err := tx.QueryRow(ctx, `
		SELECT path FROM journal WHERE ns_id = $1 AND file_id = $2 AND op = 'delete'
		ORDER BY seq DESC LIMIT 1`, nsID, id).Scan(&p)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return p, err
}

func revisionSize(ctx context.Context, q querier, nsID int64, id uuid.UUID, rev int64) (size int64, hash []byte, err error) {
	err = q.QueryRow(ctx, `SELECT size, content_hash FROM file_revisions WHERE ns_id = $1 AND file_id = $2 AND rev = $3`,
		nsID, id, rev).Scan(&size, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, status.Error(codes.NotFound, "no such revision")
	}
	return size, hash, err
}

// RestoreRevision restores an old revision of a live file, or a deleted
// file or folder from the trash (design.md §6.7).
func (s *Service) RestoreRevision(ctx context.Context, req *dbxv1.RestoreRevisionRequest) (*dbxv1.RestoreRevisionResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	fileID, err := parseFileID(req.GetFileId())
	if err != nil {
		return nil, err
	}
	var target string
	if req.GetPath() != "" {
		if target, err = cleanPath(req.GetPath(), false); err != nil {
			return nil, err
		}
	}
	nsID := req.GetNsId()
	if _, err := access.Check(ctx, s.DB, p.UserID, nsID, true); err != nil {
		return nil, err
	}

	var resp *dbxv1.RestoreRevisionResponse
	r := &restorer{s: s, nsID: nsID, device: p.DeviceID}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		r.tx = tx
		owner, err := lockNamespace(ctx, tx, nsID)
		if err != nil {
			return err
		}
		f, err := fileByID(ctx, tx, nsID, fileID)
		if err != nil {
			return err
		}
		if f == nil {
			return status.Error(codes.NotFound, "file not found")
		}
		conflict := &dbxv1.RestoreRevisionResponse{Status: dbxv1.RestoreRevisionResponse_CONFLICT, LatestRev: f.LatestRev}
		if f.LatestRev != req.GetParentRev() {
			resp = conflict
			return nil
		}
		if !f.Deleted && target != "" && dbxpath.Lower(target) != f.PathLower {
			return status.Error(codes.InvalidArgument, "path is only for restoring deleted entries")
		}
		if f.Deleted && f.DeletedAt != nil && time.Since(*f.DeletedAt) > TrashRetention {
			return status.Error(codes.FailedPrecondition, "deleted too long ago to restore")
		}
		if target == "" {
			target = f.Path
		}
		quota := func(delta int64) (bool, error) {
			ok, err := chargeQuota(ctx, tx, owner, delta)
			if err == nil && !ok {
				resp = &dbxv1.RestoreRevisionResponse{Status: dbxv1.RestoreRevisionResponse_QUOTA_EXCEEDED}
			}
			return ok, err
		}

		switch {
		case !f.IsDir:
			rev := req.GetRev()
			if rev == 0 {
				rev = f.LatestRev
			}
			size, hash, err := revisionSize(ctx, tx, nsID, f.FileID, rev)
			if err != nil {
				return err
			}
			if !f.Deleted {
				if string(hash) == string(f.ContentHash) {
					resp = &dbxv1.RestoreRevisionResponse{Rev: f.LatestRev, Path: f.Path} // already current
					return nil
				}
				if ok, err := quota(size - f.Size); !ok || err != nil {
					return err
				}
				seq, err := r.journal(ctx, f.FileID, "restore", f.Path)
				if err != nil {
					return err
				}
				if err := copyRevision(ctx, tx, nsID, f.FileID, rev, seq, p.DeviceID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE files SET latest_rev = $3 WHERE ns_id = $1 AND file_id = $2`, nsID, f.FileID, seq); err != nil {
					return err
				}
				resp = &dbxv1.RestoreRevisionResponse{Rev: seq, Path: f.Path, Restored: 1}
				return nil
			}
			if t, err := liveByPath(ctx, tx, nsID, target); err != nil {
				return err
			} else if t != nil {
				resp = conflict
				return nil
			}
			if ok, err := quota(size); !ok || err != nil {
				return err
			}
			path, err := r.ensureParents(ctx, target)
			if err != nil {
				return err
			}
			seq, err := r.revive(ctx, f.FileID, false, rev, path)
			if err != nil {
				return err
			}
			resp = &dbxv1.RestoreRevisionResponse{Rev: seq, Path: path, Restored: r.n}
			return nil

		default: // a folder: itself if deleted, plus what is left of its batch
			if f.DeletedSeq == 0 {
				if f.Deleted {
					return status.Error(codes.FailedPrecondition, "folder has no delete record")
				}
				return status.Error(codes.InvalidArgument, "folder is not deleted")
			}
			oldPath, err := deletedPath(ctx, tx, nsID, f.FileID)
			if err != nil {
				return err
			}
			if oldPath == "" {
				oldPath = f.Path
			}
			children, err := batchUnder(ctx, tx, nsID, f.DeletedSeq, dbxpath.Lower(oldPath))
			if err != nil {
				return err
			}
			var size int64
			for _, c := range children {
				size += c.size
			}
			path := f.Path
			if f.Deleted {
				if t, err := liveByPath(ctx, tx, nsID, target); err != nil {
					return err
				} else if t != nil {
					resp = conflict
					return nil
				}
			}
			if ok, err := quota(size); !ok || err != nil {
				return err
			}
			rev := f.LatestRev
			if f.Deleted {
				if path, err = r.ensureParents(ctx, target); err != nil {
					return err
				}
				if rev, err = r.revive(ctx, f.FileID, true, 0, path); err != nil {
					return err
				}
			}
			for _, c := range children {
				// c is under oldPath case-insensitively; ToLower maps rune
				// to rune, so the prefix has the same rune count.
				rest := string([]rune(c.path)[len([]rune(oldPath)):])
				if _, err := r.revive(ctx, c.id, c.isDir, c.rev, path+rest); err != nil {
					return err
				}
			}
			resp = &dbxv1.RestoreRevisionResponse{Rev: rev, Path: path, Restored: r.n}
			return nil
		}
	})
	if err != nil {
		return nil, err
	}
	if r.last > 0 { // something was written
		s.Log.InfoContext(ctx, "restored", "ns_id", nsID, "file_id", fileID, "rev", resp.GetRev(), "entries", resp.GetRestored())
		s.notify(ctx, nsID, r.last)
	}
	return resp, nil
}
