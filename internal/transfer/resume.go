package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Downloads that resume (design.md §7.6). A file of more than one block
// is written to a fixed name in the temporary folder, and the blocks
// already written are recorded, so the next attempt (next round, or after
// a restart) only fetches the rest. Uploads need nothing like it: the
// server's NEED_BLOCKS only asks for blocks it does not have.

// Partial is the recorded progress of one file's download.
type Partial struct {
	Rev int64
	// Name is the file's name in the temporary folder.
	Name string
	// Done are the hashes of the blocks written so far.
	Done [][]byte
}

// ResumeStore keeps download progress across attempts.
type ResumeStore interface {
	// LoadPartial returns the recorded progress of fileID, or nil.
	LoadPartial(fileID string) (*Partial, error)
	SavePartial(fileID string, p Partial) error
	DeletePartial(fileID string) error
}

// PartialName is the temporary file name of a resumable download.
func PartialName(fileID string) string { return "dl-" + fileID + ".part" }

// saveEvery limits how often progress is written while a download runs.
const saveEvery = time.Second

// FetchResumable is Fetch with progress kept in store: blocks recorded as
// done (and still matching their hash on disk) are not downloaded again.
// On success the record is gone and the caller owns the returned file.
// When the revision no longer exists (NotFound, PermissionDenied) the
// partial file is discarded; on other errors it stays for the next try.
func (d *Downloader) FetchResumable(ctx context.Context, e *dbxv1.FileEntry, tmpDir string, store ResumeStore) (string, error) {
	order, offsets, err := layout(e)
	if err != nil {
		return "", err
	}
	if store == nil || len(order) < 2 {
		return d.Fetch(ctx, e, tmpDir)
	}
	if d.Stats == nil {
		d.Stats = &Stats{}
	}
	par := d.parallel()
	id := e.GetFileId()
	name := PartialName(id)
	path := filepath.Join(tmpDir, name)

	prev, err := store.LoadPartial(id)
	if err != nil {
		return "", err
	}
	var f *os.File
	skip := map[string]bool{}
	if prev != nil && prev.Rev == e.GetRev() && prev.Name == name {
		f, err = os.OpenFile(path, os.O_RDWR, 0o600)
		if err == nil {
			if info, serr := f.Stat(); serr != nil || info.Size() != e.GetSize() {
				f.Close()
				f = nil
			}
		}
		if f != nil {
			sizes := map[string]int64{}
			for _, b := range order {
				sizes[string(b.GetHash())] = b.GetSize()
			}
			for _, h := range prev.Done {
				k := string(h)
				if size, ok := sizes[k]; ok && verifyAt(f, offsets[k], size, h) {
					skip[k] = true
				}
			}
		}
	} else if prev != nil && prev.Name != "" {
		_ = os.Remove(filepath.Join(tmpDir, filepath.Base(prev.Name)))
	}
	if f == nil {
		if f, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600); err != nil {
			return "", err
		}
		if err := f.Truncate(e.GetSize()); err != nil {
			f.Close()
			return "", err
		}
	}

	var mu sync.Mutex
	done := make([][]byte, 0, len(order))
	for k := range skip {
		done = append(done, []byte(k))
	}
	last := time.Now()
	save := func() error {
		mu.Lock()
		p := Partial{Rev: e.GetRev(), Name: name, Done: append([][]byte(nil), done...)}
		mu.Unlock()
		return store.SavePartial(id, p)
	}
	if err := save(); err != nil {
		f.Close()
		return "", err
	}
	err = d.fill(ctx, f, e, make(chan struct{}, par), skip, func(h []byte) {
		mu.Lock()
		done = append(done, h)
		due := time.Since(last) >= saveEvery
		if due {
			last = time.Now()
		}
		mu.Unlock()
		if due {
			_ = f.Sync() // what the record calls done should be on disk
			_ = save()
		}
	})
	if err != nil {
		f.Close()
		if c := status.Code(err); c == codes.NotFound || c == codes.PermissionDenied {
			_ = os.Remove(path)
			_ = store.DeletePartial(id)
		} else {
			_ = save()
		}
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if ms := e.GetClientMtimeUnixMs(); ms > 0 {
		t := time.UnixMilli(ms)
		_ = os.Chtimes(path, t, t)
	}
	if err := store.DeletePartial(id); err != nil {
		return "", err
	}
	return path, nil
}

// verifyAt reports whether every offset holds the block with hash h.
func verifyAt(f *os.File, offsets []int64, size int64, h []byte) bool {
	buf := make([]byte, size)
	for _, off := range offsets {
		if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
			return false
		}
		if sum := sha256.Sum256(buf); !bytes.Equal(sum[:], h) {
			return false
		}
	}
	return true
}
