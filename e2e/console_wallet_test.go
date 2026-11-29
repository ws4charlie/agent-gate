package e2e

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
)

// GET /console/v1/wallet on a real anvil node (chain 31337): the balances
// `agentgate console-api` reports are what was minted and set, and the
// overview raises low_balance for Gate's wallet only below its minimum.
func TestConsoleWalletOnAnvil(t *testing.T) {
	node := dialAnvil(t)
	pool := dbtest.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	chain, err := node.NewChain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	token, err := chain.DeployMockUSDC(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A fresh wallet each run, so the balances are exactly what this test set.
	var k *ecdsa.PrivateKey
	if k, err = crypto.GenerateKey(); err != nil {
		t.Fatal(err)
	}
	wallet := crypto.PubkeyToAddress(k.PublicKey)
	if err := chain.Mint(ctx, token, wallet, big.NewInt(750_000)); err != nil { // $0.75: below the $1 default
		t.Fatal(err)
	}
	wei, _ := new(big.Int).SetString("1234500000000000000", 10) // 1.2345 ETH
	if err := node.SetBalance(ctx, wallet, wei); err != nil {
		t.Fatal(err)
	}

	is := newTestIssuer(t)
	api := startConsoleAPI(t, dbURL(pool), is.url, map[string][]string{"acme": {"acme-a1"}},
		"AG_CONSOLE_API_WALLET_NETWORK=anvil", "AG_CONSOLE_API_WALLET_USDC="+token.Hex(),
		"AG_VAULT_WALLET_ADDRESS="+wallet.Hex(), "AG_RPC_URL="+node.URL, "AG_CONSOLE_API_WALLET_TENANTS=acme")
	tok := is.token(t, "acme", "viewer")
	get := func(path string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, api+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	code, body := get("/console/v1/wallet")
	var w struct {
		Address string `json:"address"`
		Network string `json:"network"`
		Asset   string `json:"asset"`
		USDC    struct {
			Nanos int64 `json:"nanos"`
		} `json:"usdc"`
		USDCAtomic string   `json:"usdc_atomic"`
		GasWei     string   `json:"gas_wei"`
		GasETH     string   `json:"gas_eth"`
		Stale      bool     `json:"stale"`
		Low        []string `json:"low"`
	}
	if code != 200 || json.Unmarshal(body, &w) != nil {
		t.Fatalf("wallet: HTTP %d %s", code, body)
	}
	if w.Address != wallet.Hex() || w.Network != "eip155:31337" || w.Asset != "eip155:31337/erc20:"+strings.ToLower(token.Hex()) ||
		w.USDCAtomic != "750000" || w.USDC.Nanos != 750_000_000 || w.GasWei != wei.String() || w.GasETH != "1.2345" || w.Stale || len(w.Low) != 1 {
		t.Fatalf("wallet: %s", body)
	}

	_, body = get("/console/v1/overview")
	var ov struct {
		Alerts []struct{ Kind, Subject, Detail string }
	}
	_ = json.Unmarshal(body, &ov)
	found := false
	for _, a := range ov.Alerts {
		if a.Subject == "Gate wallet" {
			found = a.Kind == "low_balance" && a.Detail == w.Low[0]
		}
	}
	if !found {
		t.Fatalf("overview: no low_balance alert for Gate's wallet matching /wallet's %q: %s", w.Low, body)
	}
}
