package database

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"
)

// TestMigrations applies all migrations up, down to zero and up again
// against a real PostgreSQL. It is skipped unless DBX_TEST_DATABASE_URL is
// set; point it at a throwaway database, it drops every table.
func TestMigrations(t *testing.T) {
	url := os.Getenv("DBX_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set DBX_TEST_DATABASE_URL to run against PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	log := slog.New(slog.DiscardHandler)

	pool, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	if err := Migrate(ctx, log, pool, "up"); err != nil {
		t.Fatalf("up: %v", err)
	}

	var parts int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_inherits WHERE inhparent = 'files'::regclass`).Scan(&parts); err != nil {
		t.Fatal(err)
	}
	if parts != 64 {
		t.Errorf("files partitions = %d, want 64", parts)
	}

	// Live paths are unique per namespace, case-insensitively; deleted
	// entries do not block reuse of the path.
	if _, err := pool.Exec(ctx, `
		INSERT INTO files (ns_id, file_id, path, path_lower, is_dir, is_deleted)
		VALUES (1, gen_random_uuid(), '/A', '/a', false, true),
		       (1, gen_random_uuid(), '/A', '/a', false, false)`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO files (ns_id, file_id, path, path_lower, is_dir)
		VALUES (1, gen_random_uuid(), '/a', '/a', false)`); err == nil {
		t.Error("duplicate live path_lower was accepted")
	}

	// Per-user dedup: the same hash may exist once per user.
	if _, err := pool.Exec(ctx, `
		INSERT INTO blocks (user_id, hash, size, stored_size, state)
		VALUES (1, '\x01', 1, 1, 'pending'), (2, '\x01', 1, 1, 'pending')`); err != nil {
		t.Errorf("same hash for two users: %v", err)
	}

	for {
		var v int64
		if err := pool.QueryRow(ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if v == 0 {
			break
		}
		if err := Migrate(ctx, log, pool, "down"); err != nil {
			t.Fatalf("down: %v", err)
		}
	}
	if err := Migrate(ctx, log, pool, "up"); err != nil {
		t.Fatalf("up again: %v", err)
	}
}
