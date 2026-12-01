package consoleapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"golang.org/x/sync/singleflight"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/x402"
)

// WalletConfig is Gate's own wallet (QuorumVault MPC hot shard 1), read from
// the chain for GET /console/v1/wallet and the overview's low_balance alert.
// The wallet is Gate's, not an account's: no Vault endpoint is called.
type WalletConfig struct {
	ChainID uint64         // 84532 (Base Sepolia) or 31337 (a local anvil)
	Address common.Address // the wallet Gate pays from
	USDC    common.Address // the token Gate pays with
	// RPCURL is the chain's JSON-RPC endpoint. It may carry a provider key,
	// so it is never logged or returned: errors are scrubbed of it.
	RPCURL string
	// TTL is how long a read is served before the chain is asked again
	// (default 30s). A failed read is retried after at most failRetry.
	TTL time.Duration
	// Timeout bounds one chain read (default 3s).
	Timeout time.Duration
	// MinUSDC raises low_balance when the USDC balance is below it; 0: off.
	MinUSDC money.Nanos
	// MinGasWei raises low_balance when the native balance is below it; nil
	// or 0: off.
	MinGasWei *big.Int
}

const (
	defaultWalletTTL     = 30 * time.Second
	defaultWalletTimeout = 3 * time.Second
	// failRetry: after a failed read the chain is asked again at most this
	// often, so an outage costs one slow request per window, not every one.
	failRetry = 5 * time.Second
)

func (c *WalletConfig) check() error {
	if c.ChainID != x402.BaseSepoliaChainID && c.ChainID != x402.AnvilChainID {
		return fmt.Errorf("console-api: wallet: chain id %d: want %d (Base Sepolia) or %d (anvil)", c.ChainID, x402.BaseSepoliaChainID, x402.AnvilChainID)
	}
	if c.Address == (common.Address{}) || c.USDC == (common.Address{}) {
		return errors.New("console-api: wallet: the wallet and USDC addresses are required")
	}
	if c.RPCURL == "" {
		return errors.New("console-api: wallet: an RPC URL is required")
	}
	if c.TTL < 0 || c.Timeout < 0 || c.MinUSDC < 0 || (c.MinGasWei != nil && c.MinGasWei.Sign() < 0) {
		return errors.New("console-api: wallet: negative TTL, timeout or threshold")
	}
	if c.TTL == 0 {
		c.TTL = defaultWalletTTL
	}
	if c.Timeout == 0 {
		c.Timeout = defaultWalletTimeout
	}
	return nil
}

// chainRead is one read of the chain: its id and the wallet's two balances.
type chainRead struct {
	ChainID uint64
	USDC    *big.Int // atomic units (6 decimals)
	Wei     *big.Int
}

// chainSource reads the chain once.
type chainSource interface {
	read(ctx context.Context) (chainRead, error)
}

// rpcChain reads over JSON-RPC: one HTTP request, a batch of eth_chainId,
// eth_getBalance and eth_call balanceOf.
type rpcChain struct {
	url          string
	client       *rpc.Client
	wallet, usdc common.Address
}

func newRPCChain(cfg WalletConfig) (*rpcChain, error) {
	// No redirects: a JSON-RPC endpoint has no reason to send the request
	// (and the key in its URL) anywhere else.
	hc := &http.Client{Timeout: cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	cl, err := rpc.DialOptions(context.Background(), cfg.RPCURL, rpc.WithHTTPClient(hc))
	if err != nil {
		return nil, fmt.Errorf("console-api: wallet: RPC: %s", scrubURL(err, cfg.RPCURL))
	}
	return &rpcChain{url: cfg.RPCURL, client: cl, wallet: cfg.Address, usdc: cfg.USDC}, nil
}

// balanceOfSelector is the first four bytes of keccak256("balanceOf(address)").
var balanceOfSelector = []byte{0x70, 0xa0, 0x82, 0x31}

func (c *rpcChain) read(ctx context.Context) (chainRead, error) {
	var id, wei hexutil.Big
	var out hexutil.Bytes
	data := append(append([]byte{}, balanceOfSelector...), common.LeftPadBytes(c.wallet.Bytes(), 32)...)
	batch := []rpc.BatchElem{
		{Method: "eth_chainId", Result: &id},
		{Method: "eth_getBalance", Args: []any{c.wallet, "latest"}, Result: &wei},
		{Method: "eth_call", Args: []any{map[string]any{"to": c.usdc, "data": hexutil.Bytes(data)}, "latest"}, Result: &out},
	}
	if err := c.client.BatchCallContext(ctx, batch); err != nil {
		return chainRead{}, errors.New(scrubURL(err, c.url))
	}
	for _, b := range batch {
		if b.Error != nil {
			return chainRead{}, fmt.Errorf("%s: %s", b.Method, scrubURL(b.Error, c.url))
		}
	}
	if len(out) != 32 { // no contract at the address answers with no data
		return chainRead{}, fmt.Errorf("balanceOf: %d bytes returned, want 32 (is the USDC address a token on this chain?)", len(out))
	}
	ci := (*big.Int)(&id)
	if !ci.IsUint64() {
		return chainRead{}, fmt.Errorf("eth_chainId: %s", ci)
	}
	return chainRead{ChainID: ci.Uint64(), USDC: new(big.Int).SetBytes(out), Wei: (*big.Int)(&wei)}, nil
}

// scrubURL is an error's text without the RPC URL: a transport error names
// the URL it failed on, and a provider's URL carries its API key.
func scrubURL(err error, raw string) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	msg := err.Error()
	if raw != "" {
		msg = strings.ReplaceAll(msg, raw, "[rpc url]")
		if u, perr := url.Parse(raw); perr == nil {
			if u.Path != "" && u.Path != "/" {
				msg = strings.ReplaceAll(msg, u.Path, "/[redacted]")
			}
			if u.RawQuery != "" {
				msg = strings.ReplaceAll(msg, u.RawQuery, "[redacted]")
			}
			if u.User != nil { // user:key@host: the key, and the name too
				if pw, ok := u.User.Password(); ok && pw != "" {
					msg = strings.ReplaceAll(msg, pw, "[redacted]")
				}
				for _, s := range []string{u.User.String(), u.User.Username()} {
					if s != "" {
						msg = strings.ReplaceAll(msg, s, "[redacted]")
					}
				}
			}
			// A dial error names host:port; some providers put an account
			// name in the host. Nothing of the URL is logged.
			for _, h := range []string{u.Host, u.Hostname()} {
				if h != "" {
					msg = strings.ReplaceAll(msg, h, "[rpc host]")
				}
			}
		}
	}
	return msg
}

// walletSnap is one good read, converted.
type walletSnap struct {
	USDC       money.Nanos // clamped to the largest Nanos when Saturated
	Saturated  bool        // the USDC balance is above what Nanos holds; USDCAtomic is exact
	USDCAtomic *big.Int
	Wei        *big.Int
	AsOf       time.Time
}

// errChainUnavailable: no read has ever succeeded (or none is cached).
var errChainUnavailable = errors.New("console-api: wallet: no chain read has succeeded")

// walletReader is the one cached reader per process: reads are served for
// the TTL, concurrent misses share one chain read (singleflight), and a
// failed read keeps serving the last good value, marked stale.
type walletReader struct {
	cfg WalletConfig
	src chainSource
	now func() time.Time
	log *slog.Logger
	sf  singleflight.Group

	mu     sync.Mutex
	last   *walletSnap // the last good read; nil before the first
	tried  time.Time   // when the last read finished
	failed bool        // the last read failed
}

func newWalletReader(cfg WalletConfig, src chainSource, now func() time.Time, log *slog.Logger) *walletReader {
	return &walletReader{cfg: cfg, src: src, now: now, log: log}
}

// fresh says whether the cached state may be served without a read. Call with mu held.
func (w *walletReader) fresh() bool {
	if w.tried.IsZero() {
		return false
	}
	window := w.cfg.TTL
	if w.failed && failRetry < window {
		window = failRetry
	}
	return w.now().Sub(w.tried) < window
}

// get returns the wallet's balances and whether they are stale (the last
// read failed and an older value is shown). With no good read cached it
// returns errChainUnavailable.
func (w *walletReader) get(ctx context.Context) (walletSnap, bool, error) {
	w.mu.Lock()
	ok := w.fresh()
	w.mu.Unlock()
	if !ok {
		// The read runs on its own context: one caller giving up must not
		// fail the read every other waiting caller shares.
		ch := w.sf.DoChan("wallet", func() (any, error) { w.refresh(); return nil, nil })
		select {
		case <-ch:
		case <-ctx.Done():
			return walletSnap{}, false, ctx.Err()
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil {
		return walletSnap{}, false, errChainUnavailable
	}
	return *w.last, w.failed, nil
}

func (w *walletReader) refresh() {
	w.mu.Lock()
	ok := w.fresh() // a read that just finished already answers this one
	w.mu.Unlock()
	if ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), w.cfg.Timeout)
	defer cancel()
	snap, err := w.readOnce(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tried = w.now()
	if err != nil {
		w.failed = true
		w.log.Warn("console-api: wallet read failed; serving the last value as stale", "chain_id", w.cfg.ChainID, "err", err, "have_value", w.last != nil)
		return
	}
	w.last, w.failed = &snap, false
}

func (w *walletReader) readOnce(ctx context.Context) (walletSnap, error) {
	r, err := w.src.read(ctx)
	if err != nil {
		return walletSnap{}, err
	}
	// The node must be the chain the settings name: never show another
	// chain's balance as Gate's.
	if r.ChainID != w.cfg.ChainID {
		return walletSnap{}, fmt.Errorf("the RPC node reports chain id %d, want %d", r.ChainID, w.cfg.ChainID)
	}
	if r.USDC == nil || r.USDC.Sign() < 0 || r.Wei == nil || r.Wei.Sign() < 0 {
		return walletSnap{}, errors.New("a balance is out of range")
	}
	n, sat := saturatingNanos(r.USDC)
	return walletSnap{USDC: n, Saturated: sat, USDCAtomic: r.USDC, Wei: r.Wei, AsOf: w.now().UTC()}, nil
}

// saturatingNanos converts a non-negative USDC atomic balance to Nanos. A
// balance above what Nanos (int64) holds, about 9.2 billion USDC, is clamped
// to the largest Nanos and reported as saturated, never wrapped: a wrapped
// value would be negative and raise a false low_balance alert. balanceOf is
// a uint256, so such a balance is possible on chain.
func saturatingNanos(atomic *big.Int) (money.Nanos, bool) {
	if n, ok := x402.NanosFromAtomic(atomic); ok {
		return n, false
	}
	return money.Nanos(math.MaxInt64), true
}

// lowReasons are why the balances are low, empty when they are not.
func (w *walletReader) lowReasons(s walletSnap) []string {
	var out []string
	if w.cfg.MinUSDC > 0 && s.USDC < w.cfg.MinUSDC {
		out = append(out, "USDC $"+s.USDC.String()+", alert below $"+w.cfg.MinUSDC.String())
	}
	if w.cfg.MinGasWei != nil && w.cfg.MinGasWei.Sign() > 0 && s.Wei.Cmp(w.cfg.MinGasWei) < 0 {
		out = append(out, "gas "+ether(s.Wei)+" ETH, alert below "+ether(w.cfg.MinGasWei)+" ETH")
	}
	return out
}

// ether is wei as a decimal ETH string, without trailing zeros.
func ether(wei *big.Int) string {
	s := new(big.Int).Abs(wei).String()
	if len(s) <= 18 {
		s = strings.Repeat("0", 19-len(s)) + s
	}
	whole, frac := s[:len(s)-18], strings.TrimRight(s[len(s)-18:], "0")
	if frac == "" {
		return whole
	}
	return whole + "." + frac
}

// ---- GET /console/v1/wallet ----

type walletView struct {
	Address    string    `json:"address"`
	Network    string    `json:"network"` // CAIP-2
	Asset      string    `json:"asset"`   // CAIP-19 of the USDC token
	USDC       usd       `json:"usdc"`
	USDCAtomic string    `json:"usdc_atomic"`    // the raw balance, 6 decimals; exact even when usdc is saturated
	Saturated  bool      `json:"usdc_saturated"` // usdc is clamped to the largest nanos value
	GasWei     string    `json:"gas_wei"`
	GasETH     string    `json:"gas_eth"`
	AsOf       time.Time `json:"as_of"`
	Stale      bool      `json:"stale"`
	Low        []string  `json:"low"` // why the balances are low (the overview alert's detail); empty: not low
}

func (w *walletReader) network() string { return fmt.Sprintf("eip155:%d", w.cfg.ChainID) }

func (w *walletReader) view(s walletSnap, stale bool) walletView {
	low := w.lowReasons(s)
	if low == nil {
		low = []string{}
	}
	return walletView{Address: w.cfg.Address.Hex(), Network: w.network(),
		Asset: w.network() + "/erc20:" + strings.ToLower(w.cfg.USDC.Hex()),
		USDC:  dollars(int64(s.USDC)), USDCAtomic: s.USDCAtomic.String(), Saturated: s.Saturated,
		GasWei: s.Wei.String(), GasETH: ether(s.Wei), AsOf: s.AsOf, Stale: stale, Low: low}
}

// seesWallet says whether the tenant is one of the platform's own
// (Config.WalletTenants), the only ones that see Gate's wallet.
func (s *Server) seesWallet(p Principal) bool {
	return p.Tenant != "" && slices.Contains(s.cfg.WalletTenants, p.Tenant)
}

// handleWallet is Gate's own wallet on chain, for the platform's tenants
// only. Any other tenant gets the unknown-route 404, so it cannot tell
// whether a wallet exists.
func (s *Server) handleWallet(w http.ResponseWriter, r *http.Request, p Principal) {
	if !s.seesWallet(p) {
		notFound(w)
		return
	}
	if s.wallet == nil {
		writeErr(w, http.StatusServiceUnavailable, "not_configured", "this console API was started without Gate's wallet settings")
		return
	}
	ctx, cancel := s.ctx(r)
	defer cancel()
	snap, stale, err := s.wallet.get(ctx)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "chain_unavailable", "Gate's wallet balance could not be read from the chain")
		return
	}
	writeJSON(w, http.StatusOK, s.wallet.view(snap, stale))
}

// walletAlert is the overview's low_balance alert for Gate's wallet, from
// the same cached read GET /wallet serves; nil when it is not low, not
// configured, or the tenant does not see the wallet. With no read cached
// (GET /wallet answers 503) the alert says the balance is unreadable: an
// overview must not look healthy while the balance is unknown.
func (s *Server) walletAlert(ctx context.Context, p Principal) *alert {
	if s.wallet == nil || !s.seesWallet(p) {
		return nil
	}
	snap, stale, err := s.wallet.get(ctx)
	if err != nil {
		return &alert{Kind: "low_balance", Level: "warn", Subject: "Gate wallet", Detail: "balance unreadable"}
	}
	low := s.wallet.lowReasons(snap)
	if len(low) == 0 {
		return nil
	}
	detail := strings.Join(low, "; ")
	if stale {
		detail += " (last read " + snap.AsOf.Format(time.RFC3339) + ")"
	}
	at := snap.AsOf
	return &alert{Kind: "low_balance", Level: "warn", Subject: "Gate wallet", Detail: detail, At: &at}
}

// ParseEther reads a decimal ETH amount ("0.001") as wei; at most 18 decimals.
func ParseEther(s string) (*big.Int, error) {
	whole, frac, _ := strings.Cut(strings.TrimSpace(s), ".")
	if whole == "" {
		whole = "0"
	}
	if len(frac) > 18 || strings.ContainsAny(whole+frac, "+-") {
		return nil, fmt.Errorf("%q is not an ETH amount (at most 18 decimals)", s)
	}
	w, ok := new(big.Int).SetString(whole+frac+strings.Repeat("0", 18-len(frac)), 10)
	if !ok {
		return nil, fmt.Errorf("%q is not an ETH amount", s)
	}
	return w, nil
}
