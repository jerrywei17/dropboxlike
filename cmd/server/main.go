// Command server is the single server binary. The role is chosen by
// subcommand so every environment runs the same image (design.md §12.2):
//
//	server api
//	server notify
//	server worker versions|gc|reconcile|all [--once]
//	server migrate up|down|status|version
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"dropboxlike/internal/access"
	"dropboxlike/internal/auth"
	"dropboxlike/internal/blobstore"
	"dropboxlike/internal/blobstore/s3"
	"dropboxlike/internal/config"
	"dropboxlike/internal/database"
	"dropboxlike/internal/lifecycle"
	"dropboxlike/internal/logging"
	"dropboxlike/internal/metrics"
	"dropboxlike/internal/notify"
	"dropboxlike/internal/notify/wire"
	"dropboxlike/internal/rpcserver"
	"dropboxlike/internal/webapi"
	"dropboxlike/internal/worker"
	"dropboxlike/web"
)

// version is set at build time with -ldflags "-X main.version=<sha>".
var version = "dev"

const usage = `usage: server <command> [args]

commands:
  api                         gRPC API (Auth, Account, Metadata, Sharing, Block),
                              REST gateway and web client on the HTTP port
  notify                      WebSocket change notifications
  worker versions|gc|reconcile|all [--once]
                              background jobs; loops unless --once
  migrate up|down|status|version
                              database migrations
  version                     print the build version

All configuration comes from DBX_* environment variables (see .env.example).
`

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		var u usageError
		if errors.As(err, &u) {
			fmt.Fprintf(os.Stderr, "server: %v\n\n%s", err, usage)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "server: %v\n", err)
		os.Exit(1)
	}
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usageError{"missing command"}
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version":
		fmt.Fprintln(stdout, version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log, err := logging.New(stdout, cfg.LogFormat, cfg.LogLevel)
	if err != nil {
		return err
	}
	slog.SetDefault(log)
	redis.SetLogger(redisLogger{log.With("component", "redis")})
	log = log.With("role", cmd, "build", version)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	switch cmd {
	case "api":
		return runAPI(ctx, log, cfg)
	case "notify":
		return runNotify(ctx, log, cfg)
	case "worker":
		once := len(rest) == 2 && rest[1] == "--once"
		if len(rest) != 1 && !once {
			return usageError{"worker needs one job (versions, gc, reconcile or all) and optionally --once"}
		}
		return runWorker(ctx, log, cfg, rest[0], once)
	case "migrate":
		if len(rest) != 1 {
			return usageError{"migrate needs exactly one of: up, down, status, version"}
		}
		return runMigrate(ctx, log, cfg, rest[0])
	default:
		return usageError{fmt.Sprintf("unknown command %q", cmd)}
	}
}

func runAPI(ctx context.Context, log *slog.Logger, cfg *config.Config) error {
	if err := errors.Join(cfg.RequireDatabase(), cfg.RequireRedis(), cfg.RequireBlob(), cfg.RequireJWT()); err != nil {
		return err
	}
	signer, err := auth.NewSigner(cfg.JWTSigningKey)
	if err != nil {
		return err
	}
	pool, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	rdb, err := openRedis(cfg.RedisURL)
	if err != nil {
		return err
	}
	defer rdb.Close()
	blobs, err := openBlobStore(cfg)
	if err != nil {
		return err
	}

	health := lifecycle.NewHealth(2 * time.Second)
	health.AddCheck("postgres", pool.Ping)
	health.AddCheck("redis", func(ctx context.Context) error { return rdb.Ping(ctx).Err() })

	revoked, err := loadRevocations(ctx, pool, signer)
	if err != nil {
		return err
	}
	grpcSrv := rpcserver.NewAPI(rpcserver.API{
		Log: log, DB: pool, Blobs: blobs, Signer: signer, DefaultQuota: cfg.DefaultQuotaBytes,
		Notify: &notify.Publisher{Redis: rdb, Log: log}, Redis: rdb, Revocations: revoked,
		WebURL: cfg.WebURL,
	})
	ln, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.GRPCAddr, err)
	}

	// The web client: REST gateway over an in-process gRPC connection,
	// session endpoints and the SPA (design.md §7.9).
	inproc, conn, err := rpcserver.InProcess()
	if err != nil {
		return err
	}
	defer conn.Close()
	api, err := webapi.API(ctx, webapi.Options{Conn: conn, Log: log, NotifyURL: cfg.WebNotifyURL})
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", api)
	mux.Handle("/", webapi.SPA(web.Dist(), []string{cfg.WebNotifyURL, blobOrigin(cfg)}))

	s := server(log, cfg, mux, health)
	s.Tasks = append(s.Tasks,
		rpcserver.Task(log, grpcSrv, ln, cfg.ShutdownTimeout, inproc),
		func(ctx context.Context) error { return revoked.Run(ctx, pool, rdb, log) })
	return s.Run(ctx)
}

// loadRevocations makes signer reject devices revoked within the access
// token lifetime (design.md §9.1); run the result to keep it current.
func loadRevocations(ctx context.Context, pool *pgxpool.Pool, signer *auth.Signer) (*auth.Revocations, error) {
	r := auth.NewRevocations()
	if err := r.Load(ctx, pool); err != nil {
		return nil, fmt.Errorf("load revoked devices: %w", err)
	}
	signer.CheckRevocations(r)
	return r, nil
}

// runNotify serves the change-notification WebSocket (design.md §6.1). It
// needs the database to check namespace access and read the latest seq.
func runNotify(ctx context.Context, log *slog.Logger, cfg *config.Config) error {
	if err := errors.Join(cfg.RequireDatabase(), cfg.RequireRedis(), cfg.RequireJWT()); err != nil {
		return err
	}
	signer, err := auth.NewSigner(cfg.JWTSigningKey)
	if err != nil {
		return err
	}
	pool, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	rdb, err := openRedis(cfg.RedisURL)
	if err != nil {
		return err
	}
	defer rdb.Close()

	health := lifecycle.NewHealth(2 * time.Second)
	health.AddCheck("postgres", pool.Ping)
	health.AddCheck("redis", func(ctx context.Context) error { return rdb.Ping(ctx).Err() })

	revoked, err := loadRevocations(ctx, pool, signer)
	if err != nil {
		return err
	}
	hub := notify.NewHub(rdb, pool, signer, log)
	hub.Roles = &access.Roles{DB: pool, Redis: rdb, Log: log}
	hub.Origins = cfg.WebOrigins
	revoked.OnRevoke = hub.KickDevice
	mux := http.NewServeMux()
	mux.Handle("GET "+wire.Path, hub)
	s := server(log, cfg, mux, health)
	s.Tasks = append(s.Tasks, hub.Run, func(ctx context.Context) error { return revoked.Run(ctx, pool, rdb, log) })
	return s.Run(ctx)
}

func runWorker(ctx context.Context, log *slog.Logger, cfg *config.Config, job string, once bool) error {
	var jobs []string
	switch job {
	case worker.JobVersions, worker.JobGC, worker.JobReconcile:
		jobs = []string{job}
	case "all":
		jobs = []string{worker.JobVersions, worker.JobGC, worker.JobReconcile}
	default:
		return usageError{fmt.Sprintf("unknown worker job %q", job)}
	}
	if err := errors.Join(cfg.RequireDatabase(), cfg.RequireBlob()); err != nil {
		return err
	}
	pool, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	blobs, err := openBlobStore(cfg)
	if err != nil {
		return err
	}
	w := &worker.Worker{DB: pool, Blobs: blobs, Log: log}

	if once {
		for _, name := range jobs {
			start := time.Now()
			stats, err := w.Run(ctx, name)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			log.Info("worker job done", "job", name, "duration_ms", time.Since(start).Milliseconds(), "stats", stats)
		}
		return nil
	}

	health := lifecycle.NewHealth(2 * time.Second)
	health.AddCheck("postgres", pool.Ping)
	s := server(log, cfg, http.NewServeMux(), health)
	for _, name := range jobs {
		s.Tasks = append(s.Tasks, func(ctx context.Context) error { return w.Loop(ctx, name, worker.Intervals[name]) })
	}
	return s.Run(ctx)
}

func runMigrate(ctx context.Context, log *slog.Logger, cfg *config.Config, command string) error {
	if err := cfg.RequireDatabase(); err != nil {
		return err
	}
	pool, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	return database.Migrate(ctx, log, pool, command)
}

func server(log *slog.Logger, cfg *config.Config, mux *http.ServeMux, health *lifecycle.Health) *lifecycle.Server {
	metrics.Register(mux)
	return &lifecycle.Server{
		Log:      log,
		Addr:     cfg.HTTPAddr,
		Mux:      mux,
		Health:   health,
		Drain:    cfg.ShutdownDrain,
		Shutdown: cfg.ShutdownTimeout,
	}
}

// redisLogger routes go-redis's internal logging through slog so every line
// on stdout stays structured.
type redisLogger struct{ log *slog.Logger }

func (l redisLogger) Printf(ctx context.Context, format string, v ...any) {
	l.log.WarnContext(ctx, fmt.Sprintf(format, v...))
}

func openRedis(url string) (*redis.Client, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis: parse DBX_REDIS_URL: %w", err)
	}
	return redis.NewClient(opts), nil
}

// blobOrigin is where presigned URLs point, which the web client's CSP
// must allow it to connect to.
func blobOrigin(cfg *config.Config) string {
	if cfg.Blob.Backend == "gcs" {
		return "https://storage.googleapis.com"
	}
	return cfg.Blob.PublicEndpoint
}

func openBlobStore(cfg *config.Config) (blobstore.BlobStore, error) {
	switch cfg.Blob.Backend {
	case "s3":
		return s3.New(s3.Config{
			Endpoint:       cfg.Blob.Endpoint,
			PublicEndpoint: cfg.Blob.PublicEndpoint,
			Region:         cfg.Blob.Region,
			Bucket:         cfg.Blob.Bucket,
			AccessKey:      cfg.Blob.AccessKey,
			SecretKey:      cfg.Blob.SecretKey,
		})
	default:
		return nil, fmt.Errorf("blob backend %q is not supported", cfg.Blob.Backend)
	}
}
