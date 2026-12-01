package consoleapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/ws4charlie/agent-gate/internal/money"
)

var (
	testWallet = common.HexToAddress("0x00000000000000000000000000000000000a11e7")
	testUSDC   = common.HexToAddress("0x5FbDB2315678afecb367f032d93F642f64180aa3")
)

// rpcStub is a JSON-RPC node that answers the reader's batch: eth_chainId,
// eth_getBalance and eth_call balanceOf, for one wallet and token. It counts
// the batches it serves (one per chain read).
type rpcStub struct {
	srv     *httptest.Server
	batches atomic.Int64
	gate    chan struct{} // when set, every batch waits for it to close

	mu      sync.Mutex
	chainID uint64
	usdc    *big.Int // atomic units
	wei     *big.Int
	fail    bool
}

func newRPCStub(t testing.TB, path string) *rpcStub {
	s := &rpcStub{chainID: 31337, usdc: big.NewInt(5_000_000), wei: big.NewInt(2e15)}
	mux := http.NewServeMux()
	mux.HandleFunc(path, s.serve)
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *rpcStub) url() string { return s.srv.URL + "/v2/sekret-provider-key" }

func (s *rpcStub) set(f func(*rpcStub)) { s.mu.Lock(); f(s); s.mu.Unlock() }

func (s *rpcStub) serve(w http.ResponseWriter, r *http.Request) {
	s.batches.Add(1)
	if s.gate != nil {
		<-s.gate
	}
	var reqs []struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params []json.RawMessage
	}
	if err := json.NewDecoder(r.Body).Decode(&reqs); err != nil {
		http.Error(w, "want a batch", 400)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		http.Error(w, "upstream down", http.StatusBadGateway)
		return
	}
	var out []map[string]any
	for _, q := range reqs {
		res := map[string]any{"jsonrpc": "2.0", "id": q.ID}
		switch q.Method {
		case "eth_chainId":
			res["result"] = hexutil.EncodeUint64(s.chainID)
		case "eth_getBalance":
			var a common.Address
			_ = json.Unmarshal(q.Params[0], &a)
			if a != testWallet {
				res["result"] = "0x0"
			} else {
				res["result"] = hexutil.EncodeBig(s.wei)
			}
		case "eth_call":
			var call struct {
				To   common.Address `json:"to"`
				Data hexutil.Bytes  `json:"data"`
			}
			_ = json.Unmarshal(q.Params[0], &call)
			if call.To != testUSDC {
				res["result"] = "0x" // no contract
			} else if !bytes.Equal(call.Data, append(append([]byte{}, balanceOfSelector...), common.LeftPadBytes(testWallet.Bytes(), 32)...)) {
				res["error"] = map[string]any{"code": -32000, "message": "unexpected call data"}
			} else {
				res["result"] = hexutil.Encode(common.LeftPadBytes(s.usdc.Bytes(), 32))
			}
		default:
			res["error"] = map[string]any{"code": -32601, "message": "no method " + q.Method}
		}
		out = append(out, res)
	}
	_ = json.NewEncoder(w).Encode(out)
}

// clock is a settable time.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func testWalletConfig(rpc string) WalletConfig {
	return WalletConfig{ChainID: 31337, Address: testWallet, USDC: testUSDC, RPCURL: rpc,
		MinUSDC: money.Nanos(1e9), MinGasWei: big.NewInt(1e15)}
}

// newTestReader is a reader on the stub, with a settable clock and a log buffer.
func newTestReader(t *testing.T, stub *rpcStub) (*walletReader, *clock, *syncBuffer) {
	t.Helper()
	cfg := testWalletConfig(stub.url())
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	src, err := newRPCChain(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	logs := &syncBuffer{}
	return newWalletReader(cfg, src, c.now, slog.New(slog.NewTextHandler(logs, nil))), c, logs
}

func TestWalletReadsTheChainOverRPC(t *testing.T) {
	stub := newRPCStub(t, "/v2/sekret-provider-key")
	w, _, _ := newTestReader(t, stub)
	snap, stale, err := w.get(context.Background())
	if err != nil || stale {
		t.Fatalf("get: %v, stale %v", err, stale)
	}
	if snap.USDC != money.Nanos(5e9) || snap.USDCAtomic.Int64() != 5_000_000 || snap.Wei.Int64() != 2e15 {
		t.Errorf("snap %+v", snap)
	}
	v := w.view(snap, false)
	if v.Network != "eip155:31337" || v.Asset != "eip155:31337/erc20:0x5fbdb2315678afecb367f032d93f642f64180aa3" ||
		v.USDC.USD != "5" || v.GasETH != "0.002" || v.GasWei != "2000000000000000" || len(v.Low) != 0 || v.Address != testWallet.Hex() {
		t.Errorf("view %+v", v)
	}
	if n := stub.batches.Load(); n != 1 {
		t.Errorf("%d HTTP requests for one read, want 1 batch", n)
	}
}

func TestWalletCacheRespectsTTL(t *testing.T) {
	stub := newRPCStub(t, "/v2/sekret-provider-key")
	w, c, _ := newTestReader(t, stub)
	ctx := context.Background()
	for range 5 {
		if _, _, err := w.get(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := stub.batches.Load(); n != 1 {
		t.Fatalf("5 gets within the TTL: %d chain reads, want 1", n)
	}
	stub.set(func(s *rpcStub) { s.usdc = big.NewInt(7_000_000) })
	c.add(defaultWalletTTL - time.Millisecond)
	if s, _, _ := w.get(ctx); s.USDC != money.Nanos(5e9) || stub.batches.Load() != 1 {
		t.Fatalf("just inside the TTL: %v after %d reads", s.USDC, stub.batches.Load())
	}
	c.add(time.Millisecond)
	if s, _, _ := w.get(ctx); s.USDC != money.Nanos(7e9) || stub.batches.Load() != 2 {
		t.Fatalf("at the TTL: %v after %d reads, want a new read", s.USDC, stub.batches.Load())
	}
}

// N concurrent misses make one chain read (run with -race).
func TestWalletSingleflight(t *testing.T) {
	stub := newRPCStub(t, "/v2/sekret-provider-key")
	stub.gate = make(chan struct{})
	w, _, _ := newTestReader(t, stub)
	const n = 64
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, _, err := w.get(context.Background())
			if err == nil && s.USDC != money.Nanos(5e9) {
				err = errors.New("wrong value")
			}
			errs <- err
		}()
	}
	// Let every caller reach the shared read before the node answers.
	for deadline := time.Now().Add(5 * time.Second); stub.batches.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(stub.gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := stub.batches.Load(); got != 1 {
		t.Fatalf("%d concurrent gets made %d chain reads, want 1", n, got)
	}
}

func TestWalletStaleFallback(t *testing.T) {
	stub := newRPCStub(t, "/v2/sekret-provider-key")
	w, c, logs := newTestReader(t, stub)
	ctx := context.Background()
	first, _, err := w.get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stub.set(func(s *rpcStub) { s.fail = true })
	c.add(defaultWalletTTL)
	s, stale, err := w.get(ctx)
	if err != nil || !stale || s.USDC != first.USDC || !s.AsOf.Equal(first.AsOf) {
		t.Fatalf("after a failed read: %+v stale %v err %v; want the first value, stale", s, stale, err)
	}
	if v := w.view(s, stale); !v.Stale || !v.AsOf.Equal(first.AsOf) {
		t.Errorf("view %+v", v)
	}
	// A failure is retried after failRetry, not on every request.
	reads := stub.batches.Load()
	c.add(failRetry - time.Millisecond)
	w.get(ctx)
	if stub.batches.Load() != reads {
		t.Errorf("retried within failRetry")
	}
	c.add(time.Millisecond)
	stub.set(func(s *rpcStub) { s.fail = false; s.usdc = big.NewInt(9_000_000) })
	if s, stale, _ := w.get(ctx); stale || s.USDC != money.Nanos(9e9) {
		t.Errorf("after recovery: %v stale %v", s.USDC, stale)
	}
	if !strings.Contains(logs.String(), "wallet read failed") {
		t.Errorf("the failure was not logged: %s", logs.String())
	}
}

func TestWalletUnavailableWithNothingCached(t *testing.T) {
	stub := newRPCStub(t, "/v2/sekret-provider-key")
	stub.set(func(s *rpcStub) { s.fail = true })
	w, _, _ := newTestReader(t, stub)
	if _, _, err := w.get(context.Background()); !errors.Is(err, errChainUnavailable) {
		t.Fatalf("err %v, want errChainUnavailable", err)
	}
}

// A node on another chain, or a token address with no contract, is a failed
// read: never another chain's balance shown as Gate's.
func TestWalletRefusesWrongChainAndNoToken(t *testing.T) {
	stub := newRPCStub(t, "/v2/sekret-provider-key")
	stub.set(func(s *rpcStub) { s.chainID = 84532 })
	w, _, logs := newTestReader(t, stub)
	if _, _, err := w.get(context.Background()); !errors.Is(err, errChainUnavailable) {
		t.Fatalf("wrong chain: err %v", err)
	}
	if !strings.Contains(logs.String(), "chain id 84532, want 31337") {
		t.Errorf("log: %s", logs.String())
	}

	stub2 := newRPCStub(t, "/v2/sekret-provider-key")
	cfg := testWalletConfig(stub2.url())
	cfg.USDC = common.HexToAddress("0x00000000000000000000000000000000000000bb")
	_ = cfg.check()
	src, _ := newRPCChain(cfg)
	if _, err := src.read(context.Background()); err == nil || !strings.Contains(err.Error(), "balanceOf") {
		t.Errorf("no token contract: %v", err)
	}
}

// The RPC URL carries a provider key: it is never logged.
func TestWalletNeverLogsTheRPCURL(t *testing.T) {
	stub := newRPCStub(t, "/v2/sekret-provider-key")
	w, _, logs := newTestReader(t, stub)
	stub.srv.Close() // a transport error, which names the URL
	if _, _, err := w.get(context.Background()); err == nil {
		t.Fatal("read succeeded against a closed node")
	}
	out := logs.String()
	if !strings.Contains(out, "wallet read failed") {
		t.Fatalf("nothing logged: %s", out)
	}
	host := strings.TrimPrefix(stub.srv.URL, "http://")
	if strings.Contains(out, "sekret") || strings.Contains(out, host) {
		t.Errorf("the log holds the RPC URL or its host %s: %s", host, out)
	}
	for _, raw := range []string{"https://rpc.example/v2/sekret", "https://rpc.example/?apikey=sekret", "https://sekret.rpc.example:8443/x",
		"https://sekretuser:sekretkey@rpc.example.com/", "https://sekretuser@rpc.example.com/"} {
		u, _ := url.Parse(raw)
		// Messages that name the URL, and its parts on their own (a redacted
		// URL still names the user; some errors quote the key alone).
		msg := `Post "` + raw + `": dial tcp ` + u.Hostname() + `:8443: refused; url ` + u.Redacted()
		if u.User != nil {
			pw, _ := u.User.Password()
			msg += "; user " + u.User.Username() + " key " + pw
		}
		if got := scrubURL(errors.New(msg), raw); strings.Contains(got, "sekret") {
			t.Errorf("scrubURL left the key: %s", got)
		}
	}
}

func TestWalletLowThresholds(t *testing.T) {
	w := &walletReader{cfg: WalletConfig{MinUSDC: money.Nanos(1e9), MinGasWei: big.NewInt(1e15)}}
	gasOK := big.NewInt(1e15)
	for _, c := range []struct {
		usdc money.Nanos
		wei  *big.Int
		want string
	}{
		{money.Nanos(1e9), gasOK, ""},                                      // exactly the minimum: not low
		{money.Nanos(1e9 - 1), gasOK, "USDC $0.999999999, alert below $1"}, // a nanodollar below
		{0, gasOK, "USDC $0, alert below $1"},                              // empty
		{money.Nanos(5e9), big.NewInt(1e15 - 1), "gas 0.000999999999999999 ETH, alert below 0.001 ETH"},
		{0, big.NewInt(0), "USDC $0, alert below $1; gas 0 ETH, alert below 0.001 ETH"},
	} {
		got := strings.Join(w.lowReasons(walletSnap{USDC: c.usdc, Wei: c.wei}), "; ")
		if got != c.want {
			t.Errorf("usdc %d wei %s: %q, want %q", c.usdc, c.wei, got, c.want)
		}
	}
	off := &walletReader{cfg: WalletConfig{}}
	if r := off.lowReasons(walletSnap{Wei: big.NewInt(0)}); len(r) != 0 {
		t.Errorf("thresholds off: %v", r)
	}
}

func TestEther(t *testing.T) {
	for in, want := range map[string]string{"0": "0", "1": "1", "0.001": "0.001", "12.5": "12.5", ".25": "0.25", "0.000000000000000001": "0.000000000000000001"} {
		w, err := ParseEther(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got := ether(w); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	for _, bad := range []string{"x", "-1", "1.0000000000000000001", "1e3", "+1"} {
		if _, err := ParseEther(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestWalletConfigCheck(t *testing.T) {
	good := testWalletConfig("http://127.0.0.1:8545")
	for name, f := range map[string]func(*WalletConfig){
		"chain 1":    func(c *WalletConfig) { c.ChainID = 1 },
		"no address": func(c *WalletConfig) { c.Address = common.Address{} },
		"no usdc":    func(c *WalletConfig) { c.USDC = common.Address{} },
		"no rpc":     func(c *WalletConfig) { c.RPCURL = "" },
		"negative":   func(c *WalletConfig) { c.MinUSDC = -1 },
	} {
		c := good
		f(&c)
		if err := c.check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := good
	if err := c.check(); err != nil || c.TTL != defaultWalletTTL || c.Timeout != defaultWalletTimeout {
		t.Errorf("defaults: %v %+v", err, c)
	}
}

// GET /wallet and the overview agree: the same cached read, the same
// low_balance verdict. Stale and 503 come through the handler.
func TestWalletEndpointAndOverviewAlert(t *testing.T) {
	r := newRig(t)
	c := &clock{t: time.Now().UTC()}
	r.s.now = c.now
	tok := r.idp.token("acme", "viewer")
	walletAlerts := func() []alert {
		t.Helper()
		_, body := r.get("/console/v1/overview", tok)
		var out []alert
		for _, a := range decode[overviewView](t, body).Alerts {
			if a.Subject == "Gate wallet" {
				out = append(out, a)
			}
		}
		return out
	}

	// $5 USDC, 0.002 ETH: above both minimums ($1, 0.001 ETH).
	code, body := r.get("/console/v1/wallet", tok)
	v := decode[walletView](t, body)
	if code != 200 || v.USDC.Nanos != 5e9 || v.GasWei != "2000000000000000" || v.Stale || len(v.Low) != 0 || v.Network != "eip155:31337" {
		t.Fatalf("wallet: HTTP %d %+v", code, v)
	}
	if a := walletAlerts(); len(a) != 0 {
		t.Fatalf("overview alerts a wallet above its minimums: %+v", a)
	}

	// Below $1 after the TTL: both say low, with the same reason.
	r.rpc.set(func(s *rpcStub) { s.usdc = big.NewInt(999_999) })
	c.add(defaultWalletTTL)
	_, body = r.get("/console/v1/wallet", tok)
	v = decode[walletView](t, body)
	a := walletAlerts()
	if len(v.Low) != 1 || len(a) != 1 || a[0].Kind != "low_balance" || a[0].Detail != v.Low[0] || !a[0].At.Equal(v.AsOf) {
		t.Fatalf("low: wallet %+v, overview %+v", v, a)
	}

	// The node fails: the last value, stale, in both.
	r.rpc.set(func(s *rpcStub) { s.fail = true })
	c.add(defaultWalletTTL)
	_, body = r.get("/console/v1/wallet", tok)
	sv := decode[walletView](t, body)
	if !sv.Stale || sv.USDC != v.USDC || !sv.AsOf.Equal(v.AsOf) {
		t.Fatalf("stale: %+v, want %+v marked stale", sv, v)
	}
	if a := walletAlerts(); len(a) != 1 || !strings.Contains(a[0].Detail, "(last read ") {
		t.Fatalf("stale overview alert: %+v", a)
	}
	if strings.Contains(r.log.String(), "sekret") {
		t.Errorf("the server log holds the RPC URL")
	}
}

func TestWalletUnavailableAndNotConfigured(t *testing.T) {
	r := newRig(t)
	r.rpc.set(func(s *rpcStub) { s.fail = true })
	tok := r.idp.token("acme", "viewer")
	code, body := r.get("/console/v1/wallet", tok)
	if e := decode[apiError](t, body); code != 503 || e.Error != "chain_unavailable" {
		t.Fatalf("nothing cached: HTTP %d %s", code, body)
	}
	// The overview must not look healthy while the balance is unknown; an
	// unlisted tenant still sees nothing of the wallet.
	_, body = r.get("/console/v1/overview", tok)
	var unreadable []alert
	for _, a := range decode[overviewView](t, body).Alerts {
		if a.Subject == "Gate wallet" {
			unreadable = append(unreadable, a)
		}
	}
	if len(unreadable) != 1 || unreadable[0].Kind != "low_balance" || unreadable[0].Detail != "balance unreadable" {
		t.Fatalf("overview with no wallet read: %+v", unreadable)
	}
	if _, body := r.get("/console/v1/overview", r.idp.token("globex", "viewer")); strings.Contains(body, "Gate wallet") {
		t.Fatalf("unlisted tenant sees the unreadable alert: %s", body)
	}

	r.s.wallet = nil
	code, body = r.get("/console/v1/wallet", tok)
	if e := decode[apiError](t, body); code != 503 || e.Error != "not_configured" {
		t.Fatalf("not configured: HTTP %d %s", code, body)
	}
}

// Only the platform's tenants (WalletTenants) see Gate's wallet: any other
// tenant gets the unknown-route 404 and no alert, even when it is low; an
// empty list hides it from everyone.
func TestWalletOnlyForPlatformTenants(t *testing.T) {
	r := newRig(t)
	r.rpc.set(func(s *rpcStub) { s.usdc = big.NewInt(1) }) // low for everyone who may see it
	_, unknown := r.get("/console/v1/no-such-route", r.idp.token("globex", "admin"))
	sees := func(tenant string) (int, string, bool) {
		t.Helper()
		tok := r.idp.token(tenant, "admin")
		code, body := r.get("/console/v1/wallet", tok)
		_, ov := r.get("/console/v1/overview", tok)
		return code, body, strings.Contains(ov, "Gate wallet")
	}
	if code, body, alert := sees("acme"); code != 200 || !alert {
		t.Fatalf("listed tenant: HTTP %d, alert %v: %s", code, alert, body)
	}
	for _, role := range []string{"admin", "operator", "approver", "viewer"} {
		code, body := r.get("/console/v1/wallet", r.idp.token("globex", role))
		if code != 404 || body != unknown {
			t.Errorf("unlisted tenant as %s: HTTP %d %q, want the unknown-route 404 %q", role, code, body, unknown)
		}
	}
	if _, _, alert := sees("globex"); alert {
		t.Errorf("unlisted tenant: the overview shows Gate's wallet")
	}
	r.s.cfg.WalletTenants = nil
	for _, tenant := range []string{"acme", "globex"} {
		if code, body, alert := sees(tenant); code != 404 || body != unknown || alert {
			t.Errorf("empty list, %s: HTTP %d, alert %v: %s", tenant, code, alert, body)
		}
	}
}

func TestWalletTenantsMustBeKnown(t *testing.T) {
	ver := &Verifier{}
	for _, list := range [][]string{{"initech"}, {"acme", "acme"}} {
		if _, err := New(Config{Verifier: ver, Tenants: testTenants, WalletTenants: list}, nil, nil); err == nil {
			t.Errorf("WalletTenants %v accepted", list)
		}
	}
	if _, err := New(Config{Verifier: ver, Tenants: testTenants, WalletTenants: []string{"acme", "globex"}}, nil, nil); err != nil {
		t.Error(err)
	}
}

// G5b: a USDC balance above what Nanos holds is clamped and flagged, never
// wrapped (a wrapped value is negative and would raise a false low_balance);
// usdc_atomic stays exact. The gas balance is a decimal string at any size.
func TestWalletHugeBalancesSaturate(t *testing.T) {
	maxAtomic := big.NewInt(math.MaxInt64 / 1000) // the largest balance Nanos holds exactly
	uint256Max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	for _, c := range []struct {
		name      string
		usdc, wei *big.Int
		nanos     int64
		sat       bool
		low       bool
	}{
		{"zero", big.NewInt(0), big.NewInt(0), 0, false, true},
		{"max int64 nanos", maxAtomic, big.NewInt(1e15), maxAtomic.Int64() * 1000, false, false},
		{"one over", new(big.Int).Add(maxAtomic, big.NewInt(1)), big.NewInt(1e15), math.MaxInt64, true, false},
		{"past int64 atomic", new(big.Int).Lsh(big.NewInt(1), 64), big.NewInt(1e15), math.MaxInt64, true, false},
		{"2^256-1 both", uint256Max, uint256Max, math.MaxInt64, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := newRPCStub(t, "/v2/sekret-provider-key")
			stub.set(func(s *rpcStub) { s.usdc, s.wei = c.usdc, c.wei })
			w, _, _ := newTestReader(t, stub)
			snap, stale, err := w.get(context.Background())
			if err != nil || stale {
				t.Fatalf("get: %v, stale %v", err, stale)
			}
			v := w.view(snap, false)
			if v.USDC.Nanos != c.nanos || v.USDC.Nanos < 0 || v.Saturated != c.sat || v.USDCAtomic != c.usdc.String() || v.GasWei != c.wei.String() {
				t.Errorf("view %+v", v)
			}
			if got := len(v.Low) > 0; got != c.low {
				t.Errorf("low %v, want %v: %v", got, c.low, v.Low)
			}
		})
	}
}

// Gas is 18 decimals: the largest uint256 wei still prints exactly.
func TestEtherEighteenDecimals(t *testing.T) {
	uint256Max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	want := "115792089237316195423570985008687907853269984665640564039457.584007913129639935"
	if got := ether(uint256Max); got != want {
		t.Errorf("ether(2^256-1) = %s, want %s", got, want)
	}
	if got := ether(big.NewInt(1)); got != "0.000000000000000001" {
		t.Errorf("ether(1 wei) = %s", got)
	}
	back, err := ParseEther(want)
	if err != nil || back.Cmp(uint256Max) != 0 {
		t.Errorf("round trip: %v %v", back, err)
	}
}
