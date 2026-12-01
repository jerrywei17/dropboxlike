package webapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/auth"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Session cookie (design.md §7.9). Path limits it to the session endpoints,
// so it is never sent with ordinary API calls.
const (
	cookieName = "dbx_refresh"
	cookiePath = "/api/web"
	// csrfHeader must be on every session POST: cross-site forms cannot
	// set it, and cross-site fetches that do are stopped by CORS.
	csrfHeader = "X-DBX-Web"
)

type session struct {
	auth    dbxv1.AuthServiceClient
	account dbxv1.AccountServiceClient
	log     *slog.Logger
}

// sessionResponse is what the web client gets instead of TokenResponse:
// everything but the refresh token. Ids are strings like in protojson.
type sessionResponse struct {
	AccessToken       string `json:"accessToken"`
	AccessExpiresUnix int64  `json:"accessExpiresUnix"`
	UserID            string `json:"userId"`
	RootNsID          string `json:"rootNsId"`
	DeviceID          string `json:"deviceId"`
}

func toSession(t *dbxv1.TokenResponse) sessionResponse {
	return sessionResponse{
		AccessToken:       t.GetAccessToken(),
		AccessExpiresUnix: t.GetAccessExpiresUnix(),
		UserID:            strconv.FormatInt(t.GetUserId(), 10),
		RootNsID:          strconv.FormatInt(t.GetRootNsId(), 10),
		DeviceID:          t.GetDeviceId(),
	}
}

func checkCSRF(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get(csrfHeader) != "1" {
		writeError(w, status.Error(codes.PermissionDenied, "missing "+csrfHeader+" header"))
		return false
	}
	return true
}

// secure reports whether the browser reached us over HTTPS; behind the
// load balancer TLS is terminated before the request gets here.
func secure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func setCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: token, Path: cookiePath,
		MaxAge:   int(auth.RefreshTTL.Seconds()),
		HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteStrictMode,
	})
}

func clearCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: "", Path: cookiePath, MaxAge: -1,
		HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteStrictMode,
	})
}

func (s *session) login(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, status.Error(codes.InvalidArgument, "want a JSON body with email and password"))
		return
	}
	t, err := s.auth.Login(r.Context(), &dbxv1.LoginRequest{
		Email: req.Email, Password: req.Password,
		DeviceName: DeviceName(r.UserAgent()), Platform: "web",
	})
	if err != nil {
		writeError(w, err)
		return
	}
	setCookie(w, r, t.GetRefreshToken())
	writeJSON(w, http.StatusOK, toSession(t))
}

// rotate exchanges the cookie's refresh token for a new pair and stores
// the new refresh token. A rejected token clears the cookie.
func (s *session) rotate(w http.ResponseWriter, r *http.Request) (*dbxv1.TokenResponse, error) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return nil, status.Error(codes.Unauthenticated, "not logged in")
	}
	t, err := s.auth.Refresh(r.Context(), &dbxv1.RefreshRequest{RefreshToken: c.Value})
	if status.Code(err) == codes.Unauthenticated {
		clearCookie(w, r)
	}
	if err != nil {
		return nil, err
	}
	setCookie(w, r, t.GetRefreshToken())
	return t, nil
}

func (s *session) refresh(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	// No cookie at all is the normal first visit, not a failure: 204 lets
	// the page show the login form without an error in the console.
	if c, err := r.Cookie(cookieName); err != nil || c.Value == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	t, err := s.rotate(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toSession(t))
}

// logout revokes this browser's device (design.md §9.1). It works from
// the cookie alone, so an expired access token does not get in the way.
func (s *session) logout(w http.ResponseWriter, r *http.Request) {
	if !checkCSRF(w, r) {
		return
	}
	t, err := s.rotate(w, r)
	if status.Code(err) == codes.Unauthenticated {
		w.WriteHeader(http.StatusNoContent) // already logged out
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	ctx := metadata.AppendToOutgoingContext(r.Context(), "authorization", "Bearer "+t.GetAccessToken())
	if _, err := s.account.RevokeDevice(ctx, &dbxv1.RevokeDeviceRequest{DeviceId: t.GetDeviceId()}); err != nil {
		writeError(w, err)
		return
	}
	clearCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

// DeviceName names a browser device from its User-Agent, such as
// "Chrome on Windows"; it is what the device list shows.
func DeviceName(ua string) string {
	browser := "Browser"
	switch {
	case strings.Contains(ua, "Edg/"):
		browser = "Edge"
	case strings.Contains(ua, "Firefox/"):
		browser = "Firefox"
	case strings.Contains(ua, "Chrome/") || strings.Contains(ua, "CriOS/"):
		browser = "Chrome"
	case strings.Contains(ua, "Safari/"):
		browser = "Safari"
	}
	osName := ""
	switch {
	case strings.Contains(ua, "Windows"):
		osName = "Windows"
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPad"):
		osName = "iOS"
	case strings.Contains(ua, "Mac OS X"):
		osName = "macOS"
	case strings.Contains(ua, "Android"):
		osName = "Android"
	case strings.Contains(ua, "Linux"):
		osName = "Linux"
	}
	if osName == "" {
		return browser
	}
	return browser + " on " + osName
}
