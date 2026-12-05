package card

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/bank"
	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

func ptime(t time.Time) *time.Time { return &t }

// ---- the matcher, with no database ----

func TestMatch(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	exp := func(id, card string, cents int64, merchant string, at time.Time) Purchase {
		return Purchase{ID: id, CardID: card, AmountCents: cents, Merchant: merchant, State: PurchaseExpected, ExpectedAt: ptime(at), ExpiresAt: ptime(at.Add(DefaultWindow))}
	}
	swipe := func(card string, cents int64, merchant string, at time.Time) Txn {
		return Txn{ID: "t", CardID: card, Cents: cents, Merchant: merchant, At: at}
	}
	cases := []struct {
		name  string
		cands []Purchase
		txn   Txn
		want  int
	}{
		{"card, amount and window agree", []Purchase{exp("a", "c1", 1250, "OpenAI", t0)}, swipe("c1", 1250, "OPENAI *CHATGPT", t0.Add(time.Hour)), 0},
		{"no merchant from the bank still matches", []Purchase{exp("a", "c1", 1250, "OpenAI", t0)}, swipe("c1", 1250, "", t0.Add(time.Hour)), 0},
		{"a different merchant does not match", []Purchase{exp("a", "c1", 1250, "OpenAI", t0)}, swipe("c1", 1250, "Acme Hardware", t0.Add(time.Hour)), -1},
		{"a different card does not match", []Purchase{exp("a", "c1", 1250, "OpenAI", t0)}, swipe("c2", 1250, "OpenAI", t0.Add(time.Hour)), -1},
		{"a different amount does not match", []Purchase{exp("a", "c1", 1250, "OpenAI", t0)}, swipe("c1", 1251, "OpenAI", t0.Add(time.Hour)), -1},
		{"a swipe before the approval does not match", []Purchase{exp("a", "c1", 1250, "OpenAI", t0)}, swipe("c1", 1250, "OpenAI", t0.Add(-time.Hour)), -1},
		{"a clock skew of a minute is fine", []Purchase{exp("a", "c1", 1250, "OpenAI", t0)}, swipe("c1", 1250, "OpenAI", t0.Add(-time.Minute)), 0},
		{"a swipe after the window does not match", []Purchase{exp("a", "c1", 1250, "OpenAI", t0)}, swipe("c1", 1250, "OpenAI", t0.Add(DefaultWindow+time.Second)), -1},
		{"two of the same amount: the oldest first", []Purchase{exp("a", "c1", 500, "", t0), exp("b", "c1", 500, "", t0.Add(time.Minute))}, swipe("c1", 500, "", t0.Add(time.Hour)), 0},
		{"two of the same amount: the merchant picks", []Purchase{exp("a", "c1", 500, "Vercel", t0), exp("b", "c1", 500, "Anthropic", t0.Add(time.Minute))}, swipe("c1", 500, "ANTHROPIC PBC", t0.Add(time.Hour)), 1},
		{"a matched purchase is not a candidate", []Purchase{{ID: "a", CardID: "c1", AmountCents: 500, State: PurchaseMatched, ExpectedAt: ptime(t0), ExpiresAt: ptime(t0.Add(time.Hour))}}, swipe("c1", 500, "", t0), -1},
	}
	for _, c := range cases {
		if got := Match(c.cands, c.txn); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestPeriodStart(t *testing.T) {
	wed := time.Date(2026, 12, 2, 15, 4, 0, 0, time.UTC) // a Wednesday
	for period, want := range map[string]time.Time{
		PeriodDay:   time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		PeriodWeek:  time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), // Monday
		PeriodMonth: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	} {
		if got := periodStart(period, wed); !got.Equal(want) {
			t.Errorf("%s: %v, want %v", period, got, want)
		}
	}
}

func TestStateMachine(t *testing.T) {
	for _, s := range []PurchaseState{PurchaseRefused, PurchaseMatched, PurchaseExpired, PurchaseFailed} {
		if !s.Final() {
			t.Errorf("%s should be final", s)
		}
		for _, to := range []PurchaseState{PurchaseExpected, PurchaseMatched, PurchaseExpired, PurchaseRefused} {
			if allowed(s, to) {
				t.Errorf("%s -> %s must not be allowed", s, to)
			}
		}
	}
	if !allowed(PurchaseExpected, PurchaseMatched) || allowed(PurchaseExpected, PurchaseRefused) {
		t.Error("expected may be matched or expire, never refused")
	}
}

// ---- with a database ----

type rig struct {
	t     *testing.T
	pool  *pgxpool.Pool
	fake  *Fake
	svc   *Service
	acct  string
	agent agents.Agent
	logs  *bytes.Buffer
	clock atomic.Int64
}

func newRig(t *testing.T) *rig {
	t.Helper()
	// A small pool on purpose, as bank's tests have used since T16: code that
	// holds a connection and asks the pool for another deadlocks here on any
	// machine, not only on a CI runner with few CPUs.
	cfg := dbtest.New(t).Config()
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	led := ledger.New(pool)
	acct, err := led.CreateAccount(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	ag := agents.NewStore(pool)
	_, a, err := ag.Create(context.Background(), acct, "bot", policy.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, pool: pool, fake: NewFake(), acct: acct, agent: a, logs: &bytes.Buffer{}}
	r.clock.Store(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixNano())
	st := NewStore(pool)
	st.SetClock(r.now)
	r.svc = &Service{Store: st, Rail: r.fake, Charges: ag, Ledger: led, Approvals: r.approvals(), Env: "sandbox", Now: r.now,
		Log: slog.New(slog.NewTextHandler(r.logs, nil))}
	return r
}

// approvals is the only way a card test makes an approval store: on the rig
// clock, so expiry never depends on the date the test runs (see
// TestApprovalStoresUseTheRigClock).
func (r *rig) approvals() *approval.Store {
	s := approval.NewStore(r.pool)
	s.SetClock(r.now)
	return s
}

func (r *rig) now() time.Time          { return time.Unix(0, r.clock.Load()).UTC() }
func (r *rig) advance(d time.Duration) { r.clock.Add(int64(d)) }

var seq atomic.Int64

// purchase makes an allowed purchase the way the route does: a marker hold, a
// budget charge on it, and the claim moved to expected.
func (r *rig) purchase(cardID string, cents int64, merchant string) Purchase {
	r.t.Helper()
	ctx := context.Background()
	key := fmt.Sprintf("k%d", seq.Add(1))
	hold, err := r.svc.Store.MarkerHold(ctx, r.acct, r.agent.ID, key, 8*24*time.Hour)
	if err != nil {
		r.t.Fatal(err)
	}
	if rule, err := agents.NewStore(r.pool).Charge(ctx, agents.ChargeReq{HoldID: hold, AgentID: r.agent.ID, Amount: moneyOf(cents)}); err != nil || rule != "" {
		r.t.Fatalf("charge: %q %v", rule, err)
	}
	p, _, err := r.svc.Store.CreatePurchase(ctx, Purchase{AccountID: r.acct, AgentID: r.agent.ID, CardID: cardID, IdemKey: key, Fingerprint: key,
		AmountCents: cents, Merchant: merchant, State: PurchaseReceived, HoldID: hold}, "test", nil)
	if err != nil {
		r.t.Fatal(err)
	}
	p, _, err = r.svc.Store.Transition(ctx, p.ID, PurchaseExpected, "test", nil, Change{}, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	return p
}

func (r *rig) debitCard() Card {
	r.t.Helper()
	c, err := r.svc.Issue(context.Background(), IssueIn{IdemKey: "k-" + uuid.NewString(), AccountID: r.acct, Nickname: "t", UserID: "u", LimitCents: 100_00, Period: PeriodMonth})
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

func (r *rig) state(id string) PurchaseState {
	r.t.Helper()
	p, err := r.svc.Store.Purchase(context.Background(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	return p.State
}

func (r *rig) reconcile() Report {
	r.t.Helper()
	rep, err := r.svc.Reconcile(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

func (r *rig) budgetSpent() int64 {
	var n int64
	_ = r.pool.QueryRow(context.Background(), `SELECT COALESCE(sum(spent_nanos),0)::bigint FROM budget_windows WHERE agent_id=$1 AND window_key LIKE 'day:%'`, r.agent.ID).Scan(&n)
	return n
}

func TestReconcileMatched(t *testing.T) {
	r := newRig(t)
	c := r.debitCard()
	p := r.purchase(c.ID, 12_50, "OpenAI")
	r.fake.AddTxn(Txn{CardID: c.ID, Cents: 12_50, Merchant: "OPENAI *CHATGPT", At: r.now().Add(time.Hour)})
	r.advance(2 * time.Hour)
	rep := r.reconcile()
	if rep.Matched != 1 || rep.Unmatched != 0 || r.state(p.ID) != PurchaseMatched {
		t.Fatalf("report %+v, state %s", rep, r.state(p.ID))
	}
	// the budget holds the real amount
	if got, want := r.budgetSpent(), int64(moneyOf(12_50)); got != want {
		t.Errorf("budget spent %d, want %d", got, want)
	}
	// a second pass changes nothing
	if rep := r.reconcile(); rep.Matched+rep.Unmatched+rep.Expired != 0 {
		t.Errorf("second pass %+v", rep)
	}
	var events, swipeEvents int
	_ = r.pool.QueryRow(context.Background(), `SELECT count(*) FROM card_purchase_events WHERE purchase_id=$1`, p.ID).Scan(&events)
	_ = r.pool.QueryRow(context.Background(), `SELECT count(*) FROM card_swipe_events`).Scan(&swipeEvents)
	if events != 3 || swipeEvents != 1 { // received, expected, matched
		t.Errorf("events %d, swipe events %d", events, swipeEvents)
	}
	var audits int
	_ = r.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE request_id=$1`, "card:"+p.ID).Scan(&audits)
	if audits != 3 {
		t.Errorf("audit rows for the purchase: %d", audits)
	}
}

func TestReconcileUnmatchedSwipe(t *testing.T) {
	r := newRig(t)
	c := r.debitCard()
	r.fake.AddTxn(Txn{ID: "txn-1", CardID: c.ID, Cents: 99_00, Merchant: "Somewhere", At: r.now()})
	rep := r.reconcile()
	if rep.Unmatched != 1 || rep.Matched != 0 {
		t.Fatalf("report %+v", rep)
	}
	if !strings.Contains(r.logs.String(), "never approved") {
		t.Error("an unmatched swipe must be logged as an alert")
	}
	sw, err := r.svc.Store.Swipes(context.Background(), true, 10)
	if err != nil || len(sw) != 1 || sw[0].TxnID != "txn-1" {
		t.Fatalf("swipes %v %v", sw, err)
	}
	var audits int
	_ = r.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE request_id='cardswipe:txn-1' AND status='card_swipe_unmatched'`).Scan(&audits)
	if audits != 1 {
		t.Errorf("audit rows: %d", audits)
	}
	// seen again: no second alert, no second event
	if rep := r.reconcile(); rep.Unmatched != 0 {
		t.Errorf("the same swipe alerted twice: %+v", rep)
	}
	// a swipe on a card Gate does not know at all is unmatched too
	r.fake.AddTxn(Txn{ID: "txn-2", CardID: "not-ours", Cents: 5_00, At: r.now()})
	if rep := r.reconcile(); rep.UnknownCard != 1 || rep.Unmatched != 0 {
		t.Errorf("unknown card: %+v", rep)
	}
	if !strings.Contains(r.logs.String(), "never registered") {
		t.Error("a swipe on an unregistered card has its own alert")
	}
}

func TestReconcilePurchaseWithNoSwipeYet(t *testing.T) {
	r := newRig(t)
	c := r.debitCard()
	p := r.purchase(c.ID, 20_00, "Vercel")
	r.advance(24 * time.Hour)
	if rep := r.reconcile(); rep.Matched+rep.Unmatched+rep.Expired != 0 || r.state(p.ID) != PurchaseExpected {
		t.Fatalf("a purchase with no swipe yet must wait: %+v, %s", rep, r.state(p.ID))
	}
	if r.budgetSpent() != int64(moneyOf(20_00)) {
		t.Errorf("the budget keeps the estimate while the purchase waits: %d", r.budgetSpent())
	}
	r.advance(DefaultWindow)
	if rep := r.reconcile(); rep.Expired != 1 || r.state(p.ID) != PurchaseExpired {
		t.Fatalf("after the window it expires: %+v, %s", rep, r.state(p.ID))
	}
	if r.budgetSpent() != 0 {
		t.Errorf("an expired purchase gives its budget estimate back: %d", r.budgetSpent())
	}
	// a swipe that comes after the window is the alert, not a late match
	r.fake.AddTxn(Txn{CardID: c.ID, Cents: 20_00, Merchant: "Vercel", At: r.now()})
	if rep := r.reconcile(); rep.Unmatched != 1 {
		t.Errorf("late swipe: %+v", rep)
	}
}

func TestReconcileTwoPurchasesSameAmount(t *testing.T) {
	r := newRig(t)
	c := r.debitCard()
	a := r.purchase(c.ID, 10_00, "Vercel")
	r.advance(time.Minute)
	b := r.purchase(c.ID, 10_00, "Vercel")
	r.advance(time.Minute)
	// one swipe: the older purchase is matched, the newer one still waits
	r.fake.AddTxn(Txn{ID: "s1", CardID: c.ID, Cents: 10_00, Merchant: "VERCEL INC", At: r.now()})
	if rep := r.reconcile(); rep.Matched != 1 || r.state(a.ID) != PurchaseMatched || r.state(b.ID) != PurchaseExpected {
		t.Fatalf("%+v a=%s b=%s", rep, r.state(a.ID), r.state(b.ID))
	}
	// the second swipe takes the second purchase, and a third swipe has no purchase left
	r.advance(time.Minute)
	r.fake.AddTxn(Txn{ID: "s2", CardID: c.ID, Cents: 10_00, Merchant: "VERCEL INC", At: r.now()})
	r.advance(time.Minute)
	r.fake.AddTxn(Txn{ID: "s3", CardID: c.ID, Cents: 10_00, Merchant: "VERCEL INC", At: r.now()})
	rep := r.reconcile()
	if rep.Matched != 1 || rep.Unmatched != 1 || r.state(b.ID) != PurchaseMatched {
		t.Fatalf("%+v b=%s", rep, r.state(b.ID))
	}
	if r.budgetSpent() != int64(moneyOf(20_00)) {
		t.Errorf("budget %d", r.budgetSpent())
	}
}

func TestChainsAreAppendOnly(t *testing.T) {
	r := newRig(t)
	c := r.debitCard()
	p := r.purchase(c.ID, 5_00, "X")
	r.fake.AddTxn(Txn{ID: "s", CardID: c.ID, Cents: 5_00, At: r.now()})
	r.reconcile()
	for _, q := range []string{
		`UPDATE card_purchase_events SET actor='x'`, `DELETE FROM card_purchase_events`, `TRUNCATE card_purchase_events`,
		`UPDATE card_swipe_events SET actor='x'`, `DELETE FROM card_swipe_events`, `TRUNCATE card_swipe_events`,
	} {
		if _, err := r.pool.Exec(context.Background(), q); err == nil {
			t.Errorf("%s must be rejected (purchase %s)", q, p.ID)
		}
	}
}

func TestGateLimitIsCountedPerPeriod(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c, err := r.svc.Issue(ctx, IssueIn{IdemKey: "k-" + uuid.NewString(), AccountID: r.acct, UserID: "u", Gate: GateLimit{Cents: 30_00, Period: PeriodDay}})
	if err != nil {
		t.Fatal(err)
	}
	r.purchase(c.ID, 20_00, "A")
	// the next one would take the card past Gate's limit
	hold, _ := r.svc.Store.MarkerHold(ctx, r.acct, r.agent.ID, "over", time.Hour)
	p, _, err := r.svc.Store.CreatePurchase(ctx, Purchase{AccountID: r.acct, AgentID: r.agent.ID, CardID: c.ID, IdemKey: "over", Fingerprint: "o", AmountCents: 15_00,
		Merchant: "B", State: PurchaseReceived, HoldID: hold}, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.svc.Store.Transition(ctx, p.ID, PurchaseExpected, "test", nil, Change{}, nil); !errors.Is(err, ErrGateLimit) {
		t.Fatalf("want ErrGateLimit, got %v", err)
	}
	if r.state(p.ID) != PurchaseReceived {
		t.Error("a refused expect leaves the purchase where it was")
	}
	// the next day the window is empty again
	r.advance(24 * time.Hour)
	if _, _, err := r.svc.Store.Transition(ctx, p.ID, PurchaseExpected, "test", nil, Change{}, nil); err != nil {
		t.Fatalf("next day: %v", err)
	}
}

// ---- issuance and registration ----

func TestIssueRefusedOffSandbox(t *testing.T) {
	r := newRig(t)
	r.svc.Env = "production"
	if _, err := r.svc.Issue(context.Background(), IssueIn{IdemKey: "k-" + uuid.NewString(), AccountID: r.acct, UserID: "u"}); !errors.Is(err, ErrNotSandbox) {
		t.Fatalf("want ErrNotSandbox, got %v", err)
	}
	m, err := NewMercury(MercuryConfig{BaseURL: "https://api.mercury.com/api/v1/", AccountID: "a", Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Issue(context.Background(), IssueReq{UserID: "u"}); !errors.Is(err, ErrNotSandbox) {
		t.Fatalf("the Mercury rail must refuse too: %v", err)
	}
}

func TestIssueRecordsWhatMercuryReadsBack(t *testing.T) {
	r := newRig(t)
	c := r.debitCard()
	if c.Kind != KindDebitVirtual || c.IssuedBy != IssuedByGate || c.Env != "sandbox" || len(c.Last4) != 4 {
		t.Errorf("%+v", c)
	}
	if c.MercuryLimitCents == nil || *c.MercuryLimitCents != 100_00 || c.MercuryInterval != "monthly" {
		t.Errorf("limit as read back: %v %q", c.MercuryLimitCents, c.MercuryInterval)
	}
}

func TestRegisterAgentCard(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ac := r.fake.AddAgentCard(BankCard{Last4: "9876", Nickname: "buyer"})
	c, err := r.svc.Register(ctx, r.acct, ac.ID, KindAgentCard, GateLimit{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind != KindAgentCard || c.IssuedBy != IssuedByPerson || c.Last4 != "9876" {
		t.Errorf("%+v", c)
	}
	// registering it as the other kind, or an ordinary card as an Agent Card, is refused
	if _, err := r.svc.Register(ctx, r.acct, ac.ID, KindDebitVirtual, GateLimit{}); err == nil {
		t.Error("an Agent Card registered as a debit card")
	}
	dc, _ := r.fake.Issue(ctx, IssueReq{UserID: "u"})
	if _, err := r.svc.Register(ctx, r.acct, dc.ID, KindAgentCard, GateLimit{}); err == nil {
		t.Error("a debit card registered as an Agent Card")
	}
	if _, err := r.svc.Register(ctx, r.acct, "no-such-card", KindAgentCard, GateLimit{}); err == nil {
		t.Error("a card Mercury does not have")
	}
}

// The Rail has no way to issue an Agent Card or to change a limit or a freeze:
// this is the whole surface, so a new method here is a decision to review.
func TestRailSurface(t *testing.T) {
	var _ interface {
		Issue(context.Context, IssueReq) (BankCard, error)
		Get(context.Context, string) (BankCard, error)
		Txns(context.Context, time.Time) ([]Txn, error)
	} = Rail(nil)
	_ = bank.IsSandbox
}

// ---- no card number, CVV or expiry, ever ----

const (
	testPAN = "4111111111111111"
	testCVC = "86190" // five digits, so a random uuid or timestamp in a dump cannot contain it by chance
)

// mercuryStub answers like Mercury's card API, and, to be hard on Gate, puts
// the full number, the CVC and the expiry into every card response, as if the
// API returned them on create and get.
func mercuryStub(t *testing.T) *httptest.Server {
	t.Helper()
	const cardJSON = `{"id":"c0ffee00-0000-4000-8000-000000000001","accountId":"a","budgets":[],"categoryLocks":[],"createdAt":"2026-12-01T12:00:00Z",
		"expiration":{"month":9,"year":2031},"isAgentCard":false,"isSingleUse":false,"kind":"debit","lastFour":"1111","nameOnCard":"A B",
		"nickname":"test","spendLimit":{"amountCents":10000,"interval":"monthly"},"spendLimitType":"cardLimit","status":"active","type":"virtual",
		"updatedAt":"2026-12-01T12:00:00Z","userId":"u","cardNumber":"` + testPAN + `","cvc":"` + testCVC + `","pan":"` + testPAN + `","cvv":"` + testCVC + `"}`
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/cards") && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cards") {
			_, _ = w.Write([]byte(cardJSON))
			return
		}
		if strings.Contains(r.URL.Path, "/cards/") {
			if strings.Contains(r.URL.Path, "bad") { // an error body that carries card data
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"bad card ` + testPAN + `"}`))
				return
			}
			_, _ = w.Write([]byte(cardJSON))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

func TestNoNumberCVVOrExpiryIsStoredOrLogged(t *testing.T) {
	srv := mercuryStub(t)
	defer srv.Close()
	r := newRig(t)
	m, err := NewMercury(MercuryConfig{BaseURL: srv.URL, AccountID: "acct", Token: "tok-not-a-secret"})
	if err != nil {
		t.Fatal(err)
	}
	m.base = bank.SandboxBaseURL // the stub stands in for the sandbox; the client still talks to the stub
	r.svc.Rail = m
	ctx := context.Background()

	c, err := r.svc.Issue(ctx, IssueIn{IdemKey: "k-" + uuid.NewString(), AccountID: r.acct, Nickname: "test", UserID: "u", LimitCents: 100_00, Period: PeriodMonth})
	if err != nil {
		t.Fatal(err)
	}
	if c.Last4 != "1111" {
		t.Fatalf("last4 %q", c.Last4)
	}
	if _, err := r.svc.Register(ctx, r.acct, "c0ffee00-0000-4000-8000-000000000001", KindDebitVirtual, GateLimit{}); err != nil {
		t.Fatal(err)
	}
	_, regErr := r.svc.Register(ctx, r.acct, "bad", KindDebitVirtual, GateLimit{})
	if regErr == nil {
		t.Fatal("expected an error for the bad card")
	}
	// a purchase and its reconciliation too: every table is read back below
	p := r.purchase(c.ID, 12_00, "OpenAI")
	r.fake.AddTxn(Txn{CardID: c.ID, Cents: 12_00, Merchant: "OpenAI", At: r.now()})
	r.svc.Rail = r.fake
	r.reconcile()
	_ = p

	// Bare "2031" is not searched for: a uuid group can be 2031. The forms a leak
	// would take are: the expiry as JSON, as month/year, or the number in pieces.
	secrets := []string{testPAN, testCVC, `"year":2031`, `"year": 2031`, "09/31", "09/2031", "4111 1111"}
	check := func(where, text string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%s holds %q", where, s)
			}
		}
	}
	check("logs", r.logs.String())
	check("the error of a bad card", regErr.Error())
	// every row of every card table, and the audit log, as text
	for _, table := range []string{"cards", "card_purchases", "card_purchase_events", "card_swipes", "card_swipe_events", "audit_events"} {
		var dump string
		if err := r.pool.QueryRow(ctx, `SELECT COALESCE(string_agg(t::text, E'\n'), '') FROM `+table+` t`).Scan(&dump); err != nil {
			t.Fatal(err)
		}
		if dump == "" {
			t.Errorf("%s is empty: the check proves nothing", table)
		}
		check(table, dump)
	}
	// and there is no column that could hold one
	rows, err := r.pool.Query(ctx, `SELECT table_name, column_name FROM information_schema.columns
		WHERE table_name IN ('cards','card_purchases','card_swipes') AND column_name ~* '(^pan|number|cvc|cvv|expiration|expiry)'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var tb, col string
		_ = rows.Scan(&tb, &col)
		t.Errorf("%s.%s looks like card data", tb, col)
	}
}

func moneyOf(cents int64) money.Nanos { return money.Nanos(cents * 10_000_000) }

func (r *rig) ledgerAudit() {
	r.t.Helper()
	if err := ledger.New(r.pool).Audit(context.Background()); err != nil {
		r.t.Fatalf("ledger audit: %v", err)
	}
}

// P1: the ledger's audit holds after a purchase, a match and an expiry.
func TestLedgerAuditHoldsAfterCardPurchases(t *testing.T) {
	r := newRig(t)
	c := r.debitCard()
	r.purchase(c.ID, 10_00, "A")
	r.purchase(c.ID, 20_00, "B")
	r.fake.AddTxn(Txn{CardID: c.ID, Cents: 10_00, Merchant: "A", At: r.now().Add(time.Minute)})
	r.advance(time.Hour)
	r.reconcile()
	r.advance(DefaultWindow)
	r.reconcile()
	r.ledgerAudit()
}

// P1: two reconcilers at once, one purchase, two swipes of the same amount:
// exactly one swipe is matched, the other is unmatched and alerts once.
func TestConcurrentReconcileNeverDoubleMatches(t *testing.T) {
	r := newRig(t)
	c := r.debitCard()
	p := r.purchase(c.ID, 10_00, "Vercel")
	r.fake.AddTxn(Txn{ID: "s1", CardID: c.ID, Cents: 10_00, Merchant: "Vercel", At: r.now().Add(time.Minute)})
	r.fake.AddTxn(Txn{ID: "s2", CardID: c.ID, Cents: 10_00, Merchant: "Vercel", At: r.now().Add(2 * time.Minute)})
	r.advance(time.Hour)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.svc.Reconcile(context.Background()); err != nil { // a pass that finds the lock taken skips: fine
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if rep := r.reconcile(); rep.Skipped || rep.Matched+rep.Unmatched+rep.UnknownCard+rep.Expired != 0 {
		t.Errorf("one more sequential pass must change nothing: %+v", rep)
	}
	var matched, unmatched int
	_ = r.pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE result='matched'), count(*) FILTER (WHERE result='unmatched') FROM card_swipes`).Scan(&matched, &unmatched)
	if matched != 1 || unmatched != 1 {
		t.Fatalf("matched %d, unmatched %d", matched, unmatched)
	}
	if got := strings.Count(r.logs.String(), "never approved"); got != 1 {
		t.Errorf("the unmatched swipe alerted %d times", got)
	}
	var onP int
	_ = r.pool.QueryRow(context.Background(), `SELECT count(*) FROM card_swipes WHERE purchase_id=$1`, p.ID).Scan(&onP)
	if onP != 1 || r.state(p.ID) != PurchaseMatched {
		t.Errorf("purchase has %d swipes, state %s", onP, r.state(p.ID))
	}
	r.ledgerAudit()
}

// ---- fix1 ----

// P2: the ledger's own reconciler leaves the marker hold of a purchase that
// has not ended alone, so a late swipe is still counted in the budget.
func TestLedgerReconcilerLeavesOpenPurchaseHoldsAlone(t *testing.T) {
	r := newRig(t)
	c := r.debitCard()
	p := r.purchase(c.ID, 10_00, "A")
	led := ledger.New(r.pool)
	if _, err := led.Reconcile(context.Background(), nil, time.Now().Add(365*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var st string
	_ = r.pool.QueryRow(context.Background(), `SELECT status FROM holds WHERE id=$1`, p.HoldID).Scan(&st)
	if st != "active" || r.budgetSpent() != int64(moneyOf(10_00)) {
		t.Fatalf("hold %s, budget %d: the swipe may still come", st, r.budgetSpent())
	}
	r.advance(DefaultWindow + time.Hour)
	r.reconcile() // the purchase expires and frees its own hold
	if r.state(p.ID) != PurchaseExpired {
		t.Fatal(r.state(p.ID))
	}
	_ = r.pool.QueryRow(context.Background(), `SELECT status FROM holds WHERE id=$1`, p.HoldID).Scan(&st)
	if st != "released" {
		t.Errorf("hold %s", st)
	}
	r.ledgerAudit()
}

// awaiting makes a purchase that waits for a Gate approver, with its approval.
func (r *rig) awaiting(c Card, ttl time.Duration) (Purchase, approval.Approval) {
	r.t.Helper()
	ctx := context.Background()
	key := fmt.Sprintf("w%d", seq.Add(1))
	hold, err := r.svc.Store.MarkerHold(ctx, r.acct, r.agent.ID, key, time.Hour)
	if err != nil {
		r.t.Fatal(err)
	}
	p, _, err := r.svc.Store.CreatePurchase(ctx, Purchase{AccountID: r.acct, AgentID: r.agent.ID, CardID: c.ID, IdemKey: key, Fingerprint: key,
		AmountCents: 60_00, Merchant: "A", State: PurchaseReceived, HoldID: hold}, "test", nil)
	if err != nil {
		r.t.Fatal(err)
	}
	if p, _, err = r.svc.Store.Transition(ctx, p.ID, PurchaseAwaitingApproval, "test", nil, Change{}, nil); err != nil {
		r.t.Fatal(err)
	}
	a, _, err := r.approvals().Create(ctx, approval.Approval{AgentID: r.agent.ID, AccountID: r.acct, IdemKey: key, RequestID: "r", Kind: "payment",
		Fingerprint: key, HoldID: hold}, ttl)
	if err != nil {
		r.t.Fatal(err)
	}
	return p, a
}

func TestSweepFinishesPurchasesThatCannotMoveOn(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c := r.debitCard()
	q := &approval.Queue{Store: r.approvals(), Ledger: ledger.New(r.pool)}

	denied, a := r.awaiting(c, time.Hour)
	if _, err := q.Deny(ctx, a.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	expired, _ := r.awaiting(c, -48*time.Hour) // already past its time (the rig clock is not the wall clock)
	consumed, a3 := r.awaiting(c, time.Hour)
	if _, err := q.Allow(ctx, a3.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if ok, err := q.Store.Consume(ctx, a3.ID); err != nil || !ok { // a crash right after this
		t.Fatal(ok, err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE approvals SET consumed_at = $2 WHERE id=$1`, a3.ID, r.now().Add(-time.Hour)); err != nil {
		t.Fatal(err) // spent an hour ago on the rig's clock
	}
	waiting, _ := r.awaiting(c, time.Hour) // a person has not decided: stays
	// a received purchase whose request is gone
	rkey := "orphan"
	orphan, _, err := r.svc.Store.CreatePurchase(ctx, Purchase{AccountID: r.acct, AgentID: r.agent.ID, CardID: c.ID, IdemKey: rkey, Fingerprint: rkey,
		AmountCents: 1_00, Merchant: "A", State: PurchaseReceived}, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := r.svc.Sweep(ctx); err != nil || n != 3 { // the denied, the expired and the long-lost approval
		t.Fatalf("swept %d %v", n, err)
	}
	if r.state(expired.ID) != PurchaseFailed || r.state(waiting.ID) != PurchaseAwaitingApproval || r.state(consumed.ID) != PurchaseFailed {
		t.Fatalf("%s %s %s", r.state(expired.ID), r.state(waiting.ID), r.state(consumed.ID))
	}
	r.advance(ReceivedTTL + time.Minute)
	if _, err := r.svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]PurchaseState{denied.ID: PurchaseRefused, expired.ID: PurchaseFailed, consumed.ID: PurchaseFailed,
		orphan.ID: PurchaseFailed, waiting.ID: PurchaseAwaitingApproval} {
		if got := r.state(id); got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
	r.ledgerAudit()
}

func TestIssueIsIdempotent(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	in := IssueIn{IdemKey: "once", AccountID: r.acct, UserID: "u", Nickname: "n"}
	a, err := r.svc.Issue(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.svc.Issue(ctx, in) // the retry
	if err != nil || b.ID != a.ID {
		t.Fatalf("retry: %v %+v", err, b)
	}
	if cs, _ := r.svc.Store.Cards(ctx); len(cs) != 1 {
		t.Fatalf("%d cards", len(cs))
	}
	if _, err := r.svc.Issue(ctx, IssueIn{AccountID: r.acct, UserID: "u"}); err == nil {
		t.Error("issue without a key")
	}
	// Mercury refused (a 4xx): the key is free again.
	r.fake.IssueErr = &HTTPError{Status: 403, Code: "tokenNotInScope"}
	if _, err := r.svc.Issue(ctx, IssueIn{IdemKey: "refused", AccountID: r.acct, UserID: "u"}); err == nil {
		t.Fatal("expected the refusal")
	}
	r.fake.IssueErr = nil
	if _, err := r.svc.Issue(ctx, IssueIn{IdemKey: "refused", AccountID: r.acct, UserID: "u"}); err != nil {
		t.Errorf("the key of a definite refusal can be used again: %v", err)
	}
	// A lost answer: the card may exist at Mercury, so a retry is refused.
	r.fake.IssueErr = errors.New("timeout")
	_, _ = r.svc.Issue(ctx, IssueIn{IdemKey: "lost", AccountID: r.acct, UserID: "u"})
	r.fake.IssueErr = nil
	if _, err := r.svc.Issue(ctx, IssueIn{IdemKey: "lost", AccountID: r.acct, UserID: "u"}); err == nil {
		t.Error("a retry after a lost answer must not create a second card")
	}
	if cs, _ := r.svc.Store.Cards(ctx); len(cs) != 2 {
		t.Fatalf("%d cards", len(cs))
	}
}

func TestRegisterRefusesAnotherMercuryAccount(t *testing.T) {
	r := newRig(t)
	r.svc.MercuryAccount = "acct-ours"
	other := r.fake.AddAgentCard(BankCard{AccountID: "acct-other", Last4: "1234"})
	if _, err := r.svc.Register(context.Background(), r.acct, other.ID, KindAgentCard, GateLimit{}); err == nil {
		t.Fatal("a card on another Mercury account was registered")
	}
	ours := r.fake.AddAgentCard(BankCard{AccountID: "acct-ours", Last4: "5678"})
	if _, err := r.svc.Register(context.Background(), r.acct, ours.ID, KindAgentCard, GateLimit{}); err != nil {
		t.Fatal(err)
	}
}

func TestFreshReadsMercuryWhenTheStoredStatusIsOld(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c := r.debitCard()
	r.fake.SetStatus(c.ID, "frozen")
	if got := r.svc.Fresh(ctx, c); got.Status != "active" {
		t.Fatalf("a fresh card is not re-read: %s", got.Status)
	}
	r.advance(10 * time.Minute)
	if got := r.svc.Fresh(ctx, c); got.Status != "frozen" {
		t.Fatalf("stale: %s", got.Status)
	}
	if stored, _ := r.svc.Store.Card(ctx, c.ID); stored.Status != "frozen" {
		t.Errorf("stored %s", stored.Status)
	}
}

// P2: no error from the SDK carries card data, whatever shape it has.
func TestMercuryErrorsCarryNoBodyData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "garbled"): // 200 with a body that is not a card
			_, _ = w.Write([]byte(`{"id": ` + testPAN + ` "cvc":"` + testCVC + `"`))
		case strings.Contains(r.URL.Path, "teapot"):
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte(`{"errors":{"errorCode":"tooMuch","message":"card ` + testPAN + `"}}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("<html>" + testPAN + "</html>"))
		}
	}))
	defer srv.Close()
	m, err := NewMercury(MercuryConfig{BaseURL: srv.URL, AccountID: "a", Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"garbled", "teapot", "other"} {
		_, err := m.Get(context.Background(), id)
		if err == nil {
			t.Fatalf("%s: no error", id)
		}
		if strings.Contains(err.Error(), testPAN) || strings.Contains(err.Error(), testCVC) {
			t.Errorf("%s: %v", id, err)
		}
	}
	var he *HTTPError
	_, err = m.Get(context.Background(), "teapot")
	if !errors.As(err, &he) || he.Status != 418 || he.Code != "tooMuch" {
		t.Errorf("status and code are kept: %v", err)
	}
}

// ---- fix2 ----

// P2/1: an approval consumed just now, on a purchase that has waited long, is
// a live request: the sweep leaves it alone.
func TestSweepLeavesAFreshlyConsumedApprovalAlone(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.clock.Store(time.Now().UnixNano()) // approvals use the wall clock; so does this test
	c := r.debitCard()
	p, a := r.awaiting(c, time.Hour)
	if _, err := r.pool.Exec(ctx, `UPDATE card_purchases SET updated_at = $2 WHERE id=$1`, p.ID, r.now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	q := &approval.Queue{Store: r.approvals(), Ledger: ledger.New(r.pool)}
	if _, err := q.Allow(ctx, a.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if ok, err := q.Store.Consume(ctx, a.ID); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if n, err := r.svc.Sweep(ctx); err != nil || n != 0 || r.state(p.ID) != PurchaseAwaitingApproval {
		t.Fatalf("swept %d, state %s, %v: the replay that spent the approval is still running", n, r.state(p.ID), err)
	}
	// ...but if it is still stuck long after, it is lost
	r.advance(LostApprovalTTL + time.Minute)
	if _, err := r.svc.Sweep(ctx); err != nil || r.state(p.ID) != PurchaseFailed {
		t.Fatalf("%s %v", r.state(p.ID), err)
	}
}

// P2/2: a crash between the match and the swipe record cannot consume one
// swipe twice: the two are one transaction.
func TestCrashInMatchConsumesNothing(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c := r.debitCard()
	a := r.purchase(c.ID, 10_00, "Vercel")
	r.advance(time.Minute)
	b := r.purchase(c.ID, 10_00, "Vercel")
	r.advance(time.Minute)
	r.fake.AddTxn(Txn{ID: "T", CardID: c.ID, Cents: 10_00, Merchant: "Vercel", At: r.now()})

	r.svc.Store.FaultInMatch = func() error { return errors.New("crash") }
	if _, err := r.svc.Reconcile(ctx); err == nil {
		t.Fatal("the injected crash was not seen")
	}
	if r.state(a.ID) != PurchaseExpected || r.state(b.ID) != PurchaseExpected {
		t.Fatalf("a=%s b=%s: the match must have rolled back with the swipe", r.state(a.ID), r.state(b.ID))
	}
	r.svc.Store.FaultInMatch = nil
	if rep := r.reconcile(); rep.Matched != 1 {
		t.Fatalf("%+v", rep)
	}
	if r.state(a.ID) != PurchaseMatched || r.state(b.ID) != PurchaseExpected {
		t.Fatalf("T must match the older purchase only: a=%s b=%s", r.state(a.ID), r.state(b.ID))
	}
	var n int
	_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM card_purchases WHERE matched_txn='T'`).Scan(&n)
	if n != 1 {
		t.Fatalf("T is on %d purchases", n)
	}
	r.ledgerAudit()
}

// P2/3: an awaiting purchase with no approval row (the request died between
// the claim and the queue) is failed after the approval's time.
func TestSweepFailsAwaitingPurchaseWithNoApproval(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c := r.debitCard()
	p, _ := r.awaiting(c, time.Hour)
	if _, err := r.pool.Exec(ctx, `DELETE FROM approvals`); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.svc.Sweep(ctx); n != 0 {
		t.Fatalf("swept %d before the time was up", n)
	}
	r.advance(approval.DefaultTTL + time.Minute)
	if n, err := r.svc.Sweep(ctx); err != nil || n != 1 || r.state(p.ID) != PurchaseFailed {
		t.Fatalf("%d %s %v", n, r.state(p.ID), err)
	}
	if st, _ := r.svc.Store.HoldStatus(ctx, p.HoldID); st != "released" {
		t.Errorf("hold %s", st)
	}
}

func TestRegisterFailsClosedWithoutAnAccountId(t *testing.T) {
	r := newRig(t)
	r.svc.MercuryAccount = "acct-ours"
	noAcct := r.fake.AddAgentCard(BankCard{Last4: "1111"}) // Mercury gave no account id
	if _, err := r.svc.Register(context.Background(), r.acct, noAcct.ID, KindAgentCard, GateLimit{}); err == nil {
		t.Fatal("registered a card whose account Mercury did not say")
	}
}

func TestMarkerHoldKeyHasNoCollision(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	a, err := r.svc.Store.MarkerHold(ctx, r.acct, "a:b", "c", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.svc.Store.MarkerHold(ctx, r.acct, "a", "b:c", time.Hour)
	if err != nil || a == b {
		t.Fatalf("two different (agent, key) pairs share a hold: %v %v", a, err)
	}
}

func TestRunLogsUnknownCardAndSwept(t *testing.T) {
	r := newRig(t)
	r.fake.AddTxn(Txn{ID: "x", CardID: "not-ours", Cents: 1_00, At: r.now()})
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	r.svc.Run(ctx, 20*time.Millisecond)
	if !strings.Contains(r.logs.String(), "unknown_card=1") {
		t.Errorf("the pass summary leaves out the unknown-card count:\n%s", r.logs.String())
	}
}
