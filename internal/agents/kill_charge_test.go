package agents_test

import (
	"context"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

// G3b: a kill (or revoke) that commits after a request's snapshot refuses
// its charge, before any window or charge row is written. An active agent
// is charged as before.
func TestChargeRefusesAnAgentStoppedAfterItsSnapshot(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for _, c := range []struct {
		name string
		stop func(string) error
		rule string
	}{
		{"kill", func(id string) error { _, err := r.st.Kill(ctx, id); return err }, policy.RuleKilled},
		{"revoke", func(id string) error { _, err := r.st.Revoke(ctx, id); return err }, policy.RuleRevoked},
		{"none", func(string) error { return nil }, ""},
	} {
		_, a := r.agent("stop-"+c.name, policy.Scope{DailyBudget: policy.Limit(1000), VelocityPerMinute: policy.Limit(1000)})
		snap, err := r.st.Snapshot(ctx, a.ID, "")
		if err != nil || snap.Status != policy.StatusActive {
			t.Fatalf("%s: snapshot %v %v", c.name, snap.Status, err)
		}
		if err := c.stop(a.ID); err != nil {
			t.Fatal(err)
		}
		rule, err := r.st.Charge(ctx, agents.ChargeReq{HoldID: r.hold(7), AgentID: a.ID, Amount: 7, Scope: snap.Scope, Account: snap.Account})
		if err != nil || rule != c.rule {
			t.Fatalf("%s: rule %q %v, want %q", c.name, rule, err, c.rule)
		}
		var charges, windows int
		_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM budget_charges WHERE agent_id=$1`, a.ID).Scan(&charges)
		_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM budget_windows WHERE agent_id=$1`, a.ID).Scan(&windows)
		if want := map[bool]int{true: 0, false: 1}[c.rule != ""]; charges != want || (c.rule != "" && windows != 0) {
			t.Fatalf("%s: %d charges, %d windows", c.name, charges, windows)
		}
	}
}
