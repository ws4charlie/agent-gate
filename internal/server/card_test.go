package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"net/http"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/card"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/server"
)

type cardEnv struct {
	*env
	fake *card.Fake
	svc  *card.Service
	card card.Card
}

// newCardEnv starts a gateway with the card side on, backed by the fake rail.
// The agent may buy from "OpenAI" and "Vercel" through tool mercury/card, up to
// $100 a day; a purchase above $50 needs a Gate human; the card is limited to
// $120 a day by Gate.
func newCardEnv(t *testing.T) *cardEnv {
	t.Helper()
	c := &cardEnv{fake: card.NewFake()}
	c.env = newEnv(t, 1000*usd, func(s *server.Server) {
		s.Agents = agents.NewStore(s.Pool)
		s.Approvals = &approval.Queue{Store: approval.NewStore(s.Pool), Ledger: s.Ledger}
		c.svc = &card.Service{Env: "sandbox", Store: card.NewStore(s.Pool), Rail: c.fake, Ledger: s.Ledger.(*ledger.Postgres), Charges: s.Agents, Approvals: s.Approvals.Store}
		s.Cards = c.svc
	})
	c.setScope(func(sc *policy.Scope) {
		sc.Tools, sc.Payees = []string{server.CardTool}, []string{"OpenAI", "Vercel"}
		sc.DailyBudget, sc.ApprovalThreshold = policy.Limit(100*usd), policy.Limit(50*usd)
	})
	var err error
	c.card, err = c.svc.Issue(context.Background(), card.IssueIn{IdemKey: "k-" + uuid.NewString(), AccountID: c.acct, UserID: "u", Nickname: "buyer", Gate: card.GateLimit{Cents: 120_00, Period: card.PeriodDay}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *cardEnv) buy(cardID, amount, merchant, idem string) (int, map[string]any) {
	c.t.Helper()
	body := fmt.Sprintf(`{"card_id":%q,"amount_usd":%q,"merchant":%q,"purpose":"api credits","idempotency_key":%q}`, cardID, amount, merchant, idem)
	resp, raw := c.do("/v1/card/purchases", body, nil)
	m := map[string]any{}
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m
}

func (c *cardEnv) purchase(id string) card.Purchase {
	c.t.Helper()
	p, err := c.svc.Store.Purchase(context.Background(), id)
	if err != nil {
		c.t.Fatal(err)
	}
	return p
}

func TestCardRoutesOffAreNotFound(t *testing.T) {
	e := newEnv(t, usd, nil)
	resp, _ := e.do("/v1/card/purchases", `{}`, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

func TestCardPurchaseAllowedIsExpectedAndMovesNoMoney(t *testing.T) {
	c := newCardEnv(t)
	before := c.balance()
	code, m := c.buy(c.card.ID, "12.50", "OpenAI", "p1")
	if code != http.StatusOK || m["state"] != "expected" || m["decision"] != "allowed" || m["card_last4"] != c.card.Last4 {
		t.Fatalf("%d %v", code, m)
	}
	p := c.purchase(m["purchase_id"].(string))
	if p.AmountCents != 12_50 || p.Merchant != "OpenAI" || p.ExpiresAt == nil {
		t.Fatalf("%+v", p)
	}
	if c.balance() != before {
		t.Fatalf("Gate's ledger moved: %v -> %v", before, c.balance())
	}
	// the same key again is a replay, not a second purchase
	if code, m = c.buy(c.card.ID, "12.50", "OpenAI", "p1"); code != http.StatusOK || m["idempotent_replay"] != true {
		t.Fatalf("%d %v", code, m)
	}
	// and the same key for something else is a conflict
	if code, _ = c.buy(c.card.ID, "13.00", "OpenAI", "p1"); code != http.StatusUnprocessableEntity {
		t.Fatalf("%d", code)
	}
	ps, _ := c.svc.Store.Purchases(context.Background(), 10)
	if len(ps) != 1 {
		t.Fatalf("%d purchases", len(ps))
	}
	evs, _ := c.svc.Store.PurchaseEvents(context.Background(), p.ID)
	if len(evs) != 2 || evs[1].To != card.PurchaseExpected {
		t.Fatalf("%+v", evs)
	}
	// the audit row says expected, with no cost: a card purchase is not Gate-ledger spend
	var status string
	var cost int64
	if err := c.pool.QueryRow(context.Background(), `SELECT status, cost_nanos FROM audit_events WHERE request_id=$1 ORDER BY id DESC LIMIT 1`, "card:"+p.ID).Scan(&status, &cost); err != nil || status != "card_expected" || cost != 0 {
		t.Fatalf("%q %d %v", status, cost, err)
	}
}

func TestCardPurchaseRefusedForBudget(t *testing.T) {
	c := newCardEnv(t)
	for i, amt := range []string{"40", "40"} {
		if code, m := c.buy(c.card.ID, amt, "OpenAI", fmt.Sprintf("ok%d", i)); code != http.StatusOK {
			t.Fatalf("%d %v", code, m)
		}
	}
	code, m := c.buy(c.card.ID, "30", "OpenAI", "over")
	if code != http.StatusTooManyRequests {
		t.Fatalf("%d %v", code, m)
	}
	ps, _ := c.svc.Store.Purchases(context.Background(), 10)
	var refused *card.Purchase
	for i := range ps {
		if ps[i].IdemKey == "over" {
			refused = &ps[i]
		}
	}
	if refused == nil || refused.State != card.PurchaseRefused || refused.Rule != policy.RuleBudgetDaily {
		t.Fatalf("%+v", refused)
	}
	var n int
	_ = c.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE request_id=$1 AND status='card_refused'`, "card:"+refused.ID).Scan(&n)
	if n != 1 {
		t.Fatalf("audit rows for the refusal: %d", n)
	}
	// asking again is answered from the stored refusal
	if code, _ = c.buy(c.card.ID, "30", "OpenAI", "over"); code != http.StatusTooManyRequests {
		t.Fatalf("%d", code)
	}
}

func TestCardPurchaseRefusedByPolicy(t *testing.T) {
	c := newCardEnv(t)
	if code, m := c.buy(c.card.ID, "5", "Unknown Vendor", "v1"); code != http.StatusForbidden || m["error"] == nil {
		t.Fatalf("a merchant outside the payee list: %d %v", code, m)
	}
	c.setScope(func(sc *policy.Scope) { sc.Tools = []string{"something/else"} })
	if code, _ := c.buy(c.card.ID, "5", "OpenAI", "v2"); code != http.StatusForbidden {
		t.Fatalf("a tool outside the scope: %d", code)
	}
}

func TestCardPurchaseNeedsApprovalAboveThreshold(t *testing.T) {
	c := newCardEnv(t)
	code, m := c.buy(c.card.ID, "60", "OpenAI", "big")
	if code != http.StatusAccepted || m["status"] != "approval_required" {
		t.Fatalf("%d %v", code, m)
	}
	aid := m["approval_id"].(string)
	// no bank-side approval step exists for a card: waiting is Gate's alone
	if code, m = c.buy(c.card.ID, "60", "OpenAI", "big"); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, m)
	}
	if _, err := c.srv.Approvals.Allow(context.Background(), aid, "alice"); err != nil {
		t.Fatal(err)
	}
	code, m = c.buy(c.card.ID, "60", "OpenAI", "big")
	if code != http.StatusOK || m["state"] != "expected" {
		t.Fatalf("%d %v", code, m)
	}
	p := c.purchase(m["purchase_id"].(string))
	evs, _ := c.svc.Store.PurchaseEvents(context.Background(), p.ID)
	if len(evs) != 3 || evs[2].Actor != "gate-approver:alice" {
		t.Fatalf("%+v", evs)
	}
	// the approval is spent: one execution
	if code, m = c.buy(c.card.ID, "60", "OpenAI", "big"); code != http.StatusOK || m["idempotent_replay"] != true {
		t.Fatalf("%d %v", code, m)
	}
}

func TestCardPurchaseDeniedApprovalFreesTheHold(t *testing.T) {
	c := newCardEnv(t)
	_, m := c.buy(c.card.ID, "60", "OpenAI", "big")
	if _, err := c.srv.Approvals.Deny(context.Background(), m["approval_id"].(string), "alice"); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.buy(c.card.ID, "60", "OpenAI", "big"); code != http.StatusForbidden {
		t.Fatalf("%d", code)
	}
}

func TestCardPurchaseGateLimitIsAPolicyNumber(t *testing.T) {
	c := newCardEnv(t)
	c.setScope(func(sc *policy.Scope) {
		sc.Tools, sc.Payees = []string{server.CardTool}, []string{"OpenAI", "Vercel"}
		sc.DailyBudget, sc.ApprovalThreshold = policy.Limit(1000*usd), policy.Limit(500*usd)
	})
	if code, m := c.buy(c.card.ID, "100", "OpenAI", "a"); code != http.StatusOK {
		t.Fatalf("%d %v", code, m)
	}
	code, m := c.buy(c.card.ID, "30", "OpenAI", "b") // 130 > Gate's $120 for this card
	if code != http.StatusTooManyRequests {
		t.Fatalf("%d %v", code, m)
	}
	if e, _ := m["error"].(map[string]any); e == nil || e["code"] != card.RuleCardLimit {
		t.Fatalf("%v", m)
	}
}

func TestCardPurchaseUnknownOrForeignOrFrozenCard(t *testing.T) {
	c := newCardEnv(t)
	if code, _ := c.buy("no-such-card", "5", "OpenAI", "x"); code != http.StatusNotFound {
		t.Fatalf("%d", code)
	}
	other, err := c.led.CreateAccount(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	fc, _ := c.fake.Issue(context.Background(), card.IssueReq{UserID: "u"})
	if _, err := c.svc.Register(context.Background(), other, fc.ID, card.KindDebitVirtual, card.GateLimit{}); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.buy(fc.ID, "5", "OpenAI", "y"); code != http.StatusNotFound {
		t.Fatalf("another account's card must read as not found: %d", code)
	}
	// a frozen card is refused
	_, err = c.pool.Exec(context.Background(), `UPDATE cards SET status='frozen' WHERE id=$1`, c.card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if code, m := c.buy(c.card.ID, "5", "OpenAI", "z"); code != http.StatusForbidden {
		t.Fatalf("%d %v", code, m)
	}
}

func TestCardPurchaseBadRequests(t *testing.T) {
	c := newCardEnv(t)
	for name, body := range map[string]string{
		"no merchant": fmt.Sprintf(`{"card_id":%q,"amount_usd":"5","idempotency_key":"k"}`, c.card.ID),
		"half a cent": fmt.Sprintf(`{"card_id":%q,"amount_usd":"5.005","merchant":"OpenAI","idempotency_key":"k"}`, c.card.ID),
		"zero":        fmt.Sprintf(`{"card_id":%q,"amount_usd":"0","merchant":"OpenAI","idempotency_key":"k"}`, c.card.ID),
		"no key":      fmt.Sprintf(`{"card_id":%q,"amount_usd":"5","merchant":"OpenAI"}`, c.card.ID),
		"not json":    `x`,
	} {
		if resp, _ := c.do("/v1/card/purchases", body, nil); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
}

// The whole path: a purchase Gate allowed, a swipe at the bank, the reconciler.
func TestCardPurchaseThenSwipeIsMatched(t *testing.T) {
	c := newCardEnv(t)
	_, m := c.buy(c.card.ID, "12.50", "OpenAI", "p1")
	id := m["purchase_id"].(string)
	c.fake.AddTxn(card.Txn{CardID: c.card.ID, Cents: 12_50, Merchant: "OPENAI", At: time.Now().Add(time.Minute)})
	c.fake.AddTxn(card.Txn{CardID: c.card.ID, Cents: 77_00, Merchant: "Nobody Approved This", At: time.Now().Add(time.Minute)})
	rep, err := c.svc.Reconcile(context.Background())
	if err != nil || rep.Matched != 1 || rep.Unmatched != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if c.purchase(id).State != card.PurchaseMatched {
		t.Fatal("not matched")
	}
}

// P1: the ledger's own audit (I1 to I3) must hold after card purchases: a
// marker hold has the hold entry every hold has.
func (c *cardEnv) ledgerAudit() {
	c.t.Helper()
	if err := c.led.Audit(context.Background()); err != nil {
		c.t.Fatalf("ledger audit: %v", err)
	}
}

func TestCardLedgerAuditHolds(t *testing.T) {
	c := newCardEnv(t)
	c.buy(c.card.ID, "40", "OpenAI", "a")
	c.buy(c.card.ID, "30", "Nobody", "b") // refused: its marker hold is released
	_, m := c.buy(c.card.ID, "60", "OpenAI", "big")
	_, _ = c.srv.Approvals.Deny(context.Background(), m["approval_id"].(string), "alice")
	c.fake.AddTxn(card.Txn{CardID: c.card.ID, Cents: 40_00, Merchant: "OpenAI", At: time.Now().Add(time.Minute)})
	if _, err := c.svc.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.ledgerAudit()
}

// P1: an idempotency key belongs to one agent. A second agent in the same
// account that sends the first one's key gets its own decision.
func TestCardIdempotencyKeyIsPerAgent(t *testing.T) {
	c := newCardEnv(t)
	if code, m := c.buy(c.card.ID, "10", "OpenAI", "shared"); code != http.StatusOK {
		t.Fatalf("%d %v", code, m)
	}
	sc := policy.DefaultScope()
	sc.Tools, sc.Payees = []string{server.CardTool}, []string{"Vercel"} // B may not buy from OpenAI
	sc.Stamp()
	secret, _, err := c.srv.Agents.Create(context.Background(), c.acct, "agent-b", sc)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"card_id":%q,"amount_usd":"10","merchant":"OpenAI","purpose":"api credits","idempotency_key":"shared"}`, c.card.ID)
	resp, raw := c.do("/v1/card/purchases", body, map[string]string{"Authorization": "Bearer " + secret})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("agent B got %d %s: it must be decided on its own scope, not handed A's purchase", resp.StatusCode, raw)
	}
	var n int
	_ = c.pool.QueryRow(context.Background(), `SELECT count(DISTINCT agent_id) FROM card_purchases WHERE idem_key='shared'`).Scan(&n)
	if n != 2 {
		t.Fatalf("%d agents have a purchase under the key, want 2", n)
	}
	c.ledgerAudit()
}

// P2: a replay of a purchase that failed or expired says so, never 200.
func TestCardReplayOfFailedOrExpiredPurchase(t *testing.T) {
	c := newCardEnv(t)
	_, m := c.buy(c.card.ID, "60", "OpenAI", "big")
	// the approval is denied; the sweep fails the purchase; asking again says so
	if _, err := c.srv.Approvals.Deny(context.Background(), m["approval_id"].(string), "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.svc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.buy(c.card.ID, "60", "OpenAI", "big"); code != http.StatusForbidden {
		t.Fatalf("denied: %d", code)
	}
	// an allowed purchase that expires
	_, m = c.buy(c.card.ID, "10", "OpenAI", "e")
	if _, err := c.pool.Exec(context.Background(), `UPDATE card_purchases SET expires_at = now() - interval '1 minute' WHERE id=$1`, m["purchase_id"]); err != nil {
		t.Fatal(err)
	}
	if _, err := c.svc.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.buy(c.card.ID, "10", "OpenAI", "e"); code != http.StatusGone {
		t.Fatalf("expired: %d", code)
	}
	// a failed one
	_, m = c.buy(c.card.ID, "60", "OpenAI", "f")
	_, _ = c.pool.Exec(context.Background(), `UPDATE card_purchases SET updated_at = now() - interval '1 hour' WHERE idem_key='f'`)
	_, _ = c.pool.Exec(context.Background(), `UPDATE approvals SET expires_at = now() - interval '1 minute' WHERE idem_key='f'`)
	_ = m
	if _, err := c.svc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.buy(c.card.ID, "60", "OpenAI", "f"); code != http.StatusConflict {
		t.Fatalf("failed: %d", code)
	}
	c.ledgerAudit()
}

// P2: a card frozen at Mercury is seen before the purchase once the stored
// status is old.
func TestCardPurchaseRefreshesAStaleStatus(t *testing.T) {
	c := newCardEnv(t)
	c.fake.SetStatus(c.card.ID, "frozen")
	if code, _ := c.buy(c.card.ID, "5", "OpenAI", "x1"); code != http.StatusOK {
		t.Fatalf("a fresh stored status is used: %d", code)
	}
	if _, err := c.pool.Exec(context.Background(), `UPDATE cards SET updated_at = now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if code, m := c.buy(c.card.ID, "5", "OpenAI", "x2"); code != http.StatusForbidden {
		t.Fatalf("%d %v", code, m)
	}
}

// P2/3: a replay never reuses a released hold.
func TestCardReplayNeverReusesAReleasedHold(t *testing.T) {
	c := newCardEnv(t)
	ctx := context.Background()
	if code, _ := c.buy(c.card.ID, "60", "OpenAI", "big"); code != http.StatusAccepted {
		t.Fatalf("%d", code)
	}
	var hold string
	if err := c.pool.QueryRow(ctx, `SELECT hold_id FROM card_purchases WHERE idem_key='big'`).Scan(&hold); err != nil {
		t.Fatal(err)
	}
	if _, err := c.pool.Exec(ctx, `DELETE FROM approvals`); err != nil { // the queue step never happened
		t.Fatal(err)
	}
	if _, err := c.led.Release(ctx, hold, "release:"+hold, "test"); err != nil {
		t.Fatal(err)
	}
	if code, m := c.buy(c.card.ID, "60", "OpenAI", "big"); code != http.StatusConflict {
		t.Fatalf("%d %v", code, m)
	}
	var st string
	_ = c.pool.QueryRow(ctx, `SELECT state FROM card_purchases WHERE idem_key='big'`).Scan(&st)
	if st != "failed" {
		t.Fatalf("state %s", st)
	}
	c.ledgerAudit()
}
