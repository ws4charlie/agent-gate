package vaultsign_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/vaultsign"
)

const slugSAN = "spiffe://quorumvault/business/agentgate-acme"

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	file string
}

func newTestCA(t *testing.T, dir, name string) *testCA {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	f := filepath.Join(dir, name+".pem")
	os.WriteFile(f, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	return &testCA{c, k, f}
}

// issue signs a cert for pub; returns its PEM.
func (ca *testCA) issue(t *testing.T, pub *ecdsa.PublicKey, san string, notBefore, notAfter time.Time, eku x509.ExtKeyUsage) []byte {
	t.Helper()
	u, _ := url.Parse(san)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "gate"}, URIs: []*url.URL{u},
		NotBefore: notBefore, NotAfter: notAfter, ExtKeyUsage: []x509.ExtKeyUsage{eku}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, pub, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func (ca *testCA) good(t *testing.T, pub *ecdsa.PublicKey) []byte {
	return ca.issue(t, pub, slugSAN, time.Now().Add(-time.Minute), time.Now().Add(time.Hour), x509.ExtKeyUsageClientAuth)
}

func keyOf(t *testing.T, path string) *ecdsa.PrivateKey {
	t.Helper()
	b, _ := os.ReadFile(path)
	blk, _ := pem.Decode(b)
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return k.(*ecdsa.PrivateKey)
}

func TestNewKeyAndCSR(t *testing.T) {
	dir := t.TempDir()
	kf, cf := filepath.Join(dir, "k.pem"), filepath.Join(dir, "c.csr")
	out, err := vaultsign.NewKeyAndCSR(kf, cf, false)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(kf); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode())
	}
	blk, _ := pem.Decode(out)
	csr, err := x509.ParseCertificateRequest(blk.Bytes)
	if err != nil || csr.CheckSignature() != nil {
		t.Fatalf("csr: %v", err)
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() || !pub.Equal(keyOf(t, kf).Public()) {
		t.Fatal("csr key is not the P-256 key written")
	}
	if csr.Subject.CommonName != "gate" || len(csr.URIs)+len(csr.DNSNames)+len(csr.EmailAddresses)+len(csr.IPAddresses) != 0 {
		t.Fatalf("csr shape: %+v", csr)
	}
	if strings.Contains(string(out), "PRIVATE") {
		t.Fatal("key in output")
	}
	if disk, _ := os.ReadFile(cf); string(disk) != string(out) {
		t.Fatal("csr file differs from output")
	}
}

func TestNewKeyAndCSRNoOverwrite(t *testing.T) {
	dir := t.TempDir()
	kf, cf := filepath.Join(dir, "k.pem"), filepath.Join(dir, "c.csr")
	os.WriteFile(kf, []byte("old"), 0o600)
	if _, err := vaultsign.NewKeyAndCSR(kf, cf, false); err == nil {
		t.Fatal("overwrote without --force")
	}
	if b, _ := os.ReadFile(kf); string(b) != "old" {
		t.Fatal("key changed")
	}
	if _, err := os.Stat(cf); err == nil {
		t.Fatal("csr written on refusal")
	}
	if _, err := vaultsign.NewKeyAndCSR(kf, cf, true); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(kf); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

type fixture struct {
	dir, ca    string
	authority  *testCA
	keyIn      string
	key        *ecdsa.PrivateKey
	certOut    string
	keyOut     string
	oldCert    []byte
	oldKey     []byte
	certInPath string
}

func newFixture(t *testing.T) *fixture {
	dir := t.TempDir()
	ca := newTestCA(t, dir, "ca")
	f := &fixture{dir: dir, ca: ca.file, authority: ca, keyIn: filepath.Join(dir, "new.key"),
		certOut: filepath.Join(dir, "tls.crt"), keyOut: filepath.Join(dir, "tls.key"), certInPath: filepath.Join(dir, "in.crt")}
	if _, err := vaultsign.NewKeyAndCSR(f.keyIn, filepath.Join(dir, "new.csr"), false); err != nil {
		t.Fatal(err)
	}
	f.key = keyOf(t, f.keyIn)
	f.oldCert, f.oldKey = []byte("old cert"), []byte("old key")
	os.WriteFile(f.certOut, f.oldCert, 0o644)
	os.WriteFile(f.keyOut, f.oldKey, 0o600)
	return f
}

func (f *fixture) install(cert []byte) (*vaultsign.InstallResult, error) {
	os.WriteFile(f.certInPath, cert, 0o644)
	return vaultsign.InstallCert(vaultsign.InstallOpts{KeyIn: f.keyIn, CertIn: f.certInPath, CAFile: f.ca,
		CertOut: f.certOut, KeyOut: f.keyOut})
}

func (f *fixture) untouched(t *testing.T) {
	t.Helper()
	c, _ := os.ReadFile(f.certOut)
	k, _ := os.ReadFile(f.keyOut)
	if string(c) != string(f.oldCert) || string(k) != string(f.oldKey) {
		t.Fatal("files changed on a refused install")
	}
	ents, _ := os.ReadDir(f.dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".agentgate-") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}
}

func TestInstallRefusals(t *testing.T) {
	now := time.Now()
	f := newFixture(t)
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rogue := newTestCA(t, f.dir, "rogue")
	cases := map[string][]byte{
		"another key": f.authority.good(t, &other.PublicKey),
		"wrong SAN":   f.authority.issue(t, &f.key.PublicKey, "spiffe://quorumvault/business/someone-else", now.Add(-time.Minute), now.Add(time.Hour), x509.ExtKeyUsageClientAuth),
		"expired":     f.authority.issue(t, &f.key.PublicKey, slugSAN, now.Add(-2*time.Hour), now.Add(-time.Hour), x509.ExtKeyUsageClientAuth),
		"server only": f.authority.issue(t, &f.key.PublicKey, slugSAN, now.Add(-time.Minute), now.Add(time.Hour), x509.ExtKeyUsageServerAuth),
		"wrong CA":    rogue.good(t, &f.key.PublicKey),
		"not a cert":  []byte("junk"),
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := f.install(c); err == nil {
				t.Fatal("installed")
			}
			f.untouched(t)
		})
	}
}

func TestInstallOK(t *testing.T) {
	f := newFixture(t)
	res, err := f.install(f.authority.good(t, &f.key.PublicKey))
	if err != nil || res.Legacy || res.SPIFFE != slugSAN {
		t.Fatalf("%v %+v", err, res)
	}
	if fi, _ := os.Stat(f.keyOut); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode())
	}
	legacy := f.authority.issue(t, &f.key.PublicKey, vaultsign.GateSPIFFE, time.Now().Add(-time.Minute), time.Now().Add(time.Hour), x509.ExtKeyUsageClientAuth)
	if res, err = f.install(legacy); err != nil || !res.Legacy {
		t.Fatalf("legacy: %v %+v", err, res)
	}
	// chain-in as the only trust anchor
	os.WriteFile(f.certInPath, f.authority.good(t, &f.key.PublicKey), 0o644)
	if _, err := vaultsign.InstallCert(vaultsign.InstallOpts{KeyIn: f.keyIn, CertIn: f.certInPath, ChainIn: f.ca, CertOut: f.certOut}); err != nil {
		t.Fatal(err)
	}
}

// vaultFor makes a client config reading the installed pair; the pair first
// installed is for key 1.
func TestInstallPickedUpByReloader(t *testing.T) {
	f := newFixture(t)
	if _, err := f.install(f.authority.good(t, &f.key.PublicKey)); err != nil {
		t.Fatal(err)
	}
	cfg := vaultsign.Config{BaseURL: "https://127.0.0.1:1", WalletID: "11111111-1111-4111-8111-111111111111", ClientCert: f.certOut, ClientKey: f.keyOut, CAFile: f.ca,
		Token: staticToken{}}
	cli, err := vaultsign.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c, err := cli.LoadedCert()
	if err != nil || !c.Leaf.PublicKey.(*ecdsa.PublicKey).Equal(f.key.Public()) {
		t.Fatalf("%v", err)
	}
	// renew with a fresh key: the same client picks up the matching pair.
	k2 := filepath.Join(f.dir, "k2.key")
	if _, err := vaultsign.NewKeyAndCSR(k2, filepath.Join(f.dir, "k2.csr"), false); err != nil {
		t.Fatal(err)
	}
	f.keyIn, f.key = k2, keyOf(t, k2)
	if _, err := f.install(f.authority.good(t, &f.key.PublicKey)); err != nil {
		t.Fatal(err)
	}
	c, err = cli.LoadedCert()
	if err != nil || !c.Leaf.PublicKey.(*ecdsa.PublicKey).Equal(f.key.Public()) {
		t.Fatalf("renewed pair not loaded: %v", err)
	}
}

// Many renewals while the reloader reads: it never serves a mismatched pair
// and never loses its certificate.
func TestInstallRaceWithReloader(t *testing.T) {
	f := newFixture(t)
	if _, err := f.install(f.authority.good(t, &f.key.PublicKey)); err != nil {
		t.Fatal(err)
	}
	cli, err := vaultsign.New(vaultsign.Config{BaseURL: "https://127.0.0.1:1", WalletID: "11111111-1111-4111-8111-111111111111", ClientCert: f.certOut, ClientKey: f.keyOut, CAFile: f.ca, Token: staticToken{}})
	if err != nil {
		t.Fatal(err)
	}
	type pair struct {
		path string
		key  *ecdsa.PrivateKey
		cert []byte
	}
	var pairs []pair
	for i := 0; i < 15; i++ {
		p := filepath.Join(f.dir, "r"+string(rune('a'+i))+".key")
		if _, err := vaultsign.NewKeyAndCSR(p, p+".csr", false); err != nil {
			t.Fatal(err)
		}
		k := keyOf(t, p)
		pairs = append(pairs, pair{p, k, f.authority.good(t, &k.PublicKey)})
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad string
	var mu sync.Mutex
	fail := func(s string) { mu.Lock(); bad = s; mu.Unlock() }
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				c, err := cli.LoadedCert()
				if err != nil {
					fail("reloader lost its certificate: " + err.Error())
					return
				}
				priv := c.PrivateKey.(*ecdsa.PrivateKey)
				if !c.Leaf.PublicKey.(*ecdsa.PublicKey).Equal(priv.Public()) {
					fail("mismatched pair served")
					return
				}
			}
		}()
	}
	for _, p := range pairs {
		f.keyIn, f.key = p.path, p.key
		if _, err := f.install(p.cert); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if bad != "" {
		t.Fatal(bad)
	}
	c, err := cli.LoadedCert()
	if err != nil || !c.Leaf.PublicKey.(*ecdsa.PublicKey).Equal(pairs[len(pairs)-1].key.Public()) {
		t.Fatalf("final pair not loaded: %v", err)
	}
}

type staticToken struct{}

func (staticToken) Token(context.Context) (string, error) { return "t", nil }
func (staticToken) Invalidate(string)                     {}
