package syncengine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"dropboxlike/internal/dbxpath"
	"dropboxlike/internal/localdb"
	"dropboxlike/internal/syncignore"
	"dropboxlike/internal/transfer"
)

// racyWindow: a file whose mtime is this close to the scan is not put in
// the hash cache, because a further write within the same mtime tick
// would not change its stat (design.md §7.8).
const racyWindow = 2 * time.Second

type scanResult struct {
	local   map[string]*LocalNode // by path_lower
	busy    bool                  // some file changed while hashed
	skipped int                   // unsupported or unreadable entries
	ignore  *syncignore.Matcher   // rules of every .syncignore seen
	ignored []string              // path_lower of entries left out by .syncignore
}

// loadIgnore adds the .syncignore of folder dir (namespace path) at abs.
func loadIgnore(m *syncignore.Matcher, dir, abs string) {
	b, err := os.ReadFile(filepath.Join(abs, syncignore.FileName))
	if err == nil {
		m.Add(dir, b)
	}
}

func statOf(abs string, info fs.FileInfo) localdb.Stat {
	st := localdb.Stat{Inode: fileKey(abs, info)}
	if !info.IsDir() {
		st.Size = info.Size()
		st.MtimeNs = info.ModTime().UnixNano()
	}
	return st
}

// scan builds the Local tree: every folder and regular file under the
// root except ignored names and symlinks (design.md §7.4, §7.5). Content
// hashes come from the cache when size, mtime and inode are unchanged.
// Folders at the path_lower in opaque (mount points) are listed but not
// entered: another engine syncs their contents (§8.4).
func (e *Engine) scan(opaque map[string]bool) (scanResult, error) {
	idx, err := e.DB.Index()
	if err != nil {
		return scanResult{}, err
	}
	res := scanResult{local: map[string]*LocalNode{}, ignore: &syncignore.Matcher{}}
	put := map[string]localdb.IndexEntry{}
	now := e.now()
	loadIgnore(res.ignore, dbxpath.Root, e.Root)

	err = filepath.WalkDir(e.Root, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			if abs == e.Root {
				return err
			}
			// Vanished or unreadable while walking: skip it this round.
			res.skipped++
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if abs == e.Root {
			return nil
		}
		skip := func() error {
			res.skipped++
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if transfer.Ignored(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(e.Root, abs)
		if err != nil {
			return err
		}
		p, err := dbxpath.Clean("/" + filepath.ToSlash(rel))
		if err != nil {
			return skip()
		}
		k := dbxpath.Lower(p)
		if res.ignore.IgnoredHere(p, d.IsDir()) {
			// Left out by .syncignore (design.md §7.5); folders above
			// were checked when the walk entered them.
			res.ignored = append(res.ignored, k)
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if _, dup := res.local[k]; dup {
			// Differs only in case from an entry seen before (§7.4).
			return skip()
		}
		if d.Type()&fs.ModeSymlink != 0 || !(d.IsDir() || d.Type().IsRegular()) {
			return skip()
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return skip()
		}
		n := &LocalNode{Path: p, IsDir: d.IsDir(), Stat: statOf(abs, info)}
		res.local[k] = n
		if n.IsDir {
			if opaque[k] {
				return filepath.SkipDir
			}
			loadIgnore(res.ignore, p, abs)
			return nil
		}
		if c, ok := idx[k]; ok && c.Stat == n.Stat {
			n.Hash = c.ContentHash
			put[k] = c
			return nil
		}
		hashed, err := transfer.HashFile(abs)
		switch {
		case errors.Is(err, transfer.ErrFileChanged):
			n.Busy, res.busy = true, true
			return nil
		case errors.Is(err, fs.ErrNotExist):
			delete(res.local, k)
			return nil
		case err != nil:
			delete(res.local, k)
			return skip()
		}
		n.Hash = hashed.ContentHash()
		n.Stat = statOf(abs, hashed.Info)
		if d := now.Sub(hashed.Info.ModTime()); d > racyWindow || d < -racyWindow {
			put[k] = localdb.IndexEntry{Stat: n.Stat, ContentHash: n.Hash}
		}
		return nil
	})
	if err != nil {
		return scanResult{}, err
	}

	var del []string
	for k := range idx {
		if _, ok := put[k]; !ok {
			del = append(del, k)
		}
	}
	for k, c := range put {
		if old, ok := idx[k]; ok && old.Stat == c.Stat {
			delete(put, k) // unchanged, no write
		}
	}
	return res, e.DB.UpdateIndex(put, del)
}

// lstat returns the stat of a local path, for checks right before acting.
func lstat(abs string) (fs.FileInfo, localdb.Stat, error) {
	info, err := os.Lstat(abs)
	if err != nil {
		return nil, localdb.Stat{}, err
	}
	return info, statOf(abs, info), nil
}
