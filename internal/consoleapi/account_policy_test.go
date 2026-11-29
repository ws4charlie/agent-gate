package consoleapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/policy/policytest"
)

const goodAccountPolicy = `{"daily_budget":"10","monthly_budget":"0","task_budget":null,"velocity_per_minute":null,
	"approval_threshold":"1.50","max_per_payment":"2","models":[],"tools":["echo"],"payees":[],
	"assets":["eip155:31337:0x5FbDB2315678afecb367f032d93F642f64180aa3"]}`

// GET and PUT /console/v1/policies/accounts/{id}: the version, If-Match, a
// real zero, one audit row per write, and the store reads what was written.
func TestAccountPolicyReadWrite(t *testing.T) {
	r := newRig(t)
	op := r.idp.token("acme", "operator")
	path := "/console/v1/policies/accounts/acme-a1"

	get := r.do(http.MethodGet, path, r.idp.token("acme", "viewer"), "", "")
	if get.code != 200 || get.etag == "" {
		t.Fatalf("GET: %d %s", get.code, get.body)
	}
	v := decode[accountPolicyView](t, get.body)
	if v.AccountID != "acme-a1" || v.DailyBudget != nil || v.MaxPerPayment != nil || len(v.Tools) != 0 || v.Version != get.etag {
		t.Fatalf("no policy yet: %s", get.body)
	}

	if res := r.do(http.MethodPut, path, op, "", goodAccountPolicy); res.code != 428 {
		t.Fatalf("no If-Match: %d %s", res.code, res.body)
	}
	if res := r.do(http.MethodPut, path, op, "*", goodAccountPolicy); res.code != 428 {
		t.Fatalf("If-Match *: %d %s", res.code, res.body)
	}
	n0 := r.auditRows("acme-a1")
	put := r.do(http.MethodPut, path, op, get.etag, goodAccountPolicy)
	if put.code != 200 || put.etag == "" || put.etag == get.etag {
		t.Fatalf("PUT: %d %s", put.code, put.body)
	}
	pv := decode[accountPolicyView](t, put.body)
	if pv.DailyBudget == nil || pv.DailyBudget.USD != "10" || pv.MonthlyBudget == nil || pv.MonthlyBudget.Nanos != 0 ||
		pv.TaskBudget != nil || pv.MaxPerPayment.USD != "2" || len(pv.Assets) != 1 ||
		pv.Assets[0] != "eip155:31337/erc20:0x5fbdb2315678afecb367f032d93f642f64180aa3" {
		t.Fatalf("PUT answer: %s", put.body)
	}
	if r.auditRows("acme-a1") != n0+1 {
		t.Fatalf("audit rows %d, want %d", r.auditRows("acme-a1"), n0+1)
	}
	var target, action string
	var changed bool
	if err := r.pool.QueryRow(context.Background(), `SELECT target_type, action, changed FROM console_audit WHERE target_id='acme-a1' ORDER BY id DESC LIMIT 1`).
		Scan(&target, &action, &changed); err != nil || target != "account" || action != "set_account_policy" || !changed {
		t.Fatalf("audit row: %s %s %v %v", target, action, changed, err)
	}

	// The engine's store reads the same policy, a real zero included.
	ap, ok, err := agents.NewStore(r.pool).AccountPolicy(context.Background(), "acme-a1")
	if err != nil || !ok || ap.MonthlyBudget == nil || *ap.MonthlyBudget != 0 || *ap.DailyBudget != 10*money.Nanos(1e9) || ap.TaskBudget != nil {
		t.Fatalf("store: %+v %v %v", ap, ok, err)
	}

	// A stale version: 409 with the current state, nothing written.
	stale := r.do(http.MethodPut, path, op, get.etag, strings.Replace(goodAccountPolicy, `"10"`, `"99"`, 1))
	if stale.code != 409 || stale.etag != put.etag || !strings.Contains(stale.body, `"current"`) {
		t.Fatalf("stale: %d %s", stale.code, stale.body)
	}
	// The same policy again: no change, still audited.
	same := r.do(http.MethodPut, path, op, put.etag, goodAccountPolicy)
	if same.code != 200 || same.etag != put.etag || r.auditRows("acme-a1") != n0+2 {
		t.Fatalf("same policy: %d %s", same.code, same.body)
	}
	// Bad bodies.
	for name, body := range map[string]string{
		"missing field": `{"daily_budget":null}`,
		"bad asset":     strings.Replace(goodAccountPolicy, `eip155:31337:0x5FbDB2315678afecb367f032d93F642f64180aa3`, `usdc`, 1),
		"negative":      strings.Replace(goodAccountPolicy, `"10"`, `"-1"`, 1),
		"secrets":       strings.Replace(goodAccountPolicy, `"tools"`, `"secrets":"block","tools"`, 1),
	} {
		if res := r.do(http.MethodPut, path, op, put.etag, body); res.code != 400 {
			t.Errorf("%s: %d %s", name, res.code, res.body)
		}
	}
}

// Roles and tenants: a viewer cannot write; another tenant's account (or one
// in no tenant) is 404 for both read and write, and nothing changes.
func TestAccountPolicyRolesAndTenants(t *testing.T) {
	r := newRig(t)
	acme := "/console/v1/policies/accounts/acme-a1"
	v := r.do(http.MethodGet, acme, r.idp.token("acme", "viewer"), "", "").etag
	for _, role := range []string{"viewer", "approver"} {
		if res := r.do(http.MethodPut, acme, r.idp.token("acme", role), v, goodAccountPolicy); res.code != 403 {
			t.Errorf("%s PUT: %d %s", role, res.code, res.body)
		}
	}
	if res := r.do(http.MethodPut, acme, r.idp.token("acme", "admin"), v, goodAccountPolicy); res.code != 200 {
		t.Errorf("admin PUT: %d %s", res.code, res.body)
	}
	n0 := r.auditRows("")
	for _, c := range []struct{ tenant, account string }{{"acme", "globex-g1"}, {"globex", "acme-a1"}, {"acme", "orphan-o1"}, {"acme", "nope"}} {
		path := "/console/v1/policies/accounts/" + c.account
		if res := r.do(http.MethodGet, path, r.idp.token(c.tenant, "viewer"), "", ""); res.code != 404 {
			t.Errorf("%s reads %s: %d", c.tenant, c.account, res.code)
		}
		if res := r.do(http.MethodPut, path, r.idp.token(c.tenant, "operator"), v, goodAccountPolicy); res.code != 404 {
			t.Errorf("%s writes %s: %d %s", c.tenant, c.account, res.code, res.body)
		}
	}
	if r.auditRows("") != n0 {
		t.Fatal("a refused write left an audit row")
	}
	var n int
	_ = r.pool.QueryRow(context.Background(), `SELECT count(*) FROM account_policies WHERE account_id <> 'acme-a1'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d account policies written outside the caller's tenant", n)
	}
}

// P5-fix1: the agent policy body goes onto the stored scope field by field.
// It carries every field of policy.Scope but the schema marker; a field
// added to policy.Scope later and not to the body stays as stored instead of
// being wiped.
func TestPolicyEditCoversTheScope(t *testing.T) {
	var e policyEdit
	if err := json.Unmarshal([]byte(goodPolicy), &e); err != nil {
		t.Fatal(err)
	}
	carried := []string{"Models", "Tools", "Payees", "Assets", "DailyBudget", "MonthlyBudget", "TaskBudget", "VelocityPerMinute",
		"ApprovalThreshold", "MaxPerPayment", "Secrets"}
	got := policytest.CheckEdit(t, carried, e.apply)
	if got.DailyBudget == nil || *got.DailyBudget != 25_500_000_000 || got.MonthlyBudget != nil || len(got.Assets) != 1 {
		t.Fatalf("the body's fields: %+v", got)
	}
}

// A PUT writes the scope in the current format, and a scope a pre-0017
// writer left reads its 0 limits as no limit, with one warning.
func TestAgentPolicySchemaMarker(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	tok := r.idp.token("acme", "operator")
	if res := r.do(http.MethodPut, "/console/v1/policies/agents/acme-bot", tok, r.version("acme", "acme-bot"), goodPolicy); res.code != 200 {
		t.Fatalf("%d %s", res.code, res.body)
	}
	if _, _, scope := r.agentRow("acme-bot"); scope["schema"] != float64(policy.ScopeSchema) {
		t.Fatalf("stored scope %v", scope)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET scope='{"models":["*"],"tools":["echo"],"payees":[],"daily_budget_nanos":0}' WHERE id='acme-two'`); err != nil {
		t.Fatal(err)
	}
	res := r.do(http.MethodGet, "/console/v1/agents/acme-two", r.idp.token("acme", "viewer"), "", "")
	a := decode[agentView](t, res.body)
	if res.code != 200 || a.Scope.DailyBudget != nil {
		t.Fatalf("legacy 0 read as a limit: %s", res.body)
	}
	if l := r.log.String(); !strings.Contains(l, "before migration 0017") || !strings.Contains(l, "acme-two") {
		t.Fatalf("no warning:\n%s", l)
	}
}
