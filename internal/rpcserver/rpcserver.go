// Package rpcserver assembles the api role's gRPC server: interceptors,
// service registration and graceful shutdown.
package rpcserver

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"dropboxlike/internal/access"
	"dropboxlike/internal/auth"
	"dropboxlike/internal/blobstore"
	"dropboxlike/internal/blockstore"
	"dropboxlike/internal/metadata"
	"dropboxlike/internal/metrics"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

// API holds what the api role's services need.
type API struct {
	Log          *slog.Logger
	DB           *pgxpool.Pool
	Blobs        blobstore.BlobStore
	Signer       *auth.Signer
	DefaultQuota int64
	// Notify is told about every committed write; nil disables it.
	Notify metadata.Notifier
	// Redis caches roles and carries device revocations; nil disables
	// both (roles are read from PostgreSQL, revocations reach other
	// instances through their periodic reload).
	Redis *redis.Client
	// Revocations is this instance's set of revoked devices; the signer
	// must already check it (auth.Signer.CheckRevocations). May be nil.
	Revocations *auth.Revocations
	// WebURL is the web app's public URL, for device authorization
	// links (design.md §9.2).
	WebURL string
}

// NewAPI returns a gRPC server with AuthService, AccountService,
// MetadataService, SharingService and BlockService registered.
func NewAPI(a API) *grpc.Server {
	srv := New(a.Log, a.Signer)
	roles := &access.Roles{DB: a.DB, Redis: a.Redis, Log: a.Log}
	blocks := &blockstore.Service{DB: a.DB, Blobs: a.Blobs, Log: a.Log, Roles: roles}
	dbxv1.RegisterAuthServiceServer(srv, &auth.Service{DB: a.DB, Signer: a.Signer, Log: a.Log, DefaultQuota: a.DefaultQuota, WebURL: a.WebURL})
	dbxv1.RegisterAccountServiceServer(srv, &auth.AccountService{DB: a.DB, Log: a.Log, Redis: a.Redis, Local: a.Revocations})
	meta := &metadata.Service{DB: a.DB, Blocks: blocks, Log: a.Log, Notify: a.Notify, Roles: roles}
	dbxv1.RegisterMetadataServiceServer(srv, meta)
	dbxv1.RegisterSharingServiceServer(srv, &metadata.SharingService{M: meta})
	dbxv1.RegisterBlockServiceServer(srv, blocks)
	return srv
}

// InProcess returns a client connection to whatever is served on the
// returned listener, without a network round trip. The REST gateway uses
// it so every web request goes through the same interceptors as gRPC
// clients (design.md §7.9). Pass the listener to Task.
func InProcess() (*bufconn.Listener, *grpc.ClientConn, error) {
	lis := bufconn.Listen(1 << 20)
	conn, err := grpc.NewClient("passthrough:///in-process",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16<<20), grpc.MaxCallSendMsgSize(16<<20)),
	)
	if err != nil {
		return nil, nil, err
	}
	return lis, conn, nil
}

// New builds the gRPC server with recovery, authentication and
// logging, in that order (outermost first). Requests rejected by
// authentication are not logged; the logger sees the caller's principal.
func New(log *slog.Logger, signer *auth.Signer) *grpc.Server {
	return grpc.NewServer(
		grpc.ChainUnaryInterceptor(recoverUnary(log), signer.UnaryInterceptor, logUnary(log)),
		grpc.ChainStreamInterceptor(recoverStream(log), signer.StreamInterceptor, logStream(log)),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 20 * time.Second, PermitWithoutStream: true}),
		grpc.MaxRecvMsgSize(16<<20),
	)
}

// Task serves on ln (and on every extra listener, such as the in-process
// one of the REST gateway) until ctx is cancelled, then stops gracefully,
// forcing the stop after timeout. It runs as a lifecycle task, so it keeps
// serving while the HTTP side drains.
func Task(log *slog.Logger, srv *grpc.Server, ln net.Listener, timeout time.Duration, extra ...net.Listener) func(context.Context) error {
	return func(ctx context.Context) error {
		errc := make(chan error, 1+len(extra))
		for _, l := range append([]net.Listener{ln}, extra...) {
			go func() { errc <- srv.Serve(l) }()
		}
		log.Info("grpc server started", "addr", ln.Addr().String())
		select {
		case err := <-errc:
			return fmt.Errorf("grpc server: %w", err)
		case <-ctx.Done():
		}
		done := make(chan struct{})
		go func() { srv.GracefulStop(); close(done) }()
		select {
		case <-done:
		case <-time.After(timeout):
			log.Warn("grpc graceful stop timed out, closing connections")
			srv.Stop()
		}
		return nil
	}
}

func logRPC(ctx context.Context, log *slog.Logger, method string, start time.Time, err error) {
	code := status.Code(err)
	elapsed := time.Since(start)
	metrics.RPCRequests.WithLabelValues(method, code.String()).Inc()
	metrics.RPCDuration.WithLabelValues(method).Observe(elapsed.Seconds())
	attrs := []any{"method", method, "code", code.String(), "duration_ms", elapsed.Milliseconds()}
	if p, ok := auth.FromContext(ctx); ok {
		attrs = append(attrs, "user_id", p.UserID)
	}
	switch code {
	case codes.OK, codes.Canceled, codes.InvalidArgument, codes.NotFound, codes.AlreadyExists,
		codes.PermissionDenied, codes.Unauthenticated, codes.FailedPrecondition, codes.Aborted:
		log.DebugContext(ctx, "rpc", attrs...)
	default:
		// Messages of internal errors never name paths (design.md principle 10).
		log.ErrorContext(ctx, "rpc failed", append(attrs, "err", err)...)
	}
}

func logUnary(log *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := h(ctx, req)
		logRPC(ctx, log, info.FullMethod, start, err)
		return resp, err
	}
}

func logStream(log *slog.Logger) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		start := time.Now()
		err := h(srv, ss)
		logRPC(ss.Context(), log, info.FullMethod, start, err)
		return err
	}
}

func recoverUnary(log *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			if r := recover(); r != nil {
				log.ErrorContext(ctx, "panic in rpc", "method", info.FullMethod, "panic", fmt.Sprint(r))
				err = status.Error(codes.Internal, "internal error")
			}
		}()
		return h(ctx, req)
	}
}

func recoverStream(log *slog.Logger) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) (err error) {
		defer func() {
			if r := recover(); r != nil {
				log.ErrorContext(ss.Context(), "panic in rpc", "method", info.FullMethod, "panic", fmt.Sprint(r))
				err = status.Error(codes.Internal, "internal error")
			}
		}()
		return h(srv, ss)
	}
}
