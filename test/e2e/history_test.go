package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

func (c *client) revisions(path string) *dbxv1.ListRevisionsResponse {
	c.t.Helper()
	r, err := c.meta.ListRevisions(ctx(c.t), &dbxv1.ListRevisionsRequest{NsId: c.ns, Path: path})
	if err != nil {
		c.t.Fatalf("list revisions of %s: %v", path, err)
	}
	return r
}

func (c *client) trash(dir string) []*dbxv1.DeletedEntry {
	c.t.Helper()
	r, err := c.meta.ListDeleted(ctx(c.t), &dbxv1.ListDeletedRequest{NsId: c.ns, Path: dir})
	if err != nil {
		c.t.Fatalf("list trash: %v", err)
	}
	return r.GetEntries()
}

func trashPaths(es []*dbxv1.DeletedEntry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.GetPath())
	}
	return out
}

func findDeleted(t *testing.T, es []*dbxv1.DeletedEntry, path string) *dbxv1.DeletedEntry {
	t.Helper()
	for _, e := range es {
		if e.GetPath() == path {
			return e
		}
	}
	t.Fatalf("%s not in trash %q", path, trashPaths(es))
	return nil
}

func (c *client) restoreRev(fileID string, rev, parent int64, to string) *dbxv1.RestoreRevisionResponse {
	c.t.Helper()
	r, err := c.meta.RestoreRevision(ctx(c.t), &dbxv1.RestoreRevisionRequest{NsId: c.ns, FileId: fileID, Rev: rev, ParentRev: parent, Path: to})
	if err != nil {
		c.t.Fatalf("restore: %v", err)
	}
	return r
}

// TestRevisionsAndRestore: every write leaves a revision, an old one can
// be made current again, and the restore reaches every device (§6.7).
func TestRevisionsAndRestore(t *testing.T) {
	ca, a, b := twoDevices(t)
	a.write("doc.txt", "v1")
	settle(t, a, b)
	a.write("doc.txt", "v2")
	settle(t, a, b)
	b.write("doc.txt", "v3")
	settle(t, a, b)
	must(t, os.Rename(filepath.Join(a.root, "doc.txt"), filepath.Join(a.root, "renamed.txt")))
	settle(t, a, b)

	h := ca.revisions("/renamed.txt")
	var ops, devices []string
	for _, r := range h.GetRevisions() {
		ops, devices = append(ops, r.GetOp()), append(devices, r.GetDeviceName())
	}
	if want := []string{"move", "modify", "modify", "add"}; !slices.Equal(ops, want) {
		t.Fatalf("ops %q, want %q", ops, want)
	}
	if want := []string{"laptop", "desktop", "laptop", "laptop"}; !slices.Equal(devices, want) {
		t.Errorf("devices %q, want %q", devices, want)
	}
	if h.GetLatestRev() != h.GetRevisions()[0].GetRev() {
		t.Errorf("latest_rev %d is not the newest revision", h.GetLatestRev())
	}
	v1 := h.GetRevisions()[3]

	// A stale parent_rev conflicts.
	if r := ca.restoreRev(h.GetFileId(), v1.GetRev(), v1.GetRev(), ""); r.GetStatus() != dbxv1.RestoreRevisionResponse_CONFLICT {
		t.Fatalf("stale parent_rev: %v", r)
	}
	r := ca.restoreRev(h.GetFileId(), v1.GetRev(), h.GetLatestRev(), "")
	if r.GetStatus() != dbxv1.RestoreRevisionResponse_OK || r.GetRestored() != 1 || r.GetRev() <= h.GetLatestRev() {
		t.Fatalf("restore: %v", r)
	}
	// Restoring the current content again is a no-op.
	if again := ca.restoreRev(h.GetFileId(), v1.GetRev(), r.GetRev(), ""); again.GetRestored() != 0 || again.GetRev() != r.GetRev() {
		t.Errorf("restore of the current content: %v", again)
	}
	settle(t, a, b)
	if a.read("renamed.txt") != "v1" || b.read("renamed.txt") != "v1" {
		t.Fatalf("restore did not reach the devices: %q %q", a.read("renamed.txt"), b.read("renamed.txt"))
	}
	if top := ca.revisions("/renamed.txt").GetRevisions()[0]; top.GetOp() != "restore" || top.GetDeviceName() != "laptop" {
		t.Errorf("newest revision: %v", top)
	}

	must(t, os.MkdirAll(filepath.Join(a.root, "dir"), 0o755))
	settle(t, a, b)
	if _, err := ca.meta.ListRevisions(ctx(t), &dbxv1.ListRevisionsRequest{NsId: ca.ns, Path: "/dir"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("revisions of a folder: %v", err)
	}
}

// TestTrash: deleted files and folders are listed and come back whole,
// alone, or somewhere else (§6.7).
func TestTrash(t *testing.T) {
	ca, a, b := twoDevices(t)
	a.write("d/x.txt", "x")
	a.write("d/sub/y.txt", "y")
	a.write("z.txt", "z")
	a.write("w.txt", "old w")
	settle(t, a, b)

	must(t, os.Remove(filepath.Join(a.root, "z.txt")))
	settle(t, a, b)
	must(t, os.RemoveAll(filepath.Join(b.root, "d")))
	settle(t, a, b)

	all := ca.trash("/")
	if got, want := trashPaths(all), []string{"/d", "/z.txt"}; !slices.Equal(got, want) {
		t.Fatalf("trash %q, want %q (newest first, one line per delete)", got, want)
	}
	if d := all[0]; !d.GetIsDir() || d.GetEntries() != 4 {
		t.Errorf("folder entry: %v", d)
	}
	// Browsing a deleted folder shows what it held.
	if got, want := trashPaths(ca.trash("/d")), []string{"/d/sub", "/d/x.txt"}; !slices.Equal(got, want) {
		t.Errorf("trash of /d: %q, want %q", got, want)
	}

	// One file out of the deleted folder: its parents come back alone.
	y := findDeleted(t, ca.trash("/d/sub"), "/d/sub/y.txt")
	if r := ca.restoreRev(y.GetFileId(), 0, y.GetLatestRev(), ""); r.GetStatus() != dbxv1.RestoreRevisionResponse_OK || r.GetRestored() != 3 {
		t.Fatalf("restore y: %v", r)
	}
	settle(t, a, b)
	if b.read("d/sub/y.txt") != "y" || b.exists("d/x.txt") {
		t.Fatalf("after restoring y: %v", snapKeys(snapshot(t, b.root)))
	}
	// The rest of the batch is still listed, and restoring the folder
	// brings it back.
	if got, want := trashPaths(ca.trash("/")), []string{"/d/x.txt", "/z.txt"}; !slices.Equal(got, want) {
		t.Fatalf("trash %q, want %q", got, want)
	}
	d := ca.list("/")["/d"]
	if r := ca.restoreRev(d.GetFileId(), 0, d.GetRev(), ""); r.GetRestored() != 1 {
		t.Fatalf("restore rest of /d: %v", r)
	}

	// A file to a new place whose parent does not exist.
	z := findDeleted(t, ca.trash("/"), "/z.txt")
	if r := ca.restoreRev(z.GetFileId(), 0, z.GetLatestRev(), "/restored/z.txt"); r.GetPath() != "/restored/z.txt" {
		t.Fatalf("restore z elsewhere: %v", r)
	}

	// The original path is taken: conflict, unless restored elsewhere.
	must(t, os.Remove(filepath.Join(a.root, "w.txt")))
	settle(t, a, b)
	a.write("w.txt", "new w")
	settle(t, a, b)
	w := findDeleted(t, ca.trash("/"), "/w.txt")
	if r := ca.restoreRev(w.GetFileId(), 0, w.GetLatestRev(), ""); r.GetStatus() != dbxv1.RestoreRevisionResponse_CONFLICT {
		t.Fatalf("restore onto a taken path: %v", r)
	}
	if r := ca.restoreRev(w.GetFileId(), 0, w.GetLatestRev(), "/w (old).txt"); r.GetStatus() != dbxv1.RestoreRevisionResponse_OK {
		t.Fatalf("restore w elsewhere: %v", r)
	}

	// A whole folder to another path.
	a.write("e/one.txt", "1")
	a.write("e/f/two.txt", "2")
	settle(t, a, b)
	must(t, os.RemoveAll(filepath.Join(a.root, "e")))
	settle(t, a, b)
	e := findDeleted(t, ca.trash("/"), "/e")
	if r := ca.restoreRev(e.GetFileId(), 0, e.GetLatestRev(), "/e2"); r.GetRestored() != 4 || r.GetPath() != "/e2" {
		t.Fatalf("restore folder elsewhere: %v", r)
	}

	settle(t, a, b)
	assertSame(t, a, b)
	want := map[string]string{
		"d/": "", "d/sub/": "", "d/sub/y.txt": "y", "d/x.txt": "x",
		"restored/": "", "restored/z.txt": "z",
		"w.txt": "new w", "w (old).txt": "old w",
		"e2/": "", "e2/one.txt": "1", "e2/f/": "", "e2/f/two.txt": "2",
	}
	if got := snapshot(t, a.root); !equalMaps(got, want) {
		t.Fatalf("final tree %v, want %v", snapKeys(got), snapKeys(want))
	}
	if got := trashPaths(ca.trash("/")); len(got) != 0 {
		t.Errorf("trash should be empty: %q", got)
	}
}
