package db_test

import (
	"context"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/db"
	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
)

// Migration 0025 adds the pilot fields to a table with rows: those rows stay
// as they are, with NULL (not recorded) in every new column.
func TestMigration0025LeavesOldRowsUnrecorded(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewAt(t, "0024_gateway_requests_per_agent")
	if _, err := pool.Exec(ctx, `INSERT INTO audit_events (request_id, kind, status, cost_nanos, upstream_id, vault_outcome, at)
		VALUES ('old', 'payment', 'ok', 10000000, '0xabc', 'signed', now()), ('older', 'model', 'ok', 5, '', NULL, now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var rows, untouched, comments int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE vault_minted_at IS NULL AND vault_attempts IS NULL
		AND submitted_at IS NULL AND tool_rpc_errors IS NULL AND version IS NULL AND cost_nanos > 0) FROM audit_events`).Scan(&rows, &untouched); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || untouched != 2 {
		t.Errorf("%d rows, %d untouched, want 2 and 2", rows, untouched)
	}
	// The two values that are only a seller's word say so in the schema.
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_attribute WHERE attrelid = 'audit_events'::regclass
		AND attname IN ('submitted_at', 'tool_rpc_errors') AND col_description(attrelid, attnum) LIKE 'THE SELLER''S WORD%'`).Scan(&comments); err != nil {
		t.Fatal(err)
	}
	if comments != 2 {
		t.Errorf("%d of 2 seller columns say whose word they are", comments)
	}
}
