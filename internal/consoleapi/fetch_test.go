package consoleapi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIssuerMustBeHTTPS(t *testing.T) {
	for _, c := range []struct {
		issuer string
		ok     bool
	}{
		{"https://login.example.com/realms/acme", true},
		{"http://127.0.0.1:8080/realms/dev", true},
		{"http://localhost:8080/realms/dev", true},
		{"http://login.example.com/realms/acme", false},
		{"http://localhost.evil.example.com/realms/acme", false},
		{"ftp://login.example.com", false},
		{"https://user:pw@login.example.com", false},
		{"https://login.example.com/?x=1", false},
		{"login.example.com", false},
	} {
		_, err := NewVerifier(c.issuer, testAudience, nil)
		if (err == nil) != c.ok {
			t.Errorf("issuer %s: err %v, want ok=%v", c.issuer, err, c.ok)
		}
	}
}

func TestJWKSURIMustBeOnTheIssuersHost(t *testing.T) {
	v, err := NewVerifier("https://login.example.com/realms/acme", testAudience, nil, "keys.example.net")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		uri string
		ok  bool
	}{
		{"https://login.example.com/realms/acme/protocol/openid-connect/certs", true},
		{"https://keys.example.net/jwks", true}, // explicitly allowed
		{"http://login.example.com/realms/acme/certs", false},
		{"https://evil.example.com/jwks", false},
		{"https://login.example.com.evil.example.com/jwks", false},
		{"https://user@login.example.com/jwks", false},
		{"/relative", false},
	} {
		if err := v.checkJWKSURI(c.uri); (err == nil) != c.ok {
			t.Errorf("jwks_uri %s: err %v, want ok=%v", c.uri, err, c.ok)
		}
	}
	// A loopback http issuer: its own host only, not another loopback name.
	idp := newIdP(t)
	idp.set(func(i *testIdP) { i.discoveryJWKS = strings.Replace(i.srv.URL, "127.0.0.1", "localhost", 1) + "/jwks" })
	lv := newTestVerifier(t, idp)
	if _, err := lv.Verify(context.Background(), idp.token("acme")); !errors.Is(err, errUnknownKID) || !strings.Contains(lv.lastErr.Error(), "jwks_uri") {
		t.Fatalf("jwks_uri on another host: %v (last fetch: %v)", err, lv.lastErr)
	}
}

// No redirect is followed: not from discovery, not from the JWKS URL.
func TestNoRedirects(t *testing.T) {
	ctx := context.Background()
	for _, which := range []string{"discovery", "jwks"} {
		idp := newIdP(t)
		other := newIdP(t) // a server that would serve keys if the redirect were followed
		if which == "discovery" {
			idp.set(func(i *testIdP) { i.discoveryRedirect = other.srv.URL + "/.well-known/openid-configuration" })
		} else {
			idp.set(func(i *testIdP) { i.jwksMode, i.redirectTo = "redirect", other.srv.URL+"/jwks" })
		}
		v := newTestVerifier(t, idp)
		if _, err := v.Verify(ctx, idp.token("acme")); err == nil {
			t.Errorf("%s redirect: token accepted", which)
		}
		if v.lastErr == nil || !strings.Contains(v.lastErr.Error(), "HTTP 302") {
			t.Errorf("%s redirect: last fetch error %v, want HTTP 302", which, v.lastErr)
		}
		if other.hits() != 0 {
			t.Errorf("%s redirect: the redirect target was fetched", which)
		}
	}
}

// A hanging IdP does not stall a token whose key is cached, nor /readyz; an
// unknown kid waits at most the fetch deadline.
// tokenAt is a good acme token for clock now (kid k1 unless given).
func tokenAt(idp *testIdP, now time.Time, kid string) string {
	c := idp.claims("acme")
	c["iat"], c["nbf"], c["exp"] = now.Unix(), now.Add(-time.Minute).Unix(), now.Add(time.Hour).Unix()
	return idp.sign(kid, "RS256", c)
}

func TestHangingIdPDoesNotStallRequests(t *testing.T) {
	idp := newIdP(t)
	v := newTestVerifier(t, idp)
	// Longer than the 1 s budget below, so a request that waited for the
	// hanging refresh would be caught.
	v.fetchTimeout = 2 * time.Second
	now := time.Now()
	v.now = func() time.Time { return now }
	ctx := context.Background()
	if _, err := v.Verify(ctx, idp.token("acme")); err != nil {
		t.Fatal(err)
	}
	idp.set(func(i *testIdP) { i.jwksMode = "hang" })
	now = now.Add(11 * time.Minute) // past ttl: the set is stale, a refresh starts and hangs

	for i := 0; i < 3; i++ {
		start := time.Now()
		if _, err := v.Verify(ctx, tokenAt(idp, now, "k1")); err != nil {
			t.Fatalf("cached kid while the IdP hangs: %v", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("cached kid took %v while the IdP hangs", d)
		}
	}
	start := time.Now()
	if err := v.Ready(); err != nil || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("Ready while the IdP hangs: %v after %v", err, time.Since(start))
	}
	// A fresh verifier with no keys yet: Ready says so at once, never waits.
	cold := newTestVerifier(t, idp)
	start = time.Now()
	if err := cold.Ready(); err == nil || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("Ready with no keys while the IdP hangs: %v after %v", err, time.Since(start))
	}
	now = now.Add(time.Minute)
	start = time.Now()
	if _, err := v.Verify(ctx, tokenAt(idp, now, "k9")); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("unknown kid while the IdP hangs: %v after %v", err, time.Since(start))
	}
}

// After a failed fetch the next one waits minRefresh: unknown kids do not hammer a down IdP.
func TestBackoffAfterFailure(t *testing.T) {
	idp := newIdP(t)
	v := newTestVerifier(t, idp)
	now := time.Now()
	v.now = func() time.Time { return now }
	ctx := context.Background()
	if _, err := v.Verify(ctx, idp.token("acme")); err != nil {
		t.Fatal(err)
	}
	idp.set(func(i *testIdP) { i.jwksMode = "fail" })
	now = now.Add(time.Minute)
	base := idp.hits()
	for i := 0; i < 5; i++ {
		v.Verify(ctx, idp.sign("k9", "RS256", idp.claims("acme")))
	}
	if got := idp.hits() - base; got != 1 {
		t.Fatalf("%d JWKS fetches for 5 unknown kids after a failure, want 1", got)
	}
	// The cached k1 keeps working while the IdP is down.
	if _, err := v.Verify(ctx, idp.token("acme")); err != nil {
		t.Fatalf("cached kid while the IdP is down: %v", err)
	}
	now = now.Add(31 * time.Second)
	v.Verify(ctx, idp.sign("k9", "RS256", idp.claims("acme")))
	if got := idp.hits() - base; got != 2 {
		t.Fatalf("after the backoff: %d fetches, want 2", got)
	}
}
