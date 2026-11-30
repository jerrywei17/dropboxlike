package e2e

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

// conflictWorld tracks what a scenario wrote, to check that no content is
// lost: everything written ends up in the final tree unless a device
// deliberately overwrote or deleted it while holding it.
type conflictWorld struct {
	t         *testing.T
	written   map[string]bool
	discarded map[string]bool
}

func (w *conflictWorld) write(d *device, rel, content string) {
	w.t.Helper()
	if old, err := os.ReadFile(filepath.Join(d.root, filepath.FromSlash(rel))); err == nil {
		w.discarded[string(old)] = true
	}
	d.write(rel, content)
	w.written[content] = true
}

func (w *conflictWorld) remove(d *device, rel string) {
	w.t.Helper()
	w.discardTree(d, rel)
	must(w.t, os.RemoveAll(filepath.Join(d.root, filepath.FromSlash(rel))))
}

func (w *conflictWorld) discardTree(d *device, rel string) {
	_ = filepath.WalkDir(filepath.Join(d.root, filepath.FromSlash(rel)), func(p string, de os.DirEntry, err error) error {
		if err == nil && !de.IsDir() {
			if b, err := os.ReadFile(p); err == nil {
				w.discarded[string(b)] = true
			}
		}
		return nil
	})
}

func rename(t *testing.T, d *device, from, to string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(filepath.Join(d.root, filepath.FromSlash(to))), 0o755))
	must(t, os.Rename(filepath.Join(d.root, filepath.FromSlash(from)), filepath.Join(d.root, filepath.FromSlash(to))))
}

// copies returns the conflict copies in a snapshot (not their contents).
func copies(snap map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range snap {
		if strings.Contains(path.Base(strings.TrimSuffix(k, "/")), "衝突副本") {
			out[k] = v
		}
	}
	return out
}

// TestConflictScenarios covers every row of design.md §6.4, plus the
// rename / delete / folder / case / type interleavings around them. Each
// scenario starts from a synced base, lets two devices change it while
// offline, syncs A first (so B is the one in conflict) and checks that
// both converge with no content lost.
func TestConflictScenarios(t *testing.T) {
	type sides struct {
		w    *conflictWorld
		a, b *device
		c    *client
	}
	scenarios := []struct {
		name  string
		base  func(s sides)
		onA   func(s sides)
		onB   func(s sides)
		check func(t *testing.T, s sides, snap map[string]string)
	}{
		{
			name: "both modify differently: B's version becomes a conflict copy",
			base: func(s sides) { s.w.write(s.a, "x.txt", "base") },
			onA:  func(s sides) { s.w.write(s.a, "x.txt", "from a") },
			onB:  func(s sides) { s.w.write(s.b, "x.txt", "from b") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				cp := copies(snap)
				if snap["x.txt"] != "from a" || len(cp) != 1 {
					t.Fatalf("x.txt=%q copies=%v", snap["x.txt"], cp)
				}
				for k, v := range cp {
					if v != "from b" || !strings.Contains(k, "desktop") || !strings.HasSuffix(k, ".txt") {
						t.Errorf("conflict copy %q=%q", k, v)
					}
				}
			},
		},
		{
			name: "both modify to the same content: accepted once, no copy",
			base: func(s sides) { s.w.write(s.a, "x.txt", "base") },
			onA:  func(s sides) { s.w.write(s.a, "x.txt", "same") },
			onB:  func(s sides) { s.w.write(s.b, "x.txt", "same") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["x.txt"] != "same" || len(copies(snap)) != 0 {
					t.Fatalf("snapshot %v", snap)
				}
				if n := len(s.c.revisions("/x.txt").GetRevisions()); n != 2 {
					t.Errorf("%d revisions, want 2 (add, one modify)", n)
				}
			},
		},
		{
			name: "both add the same path with the same content: one file",
			onA:  func(s sides) { s.w.write(s.a, "new.txt", "same new") },
			onB:  func(s sides) { s.w.write(s.b, "new.txt", "same new") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["new.txt"] != "same new" || len(snap) != 1 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "both add the same path with different content: later one is the copy",
			onA:  func(s sides) { s.w.write(s.a, "new.txt", "a's") },
			onB:  func(s sides) { s.w.write(s.b, "new.txt", "b's") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["new.txt"] != "a's" || len(copies(snap)) != 1 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "modify vs delete: modify wins",
			base: func(s sides) { s.w.write(s.a, "x.txt", "base") },
			onA:  func(s sides) { s.w.write(s.a, "x.txt", "a edited") },
			onB:  func(s sides) { s.w.remove(s.b, "x.txt") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["x.txt"] != "a edited" {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "delete vs modify: modify wins, uploaded again",
			base: func(s sides) { s.w.write(s.a, "x.txt", "base") },
			onA:  func(s sides) { s.w.remove(s.a, "x.txt") },
			onB:  func(s sides) { s.w.write(s.b, "x.txt", "b edited") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["x.txt"] != "b edited" {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "both rename different files to the same path: later one is the copy",
			base: func(s sides) { s.w.write(s.a, "p.txt", "p"); s.w.write(s.a, "q.txt", "q") },
			onA:  func(s sides) { rename(s.w.t, s.a, "p.txt", "t.txt") },
			onB:  func(s sides) { rename(s.w.t, s.b, "q.txt", "t.txt") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				cp := copies(snap)
				if snap["t.txt"] != "p" || len(cp) != 1 || len(snap) != 2 {
					t.Fatalf("snapshot %v", snap)
				}
				for _, v := range cp {
					if v != "q" {
						t.Errorf("copy holds %q", v)
					}
				}
			},
		},
		{
			name: "both rename the same file differently: the first name wins",
			base: func(s sides) { s.w.write(s.a, "x.txt", "x") },
			onA:  func(s sides) { rename(s.w.t, s.a, "x.txt", "by-a.txt") },
			onB:  func(s sides) { rename(s.w.t, s.b, "x.txt", "by-b.txt") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["by-a.txt"] != "x" || len(snap) != 1 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "rename vs modify: the renamed file has the new content",
			base: func(s sides) { s.w.write(s.a, "x.txt", "base") },
			onA:  func(s sides) { rename(s.w.t, s.a, "x.txt", "y.txt") },
			onB:  func(s sides) { s.w.write(s.b, "x.txt", "b edited") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["y.txt"] != "b edited" || len(snap) != 1 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "modify vs rename: the renamed file has the new content",
			base: func(s sides) { s.w.write(s.a, "x.txt", "base") },
			onA:  func(s sides) { s.w.write(s.a, "x.txt", "a edited") },
			onB:  func(s sides) { rename(s.w.t, s.b, "x.txt", "y.txt") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["y.txt"] != "a edited" || len(snap) != 1 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "rename vs delete: deleted, and recoverable from the trash",
			base: func(s sides) { s.w.write(s.a, "x.txt", "base") },
			onA:  func(s sides) { rename(s.w.t, s.a, "x.txt", "y.txt") },
			onB:  func(s sides) { s.w.remove(s.b, "x.txt") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if len(snap) != 0 {
					t.Fatalf("snapshot %v", snap)
				}
				findDeleted(t, s.c.trash("/"), "/y.txt")
			},
		},
		{
			name: "delete folder vs modify inside: the folder stays with the modified file",
			base: func(s sides) { s.w.write(s.a, "d/x.txt", "x"); s.w.write(s.a, "d/y.txt", "y") },
			onA:  func(s sides) { s.w.remove(s.a, "d") },
			onB:  func(s sides) { s.w.write(s.b, "d/x.txt", "x edited") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["d/x.txt"] != "x edited" || len(snap) != 2 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "modify inside vs delete folder: the folder stays with the modified file",
			base: func(s sides) { s.w.write(s.a, "d/x.txt", "x"); s.w.write(s.a, "d/y.txt", "y") },
			onA:  func(s sides) { s.w.write(s.a, "d/x.txt", "x edited") },
			onB:  func(s sides) { s.w.remove(s.b, "d") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["d/x.txt"] != "x edited" || len(snap) != 2 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "delete folder vs add inside: the folder stays with the new file",
			base: func(s sides) { s.w.write(s.a, "d/x.txt", "x") },
			onA:  func(s sides) { s.w.remove(s.a, "d") },
			onB:  func(s sides) { s.w.write(s.b, "d/new.txt", "new") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["d/new.txt"] != "new" || len(snap) != 2 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "rename folder vs add inside: the new file moves along",
			base: func(s sides) { s.w.write(s.a, "d/x.txt", "x") },
			onA:  func(s sides) { rename(s.w.t, s.a, "d", "e") },
			onB:  func(s sides) { s.w.write(s.b, "d/new.txt", "new") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["e/new.txt"] != "new" || snap["e/x.txt"] != "x" || len(snap) != 3 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "names differing only in case: one is the copy",
			onA:  func(s sides) { s.w.write(s.a, "Readme.txt", "a's readme") },
			onB:  func(s sides) { s.w.write(s.b, "README.txt", "b's readme") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["Readme.txt"] != "a's readme" || len(copies(snap)) != 1 || len(snap) != 2 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "file vs folder at the same path: both kept",
			onA:  func(s sides) { s.w.write(s.a, "x", "a file") },
			onB:  func(s sides) { s.w.write(s.b, "x/inner.txt", "inside b's folder") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if snap["x"] != "a file" || len(copies(snap)) != 1 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
		{
			name: "both delete: gone, no errors",
			base: func(s sides) { s.w.write(s.a, "x.txt", "base") },
			onA:  func(s sides) { s.w.remove(s.a, "x.txt") },
			onB:  func(s sides) { s.w.remove(s.b, "x.txt") },
			check: func(t *testing.T, s sides, snap map[string]string) {
				if len(snap) != 0 {
					t.Fatalf("snapshot %v", snap)
				}
			},
		},
	}

	e := newEnv(t)
	for i, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			email := fmt.Sprintf("conflict%d@example.com", i)
			e.register(email)
			ca := e.login(email, fmt.Sprintf("laptop-%d", i))
			cb := e.login(email, fmt.Sprintf("desktop-%d", i))
			s := sides{
				w: &conflictWorld{t: t, written: map[string]bool{}, discarded: map[string]bool{}},
				a: ca.device("laptop"), b: cb.device("desktop"), c: ca,
			}
			s.a.eng.Device, s.b.eng.Device = "laptop", "desktop"
			// A bystander keeps the tree from going empty, which would
			// (rightly) pause deletes for confirmation.
			s.w.write(s.a, "keep.txt", "bystander")
			if sc.base != nil {
				sc.base(s)
			}
			settle(t, s.a, s.b)
			sc.onA(s)
			sc.onB(s)
			settle(t, s.a)
			settle(t, s.b, s.a)
			assertSame(t, s.a, s.b)
			snap := snapshot(t, s.a.root)
			final := map[string]bool{}
			for _, v := range snap {
				final[v] = true
			}
			for c := range s.w.written {
				if !final[c] && !s.w.discarded[c] {
					t.Errorf("content %q was lost; final tree %v", c, snap)
				}
			}
			delete(snap, "keep.txt")
			sc.check(t, s, snap)
		})
	}
}

// TestDeleteFolderCursor: a folder delete based on an old view of its
// subtree is refused, so a change the deleting device never saw is not
// deleted with the folder (design.md §6.4).
func TestDeleteFolderCursor(t *testing.T) {
	ca, a, b := twoDevices(t)
	a.write("d/x.txt", "x")
	settle(t, a, b)
	seen, err := ca.meta.GetLatestCursor(ctx(t), &dbxv1.GetLatestCursorRequest{NsId: ca.ns})
	must(t, err)
	b.write("d/x.txt", "changed after the cursor")
	settle(t, b)

	d := ca.list("/")["/d"]
	resp, err := ca.meta.DeleteFile(ctx(t), &dbxv1.DeleteFileRequest{NsId: ca.ns, FileId: d.GetFileId(), ParentRev: d.GetRev(), Cursor: seen.GetCursor()})
	must(t, err)
	if resp.GetStatus() != dbxv1.DeleteFileResponse_CONFLICT {
		t.Fatalf("delete with a stale cursor: %v", resp)
	}
	now, err := ca.meta.GetLatestCursor(ctx(t), &dbxv1.GetLatestCursorRequest{NsId: ca.ns})
	must(t, err)
	resp, err = ca.meta.DeleteFile(ctx(t), &dbxv1.DeleteFileRequest{NsId: ca.ns, FileId: d.GetFileId(), ParentRev: d.GetRev(), Cursor: now.GetCursor()})
	must(t, err)
	if resp.GetStatus() != dbxv1.DeleteFileResponse_OK {
		t.Fatalf("delete with a fresh cursor: %v", resp)
	}
}
