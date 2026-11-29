package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/policy"
)

// killOnAllow makes the database kill an agent the moment its allow decision
// is logged: after the gateway's snapshot and decision, before its charge.
// It is the kill committing in the middle of an admitted call.
func killOnAllow(t *testing.T, exec func(string) error) {
	t.Helper()
	for _, q := range []string{
		`CREATE FUNCTION test_kill_on_allow() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.decision = 'allow' THEN
				UPDATE agents SET status = 'killed', status_at = now() WHERE id = NEW.agent_id AND status = 'active';
			END IF;
			RETURN NEW;
		END $$`,
		`CREATE TRIGGER test_kill_on_allow AFTER INSERT ON policy_decisions FOR EACH ROW EXECUTE FUNCTION test_kill_on_allow()`,
	} {
		if err := exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

// G3b on anvil 31337: the agent is killed after its payment passed the policy
// check and before it is charged. Nothing is charged, the hold is released,
// and QuorumVault is never asked.
func TestAnvilKillDuringAdmissionSendsNothing(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	killOnAllow(t, func(q string) error { _, err := r.pool.Exec(ctx, q); return err })
	before := r.head()
	code, m := r.pay("echo", "kill-mid")
	if code != http.StatusForbidden || !strings.Contains(fmt.Sprint(m), policy.RuleKilled) {
		t.Fatalf("%d %v", code, m)
	}
	if r.qv.Signs() != 0 || r.vs.Attempts() != 0 || len(r.qv.Bodies()) != 0 || r.qv.TokenFetches() != 0 {
		t.Fatal("QuorumVault was asked")
	}
	if r.head() != before || r.tokenBalance(r.payTo) != 0 {
		t.Fatal("a transaction reached the node")
	}
	if got := r.entryKinds(); got != "hold,release" {
		t.Fatalf("entries %s", got)
	}
	var charges int
	_ = r.pool.QueryRow(ctx, `SELECT count(*) FROM budget_charges`).Scan(&charges)
	if charges != 0 {
		t.Fatalf("%d budget charges", charges)
	}
	r.noActiveHolds()
	// The two decisions on record: the engine's allow, then the refusal at the charge.
	var rules []string
	rows, _ := r.pool.Query(ctx, `SELECT decision || ':' || rule FROM policy_decisions ORDER BY id`)
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		rules = append(rules, s)
	}
	rows.Close()
	if strings.Join(rules, ",") != "allow:allow,deny:"+policy.RuleKilled {
		t.Fatalf("decisions %v", rules)
	}
}
