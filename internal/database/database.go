// Package database opens the PostgreSQL pool and applies migrations.
package database

import (
	"context"

	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"dropboxlike/migrations"
)

// Open creates a connection pool. It does not wait for the database to be
// reachable; readiness is reported through Ping.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("database: parse DBX_DATABASE_URL: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("database: open: %w", err)
	}
	return pool, nil
}

// Migrate runs a goose command ("up", "down", "status", "version") using the
// migrations embedded in the binary.
func Migrate(ctx context.Context, log *slog.Logger, pool *pgxpool.Pool, command string) error {
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()

	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	switch command {
	case "up":
		res, err := p.Up(ctx)
		logResults(log, res)
		return wrap(err)
	case "down":
		res, err := p.Down(ctx)
		if res != nil {
			logResults(log, []*goose.MigrationResult{res})
		}
		if errors.Is(err, goose.ErrNoNextVersion) {
			log.Info("no migrations to roll back")
			return nil
		}
		return wrap(err)
	case "status":
		st, err := p.Status(ctx)
		if err != nil {
			return wrap(err)
		}
		for _, s := range st {
			log.Info("migration", "version", s.Source.Version, "file", s.Source.Path, "state", string(s.State))
		}
		return nil
	case "version":
		v, err := p.GetDBVersion(ctx)
		if err != nil {
			return wrap(err)
		}
		log.Info("database version", "version", v)
		return nil
	default:
		return fmt.Errorf("migrate: unknown command %q (want up, down, status or version)", command)
	}
}

func logResults(log *slog.Logger, res []*goose.MigrationResult) {
	if len(res) == 0 {
		log.Info("database is up to date")
	}
	for _, r := range res {
		log.Info("migration applied", "version", r.Source.Version, "file", r.Source.Path,
			"direction", r.Direction, "duration", r.Duration)
	}
}

func wrap(err error) error {
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}
