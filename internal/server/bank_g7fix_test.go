package server_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/bank"
)

// insertLegacy adds a payment as an older binary left it: no tag history on its first event.
func (b *bankEnv) insertLegacy(id, method, state, request string) {
	b.t.Helper()
	ctx := context.Background()
	purpose := ""
	if method == "wire" {
		purpose = "vendor"
	}
	if _, err := b.pool.Exec(ctx, `INSERT INTO bank_payments (id, account_id, agent_id, idem_key, fingerprint, recipient_id, amount_nanos, state, method, mercury_request_id, purpose_category, bank_env, created_at, updated_at)
		VALUES ($1,$2,'old-agent',$1,'f',$3,10000000000,$4,$5,$6,$7,'sandbox',now(),now())`, id, b.acct, rcpt, state, method, request, purpose); err != nil {
		b.t.Fatal(err)
	}
	if _, err := b.pool.Exec(ctx, `INSERT INTO bank_payment_events (payment_id, seq, from_state, to_state, actor, detail, at) VALUES ($1,1,'',$2,'agent:old','{}',now())`, id, state); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bankEnv) flags(id string) (untagged, unconfirmed bool) {
	b.t.Helper()
	if err := b.pool.QueryRow(context.Background(), `SELECT untagged, submit_unconfirmed FROM bank_payments WHERE id=$1`, id).Scan(&untagged, &unconfirmed); err != nil {
		b.t.Fatal(err)
	}
	return
}

// P2-1: at start, rows an older binary left after the migration are marked, and only those. Running
// it again marks nothing more.
func TestG7MarkUntaggedAtStartTouchesOnlyRowsWithNoTagHistory(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	b.rtpTools()
	b.insertLegacy("old-ach", "ach", "awaiting_bank_approval", "")
	b.insertLegacy("old-wire", "wire", "awaiting_bank_approval", "")
	b.insertLegacy("old-rtp", "rtp", "awaiting_bank_approval", "")
	b.insertLegacy("old-sent", "ach", "sent", "")
	b.insertLegacy("old-has-request", "ach", "awaiting_bank_approval", "r-1")
	b.insertLegacy("old-gate", "ach", "awaiting_gate_approval", "")
	b.fake.SendErr = context.DeadlineExceeded // a payment of the tagging code, unconfirmed and waiting
	b.pay(rcpt, "5", "fresh")
	fresh := b.byKey("fresh")
	ctx := context.Background()
	n, err := b.svc.Store.MarkUntagged(ctx)
	if err != nil || n != 2 {
		t.Fatalf("marked %d (%v), want the two old rows waiting for their request", n, err)
	}
	for id, want := range map[string]bool{"old-ach": true, "old-wire": true, "old-rtp": false, "old-sent": false, "old-has-request": false, "old-gate": false, fresh.ID: false} {
		if u, _ := b.flags(id); u != want {
			t.Errorf("%s: untagged %v, want %v", id, u, want)
		}
	}
	if _, c := b.flags("old-ach"); !c {
		t.Error("a marked row is not unconfirmed")
	}
	if n, err = b.svc.Store.MarkUntagged(ctx); err != nil || n != 0 {
		t.Fatalf("second run marked %d (%v)", n, err)
	}
}

type recHandler struct {
	mu   *sync.Mutex
	recs *[]slog.Record
}

func (h recHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h recHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	*h.recs = append(*h.recs, r)
	h.mu.Unlock()
	return nil
}
func (h recHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h recHandler) WithGroup(string) slog.Handler      { return h }

// P2-2: an untagged payment whose alarm is raised logs nothing at Warn on later polls.
func TestG7UntaggedAlarmedPaymentLogsOnce(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	var mu sync.Mutex
	var recs []slog.Record
	b.svc.Log = slog.New(recHandler{&mu, &recs})
	b.fake.SendErr = context.DeadlineExceeded
	b.pay(rcpt, "20", "u")
	b.fake.SendErr = nil
	if _, err := b.pool.Exec(context.Background(), `UPDATE bank_payments SET untagged=true, submit_unconfirmed=true WHERE idem_key='u'`); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	recs = nil
	mu.Unlock()
	for i := 0; i < 4; i++ {
		b.poll()
	}
	mu.Lock()
	defer mu.Unlock()
	errs, warns := 0, 0
	for _, r := range recs {
		switch {
		case r.Level >= slog.LevelError:
			errs++
		case r.Level == slog.LevelWarn:
			warns++
		}
	}
	if errs != 1 || warns != 0 {
		t.Fatalf("over four polls: %d error logs (want 1, the alarm) and %d warnings (want 0)", errs, warns)
	}
}

// P2-3: the mark before the first send writes one chain event, submit_attempt, by the gateway.
func TestG7FirstAttemptLeavesAChainEvent(t *testing.T) {
	eachG7(t, func(t *testing.T, b *bankEnv, m bank.Method) {
		b.fake.SendErr = context.DeadlineExceeded
		b.payAs2(m, "20", "att")
		p := b.byKey("att")
		if n := b.countEvents(p.ID, `"submit_attempt":true`); n != 1 {
			t.Fatalf("%d submit_attempt events after an unclear first attempt, want 1", n)
		}
		evs := b.events(p.ID)
		var actor string
		for _, e := range evs {
			if e.Detail != "" && contains(e.Detail, `"submit_attempt":true`) {
				actor = e.Actor
			}
		}
		if actor != "gate" {
			t.Fatalf("actor %q", actor)
		}
		b.fake.SendErr = nil
		b.poll()
		b.poll()
		if n := b.countEvents(p.ID, `"submit_attempt":true`); n != 1 {
			t.Fatalf("%d submit_attempt events after the resend, want still 1", n)
		}
	})
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// P2-5: a lookup has its own timeout. A lookup that hangs does not hold the payment's lease for ever
// and nothing is sent.
func TestG7LookupIsBounded(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	b.svc.LookupTimeout = 200 * time.Millisecond
	b.fake.SendErr = context.DeadlineExceeded
	b.pay(rcpt, "20", "lk")
	b.fake.SendErr = nil
	b.fake.FindDelay = 5 * time.Second
	start := time.Now()
	b.poll()
	if time.Since(start) > 3*time.Second {
		t.Fatalf("the lookup was not cut at its timeout: %v", time.Since(start))
	}
	if p := b.byKey("lk"); !p.SubmitUnconfirmed || p.RequestID != "" || b.fake.Calls != 1 {
		t.Fatalf("%+v calls %d", p, b.fake.Calls)
	}
}

// P2-5: a slow lookup followed by a send never overlaps a second sender. The first sender's lease runs
// out during its lookup and a second sender takes it and sends; the first must see that it lost the lease
// and not send.
func TestG7SlowLookupThenSendNeverOverlapsASecondSender(t *testing.T) {
	b := newBankEnv(t)
	b.bothTools()
	b.fake.SendErr = context.DeadlineExceeded
	b.pay(rcpt, "20", "ov")
	b.fake.SendErr = nil
	p := b.byKey("ov")
	ctx := context.Background()
	base := b.fake.Calls // the first, unclear attempt

	b.fake.FindDelay = 500 * time.Millisecond // the first sender's lookup is slow; the second one's is not
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = b.svc.Submit(ctx, p) }()
	time.Sleep(150 * time.Millisecond) // the first sender is inside its lookup
	// its lease runs out, and a second sender takes the payment
	b.svc.Store.SetClock(func() time.Time { return time.Now().Add(b.svc.SubmitLease() + time.Second) })
	if _, err := b.svc.Submit(ctx, p); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if b.fake.Calls != base+1 || b.fake.Sent != 1 {
		t.Fatalf("calls %d (want %d) sent %d: two senders sent", b.fake.Calls, base+1, b.fake.Sent)
	}
	if got := b.byKey("ov"); got.RequestID != "req-1" || got.SubmitUnconfirmed {
		t.Fatalf("%+v", got)
	}
}
