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
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/agents"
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
	pool := dbtest.New(t)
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
	r.svc = &Service{Store: st, Rail: r.fake, Charges: ag, Ledger: led, Env: "sandbox", Now: r.now,
		Log: slog.New(slog.NewTextHandler(r.logs, nil))}
	return r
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
	hold, err := r.svc.Store.MarkerHold(ctx, r.acct, key, 8*24*time.Hour)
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
	c, err := r.svc.Issue(context.Background(), IssueIn{AccountID: r.acct, Nickname: "t", UserID: "u", LimitCents: 100_00, Period: PeriodMonth})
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
	if rep := r.reconcile(); rep.Unmatched != 1 {
		t.Errorf("unknown card: %+v", rep)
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
	c, err := r.svc.Issue(ctx, IssueIn{AccountID: r.acct, UserID: "u", Gate: GateLimit{Cents: 30_00, Period: PeriodDay}})
	if err != nil {
		t.Fatal(err)
	}
	r.purchase(c.ID, 20_00, "A")
	// the next one would take the card past Gate's limit
	hold, _ := r.svc.Store.MarkerHold(ctx, r.acct, "over", time.Hour)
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
	if _, err := r.svc.Issue(context.Background(), IssueIn{AccountID: r.acct, UserID: "u"}); !errors.Is(err, ErrNotSandbox) {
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
	testCVC = "737"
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

	c, err := r.svc.Issue(ctx, IssueIn{AccountID: r.acct, Nickname: "test", UserID: "u", LimitCents: 100_00, Period: PeriodMonth})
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

	secrets := []string{testPAN, testCVC, "2031", "09/31", "09/2031", "4111 1111"}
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
