package server_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/bank"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/server"
)

const wirePurpose = `{"category":"vendor","additional_info":"Acme Supplies"}`

// payRaw posts a bank payment body as the test agent.
func (b *bankEnv) payRaw(body string) (int, map[string]any) {
	b.t.Helper()
	resp, raw := b.do("/v1/bank/payments", body, nil)
	return resp.StatusCode, jsonBody(b.t, raw)
}

func (b *bankEnv) payWire(recipient, amount, idem, purpose string) (int, map[string]any) {
	b.t.Helper()
	p := ""
	if purpose != "" {
		p = `,"purpose":` + purpose
	}
	return b.payRaw(fmt.Sprintf(`{"recipient_id":%q,"amount_usd":%q,"idempotency_key":%q,"memo":"invoice 7","method":"wire"%s}`, recipient, amount, idem, p))
}

// bothTools lets the agent pay by ACH and by wire.
func (b *bankEnv) bothTools() {
	b.setScope(func(sc *policy.Scope) {
		sc.Tools, sc.Payees = []string{server.BankTool, bank.MethodWire.Tool()}, []string{rcpt}
		sc.DailyBudget, sc.ApprovalThreshold = policy.Limit(100*usd), policy.Limit(50*usd)
	})
}

func TestBankMethodAndPurposeValidation(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	pre := func(extra string) string {
		return fmt.Sprintf(`{"recipient_id":%q,"amount_usd":"5","idempotency_key":"v%d",%s}`, rcpt, time.Now().UnixNano(), extra)
	}
	for name, body := range map[string]string{
		"unknown method":               pre(`"method":"check"`),
		"another unknown":              pre(`"method":"carrier-pigeon"`),
		"wire without purpose":         pre(`"method":"wire"`),
		"wire with empty purpose":      pre(`"method":"wire","purpose":{}`),
		"wire with a bad category":     pre(`"method":"wire","purpose":{"category":"bribe"}`),
		"vendor without a name":        pre(`"method":"wire","purpose":{"category":"vendor"}`),
		"info on a category with none": pre(`"method":"wire","purpose":{"category":"employee","additional_info":"x"}`),
		"purpose on an ACH":            pre(`"method":"ach","purpose":` + wirePurpose),
		"purpose with no method":       pre(`"purpose":` + wirePurpose),
	} {
		if code, m := b.payRaw(body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %v", name, code, m)
		}
	}
	if b.fake.Calls != 0 {
		t.Fatalf("a bad request reached the bank: %d calls", b.fake.Calls)
	}
	// no method is ACH, exactly as before
	if code, m := b.pay(rcpt, "5", "plain"); code != http.StatusAccepted || m["method"] != "ach" {
		t.Fatalf("%d %v", code, m)
	}
	if code, m := b.payRaw(fmt.Sprintf(`{"recipient_id":%q,"amount_usd":"5","idempotency_key":"explicit","method":"ach"}`, rcpt)); code != http.StatusAccepted || m["method"] != "ach" {
		t.Fatalf("%d %v", code, m)
	}
	if got := b.fake.Reqs[0]; got.Method != bank.MethodACH && got.Method != "" || !got.Purpose.IsZero() {
		t.Fatalf("ACH request carries %+v", got)
	}
}

func TestBankWireIsFiledWithMethodAndPurpose(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	code, m := b.payWire(rcpt, "12.34", "w1", wirePurpose)
	if code != http.StatusAccepted || m["state"] != "awaiting_bank_approval" || m["method"] != "wire" {
		t.Fatalf("%d %v", code, m)
	}
	id := m["payment_id"].(string)
	if len(b.fake.Reqs) != 1 {
		t.Fatalf("calls %d", len(b.fake.Reqs))
	}
	r := b.fake.Reqs[0]
	if r.Method != bank.MethodWire || r.Purpose.Category != "vendor" || r.Purpose.AdditionalInfo != "Acme Supplies" || r.Cents != 1234 {
		t.Fatalf("filed %+v", r)
	}
	p := b.payment(id)
	if p.Method != bank.MethodWire || p.Purpose.Category != "vendor" {
		t.Fatalf("row %+v", p)
	}
	var tool string
	if err := b.pool.QueryRow(context.Background(), `SELECT model FROM audit_events WHERE request_id=$1 ORDER BY id LIMIT 1`, "bank:"+id).Scan(&tool); err != nil || tool != "mercury/wire" {
		t.Fatalf("audit tool %q %v", tool, err)
	}
	var subject string
	if err := b.pool.QueryRow(context.Background(), `SELECT subject FROM policy_decisions WHERE kind='payment' ORDER BY id DESC LIMIT 1`).Scan(&subject); err != nil || subject != "mercury/wire" {
		t.Fatalf("decision subject %q %v", subject, err)
	}
}

// The decision is per method: a wire is refused when the agent may use only
// mercury/ach, and an ACH when it may use only mercury/wire.
func TestBankDecisionIsPerMethod(t *testing.T) {
	b := newBankEnv(t) // scope: mercury/ach only
	code, m := b.payWire(rcpt, "5", "w1", wirePurpose)
	if code != http.StatusForbidden || b.fake.Calls != 0 {
		t.Fatalf("wire with only mercury/ach: %d %v calls %d", code, m, b.fake.Calls)
	}
	b.setScope(func(sc *policy.Scope) {
		sc.Tools, sc.Payees = []string{bank.MethodWire.Tool()}, []string{rcpt}
	})
	if code, _ = b.pay(rcpt, "5", "a1"); code != http.StatusForbidden || b.fake.Calls != 0 {
		t.Fatalf("ach with only mercury/wire: %d calls %d", code, b.fake.Calls)
	}
	if code, m = b.payWire(rcpt, "5", "w2", wirePurpose); code != http.StatusAccepted {
		t.Fatalf("wire with mercury/wire: %d %v", code, m)
	}
}

// With the registry check on, mercury/wire needs its own approved entry.
func TestBankWireNeedsItsOwnRegistryEntry(t *testing.T) {
	b := newBankEnvWith(t, func(s *server.Server) { registryOn(t, s) })
	b.bothTools()
	b.setRegistry("tool", server.BankTool, "approved") // ACH approved, wire not
	if code, m := b.payWire(rcpt, "5", "w1", wirePurpose); code != http.StatusForbidden || errCode(m) != policy.RuleRegistryUnapproved || b.fake.Calls != 0 {
		t.Fatalf("wire without an entry: %d %v calls %d", code, m, b.fake.Calls)
	}
	if code, m := b.pay(rcpt, "5", "a1"); code != http.StatusAccepted {
		t.Fatalf("ach still works: %d %v", code, m)
	}
	b.setRegistry("tool", bank.MethodWire.Tool(), "approved")
	if code, m := b.payWire(rcpt, "5", "w2", wirePurpose); code != http.StatusAccepted {
		t.Fatalf("wire with an entry: %d %v", code, m)
	}
}

// The payee allowlist, the budget and the approval threshold apply to a wire as to an ACH.
func TestBankWireAllowlistBudgetAndApproval(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	if code, m := b.payWire("rcpt-other", "5", "w1", wirePurpose); code != http.StatusForbidden {
		t.Fatalf("payee not on the allowlist: %d %v", code, m)
	}
	if code, m := b.payWire(rcpt, "150", "w2", wirePurpose); code != http.StatusTooManyRequests {
		t.Fatalf("over the daily budget: %d %v", code, m)
	}
	code, m := b.payWire(rcpt, "60", "w3", wirePurpose) // above the $50 threshold
	if code != http.StatusAccepted || m["status"] != "approval_required" {
		t.Fatalf("over the threshold: %d %v", code, m)
	}
	if b.fake.Calls != 0 {
		t.Fatalf("nothing may reach the bank before a Gate human approves: %d", b.fake.Calls)
	}
}

// One key is one payment: the same key for another method or purpose is a 409.
func TestBankSameKeyOtherMethodOrPurposeConflicts(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	code, m := b.payWire(rcpt, "10", "k", wirePurpose)
	if code != http.StatusAccepted {
		t.Fatalf("%d %v", code, m)
	}
	id := m["payment_id"].(string)
	if code, m = b.pay(rcpt, "10", "k"); code != http.StatusConflict || m["error"] == nil {
		t.Fatalf("ach on a wire key: %d %v", code, m)
	}
	if code, _ = b.payWire(rcpt, "10", "k", `{"category":"vendor","additional_info":"Other Co"}`); code != http.StatusConflict {
		t.Fatalf("other purpose: %d", code)
	}
	if code, _ = b.payWire(rcpt, "10", "k", `{"category":"other","additional_info":"x"}`); code != http.StatusConflict {
		t.Fatalf("other category: %d", code)
	}
	// and the other way round
	if code, _ = b.pay(rcpt, "10", "k2"); code != http.StatusAccepted {
		t.Fatal(code)
	}
	if code, _ = b.payWire(rcpt, "10", "k2", wirePurpose); code != http.StatusConflict {
		t.Fatalf("wire on an ach key: %d", code)
	}
	// the same wire again is the stored answer
	if code, m = b.payWire(rcpt, "10", "k", wirePurpose); code != http.StatusOK || m["idempotent_replay"] != true || m["payment_id"] != id {
		t.Fatalf("replay %d %v", code, m)
	}
	if b.fake.Sent != 2 || b.fake.Calls != 2 {
		t.Fatalf("payments at the bank: sent %d calls %d, want 2", b.fake.Sent, b.fake.Calls)
	}
}

func (b *bankEnv) wireAtBank(amount, key string) string {
	b.t.Helper()
	code, m := b.payWire(rcpt, amount, key, wirePurpose)
	if code != http.StatusAccepted {
		b.t.Fatalf("%d %v", code, m)
	}
	return m["payment_id"].(string)
}

func TestBankWireStateMapping(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()

	// the good path ends settled, and a settled wire is not watched
	id := b.wireAtBank("20", "ok")
	b.fake.SetRequest("req-1", bank.ReqApproved)
	b.fake.SetTxn("req-1", bank.TxnSent, false)
	b.poll()
	b.fake.SetTxn("req-1", bank.TxnSent, true)
	b.poll()
	if b.payment(id).State != bank.Settled || b.balance().Balance != 980*usd {
		t.Fatalf("state %s balance %+v", b.payment(id).State, b.balance())
	}
	open := func() map[string]bool {
		ps, err := b.svc.Store.Open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, p := range ps {
			m[p.ID] = true
		}
		return m
	}
	if open()[id] {
		t.Fatal("a settled wire is still watched")
	}
	b.fake.SetTxn("req-1", bank.TxnReversed, true) // a late status after settled moves nothing
	b.poll()
	if b.payment(id).State != bank.Settled || b.balance().Balance != 980*usd {
		t.Fatalf("a settled wire moved: %s", b.payment(id).State)
	}

	// a failed wire (before it was sent) is failed, and the hold is freed
	fid := b.wireAtBank("30", "failed")
	b.fake.SetRequest("req-2", bank.ReqApproved)
	b.fake.SetTxn("req-2", bank.TxnFailed, false)
	b.poll()
	if b.payment(fid).State != bank.Failed || b.balance().Held != 0 || b.balance().Balance != 980*usd {
		t.Fatalf("failed wire: %s %+v", b.payment(fid).State, b.balance())
	}

	// a reversed wire after it was sent is a return: the money comes back, as a wire reversal
	rid := b.wireAtBank("40", "reversed")
	b.fake.SetRequest("req-3", bank.ReqApproved)
	b.fake.SetTxn("req-3", bank.TxnSent, false)
	b.poll()
	if b.payment(rid).State != bank.Sent || b.balance().Balance != 940*usd {
		t.Fatalf("sent wire: %s %+v", b.payment(rid).State, b.balance())
	}
	b.fake.SetTxn("req-3", bank.TxnReversed, false)
	b.poll()
	if b.payment(rid).State != bank.Returned || b.balance().Balance != 980*usd {
		t.Fatalf("reversed wire: %s %+v", b.payment(rid).State, b.balance())
	}
	var memo string
	if err := b.pool.QueryRow(context.Background(), `SELECT memo FROM ledger_entries WHERE idem_key=$1`, "bank-return:"+rid).Scan(&memo); err != nil || !strings.HasPrefix(memo, "WIRE return") {
		t.Fatalf("refund memo %q %v", memo, err)
	}

	// a rejected request is failed
	jid := b.wireAtBank("5", "rejected")
	b.fake.SetRequest("req-4", bank.ReqRejected)
	b.poll()
	if b.payment(jid).State != bank.Failed {
		t.Fatalf("rejected: %s", b.payment(jid).State)
	}
}

// An ACH that settled is still watched for its return window; a wire is not.
func TestBankReturnWatchIsPerMethod(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	wid := b.wireAtBank("10", "w")
	_, m := b.pay(rcpt, "10", "a")
	aid := m["payment_id"].(string)
	for _, r := range []string{"req-1", "req-2"} {
		b.fake.SetRequest(r, bank.ReqApproved)
		b.fake.SetTxn(r, bank.TxnSent, true)
	}
	b.poll()
	if b.payment(wid).State != bank.Settled || b.payment(aid).State != bank.Settled {
		t.Fatalf("%s %s", b.payment(wid).State, b.payment(aid).State)
	}
	ps, _ := b.svc.Store.Open(context.Background())
	got := map[string]bool{}
	for _, p := range ps {
		got[p.ID] = true
	}
	if got[wid] || !got[aid] {
		t.Fatalf("open: wire %v, ach %v (want false, true)", got[wid], got[aid])
	}
	// six days later the ACH is out of its window too
	st := bank.NewStore(b.pool)
	st.SetClock(func() time.Time { return time.Now().Add(6 * 24 * time.Hour) })
	if ps, _ = st.Open(context.Background()); len(ps) != 0 {
		t.Fatalf("after the window: %d open", len(ps))
	}
}

// simulate-return is for ACH. A wire is refused, with a message that says why.
func TestBankSimulatedReturnRefusedForWire(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	id := b.wireAtBank("10", "w")
	b.fake.SetRequest("req-1", bank.ReqApproved)
	b.fake.SetTxn("req-1", bank.TxnSent, true)
	b.poll()
	_, err := b.svc.Return(context.Background(), id, "R01", "simulated-return")
	if err == nil || !strings.Contains(err.Error(), "no return window") {
		t.Fatalf("err %v", err)
	}
	if b.payment(id).State != bank.Settled || b.balance().Balance != 990*usd {
		t.Fatalf("the refused return moved the payment: %s %+v", b.payment(id).State, b.balance())
	}
}

// A 4xx from Mercury on filing (what a duplicate refusal is) ends a wire as
// failed with the rule bank_refused, frees the hold, and is not retried.
func TestBankWireRefusedByBankOnFiling(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	b.fake.SendErr = fmt.Errorf("%w: http 400", bank.ErrRejected)
	code, m := b.payWire(rcpt, "10", "w1", wirePurpose)
	if code != http.StatusBadGateway || errCode(m) != "bank_refused" {
		t.Fatalf("%d %v", code, m)
	}
	ps, _ := b.svc.Store.List(context.Background(), 10)
	if len(ps) != 1 || ps[0].State != bank.Failed || ps[0].Rule != "bank_refused" || ps[0].Method != bank.MethodWire {
		t.Fatalf("%+v", ps)
	}
	b.poll()
	if b.fake.Calls != 1 || b.balance().Held != 0 {
		t.Fatalf("calls %d held %v", b.fake.Calls, b.balance().Held)
	}
	b.noActiveHolds()
}
