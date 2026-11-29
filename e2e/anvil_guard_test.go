package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// fakeNode answers web3_clientVersion and eth_chainId with fixed values and
// counts any other method, so a test can prove nothing else was sent.
func fakeNode(t *testing.T, client, chainIDHex string, other *int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		res := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "web3_clientVersion":
			res["result"] = client
		case "eth_chainId":
			res["result"] = chainIDHex
		default:
			*other++
			res["error"] = map[string]any{"code": -32601, "message": "method not found"}
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// The guard that stops a mint or anvil_setBalance reaching a real network. It
// runs without anvil: a stub node stands in.
func TestDialAnvilRefusesWhatIsNotAnvil(t *testing.T) {
	var other int
	if _, err := x402.DialAnvil(context.Background(), fakeNode(t, "Geth/v1.14.0-stable", "0x14a34", &other)); err == nil || !strings.Contains(err.Error(), "not anvil") {
		t.Fatalf("a non-anvil node was accepted: %v", err)
	}
	// Only anvil's own id (31337): any other chain id, Base Sepolia's 84532
	// included, is refused, so a node that calls itself anvil cannot pass for a
	// real network and nothing signed on it is valid on Base Sepolia. The last
	// id does not fit in a uint64 and gets the same message.
	for _, id := range []string{"0x14a34", "0x1", "0x2105", "0x539", "0xaa36a7", "0x0", "0x7a6a", "0x10000000000000000"} {
		if _, err := x402.DialAnvil(context.Background(), fakeNode(t, "anvil/v1.9.0", id, &other)); err == nil || !strings.Contains(err.Error(), "--chain-id 31337") {
			t.Fatalf("anvil at chain id %s was accepted: %v", id, err)
		}
	}
	if other != 0 {
		t.Fatalf("%d calls beyond the two identity checks reached the node", other)
	}
	n, err := x402.DialAnvil(context.Background(), fakeNode(t, "anvil/v1.9.0", "0x7a69", &other))
	if err != nil || n.ChainID != 31337 || n.Network() != "eip155:31337" {
		t.Fatalf("anvil at 0x7a69: %v", err)
	}
	n.Close()
}
