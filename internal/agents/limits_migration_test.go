package agents_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/db"
	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

// oldLimits is a scope's limits as stored before migration 0017, where 0 (or
// less) meant "no limit".
type oldLimits struct {
	Daily    int64 `json:"daily_budget_nanos"`
	Task     int64 `json:"task_budget_nanos"`
	Velocity int64 `json:"velocity_per_minute_nanos"`
	Approval int64 `json:"approval_threshold_nanos"`
}

// oldVerdict is the verdict of the engine before P5 for a model call whose
// model is in scope: the budget, task, velocity and approval rules, with
// "limit > 0" meaning a limit is set.
func oldVerdict(l oldLimits, day, task, vel, amt int64) policy.Verdict {
	over := func(limit, spent int64) bool { return limit > 0 && spent+amt > limit }
	if over(l.Daily, day) || over(l.Task, task) || over(l.Velocity, vel) {
		return policy.Deny
	}
	if l.Approval > 0 && amt > l.Approval {
		return policy.RequireApproval
	}
	return policy.Allow
}

// Migration 0017 turns every stored "no limit" 0 into an absent limit, so an
// agent's decisions are the same before and after it, on the same requests.
// It also fills the new month and account windows from the day windows.
func TestMigration0017KeepsBehaviour(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.NewAt(t, "0016_console_audit")
	led := ledger.New(pool)
	acct, err := led.CreateAccount(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := led.Deposit(ctx, acct, 1000*money.Nanos(1e9), "dep", ""); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	day := "day:" + now.Format("2006-01-02")

	// Scopes as the CLI, the old console and the U3a console API wrote them.
	seeds := []struct {
		id    string
		scope string
		day   int64 // spent today
		vel   int64 // spent in the last minute
	}{
		{"all-zero", `{"models":["*"],"tools":["*"],"payees":null,"daily_budget_nanos":0,"task_budget_nanos":0,"velocity_per_minute_nanos":0,"approval_threshold_nanos":0}`, 1 << 40, 1 << 30},
		{"mixed", `{"models":["*"],"tools":["*"],"payees":null,"daily_budget_nanos":100,"task_budget_nanos":0,"velocity_per_minute_nanos":0,"approval_threshold_nanos":50}`, 60, 0},
		{"absent", `{"models":["*"],"tools":["*"]}`, 5000, 0},
		{"negative", `{"models":["*"],"tools":["*"],"daily_budget_nanos":-5,"approval_threshold_nanos":-1}`, 10, 0},
		{"all-set", `{"models":["*"],"tools":["*"],"payees":[],"daily_budget_nanos":1000,"task_budget_nanos":500,"velocity_per_minute_nanos":300,"approval_threshold_nanos":200,"secrets":"block"}`, 400, 0},
	}
	for i, s := range seeds {
		if _, err := pool.Exec(ctx, `INSERT INTO agents (id, account_id, name, key_hash, scope) VALUES ($1, $2, $1, $3, $4)`,
			s.id, acct, []byte(fmt.Sprintf("hash-%d", i)), s.scope); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO budget_windows (agent_id, window_key, spent_nanos) VALUES ($1, $2, $3), ($1, 'task:default', $3)`,
			s.id, day, s.day); err != nil {
			t.Fatal(err)
		}
		if s.vel > 0 { // recent spend in the velocity minute: a charge row with its hold
			h, err := led.Reserve(ctx, ledger.ReserveReq{AccountID: acct, Amount: money.Nanos(1), IdemKey: "v-" + s.id, Kind: ledger.KindModel, TTL: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO budget_charges (hold_id, agent_id, day_key, task_key, amount_nanos, at) VALUES ($1,$2,$3,'task:default',$4,$5)`,
				h.ID, s.id, day, s.vel, now.Add(-10*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
	}
	amounts := []int64{1, 40, 50, 51, 100, 199, 200, 201, 1000, 1 << 35}
	want := map[string]policy.Verdict{}
	for _, s := range seeds {
		var l oldLimits
		if err := json.Unmarshal([]byte(s.scope), &l); err != nil {
			t.Fatal(err)
		}
		for _, amt := range amounts {
			want[fmt.Sprint(s.id, "/", amt)] = oldVerdict(l, s.day, s.day, s.vel, amt)
		}
	}

	if _, err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate 0017: %v", err)
	}
	st := agents.NewStore(pool)
	for _, s := range seeds {
		snap, err := st.Snapshot(ctx, s.id, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, amt := range amounts {
			d := policy.Evaluate(policy.Request{AgentID: s.id, Kind: policy.KindModel, Model: "m", Amount: money.Nanos(amt)}, snap)
			if w := want[fmt.Sprint(s.id, "/", amt)]; d.Verdict != w {
				t.Errorf("%s, %d nanos: %s/%s after the migration, %s before", s.id, amt, d.Verdict, d.Rule, w)
			}
		}
		// The month and account windows start from what the day windows held.
		if snap.MonthlySpent != money.Nanos(s.day) {
			t.Errorf("%s: month window %d, want %d", s.id, snap.MonthlySpent, s.day)
		}
	}
	// What is left of each scope: only the limits that were set, and the
	// marker of the current format.
	for id, wantKeys := range map[string]string{
		"all-zero": "[models payees schema tools]", "mixed": "[approval_threshold_nanos daily_budget_nanos models payees schema tools]",
		"absent": "[models schema tools]", "negative": "[models schema tools]",
		"all-set": "[approval_threshold_nanos daily_budget_nanos models payees schema secrets task_budget_nanos tools velocity_per_minute_nanos]",
	} {
		var keys string
		if err := pool.QueryRow(ctx, `SELECT array_agg(k ORDER BY k)::text FROM agents, jsonb_object_keys(scope) k WHERE id=$1`, id).Scan(&keys); err != nil {
			t.Fatal(err)
		}
		if got := "[" + keys[1:len(keys)-1] + "]"; fmt.Sprint(got) != pgArrayText(wantKeys) {
			t.Errorf("%s: scope keys %s, want %s", id, got, wantKeys)
		}
	}
	var acctDay int64
	if err := pool.QueryRow(ctx, `SELECT spent_nanos FROM account_budget_windows WHERE account_id=$1 AND window_key=$2`, acct, day).Scan(&acctDay); err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, s := range seeds {
		sum += s.day
	}
	if acctDay != sum {
		t.Errorf("account day window %d, want %d", acctDay, sum)
	}
	// Old charges know their month and account, so closing them corrects the new windows.
	var missing int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM budget_charges WHERE month_key = '' OR account_id = ''`).Scan(&missing)
	if missing != 0 {
		t.Errorf("%d charges without a month or account", missing)
	}
}

// pgArrayText turns the want form "[a b]" into the bracketed array text the
// query gives ("[a,b]").
func pgArrayText(s string) string {
	out := []byte(s)
	for i := range out {
		if out[i] == ' ' {
			out[i] = ','
		}
	}
	return string(out)
}
