package consoleapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/money"
)

// Two tenants with data in both. Every acme row carries "acme" in its ids,
// names, payees, hashes and codes; every globex row carries "globex". A
// response for one tenant must never contain the other's word.
var testTenants = Tenants{"acme": {"acme-a1", "acme-a2"}, "globex": {"globex-g1"}}

type rig struct {
	t    *testing.T
	idp  *testIdP
	srv  *httptest.Server
	pool *pgxpool.Pool // read-write, for seeding
	s    *Server
	log  *syncBuffer // everything the server logged (Info and up)
	rpc  *rpcStub    // the chain node Gate's wallet is read from
}

// syncBuffer is a bytes.Buffer safe for the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *syncBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

// rigClock is the rig's "now": the seed's timestamps and the server's clock
// both read it, so a test can pin the time of day (G5c).
var rigClock = time.Now

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigPrefix(t, "")
}

// newRigPrefix is newRig with Config.RolePrefix set; its IdP's tokens carry
// the prefixed role names.
func newRigPrefix(t *testing.T, prefix string) *rig {
	t.Helper()
	pool := dbtest.New(t)
	seed(t, pool)
	// The server gets a read-only pool, as `agentgate console-api` does.
	pc := pool.Config().Copy()
	ConfigurePool(pc)
	ro, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ro.Close)
	if _, err := ro.Exec(context.Background(), `INSERT INTO accounts (id, name) VALUES ('x', 'x')`); err == nil {
		t.Fatal("the read-only pool accepted a write")
	}
	// And a read-write pool for the write path, as the command opens it.
	wc := pool.Config().Copy()
	ConfigureWritePool(wc)
	rw, err := pgxpool.NewWithConfig(context.Background(), wc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rw.Close)
	idp := newIdP(t)
	idp.rolePrefix = prefix
	ver := newTestVerifier(t, idp)
	logBuf := &syncBuffer{}
	stub := newRPCStub(t, "/v2/sekret-provider-key")
	wcfg := testWalletConfig(stub.url())
	s, err := New(Config{Verifier: ver, RolePrefix: prefix, Tenants: testTenants, Origins: []string{"https://console.example.com"},
		LowBalance: money.Nanos(5e9), VaultConfigured: true, VaultCertFile: writeCert(t, 10*24*time.Hour),
		Wallet: &wcfg, WalletTenants: []string{"acme"}, Log: slog.New(slog.NewTextHandler(logBuf, nil))}, ro, rw)
	if err != nil {
		t.Fatal(err)
	}
	s.now = rigClock
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &rig{t: t, idp: idp, srv: srv, pool: pool, s: s, log: logBuf, rpc: stub}
}

// writeCert writes a throw-away client certificate (no key kept) expiring in d.
func writeCert(t *testing.T, d time.Duration) string {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gate-client"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(d)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "tls.crt")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func seed(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	now := rigClock().UTC()
	// ago(s) is s seconds before now, but never before today's UTC start: the
	// overview counts "today" from UTC midnight, so just after it the offsets
	// are scaled into the time since midnight (order kept, all ≤ now).
	const maxAgo = 200 * time.Second // the largest offset below
	sinceMidnight := now.Sub(now.Truncate(24 * time.Hour))
	ago := func(s int) time.Time {
		d := time.Duration(s) * time.Second
		if d > maxAgo {
			t.Fatalf("seed: ago(%d) is past maxAgo", s)
		}
		if sinceMidnight <= maxAgo {
			d = time.Duration(float64(d) * float64(sinceMidnight) / float64(maxAgo+time.Second))
		}
		return now.Add(-d)
	}
	day := "day:" + now.Format("2006-01-02")
	// scope is an agent's scope as stored since migration 0017: no daily
	// budget (daily 0 here) is an absent field.
	scope := func(daily int64) string {
		m := map[string]any{"models": []string{"*"}, "tools": []string{"echo"}, "payees": []string{}, "approval_threshold_nanos": 100000000, "schema": 17}
		if daily != 0 {
			m["daily_budget_nanos"] = daily
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(context.Background(), q, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	exec(`INSERT INTO accounts (id, name, balance_nanos, held_nanos) VALUES
		('acme-a1', 'acme ops', 4000000000, 100000000), ('acme-a2', 'acme research', 20000000000, 0),
		('globex-g1', 'globex main', 1000000000, 0), ('orphan-o1', 'orphan', 1000000000, 0)`)
	exec(`INSERT INTO agents (id, account_id, name, key_hash, scope, status, status_at, key_expires_at) VALUES
		('acme-bot', 'acme-a1', 'acme-bot', 'h1', $1, 'active', NULL, NULL),
		('acme-two', 'acme-a2', 'acme-two', 'h2', $2, 'active', NULL, $5),
		('acme-dead', 'acme-a1', 'acme-dead', 'h3', $2, 'killed', $4, NULL),
		('globex-bot', 'globex-g1', 'globex-bot', 'h4', $3, 'active', NULL, $5),
		('globex-dead', 'globex-g1', 'globex-dead', 'h5', $3, 'killed', $4, NULL),
		('orphan-bot', 'orphan-o1', 'orphan-bot', 'h6', $3, 'active', NULL, NULL)`,
		scope(1000000000), scope(0), scope(2000000000), ago(60), now.Add(10*24*time.Hour))
	exec(`INSERT INTO budget_windows (agent_id, window_key, spent_nanos) VALUES ('acme-bot', $1, 900000000), ('globex-bot', $1, 50000000)`, day)
	exec(`INSERT INTO holds (id, account_id, idem_key, kind, amount_nanos, expires_at) VALUES
		('acme-hold', 'acme-a1', 'i1', 'payment', 1, $1), ('globex-hold1', 'globex-g1', 'i2', 'payment', 1, $1),
		('globex-hold2', 'globex-g1', 'i3', 'payment', 1, $1)`, now.Add(time.Hour))
	exec(`INSERT INTO approvals (id, agent_id, account_id, idem_key, request_id, kind, subject, payee, amount_nanos, fingerprint, hold_id, expires_at) VALUES
		('acme-appr-1', 'acme-bot', 'acme-a1', 'i1', 'r', 'payment', 'echo', '0xacmepayee', 1, 'f', 'acme-hold', $1),
		('globex-appr-1', 'globex-bot', 'globex-g1', 'i2', 'r', 'payment', 'echo', '0xglobexpayee', 1, 'f', 'globex-hold1', $1),
		('globex-appr-2', 'globex-bot', 'globex-g1', 'i3', 'r', 'payment', 'echo', '0xglobexpayee', 1, 'f', 'globex-hold2', $1)`, now.Add(time.Hour))
	type ev struct {
		req, acct, agent, kind, provider, model, status string
		cost                                            int64
		tx, vOut, vCode, vPayee                         string
		at                                              time.Time
	}
	for _, e := range []ev{
		{"req-acme-1", "acme-a1", "acme-bot", "payment", "x402", "echo", "ok", 10000000, "0xacmetx1", "signed", "", "0xacmepayee", ago(60)},
		{"req-acme-2", "acme-a1", "acme-bot", "payment", "x402", "premium", "payment_failed", 0, "", "refused", "acme_fast_lane_cap", "0xacmepayee", ago(120)},
		{"req-acme-3", "acme-a2", "acme-two", "payment", "x402", "echo", "policy_denied", 0, "", "", "", "", ago(180)},
		{"req-acme-4", "acme-a1", "acme-bot", "model", "openrouter", "acme-model", "ok", 5000000, "", "", "", "", ago(30)},
		{"req-acme-5", "acme-a1", "", "payment", "x402", "", "reconciled_unmetered", 0, "", "", "", "", ago(10)},
		{"req-globex-1", "globex-g1", "globex-bot", "payment", "x402", "echo", "ok", 20000000, "0xglobextx1", "signed", "", "0xglobexpayee", ago(90)},
		{"req-globex-2", "globex-g1", "globex-bot", "payment", "x402", "premium", "payment_failed", 0, "", "refused", "globex_code", "0xglobexpayee", ago(150)},
	} {
		exec(`INSERT INTO audit_events (request_id, account_id, agent_id, kind, provider, model, status, cost_nanos, upstream_id,
			vault_outcome, vault_code, vault_payee, at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10,''),NULLIF($11,''),NULLIF($12,''),$13)`,
			e.req, e.acct, e.agent, e.kind, e.provider, e.model, e.status, e.cost, e.tx, e.vOut, e.vCode, e.vPayee, e.at)
	}
	exec(`INSERT INTO policy_decisions (request_id, agent_id, account_id, kind, payee, amount_nanos, decision, rule, reason, at) VALUES
		('req-acme-1', 'acme-bot', 'acme-a1', 'payment', '0xacmepayee', 10000000, 'allow', 'ok', '', $1),
		('req-acme-2', 'acme-bot', 'acme-a1', 'payment', '0xacmepayee', 500000000, 'allow', 'ok', '', $1),
		('req-acme-3', 'acme-two', 'acme-a2', 'payment', '0xacmepayee2', 300000000, 'deny', 'daily_budget', 'acme over budget', $1),
		('req-globex-1', 'globex-bot', 'globex-g1', 'payment', '0xglobexpayee', 20000000, 'allow', 'ok', '', $1)`, ago(200))
	exec(`INSERT INTO bank_payments (id, account_id, agent_id, idem_key, fingerprint, recipient_id, amount_nanos, state, rule,
		mercury_txn_id, created_at, updated_at) VALUES
		('bp_acme1', 'acme-a1', 'acme-bot', 'b1', 'f', 'acme-recipient', 3000000000, 'settled', '', 'acme-txn-1', $1, $1),
		('bp_globex1', 'globex-g1', 'globex-bot', 'b2', 'f', 'globex-recipient', 7000000000, 'refused', 'globex_rule', '', $2, $2)`,
		ago(45), ago(75))
}

func (r *rig) get(path, token string) (int, string) {
	r.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, r.srv.URL+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func decode[T any](t *testing.T, body string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode: %v\n%s", err, body)
	}
	return v
}

// endpointCases is every endpoint, with the tenant's own ids and the other
// tenant's, and the status each must give.
func endpointCases(own, other string) []struct {
	path string
	want int
} {
	a1 := map[string]string{"acme": "acme-a1", "globex": "globex-g1"}
	return []struct {
		path string
		want int
	}{
		{"/console/v1/me", 200},
		{"/console/v1/overview", 200},
		{"/console/v1/agents", 200},
		{"/console/v1/agents/" + own + "-bot", 200},
		{"/console/v1/agents/" + other + "-bot", 404},
		{"/console/v1/payments", 200},
		{"/console/v1/payments?rail=bank", 200},
		{"/console/v1/payments?rail=x402&outcome=refused", 200},
		{"/console/v1/payments?agent=" + other + "-bot", 200},
		{"/console/v1/payments?limit=1", 200},
		{"/console/v1/policies?account=" + a1[own], 200},
		{"/console/v1/policies?agent=" + own + "-bot", 200},
		{"/console/v1/policies?account=" + a1[other], 404},
		{"/console/v1/policies?agent=" + other + "-bot", 404},
		{"/console/v1/vault/status", 200},
		// Gate's wallet: acme is the platform tenant (WalletTenants); globex
		// gets the unknown-route 404.
		{"/console/v1/wallet", map[string]int{"acme": 200, "globex": 404}[own]},
		{"/console/v1/approvals", 200},
		{"/console/v1/approvals?status=waiting", 200},
		{"/console/v1/approvals/" + own + "-appr-1", 200},
		{"/console/v1/approvals/" + other + "-appr-1", 404},
	}
}

// TestNoCrossTenantRows is the tenant guard: with data in two tenants, no
// endpoint ever returns the other tenant's rows.
func TestNoCrossTenantRows(t *testing.T) {
	r := newRig(t)
	for _, own := range []string{"acme", "globex"} {
		other := map[string]string{"acme": "globex", "globex": "acme"}[own]
		tok := r.idp.token(own, "viewer")
		for _, c := range endpointCases(own, other) {
			code, body := r.get(c.path, tok)
			if code != c.want {
				t.Errorf("%s %s: HTTP %d, want %d: %s", own, c.path, code, c.want, body)
				continue
			}
			if strings.Contains(strings.ToLower(body), other) || strings.Contains(strings.ToLower(body), "orphan") {
				t.Errorf("%s %s: the response holds %s (or orphan) data:\n%s", own, c.path, other, body)
			}
			// The wallet is Gate's, the same for every tenant: it holds no tenant's data.
			if c.want == 200 && !strings.Contains(strings.ToLower(body), own) && !strings.Contains(c.path, "agent="+other) && c.path != "/console/v1/wallet" {
				t.Errorf("%s %s: the response holds none of the tenant's own data:\n%s", own, c.path, body)
			}
		}
	}
}

// Every endpoint: each role reads; no token 401; a token with no tenant, or
// an unknown one, 403.
func TestRolesAndTenantsOnEveryEndpoint(t *testing.T) {
	for _, prefix := range []string{"", "console-"} {
		t.Run("prefix="+prefix, func(t *testing.T) { rolesAndTenantsOnEveryEndpoint(t, newRigPrefix(t, prefix)) })
	}
}

func rolesAndTenantsOnEveryEndpoint(t *testing.T, r *rig) {
	noTenant := r.idp.sign("k1", "RS256", r.idp.claims("", "admin"))
	for _, c := range endpointCases("acme", "globex") {
		if c.want != 200 {
			continue
		}
		for _, role := range [][]string{{"admin"}, {"operator"}, {"approver"}, {"viewer"}, {"unknown-role"}, nil} {
			if code, body := r.get(c.path, r.idp.token("acme", role...)); code != 200 {
				t.Errorf("%s as %v: HTTP %d: %s", c.path, role, code, body)
			}
		}
		for _, bad := range []struct {
			name, token string
			want        int
		}{{"no token", "", 401}, {"bad token", "x.y.z", 401}, {"no tenant", noTenant, 403},
			{"unknown tenant", r.idp.token("initech", "admin"), 403}} {
			if code, body := r.get(c.path, bad.token); code != bad.want {
				t.Errorf("%s with %s: HTTP %d, want %d: %s", c.path, bad.name, code, bad.want, body)
			}
		}
	}
}

func TestEndpointsContent(t *testing.T) { endpointsContent(t) }

// The overview counts "today" from UTC midnight. Seeded a few seconds after
// it, every fixture must still fall on today (G5c: the test failed in the
// first minutes of each UTC day).
func TestEndpointsContentJustAfterUTCMidnight(t *testing.T) {
	d := time.Now().UTC()
	at := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 30, 0, time.UTC)
	rigClock = func() time.Time { return at }
	t.Cleanup(func() { rigClock = time.Now })
	endpointsContent(t)
}

func endpointsContent(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme", "Operator")

	_, body := r.get("/console/v1/me", tok)
	me := decode[meView](t, body)
	if me.Tenant != "acme" || me.Subject != "user-acme" || len(me.Roles) != 1 || me.Roles[0] != RoleOperator || len(me.Accounts) != 2 {
		t.Errorf("me: %+v", me)
	}

	_, body = r.get("/console/v1/overview", tok)
	ov := decode[overviewView](t, body)
	// Spend today: the paid x402 call ($0.01) and the model call ($0.005).
	if ov.SpendToday.Nanos != 15000000 || ov.PaymentsToday["x402"] != 3 || ov.PaymentsToday["bank"] != 1 || ov.OpenApprovals != 1 {
		t.Errorf("overview: spend %v, payments %v, approvals %d", ov.SpendToday, ov.PaymentsToday, ov.OpenApprovals)
	}
	kinds := map[string]bool{}
	for _, a := range ov.Alerts {
		kinds[a.Kind+":"+a.Subject] = true
	}
	for _, k := range []string{"low_balance:acme ops", "agent_killed:acme-dead", "key_expiring:acme-two", "cert_expiring:Vault client certificate"} {
		if !kinds[k] {
			t.Errorf("overview: no alert %s in %v", k, ov.Alerts)
		}
	}
	for _, a := range ov.Accounts {
		if a.ID == "acme-a1" && (a.Available.Nanos != 3900000000 || a.DailyBudget.Nanos != 1000000000 || a.BudgetUsedPct == nil) {
			t.Errorf("overview account: %+v", a)
		}
	}

	_, body = r.get("/console/v1/agents/acme-bot", tok)
	ag := decode[agentView](t, body)
	if ag.Status != "near_limit" || ag.SpendToday.Nanos != 900000000 || ag.APIKey != "on" || strings.Join(ag.Rails, ",") != "bank,x402" {
		t.Errorf("agent: %+v", ag)
	}
	if strings.Contains(body, "key_hash") || strings.Contains(body, "h1") {
		t.Errorf("agent detail leaks the key hash: %s", body)
	}

	_, body = r.get("/console/v1/payments", tok)
	page := decode[struct {
		Payments []paymentView `json:"payments"`
		Next     *string       `json:"next_cursor"`
	}](t, body)
	got := map[string]paymentView{}
	for _, p := range page.Payments {
		got[p.ID] = p
	}
	if len(page.Payments) != 4 || page.Next != nil {
		t.Fatalf("payments: %d rows, next %v: %s", len(page.Payments), page.Next, body)
	}
	if p := page.Payments[0]; p.Rail != "bank" || p.Outcome != "paid" || p.BankRef != "acme-txn-1" || p.Charged.Nanos != 3000000000 {
		t.Errorf("newest payment (bank): %+v", p)
	}
	for _, p := range page.Payments {
		switch p.Tool {
		case "premium":
			if p.Outcome != "refused" || p.VaultOutcome != "refused" || p.VaultCode != "acme_fast_lane_cap" || p.Amount.Nanos != 500000000 || p.Charged.Nanos != 0 {
				t.Errorf("vault-refused payment: %+v", p)
			}
		}
		if p.Status == "ok" && p.Rail == "x402" && (p.TxHash != "0xacmetx1" || p.VaultOutcome != "signed" || p.Payee != "0xacmepayee" || p.Decision != "allow") {
			t.Errorf("paid x402 payment: %+v", p)
		}
		if p.Status == "policy_denied" && (p.Decision != "deny" || p.Rule != "daily_budget" || p.Outcome != "refused" || p.Payee != "0xacmepayee2") {
			t.Errorf("denied payment: %+v", p)
		}
	}

	// Paging: one row at a time walks the same 4 rows, newest first.
	var walked []string
	next := ""
	for i := 0; i < 10; i++ {
		_, body := r.get("/console/v1/payments?limit=1"+next, tok)
		pg := decode[struct {
			Payments []paymentView `json:"payments"`
			Next     *string       `json:"next_cursor"`
		}](t, body)
		for _, p := range pg.Payments {
			walked = append(walked, p.ID)
		}
		if pg.Next == nil {
			break
		}
		next = "&cursor=" + *pg.Next
	}
	if len(walked) != 4 || walked[0] != page.Payments[0].ID || walked[3] != page.Payments[3].ID {
		t.Errorf("paging walked %v, want %d rows in order", walked, len(page.Payments))
	}

	// Every time in every response is UTC ("Z"), whatever the server's zone.
	for _, p := range []string{"/console/v1/overview", "/console/v1/agents", "/console/v1/payments", "/console/v1/vault/status"} {
		_, b := r.get(p, tok)
		for _, m := range regexp.MustCompile(`"(\d{4}-\d\d-\d\dT[^"]+)"`).FindAllStringSubmatch(b, -1) {
			if !strings.HasSuffix(m[1], "Z") {
				t.Errorf("%s: time %s is not UTC", p, m[1])
			}
		}
	}

	_, body = r.get("/console/v1/vault/status", tok)
	vs := decode[vaultView](t, body)
	if !vs.SignerConfigured || vs.LastSignedAt == nil || len(vs.Refusals) != 1 || vs.Refusals[0].Key != "acme_fast_lane_cap" ||
		vs.ClientCert == nil || vs.ClientCert.Subject != "CN=gate-client" {
		t.Errorf("vault status: %s", body)
	}

	_, body = r.get("/console/v1/policies?account=acme-a1", tok)
	pol := decode[struct {
		Policies []policyView `json:"policies"`
	}](t, body)
	if len(pol.Policies) != 2 || pol.Policies[0].Scope.DailyBudget.Nanos != 1000000000 {
		t.Errorf("policies: %s", body)
	}
}

// Bounds: page size, time range, bad filters and cursors.
func TestPaymentsBounds(t *testing.T) {
	r := newRig(t)
	tok := r.idp.token("acme")
	now := time.Now().UTC()
	for _, c := range []struct {
		q    string
		want int
	}{
		{"limit=200", 200}, {"limit=201", 400}, {"limit=0", 400}, {"limit=x", 400},
		{"rail=card", 400}, {"outcome=maybe", 400}, {"cursor=!!!", 400}, {"cursor=YWJj", 400},
		{"from=" + now.Add(-93*24*time.Hour).Format(time.RFC3339), 400},
		{"from=" + now.Add(-91*24*time.Hour).Format(time.RFC3339), 200},
		{"from=" + now.Format(time.RFC3339) + "&to=" + now.Add(-time.Hour).Format(time.RFC3339), 400},
		{"from=yesterday", 400},
		{"agent=" + strings.Repeat("a", 201), 400},
		{"tenant=globex", 400}, {"rail=x402&rail=bank", 400},
		// A cursor whose time Postgres could not hold: 400, never a 500.
		{"cursor=" + base64.RawURLEncoding.EncodeToString([]byte("9223372036854775807|x402:1")), 400},
		{"cursor=" + base64.RawURLEncoding.EncodeToString([]byte("-62135596800000000|x402:1")), 400},
	} {
		if code, body := r.get("/console/v1/payments?"+c.q, tok); code != c.want {
			t.Errorf("payments?%s: HTTP %d, want %d: %s", c.q, code, c.want, body)
		}
	}
	if code, _ := r.get("/console/v1/policies", tok); code != 400 {
		t.Errorf("policies with neither agent nor account: HTTP %d", code)
	}
	if code, _ := r.get("/console/v1/policies?agent=acme-bot&account=acme-a1", tok); code != 400 {
		t.Errorf("policies with both: HTTP %d", code)
	}
}

func TestCORS(t *testing.T) {
	r := newRig(t)
	pre := func(origin string) *http.Response {
		req, _ := http.NewRequest(http.MethodOptions, r.srv.URL+"/console/v1/me", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		req.Header.Set("Access-Control-Request-Headers", "authorization")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if resp := pre("https://console.example.com"); resp.StatusCode != 204 ||
		resp.Header.Get("Access-Control-Allow-Origin") != "https://console.example.com" ||
		resp.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("allowed origin preflight: %d %v", resp.StatusCode, resp.Header)
	}
	for _, o := range []string{"https://evil.example.com", "https://console.example.com.evil.example.com", "null", "http://console.example.com"} {
		if resp := pre(o); resp.StatusCode != 403 || resp.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("origin %s preflight: %d %v", o, resp.StatusCode, resp.Header)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, r.srv.URL+"/console/v1/me", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	req.Header.Set("Authorization", "Bearer "+r.idp.token("acme"))
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("a GET from another origin got CORS headers: %v", resp.Header)
	}
	for _, bad := range []string{"*", "https://console.example.com/", "http://console.example.com", ""} {
		if _, err := New(Config{Verifier: &Verifier{}, Tenants: testTenants, Origins: []string{bad}}, nil, nil); err == nil {
			t.Errorf("origin %q accepted in config", bad)
		}
	}
}

func TestHealthAndReady(t *testing.T) {
	r := newRig(t)
	if code, body := r.get("/healthz", ""); code != 200 {
		t.Errorf("/healthz: HTTP %d %s", code, body)
	}
	// /readyz never waits for the IdP: the first call starts loading the keys
	// in the background and says 503; a later one says ready.
	ready := false
	for i := 0; i < 40 && !ready; i++ {
		code, _ := r.get("/readyz", "")
		ready = code == 200
		if !ready {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if !ready {
		t.Error("/readyz never became ready")
	}
	if code, _ := r.get("/console/v1/nothing", r.idp.token("acme")); code != 404 {
		t.Errorf("unknown endpoint: HTTP %d", code)
	}
}
