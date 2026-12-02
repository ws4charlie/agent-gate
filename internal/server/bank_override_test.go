package server_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/bank"
)

// payDup posts a payment with duplicate_override set as given ("" leaves it out).
func (b *bankEnv) payDup(recipient, amount, idem, override string) (int, map[string]any) {
	b.t.Helper()
	extra := ""
	if override != "" {
		extra = `,"duplicate_override":` + override
	}
	return b.payRaw(fmt.Sprintf(`{"recipient_id":%q,"amount_usd":%q,"idempotency_key":%q,"memo":"invoice 7"%s}`, recipient, amount, idem, extra))
}

// A payment with the override always needs a Gate human, even far below the
// threshold. Nothing reaches the bank before the approval; the flag reaches it after.
func TestBankDuplicateOverrideForcesGateApproval(t *testing.T) {
	b := newBankEnv(t) // threshold $50
	code, m := b.payDup(rcpt, "10", "dup", "true")
	if code != http.StatusAccepted || m["status"] != "approval_required" {
		t.Fatalf("below the threshold with the override: %d %v", code, m)
	}
	aid := m["approval_id"].(string)
	if b.fake.Calls != 0 {
		t.Fatalf("the bank was called before a human approved: %d", b.fake.Calls)
	}
	ps, _ := b.svc.Store.List(context.Background(), 10)
	if len(ps) != 1 || ps[0].State != bank.AwaitingGateApproval || !ps[0].DuplicateOverride {
		t.Fatalf("%+v", ps)
	}
	// still waiting on a repeat
	if code, m = b.payDup(rcpt, "10", "dup", "true"); code != http.StatusAccepted || m["status"] != "approval_required" || b.fake.Calls != 0 {
		t.Fatalf("%d %v", code, m)
	}
	if _, err := b.srv.Approvals.Allow(context.Background(), aid, "alice"); err != nil {
		t.Fatal(err)
	}
	code, m = b.payDup(rcpt, "10", "dup", "true")
	if code != http.StatusAccepted || m["state"] != "awaiting_bank_approval" || m["duplicate_override"] != true {
		t.Fatalf("after approval: %d %v", code, m)
	}
	if len(b.fake.Reqs) != 1 || !b.fake.Reqs[0].DuplicateOverride {
		t.Fatalf("the bank did not get the flag: %+v", b.fake.Reqs)
	}
	if p := b.payment(m["payment_id"].(string)); !p.DuplicateOverride {
		t.Fatal("the flag is not stored")
	}
}

// Without the override nothing changes: below the threshold it goes straight to the bank, without the flag.
func TestBankNoOverrideIsUnchanged(t *testing.T) {
	b := newBankEnv(t)
	for i, v := range []string{"", "false"} {
		code, m := b.payDup(rcpt, "10", fmt.Sprintf("plain%d", i), v)
		if code != http.StatusAccepted || m["state"] != "awaiting_bank_approval" || m["duplicate_override"] != nil {
			t.Fatalf("override %q: %d %v", v, code, m)
		}
	}
	for _, r := range b.fake.Reqs {
		if r.DuplicateOverride {
			t.Fatal("the flag was sent without being asked for")
		}
	}
}

// One key is one payment: the same key with another override value is a 409, both ways,
// so an approval given without the override cannot be used to file with it, and the
// other way round. Nothing new reaches the bank.
func TestBankKeyConflictOnOverride(t *testing.T) {
	b := newBankEnv(t)
	// filed without the override; a later request for the same key with it is refused
	if code, _ := b.payDup(rcpt, "10", "k1", ""); code != http.StatusAccepted {
		t.Fatal(code)
	}
	if code, m := b.payDup(rcpt, "10", "k1", "true"); code != http.StatusConflict {
		t.Fatalf("override on a plain key: %d %v", code, m)
	}
	if code, _ := b.payDup(rcpt, "10", "k1", "false"); code != http.StatusOK { // false is the same as absent
		t.Fatalf("explicit false: %d", code)
	}
	// queued with the override and approved; the replay without it cannot use that approval
	_, m := b.payDup(rcpt, "10", "k2", "true")
	if _, err := b.srv.Approvals.Allow(context.Background(), m["approval_id"].(string), "alice"); err != nil {
		t.Fatal(err)
	}
	if code, m := b.payDup(rcpt, "10", "k2", ""); code != http.StatusConflict {
		t.Fatalf("approved override, replayed without it: %d %v", code, m)
	}
	if b.fake.Calls != 1 {
		t.Fatalf("bank calls %d, want only k1's", b.fake.Calls)
	}
	// the approval is still good for the request it was given for
	if code, m := b.payDup(rcpt, "10", "k2", "true"); code != http.StatusAccepted || m["state"] != "awaiting_bank_approval" {
		t.Fatalf("%d %v", code, m)
	}
}

// The audit shows the override and who approved it.
func TestBankOverrideIsAudited(t *testing.T) {
	b := newBankEnv(t)
	_, m := b.payDup(rcpt, "10", "aud", "true")
	if _, err := b.srv.Approvals.Allow(context.Background(), m["approval_id"].(string), "alice"); err != nil {
		t.Fatal(err)
	}
	_, m = b.payDup(rcpt, "10", "aud", "true")
	id := m["payment_id"].(string)
	evs, err := b.svc.Store.Events(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	withFlag, withApprover := 0, 0
	for _, e := range evs {
		if strings.Contains(e.Detail, `"duplicate_override":true`) {
			withFlag++
		}
		if strings.Contains(e.Detail, `"approved_by":"alice"`) && strings.Contains(e.Detail, `"duplicate_override":true`) {
			withApprover++
		}
	}
	if withFlag != len(evs) || withApprover == 0 {
		t.Fatalf("chain does not show the override and approver on every event (%d of %d, approver on %d): %+v", withFlag, len(evs), withApprover, evs)
	}
	// the decision rows: queued for a human because of the override, then allowed on approval
	rows, err := b.pool.Query(context.Background(), `SELECT decision, rule, reason, approval_id FROM policy_decisions WHERE kind='payment' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var sawQueue, sawAllow bool
	for rows.Next() {
		var d, rule, reason, aid string
		_ = rows.Scan(&d, &rule, &reason, &aid)
		if d == "require_approval" && rule == "duplicate_override" {
			sawQueue = true
		}
		if d == "allow" && strings.Contains(reason, "duplicate_override") && aid != "" {
			sawAllow = true
		}
	}
	if !sawQueue || !sawAllow {
		t.Fatalf("decision rows: queued for the override %v, allowed on approval %v", sawQueue, sawAllow)
	}
}

// An engine Deny stays a Deny: the override asks for a human only when the engine allowed it.
func TestBankOverrideDoesNotTurnADenyIntoAnApproval(t *testing.T) {
	b := newBankEnv(t)
	code, m := b.payDup("rcpt-not-allowed", "10", "deny", "true")
	if code != http.StatusForbidden || errCode(m) == "" || m["status"] == "approval_required" {
		t.Fatalf("%d %v", code, m)
	}
	code, m = b.payDup(rcpt, "150", "budget", "true") // over the $100 daily budget
	if code != http.StatusTooManyRequests {
		t.Fatalf("%d %v", code, m)
	}
	var n int
	_ = b.pool.QueryRow(context.Background(), `SELECT count(*) FROM approvals`).Scan(&n)
	if n != 0 || b.fake.Calls != 0 {
		t.Fatalf("%d approvals queued, %d bank calls", n, b.fake.Calls)
	}
}

// An approval whose fingerprint is not this request's gets a 422, as on every other rail.
func TestBankOverrideApprovalWithWrongFingerprintIs422(t *testing.T) {
	b := newBankEnv(t)
	_, m := b.payDup(rcpt, "10", "fp", "true")
	if _, err := b.srv.Approvals.Allow(context.Background(), m["approval_id"].(string), "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.pool.Exec(context.Background(), `UPDATE approvals SET fingerprint='not-this-request' WHERE idem_key='fp'`); err != nil {
		t.Fatal(err)
	}
	code, m := b.payDup(rcpt, "10", "fp", "true")
	if code != http.StatusUnprocessableEntity || errCode(m) != "approval_mismatch" || b.fake.Calls != 0 {
		t.Fatalf("%d %v calls %d", code, m, b.fake.Calls)
	}
}

// Many requests at once with the same key and the override: one payment, one approval, one hold.
func TestBankConcurrentSameKeyWithOverrideOnePayment(t *testing.T) {
	b := newBankEnv(t)
	const n = 8
	codes := make(chan int, n)
	for i := 0; i < n; i++ {
		go func() { c, _ := b.payDup(rcpt, "10", "same", "true"); codes <- c }()
	}
	for i := 0; i < n; i++ {
		switch c := <-codes; c {
		case http.StatusAccepted, http.StatusOK, http.StatusConflict:
		default:
			t.Fatalf("unexpected status %d", c)
		}
	}
	ps, _ := b.svc.Store.List(context.Background(), 10)
	var approvals, holds int
	_ = b.pool.QueryRow(context.Background(), `SELECT count(*) FROM approvals`).Scan(&approvals)
	_ = b.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE kind='payment'`).Scan(&holds)
	if len(ps) != 1 || approvals != 1 || holds != 1 || b.fake.Calls != 0 {
		t.Fatalf("%d payments, %d approvals, %d holds, %d bank calls", len(ps), approvals, holds, b.fake.Calls)
	}
}

// The 202 audit event carries the real rule, and the approver sees why it waits.
func TestBankOverrideAuditEventAndApprovalReason(t *testing.T) {
	b := newBankEnv(t)
	_, m := b.payDup(rcpt, "10", "ev", "true")
	first := m["request_id"]
	var status, rule string
	if err := b.pool.QueryRow(context.Background(), `SELECT status, err FROM audit_events WHERE request_id=$1`, m["request_id"]).Scan(&status, &rule); err != nil ||
		status != "approval_required" || rule != "duplicate_override" {
		t.Fatalf("audit row %q %q %v", status, rule, err)
	}
	// a repeat while it waits says the same
	_, m = b.payDup(rcpt, "10", "ev", "true")
	if err := b.pool.QueryRow(context.Background(), `SELECT status, err FROM audit_events WHERE request_id=$1`, m["request_id"]).Scan(&status, &rule); err != nil || rule != "duplicate_override" {
		t.Fatalf("repeat audit row %q %q %v", status, rule, err)
	}
	var reason string
	if err := b.pool.QueryRow(context.Background(), `SELECT reason FROM approvals WHERE idem_key='ev'`).Scan(&reason); err != nil || !strings.Contains(reason, "duplicate_override") {
		t.Fatalf("approval reason %q %v", reason, err)
	}
	// the first decision row already reads require_approval / duplicate_override, and nothing says allow before it
	rows, err := b.pool.Query(context.Background(), `SELECT decision, rule FROM policy_decisions WHERE request_id=$1 ORDER BY id`, first)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var d, r string
		_ = rows.Scan(&d, &r)
		got = append(got, d+"/"+r)
	}
	if strings.Join(got, " ") != "require_approval/duplicate_override" {
		t.Fatalf("decision rows %v, want only require_approval/duplicate_override", got)
	}
}

// The key conflict on the override has its own code.
func TestBankOverrideConflictHasItsOwnCode(t *testing.T) {
	b := newBankEnv(t)
	b.payDup(rcpt, "10", "k", "")
	if code, m := b.payDup(rcpt, "10", "k", "true"); code != http.StatusConflict || errCode(m) != "idempotency_override_conflict" {
		t.Fatalf("%d %v", code, m)
	}
	b.bothTools()
	b.payWire(rcpt, "10", "k2", wirePurpose)
	if code, m := b.pay(rcpt, "10", "k2"); code != http.StatusConflict || errCode(m) != "idempotency_method_conflict" {
		t.Fatalf("%d %v", code, m)
	}
}
