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
)

// P1: one irrevocable send is bounded, and the lease on the payment outlives it by a margin
// derived from it (not a second constant).
func TestRTPSendIsBoundedAndTheLeaseOutlivesIt(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	if d := b.svc.SubmitTimeout(); d != 45*time.Second {
		t.Fatalf("default send timeout %v", d)
	}
	if b.svc.SubmitLease() < b.svc.SubmitTimeout()+30*time.Second {
		t.Fatalf("lease %v is shorter than the send timeout %v plus 30 s", b.svc.SubmitLease(), b.svc.SubmitTimeout())
	}
	b.svc.SendTimeout = 300 * time.Millisecond
	if b.svc.SubmitLease() != 300*time.Millisecond+30*time.Second {
		t.Fatalf("the lease is not derived from the timeout: %v", b.svc.SubmitLease())
	}
	b.fake.Delay = 5 * time.Second // a send that would outlast anything
	start := time.Now()
	code, m := b.payRTP("20", "slow")
	if code != http.StatusAccepted || time.Since(start) > 3*time.Second {
		t.Fatalf("%d %v after %v: the send was not cut at its timeout", code, m, time.Since(start))
	}
	if p := b.byKey("slow"); !p.SubmitUnconfirmed || b.balance().Held != 20*usd {
		t.Fatalf("%+v", p)
	}
}

// P1: a send still in flight near the end of the lease is not resent by the poller: the lease
// outlasts the send (the timeout), so the poller finds it held.
func TestRTPPollerDoesNotResendWhileASlowSendIsInFlight(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.svc.SendTimeout = 2 * time.Second
	b.fake.Delay = 800 * time.Millisecond
	done := make(chan struct{})
	go func() { defer close(done); b.payRTP("20", "inflight") }()
	time.Sleep(200 * time.Millisecond)
	// the clock runs to just before the lease ends: still held
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(b.svc.SubmitLease() - 5*time.Second) })
	b.poll()
	<-done
	if b.fake.Calls != 1 {
		t.Fatalf("calls %d: the poller sent while a send was in flight", b.fake.Calls)
	}
}

// P1: a sender whose lease ran out and was taken by another must not clear the new lease.
func TestStaleUnleaseKeepsTheNewLease(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.SendErr = errors.New("down") // leaves the payment unconfirmed and unleased
	b.payRTP("20", "lease")
	id := b.byKey("lease").ID
	st := b.svc.Store
	ctx := context.Background()
	old, ok, err := st.Lease(ctx, id, time.Minute)
	if err != nil || !ok {
		t.Fatalf("first lease: %v %v", ok, err)
	}
	if _, ok, _ := st.Lease(ctx, id, time.Minute); ok {
		t.Fatal("a second holder while the first is valid")
	}
	st.SetClock(func() time.Time { return time.Now().Add(2 * time.Minute) }) // the first lease has run out
	fresh, ok, err := st.Lease(ctx, id, time.Minute)
	if err != nil || !ok {
		t.Fatalf("lease after expiry: %v %v", ok, err)
	}
	if err := st.Unlease(ctx, id, old); err != nil { // the late sender gives its lease back
		t.Fatal(err)
	}
	if _, ok, _ := st.Lease(ctx, id, time.Minute); ok {
		t.Fatal("a late Unlease from the old owner cleared the new owner's lease")
	}
	if err := st.Unlease(ctx, id, fresh); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.Lease(ctx, id, time.Minute); !ok {
		t.Fatal("the owner could not give its lease back")
	}
}

// P2-1: once the bank has refused a resend after an unclear answer, nothing is resent, even
// after another alarm has replaced the alarm column and the lookup finds nothing.
func TestRTPResendStaysBlockedAfterTheAlarmChanges(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.SendErr = context.DeadlineExceeded
	b.payRTP("20", "blk")
	b.fake.SendErr = fmt.Errorf("%w: http 400", bank.ErrRejected)
	b.poll()
	if p := b.byKey("blk"); p.Alarm != "rejected_after_unclear" || !p.ResendBlocked {
		t.Fatalf("%+v", p)
	}
	callsAfterRefusal := b.fake.Calls
	b.fake.FindErr = errors.New("bank unreachable") // the lookup fails: the stale alarm replaces the first
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(20 * time.Minute) })
	b.poll()
	if p := b.byKey("blk"); p.Alarm != "unconfirmed_timeout" || !p.ResendBlocked {
		t.Fatalf("%+v", p)
	}
	b.fake.FindErr = nil // and now it succeeds, finding nothing
	b.fake.SendErr = nil
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(40 * time.Minute) })
	b.poll()
	b.poll()
	if b.fake.Calls != callsAfterRefusal {
		t.Fatalf("resent after the block: %d calls, was %d", b.fake.Calls, callsAfterRefusal)
	}
}

// P2-2: an alarmed held payment is asked about at most every ten minutes.
func TestRTPAlarmedHeldPaymentIsAskedAtMostEveryTenMinutes(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.fake.LoseAnswers = 1
	b.payRTP("20", "freq")
	b.fake.FindErr = errors.New("bank unreachable")
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(20 * time.Minute) })
	b.poll() // raises the alarm
	if p := b.byKey("freq"); p.Alarm == "" {
		t.Fatal("no alarm")
	}
	asked := b.fake.Finds
	for i := 0; i < 5; i++ {
		b.poll()
	}
	if b.fake.Finds != asked {
		t.Fatalf("asked %d more times within ten minutes", b.fake.Finds-asked)
	}
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(31 * time.Minute) })
	b.poll()
	if b.fake.Finds != asked+1 {
		t.Fatalf("not asked again after ten minutes: %d", b.fake.Finds-asked)
	}
}

// noFinder hides the lookup of a rail.
type noFinder struct{ f *bank.Fake }

func (n noFinder) RequestSend(ctx context.Context, r bank.SendReq) (bank.Request, error) {
	return n.f.RequestSend(ctx, r)
}
func (n noFinder) GetRequest(ctx context.Context, id string) (bank.Request, error) {
	return n.f.GetRequest(ctx, id)
}
func (n noFinder) TxnForRequest(ctx context.Context, id string) (*bank.Txn, error) {
	return n.f.TxnForRequest(ctx, id)
}
func (n noFinder) CanSend(ctx context.Context, m bank.Method) (bool, error) {
	return n.f.CanSend(ctx, m)
}

// P2-3: a rail that cannot look a request up raises the stale alarm too, and never resends blind.
func TestRTPRailWithoutALookupRaisesTheStaleAlarm(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	b.svc.Rail = noFinder{b.fake}
	b.fake.SendErr = context.DeadlineExceeded
	b.payRTP("20", "nf")
	b.fake.SendErr = nil
	b.poll()
	if p := b.byKey("nf"); p.Alarm != "" || b.fake.Calls != 1 {
		t.Fatalf("%+v calls %d", p, b.fake.Calls)
	}
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(20 * time.Minute) })
	b.poll()
	if p := b.byKey("nf"); p.Alarm != "unconfirmed_timeout" || b.fake.Calls != 1 {
		t.Fatalf("%+v calls %d", p, b.fake.Calls)
	}
}

// P2-2: a person ends a held payment: adopt a request (it must match method, recipient and amount),
// or fail it. Both write the chain and the audit.
func TestRTPResolveByHand(t *testing.T) {
	b := newBankEnv(t)
	b.rtpTools()
	ctx := context.Background()
	hold := func(key string) bank.Payment {
		b.fake.SendErr = context.DeadlineExceeded
		b.payRTP("20", key)
		b.fake.SendErr = nil
		return b.byKey(key)
	}

	// adopt: the request exists at the bank and matches
	p := hold("res1")
	real, err := b.fake.RequestSend(ctx, bank.SendReq{Method: bank.MethodRTP, RecipientID: rcpt, Cents: 2000, IdempotencyKey: "other-key"})
	if err != nil {
		t.Fatal(err)
	}
	np, err := b.svc.Resolve(ctx, p.ID, real.ID, false, "alice")
	if err != nil || np.RequestID != real.ID || np.SubmitUnconfirmed {
		t.Fatalf("adopt: %+v %v", np, err)
	}
	if n := b.countEvents(p.ID, `"resolved_by":"alice"`); n != 1 {
		t.Fatalf("%d resolve events", n)
	}
	if evs := b.events(p.ID); evs[len(evs)-1].Actor != "human:alice" {
		t.Fatalf("actor %q", evs[len(evs)-1].Actor)
	}
	if st := b.auditStatuses(p.ID); len(st) == 0 {
		t.Fatal("no audit rows")
	}

	// adopt a request that does not match: refused
	p2 := hold("res2")
	wrong, _ := b.fake.RequestSend(ctx, bank.SendReq{Method: bank.MethodRTP, RecipientID: rcpt, Cents: 999, IdempotencyKey: "wrong-amount"})
	if _, err := b.svc.Resolve(ctx, p2.ID, wrong.ID, false, "alice"); err == nil || !strings.Contains(err.Error(), "amount") {
		t.Fatalf("mismatched amount: %v", err)
	}
	wrongM, _ := b.fake.RequestSend(ctx, bank.SendReq{Method: bank.MethodACH, RecipientID: rcpt, Cents: 2000, IdempotencyKey: "wrong-method"})
	if _, err := b.svc.Resolve(ctx, p2.ID, wrongM.ID, false, "alice"); err == nil || !strings.Contains(err.Error(), "method") {
		t.Fatalf("mismatched method: %v", err)
	}
	// the same request cannot be adopted twice
	if _, err := b.svc.Resolve(ctx, p2.ID, real.ID, false, "alice"); err == nil {
		t.Fatal("a request owned by another payment was adopted")
	}

	// fail: ends the payment and frees the hold
	held := b.balance().Held
	fp, err := b.svc.Resolve(ctx, p2.ID, "", true, "bob")
	if err != nil || fp.State != bank.Failed || b.balance().Held != held-20*usd {
		t.Fatalf("fail: %+v %v held %v", fp, err, b.balance().Held)
	}
	if evs := b.events(p2.ID); evs[len(evs)-1].Actor != "human:bob" {
		t.Fatalf("actor %q", evs[len(evs)-1].Actor)
	}
	// only a held payment can be resolved
	if _, err := b.svc.Resolve(ctx, p.ID, "", true, "bob"); err == nil {
		t.Fatal("a payment that is not held was resolved")
	}
	if _, err := b.svc.Resolve(ctx, p2.ID, "", true, ""); err == nil {
		t.Fatal("no name given")
	}
}
