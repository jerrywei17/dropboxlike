package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/chunker"
	"dropboxlike/internal/dbxpath"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Stats counts what a transfer did.
type Stats struct {
	Folders      atomic.Int64 // created (upload) or ensured (download)
	Files        atomic.Int64 // committed (upload) or written (download)
	Unchanged    atomic.Int64 // already identical on the other side
	Bytes        atomic.Int64 // block bytes sent or received
	DedupBlocks  atomic.Int64 // blocks the server already had (upload)
	HashedBytes  atomic.Int64 // local bytes chunked
	mu           sync.Mutex
	FailedOrSkip []string // human-readable, one per problem
}

func (s *Stats) fail(rel string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.FailedOrSkip = append(s.FailedOrSkip, fmt.Sprintf("%s: %v", rel, err))
}

// Problems returns the failures and skipped entries.
func (s *Stats) Problems() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.FailedOrSkip...)
}

// Uploader pushes a local folder into a namespace (one-way, M1).
type Uploader struct {
	Meta     dbxv1.MetadataServiceClient
	HTTP     *http.Client
	NS       int64
	Parallel int // concurrent block uploads; default DefaultUploadParallel
	Stats    *Stats
}

const maxCommitRounds = 50

// ErrQuota means the namespace owner is out of quota; it stops a whole
// tree upload.
var ErrQuota = errors.New("quota exceeded")

// UploadTree uploads localRoot into remoteRoot, creating folders as needed.
// Files identical on the server are skipped; changed ones become new
// revisions of the same file. Per-file failures are collected in Stats and
// reported as one error at the end; other files still go through.
func (u *Uploader) UploadTree(ctx context.Context, localRoot, remoteRoot string) error {
	if u.Stats == nil {
		u.Stats = &Stats{}
	}
	par := u.Parallel
	if par <= 0 {
		par = DefaultUploadParallel
	}
	remoteRoot, err := dbxpath.Clean(remoteRoot)
	if err != nil {
		return err
	}
	if err := u.ensureFolders(ctx, remoteRoot); err != nil {
		return err
	}
	remote, err := listRemote(ctx, u.Meta, u.NS, remoteRoot)
	if err != nil {
		return err
	}
	entries, skipped, err := scanLocal(localRoot)
	if err != nil {
		return err
	}
	for _, s := range skipped {
		u.Stats.fail("", errors.New(s))
	}

	failedDirs := map[string]bool{} // rel paths whose subtree is skipped
	under := func(rel string) bool {
		for d := dbxpath.Parent("/" + rel); d != dbxpath.Root; d = dbxpath.Parent(d) {
			if failedDirs[d[1:]] {
				return true
			}
		}
		return false
	}
	join := func(rel string) string {
		p, _ := dbxpath.Join(remoteRoot, rel) // rel is already clean
		return p
	}

	// Folders first, parents before children.
	for _, e := range entries {
		if !e.isDir || under(e.rel) {
			continue
		}
		rp := join(e.rel)
		if r, ok := remote[dbxpath.Lower(rp)]; ok {
			if !r.GetIsDir() {
				failedDirs[e.rel] = true
				u.Stats.fail(e.rel, errors.New("a file with this name exists on the server"))
			}
			continue
		}
		resp, err := u.Meta.CreateFolder(ctx, &dbxv1.CreateFolderRequest{NsId: u.NS, Path: rp})
		if err != nil {
			failedDirs[e.rel] = true
			u.Stats.fail(e.rel, err)
			continue
		}
		if resp.GetCreated() {
			u.Stats.Folders.Add(1)
		}
	}

	// Files: a few at a time, sharing one pool of block-upload slots.
	slots := make(chan struct{}, par)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(par)
	for _, e := range entries {
		if e.isDir || under(e.rel) {
			continue
		}
		g.Go(func() error {
			err := u.uploadFile(gctx, e, join(e.rel), remote[dbxpath.Lower(join(e.rel))], slots)
			if errors.Is(err, ErrQuota) || ctx.Err() != nil {
				return err
			}
			if err != nil {
				u.Stats.fail(e.rel, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if n := len(u.Stats.Problems()); n > 0 {
		return fmt.Errorf("%d entries failed or were skipped", n)
	}
	return nil
}

// ensureFolders creates remoteRoot and its ancestors.
func (u *Uploader) ensureFolders(ctx context.Context, remoteRoot string) error {
	if remoteRoot == dbxpath.Root {
		return nil
	}
	if err := u.ensureFolders(ctx, dbxpath.Parent(remoteRoot)); err != nil {
		return err
	}
	resp, err := u.Meta.CreateFolder(ctx, &dbxv1.CreateFolderRequest{NsId: u.NS, Path: remoteRoot})
	if err != nil {
		return fmt.Errorf("create remote folder: %w", err)
	}
	if resp.GetCreated() {
		u.Stats.Folders.Add(1)
	}
	return nil
}

func (u *Uploader) uploadFile(ctx context.Context, e localEntry, remotePath string, existing *dbxv1.FileEntry, slots chan struct{}) error {
	if existing != nil && existing.GetIsDir() {
		return errors.New("a folder with this name exists on the server")
	}
	blocks, err := hashFile(e.abs)
	if err != nil {
		return err
	}
	u.Stats.HashedBytes.Add(e.info.Size())
	ch := contentHash(blocks)
	if existing != nil && bytes.Equal(existing.GetContentHash(), ch) {
		u.Stats.Unchanged.Add(1)
		return nil
	}

	var fileID string
	var parentRev int64
	if existing != nil {
		fileID, parentRev = existing.GetFileId(), existing.GetRev()
	}
	resp, err := u.commit(ctx, Hashed{Abs: e.abs, Info: e.info, Blocks: blocks}, remotePath, fileID, parentRev, slots)
	if err != nil {
		return err
	}
	if resp.GetStatus() == dbxv1.CommitFileResponse_CONFLICT {
		// The one-shot CLI keeps the local file and reports the conflict.
		return fmt.Errorf("conflict with the server version (rev %d), not uploaded", resp.GetLatestRev())
	}
	return nil
}

// Commit uploads one hashed file as remotePath: a new file when fileID is
// empty, otherwise a new revision of fileID based on parentRev. It returns
// the OK or CONFLICT response; QUOTA_EXCEEDED is ErrQuota, and a file that
// changed since it was hashed is ErrFileChanged.
func (u *Uploader) Commit(ctx context.Context, h Hashed, remotePath, fileID string, parentRev int64) (*dbxv1.CommitFileResponse, error) {
	if u.Stats == nil {
		u.Stats = &Stats{}
	}
	par := u.Parallel
	if par <= 0 {
		par = DefaultUploadParallel
	}
	return u.commit(ctx, h, remotePath, fileID, parentRev, make(chan struct{}, par))
}

func (u *Uploader) commit(ctx context.Context, h Hashed, remotePath, fileID string, parentRev int64, slots chan struct{}) (*dbxv1.CommitFileResponse, error) {
	req := &dbxv1.CommitFileRequest{
		NsId:              u.NS,
		Path:              remotePath,
		FileId:            fileID,
		ParentRev:         parentRev,
		Size:              h.Info.Size(),
		ClientMtimeUnixMs: h.Info.ModTime().UnixMilli(),
	}
	byHash := make(map[[32]byte]chunker.Block, len(h.Blocks))
	for _, b := range h.Blocks {
		req.Blocks = append(req.Blocks, &dbxv1.BlockRef{Hash: b.Hash[:], Size: b.Size})
		byHash[b.Hash] = b
	}

	f, err := os.Open(h.Abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	uploaded := 0
	for round := 0; round < maxCommitRounds; round++ {
		// Do not commit content that changed after it was hashed.
		if info, err := f.Stat(); err != nil {
			return nil, err
		} else if !sameStat(info, h.Info) {
			return nil, ErrFileChanged
		}
		resp, err := u.Meta.CommitFile(ctx, req)
		if status.Code(err) == codes.Aborted {
			continue
		}
		if err != nil {
			return nil, err
		}
		switch resp.GetStatus() {
		case dbxv1.CommitFileResponse_OK:
			u.Stats.Files.Add(1)
			u.Stats.DedupBlocks.Add(int64(len(byHash) - uploaded))
			return resp, nil
		case dbxv1.CommitFileResponse_CONFLICT:
			return resp, nil
		case dbxv1.CommitFileResponse_QUOTA_EXCEEDED:
			return nil, ErrQuota
		case dbxv1.CommitFileResponse_NEED_BLOCKS:
			n, err := u.uploadBlocks(ctx, f, byHash, resp.GetNeed(), slots)
			uploaded += n
			if err != nil && !errors.Is(err, errExpired) {
				return nil, err
			}
			// Commit again: either done, or the next batch of URLs.
		default:
			return nil, fmt.Errorf("unexpected commit status %v", resp.GetStatus())
		}
	}
	return nil, errors.New("gave up after too many commit rounds")
}

// uploadBlocks uploads the requested blocks, re-reading each from the file
// and checking it still has the hash we committed to.
func (u *Uploader) uploadBlocks(ctx context.Context, f *os.File, byHash map[[32]byte]chunker.Block, need []*dbxv1.BlockTransfer, slots chan struct{}) (int, error) {
	var done atomic.Int64
	g, gctx := errgroup.WithContext(ctx)
	for _, t := range need {
		var h [32]byte
		if copy(h[:], t.GetHash()) != 32 {
			return 0, errors.New("server asked for a malformed hash")
		}
		b, ok := byHash[h]
		if !ok {
			return 0, errors.New("server asked for a block that is not in this file")
		}
		select {
		case slots <- struct{}{}:
		case <-gctx.Done():
			return int(done.Load()), g.Wait()
		}
		g.Go(func() error {
			defer func() { <-slots }()
			data := make([]byte, b.Size)
			if _, err := f.ReadAt(data, b.Offset); err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if sha256.Sum256(data) != b.Hash {
				return ErrFileChanged
			}
			if err := putBlock(gctx, u.HTTP, t, data); err != nil {
				return err
			}
			done.Add(1)
			u.Stats.Bytes.Add(b.Size)
			return nil
		})
	}
	err := g.Wait()
	return int(done.Load()), err
}

// listRemote returns the entries under root keyed by path_lower. A missing
// root is an empty listing.
func listRemote(ctx context.Context, meta dbxv1.MetadataServiceClient, ns int64, root string) (map[string]*dbxv1.FileEntry, error) {
	out := map[string]*dbxv1.FileEntry{}
	stream, err := meta.ListFolder(ctx, &dbxv1.ListFolderRequest{NsId: ns, Path: root, Recursive: true})
	if err != nil {
		return nil, err
	}
	for {
		e, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if status.Code(err) == codes.NotFound {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out[dbxpath.Lower(e.GetPath())] = e
	}
}
