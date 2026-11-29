package consoleapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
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
	for _, prefix := range []string{"", "console-"} {
		t.Run("prefix="+prefix, func(t *testing.T) { approvalRoles(t, newRigPrefix(t, prefix)) })
	}
}

func approvalRoles(t *testing.T, r *rig) {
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

// U4a-fix1: a deny whose commit went through but reported an error still
// releases the hold: the handler reads the entry as stored and settles it.
func TestDenyReleasesTheHoldAfterACommitError(t *testing.T) {
	r := newRig(t)
	id := r.waiting("commit-err", "acme-bot", "acme-a1", 10_000_000)
	r.s.afterCommit = func() error { return errors.New("injected: the commit's answer was lost") }
	res := r.do(http.MethodPost, "/console/v1/approvals/"+id+"/deny", r.idp.token("acme", "approver"), "", "")
	r.s.afterCommit = nil
	if res.code != 500 {
		t.Fatalf("want the error answered: %d %s", res.code, res.body)
	}
	if r.apprStatus(id) != "denied" || r.holdStatus(id) != "released" {
		t.Fatalf("after a lost commit answer: %s, hold %s", r.apprStatus(id), r.holdStatus(id))
	}
	// An allow in the same situation keeps the hold for the replay.
	id2 := r.waiting("commit-err-allow", "acme-bot", "acme-a1", 10_000_000)
	r.s.afterCommit = func() error { return errors.New("injected") }
	r.do(http.MethodPost, "/console/v1/approvals/"+id2+"/allow", r.idp.token("acme", "approver"), "", "")
	r.s.afterCommit = nil
	if r.apprStatus(id2) != "approved" || r.holdStatus(id2) != "active" {
		t.Fatalf("allow: %s, hold %s", r.apprStatus(id2), r.holdStatus(id2))
	}
}

// An empty body is {}, whatever the Content-Type says.
func TestDecisionWithAnEmptyBody(t *testing.T) {
	r := newRig(t)
	id := r.waiting("empty", "acme-bot", "acme-a1", 1)
	req, _ := http.NewRequest(http.MethodPost, r.srv.URL+"/console/v1/approvals/"+id+"/allow", strings.NewReader("  \n"))
	req.Header.Set("Authorization", "Bearer "+r.idp.token("acme", "approver"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("empty JSON body: %d", resp.StatusCode)
	}
	id2 := r.waiting("bad-body", "acme-bot", "acme-a1", 1)
	if res := r.do(http.MethodPost, "/console/v1/approvals/"+id2+"/allow", r.idp.token("acme", "approver"), "", `{"note":1}`); res.code != 400 {
		t.Fatalf("a bad body: %d", res.code)
	}
}

// race runs a and b at the same time, n rounds, each on a fresh waiting
// entry, and checks the outcome with check.
func (r *rig) race(n int, a, b func(id string) bool, check func(id string, aWon, bWon bool)) {
	r.t.Helper()
	for i := 0; i < n; i++ {
		id := r.waiting(fmt.Sprintf("race-%d-%d", time.Now().UnixNano(), i), "acme-bot", "acme-a1", 1_000_000)
		var aWon, bWon bool
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() { defer wg.Done(); <-start; aWon = a(id) }()
		go func() { defer wg.Done(); <-start; bWon = b(id) }()
		close(start)
		wg.Wait()
		check(id, aWon, bWon)
	}
}

func (r *rig) auditFor(id string) int { return r.auditRows(id) }

// U4a-fix1 race tests: exactly one decision wins, each console win has one
// audit row, and the hold matches the final state.
func TestApprovalRaces(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	tok := r.idp.token("acme", "approver")
	console := func(act string) func(string) bool {
		return func(id string) bool {
			res := r.do(http.MethodPost, "/console/v1/approvals/"+id+"/"+act, tok, "", "")
			if res.code != 200 && res.code != 409 {
				t.Errorf("console %s: %d %s", act, res.code, res.body)
			}
			return res.code == 200
		}
	}
	// Load the IdP keys first: two concurrent first requests on a cold key
	// cache can see a 401 (a verifier issue reported in U4a-r2, not this test's subject).
	if res := r.do(http.MethodGet, "/console/v1/approvals", tok, "", ""); res.code != 200 {
		t.Fatalf("warm-up: %d", res.code)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	cli := &approval.Queue{Store: approval.NewStore(r.pool), Ledger: ledger.New(r.pool), Log: quiet}
	holdFor := map[string]string{"approved": "active", "denied": "released", "expired": "released"}

	t.Run("console allow vs console deny", func(t *testing.T) {
		r.race(15, console("allow"), console("deny"), func(id string, a, d bool) {
			st := r.apprStatus(id)
			if a == d || (a && st != "approved") || (d && st != "denied") || r.auditFor(id) != 1 || r.holdStatus(id) != holdFor[st] {
				t.Fatalf("allow %v deny %v: %s, %d audit rows, hold %s", a, d, st, r.auditFor(id), r.holdStatus(id))
			}
		})
	})
	t.Run("console allow vs CLI allow", func(t *testing.T) {
		r.race(15, console("allow"), func(id string) bool {
			_, err := cli.Allow(ctx, id, "alice")
			if err != nil && !errors.Is(err, approval.ErrNotPending) {
				t.Errorf("cli: %v", err)
			}
			return err == nil
		}, func(id string, c, l bool) {
			var by string
			_ = r.pool.QueryRow(ctx, `SELECT decided_by FROM approvals WHERE id=$1`, id).Scan(&by)
			wantAudit, wantBy := 0, "alice"
			if c {
				wantAudit, wantBy = 1, "console:user-acme"
			}
			if c == l || r.apprStatus(id) != "approved" || by != wantBy || r.auditFor(id) != wantAudit || r.holdStatus(id) != "active" {
				t.Fatalf("console %v cli %v: %s by %q, %d audit rows, hold %s", c, l, r.apprStatus(id), by, r.auditFor(id), r.holdStatus(id))
			}
		})
	})
	t.Run("console allow vs expiry", func(t *testing.T) {
		// The sweeper's clock is past the entry's expiry; the console's is not.
		// Whichever moves the pending entry first wins: allow -> approved, or
		// the expiry -> expired with its hold released. (A sweep that runs
		// after an allow may still expire the approved entry: the approval
		// then lapsed unused, which is the queue's rule, and its hold goes too.)
		// (The seed's hand-made holds are not counted in their accounts, so
		// releasing them fails and is logged; the logger is quiet here.)
		sweeper := &approval.Queue{Store: approval.NewStore(r.pool), Ledger: ledger.New(r.pool), Log: quiet}
		sweeper.SetClock(func() time.Time { return time.Now().Add(2 * time.Hour) })
		r.race(15, console("allow"), func(id string) bool {
			due, err := sweeper.ExpireDue(ctx)
			if err != nil {
				t.Error(err)
			}
			for _, a := range due {
				if a.ID == id {
					_, _ = sweeper.Sweep(ctx) // releases it (and retries any other)
					return a.DecidedBy == ""
				}
			}
			return false
		}, func(id string, a, e bool) {
			st := r.apprStatus(id)
			var by string
			_ = r.pool.QueryRow(ctx, `SELECT decided_by FROM approvals WHERE id=$1`, id).Scan(&by)
			if a == e || (a && by != "console:user-acme") || (e && (by != "" || st != "expired")) {
				t.Fatalf("allow %v expiry %v: %s by %q", a, e, st, by)
			}
			if wantAudit := map[bool]int{true: 1, false: 0}[a]; r.auditFor(id) != wantAudit {
				t.Fatalf("allow %v: %d audit rows", a, r.auditFor(id))
			}
			if st == "expired" {
				_, _ = sweeper.Sweep(ctx)
			}
			if r.holdStatus(id) != holdFor[st] {
				t.Fatalf("%s with hold %s", st, r.holdStatus(id))
			}
		})
	})
}
