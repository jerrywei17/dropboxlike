package e2e

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"dropboxlike/internal/blobstore"
	"dropboxlike/internal/blockstore"
	"dropboxlike/internal/worker"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

const day = 24 * time.Hour

func (e *env) worker(ahead time.Duration) *worker.Worker {
	return &worker.Worker{DB: e.db, Blobs: e.blobs, Log: slog.New(slog.DiscardHandler),
		Now: func() time.Time { return time.Now().Add(ahead) }}
}

func (e *env) runJob(w *worker.Worker, job string) worker.Stats {
	e.t.Helper()
	st, err := w.Run(ctx(e.t), job)
	if err != nil {
		e.t.Fatalf("%s: %v", job, err)
	}
	return st
}

type blockRow struct {
	refcount int64
	state    string
	exists   bool // the row
	object   bool
}

// block reports the row and object of a one-block file's content.
func (e *env) block(user int64, content string) blockRow {
	e.t.Helper()
	h := sha256.Sum256([]byte(content))
	var b blockRow
	err := e.db.QueryRow(ctx(e.t), `SELECT refcount, state FROM blocks WHERE user_id = $1 AND hash = $2`, user, h[:]).
		Scan(&b.refcount, &b.state)
	b.exists = err == nil
	_, err = e.blobs.Stat(ctx(e.t), blockstore.Key(user, h[:]))
	switch {
	case err == nil:
		b.object = true
	case !errors.Is(err, blobstore.ErrNotFound):
		e.t.Fatal(err)
	}
	return b
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(ctx(e.t), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

// putObject stores content as one of user's blocks without telling the
// server: an upload whose commit never came.
func (e *env) putObject(user int64, content string) {
	e.t.Helper()
	h := sha256.Sum256([]byte(content))
	pr, err := e.blobs.PresignPut(ctx(e.t), blockstore.Key(user, h[:]), int64(len(content)), h[:], time.Minute)
	if err != nil {
		e.t.Fatal(err)
	}
	req, err := http.NewRequest(pr.Method, pr.URL, bytes.NewReader([]byte(content)))
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range pr.Header {
		if k != "Content-Length" {
			req.Header[k] = v
		}
	}
	req.ContentLength = int64(len(content))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("PUT: %s", resp.Status)
	}
}

// TestWorkerCleanup covers the M5a jobs (design.md §6.7, §10.3): expired
// versions and trash go with their blocks, nothing still referenced is
// ever deleted, and clients that might replay deleted revisions resync.
func TestWorkerCleanup(t *testing.T) {
	e := newEnv(t)
	e.register("w@example.com")
	c := e.login("w@example.com", "w")
	cx := ctx(t)
	u := c.userID

	f1 := c.commit(&dbxv1.CommitFileRequest{Path: "/f.txt"}, []byte("f v1"))
	oldCursor, err := c.meta.GetLatestCursor(cx, &dbxv1.GetLatestCursorRequest{NsId: c.ns})
	must(t, err)
	f2 := c.commit(&dbxv1.CommitFileRequest{Path: "/f.txt", FileId: f1.GetFileId(), ParentRev: f1.GetRev()}, []byte("f v2"))
	c.commit(&dbxv1.CommitFileRequest{Path: "/f.txt", FileId: f1.GetFileId(), ParentRev: f2.GetRev()}, []byte("f v3"))
	c.commit(&dbxv1.CommitFileRequest{Path: "/k.txt"}, []byte("f v1")) // dedups with f v1
	g := c.commit(&dbxv1.CommitFileRequest{Path: "/g.txt"}, []byte("g"))
	_, err = c.meta.DeleteFile(cx, &dbxv1.DeleteFileRequest{NsId: c.ns, FileId: g.GetFileId(), ParentRev: g.GetRev()})
	must(t, err)
	c.commit(&dbxv1.CommitFileRequest{Path: "/h.txt"}, []byte("h"))

	// Within the retention nothing goes.
	if st := e.runJob(e.worker(29*day), worker.JobVersions); st["revisions_deleted"] != 0 || st["trash_purged"] != 0 {
		t.Fatalf("versions within retention: %v", st)
	}

	// 31 days on: f's two old versions and the trashed g go.
	st := e.runJob(e.worker(31*day), worker.JobVersions)
	if st["revisions_deleted"] != 3 || st["trash_purged"] != 1 || st["blocks_unreferenced"] != 2 {
		t.Fatalf("versions: %v", st)
	}
	revs, err := c.meta.ListRevisions(cx, &dbxv1.ListRevisionsRequest{NsId: c.ns, Path: "/f.txt"})
	must(t, err)
	if len(revs.GetRevisions()) != 1 {
		t.Fatalf("f.txt keeps %d revisions", len(revs.GetRevisions()))
	}
	_, err = c.meta.RestoreRevision(cx, &dbxv1.RestoreRevisionRequest{NsId: c.ns, FileId: f1.GetFileId(), Rev: f1.GetRev(),
		ParentRev: revs.GetLatestRev()})
	wantCode(t, err, codes.NotFound, "restore an expired version")
	if trash := c.trash("/"); len(trash) != 0 {
		t.Fatalf("trash after purge: %v", trash)
	}
	if b := e.block(u, "f v1"); b.state != "committed" || b.refcount != 1 {
		t.Fatalf("block shared with k.txt: %+v", b)
	}
	if b := e.block(u, "f v2"); b.state != "gc_candidate" || b.refcount != 0 || !b.object {
		t.Fatalf("block of the expired version: %+v", b)
	}

	// A cursor from before the expired versions must resync; a current one not.
	if ch := c.changes(oldCursor.GetCursor(), 0); !ch.GetReset_() {
		t.Fatal("old cursor below the journal floor was not reset")
	}
	latest, err := c.meta.GetLatestCursor(cx, &dbxv1.GetLatestCursorRequest{NsId: c.ns})
	must(t, err)
	if ch := c.changes(latest.GetCursor(), 0); ch.GetReset_() {
		t.Fatal("current cursor was reset")
	}

	// GC waits out the grace period, then deletes object and row.
	if st := e.runJob(e.worker(31*day), worker.JobGC); st["blocks_deleted"] != 0 {
		t.Fatalf("gc within the grace period: %v", st)
	}
	if st := e.runJob(e.worker(39*day), worker.JobGC); st["blocks_deleted"] != 2 {
		t.Fatalf("gc: %v", st)
	}
	for _, content := range []string{"f v2", "g"} {
		if b := e.block(u, content); b.exists || b.object {
			t.Fatalf("block %q after gc: %+v", content, b)
		}
	}
	for _, content := range []string{"f v1", "f v3", "h"} {
		if b := e.block(u, content); !b.exists || !b.object || b.state != "committed" {
			t.Fatalf("live block %q after gc: %+v", content, b)
		}
	}
	dir := t.TempDir()
	if _, err := c.download("/", dir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"f.txt": "f v3", "k.txt": "f v1", "h.txt": "h"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Fatalf("%s after cleanup: %q, %v", name, got, err)
		}
	}

	// Refcount drift: a referenced block that looks unreferenced is
	// repaired, never deleted.
	hh := sha256.Sum256([]byte("h"))
	e.exec(`UPDATE blocks SET refcount = 0, state = 'gc_candidate', zero_since = now() - interval '30 days'
		WHERE user_id = $1 AND hash = $2`, u, hh[:])
	if st := e.runJob(e.worker(0), worker.JobGC); st["refcount_drift"] != 1 || st["blocks_deleted"] != 0 {
		t.Fatalf("gc with drift: %v", st)
	}
	if b := e.block(u, "h"); b.state != "committed" || b.refcount != 1 || !b.object {
		t.Fatalf("drifted block: %+v", b)
	}

	// A GC run that died between deleting an object and its row leaves an
	// unreferenced row without an object: a commit of that content must
	// upload it again instead of trusting the row.
	e.putObject(u, "crash")
	c.commit(&dbxv1.CommitFileRequest{Path: "/crash1.txt"}, []byte("crash"))
	ch := sha256.Sum256([]byte("crash"))
	e.exec(`DELETE FROM file_revisions WHERE ns_id = $1 AND blocklist = ARRAY[$2::bytea]`, c.ns, ch[:])
	e.exec(`UPDATE blocks SET refcount = 0, state = 'gc_candidate', zero_since = now() - interval '8 days'
		WHERE user_id = $1 AND hash = $2`, u, ch[:])
	must(t, e.blobs.Delete(cx, blockstore.Key(u, ch[:])))
	resp, err := c.meta.CommitFile(cx, &dbxv1.CommitFileRequest{NsId: c.ns, Path: "/crash2.txt", Blocks: []*dbxv1.BlockRef{{Hash: ch[:], Size: 5}}, Size: 5})
	must(t, err)
	if resp.GetStatus() != dbxv1.CommitFileResponse_NEED_BLOCKS {
		t.Fatalf("commit over a row without its object: %v", resp.GetStatus())
	}
	c.commit(&dbxv1.CommitFileRequest{Path: "/crash2.txt"}, []byte("crash"))
	if b := e.block(u, "crash"); b.state != "committed" || !b.object {
		t.Fatalf("re-uploaded block: %+v", b)
	}

	// Reconcile: an orphan object is adopted and then collected; a row
	// without object and without references is dropped; a committed block
	// without object is reported.
	e.putObject(u, "orphan")
	e.exec(`INSERT INTO blocks (user_id, hash, size, stored_size, state, zero_since)
		VALUES ($1, $2, 5, 5, 'pending', now())`, u, bytes.Repeat([]byte{7}, 32))
	hv := sha256.Sum256([]byte("f v3"))
	must(t, e.blobs.Delete(cx, blockstore.Key(u, hv[:])))
	st = e.runJob(e.worker(2*day), worker.JobReconcile)
	if st["orphans_adopted"] != 1 || st["stale_rows_deleted"] != 1 || st["missing_blocks"] != 1 {
		t.Fatalf("reconcile: %v", st)
	}
	if st := e.runJob(e.worker(2*day), worker.JobGC); st["blocks_deleted"] != 1 {
		t.Fatalf("gc of the adopted orphan: %v", st)
	}
	if b := e.block(u, "orphan"); b.exists || b.object {
		t.Fatalf("orphan after gc: %+v", b)
	}
	if b := e.block(u, "f v3"); !b.exists || b.state != "committed" {
		t.Fatalf("reconcile must leave a lost committed block alone: %+v", b)
	}
}

// TestWorkerLock: one instance runs a job at a time.
func TestWorkerLock(t *testing.T) {
	e := newEnv(t)
	cx := ctx(t)
	w := e.worker(0)
	conn, err := e.db.Acquire(cx)
	must(t, err)
	defer conn.Release()
	// Another session holds the gc job's lock.
	var got bool
	must(t, conn.QueryRow(cx, `SELECT pg_try_advisory_lock($1)`, worker.LockKey(worker.JobGC)).Scan(&got))
	if !got {
		t.Fatal("could not take the lock")
	}
	if _, err := w.Run(cx, worker.JobGC); !errors.Is(err, worker.ErrBusy) {
		t.Fatalf("second runner: %v", err)
	}
	if _, err := w.Run(cx, worker.JobVersions); err != nil {
		t.Fatalf("other jobs are not blocked: %v", err)
	}
	_, err = conn.Exec(cx, `SELECT pg_advisory_unlock($1)`, worker.LockKey(worker.JobGC))
	must(t, err)
	if _, err := w.Run(cx, worker.JobGC); err != nil {
		t.Fatal(err)
	}
}
