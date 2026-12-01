// Package webapi serves the web client from the api role (design.md §7.9):
// the REST gateway under /api/ (grpc-gateway over an in-process gRPC
// connection), the cookie-based session endpoints under /api/web/, and the
// single-page app with its Content-Security-Policy.
package webapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

// maxBody bounds request bodies; it matches the gRPC server's limit.
const maxBody = 16 << 20

// Options configure the /api/ handler.
type Options struct {
	// Conn reaches the api role's own gRPC server (rpcserver.InProcess).
	Conn *grpc.ClientConn
	Log  *slog.Logger
	// NotifyURL is handed to the web client by /api/web/config.
	NotifyURL string
}

// API returns the handler for everything under /api/.
func API(ctx context.Context, o Options) (http.Handler, error) {
	gw := runtime.NewServeMux(
		runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{
			MarshalOptions:   protojson.MarshalOptions{EmitUnpopulated: true},
			UnmarshalOptions: protojson.UnmarshalOptions{DiscardUnknown: true},
		}),
		// Only the access token reaches the gRPC server (the gateway always
		// forwards Authorization itself); nothing else from the browser is
		// turned into metadata, and no metadata into headers.
		runtime.WithIncomingHeaderMatcher(func(string) (string, bool) { return "", false }),
		runtime.WithOutgoingHeaderMatcher(func(string) (string, bool) { return "", false }),
	)
	for _, register := range []func(context.Context, *runtime.ServeMux, *grpc.ClientConn) error{
		dbxv1.RegisterAuthServiceHandler,
		dbxv1.RegisterAccountServiceHandler,
		dbxv1.RegisterMetadataServiceHandler,
		dbxv1.RegisterSharingServiceHandler,
		dbxv1.RegisterBlockServiceHandler,
	} {
		if err := register(ctx, gw, o.Conn); err != nil {
			return nil, err
		}
	}

	s := &session{
		auth:    dbxv1.NewAuthServiceClient(o.Conn),
		account: dbxv1.NewAccountServiceClient(o.Conn),
		log:     o.Log,
	}
	mux := http.NewServeMux()
	// Refresh tokens never appear in a response JavaScript can read: the
	// web client logs in through /api/web/ and keeps them in a cookie.
	mux.Handle("/api/dbx.v1.AuthService/Login", http.NotFoundHandler())
	mux.Handle("/api/dbx.v1.AuthService/Refresh", http.NotFoundHandler())
	// The device grant is for desktop clients, over gRPC (design.md §9.2).
	mux.Handle("/api/dbx.v1.AuthService/StartDeviceAuth", http.NotFoundHandler())
	mux.Handle("/api/dbx.v1.AuthService/PollDeviceAuth", http.NotFoundHandler())
	mux.HandleFunc("POST /api/web/login", s.login)
	mux.HandleFunc("POST /api/web/refresh", s.refresh)
	mux.HandleFunc("POST /api/web/logout", s.logout)
	mux.HandleFunc("GET /api/web/config", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"notifyUrl": o.NotifyURL})
	})
	mux.Handle("/api/web/", http.NotFoundHandler())
	mux.Handle("/api/", http.StripPrefix("/api", gw))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		mux.ServeHTTP(w, r)
	}), nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes err in the same shape as the gateway's errors:
// {"code": <grpc code>, "message": "..."} with the mapped HTTP status.
func writeError(w http.ResponseWriter, err error) {
	st := status.Convert(err)
	if st.Code() == codes.Internal || st.Code() == codes.Unknown {
		st = status.New(st.Code(), "internal error")
	}
	writeJSON(w, runtime.HTTPStatusFromCode(st.Code()), map[string]any{
		"code": int(st.Code()), "message": st.Message(),
	})
}
