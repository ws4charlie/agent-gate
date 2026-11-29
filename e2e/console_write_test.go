package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/server"
)

// testIssuer is an OIDC issuer for the console API: discovery and a JWKS on
// loopback, its key in memory only.
type testIssuer struct {
	url    string
	signer jose.Signer
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "e2e-1"))
	is := &testIssuer{signer: signer}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"issuer": is.url, "jwks_uri": is.url + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "e2e-1", Algorithm: "RS256", Use: "sig"}}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	is.url = srv.URL
	return is
}

func (is *testIssuer) token(t *testing.T, tenant, role string) string {
	t.Helper()
	tok, err := jwt.Signed(is.signer).Claims(map[string]any{"iss": is.url, "aud": "allowra-console-api", "sub": "e2e-" + role,
		"org": tenant, "roles": []string{role}, "iat": time.Now().Unix(), "exp": time.Now().Add(10 * time.Minute).Unix()}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// startConsoleAPI runs `agentgate console-api` against the database.
// extra is more NAME=VALUE settings.
func startConsoleAPI(t *testing.T, dburl, issuer string, tenants map[string][]string, extra ...string) string {
	t.Helper()
	tf := filepath.Join(t.TempDir(), "tenants.json")
	b, _ := json.Marshal(tenants)
	if err := os.WriteFile(tf, b, 0o600); err != nil {
		t.Fatal(err)
	}
	listen := freeAddr(t)
	cmd := exec.Command(binary(t), "console-api")
	cmd.Env = append(os.Environ(), "DATABASE_URL="+dburl, "AG_CONSOLE_API_LISTEN="+listen, "AG_CONSOLE_API_ISSUER="+issuer,
		"AG_CONSOLE_API_AUDIENCE=allowra-console-api", "AG_CONSOLE_API_TENANTS="+tf)
	cmd.Env = append(cmd.Env, extra...)
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	base := "http://" + listen
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if resp, err := http.Get(base + "/healthz"); err == nil {
			resp.Body.Close()
			return base
		}
	}
	t.Fatalf("console-api did not start:\n%s", log.String())
	return ""
}

// Kill through the console API takes effect on the agent's next gateway
// request, and resume lets it through again.
func TestConsoleKillStopsTheNextGatewayRequest(t *testing.T) {
	pool := dbtest.New(t)
	mock, _ := fixtureMock(t)
	providers := mockProviders(t, mock.URL)
	prices, _ := filepath.Abs(filepath.Join(repoRoot, "configs", "prices.mock.json"))
	listen := freeAddr(t)
	gw := startGateway(t, gatewayEnv(dbURL(pool), listen, providers, prices), listen)

	ctx := context.Background()
	led := ledger.New(pool)
	acct, err := led.CreateAccount(ctx, "console-e2e")
	if err != nil {
		t.Fatal(err)
	}
	if err := led.Deposit(ctx, acct, 5*money.Nanos(1_000_000_000), "dep", ""); err != nil {
		t.Fatal(err)
	}
	secret, agentID, err := server.CreateKey(ctx, pool, acct, "console-e2e")
	if err != nil {
		t.Fatal(err)
	}

	is := newTestIssuer(t)
	api := startConsoleAPI(t, dbURL(pool), is.url, map[string][]string{"acme": {acct}})
	op := is.token(t, "acme", "operator")

	call := func() (int, string) {
		s := transcript[0] // chat-hello: a fixture the mock answers
		req, _ := http.NewRequest(http.MethodPost, gw.URL+s.path(), strings.NewReader(s.body()))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	consoleWrite := func(action string) {
		t.Helper()
		g, _ := http.NewRequest(http.MethodGet, api+"/console/v1/agents/"+agentID, nil)
		g.Header.Set("Authorization", "Bearer "+op)
		gr, err := http.DefaultClient.Do(g)
		if err != nil {
			t.Fatal(err)
		}
		gr.Body.Close()
		req, _ := http.NewRequest(http.MethodPost, api+"/console/v1/agents/"+agentID+"/"+action, nil)
		req.Header.Set("Authorization", "Bearer "+op)
		req.Header.Set("If-Match", gr.Header.Get("ETag"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("console %s: HTTP %d: %s", action, resp.StatusCode, b)
		}
	}

	if code, body := call(); code != 200 {
		t.Fatalf("before the kill: HTTP %d: %s", code, body)
	}
	consoleWrite("kill")
	if code, body := call(); code != http.StatusForbidden || !strings.Contains(body, "kill") {
		t.Fatalf("the request right after the kill: HTTP %d: %s", code, body)
	}
	consoleWrite("resume")
	if code, body := call(); code != 200 {
		t.Fatalf("after resume: HTTP %d: %s", code, body)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM console_audit WHERE target_id = $1 AND changed`, agentID).Scan(&n); err != nil || n != 2 {
		t.Fatalf("console_audit rows for the kill and the resume: %d, %v", n, err)
	}
}
