package db_test

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
)

// An idempotency key belongs to the agent that sent it. A unique key on a client's
// idempotency key that lacks agent_id lets a second agent in the same account
// collide with, or be handed, the first agent's row (the bank rail had this bug).
// This guard reads the migrated schema and fails for any unique index (primary
// keys and constraints included) over a column named idem_key or *idempotency*
// that does not also contain agent_id.
//
// A table may be listed here only with a one-line reason.
var idemKeyAllowed = map[string]string{
	"gateway_requests":    "account-wide claim row of the model and x402 routes; a reused key answers 409 with the first request id and replays nothing (follow-up: key it per agent)",
	"card_issue_requests": "keys of the operator CLI `card issue --idempotency-key`: no agent sends them, there is no agent to key by",
	"holds":               "ledger key space (I4), account-wide; keys here are built by the callers, and the bank builds its own per agent",
	"ledger_entries":      "ledger entries are keyed by their hold's key (I4), never by a client key",
}

type idemViolation struct{ Table, Index string }

// idemKeyViolations lists the unique indexes in the public schema that cover an
// idempotency column without agent_id, minus the tables allowed above.
func idemKeyViolations(ctx context.Context, pool *pgxpool.Pool, allowed map[string]string) ([]idemViolation, error) {
	rows, err := pool.Query(ctx, `
		SELECT c.relname, i.relname,
		       array_agg(a.attname::text ORDER BY a.attnum)
		FROM pg_index x
		JOIN pg_class c ON c.oid = x.indrelid
		JOIN pg_class i ON i.oid = x.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = ANY (x.indkey)
		WHERE x.indisunique AND n.nspname = 'public'
		GROUP BY c.relname, i.relname
		ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []idemViolation
	for rows.Next() {
		var tbl, idx string
		var cols []string
		if err := rows.Scan(&tbl, &idx, &cols); err != nil {
			return nil, err
		}
		idem, agent := false, false
		for _, c := range cols {
			idem = idem || c == "idem_key" || strings.Contains(c, "idempotency")
			agent = agent || c == "agent_id"
		}
		if _, ok := allowed[tbl]; idem && !agent && !ok {
			out = append(out, idemViolation{tbl, idx})
		}
	}
	return out, rows.Err()
}

func TestIdemKeyUniqueIndexesNameTheAgent(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	// The guard can fail: a unique key on idem_key without agent_id is caught, in each way
	// a key can be declared, and one with agent_id is not.
	for _, ddl := range []string{
		`CREATE TABLE guard_bad_constraint (account_id text, idem_key text, UNIQUE (account_id, idem_key))`,
		`CREATE TABLE guard_bad_pk (account_id text, idem_key text, PRIMARY KEY (account_id, idem_key))`,
		`CREATE TABLE guard_bad_index (account_id text, idem_key text); CREATE UNIQUE INDEX ON guard_bad_index (account_id, idem_key)`,
		`CREATE TABLE guard_bad_name (account_id text, idempotency_key text, UNIQUE (account_id, idempotency_key))`,
	} {
		if _, err := pool.Exec(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE guard_good (account_id text, agent_id text, idem_key text, UNIQUE (account_id, agent_id, idem_key))`); err != nil {
		t.Fatal(err)
	}
	got, err := idemKeyViolations(ctx, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, v := range got {
		seen[v.Table] = true
	}
	for _, want := range []string{"guard_bad_constraint", "guard_bad_pk", "guard_bad_index", "guard_bad_name"} {
		if !seen[want] {
			t.Errorf("the guard missed %s", want)
		}
	}
	if seen["guard_good"] {
		t.Error("the guard flagged a key that names the agent")
	}
	if _, err := pool.Exec(ctx, `DROP TABLE guard_bad_constraint, guard_bad_pk, guard_bad_index, guard_bad_name, guard_good`); err != nil {
		t.Fatal(err)
	}

	// The real schema: nothing outside the allow-list, and nothing on the list that no longer needs it.
	got, err = idemKeyViolations(ctx, pool, idemKeyAllowed)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range got {
		t.Errorf("table %s: unique index %s covers an idempotency key without agent_id (add agent_id, or allow-list the table with a reason)", v.Table, v.Index)
	}
	all, err := idemKeyViolations(ctx, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	need := map[string]bool{}
	for _, v := range all {
		need[v.Table] = true
	}
	var stale []string
	for tbl := range idemKeyAllowed {
		if !need[tbl] {
			stale = append(stale, tbl)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("allow-listed but no longer needed: %v", stale)
	}
}
