package cedarpolicy

import (
	"fmt"
	"math/rand"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

// Case is one (request, snapshot) pair to run through both engines.
type Case struct {
	Name string
	Req  policy.Request
	Snap policy.Snapshot
}

// Diff is a case where Cedar and the Go engine disagree (or Cedar failed).
type Diff struct {
	Case      Case
	GoVerdict string
	GoRule    string
	Verdict   string
	Rule      string
	Err       error
}

func (d Diff) String() string {
	if d.Err != nil {
		return fmt.Sprintf("%s: cedar error: %v (go %s/%s)", d.Case.Name, d.Err, d.GoVerdict, d.GoRule)
	}
	return fmt.Sprintf("%s: go %s/%s, cedar %s/%s", d.Case.Name, d.GoVerdict, d.GoRule, d.Verdict, d.Rule)
}

// Check runs every case through policy.Evaluate and the engine and returns the
// differences.
func Check(e *Engine, cases []Case) []Diff {
	var out []Diff
	for _, c := range cases {
		g := policy.Evaluate(c.Req, c.Snap)
		v, r, err := e.Decide(c.Req, c.Snap)
		if err != nil || v != string(g.Verdict) || r != g.Rule {
			out = append(out, Diff{Case: c, GoVerdict: string(g.Verdict), GoRule: g.Rule, Verdict: v, Rule: r, Err: err})
		}
	}
	return out
}

// BuiltinCases is the table of internal/policy/policy_test.go (copied, so the
// CLI can run it without test code) followed by n generated cases from a fixed
// seed.
func BuiltinCases(n int) []Case {
	return append(TableCases(), GeneratedCases(1, n)...)
}

const payee = "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"

// Two assets: anvil's mock USDC and a second token, as canonical CAIP-19 ids.
const (
	usdc  = "eip155:31337/erc20:0x5fbdb2315678afecb367f032d93f642f64180aa3"
	other = "eip155:31337/erc20:0x00000000000000000000000000000000000000bb"
)

// L is a set limit (0 included).
func L(n money.Nanos) *money.Nanos { return policy.Limit(n) }

func openScope() policy.Scope {
	return policy.Scope{
		Models: []string{"claude-*", "gpt-4o"}, Tools: []string{"echo"}, Payees: []string{payee}, Assets: []string{usdc},
		DailyBudget: L(1000), MonthlyBudget: L(3000), TaskBudget: L(500), VelocityPerMinute: L(300), ApprovalThreshold: L(200),
		MaxPerPayment: L(250),
	}
}

func baseSnap() policy.Snapshot {
	return policy.Snapshot{AgentID: "a", Status: policy.StatusActive, Scope: openScope()}
}

func modelReq(amt money.Nanos) policy.Request {
	return policy.Request{AgentID: "a", Kind: policy.KindModel, Model: "claude-x", Amount: amt}
}

func payReq(amt money.Nanos) policy.Request {
	return policy.Request{AgentID: "a", Kind: policy.KindPayment, Tool: "echo", Payee: payee, Asset: usdc, Amount: amt, HoldID: "h1", Network: "eip155:31337"}
}

// TableCases mirrors the cases of TestEvaluateEachRule, plus the approved
// variants and the pairwise rule-order collisions. The "unknown agent" cases
// are left out: a snapshot of another agent is not expressible as a Cedar
// request (Decide returns an error for it).
func TableCases() []Case {
	type mut = func(*policy.Request, *policy.Snapshot)
	var cs []Case
	add := func(name string, r policy.Request, m func(*policy.Snapshot)) {
		s := baseSnap()
		if m != nil {
			m(&s)
		}
		cs = append(cs, Case{name, r, s})
	}
	withModel := func(name string) policy.Request { r := modelReq(100); r.Model = name; return r }
	withPay := func(f func(*policy.Request)) policy.Request { r := payReq(100); f(&r); return r }

	add("allow model", modelReq(100), nil)
	add("allow payment", payReq(100), nil)
	add("killed", modelReq(100), func(s *policy.Snapshot) { s.Status = policy.StatusKilled })
	add("revoked", modelReq(100), func(s *policy.Snapshot) { s.Status = policy.StatusRevoked })
	add("unknown status fails closed", modelReq(100), func(s *policy.Snapshot) { s.Status = "weird" })
	add("model prefix glob", withModel("claude-opus"), nil)
	add("model exact", withModel("gpt-4o"), nil)
	add("model out of scope", withModel("gpt-5"), nil)
	add("empty model list denies", modelReq(100), func(s *policy.Snapshot) { s.Scope.Models = nil })
	add("star allows any model", withModel("anything"), func(s *policy.Snapshot) { s.Scope.Models = []string{"*"} })
	add("tool out of scope", withPay(func(r *policy.Request) { r.Tool = "premium" }), nil)
	add("payee out of scope", withPay(func(r *policy.Request) { r.Payee = "0x00000000000000000000000000000000000000AA" }), nil)
	add("payee case-insensitive", withPay(func(r *policy.Request) { r.Payee = "0x70997970c51812dc3a010c7d01b50e0d17dc79c8" }), nil)
	add("no payees means no payments", payReq(100), func(s *policy.Snapshot) { s.Scope.Payees = nil })
	add("daily budget", modelReq(100), func(s *policy.Snapshot) { s.DailySpent = 901 })
	add("daily budget exactly full", modelReq(100), func(s *policy.Snapshot) { s.DailySpent = 900 })
	add("task budget", modelReq(100), func(s *policy.Snapshot) { s.TaskSpent = 401 })
	add("velocity", modelReq(100), func(s *policy.Snapshot) { s.VelocitySpent = 201 })
	add("velocity exactly full", modelReq(100), func(s *policy.Snapshot) { s.VelocitySpent = 200 })
	add("over threshold", modelReq(201), nil)
	add("at threshold needs nothing", modelReq(200), nil)
	add("no limits are unlimited", modelReq(100000), func(s *policy.Snapshot) { s.Scope = policy.DefaultScope() })

	// A real zero: a set limit of 0 refuses any spend; nil is no limit.
	zero := func(f func(*policy.Scope)) func(*policy.Snapshot) { return func(s *policy.Snapshot) { f(&s.Scope) } }
	add("zero daily refuses", modelReq(1), zero(func(sc *policy.Scope) { sc.DailyBudget = L(0) }))
	add("nil daily allows", modelReq(100), zero(func(sc *policy.Scope) { sc.DailyBudget = nil }))
	add("zero monthly refuses", modelReq(1), zero(func(sc *policy.Scope) { sc.MonthlyBudget = L(0) }))
	add("zero task refuses", modelReq(1), zero(func(sc *policy.Scope) { sc.TaskBudget = L(0) }))
	add("zero velocity refuses", modelReq(1), zero(func(sc *policy.Scope) { sc.VelocityPerMinute = L(0) }))
	add("zero threshold asks for everything", modelReq(1), zero(func(sc *policy.Scope) { sc.ApprovalThreshold = L(0) }))
	add("zero max per payment refuses payments", payReq(1), zero(func(sc *policy.Scope) { sc.MaxPerPayment = L(0) }))
	add("zero max per payment ignores models", modelReq(1), zero(func(sc *policy.Scope) { sc.MaxPerPayment = L(0) }))

	// The new rules on their own.
	add("monthly budget", modelReq(100), func(s *policy.Snapshot) { s.MonthlySpent = 2901 })
	add("monthly budget exactly full", modelReq(100), func(s *policy.Snapshot) { s.MonthlySpent = 2900 })
	add("max per payment", payReq(251), nil)
	add("max per payment exactly", payReq(250), nil)
	add("max per payment approved still refused", withPay(func(r *policy.Request) { r.Amount = 251; r.Approved = true }), nil)
	add("asset not allowed", withPay(func(r *policy.Request) { r.Asset = other }), nil)
	add("asset empty list allows any", withPay(func(r *policy.Request) { r.Asset = other }), zero(func(sc *policy.Scope) { sc.Assets = nil }))
	add("asset none on the rail", withPay(func(r *policy.Request) { r.Asset = "" }), nil)
	add("asset ignored for models", modelReq(100), zero(func(sc *policy.Scope) { sc.Assets = []string{other} }))

	// The account's policy: a ceiling over the agent's.
	acct := func(f func(*policy.AccountPolicy)) func(*policy.Snapshot) {
		return func(s *policy.Snapshot) { f(&s.Account) }
	}
	add("account daily", modelReq(100), func(s *policy.Snapshot) { s.Account.DailyBudget = L(500); s.AccountDailySpent = 401 })
	add("account daily exactly full", modelReq(100), func(s *policy.Snapshot) { s.Account.DailyBudget = L(500); s.AccountDailySpent = 400 })
	add("account monthly", modelReq(100), func(s *policy.Snapshot) { s.Account.MonthlyBudget = L(500); s.AccountMonthlySpent = 401 })
	add("account zero daily", modelReq(1), acct(func(a *policy.AccountPolicy) { a.DailyBudget = L(0) }))
	add("account spend without account limit", modelReq(100), func(s *policy.Snapshot) { s.AccountDailySpent = 1 << 40 })
	add("account max per payment is stricter", payReq(150), acct(func(a *policy.AccountPolicy) { a.MaxPerPayment = L(100) }))
	add("account max per payment is looser", payReq(260), acct(func(a *policy.AccountPolicy) { a.MaxPerPayment = L(1000) }))
	add("account threshold is stricter", modelReq(150), acct(func(a *policy.AccountPolicy) { a.ApprovalThreshold = L(100) }))
	add("account task is stricter", modelReq(100), func(s *policy.Snapshot) { s.Account.TaskBudget = L(150); s.TaskSpent = 60 })
	add("account velocity is stricter", modelReq(100), func(s *policy.Snapshot) { s.Account.VelocityPerMinute = L(150); s.VelocitySpent = 60 })
	add("account limit where the agent has none", payReq(150), func(s *policy.Snapshot) { s.Scope.MaxPerPayment = nil; s.Account.MaxPerPayment = L(100) })
	add("account tool list", withPay(func(r *policy.Request) {}), acct(func(a *policy.AccountPolicy) { a.Tools = []string{"other"} }))
	add("account tool list matches", withPay(func(r *policy.Request) {}), acct(func(a *policy.AccountPolicy) { a.Tools = []string{"ec*"} }))
	add("account model list", modelReq(100), acct(func(a *policy.AccountPolicy) { a.Models = []string{"gpt-*"} }))
	add("account payee list", payReq(100), acct(func(a *policy.AccountPolicy) { a.Payees = []string{"0x00000000000000000000000000000000000000AA"} }))
	add("account asset list", payReq(100), acct(func(a *policy.AccountPolicy) { a.Assets = []string{other} }))
	add("account asset list with any agent asset", withPay(func(r *policy.Request) { r.Asset = other }), func(s *policy.Snapshot) {
		s.Scope.Assets = nil
		s.Account.Assets = []string{usdc}
	})
	add("default scope has no payees", payReq(100), func(s *policy.Snapshot) { s.Scope = policy.DefaultScope() })
	add("zero amount", modelReq(0), nil)
	add("killed beats invalid", modelReq(0), func(s *policy.Snapshot) { s.Status = policy.StatusKilled })
	add("negative amount", modelReq(-5), nil)
	add("unknown kind", policy.Request{AgentID: "a", Kind: "x", Amount: 1}, nil)
	add("approved over threshold", func() policy.Request { r := modelReq(201); r.Approved = true; return r }(), nil)
	add("approved does not lift scope", func() policy.Request { r := withModel("gpt-5"); r.Amount = 201; r.Approved = true; return r }(), nil)
	add("approved does not lift daily", func() policy.Request { r := modelReq(210); r.Approved = true; return r }(), func(s *policy.Snapshot) { s.DailySpent = 900 })

	// The registry rule: on the allowlist, but is the item approved?
	reg := func(on bool, status string) func(*policy.Snapshot) {
		return func(s *policy.Snapshot) { s.Registry = policy.RegistryCheck{On: on, Status: status} }
	}
	for _, st := range []string{"approved", "proposed", "deprecated", "blocked", "", "weird"} {
		add("registry model "+st, modelReq(100), reg(true, st))
		add("registry tool "+st, withPay(func(r *policy.Request) {}), reg(true, st))
		add("registry off "+st, modelReq(100), reg(false, st))
	}
	toolReq := func(amt money.Nanos) policy.Request {
		return policy.Request{AgentID: "a", Kind: policy.KindTool, Tool: "echo", Amount: amt}
	}
	add("registry tool call proposed", toolReq(100), reg(true, "proposed"))
	add("registry tool call approved", toolReq(100), reg(true, "approved"))
	add("scope beats registry", withModel("gpt-5"), reg(true, ""))
	add("registry beats budget", modelReq(100), func(s *policy.Snapshot) { reg(true, "blocked")(s); s.DailySpent = 950 })
	add("registry beats approval", modelReq(201), reg(true, "proposed"))
	add("registry beats velocity", modelReq(100), func(s *policy.Snapshot) { reg(true, "")(s); s.VelocitySpent = 250 })
	add("killed beats registry", modelReq(100), func(s *policy.Snapshot) { reg(true, "")(s); s.Status = policy.StatusKilled })
	add("invalid beats registry", modelReq(0), reg(true, ""))
	add("approved registry still needs approval", modelReq(201), reg(true, "approved"))

	// The bank rail (Mercury ACH): the payee is a bank recipient id, not a 0x
	// address, and the tool is "mercury/ach". Both engines must treat it the same.
	const achPayee, achTool = "rcpt-ach-0001", "mercury/ach"
	ach := func(amt money.Nanos) policy.Request {
		return policy.Request{AgentID: "a", Kind: policy.KindPayment, Tool: achTool, Payee: achPayee, Network: "ach", Amount: amt, HoldID: "h1"}
	}
	achScope := func(s *policy.Snapshot) {
		s.Scope.Tools, s.Scope.Payees = []string{achTool}, []string{achPayee}
	}
	both := func(fs ...func(*policy.Snapshot)) func(*policy.Snapshot) {
		return func(s *policy.Snapshot) {
			for _, f := range fs {
				f(s)
			}
		}
	}
	add("ach in scope", ach(100), achScope)
	add("ach payee out of scope", func() policy.Request { r := ach(100); r.Payee = "rcpt-ach-9999"; return r }(), achScope)
	add("ach payee case-insensitive", func() policy.Request { r := ach(100); r.Payee = "RCPT-ACH-0001"; return r }(), achScope)
	add("ach tool out of scope", ach(100), func(s *policy.Snapshot) { s.Scope.Payees = []string{achPayee} })
	add("ach over threshold", ach(201), achScope)
	add("ach over threshold approved", func() policy.Request { r := ach(201); r.Approved = true; return r }(), achScope)
	add("ach over daily budget", ach(100), both(achScope, func(s *policy.Snapshot) { s.DailySpent = 901 }))
	add("ach over task budget", ach(100), both(achScope, func(s *policy.Snapshot) { s.TaskSpent = 401 }))
	add("ach registry approved", ach(100), both(achScope, reg(true, "approved")))
	add("ach registry unapproved", ach(100), both(achScope, reg(true, "proposed")))
	add("ach registry missing", ach(100), both(achScope, reg(true, "")))

	// Every pair of rules that both fire: the earlier one must win.
	// For a payment of 100 every rule of the order, from kill to approval;
	// each step breaks only its own rule.
	chain := []mut{
		func(_ *policy.Request, s *policy.Snapshot) { s.Status = policy.StatusKilled },
		func(r *policy.Request, _ *policy.Snapshot) { r.Tool = "premium" },
		func(r *policy.Request, _ *policy.Snapshot) { r.Payee = "0x00000000000000000000000000000000000000AA" },
		func(r *policy.Request, _ *policy.Snapshot) { r.Asset = other },
		func(_ *policy.Request, s *policy.Snapshot) {
			s.Registry = policy.RegistryCheck{On: true, Status: "blocked"}
		},
		func(_ *policy.Request, s *policy.Snapshot) { s.Scope.MaxPerPayment = L(50) },
		func(_ *policy.Request, s *policy.Snapshot) { s.VelocitySpent = 250 },
		func(_ *policy.Request, s *policy.Snapshot) { s.TaskSpent = 450 },
		func(_ *policy.Request, s *policy.Snapshot) { s.DailySpent = 950 },
		func(_ *policy.Request, s *policy.Snapshot) { s.MonthlySpent = 2950 },
		func(_ *policy.Request, s *policy.Snapshot) { s.Account.DailyBudget, s.AccountDailySpent = L(500), 450 },
		func(_ *policy.Request, s *policy.Snapshot) {
			s.Account.MonthlyBudget, s.AccountMonthlySpent = L(500), 450
		},
		func(_ *policy.Request, s *policy.Snapshot) { s.Scope.ApprovalThreshold = L(50) },
	}
	for i := range chain {
		for j := i + 1; j < len(chain); j++ {
			r, s := payReq(100), baseSnap()
			chain[i](&r, &s)
			chain[j](&r, &s)
			cs = append(cs, Case{fmt.Sprintf("collision %d+%d", i, j), r, s})
		}
	}
	r, s := payReq(100), baseSnap()
	for _, f := range chain {
		f(&r, &s)
	}
	cs = append(cs, Case{"all rules broken", r, s})
	r, s = payReq(100), baseSnap()
	r.Tool, r.Payee = "premium", "0x00000000000000000000000000000000000000AA"
	cs = append(cs, Case{"tool and payee both wrong", r, s})
	return cs
}

// GeneratedCases returns n pseudo-random cases from a fixed seed. They cover
// every status, kind and allowlist shape (the agent's and the account's),
// limits that are absent, 0 or set, on the agent, the account or both, and
// amounts and spend chosen to land at, just below and just above each limit.
func GeneratedCases(seed int64, n int) []Case {
	rng := rand.New(rand.NewSource(seed))
	pick := func(xs ...string) string { return xs[rng.Intn(len(xs))] }
	lists := [][]string{nil, {"*"}, {"claude-*", "gpt-4o"}, {"echo"}, {"gpt-4o"}, {"cl*"}, {"claude-x", "*"}, {payee}, {"0X70997970C51812DC3A010C7D01B50E0D17DC79C8"}, {"0x7099*"}}
	names := []string{"", "claude-x", "claude-opus", "gpt-4o", "gpt-5", "echo", "premium", "cl", "c", "*", payee, "0x70997970c51812dc3a010c7d01b50e0d17dc79c8", "0x00000000000000000000000000000000000000AA"}
	assetLists := [][]string{nil, nil, {usdc}, {other}, {usdc, other}}
	assets := []string{usdc, usdc, other, ""}
	vals := []money.Nanos{0, 1, 100, 1000}
	statuses := []policy.Status{policy.StatusActive, policy.StatusActive, policy.StatusActive, policy.StatusKilled, policy.StatusRevoked, "weird", ""}
	kinds := []policy.Kind{policy.KindModel, policy.KindTool, policy.KindPayment, policy.KindPayment, policy.KindModel, policy.KindTool, policy.KindPayment, "x", ""}
	// lim is no limit (often), 0, or a set value.
	lim := func(pNil int) *money.Nanos {
		if rng.Intn(pNil) != 0 {
			return nil
		}
		return L(vals[rng.Intn(len(vals))])
	}
	// near returns a value at, just below or just above l (or something small).
	near := func(l *money.Nanos) money.Nanos {
		if l == nil {
			return money.Nanos(rng.Intn(1200))
		}
		v := *l + money.Nanos(rng.Intn(3)-1)
		if rng.Intn(5) == 0 || v < 0 {
			v = money.Nanos(rng.Intn(5))
		}
		return v
	}
	list := func() []string { return lists[rng.Intn(len(lists))] }
	acctList := func() []string {
		if rng.Intn(3) != 0 {
			return nil
		}
		return list()
	}
	out := make([]Case, 0, n)
	for i := 0; i < n; i++ {
		sc := policy.Scope{Models: list(), Tools: list(), Payees: list(), Assets: assetLists[rng.Intn(len(assetLists))],
			DailyBudget: lim(2), MonthlyBudget: lim(2), TaskBudget: lim(2), VelocityPerMinute: lim(2), ApprovalThreshold: lim(2), MaxPerPayment: lim(2)}
		var ac policy.AccountPolicy
		if rng.Intn(2) == 0 {
			ac = policy.AccountPolicy{Models: acctList(), Tools: acctList(), Payees: acctList(), Assets: assetLists[rng.Intn(len(assetLists))],
				DailyBudget: lim(3), MonthlyBudget: lim(3), TaskBudget: lim(3), VelocityPerMinute: lim(3), ApprovalThreshold: lim(3), MaxPerPayment: lim(3)}
		}
		agent := pick("a", "a", "a", "")
		status := statuses[rng.Intn(len(statuses))]
		if rng.Intn(4) == 0 {
			// Open the earlier rules (allowlists, the agent's own windows) so
			// that the late ones, the account's budgets and approval, are reached often.
			sc.Models, sc.Tools, sc.Payees, sc.Assets = []string{"*"}, []string{"*"}, []string{"*"}, nil
			sc.DailyBudget, sc.MonthlyBudget, sc.TaskBudget, sc.VelocityPerMinute, sc.MaxPerPayment = nil, nil, nil, nil, nil
			ac.Models, ac.Tools, ac.Payees, ac.Assets, ac.TaskBudget, ac.VelocityPerMinute, ac.MaxPerPayment = nil, nil, nil, nil, nil, nil, nil
			ac.DailyBudget, ac.MonthlyBudget = lim(2), lim(2)
			agent, status = "a", policy.StatusActive
		}
		s := policy.Snapshot{AgentID: agent, Status: status, Scope: sc, Account: ac}
		r := policy.Request{AgentID: agent, Kind: kinds[rng.Intn(len(kinds))],
			Model: names[rng.Intn(len(names))], Tool: names[rng.Intn(len(names))], Payee: names[rng.Intn(len(names))],
			Asset: assets[rng.Intn(len(assets))], Approved: rng.Intn(3) == 0}
		// The amount sits near one of the limits (or at 0, -1, 1); spend is
		// chosen so that spent+amount lands at, just below or just above a limit.
		switch rng.Intn(5) {
		case 0:
			r.Amount = near(policy.EffectiveApproval(sc, ac))
		case 1:
			r.Amount = near(policy.EffectiveMaxPerPayment(sc, ac))
		case 2:
			r.Amount = near(sc.DailyBudget) / 2
		case 3:
			r.Amount = money.Nanos(rng.Intn(3) - 1)
		default:
			r.Amount = money.Nanos(rng.Intn(150) + 1)
		}
		fit := func(l *money.Nanos) money.Nanos {
			if rng.Intn(4) == 0 {
				return money.Nanos(rng.Intn(1200))
			}
			return max(0, near(l)-r.Amount)
		}
		s.Registry = policy.RegistryCheck{On: rng.Intn(6) == 0,
			Status: pick("approved", "approved", "proposed", "deprecated", "blocked", "", "weird")}
		s.DailySpent, s.MonthlySpent = fit(sc.DailyBudget), fit(sc.MonthlyBudget)
		s.TaskSpent, s.VelocitySpent = fit(policy.EffectiveTask(sc, ac)), fit(policy.EffectiveVelocity(sc, ac))
		s.AccountDailySpent, s.AccountMonthlySpent = fit(ac.DailyBudget), fit(ac.MonthlyBudget)
		out = append(out, Case{Name: fmt.Sprintf("gen-%d", i), Req: r, Snap: s})
	}
	return out
}
