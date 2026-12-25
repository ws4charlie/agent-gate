package x402_test

import (
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// hexAddress is a 20-byte 0x address, not part of a longer hex string.
var hexAddress = regexp.MustCompile(`\b0x[0-9a-fA-F]{40}\b`)

// badChecksums returns the mixed-case addresses in text that fail their
// EIP-55 checksum. One case throughout carries no checksum and is skipped.
func badChecksums(text string) []string {
	var bad []string
	for _, a := range hexAddress.FindAllString(text, -1) {
		h := a[2:]
		if h != strings.ToLower(h) && h != strings.ToUpper(h) && common.HexToAddress(a).Hex() != a {
			bad = append(bad, a)
		}
	}
	return bad
}

// A mistyped address is money sent nowhere. Every mixed-case address in a
// tracked file passes its EIP-55 checksum (Go tests aside: some write an
// address in odd case on purpose), and the token constants are
// written in checksum form, so they cannot dodge the check. The one-character
// slip that was once in this repo (Base's USDC with D4c7 for D4f7) is caught.
func TestAddressChecksums(t *testing.T) {
	for _, a := range []string{x402.USDCBase, x402.USDCBaseSepolia} {
		if common.HexToAddress(a).Hex() != a {
			t.Errorf("token constant %s is not in EIP-55 checksum form", a)
		}
	}
	old := "0x833589fCD6eDb6E08f4c7C32D4" + "c71b54bdA02913" // in two pieces, so no whole wrong address is in the repo
	if len(badChecksums(`x = "`+old+`"`)) != 1 {
		t.Fatalf("the guard misses the old wrong address %s", old)
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	n := 0
	for _, f := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue // deleted in the working tree, or a link to a directory
		}
		n += len(hexAddress.FindAll(b, -1))
		for _, a := range badChecksums(string(b)) {
			t.Errorf("%s: address %s fails its EIP-55 checksum", f, a)
		}
	}
	if n < 20 {
		t.Errorf("only %d addresses found in the repository; the scan no longer works", n)
	}
}

// The EIP-712 domain of USDC on Base, as its contract reported it on
// 2026-12-25 (name "USD Coin", version "2", DOMAIN_SEPARATOR below).
func TestBaseUSDCDomain(t *testing.T) {
	d := x402.Domain{Name: "USD Coin", Version: "2", ChainID: big.NewInt(x402.BaseChainID), Contract: common.HexToAddress(x402.USDCBase)}
	if got := d.Separator().Hex(); got != "0x02fa7265e7c5d81118673727957699e4d68f74cd74b7db77da710fe8a2c7834f" {
		t.Fatalf("separator %s", got)
	}
}
