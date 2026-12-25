// Package wallet signs x402 payments. Pay is the only code path that signs,
// and it needs a policy.Allowed (I10). On a real chain only QuorumVault signs
// (VaultSigner); the local-key Wallet exists only for the in-process simulated
// chain, where nothing has on-chain value.
package wallet

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/x402"
)

// ErrRefusedChain: the signer refuses this chain id. A local key signs only
// on the in-process simulated chain (1337); every real chain signs through
// QuorumVault (84532 Base Sepolia, 31337 local anvil, 1337 in tests, or 8453
// Base mainnet when VaultConfig.AllowMainnet says so).
var ErrRefusedChain = errors.New("wallet: refusing to start, chain id not allowed: a local key signs only on 1337 (simulated chain), QuorumVault on 84532, 31337 or 1337, and on 8453 (Base mainnet) only with " + x402.EnvAllowMainnet + "=1")

// DefaultMaxTx is the wallet's own per-transaction cap, in Nanos ($1.00).
// It is deliberately independent of policy (I10, defence in depth): if the
// policy engine or its store were wrong, wrongly bypassed or replaced, the
// signer still refuses a single payment above this number.
const DefaultMaxTx = money.Nanos(1_000_000_000)

// ErrOverTxCap: the payment is above the wallet's own per-transaction cap.
var ErrOverTxCap = errors.New("wallet: amount is above the wallet's per-transaction cap")

type Wallet struct {
	key     *ecdsa.PrivateKey
	chainID uint64
	maxTx   money.Nanos
	signs   atomic.Int64 // test hook for I10: how many signatures were produced
	now     func() time.Time
}

// New builds a local-key wallet. The chain id check is the guard that keeps a
// local key off every real chain, testnets included: only the simulated chain
// (x402.LocalChainID) is accepted.
func New(key *ecdsa.PrivateKey, chainID uint64) (*Wallet, error) {
	if chainID != x402.LocalChainID {
		return nil, ErrRefusedChain
	}
	if key == nil {
		return nil, errors.New("wallet: no key")
	}
	return &Wallet{key: key, chainID: chainID, maxTx: DefaultMaxTx, now: time.Now}, nil
}

// SetMaxTx sets the per-transaction cap. A value <= 0 is ignored: the cap
// cannot be switched off, only moved.
func (w *Wallet) SetMaxTx(n money.Nanos) {
	if n > 0 {
		w.maxTx = n
	}
}

// MaxTx is the per-transaction cap.
func (w *Wallet) MaxTx() money.Nanos { return w.maxTx }

// The key must never reach a log line, a %v, a JSON body or a panic message.
// Wallet holds it in an unexported field and these methods make the common
// formatting paths print only the address.
func (w *Wallet) String() string   { return "wallet(" + w.Address().Hex() + ")" }
func (w *Wallet) GoString() string { return w.String() }
func (w *Wallet) LogValue() slog.Value {
	return slog.StringValue(w.String())
}

// SetClock is for tests.
func (w *Wallet) SetClock(f func() time.Time) { w.now = f }

func (w *Wallet) Address() common.Address { return crypto.PubkeyToAddress(w.key.PublicKey) }
func (w *Wallet) Network() string         { return "eip155:" + strconv.FormatUint(w.chainID, 10) }

// SignCount is how many signatures this wallet ever produced.
func (w *Wallet) SignCount() int64 { return w.signs.Load() }

// Pending is an authorization that has been built and approved but not signed.
// Splitting Prepare from Sign lets the gateway record the authorization on the
// ledger hold BEFORE any signature exists: once signed, the chain decides
// whether money moved, and the reconciler needs the handle to ask it. Its
// fields are unexported, so a Pending only comes from Prepare (which needs an
// Allowed), keeping I10.
type Pending struct {
	auth   x402.Auth
	dom    x402.Domain
	req    x402.Requirements
	res    x402.Resource
	holdID string
	by     any         // the signer that prepared it: only that signer signs it
	signed atomic.Bool // set by the first Sign/SignFor: one signature (and one credential) per nonce
}

// ErrAlreadySigned: this Pending was already signed (or sent to Vault) once.
var ErrAlreadySigned = errors.New("wallet: this authorization was already signed once")

// claim marks p signed; false when it already was.
func (p *Pending) claim() bool { return p.signed.CompareAndSwap(false, true) }

// Ref is the opaque string to store on the hold before signing.
func (p *Pending) Ref() string { return x402.NewAuthRef(p.auth, p.dom).Encode() }

// Prepare checks the request against what policy approved (payee, amount,
// network) and builds the authorization, with the nonce derived from the hold
// id (I11). It does not sign.
func (w *Wallet) Prepare(ctx context.Context, allowed policy.Allowed, holdID string, res x402.Resource, req x402.Requirements) (*Pending, error) {
	amt, err := checkAllowed(ctx, allowed, holdID, req, w.Network(), w.maxTx, nil)
	if err != nil {
		return nil, err
	}
	now := w.now().Unix()
	a := x402.Auth{From: w.Address(), To: common.HexToAddress(req.PayTo), Value: amt,
		ValidAfter: big.NewInt(now - 10), ValidBefore: big.NewInt(now + int64(req.MaxTimeoutSeconds)),
		Nonce: x402.PaymentNonce(holdID)}
	dom := x402.Domain{Name: req.Extra.Name, Version: req.Extra.Version, ChainID: new(big.Int).SetUint64(w.chainID),
		Contract: common.HexToAddress(req.Asset)}
	return &Pending{auth: a, dom: dom, req: req, res: res, holdID: holdID, by: w}, nil
}

// checkAllowed is every check both signers run before an authorization is
// built: the request against what policy approved (payee, amount, network),
// the signer's own per-transaction cap, and, last, spending the Allowed on
// this hold (I10). pre (may be nil) runs after the cap and before the Allowed
// is spent, for a signer's own refusals that must not burn the approval.
func checkAllowed(ctx context.Context, allowed policy.Allowed, holdID string, req x402.Requirements, network string, maxTx money.Nanos, pre func() error) (*big.Int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !allowed.Valid() {
		return nil, errors.New("wallet: payment was not approved by policy")
	}
	ar := allowed.Request()
	if req.Network != network || ar.Network != req.Network {
		return nil, fmt.Errorf("wallet: network %q is not this wallet's %q", req.Network, network)
	}
	if !common.IsHexAddress(req.PayTo) || !strings.EqualFold(ar.Payee, req.PayTo) {
		return nil, errors.New("wallet: payee differs from the one policy approved")
	}
	amt, ok := new(big.Int).SetString(req.Amount, 10)
	if !ok || amt.Sign() <= 0 {
		return nil, errors.New("wallet: bad amount")
	}
	if n, ok := x402.NanosFromAtomic(amt); !ok || n != ar.Amount { // checked: no overflow
		return nil, errors.New("wallet: amount differs from the one policy approved")
	}
	if !common.IsHexAddress(req.Asset) || holdID == "" {
		return nil, errors.New("wallet: bad asset or hold id")
	}
	// Second, independent cap (I10): checked before the approval is spent, and
	// on the signer's own number, not on anything policy decided.
	if n, _ := x402.NanosFromAtomic(amt); n > maxTx {
		return nil, fmt.Errorf("%w (%s > %s)", ErrOverTxCap, n, maxTx)
	}
	if pre != nil {
		if err := pre(); err != nil {
			return nil, err
		}
	}
	// Last check, so a Prepare that failed above does not burn the approval:
	// spend it, tied to this hold. A second Prepare with the same Allowed, or
	// with another hold id, stops here (I10).
	if err := allowed.Use(holdID); err != nil {
		return nil, fmt.Errorf("wallet: %w", err)
	}
	return amt, nil
}

// Sign signs exactly the values Prepare built and Ref reported.
func (w *Wallet) Sign(p *Pending) (x402.PaymentPayload, error) {
	var zero x402.PaymentPayload
	if p == nil || p.by != w {
		return zero, errors.New("wallet: nothing prepared by this wallet")
	}
	if !p.claim() {
		return zero, ErrAlreadySigned
	}
	w.signs.Add(1)
	sig, err := x402.Sign(w.key, x402.Digest(p.dom, p.auth))
	if err != nil {
		return zero, err
	}
	return p.payload("0x" + common.Bytes2Hex(sig)), nil
}

// payload is the x402 wire form for a signature over p: the same for both
// signers, so a paid tool cannot tell them apart.
func (p *Pending) payload(sigHex string) x402.PaymentPayload {
	r := p.res
	return x402.PaymentPayload{X402Version: x402.Version, Resource: &r, Accepted: p.req,
		Payload: x402.Payload{Signature: sigHex, Authorization: p.auth.Wire()}}
}

// SignFor is Sign behind the Signer interface. The local key needs nothing
// from the decision, and there is no Vault attempt to report.
func (w *Wallet) SignFor(_ context.Context, p *Pending, _ Decision) (x402.PaymentPayload, *Attempt, error) {
	pl, err := w.Sign(p)
	return pl, nil, err
}

// Pay is Prepare then Sign, for callers that do not need to record the
// authorization first.
func (w *Wallet) Pay(ctx context.Context, allowed policy.Allowed, holdID string, res x402.Resource, req x402.Requirements) (x402.PaymentPayload, error) {
	p, err := w.Prepare(ctx, allowed, holdID, res, req)
	if err != nil {
		return x402.PaymentPayload{}, err
	}
	return w.Sign(p)
}

// Nanos converts USDC atomic units to Nanos (overflow checked).
func Nanos(atomic *big.Int) (money.Nanos, bool) { return x402.NanosFromAtomic(atomic) }
