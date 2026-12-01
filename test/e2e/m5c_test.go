package e2e

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

// TestInvites: a new member only gets access, and a mount point, after
// accepting (design.md §8.1, M5c).
func TestInvites(t *testing.T) {
	e := newEnv(t)
	for _, u := range []string{"alice@example.com", "bob@example.com", "carol@example.com"} {
		e.register(u)
	}
	a := e.login("alice@example.com", "a")
	b := e.login("bob@example.com", "b")
	c := e.login("carol@example.com", "c")
	cx := ctx(t)
	if _, err := a.meta.CreateFolder(cx, &dbxv1.CreateFolderRequest{NsId: a.ns, Path: "/proj"}); err != nil {
		t.Fatal(err)
	}
	ns := a.share("/proj").GetNsId()
	invites := func(c *client) []*dbxv1.Invite {
		t.Helper()
		r, err := c.sharing().ListInvites(cx, &dbxv1.ListInvitesRequest{})
		must(t, err)
		return r.GetInvites()
	}
	members := func() string {
		t.Helper()
		r, err := a.sharing().ListMembers(cx, &dbxv1.ListMembersRequest{NsId: ns})
		must(t, err)
		var out []string
		for _, m := range r.GetMembers() {
			s := m.GetEmail() + ":" + m.GetRole()
			if m.GetPending() {
				s += ":pending"
			}
			out = append(out, s)
		}
		return strings.Join(out, ",")
	}

	// An invitation grants nothing and mounts nothing.
	if r := a.setMember(ns, "bob@example.com", "viewer"); !r.GetInvited() || r.GetAdded() || r.GetMountPath() != "" {
		t.Fatalf("invite bob: %+v", r)
	}
	_, err := b.listNS(ns)
	wantCode(t, err, codes.PermissionDenied, "invited user lists")
	if len(b.list("/")) != 0 || b.namespace(ns) != nil {
		t.Fatal("an invitation mounted something")
	}
	if got := members(); got != "alice@example.com:owner,bob@example.com:viewer:pending" {
		t.Fatalf("members = %s", got)
	}
	// Inviting again updates the role of the invitation.
	a.setMember(ns, "bob@example.com", "editor")
	inv := invites(b)
	if len(inv) != 1 || inv[0].GetNsId() != ns || inv[0].GetName() != "proj" || inv[0].GetRole() != "editor" ||
		inv[0].GetOwnerEmail() != "alice@example.com" || inv[0].GetCreatedUnixMs() == 0 {
		t.Fatalf("bob's invites: %+v", inv)
	}
	if len(invites(c)) != 0 {
		t.Fatal("carol sees bob's invitation")
	}
	_, err = a.sharing().SetMember(cx, &dbxv1.SetMemberRequest{NsId: ns, Email: "nobody@example.com", Role: "editor"})
	wantCode(t, err, codes.NotFound, "invite an unknown email")
	_, err = c.sharing().AcceptInvite(cx, &dbxv1.AcceptInviteRequest{NsId: ns})
	wantCode(t, err, codes.NotFound, "accept without an invitation")

	// The owner withdraws; the invitee declines.
	_, err = a.sharing().RemoveMember(cx, &dbxv1.RemoveMemberRequest{NsId: ns, Email: "bob@example.com"})
	must(t, err)
	if len(invites(b)) != 0 {
		t.Fatal("withdrawn invitation still listed")
	}
	a.setMember(ns, "bob@example.com", "editor")
	_, err = b.sharing().DeclineInvite(cx, &dbxv1.DeclineInviteRequest{NsId: ns})
	must(t, err)
	_, err = b.sharing().DeclineInvite(cx, &dbxv1.DeclineInviteRequest{NsId: ns})
	wantCode(t, err, codes.NotFound, "decline twice")
	if got := members(); got != "alice@example.com:owner" {
		t.Fatalf("members after decline = %s", got)
	}

	// Accepting mounts where asked and gives the invited role.
	a.setMember(ns, "bob@example.com", "editor")
	if _, err := b.meta.CreateFolder(cx, &dbxv1.CreateFolderRequest{NsId: b.ns, Path: "/work"}); err != nil {
		t.Fatal(err)
	}
	mr, err := b.sharing().AcceptInvite(cx, &dbxv1.AcceptInviteRequest{NsId: ns, Path: "/work/proj"})
	must(t, err)
	if mr.GetPath() != "/work/proj" || b.list("/work")["/work/proj"].GetMountNsId() != ns {
		t.Fatalf("accepted: %+v", mr)
	}
	if n := b.namespace(ns); n == nil || n.GetRole() != "editor" || n.GetMountPath() != "/work/proj" {
		t.Fatalf("bob's namespace: %+v", n)
	}
	if _, err := b.meta.CreateFolder(cx, &dbxv1.CreateFolderRequest{NsId: ns, Path: "/by-bob"}); err != nil {
		t.Fatalf("editor writes after accepting: %v", err)
	}
	_, err = b.sharing().AcceptInvite(cx, &dbxv1.AcceptInviteRequest{NsId: ns})
	wantCode(t, err, codes.NotFound, "accept twice")
	// A member's role changes right away, without a new invitation.
	if r := a.setMember(ns, "bob@example.com", "viewer"); r.GetInvited() || r.GetMountPath() != "/work/proj" {
		t.Fatalf("role change: %+v", r)
	}
	_, err = b.meta.CreateFolder(cx, &dbxv1.CreateFolderRequest{NsId: ns, Path: "/by-bob-2"})
	wantCode(t, err, codes.PermissionDenied, "viewer writes")

	// Unsharing drops pending invitations.
	a.setMember(ns, "carol@example.com", "viewer")
	_, err = a.sharing().Unshare(cx, &dbxv1.UnshareRequest{NsId: ns})
	must(t, err)
	if len(invites(c)) != 0 {
		t.Fatal("invitation survived unsharing")
	}
	_, err = c.sharing().AcceptInvite(cx, &dbxv1.AcceptInviteRequest{NsId: ns})
	wantCode(t, err, codes.NotFound, "accept after unshare")
}

// TestDeviceAuth runs the Device Authorization Grant (design.md §9.2).
func TestDeviceAuth(t *testing.T) {
	e := newEnv(t)
	e.register("alice@example.com")
	a := e.login("alice@example.com", "browser")
	authc := dbxv1.NewAuthServiceClient(mustDial(t, e.addr))
	cx := ctx(t)

	_, err := authc.StartDeviceAuth(cx, &dbxv1.StartDeviceAuthRequest{DeviceName: "x", Platform: "web"})
	wantCode(t, err, codes.InvalidArgument, "device grant for the web")
	start, err := authc.StartDeviceAuth(cx, &dbxv1.StartDeviceAuthRequest{DeviceName: "Work laptop", Platform: "linux"})
	must(t, err)
	code := start.GetUserCode()
	if len(code) != 9 || code[4] != '-' || start.GetVerificationUri() != "/device" ||
		start.GetVerificationUriComplete() != "/device?code="+code || start.GetInterval() != 5 || start.GetExpiresIn() != 600 {
		t.Fatalf("start: %+v", start)
	}
	poll := func(dc string) (*dbxv1.PollDeviceAuthResponse, error) {
		return authc.PollDeviceAuth(cx, &dbxv1.PollDeviceAuthRequest{DeviceCode: dc})
	}
	if r, err := poll(start.GetDeviceCode()); err != nil || r.GetStatus() != dbxv1.PollDeviceAuthResponse_PENDING {
		t.Fatalf("first poll: %v %v", r, err)
	}
	if r, err := poll(start.GetDeviceCode()); err != nil || r.GetStatus() != dbxv1.PollDeviceAuthResponse_SLOW_DOWN {
		t.Fatalf("early poll: %v %v", r, err)
	}
	_, err = poll("not-a-code")
	wantCode(t, err, codes.NotFound, "unknown device code")

	// The web page looks the code up as typed, then approves it.
	typed := strings.ToLower(strings.ReplaceAll(code, "-", " "))
	info, err := a.account().GetDeviceAuth(cx, &dbxv1.GetDeviceAuthRequest{UserCode: typed})
	must(t, err)
	if info.GetDeviceName() != "Work laptop" || info.GetPlatform() != "linux" || info.GetExpiresUnixMs() <= info.GetCreatedUnixMs() {
		t.Fatalf("info: %+v", info)
	}
	_, err = a.account().GetDeviceAuth(cx, &dbxv1.GetDeviceAuthRequest{UserCode: "BCDF-GHJA"})
	wantCode(t, err, codes.NotFound, "malformed user code")
	_, err = a.account().ApproveDeviceAuth(cx, &dbxv1.ApproveDeviceAuthRequest{UserCode: "BBBB-BBBB", Approve: true})
	wantCode(t, err, codes.NotFound, "approve an unknown code")
	_, err = a.account().ApproveDeviceAuth(cx, &dbxv1.ApproveDeviceAuthRequest{UserCode: code, Approve: true})
	must(t, err)
	_, err = a.account().ApproveDeviceAuth(cx, &dbxv1.ApproveDeviceAuthRequest{UserCode: code, Approve: false})
	wantCode(t, err, codes.NotFound, "answer a code twice")

	// Approved: the tokens come right away, once, for a new device.
	r, err := poll(start.GetDeviceCode())
	must(t, err)
	tok := r.GetToken()
	if r.GetStatus() != dbxv1.PollDeviceAuthResponse_APPROVED || tok.GetUserId() != a.userID || tok.GetRootNsId() != a.ns || tok.GetRefreshToken() == "" {
		t.Fatalf("approved poll: %+v", r)
	}
	_, err = poll(start.GetDeviceCode())
	wantCode(t, err, codes.NotFound, "exchange a device code twice")
	authed := metadata.AppendToOutgoingContext(cx, "authorization", "Bearer "+tok.GetAccessToken())
	devs, err := dbxv1.NewAccountServiceClient(mustDial(t, e.addr)).ListDevices(authed, &dbxv1.ListDevicesRequest{})
	must(t, err)
	var found bool
	for _, d := range devs.GetDevices() {
		if d.GetDeviceId() == tok.GetDeviceId() {
			found = d.GetName() == "Work laptop" && d.GetPlatform() == "linux" && d.GetCurrent()
		}
	}
	if !found {
		t.Fatalf("new device not listed: %+v", devs.GetDevices())
	}
	if _, err := authc.Refresh(cx, &dbxv1.RefreshRequest{RefreshToken: tok.GetRefreshToken()}); err != nil {
		t.Fatalf("refresh the granted token: %v", err)
	}

	// Denied.
	start2, err := authc.StartDeviceAuth(cx, &dbxv1.StartDeviceAuthRequest{DeviceName: "Unknown", Platform: "windows"})
	must(t, err)
	_, err = a.account().ApproveDeviceAuth(cx, &dbxv1.ApproveDeviceAuthRequest{UserCode: start2.GetUserCode(), Approve: false})
	must(t, err)
	_, err = poll(start2.GetDeviceCode())
	wantCode(t, err, codes.PermissionDenied, "denied device polls")
}
