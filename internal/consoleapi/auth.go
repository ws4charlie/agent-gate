package consoleapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/sync/singleflight"
)

// Signature algorithms a token may use: asymmetric only. "none" and every
// HMAC algorithm (HS256/384/512) are refused by the parser itself.
var allowedAlgs = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512, jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512, jose.EdDSA,
}

// Leeway for exp, nbf and iat: small clock skew between the IdP and us.
const leeway = 30 * time.Second

var (
	errNoToken    = errors.New("no bearer token")
	errBadToken   = errors.New("invalid token")
	errUnknownKID = errors.New("token signed with an unknown key")
)

// Verifier checks OIDC access tokens (JWTs) from one issuer for one audience.
// Its keys come from the issuer's JWKS, found through the discovery document
// and cached. A token with a kid not in the cache triggers a refresh (at most
// one every minRefresh, also after a failure), so a rotated key is picked up
// without a restart.
//
// The IdP is reached over https only (http only for a loopback issuer), with
// no redirects followed, and the JWKS must be on the issuer's host or a host
// listed in jwksHosts. A fetch never holds the lock and never blocks a token
// whose key is cached: a stale key is used (up to maxStale) while a refresh
// runs in the background, so a slow or dead IdP does not stall requests.
type Verifier struct {
	issuer, audience string
	issuerHost       string
	loopback         bool            // the issuer is http on loopback (tests, a laptop)
	jwksHosts        map[string]bool // extra hosts the jwks_uri may be on
	client           *http.Client
	ttl, minRefresh  time.Duration
	maxStale         time.Duration
	fetchTimeout     time.Duration
	now              func() time.Time

	mu          sync.Mutex
	jwksURI     string
	keys        jose.JSONWebKeySet
	fetchedAt   time.Time // last successful fetch
	lastAttempt time.Time // last fetch started, successful or not
	lastErr     error
	group       singleflight.Group
}

// IssuerClient is the HTTP client for the IdP (discovery and JWKS) when its
// certificate is signed by a private CA: the system roots plus the PEM
// bundle at caFile. It is for the verifier only; nothing else in the process
// trusts that CA. An empty caFile gives nil (NewVerifier's default client).
// A file that cannot be read, or holds anything but certificates, or none,
// is an error.
func IssuerClient(caFile string) (*http.Client, error) {
	if caFile == "" {
		return nil, nil
	}
	b, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("console-api: issuer CA: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	n := 0
	for rest := b; ; {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			if len(bytes.TrimSpace(rest)) > 0 {
				return nil, fmt.Errorf("console-api: issuer CA %s: data that is not PEM", caFile)
			}
			break
		}
		if blk.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("console-api: issuer CA %s: a %s block, want only certificates", caFile, blk.Type)
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return nil, fmt.Errorf("console-api: issuer CA %s: %w", caFile, err)
		}
		pool.AddCert(c)
		n++
	}
	if n == 0 {
		return nil, fmt.Errorf("console-api: issuer CA %s: no certificate in the file", caFile)
	}
	// A transport of its own: http.DefaultTransport, which every other
	// client uses, keeps the system roots only. If something replaced the
	// default with another RoundTripper, start from Go's own settings.
	var t *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		t = dt.Clone()
	} else {
		t = &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true,
			DialContext:  (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second, ExpectContinueTimeout: time.Second}
	}
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Timeout: 10 * time.Second, Transport: t}, nil
}

// NewVerifier needs both issuer and audience (an empty one would skip its
// check), and an https issuer, or http on loopback. jwksHosts lists hosts
// besides the issuer's that its jwks_uri may name.
func NewVerifier(issuer, audience string, client *http.Client, jwksHosts ...string) (*Verifier, error) {
	if issuer == "" || audience == "" {
		return nil, errors.New("console-api: the OIDC issuer and audience are both required")
	}
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("console-api: the OIDC issuer %q is not a plain URL", issuer)
	}
	loopback := u.Scheme == "http" && isLoopbackHost(u.Hostname())
	if u.Scheme != "https" && !loopback {
		return nil, fmt.Errorf("console-api: the OIDC issuer must be https (http only on loopback): %s", issuer)
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	c := *client
	// Never follow a redirect: a 3xx is an error, so the discovery document and
	// the keys come only from the URLs checked here.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	hosts := map[string]bool{}
	for _, h := range jwksHosts {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			hosts[h] = true
		}
	}
	return &Verifier{issuer: issuer, audience: audience, issuerHost: strings.ToLower(u.Host), loopback: loopback,
		jwksHosts: hosts, client: &c, ttl: 10 * time.Minute, minRefresh: 30 * time.Second,
		maxStale: 24 * time.Hour, fetchTimeout: 10 * time.Second, now: time.Now}, nil
}

func isLoopbackHost(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// Verify checks the signature, issuer, audience, exp/nbf/iat and that the
// token names a subject and an expiry, and returns its claims.
func (v *Verifier) Verify(ctx context.Context, raw string) (map[string]any, error) {
	tok, err := jwt.ParseSigned(raw, allowedAlgs)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadToken, err)
	}
	if len(tok.Headers) != 1 || tok.Headers[0].KeyID == "" {
		return nil, fmt.Errorf("%w: no kid", errBadToken)
	}
	h := tok.Headers[0]
	key, err := v.key(ctx, h.KeyID)
	if err != nil {
		return nil, err
	}
	// The key must be a public key for the algorithm the token names.
	if key.Algorithm != "" && key.Algorithm != h.Algorithm {
		return nil, fmt.Errorf("%w: kid %s is for %s, token says %s", errBadToken, h.KeyID, key.Algorithm, h.Algorithm)
	}
	switch key.Key.(type) {
	case *rsa.PublicKey, *ecdsa.PublicKey, ed25519.PublicKey:
	default:
		return nil, fmt.Errorf("%w: kid %s is not a public signing key", errBadToken, h.KeyID)
	}
	var std jwt.Claims
	claims := map[string]any{}
	if err := tok.Claims(key.Key, &std, &claims); err != nil {
		return nil, fmt.Errorf("%w: %v", errBadToken, err)
	}
	if err := std.ValidateWithLeeway(jwt.Expected{Issuer: v.issuer, AnyAudience: jwt.Audience{v.audience}, Time: v.now()}, leeway); err != nil {
		return nil, fmt.Errorf("%w: %v", errBadToken, err)
	}
	if std.Expiry == nil || std.Subject == "" {
		return nil, fmt.Errorf("%w: exp and sub are required", errBadToken)
	}
	return claims, nil
}

// key returns the JWKS key with this kid. A cached key is returned at once,
// even when the set is stale (up to maxStale); a stale set is refreshed in the
// background. Only an unknown kid waits for a refresh, and only when no fetch
// started within minRefresh (successful or not).
func (v *Verifier) key(ctx context.Context, kid string) (jose.JSONWebKey, error) {
	v.mu.Lock()
	now := v.now()
	k, have := v.cached(kid, now)
	stale := now.Sub(v.fetchedAt) >= v.ttl
	mayFetch := now.Sub(v.lastAttempt) >= v.minRefresh
	v.mu.Unlock()
	if have {
		if stale && mayFetch {
			go v.refresh() // detached: never delays this request
		}
		return k, nil
	}
	if mayFetch {
		ch := v.group.DoChan("jwks", func() (any, error) { return nil, v.fetch() })
		select {
		case <-ch:
		case <-ctx.Done():
			return jose.JSONWebKey{}, ctx.Err()
		}
		v.mu.Lock()
		k, have = v.cached(kid, v.now())
		v.mu.Unlock()
		if have {
			return k, nil
		}
	}
	return jose.JSONWebKey{}, fmt.Errorf("%w: %s", errUnknownKID, kid)
}

// cached is the key with this kid if the set is young enough to trust. Hold v.mu.
func (v *Verifier) cached(kid string, now time.Time) (jose.JSONWebKey, bool) {
	if v.fetchedAt.IsZero() || now.Sub(v.fetchedAt) >= v.maxStale {
		return jose.JSONWebKey{}, false
	}
	ks := v.keys.Key(kid)
	if len(ks) != 1 {
		return jose.JSONWebKey{}, false
	}
	return ks[0], true
}

// Ready says whether keys are loaded (for /readyz). It never waits for the
// IdP: without keys it starts a fetch in the background and says not yet.
func (v *Verifier) Ready() error {
	v.mu.Lock()
	ok := !v.fetchedAt.IsZero() && v.now().Sub(v.fetchedAt) < v.maxStale && len(v.keys.Keys) > 0
	mayFetch := v.now().Sub(v.lastAttempt) >= v.minRefresh
	err := v.lastErr
	v.mu.Unlock()
	if ok {
		return nil
	}
	if mayFetch {
		go v.refresh()
	}
	if err == nil {
		err = errors.New("keys not loaded yet")
	}
	return err
}

// refresh fetches once, shared by every caller (singleflight).
func (v *Verifier) refresh() { v.group.Do("jwks", func() (any, error) { return nil, v.fetch() }) }

// fetch loads discovery (once) and the JWKS. The lock is held only to read
// and store state, never during the HTTP calls; the calls have their own
// deadline, detached from any one request.
func (v *Verifier) fetch() error {
	v.mu.Lock()
	v.lastAttempt = v.now()
	jwksURI := v.jwksURI
	v.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), v.fetchTimeout)
	defer cancel()
	err := func() error {
		if jwksURI == "" {
			var doc struct {
				Issuer  string `json:"issuer"`
				JWKSURI string `json:"jwks_uri"`
			}
			if err := v.getJSON(ctx, strings.TrimSuffix(v.issuer, "/")+"/.well-known/openid-configuration", &doc); err != nil {
				return err
			}
			if doc.Issuer != v.issuer {
				return fmt.Errorf("discovery names issuer %q, want %q", doc.Issuer, v.issuer)
			}
			if err := v.checkJWKSURI(doc.JWKSURI); err != nil {
				return err
			}
			jwksURI = doc.JWKSURI
		}
		var set jose.JSONWebKeySet
		if err := v.getJSON(ctx, jwksURI, &set); err != nil {
			return err
		}
		// Only public signing keys are kept.
		var keep []jose.JSONWebKey
		for _, k := range set.Keys {
			if k.KeyID != "" && k.IsPublic() && (k.Use == "" || k.Use == "sig") {
				keep = append(keep, k)
			}
		}
		v.mu.Lock()
		v.jwksURI, v.keys, v.fetchedAt = jwksURI, jose.JSONWebKeySet{Keys: keep}, v.now()
		v.mu.Unlock()
		return nil
	}()
	v.mu.Lock()
	v.lastErr = err
	v.mu.Unlock()
	return err
}

// checkJWKSURI allows the issuer's own scheme and host, or an https host from jwksHosts.
func (v *Verifier) checkJWKSURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return fmt.Errorf("jwks_uri %q is not a plain URL", raw)
	}
	host := strings.ToLower(u.Host)
	switch {
	case u.Scheme == "https" && (host == v.issuerHost || v.jwksHosts[host] || v.jwksHosts[strings.ToLower(u.Hostname())]):
		return nil
	case v.loopback && u.Scheme == "http" && host == v.issuerHost:
		return nil
	}
	return fmt.Errorf("jwks_uri %q is not https on the issuer's host or an allowed JWKS host", raw)
}

func (v *Verifier) getJSON(ctx context.Context, url string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d (redirects are not followed)", url, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(dst)
}

// isLoopbackHTTP allows http only for a local IdP (tests, a laptop).
func isLoopbackHTTP(u string) bool {
	for _, p := range []string{"http://127.0.0.1:", "http://127.0.0.1/", "http://localhost:", "http://localhost/", "http://[::1]:"} {
		if strings.HasPrefix(u, p) {
			return true
		}
	}
	return false
}

// bearer is the token in "Authorization: Bearer <token>".
func bearer(r *http.Request) (string, error) {
	h := r.Header.Get("Authorization")
	scheme, tok, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(tok) == "" {
		return "", errNoToken
	}
	return strings.TrimSpace(tok), nil
}
