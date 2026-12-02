package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/bank"
)

func (b *bankEnv) events(id string) []bank.Event {
	b.t.Helper()
	evs, err := b.svc.Store.Events(context.Background(), id)
	if err != nil {
		b.t.Fatal(err)
	}
	return evs
}

func (b *bankEnv) countEvents(id, contains string) int {
	n := 0
	for _, e := range b.events(id) {
		if strings.Contains(e.Detail, contains) {
			n++
		}
	}
	return n
}

// P1-1: every request is tagged with its idempotency key in the external memo.
func TestRTPRequestCarriesItsTag(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.payRTP("5", "tag")
	b.pay(rcpt, "5", "plain")
	p := b.byKey("tag")
	if got := b.fake.Reqs[0].ExternalMemo; got != "ag-"+p.ID || got != b.fake.Reqs[0].IdempotencyKey {
		t.Fatalf("external memo %q, want the idempotency key ag-%s", got, p.ID)
	}
	if b.fake.Reqs[1].ExternalMemo != "ag-"+b.byKey("plain").ID {
		t.Fatalf("an ACH request carries %q: every method is tagged now", b.fake.Reqs[1].ExternalMemo)
	}
}

// P1-1: a look-alike request with no tag is never adopted. The payment stays held, nothing is
// sent, and an alarm is raised for a person.
func TestRTPLookupNeverAdoptsAnUntaggedLookAlike(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.SendErr = context.DeadlineExceeded
	b.payRTP("20", "stranger")
	b.fake.SendErr = nil
	b.fake.Strangers = []bank.Request{{ID: "someone-elses", Status: bank.ReqPending}}
	b.poll()
	b.poll()
	p := b.byKey("stranger")
	if p.RequestID != "" || p.State != bank.AwaitingBankApproval || !p.SubmitUnconfirmed || p.Alarm != "unmatched_candidate" || b.balance().Held != 20*usd {
		t.Fatalf("%+v held %v", p, b.balance().Held)
	}
	if b.fake.Calls != 1 || b.fake.Sent != 0 {
		t.Fatalf("a request was sent while a look-alike was unexplained: calls %d", b.fake.Calls)
	}
	if n := b.countEvents(p.ID, `"alarm":"unmatched_candidate"`); n != 1 {
		t.Fatalf("%d alarm events, want 1", n)
	}
	if st := b.auditStatuses(p.ID); st[len(st)-1] != "bank_alarm" {
		t.Fatalf("audit %v", st)
	}
}

// P1-1: two tagged matches are an error, not a pick: held, alarm, nothing sent.
func TestRTPLookupWithTwoMatchesHoldsAndAlarms(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.LoseAnswers = 1
	b.payRTP("20", "two")
	b.fake.FindErr = bank.ErrAmbiguousLookup
	b.poll()
	b.poll()
	p := b.byKey("two")
	if p.RequestID != "" || !p.SubmitUnconfirmed || p.Alarm != "ambiguous_lookup" || b.fake.Calls != 1 || b.balance().Held != 20*usd {
		t.Fatalf("%+v calls %d", p, b.fake.Calls)
	}
}

// P1-1: two payments can never own the same bank request.
func TestBankRequestIsOwnedByOnePayment(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	_, m1 := b.payRTP("5", "o1")
	_, m2 := b.payRTP("6", "o2")
	ctx := context.Background()
	rid := b.payment(m1["payment_id"].(string)).RequestID
	if rid == "" {
		t.Fatal("no request id")
	}
	if _, err := b.svc.Store.Note(ctx, m2["payment_id"].(string), "test", nil, bank.Change{RequestID: rid}); err == nil {
		t.Fatal("a second payment took the first one's bank request")
	}
}

// P1-1: an unconfirmed payment older than 15 minutes raises the alarm, once.
func TestRTPUnconfirmedForTooLongAlarmsOnce(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.LoseAnswers = 1
	b.payRTP("20", "slow")
	b.fake.FindErr = errors.New("bank unreachable")
	b.poll()
	if p := b.byKey("slow"); p.Alarm != "" {
		t.Fatalf("alarm raised at once: %q", p.Alarm)
	}
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(20 * time.Minute) })
	b.poll()
	b.poll()
	p := b.byKey("slow")
	if p.Alarm != "unconfirmed_timeout" || !p.SubmitUnconfirmed || b.balance().Held != 20*usd {
		t.Fatalf("%+v", p)
	}
	if n := b.countEvents(p.ID, `"alarm":"unconfirmed_timeout"`); n != 1 {
		t.Fatalf("%d alarm events, want 1", n)
	}
}

// P1-2: the mark is committed before the request is sent. A crash right after it leaves an
// unconfirmed payment; the poller then looks first, and only then sends, with the same key.
func TestRTPCrashAfterMarkBeforeSend(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.svc.FaultAfterMark = func() error { return errors.New("crash") }
	if code, m := b.payRTP("20", "c1"); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, m)
	}
	p := b.byKey("c1")
	if !p.SubmitUnconfirmed || p.RequestID != "" || b.fake.Calls != 0 || b.balance().Held != 20*usd {
		t.Fatalf("after the crash: %+v calls %d", p, b.fake.Calls)
	}
	b.svc.FaultAfterMark = nil
	b.poll()
	p = b.byKey("c1")
	if b.fake.Finds != 1 || b.fake.Calls != 1 || p.RequestID != "req-1" || p.SubmitUnconfirmed || b.fake.Reqs[0].IdempotencyKey != "ag-"+p.ID {
		t.Fatalf("%+v finds %d calls %d", p, b.fake.Finds, b.fake.Calls)
	}
}

// P1-2: a crash after the bank took the request but before Gate wrote it down: the payment
// is unconfirmed, and the poller finds the request by its tag and adopts it. Nothing is resent.
func TestRTPCrashAfterSendBeforeRecord(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.svc.FaultAfterSend = func() error { return errors.New("crash") }
	b.payRTP("20", "c2")
	p := b.byKey("c2")
	if !p.SubmitUnconfirmed || p.RequestID != "" || b.fake.Sent != 1 {
		t.Fatalf("after the crash: %+v sent %d", p, b.fake.Sent)
	}
	b.svc.FaultAfterSend = nil
	b.poll()
	p = b.byKey("c2")
	if p.RequestID != "req-1" || p.SubmitUnconfirmed || b.fake.Calls != 1 || b.fake.Sent != 1 {
		t.Fatalf("%+v calls %d sent %d", p, b.fake.Calls, b.fake.Sent)
	}
}

// P1-2: the request handler and the poller cannot both send.
func TestRTPHandlerAndPollerNeverBothSend(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.Delay = 400 * time.Millisecond
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); b.payRTP("20", "race") }()
	time.Sleep(150 * time.Millisecond) // the handler is inside RequestSend
	b.poll()
	wg.Wait()
	if b.fake.Calls != 1 || b.fake.Sent != 1 {
		t.Fatalf("calls %d sent %d: the poller sent while the handler was sending", b.fake.Calls, b.fake.Sent)
	}
	if p := b.byKey("race"); p.RequestID == "" || p.SubmitUnconfirmed {
		t.Fatalf("%+v", p)
	}
}

// P1-3: a lost answer, then a 4xx on the resend: the first request may be at the bank, so the
// payment is not failed. It stays held and an alarm is raised.
func TestRTPLostAnswerThenRefusalIsNotAFailure(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.SendErr = context.DeadlineExceeded
	b.payRTP("20", "l4")
	b.fake.SendErr = fmt.Errorf("%w: http 400", bank.ErrRejected)
	b.poll()
	b.poll()
	p := b.byKey("l4")
	if p.State != bank.AwaitingBankApproval || !p.SubmitUnconfirmed || p.Alarm != "rejected_after_unclear" || b.balance().Held != 20*usd {
		t.Fatalf("%+v held %v", p, b.balance().Held)
	}
	if n := b.countEvents(p.ID, `"alarm":"rejected_after_unclear"`); n != 1 {
		t.Fatalf("%d alarm events", n)
	}
}

// P1-4: a settled RTP is still watched for 24 hours, for the alarm only.
func TestRTPSettledIsWatchedForAnAlarm(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	_, m := b.payRTP("30", "s")
	id := m["payment_id"].(string)
	b.fake.SetRequest("req-1", bank.ReqApproved)
	b.fake.SetTxn("req-1", bank.TxnSent, true)
	b.poll()
	if b.payment(id).State != bank.Settled {
		t.Fatalf("%s", b.payment(id).State)
	}
	open := func() bool {
		ps, _ := b.svc.Store.Open(context.Background())
		for _, p := range ps {
			if p.ID == id {
				return true
			}
		}
		return false
	}
	if !open() {
		t.Fatal("a settled RTP is not watched for the alarm window")
	}
	b.fake.SetTxn("req-1", bank.TxnReversed, true)
	b.poll()
	p := b.payment(id)
	if p.State != bank.Settled || p.Alarm != "after_sent" || b.balance().Balance != 970*usd {
		t.Fatalf("%s alarm %q balance %+v: an alarm, no state change, no refund", p.State, p.Alarm, b.balance())
	}
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(25 * time.Hour) })
	if open() {
		t.Fatal("still watched after the alarm window")
	}
}

// P1-4: a request that reads rejected or cancelled after sent is an alarm, never a silent failure.
func TestRTPRequestRejectedAfterSentIsAnAlarm(t *testing.T) {
	for _, st := range []string{bank.ReqRejected, bank.ReqCancelled} {
		t.Run(st, func(t *testing.T) {
			b := newBankEnv(t)
			b.rtpTools()
			_, m := b.payRTP("30", "rj")
			id := m["payment_id"].(string)
			b.fake.SetRequest("req-1", bank.ReqApproved)
			b.fake.SetTxn("req-1", bank.TxnSent, false)
			b.poll()
			b.fake.SetRequest("req-1", st)
			b.poll()
			b.poll()
			p := b.payment(id)
			if p.State != bank.Sent || p.Alarm != "request_"+st+"_after_sent" || b.balance().Balance != 970*usd {
				t.Fatalf("%s alarm %q balance %+v", p.State, p.Alarm, b.balance())
			}
		})
	}
}

// P2-5: once the alarm is raised and the window has passed, a sent payment is not polled any more.
func TestRTPAlarmedPaymentStopsBeingPolledAfterTheWindow(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	_, m := b.payRTP("30", "w")
	id := m["payment_id"].(string)
	b.fake.SetRequest("req-1", bank.ReqApproved)
	b.fake.SetTxn("req-1", bank.TxnSent, false)
	b.poll()
	b.fake.SetTxn("req-1", bank.TxnFailed, false)
	b.poll()
	if p := b.payment(id); p.Alarm != "after_sent" || p.Rule != "allow" {
		t.Fatalf("alarm %q rule %q: the alarm is its own column and the rule is kept", p.Alarm, p.Rule)
	}
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(25 * time.Hour) })
	ps, _ := b.svc.Store.Open(context.Background())
	for _, p := range ps {
		if p.ID == id {
			t.Fatal("polled after the alarm and the window")
		}
	}
}

// P2-6: an approved RTP checks eligibility again before it is filed.
func TestRTPEligibilityIsCheckedAgainBeforeFiling(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	code, m := b.payRTP("60", "e1") // above the threshold: waits for a Gate human
	if code != http.StatusAccepted || m["status"] != "approval_required" {
		t.Fatalf("%d %v", code, m)
	}
	if _, err := b.srv.Approvals.Allow(context.Background(), m["approval_id"].(string), "alice"); err != nil {
		t.Fatal(err)
	}
	b.fake.NoRTP = true // the account lost eligibility while it waited
	b.payRTP("60", "e1")
	p := b.byKey("e1")
	if b.fake.Calls != 0 || p.State != bank.Failed || p.Rule != "rtp_not_eligible" || b.balance().Held != 0 {
		t.Fatalf("%+v calls %d", p, b.fake.Calls)
	}
}
