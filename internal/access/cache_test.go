package access_test

import (
	"context"
	"os"
	"strconv"
	"testing"

	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"dropboxlike/internal/access"
	"dropboxlike/internal/testutil/pgtest"
)

// TestRolesCache checks the generation-tagged role cache (design.md
// §8.2) against PostgreSQL and Redis.
func TestRolesCache(t *testing.T) {
	url := os.Getenv("DBX_REDIS_URL")
	if url == "" {
		t.Skip("set DBX_REDIS_URL to run against Redis")
	}
	db := pgtest.New(t)
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { rdb.Close() })
	ctx := context.Background()

	var user, ns int64
	if err := db.QueryRow(ctx, `
		WITH u AS (INSERT INTO users (email, password_hash, root_ns_id, quota_bytes) VALUES ('r@example.com', 'x', 0, 1) RETURNING user_id)
		SELECT user_id FROM u`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `INSERT INTO namespaces (kind, owner_id) VALUES ('shared', $1) RETURNING ns_id`, user).Scan(&ns); err != nil {
		t.Fatal(err)
	}
	// Namespace ids repeat across test databases; start from a clean cache.
	rdb.Del(ctx, "dbx:rolegen:"+itoa(ns), "dbx:role:"+itoa(ns)+":"+itoa(user))
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	roles := &access.Roles{DB: db, Redis: rdb}
	check := func(write bool) (access.Role, codes.Code) {
		t.Helper()
		r, err := roles.Check(ctx, user, ns, write)
		return r, status.Code(err)
	}

	if _, code := check(false); code != codes.PermissionDenied {
		t.Fatalf("non-member: %v", code)
	}
	// The negative answer is cached until invalidated.
	exec(`INSERT INTO namespace_members (ns_id, user_id, role) VALUES ($1, $2, 'viewer')`, ns, user)
	if _, code := check(false); code != codes.PermissionDenied {
		t.Fatalf("cached non-member: %v", code)
	}
	roles.Invalidate(ctx, ns)
	if r, code := check(false); code != codes.OK || r != access.Viewer {
		t.Fatalf("viewer: %v %v", r, code)
	}
	if _, code := check(true); code != codes.PermissionDenied {
		t.Fatalf("viewer writes: %v", code)
	}

	// A reader that loaded the old role before a change and stores it after
	// the invalidation leaves nothing usable behind: it is tagged with the
	// old generation.
	gen, _ := rdb.Get(ctx, "dbx:rolegen:"+itoa(ns)).Result()
	exec(`UPDATE namespace_members SET role = 'editor' WHERE ns_id = $1 AND user_id = $2`, ns, user)
	roles.Invalidate(ctx, ns)
	rdb.Set(ctx, "dbx:role:"+itoa(ns)+":"+itoa(user), gen+":viewer", access.CacheTTL)
	if r, code := check(true); code != codes.OK || r != access.Editor {
		t.Fatalf("after the change: %v %v", r, code)
	}

	// Without Redis every check reads PostgreSQL.
	exec(`DELETE FROM namespace_members WHERE ns_id = $1`, ns)
	if _, err := (&access.Roles{DB: db}).Check(ctx, user, ns, false); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("no cache: %v", err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
