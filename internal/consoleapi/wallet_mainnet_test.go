package consoleapi

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// The wallet reader takes 8453 only with the caller's permission, whatever
// the environment says, and the permission opens no other chain.
func TestWalletConfigMainnetPermission(t *testing.T) {
	t.Setenv(x402.EnvAllowMainnet, "1")
	c := WalletConfig{ChainID: x402.BaseChainID, Address: testWallet, USDC: common.HexToAddress(x402.USDCBase), RPCURL: "http://127.0.0.1:1"}
	if err := c.check(); err == nil || !strings.Contains(err.Error(), x402.EnvAllowMainnet) {
		t.Errorf("8453 without permission: %v", err)
	}
	c.AllowMainnet = true
	if err := c.check(); err != nil {
		t.Errorf("8453 with permission: %v", err)
	}
	c.ChainID = 1
	if err := c.check(); err == nil {
		t.Error("chain 1 accepted")
	}
}
