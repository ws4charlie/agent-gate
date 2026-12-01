package console

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
)

// G5 fix1: the legacy wallet tile agrees with /console/v1/wallet: a balance
// past what Nanos holds is clamped and flagged, never refused or wrapped.
func TestLegacyWalletBalanceSaturates(t *testing.T) {
	maxAtomic := big.NewInt(math.MaxInt64 / 1000)
	uint256Max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	for _, c := range []struct {
		name string
		bal  *big.Int
		want string
		sat  bool
	}{
		{"zero", big.NewInt(0), "0", false},
		{"max exact", maxAtomic, "9223372036.854775", false},
		{"one over", new(big.Int).Add(maxAtomic, big.NewInt(1)), "9223372036.854775807", true},
		{"2^256-1", uint256Max, "9223372036.854775807", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x%x"}`, c.bal)
			}))
			defer rpc.Close()
			s := &Server{cfg: Config{WalletAddress: "0x00000000000000000000000000000000000a11e7", RPCURL: rpc.URL,
				USDC: "0x5FbDB2315678afecb367f032d93F642f64180aa3"}}
			got, sat, err := s.usdcBalance(context.Background())
			if err != nil || got != c.want || sat != c.sat {
				t.Fatalf("got %q sat %v err %v, want %q sat %v", got, sat, err, c.want, c.sat)
			}
		})
	}
}
