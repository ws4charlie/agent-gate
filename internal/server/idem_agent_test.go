package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/server"
)

// The idempotency key belongs to the agent that sent it (G6). A second agent in the
// same account that reuses a key is decided on its own: it never gets the first
// request's id, response or hold.

// holdCount counts the account's holds of any status.
func (e *env) holdCount() int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE account_id=$1`, e.acct).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// secondAgent adds another agent to the account; payee, when set, is its only allowed payee.
func (e *env) secondAgent(payee string) (secret, id string) {
	e.t.Helper()
	ctx := context.Background()
	secret, id, err := server.CreateKey(ctx, e.pool, e.acct, "b")
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := agents.NewStore(e.pool).EditScope(ctx, id, func(s *policy.Scope) error {
		if payee != "" {
			s.Payees, s.DailyBudget = []string{payee}, policy.Limit(usd*3/10)
		}
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return secret, id
}

func TestModelKeyIsPerAgent(t *testing.T) {
	e := newEnv(t, 10*usd, nil)
	secretB, _ := e.secondAgent("")
	hA := map[string]string{"Idempotency-Key": "shared"}
	hB := map[string]string{"Idempotency-Key": "shared", "Authorization": "Bearer " + secretB}

	rA, _ := e.do("/v1/chat/completions", chatBody("oa/m", false), hA)
	if rA.StatusCode != 200 {
		t.Fatalf("A: %d", rA.StatusCode)
	}
	ridA := rA.Header.Get("X-Request-Id")
	rB, bB := e.do("/v1/chat/completions", chatBody("oa/m", false), hB)
	if rB.StatusCode != 200 {
		t.Fatalf("B reusing A's key: %d %s (want its own answer)", rB.StatusCode, bB)
	}
	if strings.Contains(string(bB), ridA) || rB.Header.Get("X-Request-Id") == ridA {
		t.Fatalf("B was shown A's request id: %s", bB)
	}
	if e.fake.CallCount() != 2 || e.holdCount() != 2 {
		t.Fatalf("calls %d holds %d: each agent gets its own call and hold", e.fake.CallCount(), e.holdCount())
	}
	// Each agent's own replay is still a replay, naming its own first request.
	for name, c := range map[string]struct {
		h   map[string]string
		rid string
	}{"A": {hA, ridA}, "B": {hB, rB.Header.Get("X-Request-Id")}} {
		r, b := e.do("/v1/chat/completions", chatBody("oa/m", false), c.h)
		m := jsonBody(t, b)
		orig, _ := m["error"].(map[string]any)["original_request_id"].(string)
		if r.StatusCode != 409 || orig != c.rid {
			t.Fatalf("%s replay: %d %s", name, r.StatusCode, b)
		}
	}
	if e.fake.CallCount() != 2 {
		t.Fatal("a replay reached the upstream")
	}
	e.noActiveHolds() // settled, and ledger.Audit passes
}

// B refused by its own policy under A's key gets its own refusal, not A's 409.
func TestModelKeyIsPerAgentRefusalIsItsOwn(t *testing.T) {
	e := newEnv(t, 10*usd, nil)
	secretB, idB := e.secondAgent("")
	if _, err := agents.NewStore(e.pool).EditScope(context.Background(), idB, func(s *policy.Scope) error {
		s.Models = []string{"nothing-*"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rA, _ := e.do("/v1/chat/completions", chatBody("oa/m", false), map[string]string{"Idempotency-Key": "shared"})
	if rA.StatusCode != 200 {
		t.Fatal(rA.StatusCode)
	}
	rB, bB := e.do("/v1/chat/completions", chatBody("oa/m", false), map[string]string{"Idempotency-Key": "shared", "Authorization": "Bearer " + secretB})
	if rB.StatusCode != http.StatusForbidden || strings.Contains(string(bB), rA.Header.Get("X-Request-Id")) {
		t.Fatalf("B: %d %s", rB.StatusCode, bB)
	}
	e.noActiveHolds()
}

func TestPaymentKeyIsPerAgent(t *testing.T) {
	p := newPayEnv(t)
	secretB, _ := p.secondAgent(p.payTo.Hex())

	code, _, ridA := p.pay("echo", "shared")
	if code != 200 {
		t.Fatalf("A: %d", code)
	}
	code, m, ridB := p.payAs(secretB, agent, "echo", "shared")
	if code != 200 {
		t.Fatalf("B reusing A's key: %d %v (want its own payment)", code, m)
	}
	if ridB == ridA || strings.Contains(string(mustJSON(m)), ridA) {
		t.Fatalf("B was shown A's request: %v", m)
	}
	if p.w.SignCount() != 2 || p.chainBal(p.payTo) != 20_000 || p.holdCount() != 2 {
		t.Fatalf("signs %d paid %d holds %d: each agent pays once", p.w.SignCount(), p.chainBal(p.payTo), p.holdCount())
	}
	// Replays: each agent's own is a 409 naming its own request, and nothing is paid again.
	for name, c := range map[string]struct{ secret, rid string }{"A": {p.secret, ridA}, "B": {secretB, ridB}} {
		code, m, _ := p.payAs(c.secret, agent, "echo", "shared")
		orig, _ := m["error"].(map[string]any)["original_request_id"].(string)
		if code != 409 || orig != c.rid {
			t.Fatalf("%s replay: %d %v", name, code, m)
		}
	}
	if p.w.SignCount() != 2 || p.chainBal(p.payTo) != 20_000 {
		t.Fatal("a replay paid again")
	}
	p.noActiveHolds()
}

// B, not allowed to pay, under A's key gets its own refusal.
func TestPaymentKeyIsPerAgentRefusalIsItsOwn(t *testing.T) {
	p := newPayEnv(t)
	secretB, _ := p.secondAgent("") // default scope: no payees
	code, _, ridA := p.pay("echo", "shared")
	if code != 200 {
		t.Fatal(code)
	}
	code, m, _ := p.payAs(secretB, agent, "echo", "shared")
	if code != 403 || strings.Contains(string(mustJSON(m)), ridA) {
		t.Fatalf("B: %d %v", code, m)
	}
	p.noActiveHolds()
}

// A request queued for approval before this change holds its hold under the raw
// client key. The approved replay must find that hold, not make a second one.
func TestApprovedReplayKeepsALegacyHold(t *testing.T) {
	e := newEnv(t, 10*usd, nil)
	est := estimate(chatBody("oa/m", false))
	e.setScope(func(s *policy.Scope) { s.ApprovalThreshold = policy.Limit(est - 1) })
	hdr := map[string]string{"Idempotency-Key": "legacy-1"}
	resp, b := e.do("/v1/chat/completions", chatBody("oa/m", false), hdr)
	m := jsonBody(t, b)
	if resp.StatusCode != 202 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if _, err := e.pool.Exec(context.Background(), `UPDATE holds SET idem_key='legacy-1' WHERE account_id=$1`, e.acct); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.Approvals.Allow(context.Background(), m["approval_id"].(string), "alice"); err != nil {
		t.Fatal(err)
	}
	resp, b = e.do("/v1/chat/completions", chatBody("oa/m", false), hdr)
	if resp.StatusCode != 200 || e.holdCount() != 1 {
		t.Fatalf("%d holds %d %s", resp.StatusCode, e.holdCount(), b)
	}
	got, _ := e.srv.Approvals.Get(context.Background(), m["approval_id"].(string))
	if got.Status != approval.Consumed {
		t.Fatalf("status %s", got.Status)
	}
	e.noActiveHolds()
}
