package e2e

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	"dropboxlike/internal/notify/wire"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// TestUnshare covers Unshare (design.md §8.1): members lose the folder
// and keep their own changes, the owner gets the contents and the trash
// back with the same file ids, and the owner's devices hand their state
// back without transferring anything.
func TestUnshare(t *testing.T) {
	if os.Getenv("GOOS") == "windows" {
		t.Skip("uses inode numbers")
	}
	e := newEnv(t)
	for _, u := range []string{"alice@example.com", "bob@example.com"} {
		e.register(u)
	}
	ca := e.login("alice@example.com", "alice-laptop")
	ca2 := e.login("alice@example.com", "alice-desktop")
	cb := e.login("bob@example.com", "bob-pc")
	a, a2, b := ca.syncDevice("alice-laptop"), ca2.syncDevice("alice-desktop"), cb.syncDevice("bob-pc")
	cx := ctx(t)

	a.write("Proj/spec.md", "v1")
	a.write("Proj/old.txt", "to be deleted")
	a.write("Proj/sub/a.txt", "a")
	settle(t, a, a2)
	ns := ca.share("/Proj").GetNsId()
	ca.setMember(ns, "bob@example.com", "editor")
	settle(t, a, a2, b)
	b.write("Proj/bob.txt", "b")
	must(t, os.Remove(filepath.Join(a.root, "Proj/old.txt")))
	settle(t, a, a2, b)
	spec := ca.namespace(ns)
	if spec == nil || spec.GetMountPath() != "/Proj" {
		t.Fatalf("alice's mount: %+v", spec)
	}
	shared, err := ca.listNS(ns)
	must(t, err)
	specID := shared["/spec.md"].GetFileId()
	ino := inode(t, filepath.Join(a2.root, "Proj/sub/a.txt"))

	// Only the owner may unshare.
	_, err = cb.sharing().Unshare(cx, &dbxv1.UnshareRequest{NsId: ns})
	wantCode(t, err, codes.PermissionDenied, "editor unshares")

	// Bob has a change the server has not seen yet.
	b.write("Proj/draft.txt", "bob's unsynced draft")

	resp, err := ca.sharing().Unshare(cx, &dbxv1.UnshareRequest{NsId: ns})
	must(t, err)
	if resp.GetPath() != "/Proj" || resp.GetMembersRemoved() != 1 || resp.GetMoved() != 4 {
		t.Fatalf("unshare: %+v", resp)
	}

	// Server: the folder is a plain folder of alice's root again, entries
	// keep their ids, the trash came along, the namespace is gone.
	root := ca.list("/")
	if root["/Proj"].GetMountNsId() != 0 || !root["/Proj"].GetIsDir() || root["/Proj/spec.md"].GetFileId() != specID ||
		root["/Proj/bob.txt"] == nil || root["/Proj/sub/a.txt"] == nil {
		t.Fatalf("alice's root after unshare: %v", keys(root))
	}
	if tr := ca.trash("/Proj"); len(tr) != 1 || tr[0].GetPath() != "/Proj/old.txt" {
		t.Fatalf("trash after unshare: %v", tr)
	}
	if n := cb.namespace(ns); n != nil {
		t.Fatalf("bob still belongs: %+v", n)
	}
	_, err = cb.meta.ListChanges(cx, &dbxv1.ListChangesRequest{NsId: ns})
	wantCode(t, err, codes.PermissionDenied, "former member reads the namespace")
	_, err = ca.meta.ListChanges(cx, &dbxv1.ListChangesRequest{NsId: ns})
	wantCode(t, err, codes.PermissionDenied, "owner reads the unshared namespace")

	// Clients: alice's devices keep everything without downloading again;
	// bob keeps only his unsynced draft, now in his own space.
	settle(t, a, a2, b)
	assertSame(t, a, a2)
	if a2.read("Proj/bob.txt") != "b" || a2.exists("Proj/old.txt") || a2.exists("Proj/draft.txt") {
		t.Fatalf("alice-desktop: %v", snapKeys(snapshot(t, a2.root)))
	}
	if inode(t, filepath.Join(a2.root, "Proj/sub/a.txt")) != ino {
		t.Fatal("unsharing re-downloaded a file on alice's other device")
	}
	for _, d := range []*device{a, a2} {
		if got := d.syncer.Namespaces(); !slices.Equal(got, []int64{ca.ns}) {
			t.Fatalf("%s still syncs %v", d.name, got)
		}
	}
	if b.read("Proj/draft.txt") != "bob's unsynced draft" || b.exists("Proj/spec.md") || cb.list("/")["/Proj/draft.txt"] == nil {
		t.Fatalf("bob after unshare: %v", snapKeys(snapshot(t, b.root)))
	}

	// The folder works as a normal folder, and can be shared again.
	a.write("Proj/after.txt", "after")
	settle(t, a, a2)
	if a2.read("Proj/after.txt") != "after" {
		t.Fatal("folder does not sync after unshare")
	}
	tr := ca.trash("/Proj")
	_, err = ca.meta.RestoreRevision(cx, &dbxv1.RestoreRevisionRequest{NsId: ca.ns, FileId: tr[0].GetFileId(), ParentRev: tr[0].GetLatestRev()})
	must(t, err)
	settle(t, a, a2)
	if a2.read("Proj/old.txt") != "to be deleted" {
		t.Fatal("restoring from the trash that came back")
	}
	ns2 := ca.share("/Proj").GetNsId()
	settle(t, a, a2)
	assertSame(t, a, a2)
	if ns2 == ns || len(a2.syncer.Namespaces()) != 2 {
		t.Fatalf("shared again as %d", ns2)
	}

	// An owner without a mount point gets the contents in a new folder.
	_, err = ca.meta.DeleteFile(cx, &dbxv1.DeleteFileRequest{NsId: ca.ns, FileId: ca.namespace(ns2).GetMountFileId(),
		ParentRev: ca.list("/")["/Proj"].GetRev()})
	must(t, err)
	settle(t, a, a2)
	ca.commit(&dbxv1.CommitFileRequest{Path: "/Proj"}, []byte("a file took the name"))
	resp, err = ca.sharing().Unshare(cx, &dbxv1.UnshareRequest{NsId: ns2})
	must(t, err)
	if resp.GetPath() != "/Proj (2)" || ca.list("/")["/Proj (2)/spec.md"] == nil {
		t.Fatalf("unshare without a mount: %+v", resp)
	}
	settle(t, a, a2)
	assertSame(t, a, a2)
	if a2.read("Proj (2)/spec.md") != "v1" {
		t.Fatalf("alice-desktop: %v", snapKeys(snapshot(t, a2.root)))
	}
}

func (c *client) account() dbxv1.AccountServiceClient { return dbxv1.NewAccountServiceClient(c.conn) }

// TestDeviceRevocation covers design.md §9.1: devices are listed, and a
// revoked device is shut out at once (API, refresh and notifications).
func TestDeviceRevocation(t *testing.T) {
	e := newEnvWithNotify(t)
	e.register("d@example.com")
	e.register("other@example.com")
	c1 := e.login("d@example.com", "laptop")
	c2 := e.login("d@example.com", "phone")
	other := e.login("other@example.com", "x")
	cx := ctx(t)

	acc, err := c1.account().GetAccount(cx, &dbxv1.GetAccountRequest{})
	must(t, err)
	if acc.GetEmail() != "d@example.com" || acc.GetRootNsId() != c1.ns || acc.GetQuotaBytes() != 1<<40 {
		t.Fatalf("account: %+v", acc)
	}
	list, err := c1.account().ListDevices(cx, &dbxv1.ListDevicesRequest{})
	must(t, err)
	if len(list.GetDevices()) != 2 || !list.GetDevices()[0].GetCurrent() || list.GetDevices()[1].GetCurrent() ||
		list.GetDevices()[1].GetName() != "phone" {
		t.Fatalf("devices: %+v", list.GetDevices())
	}
	phone := list.GetDevices()[1].GetDeviceId()

	// The phone listens for notifications.
	tok, err := c2.sess.AccessToken(cx, false)
	must(t, err)
	ws, _, err := websocket.Dial(cx, e.notifyURL+wire.Path, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}},
	})
	must(t, err)
	defer ws.CloseNow()
	must(t, ws.Write(cx, websocket.MessageText, []byte(`{"type":"subscribe","ns_ids":[`+itoa(c2.ns)+`]}`)))
	if _, _, err := ws.Read(cx); err != nil { // the current seq
		t.Fatal(err)
	}

	// Another user cannot revoke it.
	_, err = other.account().RevokeDevice(cx, &dbxv1.RevokeDeviceRequest{DeviceId: phone})
	wantCode(t, err, codes.NotFound, "revoke another user's device")

	r, err := c1.account().RevokeDevice(cx, &dbxv1.RevokeDeviceRequest{DeviceId: phone})
	must(t, err)
	if !r.GetRevoked() {
		t.Fatal("not revoked")
	}
	// Its still-valid access token is rejected right away ...
	_, err = dbxv1.NewAccountServiceClient(mustDial(t, e.addr)).GetAccount(
		withBearer(cx, tok), &dbxv1.GetAccountRequest{})
	wantCode(t, err, codes.Unauthenticated, "access token of a revoked device")
	// ... its notification connection is closed ...
	rctx, cancel := context.WithTimeout(cx, 10*time.Second)
	defer cancel()
	for {
		_, _, err := ws.Read(rctx)
		if err == nil {
			continue
		}
		if websocket.CloseStatus(err) != wire.CloseDeviceRevoked {
			t.Fatalf("notification connection: %v", err)
		}
		break
	}
	// ... and it cannot get new tokens.
	if _, err := c2.sess.AccessToken(cx, true); err == nil {
		t.Fatal("revoked device refreshed its token")
	}
	if r, err := c1.account().RevokeDevice(cx, &dbxv1.RevokeDeviceRequest{DeviceId: phone}); err != nil || r.GetRevoked() {
		t.Fatalf("revoking twice: %v %v", r, err)
	}

	// The laptop is unaffected; logging out is revoking itself.
	list, err = c1.account().ListDevices(cx, &dbxv1.ListDevicesRequest{})
	must(t, err)
	if list.GetDevices()[1].GetRevokedUnixMs() == 0 {
		t.Fatal("revocation not listed")
	}
	_, err = c1.account().RevokeDevice(cx, &dbxv1.RevokeDeviceRequest{DeviceId: list.GetDevices()[0].GetDeviceId()})
	must(t, err)
	if _, err := c1.account().GetAccount(cx, &dbxv1.GetAccountRequest{}); err == nil {
		t.Fatal("logged-out device still works")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func withBearer(ctx context.Context, tok string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok)
}
