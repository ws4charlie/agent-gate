package console

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/policy/policytest"
)

func TestGuard(t *testing.T) {
	h := guard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	for _, c := range []struct {
		method, host, origin string
		want                 int
	}{
		{"GET", "127.0.0.1:18095", "", 200},
		{"GET", "localhost:18095", "", 200},
		{"GET", "[::1]:18095", "", 200},
		{"GET", "evil.example:18095", "", 403},                  // DNS rebinding
		{"POST", "127.0.0.1:18095", "", 403},                    // no Origin on a write
		{"POST", "127.0.0.1:18095", "http://evil.example", 403}, // another site posting to localhost
		{"POST", "127.0.0.1:18095", "http://127.0.0.1:18095", 200},
		{"PUT", "127.0.0.1:18095", "http://localhost:18095", 403}, // same machine, different origin
	} {
		r := httptest.NewRequest(c.method, "/api/x", nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s host=%s origin=%q: %d, want %d", c.method, c.host, c.origin, w.Code, c.want)
		}
	}
}

func TestBuiltinTemplatesAreValid(t *testing.T) {
	b, err := builtins()
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 3 {
		t.Fatalf("%d built-in tasks", len(b))
	}
	for id, tm := range b {
		if err := tm.validate(); err != nil {
			t.Errorf("%s: %v", id, err)
		}
		if tm.Runner != "gpt-researcher" && tm.Runner != "claude-code" {
			t.Errorf("%s: runner %q", id, tm.Runner)
		}
	}
}

func TestTemplateValidate(t *testing.T) {
	ok := Template{ID: "x", Name: "X", SystemPrompt: "p", DefaultTopic: "q", Runner: "gpt-researcher"}
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Template){
		"bad id":       func(t *Template) { t.ID = "../x" },
		"empty prompt": func(t *Template) { t.SystemPrompt = " " },
		"no question":  func(t *Template) { t.DefaultTopic = "" },
		"no runner":    func(t *Template) { t.Runner = "" },
		"bad runner":   func(t *Template) { t.Runner = "a b" },
		"long prompt":  func(t *Template) { t.SystemPrompt = strings.Repeat("x", 9000) },
	} {
		tm := ok
		mut(&tm)
		if err := tm.validate(); !errors.Is(err, errInvalid) {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
}

// fakeRunner writes an executable that plays an agent's runner.
func fakeRunner(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "runner")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// goodRunner checks what the console hands it, reports a step and writes a report.
const goodRunner = `case "$AG_RUN_ID" in run_*) ;; *) echo "bad run id"; exit 3 ;; esac
[ -n "$AG_TOPIC" ] || exit 4
case "$AG_INSTRUCTIONS" in *"Today is"*) ;; *) exit 5 ;; esac
[ -z "$PROVIDER_SECRET" ] || { echo "a console secret leaked"; exit 6; }
echo "▸ looking into $AG_TOPIC"
echo "some log line"
printf '# Report\n\nX [a](https://example.com/a)\n' > "$AG_RUN_DIR/report.md"`

func newTestServer(t *testing.T, runners map[string]string) *Server {
	t.Helper()
	s, err := New(Config{Gateway: "http://127.0.0.1:1", DataDir: t.TempDir(), Runners: runners}, dbtest.New(t))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// apiReq is a request as the console's own page sends it.
func apiReq(s *Server, method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:18095"
	r.Header.Set("Origin", "http://127.0.0.1:18095")
	r.Header.Set("X-Console-Key", s.Key())
	return r
}

func TestAPINeedsKey(t *testing.T) {
	s := newTestServer(t, nil)
	h := s.Handler()
	for _, key := range []string{"", "wrong", s.Key() + "x"} {
		r := apiReq(s, "PUT", "/api/agents/x/scope", `{"daily_budget_usd":"1000"}`)
		r.Header.Set("X-Console-Key", key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("key %q: %d", key, w.Code)
		}
	}
	// The page itself needs no key; it gets the key from the printed link.
	r := httptest.NewRequest("GET", "/", nil)
	r.Host = "127.0.0.1:18095"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "AgentGate") {
		t.Fatalf("page: %d", w.Code)
	}
	// The key survives a restart, so a bookmarked link keeps working.
	s2, err := New(s.cfg, s.pool)
	if err != nil || s2.Key() != s.Key() || len(s.Key()) < 40 {
		t.Fatalf("key changed on restart: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(s.cfg.DataDir, "console.key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file %v %v", fi, err)
	}
}

func start(t *testing.T, s *Server, h http.Handler, body string) runMeta {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, apiReq(s, "POST", "/api/runs", body))
	if w.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	var m runMeta
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return m
}

// wait returns the run once it has finished: finish() has run (FinishedAt is
// set) or the run is no longer live. A status alone is not enough: a kill marks
// a live run killed at once, before the runner or its unit has been stopped.
func wait(t *testing.T, s *Server, id string) runMeta {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		got, _, err := s.loadRun(id)
		if err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		_, live := s.live[id]
		s.mu.Unlock()
		if got.FinishedAt != nil || (!live && got.Status != stRunning) {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("run did not finish")
	return runMeta{}
}

func startAndWait(t *testing.T, s *Server, h http.Handler, body string) runMeta {
	t.Helper()
	return wait(t, s, start(t, s, h, body).ID)
}

// A task runs as the agent it names: the console starts that agent's runner
// with the run id, the question and the instructions, and nothing else from
// its own environment.
func TestRunStartsTheAgentsRunner(t *testing.T) {
	t.Setenv("PROVIDER_SECRET", "sk-should-not-leak")
	s := newTestServer(t, map[string]string{"gpt-researcher": fakeRunner(t, goodRunner)})
	h := s.Handler()
	m := startAndWait(t, s, h, `{"template_id":"agent-security","topic":"test topic"}`)
	if m.Status != stDone || m.Agent != "gpt-researcher" {
		_, ev, _ := s.loadRun(m.ID)
		t.Fatalf("status %s (%s), agent %s, events %+v", m.Status, m.Error, m.Agent, ev)
	}
	_, events, _ := s.loadRun(m.ID)
	var steps []string
	for _, e := range events {
		if e.Type == "step" {
			steps = append(steps, e.Text)
		}
	}
	if len(steps) != 1 || steps[0] != "looking into test topic" {
		t.Fatalf("steps %q", steps)
	}
	dir := filepath.Join(s.cfg.DataDir, "runs", m.ID)
	if log, _ := os.ReadFile(filepath.Join(dir, "log.txt")); !strings.Contains(string(log), "some log line") {
		t.Fatalf("log %q", log)
	}
	// The report is served as plain text, never as HTML; other files are not served.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, apiReq(s, "GET", "/api/runs/"+m.ID+"/files/report.md", ""))
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") || !strings.Contains(w.Body.String(), "example.com") {
		t.Fatalf("file: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, apiReq(s, "GET", "/api/runs/"+m.ID+"/files/meta.json", ""))
	if w.Code != 404 {
		t.Fatalf("a file outside the result list was served: %d", w.Code)
	}
	// A task whose agent has no runner here cannot start.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, apiReq(s, "POST", "/api/runs", `{"template_id":"agent-payments"}`))
	if w.Code != http.StatusConflict {
		t.Fatalf("claude-code task without its runner: %d", w.Code)
	}
}

func TestRunOutcomes(t *testing.T) {
	s := newTestServer(t, map[string]string{
		"gpt-researcher": fakeRunner(t, `echo "▸ started"`), // exits without a report
		// Waits for the test to record the refusal first, so the outcome does
		// not depend on which of the two finishes first.
		"claude-code": fakeRunner(t, `for i in $(seq 1 200); do [ -f "$AG_RUN_DIR/go" ] && break; sleep 0.05; done; exit 1`),
	})
	h := s.Handler()
	if m := startAndWait(t, s, h, `{"template_id":"agent-security"}`); m.Status != stFailed {
		t.Fatalf("no report: %s", m.Status)
	}
	// A runner that stops after the gateway refused its run is "refused", with the reason.
	m := start(t, s, h, `{"template_id":"agent-payments"}`)
	if _, err := s.pool.Exec(context.Background(), `INSERT INTO audit_events (request_id, agent_id, run_id, kind, model, status, err, at)
		VALUES ('r1', 'a1', $1, 'model', 'claude-haiku-5-5', 'policy_denied', 'budget_task: over the per-task budget', now())`, m.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.cfg.DataDir, "runs", m.ID, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if m = wait(t, s, m.ID); m.Status != stRefused || !strings.Contains(m.Error, "budget_task") {
		t.Fatalf("refused: %s %q", m.Status, m.Error)
	}
}

func TestKillStopsTheRunner(t *testing.T) {
	s := newTestServer(t, map[string]string{"gpt-researcher": fakeRunner(t, `echo "▸ working"; sleep 30`)})
	h := s.Handler()
	m := start(t, s, h, `{"template_id":"agent-security"}`)
	time.Sleep(200 * time.Millisecond)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, apiReq(s, "POST", "/api/runs/"+m.ID+"/kill", ""))
	if w.Code != 200 {
		t.Fatalf("kill: %d %s", w.Code, w.Body)
	}
	t0 := time.Now()
	if got := wait(t, s, m.ID); got.Status != stKilled || time.Since(t0) > 5*time.Second {
		t.Fatalf("after kill: %s in %s", got.Status, time.Since(t0))
	}
}

func TestOverviewQueries(t *testing.T) {
	s := newTestServer(t, map[string]string{"gpt-researcher": fakeRunner(t, goodRunner)})
	newAgent(t, s, "gpt-researcher")
	ov, err := s.overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.Agents) != 1 || len(ov.Agents[0].Hourly) != 24 || !ov.Run.Enabled || ov.Run.Runners[0] != "gpt-researcher" {
		t.Fatalf("%+v", ov)
	}
	if _, err := s.events(context.Background(), eventFilter{Limit: 10}); err != nil {
		t.Fatal(err)
	}
}

func TestRunNeedsRunners(t *testing.T) {
	s := &Server{cfg: Config{Gateway: "http://127.0.0.1:1"}}
	if rr := s.runReady(); rr.Enabled {
		t.Fatal("tasks enabled without a runner")
	}
}

// newAgent makes an agent with its own funded account.
func newAgent(t *testing.T, s *Server, name string) string {
	t.Helper()
	ctx := context.Background()
	led := ledger.New(s.pool)
	acct, err := led.CreateAccount(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.Deposit(ctx, acct, money.Nanos(5e9), "dep-"+name, ""); err != nil {
		t.Fatal(err)
	}
	_, a, err := s.agents.Create(ctx, acct, name, policy.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// A count on the overview links to the event feed filtered the same way, so the
// two must agree on what an error, a refusal and a block are.
func TestEventFiltersMatchCounts(t *testing.T) {
	s := newTestServer(t, nil)
	newAgent(t, s, "me")
	ctx := context.Background()
	ov, err := s.overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	me := ov.Agents[0]
	now := time.Now()
	for i, row := range []struct {
		agent, kind, model, status string
		cost                       int64
		at                         time.Time
	}{
		{me.ID, "model", "m/a", "ok", 5, now},
		{me.ID, "model", "m/a", "policy_denied", 0, now},
		{me.ID, "model", "m/a", "upstream_error", 0, now},
		{me.ID, "mcp", "srv/tool", "screened", 0, now},
		{me.ID, "payment", "paid", "reconciled_unmetered", 0, now},
		{me.ID, "model", "m/a", "upstream_error", 0, now.Add(-48 * time.Hour)},
		{"someone-else", "model", "m/b", "upstream_error", 7, now},
	} {
		if _, err := s.pool.Exec(ctx, `INSERT INTO audit_events (request_id, agent_id, kind, model, status, cost_nanos, at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, "r"+strconv.Itoa(i), row.agent, row.kind, row.model, row.status, row.cost, row.at); err != nil {
			t.Fatal(err)
		}
	}
	if ov, err = s.overview(ctx); err != nil {
		t.Fatal(err)
	}
	me = ov.Agents[0]
	count := func(f eventFilter) int {
		t.Helper()
		f.Limit = 100
		ev, err := s.events(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return len(ev)
	}
	day := 24 * time.Hour
	for _, c := range []struct {
		name string
		f    eventFilter
		want int64
	}{
		{"refused", eventFilter{Agent: me.Name, Class: "refused", Since: day}, me.Refused},
		{"error", eventFilter{Agent: me.Name, Class: "error", Since: day}, me.Errors},
		{"blocked", eventFilter{Agent: me.Name, Class: "blocked", Since: day}, me.Blocked},
	} {
		if got := count(c.f); int64(got) != c.want || c.want == 0 {
			t.Errorf("%s: feed has %d rows, overview counts %d", c.name, got, c.want)
		}
	}
	if got := count(eventFilter{Agent: me.Name}); got != 4 { // refused, 2 errors, blocked; no notice
		t.Errorf("all problems for the agent: %d rows, want 4", got)
	}
	if got := count(eventFilter{Agent: me.Name, Class: "notice"}); got != 1 {
		t.Errorf("notices: %d rows, want 1", got)
	}
	if len(me.Models) != 1 || me.Models[0].Name != "m/a" || me.Models[0].Spend.Nanos != 5 {
		t.Errorf("agent's own model spend: %+v", me.Models)
	}
}

// A built-in task can be edited in place and reset; the operator's order sticks.
func TestEditResetAndOrderTasks(t *testing.T) {
	s := newTestServer(t, nil)
	h := s.Handler()
	call := func(method, path, body string, want int) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, apiReq(s, method, path, body))
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	list := func() []Template {
		t.Helper()
		var out struct{ Templates []Template }
		if err := json.Unmarshal(call("GET", "/api/templates", "", 200), &out); err != nil {
			t.Fatal(err)
		}
		return out.Templates
	}
	find := func(id string) Template {
		t.Helper()
		for _, x := range list() {
			if x.ID == id {
				return x
			}
		}
		t.Fatalf("no task %s", id)
		return Template{}
	}
	orig := find("agent-security")
	edited := orig
	edited.Name = "Security, my way"
	raw, _ := json.Marshal(edited)
	call("POST", "/api/templates", string(raw), 200)
	if got := find("agent-security"); got.Name != "Security, my way" || !got.Builtin || !got.Edited || len(list()) != 3 {
		t.Fatalf("after edit: %+v (%d tasks)", got, len(list()))
	}
	call("DELETE", "/api/templates/agent-security", "", 204)
	if got := find("agent-security"); got.Name != orig.Name || got.Edited {
		t.Fatalf("after reset: %+v", got)
	}
	call("DELETE", "/api/templates/agent-security", "", 404)

	call("PUT", "/api/templates/order", `{"ids":["ai-primary-market","agent-security"]}`, 204)
	var ids []string
	for _, x := range list() {
		ids = append(ids, x.ID)
	}
	if strings.Join(ids, ",") != "ai-primary-market,agent-security,agent-payments" {
		t.Fatalf("order: %v", ids)
	}
	call("PUT", "/api/templates/order", `{"ids":["../x"]}`, 400)
}

// Old task agents keep their names, and a finished run can be deleted.
func TestRenameAndDeleteRun(t *testing.T) {
	s := newTestServer(t, map[string]string{"gpt-researcher": fakeRunner(t, goodRunner)})
	h := s.Handler()
	id := startAndWait(t, s, h, `{"template_id":"agent-security","topic":"t"}`).ID
	call := func(method, path, body string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, apiReq(s, method, path, body))
		return w.Code
	}
	newAgent(t, s, "claude-code-1")
	newAgent(t, s, "console-agent-security") // a task agent made by an older console
	for _, c := range []struct {
		path, name string
		want       int
	}{
		{"/api/agents/claude-code-1/name", "claude-code", 200},
		{"/api/agents/claude-code/name", "console-x", 400},
		{"/api/agents/console-agent-security/name", "mine", 400},
		{"/api/agents/claude-code/name", "console-agent-security", 400},
	} {
		if got := call("PUT", c.path, `{"name":"`+c.name+`"}`); got != c.want {
			t.Errorf("%s -> %s: %d, want %d", c.path, c.name, got, c.want)
		}
	}
	if got := call("DELETE", "/api/runs/"+id, ""); got != 204 {
		t.Fatalf("delete run: %d", got)
	}
	if got := call("GET", "/api/runs/"+id, ""); got != 404 {
		t.Fatalf("deleted run still there: %d", got)
	}
}

// Each problem row says what money was involved, and a row the reconciler
// wrote names the agent and tool of the payment it settled.
func TestEventAmounts(t *testing.T) {
	s := newTestServer(t, nil)
	me := newAgent(t, s, "payer")
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// A refused payment: nothing charged; the policy decision knows the price.
	exec(`INSERT INTO audit_events (request_id, agent_id, kind, model, status, at) VALUES ('p1', $1, 'payment', 'search', 'policy_denied', now())`, me)
	exec(`INSERT INTO policy_decisions (request_id, agent_id, kind, decision, rule, reason, amount_nanos, at)
		VALUES ('p1', $1, 'payment', 'deny', 'scope_payee', 'payee not allowed', 10000000, now())`, me)
	// A payment that settled on chain after the request: the reconciler's row
	// carries only the hold.
	exec(`INSERT INTO audit_events (request_id, agent_id, kind, model, status, hold_id, at) VALUES ('p2', $1, 'payment', 'search', 'settlement_pending', 'h2', now() - interval '1 minute')`, me)
	exec(`INSERT INTO audit_events (request_id, kind, status, hold_id, unmetered_nanos, at) VALUES ('reconcile:h2', 'payment', 'reconciled_unmetered', 'h2', 10000000, now())`)
	// A model call that failed after it was billed.
	exec(`INSERT INTO audit_events (request_id, agent_id, kind, model, status, cost_nanos, at) VALUES ('m1', $1, 'model', 'm', 'upstream_error', 3000, now())`, me)

	byReq := map[string]event{}
	for _, class := range []string{"", "notice"} {
		ev, err := s.events(ctx, eventFilter{Agent: "payer", Class: class, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ev {
			byReq[e.Status] = e
		}
	}
	for status, want := range map[string]struct {
		note  string
		nanos int64
	}{
		"policy_denied":        {"not_paid", 10000000},
		"reconciled_unmetered": {"settled_late", 10000000},
		"upstream_error":       {"charged", 3000},
		"settlement_pending":   {"", 0},
	} {
		e, ok := byReq[status]
		if !ok || e.AmountNote != want.note || e.Amount.Nanos != want.nanos {
			t.Errorf("%s: %+v (found %v)", status, e, ok)
		}
	}
	if n := byReq["reconciled_unmetered"]; n.Agent != "payer" || n.Name != "search" {
		t.Errorf("the reconciled row should name its agent and tool: %+v", n)
	}
}

// Over the tailnet the console needs no key: tailscaled says who is calling,
// and only the logins on the list get in.
func TestTailnetHandler(t *testing.T) {
	s := newTestServer(t, nil)
	who := func(_ context.Context, remote string) (Identity, error) {
		switch remote {
		case "100.64.0.2:5000":
			return Identity{Login: "Friend@Gmail.com", Name: "Friend"}, nil
		case "100.64.0.3:5000":
			return Identity{Login: "stranger@gmail.com"}, nil
		}
		return Identity{}, errors.New("unknown peer")
	}
	h := s.TailnetHandler("agentgate.tail1234.ts.net", []string{"me@gmail.com", "friend@gmail.com"}, who)
	call := func(method, host, remote, origin, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host, r.RemoteAddr = host, remote
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const host, origin = "agentgate.tail1234.ts.net", "https://agentgate.tail1234.ts.net"
	w := call("GET", host, "100.64.0.2:5000", "", "/api/overview", "")
	// The page does not show who is looking: a login is an email address,
	// and the page may be on a shared screen or in a screen recording.
	if w.Code != 200 || strings.Contains(strings.ToLower(w.Body.String()), "friend@gmail.com") || strings.Contains(w.Body.String(), `"viewer"`) {
		t.Fatalf("allowed friend: %d %s", w.Code, w.Body.String()[:min(200, w.Body.Len())])
	}
	for name, c := range map[string]struct{ method, host, remote, origin string }{
		"not on the list":      {"GET", host, "100.64.0.3:5000", ""},
		"whois cannot tell":    {"GET", host, "100.64.0.9:5000", ""},
		"other host name":      {"GET", "evil.example", "100.64.0.2:5000", ""},
		"write without origin": {"PUT", host, "100.64.0.2:5000", ""},
		"write from elsewhere": {"PUT", host, "100.64.0.2:5000", "https://evil.example"},
	} {
		if w := call(c.method, c.host, c.remote, c.origin, "/api/templates/order", `{"ids":[]}`); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := call("PUT", host+":443", "100.64.0.2:5000", origin, "/api/templates/order", `{"ids":[]}`); w.Code != http.StatusNoContent {
		t.Fatalf("allowed write: %d %s", w.Code, w.Body)
	}
	for ip, want := range map[string]bool{"100.101.102.103": true, "100.63.0.1": false, "34.1.2.3": false, "127.0.0.1": false, "fd7a:115c:a1e0::1": true} {
		if got := TailnetAddr(net.ParseIP(ip)); got != want {
			t.Errorf("TailnetAddr(%s) = %v", ip, got)
		}
	}
}

// A payment the chain settled before the gateway could record it is spend, of
// the agent and tool that made it, and not a second call.
func TestSpendCountsLateSettlements(t *testing.T) {
	s := newTestServer(t, nil)
	me := newAgent(t, s, "payer")
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO audit_events (request_id, agent_id, kind, model, status, cost_nanos, at) VALUES ('p1', '` + me + `', 'payment', 'search', 'ok', 10000000, now())`,
		`INSERT INTO audit_events (request_id, agent_id, kind, model, status, hold_id, at) VALUES ('p2', '` + me + `', 'payment', 'search', 'settlement_pending', 'h2', now() - interval '1 minute')`,
		`INSERT INTO audit_events (request_id, kind, status, hold_id, unmetered_nanos, at) VALUES ('reconcile:h2', 'payment', 'reconciled_unmetered', 'h2', 10000000, now())`,
	} {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	ov, err := s.overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a := ov.Agents[0]
	if a.Spend7d.Payment.Nanos != 20000000 || ov.Totals.Spend7d.Nanos != 20000000 {
		t.Errorf("spend: agent %v, total %v; want $0.02 each", a.Spend7d.Payment, ov.Totals.Spend7d)
	}
	if len(ov.Tools) != 1 || ov.Tools[0].Name != "search" || ov.Tools[0].Calls != 2 || ov.Tools[0].Spend.Nanos != 20000000 {
		t.Errorf("tool line: %+v; want search, 2 calls, $0.02", ov.Tools)
	}
	if a.Calls24h != 2 {
		t.Errorf("calls: %d; the reconciler's row is not a call", a.Calls24h)
	}
}

// Last seen covers all history: an agent quiet for more than 7 days shows its
// last call, not "never"; an agent with no calls at all has none.
func TestLastSeenOlderThanAWeek(t *testing.T) {
	s := newTestServer(t, nil)
	quiet := newAgent(t, s, "quiet")
	newAgent(t, s, "unused")
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `INSERT INTO audit_events (request_id, agent_id, kind, model, status, cost_nanos, at) VALUES ('old', '`+quiet+`', 'model', 'm', 'ok', 3000, now() - interval '11 days')`); err != nil {
		t.Fatal(err)
	}
	ov, err := s.overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range ov.Agents {
		switch a.Name {
		case "quiet":
			if a.LastSeen == nil || time.Since(*a.LastSeen) < 10*24*time.Hour {
				t.Errorf("quiet: last seen %v; want about 11 days ago", a.LastSeen)
			}
			if a.Spend7d.Total.Nanos != 0 {
				t.Errorf("quiet: 7-day spend %v; the old call is outside the window", a.Spend7d.Total)
			}
		case "unused":
			if a.LastSeen != nil {
				t.Errorf("unused: last seen %v; want none", a.LastSeen)
			}
		}
	}
}

// The 7-day total counts money spent by agents revoked since; their cards are
// gone but the money left.
func TestTotalSpendIncludesRevokedAgents(t *testing.T) {
	s := newTestServer(t, nil)
	live := newAgent(t, s, "live")
	gone := newAgent(t, s, "gone")
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO audit_events (request_id, agent_id, kind, model, status, cost_nanos, at) VALUES ('a', '` + live + `', 'model', 'm', 'ok', 3000, now())`,
		`INSERT INTO audit_events (request_id, agent_id, kind, model, status, cost_nanos, at) VALUES ('b', '` + gone + `', 'model', 'm', 'ok', 5000, now())`,
	} {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.agents.Revoke(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	ov, err := s.overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.Agents) != 1 || ov.Totals.Spend7d.Nanos != 8000 || ov.Models[0].Spend.Nanos != 8000 {
		t.Fatalf("cards %d, total %d, model line %d; want 1 card and 8000 in both", len(ov.Agents), ov.Totals.Spend7d.Nanos, ov.Models[0].Spend.Nanos)
	}
}

// A client that hung up because its run was killed is the kill switch working,
// not an error; a hang-up that ended before the kill still is one.
func TestKillHangUpIsNotAnError(t *testing.T) {
	s := newTestServer(t, nil)
	me := newAgent(t, s, "researcher")
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `INSERT INTO runs (id, agent_id, account_id, status, killed_at)
		SELECT 'run_k', id, account_id, 'killed', now() - interval '10 seconds' FROM agents WHERE id = $1`, me); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		// In flight at the kill: started 30 s ago, ran 25 s.
		`INSERT INTO audit_events (request_id, agent_id, run_id, kind, model, status, latency_ms, at)
			VALUES ('cut', 'x', 'run_k', 'model', 'm', 'client_disconnected', 25000, now() - interval '30 seconds')`,
		// Hung up a minute before the kill.
		`INSERT INTO audit_events (request_id, agent_id, run_id, kind, model, status, latency_ms, at)
			VALUES ('early', 'x', 'run_k', 'model', 'm', 'client_disconnected', 1000, now() - interval '80 seconds')`,
	} {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	probs, err := s.runProblems(ctx, []string{"run_k"})
	if err != nil {
		t.Fatal(err)
	}
	if p := probs["run_k"]; p.Errors != 1 {
		t.Fatalf("errors = %d, want 1 (only the early hang-up)", p.Errors)
	}
	ev, err := s.events(ctx, eventFilter{RunID: "run_k", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range ev {
		got[e.Status] = e.Class
	}
	if got[stoppedByKill] != "notice" || got["client_disconnected"] != "error" || len(ev) != 2 {
		t.Fatalf("events: %+v", ev)
	}
	for class, want := range map[string]int{"error": 1, "notice": 1} {
		ev, err := s.events(ctx, eventFilter{RunID: "run_k", Class: class, Limit: 10})
		if err != nil || len(ev) != want {
			t.Fatalf("%s: %d events (%v)", class, len(ev), err)
		}
	}
}

// A key or password the gateway held counts as blocked, like screened output,
// and an agent's mode for it is set with its other limits.
func TestSecretHoldsCountAsBlocked(t *testing.T) {
	s := newTestServer(t, nil)
	me := newAgent(t, s, "sender")
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `INSERT INTO audit_events (request_id, agent_id, run_id, kind, model, status, err, at)
		VALUES ('h', $1, 'run_s', 'mcp', 'fake/search', 'secret_held', 'secret_in_request: anthropic_api_key in arguments.query', now())`, me); err != nil {
		t.Fatal(err)
	}
	probs, err := s.runProblems(ctx, []string{"run_s"})
	if err != nil || probs["run_s"].Blocked != 1 || probs["run_s"].Errors != 0 {
		t.Fatalf("problems %+v %v", probs["run_s"], err)
	}
	ev, err := s.events(ctx, eventFilter{Class: "blocked", RunID: "run_s", Limit: 10})
	if err != nil || len(ev) != 1 || ev[0].Class != "blocked" {
		t.Fatalf("events %+v %v", ev, err)
	}

	h := s.Handler()
	for body, want := range map[string]int{`{"secrets":"block"}`: http.StatusOK, `{"secrets":"warn"}`: http.StatusBadRequest} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, apiReq(s, "PUT", "/api/agents/sender/scope", body))
		if w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	a, err := s.agents.Get(ctx, "sender")
	if err != nil || a.Scope.SecretMode() != "block" {
		t.Fatalf("mode %+v %v", a.Scope, err)
	}
}

// The overview shows how each agent proves who it is, and never the key or its hash.
func TestOverviewIdentity(t *testing.T) {
	s := newTestServer(t, nil)
	ctx := context.Background()
	for _, n := range []string{"never", "soon", "gone", "off", "cert", "grace"} {
		newAgent(t, s, n)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE agents SET key_expires_at = now() + interval '3 days' WHERE name = 'soon'`)
	exec(`UPDATE agents SET key_expires_at = now() - interval '1 hour' WHERE name = 'gone'`)
	exec(`UPDATE agents SET api_key_enabled = false WHERE name = 'off'`)
	if _, err := s.agents.SetSpiffeID(ctx, "cert", "spiffe://example.org/agent/cert"); err != nil {
		t.Fatal(err)
	}
	secret, _, err := s.agents.RotateKey(ctx, "grace", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	ov, err := s.overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]*agentView{}
	for _, a := range ov.Agents {
		by[a.Name] = a
	}
	if a := by["never"]; a.Key != "on" || a.KeyExpiresAt != nil || a.PrevKeyUntil != nil || a.SpiffeID != "" {
		t.Errorf("never: %+v", a)
	}
	if a := by["soon"]; a.Key != "on" || a.KeyExpiresAt == nil || time.Until(*a.KeyExpiresAt) > 4*24*time.Hour {
		t.Errorf("soon: %+v", a)
	}
	if a := by["gone"]; a.KeyExpiresAt == nil || a.KeyExpiresAt.After(time.Now()) {
		t.Errorf("gone: expiry %v, want past", a.KeyExpiresAt)
	}
	if a := by["off"]; a.Key != "off" {
		t.Errorf("off: key %q", a.Key)
	}
	if a := by["cert"]; a.SpiffeID != "spiffe://example.org/agent/cert" {
		t.Errorf("cert: spiffe %q", a.SpiffeID)
	}
	if a := by["grace"]; a.PrevKeyUntil == nil || time.Until(*a.PrevKeyUntil) <= 0 {
		t.Errorf("grace: prev_key_until %v, want in the future", a.PrevKeyUntil)
	}
	// A grace period that has ended is not shown.
	exec(`UPDATE agents SET prev_key_expires_at = now() - interval '1 minute' WHERE name = 'grace'`)
	if ov, err = s.overview(ctx); err != nil {
		t.Fatal(err)
	}
	for _, a := range ov.Agents {
		if a.Name == "grace" && a.PrevKeyUntil != nil {
			t.Errorf("grace over, still shown: %v", a.PrevKeyUntil)
		}
	}
	// No key material in the JSON.
	var hash []byte
	if err := s.pool.QueryRow(ctx, `SELECT encode(key_hash, 'hex')::bytea FROM agents WHERE name = 'grace'`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ov)
	for _, bad := range []string{string(hash), secret, "key_hash", "ag_"} {
		if bad != "" && strings.Contains(string(raw), bad) {
			t.Errorf("overview JSON contains %q", bad)
		}
	}
}

// P5-fix1: the scope form of this page carries only the old fields. Saving
// it keeps everything else, the monthly budget, the per-payment maximum and
// the asset list among them.
func TestScopeEditKeepsFieldsTheFormDoesNotCarry(t *testing.T) {
	carried := []string{"Models", "Tools", "Payees", "DailyBudget", "TaskBudget", "VelocityPerMinute", "ApprovalThreshold", "Secrets"}
	e := scopeEdit{Models: []string{"m"}, Tools: []string{"t"}, Payees: []string{"0x70997970C51812dc3A010C7d01b50e0d17dc79C8"},
		DailyBudget: "1", TaskBudget: "", VelocityPerMinute: "0", ApprovalThreshold: "none", Secrets: "block"}
	got := policytest.CheckEdit(t, carried, e.apply)
	if got.VelocityPerMinute == nil || *got.VelocityPerMinute != 0 || got.TaskBudget != nil || got.ApprovalThreshold != nil {
		t.Fatalf("the form's own limits: %+v", got)
	}

	// Through the handler and the database.
	s := newTestServer(t, nil)
	ctx := context.Background()
	newAgent(t, s, "capped")
	if _, err := s.agents.EditScope(ctx, "capped", func(sc *policy.Scope) error {
		sc.MonthlyBudget, sc.MaxPerPayment = policy.Limit(7*money.Nanos(1e9)), policy.Limit(0)
		sc.Assets = []string{"eip155:31337/erc20:0x5fbdb2315678afecb367f032d93f642f64180aa3"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, apiReq(s, "PUT", "/api/agents/capped/scope",
		`{"models":["*"],"payees":["0x70997970C51812dc3A010C7d01b50e0d17dc79C8"],"daily_budget_usd":"2"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	a, err := s.agents.Get(ctx, "capped")
	sc := a.Scope
	if err != nil || sc.MonthlyBudget == nil || *sc.MonthlyBudget != 7*money.Nanos(1e9) || sc.MaxPerPayment == nil || *sc.MaxPerPayment != 0 ||
		len(sc.Assets) != 1 || sc.DailyBudget == nil || *sc.DailyBudget != 2*money.Nanos(1e9) || len(sc.Payees) != 1 {
		t.Fatalf("after an old-console edit: %+v %v", sc, err)
	}
}
