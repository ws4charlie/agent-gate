package consoleapi

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

type accountUse struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Balance     usd    `json:"balance"`
	Available   usd    `json:"available"` // balance less money held for calls in flight
	SpendToday  usd    `json:"spend_today"`
	SpendMonth  usd    `json:"spend_month"`
	DailyBudget usd    `json:"daily_budget"` // the sum of its active agents' daily budgets; 0: none set
	// BudgetUsedPct is spend today as a share of DailyBudget (0-100+); null without a budget.
	BudgetUsedPct *float64 `json:"budget_used_pct"`
}

type alert struct {
	Kind    string     `json:"kind"`  // low_balance (an account, or "Gate wallet") | agent_killed | key_expiring | cert_expiring
	Level   string     `json:"level"` // warn | bad
	Subject string     `json:"subject"`
	Detail  string     `json:"detail"`
	At      *time.Time `json:"at"`
}

type overviewView struct {
	At            time.Time        `json:"at"`
	SpendToday    usd              `json:"spend_today"`
	SpendMonth    usd              `json:"spend_month"`
	Accounts      []accountUse     `json:"accounts"`
	PaymentsToday map[string]int64 `json:"payments_today"` // by rail: x402, bank
	OpenApprovals int64            `json:"open_approvals"`
	Alerts        []alert          `json:"alerts"`
}

const expirySoon = 30 * 24 * time.Hour

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request, p Principal) {
	ctx, cancel := s.ctx(r)
	defer cancel()
	ov, err := s.overview(ctx, p)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ov)
}

func (s *Server) overview(ctx context.Context, p Principal) (*overviewView, error) {
	accts := p.Accounts
	now := s.now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	ov := &overviewView{At: now, Accounts: []accountUse{}, Alerts: []alert{},
		PaymentsToday: map[string]int64{"x402": 0, "bank": 0}}

	// Spend: every charge in the audit log, including money a payment
	// settled after the gateway lost track of it (unmetered_nanos).
	rows, err := s.pool.Query(ctx, `SELECT a.id, a.name, a.status, a.balance_nanos, a.held_nanos,
			COALESCE(SUM(e.cost_nanos + e.unmetered_nanos) FILTER (WHERE e.at >= $2), 0)::bigint,
			COALESCE(SUM(e.cost_nanos + e.unmetered_nanos), 0)::bigint,
			(SELECT COALESCE(SUM((g.scope->>'daily_budget_nanos')::bigint), 0)::bigint FROM agents g
				WHERE g.account_id = a.id AND g.status = 'active')
		FROM accounts a LEFT JOIN audit_events e ON e.account_id = a.id AND e.at >= $3
		WHERE a.id = ANY($1) GROUP BY a.id ORDER BY a.name, a.id`, accts, day, month)
	if err != nil {
		return nil, err
	}
	var today, monthTotal int64
	ov.Accounts, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (accountUse, error) {
		var a accountUse
		var bal, held, d, m, budget int64
		if err := row.Scan(&a.ID, &a.Name, &a.Status, &bal, &held, &d, &m, &budget); err != nil {
			return a, err
		}
		a.Balance, a.Available, a.SpendToday, a.SpendMonth, a.DailyBudget = dollars(bal), dollars(bal-held), dollars(d), dollars(m), dollars(budget)
		if budget > 0 {
			pct := float64(d) * 100 / float64(budget)
			a.BudgetUsedPct = &pct
		}
		today, monthTotal = today+d, monthTotal+m
		return a, nil
	})
	if err != nil {
		return nil, err
	}
	if ov.Accounts == nil {
		ov.Accounts = []accountUse{}
	}
	ov.SpendToday, ov.SpendMonth = dollars(today), dollars(monthTotal)

	var x402, bank int64
	// Payments today by rail: x402 requests (the reconciler's own rows are
	// not requests) and bank payments created today.
	if err := s.pool.QueryRow(ctx, `SELECT
			(SELECT COUNT(*) FROM audit_events WHERE account_id = ANY($1) AND kind = 'payment' AND provider = 'x402'
				AND status NOT LIKE 'reconciled_%' AND at >= $2),
			(SELECT COUNT(*) FROM bank_payments WHERE account_id = ANY($1) AND created_at >= $2),
			(SELECT COUNT(*) FROM approvals ap WHERE ap.account_id = ANY($1) AND `+waitingSQL("ap", "$3")+`)`,
		accts, day, now).Scan(&x402, &bank, &ov.OpenApprovals); err != nil {
		return nil, err
	}
	ov.PaymentsToday["x402"], ov.PaymentsToday["bank"] = x402, bank

	// Alerts.
	if s.cfg.LowBalance > 0 {
		for _, a := range ov.Accounts {
			if a.Status == "active" && a.Available.Nanos < int64(s.cfg.LowBalance) {
				ov.Alerts = append(ov.Alerts, alert{Kind: "low_balance", Level: "warn", Subject: a.Name,
					Detail: "available " + a.Available.USD + ", alert below " + s.cfg.LowBalance.String()})
			}
		}
	}
	// Gate's own wallet, from the same cached read GET /wallet serves; for
	// the platform's tenants only.
	if a := s.walletAlert(ctx, p); a != nil {
		ov.Alerts = append(ov.Alerts, *a)
	}
	rows, err = s.pool.Query(ctx, `SELECT 'agent_killed', name, status_at FROM agents
			WHERE account_id = ANY($1) AND status = 'killed'
		UNION ALL
		SELECT 'key_expiring', name, key_expires_at FROM agents
			WHERE account_id = ANY($1) AND status = 'active' AND api_key_enabled AND key_expires_at < $2
		ORDER BY 1, 2`, accts, now.Add(expirySoon))
	if err != nil {
		return nil, err
	}
	more, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (alert, error) {
		var a alert
		if err := row.Scan(&a.Kind, &a.Subject, &a.At); err != nil {
			return a, err
		}
		switch a.Kind {
		case "agent_killed":
			a.Level, a.Detail = "bad", "the agent is killed"
		default:
			a.Level, a.Detail = "warn", "the agent's API key expires within 30 days"
			if a.At != nil && a.At.Before(now) {
				a.Level, a.Detail = "bad", "the agent's API key has expired"
			}
		}
		return a, nil
	})
	if err != nil {
		return nil, err
	}
	ov.Alerts = append(ov.Alerts, more...)
	if c := readCert(s.cfg.VaultCertFile); c != nil && c.NotAfter.Before(now.Add(expirySoon)) {
		at := c.NotAfter
		ov.Alerts = append(ov.Alerts, alert{Kind: "cert_expiring", Level: "warn", Subject: "Vault client certificate",
			Detail: "Gate's client certificate for QuorumVault expires within 30 days", At: &at})
	}
	return ov, nil
}
