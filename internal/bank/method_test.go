package bank

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseMethod(t *testing.T) {
	for in, want := range map[string]Method{"": MethodACH, "ach": MethodACH, "wire": MethodWire} {
		if m, ok := ParseMethod(in); !ok || m != want {
			t.Errorf("ParseMethod(%q) = %q, %v", in, m, ok)
		}
	}
	for _, in := range []string{"check", "ACH ", "domesticWire", "card", "realTimePayment"} {
		if _, ok := ParseMethod(in); ok {
			t.Errorf("ParseMethod(%q) accepted", in)
		}
	}
	if MethodWire.Tool() != "mercury/wire" || MethodWire.Network() != "wire" || Method("").Tool() != "mercury/ach" {
		t.Error("tool or network name")
	}
	if !MethodWire.NeedsPurpose() || MethodACH.NeedsPurpose() {
		t.Error("only a wire needs a purpose")
	}
	if MethodACH.ReturnWindow() <= 0 || MethodWire.ReturnWindow() != 0 {
		t.Error("an ACH is watched for its return window, a wire is not")
	}
}

func TestPurposeValidate(t *testing.T) {
	ok := []Purpose{{Category: "vendor", AdditionalInfo: "Acme"}, {Category: "contractor", AdditionalInfo: "Jo"}, {Category: "other", AdditionalInfo: "why"},
		{Category: "subsidiary"}, {Category: "subsidiary", AdditionalInfo: "Sub Inc"}, {Category: "employee"}, {Category: "travel"}}
	bad := []Purpose{{}, {Category: "bribe"}, {Category: "vendor"}, {Category: "other", AdditionalInfo: " "}, {Category: "employee", AdditionalInfo: "x"}}
	for _, p := range ok {
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	for _, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("%+v accepted", p)
		}
	}
}

// A wire has no ACH-style return window; its failed and reversed statuses map
// onto the existing states.
func TestTargetForWire(t *testing.T) {
	cases := []struct {
		name string
		cur  State
		req  Request
		txn  *Txn
		to   State
	}{
		{"request pending", AwaitingBankApproval, Request{Status: ReqPending}, nil, AwaitingBankApproval},
		{"request rejected", AwaitingBankApproval, Request{Status: ReqRejected}, nil, Failed},
		{"request cancelled", AwaitingBankApproval, Request{Status: ReqCancelled}, nil, Cancelled},
		{"txn sent", BankApproved, Request{Status: ReqApproved}, &Txn{Status: TxnSent}, Sent},
		{"txn posted", Sent, Request{Status: ReqApproved}, &Txn{Status: TxnSent, Posted: true}, Settled},
		{"failed wire before sent", BankApproved, Request{Status: ReqApproved}, &Txn{Status: TxnFailed}, Failed},
		{"blocked wire before sent", BankApproved, Request{Status: ReqApproved}, &Txn{Status: TxnBlocked}, Failed},
		{"reversed wire before sent", BankApproved, Request{Status: ReqApproved}, &Txn{Status: TxnReversed}, Failed},
		{"failed wire after sent", Sent, Request{Status: ReqApproved}, &Txn{Status: TxnFailed}, Returned},
		{"reversed wire after sent", Sent, Request{Status: ReqApproved}, &Txn{Status: TxnReversed}, Returned},
		// settled is the end of a wire: a late status moves nothing
		{"reversed wire after settled changes nothing", Settled, Request{Status: ReqApproved}, &Txn{Status: TxnReversed}, Settled},
	}
	for _, c := range cases {
		to, ok := TargetFor(MethodWire, c.cur, c.req, c.txn)
		if to != c.to || !ok {
			t.Errorf("%s: got %s/%v, want %s", c.name, to, ok, c.to)
		}
	}
	// the same late status on an ACH is still a return
	if to, _ := TargetFor(MethodACH, Settled, Request{Status: ReqApproved}, &Txn{Status: TxnReversed}); to != Returned {
		t.Errorf("settled ACH reversed: %s", to)
	}
}

// The wire request carries paymentMethod domesticWire and the purpose; an ACH
// request carries neither a purpose nor anything new.
func TestMercuryWireRequestBody(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"requestId":"11111111-1111-1111-1111-111111111111","status":"pendingApproval","reviews":[]}`)
	}))
	defer srv.Close()
	m, err := NewMercury(MercuryConfig{BaseURL: srv.URL, AccountID: "acct-1", Token: "dummy-test-token"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := m.RequestSend(ctx, SendReq{Method: MethodWire, Purpose: Purpose{Category: "vendor", AdditionalInfo: "Acme"}, RecipientID: "rcpt", Cents: 5000, IdempotencyKey: "ag-w"}); err != nil {
		t.Fatal(err)
	}
	w := bodies[0]
	simple, _ := w["purpose"].(map[string]any)["simple"].(map[string]any)
	if w["paymentMethod"] != "domesticWire" || simple["category"] != "vendor" || simple["additionalInfo"] != "Acme" || w["amount"] != 50.0 {
		t.Fatalf("wire body %v", w)
	}
	if _, err := m.RequestSend(ctx, SendReq{RecipientID: "rcpt", Cents: 100, IdempotencyKey: "ag-a"}); err != nil {
		t.Fatal(err)
	}
	if a := bodies[1]; a["paymentMethod"] != "ach" || a["purpose"] != nil {
		t.Fatalf("ach body %v", a)
	}
	// duplicateCheckOverride is sent when asked for, and only then
	if _, err := m.RequestSend(ctx, SendReq{DuplicateOverride: true, RecipientID: "rcpt", Cents: 100, IdempotencyKey: "ag-d"}); err != nil {
		t.Fatal(err)
	}
	if d := bodies[2]; d["duplicateCheckOverride"] != true {
		t.Fatalf("override body %v", d)
	}
	if _, ok := bodies[1]["duplicateCheckOverride"]; ok {
		t.Fatalf("override sent without being asked for: %v", bodies[1])
	}
	// a wire without a valid purpose never reaches the bank; an unknown method is not sent as ACH
	n := len(bodies)
	if _, err := m.RequestSend(ctx, SendReq{Method: MethodWire, RecipientID: "r", Cents: 100, IdempotencyKey: "k"}); !errors.Is(err, ErrRejected) {
		t.Fatalf("wire without purpose: %v", err)
	}
	if _, err := m.RequestSend(ctx, SendReq{Method: "carrier-pigeon", RecipientID: "r", Cents: 100, IdempotencyKey: "k"}); err == nil {
		t.Fatal("unknown method accepted")
	}
	if len(bodies) != n {
		t.Fatal("a refused request reached the bank")
	}
}
