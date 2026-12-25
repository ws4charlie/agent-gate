package x402_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// tagNode is a JSON-RPC node that answers eth_call at `latest` and at one
// numbered block, and the header of `safe`.
type tagNode struct {
	latestUsed, safeUsed bool
	safeTime             int64
	noSafe               string // when set, the JSON answer to a request for the safe block
}

const safeNumber = 1000

func (n *tagNode) dial(t *testing.T) *x402.EthChain {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		word := func(b bool) string {
			if b {
				return `"result":"` + hexutil.Encode(common.LeftPadBytes([]byte{1}, 32)) + `"`
			}
			return `"result":"` + hexutil.Encode(make([]byte, 32)) + `"`
		}
		res := `"error":{"code":-32601,"message":"unexpected"}`
		switch {
		case req.Method == "eth_getBlockByNumber" && string(req.Params[0]) == `"safe"`:
			if res = n.noSafe; res == "" {
				h, _ := json.Marshal(&types.Header{Number: big.NewInt(safeNumber), Time: uint64(n.safeTime), Difficulty: new(big.Int)})
				res = `"result":` + string(h)
			}
		case req.Method == "eth_call" && string(req.Params[1]) == `"latest"`:
			res = word(n.latestUsed)
		case req.Method == "eth_call" && string(req.Params[1]) == `"`+hexutil.EncodeUint64(safeNumber)+`"`:
			res = word(n.safeUsed)
		default:
			t.Errorf("unexpected call %s %s", req.Method, req.Params)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,%s}`, req.ID, res)
	}))
	t.Cleanup(srv.Close)
	cl, err := x402.DialRPC(context.Background(), srv.URL+"/v2/"+"sekretkey0123456789")
	if err != nil {
		t.Fatal(err)
	}
	return &x402.EthChain{Client: cl}
}

// On Base and Base Sepolia the chain itself must have passed validBefore, at
// its safe block, before an unused authorization is released.
func TestAuthLookupReleasesOnlyPastTheSafeBlock(t *testing.T) {
	const validBefore = 1_800_000_000
	const (
		charge = iota
		keep
		release
	)
	past := time.Unix(validBefore, 0).Add(x402.DefaultAuthMargin + time.Second)
	missing := `"error":{"code":-32602,"message":"safe block not found"}`
	for _, tc := range []struct {
		name string
		node tagNode
		now  time.Time
		want int
		err  error
	}{
		{"unused, safe block past validBefore", tagNode{safeTime: validBefore + 1}, past, release, nil},
		{"node behind", tagNode{safeTime: validBefore - 600}, past, keep, x402.ErrWindowOpen},
		{"safe block exactly at validBefore", tagNode{safeTime: validBefore}, past, keep, x402.ErrWindowOpen},
		{"used at latest, not yet at safe", tagNode{latestUsed: true, safeTime: validBefore + 1}, past, charge, nil},
		{"used at latest, safe missing", tagNode{latestUsed: true, noSafe: missing}, past, charge, nil},
		{"latest from a node behind, used at safe", tagNode{safeUsed: true, safeTime: validBefore + 1}, past, charge, nil},
		{"safe not served", tagNode{noSafe: missing}, past, keep, x402.ErrNoSafeBlock},
		{"safe answered with null", tagNode{noSafe: `"result":null`}, past, keep, x402.ErrNoSafeBlock},
		{"wall clock still inside the margin", tagNode{safeTime: validBefore + 1}, time.Unix(validBefore+1, 0), keep, x402.ErrWindowOpen},
	} {
		for _, network := range []string{x402.NetworkBase, x402.NetworkBaseSepolia} {
			t.Run(tc.name+" "+network, func(t *testing.T) {
				chain := tc.node.dial(t)
				var logs bytes.Buffer
				l := &x402.AuthLookup{Chain: chain, Safe: chain, Now: func() time.Time { return tc.now }, Log: slog.New(slog.NewTextHandler(&logs, nil))}
				ref := x402.AuthRef{Value: "10000", ValidBefore: validBefore, Token: common.HexToAddress(x402.USDCBase), Chain: network}
				u, found, err := l.Lookup(context.Background(), x402.Provider, ref.Encode())
				got := keep
				if err == nil {
					got = release
					if found {
						got = charge
					}
				}
				if got != tc.want || !errors.Is(err, tc.err) {
					t.Fatalf("got %d (%v), want %d (%v)", got, err, tc.want, tc.err)
				}
				if got == charge && u.Cost != 10_000_000 {
					t.Errorf("charged %d", u.Cost)
				}
				if logged := strings.Contains(logs.String(), "hold kept"); logged != errors.Is(tc.err, x402.ErrNoSafeBlock) || strings.Contains(logs.String(), "sekretkey") {
					t.Errorf("log: %s", logs.String())
				}
			})
		}
	}
}

// A lookup built without the safe-block reader never releases a public chain's hold.
func TestAuthLookupWithoutSafeReaderKeepsPublicHolds(t *testing.T) {
	const validBefore = 1_800_000_000
	node := &tagNode{}
	l := &x402.AuthLookup{Chain: node.dial(t), Now: func() time.Time { return time.Unix(validBefore, 0).Add(time.Hour) }, Log: slog.New(slog.DiscardHandler)}
	for chain, kept := range map[string]bool{x402.NetworkBase: true, x402.NetworkBaseSepolia: true, x402.NetworkLocal: false, "eip155:31337": false} {
		_, found, err := l.Lookup(context.Background(), x402.Provider, x402.AuthRef{Value: "1", ValidBefore: validBefore, Chain: chain}.Encode())
		if found || errors.Is(err, x402.ErrNoSafeBlock) != kept || (err == nil) == kept {
			t.Errorf("%s: found %v, err %v", chain, found, err)
		}
	}
}
