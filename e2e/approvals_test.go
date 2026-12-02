package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/audit"
	"github.com/ws4charlie/agent-gate/internal/bank"
	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/pricing"
	"github.com/ws4charlie/agent-gate/internal/provider"
	"github.com/ws4charlie/agent-gate/internal/server"
)

// console is the console API binary on a test database, with an issuer.
type console struct {
	t    *testing.T
	base string
	is   *testIssuer
}

func newConsole(t *testing.T, dburl, acct string) *console {
	t.Helper()
	is := newTestIssuer(t)
	return &console{t: t, base: startConsoleAPI(t, dburl, is.url, map[string][]string{"acme": {acct}}), is: is}
}

// decide posts allow or deny as role and returns the status and body.
func (c *console) decide(id, act, role string) (int, map[string]any) {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, c.base+"/console/v1/approvals/"+id+"/"+act, strings.NewReader(`{"note":"e2e"}`))
	req.Header.Set("Authorization", "Bearer "+c.is.token(c.t, "acme", role))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	m := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// payments returns the payment rows the console shows.
func (c *console) payments() []map[string]any {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.base+"/console/v1/payments?rail=x402&outcome=paid", nil)
	req.Header.Set("Authorization", "Bearer "+c.is.token(c.t, "acme", "viewer"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Payments []map[string]any `json:"payments"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.Payments
}

// waits returns the list of waiting approvals the console shows.
func (c *console) waiting() []map[string]any {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.base+"/console/v1/approvals?status=waiting", nil)
	req.Header.Set("Authorization", "Bearer "+c.is.token(c.t, "acme", "viewer"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Approvals []map[string]any `json:"approvals"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.Approvals
}

// x402 on anvil 31337: a payment above the threshold waits; an allow through
// the console API lets the agent's replay run once, and it settles through
// the fake Vault. The second allow is 409.
func TestAnvilConsoleAllowReleasesThePayment(t *testing.T) {
	r := newRig(t)
	r.setScope(func(s *policy.Scope) { s.ApprovalThreshold = policy.Limit(usd / 200) }) // $0.005: the $0.01 echo waits
	code, m := r.pay("echo", "appr-1")
	if code != http.StatusAccepted || m["status"] != "approval_required" {
		t.Fatalf("%d %v", code, m)
	}
	id := m["approval_id"].(string)
	if r.qv.Signs() != 0 || len(r.qv.Bodies()) != 0 {
		t.Fatal("Vault was asked before a person decided")
	}
	c := newConsole(t, dbURL(r.pool), r.acct)
	w := c.waiting()
	if len(w) != 1 || w[0]["id"] != id || w[0]["rail"] != "x402" || w[0]["asset"] == "" || w[0]["threshold"] == nil {
		t.Fatalf("waiting list: %v", w)
	}
	if code, m := c.decide(id, "allow", "admin"); code != 403 {
		t.Fatalf("admin allowed: %d %v", code, m)
	}
	if code, m := c.decide(id, "allow", "approver"); code != 200 || m["status"] != "allowed" || m["decided_by"] != "console:e2e-approver" {
		t.Fatalf("allow: %d %v", code, m)
	}
	if code, m := c.decide(id, "allow", "approver"); code != 409 {
		t.Fatalf("second allow: %d %v", code, m)
	}
	code, m = r.pay("echo", "appr-1") // the agent's replay, same Idempotency-Key
	if code != 200 {
		t.Fatalf("replay: %d %v", code, m)
	}
	if r.qv.Signs() != 1 || r.tokenBalance(r.payTo) != 10000 {
		t.Fatalf("signs %d, payee %d", r.qv.Signs(), r.tokenBalance(r.payTo))
	}
	if code, _ := r.pay("echo", "appr-1"); code != http.StatusConflict {
		t.Fatalf("a third call ran again: %d", code)
	}
	// G3a: the payment's row names the chain it was signed for: anvil's 31337.
	if ps := c.payments(); len(ps) == 0 || ps[0]["rail"] != "x402" || ps[0]["network"] != "eip155:31337" || ps[0]["tx_hash"] == "" {
		t.Fatalf("payment rows: %v", ps)
	}
	r.noActiveHolds()
}

// A deny through the console API releases the hold; Vault is never asked and
// the replay is refused.
func TestAnvilConsoleDenyReleasesTheHold(t *testing.T) {
	r := newRig(t)
	r.setScope(func(s *policy.Scope) { s.ApprovalThreshold = policy.Limit(usd / 200) })
	before := r.unpaid()
	_, m := r.pay("echo", "appr-deny")
	id, _ := m["approval_id"].(string)
	c := newConsole(t, dbURL(r.pool), r.acct)
	if code, m := c.decide(id, "deny", "approver"); code != 200 || m["status"] != "denied" {
		t.Fatalf("deny: %d %v", code, m)
	}
	if got := r.entryKinds(); got != "hold,release" {
		t.Fatalf("entries %s", got)
	}
	if code, m := r.pay("echo", "appr-deny"); code != http.StatusForbidden || !strings.Contains(fmt.Sprint(m), "approval_denied") {
		t.Fatalf("replay after deny: %d %v", code, m)
	}
	if r.qv.Signs() != 0 || r.vs.Attempts() != 0 || len(r.qv.Bodies()) != 0 || r.onChain() != before {
		t.Fatal("Vault was asked or something reached the node")
	}
	r.noActiveHolds()
}

// The bank rail (the sandbox fake rail the bank tests use): an allow through
// the console API lets the replay go to the bank; a deny refuses the payment
// and the bank is never called.
func TestConsoleApprovalsOnTheBankRail(t *testing.T) {
	ctx := context.Background()
	const rcpt = "rcpt-e2e-1"
	pool := dbtest.New(t)
	led := ledger.New(pool)
	fake := bank.NewFake()
	srv := &server.Server{Pool: pool, Ledger: led, Audit: audit.NewStore(pool),
		Providers: provider.Config{Providers: map[string]provider.ProviderCfg{}}, Prices: &pricing.Table{Models: map[string]pricing.Price{}},
		Keys: func(string) string { return "" }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MaxHold: 500 * usd}
	srv.Agents = agents.NewStore(pool)
	srv.Approvals = &approval.Queue{Store: approval.NewStore(pool), Ledger: led}
	svc := &bank.Service{Env: "sandbox", Store: bank.NewStore(pool), Rail: fake, Ledger: led, Charges: srv.Agents, Approvals: srv.Approvals.Store}
	srv.Bank = svc
	gw := httptest.NewServer(srv.Handler())
	t.Cleanup(gw.Close)
	acct, err := led.CreateAccount(ctx, "bank-e2e")
	if err != nil {
		t.Fatal(err)
	}
	if err := led.Deposit(ctx, acct, 1000*usd, "dep", ""); err != nil {
		t.Fatal(err)
	}
	secret, agentID, err := server.CreateKey(ctx, pool, acct, "bank-e2e")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agents.NewStore(pool).EditScope(ctx, agentID, func(s *policy.Scope) error {
		s.Tools, s.Payees, s.ApprovalThreshold = []string{server.BankTool}, []string{rcpt}, policy.Limit(50*usd)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pay := func(amount, idem string) (int, map[string]any) {
		t.Helper()
		body := fmt.Sprintf(`{"recipient_id":%q,"amount_usd":%q,"idempotency_key":%q,"memo":"e2e"}`, rcpt, amount, idem)
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/bank/payments", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		m := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	c := newConsole(t, dbURL(pool), acct)

	// Allow: the replay goes to the bank.
	code, m := pay("60", "big-allow")
	if code != http.StatusAccepted || m["status"] != "approval_required" {
		t.Fatalf("%d %v", code, m)
	}
	allowID := m["approval_id"].(string)
	if w := c.waiting(); len(w) != 1 || w[0]["rail"] != "bank" || w[0]["asset"] != "" {
		t.Fatalf("waiting: %v", w)
	}
	if code, m := c.decide(allowID, "allow", "approver"); code != 200 {
		t.Fatalf("allow: %d %v", code, m)
	}
	if code, m := pay("60", "big-allow"); code != http.StatusAccepted || m["state"] != "awaiting_bank_approval" || fake.Calls != 1 {
		t.Fatalf("replay after allow: %d %v (bank calls %d)", code, m, fake.Calls)
	}

	// Deny: the payment is refused and the bank is not called.
	_, m = pay("70", "big-deny")
	denyID := m["approval_id"].(string)
	if code, m := c.decide(denyID, "deny", "approver"); code != 200 {
		t.Fatalf("deny: %d %v", code, m)
	}
	if _, err := svc.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	denied, err := svc.Store.ByIdem(ctx, acct, agentID, "big-deny")
	if err != nil {
		t.Fatal(err)
	}
	if denied.State != bank.Refused || denied.Rule != "approval_denied" || fake.Calls != 1 {
		t.Fatalf("denied payment %+v (bank calls %d)", denied, fake.Calls)
	}
	var st string
	if err := pool.QueryRow(ctx, `SELECT status FROM holds WHERE id = (SELECT hold_id FROM approvals WHERE id=$1)`, denyID).Scan(&st); err != nil || st != "released" {
		t.Fatalf("denied hold %s %v", st, err)
	}
}
