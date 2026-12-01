// Package e2e runs the server in-process against real PostgreSQL and MinIO
// and drives it like desktop clients do. Skipped unless
// DBX_TEST_DATABASE_URL and DBX_TEST_S3=1 (plus DBX_BLOB_*) are set; see
// `make test-integration`.
package e2e

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"

	"dropboxlike/internal/access"
	"dropboxlike/internal/auth"
	"dropboxlike/internal/blobstore"
	"dropboxlike/internal/blobstore/s3"
	"dropboxlike/internal/clientapi"
	"dropboxlike/internal/metadata"
	"dropboxlike/internal/notify"
	"dropboxlike/internal/notify/wire"
	"dropboxlike/internal/rpcserver"
	"dropboxlike/internal/testutil/pgtest"
	"dropboxlike/internal/transfer"
	dbxv1 "dropboxlike/proto/dbx/v1"
)

type env struct {
	t         *testing.T
	addr      string
	db        *pgxpool.Pool
	blobs     blobstore.BlobStore // keys under a prefix of this test's own
	notifyURL string              // set by newEnvWithNotify
	signer    *auth.Signer
	revoked   *auth.Revocations
	redis     *redis.Client // set by newEnvWithNotify
}

func newEnv(t *testing.T) *env { return startEnv(t, false) }

// newEnvWithNotify also runs the notify role (needs Redis at
// DBX_REDIS_URL) and publishes writes to it.
func newEnvWithNotify(t *testing.T) *env { return startEnv(t, true) }

func startEnv(t *testing.T, withNotify bool) *env {
	t.Helper()
	if os.Getenv("DBX_TEST_S3") != "1" {
		t.Skip("set DBX_TEST_S3=1 and DBX_BLOB_* to run against MinIO")
	}
	db := pgtest.New(t)
	store, err := s3.New(s3.Config{
		Endpoint:       os.Getenv("DBX_BLOB_ENDPOINT"),
		PublicEndpoint: os.Getenv("DBX_BLOB_PUBLIC_ENDPOINT"),
		Region:         "us-east-1",
		Bucket:         os.Getenv("DBX_BLOB_BUCKET"),
		AccessKey:      os.Getenv("DBX_BLOB_ACCESS_KEY"),
		SecretKey:      os.Getenv("DBX_BLOB_SECRET_KEY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Tests share the development bucket, and their user ids repeat:
	// keep every test's objects apart, so GC and reconcile in one test
	// never touch another's (or the developer's) blocks.
	blobs := blobstore.Prefixed(store, "e2e/"+uuid.NewString()+"/")
	signer, err := auth.NewSigner("e2e-signing-key-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	revoked := auth.NewRevocations()
	signer.CheckRevocations(revoked)
	log := slog.New(slog.DiscardHandler)
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	var pub metadata.Notifier
	var notifyURL string
	var rdb *redis.Client
	if withNotify {
		url := os.Getenv("DBX_REDIS_URL")
		if url == "" {
			t.Skip("set DBX_REDIS_URL to run with notifications")
		}
		opts, err := redis.ParseURL(url)
		if err != nil {
			t.Fatal(err)
		}
		rdb = redis.NewClient(opts)
		t.Cleanup(func() { rdb.Close() })
		pub = &notify.Publisher{Redis: rdb, Log: log}
		hub := notify.NewHub(rdb, db, signer, log)
		hub.Roles = &access.Roles{DB: db, Redis: rdb, Log: log}
		revoked.OnRevoke = hub.KickDevice
		hctx, stop := context.WithCancel(context.Background())
		hubDone := make(chan struct{}, 2)
		go func() { _ = hub.Run(hctx); hubDone <- struct{}{} }()
		go func() { _ = revoked.Run(hctx, db, rdb, log); hubDone <- struct{}{} }()
		mux := http.NewServeMux()
		mux.Handle("GET "+wire.Path, hub)
		hs := httptest.NewServer(mux)
		t.Cleanup(func() { stop(); <-hubDone; <-hubDone; hs.Close() })
		notifyURL = "ws" + strings.TrimPrefix(hs.URL, "http")
	}
	srv := rpcserver.NewAPI(rpcserver.API{Log: log, DB: db, Blobs: blobs, Signer: signer, DefaultQuota: 1 << 40, Notify: pub,
		Redis: rdb, Revocations: revoked})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rpcserver.Task(log, srv, ln, 5*time.Second)(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("grpc server: %v", err)
		}
	})
	return &env{t: t, addr: ln.Addr().String(), db: db, blobs: blobs, notifyURL: notifyURL,
		signer: signer, revoked: revoked, redis: rdb}
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return c
}

// client is one logged-in device.
type client struct {
	t      *testing.T
	dir    string
	sess   *clientapi.Session
	conn   *grpc.ClientConn
	meta   dbxv1.MetadataServiceClient
	blocks dbxv1.BlockServiceClient
	ns     int64
	userID int64
	email  string
}

func (e *env) register(email string) {
	e.t.Helper()
	conn, err := clientapi.Dial(e.addr, false, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	defer conn.Close()
	if _, err := dbxv1.NewAuthServiceClient(conn).Register(ctx(e.t), &dbxv1.RegisterRequest{Email: email, Password: "password123"}); err != nil {
		e.t.Fatalf("register %s: %v", email, err)
	}
}

func (e *env) login(email, device string) *client {
	e.t.Helper()
	conn, err := clientapi.Dial(e.addr, false, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	resp, err := dbxv1.NewAuthServiceClient(conn).Login(ctx(e.t), &dbxv1.LoginRequest{
		Email: email, Password: "password123", DeviceName: device, Platform: "linux",
	})
	conn.Close()
	if err != nil {
		e.t.Fatalf("login %s: %v", email, err)
	}
	dir := filepath.Join(e.t.TempDir(), "config-"+device)
	cred := &clientapi.Credentials{Server: e.addr, NotifyURL: e.notifyURL, DeviceName: device, TokenStore: clientapi.TokenStoreFile}
	cred.FromToken(resp)
	if err := clientapi.SaveCredentials(dir, cred); err != nil {
		e.t.Fatal(err)
	}
	sess, cc, err := clientapi.Connect(dir)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cc.Close() })
	return &client{
		t: e.t, dir: dir, sess: sess, conn: cc,
		meta: dbxv1.NewMetadataServiceClient(cc), blocks: dbxv1.NewBlockServiceClient(cc),
		ns: resp.GetRootNsId(), userID: resp.GetUserId(), email: email,
	}
}

func (c *client) upload(local, remote string) *transfer.Stats {
	c.t.Helper()
	u := &transfer.Uploader{Meta: c.meta, HTTP: transfer.NewHTTPClient(), NS: c.ns, Stats: &transfer.Stats{}}
	if err := u.UploadTree(ctx(c.t), local, remote); err != nil {
		c.t.Fatalf("upload: %v; problems: %v", err, u.Stats.Problems())
	}
	return u.Stats
}

func (c *client) download(remote, local string) (*transfer.Stats, error) {
	d := &transfer.Downloader{Meta: c.meta, Blocks: c.blocks, HTTP: transfer.NewHTTPClient(), NS: c.ns, Stats: &transfer.Stats{}}
	err := d.DownloadTree(ctx(c.t), remote, local)
	return d.Stats, err
}

func (c *client) list(path string) map[string]*dbxv1.FileEntry {
	c.t.Helper()
	stream, err := c.meta.ListFolder(ctx(c.t), &dbxv1.ListFolderRequest{NsId: c.ns, Path: path, Recursive: true})
	if err != nil {
		c.t.Fatal(err)
	}
	out := map[string]*dbxv1.FileEntry{}
	for {
		e, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			c.t.Fatalf("list: %v", err)
		}
		out[e.GetPath()] = e
	}
}

func mustDial(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	conn, err := clientapi.Dial(addr, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}
