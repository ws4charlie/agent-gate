package vaultsign

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// gateSPIFFE matches the identities Vault issues to a Gate: the legacy
// shared one, or one per Gate (business/agentgate-<slug>).
var gateSPIFFE = regexp.MustCompile(`^spiffe://quorumvault/business/agentgate(-[a-z0-9]([a-z0-9-]*[a-z0-9])?)?$`)

// CheckGateSPIFFE accepts a Gate client identity. legacy is true for the
// shared `…/agentgate`, false for a per-Gate `…/agentgate-<slug>`.
func CheckGateSPIFFE(uri string) (legacy bool, err error) {
	if !gateSPIFFE.MatchString(uri) {
		return false, fmt.Errorf("certificate URI SAN must be %s or %s-<slug>, got %s", GateSPIFFE, GateSPIFFE, uri)
	}
	return uri == GateSPIFFE, nil
}

// NewKeyAndCSR makes an ECDSA P-256 key at keyPath (mode 0600; an existing
// file is refused unless force) and a CSR with CN=gate and no SANs at
// csrPath. It returns the CSR in PEM; the key is never returned or printed.
func NewKeyAndCSR(keyPath, csrPath string, force bool) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "gate"}}, key)
	if err != nil {
		return nil, err
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	if _, err := os.Lstat(keyPath); err == nil && !force {
		return nil, fmt.Errorf("%s exists; refusing to overwrite the key (use --force)", keyPath)
	}
	keyTmp, err := stage(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	if err != nil {
		return nil, err
	}
	defer os.Remove(keyTmp)
	csrTmp, err := stage(csrPath, csrPEM, 0o644)
	if err != nil {
		return nil, err
	}
	defer os.Remove(csrTmp)
	if force {
		err = os.Rename(keyTmp, keyPath)
	} else {
		err = os.Link(keyTmp, keyPath) // fails if the file appeared meanwhile
		if os.IsExist(err) {
			err = fmt.Errorf("%s exists; refusing to overwrite the key (use --force)", keyPath)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := os.Rename(csrTmp, csrPath); err != nil {
		return nil, err
	}
	return csrPEM, nil
}

// stage writes data to a fresh temp file next to path (so a later rename is
// atomic) with the given mode and returns its name.
func stage(path string, data []byte, mode os.FileMode) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".agentgate-*")
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if err := f.Chmod(mode); err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return f.Name(), nil
}

// InstallOpts is one certificate install.
type InstallOpts struct {
	KeyIn   string // the key the CSR was made with
	CertIn  string // the issued certificate (leaf first)
	ChainIn string // optional CA chain; trusted only when CAFile is empty
	CAFile  string // AG_VAULT_CA: the CA the certificate must chain to
	CertOut string // AG_VAULT_CERT
	KeyOut  string // AG_VAULT_KEY; empty or equal to KeyIn: the key stays where it is
	Now     func() time.Time
}

// InstallResult describes what was installed.
type InstallResult struct {
	SPIFFE   string
	Legacy   bool
	NotAfter time.Time
}

// InstallCert verifies the certificate against the key, the identity rule,
// the CA, client-auth use and the clock, and only then writes: key first,
// then certificate, each as a temp file renamed into place. Both temp files
// are complete before the first rename. Any failure changes nothing.
func InstallCert(o InstallOpts) (*InstallResult, error) {
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	keyPEM, err := os.ReadFile(o.KeyIn)
	if err != nil {
		return nil, fmt.Errorf("read key: %w", err)
	}
	key, err := parseKey(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("key %s: %w", o.KeyIn, err)
	}
	certPEM, err := os.ReadFile(o.CertIn)
	if err != nil {
		return nil, fmt.Errorf("read certificate: %w", err)
	}
	certs, err := parseCerts(certPEM)
	if err != nil || len(certs) == 0 {
		return nil, fmt.Errorf("certificate %s: no certificate found", o.CertIn)
	}
	leaf := certs[0]
	if pub, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(key.Public()) {
		return nil, errors.New("the certificate is for a different key")
	}
	if len(leaf.URIs) != 1 {
		return nil, fmt.Errorf("certificate must have exactly one URI SAN, has %d", len(leaf.URIs))
	}
	uri := leaf.URIs[0].String()
	legacy, err := CheckGateSPIFFE(uri)
	if err != nil {
		return nil, err
	}
	hasClient := false
	for _, u := range leaf.ExtKeyUsage {
		hasClient = hasClient || u == x509.ExtKeyUsageClientAuth
	}
	if !hasClient {
		return nil, errors.New("certificate is not a client-auth certificate")
	}
	roots, inter := x509.NewCertPool(), x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	var chain []*x509.Certificate
	if o.ChainIn != "" {
		b, err := os.ReadFile(o.ChainIn)
		if err != nil {
			return nil, fmt.Errorf("read chain: %w", err)
		}
		if chain, err = parseCerts(b); err != nil {
			return nil, fmt.Errorf("chain %s: %w", o.ChainIn, err)
		}
	}
	switch {
	case o.CAFile != "":
		b, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA: %w", err)
		}
		cas, err := parseCerts(b)
		if err != nil || len(cas) == 0 {
			return nil, fmt.Errorf("CA %s: no certificate found", o.CAFile)
		}
		for _, c := range cas {
			roots.AddCert(c)
		}
		for _, c := range chain {
			inter.AddCert(c)
		}
	case len(chain) > 0:
		for _, c := range chain {
			roots.AddCert(c)
		}
	default:
		return nil, errors.New("need a CA to check the certificate against: set AG_VAULT_CA (--ca) or pass --chain-in")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, CurrentTime: now(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, fmt.Errorf("certificate does not verify: %w", err)
	}

	writeKey := o.KeyOut != "" && !sameFile(o.KeyOut, o.KeyIn)
	var keyTmp string
	if writeKey {
		if keyTmp, err = stage(o.KeyOut, keyPEM, 0o600); err != nil {
			return nil, err
		}
		defer os.Remove(keyTmp)
	}
	certTmp, err := stage(o.CertOut, certPEM, 0o644)
	if err != nil {
		return nil, err
	}
	defer os.Remove(certTmp)
	if writeKey {
		if err := os.Rename(keyTmp, o.KeyOut); err != nil {
			return nil, err
		}
	}
	if err := os.Rename(certTmp, o.CertOut); err != nil {
		return nil, err
	}
	return &InstallResult{SPIFFE: uri, Legacy: legacy, NotAfter: leaf.NotAfter}, nil
}

func sameFile(a, b string) bool {
	ia, err1 := os.Stat(a)
	ib, err2 := os.Stat(b)
	if err1 == nil && err2 == nil {
		return os.SameFile(ia, ib)
	}
	return false
}

func parseKey(b []byte) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("not PEM")
	}
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		if ek, ok := k.(*ecdsa.PrivateKey); ok {
			return ek, nil
		}
		return nil, errors.New("not an ECDSA key")
	}
	return x509.ParseECPrivateKey(blk.Bytes)
}

func parseCerts(b []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return out, nil
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
}
