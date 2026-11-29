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
	maxAssets     = 64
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

// limit reads an amount field: null is no limit (nil); a decimal USD string
// is the limit, and "0" is a real limit of zero (nothing may be spent). A
// missing field is an error (PUT replaces the whole policy).
func limit(name string, raw json.RawMessage) (*money.Nanos, error) {
	if raw == nil {
		return nil, bad("%s is required (null for no limit, \"0\" for none at all)", name)
	}
	if string(raw) == "null" {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, bad("%s must be a decimal string in USD, e.g. \"12.50\", or null", name)
	}
	if !amountRE.MatchString(s) {
		return nil, bad("%s %q is not a non-negative decimal amount in USD with at most 9 decimals", name, s)
	}
	n, err := money.FromUSD(s)
	if err != nil {
		return nil, bad("%s: %v", name, err)
	}
	if n > money.Nanos(maxAmountUSD)*1_000_000_000 {
		return nil, bad("%s is over $%d", name, maxAmountUSD)
	}
	return policy.Limit(n), nil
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

// validAsset: a CAIP-19 id (eip155:<chain id>/erc20:<0x contract>) or the
// pair eip155:<chain id>:<0x contract>. It is stored in its canonical form.
func validAsset(s string) error {
	if _, err := policy.CanonicalAsset(s); err != nil {
		return errors.New("not an asset: want eip155:<chain id>/erc20:<0x contract> or eip155:<chain id>:<0x contract>")
	}
	return nil
}

// assets reads an asset allowlist and returns it in canonical form.
func assets(raw json.RawMessage) ([]string, error) {
	in, err := list("assets", raw, maxAssets, validAsset)
	if err != nil {
		return nil, err
	}
	out := []string{}
	seen := map[string]bool{}
	for _, a := range in {
		c, _ := policy.CanonicalAsset(a)
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out, nil
}

// limitFields is the limit part of a policy body, shared by agents and
// accounts. Every field is required; null is no limit.
type limitFields struct {
	DailyBudget       json.RawMessage `json:"daily_budget"`
	MonthlyBudget     json.RawMessage `json:"monthly_budget"`
	TaskBudget        json.RawMessage `json:"task_budget"`
	VelocityPerMinute json.RawMessage `json:"velocity_per_minute"`
	ApprovalThreshold json.RawMessage `json:"approval_threshold"`
	MaxPerPayment     json.RawMessage `json:"max_per_payment"`
}

type limitSet struct{ daily, monthly, task, velocity, approval, maxPay *money.Nanos }

func (l limitFields) read() (limitSet, error) {
	var out limitSet
	var err error
	for _, f := range []struct {
		name string
		raw  json.RawMessage
		dst  **money.Nanos
	}{{"daily_budget", l.DailyBudget, &out.daily}, {"monthly_budget", l.MonthlyBudget, &out.monthly},
		{"task_budget", l.TaskBudget, &out.task}, {"velocity_per_minute", l.VelocityPerMinute, &out.velocity},
		{"approval_threshold", l.ApprovalThreshold, &out.approval}, {"max_per_payment", l.MaxPerPayment, &out.maxPay}} {
		if *f.dst, err = limit(f.name, f.raw); err != nil {
			return out, err
		}
	}
	return out, nil
}

// policyEdit is the body of PUT /console/v1/policies/agents/{id}: the whole
// policy, every field present. Amounts are USD decimal strings or null.
type policyEdit struct {
	limitFields
	Models  json.RawMessage `json:"models"`
	Tools   json.RawMessage `json:"tools"`
	Payees  json.RawMessage `json:"payees"`
	Assets  json.RawMessage `json:"assets"`
	Secrets json.RawMessage `json:"secrets"`
}

// apply writes the fields this body carries onto the stored scope, after
// every one of them is valid; a field of policy.Scope that the body does not
// carry stays as stored (TestPolicyEditCoversTheScope keeps that list empty
// today). Nothing is changed when a field is invalid.
func (e policyEdit) apply(cur *policy.Scope) error {
	sc, err := e.read()
	if err != nil {
		return err
	}
	cur.DailyBudget, cur.MonthlyBudget, cur.TaskBudget = sc.DailyBudget, sc.MonthlyBudget, sc.TaskBudget
	cur.VelocityPerMinute, cur.ApprovalThreshold, cur.MaxPerPayment = sc.VelocityPerMinute, sc.ApprovalThreshold, sc.MaxPerPayment
	cur.Models, cur.Tools, cur.Payees, cur.Assets, cur.Secrets = sc.Models, sc.Tools, sc.Payees, sc.Assets, sc.Secrets
	return nil
}

// read validates the body into the fields it carries.
func (e policyEdit) read() (policy.Scope, error) {
	var sc policy.Scope
	l, err := e.limitFields.read()
	if err != nil {
		return sc, err
	}
	sc.DailyBudget, sc.MonthlyBudget, sc.TaskBudget = l.daily, l.monthly, l.task
	sc.VelocityPerMinute, sc.ApprovalThreshold, sc.MaxPerPayment = l.velocity, l.approval, l.maxPay
	if sc.Models, err = list("models", e.Models, maxModels, validModel); err != nil {
		return sc, err
	}
	if sc.Tools, err = list("tools", e.Tools, maxTools, validTool); err != nil {
		return sc, err
	}
	if sc.Payees, err = list("payees", e.Payees, maxPayees, validPayee); err != nil {
		return sc, err
	}
	if sc.Assets, err = assets(e.Assets); err != nil {
		return sc, err
	}
	if len(sc.Assets) == 0 {
		sc.Assets = nil // stored absent: any asset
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

// accountPolicyEdit is the body of PUT /console/v1/policies/accounts/{id}:
// the whole account policy, every field present. Lists may be empty, which
// adds no restriction over the agents' own.
type accountPolicyEdit struct {
	limitFields
	Models json.RawMessage `json:"models"`
	Tools  json.RawMessage `json:"tools"`
	Payees json.RawMessage `json:"payees"`
	Assets json.RawMessage `json:"assets"`
}

func (e accountPolicyEdit) policy() (policy.AccountPolicy, error) {
	var ap policy.AccountPolicy
	l, err := e.limitFields.read()
	if err != nil {
		return ap, err
	}
	ap.DailyBudget, ap.MonthlyBudget, ap.TaskBudget = l.daily, l.monthly, l.task
	ap.VelocityPerMinute, ap.ApprovalThreshold, ap.MaxPerPayment = l.velocity, l.approval, l.maxPay
	if ap.Models, err = list("models", e.Models, maxModels, validModel); err != nil {
		return ap, err
	}
	if ap.Tools, err = list("tools", e.Tools, maxTools, validTool); err != nil {
		return ap, err
	}
	if ap.Payees, err = list("payees", e.Payees, maxPayees, validPayee); err != nil {
		return ap, err
	}
	if ap.Assets, err = assets(e.Assets); err != nil {
		return ap, err
	}
	// Empty lists are stored absent: the same policy has one form, so one version.
	for _, l := range []*[]string{&ap.Models, &ap.Tools, &ap.Payees, &ap.Assets} {
		if len(*l) == 0 {
			*l = nil
		}
	}
	return ap, nil
}
