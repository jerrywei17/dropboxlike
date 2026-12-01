package webapi

import (
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"
)

// SPA serves the built web client (web/dist) with a strict
// Content-Security-Policy. Hashed files under /assets/ are cached for a
// year; any other path without a file extension gets index.html so the
// client-side router can handle it.
func SPA(files fs.FS, connectSrc []string) http.Handler {
	csp := CSP(connectSrc)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")

		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name != "" && name != "index.html" {
			if st, err := fs.Stat(files, name); err == nil && !st.IsDir() {
				if strings.HasPrefix(name, "assets/") {
					h.Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					h.Set("Cache-Control", "no-cache")
				}
				http.ServeFileFS(w, r, files, name)
				return
			}
			if path.Ext(name) != "" {
				http.NotFound(w, r) // a missing script must not turn into HTML
				return
			}
		}
		if _, err := fs.Stat(files, "index.html"); errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "web client not built: run `make web-build`", http.StatusNotFound)
			return
		}
		h.Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, files, "index.html")
	})
}

// CSP returns the page's Content-Security-Policy. connectSrc lists the
// other origins the page talks to: the notify WebSocket and the object
// store that presigned URLs point at.
func CSP(connectSrc []string) string {
	connect := []string{"'self'"}
	for _, u := range connectSrc {
		if o := origin(u); o != "" {
			connect = append(connect, o)
		}
	}
	return strings.Join([]string{
		"default-src 'self'",
		"script-src 'self'",
		// Radix positions popovers with inline styles.
		"style-src 'self' 'unsafe-inline'",
		"img-src 'self' data: blob:",
		"font-src 'self' data:",
		"connect-src " + strings.Join(connect, " "),
		"worker-src 'self' blob:",
		"object-src 'none'",
		"base-uri 'self'",
		"form-action 'self'",
		"frame-ancestors 'none'",
	}, "; ")
}

// origin reduces a URL to scheme://host[:port]; "" if it is not absolute.
func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
