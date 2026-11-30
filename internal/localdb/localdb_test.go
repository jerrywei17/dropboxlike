package localdb

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func open(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestMetaAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetInt(KeyCursor, 42); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = Open(path) // migrations are idempotent
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if n, ok, err := db.GetInt(KeyCursor); err != nil || !ok || n != 42 {
		t.Fatalf("cursor = %d %v %v", n, ok, err)
	}
	if err := db.Set(KeyCursor, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.GetInt(KeyCursor); ok {
		t.Fatal("empty value should unset")
	}
}

func TestApplyRemoteInOrder(t *testing.T) {
	db := open(t)
	h := make([]byte, 32)
	err := db.ApplyRemote([]RemoteChange{
		{Entry: RemoteEntry{FileID: "f", Path: "/a", Rev: 1, Size: 3, ContentHash: []byte("x"), Blocks: []Block{{Hash: h, Size: 3}}}},
		{Entry: RemoteEntry{FileID: "f", Path: "/b", Rev: 2, Size: 3, ContentHash: []byte("x"), Blocks: []Block{{Hash: h, Size: 3}}}},
		{Entry: RemoteEntry{FileID: "g", Path: "/g", Rev: 3}},
		{Delete: true, Entry: RemoteEntry{FileID: "g"}},
	}, 4)
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.Remote()
	if err != nil {
		t.Fatal(err)
	}
	if len(r) != 1 || r["f"].Path != "/b" || r["f"].Rev != 2 || len(r["f"].Blocks) != 1 || r["f"].Blocks[0].Size != 3 {
		t.Fatalf("remote = %+v", r)
	}
	if c, _, _ := db.GetInt(KeyCursor); c != 4 {
		t.Fatalf("cursor = %d", c)
	}
}

func TestSubtreeMoveAndDelete(t *testing.T) {
	db := open(t)
	for _, e := range []SyncedEntry{
		{FileID: "d", Path: "/Dir", IsDir: true},
		{FileID: "x", Path: "/Dir/x"},
		{FileID: "y", Path: "/Dir/sub/y"},
		{FileID: "o", Path: "/Dirt"}, // shares a prefix, not a child
	} {
		if err := db.PutSynced(e, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.MoveSyncedTree("d", "/new", 9, Stat{Inode: 5}); err != nil {
		t.Fatal(err)
	}
	s, _ := db.Synced()
	if s["d"].Path != "/new" || s["d"].Rev != 9 || s["d"].Local.Inode != 5 ||
		s["x"].Path != "/new/x" || s["y"].Path != "/new/sub/y" || s["o"].Path != "/Dirt" {
		t.Fatalf("after move: %+v", s)
	}
	if err := db.DeleteSyncedTree("d"); err != nil {
		t.Fatal(err)
	}
	s, _ = db.Synced()
	if len(s) != 1 || s["o"].Path != "/Dirt" {
		t.Fatalf("after delete: %+v", s)
	}
}

// TestSyncedOnePerPath: recording an entry at a path drops a stale entry
// still listed there.
func TestSyncedOnePerPath(t *testing.T) {
	db := open(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.PutSynced(SyncedEntry{FileID: "old", Path: "/a.txt"}, ""))
	must(db.PutSynced(SyncedEntry{FileID: "new", Path: "/A.TXT"}, ""))
	s, _ := db.Synced()
	if _, ok := s["old"]; ok || s["new"].Path != "/A.TXT" {
		t.Fatalf("synced = %+v", s)
	}
	must(db.PutSynced(SyncedEntry{FileID: "z", Path: "/z"}, ""))
	must(db.MoveSyncedTree("z", "/a.txt", 2, Stat{}))
	s, _ = db.Synced()
	if _, ok := s["new"]; ok || len(s) != 1 {
		t.Fatalf("move did not evict: %+v", s)
	}
}

func TestIndexMoveTree(t *testing.T) {
	db := open(t)
	if err := db.UpdateIndex(map[string]IndexEntry{
		"/d/a":  {Stat: Stat{Size: 1}, ContentHash: []byte("a")},
		"/d/b":  {Stat: Stat{Size: 2}, ContentHash: []byte("b")},
		"/dx":   {Stat: Stat{Size: 3}, ContentHash: []byte("c")},
		"/e/zz": {Stat: Stat{Size: 4}, ContentHash: []byte("stale")},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.MoveIndexTree("/d", "/e"); err != nil {
		t.Fatal(err)
	}
	idx, _ := db.Index()
	if string(idx["/e/a"].ContentHash) != "a" || string(idx["/e/b"].ContentHash) != "b" || string(idx["/dx"].ContentHash) != "c" {
		t.Fatalf("index = %+v", idx)
	}
	if _, ok := idx["/d/a"]; ok {
		t.Fatal("old key kept")
	}
}

// TestUpgradeFromV1: an M2 state database gains the excluded table and
// keeps its data.
func TestUpgradeFromV1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(schema + `INSERT INTO meta VALUES ('cursor', '7'); PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if n, _, _ := db.GetInt(KeyCursor); n != 7 {
		t.Fatalf("cursor lost: %d", n)
	}
	if ex, err := db.Excluded(); err != nil || len(ex) != 0 {
		t.Fatalf("excluded after upgrade: %v %v", ex, err)
	}
}

func TestExcludedAndControl(t *testing.T) {
	db := open(t)
	seq := func() string { v, _ := db.Get(KeyControlSeq); return v }
	if err := db.SetExcluded("id1", "/a", true); err != nil {
		t.Fatal(err)
	}
	if err := db.SetExcluded("id2", "/b", true); err != nil {
		t.Fatal(err)
	}
	if err := db.SetExcluded("id1", "", false); err != nil {
		t.Fatal(err)
	}
	ex, err := db.Excluded()
	if err != nil || len(ex) != 1 || ex["id2"] != "/b" {
		t.Fatalf("excluded = %v %v", ex, err)
	}
	if seq() != "3" {
		t.Errorf("control seq %q after three changes", seq())
	}
	if err := db.SetControl(KeyApprovedDeletes, "5"); err != nil {
		t.Fatal(err)
	}
	if v, _ := db.Get(KeyApprovedDeletes); v != "5" || seq() != "4" {
		t.Errorf("approved %q, control seq %q", v, seq())
	}
}
