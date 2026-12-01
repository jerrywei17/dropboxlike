package e2e

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/chunker"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

func write(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// tree returns rel path -> SHA-256 of every regular file under root.
func tree(t *testing.T, root string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = sha256.Sum256(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestUploadDownloadRoundTrip is the M1 acceptance flow (design.md §13.2)
// at test scale: one device uploads a folder, another device lists and
// downloads it, and every file hash matches.
func TestUploadDownloadRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.register("alice@example.com")
	a := e.login("alice@example.com", "laptop")
	b := e.login("alice@example.com", "desktop")

	src := t.TempDir()
	dup := random(2 << 20)
	write(t, src, "docs/readme.txt", []byte("hello"))
	write(t, src, "docs/deep/nested/big.bin", random(20<<20)) // several CDC blocks
	write(t, src, "empty.txt", nil)
	write(t, src, "copies/one.bin", dup)
	write(t, src, "copies/two.bin", dup)             // dedup within a user
	write(t, src, "zeros.bin", make([]byte, 40<<20)) // the same max-size block repeated
	write(t, src, "café.txt", []byte("nfd name"))   // NFD on disk, NFC on server
	write(t, src, ".DS_Store", []byte("ignored"))
	write(t, src, "docs/~$lock.docx", []byte("ignored"))
	if err := os.MkdirAll(filepath.Join(src, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}

	st := a.upload(src, "/proj")
	if st.Files.Load() != 7 {
		t.Errorf("committed %d files, want 7", st.Files.Load())
	}

	listing := b.list("/proj")
	if _, ok := listing["/proj/café.txt"]; !ok {
		t.Errorf("NFC path missing from listing: %v", keys(listing))
	}
	if _, ok := listing["/proj/.DS_Store"]; ok {
		t.Error("ignored file was uploaded")
	}
	if e := listing["/proj/emptydir"]; e == nil || !e.GetIsDir() {
		t.Error("empty folder missing")
	}
	zeros := listing["/proj/zeros.bin"]
	if n := len(zeros.GetBlocks()); n != 3 || !bytes.Equal(zeros.GetBlocks()[0].GetHash(), zeros.GetBlocks()[1].GetHash()) {
		t.Errorf("zeros.bin blocks = %d, want 3 with a repeated hash", n)
	}

	dst := filepath.Join(t.TempDir(), "restore")
	if _, err := b.download("/proj", dst); err != nil {
		t.Fatal(err)
	}
	want := tree(t, src)
	delete(want, ".DS_Store")
	delete(want, "docs/~$lock.docx")
	delete(want, "café.txt")
	want["café.txt"] = sha256.Sum256([]byte("nfd name"))
	got := tree(t, dst)
	if len(got) != len(want) {
		t.Errorf("downloaded %d files, want %d: %v", len(got), len(want), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: content differs after round trip", k)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, ".sync-tmp")); !os.IsNotExist(err) {
		t.Error(".sync-tmp left behind")
	}

	// Uploading again changes nothing.
	st = a.upload(src, "/proj")
	if st.Files.Load() != 0 || st.Bytes.Load() != 0 || st.Unchanged.Load() != 7 {
		t.Errorf("re-upload: files=%d bytes=%d unchanged=%d", st.Files.Load(), st.Bytes.Load(), st.Unchanged.Load())
	}

	// Content the user already stored is not sent again (per-user dedup).
	write(t, src, "copies/three.bin", dup)
	if st = a.upload(src, "/proj"); st.Files.Load() != 1 || st.Bytes.Load() != 0 || st.DedupBlocks.Load() != 1 {
		t.Errorf("dedup: files=%d bytes=%d dedup=%d", st.Files.Load(), st.Bytes.Load(), st.DedupBlocks.Load())
	}

	// A modified file becomes a new revision of the same file.
	before := listing["/proj/docs/readme.txt"]
	write(t, src, "docs/readme.txt", []byte("hello, world"))
	if st = a.upload(src, "/proj"); st.Files.Load() != 1 {
		t.Errorf("modify: committed %d files", st.Files.Load())
	}
	after := b.list("/proj")["/proj/docs/readme.txt"]
	if after.GetFileId() != before.GetFileId() || after.GetRev() <= before.GetRev() {
		t.Errorf("modify: file %s rev %d -> file %s rev %d", before.GetFileId(), before.GetRev(), after.GetFileId(), after.GetRev())
	}

	// Downloading over a different local file never overwrites it.
	if err := os.WriteFile(filepath.Join(dst, "empty.txt"), []byte("local edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	st2, err := b.download("/proj", dst)
	if err == nil || len(st2.Problems()) != 2 { // readme.txt changed remotely, empty.txt locally
		t.Errorf("download over changed files: err=%v problems=%v", err, st2.Problems())
	}
	if data, _ := os.ReadFile(filepath.Join(dst, "empty.txt")); string(data) != "local edit" {
		t.Error("local file was overwritten")
	}
}

func keys(m map[string]*dbxv1.FileEntry) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func refs(data []byte) ([]*dbxv1.BlockRef, int64) {
	blocks, _ := chunker.Split(bytes.NewReader(data), chunker.Default)
	var out []*dbxv1.BlockRef
	for _, b := range blocks {
		out = append(out, &dbxv1.BlockRef{Hash: b.Hash[:], Size: b.Size})
	}
	return out, int64(len(data))
}

// commit runs the two-phase commit for data, PUTting requested blocks
// straight to their presigned URLs.
func (c *client) commit(req *dbxv1.CommitFileRequest, data []byte) *dbxv1.CommitFileResponse {
	c.t.Helper()
	req.Blocks, req.Size = refs(data)
	if req.NsId == 0 {
		req.NsId = c.ns
	}
	blocks, _ := chunker.Split(bytes.NewReader(data), chunker.Default)
	for range 3 {
		resp, err := c.meta.CommitFile(ctx(c.t), req)
		if err != nil {
			c.t.Fatalf("commit: %v", err)
		}
		if resp.GetStatus() != dbxv1.CommitFileResponse_NEED_BLOCKS {
			return resp
		}
		for _, n := range resp.GetNeed() {
			for _, b := range blocks {
				if bytes.Equal(b.Hash[:], n.GetHash()) {
					put(c.t, n, data[b.Offset:b.Offset+b.Size])
				}
			}
		}
	}
	c.t.Fatal("commit did not converge")
	return nil
}

func put(t *testing.T, n *dbxv1.BlockTransfer, body []byte) {
	t.Helper()
	req, err := http.NewRequest(n.GetMethod(), n.GetUrl(), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range n.GetHeaders() {
		if k != "Content-Length" {
			req.Header.Set(k, v)
		}
	}
	req.ContentLength = int64(len(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT: %s", resp.Status)
	}
}

func TestCommitRules(t *testing.T) {
	e := newEnv(t)
	e.register("alice@example.com")
	a := e.login("alice@example.com", "laptop")
	cx := ctx(t)

	// Parent folders must exist.
	_, err := a.meta.CommitFile(cx, &dbxv1.CommitFileRequest{NsId: a.ns, Path: "/no/such/file.txt"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("missing parent: %v", err)
	}
	// Sizes must add up.
	r, _ := refs([]byte("abc"))
	_, err = a.meta.CommitFile(cx, &dbxv1.CommitFileRequest{NsId: a.ns, Path: "/x", Blocks: r, Size: 4})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad size: %v", err)
	}

	// New file: NEED_BLOCKS hands out presigned PUTs bound to the hash.
	data := random(3000)
	r, size := refs(data)
	resp, err := a.meta.CommitFile(cx, &dbxv1.CommitFileRequest{NsId: a.ns, Path: "/f.txt", Blocks: r, Size: size})
	if err != nil || resp.GetStatus() != dbxv1.CommitFileResponse_NEED_BLOCKS || len(resp.GetNeed()) != 1 {
		t.Fatalf("first commit: %v %v", resp, err)
	}
	if h := resp.GetNeed()[0].GetHeaders(); h["X-Amz-Checksum-Sha256"] == "" {
		t.Errorf("upload headers %v lack the checksum", h)
	}

	// The object store itself rejects content that does not match the hash.
	tampered := append([]byte{}, data...)
	tampered[0] ^= 0xff
	if code := tryPut(resp.GetNeed()[0], tampered); code == http.StatusOK {
		t.Error("object store accepted content that does not match the block hash")
	}

	f := a.commit(&dbxv1.CommitFileRequest{Path: "/f.txt"}, data)
	if f.GetStatus() != dbxv1.CommitFileResponse_OK || f.GetFileId() == "" {
		t.Fatalf("commit: %v", f)
	}
	// A lost response retried as a new file is a no-op.
	again := a.commit(&dbxv1.CommitFileRequest{Path: "/F.TXT"}, data)
	if again.GetStatus() != dbxv1.CommitFileResponse_OK || again.GetRev() != f.GetRev() || again.GetFileId() != f.GetFileId() {
		t.Errorf("idempotent retry: %v", again)
	}
	// A different new file on the same path (any case) conflicts.
	if c := a.commit(&dbxv1.CommitFileRequest{Path: "/F.txt"}, []byte("other")); c.GetStatus() != dbxv1.CommitFileResponse_CONFLICT {
		t.Errorf("same path, other content: %v", c)
	}
	// Modify with the right parent_rev, then a stale one conflicts.
	m := a.commit(&dbxv1.CommitFileRequest{Path: "/f.txt", FileId: f.GetFileId(), ParentRev: f.GetRev()}, []byte("v2"))
	if m.GetStatus() != dbxv1.CommitFileResponse_OK || m.GetRev() <= f.GetRev() {
		t.Fatalf("modify: %v", m)
	}
	stale := a.commit(&dbxv1.CommitFileRequest{Path: "/f.txt", FileId: f.GetFileId(), ParentRev: f.GetRev()}, []byte("v3"))
	if stale.GetStatus() != dbxv1.CommitFileResponse_CONFLICT || stale.GetLatestRev() != m.GetRev() {
		t.Errorf("stale parent_rev: %v", stale)
	}

	// Quota is checked before any upload.
	if _, err := e.db.Exec(cx, `UPDATE users SET quota_bytes = used_bytes + 10 WHERE user_id = $1`, a.userID); err != nil {
		t.Fatal(err)
	}
	q, err := a.meta.CommitFile(cx, &dbxv1.CommitFileRequest{NsId: a.ns, Path: "/big", Blocks: r, Size: size})
	if err != nil || q.GetStatus() != dbxv1.CommitFileResponse_QUOTA_EXCEEDED {
		t.Errorf("quota: %v %v", q, err)
	}
}

func TestAccessControl(t *testing.T) {
	e := newEnv(t)
	e.register("alice@example.com")
	e.register("bob@example.com")
	a := e.login("alice@example.com", "laptop")
	bob := e.login("bob@example.com", "phone")
	cx := ctx(t)

	src := t.TempDir()
	write(t, src, "secret.txt", random(1000))
	a.upload(src, "/")
	f := a.list("/")["/secret.txt"]

	// Bob can neither list Alice's namespace nor sign her blocks.
	_, err := bob.meta.ListFolder(cx, &dbxv1.ListFolderRequest{NsId: a.ns, Path: "/"})
	if err == nil {
		stream, _ := bob.meta.ListFolder(cx, &dbxv1.ListFolderRequest{NsId: a.ns, Path: "/"})
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("bob lists alice: %v", err)
	}
	_, err = bob.blocks.GetBlockURLs(cx, &dbxv1.GetBlockURLsRequest{
		NsId: a.ns, FileId: f.GetFileId(), Rev: f.GetRev(), Hashes: [][]byte{f.GetBlocks()[0].GetHash()},
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("bob signs alice's block: %v", err)
	}
	// Even Alice only gets URLs for hashes in the revision she names.
	other := sha256.Sum256([]byte("not in this file"))
	_, err = a.blocks.GetBlockURLs(cx, &dbxv1.GetBlockURLsRequest{
		NsId: a.ns, FileId: f.GetFileId(), Rev: f.GetRev(), Hashes: [][]byte{other[:]},
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("hash outside revision: %v", err)
	}
	// No token at all.
	_, err = dbxv1.NewMetadataServiceClient(mustDial(t, e.addr)).CommitFile(cx, &dbxv1.CommitFileRequest{NsId: a.ns, Path: "/x"})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("anonymous commit: %v", err)
	}
}

func TestMoveAndDelete(t *testing.T) {
	e := newEnv(t)
	e.register("alice@example.com")
	a := e.login("alice@example.com", "laptop")
	cx := ctx(t)

	src := t.TempDir()
	write(t, src, "Dir/a.txt", []byte("a"))
	write(t, src, "Dir/sub/b.txt", []byte("b"))
	write(t, src, "Dirt/c.txt", []byte("c")) // shares a prefix, must not move
	a.upload(src, "/")
	l := a.list("/")
	dir := l["/Dir"]

	mv, err := a.meta.MoveFile(cx, &dbxv1.MoveFileRequest{NsId: a.ns, FileId: dir.GetFileId(), ParentRev: dir.GetRev(), NewPath: "/Moved"})
	if err != nil || mv.GetStatus() != dbxv1.MoveFileResponse_OK {
		t.Fatalf("move: %v %v", mv, err)
	}
	l2 := a.list("/")
	for _, p := range []string{"/Moved", "/Moved/a.txt", "/Moved/sub", "/Moved/sub/b.txt", "/Dirt/c.txt"} {
		if l2[p] == nil {
			t.Errorf("%s missing after move; have %v", p, keys(l2))
		}
	}
	if l2["/Moved/sub/b.txt"].GetFileId() != l["/Dir/sub/b.txt"].GetFileId() {
		t.Error("file_id changed on move")
	}
	// A stale move conflicts; moving into itself is refused.
	if r, _ := a.meta.MoveFile(cx, &dbxv1.MoveFileRequest{NsId: a.ns, FileId: dir.GetFileId(), ParentRev: dir.GetRev(), NewPath: "/X"}); r.GetStatus() != dbxv1.MoveFileResponse_CONFLICT {
		t.Errorf("stale move: %v", r)
	}
	if _, err := a.meta.MoveFile(cx, &dbxv1.MoveFileRequest{NsId: a.ns, FileId: dir.GetFileId(), ParentRev: mv.GetRev(), NewPath: "/Moved/sub/x"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("move into itself: %v", err)
	}
	// Moved files download fine (their revision was carried over).
	dst := t.TempDir()
	if _, err := a.download("/Moved", dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "sub", "b.txt")); string(b) != "b" {
		t.Errorf("moved file content %q", b)
	}

	// Deleting a folder deletes its subtree, children first.
	del, err := a.meta.DeleteFile(cx, &dbxv1.DeleteFileRequest{NsId: a.ns, FileId: dir.GetFileId(), ParentRev: mv.GetRev()})
	if err != nil || del.GetStatus() != dbxv1.DeleteFileResponse_OK {
		t.Fatalf("delete: %v %v", del, err)
	}
	l3 := a.list("/")
	for p := range l3 {
		if strings.HasPrefix(p, "/Moved") {
			t.Errorf("%s survived folder delete", p)
		}
	}
	if l3["/Dirt/c.txt"] == nil {
		t.Error("sibling with shared prefix was deleted")
	}

	// The journal is gap-free and its last delete is the folder itself.
	var n, maxSeq int64
	var lastOp, lastPath string
	if err := e.db.QueryRow(cx, `SELECT count(*), max(seq) FROM journal WHERE ns_id = $1`, a.ns).Scan(&n, &maxSeq); err != nil {
		t.Fatal(err)
	}
	if n != maxSeq {
		t.Errorf("journal has %d entries up to seq %d", n, maxSeq)
	}
	if err := e.db.QueryRow(cx, `SELECT op, path FROM journal WHERE ns_id = $1 ORDER BY seq DESC LIMIT 1`, a.ns).Scan(&lastOp, &lastPath); err != nil {
		t.Fatal(err)
	}
	if lastOp != "delete" || lastPath != "/Moved" {
		t.Errorf("last journal entry %s %s", lastOp, lastPath)
	}
	// used_bytes is back to what is still live.
	var used int64
	_ = e.db.QueryRow(cx, `SELECT used_bytes FROM users WHERE user_id = $1`, a.userID).Scan(&used)
	if used != 1 {
		t.Errorf("used_bytes = %d, want 1", used)
	}
}

func TestRefreshRotation(t *testing.T) {
	e := newEnv(t)
	e.register("alice@example.com")
	conn := mustDial(t, e.addr)
	authc := dbxv1.NewAuthServiceClient(conn)
	cx := ctx(t)

	if _, err := authc.Login(cx, &dbxv1.LoginRequest{Email: "alice@example.com", Password: "nope-nope", DeviceName: "x", Platform: "linux"}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("wrong password: %v", err)
	}
	if _, err := authc.Register(cx, &dbxv1.RegisterRequest{Email: "ALICE@example.com", Password: "password123"}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("duplicate email: %v", err)
	}
	login, err := authc.Login(cx, &dbxv1.LoginRequest{Email: "alice@example.com", Password: "password123", DeviceName: "x", Platform: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	r1, err := authc.Refresh(cx, &dbxv1.RefreshRequest{RefreshToken: login.GetRefreshToken()})
	if err != nil || r1.GetRefreshToken() == login.GetRefreshToken() {
		t.Fatalf("refresh: %v", err)
	}
	// Reusing the rotated token revokes the device, including the new token.
	if _, err := authc.Refresh(cx, &dbxv1.RefreshRequest{RefreshToken: login.GetRefreshToken()}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("reuse: %v", err)
	}
	if _, err := authc.Refresh(cx, &dbxv1.RefreshRequest{RefreshToken: r1.GetRefreshToken()}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("token after reuse detection: %v", err)
	}
}

func tryPut(n *dbxv1.BlockTransfer, body []byte) int {
	req, _ := http.NewRequest(n.GetMethod(), n.GetUrl(), bytes.NewReader(body))
	for k, v := range n.GetHeaders() {
		if k != "Content-Length" {
			req.Header.Set(k, v)
		}
	}
	req.ContentLength = int64(len(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}
