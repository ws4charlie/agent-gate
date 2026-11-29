package e2e

import (
	"context"
	"crypto/rand"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// anvil mines only when a transaction arrives, so after an idle spell its
// newest block is old. Gate backdates validAfter by 10 s; an authorization
// signed after more than 10 s of quiet is later than that block, and the
// paid tool's pre-broadcast simulation refused it ("not yet valid") though
// the chain accepts it. This was the e2e flake (F1): the console-api build
// in TestAnvilConsoleAllowReleasesThePayment left the node idle. Settle
// must simulate at the node's time. The idle spell is made with
// evm_increaseTime (the node's clock runs ahead of its newest block): no sleep.
func TestAnvilSettlesAfterAnIdleSpell(t *testing.T) {
	node := dialAnvil(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { // put a shared node back on wall time
		if c, err := node.NewClock(context.Background()); err != nil {
			t.Error(err)
		} else if err := c.Restore(context.Background()); err != nil {
			t.Error(err)
		}
	})
	chain, err := node.NewChain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	token, err := chain.DeployMockUSDC(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payer, _ := crypto.GenerateKey()
	payee, _ := crypto.GenerateKey()
	from, to := crypto.PubkeyToAddress(payer.PublicKey), crypto.PubkeyToAddress(payee.PublicKey)
	if err := chain.Mint(ctx, token, from, big.NewInt(1_000_000)); err != nil {
		t.Fatal(err)
	}

	const idle = 30 // seconds with no block
	if err := node.RPC.CallContext(ctx, nil, "evm_increaseTime", idle); err != nil {
		t.Fatal(err)
	}
	_, headAt, err := node.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := headAt.Unix() + idle // the node's time; its newest block is `idle` seconds older
	var nonce [32]byte
	_, _ = rand.Read(nonce[:])
	a := x402.Auth{From: from, To: to, Value: big.NewInt(10_000), ValidAfter: big.NewInt(now - 10), ValidBefore: big.NewInt(now + 60), Nonce: nonce}
	sig, err := x402.Sign(payer, x402.Digest(x402.Domain{Name: "USDC", Version: "2", ChainID: new(big.Int).SetUint64(node.ChainID), Contract: token}, a))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chain.Settle(ctx, token, a, sig); err != nil {
		t.Fatalf("settle after %ds without a block: %v", idle, err)
	}
	if bal, err := chain.BalanceOf(ctx, token, to); err != nil || bal.Int64() != 10_000 {
		t.Fatalf("payee balance %v, %v", bal, err)
	}
}
