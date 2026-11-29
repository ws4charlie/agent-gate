package consoleapi

// The write side. Every change goes through writeAgent, the only code that
// uses the read-write pool (s.wpool; TestOnlyWriteGoUsesTheWritePool keeps it
// so). In one transaction it locks the agent, checks it belongs to the
// caller's tenant, checks If-Match against the agent's version, applies the
// change and appends one console_audit row; the change and its audit row
// commit together or not at all.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ws4charlie/agent-gate/internal/agents"
	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

// agentState is what an agent's version covers: everything a console write
// can change. It is also what the audit row records before and after; it
// holds no key or secret.
type agentState struct {
	Name   string       `json:"name"`
	Status string       `json:"status"`
	Scope  policy.Scope `json:"scope"`
}

// version is a strong ETag of the state: the same state always gives the same
// version, any change a new one. Read and write paths both use it.
// The schema marker is not part of it: stamping a scope is not a change.
func (a agentState) version() string {
	a.Scope.Schema = 0
	b, _ := json.Marshal(a)
	h := sha256.Sum256(b)
	return `"` + hex.EncodeToString(h[:8]) + `"`
}

// mutation turns the current state into the next one, or refuses.
type mutation func(cur agentState) (agentState, error)

// writeAgent runs one write. allowStar lets If-Match: * through (kill only:
// an emergency stop must not fail on a stale page).
//
// The answer is built inside the transaction, from the committed state: once
// the commit returns, nothing else can fail, so a client never sees an error
// for a change that was made.
func (s *Server) writeAgent(w http.ResponseWriter, r *http.Request, p Principal, action, id string, allowStar bool, m mutation) {
	match, ok := s.ifMatch(w, r, p, action, id, allowStar, "agent")
	if !ok {
		return
	}
	ctx, cancel := s.ctx(r)
	defer cancel()
	reqID := uuid.NewString()
	w.Header().Set("X-Request-Id", reqID)

	var view agentView // the answer: the agent now (or, on 409, as it is)
	err := s.inWriteTx(ctx, func(tx pgx.Tx) error {
		// The tenant filter: the same account list every read uses.
		var acct string
		var cur agentState
		var scope []byte
		err := tx.QueryRow(ctx, `SELECT account_id, name, status, scope FROM agents
			WHERE id = $1 AND account_id = ANY($2) AND status <> 'revoked' FOR UPDATE`, id, p.Accounts).
			Scan(&acct, &cur.Name, &cur.Status, &scope)
		if errors.Is(err, pgx.ErrNoRows) {
			return &apiErr{http.StatusNotFound, "not_found", "no such agent"}
		}
		if err != nil {
			return err
		}
		if cur.Scope, err = s.decodeScope(id, scope); err != nil {
			return err
		}
		if match != "*" && match != cur.version() {
			if v, err := s.agentsOn(ctx, tx, p.Accounts, id); err == nil && len(v) == 1 {
				view = v[0]
			}
			return &apiErr{http.StatusConflict, "version_conflict", "the agent changed since you read it; here is its current state"}
		}
		next, err := m(cur)
		if err != nil {
			return err
		}
		changed := next.version() != cur.version()
		if changed {
			next.Scope.Stamp()
			sj, err := json.Marshal(next.Scope)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE agents SET name = $2, scope = $3, status = $4,
				status_at = CASE WHEN status <> $4 THEN now() ELSE status_at END WHERE id = $1`,
				id, next.Name, sj, next.Status); err != nil {
				var pe *pgconn.PgError
				if errors.As(err, &pe) && pe.Code == "23505" {
					return &apiErr{http.StatusConflict, "name_taken", "another agent already has that name"}
				}
				return err
			}
		}
		before, _ := json.Marshal(cur)
		after, _ := json.Marshal(next)
		if _, err := tx.Exec(ctx, `INSERT INTO console_audit (request_id, actor_sub, actor_name, tenant, action,
			target_type, target_id, account_id, changed, before, after) VALUES ($1,$2,$3,$4,$5,'agent',$6,$7,$8,$9,$10)`,
			reqID, p.Subject, p.Name, p.Tenant, action, id, acct, changed, before, after); err != nil {
			return err
		}
		// The agent as the commit leaves it, read in this transaction.
		v, err := s.agentsOn(ctx, tx, p.Accounts, id)
		if err != nil {
			return err
		}
		if len(v) != 1 {
			return errors.New("console-api: the written agent is not visible in its own transaction")
		}
		view = v[0]
		return nil
	})

	var ae *apiErr
	switch {
	case errors.As(err, &ae) && ae.code == "version_conflict" && view.ID != "":
		// 409 carries the current state and its version, so the console can
		// show what changed and retry on top of it.
		s.logRefusedWrite(p, action, id, ae.code)
		w.Header().Set("ETag", view.Version)
		writeJSON(w, http.StatusConflict, map[string]any{"error": ae.code, "message": ae.msg, "current": view})
	case errors.As(err, &ae):
		s.logRefusedWrite(p, action, id, ae.code)
		writeErr(w, ae.status, ae.code, ae.msg)
	case err != nil:
		s.fail(w, err)
	default:
		s.cfg.Log.Info("console-api: write", "action", action, "agent", id, "actor", p.Subject, "tenant", p.Tenant, "request_id", reqID)
		w.Header().Set("ETag", view.Version)
		writeJSON(w, http.StatusOK, view)
	}
}

// ifMatch checks the If-Match header of a write and answers the refusals.
// what names the object for the message ("agent", "account policy").
func (s *Server) ifMatch(w http.ResponseWriter, r *http.Request, p Principal, action, id string, allowStar bool, what string) (string, bool) {
	refuse := func(status int, code, msg string) {
		s.logRefusedWrite(p, action, id, code)
		writeErr(w, status, code, msg)
	}
	match := strings.TrimSpace(r.Header.Get("If-Match"))
	switch {
	case match == "":
		refuse(http.StatusPreconditionRequired, "precondition_required",
			"send If-Match with the "+what+"'s version (its ETag); a write without it could overwrite a change you have not seen")
		return "", false
	case match == "*" && !allowStar:
		refuse(http.StatusPreconditionRequired, "precondition_required", "If-Match: * is accepted only for kill; send the "+what+"'s version")
		return "", false
	case strings.HasPrefix(match, "W/") || strings.Contains(match, ","):
		// Versions are strong ETags and a write targets one: a weak tag or a
		// list cannot say which state the change was based on.
		refuse(http.StatusBadRequest, "bad_if_match", "If-Match must be exactly one version as the API sent it (a strong ETag), not a weak tag or a list")
		return "", false
	}
	return match, true
}

// inWriteTx runs fn in one read-write transaction on the write pool and
// commits when fn returns nil. It is the only use of the write pool besides
// the 503 check (TestOnlyWriteGoUsesTheWritePool).
func (s *Server) inWriteTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.wpool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(tx); err != nil {
		return err
	}
	err = tx.Commit(ctx)
	if err == nil && s.afterCommit != nil {
		err = s.afterCommit() // tests: a commit that went through but reported an error
	}
	return err
}

// decodeScope reads a stored scope (policy.DecodeScope) and logs one warning
// when a writer from before migration 0017 wrote it.
func (s *Server) decodeScope(agentID string, b []byte) (policy.Scope, error) {
	sc, legacy, err := policy.DecodeScope(b)
	if err != nil {
		return policy.Scope{}, err
	}
	if len(legacy) > 0 {
		s.cfg.Log.Warn("agent scope written by a writer from before migration 0017: its 0 limits are read as no limit; save the policy again to fix it",
			"agent_id", agentID, "limits", strings.Join(legacy, ","))
	}
	return sc, nil
}

// approvalQueue is Gate's approval queue on the write pool: decisions run in
// the write transaction (AllowTx, DenyTx), and AfterDecision releases a hold
// after the commit, as the CLI does.
func (s *Server) approvalQueue() *approval.Queue {
	return &approval.Queue{Store: approval.NewStore(s.wpool), Ledger: ledger.New(s.wpool), Log: s.cfg.Log}
}

// logRefusedWrite records a write that was not made: one line at Info with
// who, which action on which agent, and why (never the body). The audit
// table holds committed changes only; refused attempts are here.
func (s *Server) logRefusedWrite(p Principal, action, target, reason string) {
	s.cfg.Log.Info("console-api: write refused", "actor", p.Subject, "tenant", p.Tenant, "action", action, "target", target, "reason", reason)
}

func (s *Server) handleKill(w http.ResponseWriter, r *http.Request, p Principal) {
	s.writeAgent(w, r, p, "kill", r.PathValue("id"), true, func(cur agentState) (agentState, error) {
		cur.Status = string(policy.StatusKilled) // already killed: no change, still audited
		return cur, nil
	})
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request, p Principal) {
	s.writeAgent(w, r, p, "resume", r.PathValue("id"), false, func(cur agentState) (agentState, error) {
		cur.Status = string(policy.StatusActive)
		return cur, nil
	})
}

func (s *Server) handleRename(w http.ResponseWriter, r *http.Request, p Principal) {
	var body struct {
		Name *string `json:"name"`
	}
	if err := decodeBody(r, &body); err != nil {
		s.refusedBody(w, p, "rename", r.PathValue("id"), err)
		return
	}
	if body.Name == nil || !agents.ValidName(*body.Name) {
		s.refusedBody(w, p, "rename", r.PathValue("id"), bad("name is required: 1 to 64 of letters, digits and . _ -"))
		return
	}
	s.writeAgent(w, r, p, "rename", r.PathValue("id"), false, func(cur agentState) (agentState, error) {
		cur.Name = *body.Name
		return cur, nil
	})
}

func (s *Server) handleSetAgentPolicy(w http.ResponseWriter, r *http.Request, p Principal) {
	var e policyEdit
	if err := decodeBody(r, &e); err != nil {
		s.refusedBody(w, p, "set_policy", r.PathValue("id"), err)
		return
	}
	if _, err := e.read(); err != nil { // refuse a bad body before any transaction
		s.refusedBody(w, p, "set_policy", r.PathValue("id"), err)
		return
	}
	// The body's fields go onto the stored scope; a field it does not carry stays.
	s.writeAgent(w, r, p, "set_policy", r.PathValue("id"), false, func(cur agentState) (agentState, error) {
		return cur, e.apply(&cur.Scope)
	})
}

// refusedBody answers a write whose body was refused, and logs the refusal.
func (s *Server) refusedBody(w http.ResponseWriter, p Principal, action, target string, err error) {
	ae := &apiErr{http.StatusBadRequest, "bad_request", err.Error()}
	errors.As(err, &ae)
	s.logRefusedWrite(p, action, target, ae.code)
	writeErr(w, ae.status, ae.code, ae.msg)
}

// ---- account policy ----

// accountPolicyView is an account's policy. Limits are null for no limit;
// lists are empty when they add no restriction over the agents' own.
type accountPolicyView struct {
	AccountID         string   `json:"account_id"`
	AccountName       string   `json:"account_name"`
	Models            []string `json:"models"`
	Tools             []string `json:"tools"`
	Payees            []string `json:"payees"`
	Assets            []string `json:"assets"`
	DailyBudget       *usd     `json:"daily_budget"`   // every agent of the account together
	MonthlyBudget     *usd     `json:"monthly_budget"` // every agent of the account together
	TaskBudget        *usd     `json:"task_budget"`
	VelocityPerMinute *usd     `json:"velocity_per_minute"`
	ApprovalThreshold *usd     `json:"approval_threshold"`
	MaxPerPayment     *usd     `json:"max_per_payment"`
	SpendToday        usd      `json:"spend_today"`      // the account's daily window
	SpendThisMonth    usd      `json:"spend_this_month"` // the account's monthly window (UTC calendar month)
	Version           string   `json:"version"`          // If-Match for PUT
}

// accountVersion is the strong ETag of an account policy: the same policy
// always gives the same version (no row and an empty policy are the same).
func accountVersion(ap policy.AccountPolicy) string {
	b, _ := json.Marshal(ap)
	h := sha256.Sum256(append([]byte("account:"), b...))
	return `"` + hex.EncodeToString(h[:8]) + `"`
}

// readAccountPolicy reads an account's policy in the caller's tenant, on the
// read pool or inside a write's transaction (lock: FOR UPDATE, so two writes
// of one account serialize). ok is false when the account is not one of accts.
func (s *Server) readAccountPolicy(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, accts []string, id string, lock bool) (accountPolicyView, policy.AccountPolicy, bool, error) {
	var v accountPolicyView
	var ap policy.AccountPolicy
	now := s.now().UTC()
	sql := `SELECT a.id, a.name, (SELECT policy FROM account_policies WHERE account_id = a.id),
		COALESCE((SELECT spent_nanos FROM account_budget_windows WHERE account_id = a.id AND window_key = $3), 0),
		COALESCE((SELECT spent_nanos FROM account_budget_windows WHERE account_id = a.id AND window_key = $4), 0)
		FROM accounts a WHERE a.id = $1 AND a.id = ANY($2)`
	if lock {
		sql += ` FOR UPDATE OF a`
	}
	var pj []byte
	var day, month int64
	err := q.QueryRow(ctx, sql, id, accts, "day:"+now.Format("2006-01-02"), "month:"+now.Format("2006-01")).
		Scan(&v.AccountID, &v.AccountName, &pj, &day, &month)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ap, false, nil
	}
	if err != nil {
		return v, ap, false, err
	}
	if pj != nil {
		if err := json.Unmarshal(pj, &ap); err != nil {
			return v, ap, false, err
		}
	}
	v.Models, v.Tools, v.Payees, v.Assets = nn(ap.Models), nn(ap.Tools), nn(ap.Payees), nn(ap.Assets)
	v.DailyBudget, v.MonthlyBudget, v.TaskBudget = optDollars(ap.DailyBudget), optDollars(ap.MonthlyBudget), optDollars(ap.TaskBudget)
	v.VelocityPerMinute, v.ApprovalThreshold, v.MaxPerPayment = optDollars(ap.VelocityPerMinute), optDollars(ap.ApprovalThreshold), optDollars(ap.MaxPerPayment)
	v.SpendToday, v.SpendThisMonth = dollars(day), dollars(month)
	v.Version = accountVersion(ap)
	return v, ap, true, nil
}

func (s *Server) handleAccountPolicy(w http.ResponseWriter, r *http.Request, p Principal) {
	ctx, cancel := s.ctx(r)
	defer cancel()
	v, _, ok, err := s.readAccountPolicy(ctx, s.pool, p.Accounts, r.PathValue("id"), false)
	switch {
	case err != nil:
		s.fail(w, err)
	case !ok:
		writeErr(w, http.StatusNotFound, "not_found", "no such account")
	default:
		w.Header().Set("ETag", v.Version)
		writeJSON(w, http.StatusOK, v)
	}
}

// handleSetAccountPolicy replaces an account's policy: the same rules as an
// agent write (role, tenant, If-Match, one console_audit row in the same
// transaction).
func (s *Server) handleSetAccountPolicy(w http.ResponseWriter, r *http.Request, p Principal) {
	const action = "set_account_policy"
	id := r.PathValue("id")
	var e accountPolicyEdit
	if err := decodeBody(r, &e); err != nil {
		s.refusedBody(w, p, action, id, err)
		return
	}
	next, err := e.policy()
	if err != nil {
		s.refusedBody(w, p, action, id, err)
		return
	}
	match, ok := s.ifMatch(w, r, p, action, id, false, "account policy")
	if !ok {
		return
	}
	ctx, cancel := s.ctx(r)
	defer cancel()
	reqID := uuid.NewString()
	w.Header().Set("X-Request-Id", reqID)

	var view accountPolicyView
	err = s.inWriteTx(ctx, func(tx pgx.Tx) error {
		cur, curP, found, err := s.readAccountPolicy(ctx, tx, p.Accounts, id, true)
		if err != nil {
			return err
		}
		if !found {
			return &apiErr{http.StatusNotFound, "not_found", "no such account"}
		}
		if match != cur.Version {
			view = cur
			return &apiErr{http.StatusConflict, "version_conflict", "the account policy changed since you read it; here is its current state"}
		}
		changed := accountVersion(next) != cur.Version
		pj, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if changed {
			if _, err := tx.Exec(ctx, `INSERT INTO account_policies (account_id, policy) VALUES ($1, $2)
				ON CONFLICT (account_id) DO UPDATE SET policy = $2, updated_at = now()`, id, pj); err != nil {
				return err
			}
		}
		before, _ := json.Marshal(curP)
		if _, err := tx.Exec(ctx, `INSERT INTO console_audit (request_id, actor_sub, actor_name, tenant, action,
			target_type, target_id, account_id, changed, before, after) VALUES ($1,$2,$3,$4,$5,'account',$6,$6,$7,$8,$9)`,
			reqID, p.Subject, p.Name, p.Tenant, action, id, changed, before, pj); err != nil {
			return err
		}
		v, _, _, err := s.readAccountPolicy(ctx, tx, p.Accounts, id, false)
		view = v
		return err
	})
	var ae *apiErr
	switch {
	case errors.As(err, &ae) && ae.code == "version_conflict":
		s.logRefusedWrite(p, action, id, ae.code)
		w.Header().Set("ETag", view.Version)
		writeJSON(w, http.StatusConflict, map[string]any{"error": ae.code, "message": ae.msg, "current": view})
	case errors.As(err, &ae):
		s.logRefusedWrite(p, action, id, ae.code)
		writeErr(w, ae.status, ae.code, ae.msg)
	case err != nil:
		s.fail(w, err)
	default:
		s.cfg.Log.Info("console-api: write", "action", action, "account", id, "actor", p.Subject, "tenant", p.Tenant, "request_id", reqID)
		w.Header().Set("ETag", view.Version)
		writeJSON(w, http.StatusOK, view)
	}
}
