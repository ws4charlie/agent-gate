package x402

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// settleNotes is what EthChain.Settle saw while it settled one payment. It
// travels in the context, so the Chain interface stays as it is, and it is
// only a record: nothing decides by it.
type settleNotes struct {
	ran       bool      // an EthChain settled with these notes; false = nothing is known
	submitted time.Time // just before SendTransaction; zero = the transaction was never handed over
	rpcErrors int
}

type settleNotesKey struct{}

func withSettleNotes(ctx context.Context) (context.Context, *settleNotes) {
	n := &settleNotes{}
	return context.WithValue(ctx, settleNotesKey{}, n), n
}

// notesFrom never returns nil: without notes in ctx it returns ones nobody reads.
func notesFrom(ctx context.Context) *settleNotes {
	if n, ok := ctx.Value(settleNotesKey{}).(*settleNotes); ok {
		return n
	}
	return &settleNotes{}
}

// rpc counts a failed JSON-RPC call and returns its error unchanged. A revert
// is the contract's answer, not a failure of the node.
func (n *settleNotes) rpc(err error) error {
	if err != nil && !isRevert(err) && n.rpcErrors < MaxToolRPCErrors {
		n.rpcErrors++
	}
	return err
}

func isRevert(err error) bool {
	var ec interface{ ErrorCode() int }
	if errors.As(err, &ec) && ec.ErrorCode() == 3 { // geth's code for a reverted call
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "execution reverted")
}

// extensionKey is this project's entry in a settle response's extensions.
const extensionKey = "agentgate"

const (
	extSubmittedAt = "submittedAtMicros" // Unix time in microseconds
	extRPCErrors   = "rpcErrors"
)

// MaxToolRPCErrors is the largest RPC error count sent or accepted.
const MaxToolRPCErrors = 10_000

// MaxSubmitSkew is how far ahead of the gateway's clock a seller's submit time may be.
const MaxSubmitSkew = 5 * time.Second

// extensions is the settle response's extensions, nil when nothing is known.
func (n *settleNotes) extensions() json.RawMessage {
	if !n.ran {
		return nil
	}
	m := map[string]int64{extRPCErrors: int64(n.rpcErrors)}
	if !n.submitted.IsZero() {
		m[extSubmittedAt] = n.submitted.UnixMicro()
	}
	b, _ := json.Marshal(map[string]any{extensionKey: m})
	return b
}

// ToolNotes reads what the seller says about its settlement: when it was about
// to send the transaction, and how many of its RPC calls failed. Any seller
// can write anything here, so each value is judged alone and dropped (nil)
// unless it is a whole number in range: the time between start (the request's)
// and now + MaxSubmitSkew, the count between 0 and MaxToolRPCErrors.
func (r SettleResponse) ToolNotes(start, now time.Time) (submitted *time.Time, rpcErrors *int) {
	var ext map[string]json.RawMessage
	if json.Unmarshal(r.Extensions, &ext) != nil {
		return nil, nil
	}
	var f map[string]json.RawMessage
	if json.Unmarshal(ext[extensionKey], &f) != nil {
		return nil, nil
	}
	num := func(k string) *int64 {
		var n *int64
		if json.Unmarshal(f[k], &n) != nil {
			return nil
		}
		return n
	}
	if n := num(extSubmittedAt); n != nil {
		if at := time.UnixMicro(*n); !at.Before(start) && !at.After(now.Add(MaxSubmitSkew)) {
			submitted = &at
		}
	}
	if n := num(extRPCErrors); n != nil && *n >= 0 && *n <= MaxToolRPCErrors {
		c := int(*n)
		rpcErrors = &c
	}
	return submitted, rpcErrors
}
