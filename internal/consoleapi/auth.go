package consoleapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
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
// and cached. A token with a kid not in the cache triggers one refresh (at
// most every minRefresh), so a rotated key is picked up without a restart.
type Verifier struct {
	issuer, audience string
	client           *http.Client
	ttl, minRefresh  time.Duration
	now              func() time.Time

	mu        sync.Mutex
	jwksURI   string
	keys      jose.JSONWebKeySet
	fetchedAt time.Time
}

// NewVerifier needs both issuer and audience: an empty one would skip its check.
func NewVerifier(issuer, audience string, client *http.Client) (*Verifier, error) {
	if issuer == "" || audience == "" {
		return nil, errors.New("console-api: the OIDC issuer and audience are both required")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Verifier{issuer: issuer, audience: audience, client: client,
		ttl: 10 * time.Minute, minRefresh: 30 * time.Second, now: time.Now}, nil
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

// key returns the JWKS key with this kid, refreshing the set when it is
// stale or does not hold the kid (rate-limited).
func (v *Verifier) key(ctx context.Context, kid string) (jose.JSONWebKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.now()
	if ks := v.keys.Key(kid); len(ks) == 1 && now.Sub(v.fetchedAt) < v.ttl {
		return ks[0], nil
	}
	if v.fetchedAt.IsZero() || now.Sub(v.fetchedAt) >= v.minRefresh {
		if err := v.refresh(ctx); err != nil {
			// Keep serving the keys we have; a kid we lack stays unknown.
			if ks := v.keys.Key(kid); len(ks) == 1 {
				return ks[0], nil
			}
			return jose.JSONWebKey{}, fmt.Errorf("console-api: JWKS: %w", err)
		}
	}
	ks := v.keys.Key(kid)
	if len(ks) != 1 {
		return jose.JSONWebKey{}, fmt.Errorf("%w: %s", errUnknownKID, kid)
	}
	return ks[0], nil
}

// Ready says whether the JWKS can be loaded (for /readyz).
func (v *Verifier) Ready(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.keys.Keys) > 0 && v.now().Sub(v.fetchedAt) < v.ttl {
		return nil
	}
	return v.refresh(ctx)
}

func (v *Verifier) refresh(ctx context.Context) error {
	if v.jwksURI == "" {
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
		if !strings.HasPrefix(doc.JWKSURI, "https://") && !isLoopbackHTTP(doc.JWKSURI) {
			return fmt.Errorf("jwks_uri %q is not https", doc.JWKSURI)
		}
		v.jwksURI = doc.JWKSURI
	}
	var set jose.JSONWebKeySet
	if err := v.getJSON(ctx, v.jwksURI, &set); err != nil {
		return err
	}
	// Only public signing keys are kept.
	keep := set.Keys[:0]
	for _, k := range set.Keys {
		if k.KeyID != "" && k.IsPublic() && (k.Use == "" || k.Use == "sig") {
			keep = append(keep, k)
		}
	}
	v.keys, v.fetchedAt = jose.JSONWebKeySet{Keys: keep}, v.now()
	return nil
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
		return fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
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
