package consoleapi

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type resp struct {
	code int
	body string
	etag string
}

// do sends a request with a JSON body (or none) and If-Match (or none).
func (r *rig) do(method, path, tok, ifMatch, body string) resp {
	r.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, r.srv.URL+path, rd)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, string(b), res.Header.Get("ETag")}
}

// version reads an agent's current ETag through the API.
func (r *rig) version(tenant, id string) string {
	r.t.Helper()
	res := r.do(http.MethodGet, "/console/v1/agents/"+id, r.idp.token(tenant, "viewer"), "", "")
	if res.code != 200 || res.etag == "" {
		r.t.Fatalf("GET agent %s: %d %s", id, res.code, res.body)
	}
	return res.etag
}

// auditRows counts console_audit rows (optionally for one agent).
func (r *rig) auditRows(id string) int {
	r.t.Helper()
	var n int
	q, args := `SELECT count(*) FROM console_audit`, []any{}
	if id != "" {
		q, args = q+` WHERE target_id = $1`, []any{id}
	}
	if err := r.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) agentRow(id string) (name, status string, scope map[string]any) {
	r.t.Helper()
	var raw []byte
	if err := r.pool.QueryRow(context.Background(), `SELECT name, status, scope FROM agents WHERE id = $1`, id).Scan(&name, &status, &raw); err != nil {
		r.t.Fatal(err)
	}
	_ = json.Unmarshal(raw, &scope)
	return
}

const goodPolicy = `{"daily_budget":"25.50","monthly_budget":null,"task_budget":null,"velocity_per_minute":"1","approval_threshold":"2.00",
	"max_per_payment":"5","assets":["eip155:31337/erc20:0x5FbDB2315678afecb367f032d93F642f64180aa3"],
	"models":["claude-sonnet-5-5","openai/*"],"tools":["echo","premium"],
	"payees":["0x70997970C51812dc3A010C7d01b50e0d17dc79C8","rcp_northwind"],"secrets":"block"}`

// writes is every write endpoint, as (method, path for agent id, body).
func writes(id string) []struct{ name, method, path, body string } {
	return []struct{ name, method, path, body string }{
		{"kill", http.MethodPost, "/console/v1/agents/" + id + "/kill", ""},
		{"resume", http.MethodPost, "/console/v1/agents/" + id + "/resume", ""},
		{"rename", http.MethodPatch, "/console/v1/agents/" + id, `{"name":"` + id + `-renamed"}`},
		{"set_policy", http.MethodPut, "/console/v1/policies/agents/" + id, goodPolicy},
	}
}

// Roles: Operator and Admin write; Viewer, Approver and an unknown role get
// 403; no token 401; a token with an unknown tenant 403. Nothing is audited
// for a refusal.
func TestWriteRoles(t *testing.T) {
	for _, prefix := range []string{"", "console-"} {
		t.Run("prefix="+prefix, func(t *testing.T) { writeRoles(t, newRigPrefix(t, prefix)) })
	}
}

func writeRoles(t *testing.T, r *rig) {
	for _, w := range writes("acme-bot") {
		for _, c := range []struct {
			name  string
			token string
			want  int
		}{
			{"viewer", r.idp.token("acme", "viewer"), 403},
			{"approver", r.idp.token("acme", "approver"), 403},
			{"unknown role", r.idp.token("acme", "superuser"), 403},
			{"no token", "", 401},
			{"unknown tenant", r.idp.token("initech", "admin"), 403},
			{"operator", r.idp.token("acme", "operator"), 200},
			{"admin", r.idp.token("acme", "admin"), 200},
		} {
			before := r.auditRows("")
			v := r.version("acme", "acme-bot")
			res := r.do(w.method, w.path, c.token, v, w.body)
			if res.code != c.want {
				t.Errorf("%s as %s: HTTP %d, want %d: %s", w.name, c.name, res.code, c.want, res.body)
			}
			if c.want == 403 && c.name != "unknown tenant" && !strings.Contains(res.body, "Operator or Admin") {
				t.Errorf("%s as %s: the refusal does not say who may: %s", w.name, c.name, res.body)
			}
			want := 0
			if c.want == 200 {
				want = 1
			}
			if got := r.auditRows("") - before; got != want {
				t.Errorf("%s as %s: %d audit rows, want %d", w.name, c.name, got, want)
			}
			if w.name == "rename" && c.want == 200 { // rename back so the next call's body is new again
				r.do(http.MethodPatch, w.path, r.idp.token("acme", "admin"), r.version("acme", "acme-bot"), `{"name":"acme-bot"}`)
			}
		}
	}
}

// The cross-tenant guard for writes: acme can change no globex agent (404,
// the same as an agent that does not exist), the agent stays as it was and no
// audit row is written; and the other way round.
func TestNoCrossTenantWrites(t *testing.T) {
	r := newRig(t)
	// orphan-bot's account belongs to no tenant at all.
	var orphanVersion string
	{
		var name, status string
		var scope []byte
		if err := r.pool.QueryRow(context.Background(), `SELECT name, status, scope FROM agents WHERE id = 'orphan-bot'`).Scan(&name, &status, &scope); err != nil {
			t.Fatal(err)
		}
		var st agentState
		st.Name, st.Status = name, status
		_ = json.Unmarshal(scope, &st.Scope)
		orphanVersion = st.version()
	}
	for _, pair := range [][2]string{{"acme", "globex"}, {"globex", "acme"}, {"acme", "orphan"}, {"globex", "orphan"}} {
		own, other := pair[0], pair[1]
		tok := r.idp.token(own, "admin")
		victim := other + "-bot"
		v := orphanVersion
		if other != "orphan" {
			v = r.version(other, victim)
		}
		name0, status0, scope0 := r.agentRow(victim)
		for _, w := range writes(victim) {
			for _, ifMatch := range []string{v, "*"} {
				logged := strings.Count(r.log.String(), "write refused")
				res := r.do(w.method, w.path, tok, ifMatch, w.body)
				if n := strings.Count(r.log.String(), "write refused") - logged; n != 1 {
					t.Errorf("%s writes %s %s: %d refusal log lines, want 1", own, w.name, victim, n)
				}
				if w.name != "kill" && ifMatch == "*" {
					continue // refused before the tenant is even looked at (428)
				}
				if res.code != 404 {
					t.Errorf("%s writes %s %s (If-Match %s): HTTP %d, want 404: %s", own, w.name, victim, ifMatch, res.code, res.body)
				}
				if strings.Contains(strings.ToLower(res.body), other) {
					t.Errorf("%s writes %s: the refusal leaks %s data: %s", own, w.name, other, res.body)
				}
			}
		}
		name1, status1, scope1 := r.agentRow(victim)
		b0, _ := json.Marshal(scope0)
		b1, _ := json.Marshal(scope1)
		if name0 != name1 || status0 != status1 || string(b0) != string(b1) {
			t.Errorf("%s changed %s: %s/%s/%s -> %s/%s/%s", own, victim, name0, status0, b0, name1, status1, b1)
		}
		if n := r.auditRows(victim); n != 0 {
			t.Errorf("%d audit rows for %s after %s's refused writes", n, victim, own)
		}
	}
}

func TestIfMatch(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme", "operator")
	path := "/console/v1/policies/agents/acme-bot"
	v0 := r.version("acme", "acme-bot")

	if res := r.do(http.MethodPut, path, tok, "", goodPolicy); res.code != 428 || !strings.Contains(res.body, "precondition_required") {
		t.Errorf("no If-Match: %d %s", res.code, res.body)
	}
	if res := r.do(http.MethodPut, path, tok, "*", goodPolicy); res.code != 428 {
		t.Errorf("If-Match * on a policy write: %d %s", res.code, res.body)
	}
	res := r.do(http.MethodPut, path, tok, v0, goodPolicy)
	if res.code != 200 || res.etag == "" || res.etag == v0 {
		t.Fatalf("current If-Match: %d etag %q (was %q): %s", res.code, res.etag, v0, res.body)
	}
	var after agentView
	_ = json.Unmarshal([]byte(res.body), &after)
	if after.Version != res.etag || after.Scope.DailyBudget.USD != "25.5" || after.Scope.Secrets != "block" {
		t.Errorf("after the write: %+v", after)
	}
	// v0 is stale now: 409 with the current state and its version.
	stale := r.do(http.MethodPut, path, tok, v0, strings.Replace(goodPolicy, "25.50", "99", 1))
	var conflict struct {
		Error   string    `json:"error"`
		Current agentView `json:"current"`
	}
	_ = json.Unmarshal([]byte(stale.body), &conflict)
	if stale.code != 409 || conflict.Error != "version_conflict" || conflict.Current.Version != res.etag ||
		conflict.Current.Scope.DailyBudget.USD != "25.5" || stale.etag != res.etag {
		t.Errorf("stale If-Match: %d %s", stale.code, stale.body)
	}
	// Kill accepts * (an emergency stop must not fail on a stale page).
	if k := r.do(http.MethodPost, "/console/v1/agents/acme-bot/kill", tok, "*", ""); k.code != 200 || !strings.Contains(k.body, `"status":"killed"`) {
		t.Errorf("kill with If-Match *: %d %s", k.code, k.body)
	}
	// A kill changed the version: the policy write from before it is stale.
	if s := r.do(http.MethodPut, path, tok, res.etag, goodPolicy); s.code != 409 {
		t.Errorf("policy write after a kill with the old version: %d", s.code)
	}
}

func TestPolicyValidation(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme", "operator")
	path := "/console/v1/policies/agents/acme-bot"
	set := func(field, value string) string {
		var m map[string]json.RawMessage
		_ = json.Unmarshal([]byte(goodPolicy), &m)
		if value == "<missing>" {
			delete(m, field)
		} else {
			m[field] = json.RawMessage(value)
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	long := func(n int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = `"tool-` + strings.Repeat("x", 3) + string(rune('a'+i%26)) + `-` + itoa(i) + `"`
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	for _, c := range []struct {
		name, body string
		want       int
		wantMsg    string
	}{
		{"good", goodPolicy, 200, ""},
		{"null means no limit", set("daily_budget", "null"), 200, ""},
		{"zero is a real zero", set("daily_budget", `"0"`), 200, ""},
		{"zero with decimals", set("approval_threshold", `"0.00"`), 200, ""},
		{"zero max per payment", set("max_per_payment", `"0"`), 200, ""},
		{"monthly budget", set("monthly_budget", `"100"`), 200, ""},
		{"monthly missing", set("monthly_budget", "<missing>"), 400, "required"},
		{"max per payment missing", set("max_per_payment", "<missing>"), 400, "required"},
		{"assets missing", set("assets", "<missing>"), 400, "required"},
		{"assets empty means any", set("assets", `[]`), 200, ""},
		{"asset pair form", set("assets", `["eip155:84532:0x036CbD53842c5426634e7929541eC2318f3dCF7e"]`), 200, ""},
		{"asset not CAIP-19", set("assets", `["usdc"]`), 400, "not an asset"},
		{"asset wildcard", set("assets", `["*"]`), 400, "not an asset"},
		{"asset bad contract", set("assets", `["eip155:31337/erc20:0x1234"]`), 400, "not an asset"},
		{"negative", set("daily_budget", `"-5"`), 400, "non-negative"},
		{"a number, not a string", set("daily_budget", "25"), 400, "decimal string"},
		{"too many decimals", set("daily_budget", `"1.0000000001"`), 400, "decimal"},
		{"over the cap", set("daily_budget", `"2000000"`), 400, "over"},
		{"exponent", set("daily_budget", `"1e3"`), 400, "decimal"},
		{"missing field", set("task_budget", "<missing>"), 400, "required"},
		{"unknown field", set("weekly_budget", `"10"`), 400, "unknown field"},
		{"lowercase EVM address", set("payees", `["0x70997970c51812dc3a010c7d01b50e0d17dc79c8"]`), 400, "EIP-55"},
		{"bad EIP-55 checksum", set("payees", `["0x70997970C51812dc3a010C7d01b50e0d17dc79C8"]`), 400, "EIP-55"},
		{"short address", set("payees", `["0x1234"]`), 400, "EVM address"},
		{"payee with a space", set("payees", `["acme payee"]`), 400, "not an EVM address or a bank recipient id"},
		{"any payee", set("payees", `["*"]`), 200, ""},
		{"tool with a space", set("tools", `["bad tool"]`), 400, "tool name"},
		{"model wildcard in the middle", set("models", `["claude-*-5"]`), 400, "model id"},
		{"too many tools", set("tools", long(129)), 400, "at most 128"},
		{"null list", set("tools", "null"), 400, "array"},
		{"secrets", set("secrets", `"maybe"`), 400, "confirm or block"},
		{"trailing data", goodPolicy + "{}", 400, "trailing"},
		{"not JSON", "daily=5", 400, "invalid JSON"},
	} {
		res := r.do(http.MethodPut, path, tok, r.version("acme", "acme-bot"), c.body)
		if res.code != c.want || (c.wantMsg != "" && !strings.Contains(res.body, c.wantMsg)) {
			t.Errorf("%s: HTTP %d, want %d (%q): %s", c.name, res.code, c.want, c.wantMsg, res.body)
		}
	}
	_, _, scope := r.agentRow("acme-bot")
	if scope["daily_budget_nanos"] != float64(25_500_000_000) || scope["max_per_payment_nanos"] != float64(5_000_000_000) ||
		fmt.Sprint(scope["assets"]) != "[eip155:31337/erc20:0x5fbdb2315678afecb367f032d93f642f64180aa3]" || scope["monthly_budget_nanos"] != nil {
		t.Errorf("stored scope after the last good write: %v", scope)
	}
	// Wrong content type.
	req, _ := http.NewRequest(http.MethodPut, r.srv.URL+path, strings.NewReader(goodPolicy))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("If-Match", r.version("acme", "acme-bot"))
	req.Header.Set("Content-Type", "text/plain")
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 415 {
		t.Errorf("text/plain body: %d", res.StatusCode)
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

// Every write appends exactly one audit row with the right before and after;
// a no-op (killing a killed agent) is audited too, as unchanged.
func TestWritesAreAudited(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme", "operator")
	type row struct {
		Action, ActorSub, Tenant, Account string
		Changed                           bool
		Before, After                     agentState
		RequestID                         string
	}
	last := func() row {
		var x row
		var b, a []byte
		if err := r.pool.QueryRow(context.Background(), `SELECT action, actor_sub, tenant, account_id, changed, before, after, request_id
			FROM console_audit ORDER BY id DESC LIMIT 1`).Scan(&x.Action, &x.ActorSub, &x.Tenant, &x.Account, &x.Changed, &b, &a, &x.RequestID); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(b, &x.Before)
		_ = json.Unmarshal(a, &x.After)
		return x
	}
	steps := []struct {
		method, path, body string
		check              func(row) bool
	}{
		{http.MethodPost, "/console/v1/agents/acme-bot/kill", "", func(x row) bool {
			return x.Action == "kill" && x.Changed && x.Before.Status == "active" && x.After.Status == "killed"
		}},
		{http.MethodPost, "/console/v1/agents/acme-bot/kill", "", func(x row) bool {
			return x.Action == "kill" && !x.Changed && x.Before.Status == "killed" && x.After.Status == "killed"
		}},
		{http.MethodPost, "/console/v1/agents/acme-bot/resume", "", func(x row) bool {
			return x.Action == "resume" && x.Changed && x.After.Status == "active"
		}},
		{http.MethodPatch, "/console/v1/agents/acme-bot", `{"name":"acme-buyer"}`, func(x row) bool {
			return x.Action == "rename" && x.Before.Name == "acme-bot" && x.After.Name == "acme-buyer"
		}},
		{http.MethodPut, "/console/v1/policies/agents/acme-bot", goodPolicy, func(x row) bool {
			return x.Action == "set_policy" && x.Before.Scope.DailyBudget != nil && *x.Before.Scope.DailyBudget == 1_000_000_000 &&
				x.After.Scope.DailyBudget != nil && *x.After.Scope.DailyBudget == 25_500_000_000 &&
				x.After.Scope.Secrets == "block" && len(x.After.Scope.Payees) == 2
		}},
	}
	for i, s := range steps {
		n0 := r.auditRows("")
		res := r.do(s.method, s.path, tok, r.version("acme", "acme-bot"), s.body)
		if res.code != 200 {
			t.Fatalf("step %d: %d %s", i, res.code, res.body)
		}
		if got := r.auditRows("") - n0; got != 1 {
			t.Errorf("step %d: %d audit rows, want 1", i, got)
		}
		x := last()
		if !s.check(x) || x.ActorSub != "user-acme" || x.Tenant != "acme" || x.Account != "acme-a1" || x.RequestID == "" {
			t.Errorf("step %d: audit row %+v", i, x)
		}
	}
	// Refusals are not audited: bad body, stale version, name taken.
	n0 := r.auditRows("")
	r.do(http.MethodPut, "/console/v1/policies/agents/acme-bot", tok, r.version("acme", "acme-bot"), `{}`)
	r.do(http.MethodPost, "/console/v1/agents/acme-bot/resume", tok, `"0000000000000000"`, "")
	if res := r.do(http.MethodPatch, "/console/v1/agents/acme-bot", tok, r.version("acme", "acme-bot"), `{"name":"acme-two"}`); res.code != 409 || !strings.Contains(res.body, "name_taken") {
		t.Errorf("rename to a taken name: %d %s", res.code, res.body)
	}
	if got := r.auditRows(""); got != n0 {
		t.Errorf("%d audit rows for refused writes", got-n0)
	}
	// The audit table is append-only.
	if _, err := r.pool.Exec(context.Background(), `UPDATE console_audit SET action = 'x'`); err == nil {
		t.Error("console_audit accepted an UPDATE")
	}
}

// The only lines that may use s.wpool: the write path's BEGIN, and the 503
// check for a server started without writes.
var allowedWpoolLines = map[string]map[string]bool{
	"write.go": {"tx, err := s.wpool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})": true,
		"return &approval.Queue{Store: approval.NewStore(s.wpool), Ledger: ledger.New(s.wpool), Log: s.cfg.Log}": true},
	"server.go": {"if s.wpool == nil {": true},
}

// Reads use read-only sessions; only write.go may touch the write pool.
// Together with newRig's check that the read pool refuses a write, no read
// handler can change the database.
func TestOnlyWriteGoUsesTheWritePool(t *testing.T) {
	seen := map[string]bool{}
	defer func() {
		for f, lines := range allowedWpoolLines {
			for l := range lines {
				if !seen[f+": "+l] {
					t.Errorf("the allowed line is gone (update the list): %s: %s", f, l)
				}
			}
		}
	}()
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, _ := os.ReadFile(f)
		fs := token.NewFileSet()
		af, err := parser.ParseFile(fs, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "wpool" {
				line := strings.TrimSpace(strings.Split(string(src), "\n")[fs.Position(sel.Pos()).Line-1])
				if !allowedWpoolLines[f][line] {
					t.Errorf("%s uses the write pool outside the reviewed lines: %s: %s", f, fs.Position(sel.Pos()), line)
				}
				seen[f+": "+line] = true
			}
			return true
		})
	}
}

// A console API started without a write pool refuses every write with 503.
func TestReadOnlyServerRefusesWrites(t *testing.T) {
	r := newRig(t)
	ro := *r
	s, _ := New(Config{Verifier: newTestVerifier(t, r.idp), Tenants: testTenants}, r.pool, nil)
	srv := httptestServer(t, s)
	ro.srv = srv
	if res := ro.do(http.MethodPost, "/console/v1/agents/acme-bot/kill", r.idp.token("acme", "admin"), "*", ""); res.code != 503 {
		t.Errorf("kill on a read-only server: %d %s", res.code, res.body)
	}
}

func httptestServer(t *testing.T, s *Server) *httptest.Server {
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

// If-Match must be one strong version: a weak tag or a list is 400, and
// changes nothing.
func TestIfMatchMustBeOneStrongVersion(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme", "operator")
	v := r.version("acme", "acme-bot")
	for _, m := range []string{"W/" + v, v + ", " + v, `"x", ` + v} {
		res := r.do(http.MethodPost, "/console/v1/agents/acme-bot/kill", tok, m, "")
		if res.code != 400 || !strings.Contains(res.body, "bad_if_match") {
			t.Errorf("If-Match %s: %d %s", m, res.code, res.body)
		}
	}
	if _, status, _ := r.agentRow("acme-bot"); status != "active" || r.auditRows("") != 0 {
		t.Errorf("a refused If-Match changed something: status %s, %d audit rows", status, r.auditRows(""))
	}
}

// A write's answer comes from its own transaction: with the read pool closed
// (every read after the commit would fail), a write still answers 200 with
// the new state, and a stale write still answers 409 with the current one.
func TestWriteAnswersWithoutTheReadPool(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme", "operator")
	v := r.version("acme", "acme-bot")
	r.s.pool.Close()
	res := r.do(http.MethodPost, "/console/v1/agents/acme-bot/kill", tok, v, "")
	var a agentView
	_ = json.Unmarshal([]byte(res.body), &a)
	if res.code != 200 || a.Status != "killed" || a.Version == v || res.etag != a.Version || a.SpendToday.Nanos != 900000000 {
		t.Fatalf("kill with the read pool closed: %d %s", res.code, res.body)
	}
	stale := r.do(http.MethodPost, "/console/v1/agents/acme-bot/resume", tok, v, "")
	if stale.code != 409 || !strings.Contains(stale.body, `"status":"killed"`) || stale.etag != a.Version {
		t.Fatalf("stale write with the read pool closed: %d %s", stale.code, stale.body)
	}
}

// A refused write is logged, one line, with who, what, which agent and why,
// and never the body; the audit table only holds committed changes.
func TestRefusedWritesAreLogged(t *testing.T) {
	r := newRig(t)
	body := strings.Replace(goodPolicy, "25.50", "31.17", 1)
	cases := []struct {
		name, tok, ifMatch, path, reason string
	}{
		{"cross tenant", r.idp.token("acme", "admin"), r.version("globex", "globex-bot"), "/console/v1/policies/agents/globex-bot", "not_found"},
		{"viewer", r.idp.token("acme", "viewer"), r.version("acme", "acme-bot"), "/console/v1/policies/agents/acme-bot", "role"},
		{"unknown tenant", r.idp.token("initech", "admin"), "*", "/console/v1/policies/agents/acme-bot", "unknown_tenant"},
		{"no If-Match", r.idp.token("acme", "operator"), "", "/console/v1/policies/agents/acme-bot", "precondition_required"},
		{"stale", r.idp.token("acme", "operator"), `"0000000000000000"`, "/console/v1/policies/agents/acme-bot", "version_conflict"},
	}
	for _, c := range cases {
		before := r.log.String()
		r.do(http.MethodPut, c.path, c.tok, c.ifMatch, body)
		added := strings.TrimPrefix(r.log.String(), before)
		lines := strings.Count(added, "write refused")
		if lines != 1 || !strings.Contains(added, "reason="+c.reason) || !strings.Contains(added, "action=set_policy") ||
			!strings.Contains(added, "target=") || !strings.Contains(added, "actor=user-") {
			t.Errorf("%s: %d lines: %s", c.name, lines, added)
		}
		if strings.Contains(added, "31.17") {
			t.Errorf("%s: the log holds the body: %s", c.name, added)
		}
	}
	if n := r.auditRows(""); n != 0 {
		t.Errorf("%d audit rows for refused writes", n)
	}
}
