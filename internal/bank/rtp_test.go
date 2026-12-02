package bank

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRTPMethodTable(t *testing.T) {
	if m, ok := ParseMethod("rtp"); !ok || m != MethodRTP {
		t.Fatal("rtp is not a method")
	}
	if MethodRTP.Tool() != "mercury/rtp" || MethodRTP.Network() != "rtp" {
		t.Fatal("tool or network")
	}
	if !MethodRTP.Irrevocable() || !MethodRTP.NeedsEligibility() || MethodRTP.NeedsPurpose() || MethodRTP.ReturnWindow() != 0 {
		t.Fatal("rtp: irrevocable, eligibility, no purpose, no return window")
	}
	if MethodACH.Irrevocable() || MethodWire.Irrevocable() || MethodACH.NeedsEligibility() {
		t.Fatal("only RTP is irrevocable and needs eligibility")
	}
}

// After sent, a bad status for RTP moves nothing (never a return). Before sent it is a failure.
func TestTargetForRTP(t *testing.T) {
	for _, st := range []string{TxnFailed, TxnBlocked, TxnReversed, TxnCancelled} {
		for _, cur := range []State{Sent, Settled} {
			if to, ok := TargetFor(MethodRTP, cur, Request{Status: ReqApproved}, &Txn{Status: st}); to != cur || !ok {
				t.Errorf("%s after %s: %s/%v, want it kept", st, cur, to, ok)
			}
		}
	}
	if to, _ := TargetFor(MethodRTP, BankApproved, Request{Status: ReqApproved}, &Txn{Status: TxnFailed}); to != Failed {
		t.Errorf("failed before sent: %s", to)
	}
	if to, _ := TargetFor(MethodRTP, Sent, Request{Status: ReqApproved}, &Txn{Status: TxnSent, Posted: true}); to != Settled {
		t.Errorf("posted: %s", to)
	}
}

// The request goes to Mercury as realTimePayment, with no purpose.
func TestMercuryRTPBodyAndEligibilityAndLookup(t *testing.T) {
	var accountCalls atomic.Int32
	var rtpOK atomic.Bool
	rtpOK.Store(true)
	var failAccount atomic.Bool
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/request-send-money"):
			b := make([]byte, 4096)
			n, _ := r.Body.Read(b)
			body = string(b[:n])
			_, _ = w.Write([]byte(`{"requestId":"11111111-1111-1111-1111-111111111111","status":"pendingApproval","reviews":[]}`))
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/account/acct-1"):
			accountCalls.Add(1)
			if failAccount.Load() {
				w.WriteHeader(500)
				return
			}
			if rtpOK.Load() {
				_, _ = w.Write([]byte(`{"id":"acct-1","canSendRealTimePayments":true}`))
			} else {
				_, _ = w.Write([]byte(`{"id":"acct-1","canSendRealTimePayments":false}`))
			}
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/request-send-money"):
			// three pages: the list is walked to its end, in whatever order it comes
			switch r.URL.Query().Get("start_after") {
			case "":
				_, _ = w.Write([]byte(`{"requests":[
				 {"requestId":"p1a","accountId":"acct-1","amount":5.00,"createdAt":"2099-01-01T00:00:00Z","paymentMethod":"realTimePayment","recipientId":"rcpt","status":"pendingApproval","reviews":[],"memo":"ag-other-payment"},
				 {"requestId":"p1b","accountId":"acct-1","amount":5.00,"createdAt":"2020-01-01T00:00:00Z","paymentMethod":"realTimePayment","recipientId":"rcpt","status":"approved","reviews":[],"memo":"ag-mine"}]}`))
			case "p1b":
				_, _ = w.Write([]byte(`{"requests":[
				 {"requestId":"p2a","accountId":"acct-1","amount":5.00,"createdAt":"2099-01-01T00:00:00Z","paymentMethod":"ach","recipientId":"rcpt","status":"pendingApproval","reviews":[],"memo":"ag-mine"},
				 {"requestId":"p2b","accountId":"acct-1","amount":5.00,"createdAt":"2099-01-01T00:00:00Z","paymentMethod":"realTimePayment","recipientId":"rcpt","status":"pendingApproval","reviews":[]}]}`))
			case "p2b":
				_, _ = w.Write([]byte(`{"requests":[
				 {"requestId":"mine","accountId":"acct-1","amount":5.00,"createdAt":"2099-01-01T00:00:00Z","paymentMethod":"realTimePayment","recipientId":"rcpt","status":"pendingApproval","reviews":[],"memo":"ag-mine"}]}`))
			default:
				_, _ = w.Write([]byte(`{"requests":[]}`))
			}
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"errors":{}}`))
		}
	}))
	defer srv.Close()
	m, err := NewMercury(MercuryConfig{BaseURL: srv.URL, AccountID: "acct-1", Token: "dummy-test-token"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := m.RequestSend(ctx, SendReq{Method: MethodRTP, RecipientID: "rcpt", Cents: 500, IdempotencyKey: "ag-r"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"paymentMethod":"realTimePayment"`) || strings.Contains(body, "purpose") {
		t.Fatalf("body %s", body)
	}

	// eligibility: ACH and wire need nothing from the account; RTP reads it, and trusts it for a while
	if ok, err := m.CanSend(ctx, MethodACH); !ok || err != nil || accountCalls.Load() != 0 {
		t.Fatalf("ach: %v %v calls %d", ok, err, accountCalls.Load())
	}
	for i := 0; i < 3; i++ {
		if ok, err := m.CanSend(ctx, MethodRTP); !ok || err != nil {
			t.Fatalf("rtp: %v %v", ok, err)
		}
	}
	if accountCalls.Load() != 1 {
		t.Fatalf("account read %d times, want 1 within the ttl", accountCalls.Load())
	}
	// stale: read again; a failed refresh keeps the last answer
	m.now = func() time.Time { return time.Now().Add(rtpTTL + time.Minute) }
	rtpOK.Store(false)
	if ok, _ := m.CanSend(ctx, MethodRTP); ok {
		t.Fatal("a stale answer was not refreshed")
	}
	failAccount.Store(true)
	m.now = func() time.Time { return time.Now().Add(3 * (rtpTTL + time.Minute)) }
	if ok, err := m.CanSend(ctx, MethodRTP); ok || err != nil {
		t.Fatalf("failed refresh should keep the last answer (false): %v %v", ok, err)
	}
	// no answer yet and the read fails: an error, never a yes
	m2, _ := NewMercury(MercuryConfig{BaseURL: srv.URL, AccountID: "acct-1", Token: "dummy-test-token"})
	if ok, err := m2.CanSend(ctx, MethodRTP); ok || err == nil {
		t.Fatalf("unknown must be an error: %v %v", ok, err)
	}

	// lookup: the list is walked page by page; only the request tagged "ag-mine" is adopted. The
	// same amount to the same recipient under another payment's tag, or by another method, or
	// filed before the payment, is nothing; an untagged look-alike is reported, never adopted.
	got, err := m.FindRequest(ctx, SendReq{Method: MethodRTP, RecipientID: "rcpt", Cents: 500, ExternalMemo: "ag-mine"}, time.Now())
	if err != nil || got.Exact == nil || got.Exact.ID != "mine" || got.Exact.Tag != "ag-mine" {
		t.Fatalf("%+v %v", got, err)
	}
	if len(got.Unmatched) != 1 || got.Unmatched[0].ID != "p2b" {
		t.Fatalf("unmatched %+v, want only the untagged look-alike", got.Unmatched)
	}
	got, err = m.FindRequest(ctx, SendReq{Method: MethodRTP, RecipientID: "rcpt", Cents: 500, ExternalMemo: "ag-none"}, time.Now())
	if err != nil || got.Exact != nil || len(got.Unmatched) != 1 {
		t.Fatalf("no tag of ours: %+v %v", got, err)
	}
	if got, err = m.FindRequest(ctx, SendReq{Method: MethodRTP, RecipientID: "rcpt", Cents: 501, ExternalMemo: "ag-mine"}, time.Now()); got.Exact != nil || len(got.Unmatched) != 0 || err != nil {
		t.Fatalf("other amount: %+v %v", got, err)
	}
}

// Eligibility: a stale answer is kept for an hour at most, then it is unknown; and the lock is
// not held while the network is asked.
func TestMercuryEligibilityStaleLimitAndNoLockAcrossNetwork(t *testing.T) {
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	var hold atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold.Load() {
			entered <- struct{}{}
			<-gate
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"acct-1","canSendRealTimePayments":true}`))
	}))
	defer srv.Close()
	m, _ := NewMercury(MercuryConfig{BaseURL: srv.URL, AccountID: "acct-1", Token: "dummy-test-token"})
	ctx := context.Background()
	if ok, err := m.CanSend(ctx, MethodRTP); !ok || err != nil {
		t.Fatal(ok, err)
	}
	// refresh in flight: the lock is free
	m.now = func() time.Time { return time.Now().Add(rtpTTL + time.Minute) }
	hold.Store(true)
	done := make(chan struct{})
	go func() { _, _ = m.CanSend(ctx, MethodRTP); close(done) }()
	<-entered
	if !m.mu.TryLock() {
		t.Fatal("the mutex is held across the network call")
	}
	m.mu.Unlock()
	close(gate)
	<-done
	hold.Store(false)
	// the server goes away: a stale answer holds for an hour, then it is unknown
	srv.Close()
	m.now = func() time.Time { return time.Now().Add(rtpTTL + rtpTTL + 2*time.Minute) }
	if ok, err := m.CanSend(ctx, MethodRTP); !ok || err != nil {
		t.Fatalf("a stale answer under the limit should hold: %v %v", ok, err)
	}
	m.now = func() time.Time { return time.Now().Add(rtpTTL + time.Minute + rtpStaleLimit + time.Minute) }
	if ok, err := m.CanSend(ctx, MethodRTP); ok || err == nil {
		t.Fatalf("older than the limit it is unknown: %v %v", ok, err)
	}
}

// A rail that cannot say whether an account may send is not assumed to allow it.
type railOnly struct{ Rail }

func TestServiceCanSendFailsClosedWithoutAnEligibilityCheck(t *testing.T) {
	s := &Service{Rail: railOnly{}}
	if ok, err := s.CanSend(context.Background(), MethodRTP); ok || err != nil {
		t.Fatalf("rtp: %v %v", ok, err)
	}
	if ok, _ := s.CanSend(context.Background(), MethodACH); !ok {
		t.Fatal("ACH needs no check")
	}
}

// The lookup stops paging once it can prove the list is newest-first and it has passed the
// payment's creation time; a list whose order it cannot prove is read to the end.
func TestMercuryFindRequestStopsPagingOnlyWhenTheOrderIsProven(t *testing.T) {
	entry := func(id string, created time.Time, memo string) string {
		return fmt.Sprintf(`{"requestId":%q,"accountId":"acct-1","amount":5.00,"createdAt":%q,"paymentMethod":"realTimePayment","recipientId":"rcpt","status":"pendingApproval","reviews":[],"memo":%q}`,
			id, created.UTC().Format(time.RFC3339), memo)
	}
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	notBefore := base.Add(-30 * time.Minute) // the payment was made 30 minutes before the base time
	build := func(desc bool) (string, *[]string) {
		var asked []string
		pages := map[string][]string{}
		const per = 200
		mk := func(i int) string { // entry i, 0 = first in the list
			var ts time.Time
			if desc {
				ts = base.Add(-time.Duration(i) * 10 * time.Second) // newest first
			} else {
				ts = base.Add(-time.Duration(3*per-i) * 10 * time.Second) // oldest first
			}
			memo := ""
			if i == 1 {
				memo = "ag-mine"
			}
			return entry(fmt.Sprintf("e%d", i), ts, memo)
		}
		var all []string
		for i := 0; i < 3*per; i++ {
			all = append(all, mk(i))
		}
		pages[""] = all[:per]
		pages["e199"] = all[per : 2*per]
		pages["e399"] = all[2*per:]
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/request-send-money") {
				w.WriteHeader(404)
				return
			}
			after := r.URL.Query().Get("start_after")
			asked = append(asked, after)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"requests":[` + strings.Join(pages[after], ",") + `]}`))
		}))
		t.Cleanup(srv.Close)
		return srv.URL, &asked
	}
	find := func(url string) Found {
		m, _ := NewMercury(MercuryConfig{BaseURL: url, AccountID: "acct-1", Token: "dummy-test-token"})
		got, err := m.FindRequest(context.Background(), SendReq{Method: MethodRTP, RecipientID: "rcpt", Cents: 500, ExternalMemo: "ag-mine"}, notBefore)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// newest first: page 1 has entries newer than notBefore; page 2 crosses it; page 3 is never asked for
	url, asked := build(true)
	if got := find(url); got.Exact == nil || got.Exact.ID != "e1" {
		t.Fatalf("%+v", got)
	}
	if len(*asked) != 2 {
		t.Fatalf("asked for pages %q, want the first two only", *asked)
	}
	// oldest first: nothing can be skipped, and the exact request is still found
	url, asked = build(false)
	if got := find(url); got.Exact != nil {
		t.Fatalf("an entry from before the payment was adopted: %+v", got.Exact)
	}
	if len(*asked) < 4 { // three pages and the empty one
		t.Fatalf("an unproven order was cut short: asked %q", *asked)
	}
}

// No method is retried inside the Mercury client: the SDK's default is two retries, and a request
// that may already have arrived is looked up by Gate, never sent again blind.
func TestMercuryDoesNotRetryAnyMethod(t *testing.T) {
	for _, m := range []Method{MethodACH, MethodWire, MethodRTP} {
		var posts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" {
				posts.Add(1)
			}
			w.WriteHeader(503)
		}))
		c, _ := NewMercury(MercuryConfig{BaseURL: srv.URL, AccountID: "acct-1", Token: "dummy-test-token"})
		_, err := c.RequestSend(context.Background(), SendReq{Method: m, Purpose: Purpose{Category: "vendor", AdditionalInfo: "x"}, RecipientID: "r", Cents: 100, IdempotencyKey: "k"})
		srv.Close()
		if err == nil || posts.Load() != 1 {
			t.Fatalf("%s: err %v, %d requests sent, want one", m, err, posts.Load())
		}
	}
}
