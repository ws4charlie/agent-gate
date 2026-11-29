package agents_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

// race runs n parallel charges of each against the given agents (round robin)
// and returns how many were admitted and the refusals by rule.
func (r *rig) race(as []agents.Agent, acct policy.AccountPolicy, n int, each money.Nanos) (int64, map[string]int64) {
	r.t.Helper()
	holds := make([]string, n)
	for i := range holds {
		holds[i] = r.hold(each)
	}
	var ok atomic.Int64
	var mu sync.Mutex
	denied := map[string]int64{}
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := as[i%len(as)]
			rule, err := r.st.Charge(context.Background(), agents.ChargeReq{HoldID: holds[i], AgentID: a.ID, Amount: each, Scope: a.Scope, Account: acct})
			switch {
			case err != nil:
				r.t.Error(err)
			case rule == "":
				ok.Add(1)
			default:
				mu.Lock()
				denied[rule]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return ok.Load(), denied
}

// The monthly window holds under concurrency like the daily one.
func TestChargeMonthlyBudgetRace(t *testing.T) {
	r := newRig(t)
	const limit, each, n = 50, 7, 40
	_, a := r.agent("monthly", policy.Scope{MonthlyBudget: policy.Limit(limit)})
	ok, denied := r.race([]agents.Agent{a}, policy.AccountPolicy{}, n, each)
	if ok != limit/each || denied[policy.RuleBudgetMonthly] != n-ok || len(denied) > 1 {
		t.Fatalf("admitted %d, denied %v", ok, denied)
	}
	snap, err := r.st.Snapshot(context.Background(), a.ID, "")
	if err != nil || snap.MonthlySpent != money.Nanos(ok*each) || snap.DailySpent != money.Nanos(ok*each) {
		t.Fatalf("spent: %+v %v", snap, err)
	}
}

// The account's daily and monthly budgets count every agent of the account
// together: four agents racing never push the account over, although each
// agent alone has room.
func TestChargeAccountBudgetsRace(t *testing.T) {
	for _, c := range []struct {
		name string
		ap   policy.AccountPolicy
		rule string
	}{
		{"daily", policy.AccountPolicy{DailyBudget: policy.Limit(60)}, policy.RuleAccountDaily},
		{"monthly", policy.AccountPolicy{MonthlyBudget: policy.Limit(60)}, policy.RuleAccountMonthly},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			var as []agents.Agent
			for _, name := range []string{"a1", "a2", "a3", "a4"} {
				_, a := r.agent(c.name+"-"+name, policy.Scope{DailyBudget: policy.Limit(1000), MonthlyBudget: policy.Limit(1000)})
				as = append(as, a)
			}
			const each, n = 7, 48
			ok, denied := r.race(as, c.ap, n, each)
			if ok != 60/each || denied[c.rule] != n-ok || len(denied) > 1 {
				t.Fatalf("admitted %d, denied %v", ok, denied)
			}
			snap, err := r.st.Snapshot(context.Background(), as[0].ID, "")
			if err != nil || snap.AccountDailySpent != money.Nanos(ok*each) || snap.AccountMonthlySpent != money.Nanos(ok*each) {
				t.Fatalf("account spent: %+v %v", snap, err)
			}
			// No double counting: the agents' own windows add up to the account's.
			var sum money.Nanos
			for _, a := range as {
				s, _ := r.st.Snapshot(context.Background(), a.ID, "")
				sum += s.DailySpent
			}
			if sum != snap.AccountDailySpent {
				t.Fatalf("agents' windows %d, account window %d", sum, snap.AccountDailySpent)
			}
		})
	}
}

// A real zero: a set limit of 0 refuses the first nanodollar; nil does not.
func TestChargeZeroLimitRefuses(t *testing.T) {
	r := newRig(t)
	zero := policy.Limit(0)
	for i, c := range []struct {
		name string
		sc   policy.Scope
		ap   policy.AccountPolicy
		rule string
	}{
		{"daily", policy.Scope{DailyBudget: zero}, policy.AccountPolicy{}, policy.RuleBudgetDaily},
		{"monthly", policy.Scope{MonthlyBudget: zero}, policy.AccountPolicy{}, policy.RuleBudgetMonthly},
		{"task", policy.Scope{TaskBudget: zero}, policy.AccountPolicy{}, policy.RuleBudgetTask},
		{"velocity", policy.Scope{VelocityPerMinute: zero}, policy.AccountPolicy{}, policy.RuleVelocity},
		{"account daily", policy.Scope{}, policy.AccountPolicy{DailyBudget: zero}, policy.RuleAccountDaily},
		{"account monthly", policy.Scope{}, policy.AccountPolicy{MonthlyBudget: zero}, policy.RuleAccountMonthly},
		{"account task caps the agent's", policy.Scope{TaskBudget: policy.Limit(100)}, policy.AccountPolicy{TaskBudget: zero}, policy.RuleBudgetTask},
		{"account velocity caps the agent's", policy.Scope{}, policy.AccountPolicy{VelocityPerMinute: zero}, policy.RuleVelocity},
		{"no limits", policy.Scope{}, policy.AccountPolicy{}, ""},
	} {
		_, a := r.agent(fmt.Sprintf("zero-%d", i), c.sc)
		rule, err := r.st.Charge(context.Background(), agents.ChargeReq{HoldID: r.hold(1), AgentID: a.ID, Amount: 1, Scope: c.sc, Account: c.ap})
		if err != nil || rule != c.rule {
			t.Errorf("%s: rule %q (%v), want %q", c.name, rule, err, c.rule)
		}
	}
}

// Settling or releasing a hold corrects every window it was counted in: the
// agent's day, month and task, and the account's day and month.
func TestCloseChargeCorrectsMonthAndAccount(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	_, a := r.agent("closer", policy.Scope{MonthlyBudget: policy.Limit(100)})
	ap := policy.AccountPolicy{DailyBudget: policy.Limit(100), MonthlyBudget: policy.Limit(100)}
	h := r.hold(40)
	if rule, err := r.st.Charge(ctx, agents.ChargeReq{HoldID: h, AgentID: a.ID, TaskID: "t", Amount: 40, Scope: a.Scope, Account: ap}); rule != "" || err != nil {
		t.Fatalf("%s %v", rule, err)
	}
	if err := r.st.CloseCharge(ctx, h, 15); err != nil {
		t.Fatal(err)
	}
	s, _ := r.st.Snapshot(ctx, a.ID, "t")
	if s.DailySpent != 15 || s.MonthlySpent != 15 || s.TaskSpent != 15 || s.AccountDailySpent != 15 || s.AccountMonthlySpent != 15 {
		t.Fatalf("after settle-for-15: %+v", s)
	}
	h2 := r.hold(10)
	_, _ = r.st.Charge(ctx, agents.ChargeReq{HoldID: h2, AgentID: a.ID, TaskID: "t", Amount: 10, Scope: a.Scope, Account: ap})
	if err := r.st.CloseCharge(ctx, h2, 0); err != nil { // a release
		t.Fatal(err)
	}
	if s, _ = r.st.Snapshot(ctx, a.ID, "t"); s.MonthlySpent != 15 || s.AccountMonthlySpent != 15 {
		t.Fatalf("after release: %+v", s)
	}
	// RecordSpendTx (a bank payment that left after its hold was released)
	// counts in the month and the account too.
	tx, _ := r.pool.Begin(ctx)
	if err := r.st.RecordSpendTx(ctx, tx, a.ID, "t", r.hold(5), 5); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit(ctx)
	if s, _ = r.st.Snapshot(ctx, a.ID, "t"); s.MonthlySpent != 20 || s.AccountDailySpent != 20 || s.AccountMonthlySpent != 20 {
		t.Fatalf("after recorded spend: %+v", s)
	}
}

// Months are UTC calendar months: spend on the last day of a month does not
// count in the next one, whatever the local time zone says.
func TestMonthWindowIsUTCCalendarMonth(t *testing.T) {
	r := newRig(t)
	_, a := r.agent("months", policy.Scope{MonthlyBudget: policy.Limit(10)})
	ny, _ := time.LoadLocation("America/New_York")
	// 2026-11-30 22:00 in New York is already 2026-12-01 in UTC.
	r.st.SetClock(func() time.Time { return time.Date(2026, 11, 30, 18, 0, 0, 0, ny) }) // 23:00 UTC, November
	if rule, _ := r.charge(a, "", 10); rule != "" {
		t.Fatalf("november: %s", rule)
	}
	if rule, _ := r.charge(a, "", 1); rule != policy.RuleBudgetMonthly {
		t.Fatalf("november full: %q", rule)
	}
	r.st.SetClock(func() time.Time { return time.Date(2026, 11, 30, 22, 0, 0, 0, ny) }) // 03:00 UTC, December
	if rule, _ := r.charge(a, "", 10); rule != "" {
		t.Fatalf("december: %q", rule)
	}
}

// The account a charge counts against is the agent's own, read by Charge.
func TestChargeUsesTheAgentsAccount(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	other, err := r.led.CreateAccount(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	_, a := r.agent("mine", policy.Scope{})
	if rule, err := r.charge(a, "", 9); rule != "" || err != nil {
		t.Fatal(rule, err)
	}
	var mine, theirs int64
	_ = r.pool.QueryRow(ctx, `SELECT COALESCE(sum(spent_nanos),0) FROM account_budget_windows WHERE account_id=$1 AND window_key LIKE 'day:%'`, r.acct).Scan(&mine)
	_ = r.pool.QueryRow(ctx, `SELECT COALESCE(sum(spent_nanos),0) FROM account_budget_windows WHERE account_id=$1`, other).Scan(&theirs)
	if mine != 9 || theirs != 0 {
		t.Fatalf("account windows: mine %d, other %d", mine, theirs)
	}
}

// The account policy store round-trips, a real zero included.
func TestAccountPolicyStore(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, ok, err := r.st.AccountPolicy(ctx, r.acct); ok || err != nil {
		t.Fatalf("no policy yet: %v %v", ok, err)
	}
	want := policy.AccountPolicy{DailyBudget: policy.Limit(0), Tools: []string{"echo"}}
	if err := r.st.SetAccountPolicy(ctx, r.acct, want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := r.st.AccountPolicy(ctx, r.acct)
	if err != nil || !ok || got.DailyBudget == nil || *got.DailyBudget != 0 || got.MonthlyBudget != nil || got.Tools[0] != "echo" {
		t.Fatalf("%+v %v %v", got, ok, err)
	}
	_, a := r.agent("snap", policy.DefaultScope())
	s, err := r.st.Snapshot(ctx, a.ID, "")
	if err != nil || s.Account.DailyBudget == nil || *s.Account.DailyBudget != 0 {
		t.Fatalf("snapshot account policy: %+v %v", s.Account, err)
	}
}
