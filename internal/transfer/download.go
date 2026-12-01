package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sync/errgroup"

	"dropboxlike/internal/blockstore"
	"dropboxlike/internal/dbxpath"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Downloader copies a server folder to the local disk (one-way, M1).
type Downloader struct {
	Meta     dbxv1.MetadataServiceClient
	Blocks   dbxv1.BlockServiceClient
	HTTP     *http.Client
	NS       int64
	Parallel int // concurrent block downloads; default DefaultDownloadParallel
	Stats    *Stats
}

// DownloadTree writes every entry under remoteRoot into localRoot. Each
// file is assembled in localRoot/.sync-tmp, verified block by block, and
// renamed into place atomically. Existing local files are never
// overwritten: identical ones are skipped, different ones are reported.
func (d *Downloader) DownloadTree(ctx context.Context, remoteRoot, localRoot string) error {
	if d.Stats == nil {
		d.Stats = &Stats{}
	}
	par := d.parallel()
	remoteRoot, err := dbxpath.Clean(remoteRoot)
	if err != nil {
		return err
	}
	stream, err := d.Meta.ListFolder(ctx, &dbxv1.ListFolderRequest{NsId: d.NS, Path: remoteRoot, Recursive: true})
	if err != nil {
		return err
	}
	var entries []*dbxv1.FileEntry
	for {
		e, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		entries = append(entries, e)
	}

	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(localRoot, TmpDir)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	defer os.Remove(tmp) // only succeeds when empty

	// Folders first; the listing is sorted so parents come first.
	for _, e := range entries {
		if !e.GetIsDir() {
			continue
		}
		p, err := localPath(localRoot, remoteRoot, e.GetPath())
		if err != nil {
			d.Stats.fail(e.GetPath(), err)
			continue
		}
		if err := os.MkdirAll(p, 0o755); err != nil {
			d.Stats.fail(e.GetPath(), err)
			continue
		}
		d.Stats.Folders.Add(1)
	}

	slots := make(chan struct{}, par)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(par/2, 1))
	for _, e := range entries {
		if e.GetIsDir() {
			continue
		}
		g.Go(func() error {
			if err := d.downloadFile(gctx, e, remoteRoot, localRoot, tmp, slots); err != nil {
				if ctx.Err() != nil {
					return err
				}
				d.Stats.fail(e.GetPath(), err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if n := len(d.Stats.Problems()); n > 0 {
		return fmt.Errorf("%d entries failed or were skipped", n)
	}
	return nil
}

func (d *Downloader) downloadFile(ctx context.Context, e *dbxv1.FileEntry, remoteRoot, localRoot, tmpDir string, slots chan struct{}) error {
	target, err := localPath(localRoot, remoteRoot, e.GetPath())
	if err != nil {
		return err
	}
	if same, err := matchesLocal(target, e); err != nil {
		return err
	} else if same {
		d.Stats.Unchanged.Add(1)
		return nil
	}

	tmpName, err := d.fetchFile(ctx, e, tmpDir, slots)
	if err != nil {
		return err
	}
	defer os.Remove(tmpName) // no-op after the rename
	// Re-check right before the rename: a local file that appeared or
	// changed meanwhile must not be replaced (design.md §6.3 step 5).
	if _, err := os.Lstat(target); err == nil {
		return errors.New("a different local file exists, not overwritten")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	d.Stats.Files.Add(1)
	return nil
}

// Fetch downloads e into a new file in tmpDir, verified block by block,
// synced to disk and carrying e's mtime. The caller renames it into place
// (or removes it).
func (d *Downloader) Fetch(ctx context.Context, e *dbxv1.FileEntry, tmpDir string) (string, error) {
	if d.Stats == nil {
		d.Stats = &Stats{}
	}
	par := d.parallel()
	return d.fetchFile(ctx, e, tmpDir, make(chan struct{}, par))
}

func (d *Downloader) fetchFile(ctx context.Context, e *dbxv1.FileEntry, tmpDir string, slots chan struct{}) (string, error) {
	f, err := os.CreateTemp(tmpDir, "dl-*")
	if err != nil {
		return "", err
	}
	tmpName := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmpName)
		}
	}()
	if err := f.Truncate(e.GetSize()); err != nil {
		return "", err
	}
	if err := d.fill(ctx, f, e, slots, nil, nil); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if ms := e.GetClientMtimeUnixMs(); ms > 0 {
		t := time.UnixMilli(ms)
		_ = os.Chtimes(tmpName, t, t)
	}
	ok = true
	return tmpName, nil
}

// matchesLocal reports whether target already holds e's content. A
// different existing file is an error: it is never overwritten.
func matchesLocal(target string, e *dbxv1.FileEntry) (bool, error) {
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().IsRegular() && info.Size() == e.GetSize() {
		blocks, err := hashFile(target)
		if err != nil {
			return false, err
		}
		if bytes.Equal(contentHash(blocks), e.GetContentHash()) {
			return true, nil
		}
	}
	return false, errors.New("a different local file exists, not overwritten")
}

// layout maps each distinct block of e to its offsets in the file, in
// blocklist order.
func layout(e *dbxv1.FileEntry) (order []*dbxv1.BlockRef, offsets map[string][]int64, err error) {
	offsets = map[string][]int64{}
	var off int64
	for _, b := range e.GetBlocks() {
		k := string(b.GetHash())
		if _, ok := offsets[k]; !ok {
			order = append(order, b)
		}
		offsets[k] = append(offsets[k], off)
		off += b.GetSize()
	}
	if off != e.GetSize() {
		return nil, nil, errors.New("server listing has inconsistent block sizes")
	}
	return order, offsets, nil
}

// fill downloads the blocks of e not in skip into f, sized already, at
// their offsets. Blocks repeated in the blocklist are fetched once and
// written at each offset; done (if set) is called after each.
func (d *Downloader) fill(ctx context.Context, f *os.File, e *dbxv1.FileEntry, slots chan struct{}, skip map[string]bool, done func(hash []byte)) error {
	all, offsets, err := layout(e)
	if err != nil {
		return err
	}
	order := all[:0:0]
	for _, b := range all {
		if !skip[string(b.GetHash())] {
			order = append(order, b)
		}
	}

	for start := 0; start < len(order); start += blockstore.MaxURLsPerCall {
		batch := order[start:min(start+blockstore.MaxURLsPerCall, len(order))]
		urls, err := d.urls(ctx, e, batch)
		if err != nil {
			return err
		}
		g, gctx := errgroup.WithContext(ctx)
		for _, b := range batch {
			select {
			case slots <- struct{}{}:
			case <-gctx.Done():
				return g.Wait()
			}
			g.Go(func() error {
				defer func() { <-slots }()
				data, err := d.fetch(gctx, e, b, urls[string(b.GetHash())])
				if err != nil {
					return err
				}
				for _, o := range offsets[string(b.GetHash())] {
					if _, err := f.WriteAt(data, o); err != nil {
						return err
					}
				}
				d.Stats.Bytes.Add(b.GetSize())
				if done != nil {
					done(b.GetHash())
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
	}
	return nil
}

func (d *Downloader) urls(ctx context.Context, e *dbxv1.FileEntry, blocks []*dbxv1.BlockRef) (map[string]*dbxv1.BlockTransfer, error) {
	req := &dbxv1.GetBlockURLsRequest{NsId: d.NS, FileId: e.GetFileId(), Rev: e.GetRev()}
	for _, b := range blocks {
		req.Hashes = append(req.Hashes, b.GetHash())
	}
	resp, err := d.Blocks.GetBlockURLs(ctx, req)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*dbxv1.BlockTransfer, len(resp.GetBlocks()))
	for _, t := range resp.GetBlocks() {
		out[string(t.GetHash())] = t
	}
	return out, nil
}

// fetch downloads one block; if its URL expired it asks for a new one.
func (d *Downloader) fetch(ctx context.Context, e *dbxv1.FileEntry, b *dbxv1.BlockRef, t *dbxv1.BlockTransfer) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		if t == nil {
			return nil, errors.New("server returned no URL for a block")
		}
		data, err := getBlock(ctx, d.HTTP, t, b.GetSize(), make([]byte, 0, b.GetSize()))
		if !errors.Is(err, errExpired) || attempt == 2 {
			return data, err
		}
		urls, err := d.urls(ctx, e, []*dbxv1.BlockRef{b})
		if err != nil {
			return nil, err
		}
		t = urls[string(b.GetHash())]
	}
}
