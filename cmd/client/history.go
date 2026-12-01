package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"dropboxlike/internal/dbxpath"
	"dropboxlike/internal/localdb"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Version history, trash and selective sync (design.md §6.7, §7.7).

// resolveRemote connects and maps a sync-root path to its namespace.
func (a *app) resolveRemote(ctx context.Context, p string) (*server, int64, string, error) {
	s, err := a.connect(ctx)
	if err != nil {
		return nil, 0, "", err
	}
	ns, inner, _, err := s.table.resolve(p)
	if err != nil {
		s.Close()
		return nil, 0, "", err
	}
	return s, ns, inner, nil
}

func when(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return time.UnixMilli(ms).Local().Format("2006-01-02 15:04:05")
}

func (a *app) history(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageError("history: want REMOTE_PATH")
	}
	s, ns, inner, err := a.resolveRemote(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	defer s.Close()
	resp, err := s.meta.ListRevisions(ctx, &dbxv1.ListRevisionsRequest{NsId: ns, Path: inner})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s (file %s)\n", s.table.outer(ns, resp.GetPath()), resp.GetFileId())
	fmt.Fprintf(a.stdout, "%8s  %-19s  %12s  %-8s  %s\n", "REV", "TIME", "SIZE", "OP", "DEVICE")
	for _, r := range resp.GetRevisions() {
		mark := ""
		if r.GetRev() == resp.GetLatestRev() {
			mark = "  (current)"
		}
		fmt.Fprintf(a.stdout, "%8d  %-19s  %12d  %-8s  %s%s\n", r.GetRev(), when(r.GetCreatedUnixMs()), r.GetSize(),
			r.GetOp(), r.GetDeviceName(), mark)
	}
	return nil
}

func (a *app) restore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return usageError("restore: want REMOTE_PATH REV")
	}
	rev, err := strconv.ParseInt(fs.Arg(1), 10, 64)
	if err != nil || rev <= 0 {
		return usageError("restore: REV must be a revision number from `client history`")
	}
	s, ns, inner, err := a.resolveRemote(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	defer s.Close()
	cur, err := s.meta.ListRevisions(ctx, &dbxv1.ListRevisionsRequest{NsId: ns, Path: inner, Limit: 1})
	if err != nil {
		return err
	}
	resp, err := s.meta.RestoreRevision(ctx, &dbxv1.RestoreRevisionRequest{NsId: ns, FileId: cur.GetFileId(), Rev: rev, ParentRev: cur.GetLatestRev()})
	if err != nil {
		return err
	}
	switch {
	case resp.GetStatus() == dbxv1.RestoreRevisionResponse_CONFLICT:
		return errors.New("the file changed meanwhile; check `client history` and try again")
	case resp.GetStatus() == dbxv1.RestoreRevisionResponse_QUOTA_EXCEEDED:
		return errors.New("not enough quota to restore")
	case resp.GetRestored() == 0:
		fmt.Fprintf(a.stdout, "revision %d is already the current content\n", rev)
	default:
		fmt.Fprintf(a.stdout, "restored %s to revision %d (new revision %d)\n", s.table.outer(ns, resp.GetPath()), rev, resp.GetRev())
	}
	return nil
}

func (a *app) trash(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("trash", flag.ContinueOnError)
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return usageError("trash: want at most one REMOTE_DIR")
	}
	dir := "/"
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}
	s, ns, inner, err := a.resolveRemote(ctx, dir)
	if err != nil {
		return err
	}
	defer s.Close()
	resp, err := s.meta.ListDeleted(ctx, &dbxv1.ListDeletedRequest{NsId: ns, Path: inner})
	if err != nil {
		return err
	}
	if len(resp.GetEntries()) == 0 {
		fmt.Fprintln(a.stdout, "trash is empty")
		return nil
	}
	fmt.Fprintf(a.stdout, "%-19s  %12s  %s\n", "DELETED", "SIZE", "PATH")
	for _, e := range resp.GetEntries() {
		size, name := strconv.FormatInt(e.GetSize(), 10), s.table.outer(ns, e.GetPath())
		if e.GetIsDir() {
			size, name = fmt.Sprintf("%d items", e.GetEntries()), name+"/"
		}
		fmt.Fprintf(a.stdout, "%-19s  %12s  %s\n", when(e.GetDeletedUnixMs()), size, name)
	}
	fmt.Fprintln(a.stdout, "restore with `client undelete PATH`; entries are kept for 30 days")
	return nil
}

func (a *app) undelete(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("undelete", flag.ContinueOnError)
	to := fs.String("to", "", "restore to this path instead")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageError("undelete: want REMOTE_PATH")
	}
	p, err := dbxpath.Clean(fs.Arg(0))
	if err != nil || p == dbxpath.Root {
		return usageError("undelete: invalid REMOTE_PATH")
	}
	s, ns, inner, err := a.resolveRemote(ctx, p)
	if err != nil {
		return err
	}
	defer s.Close()
	if inner == dbxpath.Root {
		return errors.New("that is a shared folder; mount it again with `client mount`")
	}
	target := ""
	if *to != "" {
		tns, tinner, _, err := s.table.resolve(*to)
		if err != nil {
			return err
		}
		if tns != ns {
			return errors.New("--to must be in the same shared folder (or outside shared folders) as the deleted entry")
		}
		target = tinner
	}
	p = inner
	list, err := s.meta.ListDeleted(ctx, &dbxv1.ListDeletedRequest{NsId: ns, Path: dbxpath.Parent(p)})
	if err != nil {
		return err
	}
	var hit *dbxv1.DeletedEntry
	for _, e := range list.GetEntries() { // newest first
		if dbxpath.Lower(e.GetPath()) == dbxpath.Lower(p) {
			hit = e
			break
		}
	}
	if hit == nil {
		return fmt.Errorf("%s is not in the trash (see `client trash`)", s.table.outer(ns, p))
	}
	resp, err := s.meta.RestoreRevision(ctx, &dbxv1.RestoreRevisionRequest{NsId: ns, FileId: hit.GetFileId(),
		ParentRev: hit.GetLatestRev(), Path: target})
	if err != nil {
		return err
	}
	switch resp.GetStatus() {
	case dbxv1.RestoreRevisionResponse_CONFLICT:
		return errors.New("something else is at that path now; use --to PATH to restore elsewhere")
	case dbxv1.RestoreRevisionResponse_QUOTA_EXCEEDED:
		return errors.New("not enough quota to restore")
	}
	fmt.Fprintf(a.stdout, "restored %s (%d entries)\n", s.table.outer(ns, resp.GetPath()), resp.GetRestored())
	return nil
}

// ---------------------------------------------------------- selective sync

func (a *app) syncingDB() (*localdb.DB, error) {
	db, err := a.stateDB()
	if err != nil {
		return nil, err
	}
	if root, err := db.Get(localdb.KeySyncRoot); err != nil || root == "" {
		db.Close()
		if err == nil {
			err = errors.New("not syncing yet: run `client sync LOCAL_DIR` first")
		}
		return nil, err
	}
	return db, nil
}

// namespaceDB opens the state of the namespace holding p (a sync-root
// path): the root's, or an attached shared folder's. It returns p's path
// inside that namespace and a function that closes what was opened.
func (a *app) namespaceDB(p string) (db *localdb.DB, inner string, mount *mountPoint, done func(), err error) {
	root, err := a.syncingDB()
	if err != nil {
		return nil, "", nil, nil, err
	}
	mounts, err := a.mountDBs(root)
	if err != nil {
		root.Close()
		return nil, "", nil, nil, err
	}
	closeAll := func() { closeMounts(mounts); root.Close() }
	t, err := localTable(root, mounts)
	if err != nil {
		closeAll()
		return nil, "", nil, nil, err
	}
	ns, inner, m, err := t.resolve(p)
	if err != nil {
		closeAll()
		return nil, "", nil, nil, err
	}
	db = root
	for _, md := range mounts {
		if md.ns == ns {
			db = md.db
		}
	}
	return db, inner, m, func() {
		if db != root {
			_ = root.BumpControl() // the daemon polls the root database
		}
		closeAll()
	}, nil
}

func (a *app) exclude(args []string, exclude bool) error {
	name := "include"
	if exclude {
		name = "exclude"
	}
	if len(args) != 1 {
		return usageError(name + ": want REMOTE_DIR")
	}
	if p, err := dbxpath.Clean(args[0]); err != nil || p == dbxpath.Root {
		return usageError(name + ": invalid REMOTE_DIR")
	}
	db, p, m, done, err := a.namespaceDB(args[0])
	if err != nil {
		return err
	}
	defer done()
	if m != nil && p == dbxpath.Root {
		return errors.New("that is a shared folder: to stop syncing it, `client leave` it or delete it locally (unmounts it; `client mount` brings it back)")
	}
	outer := func(inner string) string {
		if m == nil {
			return inner
		}
		return m.path + inner
	}
	remote, err := db.Remote()
	if err != nil {
		return err
	}
	if !exclude {
		ex, err := db.Excluded()
		if err != nil {
			return err
		}
		for id, stored := range ex {
			cur := stored
			if r, ok := remote[id]; ok {
				cur = r.Path
			}
			if dbxpath.Lower(cur) == dbxpath.Lower(p) || dbxpath.Lower(stored) == dbxpath.Lower(p) {
				if err := db.SetExcluded(id, "", false); err != nil {
					return err
				}
				fmt.Fprintf(a.stdout, "%s will be synced to this device again\n", outer(cur))
				return nil
			}
		}
		return fmt.Errorf("%s is not excluded (see `client excluded`)", args[0])
	}
	for id, r := range remote {
		if dbxpath.Lower(r.Path) != dbxpath.Lower(p) {
			continue
		}
		if !r.IsDir {
			return fmt.Errorf("%s is a file; only folders can be excluded", outer(r.Path))
		}
		if r.MountNS != 0 {
			return errors.New("that is a shared folder: to stop syncing it, `client leave` it or delete it locally")
		}
		if err := db.SetExcluded(id, r.Path, true); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "%s stays on the server but leaves this device; unsynced local changes in it are kept as a conflict copy\n", outer(r.Path))
		return nil
	}
	return fmt.Errorf("no folder %s on the server (as of the last sync)", args[0])
}

func (a *app) listExcluded(args []string) error {
	if len(args) != 0 {
		return usageError("excluded takes no arguments")
	}
	root, err := a.syncingDB()
	if err != nil {
		return err
	}
	defer root.Close()
	mounts, err := a.mountDBs(root)
	if err != nil {
		return err
	}
	defer closeMounts(mounts)
	var paths []string
	collect := func(db *localdb.DB, prefix string) error {
		ex, err := db.Excluded()
		if err != nil {
			return err
		}
		remote, err := db.Remote()
		if err != nil {
			return err
		}
		for id, stored := range ex {
			if r, ok := remote[id]; ok {
				stored = r.Path
			}
			paths = append(paths, prefix+stored)
		}
		return nil
	}
	if err := collect(root, ""); err != nil {
		return err
	}
	for _, m := range mounts {
		if err := collect(m.db, m.path); err != nil {
			return err
		}
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		fmt.Fprintln(a.stdout, "nothing is excluded; every folder syncs to this device")
	}
	for _, p := range paths {
		fmt.Fprintln(a.stdout, p+"/")
	}
	return nil
}

// decideDeletes records the user's answer to the paused mass deletes of
// every namespace.
func (a *app) decideDeletes(args []string, approve bool) error {
	name, key := "reject-deletes", localdb.KeyRejectedDeletes
	if approve {
		name, key = "approve-deletes", localdb.KeyApprovedDeletes
	}
	if len(args) != 0 {
		return usageError(name + " takes no arguments")
	}
	root, err := a.stateDB()
	if err != nil {
		return err
	}
	defer root.Close()
	mounts, err := a.mountDBs(root)
	if err != nil {
		return err
	}
	defer closeMounts(mounts)
	dbs := []*localdb.DB{root}
	for _, m := range mounts {
		dbs = append(dbs, m.db)
	}
	var total int64
	for _, db := range dbs {
		n, ok, err := db.GetInt(localdb.KeyPendingDeletes)
		if err != nil {
			return err
		}
		if !ok || n == 0 {
			continue
		}
		if err := db.SetControl(key, strconv.FormatInt(n, 10)); err != nil {
			return err
		}
		total += n
	}
	if total == 0 {
		fmt.Fprintln(a.stdout, "no paused deletes")
		return nil
	}
	if err := root.BumpControl(); err != nil {
		return err
	}
	if approve {
		fmt.Fprintf(a.stdout, "approved %d deletes; the running sync applies them within seconds\n", total)
	} else {
		fmt.Fprintf(a.stdout, "kept %d entries on the server; the running sync downloads them back within seconds\n", total)
	}
	return nil
}

func pendingPaths(v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, "\n")
}
