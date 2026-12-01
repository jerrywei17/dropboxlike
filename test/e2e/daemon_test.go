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
	d := c.syncDevice(name)
	ctx, cancel := context.WithCancel(context.Background())
	w, err := watcher.New(d.root, d.eng.Log)
	if err != nil {
		c.t.Fatal(err)
	}
	wake := syncengine.NewWaker()
	done := make(chan error, 1)
	go func() { _ = w.Run(ctx, wake.Wake) }()
	go syncengine.FollowNotifications(ctx, c.sess, d.syncer.Cursors, wake, d.eng.Log)
	go func() { done <- d.syncer.Run(ctx, wake, nil) }()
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

// TestDaemonSharedFolder: running daemons subscribe to the shared
// namespaces they mount (design.md §8.4), so changes in a shared folder
// arrive by notification, not by the 60 s poll.
func TestDaemonSharedFolder(t *testing.T) {
	e := newEnvWithNotify(t)
	e.register("alice@example.com")
	e.register("bob@example.com")
	ca := e.login("alice@example.com", "alice")
	a := ca.startDaemon("alice")
	b := e.login("bob@example.com", "bob").startDaemon("bob")

	wait := func(what string, d *device, rel, content string, limit time.Duration) time.Duration {
		t.Helper()
		start := time.Now()
		for {
			if b, err := os.ReadFile(filepath.Join(d.root, filepath.FromSlash(rel))); err == nil && string(b) == content {
				return time.Since(start)
			}
			if time.Since(start) > limit {
				t.Fatalf("%s: %s has no %s=%q after %v", what, d.name, rel, content, limit)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	a.write("Shared/x.txt", "x")
	for ca.list("/")["/Shared/x.txt"] == nil {
		time.Sleep(20 * time.Millisecond)
	}
	ns := ca.share("/Shared").GetNsId()
	ca.setMember(ns, "bob@example.com", "editor")
	wait("mounted", b, "Shared/x.txt", "x", 10*time.Second)
	// Both daemons now resubscribe with the shared namespace (checked
	// every ControlPoll).
	time.Sleep(syncengine.ControlPoll + time.Second)

	for i, s := range []struct{ from, to *device }{{a, b}, {b, a}, {a, b}, {b, a}} {
		content := fmt.Sprintf("change %d from %s", i, s.from.name)
		s.from.write("Shared/x.txt", content)
		d := wait("change", s.to, "Shared/x.txt", content, 5*time.Second)
		t.Logf("%s → %s: %v", s.from.name, s.to.name, d.Round(time.Millisecond))
		time.Sleep(300 * time.Millisecond)
	}
}
