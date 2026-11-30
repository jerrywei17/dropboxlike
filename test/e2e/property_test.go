package e2e

import (
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"dropboxlike/internal/localdb"
)

// TestSyncProperty is the property-based sync test of design.md §13.3:
// random operations on three devices, interleaved with partial syncs (so
// devices are effectively offline and see changes late and out of order),
// must converge to identical trees without losing content.
//
// "Without losing content": every content ever written is in the final
// tree of some device, unless some device overwrote or deleted a file
// while it held that content (the user discarding what they saw).
// Conflicts must keep both.
//
// A shared .syncignore leaves *.log out (design.md §7.5): those files are
// never synced, so devices are compared without them, but they must not
// be lost either.
//
// DBX_PROPERTY_SEEDS=n runs more seeds (default 6); DBX_PROPERTY_SEED=k
// reruns seed k alone.
func TestSyncProperty(t *testing.T) {
	seeds := 6
	if v, err := strconv.Atoi(os.Getenv("DBX_PROPERTY_SEEDS")); err == nil && v > 0 {
		seeds = v
	}
	first := 0
	if v, err := strconv.Atoi(os.Getenv("DBX_PROPERTY_SEED")); err == nil {
		first, seeds = v, 1 // rerun one failing seed
	}
	e := newEnv(t)
	for seed := first; seed < first+seeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			email := fmt.Sprintf("prop%d@example.com", seed)
			e.register(email)
			var devs []*device
			for _, n := range []string{"d0", "d1", "d2"} {
				devs = append(devs, e.login(email, n+"-"+strconv.Itoa(seed)).device(n))
			}
			runProperty(t, uint64(seed), devs, 120)
		})
	}
}

type world struct {
	t         *testing.T
	rng       *rand.Rand
	n         int
	written   map[string]bool // every content ever written
	discarded map[string]bool // content a device deliberately replaced or deleted
}

func runProperty(t *testing.T, seed uint64, devs []*device, steps int) {
	w := &world{t: t, rng: rand.New(rand.NewPCG(seed, 42)), written: map[string]bool{}, discarded: map[string]bool{}}
	var log []string
	defer func() {
		if t.Failed() {
			t.Logf("seed %d, operations:\n  %s", seed, strings.Join(log, "\n  "))
		}
	}()
	devs[0].write(".syncignore", "*.log\n")
	settleApproving(t, devs...)
	for range steps {
		d := devs[w.rng.IntN(len(devs))]
		if op := w.step(d); op != "" {
			log = append(log, d.name+": "+op)
		}
	}
	log = append(log, "settle")
	settleApproving(t, devs...)
	want := synced(snapshot(t, devs[0].root))
	for _, d := range devs[1:] {
		if got := synced(snapshot(t, d.root)); !equalMaps(got, want) {
			t.Fatalf("%s and %s differ:\n  %s: %v\n  %s: %v", devs[0].name, d.name, devs[0].name, snapKeys(want), d.name, snapKeys(got))
		}
	}

	final := map[string]bool{}
	conflicts := 0
	for _, d := range devs {
		for k, c := range snapshot(t, d.root) {
			final[c] = true
			if strings.Contains(k, "衝突副本") && d == devs[0] {
				conflicts++
			}
		}
	}
	t.Logf("%d steps, %d contents written, %d entries at the end, %d conflict copies",
		steps, len(w.written), len(final), conflicts)
	for c := range w.written {
		if !final[c] && !w.discarded[c] {
			t.Errorf("content %q was lost", c)
		}
	}
}

// synced drops the entries .syncignore leaves out (*.log).
func synced(snap map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range snap {
		if !strings.HasSuffix(k, ".log") {
			out[k] = v
		}
	}
	return out
}

// settleApproving is settle, approving paused mass deletes like a user
// would (a random walk can delete everything a device has).
func settleApproving(t *testing.T, devs ...*device) {
	t.Helper()
	for pass := 0; pass < 40; pass++ {
		quiet := true
		for _, d := range devs {
			r := d.cycle()
			if r.DeletesPaused > 0 {
				must(t, d.db.SetInt(localdb.KeyApprovedDeletes, int64(r.DeletesPaused)))
			}
			if !r.Settled() {
				quiet = false
			}
		}
		if quiet {
			return
		}
	}
	for _, d := range devs {
		ops, err := d.eng.Preview()
		must(t, err)
		var desc []string
		for _, o := range ops {
			s := o.Kind.String() + " " + o.Path()
			if o.To != "" {
				s += " -> " + o.To
			}
			desc = append(desc, s)
		}
		t.Logf("%s still plans: %q", d.name, desc)
		r, _ := d.db.Remote()
		sy, _ := d.db.Synced()
		for id, x := range r {
			t.Logf("  %s remote %s %s rev=%d", d.name, id[:8], x.Path, x.Rev)
		}
		for id, x := range sy {
			t.Logf("  %s synced %s %s rev=%d ino=%d", d.name, id[:8], x.Path, x.Rev, x.Local.Inode)
		}
		_ = filepath.WalkDir(d.root, func(p string, de fs.DirEntry, err error) error {
			if err == nil {
				info, _ := de.Info()
				t.Logf("  %s local %s %v", d.name, p[len(d.root):], info.Sys())
			}
			return nil
		})
	}
	t.Fatal("devices did not settle")
}

var (
	propDirs  = []string{"", "a/", "b/", "a/c/"}
	propNames = []string{"x.txt", "y.txt", "z", "w.log"}
)

func (w *world) content() string {
	w.n++
	// Mostly small, sometimes spanning several CDC blocks.
	pad := w.rng.IntN(200)
	if w.rng.IntN(25) == 0 {
		pad = 1<<20 + w.rng.IntN(3<<20)
	}
	c := fmt.Sprintf("c%d-%d|", w.n, w.rng.Uint64()) + strings.Repeat("·", pad)
	w.written[c] = true
	return c
}

func (w *world) randomPath() string {
	return propDirs[w.rng.IntN(len(propDirs))] + propNames[w.rng.IntN(len(propNames))]
}

// list returns the files and folders on a device, sorted.
func list(t *testing.T, root string) (files, dirs []string) {
	for k := range snapshot(t, root) {
		if k == ".syncignore" {
			continue // the rules stay fixed
		}
		if strings.HasSuffix(k, "/") {
			dirs = append(dirs, strings.TrimSuffix(k, "/"))
		} else {
			files = append(files, k)
		}
	}
	slices.Sort(files)
	slices.Sort(dirs)
	return files, dirs
}

// placeable reports whether rel can be created: nothing there, and no
// file where a parent folder must be.
func placeable(root, rel string) bool {
	if _, err := os.Lstat(filepath.Join(root, rel)); err == nil {
		return false
	}
	for p := filepath.Dir(rel); p != "."; p = filepath.Dir(p) {
		if info, err := os.Lstat(filepath.Join(root, p)); err == nil && !info.IsDir() {
			return false
		}
	}
	return true
}

func (w *world) discard(root, rel string) {
	_ = filepath.WalkDir(filepath.Join(root, rel), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, err := os.ReadFile(p); err == nil {
				w.discarded[string(b)] = true
			}
		}
		return nil
	})
}

// step applies one random operation and describes it ("" if skipped).
func (w *world) step(d *device) string {
	t := w.t
	files, dirs := list(t, d.root)
	pick := func(xs []string) string { return xs[w.rng.IntN(len(xs))] }
	switch r := w.rng.IntN(100); {
	case r < 30:
		d.cycle()
		return "sync"
	case r < 50:
		p := w.randomPath()
		if !placeable(d.root, p) {
			return ""
		}
		d.write(p, w.content())
		return "create " + p
	case r < 65 && len(files) > 0:
		p := pick(files)
		w.discard(d.root, p)
		d.write(p, w.content())
		return "modify " + p
	case r < 73 && len(files) > 0:
		p := pick(files)
		w.discard(d.root, p)
		must(t, os.Remove(filepath.Join(d.root, p)))
		return "delete " + p
	case r < 85 && len(files) > 0:
		p, to := pick(files), w.randomPath()
		if !placeable(d.root, to) {
			return ""
		}
		must(t, os.MkdirAll(filepath.Join(d.root, filepath.Dir(to)), 0o755))
		must(t, os.Rename(filepath.Join(d.root, p), filepath.Join(d.root, to)))
		return "rename " + p + " -> " + to
	case r < 90 && len(dirs) > 0:
		p := pick(dirs)
		w.discard(d.root, p)
		must(t, os.RemoveAll(filepath.Join(d.root, p)))
		return "rmdir " + p
	case r < 100 && len(dirs) > 0:
		p := pick(dirs)
		to := strings.TrimSuffix(propDirs[1+w.rng.IntN(len(propDirs)-1)], "/")
		if to == p || strings.HasPrefix(to+"/", p+"/") || !placeable(d.root, to) {
			return ""
		}
		must(t, os.MkdirAll(filepath.Join(d.root, filepath.Dir(to)), 0o755))
		must(t, os.Rename(filepath.Join(d.root, p), filepath.Join(d.root, to)))
		return "mvdir " + p + " -> " + to
	}
	return ""
}
