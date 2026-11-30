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

	"dropboxlike/internal/clientapi"
	"dropboxlike/internal/dbxpath"
	"dropboxlike/internal/localdb"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Version history, trash and selective sync (design.md §6.7, §7.7).

func (a *app) metaClient() (dbxv1.MetadataServiceClient, int64, func(), error) {
	sess, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return nil, 0, nil, err
	}
	return dbxv1.NewMetadataServiceClient(conn), sess.Credentials().RootNSID, func() { conn.Close() }, nil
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
	meta, ns, closeFn, err := a.metaClient()
	if err != nil {
		return err
	}
	defer closeFn()
	resp, err := meta.ListRevisions(ctx, &dbxv1.ListRevisionsRequest{NsId: ns, Path: fs.Arg(0)})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s (file %s)\n", resp.GetPath(), resp.GetFileId())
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
	meta, ns, closeFn, err := a.metaClient()
	if err != nil {
		return err
	}
	defer closeFn()
	cur, err := meta.ListRevisions(ctx, &dbxv1.ListRevisionsRequest{NsId: ns, Path: fs.Arg(0), Limit: 1})
	if err != nil {
		return err
	}
	resp, err := meta.RestoreRevision(ctx, &dbxv1.RestoreRevisionRequest{NsId: ns, FileId: cur.GetFileId(), Rev: rev, ParentRev: cur.GetLatestRev()})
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
		fmt.Fprintf(a.stdout, "restored %s to revision %d (new revision %d)\n", resp.GetPath(), rev, resp.GetRev())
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
	meta, ns, closeFn, err := a.metaClient()
	if err != nil {
		return err
	}
	defer closeFn()
	resp, err := meta.ListDeleted(ctx, &dbxv1.ListDeletedRequest{NsId: ns, Path: dir})
	if err != nil {
		return err
	}
	if len(resp.GetEntries()) == 0 {
		fmt.Fprintln(a.stdout, "trash is empty")
		return nil
	}
	fmt.Fprintf(a.stdout, "%-19s  %12s  %s\n", "DELETED", "SIZE", "PATH")
	for _, e := range resp.GetEntries() {
		size, name := strconv.FormatInt(e.GetSize(), 10), e.GetPath()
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
	meta, ns, closeFn, err := a.metaClient()
	if err != nil {
		return err
	}
	defer closeFn()
	list, err := meta.ListDeleted(ctx, &dbxv1.ListDeletedRequest{NsId: ns, Path: dbxpath.Parent(p)})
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
		return fmt.Errorf("%s is not in the trash (see `client trash`)", p)
	}
	resp, err := meta.RestoreRevision(ctx, &dbxv1.RestoreRevisionRequest{NsId: ns, FileId: hit.GetFileId(),
		ParentRev: hit.GetLatestRev(), Path: *to})
	if err != nil {
		return err
	}
	switch resp.GetStatus() {
	case dbxv1.RestoreRevisionResponse_CONFLICT:
		return errors.New("something else is at that path now; use --to PATH to restore elsewhere")
	case dbxv1.RestoreRevisionResponse_QUOTA_EXCEEDED:
		return errors.New("not enough quota to restore")
	}
	fmt.Fprintf(a.stdout, "restored %s (%d entries)\n", resp.GetPath(), resp.GetRestored())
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

func (a *app) exclude(args []string, exclude bool) error {
	name := "include"
	if exclude {
		name = "exclude"
	}
	if len(args) != 1 {
		return usageError(name + ": want REMOTE_DIR")
	}
	p, err := dbxpath.Clean(args[0])
	if err != nil || p == dbxpath.Root {
		return usageError(name + ": invalid REMOTE_DIR")
	}
	db, err := a.syncingDB()
	if err != nil {
		return err
	}
	defer db.Close()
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
				fmt.Fprintf(a.stdout, "%s will be synced to this device again\n", cur)
				return nil
			}
		}
		return fmt.Errorf("%s is not excluded (see `client excluded`)", p)
	}
	for id, r := range remote {
		if dbxpath.Lower(r.Path) != dbxpath.Lower(p) {
			continue
		}
		if !r.IsDir {
			return fmt.Errorf("%s is a file; only folders can be excluded", r.Path)
		}
		if err := db.SetExcluded(id, r.Path, true); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "%s stays on the server but leaves this device; unsynced local changes in it are kept as a conflict copy\n", r.Path)
		return nil
	}
	return fmt.Errorf("no folder %s on the server (as of the last sync)", p)
}

func (a *app) listExcluded(args []string) error {
	if len(args) != 0 {
		return usageError("excluded takes no arguments")
	}
	db, err := a.syncingDB()
	if err != nil {
		return err
	}
	defer db.Close()
	ex, err := db.Excluded()
	if err != nil {
		return err
	}
	remote, err := db.Remote()
	if err != nil {
		return err
	}
	var paths []string
	for id, stored := range ex {
		if r, ok := remote[id]; ok {
			stored = r.Path
		}
		paths = append(paths, stored)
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

// decideDeletes records the user's answer to a paused mass delete.
func (a *app) decideDeletes(args []string, approve bool) error {
	name, key := "reject-deletes", localdb.KeyRejectedDeletes
	if approve {
		name, key = "approve-deletes", localdb.KeyApprovedDeletes
	}
	if len(args) != 0 {
		return usageError(name + " takes no arguments")
	}
	db, err := a.stateDB()
	if err != nil {
		return err
	}
	defer db.Close()
	n, ok, err := db.GetInt(localdb.KeyPendingDeletes)
	if err != nil {
		return err
	}
	if !ok || n == 0 {
		fmt.Fprintln(a.stdout, "no paused deletes")
		return nil
	}
	if err := db.SetControl(key, strconv.FormatInt(n, 10)); err != nil {
		return err
	}
	if approve {
		fmt.Fprintf(a.stdout, "approved %d deletes; the running sync applies them within seconds\n", n)
	} else {
		fmt.Fprintf(a.stdout, "kept %d entries on the server; the running sync downloads them back within seconds\n", n)
	}
	return nil
}

func pendingPaths(v string) []string {
	if v == "" {
		return nil
	}
	return strings.Split(v, "\n")
}
