package x402

import (
	"math"
	"math/big"

	"github.com/ws4charlie/agent-gate/internal/money"
)

// USDC has 6 decimals; Nanos are 1e-9 USD, so 1 atomic unit = 1000 Nanos.
const nanosPerAtomic = 1000

// NanosFromAtomic converts USDC atomic units to Nanos with overflow checked.
func NanosFromAtomic(a *big.Int) (money.Nanos, bool) {
	if a == nil || a.Sign() < 0 || !a.IsInt64() || a.Int64() > math.MaxInt64/nanosPerAtomic {
		return 0, false
	}
	return money.Nanos(a.Int64()) * nanosPerAtomic, true
}

// SaturatingNanosFromAtomic converts a non-negative USDC atomic balance to
// Nanos for display. A balance above what Nanos (int64) holds, about 9.2
// billion USDC, is clamped to the largest Nanos and reported as saturated,
// never wrapped: a wrapped value is negative. balanceOf is a uint256, so such
// a balance is possible on chain. nil or negative: 0, not saturated (callers
// refuse those first).
func SaturatingNanosFromAtomic(a *big.Int) (n money.Nanos, saturated bool) {
	if a == nil || a.Sign() < 0 {
		return 0, false
	}
	if n, ok := NanosFromAtomic(a); ok {
		return n, false
	}
	return money.Nanos(math.MaxInt64), true
}
