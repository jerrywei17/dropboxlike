// Command admin is the operators' CLI (design.md §13.4). It talks to the
// database (and, when needed, Redis and the object store) directly, with
// the same DBX_* settings as the server, so it belongs inside the
// operations environment only.
//
//	admin user show EMAIL
//	admin user set-quota EMAIL SIZE
//	admin user recompute-usage EMAIL
//	admin device revoke DEVICE_ID
//	admin ns show NS_ID
//	admin job versions|gc|reconcile
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"dropboxlike/internal/auth"
	"dropboxlike/internal/blobstore/s3"
	"dropboxlike/internal/config"
	"dropboxlike/internal/database"
	"dropboxlike/internal/logging"
	"dropboxlike/internal/worker"
)

const usage = `usage: admin <command> [args]

commands:
  user show EMAIL               ids, quota and usage, devices, namespaces
  user set-quota EMAIL SIZE     e.g. 500GiB, 1TiB or a number of bytes
  user recompute-usage EMAIL    recompute used bytes from the live files
  device revoke DEVICE_ID       sign a device out (immediately if Redis is set)
  ns show NS_ID                 kind, owner, members, entry counts, journal
  job versions|gc|reconcile     run a worker job once and print its stats

Settings come from the server's DBX_* environment variables.
`

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		var u usageError
		if errors.As(err, &u) {
			fmt.Fprintf(os.Stderr, "admin: %v\n\n%s", err, usage)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "admin: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return usageError{"missing command"}
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(out, usage)
		return nil
	}
	cmd := strings.Join(args[:min(2, len(args))], " ")
	rest := args[min(2, len(args)):]
	need := map[string]int{
		"user show": 1, "user set-quota": 2, "user recompute-usage": 1,
		"device revoke": 1, "ns show": 1, "job versions": 0, "job gc": 0, "job reconcile": 0,
	}
	n, ok := need[cmd]
	if !ok {
		return usageError{fmt.Sprintf("unknown command %q", cmd)}
	}
	if len(rest) != n {
		return usageError{fmt.Sprintf("%s takes %d argument(s)", cmd, n)}
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.RequireDatabase(); err != nil {
		return err
	}
	// Logs go to stderr; stdout is the command's output.
	log, err := logging.New(os.Stderr, "text", cfg.LogLevel)
	if err != nil {
		return err
	}
	db, err := database.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()
	a := &admin{db: db, out: out, log: log}

	switch cmd {
	case "user show":
		return a.userShow(ctx, rest[0])
	case "user set-quota":
		size, err := parseSize(rest[1])
		if err != nil {
			return usageError{err.Error()}
		}
		return a.setQuota(ctx, rest[0], size)
	case "user recompute-usage":
		return a.recomputeUsage(ctx, rest[0])
	case "device revoke":
		id, err := uuid.Parse(rest[0])
		if err != nil {
			return usageError{"invalid device id"}
		}
		var rdb *redis.Client
		if cfg.RedisURL != "" {
			opts, err := redis.ParseURL(cfg.RedisURL)
			if err != nil {
				return err
			}
			rdb = redis.NewClient(opts)
			defer rdb.Close()
		} else {
			fmt.Fprintln(out, "DBX_REDIS_URL is not set: servers notice the revocation within a minute")
		}
		revoked, err := auth.RevokeDevice(ctx, db, rdb, log, 0, id)
		if errors.Is(err, auth.ErrDeviceNotFound) {
			return errors.New("no such device")
		}
		if err != nil {
			return err
		}
		if revoked {
			fmt.Fprintln(out, "revoked")
		} else {
			fmt.Fprintln(out, "already revoked")
		}
		return nil
	case "ns show":
		ns, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			return usageError{"invalid namespace id"}
		}
		return a.nsShow(ctx, ns)
	default: // job
		if err := cfg.RequireBlob(); err != nil {
			return err
		}
		if cfg.Blob.Backend != "s3" {
			return fmt.Errorf("blob backend %q is not supported", cfg.Blob.Backend)
		}
		blobs, err := s3.New(s3.Config{
			Endpoint: cfg.Blob.Endpoint, PublicEndpoint: cfg.Blob.PublicEndpoint, Region: cfg.Blob.Region,
			Bucket: cfg.Blob.Bucket, AccessKey: cfg.Blob.AccessKey, SecretKey: cfg.Blob.SecretKey,
		})
		if err != nil {
			return err
		}
		w := &worker.Worker{DB: db, Blobs: blobs, Log: log}
		start := time.Now()
		stats, err := w.Run(ctx, args[1])
		if err != nil {
			return err
		}
		for _, k := range slices.Sorted(maps.Keys(stats)) {
			fmt.Fprintf(out, "%-20s %d\n", k, stats[k])
		}
		fmt.Fprintf(out, "%-20s %s\n", "duration", time.Since(start).Round(time.Millisecond))
		return nil
	}
}

type admin struct {
	db  *pgxpool.Pool
	out io.Writer
	log *slog.Logger
}

func (a *admin) user(ctx context.Context, email string) (id, root int64, err error) {
	err = a.db.QueryRow(ctx, `SELECT user_id, root_ns_id FROM users WHERE email = $1`,
		strings.ToLower(strings.TrimSpace(email))).Scan(&id, &root)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, errors.New("no user with that email")
	}
	return id, root, err
}

func (a *admin) userShow(ctx context.Context, email string) error {
	id, root, err := a.user(ctx, email)
	if err != nil {
		return err
	}
	var quota, used int64
	var created time.Time
	if err := a.db.QueryRow(ctx, `SELECT quota_bytes, used_bytes, created_at FROM users WHERE user_id = $1`, id).
		Scan(&quota, &used, &created); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "user_id     %d\nroot_ns_id  %d\ncreated     %s\nquota       %s\nused        %s (%d bytes)\n",
		id, root, created.Format(time.RFC3339), formatSize(quota), formatSize(used), used)

	fmt.Fprintln(a.out, "\ndevices:")
	tw := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  DEVICE_ID\tNAME\tPLATFORM\tLAST_SEEN\tREVOKED")
	rows, err := a.db.Query(ctx, `
		SELECT device_id, name, platform, last_seen_at, revoked_at FROM devices
		WHERE user_id = $1 ORDER BY created_at`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var did uuid.UUID
		var name, platform string
		var seen, revoked *time.Time
		if err := rows.Scan(&did, &name, &platform, &seen, &revoked); err != nil {
			return err
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", did, name, platform, fmtTime(seen), fmtTime(revoked))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	tw.Flush()

	fmt.Fprintln(a.out, "\nnamespaces:")
	tw = tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  NS_ID\tKIND\tROLE\tOWNER_ID")
	rows, err = a.db.Query(ctx, `
		SELECT n.ns_id, n.kind, m.role, n.owner_id FROM namespace_members m JOIN namespaces n ON n.ns_id = m.ns_id
		WHERE m.user_id = $1 ORDER BY n.ns_id`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var ns, owner int64
		var kind, role string
		if err := rows.Scan(&ns, &kind, &role, &owner); err != nil {
			return err
		}
		fmt.Fprintf(tw, "  %d\t%s\t%s\t%d\n", ns, kind, role, owner)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return tw.Flush()
}

func (a *admin) setQuota(ctx context.Context, email string, size int64) error {
	id, _, err := a.user(ctx, email)
	if err != nil {
		return err
	}
	if _, err := a.db.Exec(ctx, `UPDATE users SET quota_bytes = $2 WHERE user_id = $1`, id, size); err != nil {
		return err
	}
	a.log.Info("quota changed", "user_id", id, "quota_bytes", size)
	fmt.Fprintf(a.out, "quota of user %d is now %s\n", id, formatSize(size))
	return nil
}

// recomputeUsage sets used_bytes to the size of the latest revisions of
// the live files in every namespace the user owns (design.md §5.3). The
// namespaces are locked, so no commit changes the usage meanwhile.
func (a *admin) recomputeUsage(ctx context.Context, email string) error {
	id, _, err := a.user(ctx, email)
	if err != nil {
		return err
	}
	var before, after int64
	err = pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT ns_id FROM namespaces WHERE owner_id = $1 ORDER BY ns_id FOR UPDATE`, id)
		if err != nil {
			return err
		}
		nss, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT used_bytes FROM users WHERE user_id = $1 FOR UPDATE`, id).Scan(&before); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(sum(r.size), 0) FROM files f
			JOIN file_revisions r ON r.ns_id = f.ns_id AND r.file_id = f.file_id AND r.rev = f.latest_rev
			WHERE f.ns_id = ANY($1) AND NOT f.is_deleted AND NOT f.is_dir`, nss).Scan(&after); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE users SET used_bytes = $2 WHERE user_id = $1`, id, after)
		return err
	})
	if err != nil {
		return err
	}
	a.log.Info("usage recomputed", "user_id", id, "before", before, "after", after)
	fmt.Fprintf(a.out, "used bytes of user %d: %d -> %d\n", id, before, after)
	return nil
}

func (a *admin) nsShow(ctx context.Context, ns int64) error {
	var kind string
	var owner, next, floor int64
	var unshared *time.Time
	err := a.db.QueryRow(ctx, `
		SELECT kind, owner_id, next_seq, journal_floor, unshared_at FROM namespaces WHERE ns_id = $1`, ns).
		Scan(&kind, &owner, &next, &floor, &unshared)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("no such namespace")
	}
	if err != nil {
		return err
	}
	var live, dirs, trashed, revs int64
	if err := a.db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE NOT is_deleted), count(*) FILTER (WHERE NOT is_deleted AND is_dir),
		       count(*) FILTER (WHERE is_deleted),
		       (SELECT count(*) FROM file_revisions WHERE ns_id = $1)
		FROM files WHERE ns_id = $1`, ns).Scan(&live, &dirs, &trashed, &revs); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "ns_id          %d\nkind           %s\n", ns, kind)
	if kind == "shared" {
		fmt.Fprintf(a.out, "unshared       %s\n", fmtTime(unshared))
	}
	fmt.Fprintf(a.out, "owner_id       %d\nlatest_seq     %d\njournal_floor  %d\nlive entries   %d (%d folders)\ntrash entries  %d\nrevisions      %d\n",
		owner, next-1, floor, live, dirs, trashed, revs)

	fmt.Fprintln(a.out, "\nmembers:")
	tw := tabwriter.NewWriter(a.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  USER_ID\tEMAIL\tROLE")
	rows, err := a.db.Query(ctx, `
		SELECT m.user_id, u.email, m.role FROM namespace_members m JOIN users u ON u.user_id = m.user_id
		WHERE m.ns_id = $1 ORDER BY m.role = 'owner' DESC, u.email`, ns)
	if err != nil {
		return err
	}
	for rows.Next() {
		var uid int64
		var email, role string
		if err := rows.Scan(&uid, &email, &role); err != nil {
			return err
		}
		fmt.Fprintf(tw, "  %d\t%s\t%s\n", uid, email, role)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return tw.Flush()
}

func fmtTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}

var units = []struct {
	suffix string
	n      int64
}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}}

// parseSize accepts a number of bytes or a number with a binary unit.
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	mult := int64(1)
	for _, u := range units {
		if v, ok := strings.CutSuffix(s, u.suffix); ok {
			s, mult = strings.TrimSpace(v), u.n
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > (1<<62)/mult {
		return 0, fmt.Errorf("invalid size %q: want bytes or e.g. 500GiB", s)
	}
	return n * mult, nil
}

func formatSize(n int64) string {
	for _, u := range units {
		if n >= u.n && n%u.n == 0 {
			return strconv.FormatInt(n/u.n, 10) + " " + u.suffix
		}
		if n >= u.n {
			return strconv.FormatFloat(float64(n)/float64(u.n), 'f', 1, 64) + " " + u.suffix
		}
	}
	return strconv.FormatInt(n, 10) + " B"
}
