package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/bank"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/server"
)

// rtpTools lets the agent pay by ACH and by real-time payment.
func (b *bankEnv) rtpTools() {
	b.setScope(func(sc *policy.Scope) {
		sc.Tools, sc.Payees = []string{server.BankTool, bank.MethodRTP.Tool()}, []string{rcpt}
		sc.DailyBudget, sc.ApprovalThreshold = policy.Limit(100*usd), policy.Limit(50*usd)
	})
}

func (b *bankEnv) payRTP(amount, idem string) (int, map[string]any) {
	b.t.Helper()
	return b.payRaw(fmt.Sprintf(`{"recipient_id":%q,"amount_usd":%q,"idempotency_key":%q,"memo":"invoice 7","method":"rtp"}`, rcpt, amount, idem))
}

// onlyPayment is the one payment of the test, by its idempotency key.
func (b *bankEnv) byKey(idem string) bank.Payment {
	b.t.Helper()
	ps, err := b.svc.Store.List(context.Background(), 50)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, p := range ps {
		if p.IdemKey == idem {
			return p
		}
	}
	b.t.Fatalf("no payment with key %q", idem)
	return bank.Payment{}
}

func (b *bankEnv) allReqsAreRTP() {
	b.t.Helper()
	for i, r := range b.fake.Reqs {
		if r.Method != bank.MethodRTP {
			b.t.Fatalf("request %d went to the bank as %q: an RTP payment must never change method", i, r.Method)
		}
	}
}

func TestRTPIsDecidedAsItsOwnMethod(t *testing.T) {
	b := newBankEnv(t) // scope: mercury/ach only
	if code, m := b.payRTP("5", "r1"); code != http.StatusForbidden || b.fake.Calls != 0 {
		t.Fatalf("rtp with only mercury/ach: %d %v calls %d", code, m, b.fake.Calls)
	}
	b.rtpTools()
	code, m := b.payRTP("5", "r2")
	if code != http.StatusAccepted || m["method"] != "rtp" || m["state"] != "awaiting_bank_approval" {
		t.Fatalf("%d %v", code, m)
	}
	if r := b.fake.Reqs[0]; r.Method != bank.MethodRTP || !r.Purpose.IsZero() {
		t.Fatalf("filed %+v", r)
	}
	// RTP takes no purpose
	if code, _ := b.payRaw(fmt.Sprintf(`{"recipient_id":%q,"amount_usd":"5","idempotency_key":"r3","method":"rtp","purpose":%s}`, rcpt, wirePurpose)); code != http.StatusBadRequest {
		t.Fatalf("purpose on rtp: %d", code)
	}
}

// An account that cannot send RTP refuses it up front: 403 rtp_not_eligible, nothing held,
// no payment, the bank is not called. ACH is unaffected.
func TestRTPNotEligibleIsRefusedBeforeAnythingHappens(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.NoRTP = true
	code, m := b.payRTP("5", "r1")
	if code != http.StatusForbidden || errCode(m) != "rtp_not_eligible" {
		t.Fatalf("%d %v", code, m)
	}
	ps, _ := b.svc.Store.List(context.Background(), 10)
	if len(ps) != 0 || b.fake.Calls != 0 || b.balance().Held != 0 {
		t.Fatalf("%d payments, %d bank calls, held %v", len(ps), b.fake.Calls, b.balance().Held)
	}
	if code, _ = b.pay(rcpt, "5", "a1"); code != http.StatusAccepted {
		t.Fatalf("ach: %d", code)
	}
}

// A timeout after the bank has the request: Gate looks the request up, finds it, and carries on
// from there. Nothing is sent again.
func TestRTPTimeoutThenLookupFindsTheRequest(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.LoseAnswers = 1
	code, m := b.payRTP("20", "t1")
	if code != http.StatusAccepted {
		t.Fatalf("%d %v", code, m)
	}
	p := b.byKey("t1")
	if p.State != bank.AwaitingBankApproval || !p.SubmitUnconfirmed || p.RequestID != "" || b.balance().Held != 20*usd {
		t.Fatalf("while unknown: %+v held %v", p, b.balance().Held)
	}
	b.poll()
	p = b.byKey("t1")
	if p.RequestID != "req-1" || p.SubmitUnconfirmed || b.fake.Finds != 1 || b.fake.Calls != 1 || b.fake.Sent != 1 {
		t.Fatalf("after the lookup: %+v finds %d calls %d sent %d", p, b.fake.Finds, b.fake.Calls, b.fake.Sent)
	}
	b.allReqsAreRTP()
	// and it goes on from there
	b.fake.SetRequest("req-1", bank.ReqApproved)
	b.fake.SetTxn("req-1", bank.TxnSent, false)
	b.poll()
	if got := b.byKey("t1").State; got != bank.Sent {
		t.Fatalf("state %s", got)
	}
}

// The lookup finds nothing: the request is sent again under the same key, never a new one.
func TestRTPTimeoutLookupFindsNothingResendsUnderTheSameKey(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.SendErr = context.DeadlineExceeded
	if code, m := b.payRTP("20", "t2"); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, m)
	}
	if p := b.byKey("t2"); !p.SubmitUnconfirmed || b.fake.Sent != 0 {
		t.Fatalf("%+v sent %d", p, b.fake.Sent)
	}
	b.fake.SendErr = nil
	b.poll()
	p := b.byKey("t2")
	if b.fake.Finds != 1 || b.fake.Calls != 2 || b.fake.Sent != 1 || p.RequestID != "req-1" || p.SubmitUnconfirmed {
		t.Fatalf("%+v finds %d calls %d sent %d", p, b.fake.Finds, b.fake.Calls, b.fake.Sent)
	}
	if b.fake.Reqs[0].IdempotencyKey == "" || b.fake.Reqs[0].IdempotencyKey != b.fake.Reqs[1].IdempotencyKey || b.fake.Reqs[1].IdempotencyKey != "ag-"+p.ID {
		t.Fatalf("keys %q %q", b.fake.Reqs[0].IdempotencyKey, b.fake.Reqs[1].IdempotencyKey)
	}
	b.allReqsAreRTP()
}

// The lookup fails too: the payment stays held and unconfirmed, nothing is sent, and it is tried again later.
func TestRTPLookupFailsStaysHeldAndRetries(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.LoseAnswers = 1
	b.payRTP("20", "t3")
	b.fake.FindErr = errors.New("bank unreachable")
	for i := 0; i < 3; i++ {
		b.poll()
	}
	p := b.byKey("t3")
	if p.State != bank.AwaitingBankApproval || !p.SubmitUnconfirmed || p.RequestID != "" || b.balance().Held != 20*usd {
		t.Fatalf("%+v held %v", p, b.balance().Held)
	}
	if b.fake.Calls != 1 || b.fake.Finds != 3 {
		t.Fatalf("calls %d (want 1: no new request), finds %d (want 3: tried each pass)", b.fake.Calls, b.fake.Finds)
	}
	b.fake.FindErr = nil
	b.poll()
	if p = b.byKey("t3"); p.RequestID != "req-1" || p.SubmitUnconfirmed || b.fake.Calls != 1 {
		t.Fatalf("after the bank is back: %+v calls %d", p, b.fake.Calls)
	}
}

// Whatever the ambiguous error, the method never changes and no other method is tried.
func TestRTPAmbiguousErrorsNeverChangeTheMethod(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	errs := []error{context.DeadlineExceeded, errors.New("http 503"), errors.New("connection reset by peer"), context.Canceled}
	for i, e := range errs {
		b.fake.SendErr = e
		if code, m := b.payRTP("5", fmt.Sprintf("amb%d", i)); code != http.StatusAccepted {
			t.Fatalf("%v: %d %v", e, code, m)
		}
	}
	b.fake.SendErr = nil
	for i := 0; i < 3; i++ {
		b.poll()
	}
	b.allReqsAreRTP()
	for i := range errs {
		if p := b.byKey(fmt.Sprintf("amb%d", i)); p.Method != bank.MethodRTP || p.RequestID == "" || p.SubmitUnconfirmed {
			t.Fatalf("%+v", p)
		}
	}
}

// A clear refusal by the bank (a 4xx: the recipient's bank may not take RTP) ends the payment failed with an RTP rule.
func TestRTPRefusedByTheBank(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.SendErr = fmt.Errorf("%w: http 400", bank.ErrRejected)
	code, m := b.payRTP("5", "rej")
	if code != http.StatusBadGateway || errCode(m) != "bank_refused" {
		t.Fatalf("%d %v", code, m)
	}
	if p := b.byKey("rej"); p.State != bank.Failed || p.Rule != "rtp_refused" || b.balance().Held != 0 {
		t.Fatalf("%+v", p)
	}
	b.noActiveHolds()
}

// The strictest reading: final once sent. A failure before sent is failed. A bad status after
// sent is an alarm, once, and the money is not refunded. simulate-return is refused.
func TestRTPStates(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	ctx := context.Background()

	// failed before sent
	_, m := b.payRTP("10", "f")
	b.fake.SetRequest("req-1", bank.ReqApproved)
	b.fake.SetTxn("req-1", bank.TxnFailed, false)
	b.poll()
	if p := b.payment(m["payment_id"].(string)); p.State != bank.Failed || b.balance().Held != 0 || b.balance().Balance != 1000*usd {
		t.Fatalf("failed before sent: %+v %+v", p, b.balance())
	}

	// reversed after sent: an alarm, not a refund
	_, m = b.payRTP("30", "r")
	id := m["payment_id"].(string)
	b.fake.SetRequest("req-2", bank.ReqApproved)
	b.fake.SetTxn("req-2", bank.TxnSent, false)
	b.poll()
	if b.payment(id).State != bank.Sent || b.balance().Balance != 970*usd {
		t.Fatalf("sent: %s %+v", b.payment(id).State, b.balance())
	}
	b.fake.SetTxn("req-2", bank.TxnReversed, false)
	b.poll()
	b.poll()
	p := b.payment(id)
	if p.State != bank.Sent || p.Rule != "rtp_alarm" || b.balance().Balance != 970*usd {
		t.Fatalf("after a reversal: %s rule %q balance %+v (no state change, no refund)", p.State, p.Rule, b.balance())
	}
	evs, _ := b.svc.Store.Events(ctx, id)
	alarms := 0
	for _, e := range evs {
		if strings.Contains(e.Detail, `"alarm":"rtp_after_sent"`) {
			alarms++
		}
	}
	if alarms != 1 {
		t.Fatalf("%d alarm events, want exactly 1 however often it is polled", alarms)
	}
	if st := b.auditStatuses(id); st[len(st)-1] != "bank_alarm" {
		t.Fatalf("audit %v", st)
	}
	if _, err := b.svc.Return(ctx, id, "R01", "simulated-return"); err == nil || !strings.Contains(err.Error(), "no return window") {
		t.Fatalf("simulate-return: %v", err)
	}

	// settled is the end: not watched
	_, m = b.payRTP("10", "s")
	sid := m["payment_id"].(string)
	b.fake.SetRequest("req-3", bank.ReqApproved)
	b.fake.SetTxn("req-3", bank.TxnSent, true)
	b.poll()
	if b.payment(sid).State != bank.Settled {
		t.Fatalf("%s", b.payment(sid).State)
	}
	open, _ := b.svc.Store.Open(ctx)
	for _, o := range open {
		if o.ID == sid {
			t.Fatal("a settled RTP is still watched")
		}
	}
}

// Stand-in so the test file does not depend on time in a way that matters.
var _ = time.Second
