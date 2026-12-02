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
