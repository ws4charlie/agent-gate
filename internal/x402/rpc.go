package x402

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

// DialRPC connects to a public chain's JSON-RPC endpoint. A provider's URL
// carries its API key, and go-ethereum's errors name the URL (*url.Error) or
// repeat the provider's answer, so every error of the returned client, and of
// the dial itself, is printed without any part of the URL. That matters
// beyond the logs: the paid tool puts a failed check's error in its 402.
func DialRPC(ctx context.Context, raw string) (Client, error) {
	cl, err := ethclient.DialContext(ctx, raw)
	if err != nil {
		return nil, scrubErr(err, raw)
	}
	return &scrubbedClient{c: cl, url: raw}, nil
}

// scrubbedErr prints an RPC error without the URL. Unwrap keeps errors.Is and
// errors.As working (ethereum.NotFound, context.DeadlineExceeded); code that
// prints must print this error, not what it unwraps to.
type scrubbedErr struct {
	msg string
	err error
}

func (e *scrubbedErr) Error() string { return e.msg }
func (e *scrubbedErr) Unwrap() error { return e.err }

func scrubErr(err error, raw string) error {
	if err == nil {
		return nil
	}
	return &scrubbedErr{msg: ScrubURL(err, raw), err: err}
}

// ScrubURL is an error's text without the RPC URL raw: a transport error
// names the URL it failed on, and a provider's URL carries its API key.
func ScrubURL(err error, raw string) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	msg := err.Error()
	if raw == "" {
		return msg
	}
	msg = strings.ReplaceAll(msg, raw, "[rpc url]")
	u, perr := url.Parse(raw)
	if perr != nil {
		// The parser quotes the piece it could not read (a port, an escape),
		// and there is no telling which piece holds the key.
		return "the RPC URL is not a valid URL"
	}
	if u.Path != "" && u.Path != "/" {
		msg = strings.ReplaceAll(msg, u.Path, "/[redacted]")
	}
	if u.RawQuery != "" {
		msg = strings.ReplaceAll(msg, u.RawQuery, "[redacted]")
	}
	// A provider's answer may quote the key alone, without the path or
	// parameter around it. Short pieces (v2) are not keys.
	parts := strings.Split(u.Path, "/")
	for _, vs := range u.Query() {
		parts = append(parts, vs...)
	}
	for _, p := range parts {
		if len(p) >= 8 {
			msg = strings.ReplaceAll(msg, p, "[redacted]")
		}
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
	// A dial error names host:port; some providers put an account name in
	// the host. Nothing of the URL is printed.
	for _, h := range []string{u.Host, u.Hostname()} {
		if h != "" {
			msg = strings.ReplaceAll(msg, h, "[rpc host]")
		}
	}
	return msg
}

// scrubbedClient is a Client whose errors never print the node's URL. It
// embeds nothing, so a method added to Client does not compile until it is
// scrubbed here too.
type scrubbedClient struct {
	c   Client
	url string
}

func scrub[T any](c *scrubbedClient, v T, err error) (T, error) { return v, scrubErr(err, c.url) }

func (c *scrubbedClient) ChainID(ctx context.Context) (*big.Int, error) {
	v, err := c.c.ChainID(ctx)
	return scrub(c, v, err)
}
func (c *scrubbedClient) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	v, err := c.c.HeaderByNumber(ctx, n)
	return scrub(c, v, err)
}
func (c *scrubbedClient) BalanceAt(ctx context.Context, a common.Address, n *big.Int) (*big.Int, error) {
	v, err := c.c.BalanceAt(ctx, a, n)
	return scrub(c, v, err)
}
func (c *scrubbedClient) StorageAt(ctx context.Context, a common.Address, k common.Hash, n *big.Int) ([]byte, error) {
	v, err := c.c.StorageAt(ctx, a, k, n)
	return scrub(c, v, err)
}
func (c *scrubbedClient) CodeAt(ctx context.Context, a common.Address, n *big.Int) ([]byte, error) {
	v, err := c.c.CodeAt(ctx, a, n)
	return scrub(c, v, err)
}
func (c *scrubbedClient) NonceAt(ctx context.Context, a common.Address, n *big.Int) (uint64, error) {
	v, err := c.c.NonceAt(ctx, a, n)
	return scrub(c, v, err)
}
func (c *scrubbedClient) CallContract(ctx context.Context, m ethereum.CallMsg, n *big.Int) ([]byte, error) {
	v, err := c.c.CallContract(ctx, m, n)
	return scrub(c, v, err)
}
func (c *scrubbedClient) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	return scrubErr(c.c.SendTransaction(ctx, tx), c.url)
}
func (c *scrubbedClient) SuggestGasTipCap(ctx context.Context) (*big.Int, error) {
	v, err := c.c.SuggestGasTipCap(ctx)
	return scrub(c, v, err)
}
func (c *scrubbedClient) PendingBalanceAt(ctx context.Context, a common.Address) (*big.Int, error) {
	v, err := c.c.PendingBalanceAt(ctx, a)
	return scrub(c, v, err)
}
func (c *scrubbedClient) PendingStorageAt(ctx context.Context, a common.Address, k common.Hash) ([]byte, error) {
	v, err := c.c.PendingStorageAt(ctx, a, k)
	return scrub(c, v, err)
}
func (c *scrubbedClient) PendingCodeAt(ctx context.Context, a common.Address) ([]byte, error) {
	v, err := c.c.PendingCodeAt(ctx, a)
	return scrub(c, v, err)
}
func (c *scrubbedClient) PendingNonceAt(ctx context.Context, a common.Address) (uint64, error) {
	v, err := c.c.PendingNonceAt(ctx, a)
	return scrub(c, v, err)
}
func (c *scrubbedClient) PendingTransactionCount(ctx context.Context) (uint, error) {
	v, err := c.c.PendingTransactionCount(ctx)
	return scrub(c, v, err)
}
func (c *scrubbedClient) TransactionByHash(ctx context.Context, h common.Hash) (*types.Transaction, bool, error) {
	tx, pending, err := c.c.TransactionByHash(ctx, h)
	return tx, pending, scrubErr(err, c.url)
}
func (c *scrubbedClient) TransactionReceipt(ctx context.Context, h common.Hash) (*types.Receipt, error) {
	v, err := c.c.TransactionReceipt(ctx, h)
	return scrub(c, v, err)
}
func (c *scrubbedClient) EstimateGas(ctx context.Context, m ethereum.CallMsg) (uint64, error) {
	v, err := c.c.EstimateGas(ctx, m)
	return scrub(c, v, err)
}
func (c *scrubbedClient) SubscribeTransactionReceipts(ctx context.Context, q *ethereum.TransactionReceiptsQuery, ch chan<- []*types.Receipt) (ethereum.Subscription, error) {
	v, err := c.c.SubscribeTransactionReceipts(ctx, q, ch)
	return scrub(c, v, err)
}
