package bank

import (
	"context"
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
			if r.URL.Query().Get("start_after") != "" {
				_, _ = w.Write([]byte(`{"requests":[]}`)) // the end of the list
				return
			}
			_, _ = w.Write([]byte(`{"requests":[
			 {"requestId":"old","accountId":"acct-1","amount":5.00,"createdAt":"2020-01-01T00:00:00Z","paymentMethod":"realTimePayment","recipientId":"rcpt","status":"approved","reviews":[]},
			 {"requestId":"ach","accountId":"acct-1","amount":5.00,"createdAt":"2099-01-01T00:00:00Z","paymentMethod":"ach","recipientId":"rcpt","status":"pendingApproval","reviews":[]},
			 {"requestId":"mine","accountId":"acct-1","amount":5.00,"createdAt":"2099-01-01T00:00:00Z","paymentMethod":"realTimePayment","recipientId":"rcpt","status":"pendingApproval","reviews":[]}]}`))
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

	// lookup: only the matching method, recipient, amount, and not older than the payment
	got, err := m.FindRequest(ctx, SendReq{Method: MethodRTP, RecipientID: "rcpt", Cents: 500}, time.Now())
	if err != nil || got == nil || got.ID != "mine" {
		t.Fatalf("%+v %v", got, err)
	}
	if got, err := m.FindRequest(ctx, SendReq{Method: MethodRTP, RecipientID: "rcpt", Cents: 501}, time.Now()); got != nil || err != nil {
		t.Fatalf("other amount: %+v %v", got, err)
	}
}
