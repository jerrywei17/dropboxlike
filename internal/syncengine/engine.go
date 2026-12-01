package syncengine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/dbxpath"
	"dropboxlike/internal/localdb"
	"dropboxlike/internal/transfer"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Mass-delete protection (design.md §7.2, §7.8).
const (
	massDeleteAbsolute = 1000
	massDeleteMin      = 50 // the 25% rule applies from this many deletes
)

var (
	// ErrRootGone stops syncing: the sync root is missing or was replaced
	// (e.g. an unmounted drive), which must never read as "delete all".
	ErrRootGone = errors.New("sync root is missing or was replaced; syncing stopped")

	errBusy     = errors.New("local file is changing")
	errConflict = errors.New("server state changed")
	errStale    = errors.New("local entry changed since it was scanned")
	errNotEmpty = errors.New("folder is not empty")
)

// Engine syncs one local folder with the root of one namespace. Mount
// points inside it (folders where the server mounts another namespace)
// are opaque: their contents belong to another Engine (design.md §8.4).
type Engine struct {
	Root   string // absolute path of the sync root
	DB     *localdb.DB
	Meta   dbxv1.MetadataServiceClient
	Blocks dbxv1.BlockServiceClient
	HTTP   *http.Client
	NS     int64
	Device string // device name, used in conflict copy names
	Log    *slog.Logger
	Now    func() time.Time // default time.Now

	// Mount marks the engine of a mounted namespace: Root is the mount
	// folder, which may move between rounds, and a mount folder that was
	// replaced starts over instead of stopping (design.md §8.4).
	Mount bool
	// ReadOnly plans for a viewer: nothing is sent to the server; local
	// changes move to EvictDir and the server's state is restored.
	ReadOnly bool
	// EvictDir is where ReadOnly moves local changes (an absolute path
	// outside Root, inside the root namespace's sync root).
	EvictDir string
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Engine) tmpDir() string { return filepath.Join(e.Root, transfer.TmpDir) }

// Result summarizes one cycle.
type Result struct {
	Planned       int  // operations planned
	Ran           int  // operations attempted this round
	Done          int  // operations that succeeded
	Failed        int  // operations that failed (retried next round)
	Busy          bool // some local file was changing; try again soon
	MovesOnly     bool // only moves ran; plan again right away
	DeletesPaused int  // deletes held back by mass-delete protection
	Skipped       int  // local entries that cannot be synced
	Ignored       int  // local entries left out by .syncignore
}

// Settled reports whether the cycle found nothing left to do.
func (r Result) Settled() bool { return r.Planned == 0 && !r.Busy }

// Prepare checks the sync root and binds the state database to it and to
// the namespace. Call it once before the first Cycle.
func (e *Engine) Prepare() error {
	if v, err := e.DB.Get(localdb.KeySyncRoot); err != nil {
		return err
	} else if v == "" || e.Mount && v != e.Root {
		if err := e.DB.Set(localdb.KeySyncRoot, e.Root); err != nil {
			return err
		}
	} else if v != e.Root {
		return fmt.Errorf("this config directory syncs %s; use another --config-dir for %s", v, e.Root)
	}
	if ns, ok, err := e.DB.GetInt(localdb.KeyNS); err != nil {
		return err
	} else if !ok {
		if err := e.DB.SetInt(localdb.KeyNS, e.NS); err != nil {
			return err
		}
	} else if ns != e.NS {
		return fmt.Errorf("state database belongs to namespace %d, not %d", ns, e.NS)
	}
	if err := e.checkRoot(); err != nil {
		return err
	}
	return e.cleanTmp()
}

// partialMaxAge is how long a download in progress is kept for resuming.
const partialMaxAge = 7 * 24 * time.Hour

// cleanTmp removes leftovers of interrupted downloads from .sync-tmp,
// except the ones recorded for resuming (design.md §7.6), and forgets
// records that are too old or whose file is gone.
func (e *Engine) cleanTmp() error {
	partials, err := e.DB.Partials()
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, p := range partials {
		_, statErr := os.Stat(filepath.Join(e.tmpDir(), p.Name))
		if statErr != nil || e.now().Sub(p.Updated) > partialMaxAge || p.Name != transfer.PartialName(p.FileID) {
			if err := e.DB.DeletePartial(p.FileID); err != nil {
				return err
			}
			continue
		}
		keep[p.Name] = true
	}
	entries, _ := os.ReadDir(e.tmpDir())
	for _, d := range entries {
		if !keep[d.Name()] {
			_ = os.RemoveAll(filepath.Join(e.tmpDir(), d.Name()))
		}
	}
	return nil
}

// partials adapts the state database to transfer.ResumeStore.
type partials struct{ db *localdb.DB }

func (p partials) LoadPartial(fileID string) (*transfer.Partial, error) {
	r, err := p.db.Partial(fileID)
	if r == nil || err != nil {
		return nil, err
	}
	return &transfer.Partial{Rev: r.Rev, Name: r.Name, Done: r.Done}, nil
}

func (p partials) SavePartial(fileID string, t transfer.Partial) error {
	return p.db.PutPartial(localdb.Partial{FileID: fileID, Rev: t.Rev, Name: t.Name, Done: t.Done})
}

func (p partials) DeletePartial(fileID string) error { return p.db.DeletePartial(fileID) }

func (e *Engine) checkRoot() error {
	info, err := os.Stat(e.Root)
	if err != nil || !info.IsDir() {
		return ErrRootGone
	}
	id := rootIdentity(e.Root, info)
	if id == "" {
		return nil
	}
	stored, err := e.DB.Get(localdb.KeyRootID)
	if err != nil {
		return err
	}
	if stored == "" {
		return e.DB.Set(localdb.KeyRootID, id)
	}
	if stored != id {
		if !e.Mount {
			return ErrRootGone
		}
		// A mount folder deleted and created again: compare both sides
		// afresh, which can only add or keep, never delete.
		e.Log.Warn("mount folder was replaced; comparing it with the server afresh", "ns_id", e.NS)
		if err := e.DB.ResetLocal(); err != nil {
			return err
		}
		return e.DB.Set(localdb.KeyRootID, id)
	}
	return nil
}

// Cycle runs one sync round (design.md §7.8): check the root, pull the
// journal, scan, plan, guard deletes, execute.
func (e *Engine) Cycle(ctx context.Context) (Result, error) {
	var res Result
	if err := e.checkRoot(); err != nil {
		return res, err
	}
	if err := e.Pull(ctx); err != nil {
		return res, fmt.Errorf("pull changes: %w", err)
	}
	in, err := e.planInput()
	if err != nil {
		return res, err
	}
	sc, err := e.scan(mountPaths(in))
	if err != nil {
		if e.checkRoot() != nil {
			return res, ErrRootGone
		}
		return res, fmt.Errorf("scan: %w", err)
	}
	res.Busy, res.Skipped, res.Ignored = sc.busy, sc.skipped, len(sc.ignored)
	in.addScan(sc)
	ops := Plan(in)
	res.Planned = len(ops)
	if ops, res.DeletesPaused, err = e.guardDeletes(ops, len(in.Synced), len(sc.local)); err != nil {
		return res, err
	}
	run, movesOnly := Schedule(ops)
	res.MovesOnly, res.Ran = movesOnly, len(run)
	if len(run) > 0 {
		if err := os.MkdirAll(e.tmpDir(), 0o700); err != nil {
			return res, err
		}
	}
	// Structural ops run in order; the transfers that follow touch one
	// path each and run in parallel (design.md §7.6).
	i := 0
	for i < len(run) && !isTransfer(run[i]) {
		i++
	}
	var mu sync.Mutex
	record := func(op Op, err error) {
		mu.Lock()
		defer mu.Unlock()
		e.record(ctx, &res, op, err)
	}
	for _, op := range run[:i] {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		record(op, e.exec(ctx, op))
	}
	g := errgroup.Group{}
	g.SetLimit(transferParallel)
	for _, op := range run[i:] {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			record(op, e.exec(ctx, op))
			return nil
		})
	}
	_ = g.Wait()
	return res, ctx.Err()
}

// transferParallel is how many files transfer at once; each also moves
// several blocks in parallel.
const transferParallel = 4

func isTransfer(o Op) bool {
	switch o.Kind {
	case OpUpload, OpDownload, OpLink, OpConflict, OpEvict:
		return true
	}
	return false
}

func (e *Engine) record(ctx context.Context, res *Result, op Op, err error) {
	switch {
	case err == nil:
		res.Done++
	case errors.Is(err, errBusy):
		res.Busy = true
	case errors.Is(err, transfer.ErrQuota):
		res.Failed++
		e.Log.Warn("quota exceeded, upload skipped", "op", op.Kind.String(), "file_id", op.FileID)
	case ctx.Err() != nil:
	default:
		res.Failed++
		level := slog.LevelWarn
		if errors.Is(err, errConflict) || errors.Is(err, errStale) || errors.Is(err, errNotEmpty) {
			level = slog.LevelInfo // expected races, settled next round
		}
		// Never log paths (design.md principle 10): op and file_id only.
		e.Log.Log(ctx, level, "sync operation deferred", "op", op.Kind.String(), "file_id", op.FileID, "err", errText(err))
	}
}

// mountPaths returns the path_lower of every mount point of the Remote
// and Synced trees: folders whose contents another engine syncs, which
// the scan does not enter (design.md §8.4).
func mountPaths(in PlanInput) map[string]bool {
	out := map[string]bool{}
	for id, r := range in.Remote {
		if r.MountNS == 0 {
			continue
		}
		out[dbxpath.Lower(r.Path)] = true
		if s, ok := in.Synced[id]; ok {
			out[dbxpath.Lower(s.Path)] = true
		}
	}
	return out
}

// addScan fills in the Local tree and the .syncignore results.
func (in *PlanInput) addScan(sc scanResult) {
	in.Local, in.Ignore, in.IgnoredLocal = sc.local, sc.ignore.Ignored, sc.ignored
}

// planInput loads the Remote and Synced trees and the selective sync
// list; addScan adds the Local tree. Exclusions whose folder is gone from
// both trees (it was deleted on the server and taken off this device) are
// dropped.
func (e *Engine) planInput() (PlanInput, error) {
	in := PlanInput{Device: e.Device, Now: e.now(), ReadOnly: e.ReadOnly}
	var err error
	if in.Remote, err = e.DB.Remote(); err != nil {
		return in, err
	}
	if in.Synced, err = e.DB.Synced(); err != nil {
		return in, err
	}
	if in.Excluded, err = e.DB.Excluded(); err != nil {
		return in, err
	}
	for id := range in.Excluded {
		_, inR := in.Remote[id]
		_, inS := in.Synced[id]
		if !inR && !inS {
			e.Log.Info("excluded folder was deleted on the server; exclusion removed", "file_id", id)
			if err := e.DB.SetExcluded(id, "", false); err != nil {
				return in, err
			}
			delete(in.Excluded, id)
		}
	}
	return in, nil
}

// Preview scans and plans without pulling or executing anything, for
// diagnostics. It returns the plan in execution order.
func (e *Engine) Preview() ([]Op, error) {
	in, err := e.planInput()
	if err != nil {
		return nil, err
	}
	sc, err := e.scan(mountPaths(in))
	if err != nil {
		return nil, err
	}
	in.addScan(sc)
	ops, _ := Schedule(Plan(in))
	return ops, nil
}

// errText keeps paths out of logged errors: *fs.PathError and friends
// carry the path, so only their underlying error is logged.
func errText(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Op + ": " + pe.Err.Error()
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Op + ": " + le.Err.Error()
	}
	return err.Error()
}

// guardDeletes holds back the server deletes of a plan that deletes too
// much, until the user approves or rejects that many (client
// approve-deletes / reject-deletes). Only deletes sent to the server
// count: that is where a mistaken local state (an unmounted drive, a
// script gone wrong) does harm; deletes arriving from the server leave
// revisions behind. An empty local tree with a non-empty Synced tree
// always needs approval: a root deleted and re-created can keep its
// inode (design.md §7.8).
func (e *Engine) guardDeletes(ops []Op, syncedCount, localCount int) ([]Op, int, error) {
	var deletes []Op
	for _, o := range ops {
		if o.Kind == OpDeleteRemote {
			deletes = append(deletes, o)
		}
	}
	n := len(deletes)
	emptied := localCount == 0 && syncedCount > 0 && n > 0
	if !emptied && n <= massDeleteAbsolute && (n < massDeleteMin || n*4 <= syncedCount) {
		// Nothing paused: unused approvals and rejections expire, so an
		// old one never lets a later mass delete through.
		return ops, 0, e.clearDeleteDecision()
	}
	approved, _, err := e.DB.GetInt(localdb.KeyApprovedDeletes)
	if err != nil {
		return nil, 0, err
	}
	rejected, _, err := e.DB.GetInt(localdb.KeyRejectedDeletes)
	if err != nil {
		return nil, 0, err
	}
	kept := ops[:0:0]
	for _, o := range ops {
		if o.Kind != OpDeleteRemote {
			kept = append(kept, o)
		}
	}
	switch {
	case approved >= int64(n):
		e.Log.Warn("running approved mass delete", "deletes", n)
		return ops, 0, e.clearDeleteDecision()
	case rejected >= int64(n):
		// Keep everything on the server: forget the entries, so the next
		// round sees them as remote adds and downloads them again.
		e.Log.Warn("mass delete rejected; fetching the entries back", "deletes", n)
		for _, o := range deletes {
			if err := e.DB.DeleteSynced(o.FileID); err != nil {
				return nil, 0, err
			}
		}
		return kept, 0, e.clearDeleteDecision()
	}
	e.Log.Warn("mass delete paused; run `client approve-deletes` or `client reject-deletes`", "deletes", n, "synced", syncedCount)
	const sample = 20
	var paths []string
	for _, o := range deletes {
		if len(paths) == sample {
			break
		}
		paths = append(paths, o.Remote.Path)
	}
	if err := e.DB.Set(localdb.KeyPendingDeletePaths, strings.Join(paths, "\n")); err != nil {
		return nil, 0, err
	}
	return kept, n, e.DB.SetInt(localdb.KeyPendingDeletes, int64(n))
}

func (e *Engine) clearDeleteDecision() error {
	for _, k := range []string{localdb.KeyPendingDeletes, localdb.KeyPendingDeletePaths, localdb.KeyApprovedDeletes, localdb.KeyRejectedDeletes} {
		if err := e.DB.Set(k, ""); err != nil {
			return err
		}
	}
	return nil
}

// ------------------------------------------------------------------ pull

// Pull applies the journal to the Remote tree until caught up, starting
// with a full listing when there is no cursor or the server asks for a
// reset (design.md §6.6).
func (e *Engine) Pull(ctx context.Context) error {
	cursor, ok, err := e.DB.GetInt(localdb.KeyCursor)
	if err != nil {
		return err
	}
	if !ok {
		if cursor, err = e.resync(ctx); err != nil {
			return err
		}
	}
	for {
		resp, err := e.Meta.ListChanges(ctx, &dbxv1.ListChangesRequest{NsId: e.NS, Cursor: cursor})
		if err != nil {
			return err
		}
		if resp.GetReset_() {
			e.Log.Warn("journal cursor reset by server, full resync")
			if cursor, err = e.resync(ctx); err != nil {
				return err
			}
			continue
		}
		changes := make([]localdb.RemoteChange, len(resp.GetChanges()))
		for i, c := range resp.GetChanges() {
			changes[i] = localdb.RemoteChange{
				Delete: c.GetOp() == "delete",
				Entry: localdb.RemoteEntry{
					FileID: c.GetFileId(), Path: c.GetPath(), IsDir: c.GetIsDir(), Rev: c.GetRev(),
					Size: c.GetSize(), ContentHash: c.GetContentHash(), Blocks: blocksOf(c.GetBlocks()),
					MtimeMs: c.GetClientMtimeUnixMs(), MountNS: c.GetMountNsId(),
				},
			}
		}
		if len(changes) > 0 || resp.GetNewCursor() != cursor {
			if err := e.DB.ApplyRemote(changes, resp.GetNewCursor()); err != nil {
				return err
			}
		}
		cursor = resp.GetNewCursor()
		if !resp.GetHasMore() {
			return nil
		}
	}
}

func (e *Engine) resync(ctx context.Context) (int64, error) {
	latest, err := e.Meta.GetLatestCursor(ctx, &dbxv1.GetLatestCursorRequest{NsId: e.NS})
	if err != nil {
		return 0, err
	}
	stream, err := e.Meta.ListFolder(ctx, &dbxv1.ListFolderRequest{NsId: e.NS, Path: dbxpath.Root, Recursive: true})
	if err != nil {
		return 0, err
	}
	var entries []localdb.RemoteEntry
	for {
		f, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
		entries = append(entries, localdb.RemoteEntry{
			FileID: f.GetFileId(), Path: f.GetPath(), IsDir: f.GetIsDir(), Rev: f.GetRev(), Size: f.GetSize(),
			ContentHash: f.GetContentHash(), Blocks: blocksOf(f.GetBlocks()), MtimeMs: f.GetClientMtimeUnixMs(),
			MountNS: f.GetMountNsId(),
		})
	}
	c := latest.GetCursor()
	return c, e.DB.ReplaceRemote(entries, c)
}

func blocksOf(refs []*dbxv1.BlockRef) []localdb.Block {
	out := make([]localdb.Block, len(refs))
	for i, r := range refs {
		out[i] = localdb.Block{Hash: r.GetHash(), Size: r.GetSize()}
	}
	return out
}

// --------------------------------------------------------------- execute

// abs maps a namespace path to the local disk, refusing anything that
// would leave the root.
func (e *Engine) abs(p string) (string, error) {
	rel := filepath.FromSlash(strings.TrimPrefix(p, "/"))
	if rel == "" || !filepath.IsLocal(rel) {
		return "", errors.New("unsafe path")
	}
	return filepath.Join(e.Root, rel), nil
}

// verify checks that abs is still what the planner saw.
func verify(abs string, n *LocalNode) error {
	info, st, err := lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return errStale
	}
	if err != nil {
		return err
	}
	if info.IsDir() != n.IsDir || (n.Stat.Inode != 0 && st.Inode != n.Stat.Inode) ||
		(!n.IsDir && (st.Size != n.Stat.Size || st.MtimeNs != n.Stat.MtimeNs)) {
		return errStale
	}
	return nil
}

// free checks that nothing is at abs, except the entry at from itself
// (a case-only rename on a case-insensitive file system).
func free(abs, from string) error {
	info, err := os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if from != "" {
		if src, err := os.Lstat(from); err == nil && os.SameFile(src, info) {
			return nil
		}
	}
	return errStale
}

func (e *Engine) exec(ctx context.Context, op Op) error {
	switch op.Kind {
	case OpMoveRemote:
		return e.moveRemote(ctx, op)
	case OpMoveLocal:
		return e.moveLocal(op)
	case OpDeleteRemote:
		return e.deleteRemote(ctx, op)
	case OpDeleteLocal:
		return e.deleteLocal(op)
	case OpForget:
		return e.DB.DeleteSynced(op.FileID)
	case OpMkdirLocal:
		return e.mkdirLocal(op.Remote, op.Replaces)
	case OpCreateFolder:
		return e.createFolder(ctx, op)
	case OpUpload:
		return e.upload(ctx, op)
	case OpDownload:
		return e.download(ctx, op.Remote, op.Local)
	case OpLink:
		return e.link(op)
	case OpConflict:
		return e.conflict(ctx, op)
	case OpEvict:
		return e.evict(ctx, op)
	}
	return fmt.Errorf("unknown op %v", op.Kind)
}

func (e *Engine) moveRemote(ctx context.Context, op Op) error {
	resp, err := e.Meta.MoveFile(ctx, &dbxv1.MoveFileRequest{NsId: e.NS, FileId: op.FileID, ParentRev: op.Remote.Rev, NewPath: op.To})
	if err != nil {
		return remoteErr(err)
	}
	if resp.GetStatus() == dbxv1.MoveFileResponse_CONFLICT {
		return errConflict
	}
	if err := e.DB.MoveRemoteTree(op.FileID, op.To, resp.GetRev()); err != nil {
		return err
	}
	return e.DB.MoveSyncedTree(op.FileID, op.To, resp.GetRev(), op.Local.Stat)
}

// remoteErr turns races the server reports as errors into errConflict.
func remoteErr(err error) error {
	switch status.Code(err) {
	case codes.NotFound, codes.AlreadyExists, codes.FailedPrecondition:
		return fmt.Errorf("%w: %v", errConflict, status.Convert(err).Message())
	}
	return err
}

func (e *Engine) moveLocal(op Op) error {
	from, err := e.abs(op.Local.Path)
	if err != nil {
		return err
	}
	to, err := e.abs(op.To)
	if err != nil {
		return err
	}
	if err := verify(from, op.Local); err != nil {
		return err
	}
	if err := free(to, from); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	if err := e.DB.MoveIndexTree(dbxpath.Lower(op.Local.Path), dbxpath.Lower(op.To)); err != nil {
		return err
	}
	// Following a remote rename: both sides agree on the new path now. A
	// local entry stepping aside for a conflict keeps its Synced path, so
	// the next round sees a local rename and uploads it (§7.8).
	if op.FileID != "" && op.Remote != nil && op.To == op.Remote.Path {
		_, st, err := lstat(to)
		if err != nil {
			return err
		}
		return e.DB.MoveSyncedTree(op.FileID, op.To, op.Remote.Rev, st)
	}
	return nil
}

func (e *Engine) deleteRemote(ctx context.Context, op Op) error {
	req := &dbxv1.DeleteFileRequest{NsId: e.NS, FileId: op.FileID, ParentRev: op.Remote.Rev}
	if op.Remote.IsDir {
		// The plan saw the subtree as of the cursor pulled this round;
		// anything newer inside makes the server refuse (design.md §6.4).
		c, _, err := e.DB.GetInt(localdb.KeyCursor)
		if err != nil {
			return err
		}
		req.Cursor = c
	}
	resp, err := e.Meta.DeleteFile(ctx, req)
	if err != nil {
		return remoteErr(err)
	}
	if resp.GetStatus() == dbxv1.DeleteFileResponse_CONFLICT {
		return errConflict
	}
	if err := e.DB.DeleteRemoteTree(op.FileID); err != nil {
		return err
	}
	return e.DB.DeleteSyncedTree(op.FileID)
}

func (e *Engine) deleteLocal(op Op) error {
	p, err := e.abs(op.Local.Path)
	if err != nil {
		return err
	}
	if err := verify(p, op.Local); err != nil {
		return err
	}
	if op.Local.IsDir {
		if err := removeEmptyDir(p); err != nil {
			return err
		}
	} else if err := os.Remove(p); err != nil {
		return err
	}
	if err := e.DB.UpdateIndex(nil, []string{dbxpath.Lower(op.Local.Path)}); err != nil {
		return err
	}
	return e.DB.DeleteSynced(op.FileID)
}

// removeEmptyDir removes a folder that holds nothing but ignored junk
// (.DS_Store and the like, design.md §7.5).
func removeEmptyDir(p string) error {
	entries, err := os.ReadDir(p)
	if err != nil {
		return err
	}
	for _, d := range entries {
		if !transfer.Ignored(d.Name()) || d.IsDir() {
			return errNotEmpty
		}
	}
	for _, d := range entries {
		if err := os.Remove(filepath.Join(p, d.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(p); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, fs.ErrExist) {
			return errNotEmpty
		}
		return err
	}
	return nil
}

func (e *Engine) mkdirLocal(r *localdb.RemoteEntry, replaces string) error {
	p, err := e.abs(r.Path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(p, 0o755); err != nil {
		return err
	}
	info, st, err := lstat(p)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errStale
	}
	return e.DB.PutSynced(localdb.SyncedEntry{FileID: r.FileID, Path: r.Path, IsDir: true, Rev: r.Rev, Local: st}, replaces)
}

func (e *Engine) createFolder(ctx context.Context, op Op) error {
	p, err := e.abs(op.Local.Path)
	if err != nil {
		return err
	}
	if err := verify(p, op.Local); err != nil {
		return err
	}
	resp, err := e.Meta.CreateFolder(ctx, &dbxv1.CreateFolderRequest{NsId: e.NS, Path: op.Local.Path})
	if err != nil {
		return remoteErr(err)
	}
	if err := e.DB.PutRemote(localdb.RemoteEntry{FileID: resp.GetFileId(), Path: op.Local.Path, IsDir: true, Rev: resp.GetRev()}); err != nil {
		return err
	}
	return e.DB.PutSynced(localdb.SyncedEntry{FileID: resp.GetFileId(), Path: op.Local.Path, IsDir: true,
		Rev: resp.GetRev(), Local: op.Local.Stat}, op.Replaces)
}

func (e *Engine) upload(ctx context.Context, op Op) error {
	p, err := e.abs(op.Local.Path)
	if err != nil {
		return err
	}
	hashed, err := transfer.HashFile(p)
	if errors.Is(err, transfer.ErrFileChanged) {
		return errBusy
	}
	if errors.Is(err, fs.ErrNotExist) {
		return errStale
	}
	if err != nil {
		return err
	}
	hash := hashed.ContentHash()
	if !bytes.Equal(hash, op.Local.Hash) {
		return errBusy // changed since the scan; the next scan sees it
	}
	var parentRev int64
	if op.FileID != "" {
		parentRev = op.Remote.Rev
	}
	up := &transfer.Uploader{Meta: e.Meta, HTTP: e.HTTP, NS: e.NS}
	resp, err := up.Commit(ctx, hashed, op.Local.Path, op.FileID, parentRev)
	if errors.Is(err, transfer.ErrFileChanged) {
		return errBusy
	}
	if err != nil {
		return remoteErr(err)
	}
	if resp.GetStatus() == dbxv1.CommitFileResponse_CONFLICT {
		return errConflict
	}
	blocks := make([]localdb.Block, len(hashed.Blocks))
	for i, b := range hashed.Blocks {
		blocks[i] = localdb.Block{Hash: append([]byte(nil), b.Hash[:]...), Size: b.Size}
	}
	st := statOf(p, hashed.Info)
	if err := e.DB.PutRemote(localdb.RemoteEntry{FileID: resp.GetFileId(), Path: op.Local.Path, Rev: resp.GetRev(),
		Size: hashed.Info.Size(), ContentHash: hash, Blocks: blocks, MtimeMs: hashed.Info.ModTime().UnixMilli()}); err != nil {
		return err
	}
	return e.DB.PutSynced(localdb.SyncedEntry{FileID: resp.GetFileId(), Path: op.Local.Path, Rev: resp.GetRev(),
		ContentHash: hash, Local: st}, op.Replaces)
}

// download fetches r into .sync-tmp and renames it onto r.Path, which must
// still be what the planner saw: absent when expect is nil, else expect
// (design.md §6.3 step 5).
func (e *Engine) download(ctx context.Context, r *localdb.RemoteEntry, expect *LocalNode) error {
	target, err := e.abs(r.Path)
	if err != nil {
		return err
	}
	check := func() error {
		if expect == nil {
			return free(target, "")
		}
		return verify(target, expect)
	}
	if err := check(); err != nil { // fail fast before transferring
		return err
	}
	entry := &dbxv1.FileEntry{FileId: r.FileID, Path: r.Path, Rev: r.Rev, Size: r.Size,
		ContentHash: r.ContentHash, ClientMtimeUnixMs: r.MtimeMs}
	for _, b := range r.Blocks {
		entry.Blocks = append(entry.Blocks, &dbxv1.BlockRef{Hash: b.Hash, Size: b.Size})
	}
	down := &transfer.Downloader{Meta: e.Meta, Blocks: e.Blocks, HTTP: e.HTTP, NS: e.NS}
	tmp, err := down.FetchResumable(ctx, entry, e.tmpDir(), partials{e.DB})
	if err != nil {
		if status.Code(err) == codes.NotFound || status.Code(err) == codes.PermissionDenied {
			return fmt.Errorf("%w: %v", errConflict, err) // the revision is gone; pull again
		}
		return err
	}
	defer os.Remove(tmp) // no-op after the rename
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	info, st, err := lstat(target)
	if err != nil {
		return err
	}
	if d := e.now().Sub(info.ModTime()); d > racyWindow || d < -racyWindow {
		if err := e.DB.UpdateIndex(map[string]localdb.IndexEntry{dbxpath.Lower(r.Path): {Stat: st, ContentHash: r.ContentHash}}, nil); err != nil {
			return err
		}
	}
	return e.DB.PutSynced(localdb.SyncedEntry{FileID: r.FileID, Path: r.Path, Rev: r.Rev, ContentHash: r.ContentHash, Local: st}, "")
}

func (e *Engine) link(op Op) error {
	r := op.Remote
	// The local spelling is recorded; if the server's differs, the next
	// round renames the local entry to match.
	return e.DB.PutSynced(localdb.SyncedEntry{FileID: r.FileID, Path: op.Local.Path, IsDir: r.IsDir, Rev: r.Rev,
		ContentHash: r.ContentHash, Local: op.Local.Stat}, "")
}

// conflict keeps both versions: the local one becomes a conflict copy (a
// new local file, uploaded next round) and the remote one takes its place.
func (e *Engine) conflict(ctx context.Context, op Op) error {
	from, err := e.abs(op.Local.Path)
	if err != nil {
		return err
	}
	to, err := e.abs(op.To)
	if err != nil {
		return err
	}
	if err := verify(from, op.Local); err != nil {
		return err
	}
	if err := free(to, ""); err != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	if err := e.DB.MoveIndexTree(dbxpath.Lower(op.Local.Path), dbxpath.Lower(op.To)); err != nil {
		return err
	}
	if op.Synced != nil {
		// The copy must not be mistaken for a rename of the synced entry.
		if err := e.DB.DeleteSynced(op.Synced.FileID); err != nil {
			return err
		}
	}
	e.Log.Info("conflict: kept local version as a conflict copy", "file_id", op.FileID)
	if op.Remote.IsDir {
		return e.mkdirLocal(op.Remote, "")
	}
	return e.download(ctx, op.Remote, nil)
}

// evict moves a local change a viewer cannot upload out of the sync
// root's namespace, into EvictDir (keeping its path, with a free name),
// and then fetches the server's version into the freed path if there is
// one (design.md §8.4).
func (e *Engine) evict(ctx context.Context, op Op) error {
	if e.EvictDir == "" {
		return errors.New("no folder for unsyncable changes")
	}
	from, err := e.abs(op.Local.Path)
	if err != nil {
		return err
	}
	rel := filepath.FromSlash(strings.TrimPrefix(op.Local.Path, "/"))
	if !filepath.IsLocal(rel) {
		return errors.New("unsafe path")
	}
	if err := verify(from, op.Local); err != nil {
		return err
	}
	to := filepath.Join(e.EvictDir, rel)
	ext := filepath.Ext(to)
	if op.Local.IsDir {
		ext = ""
	}
	stem := strings.TrimSuffix(to, ext)
	for n := 2; ; n++ {
		if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
			break
		} else if err != nil {
			return err
		}
		to = fmt.Sprintf("%s %d%s", stem, n, ext)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	k := dbxpath.Lower(op.Local.Path)
	idx, err := e.DB.Index()
	if err != nil {
		return err
	}
	var gone []string
	for p := range idx {
		if dbxpath.IsWithin(p, k) {
			gone = append(gone, p)
		}
	}
	if err := e.DB.UpdateIndex(nil, gone); err != nil {
		return err
	}
	e.Log.Info("read-only: moved a local change to the unsyncable changes folder", "file_id", op.FileID)
	if op.Synced != nil && op.Remote == nil {
		if err := e.DB.DeleteSyncedTree(op.Synced.FileID); err != nil {
			return err
		}
	}
	if op.Remote == nil {
		return nil
	}
	if op.Remote.IsDir {
		return e.mkdirLocal(op.Remote, "")
	}
	return e.download(ctx, op.Remote, nil)
}

// Status is a snapshot for `client status`.
func Status(db *localdb.DB) (map[string]string, error) {
	out := map[string]string{}
	for _, k := range []string{localdb.KeySyncRoot, localdb.KeyNS, localdb.KeyCursor, localdb.KeyPendingDeletes,
		localdb.KeyPendingDeletePaths, localdb.KeyApprovedDeletes, localdb.KeyRejectedDeletes} {
		v, err := db.Get(k)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	s, err := db.Synced()
	if err != nil {
		return nil, err
	}
	out["synced_entries"] = strconv.Itoa(len(s))
	ex, err := db.Excluded()
	if err != nil {
		return nil, err
	}
	out["excluded"] = strconv.Itoa(len(ex))
	return out, nil
}
