package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"dropboxlike/internal/syncengine"
	"dropboxlike/internal/watcher"
)

// startDaemon runs a device like `client sync` does: watcher, notification
// stream and the sync loop.
func (c *client) startDaemon(name string) *device {
	c.t.Helper()
	d := c.device(name)
	ctx, cancel := context.WithCancel(context.Background())
	w, err := watcher.New(d.root, d.eng.Log)
	if err != nil {
		c.t.Fatal(err)
	}
	wake := syncengine.NewWaker()
	done := make(chan error, 1)
	go func() { _ = w.Run(ctx, wake.Wake) }()
	go syncengine.FollowNotifications(ctx, c.sess, d.db, c.ns, wake, d.eng.Log)
	go func() { done <- d.eng.Run(ctx, wake, nil) }()
	c.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			c.t.Errorf("%s: %v", name, err)
		}
		w.Close()
	})
	return d
}

// TestDaemonConvergence is the M2 acceptance criterion (design.md §13.2):
// two running daemons, changes on either side, P95 convergence < 2 s.
func TestDaemonConvergence(t *testing.T) {
	e := newEnvWithNotify(t)
	e.register("alice@example.com")
	a := e.login("alice@example.com", "laptop").startDaemon("laptop")
	b := e.login("alice@example.com", "desktop").startDaemon("desktop")

	p := func(d *device, rel string) string { return filepath.Join(d.root, filepath.FromSlash(rel)) }
	steps := []struct {
		name string
		on   *device
		do   func(d *device)
	}{
		{"add file", a, func(d *device) { d.write("notes.txt", "v1") }},
		{"add nested", b, func(d *device) { d.write("proj/src/main.go", "package main") }},
		{"modify", b, func(d *device) { d.write("notes.txt", "v2 from desktop") }},
		{"modify back", a, func(d *device) { d.write("notes.txt", "v3 from laptop") }},
		{"rename file", a, func(d *device) { must(t, os.Rename(p(d, "notes.txt"), p(d, "NOTES.md"))) }},
		{"rename folder", b, func(d *device) { must(t, os.Rename(p(d, "proj"), p(d, "project"))) }},
		{"add big", a, func(d *device) { d.write("project/data.bin", string(random(6<<20))) }},
		{"empty folder", b, func(d *device) { must(t, os.MkdirAll(p(d, "empty/inner"), 0o755)) }},
		{"move into folder", a, func(d *device) { must(t, os.Rename(p(d, "NOTES.md"), p(d, "project/NOTES.md"))) }},
		{"delete file", b, func(d *device) { must(t, os.Remove(p(d, "project/data.bin"))) }},
		{"delete folder", a, func(d *device) { must(t, os.RemoveAll(p(d, "empty"))) }},
		{"many files", b, func(d *device) {
			for i := range 20 {
				d.write(fmt.Sprintf("batch/f%02d.txt", i), fmt.Sprintf("file %d", i))
			}
		}},
		{"delete many", a, func(d *device) { must(t, os.RemoveAll(p(d, "batch"))) }},
	}
	var lat []time.Duration
	for _, s := range steps {
		other := a
		if s.on == a {
			other = b
		}
		s.do(s.on)
		start := time.Now()
		want := snapshot(t, s.on.root)
		for !equalMaps(snapshot(t, other.root), want) {
			if time.Since(start) > 20*time.Second {
				t.Fatalf("%s: %s did not converge:\n  want %v\n  got  %v", s.name, other.name, snapKeys(want), snapKeys(snapshot(t, other.root)))
			}
			time.Sleep(10 * time.Millisecond)
		}
		d := time.Since(start)
		lat = append(lat, d)
		t.Logf("%-16s %v", s.name, d.Round(time.Millisecond))
		// Let the writer settle too (its own round after the upload).
		time.Sleep(300 * time.Millisecond)
	}
	slices.Sort(lat)
	p95 := lat[(len(lat)*95+99)/100-1]
	t.Logf("convergence P95 %v, max %v", p95.Round(time.Millisecond), lat[len(lat)-1].Round(time.Millisecond))
	if p95 > 2*time.Second {
		t.Errorf("P95 convergence %v exceeds 2s", p95)
	}
	assertSame(t, a, b)
}
