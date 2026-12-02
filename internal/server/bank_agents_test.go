package server_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/bank"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/server"
)

// otherAgent adds a second agent to the same account. allowed says whether its
// scope lets it pay rcpt.
func (b *bankEnv) otherAgent(allowed bool) (secret, id string) {
	b.t.Helper()
	ctx := context.Background()
	secret, id, err := server.CreateKey(ctx, b.pool, b.acct, "other")
	if err != nil {
		b.t.Fatal(err)
	}
	if _, err := agents.NewStore(b.pool).EditScope(ctx, id, func(s *policy.Scope) error {
		s.Tools, s.ApprovalThreshold = []string{server.BankTool}, policy.Limit(50*usd)
		s.DailyBudget = policy.Limit(100 * usd)
		if allowed {
			s.Payees = []string{rcpt}
		} else {
			s.Payees = []string{"rcpt-elsewhere"}
		}
		return nil
	}); err != nil {
		b.t.Fatal(err)
	}
	return secret, id
}

func (b *bankEnv) payAs(secret, recipient, amount, idem string) (int, map[string]any) {
	b.t.Helper()
	body := fmt.Sprintf(`{"recipient_id":%q,"amount_usd":%q,"idempotency_key":%q,"memo":"invoice 7"}`, recipient, amount, idem)
	resp, raw := b.do("/v1/bank/payments", body, map[string]string{"Authorization": "Bearer " + secret})
	return resp.StatusCode, jsonBody(b.t, raw)
}

// The idempotency key belongs to the agent. Agent B using agent A's key, with A's
// payment already filed, is decided on its own: refused when its policy says no,
// never given A's payment, payment id or Mercury request id.
func TestBankKeyIsPerAgentWhenOtherPaymentIsFiled(t *testing.T) {
	b := newBankEnv(t)
	code, a := b.pay(rcpt, "10", "shared")
	if code != http.StatusAccepted {
		t.Fatalf("%d %v", code, a)
	}
	secretB, _ := b.otherAgent(false) // B may not pay rcpt
	code, m := b.payAs(secretB, rcpt, "10", "shared")
	if code != http.StatusForbidden {
		t.Fatalf("B reusing A's key: %d %v (want its own refusal)", code, m)
	}
	if m["payment_id"] == a["payment_id"] || m["mercury_request_id"] != nil {
		t.Fatalf("B was shown A's payment: %v", m)
	}
	if b.fake.Calls != 1 {
		t.Fatalf("calls %d: B's request must not reach the bank", b.fake.Calls)
	}
	// A's payment is untouched.
	if p := b.payment(a["payment_id"].(string)); p.State != bank.AwaitingBankApproval {
		t.Fatalf("A's payment moved to %s", p.State)
	}
}

// Same, and B is allowed: it gets its own payment and its own request at the bank.
func TestBankKeyIsPerAgentEachGetsItsOwnPayment(t *testing.T) {
	b := newBankEnv(t)
	_, a := b.pay(rcpt, "10", "shared")
	secretB, idB := b.otherAgent(true)
	code, m := b.payAs(secretB, rcpt, "10", "shared")
	if code != http.StatusAccepted || m["payment_id"] == a["payment_id"] || m["mercury_request_id"] == a["mercury_request_id"] || m["idempotent_replay"] == true {
		t.Fatalf("B: %d %v, A: %v", code, m, a)
	}
	if p := b.payment(m["payment_id"].(string)); p.AgentID != idB {
		t.Fatalf("B's payment belongs to %s", p.AgentID)
	}
	if b.fake.Sent != 2 {
		t.Fatalf("bank requests %d, want 2", b.fake.Sent)
	}
	// each agent still replays its own
	if code, m = b.payAs(secretB, rcpt, "10", "shared"); code != http.StatusOK || m["idempotent_replay"] != true {
		t.Fatalf("B replay %d %v", code, m)
	}
	if code, m = b.pay(rcpt, "10", "shared"); code != http.StatusOK || m["payment_id"] != a["payment_id"] {
		t.Fatalf("A replay %d %v", code, m)
	}
}

// A's payment waits for a Gate human. B with the same key must not drive A's row:
// B gets its own approval request and its own payment.
func TestBankKeyIsPerAgentWhileOtherWaitsForGateApproval(t *testing.T) {
	b := newBankEnv(t)
	code, a := b.pay(rcpt, "60", "shared")
	if code != http.StatusAccepted || a["status"] != "approval_required" {
		t.Fatalf("%d %v", code, a)
	}
	secretB, idB := b.otherAgent(true)
	code, m := b.payAs(secretB, rcpt, "60", "shared")
	if code != http.StatusAccepted || m["status"] != "approval_required" || m["approval_id"] == a["approval_id"] {
		t.Fatalf("B: %d %v, A: %v", code, m, a)
	}
	ps, _ := b.svc.Store.List(context.Background(), 10)
	if len(ps) != 2 {
		t.Fatalf("%d payments, want one per agent", len(ps))
	}
	owners := map[string]bank.State{}
	for _, p := range ps {
		owners[p.AgentID] = p.State
		if p.State != bank.AwaitingGateApproval {
			t.Fatalf("%+v", p)
		}
	}
	if len(owners) != 2 || owners[idB] == "" {
		t.Fatalf("owners %v", owners)
	}
	if b.fake.Calls != 0 {
		t.Fatalf("the bank was called before any approval: %d", b.fake.Calls)
	}
	// Two holds, one for each payment: the ledger key is per agent too.
	if n, _ := b.holdsWithKeyPrefix("bank:"); n != 2 {
		t.Fatalf("holds %d, want 2", n)
	}
}
