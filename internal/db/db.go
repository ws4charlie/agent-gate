// Package db opens the Postgres pool and applies embedded migrations.
package db

import (
	"context"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/migrations"
)

// Open connects and pings.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("db: open: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db: ping: %w", err)
	}
	return pool, nil
}

// migrateLock is an arbitrary constant: two processes migrating at once queue
// on it instead of racing on schema_migrations.
const migrateLock = 0x61675f6d // "ag_m"

// Migrate applies every migrations/NNNN_*.sql not yet recorded in
// schema_migrations, in filename order, each in its own transaction.
// It returns the versions applied by this call.
func Migrate(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	return MigrateUntil(ctx, pool, "")
}

// MigrateUntil is Migrate stopping after version last ("" applies all). It
// is for tests that need the schema as an older release left it.
func MigrateUntil(ctx context.Context, pool *pgxpool.Pool, last string) ([]string, error) {
	files, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(files)

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("db: migrate: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrateLock); err != nil {
		return nil, err
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, migrateLock)

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    text PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}

	var applied []string
	for _, f := range files {
		version := strings.TrimSuffix(f, ".sql")
		if last != "" && version > last {
			break
		}
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version).Scan(&done); err != nil {
			return applied, err
		}
		if done {
			continue
		}
		body, err := fs.ReadFile(migrations.FS, f)
		if err != nil {
			return applied, err
		}
		if err := applyOne(ctx, conn, version, string(body)); err != nil {
			return applied, fmt.Errorf("db: migration %s: %w", version, err)
		}
		applied = append(applied, version)
	}
	return applied, nil
}

// noTxMarker, as a migration's first line, applies it outside a transaction,
// one statement at a time (each ends with ";" at the end of a line): CREATE
// INDEX CONCURRENTLY cannot run in one. Such a file must be safe to run again
// from the start, since a failure part-way leaves earlier statements applied.
const noTxMarker = "-- agentgate:no-transaction"

// noTxStmt is the only kind of statement a no-transaction migration may
// hold: dropping or concurrently building one index, both safe to rerun.
var noTxStmt = regexp.MustCompile(`(?is)^\s*(DROP\s+INDEX\s+(CONCURRENTLY\s+)?IF\s+EXISTS\s|CREATE\s+(UNIQUE\s+)?INDEX\s+CONCURRENTLY\s)[^;]*;\s*$`)

// noTxStatements says whether body is a no-transaction migration and, if so,
// returns its statements. A marker line that is not exact (a CR, extra text)
// is an error, so such a file never runs some other way by accident; so is
// any statement that is not a rerunnable index statement.
func noTxStatements(body string) ([]string, bool, error) {
	first, _, _ := strings.Cut(body, "\n")
	if !strings.Contains(first, "agentgate:no-transaction") {
		return nil, false, nil
	}
	if first != noTxMarker || strings.Contains(body, "\r") {
		return nil, true, fmt.Errorf("no-transaction marker: the first line must be exactly %q, with LF line ends (no CR)", noTxMarker)
	}
	stmts := splitStatements(body)
	if len(stmts) == 0 {
		return nil, true, fmt.Errorf("no-transaction migration has no statement")
	}
	for _, s := range stmts {
		if !noTxStmt.MatchString(s) {
			return nil, true, fmt.Errorf("no-transaction migration may hold only DROP INDEX [CONCURRENTLY] IF EXISTS and CREATE [UNIQUE] INDEX CONCURRENTLY statements, not: %s", strings.TrimSpace(s))
		}
	}
	return stmts, true, nil
}

func applyOne(ctx context.Context, conn *pgxpool.Conn, version, body string) error {
	stmts, noTx, err := noTxStatements(body)
	if err != nil {
		return err
	}
	if noTx {
		for _, stmt := range stmts {
			if _, err := conn.Exec(ctx, stmt, pgx.QueryExecModeSimpleProtocol); err != nil {
				return err
			}
		}
		_, err := conn.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version)
		return err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Simple protocol so one file may hold many statements.
	if _, err := tx.Exec(ctx, body, pgx.QueryExecModeSimpleProtocol); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// splitStatements cuts a no-transaction migration into its statements: lines
// up to one ending in ";". Comment-only and blank lines are dropped.
func splitStatements(body string) []string {
	var out []string
	var cur strings.Builder
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "--") {
			continue
		}
		cur.WriteString(line)
		cur.WriteString("\n")
		if strings.HasSuffix(t, ";") {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, cur.String())
	}
	return out
}
