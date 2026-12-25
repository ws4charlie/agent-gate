package x402_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// The switch is exactly "1".
func TestMainnetAllowedIsExactlyOne(t *testing.T) {
	for v, want := range map[string]bool{"1": true, "": false, "0": false, "true": false, "yes": false, " 1": false, "1 ": false, "01": false, "on": false} {
		t.Setenv(x402.EnvAllowMainnet, v)
		if got := x402.MainnetAllowed(); got != want {
			t.Errorf("%q: allowed = %v", v, got)
		}
		if err := x402.CheckMainnetAllowed(); (err == nil) != want {
			t.Errorf("%q: err = %v", v, err)
		}
	}
}

// On Base mainnet a tool above $0.05 is not offered; at $0.05 it is. The same
// tool on any other network keeps its price.
func TestProtectCapsPriceOnMainnetOnly(t *testing.T) {
	for _, c := range []struct {
		network string
		atomic  int64
		want    int
	}{
		{x402.NetworkBase, 10_000, http.StatusPaymentRequired},
		{x402.NetworkBase, 50_000, http.StatusPaymentRequired},
		{x402.NetworkBase, 50_001, http.StatusNotFound},
		{x402.NetworkBase, 500_000, http.StatusNotFound},
		{x402.NetworkBaseSepolia, 500_000, http.StatusPaymentRequired},
		{"eip155:31337", 500_000, http.StatusPaymentRequired},
		{x402.NetworkLocal, 500_000, http.StatusPaymentRequired},
	} {
		v := x402.NewVerifier(x402.Config{Network: c.network})
		rec := httptest.NewRecorder()
		v.Protect(big.NewInt(c.atomic), "", http.NotFoundHandler()).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/x", nil))
		if rec.Code != c.want || (c.want == http.StatusNotFound && rec.Header().Get(x402.HeaderRequired) != "") {
			t.Errorf("%s at %d: HTTP %d, want %d", c.network, c.atomic, rec.Code, c.want)
		}
	}
}

const rpcKey = "sekretkey0123456789"

// No error of a DialRPC client prints the key in the URL: not a node that is
// down, not one that answers with an error page or a JSON-RPC error quoting it.
func TestDialRPCErrorsHideURL(t *testing.T) {
	ctx := context.Background()
	quote := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprint(w, strings.ReplaceAll(body, "ID", string(req.ID)))
		}
	}
	for name, h := range map[string]http.HandlerFunc{
		"down":       nil,
		"error page": quote(http.StatusUnauthorized, `{"error":"key `+rpcKey+` is disabled"}`),
		"rpc error":  quote(http.StatusOK, `{"jsonrpc":"2.0","id":ID,"error":{"code":-32000,"message":"app `+rpcKey+` over its limit"}}`),
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:1"+r.URL.Path, 307)
		},
		"broken json": quote(http.StatusOK, "nope"),
	} {
		srv := httptest.NewServer(h)
		if h == nil {
			srv.Close()
		} else {
			defer srv.Close()
		}
		cl, err := x402.DialRPC(ctx, srv.URL+"/v2/"+rpcKey)
		if err != nil {
			t.Fatal(err)
		}
		chain := &x402.EthChain{Client: cl}
		_, e1 := chain.ChainID(ctx)
		_, e2 := chain.AuthorizationUsed(ctx, common.Address{}, common.Address{}, [32]byte{})
		_, e3 := chain.TokenDomain(ctx, common.HexToAddress(x402.USDCBase))
		_, e4 := cl.TransactionReceipt(ctx, common.Hash{})
		for i, err := range []error{e1, e2, e3, e4} {
			if err == nil {
				t.Errorf("%s, call %d: no error", name, i+1)
			} else if s := fmt.Sprintf("%v %+v", err, err); strings.Contains(s, rpcKey) || strings.Contains(s, strings.TrimPrefix(srv.URL, "http://")) {
				t.Errorf("%s, call %d prints the URL: %s", name, i+1, s)
			}
		}
	}
	for _, raw := range []string{"https://rpc.example/v2/" + rpcKey + "\x7f", "https://rpc.example:" + rpcKey, "https://rpc.example/%zz" + rpcKey, "nope://rpc.example/" + rpcKey} {
		if _, err := x402.DialRPC(ctx, raw); err == nil || strings.Contains(err.Error(), rpcKey) {
			t.Errorf("dial %q: %v", raw, err)
		}
	}
}

// Hiding the URL keeps the error's identity: the receipt poll relies on NotFound.
func TestDialRPCKeepsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":null}`, req.ID)
	}))
	defer srv.Close()
	cl, err := x402.DialRPC(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.TransactionReceipt(context.Background(), common.Hash{1}); !errors.Is(err, ethereum.NotFound) {
		t.Fatalf("err = %v, want NotFound", err)
	}
}
