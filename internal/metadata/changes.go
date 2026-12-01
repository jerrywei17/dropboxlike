package metadata

import (
	"context"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/access"
	"dropboxlike/internal/auth"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// MaxChangesPerCall bounds a ListChanges page (design.md §6.6).
const MaxChangesPerCall = 1000

// Notifier is told the last journal seq of every committed write so that
// connected clients can be poked (design.md §6.1). It is a hint only:
// implementations log failures instead of returning them.
type Notifier interface {
	Changed(ctx context.Context, nsID, seq int64)
}

func (s *Service) notify(ctx context.Context, nsID, seq int64) {
	if s.Notify != nil && seq > 0 {
		s.Notify.Changed(context.WithoutCancel(ctx), nsID, seq)
	}
}

// latestSeq is the namespace's last allocated journal seq.
func latestSeq(ctx context.Context, q querier, nsID int64) (int64, error) {
	var next int64
	if err := q.QueryRow(ctx, `SELECT next_seq FROM namespaces WHERE ns_id = $1`, nsID).Scan(&next); err != nil {
		return 0, err
	}
	return next - 1, nil
}

// GetLatestCursor returns the namespace's latest journal seq.
func (s *Service) GetLatestCursor(ctx context.Context, req *dbxv1.GetLatestCursorRequest) (*dbxv1.GetLatestCursorResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := access.Check(ctx, s.DB, p.UserID, req.GetNsId(), false); err != nil {
		return nil, err
	}
	seq, err := latestSeq(ctx, s.DB, req.GetNsId())
	if err != nil {
		return nil, err
	}
	return &dbxv1.GetLatestCursorResponse{Cursor: seq}, nil
}

// ListChanges returns the journal after cursor. Each change is joined with
// the revision it names, so it carries the file's full state at that seq.
//
// The files row of an entry may be gone: moved into a shared namespace
// (ShareFolder) or a removed mount point, hence the LEFT JOIN.
//
// Writers hold the namespace row lock from seq allocation to commit, so a
// transaction with a higher seq cannot commit before one with a lower seq:
// a reader never sees seq n+1 without n.
// TODO(M5): reset when cursor is older than the journal compaction point.
func (s *Service) ListChanges(ctx context.Context, req *dbxv1.ListChangesRequest) (*dbxv1.ListChangesResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	nsID, cursor := req.GetNsId(), req.GetCursor()
	if cursor < 0 {
		return nil, status.Error(codes.InvalidArgument, "cursor must not be negative")
	}
	limit := int(req.GetLimit())
	if limit <= 0 || limit > MaxChangesPerCall {
		limit = MaxChangesPerCall
	}
	if _, err := access.Check(ctx, s.DB, p.UserID, nsID, false); err != nil {
		return nil, err
	}
	latest, err := latestSeq(ctx, s.DB, nsID)
	if err != nil {
		return nil, err
	}
	if cursor > latest {
		// A cursor from the future: the client's state belongs to another
		// timeline (e.g. a restored database). Start over.
		return &dbxv1.ListChangesResponse{NewCursor: cursor, Reset_: true}, nil
	}

	rows, err := s.DB.Query(ctx, `
		SELECT j.seq, j.file_id, j.op, j.path, coalesce(j.old_path, ''), coalesce(j.rev, 0), coalesce(f.is_dir, false),
		       coalesce(r.size, 0), r.blocklist, r.block_sizes, r.content_hash, r.client_mtime,
		       CASE WHEN j.op = 'delete' THEN 0 ELSE coalesce(f.mount_ns_id, 0) END
		FROM journal j
		LEFT JOIN files f ON f.ns_id = j.ns_id AND f.file_id = j.file_id
		LEFT JOIN file_revisions r
		       ON r.ns_id = j.ns_id AND r.file_id = j.file_id AND r.rev = j.rev AND j.op <> 'delete'
		WHERE j.ns_id = $1 AND j.seq > $2
		ORDER BY j.seq
		LIMIT $3`, nsID, cursor, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	resp := &dbxv1.ListChangesResponse{NewCursor: cursor}
	for rows.Next() {
		if len(resp.Changes) == limit {
			resp.HasMore = true
			break
		}
		var c dbxv1.Change
		var id uuid.UUID
		var blocklist [][]byte
		var sizes []int32
		var mtime *time.Time
		if err := rows.Scan(&c.Seq, &id, &c.Op, &c.Path, &c.OldPath, &c.Rev, &c.IsDir,
			&c.Size, &blocklist, &sizes, &c.ContentHash, &mtime, &c.MountNsId); err != nil {
			return nil, err
		}
		c.FileId = id.String()
		if len(blocklist) != len(sizes) {
			return nil, status.Error(codes.Internal, "revision has mismatched block sizes")
		}
		for i, h := range blocklist {
			c.Blocks = append(c.Blocks, &dbxv1.BlockRef{Hash: h, Size: int64(sizes[i])})
		}
		if mtime != nil {
			c.ClientMtimeUnixMs = mtime.UnixMilli()
		}
		resp.Changes = append(resp.Changes, &c)
		resp.NewCursor = c.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return resp, nil
}
