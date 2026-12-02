package db_test

import (
	"context"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/db"
	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/ledger"
)

// Migration 0024 gives each existing claim row the agent that made the request (its audit row
// says which), so an old key still answers 409 for that agent and for no other.
func TestMigration0024BackfillsTheClaimAgent(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewAt(t, "0022_bank_submit_unconfirmed")
	acct, err := ledger.New(pool).CreateAccount(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO gateway_requests (account_id, idem_key, request_id) VALUES ('` + acct + `','k','r1'), ('` + acct + `','orphan','r2')`,
		`INSERT INTO audit_events (request_id, account_id, agent_id, status, at) VALUES ('r1','` + acct + `','ag-1','ok', now())`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var a1, a2 string
	if err := pool.QueryRow(ctx, `SELECT agent_id FROM gateway_requests WHERE idem_key='k'`).Scan(&a1); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT agent_id FROM gateway_requests WHERE idem_key='orphan'`).Scan(&a2); err != nil {
		t.Fatal(err)
	}
	if a1 != "ag-1" || a2 != "" {
		t.Fatalf("agent_id %q and %q", a1, a2)
	}
	// Two agents may now claim one key.
	if _, err := pool.Exec(ctx, `INSERT INTO gateway_requests (account_id, agent_id, idem_key, request_id) VALUES ('`+acct+`','ag-2','k','r3')`); err != nil {
		t.Fatal(err)
	}
}
