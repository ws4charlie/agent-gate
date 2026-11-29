package consoleapi

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

func TestRolePrefixTable(t *testing.T) {
	roles := func(r ...any) map[string]any { return map[string]any{"roles": r} }
	for _, c := range []struct {
		name   string
		claims map[string]any
		prefix string
		want   string
		known  bool
	}{
		{"prefixed operator", roles("console-operator"), "console-", "operator", true},
		{"bare operator ignored", roles("operator"), "console-", "viewer", false},
		{"bare admin from the shared realm grants nothing", roles("admin", "console-viewer"), "console-", "viewer", true},
		{"prefix alone", roles("console-"), "console-", "viewer", false},
		{"prefix twice", roles("console-console-admin"), "console-", "viewer", false},
		{"prefix is case-sensitive", roles("Console-admin", "CONSOLE-operator"), "console-", "viewer", false},
		{"role part keeps today's case rule", roles("console-Operator", "console-APPROVER"), "console-", "operator,approver", true},
		{"mixed list", roles("offline_access", "admin", "console-approver", "console-admin", "console-x"), "console-", "admin,approver", true},
		{"realm_access fallback is prefixed too", map[string]any{"realm_access": map[string]any{"roles": []any{"admin", "console-operator"}}}, "console-", "operator", true},
		{"no prefix: today's behaviour", roles("Operator", "console-admin"), "", "operator", true},
		{"no prefix: unknown is viewer", roles("console-admin"), "", "viewer", false},
		{"non-ASCII that folds to a role (U+0130)", roles("console-admİn", "console-operator"), "console-", "operator", true},
		{"non-ASCII, no prefix", roles("admİn", "OPERATOR"), "", "operator", true},
		{"Kelvin sign is not k", roles("console-\u212Aviewer"), "console-", "viewer", false},
	} {
		got, known := rolesFrom(c.claims, "roles", c.prefix)
		if strings.Join(roleNames(got), ",") != c.want || known != c.known {
			t.Errorf("%s: %v known=%v, want %s known=%v", c.name, got, known, c.want, c.known)
		}
	}
}

// The prefix is trimmed (an env file's spaces or line break); blank is none.
func TestRolePrefixIsTrimmed(t *testing.T) {
	for in, want := range map[string]string{" console- ": "console-", "console-\n": "console-", "  ": ""} {
		s, err := New(Config{Verifier: &Verifier{}, Tenants: testTenants, RolePrefix: in}, nil, nil)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if s.cfg.RolePrefix != want {
			t.Errorf("%q: prefix %q, want %q", in, s.cfg.RolePrefix, want)
		}
	}
}

func TestRolePrefixMustBeMatchable(t *testing.T) {
	for _, bad := range []string{"con sole-", "a,b", "x\ty"} {
		if _, err := New(Config{Verifier: &Verifier{}, Tenants: testTenants, RolePrefix: bad}, nil, nil); err == nil {
			t.Errorf("prefix %q accepted", bad)
		}
	}
}

// With the prefix on, a bare role (Vault's own, in the shared realm) gives
// Viewer only: no write; the prefixed one writes. The fallback is logged at
// Debug with the subject only; the mapping is logged once at start.
func TestRolePrefixOnTheServer(t *testing.T) {
	r := newRigPrefix(t, "console-")
	bare := r.idp.claims("acme")
	bare["roles"] = []string{"operator", "admin"}
	bareTok := r.idp.sign("k1", "RS256", bare)
	for _, w := range writes("acme-bot")[:1] {
		if res := r.do(w.method, w.path, bareTok, r.version("acme", "acme-bot"), w.body); res.code != http.StatusForbidden {
			t.Fatalf("%s with bare roles: HTTP %d %s", w.name, res.code, res.body)
		}
		if res := r.do(w.method, w.path, r.idp.token("acme", "operator"), r.version("acme", "acme-bot"), w.body); res.code != http.StatusOK {
			t.Fatalf("%s with console-operator: HTTP %d %s", w.name, res.code, res.body)
		}
	}
	_, body := r.get("/console/v1/me", bareTok)
	if me := decode[meView](t, body); len(me.Roles) != 1 || me.Roles[0] != RoleViewer {
		t.Fatalf("me with bare roles: %+v", me)
	}

	logs := &syncBuffer{}
	s, err := New(Config{Verifier: newTestVerifier(t, r.idp), Tenants: testTenants, RolePrefix: "console-",
		Log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}, r.pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `roles="console-admin=admin console-operator=operator console-approver=approver console-viewer=viewer"`) {
		t.Errorf("start-up mapping line: %s", logs.String())
	}
	req, _ := http.NewRequest(http.MethodGet, "/console/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+bareTok)
	s.Handler().ServeHTTP(newDiscard(), req)
	out := logs.String()
	if !strings.Contains(out, "no known role") || !strings.Contains(out, "sub=user-acme") || strings.Contains(out, "Dana") {
		t.Errorf("fallback line (sub only, no name): %s", out)
	}
}

type discard struct{ h http.Header }

func newDiscard() *discard                     { return &discard{h: http.Header{}} }
func (d *discard) Header() http.Header         { return d.h }
func (d *discard) Write(b []byte) (int, error) { return len(b), nil }
func (d *discard) WriteHeader(int)             {}
