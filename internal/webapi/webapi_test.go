package webapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestSPA(t *testing.T) {
	files := fstest.MapFS{
		"index.html":           {Data: []byte("<html>app</html>")},
		"favicon.svg":          {Data: []byte("<svg/>")},
		"assets/index-abc.js":  {Data: []byte("console.log(1)")},
		"assets/index-abc.css": {Data: []byte("body{}")},
	}
	h := SPA(files, []string{"ws://localhost:8081/x", "http://localhost:9000", "", "not a url"})
	for _, tc := range []struct {
		method, path string
		code         int
		body, cache  string
	}{
		{"GET", "/", 200, "app", "no-cache"},
		{"GET", "/files/a/b", 200, "app", "no-cache"},
		{"GET", "/assets/index-abc.js", 200, "console", "public, max-age=31536000, immutable"},
		{"GET", "/favicon.svg", 200, "svg", "no-cache"},
		{"GET", "/assets/missing.js", 404, "", ""},
		{"GET", "/index.html", 301, "", ""}, // ServeFileFS canonicalizes to /
		{"POST", "/", 405, "", ""},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.code {
			t.Errorf("%s %s: code %d, want %d", tc.method, tc.path, rec.Code, tc.code)
			continue
		}
		if tc.code != 200 {
			continue
		}
		if !strings.Contains(rec.Body.String(), tc.body) {
			t.Errorf("%s: body %q", tc.path, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != tc.cache {
			t.Errorf("%s: Cache-Control %q, want %q", tc.path, got, tc.cache)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "connect-src 'self' ws://localhost:8081 http://localhost:9000;") {
			t.Errorf("%s: CSP %q", tc.path, csp)
		}
	}
}

func TestSPANotBuilt(t *testing.T) {
	rec := httptest.NewRecorder()
	SPA(fstest.MapFS{".gitkeep": {}}, nil).ServeHTTP(rec, httptest.NewRequest("GET", "/files", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "make web-build") {
		t.Errorf("code %d body %q", rec.Code, rec.Body.String())
	}
}

func TestDeviceName(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36":           "Chrome on Windows",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36 Edg/140.0": "Edge on Windows",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15": "Safari on macOS",
		"Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0":                                                "Firefox on Linux",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/140.0 Mobile":    "Chrome on iOS",
		"": "Browser",
	} {
		if got := DeviceName(ua); got != want {
			t.Errorf("DeviceName(%q) = %q, want %q", ua, got, want)
		}
	}
}
