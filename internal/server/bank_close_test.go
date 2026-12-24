package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/bank"
	"github.com/ws4charlie/agent-gate/internal/money"
)

const day = 24 * time.Hour

// clock puts the bank and the budget windows on one test clock, set to start+d.
func clock(b *bankEnv, start time.Time, d time.Duration) {
	now := func() time.Time { return start.Add(d) }
	b.svc.Store.SetClock(now)
	b.svc.Charges.(*agents.Store).SetClock(now)
}

// toSettled moves request n (the nth filed with the fake bank) to a posted transaction.
func (b *bankEnv) toSettled(n int, id string) {
	b.t.Helper()
	req := fmt.Sprintf("req-%d", n)
	b.fake.SetRequest(req, bank.ReqApproved)
	b.fake.SetTxn(req, bank.TxnSent, true)
	b.poll()
	if got := b.payment(id).State; got != bank.Settled {
		b.t.Fatalf("payment %s is %s, want settled", id, got)
	}
}

func (b *bankEnv) achPay(amount, key string) string {
	b.t.Helper()
	code, m := b.pay(rcpt, amount, key)
	if code != http.StatusAccepted {
		b.t.Fatalf("%d %v", code, m)
	}
	return m["payment_id"].(string)
}

func (b *bankEnv) charge(hold string) (status string, amount money.Nanos) {
	b.t.Helper()
	var a int64
	if err := b.pool.QueryRow(context.Background(), `SELECT status, amount_nanos FROM budget_charges WHERE hold_id=$1`, hold).Scan(&status, &a); err != nil {
		b.t.Fatal(err)
	}
	return status, money.Nanos(a)
}

func (b *bankEnv) wantCharge(id, status string, amount money.Nanos) {
	b.t.Helper()
	if st, a := b.charge(b.payment(id).HoldID); st != status || a != amount {
		b.t.Fatalf("charge of %s: %s %d, want %s %d", id, st, a, status, amount)
	}
}

// windows is every budget window of the agent and the account.
func (b *bankEnv) windows() string {
	b.t.Helper()
	var s string
	if err := b.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(k || '=' || v, ' ' ORDER BY k), '') FROM (
		SELECT 'agent ' || window_key AS k, spent_nanos AS v FROM budget_windows
		UNION ALL SELECT 'account ' || window_key, spent_nanos FROM account_budget_windows) w`).Scan(&s); err != nil {
		b.t.Fatal(err)
	}
	return s
}

func (b *bankEnv) closeNotes(id string) (n int) {
	b.t.Helper()
	evs, err := b.svc.Store.Events(context.Background(), id)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, e := range evs {
		if strings.Contains(e.Detail, "budget_charge") {
			n++
		}
	}
	return n
}

func TestBankReturnInsideWindowFreesSpend(t *testing.T) {
	b := newBankEnv(t)
	start := time.Now()
	clock(b, start, 0)
	id := b.achPay("40", "k")
	b.toSettled(1, id)
	clock(b, start, 5*day-time.Minute)
	b.poll()
	b.wantCharge(id, "open", 40*usd)
	b.fake.SetTxn("req-1", bank.TxnReversed, true)
	b.poll()
	if got := b.payment(id).State; got != bank.Returned {
		t.Fatalf("state %s", got)
	}
	b.wantCharge(id, "closed", 0)
	if w := b.windows(); strings.Contains(w, fmt.Sprint(int64(40*usd))) {
		t.Fatalf("spend not freed: %s", w)
	}
}

func TestBankChargeClosesAfterReturnWindow(t *testing.T) {
	b := newBankEnv(t)
	start := time.Now()
	clock(b, start, 0)
	id := b.achPay("40", "k")
	b.toSettled(1, id)
	before := b.windows()
	b.wantCharge(id, "open", 40*usd)
	clock(b, start, 5*day-time.Second)
	b.poll()
	b.wantCharge(id, "open", 40*usd)

	clock(b, start, 5*day)
	b.poll()
	b.wantCharge(id, "closed", 40*usd)
	events := len(b.chain(id))
	b.poll()
	b.poll() // and after a restart: a new service on the same database
	fresh := &bank.Service{Store: b.svc.Store, Rail: b.fake, Ledger: b.led, Charges: b.svc.Charges}
	if _, err := fresh.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(b.chain(id)); n != events || b.closeNotes(id) != 1 {
		t.Fatalf("a later pass wrote again: %d events, was %d", n, events)
	}
	if err := b.svc.Charges.(*agents.Store).CloseCharge(context.Background(), b.payment(id).HoldID, 0); err != nil {
		t.Fatal(err)
	}
	b.wantCharge(id, "closed", 40*usd)
	if got := b.windows(); got != before {
		t.Fatalf("windows moved\n was %s\n now %s", before, got)
	}
}

// An ACH the bank has sent but never posted is still watched, so it stays open.
func TestBankSentACHStaysOpen(t *testing.T) {
	b := newBankEnv(t)
	start := time.Now()
	clock(b, start, 0)
	id := b.achPay("40", "k")
	b.fake.SetRequest("req-1", bank.ReqApproved)
	b.fake.SetTxn("req-1", bank.TxnSent, false)
	b.poll()
	clock(b, start, 30*day)
	b.poll()
	b.wantCharge(id, "open", 40*usd)
}

func TestBankChargeClosesAtSettleWithoutReturnWindow(t *testing.T) {
	for _, method := range []bank.Method{bank.MethodWire, bank.MethodRTP} {
		t.Run(string(method), func(t *testing.T) {
			b := newBankEnv(t)
			var id string
			if method == bank.MethodWire {
				b.bothTools()
				id = b.wireAtBank("20", "k")
			} else {
				b.rtpTools()
				code, m := b.payRTP("20", "k")
				if code != http.StatusAccepted {
					t.Fatalf("%d %v", code, m)
				}
				id = m["payment_id"].(string)
			}
			b.fake.SetRequest("req-1", bank.ReqApproved)
			b.fake.SetTxn("req-1", bank.TxnSent, false)
			b.poll()
			b.wantCharge(id, "open", 20*usd) // sent is not settled
			before := b.windows()

			// A crash at settle leaves neither the state nor the close.
			b.svc.FaultAfterMoney = func(to bank.State) error {
				if to == bank.Settled {
					return errors.New("crash")
				}
				return nil
			}
			b.fake.SetTxn("req-1", bank.TxnSent, true)
			b.poll()
			if got := b.payment(id).State; got != bank.Sent {
				t.Fatalf("state %s", got)
			}
			b.wantCharge(id, "open", 20*usd)

			b.svc.FaultAfterMoney = nil
			b.poll()
			if got := b.payment(id).State; got != bank.Settled {
				t.Fatalf("state %s", got)
			}
			b.wantCharge(id, "closed", 20*usd)
			b.poll()
			if b.closeNotes(id) != 0 || b.windows() != before {
				t.Fatalf("the settle did not close it all: %s", b.windows())
			}
		})
	}
}

func TestBankReDebitedChargeClosesTheSameWay(t *testing.T) {
	b := newBankEnv(t)
	start := time.Now()
	clock(b, start, 0)
	id := b.achPay("40", "k")
	old := b.payment(id).HoldID
	if _, err := b.led.Release(context.Background(), old, "test-release", "lease ran out"); err != nil {
		t.Fatal(err)
	}
	b.toSettled(1, id)
	if b.payment(id).HoldID == old {
		t.Fatal("setup: not re-debited")
	}
	clock(b, start, 6*day)
	b.poll()
	b.wantCharge(id, "closed", 40*usd)
	if st, a := b.charge(old); st != "closed" || a != 0 {
		t.Fatalf("old charge %s %d", st, a)
	}
}

func TestBankExpiryCloseIsAtomic(t *testing.T) {
	b := newBankEnv(t)
	start := time.Now()
	clock(b, start, 0)
	id := b.achPay("40", "k")
	b.toSettled(1, id)
	clock(b, start, 6*day)
	b.svc.FaultAfterMoney = func(bank.State) error { return errors.New("crash after the close") }
	b.poll()
	b.wantCharge(id, "open", 40*usd)
	if b.closeNotes(id) != 0 {
		t.Fatal("the note survived the crash")
	}
	b.svc.FaultAfterMoney = nil
	b.poll()
	b.wantCharge(id, "closed", 40*usd)
	if b.closeNotes(id) != 1 {
		t.Fatalf("notes %d", b.closeNotes(id))
	}
}

// Rows written before charges were ever closed: the next pass closes the ones
// past their window and only those.
func TestBankBackfillClosesOnlyPastWindow(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	start := time.Now()
	clock(b, start, 0)
	old := b.achPay("10", "old")
	b.toSettled(1, old)
	wire := b.wireAtBank("10", "wire")
	b.toSettled(2, wire)
	// as the old code left it
	if _, err := b.pool.Exec(context.Background(), `UPDATE budget_charges SET status='open' WHERE hold_id=$1`, b.payment(wire).HoldID); err != nil {
		t.Fatal(err)
	}
	clock(b, start, 4*day)
	young := b.achPay("10", "young")
	b.toSettled(3, young) // two days old at the pass below
	waiting := b.achPay("10", "waiting")

	clock(b, start, 6*day)
	b.poll()
	b.wantCharge(old, "closed", 10*usd)
	b.wantCharge(wire, "closed", 10*usd)
	b.wantCharge(young, "open", 10*usd)
	b.wantCharge(waiting, "open", 10*usd)
}

// ---- G11: an RTP that never posts ----

// rtpSent files an RTP, has the bank send it (not posted) and, when alarm is set,
// reports it failed after it was sent: an alarm, no state change, no refund.
func (b *bankEnv) rtpSent(amount, key string, alarm bool) string {
	b.t.Helper()
	b.rtpTools()
	code, m := b.payRTP(amount, key)
	if code != http.StatusAccepted {
		b.t.Fatalf("%d %v", code, m)
	}
	id := m["payment_id"].(string)
	b.fake.SetRequest("req-1", bank.ReqApproved)
	b.fake.SetTxn("req-1", bank.TxnSent, false)
	b.poll()
	if alarm {
		b.fake.SetTxn("req-1", bank.TxnFailed, false)
		b.poll()
		if p := b.payment(id); p.State != bank.Sent || p.Alarm != "after_sent" {
			b.t.Fatalf("setup: %s alarm %q", p.State, p.Alarm)
		}
	}
	return id
}

func TestBankDroppedRTPChargeClosesAtAmount(t *testing.T) {
	b := newBankEnv(t)
	start := time.Now()
	clock(b, start, 0)
	id := b.rtpSent("30", "k", true)
	before := b.windows()
	audit := len(b.auditStatuses(id))

	clock(b, start, 24*time.Hour-time.Second) // still polled: stays open
	b.poll()
	b.wantCharge(id, "open", 30*usd)

	clock(b, start, 24*time.Hour+time.Second)
	b.poll()
	b.wantCharge(id, "closed", 30*usd)
	if got := b.payment(id).State; got != bank.Sent {
		t.Fatalf("state %s", got)
	}
	if b.closeNotes(id) != 1 || len(b.auditStatuses(id)) != audit+1 {
		t.Fatalf("notes %d, audit %d (was %d)", b.closeNotes(id), len(b.auditStatuses(id)), audit)
	}
	var cost int64
	if err := b.pool.QueryRow(context.Background(), `SELECT cost_nanos FROM audit_events WHERE request_id=$1 ORDER BY id DESC LIMIT 1`, "bank:"+id).Scan(&cost); err != nil || cost != 0 {
		t.Fatalf("last audit row cost %d %v", cost, err)
	}
	b.poll()
	b.poll()
	if b.closeNotes(id) != 1 || b.windows() != before {
		t.Fatalf("a later pass changed something: notes %d, windows %s", b.closeNotes(id), b.windows())
	}
	b.wantCharge(id, "closed", 30*usd)
}

// A sent RTP with no alarm is still watched, however old: it can still post.
func TestBankSentRTPWithoutAlarmStaysOpen(t *testing.T) {
	b := newBankEnv(t)
	start := time.Now()
	clock(b, start, 0)
	id := b.rtpSent("30", "k", false)
	clock(b, start, 30*day)
	b.poll()
	b.wantCharge(id, "open", 30*usd)
}

// After the close the payment is not polled; if something still moves it to
// settled, nothing is closed or counted twice.
func TestBankLateSettleAfterDroppedCloseChangesNothing(t *testing.T) {
	b := newBankEnv(t)
	start := time.Now()
	clock(b, start, 0)
	id := b.rtpSent("30", "k", true)
	clock(b, start, 25*time.Hour)
	b.poll()
	b.wantCharge(id, "closed", 30*usd)
	before := b.windows()
	if _, err := b.svc.Move(context.Background(), b.payment(id), bank.Settled, "mercury", nil, bank.Change{}); err != nil {
		t.Fatal(err)
	}
	if got := b.payment(id).State; got != bank.Settled {
		t.Fatalf("state %s", got)
	}
	b.wantCharge(id, "closed", 30*usd)
	b.poll()
	if b.windows() != before || b.closeNotes(id) != 1 {
		t.Fatalf("windows %s notes %d", b.windows(), b.closeNotes(id))
	}
	// and a close at 0 after all of it is still a no-op
	if err := b.svc.Charges.(*agents.Store).CloseCharge(context.Background(), b.payment(id).HoldID, 0); err != nil {
		t.Fatal(err)
	}
	b.wantCharge(id, "closed", 30*usd)
}

func TestBankDroppedRTPCloseIsAtomic(t *testing.T) {
	b := newBankEnv(t)
	start := time.Now()
	clock(b, start, 0)
	id := b.rtpSent("30", "k", true)
	clock(b, start, 25*time.Hour)
	b.svc.FaultAfterMoney = func(bank.State) error { return errors.New("crash after the close") }
	b.poll()
	b.wantCharge(id, "open", 30*usd)
	if b.closeNotes(id) != 0 {
		t.Fatal("the note survived the crash")
	}
	b.svc.FaultAfterMoney = nil
	b.poll()
	b.wantCharge(id, "closed", 30*usd)
	if b.closeNotes(id) != 1 {
		t.Fatalf("notes %d", b.closeNotes(id))
	}
}
