package metadata

import (
	"context"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/auth"
	"dropboxlike/internal/metrics"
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
	latest, _, err := journalBounds(ctx, q, nsID)
	return latest, err
}

// journalBounds returns the last allocated seq and the journal floor: a
// cursor below the floor may name revisions the worker has deleted
// (design.md §5.3).
func journalBounds(ctx context.Context, q querier, nsID int64) (latest, floor int64, err error) {
	var next int64
	err = q.QueryRow(ctx, `SELECT next_seq, journal_floor FROM namespaces WHERE ns_id = $1`, nsID).Scan(&next, &floor)
	return next - 1, floor, err
}

// propagationWindow: changes listed later than this are offline catch-up,
// not propagation delay (design.md §11.4).
const propagationWindow = 10 * time.Minute

// GetLatestCursor returns the namespace's latest journal seq.
func (s *Service) GetLatestCursor(ctx context.Context, req *dbxv1.GetLatestCursorRequest) (*dbxv1.GetLatestCursorResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.checkRole(ctx, p.UserID, req.GetNsId(), false); err != nil {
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
	if _, err := s.checkRole(ctx, p.UserID, nsID, false); err != nil {
		return nil, err
	}
	latest, floor, err := journalBounds(ctx, s.DB, nsID)
	if err != nil {
		return nil, err
	}
	if cursor > latest || cursor < floor {
		// A cursor from the future: the client's state belongs to another
		// timeline (e.g. a restored database). One below the floor may
		// replay revisions that expired. Either way, start over.
		return &dbxv1.ListChangesResponse{NewCursor: cursor, Reset_: true}, nil
	}

	rows, err := s.DB.Query(ctx, `
		SELECT j.seq, j.file_id, j.op, j.path, coalesce(j.old_path, ''), coalesce(j.rev, 0), coalesce(f.is_dir, false),
		       coalesce(r.size, 0), r.blocklist, r.block_sizes, r.content_hash, r.client_mtime,
		       CASE WHEN j.op = 'delete' THEN 0 ELSE coalesce(f.mount_ns_id, 0) END,
		       r.device_id, r.created_at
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
		var mtime, created *time.Time
		var device *uuid.UUID
		if err := rows.Scan(&c.Seq, &id, &c.Op, &c.Path, &c.OldPath, &c.Rev, &c.IsDir,
			&c.Size, &blocklist, &sizes, &c.ContentHash, &mtime, &c.MountNsId, &device, &created); err != nil {
			return nil, err
		}
		// Propagation: a revision written by another device, listed by
		// the entry that created it (not a later move or share).
		if created != nil && c.Rev == c.Seq && device != nil && *device != p.DeviceID {
			if age := time.Since(*created); age <= propagationWindow {
				metrics.Propagation.Observe(age.Seconds())
			} else {
				metrics.Catchup.Inc()
			}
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
