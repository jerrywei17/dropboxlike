package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/notify/wire"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

func (c *client) changes(cursor int64, limit int32) *dbxv1.ListChangesResponse {
	c.t.Helper()
	resp, err := c.meta.ListChanges(ctx(c.t), &dbxv1.ListChangesRequest{NsId: c.ns, Cursor: cursor, Limit: limit})
	if err != nil {
		c.t.Fatal(err)
	}
	return resp
}

// TestListChanges checks the journal API of design.md §6.6: paging, the
// full state carried by each change, folder moves and deletes, reset and
// access control.
func TestListChanges(t *testing.T) {
	e := newEnv(t)
	e.register("alice@example.com")
	e.register("bob@example.com")
	a := e.login("alice@example.com", "laptop")
	bob := e.login("bob@example.com", "phone")

	src := t.TempDir()
	write(t, src, "d/x.txt", []byte("hello"))
	a.upload(src, "/")
	x := a.list("/")["/d/x.txt"]
	d := a.list("/")["/d"]
	mv, err := a.meta.MoveFile(ctx(t), &dbxv1.MoveFileRequest{NsId: a.ns, FileId: d.GetFileId(), ParentRev: d.GetRev(), NewPath: "/e"})
	if err != nil || mv.GetStatus() != dbxv1.MoveFileResponse_OK {
		t.Fatalf("move: %v %v", mv, err)
	}
	del, err := a.meta.DeleteFile(ctx(t), &dbxv1.DeleteFileRequest{NsId: a.ns, FileId: x.GetFileId(), ParentRev: x.GetRev()})
	if err != nil || del.GetStatus() != dbxv1.DeleteFileResponse_OK {
		t.Fatalf("delete: %v %v", del, err)
	}

	// Page through two at a time.
	var all []*dbxv1.Change
	cursor := int64(0)
	for page := 0; ; page++ {
		r := a.changes(cursor, 2)
		if len(r.GetChanges()) > 2 || r.GetReset_() {
			t.Fatalf("page %d: %v", page, r)
		}
		all = append(all, r.GetChanges()...)
		cursor = r.GetNewCursor()
		if !r.GetHasMore() {
			break
		}
	}
	var got []string
	for i, c := range all {
		if i > 0 && c.GetSeq() <= all[i-1].GetSeq() {
			t.Fatalf("seqs not increasing: %v", all)
		}
		got = append(got, c.GetOp()+" "+c.GetPath())
	}
	want := []string{"add /d", "add /d/x.txt", "move /e", "move /e/x.txt", "delete /e/x.txt"}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Fatalf("changes: %q, want %q", got, want)
	}
	add, child, gone := all[1], all[3], all[4]
	if add.GetSize() != 5 || len(add.GetBlocks()) != 1 || len(add.GetContentHash()) != 32 || add.GetIsDir() {
		t.Errorf("add carries no content: %v", add)
	}
	if child.GetRev() != add.GetRev() || len(child.GetBlocks()) != 1 || child.GetOldPath() != "/d/x.txt" {
		t.Errorf("descendant move should keep rev and content: %v", child)
	}
	if !all[2].GetIsDir() || all[2].GetRev() != mv.GetRev() {
		t.Errorf("folder move: %v", all[2])
	}
	if gone.GetRev() != 0 || len(gone.GetBlocks()) != 0 {
		t.Errorf("delete carries content: %v", gone)
	}

	latest, err := a.meta.GetLatestCursor(ctx(t), &dbxv1.GetLatestCursorRequest{NsId: a.ns})
	if err != nil || latest.GetCursor() != cursor {
		t.Fatalf("latest cursor %v %v, want %d", latest, err, cursor)
	}
	if r := a.changes(cursor, 0); len(r.GetChanges()) != 0 || r.GetHasMore() || r.GetNewCursor() != cursor {
		t.Errorf("caught up: %v", r)
	}
	if r := a.changes(cursor+100, 0); !r.GetReset_() {
		t.Errorf("cursor from the future must reset: %v", r)
	}
	if _, err := bob.meta.ListChanges(ctx(t), &dbxv1.ListChangesRequest{NsId: a.ns}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("other user's journal: %v", err)
	}
}

// TestNotifyService drives the WebSocket of design.md §6.1 directly.
func TestNotifyService(t *testing.T) {
	e := newEnvWithNotify(t)
	e.register("alice@example.com")
	e.register("bob@example.com")
	a := e.login("alice@example.com", "laptop")
	bob := e.login("bob@example.com", "phone")
	tok, err := a.sess.AccessToken(ctx(t), false)
	if err != nil {
		t.Fatal(err)
	}

	if _, resp, err := websocket.Dial(ctx(t), e.notifyURL+wire.Path, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("dial without token: %v", err)
	}
	c, _, err := websocket.Dial(ctx(t), e.notifyURL+wire.Path, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	send := func(m wire.Message) {
		b, _ := json.Marshal(m)
		if err := c.Write(ctx(t), websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	recv := func() wire.Message {
		rctx, cancel := context.WithTimeout(ctx(t), 5*time.Second)
		defer cancel()
		for {
			_, b, err := c.Read(rctx)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			var m wire.Message
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			if m.Type != wire.TypePing {
				return m
			}
		}
	}

	send(wire.Message{Type: wire.TypeSubscribe, NSIDs: []int64{a.ns}})
	if m := recv(); m.Type != wire.TypeChanged || m.NSID != a.ns || m.LatestSeq != 0 {
		t.Fatalf("initial message: %+v", m)
	}
	resp, err := a.meta.CreateFolder(ctx(t), &dbxv1.CreateFolderRequest{NsId: a.ns, Path: "/new"})
	if err != nil {
		t.Fatal(err)
	}
	if m := recv(); m.Type != wire.TypeChanged || m.NSID != a.ns || m.LatestSeq != resp.GetRev() {
		t.Fatalf("after a write: %+v, want seq %d", m, resp.GetRev())
	}
	send(wire.Message{Type: wire.TypeSubscribe, NSIDs: []int64{bob.ns}})
	if m := recv(); m.Type != wire.TypeError || m.NSID != bob.ns {
		t.Fatalf("subscribing to another user's namespace: %+v", m)
	}
}
