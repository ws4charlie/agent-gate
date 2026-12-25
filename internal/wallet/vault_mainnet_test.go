package wallet_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/wallet"
	"github.com/ws4charlie/agent-gate/internal/x402"
)

// Base mainnet needs the permission passed to the constructor; the switch in
// the environment alone gives a caller that forgot it nothing. A local key is
// refused there whatever the switch says.
func TestMainnetNeedsExplicitPermission(t *testing.T) {
	t.Setenv(x402.EnvAllowMainnet, "1")
	cfg, _ := vaultCfg(t)
	cfg.ChainID = x402.BaseChainID
	if _, err := wallet.NewVaultSigner(cfg); !errors.Is(err, wallet.ErrRefusedChain) {
		t.Fatalf("without AllowMainnet: %v", err)
	}
	cfg.AllowMainnet = true
	v, err := wallet.NewVaultSigner(cfg)
	if err != nil || v.Network() != x402.NetworkBase {
		t.Fatalf("with AllowMainnet: %v", err)
	}
	// The permission is for 8453 only: it opens no other chain.
	for _, id := range []uint64{0, 1, 10, 137, 8452, 8454, 42161} {
		c := cfg
		c.ChainID = id
		if _, err := wallet.NewVaultSigner(c); !errors.Is(err, wallet.ErrRefusedChain) {
			t.Errorf("chain %d: %v", id, err)
		}
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wallet.New(key, x402.BaseChainID); !errors.Is(err, wallet.ErrRefusedChain) {
		t.Errorf("a local key was accepted on 8453: %v", err)
	}
}

// The signer's own cap on mainnet is $0.05 from the start and cannot be raised.
// The permission changes no other chain's cap.
func TestMainnetCapCannotBeRaised(t *testing.T) {
	cfg, _ := vaultCfg(t)
	cfg.AllowMainnet = true
	for _, c := range []struct {
		chain     uint64
		set, want money.Nanos
	}{
		{x402.BaseChainID, 0, x402.MainnetMaxTx},
		{x402.BaseChainID, 1_000_000_000, x402.MainnetMaxTx},
		{x402.BaseChainID, 20_000_000, 20_000_000},
		{x402.BaseSepoliaChainID, 0, wallet.DefaultMaxTx},
		{x402.BaseSepoliaChainID, 2_000_000_000, 2_000_000_000},
	} {
		cfg.ChainID = c.chain
		v, err := wallet.NewVaultSigner(cfg)
		if err != nil {
			t.Fatal(err)
		}
		v.SetMaxTx(c.set)
		if v.MaxTx() != c.want {
			t.Errorf("chain %d, SetMaxTx(%s): cap %s, want %s", c.chain, c.set, v.MaxTx(), c.want)
		}
	}
}

// On mainnet the signer takes only Circle's USDC, never pays itself, and
// sends Vault the EIP-712 name the 402 carried.
func TestMainnetPayment(t *testing.T) {
	ctx := context.Background()
	cfg, f := vaultCfg(t)
	cfg.ChainID, cfg.AllowMainnet = x402.BaseChainID, true
	v, err := wallet.NewVaultSigner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	good := requirements(60)
	good.Network, good.Asset, good.Extra.Name = x402.NetworkBase, x402.USDCBase, "USD Coin"

	wrongAsset := good
	wrongAsset.Asset = x402.USDCBaseSepolia
	a := allowedOn(t, "h1", x402.NetworkBase)
	if _, err := v.Prepare(ctx, a, "h1", x402.Resource{}, wrongAsset); err == nil || !strings.Contains(err.Error(), "only USDC") || !a.Valid() {
		t.Fatalf("another asset: %v", err)
	}
	self := good
	self.PayTo = cfg.From.Hex()
	d := policy.Evaluate(
		policy.Request{AgentID: "a", Kind: policy.KindPayment, Tool: "t", Payee: self.PayTo, Network: x402.NetworkBase, Amount: 10_000_000, HoldID: "h2"},
		policy.Snapshot{AgentID: "a", Status: policy.StatusActive, Scope: policy.Scope{Tools: []string{"*"}, Payees: []string{self.PayTo}}})
	sa, ok := d.Allowed()
	if !ok {
		t.Fatal(d.Rule)
	}
	if _, err := v.Prepare(ctx, sa, "h2", x402.Resource{}, self); err == nil || !strings.Contains(err.Error(), "paying wallet") {
		t.Fatalf("paying itself: %v", err)
	}

	p, err := v.Prepare(ctx, a, "h1", x402.Resource{}, good)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.SignFor(ctx, p, wallet.Decision{PolicyVersion: "go1", Reason: "allow"}); err != nil {
		t.Fatal(err)
	}
	b := f.Bodies()
	if len(b) != 1 {
		t.Fatalf("%d calls to Vault, want 1", len(b))
	}
	for _, want := range []string{`"chain":"eip155:8453"`, `"domain":{"name":"USD Coin","version":"2","chainId":8453,"verifyingContract":"` + strings.ToLower(x402.USDCBase) + `"}`} {
		if !strings.Contains(string(b[0]), want) {
			t.Errorf("Vault's request lacks %s: %s", want, b[0])
		}
	}
}
