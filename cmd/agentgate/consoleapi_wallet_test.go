package main

import (
	"strings"
	"testing"
	"time"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/x402"
)

func TestConsoleAPIWalletConfig(t *testing.T) {
	const addr, tok = "0x00000000000000000000000000000000000a11e7", "0x5FbDB2315678afecb367f032d93F642f64180aa3"
	t.Setenv(EnvVaultWalletAddress, addr)
	t.Setenv("AG_RPC_URL", "http://127.0.0.1:8545")

	if c, err := walletConfig("", "", "", "", ""); c != nil || err != nil {
		t.Fatalf("empty network: %+v %v, want off", c, err)
	}
	c, err := walletConfig("base-sepolia", "", "", "", "")
	if err != nil || c.ChainID != x402.BaseSepoliaChainID || !strings.EqualFold(c.USDC.Hex(), x402.USDCBaseSepolia) ||
		c.MinUSDC != money.Nanos(1e9) || c.MinGasWei != nil || c.TTL != 0 || !strings.EqualFold(c.Address.Hex(), addr) {
		t.Fatalf("base-sepolia defaults: %+v %v", c, err)
	}
	c, err = walletConfig("anvil", tok, "10s", "0", "0.001")
	if err != nil || c.ChainID != x402.AnvilChainID || c.USDC.Hex() != tok || c.TTL != 10*time.Second || c.MinUSDC != 0 || c.MinGasWei.String() != "1000000000000000" {
		t.Fatalf("anvil: %+v %v", c, err)
	}
	for _, bad := range []struct{ network, usdc, ttl, minUSD, minGas, want string }{
		{"sim", "", "", "", "", "want anvil or base-sepolia"},
		{"mainnet", "", "", "", "", "want anvil or base-sepolia"},
		{"anvil", "", "", "", "", "anvil needs the USDC token address"},
		{"base-sepolia", tok, "", "", "", "Circle's USDC"},
		{"anvil", tok, "100ms", "", "", "from 1s to 1h"},
		{"anvil", tok, "", "lots", "", "want a USD amount"},
		{"anvil", tok, "", "", "-1", "ETH amount"},
	} {
		if _, err := walletConfig(bad.network, bad.usdc, bad.ttl, bad.minUSD, bad.minGas); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	t.Setenv("AG_RPC_URL", "")
	if _, err := walletConfig("anvil", tok, "", "", ""); err == nil || !strings.Contains(err.Error(), "AG_RPC_URL") {
		t.Errorf("no RPC URL: %v", err)
	}
	t.Setenv("AG_RPC_URL", "http://127.0.0.1:8545")
	t.Setenv(EnvVaultWalletAddress, "nope")
	if _, err := walletConfig("anvil", tok, "", "", ""); err == nil || !strings.Contains(err.Error(), EnvVaultWalletAddress) {
		t.Errorf("bad address: %v", err)
	}
}

func TestConsoleAPIWalletTenants(t *testing.T) {
	for raw, want := range map[string]string{"": "", "  ": "", "acme": "acme", " acme , platform ": "acme,platform"} {
		got, err := walletTenants(raw)
		if err != nil || strings.Join(got, ",") != want {
			t.Errorf("%q: %v %v, want %q", raw, got, err, want)
		}
	}
	for raw, why := range map[string]string{"acme,": "empty", ",acme": "empty", "acme, ,b": "empty", "acme,acme": "twice", "acme, acme": "twice"} {
		if _, err := walletTenants(raw); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%q: %v, want %q", raw, err, why)
		}
	}
}
