package e2e

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/syncengine"
	"dropboxlike/internal/transfer"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

func (c *client) sharing() dbxv1.SharingServiceClient { return dbxv1.NewSharingServiceClient(c.conn) }

func (c *client) share(path string) *dbxv1.ShareFolderResponse {
	c.t.Helper()
	r, err := c.sharing().ShareFolder(ctx(c.t), &dbxv1.ShareFolderRequest{Path: path})
	if err != nil {
		c.t.Fatalf("share %s: %v", path, err)
	}
	return r
}

func (c *client) setMember(ns int64, email, role string) *dbxv1.SetMemberResponse {
	c.t.Helper()
	r, err := c.sharing().SetMember(ctx(c.t), &dbxv1.SetMemberRequest{NsId: ns, Email: email, Role: role})
	if err != nil {
		c.t.Fatalf("set member %s: %v", email, err)
	}
	return r
}

// addMember invites m and accepts the invitation as m (design.md §8.1).
func (c *client) addMember(ns int64, m *client, role string) *dbxv1.MountResponse {
	c.t.Helper()
	if r := c.setMember(ns, m.email, role); !r.GetInvited() {
		c.t.Fatalf("invite %s: %+v", m.email, r)
	}
	r, err := m.sharing().AcceptInvite(ctx(c.t), &dbxv1.AcceptInviteRequest{NsId: ns})
	if err != nil {
		c.t.Fatalf("%s accepts: %v", m.email, err)
	}
	return r
}

func (c *client) namespace(ns int64) *dbxv1.NamespaceInfo {
	c.t.Helper()
	r, err := c.sharing().ListNamespaces(ctx(c.t), &dbxv1.ListNamespacesRequest{})
	if err != nil {
		c.t.Fatal(err)
	}
	for _, n := range r.GetNamespaces() {
		if n.GetNsId() == ns {
			return n
		}
	}
	return nil
}

// listNS lists a namespace recursively; err is the stream's error.
func (c *client) listNS(ns int64) (map[string]*dbxv1.FileEntry, error) {
	stream, err := c.meta.ListFolder(ctx(c.t), &dbxv1.ListFolderRequest{NsId: ns, Path: "/", Recursive: true})
	if err != nil {
		return nil, err
	}
	out := map[string]*dbxv1.FileEntry{}
	for {
		e, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out[e.GetPath()] = e
	}
}

func wantCode(t *testing.T, err error, code codes.Code, what string) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("%s: got %v, want %v", what, err, code)
	}
}

// TestSharingServer covers the server side of design.md §8.1–8.2: sharing
// moves a folder into a new namespace keeping file ids and history, the
// folder becomes a mount point, and roles are enforced.
func TestSharingServer(t *testing.T) {
	e := newEnv(t)
	for _, u := range []string{"alice@example.com", "bob@example.com", "carol@example.com"} {
		e.register(u)
	}
	a := e.login("alice@example.com", "a")
	b := e.login("bob@example.com", "b")
	c := e.login("carol@example.com", "c")
	cx := ctx(t)

	for _, p := range []string{"/proj", "/proj/docs"} {
		if _, err := a.meta.CreateFolder(cx, &dbxv1.CreateFolderRequest{NsId: a.ns, Path: p}); err != nil {
			t.Fatal(err)
		}
	}
	spec := a.commit(&dbxv1.CommitFileRequest{Path: "/proj/spec.md"}, []byte("spec v1"))
	a.commit(&dbxv1.CommitFileRequest{Path: "/proj/docs/x.txt"}, []byte("x"))
	a.commit(&dbxv1.CommitFileRequest{Path: "/keep.txt"}, []byte("keep"))
	cur, err := a.meta.GetLatestCursor(cx, &dbxv1.GetLatestCursorRequest{NsId: a.ns})
	must(t, err)

	sh := a.share("/proj")
	ns := sh.GetNsId()
	if sh.GetMoved() != 3 {
		t.Fatalf("moved %d entries, want 3", sh.GetMoved())
	}

	// The root keeps a mount point and nothing under it.
	root := a.list("/")
	if root["/proj"].GetMountNsId() != ns || root["/proj/spec.md"] != nil || root["/keep.txt"] == nil {
		t.Fatalf("root after share: %v", keys(root))
	}
	// The entries keep their ids (and history) in the shared namespace.
	shared, err := a.listNS(ns)
	must(t, err)
	if shared["/spec.md"].GetFileId() != spec.GetFileId() || shared["/docs/x.txt"] == nil || len(shared) != 3 {
		t.Fatalf("shared namespace: %v", keys(shared))
	}
	revs, err := a.meta.ListRevisions(cx, &dbxv1.ListRevisionsRequest{NsId: ns, Path: "/spec.md"})
	must(t, err)
	if len(revs.GetRevisions()) != 1 || revs.GetRevisions()[0].GetRev() != spec.GetRev() {
		t.Fatalf("history did not move: %+v", revs.GetRevisions())
	}
	// The root journal tells clients: three deletes, then the mount.
	ch, err := a.meta.ListChanges(cx, &dbxv1.ListChangesRequest{NsId: a.ns, Cursor: cur.GetCursor()})
	must(t, err)
	var ops []string
	for _, x := range ch.GetChanges() {
		ops = append(ops, x.GetOp()+" "+x.GetPath())
	}
	last := ch.GetChanges()[len(ch.GetChanges())-1]
	if len(ops) != 4 || last.GetMountNsId() != ns || !last.GetIsDir() || last.GetPath() != "/proj" {
		t.Fatalf("root journal after share: %v", ops)
	}

	// Nothing can be written under a mount point in the root namespace.
	_, err = a.meta.CommitFile(cx, &dbxv1.CommitFileRequest{NsId: a.ns, Path: "/proj/new.txt"})
	wantCode(t, err, codes.FailedPrecondition, "commit under a mount")
	_, err = a.meta.CreateFolder(cx, &dbxv1.CreateFolderRequest{NsId: a.ns, Path: "/proj"})
	wantCode(t, err, codes.AlreadyExists, "create folder at a mount")
	_, err = a.sharing().ShareFolder(cx, &dbxv1.ShareFolderRequest{Path: "/proj"})
	wantCode(t, err, codes.FailedPrecondition, "share a mount again")

	// Members: outsiders see nothing.
	_, err = b.listNS(ns)
	wantCode(t, err, codes.PermissionDenied, "non-member lists")
	if r := a.addMember(ns, b, "editor"); r.GetPath() != "/proj" {
		t.Fatalf("add bob: %+v", r)
	}
	a.addMember(ns, c, "viewer")
	if n := b.namespace(ns); n == nil || n.GetRole() != "editor" || n.GetMountPath() != "/proj" || n.GetOwnerEmail() != "alice@example.com" {
		t.Fatalf("bob's view: %+v", n)
	}
	if b.list("/")["/proj"].GetMountNsId() != ns {
		t.Fatal("bob has no mount point")
	}

	// An editor writes with their own blocks; the owner reads them.
	v2 := b.commit(&dbxv1.CommitFileRequest{NsId: ns, Path: "/spec.md", FileId: spec.GetFileId(), ParentRev: spec.GetRev()}, []byte("spec v2 by bob"))
	if v2.GetStatus() != dbxv1.CommitFileResponse_OK {
		t.Fatalf("bob's commit: %v", v2.GetStatus())
	}
	shared, err = a.listNS(ns)
	must(t, err)
	hashes := [][]byte{shared["/spec.md"].GetBlocks()[0].GetHash()}
	if _, err := a.blocks.GetBlockURLs(cx, &dbxv1.GetBlockURLsRequest{NsId: ns, FileId: spec.GetFileId(), Rev: v2.GetRev(), Hashes: hashes}); err != nil {
		t.Fatalf("owner downloads the editor's block: %v", err)
	}

	// A viewer reads but cannot write; only the owner manages members.
	if _, err := c.listNS(ns); err != nil {
		t.Fatalf("viewer lists: %v", err)
	}
	_, err = c.meta.CreateFolder(cx, &dbxv1.CreateFolderRequest{NsId: ns, Path: "/by-carol"})
	wantCode(t, err, codes.PermissionDenied, "viewer writes")
	_, err = b.sharing().SetMember(cx, &dbxv1.SetMemberRequest{NsId: ns, Email: "carol@example.com", Role: "editor"})
	wantCode(t, err, codes.PermissionDenied, "editor manages members")
	_, err = a.sharing().SetMember(cx, &dbxv1.SetMemberRequest{NsId: a.ns, Email: "bob@example.com", Role: "editor"})
	wantCode(t, err, codes.FailedPrecondition, "share a root namespace")

	// Removing a member takes their mount point and their access.
	_, err = a.sharing().RemoveMember(cx, &dbxv1.RemoveMemberRequest{NsId: ns, Email: "carol@example.com"})
	must(t, err)
	_, err = c.listNS(ns)
	wantCode(t, err, codes.PermissionDenied, "removed member lists")
	if c.list("/")["/proj"] != nil {
		t.Fatal("removed member keeps the mount point")
	}
	// Members leave; the owner cannot.
	_, err = a.sharing().RemoveMember(cx, &dbxv1.RemoveMemberRequest{NsId: ns})
	wantCode(t, err, codes.FailedPrecondition, "owner leaves")
	_, err = b.sharing().RemoveMember(cx, &dbxv1.RemoveMemberRequest{NsId: ns})
	must(t, err)
	if b.namespace(ns) != nil {
		t.Fatal("bob still a member after leaving")
	}

	// Deleting a mount point unmounts: membership stays, nothing goes to
	// the trash, and Mount brings it back (once).
	a.addMember(ns, b, "editor")
	m := b.list("/")["/proj"]
	del, err := b.meta.DeleteFile(cx, &dbxv1.DeleteFileRequest{NsId: b.ns, FileId: m.GetFileId(), ParentRev: m.GetRev()})
	must(t, err)
	if del.GetStatus() != dbxv1.DeleteFileResponse_OK {
		t.Fatal("unmount refused")
	}
	if n := b.namespace(ns); n == nil || n.GetMountPath() != "" {
		t.Fatalf("after unmount: %+v", n)
	}
	if len(b.trash("/")) != 0 {
		t.Fatal("a mount point went to the trash")
	}
	if shared, err := a.listNS(ns); err != nil || len(shared) != 3 {
		t.Fatalf("unmount touched the shared namespace: %v %v", err, keys(shared))
	}
	mr, err := b.sharing().Mount(cx, &dbxv1.MountRequest{NsId: ns})
	must(t, err)
	if mr.GetPath() != "/proj" {
		t.Fatalf("mounted at %s", mr.GetPath())
	}
	_, err = b.sharing().Mount(cx, &dbxv1.MountRequest{NsId: ns})
	wantCode(t, err, codes.AlreadyExists, "mount twice")
	// A mount point moves like a folder, independently per member.
	mv, err := b.meta.MoveFile(cx, &dbxv1.MoveFileRequest{NsId: b.ns, FileId: mr.GetFileId(), ParentRev: b.list("/")["/proj"].GetRev(), NewPath: "/work"})
	must(t, err)
	if mv.GetStatus() != dbxv1.MoveFileResponse_OK || b.namespace(ns).GetMountPath() != "/work" || a.namespace(ns).GetMountPath() != "/proj" {
		t.Fatal("moving bob's mount point")
	}

	// A new member whose name is taken gets "name (2)".
	if _, err := c.meta.CreateFolder(cx, &dbxv1.CreateFolderRequest{NsId: c.ns, Path: "/proj"}); err != nil {
		t.Fatal(err)
	}
	if r := a.addMember(ns, c, "viewer"); r.GetPath() != "/proj (2)" {
		t.Fatalf("carol mounted at %s", r.GetPath())
	}
	// Nested sharing is refused.
	if _, err := a.meta.CreateFolder(cx, &dbxv1.CreateFolderRequest{NsId: a.ns, Path: "/outer"}); err != nil {
		t.Fatal(err)
	}
	mv, err = a.meta.MoveFile(cx, &dbxv1.MoveFileRequest{NsId: a.ns, FileId: root["/proj"].GetFileId(), ParentRev: a.list("/")["/proj"].GetRev(), NewPath: "/outer/proj"})
	must(t, err)
	_, err = a.sharing().ShareFolder(cx, &dbxv1.ShareFolderRequest{Path: "/outer"})
	wantCode(t, err, codes.FailedPrecondition, "share a folder holding a mount")
}

func (c *client) syncDevice(name string) *device {
	c.t.Helper()
	d := c.device(name)
	d.syncer = &syncengine.Syncer{
		Root: d.root, ConfigDir: c.dir, DB: d.db, Meta: c.meta, Blocks: c.blocks, Sharing: c.sharing(),
		HTTP: transfer.NewHTTPClient(), NS: c.ns, Device: name, Log: d.eng.Log,
	}
	must(c.t, d.syncer.Prepare())
	c.t.Cleanup(func() { d.syncer.Close() })
	return d
}

func inode(t *testing.T, p string) uint64 {
	t.Helper()
	info, err := os.Stat(p)
	must(t, err)
	return info.Sys().(*syscall.Stat_t).Ino
}

// under returns the part of a snapshot inside dir ("dir/" prefix), with
// paths relative to dir.
func under(snap map[string]string, dir string) map[string]string {
	out := map[string]string{}
	for k, v := range snap {
		if rest, ok := strings.CutPrefix(k, dir+"/"); ok && rest != "" {
			out[rest] = v
		}
	}
	return out
}

// TestSharedFolderSync is the M4 acceptance flow (design.md §13.2): three
// users collaborate in a shared folder with the right permissions, while
// each keeps their own mount point and private files.
func TestSharedFolderSync(t *testing.T) {
	if os.Getenv("GOOS") == "windows" {
		t.Skip("uses inode numbers")
	}
	e := newEnv(t)
	for _, u := range []string{"alice@example.com", "bob@example.com", "carol@example.com"} {
		e.register(u)
	}
	ca := e.login("alice@example.com", "alice-laptop")
	ca2 := e.login("alice@example.com", "alice-desktop")
	cb := e.login("bob@example.com", "bob-pc")
	cc := e.login("carol@example.com", "carol-pc")
	a, a2, b, c := ca.syncDevice("alice-laptop"), ca2.syncDevice("alice-desktop"), cb.syncDevice("bob-pc"), cc.syncDevice("carol-pc")

	// Alice shares a folder both her devices already sync: nothing is
	// transferred again, local files stay as they are.
	a.write("Proj/spec.md", "v1")
	a.write("Proj/design/a.txt", "a")
	a.write("notes.txt", "alice's own")
	settle(t, a, a2)
	ino := inode(t, filepath.Join(a2.root, "Proj/design/a.txt"))
	ns := ca.share("/Proj").GetNsId()
	settle(t, a, a2)
	assertSame(t, a, a2)
	if inode(t, filepath.Join(a2.root, "Proj/design/a.txt")) != ino {
		t.Fatal("sharing re-downloaded a file on alice's other device")
	}
	if got := a2.syncer.Namespaces(); !slices.Equal(got, []int64{ca.ns, ns}) {
		t.Fatalf("alice-desktop syncs %v", got)
	}

	ca.addMember(ns, cb, "editor")
	ca.addMember(ns, cc, "viewer")
	settle(t, a, a2, b, c)
	if b.read("Proj/spec.md") != "v1" || c.read("Proj/design/a.txt") != "a" || b.exists("notes.txt") {
		t.Fatalf("bob: %v", snapKeys(snapshot(t, b.root)))
	}

	// The editor's changes reach everyone.
	b.write("Proj/spec.md", "v2 by bob")
	b.write("Proj/bob.txt", "b")
	settle(t, a, a2, b, c)
	for _, d := range []*device{a, a2, c} {
		if d.read("Proj/spec.md") != "v2 by bob" || d.read("Proj/bob.txt") != "b" {
			t.Fatalf("%s did not get bob's changes", d.name)
		}
	}

	// The viewer's never do: they are moved aside (and kept in carol's own
	// space) and the shared state is restored.
	c.write("Proj/spec.md", "carol's edit")
	c.write("Proj/carol.txt", "c")
	must(t, os.Remove(filepath.Join(c.root, "Proj/design/a.txt")))
	must(t, os.Rename(filepath.Join(c.root, "Proj/bob.txt"), filepath.Join(c.root, "Proj/renamed.txt")))
	settle(t, a, a2, b, c)
	if c.read("Proj/spec.md") != "v2 by bob" || c.read("Proj/design/a.txt") != "a" || c.read("Proj/bob.txt") != "b" ||
		c.exists("Proj/carol.txt") || c.exists("Proj/renamed.txt") {
		t.Fatalf("viewer's shared folder: %v", snapshot(t, filepath.Join(c.root, "Proj")))
	}
	ev := syncengine.EvictFolder
	if c.read(ev+"/Proj/spec.md") != "carol's edit" || c.read(ev+"/Proj/carol.txt") != "c" {
		t.Fatalf("viewer's changes not kept: %v", snapKeys(snapshot(t, c.root)))
	}
	if cc.list("/")["/"+ev+"/Proj/carol.txt"] == nil {
		t.Fatal("viewer's changes not uploaded to their own space")
	}
	if a.exists("Proj/carol.txt") || a.read("Proj/spec.md") != "v2 by bob" {
		t.Fatal("viewer's changes reached the owner")
	}
	assertSame(t, a, a2)

	// Conflicts inside the shared folder keep both versions.
	a.write("Proj/spec.md", "alice v3")
	b.write("Proj/spec.md", "bob v3")
	settle(t, a, b, a2, c)
	sa, sb := under(snapshot(t, a.root), "Proj"), under(snapshot(t, b.root), "Proj")
	if !equalMaps(sa, sb) || sa["spec.md"] != "alice v3" || !hasValue(copies(sa), "bob v3") {
		t.Fatalf("after the conflict:\n alice %v\n bob   %v", sa, sb)
	}

	// Moving a file into the shared folder: added there, deleted (to the
	// trash) from bob's own space.
	b.write("todo.txt", "bob's todo")
	settle(t, b)
	must(t, os.Rename(filepath.Join(b.root, "todo.txt"), filepath.Join(b.root, "Proj/todo.txt")))
	settle(t, a, a2, b, c)
	if a.read("Proj/todo.txt") != "bob's todo" || cb.list("/")["/todo.txt"] != nil || len(cb.trash("/")) != 1 {
		t.Fatal("cross-namespace move")
	}

	// Each member names their mount point independently.
	must(t, os.Rename(filepath.Join(a.root, "Proj"), filepath.Join(a.root, "Project")))
	settle(t, a, a2, b, c)
	if a2.read("Project/todo.txt") != "bob's todo" || !b.exists("Proj/todo.txt") || ca.namespace(ns).GetMountPath() != "/Project" {
		t.Fatal("renaming alice's mount point")
	}
	assertSame(t, a, a2)

	// Removed: unchanged local copies go, carol's own files stay.
	_, err := ca.sharing().RemoveMember(ctx(t), &dbxv1.RemoveMemberRequest{NsId: ns, Email: "carol@example.com"})
	must(t, err)
	settle(t, a, b, c)
	if c.exists("Proj") || c.read(ev+"/Proj/carol.txt") != "c" {
		t.Fatalf("carol after removal: %v", snapKeys(snapshot(t, c.root)))
	}
	if got := c.syncer.Namespaces(); len(got) != 1 {
		t.Fatalf("carol still syncs %v", got)
	}

	// Leaving with an unsynced change: the change stays, in bob's space.
	b.write("Proj/draft.txt", "unsynced draft")
	_, err = cb.sharing().RemoveMember(ctx(t), &dbxv1.RemoveMemberRequest{NsId: ns})
	must(t, err)
	settle(t, a, a2, b)
	if b.read("Proj/draft.txt") != "unsynced draft" || b.exists("Proj/spec.md") || cb.list("/")["/Proj/draft.txt"] == nil {
		t.Fatalf("bob after leaving: %v", snapKeys(snapshot(t, b.root)))
	}
	if a.exists("Project/draft.txt") {
		t.Fatal("a change made after leaving reached the shared folder")
	}

	// Back in; deleting the mount folder locally only unmounts it.
	if r := ca.addMember(ns, cb, "editor"); r.GetPath() != "/Proj (2)" {
		t.Fatalf("bob re-added at %s", r.GetPath())
	}
	settle(t, a, a2, b)
	if b.read("Proj (2)/spec.md") != "alice v3" {
		t.Fatal("bob re-added")
	}
	must(t, os.RemoveAll(filepath.Join(b.root, "Proj (2)")))
	settle(t, a, a2, b)
	if n := cb.namespace(ns); n == nil || n.GetMountPath() != "" || a.read("Project/spec.md") != "alice v3" {
		t.Fatalf("after deleting the mount folder: %+v", n)
	}
	if _, err := cb.sharing().Mount(ctx(t), &dbxv1.MountRequest{NsId: ns, Path: "/again"}); err != nil {
		t.Fatal(err)
	}
	settle(t, a, b)
	if b.read("again/spec.md") != "alice v3" {
		t.Fatal("mount again")
	}
}
