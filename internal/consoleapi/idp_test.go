package consoleapi

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const testAudience = "allowra-console-api"

// testIdP is an OIDC issuer for tests: discovery and a JWKS whose keys can be
// rotated. Keys are made at run time and never printed.
type testIdP struct {
	t        testing.TB
	srv      *httptest.Server
	mu       sync.Mutex
	pub      []jose.JSONWebKey
	key      map[string]any // kid -> private key
	jwksHits int
	// Faults, set by a test: jwksMode is "" (serve), "hang" (block until the
	// test ends), "fail" (HTTP 500) or "redirect" (302 to redirectTo);
	// discoveryJWKS overrides the jwks_uri discovery names, and
	// discoveryRedirect answers discovery with a 302.
	jwksMode, redirectTo, discoveryJWKS, discoveryRedirect string
	release                                                chan struct{}
	// rolePrefix is put before every role token() and claims() name, for a
	// server run with Config.RolePrefix.
	rolePrefix string
}

func newIdP(t testing.TB) *testIdP {
	t.Helper()
	return newIdPWith(t, func(s *httptest.Server) { s.Start() })
}

// newIdPWith starts the IdP's server with start (e.g. StartTLS with a
// certificate from a private CA).
func newIdPWith(t testing.TB, start func(*httptest.Server)) *testIdP {
	t.Helper()
	idp := &testIdP{t: t, key: map[string]any{}, release: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		idp.mu.Lock()
		jwks, redir := idp.discoveryJWKS, idp.discoveryRedirect
		idp.mu.Unlock()
		if redir != "" {
			http.Redirect(w, r, redir, http.StatusFound)
			return
		}
		if jwks == "" {
			jwks = idp.srv.URL + "/jwks"
		}
		json.NewEncoder(w).Encode(map[string]string{"issuer": idp.srv.URL, "jwks_uri": jwks})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		idp.mu.Lock()
		idp.jwksHits++
		mode, to := idp.jwksMode, idp.redirectTo
		keys := jose.JSONWebKeySet{Keys: idp.pub}
		idp.mu.Unlock()
		switch mode {
		case "hang":
			select {
			case <-idp.release:
			case <-r.Context().Done():
			}
			return
		case "fail":
			http.Error(w, "down", http.StatusInternalServerError)
			return
		case "redirect":
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		json.NewEncoder(w).Encode(keys)
	})
	idp.srv = httptest.NewUnstartedServer(mux)
	start(idp.srv)
	t.Cleanup(func() { close(idp.release); idp.srv.Close() })
	idp.addRSA("k1")
	return idp
}

func (idp *testIdP) issuer() string { return idp.srv.URL }

func (idp *testIdP) set(f func(*testIdP)) { idp.mu.Lock(); f(idp); idp.mu.Unlock() }

func (idp *testIdP) hits() int { idp.mu.Lock(); defer idp.mu.Unlock(); return idp.jwksHits }

// addRSA makes an RSA key, publishes it with alg RS256 and keeps it to sign.
func (idp *testIdP) addRSA(kid string) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		idp.t.Fatal(err)
	}
	idp.mu.Lock()
	defer idp.mu.Unlock()
	idp.key[kid] = k
	idp.pub = append(idp.pub, jose.JSONWebKey{Key: &k.PublicKey, KeyID: kid, Algorithm: string(jose.RS256), Use: "sig"})
}

// keepOnly removes every published key but kid (a rotation).
func (idp *testIdP) keepOnly(kid string) {
	idp.mu.Lock()
	defer idp.mu.Unlock()
	var keep []jose.JSONWebKey
	for _, k := range idp.pub {
		if k.KeyID == kid {
			keep = append(keep, k)
		}
	}
	idp.pub = keep
}

// claims are a good token's claims for tenant and roles; tweak to break them.
func (idp *testIdP) claims(tenant string, roles ...string) map[string]any {
	now := time.Now()
	c := map[string]any{"iss": idp.issuer(), "aud": testAudience, "sub": "user-" + tenant, "name": "Dana " + tenant,
		"exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(), "nbf": now.Add(-time.Minute).Unix()}
	if tenant != "" {
		c["org"] = tenant
	}
	if roles != nil {
		named := make([]string, len(roles))
		for i, r := range roles {
			named[i] = idp.rolePrefix + r
		}
		c["roles"] = named
	}
	return c
}

func (idp *testIdP) sign(kid string, alg jose.SignatureAlgorithm, claims map[string]any) string {
	idp.t.Helper()
	idp.mu.Lock()
	key := idp.key[kid]
	idp.mu.Unlock()
	if key == nil { // an unpublished key: make one
		k, _ := rsa.GenerateKey(rand.Reader, 2048)
		key = k
	}
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", kid))
	if err != nil {
		idp.t.Fatal(err)
	}
	tok, err := jwt.Signed(s).Claims(claims).Serialize()
	if err != nil {
		idp.t.Fatal(err)
	}
	return tok
}

func (idp *testIdP) token(tenant string, roles ...string) string {
	return idp.sign("k1", jose.RS256, idp.claims(tenant, roles...))
}

// hmacToken is signed with HS256 under the published kid: a key-confusion try.
func (idp *testIdP) hmacToken(claims map[string]any) string {
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: []byte("0123456789abcdef0123456789abcdef")},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		idp.t.Fatal(err)
	}
	tok, _ := jwt.Signed(s).Claims(claims).Serialize()
	return tok
}

// noneToken is an unsigned token (alg none) under the published kid.
func noneToken(claims map[string]any) string {
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	return enc(map[string]string{"alg": "none", "kid": "k1", "typ": "JWT"}) + "." + enc(claims) + "."
}

// ecToken is signed by an EC key published under kid "ec1" (a second key type).
func (idp *testIdP) addEC(kid string) {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	idp.mu.Lock()
	defer idp.mu.Unlock()
	idp.key[kid] = k
	idp.pub = append(idp.pub, jose.JSONWebKey{Key: &k.PublicKey, KeyID: kid, Algorithm: string(jose.ES256), Use: "sig"})
}
