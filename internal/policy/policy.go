// Package policy is the decision engine of "custody for agents": one pure
// function, Evaluate, that sits in front of model calls, tool calls and
// payments.
//
// Evaluate does no I/O. The caller (the server) loads a Snapshot of the
// agent's scope and counters, asks for a Decision, and records it. Pure means
// every rule and every collision between rules is a table test, and the same
// answer comes out whatever the database is doing.
//
// Rule order is fixed. The first rule that fires decides, so a request that
// breaks two rules always reports the earlier one:
//
//  1. kill / revoke    agent_killed, agent_revoked (then invalid_request)
//  2. allowlists       scope_tool, scope_model, scope_payee, asset_not_allowed
//  3. registry         registry_unapproved (only when the gateway's registry check is on)
//  4. max per payment  max_per_payment (payments only)
//  5. velocity         velocity
//  6. task budget      budget_task
//  7. daily budget     budget_daily
//  8. monthly budget   budget_monthly
//  9. account budgets  account_budget_daily, account_budget_monthly
//  10. approval        approval_threshold (RequireApproval, not Deny)
//
// Why this order: a dead credential must never learn anything else about the
// policy; "you may not do that at all" (allowlists, the per-payment cap)
// outranks "not right now" (velocity, budgets), and the narrower window comes
// before the wider one; and a human is only asked about requests that are
// otherwise allowed, so an approver never sees a request that was going to be
// refused anyway.
//
// Limits. A limit is a *money.Nanos: nil means "no limit", and any value,
// 0 included, is enforced (0 means nothing may be spent). Before migration
// 0017 a stored 0 meant "no limit"; that migration rewrote every such 0 to an
// absent field, so behaviour did not change.
//
// Account policy. An agent's account may carry its own policy (AccountPolicy).
// The effective limit is the stricter of the agent's and the account's: the
// per-request limits (max per payment, approval threshold) and the agent's own
// windows (velocity, task) use the smaller of the two; the account's daily and
// monthly budgets are separate windows that count every agent of the account
// together (rules 9). An account allowlist is a ceiling: an empty one adds no
// restriction, a non-empty one must also match.
//
// Windows. A day is a UTC calendar day and a month is a UTC calendar month.
//
// The snapshot counters are a read, so Evaluate alone cannot enforce a budget
// against concurrent requests (I5 for budgets). Enforcement is the conditional
// UPDATE in agents.Store.Charge; Evaluate gives the precise rule id and a
// cheap early refusal.
//
// I10 (screen before sign): Allowed has unexported fields, so code outside this
// package cannot build one. The only source of an Allowed is a Decision from
// Evaluate. The wallet's signing path takes an Allowed and spends it with
// Use, so "signing without screening", and screening once and signing twice,
// do not compile or do not run.
package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/ws4charlie/agent-gate/internal/money"
)

// Kind is what the request wants to do.
type Kind string

const (
	KindModel   Kind = "model"
	KindTool    Kind = "tool"
	KindPayment Kind = "payment"
)

// Status of an agent credential.
type Status string

const (
	StatusActive  Status = "active"
	StatusKilled  Status = "killed"  // kill switch; reversible with `kill --resume`
	StatusRevoked Status = "revoked" // permanent
)

// Scope is what one agent credential may do. A nil limit means "no limit"
// and a set one is enforced, 0 included. An empty model, tool or payee list
// means "nothing allowed" (default-deny), so a payee list must be written down
// before an agent can pay anyone. An empty asset list means "any asset", as
// before asset allowlists existed.
type Scope struct {
	Models []string `json:"models"` // exact names or a trailing * ("claude-*", "*")
	Tools  []string `json:"tools"`
	Payees []string `json:"payees"` // 0x addresses, compared case-insensitively
	// Assets are the on-chain assets a payment may use, as canonical CAIP-19
	// ids (CanonicalAsset). Empty: any asset.
	Assets []string `json:"assets,omitempty"`

	DailyBudget       *money.Nanos `json:"daily_budget_nanos,omitempty"`        // per UTC day
	MonthlyBudget     *money.Nanos `json:"monthly_budget_nanos,omitempty"`      // per UTC calendar month
	TaskBudget        *money.Nanos `json:"task_budget_nanos,omitempty"`         // per X-AgentGate-Task
	VelocityPerMinute *money.Nanos `json:"velocity_per_minute_nanos,omitempty"` // sliding 60s window
	ApprovalThreshold *money.Nanos `json:"approval_threshold_nanos,omitempty"`  // a single request above this needs a human
	MaxPerPayment     *money.Nanos `json:"max_per_payment_nanos,omitempty"`     // a single payment, any rail, above this is refused

	// Schema is the scope format that wrote this scope: ScopeSchema for every
	// writer since migration 0017. A scope without it (0) was written by an
	// older writer, for which a limit of 0 meant "no limit"; DecodeScope reads
	// it that way. Writers set it with Stamp.
	Schema int `json:"schema,omitempty"`

	// Secrets says what happens when a tool call carries a key or password:
	// SecretsConfirm (the default, "") holds it and tells the agent, which may
	// resend it with a confirm code; SecretsBlock refuses it outright.
	Secrets string `json:"secrets,omitempty"`
}

// Values of Scope.Secrets.
const (
	SecretsConfirm = "confirm"
	SecretsBlock   = "block"
)

// SecretMode is Secrets with the default filled in.
func (s Scope) SecretMode() string {
	if s.Secrets == SecretsBlock {
		return SecretsBlock
	}
	return SecretsConfirm
}

// ScopeSchema is the scope format of migration 0017: an absent limit is no
// limit and a stored 0 is a real zero.
const ScopeSchema = 17

// Stamp marks the scope as written in the current format. Every writer calls
// it right before storing a scope.
func (s *Scope) Stamp() { s.Schema = ScopeSchema }

// DecodeScope reads a stored scope. A scope without the schema marker was
// written by a writer from before migration 0017 (an old binary still running
// during a deploy, say), for which a limit of 0 or less meant "no limit": such
// limits are read as nil and named in legacy, so the caller can log a warning.
// A marked scope is read as written, so a 0 there is a real zero.
func DecodeScope(b []byte) (sc Scope, legacy []string, err error) {
	if err := json.Unmarshal(b, &sc); err != nil {
		return Scope{}, nil, err
	}
	if sc.Schema >= ScopeSchema {
		return sc, nil, nil
	}
	for _, f := range []struct {
		name string
		l    **money.Nanos
	}{{"daily_budget_nanos", &sc.DailyBudget}, {"monthly_budget_nanos", &sc.MonthlyBudget}, {"task_budget_nanos", &sc.TaskBudget},
		{"velocity_per_minute_nanos", &sc.VelocityPerMinute}, {"approval_threshold_nanos", &sc.ApprovalThreshold},
		{"max_per_payment_nanos", &sc.MaxPerPayment}} {
		if *f.l != nil && **f.l <= 0 {
			*f.l = nil
			legacy = append(legacy, f.name)
		}
	}
	return sc, legacy, nil
}

// AccountPolicy is the policy of a ledger account, applied to every agent of
// that account on top of the agent's own Scope (see "Account policy" above).
// Limits: nil is no limit, any value is enforced. Lists: empty adds no
// restriction; a non-empty list must also match.
type AccountPolicy struct {
	Models []string `json:"models,omitempty"`
	Tools  []string `json:"tools,omitempty"`
	Payees []string `json:"payees,omitempty"`
	Assets []string `json:"assets,omitempty"`

	DailyBudget       *money.Nanos `json:"daily_budget_nanos,omitempty"`        // all of the account's agents, per UTC day
	MonthlyBudget     *money.Nanos `json:"monthly_budget_nanos,omitempty"`      // all of the account's agents, per UTC month
	TaskBudget        *money.Nanos `json:"task_budget_nanos,omitempty"`         // applies to each agent separately: caps the agent's own task budget
	VelocityPerMinute *money.Nanos `json:"velocity_per_minute_nanos,omitempty"` // applies to each agent separately: not pooled across the account
	ApprovalThreshold *money.Nanos `json:"approval_threshold_nanos,omitempty"`
	MaxPerPayment     *money.Nanos `json:"max_per_payment_nanos,omitempty"`
}

// Limit returns a set limit of n (0 included: nothing may be spent).
func Limit(n money.Nanos) *money.Nanos { return &n }

// Stricter is the smaller of two limits; nil is no limit.
func Stricter(a, b *money.Nanos) *money.Nanos {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case *b < *a:
		return b
	}
	return a
}

// Over reports whether total breaks limit l: never for no limit (nil).
func Over(l *money.Nanos, total money.Nanos) bool { return l != nil && total > *l }

// EffectiveTask, EffectiveVelocity, EffectiveApproval and EffectiveMaxPerPayment
// are the stricter of the agent's and the account's limit. The agent's own
// windows are checked against them; Charge uses the same helpers.
func EffectiveTask(s Scope, a AccountPolicy) *money.Nanos {
	return Stricter(s.TaskBudget, a.TaskBudget)
}
func EffectiveVelocity(s Scope, a AccountPolicy) *money.Nanos {
	return Stricter(s.VelocityPerMinute, a.VelocityPerMinute)
}
func EffectiveApproval(s Scope, a AccountPolicy) *money.Nanos {
	return Stricter(s.ApprovalThreshold, a.ApprovalThreshold)
}
func EffectiveMaxPerPayment(s Scope, a AccountPolicy) *money.Nanos {
	return Stricter(s.MaxPerPayment, a.MaxPerPayment)
}

// DefaultScope is what a migrated T2 API key gets: any model, any tool, no
// limits, no payees (so no payments until someone lists a payee).
func DefaultScope() Scope { return Scope{Models: []string{"*"}, Tools: []string{"*"}} }

// Request is one thing an agent wants to do.
type Request struct {
	AgentID string
	Kind    Kind
	Model   string // KindModel
	Tool    string // KindTool, KindPayment
	Payee   string // KindPayment: 0x address
	Network string // KindPayment
	// Asset is the on-chain asset a payment uses, as a canonical CAIP-19 id
	// (AssetID). "" for a rail that has no on-chain asset (the bank rail); the
	// x402 path always sets it and refuses requirements it cannot name.
	Asset  string
	Amount money.Nanos
	TaskID string // "" is the shared default task

	// HoldID is the ledger hold that funds a payment. It binds the Allowed
	// to that hold (single use, I10).
	HoldID string
	// Approved is set by the caller only after a human approved exactly this
	// request (approval store, fingerprint checked). It skips rule 5 and
	// nothing else: an approval never lifts a scope, budget or velocity limit.
	Approved bool
}

// Snapshot is the read-only state Evaluate needs.
type Snapshot struct {
	AgentID       string
	Status        Status
	Scope         Scope
	DailySpent    money.Nanos // today (UTC), held plus settled
	MonthlySpent  money.Nanos // this UTC calendar month
	TaskSpent     money.Nanos // for Request.TaskID
	VelocitySpent money.Nanos // last 60 seconds

	// Account is the policy of the agent's account (zero value: none), and the
	// account's windows count every agent of the account.
	Account             AccountPolicy
	AccountDailySpent   money.Nanos
	AccountMonthlySpent money.Nanos

	// Registry is the AI Registry state of the model or tool the request names.
	// The caller fills it; Evaluate does no lookup.
	Registry RegistryCheck
}

// RegistryCheck is the registry state of the item a request names. With On
// false the registry rule is skipped (the gateway's check is off). Status is
// the item's registry status; "" means there is no entry. Only "approved" passes.
type RegistryCheck struct {
	On     bool
	Status string
}

// RegistryApproved is the one status that passes the registry rule.
const RegistryApproved = "approved"

// Passes reports whether the registry rule lets the request through.
func (r RegistryCheck) Passes() bool { return !r.On || r.Status == RegistryApproved }

// Verdict is the outcome class.
type Verdict string

const (
	Allow           Verdict = "allow"
	Deny            Verdict = "deny"
	RequireApproval Verdict = "require_approval"
)

// Rule ids. They are stable: they appear in audit rows and API errors.
const (
	RuleInvalid            = "invalid_request"
	RuleUnknownAgent       = "unknown_agent"
	RuleKilled             = "agent_killed"
	RuleRevoked            = "agent_revoked"
	RuleScopeModel         = "scope_model"
	RuleScopeTool          = "scope_tool"
	RuleScopePayee         = "scope_payee"
	RuleAssetNotAllowed    = "asset_not_allowed"
	RuleRegistryUnapproved = "registry_unapproved"
	RuleMaxPerPayment      = "max_per_payment"
	RuleVelocity           = "velocity"
	RuleBudgetTask         = "budget_task"
	RuleBudgetDaily        = "budget_daily"
	RuleBudgetMonthly      = "budget_monthly"
	RuleAccountDaily       = "account_budget_daily"
	RuleAccountMonthly     = "account_budget_monthly"
	RuleApprovalThreshold  = "approval_threshold"
	RuleAllow              = "allow"
)

// Decision is the result of Evaluate.
type Decision struct {
	Verdict Verdict
	Rule    string
	Reason  string
	allowed Allowed
}

// Allowed returns the proof of approval, only for an Allow decision.
func (d Decision) Allowed() (Allowed, bool) { return d.allowed, d.Verdict == Allow && d.allowed.ok }

// Evaluate decides one request. Pure: no I/O, no clock, no randomness.
func Evaluate(r Request, s Snapshot) Decision {
	deny := func(rule, format string, a ...any) Decision {
		return Decision{Verdict: Deny, Rule: rule, Reason: fmt.Sprintf(format, a...)}
	}
	if s.AgentID != r.AgentID {
		return deny(RuleUnknownAgent, "snapshot belongs to another agent")
	}

	// 1. kill / revoke. First of all, malformed requests included: a dead
	// credential learns nothing but that it is dead.
	switch s.Status {
	case StatusActive:
	case StatusKilled:
		return deny(RuleKilled, "agent was killed")
	case StatusRevoked:
		return deny(RuleRevoked, "credential was revoked")
	default:
		return deny(RuleRevoked, "credential is not active") // unknown status fails closed
	}
	if r.AgentID == "" || r.Amount <= 0 || (r.Kind != KindModel && r.Kind != KindTool && r.Kind != KindPayment) {
		return deny(RuleInvalid, "agent, kind and a positive amount are required")
	}

	// 2. allowlists: the agent's, then the account's ceiling
	acct := s.Account
	switch r.Kind {
	case KindModel:
		if !MatchAny(s.Scope.Models, r.Model, false) {
			return deny(RuleScopeModel, "model %q is outside this agent's scope", r.Model)
		}
		if !AccountAllows(acct.Models, r.Model, false) {
			return deny(RuleScopeModel, "model %q is outside this account's allowlist", r.Model)
		}
	case KindTool, KindPayment:
		if !MatchAny(s.Scope.Tools, r.Tool, false) {
			return deny(RuleScopeTool, "tool %q is outside this agent's scope", r.Tool)
		}
		if !AccountAllows(acct.Tools, r.Tool, false) {
			return deny(RuleScopeTool, "tool %q is outside this account's allowlist", r.Tool)
		}
	}
	if r.Kind == KindPayment {
		if !MatchAny(s.Scope.Payees, r.Payee, true) {
			return deny(RuleScopePayee, "payee %s is not on this agent's allowlist", r.Payee)
		}
		if !AccountAllows(acct.Payees, r.Payee, true) {
			return deny(RuleScopePayee, "payee %s is not on this account's allowlist", r.Payee)
		}
		if !AssetAllowed(s.Scope.Assets, r.Asset) {
			return deny(RuleAssetNotAllowed, "asset %s is not on this agent's asset allowlist", r.Asset)
		}
		if !AssetAllowed(acct.Assets, r.Asset) {
			return deny(RuleAssetNotAllowed, "asset %s is not on this account's asset allowlist", r.Asset)
		}
	}

	// 3. registry: on the allowlist, but is it approved in the AI Registry?
	if !s.Registry.Passes() {
		name, what := r.Tool, "tool"
		if r.Kind == KindModel {
			name, what = r.Model, "model"
		}
		if s.Registry.Status == "" {
			return deny(RuleRegistryUnapproved, "%s %q has no entry in the AI Registry", what, name)
		}
		return deny(RuleRegistryUnapproved, "%s %q is %s in the AI Registry, not approved", what, name, s.Registry.Status)
	}

	// 4. max per payment, on every rail
	if l := EffectiveMaxPerPayment(s.Scope, acct); r.Kind == KindPayment && Over(l, r.Amount) {
		return deny(RuleMaxPerPayment, "a payment of %d nanos is above the per-payment maximum %d", r.Amount, *l)
	}

	// 5. velocity
	if l := EffectiveVelocity(s.Scope, acct); Over(l, s.VelocitySpent+r.Amount) {
		return deny(RuleVelocity, "%d + %d nanos in the last minute exceeds %d per minute", s.VelocitySpent, r.Amount, *l)
	}

	// 6-8. the agent's budgets: task, day, month
	if l := EffectiveTask(s.Scope, acct); Over(l, s.TaskSpent+r.Amount) {
		return deny(RuleBudgetTask, "%d + %d nanos exceeds the task budget %d", s.TaskSpent, r.Amount, *l)
	}
	if l := s.Scope.DailyBudget; Over(l, s.DailySpent+r.Amount) {
		return deny(RuleBudgetDaily, "%d + %d nanos exceeds the daily budget %d", s.DailySpent, r.Amount, *l)
	}
	if l := s.Scope.MonthlyBudget; Over(l, s.MonthlySpent+r.Amount) {
		return deny(RuleBudgetMonthly, "%d + %d nanos exceeds the monthly budget %d", s.MonthlySpent, r.Amount, *l)
	}

	// 9. the account's budgets: every agent of the account together
	if l := acct.DailyBudget; Over(l, s.AccountDailySpent+r.Amount) {
		return deny(RuleAccountDaily, "%d + %d nanos exceeds the account's daily budget %d", s.AccountDailySpent, r.Amount, *l)
	}
	if l := acct.MonthlyBudget; Over(l, s.AccountMonthlySpent+r.Amount) {
		return deny(RuleAccountMonthly, "%d + %d nanos exceeds the account's monthly budget %d", s.AccountMonthlySpent, r.Amount, *l)
	}

	// 10. approval threshold
	if t := EffectiveApproval(s.Scope, acct); Over(t, r.Amount) && !r.Approved {
		return Decision{Verdict: RequireApproval, Rule: RuleApprovalThreshold,
			Reason: fmt.Sprintf("%d nanos is above the approval threshold %d", r.Amount, *t)}
	}

	return Decision{Verdict: Allow, Rule: RuleAllow, Reason: "within scope and limits",
		allowed: Allowed{req: r, ok: true, used: new(atomic.Bool)}}
}

// MatchAny reports whether name matches one pattern: exact, "*", or a prefix
// followed by a trailing "*". With fold set the comparison ignores case.
//
// It is exported for internal/cedarpolicy: wildcard allowlists cannot be
// written as Cedar set membership, so the Cedar request carries this answer
// and the Cedar policies only read it.
func MatchAny(patterns []string, name string, fold bool) bool {
	if name == "" {
		return false
	}
	if fold {
		name = strings.ToLower(name)
	}
	for _, p := range patterns {
		if fold {
			p = strings.ToLower(p)
		}
		if p == name || p == "*" {
			return true
		}
		if pre, ok := strings.CutSuffix(p, "*"); ok && strings.HasPrefix(name, pre) {
			return true
		}
	}
	return false
}

// AccountAllows is an account allowlist: empty adds no restriction.
func AccountAllows(patterns []string, name string, fold bool) bool {
	return len(patterns) == 0 || MatchAny(patterns, name, fold)
}

// AssetAllowed is an asset allowlist: empty allows any asset, and a payment
// without an on-chain asset (asset "", the bank rail) is not an asset payment.
// Otherwise the asset must be listed exactly (both are canonical CAIP-19 ids).
func AssetAllowed(list []string, asset string) bool {
	if len(list) == 0 || asset == "" {
		return true
	}
	for _, a := range list {
		if a == asset {
			return true
		}
	}
	return false
}

// ErrNotApproved and friends are what Use returns.
var (
	ErrNotApproved = errors.New("policy: not approved")
	ErrWrongHold   = errors.New("policy: approval belongs to a different hold")
	ErrAlreadyUsed = errors.New("policy: approval was already used")
)

// Allowed is proof that Evaluate approved a Request. The zero value is not a
// proof: Valid reports false for it. Copies share one used flag, so copying an
// Allowed does not give a second use.
type Allowed struct {
	req  Request
	ok   bool
	used *atomic.Bool
}

func (a Allowed) Request() Request { return a.req }
func (a Allowed) Valid() bool      { return a.ok && a.used != nil }

// Use spends the approval for one signature, tied to its hold id (I10). It
// fails if the Allowed is the zero value, was granted for another hold, or was
// already used.
func (a Allowed) Use(holdID string) error {
	if !a.Valid() {
		return ErrNotApproved
	}
	if holdID == "" || a.req.HoldID != holdID {
		return ErrWrongHold
	}
	if !a.used.CompareAndSwap(false, true) {
		return ErrAlreadyUsed
	}
	return nil
}
