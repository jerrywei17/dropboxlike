// Package blockstore is the Block Service: it decides which blocks a user
// still has to upload, signs upload and download URLs, and checks download
// access per revision. See design.md §4.2, §6.2, §6.3 and §9.
//
// Blocks are stored as raw content (design.md §4.3), and every presigned PUT
// binds x-amz-checksum-sha256 to the block hash, so an object that exists is
// known to match its hash without the server reading it.
package blockstore

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/access"
	"dropboxlike/internal/auth"
	"dropboxlike/internal/blobstore"
	"dropboxlike/internal/chunker"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

const (
	// URLTTL is the lifetime of presigned URLs (design.md §6.2). GCS
	// accepts header-signed PUTs only within 15 minutes of signing
	// (gcs.MaxPutTTL), so this cannot grow.
	URLTTL = 15 * time.Minute
	// MaxURLsPerCall bounds NEED_BLOCKS and GetBlockURLs responses.
	MaxURLsPerCall = 1000
	statParallel   = 32
	// signParallel bounds concurrent signing: on GCS every signature is an
	// IAM signBlob call, so signing a full batch one by one would take tens
	// of seconds.
	signParallel = 32
)

// Key is the object key of a user's block: blocks/{user_id}/{hash[0:2]}/{hash}.
func Key(userID int64, hash []byte) string {
	h := hex.EncodeToString(hash)
	return "blocks/" + strconv.FormatInt(userID, 10) + "/" + h[:2] + "/" + h
}

// Ref is a block reference in a blocklist.
type Ref struct {
	Hash []byte
	Size int64
}

// ValidateRefs checks hash and size of every block and that the sizes add
// up to fileSize. The same hash must always have the same size.
func ValidateRefs(refs []Ref, fileSize int64) error {
	var total int64
	sizes := make(map[string]int64, len(refs))
	for i, r := range refs {
		if len(r.Hash) != 32 {
			return fmt.Errorf("block %d: hash must be 32 bytes", i)
		}
		if r.Size < 1 || r.Size > chunker.MaxSize {
			return fmt.Errorf("block %d: size %d out of range", i, r.Size)
		}
		if s, ok := sizes[string(r.Hash)]; ok && s != r.Size {
			return fmt.Errorf("block %d: same hash with different sizes", i)
		}
		sizes[string(r.Hash)] = r.Size
		total += r.Size
	}
	if total != fileSize {
		return fmt.Errorf("block sizes add up to %d, file size is %d", total, fileSize)
	}
	return nil
}

// Distinct returns refs without repeated hashes, in first-seen order.
func Distinct(refs []Ref) []Ref {
	seen := make(map[string]bool, len(refs))
	out := make([]Ref, 0, len(refs))
	for _, r := range refs {
		if !seen[string(r.Hash)] {
			seen[string(r.Hash)] = true
			out = append(out, r)
		}
	}
	return out
}

// Service implements the Block Service and dbxv1.BlockServiceServer.
type Service struct {
	dbxv1.UnimplementedBlockServiceServer

	DB    *pgxpool.Pool
	Blobs blobstore.BlobStore
	Log   *slog.Logger
	// Roles caches namespace roles; nil reads PostgreSQL every time.
	Roles *access.Roles
}

func (s *Service) checkRole(ctx context.Context, userID, nsID int64, write bool) (access.Role, error) {
	if s.Roles != nil {
		return s.Roles.Check(ctx, userID, nsID, write)
	}
	return access.Check(ctx, s.DB, userID, nsID, write)
}

// Missing returns the blocks of refs that userID does not have yet. Blocks
// that were uploaded since the last call are found with Stat and recorded
// as pending. refs must be distinct and validated.
func (s *Service) Missing(ctx context.Context, userID int64, refs []Ref) ([]Ref, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	hashes := make([][]byte, len(refs))
	for i, r := range refs {
		hashes[i] = r.Hash
	}
	known := make(map[string]int64, len(refs))
	atRisk := map[string]bool{}
	rows, err := s.DB.Query(ctx, `SELECT hash, size, `+atRiskExpr+` FROM blocks WHERE user_id = $1 AND hash = ANY($2)`, userID, hashes)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var h []byte
		var size int64
		var risk bool
		if err := rows.Scan(&h, &size, &risk); err != nil {
			return nil, err
		}
		known[string(h)] = size
		atRisk[string(h)] = risk
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Rows GC may be deleting are checked like unknown ones: if a GC run
	// died after deleting the object, the row is still there.
	var unknown []Ref
	for _, r := range refs {
		size, ok := known[string(r.Hash)]
		if ok && size != r.Size {
			return nil, status.Error(codes.InvalidArgument, "block size does not match the stored block")
		}
		if !ok || atRisk[string(r.Hash)] {
			unknown = append(unknown, r)
		}
	}

	// Stat the rest; the client may have uploaded them since NEED_BLOCKS.
	present := make([]bool, len(unknown))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(statParallel)
	for i, r := range unknown {
		g.Go(func() error {
			info, err := s.Blobs.Stat(gctx, Key(userID, r.Hash))
			if errors.Is(err, blobstore.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			// The presigned PUT binds the size, so a mismatch means the
			// object predates that rule; treat it as missing and overwrite.
			present[i] = info.Size == r.Size
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("blockstore: stat: %w", err)
	}

	var missing []Ref
	batch := &pgx.Batch{}
	for i, r := range unknown {
		if !present[i] {
			missing = append(missing, r)
			continue
		}
		batch.Queue(`
			INSERT INTO blocks (user_id, hash, size, stored_size, state, zero_since)
			VALUES ($1, $2, $3, $3, 'pending', now()) ON CONFLICT DO NOTHING`, userID, r.Hash, r.Size)
	}
	if batch.Len() > 0 {
		if err := s.DB.SendBatch(ctx, batch).Close(); err != nil {
			return nil, err
		}
	}
	return missing, nil
}

// atRiskExpr is true for blocks rows that GC may delete soon (design.md
// §10.3): unreferenced candidates, and pending blocks close to the end of
// their grace period. The hour of margin covers clock skew with the worker.
const atRiskExpr = `(state = 'gc_candidate' OR (state = 'pending' AND zero_since < now() - interval '23 hours'))`

// ErrBlocksGone is returned by VerifyAtRisk when a block's object is gone.
var ErrBlocksGone = errors.New("blockstore: blocks disappeared before commit")

// VerifyAtRisk locks the at-risk blocks rows among hashes (GC deletes an
// object while holding its row lock) and checks their objects still exist.
// Call it in the commit transaction before referencing the blocks, so a
// commit never references a block whose object a GC run deleted, even one
// that died before deleting the row.
func (s *Service) VerifyAtRisk(ctx context.Context, tx pgx.Tx, userID int64, hashes [][]byte) error {
	if len(hashes) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
		SELECT hash, size FROM blocks
		WHERE user_id = $1 AND hash = ANY($2) AND `+atRiskExpr+`
		ORDER BY hash
		FOR UPDATE`, userID, hashes)
	if err != nil {
		return err
	}
	type row struct {
		hash []byte
		size int64
	}
	risky, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.hash, &x.size)
	})
	if err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(statParallel)
	for _, x := range risky {
		g.Go(func() error {
			info, err := s.Blobs.Stat(gctx, Key(userID, x.hash))
			if errors.Is(err, blobstore.ErrNotFound) || err == nil && info.Size != x.size {
				return ErrBlocksGone
			}
			return err
		})
	}
	return g.Wait()
}

// PresignUploads signs PUT requests for up to MaxURLsPerCall blocks.
func (s *Service) PresignUploads(ctx context.Context, userID int64, refs []Ref) ([]*dbxv1.BlockTransfer, error) {
	if len(refs) > MaxURLsPerCall {
		refs = refs[:MaxURLsPerCall]
	}
	out := make([]*dbxv1.BlockTransfer, len(refs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(signParallel)
	for i, r := range refs {
		g.Go(func() error {
			req, err := s.Blobs.PresignPut(gctx, Key(userID, r.Hash), r.Size, r.Hash, URLTTL)
			if err != nil {
				return err
			}
			out[i] = transfer(r.Hash, req)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

func transfer(hash []byte, req blobstore.PresignedRequest) *dbxv1.BlockTransfer {
	h := make(map[string]string, len(req.Header))
	for k := range req.Header {
		h[k] = req.Header.Get(k)
	}
	return &dbxv1.BlockTransfer{Hash: hash, Method: req.Method, Url: req.URL, Headers: h}
}

// GetBlockURLs signs download URLs for blocks of one revision. The caller
// must be able to read the namespace and every hash must be in that
// revision's blocklist; the key uses the revision's block_owner_id, never
// the caller's id (design.md §9).
func (s *Service) GetBlockURLs(ctx context.Context, req *dbxv1.GetBlockURLsRequest) (*dbxv1.GetBlockURLsResponse, error) {
	p, err := auth.MustFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if len(req.GetHashes()) == 0 || len(req.GetHashes()) > MaxURLsPerCall {
		return nil, status.Errorf(codes.InvalidArgument, "request 1 to %d hashes", MaxURLsPerCall)
	}
	fileID, err := uuid.Parse(req.GetFileId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid file_id")
	}
	if _, err := s.checkRole(ctx, p.UserID, req.GetNsId(), false); err != nil {
		return nil, err
	}

	var owner int64
	var blocklist [][]byte
	err = s.DB.QueryRow(ctx, `
		SELECT block_owner_id, blocklist FROM file_revisions
		WHERE ns_id = $1 AND file_id = $2 AND rev = $3`, req.GetNsId(), fileID, req.GetRev()).Scan(&owner, &blocklist)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "revision not found")
	}
	if err != nil {
		return nil, err
	}
	inRev := make(map[string]bool, len(blocklist))
	for _, h := range blocklist {
		inRev[string(h)] = true
	}

	for _, h := range req.GetHashes() {
		if !inRev[string(h)] {
			return nil, status.Error(codes.PermissionDenied, "block is not part of this revision")
		}
	}
	out := make([]*dbxv1.BlockTransfer, len(req.GetHashes()))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(signParallel)
	for i, h := range req.GetHashes() {
		g.Go(func() error {
			pr, err := s.Blobs.PresignGet(gctx, Key(owner, h), URLTTL)
			if err != nil {
				return err
			}
			out[i] = transfer(bytes.Clone(h), pr)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return &dbxv1.GetBlockURLsResponse{Blocks: out}, nil
}
