package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"google.golang.org/grpc"

	"dropboxlike/internal/clientapi"
	"dropboxlike/internal/dbxpath"
	"dropboxlike/internal/localdb"
	"dropboxlike/internal/syncengine"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Shared folders (design.md §8). Paths given to commands are paths under
// the sync root; mount points map them to (namespace, path inside it).

// mountTable maps sync-root paths to namespaces through mount points.
type mountTable struct {
	root   int64
	mounts []mountPoint // longest path first
}

type mountPoint struct {
	ns   int64
	path string // in the root namespace
	info *dbxv1.NamespaceInfo
}

func (t *mountTable) add(m mountPoint) {
	t.mounts = append(t.mounts, m)
	slices.SortFunc(t.mounts, func(a, b mountPoint) int { return len(b.path) - len(a.path) })
}

// resolve returns the namespace holding p and p's path inside it; mount
// is set when p is in a mounted namespace.
func (t *mountTable) resolve(p string) (ns int64, inner string, mount *mountPoint, err error) {
	c, err := dbxpath.Clean(p)
	if err != nil {
		return 0, "", nil, usageError(fmt.Sprintf("invalid path %q", p))
	}
	k := dbxpath.Lower(c)
	for i, m := range t.mounts {
		if dbxpath.IsWithin(k, dbxpath.Lower(m.path)) {
			rest := string([]rune(c)[len([]rune(m.path)):])
			if rest == "" {
				rest = dbxpath.Root
			}
			return m.ns, rest, &t.mounts[i], nil
		}
	}
	return t.root, c, nil, nil
}

// outer turns a path inside ns back into a sync-root path.
func (t *mountTable) outer(ns int64, inner string) string {
	for _, m := range t.mounts {
		if m.ns == ns {
			if inner == dbxpath.Root {
				return m.path
			}
			return m.path + inner
		}
	}
	return inner
}

// server is a connection with the clients and mount table commands use.
type server struct {
	conn    *grpc.ClientConn
	meta    dbxv1.MetadataServiceClient
	blocks  dbxv1.BlockServiceClient
	sharing dbxv1.SharingServiceClient
	cred    clientapi.Credentials
	nss     []*dbxv1.NamespaceInfo
	table   *mountTable
}

func (s *server) Close() { s.conn.Close() }

// connect dials the server and loads the caller's mount points.
func (a *app) connect(ctx context.Context) (*server, error) {
	sess, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return nil, err
	}
	s := &server{conn: conn, meta: dbxv1.NewMetadataServiceClient(conn), blocks: dbxv1.NewBlockServiceClient(conn),
		sharing: dbxv1.NewSharingServiceClient(conn), cred: sess.Credentials()}
	resp, err := s.sharing.ListNamespaces(ctx, &dbxv1.ListNamespacesRequest{})
	if err != nil {
		conn.Close()
		return nil, err
	}
	s.nss = resp.GetNamespaces()
	s.table = &mountTable{root: s.cred.RootNSID}
	for _, n := range s.nss {
		if n.GetMountPath() != "" {
			s.table.add(mountPoint{ns: n.GetNsId(), path: n.GetMountPath(), info: n})
		}
	}
	return s, nil
}

// sharedFolder resolves a path that must be a mount point.
func (s *server) sharedFolder(p string) (*mountPoint, error) {
	_, inner, m, err := s.table.resolve(p)
	if err != nil {
		return nil, err
	}
	if m == nil || inner != dbxpath.Root {
		return nil, fmt.Errorf("%s is not a shared folder (see `client shares`)", p)
	}
	return m, nil
}

func (a *app) share(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError("share: want REMOTE_DIR")
	}
	s, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	if _, _, m, err := s.table.resolve(args[0]); err != nil {
		return err
	} else if m != nil {
		return errors.New("folders inside a shared folder cannot be shared")
	}
	resp, err := s.sharing.ShareFolder(ctx, &dbxv1.ShareFolderRequest{Path: args[0]})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "shared %s as namespace %d (%d entries moved); add people with `client invite %s EMAIL`\n",
		args[0], resp.GetNsId(), resp.GetMoved(), args[0])
	return nil
}

func (a *app) shares(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return usageError("shares takes no arguments")
	}
	s, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	fmt.Fprintf(a.stdout, "%6s  %-7s  %-24s  %s\n", "NS", "ROLE", "OWNER", "MOUNTED AT")
	n := 0
	for _, ns := range s.nss {
		if ns.GetKind() != "shared" {
			continue
		}
		n++
		at := ns.GetMountPath()
		if at == "" {
			at = fmt.Sprintf("(not mounted; `client mount %d`)", ns.GetNsId())
		}
		fmt.Fprintf(a.stdout, "%6d  %-7s  %-24s  %s\n", ns.GetNsId(), ns.GetRole(), ns.GetOwnerEmail(), at)
	}
	if n == 0 {
		fmt.Fprintln(a.stdout, "no shared folders; share one with `client share REMOTE_DIR`")
	}
	return nil
}

func (a *app) members(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError("members: want SHARED_DIR")
	}
	s, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	m, err := s.sharedFolder(args[0])
	if err != nil {
		return err
	}
	resp, err := s.sharing.ListMembers(ctx, &dbxv1.ListMembersRequest{NsId: m.ns})
	if err != nil {
		return err
	}
	for _, mb := range resp.GetMembers() {
		pending := ""
		if mb.GetPending() {
			pending = "  (invited, has not accepted)"
		}
		fmt.Fprintf(a.stdout, "%-7s  %s%s\n", mb.GetRole(), mb.GetEmail(), pending)
	}
	return nil
}

func (a *app) invite(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("invite", flag.ContinueOnError)
	role := fs.String("role", "editor", "editor or viewer")
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return usageError("invite: want SHARED_DIR EMAIL")
	}
	s, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	m, err := s.sharedFolder(fs.Arg(0))
	if err != nil {
		return err
	}
	resp, err := s.sharing.SetMember(ctx, &dbxv1.SetMemberRequest{NsId: m.ns, Email: fs.Arg(1), Role: *role})
	if err != nil {
		return err
	}
	if resp.GetInvited() {
		fmt.Fprintf(a.stdout, "invited %s as %s; the folder appears in their files once they accept\n", fs.Arg(1), *role)
	} else {
		fmt.Fprintf(a.stdout, "%s is now %s\n", fs.Arg(1), *role)
	}
	return nil
}

// invites lists the invitations to shared folders waiting for an answer.
func (a *app) invites(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return usageError("invites takes no arguments")
	}
	_, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	defer conn.Close()
	resp, err := dbxv1.NewSharingServiceClient(conn).ListInvites(ctx, &dbxv1.ListInvitesRequest{})
	if err != nil {
		return err
	}
	if len(resp.GetInvites()) == 0 {
		fmt.Fprintln(a.stdout, "no invitations")
		return nil
	}
	fmt.Fprintf(a.stdout, "%-8s  %-7s  %-16s  %-24s  %s\n", "NS_ID", "ROLE", "INVITED", "FROM", "FOLDER")
	for _, i := range resp.GetInvites() {
		fmt.Fprintf(a.stdout, "%-8d  %-7s  %-16s  %-24s  %s\n", i.GetNsId(), i.GetRole(), msTime(i.GetCreatedUnixMs()), i.GetOwnerEmail(), i.GetName())
	}
	fmt.Fprintln(a.stdout, "\nrun `client accept NS_ID [REMOTE_PATH]` or `client decline NS_ID`")
	return nil
}

// answerInvite accepts (mounting the folder) or declines an invitation.
func (a *app) answerInvite(ctx context.Context, args []string, accept bool) error {
	name := "decline"
	if accept {
		name = "accept"
	}
	if len(args) < 1 || len(args) > 2 || (!accept && len(args) != 1) {
		if accept {
			return usageError("accept: want NS_ID [REMOTE_PATH]")
		}
		return usageError("decline: want NS_ID")
	}
	var ns int64
	if _, err := fmt.Sscan(args[0], &ns); err != nil || ns <= 0 {
		return usageError(name + ": NS_ID must be a namespace id from `client invites`")
	}
	_, conn, err := clientapi.Connect(a.configDir)
	if err != nil {
		return err
	}
	defer conn.Close()
	sharing := dbxv1.NewSharingServiceClient(conn)
	if !accept {
		if _, err := sharing.DeclineInvite(ctx, &dbxv1.DeclineInviteRequest{NsId: ns}); err != nil {
			return err
		}
		fmt.Fprintln(a.stdout, "invitation declined")
		return nil
	}
	req := &dbxv1.AcceptInviteRequest{NsId: ns}
	if len(args) == 2 {
		req.Path = args[1]
	}
	resp, err := sharing.AcceptInvite(ctx, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "joined; the shared folder is at %s and syncs on the next round\n", resp.GetPath())
	return nil
}

func (a *app) removeMember(ctx context.Context, args []string, leave bool) error {
	name, want := "remove-member", 2
	if leave {
		name, want = "leave", 1
	}
	if len(args) != want {
		if leave {
			return usageError("leave: want SHARED_DIR")
		}
		return usageError("remove-member: want SHARED_DIR EMAIL")
	}
	s, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	m, err := s.sharedFolder(args[0])
	if err != nil {
		return err
	}
	req := &dbxv1.RemoveMemberRequest{NsId: m.ns}
	if !leave {
		req.Email = args[1]
	}
	if _, err := s.sharing.RemoveMember(ctx, req); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if leave {
		fmt.Fprintf(a.stdout, "left %s; unchanged local copies are removed on the next sync, your changes are kept\n", args[0])
	} else {
		fmt.Fprintf(a.stdout, "removed %s from %s (or withdrew their invitation)\n", args[1], args[0])
	}
	return nil
}

func (a *app) unshare(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError("unshare: want SHARED_DIR")
	}
	s, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	m, err := s.sharedFolder(args[0])
	if err != nil {
		return err
	}
	resp, err := s.sharing.Unshare(ctx, &dbxv1.UnshareRequest{NsId: m.ns})
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s is no longer shared: %d member(s) removed, contents are in %s\n",
		args[0], resp.GetMembersRemoved(), resp.GetPath())
	return nil
}

func (a *app) mount(ctx context.Context, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return usageError("mount: want NS_ID [REMOTE_PATH]")
	}
	var ns int64
	if _, err := fmt.Sscan(args[0], &ns); err != nil || ns <= 0 {
		return usageError("mount: NS_ID must be a namespace id from `client shares`")
	}
	req := &dbxv1.MountRequest{NsId: ns}
	if len(args) == 2 {
		req.Path = args[1]
	}
	s, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	resp, err := s.sharing.Mount(ctx, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "mounted namespace %d at %s\n", ns, resp.GetPath())
	return nil
}

// ------------------------------------------------------ local namespaces

// mountDB is the state database of an attached namespace.
type mountDB struct {
	ns   int64
	path string // mount point, as of the last sync
	db   *localdb.DB
}

func closeMounts(ms []mountDB) {
	for _, m := range ms {
		m.db.Close()
	}
}

// mountDBs opens the databases of the namespaces the sync daemon has
// attached, as recorded in the root namespace's database.
func (a *app) mountDBs(root *localdb.DB) ([]mountDB, error) {
	ms, err := root.Mounts()
	if err != nil {
		return nil, err
	}
	remote, err := root.Remote()
	if err != nil {
		return nil, err
	}
	var out []mountDB
	for ns, id := range ms {
		p := syncengine.NSDBPath(a.configDir, ns)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		db, err := localdb.Open(p)
		if err != nil {
			closeMounts(out)
			return nil, err
		}
		out = append(out, mountDB{ns: ns, path: remote[id].Path, db: db})
	}
	slices.SortFunc(out, func(a, b mountDB) int { return strings.Compare(a.path, b.path) })
	return out, nil
}

// localTable is the mount table as of the last sync, for commands that
// work offline.
func localTable(root *localdb.DB, mounts []mountDB) (*mountTable, error) {
	ns, _, err := root.GetInt(localdb.KeyNS)
	if err != nil {
		return nil, err
	}
	t := &mountTable{root: ns}
	for _, m := range mounts {
		t.add(mountPoint{ns: m.ns, path: m.path})
	}
	return t, nil
}
