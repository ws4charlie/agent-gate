package gatecred

import (
	"strings"
	"testing"
)

// A credential for Base mainnet is minted only with the caller's permission,
// and the permission itself never appears in the credential.
func TestMintMainnetNeedsPermission(t *testing.T) {
	k := testKey(t, "TEST-ONLY-mainnet-permission", "gate-test-1")
	c := good()
	c.Chain = Base
	if _, err := Mint(k, c); err == nil || !strings.Contains(err.Error(), "field chain") {
		t.Fatalf("without permission: %v", err)
	}
	c.AllowMainnet = true
	s, err := Mint(k, c)
	if err != nil {
		t.Fatal(err)
	}
	if out := string(s.JSON); !strings.Contains(out, `"chain":"eip155:8453"`) || strings.Contains(strings.ToLower(out), "mainnet") {
		t.Fatalf("credential: %s", out)
	}
}
