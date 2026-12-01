package console

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// The wallet tile shows the USDC the gateway's wallet holds on chain, read
// with one eth_call to balanceOf. Only the address is needed: the console
// never loads the private key.

type walletView struct {
	Address string `json:"address"`
	USDC    string `json:"usdc,omitempty"`
	// Saturated: the balance is above what the API's money type holds (about
	// 9.2 billion USDC); USDC shows that largest value, as /console/v1/wallet does.
	Saturated bool      `json:"usdc_saturated,omitempty"`
	Error     string    `json:"error,omitempty"`
	At        time.Time `json:"at"`
}

var walletCache struct {
	sync.Mutex
	v *walletView
}

const walletTTL = 30 * time.Second

func (s *Server) wallet(ctx context.Context) *walletView {
	walletCache.Lock()
	defer walletCache.Unlock()
	if v := walletCache.v; v != nil && v.Address == s.cfg.WalletAddress && time.Since(v.At) < walletTTL {
		return v
	}
	v := &walletView{Address: s.cfg.WalletAddress, At: time.Now().UTC()}
	if s.cfg.RPCURL == "" || s.cfg.USDC == "" {
		v.Error = "no RPC URL or USDC contract configured"
	} else if n, sat, err := s.usdcBalance(ctx); err != nil {
		v.Error = err.Error()
	} else {
		v.USDC, v.Saturated = n, sat
	}
	walletCache.v = v
	return v
}

func (s *Server) usdcBalance(ctx context.Context) (string, bool, error) {
	addr := strings.ToLower(strings.TrimPrefix(s.cfg.WalletAddress, "0x"))
	if !payeeRe.MatchString("0x" + addr) {
		return "", false, fmt.Errorf("wallet address is not a 0x address")
	}
	data := "0x70a08231" + strings.Repeat("0", 24) + addr // balanceOf(address)
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "eth_call",
		"params": []any{map[string]string{"to": s.cfg.USDC, "data": data}, "latest"}})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.RPCURL, bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("rpc: %s", redactURL(err.Error(), s.cfg.RPCURL))
	}
	defer resp.Body.Close()
	var out struct {
		Result string `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", false, fmt.Errorf("rpc: bad answer (HTTP %d)", resp.StatusCode)
	}
	if out.Error != nil {
		return "", false, fmt.Errorf("rpc: %s", out.Error.Message)
	}
	n, ok := new(big.Int).SetString(strings.TrimPrefix(out.Result, "0x"), 16)
	if !ok {
		return "", false, fmt.Errorf("rpc: bad balance %q", out.Result)
	}
	nanos, sat := x402.SaturatingNanosFromAtomic(n)
	return nanos.String(), sat, nil
}

// redactURL keeps an RPC URL, which often carries an API key, out of errors.
func redactURL(msg, u string) string {
	if u == "" {
		return msg
	}
	return strings.ReplaceAll(msg, u, "<rpc url>")
}
