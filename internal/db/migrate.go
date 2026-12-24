// Package db owns schema migrations and connection lifecycle.
// Migrations are embedded into the binary via go:embed so the test
// runner (and the production binary in Phase 6) carry their own schema —
// no external migration tool required.
package db

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const migrationAdvisoryLockKey int64 = 0x474f43525950544f // "GOCRYPTO"

//go:embed migrations/*.up.sql
var migrationFS embed.FS

// Migrate applies all pending up-migrations in lexical order.
// Idempotent: safe to call multiple times.
func Migrate(ctx context.Context, pool *pgxpool.Pool) (err error) {
	// A session-level lock must stay on the same connection for its full
	// lifetime, so acquire one connection and keep it until all migrations end.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()

	if _, err = conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationAdvisoryLockKey); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	defer func() {
		var unlocked bool
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		unlockErr := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock($1)`, migrationAdvisoryLockKey).Scan(&unlocked)
		if unlockErr != nil {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = conn.Conn().Close(closeCtx)
			closeCancel()
			if err == nil {
				err = fmt.Errorf("release migration lock: %w", unlockErr)
			}
			return
		}
		if !unlocked && err == nil {
			err = fmt.Errorf("release migration lock: lock was not held")
		}
	}()

	if err := ensureMigrationsTable(ctx, conn); err != nil {
		return fmt.Errorf("ensure migrations table: %w", err)
	}

	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}

	upFiles := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".up.sql") {
			upFiles = append(upFiles, e.Name())
		}
	}
	sort.Strings(upFiles) // 000001_ before 000002_, etc.

	for _, name := range upFiles {
		applied, err := isApplied(ctx, conn, name)
		if err != nil {
			return fmt.Errorf("check %s applied: %w", name, err)
		}
		if applied {
			continue
		}
		if err := applyMigration(ctx, conn, name); err != nil {
			return fmt.Errorf("apply %s: %w", name, err)
		}
	}
	return nil
}

func ensureMigrationsTable(ctx context.Context, conn *pgxpool.Conn) error {
	const q = `CREATE TABLE IF NOT EXISTS schema_migrations (
        version    TEXT PRIMARY KEY,
        applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
    )`
	_, err := conn.Exec(ctx, q)
	return err
}

func isApplied(ctx context.Context, conn *pgxpool.Conn, version string) (bool, error) {
	const q = `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version = $1)`
	var applied bool
	err := conn.QueryRow(ctx, q, version).Scan(&applied)
	return applied, err
}

func applyMigration(ctx context.Context, conn *pgxpool.Conn, version string) error {
	content, err := migrationFS.ReadFile("migrations/" + version)
	if err != nil {
		return fmt.Errorf("read migration file: %w", err)
	}

	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx) // no-op if committed

	if _, err := tx.Exec(ctx, string(content)); err != nil {
		return fmt.Errorf("exec migration: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO schema_migrations (version) VALUES ($1) ON CONFLICT DO NOTHING`,
		version,
	); err != nil {
		return fmt.Errorf("record migration: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit migration tx: %w", err)
	}
	return nil
}
