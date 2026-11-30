package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dropboxlike/internal/localdb"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

func (d *device) mkdir(rel string) {
	d.t.Helper()
	must(d.t, os.MkdirAll(filepath.Join(d.root, filepath.FromSlash(rel)), 0o755))
}

func (d *device) exclude(path string, on bool) {
	d.t.Helper()
	r, err := d.db.Remote()
	must(d.t, err)
	for id, e := range r {
		if e.Path == path {
			must(d.t, d.db.SetExcluded(id, path, on))
			return
		}
	}
	d.t.Fatalf("%s: no remote folder %s", d.name, path)
}

// TestSyncIgnore: .syncignore'd entries are never uploaded, downloaded
// or deleted (design.md §7.5, M3 acceptance).
func TestSyncIgnore(t *testing.T) {
	ca, a, b := twoDevices(t)
	a.write(".syncignore", "*.log\nbuild/\n")
	a.write("a.txt", "a")
	a.write("x.log", "local log")
	a.write("build/out.bin", "artifact")
	a.write("d/keep.txt", "keep")
	a.write("d/junk.log", "a's junk, never uploaded")
	settle(t, a, b)

	server := ca.list("/")
	for _, p := range []string{"/x.log", "/build", "/d/junk.log"} {
		if _, ok := server[p]; ok {
			t.Errorf("ignored %s was uploaded", p)
		}
	}
	if b.read(".syncignore") != "*.log\nbuild/\n" || b.read("a.txt") != "a" {
		t.Fatal(".syncignore or a.txt did not sync")
	}

	// A matching file on the server is not downloaded.
	ca.commit(&dbxv1.CommitFileRequest{Path: "/remote.log"}, []byte("on the server"))
	settle(t, a, b)
	if b.exists("remote.log") || a.exists("remote.log") {
		t.Error("ignored server file was downloaded")
	}

	// B deletes folder d; on A it holds an ignored file, which must
	// survive, so the folder is kept and re-created on the server.
	must(t, os.RemoveAll(filepath.Join(b.root, "d")))
	settle(t, a, b)
	if a.read("d/junk.log") != "a's junk, never uploaded" {
		t.Fatal("ignored file deleted with its folder")
	}
	if a.exists("d/keep.txt") || b.exists("d/keep.txt") {
		t.Error("d/keep.txt should be deleted on both devices")
	}
	if !b.exists("d") {
		t.Error("folder d should be re-created for the ignored file it holds")
	}

	// a.txt becomes ignored: frozen on both sides, even when B deletes it.
	a.write(".syncignore", "*.log\nbuild/\na.txt\n")
	settle(t, a, b)
	must(t, os.Remove(filepath.Join(b.root, "a.txt")))
	b.write("b-only.txt", "b")
	settle(t, a, b)
	if a.read("a.txt") != "a" {
		t.Error("frozen file deleted on A")
	}
	if _, ok := ca.list("/")["/a.txt"]; !ok {
		t.Error("frozen file deleted on the server")
	}
	if a.read("b-only.txt") != "b" {
		t.Error("sync stopped working")
	}
}

// TestSelectiveSync: an excluded folder leaves this device but stays on
// the server; local leftovers become a conflict copy; include brings it
// back (design.md §7.7, M3 acceptance).
func TestSelectiveSync(t *testing.T) {
	ca, a, b := twoDevices(t)
	a.write("ex/one.txt", "1")
	a.write("ex/sub/two.txt", "2")
	a.write("keep.txt", "k")
	settle(t, a, b)

	// B edits a file in ex without syncing, then excludes ex.
	b.write("ex/one.txt", "b's unsynced edit")
	b.exclude("/ex", true)
	settle(t, a, b)
	if b.exists("ex") {
		t.Fatalf("excluded folder still on B: %v", snapKeys(snapshot(t, b.root)))
	}
	server := ca.list("/")
	if server["/ex/one.txt"] == nil || server["/ex/sub/two.txt"] == nil {
		t.Fatal("exclusion deleted files on the server")
	}
	if a.read("ex/one.txt") != "1" {
		t.Fatal("exclusion changed A")
	}
	var copyDir string
	for k, v := range snapshot(t, b.root) {
		if strings.Contains(k, "衝突副本") && strings.HasSuffix(k, "/one.txt") && v == "b's unsynced edit" {
			copyDir = strings.TrimSuffix(k, "/one.txt")
		}
	}
	if copyDir == "" || !strings.HasPrefix(copyDir, "ex (desktop") {
		t.Fatalf("B's unsynced edit is not in a conflict copy: %v", snapKeys(snapshot(t, b.root)))
	}
	if a.read(copyDir+"/one.txt") != "b's unsynced edit" {
		t.Fatal("the conflict copy did not reach A")
	}

	// New files in ex, and its rename, stay off B.
	a.write("ex/three.txt", "3")
	settle(t, a, b)
	rename(t, a, "ex", "ex2")
	settle(t, a, b)
	if b.exists("ex/three.txt") || b.exists("ex2") {
		t.Fatalf("excluded content reached B: %v", snapKeys(snapshot(t, b.root)))
	}

	// A local folder with the excluded folder's name is not merged into it.
	b.write("ex2/local.txt", "made on b")
	settle(t, a, b)
	if b.exists("ex2") || a.exists("ex2/local.txt") {
		t.Fatalf("local folder merged into the excluded one: B %v", snapKeys(snapshot(t, b.root)))
	}
	found := false
	for k, v := range snapshot(t, a.root) {
		found = found || (strings.HasPrefix(k, "ex2 (desktop") && v == "made on b")
	}
	if !found {
		t.Fatalf("local folder not kept as a conflict copy: %v", snapKeys(snapshot(t, a.root)))
	}

	// Deleting on B never touches the excluded folder on the server.
	must(t, os.Remove(filepath.Join(b.root, "keep.txt")))
	settle(t, a, b)
	if ca.list("/")["/ex2/three.txt"] == nil {
		t.Fatal("server lost excluded content")
	}

	b.exclude("/ex2", false)
	settle(t, a, b)
	assertSame(t, a, b)
	if b.read("ex2/three.txt") != "3" {
		t.Fatal("include did not bring the folder back")
	}
}

// TestMassDeleteReject: rejecting a paused mass delete keeps everything
// on the server and fetches it back; an unused decision expires.
func TestMassDeleteReject(t *testing.T) {
	ca, a, b := twoDevices(t)
	for i := range 60 {
		a.write("f/"+time.Duration(i+1).String(), "data")
	}
	settle(t, a, b)
	must(t, os.RemoveAll(filepath.Join(a.root, "f")))
	if r := a.cycle(); r.DeletesPaused != 61 {
		t.Fatalf("deletes not paused: %+v", r)
	}
	st, err := a.db.Get(localdb.KeyPendingDeletePaths)
	must(t, err)
	if n := len(strings.Split(st, "\n")); n != 20 || !strings.HasPrefix(st, "/f") {
		t.Errorf("pending delete paths: %d %q", n, st)
	}
	must(t, a.db.SetControl(localdb.KeyRejectedDeletes, "61"))
	settle(t, a, b)
	assertSame(t, a, b)
	if n := len(snapshot(t, a.root)); n != 61 {
		t.Fatalf("A has %d entries after rejecting, want 61", n)
	}
	if n := len(ca.list("/")); n != 61 {
		t.Fatalf("server has %d entries, want 61", n)
	}
	for _, k := range []string{localdb.KeyPendingDeletes, localdb.KeyRejectedDeletes, localdb.KeyPendingDeletePaths} {
		if v, _ := a.db.Get(k); v != "" {
			t.Errorf("%s left as %q", k, v)
		}
	}

	// An approval given when nothing is paused does not linger.
	must(t, a.db.SetControl(localdb.KeyApprovedDeletes, "1000"))
	a.cycle()
	if v, _ := a.db.Get(localdb.KeyApprovedDeletes); v != "" {
		t.Errorf("stale approval kept: %q", v)
	}
}
