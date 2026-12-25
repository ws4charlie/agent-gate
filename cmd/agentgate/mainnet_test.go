package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	ecommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/wallet"
	"github.com/ws4charlie/agent-gate/internal/x402"
)

const (
	testRPCKey  = "sekretkey0123456789"
	testPayTo   = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"
	testGateWal = "0x00000000000000000000000000000000000a11e7"
)

// switchOff is every value of AG_ALLOW_MAINNET that must not allow mainnet.
var switchOff = []string{"", "0", "true", "yes", " 1", "1 "}

// fakeBaseNode answers like a node that reports chain id id and holds a USDC
// with this EIP-712 domain, whose separator is the one of sepName. The URL
// carries a key, as a provider's does. It fails the test on any other call:
// nothing here may send a transaction.
func fakeBaseNode(t *testing.T, id uint64, name, sepName string) string {
	t.Helper()
	usdc := ecommon.HexToAddress(x402.USDCBase)
	str := func(s string) string {
		b := ecommon.LeftPadBytes([]byte{32}, 32)
		b = append(b, ecommon.LeftPadBytes([]byte{byte(len(s))}, 32)...)
		return hexutil.Encode(append(b, ecommon.RightPadBytes([]byte(s), 32)...))
	}
	sel := func(sig string) string { return hexutil.Encode(crypto.Keccak256([]byte(sig))[:4]) }
	sep := x402.Domain{Name: sepName, Version: "2", ChainID: new(big.Int).SetUint64(id), Contract: usdc}.Separator()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var res string
		switch req.Method {
		case "eth_chainId":
			res = "0x" + strconv.FormatUint(id, 16)
		case "eth_getCode":
			res = "0x01"
		case "eth_call":
			var m struct {
				To    ecommon.Address `json:"to"`
				Input string          `json:"input"`
			}
			_ = json.Unmarshal(req.Params[0], &m)
			switch {
			case m.To != usdc:
				t.Errorf("eth_call to %s, want Circle's USDC", m.To)
			case m.Input == sel("name()"):
				res = str(name)
			case m.Input == sel("version()"):
				res = str("2")
			case m.Input == sel("DOMAIN_SEPARATOR()"):
				res = sep.Hex()
			default:
				t.Errorf("unexpected eth_call %s", m.Input)
			}
		default:
			t.Errorf("unexpected RPC method %s", req.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%q}`, req.ID, res)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v2/" + testRPCKey
}

// deadRPC is the URL of a node that is down.
func deadRPC(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL + "/v2/" + testRPCKey
}

func facilitatorEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AG_FACILITATOR_KEY", ecommon.Bytes2Hex(crypto.FromECDSA(mustKey(t)))) // run-time key, holds nothing
}

// basePaidtool runs the paid tool on base. The deadline ends a tool that
// starts where a refusal is expected: it then returns nil and the test fails.
func basePaidtool(ctx context.Context, listen string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return paidtoolCmd(ctx, []string{"--network=base", "--listen=" + listen, "--pay-to=" + testPayTo}, io.Discard)
}

// Without the switch at exactly 1, every entry point refuses base, with
// everything else set up correctly and before the node is asked anything.
func TestMainnetRefusedWithoutSwitch(t *testing.T) {
	ctx := context.Background()
	vaultSignerEnv(t)
	facilitatorEnv(t)
	asked := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked = true }))
	defer srv.Close()
	t.Setenv("AG_RPC_URL", srv.URL)
	f := PaymentsFile{Network: "base", MaxTxUSD: "0.05"}
	path := filepath.Join(t.TempDir(), "payments.json")
	if err := os.WriteFile(path, []byte(`{"network":"base","max_tx_usd":"0.05"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, v := range switchOff {
		t.Setenv(x402.EnvAllowMainnet, v)
		for name, run := range map[string]func() error{
			"payments file": func() error { _, err := readPaymentsFile(path); return err },
			"startPayments": func() error { _, _, err := startPayments(ctx, f); return err },
			"loadPayments":  func() error { _, err := loadPayments(f, x402.BaseChainID); return err },
			"reconciler":    func() error { _, err := paymentsLookup(ctx, f); return err },
			"chain id":      func() error { _, err := chainIDFor("base", x402.BaseChainID); return err },
			"paid tool":     func() error { return basePaidtool(ctx, "127.0.0.1:0") },
			"console API":   func() error { _, err := walletConfig("base", "", "", "", ""); return err },
		} {
			if err := run(); err == nil || !strings.Contains(err.Error(), x402.EnvAllowMainnet) {
				t.Errorf("switch %q, %s: err = %v, want a refusal naming %s", v, name, err, x402.EnvAllowMainnet)
			}
		}
	}
	if asked {
		t.Error("the node was called with the switch off")
	}
}

// With the switch, the gateway starts on base through QuorumVault, and only
// when the node reports 8453.
func TestMainnetGatewayStart(t *testing.T) {
	ctx := context.Background()
	vaultSignerEnv(t)
	t.Setenv(x402.EnvAllowMainnet, "1")
	f := PaymentsFile{Network: "base", MaxTxUSD: "0.05"}

	t.Setenv("AG_RPC_URL", fakeBaseNode(t, x402.BaseChainID, "USD Coin", "USD Coin"))
	pay, pl, err := startPayments(ctx, f)
	if err != nil || pl == nil {
		t.Fatalf("base at 8453: %v", err)
	}
	v, ok := pay.Wallet.(*wallet.VaultSigner)
	if !ok || v.Network() != x402.NetworkBase || v.MaxTx() != x402.MainnetMaxTx {
		t.Fatalf("signer %#v", pay.Wallet)
	}
	for _, id := range []uint64{84532, 31337, 1, 1337} {
		t.Setenv("AG_RPC_URL", fakeBaseNode(t, id, "USD Coin", "USD Coin"))
		if _, _, err := startPayments(ctx, f); err == nil || !strings.Contains(err.Error(), "want 8453") {
			t.Errorf("node at %d: %v", id, err)
		}
		if _, err := chainIDFor("base", id); err == nil {
			t.Errorf("chainIDFor accepted %d", id)
		}
	}
	t.Setenv("AG_RPC_URL", "")
	if _, _, err := startPayments(ctx, f); err == nil || !strings.Contains(err.Error(), "AG_RPC_URL") {
		t.Errorf("no RPC URL: %v", err)
	}
	t.Setenv(EnvVaultWalletAddress, "")
	if _, err := loadPayments(f, 0); err == nil || !strings.Contains(err.Error(), EnvVaultWalletAddress) {
		t.Errorf("base without the Vault settings: %v", err)
	}
}

// base needs its own cap, above 0 and at most $0.05, in the file and in the
// signer's setup. Other networks keep the $1 default and any cap.
func TestMainnetCapRequired(t *testing.T) {
	vaultSignerEnv(t)
	t.Setenv(x402.EnvAllowMainnet, "1")
	read := func(network, max string) error {
		p := filepath.Join(t.TempDir(), "p.json")
		b, _ := json.Marshal(map[string]string{"network": network, "max_tx_usd": max})
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := readPaymentsFile(p)
		return err
	}
	for max, ok := range map[string]bool{"0.05": true, "0.01": true, "": false, "0": false, "0.050000001": false, "0.06": false, "1": false, "-0.01": false, "5e-2": false} {
		if err := read("base", max); (err == nil) != ok || (!ok && !strings.Contains(err.Error(), "max_tx_usd")) {
			t.Errorf("file, cap %q: %v", max, err)
		}
		if _, err := loadPayments(PaymentsFile{Network: "base", MaxTxUSD: max}, 0); (err == nil) != ok {
			t.Errorf("signer, cap %q: %v", max, err)
		}
	}
	for _, max := range []string{"", "0.5", "1"} {
		if err := read("base-sepolia", max); err != nil {
			t.Errorf("base-sepolia, cap %q: %v", max, err)
		}
	}
}

// The switch changes nothing on the other networks: same chain, same signer
// kind, same cap.
func TestSwitchChangesNoOtherNetwork(t *testing.T) {
	vaultSignerEnv(t)
	for _, sw := range []string{"", "1"} {
		t.Setenv(x402.EnvAllowMainnet, sw)
		for _, c := range []struct {
			network  string
			reported uint64
			want     string
		}{{"sim", 0, "eip155:1337"}, {"anvil", 31337, "eip155:31337"}, {"base-sepolia", 0, "eip155:84532"}} {
			pay, err := loadPayments(PaymentsFile{Network: c.network}, c.reported)
			if err != nil {
				t.Fatalf("switch %q, %s: %v", sw, c.network, err)
			}
			w := pay.Wallet.(interface{ MaxTx() money.Nanos })
			if _, vault := pay.Wallet.(*wallet.VaultSigner); vault != (c.network != "sim") || pay.Wallet.Network() != c.want || w.MaxTx() != wallet.DefaultMaxTx {
				t.Errorf("switch %q, %s: signer %v on %s, cap %s", sw, c.network, pay.Wallet, pay.Wallet.Network(), w.MaxTx())
			}
		}
	}
}

// The RPC URL carries a key: no start-up failure prints it, on base or on
// base-sepolia, in the gateway or in the paid tool.
func TestRPCFailureHidesURL(t *testing.T) {
	ctx := context.Background()
	vaultSignerEnv(t)
	facilitatorEnv(t)
	t.Setenv(x402.EnvAllowMainnet, "1")
	errPage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such key: "+strings.TrimPrefix(r.URL.Path, "/v2/"), http.StatusUnauthorized)
	}))
	defer errPage.Close()
	for _, u := range []string{deadRPC(t), errPage.URL + "/v2/" + testRPCKey, "https://rpc.example/%zz" + testRPCKey} {
		t.Setenv("AG_RPC_URL", u)
		for _, network := range []string{"base", "base-sepolia"} {
			f := PaymentsFile{Network: network, MaxTxUSD: "0.05"}
			_, _, gw := startPayments(ctx, f)
			_, rec := paymentsLookup(ctx, f)
			tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			tool := paidtoolCmd(tctx, []string{"--network=" + network, "--listen=127.0.0.1:0", "--pay-to=" + testPayTo}, io.Discard)
			cancel()
			for who, err := range map[string]error{"gateway": gw, "reconciler": rec, "paid tool": tool} {
				if err == nil {
					t.Errorf("%s on %s with %s: no error", who, network, u)
				} else if strings.Contains(err.Error(), testRPCKey) || strings.Contains(err.Error(), "127.0.0.1") {
					t.Errorf("%s on %s prints the URL: %v", who, network, err)
				}
			}
		}
	}
}

// The paid tool on base refuses a wrong chain, a USDC whose separator is not
// the one its name and version give, and Gate's own wallet as payee.
func TestPaidtoolMainnetRefusals(t *testing.T) {
	ctx := context.Background()
	facilitatorEnv(t)
	t.Setenv(x402.EnvAllowMainnet, "1")
	t.Setenv(EnvVaultWalletAddress, "")
	good := fakeBaseNode(t, x402.BaseChainID, "USD Coin", "USD Coin")
	for _, c := range []struct{ name, rpc, vaultWallet, want string }{
		{"wrong chain", fakeBaseNode(t, x402.BaseSepoliaChainID, "USD Coin", "USD Coin"), "", "want 8453"},
		{"separator of another name", fakeBaseNode(t, x402.BaseChainID, "USDC", "USD Coin"), "", "DOMAIN_SEPARATOR() does not match"},
		{"no RPC URL", "", "", "AG_RPC_URL"},
		{"pays Gate's own wallet", good, strings.ToLower(testPayTo), "wallet Gate pays from"},
		{"unreadable Gate wallet", good, "0x12", EnvVaultWalletAddress},
	} {
		t.Setenv("AG_RPC_URL", c.rpc)
		t.Setenv(EnvVaultWalletAddress, c.vaultWallet)
		if err := basePaidtool(ctx, "127.0.0.1:0"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	t.Setenv("AG_FACILITATOR_KEY", "")
	t.Setenv(EnvVaultWalletAddress, "")
	t.Setenv("AG_RPC_URL", good)
	if err := basePaidtool(ctx, "127.0.0.1:0"); err == nil || !strings.Contains(err.Error(), "AG_FACILITATOR_KEY") {
		t.Errorf("no facilitator key: %v", err)
	}
}

// On base the 402 carries the name and version read from the contract, with
// Circle's mainnet USDC and chain 8453; the $0.50 tool is not offered.
func TestPaidtoolMainnetOffer(t *testing.T) {
	facilitatorEnv(t)
	t.Setenv(x402.EnvAllowMainnet, "1")
	t.Setenv(EnvVaultWalletAddress, testGateWal)
	t.Setenv("AG_RPC_URL", fakeBaseNode(t, x402.BaseChainID, "USD Coin", "USD Coin"))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	done := make(chan error, 1)
	go func() { done <- basePaidtool(ctx, addr) }()
	defer func() { stop(); <-done }()
	for up := false; !up; {
		if r, err := http.Get("http://" + addr + "/healthz"); err == nil {
			r.Body.Close()
			up = true
			continue
		}
		select {
		case err := <-done:
			done <- err
			t.Fatalf("the paid tool stopped: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	for _, path := range []string{"/echo", "/mcp/echo"} {
		ch, _, err := x402.Fetcher{}.Probe(ctx, http.MethodPost, "http://"+addr+path, []byte(`{}`))
		if err != nil || ch == nil {
			t.Fatalf("%s: challenge %v, %v", path, ch, err)
		}
		r, err := ch.Pick(x402.NetworkBase)
		if err != nil || r.Asset != x402.USDCBase || r.Extra.Name != "USD Coin" || r.Extra.Version != "2" || r.Amount != "10000" || r.PayTo != testPayTo {
			t.Errorf("%s: requirements %+v, %v", path, r, err)
		}
	}
	for _, path := range []string{"/premium", "/mcp/premium"} {
		resp, err := http.Post("http://"+addr+path, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s ($0.50) on base: HTTP %d, want 404", path, resp.StatusCode)
		}
	}
}

// The console API on base: Circle's mainnet USDC, and no other token.
func TestConsoleAPIWalletMainnet(t *testing.T) {
	t.Setenv(x402.EnvAllowMainnet, "1")
	t.Setenv(EnvVaultWalletAddress, testGateWal)
	t.Setenv("AG_RPC_URL", "http://127.0.0.1:1")
	c, err := walletConfig("base", "", "", "", "")
	if err != nil || c.ChainID != x402.BaseChainID || !c.AllowMainnet || c.USDC != ecommon.HexToAddress(x402.USDCBase) {
		t.Fatalf("base: %+v %v", c, err)
	}
	if _, err := walletConfig("base", x402.USDCBaseSepolia, "", "", ""); err == nil || !strings.Contains(err.Error(), "Circle's USDC") {
		t.Errorf("another token: %v", err)
	}
	if c, err := walletConfig("base-sepolia", "", "", "", ""); err != nil || c.AllowMainnet || c.ChainID != x402.BaseSepoliaChainID {
		t.Errorf("base-sepolia with the switch on: %+v %v", c, err)
	}
	if walletUSDC("", "base") != x402.USDCBase || explorerOn["base"] != "https://basescan.org" {
		t.Error("the local console's base entries are wrong")
	}
}
