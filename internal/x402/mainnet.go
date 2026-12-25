package x402

import (
	"fmt"
	"math/big"
	"os"

	"github.com/ws4charlie/agent-gate/internal/money"
)

// NameBase is Base mainnet's name in the settings (payments file, --network,
// chart values): a small, capped pilot, off unless EnvAllowMainnet is "1".
const NameBase = "base"

// EnvAllowMainnet is the one switch for Base mainnet (chain id 8453).
const EnvAllowMainnet = "AG_ALLOW_MAINNET"

// MainnetAllowed is the only place that decides whether Base mainnet may be
// used: the switch is exactly "1". "true", "yes" or " 1" leave it off.
func MainnetAllowed() bool { return os.Getenv(EnvAllowMainnet) == "1" }

// CheckMainnetAllowed is MainnetAllowed as an error for the entry points.
func CheckMainnetAllowed() error {
	if MainnetAllowed() {
		return nil
	}
	return fmt.Errorf("network %s is Base mainnet, real money, and is off: it needs %s set to exactly 1", NameBase, EnvAllowMainnet)
}

// MainnetMaxTx is the most one payment on Base mainnet may be: the largest
// max_tx_usd the gateway accepts there, the Vault signer's ceiling and the
// highest price the paid tool offers.
const MainnetMaxTx = money.Nanos(50_000_000) // $0.05

// overMainnetCap says whether a price in USDC atomic units is above MainnetMaxTx.
func overMainnetCap(amount *big.Int) bool {
	n, ok := NanosFromAtomic(amount)
	return !ok || n > MainnetMaxTx
}
