// Package metadata implements MetadataService: the file tree, revisions and
// journal. It is the only writer of metadata. See design.md §5 and §6.
//
// Every write locks the namespace row first, so writes to one namespace are
// serialized and journal seqs are gap-free per transaction.
package metadata

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/access"
	"dropboxlike/internal/auth"
	"dropboxlike/internal/blockstore"
	"dropboxlike/internal/chunker"
	"dropboxlike/internal/dbxpath"
	"dropboxlike/internal/metrics"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Service implements dbxv1.MetadataServiceServer.
type Service struct {
	dbxv1.UnimplementedMetadataServiceServer

	DB     *pgxpool.Pool
	Blocks *blockstore.Service
	Log    *slog.Logger
	// Notify is told about committed writes; nil disables notifications.
	Notify Notifier
	// Roles caches namespace roles; nil reads PostgreSQL every time.
	Roles *access.Roles
}

// checkRole is access.Check through the role cache.
func (s *Service) checkRole(ctx context.Context, userID, nsID int64, write bool) (access.Role, error) {
	if s.Roles != nil {
		return s.Roles.Check(ctx, userID, nsID, write)
	}
	return access.Check(ctx, s.DB, userID, nsID, write)
}

func cleanPath(p string, allowRoot bool) (string, error) {
	c, err := dbxpath.Clean(p)
	if err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	if c == dbxpath.Root && !allowRoot {
		return "", status.Error(codes.InvalidArgument, "path must not be the root")
	}
	return c, nil
}

func parseFileID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, status.Error(codes.InvalidArgument, "invalid file_id")
	}
	return id, nil
}

// ---------------------------------------------------------------- CommitFile

type commitKind int

const (
	commitProceed commitKind = iota // write a new revision
	commitNoop                      // same content already there
	commitConflict
)

type commitDecision struct {
	kind      commitKind
	existing  *fileRow // file being modified (proceed) or the match (noop)
	latestRev int64    // for conflicts
	path      string   // canonical path for a new file
}

// decideCommit applies the rules of design.md §6.4 to the current state.
// It runs once without locks to fail fast, and again inside the write
// transaction where its answer is authoritative.
func decideCommit(ctx context.Context, q querier, nsID int64, path string, fileID uuid.UUID, parentRev int64, contentHash []byte) (commitDecision, error) {
	if fileID != uuid.Nil {
		f, err := fileByID(ctx, q, nsID, fileID)
		if err != nil {
			return commitDecision{}, err
		}
		switch {
		case f == nil:
			return commitDecision{}, status.Error(codes.NotFound, "file not found")
		case f.IsDir:
			return commitDecision{}, status.Error(codes.InvalidArgument, "file_id is a folder")
		case f.Deleted:
			// Modify vs delete: the client re-commits as a new file.
			return commitDecision{kind: commitConflict}, nil
		case f.PathLower != dbxpath.Lower(path):
			return commitDecision{kind: commitConflict, latestRev: f.LatestRev}, nil
		case bytes.Equal(f.ContentHash, contentHash):
			return commitDecision{kind: commitNoop, existing: f}, nil
		case f.LatestRev != parentRev:
			return commitDecision{kind: commitConflict, latestRev: f.LatestRev}, nil
		}
		return commitDecision{kind: commitProceed, existing: f}, nil
	}

	if parentRev != 0 {
		return commitDecision{}, status.Error(codes.InvalidArgument, "parent_rev must be 0 for a new file")
	}
	f, err := liveByPath(ctx, q, nsID, path)
	if err != nil {
		return commitDecision{}, err
	}
	if f != nil {
		if !f.IsDir && bytes.Equal(f.ContentHash, contentHash) {
			// A retried new-file commit whose first response was lost.
			return commitDecision{kind: commitNoop, existing: f}, nil
		}
		return commitDecision{kind: commitConflict}, nil
	}
	canonical, err := placeUnderParent(ctx, q, nsID, path)
	if err != nil {
		return commitDecision{}, err
	}
	return commitDecision{kind: commitProceed, path: canonical}, nil
}

var errBlocksGone = errors.New("blocks disappeared before commit")

// CommitFile implements the two-phase upload of design.md §6.2.
func (s *Service) CommitFile(ctx context.Context, req *dbxv1.CommitFileRequest) (out *dbxv1.CommitFileResponse, err error) {
	var written int64 // the new revision, if one was written
	defer func() {
		if err != nil {
			return
		}
		result := strings.ToLower(out.GetStatus().String())
		if out.GetStatus() == dbxv1.CommitFileResponse_OK && written == 0 {
			result = "noop"
		}
		metrics.Commits.WithLabelValues(result).Inc()
	}()
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	path, err := cleanPath(req.GetPath(), false)
	if err != nil {
		return nil, err
	}
	var fileID uuid.UUID
	if req.GetFileId() != "" {
		if fileID, err = parseFileID(req.GetFileId()); err != nil {
			return nil, err
		}
	}
	refs := make([]blockstore.Ref, len(req.GetBlocks()))
	hashes := make([][]byte, len(req.GetBlocks()))
	sizes := make([]int32, len(req.GetBlocks()))
	for i, b := range req.GetBlocks() {
		refs[i] = blockstore.Ref{Hash: b.GetHash(), Size: b.GetSize()}
		hashes[i] = b.GetHash()
		sizes[i] = int32(b.GetSize())
	}
	if err := blockstore.ValidateRefs(refs, req.GetSize()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	contentHash := chunker.ContentHash(hashes)
	nsID := req.GetNsId()
	if _, err := s.checkRole(ctx, p.UserID, nsID, true); err != nil {
		return nil, err
	}

	// Phase 1 (no locks): answer conflicts and no-ops before any upload,
	// then make sure every block exists.
	d, err := decideCommit(ctx, s.DB, nsID, path, fileID, req.GetParentRev(), contentHash)
	if err != nil {
		return nil, err
	}
	if resp := s.earlyAnswer(d); resp != nil {
		return resp, nil
	}
	owner, err := namespaceOwner(ctx, s.DB, nsID)
	if err != nil {
		return nil, err
	}
	if ok, err := quotaAllows(ctx, s.DB, owner, req.GetSize()-sizeOf(d.existing)); err != nil {
		return nil, err
	} else if !ok {
		return &dbxv1.CommitFileResponse{Status: dbxv1.CommitFileResponse_QUOTA_EXCEEDED}, nil
	}
	distinct := blockstore.Distinct(refs)
	missing, err := s.Blocks.Missing(ctx, p.UserID, distinct)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		need, err := s.Blocks.PresignUploads(ctx, p.UserID, missing)
		if err != nil {
			return nil, err
		}
		return &dbxv1.CommitFileResponse{Status: dbxv1.CommitFileResponse_NEED_BLOCKS, Need: need}, nil
	}

	// Phase 2: write the revision.
	var resp *dbxv1.CommitFileResponse
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		owner, err := lockNamespace(ctx, tx, nsID)
		if err != nil {
			return err
		}
		d, err := decideCommit(ctx, tx, nsID, path, fileID, req.GetParentRev(), contentHash)
		if err != nil {
			return err
		}
		if resp = s.earlyAnswer(d); resp != nil {
			return nil
		}
		if ok, err := chargeQuota(ctx, tx, owner, req.GetSize()-sizeOf(d.existing)); err != nil {
			return err
		} else if !ok {
			resp = &dbxv1.CommitFileResponse{Status: dbxv1.CommitFileResponse_QUOTA_EXCEEDED}
			return nil
		}

		// Commit only references blocks that exist (design.md principle 3);
		// this also revives gc_candidate blocks (§10.3).
		if len(distinct) > 0 {
			dh := make([][]byte, len(distinct))
			for i, r := range distinct {
				dh[i] = r.Hash
			}
			if err := s.Blocks.VerifyAtRisk(ctx, tx, p.UserID, dh); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
				UPDATE blocks SET refcount = refcount + 1, state = 'committed', zero_since = NULL
				WHERE user_id = $1 AND hash = ANY($2)`, p.UserID, dh)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != int64(len(distinct)) {
				return errBlocksGone
			}
		}

		seq, err := nextSeq(ctx, tx, nsID)
		if err != nil {
			return err
		}
		op := "modify"
		var id uuid.UUID
		var entryPath string
		if d.existing == nil {
			op, id, entryPath = "add", uuid.New(), d.path
			_, err = tx.Exec(ctx, `
				INSERT INTO files (ns_id, file_id, path, path_lower, is_dir, latest_rev)
				VALUES ($1, $2, $3, $4, false, $5)`, nsID, id, entryPath, dbxpath.Lower(entryPath), seq)
		} else {
			id, entryPath = d.existing.FileID, d.existing.Path
			_, err = tx.Exec(ctx, `UPDATE files SET latest_rev = $3 WHERE ns_id = $1 AND file_id = $2`, nsID, id, seq)
		}
		if err != nil {
			return err
		}
		if hashes == nil {
			hashes, sizes = [][]byte{}, []int32{}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO file_revisions (ns_id, file_id, rev, size, content_hash, blocklist, block_sizes,
			                            block_owner_id, client_mtime, device_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			nsID, id, seq, req.GetSize(), contentHash, hashes, sizes,
			p.UserID, mtimeOrNil(req.GetClientMtimeUnixMs()), p.DeviceID); err != nil {
			return err
		}
		if err := appendJournal(ctx, tx, nsID, seq, journalEntry{FileID: id, Op: op, Path: entryPath, Rev: &seq}); err != nil {
			return err
		}
		resp = &dbxv1.CommitFileResponse{Status: dbxv1.CommitFileResponse_OK, Rev: seq, FileId: id.String()}
		written = seq
		s.Log.InfoContext(ctx, "file committed", "ns_id", nsID, "file_id", id, "rev", seq, "op", op, "blocks", len(refs))
		return nil
	})
	if errors.Is(err, errBlocksGone) || errors.Is(err, blockstore.ErrBlocksGone) {
		// Rare race with GC: the next commit gets NEED_BLOCKS.
		return nil, status.Error(codes.Aborted, "blocks changed during commit, retry")
	}
	if err != nil {
		return nil, err
	}
	s.notify(ctx, nsID, written)
	return resp, nil
}

func sizeOf(f *fileRow) int64 {
	if f == nil {
		return 0
	}
	return f.Size
}

// earlyAnswer returns the response for decisions that write nothing.
func (s *Service) earlyAnswer(d commitDecision) *dbxv1.CommitFileResponse {
	switch d.kind {
	case commitNoop:
		return &dbxv1.CommitFileResponse{Status: dbxv1.CommitFileResponse_OK, Rev: d.existing.LatestRev, FileId: d.existing.FileID.String()}
	case commitConflict:
		return &dbxv1.CommitFileResponse{Status: dbxv1.CommitFileResponse_CONFLICT, LatestRev: d.latestRev}
	}
	return nil
}

// -------------------------------------------------------------- CreateFolder

// CreateFolder creates a folder whose parent exists; an existing folder at
// the path is returned unchanged.
func (s *Service) CreateFolder(ctx context.Context, req *dbxv1.CreateFolderRequest) (*dbxv1.CreateFolderResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	path, err := cleanPath(req.GetPath(), false)
	if err != nil {
		return nil, err
	}
	nsID := req.GetNsId()
	if _, err := s.checkRole(ctx, p.UserID, nsID, true); err != nil {
		return nil, err
	}
	var resp *dbxv1.CreateFolderResponse
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := lockNamespace(ctx, tx, nsID); err != nil {
			return err
		}
		f, err := liveByPath(ctx, tx, nsID, path)
		if err != nil {
			return err
		}
		if f != nil {
			if !f.IsDir {
				return status.Error(codes.AlreadyExists, "a file exists at this path")
			}
			if f.MountNS != 0 {
				return status.Error(codes.AlreadyExists, "a shared folder is mounted at this path")
			}
			resp = &dbxv1.CreateFolderResponse{FileId: f.FileID.String(), Rev: f.LatestRev}
			return nil
		}
		canonical, err := placeUnderParent(ctx, tx, nsID, path)
		if err != nil {
			return err
		}
		seq, err := nextSeq(ctx, tx, nsID)
		if err != nil {
			return err
		}
		id := uuid.New()
		if _, err := tx.Exec(ctx, `
			INSERT INTO files (ns_id, file_id, path, path_lower, is_dir, latest_rev)
			VALUES ($1, $2, $3, $4, true, $5)`, nsID, id, canonical, dbxpath.Lower(canonical), seq); err != nil {
			return err
		}
		if err := appendJournal(ctx, tx, nsID, seq, journalEntry{FileID: id, Op: "add", Path: canonical, Rev: &seq}); err != nil {
			return err
		}
		resp = &dbxv1.CreateFolderResponse{FileId: id.String(), Rev: seq, Created: true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if resp.Created {
		s.notify(ctx, nsID, resp.Rev)
	}
	return resp, nil
}

// ---------------------------------------------------------------- ListFolder

// ListFolder streams the live entries under a folder in byte order of
// path_lower, so parents always come before their children.
func (s *Service) ListFolder(req *dbxv1.ListFolderRequest, stream grpc.ServerStreamingServer[dbxv1.FileEntry]) error {
	ctx := stream.Context()
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return err
	}
	path, err := cleanPath(req.GetPath(), true)
	if err != nil {
		return err
	}
	nsID := req.GetNsId()
	if _, err := s.checkRole(ctx, p.UserID, nsID, false); err != nil {
		return err
	}
	dirLower := dbxpath.Root
	if path != dbxpath.Root {
		f, err := liveByPath(ctx, s.DB, nsID, path)
		if err != nil {
			return err
		}
		if f == nil {
			return status.Error(codes.NotFound, "folder not found")
		}
		if !f.IsDir {
			return status.Error(codes.InvalidArgument, "not a folder")
		}
		dirLower = f.PathLower
	}
	lo, hi := dbxpath.SubtreeRange(dirLower)

	rows, err := s.DB.Query(ctx, `
		SELECT f.file_id, f.path, f.is_dir, coalesce(f.latest_rev, 0),
		       coalesce(r.size, 0), r.blocklist, r.block_sizes, r.content_hash, r.client_mtime,
		       coalesce(f.mount_ns_id, 0)
		FROM files f
		LEFT JOIN file_revisions r ON r.ns_id = f.ns_id AND r.file_id = f.file_id AND r.rev = f.latest_rev
		WHERE f.ns_id = $1 AND NOT f.is_deleted
		  AND f.path_lower COLLATE "C" >= $2 AND f.path_lower COLLATE "C" < $3
		  AND ($4 OR strpos(substr(f.path_lower, length($2) + 1), '/') = 0)
		ORDER BY f.path_lower COLLATE "C"`, nsID, lo, hi, req.GetRecursive())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e dbxv1.FileEntry
		var id uuid.UUID
		var blocklist [][]byte
		var sizes []int32
		var mtime *time.Time
		if err := rows.Scan(&id, &e.Path, &e.IsDir, &e.Rev, &e.Size, &blocklist, &sizes, &e.ContentHash, &mtime, &e.MountNsId); err != nil {
			return err
		}
		e.FileId = id.String()
		if len(blocklist) != len(sizes) {
			return status.Error(codes.Internal, "revision has mismatched block sizes")
		}
		for i, h := range blocklist {
			e.Blocks = append(e.Blocks, &dbxv1.BlockRef{Hash: h, Size: int64(sizes[i])})
		}
		if mtime != nil {
			e.ClientMtimeUnixMs = mtime.UnixMilli()
		}
		if err := stream.Send(&e); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ------------------------------------------------------------------ MoveFile

// MoveFile renames or moves a file or folder within a namespace (§6.5).
func (s *Service) MoveFile(ctx context.Context, req *dbxv1.MoveFileRequest) (*dbxv1.MoveFileResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	newPath, err := cleanPath(req.GetNewPath(), false)
	if err != nil {
		return nil, err
	}
	fileID, err := parseFileID(req.GetFileId())
	if err != nil {
		return nil, err
	}
	nsID := req.GetNsId()
	if _, err := s.checkRole(ctx, p.UserID, nsID, true); err != nil {
		return nil, err
	}
	conflict := func(latest int64) *dbxv1.MoveFileResponse {
		return &dbxv1.MoveFileResponse{Status: dbxv1.MoveFileResponse_CONFLICT, LatestRev: latest}
	}

	var resp *dbxv1.MoveFileResponse
	var lastSeq int64
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := lockNamespace(ctx, tx, nsID); err != nil {
			return err
		}
		f, err := fileByID(ctx, tx, nsID, fileID)
		if err != nil {
			return err
		}
		if f == nil {
			return status.Error(codes.NotFound, "file not found")
		}
		if f.Deleted {
			resp = conflict(0)
			return nil
		}
		if f.LatestRev != req.GetParentRev() {
			resp = conflict(f.LatestRev)
			return nil
		}
		newLower := dbxpath.Lower(newPath)
		if newPath == f.Path {
			resp = &dbxv1.MoveFileResponse{Rev: f.LatestRev}
			return nil
		}
		if f.IsDir && newLower != f.PathLower && dbxpath.IsWithin(newLower, f.PathLower) {
			return status.Error(codes.InvalidArgument, "cannot move a folder into itself")
		}
		if t, err := liveByPath(ctx, tx, nsID, newPath); err != nil {
			return err
		} else if t != nil && t.FileID != f.FileID {
			// The path is taken; latest_rev equal to parent_rev tells the
			// client its revision was fine.
			resp = conflict(f.LatestRev)
			return nil
		}
		newPath, err := placeUnderParent(ctx, tx, nsID, newPath)
		if err != nil {
			return err
		}
		newLower = dbxpath.Lower(newPath)

		seq, err := nextSeq(ctx, tx, nsID)
		if err != nil {
			return err
		}
		var moved int
		if !f.IsDir {
			// Keep latest_rev pointing at a revision: copy the content
			// under the new rev, so parent_rev also guards moves.
			if err := copyRevision(ctx, tx, nsID, f.FileID, f.LatestRev, seq, p.DeviceID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE files SET path = $3, path_lower = $4, latest_rev = $5
			WHERE ns_id = $1 AND file_id = $2`, nsID, f.FileID, newPath, newLower, seq); err != nil {
			return err
		}
		old := f.Path
		if err := appendJournal(ctx, tx, nsID, seq, journalEntry{FileID: f.FileID, Op: "move", Path: newPath, OldPath: &old, Rev: &seq}); err != nil {
			return err
		}
		moved, lastSeq = 1, seq
		if f.IsDir {
			n, last, err := moveDescendants(ctx, tx, nsID, f, newPath)
			if err != nil {
				return err
			}
			moved += n
			lastSeq = max(lastSeq, last)
		}
		resp = &dbxv1.MoveFileResponse{Rev: seq}
		s.Log.InfoContext(ctx, "file moved", "ns_id", nsID, "file_id", f.FileID, "rev", seq, "entries", moved)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.notify(ctx, nsID, lastSeq)
	return resp, nil
}

func copyRevision(ctx context.Context, tx pgx.Tx, nsID int64, fileID uuid.UUID, from, to int64, device uuid.UUID) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO file_revisions (ns_id, file_id, rev, size, content_hash, blocklist, block_sizes,
		                            block_owner_id, client_mtime, device_id)
		SELECT ns_id, file_id, $4, size, content_hash, blocklist, block_sizes, block_owner_id, client_mtime, $5
		FROM file_revisions WHERE ns_id = $1 AND file_id = $2 AND rev = $3`, nsID, fileID, from, to, device); err != nil {
		return err
	}
	// The new revision references the same blocks.
	_, err := tx.Exec(ctx, `
		UPDATE blocks b SET refcount = refcount + 1, state = 'committed', zero_since = NULL
		FROM (SELECT DISTINCT r.block_owner_id, h
		      FROM file_revisions r, unnest(r.blocklist) AS h
		      WHERE r.ns_id = $1 AND r.file_id = $2 AND r.rev = $3) x
		WHERE b.user_id = x.block_owner_id AND b.hash = x.h`, nsID, fileID, to)
	return err
}

// moveDescendants rewrites the paths under a moved folder; each gets its own
// journal entry (design.md §6.5) and keeps its rev.
// TODO: folders with more than 100k entries become an async job (§6.5, R7).
func moveDescendants(ctx context.Context, tx pgx.Tx, nsID int64, dir *fileRow, newDir string) (n int, lastSeq int64, err error) {
	lo, hi := dbxpath.SubtreeRange(dir.PathLower)
	rows, err := tx.Query(ctx, `
		SELECT file_id, path, coalesce(latest_rev, 0) FROM files
		WHERE ns_id = $1 AND NOT is_deleted
		  AND path_lower COLLATE "C" >= $2 AND path_lower COLLATE "C" < $3
		ORDER BY path_lower COLLATE "C"`, nsID, lo, hi)
	if err != nil {
		return 0, 0, err
	}
	type child struct {
		id   uuid.UUID
		path string
		rev  int64
	}
	children, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (child, error) {
		var c child
		return c, r.Scan(&c.id, &c.path, &c.rev)
	})
	if err != nil {
		return 0, 0, err
	}
	for _, c := range children {
		if !dbxpath.IsWithin(c.path, dir.Path) {
			return 0, 0, status.Error(codes.Internal, "subtree path prefix mismatch")
		}
		np := newDir + c.path[len(dir.Path):]
		seq, err := nextSeq(ctx, tx, nsID)
		if err != nil {
			return 0, 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE files SET path = $3, path_lower = $4 WHERE ns_id = $1 AND file_id = $2`,
			nsID, c.id, np, dbxpath.Lower(np)); err != nil {
			return 0, 0, err
		}
		lastSeq = seq
		old, rev := c.path, c.rev
		if err := appendJournal(ctx, tx, nsID, seq, journalEntry{FileID: c.id, Op: "move", Path: np, OldPath: &old, Rev: &rev}); err != nil {
			return 0, 0, err
		}
	}
	return len(children), lastSeq, nil
}

// ---------------------------------------------------------------- DeleteFile

// DeleteFile deletes a file, or a folder and everything under it. Revisions
// are kept for restore; only the live entries go away.
func (s *Service) DeleteFile(ctx context.Context, req *dbxv1.DeleteFileRequest) (*dbxv1.DeleteFileResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	fileID, err := parseFileID(req.GetFileId())
	if err != nil {
		return nil, err
	}
	nsID := req.GetNsId()
	if _, err := s.checkRole(ctx, p.UserID, nsID, true); err != nil {
		return nil, err
	}
	var resp *dbxv1.DeleteFileResponse
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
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
		if f.LatestRev != req.GetParentRev() {
			resp = &dbxv1.DeleteFileResponse{Status: dbxv1.DeleteFileResponse_CONFLICT, LatestRev: f.LatestRev}
			return nil
		}
		if f.Deleted {
			resp = &dbxv1.DeleteFileResponse{} // already deleted: idempotent
			return nil
		}

		type victim struct {
			id   uuid.UUID
			path string
			size int64
			rev  int64
		}
		victims := []victim{{f.FileID, f.Path, f.Size, f.LatestRev}}
		if f.IsDir {
			lo, hi := dbxpath.SubtreeRange(f.PathLower)
			rows, err := tx.Query(ctx, `
				SELECT f.file_id, f.path, coalesce(r.size, 0), coalesce(f.latest_rev, 0)
				FROM files f
				LEFT JOIN file_revisions r ON r.ns_id = f.ns_id AND r.file_id = f.file_id AND r.rev = f.latest_rev
				WHERE f.ns_id = $1 AND NOT f.is_deleted
				  AND f.path_lower COLLATE "C" >= $2 AND f.path_lower COLLATE "C" < $3
				ORDER BY f.path_lower COLLATE "C" DESC`, nsID, lo, hi)
			if err != nil {
				return err
			}
			children, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (victim, error) {
				var v victim
				return v, r.Scan(&v.id, &v.path, &v.size, &v.rev)
			})
			if err != nil {
				return err
			}
			if c := req.GetCursor(); c > 0 {
				for _, v := range children {
					if v.rev > c {
						// Written after the caller looked: not theirs to delete.
						resp = &dbxv1.DeleteFileResponse{Status: dbxv1.DeleteFileResponse_CONFLICT, LatestRev: f.LatestRev}
						return nil
					}
				}
			}
			// Children first, deepest first (design.md §7.2).
			victims = append(children, victims...)
		}

		var freed, seq int64
		ids := make([]uuid.UUID, len(victims))
		for i, v := range victims {
			if seq, err = nextSeq(ctx, tx, nsID); err != nil {
				return err
			}
			if err := appendJournal(ctx, tx, nsID, seq, journalEntry{FileID: v.id, Op: "delete", Path: v.path}); err != nil {
				return err
			}
			ids[i] = v.id
			freed += v.size
		}
		// The top entry comes last, so seq is its journal seq: the batch
		// id that restores the folder with its contents (design.md §6.7).
		if _, err := tx.Exec(ctx, `
			UPDATE files SET is_deleted = true, deleted_at = now(), deleted_seq = $3
			WHERE ns_id = $1 AND file_id = ANY($2)`, nsID, ids, seq); err != nil {
			return err
		}
		// Mount points never go to the trash: deleting one unmounts the
		// namespace (design.md §8.1); Mount brings it back.
		if _, err := tx.Exec(ctx, `
			DELETE FROM files WHERE ns_id = $1 AND file_id = ANY($2) AND mount_ns_id IS NOT NULL`, nsID, ids); err != nil {
			return err
		}
		if _, err := chargeQuota(ctx, tx, owner, -freed); err != nil {
			return err
		}
		resp = &dbxv1.DeleteFileResponse{Seq: seq}
		s.Log.InfoContext(ctx, "file deleted", "ns_id", nsID, "file_id", f.FileID, "seq", seq, "entries", len(victims))
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.notify(ctx, nsID, resp.Seq)
	return resp, nil
}
