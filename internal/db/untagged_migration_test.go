package db_test

import (
	"context"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/db"
	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
)

// Migration 0023 marks the payments that were waiting for their request, filed before requests carried
// a tag: untagged and unconfirmed. Nothing else is touched.
func TestMigration0023MarksOnlyWaitingUntaggedPayments(t *testing.T) {
	pool := dbtest.NewAt(t, "0022_bank_submit_unconfirmed")
	ctx := context.Background()
	rows := []struct{ id, method, state, req string }{
		{"waiting-ach", "ach", "awaiting_bank_approval", ""},
		{"waiting-wire", "wire", "awaiting_bank_approval", ""},
		{"has-request", "ach", "awaiting_bank_approval", "r1"},
		{"waiting-rtp", "rtp", "awaiting_bank_approval", ""},
		{"gate-approval", "ach", "awaiting_gate_approval", ""},
		{"sent", "wire", "sent", "r2"},
		{"failed", "ach", "failed", ""},
	}
	for i, r := range rows {
		if _, err := pool.Exec(ctx, `INSERT INTO bank_payments (id, account_id, agent_id, idem_key, fingerprint, recipient_id, amount_nanos, state, method, mercury_request_id, purpose_category, created_at, updated_at)
			VALUES ($1,'a','g',$2,'f','r',1,$3,$4,$5,'vendor',now(),now())`, r.id, "k"+string(rune('a'+i)), r.state, r.method, r.req); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"waiting-ach": true, "waiting-wire": true}
	for _, r := range rows {
		var untagged, unconfirmed bool
		if err := pool.QueryRow(ctx, `SELECT untagged, submit_unconfirmed FROM bank_payments WHERE id=$1`, r.id).Scan(&untagged, &unconfirmed); err != nil {
			t.Fatal(err)
		}
		if untagged != want[r.id] || unconfirmed != want[r.id] {
			t.Errorf("%s: untagged %v unconfirmed %v, want %v", r.id, untagged, unconfirmed, want[r.id])
		}
	}
	// a payment made after the migration is tagged
	if _, err := pool.Exec(ctx, `INSERT INTO bank_payments (id, account_id, agent_id, idem_key, fingerprint, recipient_id, amount_nanos, state, created_at, updated_at)
		VALUES ('new','a','g','kn','f','r',1,'awaiting_bank_approval',now(),now())`); err != nil {
		t.Fatal(err)
	}
	var untagged bool
	_ = pool.QueryRow(ctx, `SELECT untagged FROM bank_payments WHERE id='new'`).Scan(&untagged)
	if untagged {
		t.Error("a new payment is marked untagged")
	}
}
