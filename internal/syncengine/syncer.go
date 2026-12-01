package syncengine

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"dropboxlike/internal/dbxpath"
	"dropboxlike/internal/localdb"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// EvictFolder is the folder under the sync root where a viewer's local
// changes to a read-only shared folder are moved (design.md §8.4).
const EvictFolder = "無法同步的變更"

// NSDBPath is the state database of a mounted namespace.
func NSDBPath(configDir string, ns int64) string {
	return filepath.Join(configDir, "ns", strconv.FormatInt(ns, 10)+".db")
}

// Syncer syncs a sync root with the user's root namespace and every
// shared namespace mounted in it: one Engine per namespace, each with its
// own state database (design.md §8.4). The root engine treats mount
// points as opaque folders; each mount's engine syncs inside one.
type Syncer struct {
	Root      string      // absolute path of the sync root
	ConfigDir string      // holds ns/<ns_id>.db
	DB        *localdb.DB // the root namespace's state
	Meta      dbxv1.MetadataServiceClient
	Blocks    dbxv1.BlockServiceClient
	Sharing   dbxv1.SharingServiceClient
	HTTP      *http.Client
	NS        int64 // the root namespace
	Device    string
	Log       *slog.Logger
	Now       func() time.Time

	root *Engine

	mu     sync.Mutex // guards mounts (read by Cursors from other goroutines)
	mounts map[int64]*mounted
}

type mounted struct {
	eng    *Engine
	db     *localdb.DB
	fileID string // the mount point in the root namespace
}

// Prepare binds the root state to the sync root and opens the state of
// every attached namespace. Call it once before the first Cycle.
func (s *Syncer) Prepare() error {
	s.root = &Engine{Root: s.Root, DB: s.DB, Meta: s.Meta, Blocks: s.Blocks, HTTP: s.HTTP, NS: s.NS,
		Device: s.Device, Log: s.Log, Now: s.Now}
	if err := s.root.Prepare(); err != nil {
		return err
	}
	ms, err := s.DB.Mounts()
	if err != nil {
		return err
	}
	s.mounts = map[int64]*mounted{}
	for ns, id := range ms {
		db, err := s.openNS(ns)
		if err != nil {
			return err
		}
		s.mounts[ns] = &mounted{eng: s.newEngine(ns, db), db: db, fileID: id}
	}
	return nil
}

// Close closes the mounted namespaces' databases (not s.DB).
func (s *Syncer) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, m := range s.mounts {
		errs = append(errs, m.db.Close())
	}
	return errors.Join(errs...)
}

func (s *Syncer) openNS(ns int64) (*localdb.DB, error) {
	if err := os.MkdirAll(filepath.Join(s.ConfigDir, "ns"), 0o700); err != nil {
		return nil, err
	}
	return localdb.Open(NSDBPath(s.ConfigDir, ns))
}

func (s *Syncer) newEngine(ns int64, db *localdb.DB) *Engine {
	return &Engine{DB: db, Meta: s.Meta, Blocks: s.Blocks, HTTP: s.HTTP, NS: ns, Device: s.Device,
		Log: s.Log.With("ns_id", ns), Now: s.Now, Mount: true}
}

// Cursors returns the journal cursor of every namespace being synced,
// for notifications (design.md §6.1).
func (s *Syncer) Cursors() map[int64]int64 {
	out := map[int64]int64{}
	c, _, _ := s.DB.GetInt(localdb.KeyCursor)
	out[s.NS] = c
	s.mu.Lock()
	defer s.mu.Unlock()
	for ns, m := range s.mounts {
		c, _, _ := m.db.GetInt(localdb.KeyCursor)
		out[ns] = c
	}
	return out
}

// Namespaces returns the namespaces being synced, root first.
func (s *Syncer) Namespaces() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64{s.NS}, slices.Sorted(maps.Keys(s.mounts))...)
}

func (r *Result) add(o Result) {
	r.Planned += o.Planned
	r.Ran += o.Ran
	r.Done += o.Done
	r.Failed += o.Failed
	r.Busy = r.Busy || o.Busy
	r.MovesOnly = r.MovesOnly || o.MovesOnly
	r.DeletesPaused += o.DeletesPaused
	r.Skipped += o.Skipped
	r.Ignored += o.Ignored
}

// Cycle runs one round over every namespace (design.md §8.4): pull the
// root journal, detach namespaces that are no longer mounted, attach new
// mounts, sync each mount, then the root.
func (s *Syncer) Cycle(ctx context.Context) (Result, error) {
	var total Result
	if err := s.root.checkRoot(); err != nil {
		return total, err
	}
	if err := s.root.Pull(ctx); err != nil {
		return total, fmt.Errorf("pull changes: %w", err)
	}
	list, err := s.Sharing.ListNamespaces(ctx, &dbxv1.ListNamespacesRequest{})
	if err != nil {
		return total, fmt.Errorf("list namespaces: %w", err)
	}
	roles := map[int64]string{}
	for _, n := range list.GetNamespaces() {
		roles[n.GetNsId()] = n.GetRole()
	}
	remote, err := s.DB.Remote()
	if err != nil {
		return total, err
	}
	synced, err := s.DB.Synced()
	if err != nil {
		return total, err
	}

	for _, ns := range s.Namespaces()[1:] {
		m := s.mounts[ns]
		r, ok := remote[m.fileID]
		if ok && r.MountNS == ns {
			continue
		}
		if ok && r.MountNS == 0 && r.IsDir {
			// The same entry is a plain folder now: the owner unshared and
			// the contents are back in the root namespace.
			if err := s.handBack(ns, m, synced); err != nil {
				return total, err
			}
			continue
		}
		if err := s.detach(ns, m, synced); err != nil {
			return total, err
		}
	}
	ids := slices.SortedFunc(maps.Keys(remote), func(a, b string) int {
		return cmp.Or(cmp.Compare(remote[a].Path, remote[b].Path), cmp.Compare(a, b))
	})
	for _, id := range ids {
		r := remote[id]
		st, ok := synced[id]
		if r.MountNS == 0 || s.mounts[r.MountNS] != nil || !ok || !st.IsDir || roles[r.MountNS] == "" {
			continue // not a mount, attached, or the root engine creates its folder first
		}
		if err := s.attach(ctx, r.MountNS, id, st.Path); err != nil {
			if ctx.Err() != nil {
				return total, ctx.Err()
			}
			s.Log.Warn("attaching shared folder failed", "ns_id", r.MountNS, "err", errText(err))
			total.Failed++
		}
	}
	if synced, err = s.DB.Synced(); err != nil {
		return total, err
	}

	for _, ns := range s.Namespaces()[1:] {
		m := s.mounts[ns]
		st, ok := synced[m.fileID]
		if !ok || roles[ns] == "" {
			continue // its folder is gone locally, or access is being revoked
		}
		abs, err := s.root.abs(st.Path)
		if err != nil {
			continue
		}
		m.eng.Root = abs
		m.eng.ReadOnly = roles[ns] == "viewer"
		m.eng.EvictDir = filepath.Join(s.Root, EvictFolder, filepath.FromSlash(dbxpath.Base(st.Path)))
		if err := m.eng.Prepare(); err != nil {
			if !errors.Is(err, ErrRootGone) {
				return total, err
			}
			continue // the root engine sees the folder gone and unmounts it
		}
		res, err := m.eng.Cycle(ctx)
		total.add(res)
		switch {
		case ctx.Err() != nil:
			return total, ctx.Err()
		case errors.Is(err, ErrRootGone):
		case err != nil:
			s.Log.Warn("shared folder sync round failed", "ns_id", ns, "err", errText(err))
			total.Failed++
		}
	}

	res, err := s.root.Cycle(ctx)
	total.add(res)
	return total, err
}

// attach starts syncing a mounted namespace whose folder exists locally
// at path (root namespace path). Entries the root's Synced tree and hash
// cache hold under path move to the namespace's state: when a folder is
// shared its entries keep their file_ids, so nothing is transferred or
// hashed again (design.md §8.4).
func (s *Syncer) attach(ctx context.Context, ns int64, fileID, path string) error {
	abs, err := s.root.abs(path)
	if err != nil {
		return err
	}
	db, err := s.openNS(ns)
	if err != nil {
		return err
	}
	eng := s.newEngine(ns, db)
	eng.Root = abs
	if err := eng.Prepare(); err != nil {
		db.Close()
		if errors.Is(err, ErrRootGone) {
			return nil // try again next round
		}
		return err
	}
	if err := eng.Pull(ctx); err != nil {
		db.Close()
		return err
	}
	entries, index, err := s.DB.TakeSubtree(path)
	if err != nil {
		db.Close()
		return err
	}
	remote, err := db.Remote()
	if err != nil {
		db.Close()
		return err
	}
	keep := entries[:0]
	for _, e := range entries {
		if _, ok := remote[e.FileID]; ok {
			keep = append(keep, e)
		}
	}
	if err := db.PutSyncedAll(keep); err != nil {
		db.Close()
		return err
	}
	if err := db.UpdateIndex(index, nil); err != nil {
		db.Close()
		return err
	}
	if err := s.DB.SetMount(ns, fileID); err != nil {
		db.Close()
		return err
	}
	s.mu.Lock()
	s.mounts[ns] = &mounted{eng: eng, db: db, fileID: fileID}
	s.mu.Unlock()
	s.Log.Info("shared folder attached", "ns_id", ns, "file_id", fileID, "handed_over", len(keep))
	return nil
}

// detach stops syncing a namespace that is no longer mounted (removed,
// left, or unmounted elsewhere): local files still as last synced and
// folders left empty go; anything changed or new stays and becomes part
// of the root namespace (design.md §8.4).
func (s *Syncer) detach(ns int64, m *mounted, rootSynced map[string]localdb.SyncedEntry) error {
	if st, ok := rootSynced[m.fileID]; ok {
		if abs, err := s.root.abs(st.Path); err == nil {
			m.eng.Root = abs
			removed, kept, err := m.eng.removeLocalCopies()
			if err != nil {
				s.Log.Warn("cleaning up an unmounted shared folder failed", "ns_id", ns, "err", errText(err))
			}
			s.Log.Info("shared folder unmounted", "ns_id", ns, "removed", removed, "kept", kept)
		}
		if err := s.DB.DeleteSynced(m.fileID); err != nil {
			return err
		}
	}
	return s.forget(ns, m)
}

// forget drops a namespace's engine and state database.
func (s *Syncer) forget(ns int64, m *mounted) error {
	if err := s.DB.SetMount(ns, ""); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.mounts, ns)
	s.mu.Unlock()
	if err := m.db.Close(); err != nil {
		return err
	}
	p := NSDBPath(s.ConfigDir, ns)
	for _, f := range []string{p, p + "-wal", p + "-shm"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// handBack ends a namespace whose contents moved back into the root
// namespace with their file_ids (Unshare, design.md §8.1): its Synced
// tree and hash cache move into the root's state under the folder's
// path, the reverse of attach, so nothing local is deleted or
// transferred again. Entries the root namespace does not have (yet) are
// left out and simply compared afresh.
func (s *Syncer) handBack(ns int64, m *mounted, rootSynced map[string]localdb.SyncedEntry) error {
	if st, ok := rootSynced[m.fileID]; ok {
		entries, err := m.db.Synced()
		if err != nil {
			return err
		}
		index, err := m.db.Index()
		if err != nil {
			return err
		}
		remote, err := s.DB.Remote()
		if err != nil {
			return err
		}
		var keep []localdb.SyncedEntry
		for id, e := range entries {
			if _, ok := remote[id]; ok {
				e.Path = st.Path + e.Path
				keep = append(keep, e)
			}
		}
		prefix := dbxpath.Lower(st.Path)
		moved := make(map[string]localdb.IndexEntry, len(index))
		for k, e := range index {
			moved[prefix+k] = e
		}
		if err := s.DB.PutSyncedAll(keep); err != nil {
			return err
		}
		if err := s.DB.UpdateIndex(moved, nil); err != nil {
			return err
		}
		s.Log.Info("shared folder unshared; state handed back", "ns_id", ns, "file_id", m.fileID, "handed_back", len(keep))
	}
	return s.forget(ns, m)
}

// removeLocalCopies deletes the files under Root whose content is what
// was last synced, then the folders left empty (holding at most junk),
// deepest first. Everything else stays.
func (e *Engine) removeLocalCopies() (removed, kept int, err error) {
	if info, err := os.Stat(e.Root); err != nil || !info.IsDir() {
		return 0, 0, nil
	}
	_ = os.RemoveAll(e.tmpDir())
	sc, err := e.scan(nil)
	if err != nil {
		return 0, 0, err
	}
	synced, err := e.DB.Synced()
	if err != nil {
		return 0, 0, err
	}
	byPath := map[string]localdb.SyncedEntry{}
	for _, st := range synced {
		byPath[dbxpath.Lower(st.Path)] = st
	}
	var dirs []string
	for k, l := range sc.local {
		st, ok := byPath[k]
		if l.IsDir {
			dirs = append(dirs, l.Path)
			continue
		}
		if !ok || st.IsDir || l.Busy || !bytes.Equal(l.Hash, st.ContentHash) {
			kept++
			continue
		}
		abs, err := e.abs(l.Path)
		if err != nil || verify(abs, l) != nil || os.Remove(abs) != nil {
			kept++
			continue
		}
		removed++
	}
	kept += len(sc.ignored)
	slices.SortFunc(dirs, func(a, b string) int { return cmp.Or(cmp.Compare(depth(b), depth(a)), cmp.Compare(a, b)) })
	for _, d := range dirs {
		if abs, err := e.abs(d); err == nil {
			_ = removeEmptyDir(abs)
		}
	}
	_ = removeEmptyDir(e.Root)
	return removed, kept, nil
}
