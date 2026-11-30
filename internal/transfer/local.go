package transfer

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"dropboxlike/internal/chunker"
	"dropboxlike/internal/dbxpath"
)

// TmpDir is the hidden staging folder inside a sync root (design.md §6.3).
const TmpDir = ".sync-tmp"

// Ignored reports whether a file name is never synced: the built-in junk
// list of design.md §7.5. User rules (.syncignore) are applied by the
// sync engine, see internal/syncignore.
func Ignored(name string) bool {
	switch name {
	case ".DS_Store", "Thumbs.db", "desktop.ini", TmpDir:
		return true
	}
	return strings.HasPrefix(name, "~$") || strings.HasSuffix(strings.ToLower(name), ".tmp")
}

type localEntry struct {
	rel   string // slash-separated, NFC, relative to the root
	abs   string
	isDir bool
	info  fs.FileInfo
}

// scanLocal lists the folders and regular files under root, parents
// before children. Symlinks and ignored names are skipped (design.md §7.4).
// Names that differ only in case cannot coexist on the server; the second
// one is reported in skipped.
func scanLocal(root string) (entries []localEntry, skipped []string, err error) {
	seen := map[string]string{}
	err = filepath.WalkDir(root, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if abs == root {
			return nil
		}
		if Ignored(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		relOS, err := filepath.Rel(root, abs)
		if err != nil {
			return err
		}
		rel, err := dbxpath.Clean(filepath.ToSlash(relOS))
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("%s: %v", relOS, err))
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel = rel[1:]
		if prev, ok := seen[dbxpath.Lower(rel)]; ok {
			skipped = append(skipped, fmt.Sprintf("%s: differs only in case from %s", rel, prev))
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		seen[dbxpath.Lower(rel)] = rel
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			skipped = append(skipped, rel+": symlink, not synced")
			return nil
		case d.IsDir():
			entries = append(entries, localEntry{rel: rel, abs: abs, isDir: true})
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			entries = append(entries, localEntry{rel: rel, abs: abs, info: info})
		default:
			skipped = append(skipped, rel+": not a regular file")
		}
		return nil
	})
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	return entries, skipped, err
}

// hashFile splits a file into blocks.
func hashFile(abs string) ([]chunker.Block, error) {
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return chunker.Split(f, chunker.Default)
}

func contentHash(blocks []chunker.Block) []byte {
	hs := make([][]byte, len(blocks))
	for i := range blocks {
		hs[i] = blocks[i].Hash[:]
	}
	return chunker.ContentHash(hs)
}

// Hashed is a chunked local file and the stat it was chunked under.
type Hashed struct {
	Abs    string
	Info   fs.FileInfo
	Blocks []chunker.Block
}

// ContentHash is the file's content hash (design.md §6.2).
func (h Hashed) ContentHash() []byte { return contentHash(h.Blocks) }

// HashFile chunks a regular file. It returns ErrFileChanged if the file
// changed while it was read, so a half-written file is never committed.
func HashFile(abs string) (Hashed, error) {
	f, err := os.Open(abs)
	if err != nil {
		return Hashed{}, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return Hashed{}, err
	}
	if !before.Mode().IsRegular() {
		return Hashed{}, errors.New("not a regular file")
	}
	blocks, err := chunker.Split(f, chunker.Default)
	if err != nil {
		return Hashed{}, err
	}
	after, err := os.Lstat(abs)
	if err != nil {
		return Hashed{}, err
	}
	if !sameStat(before, after) || !os.SameFile(before, after) {
		return Hashed{}, ErrFileChanged
	}
	return Hashed{Abs: abs, Info: before, Blocks: blocks}, nil
}

// localPath maps a server path below remoteRoot to a path below localRoot,
// refusing anything that would escape it.
// remoteRoot may differ in case from the stored spelling the server returns.
func localPath(localRoot, remoteRoot, remote string) (string, error) {
	rel := remote
	if remoteRoot != dbxpath.Root {
		if !dbxpath.IsWithin(dbxpath.Lower(remote), dbxpath.Lower(remoteRoot)) {
			return "", errors.New("server returned a path outside the requested folder")
		}
		// strings.ToLower maps rune to rune, so the prefix has the same
		// rune count in both spellings (its byte length may differ).
		n := len([]rune(remoteRoot))
		rel = string([]rune(remote)[n:])
	}
	rel = strings.TrimPrefix(rel, "/")
	osRel := filepath.FromSlash(rel)
	if rel == "" || !filepath.IsLocal(osRel) || path.Clean(rel) != rel {
		return "", errors.New("unsafe path from server")
	}
	return filepath.Join(localRoot, osRel), nil
}

// ErrFileChanged means a local file changed while it was being uploaded;
// it is picked up on the next run.
var ErrFileChanged = errors.New("file changed during upload")

func sameStat(a, b fs.FileInfo) bool {
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}
