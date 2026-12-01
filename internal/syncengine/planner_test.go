package syncengine

import (
	"slices"
	"strings"
	"testing"
	"time"

	"dropboxlike/internal/dbxpath"
	"dropboxlike/internal/localdb"
	"dropboxlike/internal/syncignore"
)

// Tree specs for the tests: "id path hash inode" style, compact.
type sn struct { // synced
	id, path string
	dir      bool
	hash     string
	inode    uint64
}
type rn struct { // remote
	id, path string
	dir      bool
	hash     string
	rev      int64
}
type ln struct { // local
	path  string
	dir   bool
	hash  string
	inode uint64
	busy  bool
}

var testNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func h(s string) []byte {
	if s == "" {
		return nil
	}
	return []byte(s)
}

func input(synced []sn, remote []rn, local []ln) PlanInput {
	in := PlanInput{
		Local:  map[string]*LocalNode{},
		Remote: map[string]localdb.RemoteEntry{},
		Synced: map[string]localdb.SyncedEntry{},
		Device: "dev",
		Now:    testNow,
	}
	for _, s := range synced {
		in.Synced[s.id] = localdb.SyncedEntry{FileID: s.id, Path: s.path, IsDir: s.dir, Rev: 1, ContentHash: h(s.hash),
			Local: localdb.Stat{Inode: s.inode}}
	}
	for _, r := range remote {
		rev := r.rev
		if rev == 0 {
			rev = 1
		}
		in.Remote[r.id] = localdb.RemoteEntry{FileID: r.id, Path: r.path, IsDir: r.dir, Rev: rev, ContentHash: h(r.hash)}
	}
	for _, l := range local {
		in.Local[dbxpath.Lower(l.path)] = &LocalNode{Path: l.path, IsDir: l.dir, Hash: h(l.hash),
			Stat: localdb.Stat{Inode: l.inode}, Busy: l.busy}
	}
	return in
}

// describe renders an op as "kind id-or-path [-> to] [replaces x]".
func describe(o Op) string {
	s := o.Kind.String() + " "
	if o.FileID != "" {
		s += o.FileID
	} else {
		s += o.Path()
	}
	if o.To != "" {
		s += " -> " + o.To
	}
	if o.Replaces != "" {
		s += " replaces " + o.Replaces
	}
	return s
}

func describeAll(ops []Op) []string {
	out := make([]string, len(ops))
	for i, o := range ops {
		out[i] = describe(o)
	}
	return out
}

const conflictTag = " (dev 的衝突副本 2026-12-01)"

func TestPlan(t *testing.T) {
	// A file "f" at /a.txt, synced with content "v1" and inode 10, and the
	// same on the server unless a case says otherwise.
	base := sn{"f", "/a.txt", false, "v1", 10}
	same := rn{"f", "/a.txt", false, "v1", 1}
	here := ln{"/a.txt", false, "v1", 10, false}

	tests := []struct {
		name   string
		synced []sn
		remote []rn
		local  []ln
		want   []string // in Schedule order
	}{
		// --- design.md §7.2 table, one file -----------------------------
		{name: "nothing changed", synced: []sn{base}, remote: []rn{same}, local: []ln{here}},
		{name: "local modified: upload", synced: []sn{base}, remote: []rn{same},
			local: []ln{{"/a.txt", false, "v2", 10, false}}, want: []string{"upload f"}},
		{name: "remote modified: download", synced: []sn{base}, remote: []rn{{"f", "/a.txt", false, "v2", 5}},
			local: []ln{here}, want: []string{"download f"}},
		{name: "both modified alike: link", synced: []sn{base}, remote: []rn{{"f", "/a.txt", false, "v2", 5}},
			local: []ln{{"/a.txt", false, "v2", 10, false}}, want: []string{"link f"}},
		{name: "both modified differently: conflict copy", synced: []sn{base},
			remote: []rn{{"f", "/a.txt", false, "v3", 5}}, local: []ln{{"/a.txt", false, "v2", 10, false}},
			want: []string{"conflict f -> /a" + conflictTag + ".txt"}},
		{name: "editor atomic save (new inode, same path) is a modify", synced: []sn{base}, remote: []rn{same},
			local: []ln{{"/a.txt", false, "v2", 99, false}}, want: []string{"upload f"}},
		{name: "busy file is left alone", synced: []sn{base}, remote: []rn{{"f", "/a.txt", false, "v3", 5}},
			local: []ln{{"/a.txt", false, "", 10, true}}},

		// --- deletes ------------------------------------------------------
		{name: "local delete: delete remote", synced: []sn{base}, remote: []rn{same},
			want: []string{"delete-remote f"}},
		{name: "local delete vs remote modify: modify wins", synced: []sn{base},
			remote: []rn{{"f", "/a.txt", false, "v2", 5}}, want: []string{"download f"}},
		{name: "remote delete: delete local", synced: []sn{base}, local: []ln{here},
			want: []string{"delete-local f"}},
		{name: "remote delete vs local modify: modify wins as a new file", synced: []sn{base},
			local: []ln{{"/a.txt", false, "v2", 10, false}}, want: []string{"upload /a.txt replaces f"}},
		{name: "deleted on both sides: forget", synced: []sn{base}, want: []string{"forget f"}},

		// --- adds ---------------------------------------------------------
		{name: "local add: upload", local: []ln{{"/new.txt", false, "n", 20, false}},
			want: []string{"upload /new.txt"}},
		{name: "local add folder with file: folder first", local: []ln{{"/d/x", false, "n", 21, false}, {"/d", true, "", 20, false}},
			want: []string{"create-folder /d", "upload /d/x"}},
		{name: "remote add: download", remote: []rn{{"g", "/new.txt", false, "n", 3}},
			want: []string{"download g"}},
		{name: "remote add folder with file: mkdir first", remote: []rn{{"g", "/d/x", false, "n", 3}, {"d", "/d", true, "", 2}},
			want: []string{"mkdir-local d", "download g"}},
		{name: "first sync, same content on both sides: link", remote: []rn{{"g", "/a.txt", false, "v1", 3}},
			local: []ln{{"/a.txt", false, "v1", 20, false}}, want: []string{"link g"}},
		{name: "first sync, same folder on both sides: link", remote: []rn{{"d", "/D", true, "", 3}},
			local: []ln{{"/d", true, "", 20, false}}, want: []string{"link d"}},
		{name: "added on both sides with different content: conflict copy", remote: []rn{{"g", "/a.txt", false, "r", 3}},
			local: []ln{{"/a.txt", false, "l", 20, false}}, want: []string{"conflict g -> /a" + conflictTag + ".txt"}},
		{name: "file vs folder added at one path: conflict copy", remote: []rn{{"g", "/a", true, "", 3}},
			local: []ln{{"/a", false, "l", 20, false}}, want: []string{"conflict g -> /a" + conflictTag}},
		{name: "conflict name skips taken names", remote: []rn{{"g", "/a.txt", false, "r", 3}},
			local: []ln{{"/a.txt", false, "l", 20, false}, {"/a" + conflictTag + ".txt", false, "x", 21, false}},
			want:  []string{"upload /a" + conflictTag + ".txt", "conflict g -> /a (dev 的衝突副本 2026-12-01 2).txt"}},

		// --- moves --------------------------------------------------------
		{name: "local rename (same inode): move remote", synced: []sn{base}, remote: []rn{same},
			local: []ln{{"/b.txt", false, "v1", 10, false}}, want: []string{"move-remote f -> /b.txt"}},
		{name: "local rename and edit: move first", synced: []sn{base}, remote: []rn{same},
			local: []ln{{"/b.txt", false, "v2", 10, false}}, want: []string{"move-remote f -> /b.txt"}},
		{name: "remote rename: move local", synced: []sn{base}, remote: []rn{{"f", "/b.txt", false, "v1", 5}},
			local: []ln{here}, want: []string{"move-local f -> /b.txt"}},
		{name: "renamed differently on both sides: remote name wins", synced: []sn{base},
			remote: []rn{{"f", "/r.txt", false, "v1", 5}}, local: []ln{{"/l.txt", false, "v1", 10, false}},
			want: []string{"move-local f -> /r.txt"}},
		{name: "renamed alike on both sides: link", synced: []sn{base},
			remote: []rn{{"f", "/b.txt", false, "v1", 5}}, local: []ln{{"/b.txt", false, "v1", 10, false}},
			want: []string{"link f"}},
		{name: "case-only local rename", synced: []sn{base}, remote: []rn{same},
			local: []ln{{"/A.txt", false, "v1", 10, false}}, want: []string{"move-remote f -> /A.txt"}},
		{name: "local folder rename moves only the folder",
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 2}, {"y", "/d/y", false, "2", 3}},
			remote: []rn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 1}, {"y", "/d/y", false, "2", 1}},
			local:  []ln{{"/e", true, "", 1, false}, {"/e/x", false, "1", 2, false}, {"/e/y", false, "2", 3, false}},
			want:   []string{"move-remote d -> /e"}},
		{name: "remote folder rename moves only the folder",
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 2}},
			remote: []rn{{"d", "/e", true, "", 7}, {"x", "/e/x", false, "1", 1}},
			local:  []ln{{"/d", true, "", 1, false}, {"/d/x", false, "1", 2, false}},
			want:   []string{"move-local d -> /e"}},
		{name: "local rename over another synced file: overwrite",
			synced: []sn{base, {"g", "/b.txt", false, "w", 11}},
			remote: []rn{same, {"g", "/b.txt", false, "w", 1}},
			local:  []ln{{"/b.txt", false, "v1", 10, false}},
			want:   []string{"delete-remote f", "upload g"}},
		{name: "local rename onto a path taken on the server: step aside",
			synced: []sn{base},
			remote: []rn{same, {"g", "/b.txt", false, "w", 3}},
			local:  []ln{{"/b.txt", false, "v1", 10, false}},
			want:   []string{"move-local f -> /b" + conflictTag + ".txt"}},
		{name: "remote rename onto a local add: local add steps aside",
			synced: []sn{base}, remote: []rn{{"f", "/b.txt", false, "v1", 5}},
			local: []ln{here, {"/b.txt", false, "mine", 30, false}},
			want:  []string{"move-local /b.txt -> /b" + conflictTag + ".txt", "move-local f -> /b.txt"}},

		{name: "remote swap of two names: park one, no deadlock",
			synced: []sn{base, {"g", "/b.txt", false, "w", 11}},
			remote: []rn{{"f", "/b.txt", false, "v1", 5}, {"g", "/a.txt", false, "w", 6}},
			local:  []ln{here, {"/b.txt", false, "w", 11, false}},
			want:   []string{"move-local f -> /b (移動中).txt", "move-local g -> /a (移動中).txt"}},
		{name: "remote rename onto a file deleted on the server: delete runs first",
			synced: []sn{base, {"g", "/b.txt", false, "w", 11}},
			remote: []rn{{"f", "/b.txt", false, "v1", 5}},
			local:  []ln{here, {"/b.txt", false, "w", 11, false}},
			want:   []string{"delete-local g", "move-local f -> /b.txt"}},
		{name: "remote rename onto a locally edited file deleted on the server: edit steps aside",
			synced: []sn{base, {"g", "/b.txt", false, "w", 11}},
			remote: []rn{{"f", "/b.txt", false, "v1", 5}},
			local:  []ln{here, {"/b.txt", false, "edited", 11, false}},
			want:   []string{"move-local /b.txt -> /b" + conflictTag + ".txt", "move-local f -> /b.txt"}},
		{name: "remote moved children out, then deleted the folder: folder not re-created",
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 2}},
			remote: []rn{{"x", "/x", false, "1", 7}},
			local:  []ln{{"/d", true, "", 1, false}, {"/d/x", false, "1", 2, false}},
			// The rmdir fails while x is still inside; it succeeds next round.
			want: []string{"delete-local d", "move-local x -> /x"}},
		{name: "local moved children out, then deleted the folder: folder not re-created",
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 2}},
			remote: []rn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 1}},
			local:  []ln{{"/x", false, "1", 2, false}},
			want:   []string{"move-remote x -> /x"}},

		// --- folders deleted on one side ------------------------------------
		{name: "remote folder delete, nothing changed: delete local deepest first",
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 2}},
			local:  []ln{{"/d", true, "", 1, false}, {"/d/x", false, "1", 2, false}},
			want:   []string{"delete-local x", "delete-local d"}},
		{name: "remote folder delete vs local edit inside: re-create folder",
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 2}},
			local:  []ln{{"/d", true, "", 1, false}, {"/d/x", false, "2", 2, false}},
			want:   []string{"create-folder /d replaces d", "upload /d/x replaces x"}},
		{name: "remote folder delete vs local add inside: re-create folder",
			synced: []sn{{"d", "/d", true, "", 1}},
			local:  []ln{{"/d", true, "", 1, false}, {"/d/new", false, "n", 5, false}},
			want:   []string{"create-folder /d replaces d", "upload /d/new"}},
		{name: "local folder delete, nothing changed: one delete of the folder",
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 2}},
			remote: []rn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 1}},
			want:   []string{"delete-remote d"}},
		{name: "local folder delete vs remote add inside: re-create locally",
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 2}},
			remote: []rn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 1}, {"n", "/d/new", false, "n", 9}},
			want:   []string{"delete-remote x", "mkdir-local d", "download n"}},
		{name: "local folder delete vs remote edit inside: re-create locally",
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "1", 2}},
			remote: []rn{{"d", "/d", true, "", 1}, {"x", "/d/x", false, "2", 9}},
			want:   []string{"mkdir-local d", "download x"}},

		// --- replacements at one path ---------------------------------------
		{name: "file replaced by a folder locally",
			synced: []sn{base}, remote: []rn{same}, local: []ln{{"/a.txt", true, "", 40, false}},
			want: []string{"delete-remote f", "create-folder /a.txt"}},
		{name: "remote delete + re-add, local unchanged: delete then download",
			synced: []sn{base}, remote: []rn{{"g", "/a.txt", false, "v9", 9}}, local: []ln{here},
			want: []string{"delete-local f", "download g"}},
		{name: "remote delete + re-add vs local edit: conflict copy",
			synced: []sn{base}, remote: []rn{{"g", "/a.txt", false, "v9", 9}},
			local: []ln{{"/a.txt", false, "v2", 10, false}},
			want:  []string{"forget f", "conflict g -> /a" + conflictTag + ".txt"}},
		{name: "remote folder replaced by a file vs local add in folder: conflict copy",
			synced: []sn{{"d", "/d", true, "", 1}},
			remote: []rn{{"g", "/d", false, "file", 9}},
			local:  []ln{{"/d", true, "", 1, false}, {"/d/new", false, "n", 5, false}},
			want:   []string{"forget d", "conflict g -> /d" + conflictTag, "upload /d/new"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ops, _ := Schedule(Plan(input(tc.synced, tc.remote, tc.local)))
			got := describeAll(ops)
			if !slices.Equal(got, tc.want) {
				t.Errorf("plan:\n  got  %q\n  want %q", got, tc.want)
			}
		})
	}
}

// TestPlanStable checks that a converged state plans nothing, for a tree
// with folders, case differences and many entries.
func TestPlanStable(t *testing.T) {
	var synced []sn
	var remote []rn
	var local []ln
	for i, p := range []string{"/A", "/A/b.txt", "/A/C", "/A/C/d", "/e.TXT", "/f g"} {
		dir := !strings.Contains(p, ".") && p != "/A/C/d" && p != "/f g"
		hash := ""
		if !dir {
			hash = "h" + p
		}
		id := string(rune('a' + i))
		synced = append(synced, sn{id, p, dir, hash, uint64(i + 1)})
		remote = append(remote, rn{id, p, dir, hash, 1})
		local = append(local, ln{p, dir, hash, uint64(i + 1), false})
	}
	if ops := Plan(input(synced, remote, local)); len(ops) != 0 {
		t.Errorf("converged state planned %q", describeAll(ops))
	}
}

// TestPlanFolderDeleteAfterMovesOut follows the two "moved children out"
// cases into their second round: the folder delete comes only after the
// moves, so the server never deletes the moved entries with the folder.
func TestPlanFolderDeleteAfterMovesOut(t *testing.T) {
	in := input(
		[]sn{{"d", "/d", true, "", 1}, {"x", "/x", false, "1", 2}},
		[]rn{{"d", "/d", true, "", 1}, {"x", "/x", false, "1", 8}},
		[]ln{{"/x", false, "1", 2, false}},
	)
	ops, movesOnly := Schedule(Plan(in))
	if got, want := describeAll(ops), []string{"delete-remote d", "link x"}; movesOnly || !slices.Equal(got, want) {
		t.Errorf("got %q (moves only %v), want %q", got, movesOnly, want)
	}
}

func TestScheduleMovesOnly(t *testing.T) {
	in := input(
		[]sn{base(), {"g", "/g.txt", false, "1", 11}},
		[]rn{{"f", "/a.txt", false, "v1", 1}, {"g", "/g.txt", false, "2", 4}},
		[]ln{{"/b.txt", false, "v1", 10, false}, {"/g.txt", false, "1", 11, false}, {"/new", true, "", 12, false}},
	)
	ops, movesOnly := Schedule(Plan(in))
	if !movesOnly {
		t.Fatal("want a moves-only round")
	}
	// The download of g waits for the next round; folder creations run.
	if got, want := describeAll(ops), []string{"create-folder /new", "move-remote f -> /b.txt"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func base() sn { return sn{"f", "/a.txt", false, "v1", 10} }

// TestPlanIgnoreAndExclude covers .syncignore (design.md §7.5) and
// selective sync (§7.7): left-out entries are never uploaded, fetched or
// deleted on the server, and excluded ones leave this device.
func TestPlanIgnoreAndExclude(t *testing.T) {
	ex := map[string]string{"e": "/ex"}
	exDir := rn{"e", "/ex", true, "", 1}
	tests := []struct {
		name         string
		rules        string // root .syncignore
		ignoredLocal []string
		excluded     map[string]string
		synced       []sn
		remote       []rn
		local        []ln
		want         []string
	}{
		// --- .syncignore ----------------------------------------------------
		{name: "ignored local file is not uploaded", rules: "*.log", ignoredLocal: []string{"/x.log"}},
		{name: "ignored remote add is not downloaded", rules: "*.log",
			remote: []rn{{"r", "/x.log", false, "1", 1}}},
		{name: "synced then ignored: frozen, never deleted", rules: "*.log", ignoredLocal: []string{"/a.log"},
			synced: []sn{{"f", "/a.log", false, "1", 10}}, remote: []rn{{"f", "/a.log", false, "1", 1}}},
		{name: "frozen and modified remotely: still frozen", rules: "*.log", ignoredLocal: []string{"/a.log"},
			synced: []sn{{"f", "/a.log", false, "1", 10}}, remote: []rn{{"f", "/a.log", false, "2", 5}}},
		{name: "frozen and deleted remotely: forget, keep the local file", rules: "*.log", ignoredLocal: []string{"/a.log"},
			synced: []sn{{"f", "/a.log", false, "1", 10}}, want: []string{"forget f"}},
		{name: "renamed remotely to an ignored name: follow", rules: "*.log",
			synced: []sn{{"f", "/a.txt", false, "1", 10}}, remote: []rn{{"f", "/a.log", false, "1", 5}},
			local: []ln{{"/a.txt", false, "1", 10, false}}, want: []string{"move-local f -> /a.log"}},
		{name: "renamed locally from an ignored name: a new file", rules: "*.log",
			synced: []sn{{"f", "/a.log", false, "1", 10}}, remote: []rn{{"f", "/a.log", false, "1", 1}},
			local: []ln{{"/a.txt", false, "1", 10, false}}, want: []string{"upload /a.txt"}},
		{name: "remote folder delete vs ignored file inside: re-create folder", rules: "*.log",
			ignoredLocal: []string{"/d/x.log"}, synced: []sn{{"d", "/d", true, "", 1}},
			local: []ln{{"/d", true, "", 1, false}}, want: []string{"create-folder /d replaces d"}},
		{name: "local folder delete vs remote file ignored here: re-create locally", rules: "*.log",
			synced: []sn{{"d", "/d", true, "", 1}},
			remote: []rn{{"d", "/d", true, "", 1}, {"n", "/d/x.log", false, "1", 3}},
			want:   []string{"mkdir-local d"}},
		{name: "remote add where an ignored local folder is", rules: "build/", ignoredLocal: []string{"/build"},
			remote: []rn{{"r", "/build", false, "1", 1}}},

		// --- selective sync -------------------------------------------------
		{name: "excluded remote adds are not downloaded", excluded: ex,
			remote: []rn{exDir, {"y", "/ex/y", false, "1", 1}}},
		{name: "newly excluded, unchanged: delete local copies only", excluded: ex,
			synced: []sn{{"e", "/ex", true, "", 50}, {"y", "/ex/y", false, "1", 51}},
			remote: []rn{exDir, {"y", "/ex/y", false, "1", 1}},
			local:  []ln{{"/ex", true, "", 50, false}, {"/ex/y", false, "1", 51, false}},
			want:   []string{"delete-local y", "delete-local e"}},
		{name: "newly excluded, changed locally: stop tracking, keep the file", excluded: ex,
			synced: []sn{{"e", "/ex", true, "", 50}, {"y", "/ex/y", false, "1", 51}},
			remote: []rn{exDir, {"y", "/ex/y", false, "1", 1}},
			local:  []ln{{"/ex", true, "", 50, false}, {"/ex/y", false, "2", 51, false}},
			want:   []string{"forget e", "forget y"}},
		{name: "local leftovers in an excluded folder: conflict copy of the folder", excluded: ex,
			remote: []rn{exDir, {"y", "/ex/y", false, "1", 1}},
			local:  []ln{{"/ex", true, "", 50, false}, {"/ex/y", false, "2", 51, false}},
			want:   []string{"move-local /ex -> /ex" + conflictTag}},
		{name: "deleted locally while excluded: never deleted on the server", excluded: ex,
			synced: []sn{{"e", "/ex", true, "", 50}, {"y", "/ex/y", false, "1", 51}},
			remote: []rn{exDir, {"y", "/ex/y", false, "1", 1}},
			want:   []string{"forget e", "forget y"}},
		{name: "excluded folder renamed remotely: still excluded", excluded: ex,
			synced: []sn{{"e", "/ex", true, "", 50}, {"y", "/ex/y", false, "1", 51}},
			remote: []rn{{"e", "/ex2", true, "", 7}, {"y", "/ex2/y", false, "1", 1}},
			local:  []ln{{"/ex", true, "", 50, false}, {"/ex/y", false, "1", 51, false}},
			want:   []string{"delete-local y", "delete-local e"}},
		{name: "moved remotely into an excluded folder: leaves this device", excluded: ex,
			synced: []sn{base()}, remote: []rn{exDir, {"f", "/ex/a.txt", false, "v1", 5}},
			local: []ln{{"/a.txt", false, "v1", 10, false}}, want: []string{"delete-local f"}},
		{name: "moved remotely out of an excluded folder: downloaded", excluded: ex,
			remote: []rn{exDir, {"y", "/y", false, "1", 5}}, want: []string{"download y"}},
		{name: "local delete of a folder holding an excluded one: re-create locally",
			excluded: map[string]string{"e": "/p/ex"},
			synced:   []sn{{"p", "/p", true, "", 1}},
			remote:   []rn{{"p", "/p", true, "", 1}, {"e", "/p/ex", true, "", 2}, {"z", "/p/ex/z", false, "1", 3}},
			want:     []string{"mkdir-local p"}},
		{name: "local move into an excluded folder is not a rename", excluded: ex,
			synced: []sn{base()}, remote: []rn{exDir, {"f", "/a.txt", false, "v1", 1}},
			local: []ln{{"/ex", true, "", 50, false}, {"/ex/a.txt", false, "v1", 10, false}},
			want:  []string{"move-local /ex -> /ex" + conflictTag}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := input(tc.synced, tc.remote, tc.local)
			var m syncignore.Matcher
			m.Add("/", []byte(tc.rules))
			in.Ignore, in.IgnoredLocal, in.Excluded = m.Ignored, tc.ignoredLocal, tc.excluded
			ops, _ := Schedule(Plan(in))
			if got := describeAll(ops); !slices.Equal(got, tc.want) {
				t.Errorf("plan:\n  got  %q\n  want %q", got, tc.want)
			}
		})
	}
}

// TestPlanMountsAndReadOnly covers shared folders (design.md §8.4): mount
// points in the root namespace are folders that are never merged with a
// local one, and a viewer's plan never sends anything to the server.
func TestPlanMountsAndReadOnly(t *testing.T) {
	tests := []struct {
		name     string
		mounts   map[string]int64 // remote file_id → mounted namespace
		readOnly bool
		synced   []sn
		remote   []rn
		local    []ln
		want     []string
	}{
		{name: "mount added, nothing local: create the folder", mounts: map[string]int64{"m": 7},
			remote: []rn{{"m", "/S", true, "", 4}}, want: []string{"mkdir-local m"}},
		{name: "mount added where a local folder is: conflict copy, never merged", mounts: map[string]int64{"m": 7},
			remote: []rn{{"m", "/S", true, "", 4}}, local: []ln{{"/S", true, "", 3, false}},
			want: []string{"conflict m -> /S" + conflictTag}},
		{name: "plain remote folder add over a local folder still merges",
			remote: []rn{{"m", "/S", true, "", 4}}, local: []ln{{"/S", true, "", 3, false}},
			want: []string{"link m"}},
		{name: "synced folder became a mount (shared): link", mounts: map[string]int64{"d": 7},
			synced: []sn{{"d", "/S", true, "", 3}}, remote: []rn{{"d", "/S", true, "", 9}},
			local: []ln{{"/S", true, "", 3, false}}, want: []string{"link d"}},
		{name: "mount folder deleted locally: unmount", mounts: map[string]int64{"m": 7},
			synced: []sn{{"m", "/S", true, "", 3}}, remote: []rn{{"m", "/S", true, "", 4}},
			want: []string{"delete-remote m"}},
		{name: "mount folder renamed locally: move the mount point", mounts: map[string]int64{"m": 7},
			synced: []sn{{"m", "/S", true, "", 3}}, remote: []rn{{"m", "/S", true, "", 4}},
			local: []ln{{"/T", true, "", 3, false}}, want: []string{"move-remote m -> /T"}},

		{name: "read-only: local edit is evicted, then fetched again", readOnly: true,
			synced: []sn{base()}, remote: []rn{{"f", "/a.txt", false, "v1", 1}},
			local: []ln{{"/a.txt", false, "v2", 10, false}}, want: []string{"evict f"}},
		{name: "read-only: local add is evicted", readOnly: true,
			local: []ln{{"/new.txt", false, "n", 20, false}}, want: []string{"evict /new.txt"}},
		{name: "read-only: local delete is fetched again", readOnly: true,
			synced: []sn{base()}, remote: []rn{{"f", "/a.txt", false, "v1", 1}}, want: []string{"download f"}},
		{name: "read-only: local rename is reverted", readOnly: true,
			synced: []sn{base()}, remote: []rn{{"f", "/a.txt", false, "v1", 1}},
			local: []ln{{"/b.txt", false, "v1", 10, false}}, want: []string{"move-local f -> /a.txt"}},
		{name: "read-only: new folder is evicted whole", readOnly: true,
			local: []ln{{"/n", true, "", 30, false}, {"/n/x.txt", false, "x", 31, false}}, want: []string{"evict /n"}},
		{name: "read-only: deleted folder is re-created and refilled", readOnly: true,
			synced: []sn{{"d", "/d", true, "", 1}, {"x", "/d/x.txt", false, "x", 2}},
			remote: []rn{{"d", "/d", true, "", 1}, {"x", "/d/x.txt", false, "x", 1}},
			want:   []string{"mkdir-local d", "download x"}},
		{name: "read-only: local edit vs remote delete is evicted", readOnly: true,
			synced: []sn{base()}, local: []ln{{"/a.txt", false, "v2", 10, false}}, want: []string{"evict /a.txt"}},
		{name: "read-only: remote edits still arrive", readOnly: true,
			synced: []sn{base()}, remote: []rn{{"f", "/a.txt", false, "v2", 5}},
			local: []ln{{"/a.txt", false, "v1", 10, false}}, want: []string{"download f"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := input(tc.synced, tc.remote, tc.local)
			for id, ns := range tc.mounts {
				r := in.Remote[id]
				r.MountNS = ns
				in.Remote[id] = r
			}
			in.ReadOnly = tc.readOnly
			ops, _ := Schedule(Plan(in))
			if got := describeAll(ops); !slices.Equal(got, tc.want) {
				t.Errorf("plan:\n  got  %q\n  want %q", got, tc.want)
			}
		})
	}
}
