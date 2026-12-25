package x402_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// faultyNode is the simulated chain's client with faults: each hook, when
// set, replaces that call.
type faultyNode struct {
	x402.Client
	gas     uint64 // EstimateGas answers this
	send    func(*types.Transaction) error
	receipt error
	tip     error
}

func (f *faultyNode) EstimateGas(ctx context.Context, m ethereum.CallMsg) (uint64, error) {
	if f.gas != 0 {
		return f.gas, nil
	}
	return f.Client.EstimateGas(ctx, m)
}
func (f *faultyNode) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	if f.send != nil {
		return f.send(tx)
	}
	return f.Client.SendTransaction(ctx, tx)
}
func (f *faultyNode) TransactionReceipt(ctx context.Context, h common.Hash) (*types.Receipt, error) {
	if f.receipt != nil {
		return nil, f.receipt
	}
	return f.Client.TransactionReceipt(ctx, h)
}
func (f *faultyNode) SuggestGasTipCap(ctx context.Context) (*big.Int, error) {
	if f.tip != nil {
		return nil, f.tip
	}
	return f.Client.SuggestGasTipCap(ctx)
}

// What the paid tool says about its settlement in every way one can end.
func TestSettleResponseNotes(t *testing.T) {
	cases := []struct {
		name      string
		node      faultyNode
		badNonce  bool // spend the nonce behind the verifier's back: the simulation reverts
		success   bool
		reason    string
		hash      bool // a transaction is named
		mined     bool // and it is on the chain
		submitted bool
		rpcErrors int
	}{
		{name: "settled", success: true, hash: true, mined: true, submitted: true},
		// 40,000 gas (48,000 with the margin) is too little for the transfer: mined, and failed.
		{name: "mined and reverted", node: faultyNode{gas: 40_000}, reason: x402.ReasonTxState, hash: true, mined: true, submitted: true},
		{name: "reverted in the simulation", badNonce: true, reason: x402.ReasonTxState},
		{name: "send rejected", node: faultyNode{send: func(*types.Transaction) error { return errors.New("nonce too low") }},
			reason: x402.ReasonTxState, submitted: true, rpcErrors: 1},
		{name: "send unanswered", node: faultyNode{send: func(*types.Transaction) error { return errors.New("EOF") }},
			reason: x402.ReasonPending, hash: true, submitted: true, rpcErrors: 1},
		{name: "receipt unreadable", node: faultyNode{receipt: errors.New("502 Bad Gateway")},
			reason: x402.ReasonPending, hash: true, mined: true, submitted: true, rpcErrors: 1},
		{name: "receipt never there", node: faultyNode{receipt: ethereum.NotFound},
			reason: x402.ReasonPending, hash: true, mined: true, submitted: true},
		{name: "node fails before the send", node: faultyNode{tip: errors.New("EOF")}, reason: x402.ReasonSettleError, rpcErrors: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			real := r.sim.Chain.Client
			tc.node.Client = real
			r.sim.Chain.Client = &tc.node
			r.sim.Chain.ReceiptTimeout = 50 * time.Millisecond
			req, _ := r.challenge()
			p := r.signed(req, r.goodAuth(7), x402.LocalChainID)
			if tc.badNonce {
				r.sim.Chain.BeforeSend = func() { r.sim.Chain.Client = revertingCall{real} }
			}
			start := time.Now()
			_, sr, _ := r.send(p)
			if sr.Success != tc.success || sr.ErrorReason != tc.reason {
				t.Fatalf("%+v", sr)
			}
			if (sr.Transaction != "") != tc.hash || common.HexToHash(sr.Transaction) == (common.Hash{}) && sr.Transaction != "" {
				t.Fatalf("transaction %q", sr.Transaction)
			}
			if tc.mined {
				rc, err := real.TransactionReceipt(context.Background(), common.HexToHash(sr.Transaction))
				if err != nil || rc.GasUsed == 0 || (rc.Status == 1) != (tc.reason != x402.ReasonTxState) {
					t.Fatalf("receipt %+v %v", rc, err)
				}
			}
			at, n := sr.ToolNotes(start, time.Now())
			if (at != nil) != tc.submitted {
				t.Errorf("submitted at %v", at)
			}
			if n == nil || *n != tc.rpcErrors {
				t.Errorf("rpc errors %v, want %d (%s)", n, tc.rpcErrors, sr.Extensions)
			}
		})
	}
}

// revertingCall answers every eth_call as a node does for a reverted one.
type revertingCall struct{ x402.Client }

type revertErr struct{}

func (revertErr) Error() string  { return "execution reverted: authorization is used" }
func (revertErr) ErrorCode() int { return 3 }

func (revertingCall) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	return nil, revertErr{}
}

// Any seller can put anything in the extensions: each value is taken only when
// it is a whole number in range, and the response stays readable.
func TestToolNotesHostile(t *testing.T) {
	start := time.UnixMicro(1_800_000_000_000_000)
	now := start.Add(3 * time.Second)
	us := func(d time.Duration) string { b, _ := json.Marshal(start.Add(d).UnixMicro()); return string(b) }
	ext := func(at, n string) string {
		return `{"agentgate":{"submittedAtMicros":` + at + `,"rpcErrors":` + n + `}}`
	}
	for _, tc := range []struct {
		ext    string
		at, ok bool
	}{
		{ext(us(time.Second), "0"), true, true},
		{ext(us(0), "10000"), true, true},
		{ext(us(8*time.Second), "3"), true, true},                        // now + 5 s
		{ext(us(8*time.Second+time.Microsecond), "10001"), false, false}, // just past both limits
		{ext(us(-time.Microsecond), "-1"), false, false},
		{ext("9223372036854775807", "9223372036854775807"), false, false},
		{ext("-9223372036854775808", "-9223372036854775808"), false, false},
		{ext("1e400", "1e400"), false, false},
		{ext(strings.Repeat("9", 5000), strings.Repeat("9", 5000)), false, false},
		{ext("0", "1.5"), false, false},
		{ext(`"`+us(time.Second)+`"`, `"1"`), false, false},
		{ext("null", "null"), false, false},
		{ext("{}", "[]"), false, false},
		{ext("true", "0"), false, true}, // one bad value does not take the other with it
		{ext(us(time.Second), `"https://x.example/key"`), true, false},
		{`{"agentgate":[1]}`, false, false},
		{`{"agentgate":null}`, false, false},
		{`{"other":{"rpcErrors":1}}`, false, false},
		{`"text"`, false, false}, {`17`, false, false}, {`null`, false, false}, {`[]`, false, false}, {`{}`, false, false},
	} {
		hdr, err := x402.EncodeHeader(json.RawMessage(`{"success":true,"transaction":"0x1","network":"n","extensions":` + tc.ext + `}`))
		if err != nil {
			t.Fatal(err)
		}
		var sr x402.SettleResponse
		if err := x402.DecodeHeader(hdr, &sr); err != nil || !sr.Success || sr.Transaction != "0x1" {
			t.Fatalf("%.80s: response unreadable: %+v %v", tc.ext, sr, err)
		}
		at, n := sr.ToolNotes(start, now)
		if (at != nil) != tc.at || (n != nil) != tc.ok {
			t.Errorf("%.80s: at %v, errors %v", tc.ext, at, n)
		}
	}
	if at, n := (x402.SettleResponse{}).ToolNotes(start, now); at != nil || n != nil {
		t.Error("notes from a seller that sent none")
	}
}
