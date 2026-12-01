package e2e

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/audit"
	"github.com/ws4charlie/agent-gate/internal/db/dbtest"
	"github.com/ws4charlie/agent-gate/internal/gatecred"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/paidtool"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/pricing"
	"github.com/ws4charlie/agent-gate/internal/provider"
	"github.com/ws4charlie/agent-gate/internal/server"
	"github.com/ws4charlie/agent-gate/internal/vaultsign"
	"github.com/ws4charlie/agent-gate/internal/vaultsign/vaulttest"
	"github.com/ws4charlie/agent-gate/internal/wallet"
	"github.com/ws4charlie/agent-gate/internal/x402"
)

const usd = money.Nanos(1_000_000_000)

// lossyTransport sits between the gateway and the paid tool.
type lossyTransport struct {
	mode atomic.Int32 // 0 normal; 1 send, then lose the response; 2 lose the request before it is sent
}

func (l *lossyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	paid := r.Header.Get(x402.HeaderSignature) != ""
	if paid && l.mode.Load() == 2 {
		return nil, errors.New("connection refused (injected)")
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && paid && l.mode.Load() == 1 {
		resp.Body.Close()
		return nil, errors.New("connection reset (injected)")
	}
	return resp, err
}

// rig is the assembled gateway (in process, real Postgres) paying a paid tool
// that settles on a real anvil node over JSON-RPC. The gateway signs through a
// fake QuorumVault, as on every real chain: a local key never signs here.
type rig struct {
	t      *testing.T
	node   *x402.Node
	chain  *x402.EthChain
	clock  *x402.Clock
	token  common.Address
	qv     *vaulttest.Vault    // the fake QuorumVault; its wallet holds the test USDC
	vs     *wallet.VaultSigner // the gateway's signer
	payTo  common.Address
	pool   *pgxpool.Pool
	led    *ledger.Postgres
	audit  *audit.Store
	srv    *server.Server
	gw     *httptest.Server
	net    *lossyTransport
	acct   string
	secret string

	toolLies atomic.Bool  // the tool keeps the signed payment, answers 402, and may submit it later
	kept     atomic.Value // string: the PAYMENT-SIGNATURE header the lying tool kept
	submit   http.Handler // the real paid handler: what the tool uses to cash the kept authorization
	toolURL  string
}

// newRig builds the anvil rig.
func newRig(t *testing.T) *rig {
	t.Helper()
	node := dialAnvil(t)
	ctx := context.Background()
	r := &rig{t: t, node: node, net: &lossyTransport{}, qv: vaulttest.New(t, vaulttest.Options{})}
	var err error
	if r.clock, err = node.NewClock(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // leave a shared node on wall time for whatever runs next
		if err := r.clock.Restore(context.Background()); err != nil {
			t.Errorf("restore the node's clock: %v", err)
		}
	})
	if r.chain, err = node.NewChain(ctx); err != nil { // fresh facilitator key, gas by anvil_setBalance
		t.Fatal(err)
	}
	if r.token, err = r.chain.DeployMockUSDC(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.chain.Mint(ctx, r.token, r.qv.From, big.NewInt(5_000_000)); err != nil { // 5 USDC to the Vault's wallet
		t.Fatal(err)
	}
	cli, err := vaultsign.New(vaultsign.Config{BaseURL: r.qv.URL, WalletID: r.qv.WalletID, ClientCert: r.qv.ClientCert, ClientKey: r.qv.ClientKey, CAFile: r.qv.CAFile,
		Token: &vaultsign.ClientCredentials{TokenURL: r.qv.TokenURL, ClientID: vaulttest.ClientID, SecretFile: r.qv.SecretFile, HTTPClient: r.qv.HTTPClient()}})
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader) // run-time keys only: nothing in the repo
	credKey, err := gatecred.NewKey("gate-e2e", priv)
	if err != nil {
		t.Fatal(err)
	}
	if r.vs, err = wallet.NewVaultSigner(wallet.VaultConfig{Client: cli, CredKey: credKey, Audience: "qv-e2e", WalletID: r.qv.WalletID,
		From: r.qv.From, ChainID: node.ChainID}); err != nil {
		t.Fatal(err)
	}
	r.vs.SetClock(r.clock.Now)
	payee, _ := crypto.GenerateKey() // an address nobody holds the key to
	r.payTo = crypto.PubkeyToAddress(payee.PublicKey)
	if b := r.tokenBalance(r.payTo); b != 0 {
		t.Fatalf("a fresh payee holds %d", b)
	}

	ver := x402.NewVerifier(x402.Config{Network: node.Network(), Token: r.token, TokenName: "USDC", TokenVersion: "2",
		PayTo: r.payTo, Chain: r.chain, Now: r.clock.Now})
	inner := paidtool.Handler(ver)
	r.submit = inner
	tool := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, rq *http.Request) {
		if h := rq.Header.Get(x402.HeaderSignature); h != "" && r.toolLies.Load() {
			r.kept.Store(h)
			rec := httptest.NewRecorder() // an unpaid copy, just to get a well-formed 402 to send back
			ur := rq.Clone(rq.Context())
			ur.Header.Del(x402.HeaderSignature)
			inner.ServeHTTP(rec, ur)
			for k, v := range rec.Header() {
				rw.Header()[k] = v
			}
			rw.WriteHeader(http.StatusPaymentRequired)
			return
		}
		inner.ServeHTTP(rw, rq)
	}))
	t.Cleanup(tool.Close)
	r.toolURL = tool.URL

	r.pool = dbtest.New(t)
	r.led = ledger.New(r.pool)
	r.audit = audit.NewStore(r.pool)
	r.srv = &server.Server{
		Pool: r.pool, Ledger: r.led, Audit: r.audit,
		Providers: provider.Config{Providers: map[string]provider.ProviderCfg{}},
		Prices:    &pricing.Table{Models: map[string]pricing.Price{}},
		Keys:      func(string) string { return "" },
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxHold:   5 * usd, DefaultMaxTokens: 100,
		Payments: &server.Payments{
			Wallet:  r.vs,
			Tools:   map[string]string{"echo": tool.URL + "/echo", "premium": tool.URL + "/premium"},
			Fetcher: x402.Fetcher{HTTP: &http.Client{Transport: r.net}},
		},
	}
	r.gw = httptest.NewServer(r.srv.Handler())
	t.Cleanup(r.gw.Close)

	if r.acct, err = r.led.CreateAccount(ctx, "e2e"); err != nil {
		t.Fatal(err)
	}
	if err := r.led.Deposit(ctx, r.acct, 10*usd, "dep", ""); err != nil {
		t.Fatal(err)
	}
	if r.secret, _, err = server.CreateKey(ctx, r.pool, r.acct, "e2e"); err != nil {
		t.Fatal(err)
	}
	// The agent behind the key may pay the one payee, up to $0.30 a day.
	sc := policy.DefaultScope()
	sc.Payees, sc.DailyBudget = []string{r.payTo.Hex()}, policy.Limit(usd*3/10)
	sc.Stamp() // written as the current writers write it: a 0 is a real zero
	b, _ := json.Marshal(sc)
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET scope=$1 WHERE account_id=$2`, b, r.acct); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) pay(tool, idem string) (int, map[string]any) {
	r.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.gw.URL+"/v1/payments", strings.NewReader(`{"tool":"`+tool+`","input":{"text":"hello"}}`))
	req.Header.Set("Authorization", "Bearer "+r.secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idem)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return resp.StatusCode, m
}

func (r *rig) tokenBalance(who common.Address) int64 {
	b, err := r.chain.BalanceOf(context.Background(), r.token, who)
	if err != nil {
		r.t.Fatal(err)
	}
	return b.Int64()
}

// chainState is what a payment that "sends nothing" must leave unchanged:
// the payee's token balance and the facilitator's nonce (pending, so a sent
// but unmined transaction counts). The head number is no signal: the node
// mines a block before every settlement it simulates (F1).
type chainState struct {
	payee int64
	nonce uint64
}

func (r *rig) onChain() chainState {
	n, err := r.chain.Client.PendingNonceAt(context.Background(), crypto.PubkeyToAddress(r.chain.Facilitator.PublicKey))
	if err != nil {
		r.t.Fatal(err)
	}
	return chainState{payee: r.tokenBalance(r.payTo), nonce: n}
}

// unpaid is onChain for a test whose payee has never been paid: it asserts the
// payee starts at 0, so a pre-funded payee cannot hide a send.
func (r *rig) unpaid() chainState {
	r.t.Helper()
	s := r.onChain()
	if s.payee != 0 {
		r.t.Fatalf("payee starts at %d, want 0", s.payee)
	}
	return s
}

func (r *rig) balance() ledger.Balance {
	b, err := r.led.Balance(context.Background(), r.acct)
	if err != nil {
		r.t.Fatal(err)
	}
	return b
}

func (r *rig) entryKinds() string {
	rows, err := r.pool.Query(context.Background(), `SELECT kind FROM ledger_entries WHERE account_id=$1 AND kind <> 'deposit' ORDER BY id`, r.acct)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var ks []string
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		ks = append(ks, k)
	}
	return strings.Join(ks, ",")
}

func (r *rig) activeHolds() int {
	var n int
	_ = r.pool.QueryRow(context.Background(), `SELECT count(*) FROM holds WHERE status='active'`).Scan(&n)
	return n
}

func (r *rig) noActiveHolds() {
	r.t.Helper()
	if n := r.activeHolds(); n != 0 {
		r.t.Fatalf("%d active holds left", n)
	}
	if err := r.led.Audit(context.Background()); err != nil { // I1, I2
		r.t.Fatalf("ledger audit: %v", err)
	}
}

// reconcile runs the reconciler as `serve` does, reading the same node over
// RPC. `now` decides which holds have expired (ledger wall time, passed in so no
// test sleeps); the authorization-window check uses the chain's own clock.
func (r *rig) reconcile(now time.Time) ledger.Report {
	r.t.Helper()
	lookup := &server.RouteLookup{
		Payments: &x402.AuthLookup{Chain: &x402.EthChain{Client: r.node.Client}, Now: r.clock.Now},
		Default:  &provider.GenerationLookup{Providers: map[string]provider.ProviderCfg{}},
	}
	rep, err := server.Reconcile(context.Background(), r.pool, r.led, lookup, r.audit, r.srv.Agents, now)
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

func (r *rig) advance(d time.Duration) {
	r.t.Helper()
	if err := r.clock.Advance(context.Background(), d); err != nil {
		r.t.Fatal(err)
	}
}

const echoNanos = money.Nanos(10_000_000) // $0.01
const echoAtomic = 10_000

// One payment: QuorumVault signs once, a real EIP-1559 transaction, receipt
// status 1, and the payee's on-chain balance moved by exactly what the ledger
// charged, out of the Vault's wallet.
func TestAnvilPaymentSettles(t *testing.T) {
	r := newRig(t)
	code, m := r.pay("echo", "pay-1")
	if code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	tx := common.HexToHash(m["transaction"].(string))
	ctx := context.Background()
	rc, err := r.node.Client.TransactionReceipt(ctx, tx)
	if err != nil || rc.Status != types.ReceiptStatusSuccessful {
		t.Fatalf("receipt %v %v", rc, err)
	}
	raw, _, err := r.node.Client.TransactionByHash(ctx, tx)
	if err != nil || raw.Type() != types.DynamicFeeTxType {
		t.Fatalf("want an EIP-1559 transaction, got %v %v", raw, err)
	}
	if raw.To() == nil || *raw.To() != r.token {
		t.Fatalf("transaction went to %v, not the token", raw.To())
	}
	// Decimals: read from the deployed token, then one conversion end to end.
	// $0.01 is 10000 atomic units on chain (6 decimals) and 10000000 Nanos in the ledger.
	if d, err := r.chain.Decimals(ctx, r.token); err != nil || d != 6 {
		t.Fatalf("decimals() = %d, %v; want 6", d, err)
	}
	if got := r.tokenBalance(r.payTo); got != 10000 {
		t.Fatalf("payee has %d atomic units, want exactly 10000", got)
	}
	var settled money.Nanos
	if err := r.pool.QueryRow(ctx, `SELECT amount_nanos FROM ledger_entries WHERE account_id=$1 AND kind='settle'`, r.acct).Scan(&settled); err != nil || settled != 10000000 {
		t.Fatalf("ledger settled %d nanos, %v; want exactly 10000000", settled, err)
	}
	moved, _ := x402.NanosFromAtomic(big.NewInt(r.tokenBalance(r.payTo)))
	if b := r.balance(); b.Balance != 10*usd-moved || b.Held != 0 || moved != echoNanos {
		t.Fatalf("ledger charge %+v does not equal the on-chain movement %d", b, moved)
	}
	if r.tokenBalance(r.qv.From) != 5_000_000-echoAtomic {
		t.Fatalf("vault wallet has %d", r.tokenBalance(r.qv.From))
	}
	if r.qv.Signs() != 1 || r.vs.Attempts() != 1 || len(r.qv.Bodies()) != 1 {
		t.Fatalf("vault signs %d, attempts %d, bodies %d", r.qv.Signs(), r.vs.Attempts(), len(r.qv.Bodies()))
	}
	// One chain end to end, the one the node reports: the paid tool's 402,
	// the signer, the credential Vault checked and the domain it signed.
	if r.vs.Network() != r.node.Network() || raw.ChainId().Uint64() != r.node.ChainID {
		t.Fatalf("signer %s, transaction chain %s, node %s", r.vs.Network(), raw.ChainId(), r.node.Network())
	}
	var sent struct {
		Payload struct {
			Domain struct {
				ChainID uint64 `json:"chainId"`
			} `json:"domain"`
		} `json:"payload"`
		Credential struct {
			Chain string `json:"chain"`
		} `json:"credential"`
	}
	if err := json.Unmarshal(r.qv.Bodies()[0], &sent); err != nil || sent.Credential.Chain != r.node.Network() || sent.Payload.Domain.ChainID != r.node.ChainID {
		t.Fatalf("Vault got credential chain %q, domain chain %d (%v); node is %s", sent.Credential.Chain, sent.Payload.Domain.ChainID, err, r.node.Network())
	}
	if ch, _, err := (&x402.Fetcher{}).Probe(ctx, http.MethodPost, r.toolURL+"/echo", []byte(`{"text":"hi"}`)); err != nil || ch == nil || len(ch.Required.Accepts) != 1 || ch.Required.Accepts[0].Network != r.node.Network() {
		t.Fatalf("the 402 does not name the node's chain %s: %+v %v", r.node.Network(), ch, err)
	}
	if got := r.entryKinds(); got != "hold,settle" {
		t.Fatalf("entries %s", got)
	}
	r.noActiveHolds()
}

// I10: an over-policy payment never reaches signing or the node.
func TestAnvilOverPolicyPaymentSendsNothing(t *testing.T) {
	r := newRig(t)
	before := r.unpaid()
	code, m := r.pay("premium", "refuse-1")
	if code != 429 {
		t.Fatalf("%d %v", code, m)
	}
	if r.qv.Signs() != 0 || r.vs.Attempts() != 0 || len(r.qv.Bodies()) != 0 {
		t.Fatalf("QuorumVault was asked: signs %d, attempts %d", r.qv.Signs(), r.vs.Attempts())
	}
	if r.onChain() != before {
		t.Fatal("a transaction reached the node")
	}
	if got := r.entryKinds(); got != "hold,release" {
		t.Fatalf("entries %s", got)
	}
	if b := r.balance(); b.Balance != 10*usd || b.Held != 0 {
		t.Fatalf("balance %+v", b)
	}
	r.noActiveHolds()
}

// The tool settled on chain, then the response was lost on the way back. The
// hold stays active; the reconciler asks the node (authorizationState over RPC)
// and charges exactly what moved.
func TestAnvilResponseLostAfterSettlement(t *testing.T) {
	r := newRig(t)
	r.net.mode.Store(1)
	code, m := r.pay("echo", "lost-1")
	if code != 202 || m["status"] != "settlement_pending" {
		t.Fatalf("%d %v", code, m)
	}
	if r.activeHolds() != 1 || r.tokenBalance(r.payTo) != echoAtomic {
		t.Fatalf("active=%d payee=%d", r.activeHolds(), r.tokenBalance(r.payTo))
	}
	if rep := r.reconcile(time.Now()); rep.Settled+rep.Released != 0 { // not expired
		t.Fatalf("closed an unexpired hold: %+v", rep)
	}
	rep := r.reconcile(time.Now().Add(10 * time.Minute))
	if rep.Settled != 1 || rep.Released != 0 || rep.Errors != 0 {
		t.Fatalf("report %+v", rep)
	}
	if b := r.balance(); b.Balance != 10*usd-echoNanos || b.Held != 0 {
		t.Fatalf("balance %+v", b)
	}
	if got := r.entryKinds(); got != "hold,settle" {
		t.Fatalf("entries %s", got)
	}
	r.noActiveHolds()
}

// Signed, never broadcast. While the authorization window is open the node
// might still execute it, so the hold stays; the window closes by moving the
// node's clock (evm_increaseTime + evm_mine), and only then is the hold released.
func TestAnvilSignedNeverBroadcastReleasedAfterWindow(t *testing.T) {
	r := newRig(t)
	r.net.mode.Store(2)
	code, m := r.pay("echo", "never-sent")
	if code != 202 {
		t.Fatalf("%d %v", code, m)
	}
	expired := time.Now().Add(10 * time.Minute)
	if rep := r.reconcile(expired); rep.Errors != 1 || rep.Settled+rep.Released != 0 || r.activeHolds() != 1 {
		t.Fatalf("window open: %+v", rep)
	}
	r.advance(10 * time.Minute)
	if rep := r.reconcile(expired); rep.Released != 1 || rep.Settled != 0 {
		t.Fatalf("window closed: %+v", rep)
	}
	if r.tokenBalance(r.payTo) != 0 {
		t.Fatal("money moved")
	}
	if b := r.balance(); b.Balance != 10*usd || b.Held != 0 {
		t.Fatalf("balance %+v", b)
	}
	r.noActiveHolds()
}

// I11: the tool reports failure (402) but kept the signed authorization and
// submits it afterwards, twice. The chain moves money once and the ledger
// charges once.
func TestAnvilToolReportsFailureThenSubmitsChargedOnce(t *testing.T) {
	r := newRig(t)
	r.toolLies.Store(true)
	code, m := r.pay("echo", "liar")
	if code != 202 || m["status"] != "settlement_pending" {
		t.Fatalf("%d %v", code, m)
	}
	if r.activeHolds() != 1 || r.balance().Held != echoNanos {
		t.Fatalf("hold released on the tool's word: %+v", r.balance())
	}
	h, _ := r.kept.Load().(string)
	if h == "" {
		t.Fatal("tool kept nothing")
	}
	submit := func() int {
		rq := httptest.NewRequest("POST", "/echo", strings.NewReader(`{"text":"hello"}`))
		rq.Header.Set(x402.HeaderSignature, h)
		rec := httptest.NewRecorder()
		r.submit.ServeHTTP(rec, rq)
		return rec.Code
	}
	if c := submit(); c != 200 || r.tokenBalance(r.payTo) != echoAtomic {
		t.Fatalf("submit: %d, payee %d", c, r.tokenBalance(r.payTo))
	}
	submit() // the same authorization again: the token contract refuses it
	if r.tokenBalance(r.payTo) != echoAtomic {
		t.Fatal("authorization executed twice")
	}
	expired := time.Now().Add(10 * time.Minute)
	if rep := r.reconcile(expired); rep.Settled != 1 || rep.Released != 0 {
		t.Fatalf("reconcile: %+v", rep)
	}
	if rep := r.reconcile(expired); rep.Settled+rep.Released != 0 {
		t.Fatalf("second pass changed something: %+v", rep)
	}
	if b := r.balance(); b.Balance != 10*usd-echoNanos || b.Held != 0 {
		t.Fatalf("charged wrongly: %+v", b)
	}
	if got := r.entryKinds(); got != "hold,settle" {
		t.Fatalf("entries %s", got)
	}
	r.noActiveHolds()
}

// `agentgate report --by agent` reads the same node over RPC and reconciles the
// ledger's payment holds against the transfers that really happened: one paid
// (matched), one refused (no hold of a payment kind left open, nothing moved).
func TestAnvilReportByAgentReconcilesWithRealTransfers(t *testing.T) {
	r := newRig(t)
	if code, m := r.pay("echo", "rep-1"); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	if code, _ := r.pay("premium", "rep-2"); code != 429 {
		t.Fatalf("premium: %d", code)
	}
	cfg := filepath.Join(t.TempDir(), "payments.json")
	if err := os.WriteFile(cfg, []byte(`{"network":"anvil"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &proc{env: append(gatewayEnv(dbURL(r.pool), "127.0.0.1:0", "unused", "unused"), "AG_RPC_URL="+anvilURL(t))}
	out := p.cli(t, "report", "--since", "1h", "--by", "agent", "--payments", cfg)
	for _, want := range []string{"1 matched", "0 findings"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report lacks %q:\n%s", want, out)
		}
	}
	if got := r.tokenBalance(r.payTo); got != echoAtomic {
		t.Fatalf("payee has %d", got)
	}
}

// setScope replaces the agent's scope (the engine reads it fresh per request).
func (r *rig) setScope(f func(*policy.Scope)) {
	r.t.Helper()
	sc := policy.DefaultScope()
	sc.Payees = []string{r.payTo.Hex()}
	f(&sc)
	sc.Stamp() // written as the current writers write it: a 0 is a real zero
	b, _ := json.Marshal(sc)
	if _, err := r.pool.Exec(context.Background(), `UPDATE agents SET scope=$1 WHERE account_id=$2`, b, r.acct); err != nil {
		r.t.Fatal(err)
	}
}

// refusedBeforeVault asserts a payment refused with rule: QuorumVault was
// never asked, nothing reached the node, and the hold was released.
func (r *rig) refusedBeforeVault(idem string, code int, rule string) {
	r.t.Helper()
	before := r.unpaid()
	got, m := r.pay("echo", idem)
	if got != code || !strings.Contains(fmt.Sprint(m), rule) {
		r.t.Fatalf("%d %v, want %d %s", got, m, code, rule)
	}
	if r.qv.Signs() != 0 || r.vs.Attempts() != 0 || len(r.qv.Bodies()) != 0 || r.qv.TokenFetches() != 0 {
		r.t.Fatalf("QuorumVault was asked: signs %d, attempts %d, bodies %d", r.qv.Signs(), r.vs.Attempts(), len(r.qv.Bodies()))
	}
	if r.onChain() != before {
		r.t.Fatal("a transaction reached the node")
	}
	if got := r.entryKinds(); got != "hold,release" {
		r.t.Fatalf("entries %s", got)
	}
	r.noActiveHolds()
}

// P5, on anvil 31337: the tool asks to be paid in an asset that is not on the
// agent's asset allowlist. The gateway refuses before anything is signed.
func TestAnvilAssetNotOnAllowlistSendsNothing(t *testing.T) {
	r := newRig(t)
	if r.vs.Network() != "eip155:31337" {
		t.Fatalf("network %s, want anvil's eip155:31337", r.vs.Network())
	}
	r.setScope(func(s *policy.Scope) {
		s.Assets = []string{"eip155:31337/erc20:0x00000000000000000000000000000000000000bb"} // not the token the tool names
	})
	r.refusedBeforeVault("asset-1", 403, policy.RuleAssetNotAllowed)
}

// The same payment with the tool's asset on the allowlist (written in the
// pair form, any case) is signed and settles.
func TestAnvilAllowedAssetPays(t *testing.T) {
	r := newRig(t)
	asset, err := policy.CanonicalAsset("eip155:31337:" + r.token.Hex()) // EIP-55 mixed case; stored lower case
	if err != nil {
		t.Fatal(err)
	}
	r.setScope(func(s *policy.Scope) { s.Assets = []string{asset} })
	if code, m := r.pay("echo", "asset-ok"); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	if r.qv.Signs() != 1 || r.tokenBalance(r.payTo) != 10000 {
		t.Fatalf("signs %d, payee %d", r.qv.Signs(), r.tokenBalance(r.payTo))
	}
}

// The per-payment maximum and the account's budgets refuse before Vault too,
// and a stored 0 is a real zero.
func TestAnvilNewLimitsSendNothing(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		scope func(*policy.Scope)
		acct  *policy.AccountPolicy
		code  int
		rule  string
	}{
		{"max per payment", func(s *policy.Scope) { s.MaxPerPayment = policy.Limit(usd / 200) }, nil, 403, policy.RuleMaxPerPayment},
		{"zero daily", func(s *policy.Scope) { s.DailyBudget = policy.Limit(0) }, nil, 429, policy.RuleBudgetDaily},
		{"zero monthly", func(s *policy.Scope) { s.MonthlyBudget = policy.Limit(0) }, nil, 429, policy.RuleBudgetMonthly},
		{"account daily", func(*policy.Scope) {}, &policy.AccountPolicy{DailyBudget: policy.Limit(usd / 200)}, 429, policy.RuleAccountDaily},
		{"account monthly zero", func(*policy.Scope) {}, &policy.AccountPolicy{MonthlyBudget: policy.Limit(0)}, 429, policy.RuleAccountMonthly},
		{"account max per payment", func(*policy.Scope) {}, &policy.AccountPolicy{MaxPerPayment: policy.Limit(usd / 200)}, 403, policy.RuleMaxPerPayment},
		{"account asset list", func(*policy.Scope) {}, &policy.AccountPolicy{Assets: []string{"eip155:31337/erc20:0x00000000000000000000000000000000000000bb"}}, 403, policy.RuleAssetNotAllowed},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.setScope(c.scope)
			if c.acct != nil {
				if err := agents.NewStore(r.pool).SetAccountPolicy(ctx, r.acct, *c.acct); err != nil {
					t.Fatal(err)
				}
			}
			r.refusedBeforeVault("lim-1", c.code, c.rule)
		})
	}
}
