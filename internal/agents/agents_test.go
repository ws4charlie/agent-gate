package agents_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

type rig struct {
	t    *testing.T
	pool *pgxpool.Pool
	led  *ledger.Postgres
	st   *agents.Store
	acct string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	pool := dbtest.New(t)
	r := &rig{t: t, pool: pool, led: ledger.New(pool), st: agents.NewStore(pool)}
	var err error
	if r.acct, err = r.led.CreateAccount(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if err := r.led.Deposit(context.Background(), r.acct, 1000*money.Nanos(1e9), "dep", ""); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) agent(name string, sc policy.Scope) (string, agents.Agent) {
	r.t.Helper()
	secret, a, err := r.st.Create(context.Background(), r.acct, name, sc)
	if err != nil {
		r.t.Fatal(err)
	}
	return secret, a
}

var holdSeq atomic.Int64

// hold makes a real ledger hold: budget_charges references holds.
func (r *rig) hold(amount money.Nanos) string {
	r.t.Helper()
	h, err := r.led.Reserve(context.Background(), ledger.ReserveReq{AccountID: r.acct, Amount: amount,
		IdemKey: fmt.Sprintf("k-%d", holdSeq.Add(1)), Kind: ledger.KindModel, TTL: time.Hour})
	if err != nil {
		r.t.Fatal(err)
	}
	return h.ID
}

func (r *rig) charge(a agents.Agent, task string, amount money.Nanos) (string, error) {
	return r.st.Charge(context.Background(), agents.ChargeReq{HoldID: r.hold(amount), AgentID: a.ID, TaskID: task, Amount: amount, Scope: a.Scope})
}

func TestCreateAuthenticateAndStatus(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	secret, a := r.agent("bot", policy.Scope{Models: []string{"m"}, DailyBudget: policy.Limit(5)})
	if secret[:3] != "ag_" || len(secret) < 40 {
		t.Fatalf("secret %q", secret)
	}
	got, err := r.st.Authenticate(ctx, secret)
	if err != nil || got.ID != a.ID || got.AccountID != r.acct || *got.Scope.DailyBudget != 5 || got.Status != policy.StatusActive {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := r.st.Authenticate(ctx, secret+"x"); err != agents.ErrUnauthorized {
		t.Fatalf("wrong secret: %v", err)
	}
	if _, err := r.st.Authenticate(ctx, ""); err != agents.ErrUnauthorized {
		t.Fatalf("empty secret: %v", err)
	}
	if _, _, err := r.st.Create(ctx, r.acct, "bot", policy.Scope{}); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if _, _, err := r.st.Create(ctx, r.acct, "bad name!", policy.Scope{}); err != agents.ErrBadName {
		t.Fatalf("bad name: %v", err)
	}
	// I9: only the hash is stored.
	var dump string
	_ = r.pool.QueryRow(ctx, `SELECT string_agg(t::text, ' ') FROM agents t`).Scan(&dump)
	if dump == "" || contains(dump, secret) {
		t.Fatal("secret found in the agents table")
	}

	// kill -> still authenticates (policy refuses it), resume, revoke is final.
	if _, err := r.st.Kill(ctx, "bot"); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.st.Authenticate(ctx, secret); got.Status != policy.StatusKilled {
		t.Fatalf("status %s", got.Status)
	}
	if _, err := r.st.Kill(ctx, a.ID); err != nil { // idempotent
		t.Fatal(err)
	}
	if ids, _ := r.st.NotActive(ctx, []string{a.ID}); len(ids) != 1 {
		t.Fatalf("NotActive %v", ids)
	}
	if _, err := r.st.Resume(ctx, "bot"); err != nil {
		t.Fatal(err)
	}
	if ids, _ := r.st.NotActive(ctx, []string{a.ID}); len(ids) != 0 {
		t.Fatalf("NotActive after resume %v", ids)
	}
	if _, err := r.st.Revoke(ctx, "bot"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.Revoke(ctx, "bot"); err != nil { // idempotent
		t.Fatal(err)
	}
	if _, err := r.st.Resume(ctx, "bot"); err == nil {
		t.Fatal("a revoked agent was resumed")
	}
	if _, err := r.st.Kill(ctx, "bot"); err == nil {
		t.Fatal("a revoked agent was 'killed' back to killed")
	}
	if _, err := r.st.Get(ctx, "nobody"); err != agents.ErrNotFound {
		t.Fatalf("get: %v", err)
	}
	if list, _ := r.st.List(ctx); len(list) != 1 || list[0].Status != policy.StatusRevoked {
		t.Fatalf("list %+v", list)
	}
}

func TestEditScope(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	secret, a := r.agent("bot", policy.Scope{Models: []string{"m"}, DailyBudget: policy.Limit(5)})
	got, err := r.st.EditScope(ctx, "bot", func(sc *policy.Scope) error {
		sc.Models, sc.Tools, sc.DailyBudget = []string{"m", "n"}, []string{"t"}, policy.Limit(9)
		return nil
	})
	if err != nil || got.ID != a.ID || *got.Scope.DailyBudget != 9 || len(got.Scope.Models) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	snap, err := r.st.Snapshot(ctx, a.ID, "")
	if err != nil || *snap.Scope.DailyBudget != 9 || snap.Scope.Tools[0] != "t" {
		t.Fatalf("the next request does not see the new scope: %+v %v", snap.Scope, err)
	}
	if au, _ := r.st.Authenticate(ctx, secret); *au.Scope.DailyBudget != 9 {
		t.Fatalf("authenticate scope %+v", au.Scope)
	}
	noop := func(*policy.Scope) error { return nil }
	if _, err := r.st.EditScope(ctx, "nobody", noop); err != agents.ErrNotFound {
		t.Fatalf("missing agent: %v", err)
	}
	// An error from the edit changes nothing and comes back as it is.
	boom := errors.New("boom")
	if _, err := r.st.EditScope(ctx, "bot", func(sc *policy.Scope) error { sc.DailyBudget = nil; return boom }); err != boom {
		t.Fatalf("edit error: %v", err)
	}
	if a, _ := r.st.Get(ctx, "bot"); a.Scope.DailyBudget == nil {
		t.Fatal("a failed edit was written")
	}
	if _, err := r.st.Revoke(ctx, "bot"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.EditScope(ctx, "bot", noop); !errors.Is(err, agents.ErrBadState) {
		t.Fatalf("a revoked agent's scope changed: %v", err)
	}
}

// P5-fix1: an edit keeps every field it does not touch, the new caps
// included, and writes the scope in the current format.
func TestEditScopeKeepsWhatItDoesNotTouch(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	full := policy.Scope{Models: []string{"m"}, Tools: []string{"t"}, Payees: []string{"p"}, Assets: []string{"eip155:1/erc20:0x0000000000000000000000000000000000000001"},
		DailyBudget: policy.Limit(1), MonthlyBudget: policy.Limit(2), TaskBudget: policy.Limit(3), VelocityPerMinute: policy.Limit(4),
		ApprovalThreshold: policy.Limit(5), MaxPerPayment: policy.Limit(0), Secrets: policy.SecretsBlock}
	_, a := r.agent("keeper", full)
	if _, err := r.st.EditScope(ctx, a.ID, func(sc *policy.Scope) error { sc.Payees = []string{"q"}; return nil }); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := r.pool.QueryRow(ctx, `SELECT scope FROM agents WHERE id=$1`, a.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	full.Payees = []string{"q"}
	full.Stamp()
	want, _ := json.Marshal(full)
	var wantM map[string]any
	_ = json.Unmarshal(want, &wantM)
	if fmt.Sprint(got) != fmt.Sprint(wantM) {
		t.Fatalf("stored %v\nwant   %v", got, wantM)
	}
}

// P5-fix1: the schema marker. A scope without it comes from a writer older
// than migration 0017: its 0 limits are read as no limit, with one warning.
// A marked scope's 0 is a real zero.
func TestLegacyScopeZeroIsNoLimit(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	var logs strings.Builder
	r.st.Log = slog.New(slog.NewTextHandler(&logs, nil))
	_, old := r.agent("old-writer", policy.DefaultScope())
	_, cur := r.agent("new-writer", policy.DefaultScope())
	set := func(id, scope string) {
		if _, err := r.pool.Exec(ctx, `UPDATE agents SET scope=$2 WHERE id=$1`, id, scope); err != nil {
			t.Fatal(err)
		}
	}
	set(old.ID, `{"models":["*"],"tools":["*"],"daily_budget_nanos":0,"approval_threshold_nanos":0,"task_budget_nanos":7}`)
	set(cur.ID, `{"models":["*"],"tools":["*"],"daily_budget_nanos":0,"approval_threshold_nanos":0,"task_budget_nanos":7,"schema":17}`)
	for i := 0; i < 3; i++ {
		s, err := r.st.Snapshot(ctx, old.ID, "")
		if err != nil || s.Scope.DailyBudget != nil || s.Scope.ApprovalThreshold != nil || *s.Scope.TaskBudget != 7 {
			t.Fatalf("legacy scope: %+v %v", s.Scope, err)
		}
		if d := policy.Evaluate(policy.Request{AgentID: old.ID, Kind: policy.KindModel, Model: "x", Amount: 5}, s); d.Verdict != policy.Allow {
			t.Fatalf("legacy 0 refused: %s", d.Rule)
		}
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), old.ID) ||
		!strings.Contains(logs.String(), "daily_budget_nanos,approval_threshold_nanos") {
		t.Fatalf("want one warning naming the agent and its limits, got %d:\n%s", n, logs.String())
	}
	s, err := r.st.Snapshot(ctx, cur.ID, "")
	if err != nil || s.Scope.DailyBudget == nil || *s.Scope.DailyBudget != 0 {
		t.Fatalf("marked scope: %+v %v", s.Scope, err)
	}
	if d := policy.Evaluate(policy.Request{AgentID: cur.ID, Kind: policy.KindModel, Model: "x", Amount: 5}, s); d.Rule != policy.RuleBudgetDaily {
		t.Fatalf("marked 0 is not a real zero: %s", d.Rule)
	}
	if strings.Contains(logs.String(), cur.ID) {
		t.Fatal("a marked scope was warned about")
	}
	// Saving the legacy scope again writes it in the current format.
	if _, err := r.st.EditScope(ctx, old.ID, func(*policy.Scope) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var schema int
	_ = r.pool.QueryRow(ctx, `SELECT (scope->>'schema')::int FROM agents WHERE id=$1`, old.ID).Scan(&schema)
	if schema != policy.ScopeSchema {
		t.Fatalf("schema %d after a save", schema)
	}
}

// Create writes the scope in the current format.
func TestCreateStampsTheScope(t *testing.T) {
	r := newRig(t)
	_, a := r.agent("stamped", policy.Scope{DailyBudget: policy.Limit(0)})
	var schema int
	_ = r.pool.QueryRow(context.Background(), `SELECT (scope->>'schema')::int FROM agents WHERE id=$1`, a.ID).Scan(&schema)
	if schema != policy.ScopeSchema {
		t.Fatalf("schema %d", schema)
	}
	if s, _ := r.st.Snapshot(context.Background(), a.ID, ""); s.Scope.DailyBudget == nil || *s.Scope.DailyBudget != 0 {
		t.Fatalf("created 0 is not a real zero: %+v", s.Scope)
	}
}

func contains(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && (indexOf(s, sub) >= 0)
}
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// A migrated T2 key keeps working: same secret, default scope.
func TestMigrationSeedsAgentsFromAPIKeys(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	// Rebuild the world as it was before 0005: drop the new tables, add two
	// legacy keys, and run the migration file again.
	if _, err := r.pool.Exec(ctx, `DROP TABLE policy_decisions, approvals, budget_charges, budget_windows, agents CASCADE;
		DROP FUNCTION policy_decisions_append_only()`); err != nil {
		t.Fatal(err)
	}
	h1, h2 := []byte("0123456789abcdef0123456789abcdef"), []byte("fedcba9876543210fedcba9876543210")
	if _, err := r.pool.Exec(ctx, `INSERT INTO api_keys (id, account_id, key_hash, label) VALUES ('k1', $1, $2, 'live')`, r.acct, h1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO api_keys (id, account_id, key_hash, revoked_at) VALUES ('k2', $1, $2, now())`, r.acct, h2); err != nil {
		t.Fatal(err)
	}
	body := readMigration(t)
	if _, err := r.pool.Exec(ctx, body, simpleProtocol); err != nil {
		t.Fatal(err)
	}
	rows, err := r.pool.Query(ctx, `SELECT id, account_id, status, scope::text FROM agents ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id, acct, st, sc string
		_ = rows.Scan(&id, &acct, &st, &sc)
		if acct != r.acct {
			t.Fatalf("account %s", acct)
		}
		got = append(got, id+":"+st+":"+sc)
	}
	want := []string{`k1:active:{"tools": ["*"], "models": ["*"]}`, `k2:revoked:{"tools": ["*"], "models": ["*"]}`}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

// I5 for budgets: N parallel charges against one daily window never push it
// over the limit, and the counter equals what was admitted.
func TestChargeDailyBudgetRace(t *testing.T) {
	r := newRig(t)
	const limit, each, n = 50, 7, 40 // room for 7 of 40
	_, a := r.agent("racer", policy.Scope{DailyBudget: policy.Limit(limit)})
	holds := make([]string, n)
	for i := range holds {
		holds[i] = r.hold(each)
	}
	var ok, denied atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rule, err := r.st.Charge(context.Background(), agents.ChargeReq{HoldID: holds[i], AgentID: a.ID, Amount: each, Scope: a.Scope})
			switch {
			case err != nil:
				t.Error(err)
			case rule == "":
				ok.Add(1)
			case rule == policy.RuleBudgetDaily:
				denied.Add(1)
			default:
				t.Errorf("rule %s", rule)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != limit/each || ok.Load()+denied.Load() != n {
		t.Fatalf("admitted %d, denied %d", ok.Load(), denied.Load())
	}
	snap, err := r.st.Snapshot(context.Background(), a.ID, "")
	if err != nil || snap.DailySpent != money.Nanos(ok.Load()*each) || snap.DailySpent > limit {
		t.Fatalf("daily spent %d (%v)", snap.DailySpent, err)
	}
}

func TestChargeTaskBudgetRace(t *testing.T) {
	r := newRig(t)
	const limit, each = 30, 4
	_, a := r.agent("tasker", policy.Scope{TaskBudget: policy.Limit(limit), DailyBudget: policy.Limit(1000)})
	var ok atomic.Int64
	var wg sync.WaitGroup
	for _, task := range []string{"t1", "t2"} {
		for i := 0; i < 20; i++ {
			h := r.hold(each)
			wg.Add(1)
			go func() {
				defer wg.Done()
				rule, err := r.st.Charge(context.Background(), agents.ChargeReq{HoldID: h, AgentID: a.ID, TaskID: task, Amount: each, Scope: a.Scope})
				if err != nil {
					t.Error(err)
				}
				if rule == "" {
					ok.Add(1)
				} else if rule != policy.RuleBudgetTask {
					t.Errorf("rule %s", rule)
				}
			}()
		}
	}
	wg.Wait()
	// Each task window admits limit/each = 7; the two tasks are independent.
	if ok.Load() != 2*(limit/each) {
		t.Fatalf("admitted %d", ok.Load())
	}
	for _, task := range []string{"t1", "t2"} {
		snap, _ := r.st.Snapshot(context.Background(), a.ID, task)
		if snap.TaskSpent != money.Nanos(limit/each*each) {
			t.Fatalf("%s spent %d", task, snap.TaskSpent)
		}
	}
	// Both tasks' spend also counted in the daily window.
	if snap, _ := r.st.Snapshot(context.Background(), a.ID, "t1"); snap.DailySpent != money.Nanos(2*(limit/each)*each) {
		t.Fatalf("daily %d", snap.DailySpent)
	}
	// A request with no task header counts as the shared "default" task.
	if rule, _ := r.charge(a, "", each); rule != "" {
		t.Fatalf("default task: %s", rule)
	}
	if snap, _ := r.st.Snapshot(context.Background(), a.ID, ""); snap.TaskSpent != each {
		t.Fatalf("default task spent %d", snap.TaskSpent)
	}
}

// A refused request leaves no trace: all or none across the windows.
func TestChargeIsAllOrNothing(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	_, a := r.agent("aon", policy.Scope{DailyBudget: policy.Limit(100), TaskBudget: policy.Limit(10)})
	if rule, err := r.charge(a, "t", 11); err != nil || rule != policy.RuleBudgetTask {
		t.Fatalf("%s %v", rule, err)
	}
	snap, _ := r.st.Snapshot(ctx, a.ID, "t")
	if snap.DailySpent != 0 || snap.TaskSpent != 0 || snap.VelocitySpent != 0 {
		t.Fatalf("a refused charge left %+v", snap)
	}
	a.Scope.VelocityPerMinute = policy.Limit(5)
	if rule, err := r.charge(a, "t", 8); err != nil || rule != policy.RuleVelocity {
		t.Fatalf("%s %v", rule, err)
	}
	snap, _ = r.st.Snapshot(ctx, a.ID, "t")
	if snap.DailySpent != 0 || snap.TaskSpent != 0 || snap.VelocitySpent != 0 {
		t.Fatalf("a velocity refusal left %+v", snap)
	}
}

// Velocity is a sliding window: spend ages out after a minute.
func TestVelocitySlidingWindow(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	now := time.Now()
	r.st.SetClock(func() time.Time { return now })
	_, a := r.agent("fast", policy.Scope{VelocityPerMinute: policy.Limit(10)})
	for i, at := range []time.Duration{0, 20 * time.Second, 40 * time.Second} {
		now = time.Now().Add(at)
		_ = i
		if rule, err := r.charge(a, "", 4); (at < 40*time.Second && (rule != "" || err != nil)) || (at == 40*time.Second && rule != policy.RuleVelocity) {
			t.Fatalf("at %v: %s %v", at, rule, err)
		}
	}
	// 30s later the first charge (t0) has aged out of the window (t0+70 > 60).
	now = time.Now().Add(70 * time.Second)
	snap, _ := r.st.Snapshot(ctx, a.ID, "")
	if snap.VelocitySpent != 4 { // only the t+20s charge is still inside
		t.Fatalf("velocity spent %d", snap.VelocitySpent)
	}
	if rule, err := r.charge(a, "", 6); rule != "" || err != nil {
		t.Fatalf("after the window slid: %s %v", rule, err)
	}
}

func TestVelocityRace(t *testing.T) {
	r := newRig(t)
	const limit, each, n = 20, 3, 30
	_, a := r.agent("burst", policy.Scope{VelocityPerMinute: policy.Limit(limit)})
	holds := make([]string, n)
	for i := range holds {
		holds[i] = r.hold(each)
	}
	var ok atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rule, err := r.st.Charge(context.Background(), agents.ChargeReq{HoldID: holds[i], AgentID: a.ID, Amount: each, Scope: a.Scope})
			if err != nil {
				t.Error(err)
			}
			if rule == "" {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != limit/each {
		t.Fatalf("admitted %d, want %d", ok.Load(), limit/each)
	}
}

// Closing a charge gives the window the real cost back, once.
func TestCloseChargeCorrectsWindowsOnce(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	_, a := r.agent("closer", policy.Scope{DailyBudget: policy.Limit(100), TaskBudget: policy.Limit(100), VelocityPerMinute: policy.Limit(100)})
	h := r.hold(40)
	if rule, err := r.st.Charge(ctx, agents.ChargeReq{HoldID: h, AgentID: a.ID, TaskID: "t", Amount: 40, Scope: a.Scope}); rule != "" || err != nil {
		t.Fatalf("%s %v", rule, err)
	}
	if err := r.st.CloseCharge(ctx, h, 15); err != nil {
		t.Fatal(err)
	}
	if err := r.st.CloseCharge(ctx, h, 0); err != nil { // second close: nothing happens
		t.Fatal(err)
	}
	snap, _ := r.st.Snapshot(ctx, a.ID, "t")
	if snap.DailySpent != 15 || snap.TaskSpent != 15 || snap.VelocitySpent != 15 {
		t.Fatalf("after settle-for-15: %+v", snap)
	}
	// Overage (I7-style): the real cost may exceed the estimate; the window follows.
	h2 := r.hold(10)
	_, _ = r.st.Charge(ctx, agents.ChargeReq{HoldID: h2, AgentID: a.ID, TaskID: "t", Amount: 10, Scope: a.Scope})
	_ = r.st.CloseCharge(ctx, h2, 12)
	if snap, _ = r.st.Snapshot(ctx, a.ID, "t"); snap.DailySpent != 27 {
		t.Fatalf("after overage: %+v", snap)
	}
	// A hold that was never charged: no-op, no error.
	if err := r.st.CloseCharge(ctx, r.hold(5), 0); err != nil {
		t.Fatal(err)
	}
	// Freed budget is usable again.
	if rule, _ := r.charge(a, "t", 70); rule != "" {
		t.Fatalf("budget not given back: %s", rule)
	}
}

func TestDecisionLogIsAppendOnly(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	_, a := r.agent("logger", policy.DefaultScope())
	for _, v := range []policy.Verdict{policy.Allow, policy.Deny, policy.RequireApproval} {
		if err := r.st.LogDecision(ctx, agents.Decision{RequestID: "r1", AgentID: a.ID, AccountID: r.acct, Kind: "model", Subject: "m",
			Amount: 5, Verdict: v, Rule: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.st.Decisions(ctx, "r1")
	if err != nil || len(got) != 3 || got[0].Verdict != policy.Allow || got[2].Verdict != policy.RequireApproval {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE policy_decisions SET rule='y'`); err == nil {
		t.Fatal("decision rows are mutable")
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM policy_decisions`); err == nil {
		t.Fatal("decision rows are deletable")
	}
	if _, err := r.pool.Exec(ctx, `TRUNCATE policy_decisions`); err == nil {
		t.Fatal("decision table is truncatable")
	}
}

func TestRegistryCancel(t *testing.T) {
	var reg agents.Registry
	ctx1, c1 := context.WithCancel(context.Background())
	ctx2, c2 := context.WithCancel(context.Background())
	ctx3, c3 := context.WithCancel(context.Background())
	rm1 := reg.Add("a", c1)
	reg.Add("a", c2)
	reg.Add("b", c3)
	if ids := reg.AgentIDs(); len(ids) != 2 {
		t.Fatalf("%v", ids)
	}
	rm1() // finished normally: not cancelled by a later kill
	if n := reg.Cancel("a"); n != 1 {
		t.Fatalf("cancelled %d", n)
	}
	if ctx1.Err() != nil || ctx2.Err() == nil || ctx3.Err() != nil {
		t.Fatal("wrong contexts cancelled")
	}
	if n := reg.Cancel("nobody"); n != 0 {
		t.Fatalf("cancelled %d", n)
	}
}

func TestRename(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	_, old := r.agent("claude-code", policy.Scope{})
	if _, err := r.st.Revoke(ctx, "claude-code"); err != nil {
		t.Fatal(err)
	}
	secret, a := r.agent("claude-code-1", policy.Scope{})
	r.agent("other", policy.Scope{})
	got, err := r.st.Rename(ctx, "claude-code-1", "claude-code")
	if err != nil || got.ID != a.ID || got.Name != "claude-code" {
		t.Fatalf("rename: %+v %v", got, err)
	}
	if au, err := r.st.Authenticate(ctx, secret); err != nil || au.Name != "claude-code" {
		t.Fatalf("the key must keep working: %+v %v", au, err)
	}
	if prev, err := r.st.Get(ctx, old.ID); err != nil || !strings.HasPrefix(prev.Name, "claude-code.revoked.") {
		t.Fatalf("the revoked agent should give up its name: %+v %v", prev, err)
	}
	if _, err := r.st.Rename(ctx, "claude-code", "other"); !errors.Is(err, agents.ErrNameTaken) {
		t.Fatalf("taken name: %v", err)
	}
	if _, err := r.st.Rename(ctx, "claude-code", "bad name"); !errors.Is(err, agents.ErrBadName) {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := r.st.Rename(ctx, "nobody", "x"); !errors.Is(err, agents.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestSetSpiffeID(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	acct, err := ledger.New(pool).CreateAccount(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	st := agents.NewStore(pool)
	_, a, err := st.Create(ctx, acct, "one", policy.DefaultScope())
	if err != nil {
		t.Fatal(err)
	}
	_, b, err := st.Create(ctx, acct, "two", policy.DefaultScope())
	if err != nil {
		t.Fatal(err)
	}
	if !a.APIKeyEnabled || a.SpiffeID != "" {
		t.Fatalf("new agent: %+v", a)
	}
	const id = "spiffe://example.org/ns/one"
	got, err := st.SetSpiffeID(ctx, "one", id)
	if err != nil || got.SpiffeID != id {
		t.Fatalf("set: %+v %v", got, err)
	}
	if got, err = st.AuthenticateSPIFFE(ctx, id); err != nil || got.ID != a.ID {
		t.Fatalf("authenticate: %+v %v", got, err)
	}
	if _, err := st.SetSpiffeID(ctx, b.ID, id); !errors.Is(err, agents.ErrSpiffeTaken) {
		t.Fatalf("duplicate: %v", err)
	}
	for _, bad := range []string{"not a uri", "https://example.org/x", "spiffe://", "spiffe://Exa mple.org/x"} {
		if _, err := st.SetSpiffeID(ctx, a.ID, bad); !errors.Is(err, agents.ErrBadSpiffeID) {
			t.Fatalf("invalid %q: %v", bad, err)
		}
	}
	if got, err = st.SetSpiffeID(ctx, a.ID, ""); err != nil || got.SpiffeID != "" {
		t.Fatalf("clear: %+v %v", got, err)
	}
	if _, err := st.AuthenticateSPIFFE(ctx, id); !errors.Is(err, agents.ErrUnauthorized) {
		t.Fatalf("after clear: %v", err)
	}
	if _, err := st.AuthenticateSPIFFE(ctx, ""); !errors.Is(err, agents.ErrUnauthorized) {
		t.Fatalf("empty id: %v", err)
	}
	// Two agents without an ID do not collide (NULL, not "").
	if _, err := st.SetSpiffeID(ctx, b.ID, ""); err != nil {
		t.Fatal(err)
	}
	// Revoked agents cannot be changed.
	if _, err := st.Revoke(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetSpiffeID(ctx, "one", id); !errors.Is(err, agents.ErrBadState) {
		t.Fatalf("revoked: %v", err)
	}
}

// fakeClock lets a test move time forward.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time      { return c.t }
func (c *fakeClock) add(d time.Duration) { c.t = c.t.Add(d) }
func (r *rig) clock() *fakeClock {
	c := &fakeClock{t: time.Now()}
	r.st.SetClock(c.now)
	return c
}

func authErr(t *testing.T, st *agents.Store, key string) error {
	t.Helper()
	_, err := st.Authenticate(context.Background(), key)
	return err
}

func TestKeyExpiry(t *testing.T) {
	r := newRig(t)
	clk := r.clock()
	ctx := context.Background()
	secret, a, err := r.st.CreateWithTTL(ctx, r.acct, "ttl", policy.DefaultScope(), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if a.KeyExpiresAt == nil {
		t.Fatal("no expiry on the created agent")
	}
	got, err := r.st.Authenticate(ctx, secret)
	if err != nil || got.ID != a.ID || got.UsedKeyExpiresAt == nil {
		t.Fatalf("fresh key: %v %+v", err, got)
	}
	clk.add(90*24*time.Hour + time.Second)
	err = authErr(t, r.st, secret)
	if !errors.Is(err, agents.ErrKeyExpired) || !errors.Is(err, agents.ErrUnauthorized) {
		t.Fatalf("expired key: %v", err)
	}
	// Clearing the expiry brings the same key back; setting one in the past kills it.
	if _, err := r.st.SetKeyExpiry(ctx, "ttl", 0); err != nil {
		t.Fatal(err)
	}
	if got, err := r.st.Authenticate(ctx, secret); err != nil || got.KeyExpiresAt != nil || got.UsedKeyExpiresAt != nil {
		t.Fatalf("expiry cleared: %v %+v", err, got)
	}
	if _, err := r.st.SetKeyExpiry(ctx, "ttl", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := authErr(t, r.st, secret); err != nil {
		t.Fatal(err)
	}
	clk.add(2 * time.Hour)
	if err := authErr(t, r.st, secret); !errors.Is(err, agents.ErrKeyExpired) {
		t.Fatalf("after set expiry: %v", err)
	}
	// An agent made without a ttl never expires.
	plain, _ := r.agent("plain", policy.DefaultScope())
	clk.add(10 * 365 * 24 * time.Hour)
	if err := authErr(t, r.st, plain); err != nil {
		t.Fatalf("no-expiry key: %v", err)
	}
	if err := authErr(t, r.st, "ag_unknown"); errors.Is(err, agents.ErrKeyExpired) || !errors.Is(err, agents.ErrUnauthorized) {
		t.Fatalf("unknown key must be plain unauthorized: %v", err)
	}
}

func TestRotateKeyGrace(t *testing.T) {
	r := newRig(t)
	clk := r.clock()
	ctx := context.Background()
	old, a := r.agent("rot", policy.DefaultScope())
	fresh, a2, err := r.st.RotateKey(ctx, "rot", 24*time.Hour, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if a2.ID != a.ID || fresh == old || a2.KeyExpiresAt == nil {
		t.Fatalf("rotate: %+v", a2)
	}
	got, err := r.st.Authenticate(ctx, fresh)
	if err != nil || got.UsedPrevKey {
		t.Fatalf("new key: %v %+v", err, got)
	}
	got, err = r.st.Authenticate(ctx, old)
	if err != nil || got.ID != a.ID || !got.UsedPrevKey || got.UsedKeyExpiresAt == nil {
		t.Fatalf("old key in grace: %v %+v", err, got)
	}
	if want := clk.t.Add(24 * time.Hour); got.UsedKeyExpiresAt.Sub(want).Abs() > time.Second {
		t.Fatalf("grace end %v, want %v", got.UsedKeyExpiresAt, want)
	}
	clk.add(24*time.Hour + time.Second)
	if err := authErr(t, r.st, old); !errors.Is(err, agents.ErrKeyExpired) {
		t.Fatalf("old key after grace: %v", err)
	}
	if err := authErr(t, r.st, fresh); err != nil {
		t.Fatalf("new key after grace: %v", err)
	}
}

func TestRotateKeyTwiceAndZeroGrace(t *testing.T) {
	r := newRig(t)
	r.clock()
	ctx := context.Background()
	k1, _ := r.agent("rot2", policy.DefaultScope())
	k2, _, err := r.st.RotateKey(ctx, "rot2", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	k3, _, err := r.st.RotateKey(ctx, "rot2", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Only one previous key is kept: k2 is in grace, k1 is gone.
	if err := authErr(t, r.st, k2); err != nil {
		t.Fatalf("k2 in grace: %v", err)
	}
	if err := authErr(t, r.st, k1); !errors.Is(err, agents.ErrUnauthorized) {
		t.Fatalf("k1 should be gone: %v", err)
	}
	if err := authErr(t, r.st, k3); err != nil {
		t.Fatal(err)
	}
	// Grace 0: the old key stops now, and any earlier previous key goes too.
	k4, _, err := r.st.RotateKey(ctx, "rot2", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, k := range map[string]string{"k2": k2, "k3": k3} {
		if err := authErr(t, r.st, k); !errors.Is(err, agents.ErrUnauthorized) {
			t.Fatalf("%s after grace 0: %v", name, err)
		}
	}
	if err := authErr(t, r.st, k4); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.st.RotateKey(ctx, "nobody", time.Hour, 0); !errors.Is(err, agents.ErrNotFound) {
		t.Fatalf("unknown agent: %v", err)
	}
	if _, _, err := r.st.RotateKey(ctx, "rot2", -time.Hour, 0); !errors.Is(err, agents.ErrBadTTL) {
		t.Fatalf("negative grace: %v", err)
	}
}

// The grace period never outlives the old key's own expiry.
func TestRotateGraceCappedByOldExpiry(t *testing.T) {
	r := newRig(t)
	clk := r.clock()
	ctx := context.Background()
	old, _, err := r.st.CreateWithTTL(ctx, r.acct, "cap", policy.DefaultScope(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.st.RotateKey(ctx, "cap", 24*time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	if err := authErr(t, r.st, old); err != nil {
		t.Fatalf("within old expiry: %v", err)
	}
	clk.add(2 * time.Hour)
	if err := authErr(t, r.st, old); !errors.Is(err, agents.ErrKeyExpired) {
		t.Fatalf("past old expiry: %v", err)
	}
}

func TestKeyOffStillWins(t *testing.T) {
	r := newRig(t)
	r.clock()
	ctx := context.Background()
	old, _ := r.agent("off", policy.DefaultScope())
	fresh, _, err := r.st.RotateKey(ctx, "off", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.st.SetAPIKeyEnabled(ctx, "off", false); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{old, fresh} {
		if err := authErr(t, r.st, k); !errors.Is(err, agents.ErrUnauthorized) || errors.Is(err, agents.ErrKeyExpired) {
			t.Fatalf("key off: %v", err)
		}
	}
}

func TestRevokedAgentKeyCannotRotate(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.agent("gone", policy.DefaultScope())
	if _, err := r.st.Revoke(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.st.RotateKey(ctx, "gone", time.Hour, 0); !errors.Is(err, agents.ErrBadState) {
		t.Fatalf("rotate revoked: %v", err)
	}
	if _, err := r.st.SetKeyExpiry(ctx, "gone", time.Hour); !errors.Is(err, agents.ErrBadState) {
		t.Fatalf("expiry revoked: %v", err)
	}
}
