package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
)

// The lane's shape (U1b): an issuer behind a certificate a private CA signs,
// and roles named console-<role> in a realm shared with Vault. The real
// `agentgate console-api` trusts the IdP with AG_CONSOLE_API_ISSUER_CA and
// maps the roles with AG_CONSOLE_API_ROLE_PREFIX; without the CA it refuses
// every token, and a bare role is a Viewer.
func TestConsoleAPIPrivateIdPCAAndRolePrefix(t *testing.T) {
	pool := dbtest.New(t)
	caFile, cert := e2ePrivateCA(t)
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "kc-1"))
	var issuer string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "jwks_uri": issuer + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "kc-1", Algorithm: "RS256", Use: "sig"}}})
	})
	idp := httptest.NewUnstartedServer(mux)
	idp.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	idp.StartTLS()
	t.Cleanup(idp.Close)
	issuer = idp.URL
	token := func(roles ...string) string {
		tok, err := jwt.Signed(signer).Claims(map[string]any{"iss": issuer, "aud": "allowra-console", "sub": "kc-user",
			"org": "acme", "roles": roles, "iat": time.Now().Unix(), "exp": time.Now().Add(10 * time.Minute).Unix()}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	me := func(api, tok string) (int, []string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, api+"/console/v1/me", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m struct {
			Roles []string `json:"roles"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m.Roles
	}
	tenants := map[string][]string{"acme": {"acme-a1"}}

	api := startConsoleAPI(t, dbURL(pool), issuer, tenants,
		"AG_CONSOLE_API_AUDIENCE=allowra-console", "AG_CONSOLE_API_ISSUER_CA="+caFile, "AG_CONSOLE_API_ROLE_PREFIX=console-")
	for _, c := range []struct {
		roles []string
		want  string
	}{
		{[]string{"console-operator"}, "operator"},
		{[]string{"console-admin", "console-approver"}, "admin,approver"},
		{[]string{"operator", "admin"}, "viewer"}, // Vault's own bare roles grant nothing
	} {
		if code, roles := me(api, token(c.roles...)); code != 200 || strings.Join(roles, ",") != c.want {
			t.Errorf("roles %v: HTTP %d %v, want %s", c.roles, code, roles, c.want)
		}
	}

	noCA := startConsoleAPI(t, dbURL(pool), issuer, tenants, "AG_CONSOLE_API_AUDIENCE=allowra-console", "AG_CONSOLE_API_ROLE_PREFIX=console-")
	if code, _ := me(noCA, token("console-operator")); code != http.StatusUnauthorized {
		t.Errorf("without the CA: HTTP %d, want 401 (the IdP's certificate is not trusted)", code)
	}
}

// e2ePrivateCA is a throw-away CA (key in memory) and a 127.0.0.1 server
// certificate it signs; the CA is written as a PEM file.
func e2ePrivateCA(t *testing.T) (string, tls.Certificate) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "e2e business CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "keycloak"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		KeyUsage: x509.KeyUsageDigitalSignature}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(f, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return f, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}
