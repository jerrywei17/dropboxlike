package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	neturl "net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"dropboxlike/internal/chunker"
	"dropboxlike/internal/notify/wire"
	"dropboxlike/internal/webapi"
)

// webClient talks to the REST gateway the way the browser does
// (design.md §7.9): JSON over POST, refresh token only in the cookie jar.
type webClient struct {
	t     *testing.T
	base  string
	hc    *http.Client
	token string
}

func newWebEnv(t *testing.T, e *env) *webClient {
	t.Helper()
	conn := mustDial(t, e.addr)
	api, err := webapi.API(context.Background(), webapi.Options{Conn: conn, NotifyURL: e.notifyURL})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", api)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	return &webClient{t: t, base: srv.URL, hc: &http.Client{Jar: jar}}
}

// do sends a JSON POST and decodes the JSON reply into out (if not nil).
func (w *webClient) do(path string, body any, out any, headers ...string) int {
	w.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, w.base+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if w.token != "" {
		req.Header.Set("Authorization", "Bearer "+w.token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := w.hc.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(data, out); err != nil {
			w.t.Fatalf("%s: decode %q: %v", path, data, err)
		}
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		w.t.Logf("%s: %d %s", path, resp.StatusCode, bytes.TrimSpace(data))
	}
	return resp.StatusCode
}

func (w *webClient) rpc(method string, body, out any) {
	w.t.Helper()
	if code := w.do("/api/dbx.v1."+method, body, out); code != http.StatusOK {
		w.t.Fatalf("%s: HTTP %d", method, code)
	}
}

type webSession struct {
	AccessToken string `json:"accessToken"`
	RootNsID    string `json:"rootNsId"`
	DeviceID    string `json:"deviceId"`
}

const webHeader = "X-DBX-Web"

func TestWebGateway(t *testing.T) {
	e := newEnv(t)
	w := newWebEnv(t, e)

	// Register is public through the gateway; Login and Refresh are not.
	w.rpc("AuthService/Register", map[string]string{"email": "web@example.com", "password": "password123"}, nil)
	if code := w.do("/api/dbx.v1.AuthService/Login", map[string]string{"email": "web@example.com", "password": "password123",
		"deviceName": "x", "platform": "web"}, nil); code != http.StatusNotFound {
		t.Fatalf("gateway Login: HTTP %d, want 404", code)
	}

	// Before logging in there is no session: 204, not an error.
	if code := w.do("/api/web/refresh", nil, nil, webHeader, "1"); code != http.StatusNoContent {
		t.Fatalf("refresh without a cookie: HTTP %d", code)
	}

	// Session endpoints need the CSRF header.
	creds := map[string]string{"email": "web@example.com", "password": "password123"}
	if code := w.do("/api/web/login", creds, nil); code != http.StatusForbidden {
		t.Fatalf("login without %s: HTTP %d", webHeader, code)
	}
	var sess webSession
	if code := w.do("/api/web/login", creds, &sess, webHeader, "1"); code != http.StatusOK {
		t.Fatalf("login: HTTP %d", code)
	}
	if sess.AccessToken == "" || sess.RootNsID == "" {
		t.Fatalf("session %+v", sess)
	}
	cookies := w.hc.Jar.Cookies(mustURL(t, w.base+"/api/web/refresh"))
	if len(cookies) != 1 || cookies[0].Name != "dbx_refresh" {
		t.Fatalf("cookies %v", cookies)
	}
	if got := w.hc.Jar.Cookies(mustURL(t, w.base+"/api/dbx.v1.MetadataService/ListFolder")); len(got) != 0 {
		t.Errorf("refresh cookie is sent beyond /api/web: %v", got)
	}

	// Without a token the API refuses; with one it works.
	if code := w.do("/api/dbx.v1.AccountService/GetAccount", map[string]any{}, nil); code != http.StatusUnauthorized {
		t.Fatalf("GetAccount without token: HTTP %d", code)
	}
	w.token = sess.AccessToken
	var acct struct {
		Email     string `json:"email"`
		UsedBytes string `json:"usedBytes"` // int64 is a string in protojson
	}
	w.rpc("AccountService/GetAccount", map[string]any{}, &acct)
	if acct.Email != "web@example.com" || acct.UsedBytes != "0" {
		t.Fatalf("account %+v", acct)
	}
	var devices struct {
		Devices []struct {
			Name     string `json:"name"`
			Platform string `json:"platform"`
			Current  bool   `json:"current"`
		} `json:"devices"`
	}
	w.rpc("AccountService/ListDevices", map[string]any{}, &devices)
	if len(devices.Devices) != 1 || devices.Devices[0].Platform != "web" || !devices.Devices[0].Current {
		t.Fatalf("devices %+v", devices)
	}

	// Upload like the browser: chunk, commit, PUT the missing blocks with
	// the presigned headers (minus Content-Length, which fetch sets), commit.
	ns := sess.RootNsID
	w.rpc("MetadataService/CreateFolder", map[string]any{"nsId": ns, "path": "/docs"}, nil)
	data := bytes.Repeat([]byte("web upload "), 300_000) // > MinSize, several blocks with small params
	blocks, err := chunker.Split(bytes.NewReader(data), chunker.Default)
	if err != nil {
		t.Fatal(err)
	}
	var refs []map[string]any
	for _, b := range blocks {
		refs = append(refs, map[string]any{"hash": base64.StdEncoding.EncodeToString(b.Hash[:]), "size": b.Size})
	}
	commit := map[string]any{"nsId": ns, "path": "/docs/a.txt", "size": len(data), "blocks": refs, "clientMtimeUnixMs": 1}
	type transferJSON struct {
		Hash    string            `json:"hash"`
		Method  string            `json:"method"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	var cr struct {
		Status string         `json:"status"`
		FileID string         `json:"fileId"`
		Rev    string         `json:"rev"`
		Need   []transferJSON `json:"need"`
	}
	w.rpc("MetadataService/CommitFile", commit, &cr)
	if cr.Status != "NEED_BLOCKS" || len(cr.Need) != len(blocks) {
		t.Fatalf("first commit: %+v", cr)
	}
	byHash := map[string]chunker.Block{}
	for _, b := range blocks {
		byHash[base64.StdEncoding.EncodeToString(b.Hash[:])] = b
	}
	for _, n := range cr.Need {
		b := byHash[n.Hash]
		req, _ := http.NewRequest(n.Method, n.URL, bytes.NewReader(data[b.Offset:b.Offset+b.Size]))
		for k, v := range n.Headers {
			if !strings.EqualFold(k, "Content-Length") {
				req.Header.Set(k, v)
			}
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("PUT block: %s", resp.Status)
		}
	}
	w.rpc("MetadataService/CommitFile", commit, &cr)
	if cr.Status != "OK" || cr.FileID == "" {
		t.Fatalf("second commit: %+v", cr)
	}

	// ListFolder is a server stream: NDJSON with {"result": FileEntry}.
	type entryJSON struct {
		FileID string `json:"fileId"`
		Path   string `json:"path"`
		IsDir  bool   `json:"isDir"`
		Rev    string `json:"rev"`
		Size   string `json:"size"`
		Blocks []struct {
			Hash string `json:"hash"`
			Size string `json:"size"`
		} `json:"blocks"`
	}
	var entries []entryJSON
	body, _ := json.Marshal(map[string]any{"nsId": ns, "path": "/", "recursive": true})
	req, _ := http.NewRequest(http.MethodPost, w.base+"/api/dbx.v1.MetadataService/ListFolder", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+w.token)
	resp, err := w.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		var line struct {
			Result *entryJSON      `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("NDJSON line %q: %v", sc.Bytes(), err)
		}
		if line.Error != nil {
			t.Fatalf("stream error %s", line.Error)
		}
		entries = append(entries, *line.Result)
	}
	resp.Body.Close()
	if len(entries) != 2 || entries[1].Path != "/docs/a.txt" || entries[1].Size != strconv.Itoa(len(data)) {
		t.Fatalf("entries %+v", entries)
	}

	// Download like the browser: presigned GETs for this revision.
	file := entries[1]
	var hashes []string
	for _, b := range file.Blocks {
		hashes = append(hashes, b.Hash)
	}
	var urls struct {
		Blocks []transferJSON `json:"blocks"`
	}
	w.rpc("BlockService/GetBlockURLs", map[string]any{"nsId": ns, "fileId": file.FileID, "rev": file.Rev, "hashes": hashes}, &urls)
	var got []byte
	for i, u := range urls.Blocks {
		if u.Hash != hashes[i] {
			t.Fatalf("block %d out of order", i)
		}
		resp, err := http.Get(u.URL)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if sum := sha256.Sum256(b); base64.StdEncoding.EncodeToString(sum[:]) != u.Hash {
			t.Fatalf("block %d hash mismatch", i)
		}
		got = append(got, b...)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("downloaded content differs")
	}

	// A gRPC error keeps its code and message.
	var errBody struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	b, _ := json.Marshal(map[string]any{"nsId": ns, "path": "/missing"})
	req, _ = http.NewRequest(http.MethodPost, w.base+"/api/dbx.v1.MetadataService/ListRevisions", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+w.token)
	resp, err = w.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || errBody.Code != 5 {
		t.Fatalf("missing file: HTTP %d %+v", resp.StatusCode, errBody)
	}

	// Refresh rotates the cookie; replaying the old cookie is reuse and
	// revokes the device's tokens.
	old := w.hc.Jar.Cookies(mustURL(t, w.base+"/api/web/refresh"))[0].Value
	var sess2 webSession
	if code := w.do("/api/web/refresh", nil, &sess2, webHeader, "1"); code != http.StatusOK || sess2.DeviceID != sess.DeviceID {
		t.Fatalf("refresh: HTTP %d %+v", code, sess2)
	}
	if now := w.hc.Jar.Cookies(mustURL(t, w.base+"/api/web/refresh"))[0].Value; now == old {
		t.Fatal("refresh did not rotate the cookie")
	}

	// Logout revokes this device; the cookie is cleared and refresh fails.
	last := w.hc.Jar.Cookies(mustURL(t, w.base+"/api/web/refresh"))[0]
	if code := w.do("/api/web/logout", nil, nil, webHeader, "1"); code != http.StatusNoContent {
		t.Fatalf("logout: HTTP %d", code)
	}
	if got := w.hc.Jar.Cookies(mustURL(t, w.base+"/api/web/refresh")); len(got) != 0 {
		t.Errorf("cookie after logout: %v", got)
	}
	var revoked bool
	if err := e.db.QueryRow(ctx(t), `SELECT revoked_at IS NOT NULL FROM devices WHERE device_id = $1`, sess.DeviceID).Scan(&revoked); err != nil || !revoked {
		t.Fatalf("device not revoked after logout: %v", err)
	}
	if code := w.do("/api/web/refresh", nil, nil, webHeader, "1"); code != http.StatusNoContent {
		t.Fatalf("refresh after logout: HTTP %d, want 204 (no cookie)", code)
	}
	// The refresh token from before the logout is dead.
	last.Path = "/api/web"
	w.hc.Jar.SetCookies(mustURL(t, w.base+"/api/web/"), []*http.Cookie{last})
	if code := w.do("/api/web/refresh", nil, nil, webHeader, "1"); code != http.StatusUnauthorized {
		t.Fatalf("refresh with the revoked device's cookie: HTTP %d", code)
	}
}

// Browsers authenticate the notify WebSocket with a subprotocol, and the
// Origin must be allowed (design.md §6.6).
func TestWebNotifySubprotocol(t *testing.T) {
	e := newEnvWithNotify(t)
	e.register("ws@example.com")
	c := e.login("ws@example.com", "A")
	tok, err := c.sess.AccessToken(ctx(t), false)
	if err != nil {
		t.Fatal(err)
	}
	url := e.notifyURL + wire.Path

	ws, resp, err := websocket.Dial(ctx(t), url, &websocket.DialOptions{
		Subprotocols: []string{wire.Subprotocol, wire.BearerProtocolPrefix + tok},
	})
	if err != nil {
		t.Fatalf("dial with subprotocol: %v", err)
	}
	if ws.Subprotocol() != wire.Subprotocol {
		t.Errorf("negotiated %q", ws.Subprotocol())
	}
	ws.CloseNow()
	_ = resp

	_, resp, err = websocket.Dial(ctx(t), url, &websocket.DialOptions{
		Subprotocols: []string{wire.Subprotocol, wire.BearerProtocolPrefix + "not-a-token"},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad token: err %v", err)
	}

	_, resp, err = websocket.Dial(ctx(t), url, &websocket.DialOptions{
		Subprotocols: []string{wire.Subprotocol, wire.BearerProtocolPrefix + tok},
		HTTPHeader:   http.Header{"Origin": {"http://evil.example"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign origin: err %v", err)
	}
}

func mustURL(t *testing.T, raw string) *neturl.URL {
	t.Helper()
	u, err := neturl.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
