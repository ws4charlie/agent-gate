package consoleapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/server"
)

// waiting queues a real waiting approval (with a real hold) for an agent.
func (r *rig) waiting(id, agent, acct string, amount money.Nanos) string {
	r.t.Helper()
	ctx := context.Background()
	h, err := ledger.New(r.pool).Reserve(ctx, ledger.ReserveReq{AccountID: acct, Amount: amount, IdemKey: "idem-" + id,
		Kind: ledger.KindPayment, TTL: time.Hour})
	if err != nil {
		r.t.Fatal(err)
	}
	thr := money.Nanos(5_000_000)
	if _, _, err := approval.NewStore(r.pool).Create(ctx, approval.Approval{AgentID: agent, AccountID: acct, IdemKey: "idem-" + id,
		RequestID: "req-" + id, Kind: "payment", Subject: "echo", Payee: "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", Amount: amount,
		Fingerprint: "f", HoldID: h.ID, Network: "eip155:31337", Asset: "eip155:31337/erc20:0x5fbdb2315678afecb367f032d93f642f64180aa3",
		Reason: "over the threshold", Threshold: &thr}, time.Hour); err != nil {
		r.t.Fatal(err)
	}
	var aid string
	if err := r.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE idem_key=$1`, "idem-"+id).Scan(&aid); err != nil {
		r.t.Fatal(err)
	}
	return aid
}

func (r *rig) holdStatus(approvalID string) string {
	r.t.Helper()
	var st string
	if err := r.pool.QueryRow(context.Background(), `SELECT h.status FROM approvals a JOIN holds h ON h.id = a.hold_id WHERE a.id=$1`, approvalID).Scan(&st); err != nil {
		r.t.Fatal(err)
	}
	return st
}

func (r *rig) apprStatus(id string) string {
	r.t.Helper()
	var st string
	if err := r.pool.QueryRow(context.Background(), `SELECT status FROM approvals WHERE id=$1`, id).Scan(&st); err != nil {
		r.t.Fatal(err)
	}
	return st
}

// Roles: anyone signed in lists; only Approver decides. Admin, Operator and
// Viewer cannot, Admin included (roles do not imply each other here).
func TestApprovalRoles(t *testing.T) {
	r := newRig(t)
	id := r.waiting("roles", "acme-bot", "acme-a1", 10_000_000)
	for _, role := range [][]string{{"viewer"}, {"operator"}, {"admin"}, {"admin", "operator"}} {
		for _, act := range []string{"allow", "deny"} {
			res := r.do(http.MethodPost, "/console/v1/approvals/"+id+"/"+act, r.idp.token("acme", role...), "", "")
			if res.code != 403 || !strings.Contains(res.body, "Approver") {
				t.Errorf("%v %s: %d %s", role, act, res.code, res.body)
			}
		}
		if res := r.do(http.MethodGet, "/console/v1/approvals", r.idp.token("acme", role...), "", ""); res.code != 200 {
			t.Errorf("%v list: %d", role, res.code)
		}
	}
	if st := r.apprStatus(id); st != "pending" {
		t.Fatalf("a refused role changed it: %s", st)
	}
	res := r.do(http.MethodPost, "/console/v1/approvals/"+id+"/allow", r.idp.token("acme", "approver"), "", "")
	if res.code != 200 || !strings.Contains(res.body, `"status":"allowed"`) || !strings.Contains(res.body, `"decided_by":"console:user-acme"`) {
		t.Fatalf("approver allow: %d %s", res.code, res.body)
	}
	if r.holdStatus(id) != "active" {
		t.Fatal("an allow must keep the hold for the replay")
	}
}

// Exactly once: a second decision, of either kind, is 409 with the entry as
// it is; an expired entry is 409 too and its hold is released.
func TestApprovalDecidedOnce(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme", "approver")
	id := r.waiting("once", "acme-bot", "acme-a1", 10_000_000)
	if res := r.do(http.MethodPost, "/console/v1/approvals/"+id+"/deny", tok, "", `{"note":"not this vendor"}`); res.code != 200 {
		t.Fatalf("deny: %d %s", res.code, res.body)
	}
	if r.holdStatus(id) != "released" {
		t.Fatalf("deny left the hold %s", r.holdStatus(id))
	}
	for _, act := range []string{"allow", "deny"} {
		res := r.do(http.MethodPost, "/console/v1/approvals/"+id+"/"+act, tok, "", "")
		if res.code != 409 || !strings.Contains(res.body, `"already_decided"`) || !strings.Contains(res.body, `"status":"denied"`) {
			t.Fatalf("second %s: %d %s", act, res.code, res.body)
		}
	}
	exp := r.waiting("expired", "acme-bot", "acme-a1", 10_000_000)
	if _, err := r.pool.Exec(context.Background(), `UPDATE approvals SET expires_at = now() - interval '1 second' WHERE id=$1`, exp); err != nil {
		t.Fatal(err)
	}
	res := r.do(http.MethodPost, "/console/v1/approvals/"+exp+"/allow", tok, "", "")
	if res.code != 409 || !strings.Contains(res.body, `"status":"expired"`) {
		t.Fatalf("expired: %d %s", res.code, res.body)
	}
	if r.apprStatus(exp) != "expired" || r.holdStatus(exp) != "released" {
		t.Fatalf("expired entry: %s, hold %s", r.apprStatus(exp), r.holdStatus(exp))
	}
	if res := r.do(http.MethodPost, "/console/v1/approvals/nope/allow", tok, "", ""); res.code != 404 {
		t.Fatalf("unknown id: %d", res.code)
	}
	if res := r.do(http.MethodPost, "/console/v1/approvals/"+id+"/allow", tok, "", `{"note":"`+strings.Repeat("x", 281)+`"}`); res.code != 400 {
		t.Fatalf("long note: %d", res.code)
	}
}

// One console_audit row per decision, in the decision's transaction, with the
// actor and the note; a refused decision writes none.
func TestApprovalDecisionsAreAudited(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme", "approver")
	a, b := r.waiting("aud-a", "acme-bot", "acme-a1", 10_000_000), r.waiting("aud-b", "acme-bot", "acme-a1", 10_000_000)
	n0 := r.auditRows("")
	r.do(http.MethodPost, "/console/v1/approvals/"+a+"/allow", tok, "", `{"note":"ok for the demo"}`)
	r.do(http.MethodPost, "/console/v1/approvals/"+b+"/deny", tok, "", "")
	r.do(http.MethodPost, "/console/v1/approvals/"+a+"/deny", tok, "", "") // 409
	r.do(http.MethodPost, "/console/v1/approvals/"+b+"/allow", r.idp.token("acme", "admin"), "", "")
	if got := r.auditRows(""); got != n0+2 {
		t.Fatalf("audit rows %d, want %d", got, n0+2)
	}
	var action, target, actor, after string
	if err := r.pool.QueryRow(context.Background(), `SELECT action, target_type, actor_sub, after::text FROM console_audit WHERE target_id=$1`, a).
		Scan(&action, &target, &actor, &after); err != nil {
		t.Fatal(err)
	}
	if action != "approval_allow" || target != "approval" || actor != "user-acme" || !strings.Contains(after, "ok for the demo") ||
		!strings.Contains(after, "console:user-acme") {
		t.Fatalf("audit row: %s %s %s %s", action, target, actor, after)
	}
}

// Separation of duties: the person who caused a request may not decide it.
// No approval records a human requester today, so the hook returns "" in
// production; here it names the caller.
func TestSelfApprovalIsRefused(t *testing.T) {
	r := newRig(t)
	id := r.waiting("self", "acme-bot", "acme-a1", 10_000_000)
	r.s.requester = func(context.Context, pgx.Tx, approval.Approval) (string, error) { return "user-acme", nil }
	n0 := r.auditRows("")
	for _, act := range []string{"allow", "deny"} {
		res := r.do(http.MethodPost, "/console/v1/approvals/"+id+"/"+act, r.idp.token("acme", "approver"), "", "")
		if res.code != 403 || !strings.Contains(res.body, "self_approval") {
			t.Fatalf("%s: %d %s", act, res.code, res.body)
		}
	}
	if r.apprStatus(id) != "pending" || r.auditRows("") != n0 {
		t.Fatal("a self-approval changed something")
	}
	// Someone else may.
	r.s.requester = func(context.Context, pgx.Tx, approval.Approval) (string, error) { return "user-somebody-else", nil }
	if res := r.do(http.MethodPost, "/console/v1/approvals/"+id+"/allow", r.idp.token("acme", "approver"), "", ""); res.code != 200 {
		t.Fatalf("another approver: %d %s", res.code, res.body)
	}
	// The production hook names no one.
	if who, err := requesterOf(context.Background(), nil, approval.Approval{}); who != "" || err != nil {
		t.Fatalf("requesterOf: %q %v", who, err)
	}
}

// The tenant guard for decisions: another tenant's approval, or one in no
// tenant, is 404 for both decisions and nothing changes.
func TestNoCrossTenantDecisions(t *testing.T) {
	r := newRig(t)
	orphan := r.waiting("orphan", "orphan-bot", "orphan-o1", 10_000_000)
	n0 := r.auditRows("")
	for _, c := range []struct{ tenant, id string }{{"acme", "globex-appr-1"}, {"globex", "acme-appr-1"}, {"acme", orphan}, {"globex", orphan}} {
		for _, act := range []string{"allow", "deny"} {
			res := r.do(http.MethodPost, "/console/v1/approvals/"+c.id+"/"+act, r.idp.token(c.tenant, "approver"), "", "")
			if res.code != 404 {
				t.Errorf("%s %s %s: %d %s", c.tenant, act, c.id, res.code, res.body)
			}
		}
	}
	for _, id := range []string{"globex-appr-1", "acme-appr-1", orphan} {
		if st := r.apprStatus(id); st != "pending" {
			t.Errorf("%s is %s", id, st)
		}
	}
	if r.auditRows("") != n0 {
		t.Fatal("a cross-tenant decision was audited")
	}
	// The lists never show another tenant's entries, waiting or decided.
	for _, st := range []string{"waiting", "decided"} {
		res := r.do(http.MethodGet, "/console/v1/approvals?status="+st, r.idp.token("acme", "viewer"), "", "")
		if res.code != 200 || strings.Contains(res.body, "globex") || strings.Contains(res.body, "orphan") {
			t.Errorf("%s list: %d %s", st, res.code, res.body)
		}
	}
}

// overview.open_approvals counts exactly what the waiting list returns.
func TestOpenApprovalsMatchesTheList(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme", "viewer")
	r.waiting("c1", "acme-bot", "acme-a1", 1_000_000)
	exp := r.waiting("c2", "acme-bot", "acme-a1", 1_000_000)
	_, _ = r.pool.Exec(context.Background(), `UPDATE approvals SET expires_at = now() - interval '1 second' WHERE id=$1`, exp) // pending, past its time
	dec := r.waiting("c3", "acme-two", "acme-a2", 1_000_000)
	r.do(http.MethodPost, "/console/v1/approvals/"+dec+"/deny", r.idp.token("acme", "approver"), "", "")
	list := decode[struct {
		Approvals []approvalView `json:"approvals"`
	}](t, r.do(http.MethodGet, "/console/v1/approvals", tok, "", "").body)
	ov := decode[overviewView](t, r.do(http.MethodGet, "/console/v1/overview", tok, "", "").body)
	if int64(len(list.Approvals)) != ov.OpenApprovals || ov.OpenApprovals != 2 {
		t.Fatalf("list %d, overview %d (want 2: the seeded one and c1)", len(list.Approvals), ov.OpenApprovals)
	}
	decided := decode[struct {
		Approvals []approvalView `json:"approvals"`
	}](t, r.do(http.MethodGet, "/console/v1/approvals?status=decided", tok, "", "").body)
	got := map[string]string{}
	for _, a := range decided.Approvals {
		got[a.ID] = a.Status
	}
	if got[exp] != "expired" || got[dec] != "denied" || len(got) != 2 {
		t.Fatalf("decided: %v", got)
	}
	one := decode[approvalView](t, r.do(http.MethodGet, "/console/v1/approvals/"+dec, tok, "", "").body)
	if one.Rail != "x402" || one.Threshold == nil || one.Threshold.USD != "0.005" || one.Asset == "" || one.Network != "eip155:31337" || one.Reason == "" {
		t.Fatalf("item: %+v", one)
	}
}

// Pages of 50, newest first, with a cursor.
func TestApprovalsPaging(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 55; i++ {
		r.waiting(fmt.Sprintf("p%02d", i), "acme-bot", "acme-a1", 1)
	}
	tok := r.idp.token("acme", "viewer")
	type page struct {
		Approvals  []approvalView `json:"approvals"`
		NextCursor *string        `json:"next_cursor"`
	}
	p1 := decode[page](t, r.do(http.MethodGet, "/console/v1/approvals", tok, "", "").body)
	if len(p1.Approvals) != 50 || p1.NextCursor == nil {
		t.Fatalf("page 1: %d", len(p1.Approvals))
	}
	p2 := decode[page](t, r.do(http.MethodGet, "/console/v1/approvals?cursor="+*p1.NextCursor, tok, "", "").body)
	if len(p2.Approvals) != 6 || p2.NextCursor != nil { // 55 + the seeded one
		t.Fatalf("page 2: %d", len(p2.Approvals))
	}
	seen := map[string]bool{}
	for _, a := range append(p1.Approvals, p2.Approvals...) {
		if seen[a.ID] {
			t.Fatalf("%s on both pages", a.ID)
		}
		seen[a.ID] = true
	}
	if res := r.do(http.MethodGet, "/console/v1/approvals?status=all", tok, "", ""); res.code != 400 {
		t.Fatalf("bad status: %d", res.code)
	}
}

func TestBankToolName(t *testing.T) {
	if bankTool != server.BankTool {
		t.Fatalf("bankTool %q, server.BankTool %q", bankTool, server.BankTool)
	}
}
