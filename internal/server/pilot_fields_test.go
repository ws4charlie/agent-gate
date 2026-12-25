package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"

	"github.com/ws4charlie/agent-gate/internal/audit"
	"github.com/ws4charlie/agent-gate/internal/server"
	"github.com/ws4charlie/agent-gate/internal/vaultsign"
	"github.com/ws4charlie/agent-gate/internal/vaultsign/vaulttest"
	"github.com/ws4charlie/agent-gate/internal/x402"
)

func between(at *time.Time, from, to time.Time) bool {
	return at != nil && !at.Before(from.Truncate(time.Microsecond)) && !at.After(to)
}

func is(n *int, want int) bool { return n != nil && *n == want }

// The four times and counts on the paths a payment takes, and the version on every row.
func TestPilotFieldsRecorded(t *testing.T) {
	later := vaulttest.Step{Status: 503, Code: vaultsign.CodeRetryLater}
	t.Run("paid", func(t *testing.T) {
		r := newVaultRig(t)
		r.audit.Version = "abc1234"
		r.vault.Script(later, later)
		from := time.Now()
		code, m, rid := r.pay("echo", "pf-1")
		if code != 200 {
			t.Fatalf("%d %v", code, m)
		}
		v := r.row(rid)
		if !between(v.VaultMintedAt, from, time.Now()) || !between(v.SubmittedAt, *v.VaultMintedAt, time.Now()) {
			t.Errorf("minted %v, submitted %v", v.VaultMintedAt, v.SubmittedAt)
		}
		if !is(v.VaultAttempts, 3) || !is(v.ToolRPCErrors, 0) || v.Version != "abc1234" {
			t.Errorf("attempts %v, rpc errors %v, version %q", v.VaultAttempts, v.ToolRPCErrors, v.Version)
		}
	})
	t.Run("refused by Vault", func(t *testing.T) {
		r := newVaultRig(t)
		r.vault.Script(later, vaulttest.Step{Status: 403, Code: vaultsign.CodeFastLaneCap, Field: "amount"})
		from := time.Now()
		_, _, rid := r.pay("echo", "pf-2")
		v := r.row(rid)
		if v.Status != server.StatusPaymentFailed || !between(v.VaultMintedAt, from, time.Now()) || !is(v.VaultAttempts, 2) {
			t.Errorf("%s: minted %v, attempts %v", v.Status, v.VaultMintedAt, v.VaultAttempts)
		}
		if v.SubmittedAt != nil || v.ToolRPCErrors != nil || v.Version != "" {
			t.Errorf("recorded without a seller's answer: %v %v %q", v.SubmittedAt, v.ToolRPCErrors, v.Version)
		}
	})
	t.Run("answer lost", func(t *testing.T) {
		r := newVaultRig(t)
		r.net.mode.Store(1)
		_, _, rid := r.pay("echo", "pf-3")
		v := r.row(rid)
		if v.Status != server.StatusSettlementPending || v.VaultMintedAt == nil || !is(v.VaultAttempts, 1) {
			t.Errorf("%s: minted %v, attempts %v", v.Status, v.VaultMintedAt, v.VaultAttempts)
		}
		if v.SubmittedAt != nil || v.ToolRPCErrors != nil {
			t.Errorf("recorded from a lost answer: %v %v", v.SubmittedAt, v.ToolRPCErrors)
		}
	})
	t.Run("no Vault, refused by policy", func(t *testing.T) {
		p := newPayEnv(t)
		_, _, rid := p.pay("premium", "pf-4")
		if v := p.auditRowID(rid); v.VaultMintedAt != nil || v.VaultAttempts != nil || v.SubmittedAt != nil || v.ToolRPCErrors != nil {
			t.Errorf("%+v", v.Extra)
		}
	})
}

// lowGas makes the settlement run out of gas: mined, and reverted.
type lowGas struct{ x402.Client }

func (lowGas) EstimateGas(context.Context, ethereum.CallMsg) (uint64, error) { return 40_000, nil }

// downAtSend is a node that stops answering when the transaction is sent.
type downAtSend struct{ x402.Client }

func (downAtSend) SuggestGasTipCap(context.Context) (*big.Int, error) {
	return nil, errors.New("EOF")
}

// A reverted transaction is named so its gas can be found, and naming it
// changes nothing: the payment is not paid, and the hold is released after the window.
func TestRevertedTransactionIsNamedNotPaid(t *testing.T) {
	p := newPayEnv(t)
	p.sim.Chain.Client = lowGas{p.sim.Chain.Client}
	code, m, rid := p.pay("echo", "rev-1")
	if code != 202 || m["reason"] != x402.ReasonTxState {
		t.Fatalf("%d %v", code, m)
	}
	v := p.auditRowID(rid)
	if len(v.Usage.UpstreamID) != 66 || v.SubmittedAt == nil || !is(v.ToolRPCErrors, 0) {
		t.Fatalf("tx %q, submitted %v, rpc errors %v", v.Usage.UpstreamID, v.SubmittedAt, v.ToolRPCErrors)
	}
	if v.Status != server.StatusSettlementPending || v.Cost != 0 || p.chainBal(p.payTo) != 0 || p.activeHolds() != 1 {
		t.Fatalf("%s cost %d", v.Status, v.Cost)
	}
	if rep := p.reconcile(time.Now().Add(time.Hour), time.Now().Add(time.Hour)); rep.Released != 1 || rep.Settled != 0 {
		t.Fatalf("%+v", rep)
	}
	if b := p.balance(); b.Balance != 10*usd || b.Held != 0 {
		t.Fatalf("balance %+v", b)
	}

	// Found before sending: there is no transaction, and none is invented.
	p.chain.fail.Store(true)
	_, _, rid = p.pay("echo", "rev-2")
	if v := p.auditRowID(rid); v.Usage.UpstreamID != "" || v.SubmittedAt != nil || v.ToolRPCErrors != nil {
		t.Fatalf("tx %q, submitted %v, rpc errors %v", v.Usage.UpstreamID, v.SubmittedAt, v.ToolRPCErrors)
	}
	p.chain.fail.Store(false)
	p.sim.Chain.Client = downAtSend{p.sim.Chain.Client}
	_, _, rid = p.pay("echo", "rev-3")
	if v := p.auditRowID(rid); v.Usage.UpstreamID != "" || v.SubmittedAt != nil || !is(v.ToolRPCErrors, 1) {
		t.Fatalf("tx %q, submitted %v, rpc errors %v", v.Usage.UpstreamID, v.SubmittedAt, v.ToolRPCErrors)
	}
}

// sellerExt replaces the extensions in the seller's answer; "" removes them.
type sellerExt struct {
	next http.RoundTripper
	ext  string
}

func (s sellerExt) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := s.next.RoundTrip(r)
	if err != nil || resp.Header.Get(x402.HeaderResponse) == "" {
		return resp, err
	}
	var m map[string]json.RawMessage
	raw, _ := base64.StdEncoding.DecodeString(resp.Header.Get(x402.HeaderResponse))
	_ = json.Unmarshal(raw, &m)
	delete(m, "extensions")
	if s.ext != "" {
		m["extensions"] = json.RawMessage(s.ext)
	}
	b, _ := json.Marshal(m)
	resp.Header.Set(x402.HeaderResponse, base64.StdEncoding.EncodeToString(b))
	return resp, nil
}

// The answer, the ledger and the audit row's money are the same whatever a
// seller writes in the extensions, and nothing of it is stored.
func TestSellerExtensionsChangeNothing(t *testing.T) {
	type result struct {
		code              int
		charged, status   string
		cost, bal, held   int64
		entries, holdStat string
	}
	run := func(t *testing.T, ext string, keep bool) (result, audit.Row) {
		p := newPayEnv(t)
		if !keep {
			p.srv.Payments.Fetcher.HTTP = &http.Client{Transport: sellerExt{p.net, ext}}
		}
		code, m, rid := p.pay("echo", "ext")
		row, b := p.auditRowID(rid), p.balance()
		charged, _ := m["charged"].(string)
		return result{code, charged, row.Status, int64(row.Cost), int64(b.Balance), int64(b.Held), strings.Join(p.entryKinds(), ","), p.holdStatus()}, row
	}
	want, row := run(t, "", true)
	if want.code != 200 || want.entries != "hold,settle" || row.SubmittedAt == nil {
		t.Fatalf("as sent: %+v, submitted %v", want, row.SubmittedAt)
	}
	for name, ext := range map[string]string{
		"none":       "",
		"huge":       `{"agentgate":{"submittedAtMicros":9223372036854775807,"rpcErrors":9223372036854775807}}`,
		"negative":   `{"agentgate":{"submittedAtMicros":-1,"rpcErrors":-1}}`,
		"wrong type": `{"agentgate":{"submittedAtMicros":"now","rpcErrors":["https://x.example"]}}`,
		"far future": `{"agentgate":{"submittedAtMicros":4102444800000000,"rpcErrors":1.5}}`,
		"not object": `"free text"`,
		"large":      `{"agentgate":"` + strings.Repeat("x", 100_000) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, row := run(t, ext, false)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v\nwant %+v", got, want)
			}
			if row.SubmittedAt != nil || row.ToolRPCErrors != nil {
				t.Errorf("stored %v %v", row.SubmittedAt, row.ToolRPCErrors)
			}
		})
	}
}
