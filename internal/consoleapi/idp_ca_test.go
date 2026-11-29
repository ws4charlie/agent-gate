package consoleapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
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
)

// privateCA makes a throw-away CA (key in memory only) and a server
// certificate it signs for 127.0.0.1; it returns the CA's PEM file and the
// server certificate.
func privateCA(t *testing.T) (string, tls.Certificate) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test business CA"},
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

func startTLS(cert tls.Certificate) func(*httptest.Server) {
	return func(s *httptest.Server) {
		s.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
		s.StartTLS()
	}
}

// An IdP whose certificate a private CA signs (Keycloak in the lane): the
// verifier trusts it with that CA's file, and refuses it without.
func TestIssuerCATrustsAPrivateIdP(t *testing.T) {
	caFile, cert := privateCA(t)
	idp := newIdPWith(t, startTLS(cert))
	tok := idp.token("acme", "viewer")

	client, err := IssuerClient(caFile)
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewVerifier(idp.issuer(), testAudience, client)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(context.Background(), tok); err != nil {
		t.Fatalf("with the CA file: %v", err)
	}

	plain, err := NewVerifier(idp.issuer(), testAudience, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plain.Verify(context.Background(), tok); err == nil {
		t.Fatal("without the CA file: the token was accepted")
	}
	plain.mu.Lock()
	fetchErr := plain.lastErr
	plain.mu.Unlock()
	if fetchErr == nil || !strings.Contains(fetchErr.Error(), "certificate") {
		t.Fatalf("without the CA file: the fetch error is %v, want a certificate error", fetchErr)
	}
	// The other rules still hold with the CA: no redirect is followed.
	idp.set(func(i *testIdP) { i.discoveryRedirect = idp.issuer() + "/elsewhere" })
	v2, _ := NewVerifier(idp.issuer(), testAudience, client)
	if _, err := v2.Verify(context.Background(), tok); err == nil {
		t.Fatal("a discovery redirect was followed with the CA client")
	}
}

// A CA file that is missing, empty, not PEM, or holds anything but
// certificates stops start-up.
func TestIssuerClientRefusesBadFiles(t *testing.T) {
	caFile, _ := privateCA(t)
	good, _ := os.ReadFile(caFile)
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, path := range map[string]string{
		"missing":        filepath.Join(dir, "nope.crt"),
		"empty":          write("empty", ""),
		"not PEM":        write("text", "hello"),
		"a key":          write("key", "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"),
		"broken cert":    write("broken", "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"),
		"cert then junk": write("junk", string(good)+"junk"),
		// A real certificate's bytes under another label: only the type check refuses it.
		"other label": write("label", strings.Replace(string(good), "CERTIFICATE", "TRUSTED CERTIFICATE", 2)),
	} {
		if c, err := IssuerClient(path); err == nil || c != nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if c, err := IssuerClient(""); c != nil || err != nil {
		t.Errorf("empty path: %v %v, want nil, nil (the default client)", c, err)
	}
	two := write("two", string(good)+string(good))
	if _, err := IssuerClient(two); err != nil {
		t.Errorf("a bundle of two certificates: %v", err)
	}
}

// The CA is for the IdP client only: after IssuerClient, the process's
// default client and the wallet's RPC client still trust only the system
// roots.
func TestIssuerCAIsForTheIdPOnly(t *testing.T) {
	caFile, cert := privateCA(t)
	if _, err := IssuerClient(caFile); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }))
	startTLS(cert)(srv)
	t.Cleanup(srv.Close)
	if resp, err := http.Get(srv.URL); err == nil {
		resp.Body.Close()
		t.Fatal("http.DefaultClient trusts the IdP's private CA")
	}

	// The wallet's RPC client, against a node behind a certificate the same CA signs.
	stub := &rpcStub{chainID: 31337, usdc: big.NewInt(1), wei: big.NewInt(1)}
	rpc := httptest.NewUnstartedServer(http.HandlerFunc(stub.serve))
	startTLS(cert)(rpc)
	t.Cleanup(rpc.Close)
	cfg := testWalletConfig(rpc.URL)
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	src, err := newRPCChain(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.read(context.Background()); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("the wallet's RPC read: %v, want a certificate error (it must not trust the IdP's CA)", err)
	}
}

// Something replaced http.DefaultTransport with another RoundTripper: the
// IdP client is still built (no panic) and still trusts the CA.
func TestIssuerClientWithAReplacedDefaultTransport(t *testing.T) {
	caFile, cert := privateCA(t)
	saved := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) { return saved.RoundTrip(r) })
	t.Cleanup(func() { http.DefaultTransport = saved })
	client, err := IssuerClient(caFile)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	startTLS(cert)(srv)
	t.Cleanup(srv.Close)
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("the IdP client after a replaced default transport: %v", err)
	}
	resp.Body.Close()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
