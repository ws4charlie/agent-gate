package consoleapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

func newTestVerifier(t *testing.T, idp *testIdP) *Verifier {
	t.Helper()
	v, err := NewVerifier(idp.issuer(), testAudience, nil)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVerifyTable(t *testing.T) {
	idp := newIdP(t)
	idp.addEC("ec1")
	v := newTestVerifier(t, idp)
	ctx := context.Background()
	with := func(f func(c map[string]any)) map[string]any { c := idp.claims("acme", "viewer"); f(c); return c }

	for _, c := range []struct {
		name  string
		token string
		ok    bool
	}{
		{"good RS256", idp.token("acme", "viewer"), true},
		{"good ES256", idp.sign("ec1", jose.ES256, idp.claims("acme")), true},
		{"expired", idp.sign("k1", jose.RS256, with(func(c map[string]any) { c["exp"] = time.Now().Add(-2 * time.Minute).Unix() })), false},
		{"not yet valid", idp.sign("k1", jose.RS256, with(func(c map[string]any) { c["nbf"] = time.Now().Add(5 * time.Minute).Unix() })), false},
		{"issued in the future", idp.sign("k1", jose.RS256, with(func(c map[string]any) { c["iat"] = time.Now().Add(5 * time.Minute).Unix() })), false},
		{"wrong audience", idp.sign("k1", jose.RS256, with(func(c map[string]any) { c["aud"] = "account" })), false},
		{"wrong issuer", idp.sign("k1", jose.RS256, with(func(c map[string]any) { c["iss"] = "https://evil.example.com" })), false},
		{"no exp", idp.sign("k1", jose.RS256, with(func(c map[string]any) { delete(c, "exp") })), false},
		{"no sub", idp.sign("k1", jose.RS256, with(func(c map[string]any) { delete(c, "sub") })), false},
		{"alg none", noneToken(idp.claims("acme")), false},
		{"HS256 with the public kid", idp.hmacToken(idp.claims("acme")), false},
		{"unknown kid", idp.sign("nope", jose.RS256, idp.claims("acme")), false},
		{"RSA key with another alg (PS256)", idp.sign("k1", jose.PS256, idp.claims("acme")), false},
		{"RS256 key used for RS384", idp.sign("k1", jose.RS384, idp.claims("acme")), false},
		{"garbage", "not.a.jwt", false},
		{"tampered payload", tamper(idp.token("acme", "viewer")), false},
	} {
		_, err := v.Verify(ctx, c.token)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// tamper swaps the payload for one naming another tenant, keeping the signature.
func tamper(tok string) string {
	parts := strings.Split(tok, ".")
	other := noneToken(map[string]any{"sub": "x", "org": "globex"})
	parts[1] = strings.Split(other, ".")[1]
	return strings.Join(parts, ".")
}

func TestVerifyPicksUpRotatedKey(t *testing.T) {
	idp := newIdP(t)
	v := newTestVerifier(t, idp)
	now := time.Now()
	v.now = func() time.Time { return now }
	ctx := context.Background()
	if _, err := v.Verify(ctx, idp.token("acme")); err != nil {
		t.Fatalf("k1 before rotation: %v", err)
	}
	// The IdP rotates: k2 is published, k1 withdrawn.
	idp.addRSA("k2")
	idp.keepOnly("k2")
	k2 := idp.sign("k2", jose.RS256, idp.claims("acme"))
	// Within minRefresh of the last fetch, an unknown kid does not refetch.
	if _, err := v.Verify(ctx, k2); !errors.Is(err, errUnknownKID) {
		t.Fatalf("k2 right after the last fetch: %v, want unknown kid", err)
	}
	now = now.Add(31 * time.Second)
	if _, err := v.Verify(ctx, k2); err != nil {
		t.Fatalf("k2 after the JWKS refresh: %v", err)
	}
	// k1 is gone from the refreshed set.
	if _, err := v.Verify(ctx, idp.token("acme")); err == nil {
		t.Fatal("k1 still accepted after it was withdrawn")
	}
}

func TestVerifierRefusesBadConfig(t *testing.T) {
	if _, err := NewVerifier("", testAudience, nil); err == nil {
		t.Fatal("empty issuer accepted")
	}
	if _, err := NewVerifier("https://login.example.com", "", nil); err == nil {
		t.Fatal("empty audience accepted")
	}
}

func TestRolesAndTenantFromClaims(t *testing.T) {
	for _, c := range []struct {
		claims map[string]any
		claim  string
		want   []Role
	}{
		{map[string]any{"roles": []any{"Operator", "APPROVER"}}, "roles", []Role{RoleOperator, RoleApprover}},
		{map[string]any{"realm_access": map[string]any{"roles": []any{"offline_access", "admin"}}}, "roles", []Role{RoleAdmin}},
		{map[string]any{"app": map[string]any{"r": "viewer operator"}}, "app.r", []Role{RoleOperator, RoleViewer}},
		{map[string]any{"roles": []any{"superuser"}}, "roles", []Role{RoleViewer}},
		{map[string]any{}, "roles", []Role{RoleViewer}},
	} {
		got, _ := rolesFrom(c.claims, c.claim, "")
		if strings.Join(roleNames(got), ",") != strings.Join(roleNames(c.want), ",") {
			t.Errorf("%v: got %v, want %v", c.claims, got, c.want)
		}
	}
	for _, c := range []struct {
		v    any
		want string
	}{{"acme", "acme"}, {[]any{"acme"}, "acme"}, {[]any{"acme", "globex"}, ""}, {nil, ""}, {42.0, ""}} {
		if got := tenantFrom(map[string]any{"org": c.v}, "org"); got != c.want {
			t.Errorf("tenant %v: got %q, want %q", c.v, got, c.want)
		}
	}
}

func roleNames(rs []Role) []string {
	var out []string
	for _, r := range rs {
		out = append(out, string(r))
	}
	return out
}

func TestParseTenants(t *testing.T) {
	if _, err := ParseTenants([]byte(`{"acme": ["a1", "a2"], "globex": ["g1"]}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{}`, `{"acme": []}`, `{"acme": [""]}`, `{"a cme": ["a1"]}`,
		`{"acme": ["a1"], "globex": ["a1"]}`, `[]`, `{"acme": "a1"}`} {
		if _, err := ParseTenants([]byte(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// A refused token is logged at Debug with its reason, never the token; at
// Info there is one summary line a minute with the count.
func TestRefusedTokenLogging(t *testing.T) {
	idp := newIdP(t)
	var buf bytes.Buffer
	s, err := New(Config{Verifier: newTestVerifier(t, idp), Tenants: testTenants,
		Log: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.now = func() time.Time { return now }
	h := s.Handler()
	bad := idp.sign("k1", jose.RS256, func() map[string]any { c := idp.claims("acme"); c["aud"] = "other"; return c }())
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodGet, "/console/v1/me", nil)
		req.Header.Set("Authorization", "Bearer "+bad)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	out := buf.String()
	// The start-up role mapping line is Info too; it is not a refusal.
	if n := strings.Count(out, "level=INFO") - strings.Count(out, "role mapping"); n != 1 {
		t.Errorf("%d Info lines for 5 refusals in a minute, want 1:\n%s", n, out)
	}
	if n := strings.Count(out, "level=DEBUG"); n != 5 {
		t.Errorf("%d Debug lines, want 5", n)
	}
	sig := bad[strings.LastIndex(bad, ".")+1:]
	if strings.Contains(out, bad) || strings.Contains(out, sig) || strings.Contains(out, strings.Split(bad, ".")[1]) {
		t.Errorf("the log holds the raw token:\n%s", out)
	}
	now = now.Add(61 * time.Second)
	req := httptest.NewRequest(http.MethodGet, "/console/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+bad)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !strings.Contains(buf.String(), "count=5") {
		t.Errorf("the next summary does not count the 5 refusals since the last:\n%s", buf.String())
	}
}
