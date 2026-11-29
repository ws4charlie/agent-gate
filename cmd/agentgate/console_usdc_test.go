package main

import (
	"testing"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// The wallet tile reads Circle's USDC only on a network that has it; on anvil
// or sim it shows none unless --usdc names one, never Base Sepolia's address.
func TestWalletUSDC(t *testing.T) {
	for _, c := range []struct{ flag, network, want string }{
		{"", "base-sepolia", x402.USDCBaseSepolia},
		{"", "anvil", ""},
		{"", "sim", ""},
		{"", "", ""},
		{"0x00000000000000000000000000000000000000aa", "anvil", "0x00000000000000000000000000000000000000aa"},
		{"0x00000000000000000000000000000000000000aa", "base-sepolia", "0x00000000000000000000000000000000000000aa"},
	} {
		if got := walletUSDC(c.flag, c.network); got != c.want {
			t.Errorf("walletUSDC(%q, %q) = %q, want %q", c.flag, c.network, got, c.want)
		}
	}
}
