package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// The chain each network signs on. anvil takes the id its node reports, and
// only 31337 (84532 is Base Sepolia's and refused); base-sepolia is 84532 and
// nothing else; sim is 1337.
func TestChainIDFor(t *testing.T) {
	for _, c := range []struct {
		network  string
		reported uint64
		want     uint64 // 0: refused
	}{
		{"anvil", 31337, 31337},
		{"anvil", 84532, 0}, // Base Sepolia's id: never on a local node
		{"anvil", 1, 0},
		{"anvil", 1337, 0},
		{"anvil", 8453, 0},
		{"anvil", 11155111, 0},
		{"anvil", 0, 0},
		{"anvil", 31338, 0},
		{"base-sepolia", 0, 84532}, // no node asked here: the reconciler's RPC check covers it
		{"base-sepolia", 84532, 84532},
		{"base-sepolia", 31337, 0},
		{"base-sepolia", 1, 0},
		{"sim", 0, 1337},
		{"base", 84532, 0},
	} {
		got, err := chainIDFor(c.network, c.reported)
		if c.want == 0 {
			if err == nil {
				t.Errorf("%s at %d: accepted as %d", c.network, c.reported, got)
			} else if c.network == "anvil" && !strings.Contains(err.Error(), "--chain-id 31337") {
				t.Errorf("%s at %d: %v does not say to start anvil with --chain-id 31337", c.network, c.reported, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s at %d: got %d, %v; want %d", c.network, c.reported, got, err, c.want)
		}
	}
}

// fakeRPC answers web3_clientVersion with client and eth_chainId with id.
func fakeRPC(t *testing.T, client string, id uint64) string {
	t.Helper()
	return fakeRPCSeq(t, client, id)
}

// fakeRPCSeq answers the n-th eth_chainId with ids[n], then the last one again.
func fakeRPCSeq(t *testing.T, client string, ids ...uint64) string {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var res any
		switch req.Method {
		case "web3_clientVersion":
			res = client
		case "eth_chainId":
			mu.Lock()
			id := ids[min(calls, len(ids)-1)]
			calls++
			mu.Unlock()
			res = "0x" + strconv.FormatUint(id, 16)
		default:
			http.Error(w, "no", http.StatusBadRequest)
			return
		}
		b, _ := json.Marshal(res)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, b)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

// Start-up reads the chain id from the node: anvil at 31337 signs on that id;
// an anvil at any other id (84532 included), or a node that is not anvil, is
// refused before a signer exists. base-sepolia's RPC must report 84532.
func TestStartupChainIDFromNode(t *testing.T) {
	ctx := context.Background()
	for _, id := range []uint64{31337, 84532, 1, 1337, 8453, 11155111} {
		t.Setenv("AG_RPC_URL", fakeRPC(t, "anvil/v1.0.0", id))
		reported, err := anvilChainID(ctx)
		if err == nil {
			_, err = chainIDFor("anvil", reported)
		}
		if ok := id == 31337; ok != (err == nil) || (ok && reported != id) {
			t.Errorf("anvil at %d: reported %d, %v", id, reported, err)
		}
	}
	t.Setenv("AG_RPC_URL", fakeRPC(t, "Geth/v1.14", 31337))
	if _, err := anvilChainID(ctx); err == nil || !strings.Contains(err.Error(), "not anvil") {
		t.Errorf("a node that is not anvil: %v", err)
	}
	for _, id := range []uint64{84532, 31337} {
		t.Setenv("AG_RPC_URL", fakeRPC(t, "Geth/v1.14", id))
		_, got, err := chainReader(ctx, PaymentsFile{Network: "base-sepolia"})
		if err == nil && got != x402.BaseSepoliaChainID {
			t.Errorf("base-sepolia reader reports %d", got)
		}
		if (id == x402.BaseSepoliaChainID) != (err == nil) {
			t.Errorf("base-sepolia RPC at %d: %v", id, err)
		}
	}
}

// The signer and the reconciler's chain reader each ask the node; the gateway
// starts only on anvil at 31337, and only when both got that id. A node that
// moves to 84532 between the two dials is refused by the reader's guard.
func TestStartPaymentsOneChain(t *testing.T) {
	vaultSignerEnv(t)
	ctx := context.Background()
	t.Setenv("AG_RPC_URL", fakeRPCSeq(t, "anvil/v1.0.0", 31337, 31337))
	pay, pl, err := startPayments(ctx, PaymentsFile{Network: "anvil"})
	if err != nil || pl == nil || pay.Wallet.Network() != "eip155:31337" {
		t.Fatalf("anvil at 31337: %v", err)
	}
	for _, ids := range [][]uint64{{84532, 84532}, {31337, 84532}, {84532, 31337}} {
		t.Setenv("AG_RPC_URL", fakeRPCSeq(t, "anvil/v1.0.0", ids...))
		if _, _, err := startPayments(ctx, PaymentsFile{Network: "anvil"}); err == nil || !strings.Contains(err.Error(), "--chain-id 31337") {
			t.Fatalf("signer dial at %d, reader dial at %d: %v", ids[0], ids[1], err)
		}
	}
}
