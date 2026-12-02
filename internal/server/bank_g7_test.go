package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/bank"
)

// G7: ACH and wire follow the same rule as RTP after a request gets no clear answer. Every test
// here runs for both methods.
var g7Methods = []bank.Method{bank.MethodACH, bank.MethodWire}

func (b *bankEnv) payAs2(m bank.Method, amount, key string) (int, map[string]any) {
	b.t.Helper()
	if m == bank.MethodWire {
		return b.payWire(rcpt, amount, key, wirePurpose)
	}
	return b.pay(rcpt, amount, key)
}

func (b *bankEnv) allReqsAre(m bank.Method) {
	b.t.Helper()
	for i, r := range b.fake.Reqs {
		if r.Method.Norm() != m {
			b.t.Fatalf("request %d went to the bank as %q, want %q: a payment never changes method", i, r.Method, m)
		}
	}
}

func eachG7(t *testing.T, f func(t *testing.T, b *bankEnv, m bank.Method)) {
	for _, m := range g7Methods {
		t.Run(string(m), func(t *testing.T) {
			b := newBankEnv(t)
			b.bothTools()
			f(t, b, m)
		})
	}
}

func TestG7RequestCarriesItsTag(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.payAs2(m, "5", "tag")
		p := b.byKey("tag")
		if got := b.fake.Reqs[0].ExternalMemo; got != "ag-"+p.ID || got != b.fake.Reqs[0].IdempotencyKey {
			t.Fatalf("external memo %q, want the idempotency key ag-%s", got, p.ID)
		}
	})
}

// A lost answer, then a 4xx on the resend: the first request may be at the bank, so the payment is
// not failed. It stays held, an alarm is raised, and nothing more is sent.
func TestG7LostAnswerThenRefusalHolds(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.fake.SendErr = context.DeadlineExceeded
		b.payAs2(m, "20", "l4")
		b.fake.SendErr = fmt.Errorf("%w: http 400", bank.ErrRejected)
		b.poll()
		b.poll()
		p := b.byKey("l4")
		if p.State != bank.AwaitingBankApproval || !p.SubmitUnconfirmed || p.Alarm != "rejected_after_unclear" || !p.ResendBlocked || b.balance().Held != 20*usd {
			t.Fatalf("%+v held %v", p, b.balance().Held)
		}
		calls := b.fake.Calls
		b.fake.SendErr = nil
		b.poll()
		if b.fake.Calls != calls {
			t.Fatalf("resent after the block")
		}
		b.allReqsAre(m)
	})
}

// A clear refusal of a clean first attempt still ends the payment failed, with the rule it always had.
func TestG7CleanRefusalStillFails(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.fake.SendErr = fmt.Errorf("%w: http 400", bank.ErrRejected)
		code, _ := b.payAs2(m, "20", "clean")
		if code != http.StatusBadGateway {
			t.Fatal(code)
		}
		if p := b.byKey("clean"); p.State != bank.Failed || p.Rule != "bank_refused" || p.SubmitUnconfirmed || b.balance().Held != 0 {
			t.Fatalf("%+v", p)
		}
	})
}

func TestG7CrashAfterMarkBeforeSend(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.svc.FaultAfterMark = func() error { return errors.New("crash") }
		b.payAs2(m, "20", "c1")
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
		b.allReqsAre(m)
	})
}

func TestG7CrashAfterSendBeforeRecord(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.svc.FaultAfterSend = func() error { return errors.New("crash") }
		b.payAs2(m, "20", "c2")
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
	})
}

func TestG7HandlerAndPollerNeverBothSend(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.fake.Delay = 400 * time.Millisecond
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); b.payAs2(m, "20", "race") }()
		time.Sleep(150 * time.Millisecond)
		b.poll()
		wg.Wait()
		if b.fake.Calls != 1 || b.fake.Sent != 1 {
			t.Fatalf("calls %d sent %d: the poller sent while the handler was sending", b.fake.Calls, b.fake.Sent)
		}
	})
}

// An untagged look-alike is never adopted: the payment stays held and an alarm is raised.
func TestG7LookAlikeIsNeverAdopted(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.fake.SendErr = context.DeadlineExceeded
		b.payAs2(m, "20", "stranger")
		b.fake.SendErr = nil
		b.fake.Strangers = []bank.Request{{ID: "someone-elses", Status: bank.ReqPending}}
		b.poll()
		b.poll()
		p := b.byKey("stranger")
		if p.RequestID != "" || !p.SubmitUnconfirmed || p.Alarm != "unmatched_candidate" || b.fake.Calls != 1 || b.balance().Held != 20*usd {
			t.Fatalf("%+v calls %d", p, b.fake.Calls)
		}
	})
}

// A request that arrived and carries the payment's tag is adopted, and nothing is sent again.
func TestG7AdoptionByTag(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.fake.LoseAnswers = 1
		b.payAs2(m, "20", "adopt")
		if p := b.byKey("adopt"); !p.SubmitUnconfirmed || p.RequestID != "" {
			t.Fatalf("%+v", p)
		}
		b.poll()
		p := b.byKey("adopt")
		if p.RequestID != "req-1" || p.SubmitUnconfirmed || b.fake.Finds != 1 || b.fake.Calls != 1 || b.fake.Sent != 1 {
			t.Fatalf("%+v finds %d calls %d", p, b.fake.Finds, b.fake.Calls)
		}
		b.allReqsAre(m)
	})
}

// A payment filed before requests carried a tag cannot be looked up: it is held with an alarm, never
// resent, nothing adopted, and a person ends it with resolve.
func TestG7OldUntaggedRowIsHeldWithAnAlarm(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.fake.SendErr = context.DeadlineExceeded
		b.payAs2(m, "20", "old")
		b.fake.SendErr = nil
		p := b.byKey("old")
		// what migration 0023 does to a payment that was waiting for its request
		if _, err := b.pool.Exec(context.Background(), `UPDATE bank_payments SET untagged=true, submit_unconfirmed=true WHERE id=$1`, p.ID); err != nil {
			t.Fatal(err)
		}
		b.fake.Strangers = []bank.Request{{ID: "tempting", Status: bank.ReqPending}} // a look-alike must not be taken either
		calls, finds := b.fake.Calls, b.fake.Finds
		b.poll()
		b.poll()
		p = b.byKey("old")
		if p.Alarm != "untagged_payment" || p.RequestID != "" || b.fake.Calls != calls || b.fake.Finds != finds || b.balance().Held != 20*usd {
			t.Fatalf("%+v calls %d finds %d", p, b.fake.Calls, b.fake.Finds)
		}
		if n := b.countEvents(p.ID, `"alarm":"untagged_payment"`); n != 1 {
			t.Fatalf("%d alarm events, want 1", n)
		}
		// a person ends it
		np, err := b.svc.Resolve(context.Background(), p.ID, "", true, "alice")
		if err != nil || np.State != bank.Failed || b.balance().Held != 0 {
			t.Fatalf("%+v %v", np, err)
		}
	})
}

// ACH keeps what is its own: a reversal after sent is still a return with a refund, and no alarm.
func TestG7ACHStillReturnsAfterSent(t *testing.T) {
	b := newBankEnv(t)
	_, m := b.pay(rcpt, "20", "ret")
	id := m["payment_id"].(string)
	b.fake.SetRequest("req-1", bank.ReqApproved)
	b.fake.SetTxn("req-1", bank.TxnSent, false)
	b.poll()
	b.fake.SetTxn("req-1", bank.TxnReversed, false)
	b.poll()
	if p := b.payment(id); p.State != bank.Returned || p.Alarm != "" || b.balance().Balance != 1000*usd {
		t.Fatalf("%+v %+v", p, b.balance())
	}
}
