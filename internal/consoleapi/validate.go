package consoleapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

// Limits on what a write may carry.
const (
	maxBody       = 64 << 10
	maxModels     = 64
	maxTools      = 128
	maxPayees     = 256
	maxEntryLen   = 128
	maxAmountUSD  = 1_000_000
	amountPattern = `^(0|[1-9][0-9]{0,6})(\.[0-9]{1,9})?$`
)

var (
	amountRE = regexp.MustCompile(amountPattern)
	// Tool and model names: what the gateway routes on; a trailing * is a prefix match, "*" alone is any.
	toolRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,126}\*?$`)
	modelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,126}\*?$`)
	// A bank recipient id (Mercury); never 0x..., which is an EVM address.
	bankPayeeRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
)

// apiErr is a refusal with its HTTP status and code; write handlers return it.
type apiErr struct {
	status int
	code   string
	msg    string
}

func (e *apiErr) Error() string { return e.msg }

func bad(format string, a ...any) error {
	return &apiErr{http.StatusBadRequest, "bad_request", fmt.Sprintf(format, a...)}
}

// decodeBody reads one JSON object, refusing unknown fields, trailing data,
// a body over maxBody and a content type that is not JSON.
func decodeBody(r *http.Request, dst any) error {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		return &apiErr{http.StatusUnsupportedMediaType, "unsupported_media_type", "the body must be application/json"}
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return bad("cannot read the body")
	}
	if len(raw) > maxBody {
		return &apiErr{http.StatusRequestEntityTooLarge, "too_large", "the body is over 64 KiB"}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return bad("invalid JSON: %v", err)
	}
	if dec.More() {
		return bad("trailing data after the JSON object")
	}
	return nil
}

// errZeroLimit: in Gate's policy engine 0 means "no limit", so a console
// write may not send 0 and silently get an unlimited budget. "No limit" is null.
var errZeroLimit = errors.New("0 is not accepted: Gate cannot yet enforce a zero limit (0 would mean no limit). Send null for no limit, or kill the agent to stop all spend")

// limit reads an amount field: null is no limit (0 in the engine); a decimal
// USD string above 0 is the limit. A missing field is an error (PUT replaces
// the whole policy).
func limit(name string, raw json.RawMessage) (money.Nanos, error) {
	if raw == nil {
		return 0, bad("%s is required (null for no limit)", name)
	}
	if string(raw) == "null" {
		return 0, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, bad("%s must be a decimal string in USD, e.g. \"12.50\", or null", name)
	}
	if !amountRE.MatchString(s) {
		return 0, bad("%s %q is not a non-negative decimal amount in USD with at most 9 decimals", name, s)
	}
	n, err := money.FromUSD(s)
	if err != nil {
		return 0, bad("%s: %v", name, err)
	}
	if n == 0 {
		return 0, bad("%s: %v", name, errZeroLimit)
	}
	if n > money.Nanos(maxAmountUSD)*1_000_000_000 {
		return 0, bad("%s is over $%d", name, maxAmountUSD)
	}
	return n, nil
}

// list reads an allowlist: an array (maybe empty) of entries that each pass ok.
// Repeats are dropped, the order kept.
func list(name string, raw json.RawMessage, max int, ok func(string) error) ([]string, error) {
	if raw == nil {
		return nil, bad("%s is required (an empty list allows nothing)", name)
	}
	var in []string
	if err := json.Unmarshal(raw, &in); err != nil || in == nil {
		return nil, bad("%s must be an array of strings", name)
	}
	if len(in) > max {
		return nil, bad("%s has %d entries; at most %d", name, len(in), max)
	}
	out := []string{}
	seen := map[string]bool{}
	for _, e := range in {
		if len(e) > maxEntryLen {
			return nil, bad("%s: an entry is longer than %d characters", name, maxEntryLen)
		}
		if err := ok(e); err != nil {
			return nil, bad("%s: %q: %v", name, e, err)
		}
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out, nil
}

func validTool(s string) error {
	if s == "*" || toolRE.MatchString(s) {
		return nil
	}
	return errors.New("not a tool name (letters, digits and . _ : / -, an optional trailing *)")
}

func validModel(s string) error {
	if s == "*" || modelRE.MatchString(s) {
		return nil
	}
	return errors.New("not a model id (letters, digits and . _ : / @ + -, an optional trailing *)")
}

// validPayee: "*" (any), an EVM address in its EIP-55 checksummed form, or a
// bank recipient id.
func validPayee(s string) error {
	switch {
	case s == "*":
		return nil
	case strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X"):
		if !common.IsHexAddress(s) {
			return errors.New("not a 20-byte EVM address")
		}
		if want := common.HexToAddress(s).Hex(); s != want {
			return fmt.Errorf("not EIP-55 checksummed; the checksummed form is %s", want)
		}
		return nil
	case bankPayeeRE.MatchString(s):
		return nil
	}
	return errors.New("not an EVM address or a bank recipient id")
}

// policyEdit is the body of PUT /console/v1/policies/agents/{id}: the whole
// policy, every field present. Amounts are USD decimal strings or null.
type policyEdit struct {
	DailyBudget       json.RawMessage `json:"daily_budget"`
	TaskBudget        json.RawMessage `json:"task_budget"`
	VelocityPerMinute json.RawMessage `json:"velocity_per_minute"`
	ApprovalThreshold json.RawMessage `json:"approval_threshold"`
	Models            json.RawMessage `json:"models"`
	Tools             json.RawMessage `json:"tools"`
	Payees            json.RawMessage `json:"payees"`
	Secrets           json.RawMessage `json:"secrets"`
}

func (e policyEdit) scope() (policy.Scope, error) {
	var sc policy.Scope
	var err error
	for _, f := range []struct {
		name string
		raw  json.RawMessage
		dst  *money.Nanos
	}{{"daily_budget", e.DailyBudget, &sc.DailyBudget}, {"task_budget", e.TaskBudget, &sc.TaskBudget},
		{"velocity_per_minute", e.VelocityPerMinute, &sc.VelocityPerMinute}, {"approval_threshold", e.ApprovalThreshold, &sc.ApprovalThreshold}} {
		if *f.dst, err = limit(f.name, f.raw); err != nil {
			return sc, err
		}
	}
	if sc.Models, err = list("models", e.Models, maxModels, validModel); err != nil {
		return sc, err
	}
	if sc.Tools, err = list("tools", e.Tools, maxTools, validTool); err != nil {
		return sc, err
	}
	if sc.Payees, err = list("payees", e.Payees, maxPayees, validPayee); err != nil {
		return sc, err
	}
	var secrets string
	if e.Secrets == nil || json.Unmarshal(e.Secrets, &secrets) != nil {
		return sc, bad("secrets is required: confirm or block")
	}
	switch secrets {
	case policy.SecretsConfirm:
	case policy.SecretsBlock:
		sc.Secrets = policy.SecretsBlock
	default:
		return sc, bad("secrets must be confirm or block")
	}
	return sc, nil
}
