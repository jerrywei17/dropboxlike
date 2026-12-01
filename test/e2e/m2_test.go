package e2e

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dropboxlike/internal/localdb"
	"dropboxlike/internal/syncengine"
	"dropboxlike/internal/transfer"
)

// device is one synced folder driven cycle by cycle.
type device struct {
	t    *testing.T
	name string
	root string
	db   *localdb.DB
	eng  *syncengine.Engine
	// syncer, when set, syncs the root namespace and every mounted shared
	// namespace (design.md §8.4) instead of eng alone.
	syncer *syncengine.Syncer
}

func (c *client) device(name string) *device {
	c.t.Helper()
	root := filepath.Join(c.t.TempDir(), "sync-"+name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		c.t.Fatal(err)
	}
	db, err := localdb.Open(filepath.Join(c.dir, "state.db"))
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { db.Close() })
	log := slog.New(slog.DiscardHandler)
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})).With("device", name)
	}
	eng := &syncengine.Engine{
		Root: root, DB: db, Meta: c.meta, Blocks: c.blocks, HTTP: transfer.NewHTTPClient(),
		NS: c.ns, Device: name, Log: log,
	}
	if err := eng.Prepare(); err != nil {
		c.t.Fatal(err)
	}
	return &device{t: c.t, name: name, root: root, db: db, eng: eng}
}

func (d *device) cycle() syncengine.Result {
	d.t.Helper()
	cycle := d.eng.Cycle
	if d.syncer != nil {
		cycle = d.syncer.Cycle
	}
	res, err := cycle(ctx(d.t))
	if err != nil {
		d.t.Fatalf("%s: cycle: %v", d.name, err)
	}
	return res
}

// settle runs cycles on every device until one full pass finds nothing
// to do anywhere.
func settle(t *testing.T, devs ...*device) {
	t.Helper()
	for pass := 0; pass < 30; pass++ {
		quiet := true
		for _, d := range devs {
			if r := d.cycle(); !r.Settled() {
				quiet = false
			}
		}
		if quiet {
			return
		}
	}
	for _, d := range devs {
		r := d.cycle()
		t.Errorf("%s did not settle: %+v", d.name, r)
	}
	t.FailNow()
}

func (d *device) write(rel, content string) {
	d.t.Helper()
	write(d.t, d.root, rel, []byte(content))
}

func (d *device) read(rel string) string {
	d.t.Helper()
	b, err := os.ReadFile(filepath.Join(d.root, filepath.FromSlash(rel)))
	if err != nil {
		d.t.Fatal(err)
	}
	return string(b)
}

func (d *device) exists(rel string) bool {
	_, err := os.Lstat(filepath.Join(d.root, filepath.FromSlash(rel)))
	return err == nil
}

// snapshot returns rel path → content ("/" suffix marks folders).
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		if transfer.Ignored(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			out[rel+"/"] = ""
			return nil
		}
		b, err := os.ReadFile(p)
		out[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func assertSame(t *testing.T, devs ...*device) {
	t.Helper()
	want := snapshot(t, devs[0].root)
	for _, d := range devs[1:] {
		got := snapshot(t, d.root)
		if !equalMaps(got, want) {
			t.Fatalf("%s and %s differ:\n  %s: %v\n  %s: %v", devs[0].name, d.name, devs[0].name, snapKeys(want), d.name, snapKeys(got))
		}
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func snapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func twoDevices(t *testing.T) (*client, *device, *device) {
	e := newEnv(t)
	e.register("alice@example.com")
	ca := e.login("alice@example.com", "laptop")
	cb := e.login("alice@example.com", "desktop")
	return ca, ca.device("laptop"), cb.device("desktop")
}

// TestSyncTwoDevices is the M2 acceptance flow (design.md §13.2) at the
// engine level: add, modify, rename and delete on either device converge.
func TestSyncTwoDevices(t *testing.T) {
	ca, a, b := twoDevices(t)

	a.write("docs/readme.txt", "hello")
	a.write("docs/deep/big.bin", string(random(9<<20)))
	a.write("empty.txt", "")
	if err := os.MkdirAll(filepath.Join(a.root, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}
	settle(t, a, b)
	assertSame(t, a, b)

	// Modify on B.
	b.write("docs/readme.txt", "hello from b")
	settle(t, a, b)
	if got := a.read("docs/readme.txt"); got != "hello from b" {
		t.Fatalf("A has %q", got)
	}

	// Renames on A keep the file identity on the server.
	before := ca.list("/")["/docs/readme.txt"].GetFileId()
	if err := os.Rename(filepath.Join(a.root, "docs/readme.txt"), filepath.Join(a.root, "docs/README.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(a.root, "docs"), filepath.Join(a.root, "documents")); err != nil {
		t.Fatal(err)
	}
	settle(t, a, b)
	assertSame(t, a, b)
	if got := ca.list("/")["/documents/README.md"].GetFileId(); got != before {
		t.Fatalf("rename changed file id: %s → %s", before, got)
	}
	if !b.exists("documents/deep/big.bin") || b.exists("docs") {
		t.Fatal("folder rename not applied on B")
	}

	// Delete on B, including a folder.
	if err := os.RemoveAll(filepath.Join(b.root, "documents/deep")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(b.root, "empty.txt")); err != nil {
		t.Fatal(err)
	}
	settle(t, a, b)
	assertSame(t, a, b)
	if a.exists("documents/deep") || a.exists("empty.txt") {
		t.Fatal("deletes not applied on A")
	}
	if _, ok := ca.list("/")["/documents/deep/big.bin"]; ok {
		t.Fatal("server still lists a deleted file")
	}
}

// TestSyncConflicts covers the conflict rows of design.md §7.8: nothing is
// lost and both devices end up identical.
func TestSyncConflicts(t *testing.T) {
	_, a, b := twoDevices(t)
	a.write("both.txt", "base")
	a.write("delmod.txt", "base")
	a.write("moddel.txt", "base")
	a.write("dir/keep.txt", "base")
	settle(t, a, b)

	// Offline edits on both devices.
	a.write("both.txt", "from a")
	b.write("both.txt", "from b")
	must(t, os.Remove(filepath.Join(a.root, "delmod.txt")))
	b.write("delmod.txt", "b edited")
	a.write("moddel.txt", "a edited")
	must(t, os.Remove(filepath.Join(b.root, "moddel.txt")))
	must(t, os.RemoveAll(filepath.Join(a.root, "dir")))
	b.write("dir/new.txt", "added under a deleted folder")
	a.write("added.txt", "a's")
	b.write("added.txt", "b's")

	// A goes first, so B's versions are the ones in conflict.
	a.cycle()
	settle(t, b, a)
	assertSame(t, a, b)

	snap := snapshot(t, a.root)
	if snap["both.txt"] != "from a" || !hasValue(snap, "from b") {
		t.Errorf("both-modified: %v", snap)
	}
	if snap["delmod.txt"] != "b edited" {
		t.Errorf("modify must win over delete: %v", snap)
	}
	if snap["moddel.txt"] != "a edited" {
		t.Errorf("modify must win over delete: %v", snap)
	}
	if snap["dir/new.txt"] != "added under a deleted folder" {
		t.Errorf("add under a deleted folder must survive: %v", snap)
	}
	if snap["added.txt"] != "a's" || !hasValue(snap, "b's") {
		t.Errorf("added on both sides: %v", snap)
	}
	for k := range snap {
		if strings.Contains(k, "衝突副本") && !strings.Contains(k, "desktop") {
			t.Errorf("conflict copy %q should name the device that lost", k)
		}
	}
}

func hasValue(m map[string]string, v string) bool {
	for _, x := range m {
		if x == v {
			return true
		}
	}
	return false
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestMassDeletePaused checks design.md principle 8: deleting most of the
// tree waits for approval, and an approval lets exactly that through.
func TestMassDeletePaused(t *testing.T) {
	_, a, b := twoDevices(t)
	for i := range 60 {
		a.write("f/"+strings.Repeat("x", i%7+1)+string(rune('a'+i%26))+time.Duration(i).String(), "data")
	}
	settle(t, a, b)
	entries, _ := os.ReadDir(filepath.Join(a.root, "f"))
	for _, e := range entries {
		must(t, os.Remove(filepath.Join(a.root, "f", e.Name())))
	}
	r := a.cycle()
	if r.DeletesPaused == 0 {
		t.Fatalf("mass delete was not paused: %+v", r)
	}
	b.cycle()
	if n := len(snapshot(t, b.root)); n < 60 {
		t.Fatalf("B lost files while deletes were paused: %d entries", n)
	}
	pending, _, _ := a.db.GetInt(localdb.KeyPendingDeletes)
	must(t, a.db.SetInt(localdb.KeyApprovedDeletes, pending))
	settle(t, a, b)
	assertSame(t, a, b)
	if n := len(snapshot(t, b.root)); n != 1 { // only the folder is left
		t.Fatalf("B has %d entries after the approved delete", n)
	}
}

// TestRootGone: a vanished sync root stops syncing instead of reading as
// "everything was deleted".
func TestRootGone(t *testing.T) {
	ca, a, b := twoDevices(t)
	a.write("x.txt", "1")
	settle(t, a, b)
	must(t, os.RemoveAll(a.root))
	if _, err := a.eng.Cycle(ctx(t)); !errors.Is(err, syncengine.ErrRootGone) {
		t.Fatalf("cycle with the root gone: %v", err)
	}
	// Re-created empty (possibly with the same inode): deleting everything
	// on the server needs approval.
	must(t, os.MkdirAll(a.root, 0o755))
	r, err := a.eng.Cycle(ctx(t))
	if err != nil && !errors.Is(err, syncengine.ErrRootGone) {
		t.Fatal(err)
	}
	if err == nil && r.DeletesPaused == 0 {
		t.Fatalf("emptied root deleted remote files without approval: %+v", r)
	}
	if _, ok := ca.list("/")["/x.txt"]; !ok {
		t.Fatal("server lost a file")
	}
}

// TestNoRedownloadAfterUpload: a device's own changes come back through
// the journal but must not cause transfers or extra plans.
func TestNoRedownloadAfterUpload(t *testing.T) {
	_, a, _ := twoDevices(t)
	a.write("x.bin", string(random(3<<20)))
	a.cycle()
	r := a.cycle()
	if !r.Settled() {
		t.Fatalf("second cycle planned work: %+v", r)
	}
}
