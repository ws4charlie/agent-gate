package consoleapi

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

// Every query below takes the tenant's account ids as an argument and filters
// by them. TestNoCrossTenantRows checks every endpoint with two tenants.

const queryTimeout = 10 * time.Second

func (s *Server) ctx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), queryTimeout)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.cfg.Log.Error("console-api: query", "err", err)
	writeErr(w, http.StatusInternalServerError, "internal_error", "internal error")
}

// ---- /me ----

type account struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type meView struct {
	Subject  string    `json:"subject"`
	Name     string    `json:"name"`
	Roles    []Role    `json:"roles"`
	Tenant   string    `json:"tenant"`
	Accounts []account `json:"accounts"`
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, p Principal) {
	ctx, cancel := s.ctx(r)
	defer cancel()
	accts, err := s.accounts(ctx, p.Accounts)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meView{Subject: p.Subject, Name: p.Name, Roles: p.Roles, Tenant: p.Tenant, Accounts: accts})
}

func (s *Server) accounts(ctx context.Context, ids []string) ([]account, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name FROM accounts WHERE id = ANY($1) ORDER BY name, id`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (account, error) {
		var a account
		return a, row.Scan(&a.ID, &a.Name)
	})
}

// ---- agents ----

// scopeView is an agent's policy. A limit is null for no limit; any value,
// 0 included, is enforced (0: nothing may be spent).
type scopeView struct {
	Models            []string `json:"models"`
	Tools             []string `json:"tools"`
	Payees            []string `json:"payees"`
	Assets            []string `json:"assets"` // CAIP-19; empty: any asset
	DailyBudget       *usd     `json:"daily_budget"`
	MonthlyBudget     *usd     `json:"monthly_budget"`
	TaskBudget        *usd     `json:"task_budget"`
	VelocityPerMinute *usd     `json:"velocity_per_minute"`
	ApprovalThreshold *usd     `json:"approval_threshold"`
	MaxPerPayment     *usd     `json:"max_per_payment"`
	Secrets           string   `json:"secrets"` // confirm | block
}

func nn(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// optDollars is a limit: nil (no limit) is null.
func optDollars(n *money.Nanos) *usd {
	if n == nil {
		return nil
	}
	u := dollars(int64(*n))
	return &u
}

func viewScope(sc policy.Scope) scopeView {
	return scopeView{Models: nn(sc.Models), Tools: nn(sc.Tools), Payees: nn(sc.Payees), Assets: nn(sc.Assets), Secrets: sc.SecretMode(),
		DailyBudget: optDollars(sc.DailyBudget), MonthlyBudget: optDollars(sc.MonthlyBudget), TaskBudget: optDollars(sc.TaskBudget),
		VelocityPerMinute: optDollars(sc.VelocityPerMinute), ApprovalThreshold: optDollars(sc.ApprovalThreshold),
		MaxPerPayment: optDollars(sc.MaxPerPayment)}
}

type agentView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	AccountID  string     `json:"account_id"`
	Status     string     `json:"status"` // active | killed | near_limit (active, 80%+ of the daily budget spent)
	StatusAt   *time.Time `json:"status_at"`
	SpendToday usd        `json:"spend_today"`
	Scope      scopeView  `json:"scope"`
	// How the agent proves who it is. Never the key or its hash.
	APIKey       string     `json:"api_key"`        // on | off
	KeyExpiresAt *time.Time `json:"key_expires_at"` // null: never
	PrevKeyUntil *time.Time `json:"prev_key_until"` // a rotated-away key still in its grace period
	SpiffeID     string     `json:"spiffe_id"`
	Rails        []string   `json:"rails"` // rails the agent paid on in the last 30 days: x402, bank
	// Version is the agent's ETag: send it as If-Match on a write.
	Version string `json:"version"`
}

// nearLimit is the share of the daily budget from which an active agent is near its limit.
const nearLimit = 0.8

// querier is what the agents query runs on: the read pool, or the write
// path's own transaction (so a write's answer needs no query after commit).
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func (s *Server) agents(ctx context.Context, accts []string, id string) ([]agentView, error) {
	return s.agentsOn(ctx, s.pool, accts, id)
}

func (s *Server) agentsOn(ctx context.Context, db querier, accts []string, id string) ([]agentView, error) {
	now := s.now().UTC()
	q := `SELECT g.id, g.name, g.account_id, g.status, g.status_at, g.scope, g.api_key_enabled, g.key_expires_at,
			CASE WHEN g.prev_key_hash IS NOT NULL AND g.prev_key_expires_at > $2 THEN g.prev_key_expires_at END,
			COALESCE(g.spiffe_id, ''), COALESCE(w.spent_nanos, 0),
			ARRAY(SELECT DISTINCT r FROM (
				SELECT 'x402' AS r FROM audit_events e WHERE e.agent_id = g.id AND e.account_id = g.account_id
					AND e.kind = 'payment' AND e.provider = 'x402' AND e.at > $2 - interval '30 days'
				UNION ALL
				SELECT 'bank' FROM bank_payments b WHERE b.agent_id = g.id AND b.account_id = g.account_id
					AND b.created_at > $2 - interval '30 days') u ORDER BY r)
		FROM agents g LEFT JOIN budget_windows w ON w.agent_id = g.id AND w.window_key = $3
		WHERE g.account_id = ANY($1) AND g.status <> 'revoked'`
	args := []any{accts, now, "day:" + now.Format("2006-01-02")}
	if id != "" {
		q += ` AND g.id = $4`
		args = append(args, id)
	}
	rows, err := db.Query(ctx, q+` ORDER BY g.name`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentView, error) {
		var a agentView
		var scope []byte
		var keyOn bool
		var spent int64
		if err := row.Scan(&a.ID, &a.Name, &a.AccountID, &a.Status, &a.StatusAt, &scope, &keyOn, &a.KeyExpiresAt,
			&a.PrevKeyUntil, &a.SpiffeID, &spent, &a.Rails); err != nil {
			return a, err
		}
		var sc policy.Scope
		if err := json.Unmarshal(scope, &sc); err != nil {
			return a, err
		}
		a.Version = agentState{Name: a.Name, Status: a.Status, Scope: sc}.version() // before near_limit, which is a view
		a.Scope, a.SpendToday = viewScope(sc), dollars(spent)
		a.APIKey = "off"
		if keyOn {
			a.APIKey = "on"
		}
		if a.Status == string(policy.StatusActive) && sc.DailyBudget != nil && float64(spent) >= nearLimit*float64(*sc.DailyBudget) {
			a.Status = "near_limit"
		}
		if a.Rails == nil {
			a.Rails = []string{}
		}
		return a, nil
	})
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request, p Principal) {
	ctx, cancel := s.ctx(r)
	defer cancel()
	list, err := s.agents(ctx, p.Accounts, "")
	if err != nil {
		s.fail(w, err)
		return
	}
	if list == nil {
		list = []agentView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": list})
}

func (s *Server) handleAgent(w http.ResponseWriter, r *http.Request, p Principal) {
	ctx, cancel := s.ctx(r)
	defer cancel()
	list, err := s.agents(ctx, p.Accounts, r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(list) != 1 {
		// Another tenant's agent is "not found" too: never confirm it exists.
		writeErr(w, http.StatusNotFound, "not_found", "no such agent")
		return
	}
	w.Header().Set("ETag", list[0].Version)
	writeJSON(w, http.StatusOK, list[0])
}

// ---- policies ----

type policyView struct {
	AgentID   string    `json:"agent_id"`
	AgentName string    `json:"agent_name"`
	AccountID string    `json:"account_id"`
	Status    string    `json:"status"`
	Scope     scopeView `json:"scope"`
	Version   string    `json:"version"` // the agent's ETag, for If-Match on PUT /policies/agents/{id}
}

func (s *Server) handlePolicies(w http.ResponseWriter, r *http.Request, p Principal) {
	ctx, cancel := s.ctx(r)
	defer cancel()
	agent, acct := r.URL.Query().Get("agent"), r.URL.Query().Get("account")
	if (agent == "") == (acct == "") {
		writeErr(w, http.StatusBadRequest, "bad_request", "give exactly one of agent or account")
		return
	}
	q := `SELECT g.id, g.name, g.account_id, g.status, g.scope FROM agents g
		WHERE g.account_id = ANY($1) AND g.status <> 'revoked' AND `
	if agent != "" {
		q += `(g.id = $2 OR g.name = $2)`
	} else {
		q += `g.account_id = $2`
	}
	rows, err := s.pool.Query(ctx, q+` ORDER BY g.name`, p.Accounts, agent+acct)
	if err != nil {
		s.fail(w, err)
		return
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (policyView, error) {
		var v policyView
		var scope []byte
		if err := row.Scan(&v.AgentID, &v.AgentName, &v.AccountID, &v.Status, &scope); err != nil {
			return v, err
		}
		var sc policy.Scope
		err := json.Unmarshal(scope, &sc)
		v.Scope = viewScope(sc)
		v.Version = agentState{Name: v.AgentName, Status: v.Status, Scope: sc}.version()
		return v, err
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	if len(list) == 0 {
		writeErr(w, http.StatusNotFound, "not_found", "no such agent or account")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policies": list})
}

// ---- vault status ----

type vaultView struct {
	SignerConfigured bool        `json:"signer_configured"`
	LastSignedAt     *time.Time  `json:"last_signed_at"`
	Window           string      `json:"window"` // the period the counts cover
	Outcomes         []countView `json:"outcomes"`
	Refusals         []countView `json:"refusals"` // Vault refusal codes
	ClientCert       *certView   `json:"client_cert"`
}

type countView struct {
	Key   string    `json:"key"`
	Count int64     `json:"count"`
	Last  time.Time `json:"last"`
}

type certView struct {
	NotAfter time.Time `json:"not_after"`
	Subject  string    `json:"subject"`
}

const vaultWindow = 7 * 24 * time.Hour

// handleVaultStatus is Gate's own record of its Vault signing: the vault_*
// columns of the audit rows. It calls no Vault endpoint.
func (s *Server) handleVaultStatus(w http.ResponseWriter, r *http.Request, p Principal) {
	ctx, cancel := s.ctx(r)
	defer cancel()
	now := s.now().UTC()
	v := vaultView{SignerConfigured: s.cfg.VaultConfigured, Window: "7d", Outcomes: []countView{}, Refusals: []countView{}}
	if err := s.pool.QueryRow(ctx, `SELECT MAX(at) FROM audit_events
		WHERE account_id = ANY($1) AND kind = 'payment' AND vault_outcome = 'signed'`, p.Accounts).Scan(&v.LastSignedAt); err != nil {
		s.fail(w, err)
		return
	}
	for _, c := range []struct {
		col string
		dst *[]countView
	}{{"vault_outcome", &v.Outcomes}, {"vault_code", &v.Refusals}} {
		where := ``
		if c.col == "vault_code" {
			where = ` AND vault_outcome = 'refused'`
		}
		rows, err := s.pool.Query(ctx, `SELECT COALESCE(`+c.col+`, ''), COUNT(*), MAX(at) FROM audit_events
			WHERE account_id = ANY($1) AND kind = 'payment' AND vault_outcome IS NOT NULL AND at > $2`+where+`
			GROUP BY 1 ORDER BY 2 DESC, 1`, p.Accounts, now.Add(-vaultWindow))
		if err != nil {
			s.fail(w, err)
			return
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (countView, error) {
			var cv countView
			return cv, row.Scan(&cv.Key, &cv.Count, &cv.Last)
		})
		if err != nil {
			s.fail(w, err)
			return
		}
		if list != nil {
			*c.dst = list
		}
	}
	v.ClientCert = readCert(s.cfg.VaultCertFile)
	writeJSON(w, http.StatusOK, v)
}

// readCert reads a PEM certificate's expiry and subject; nil when there is
// no file or it cannot be read. Only the first certificate (the leaf) counts.
func readCert(path string) *certView {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	for {
		var b *pem.Block
		b, raw = pem.Decode(raw)
		if b == nil {
			return nil
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil
		}
		return &certView{NotAfter: c.NotAfter.UTC(), Subject: c.Subject.String()}
	}
}
