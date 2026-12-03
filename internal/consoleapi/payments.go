package consoleapi

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ws4charlie/agent-gate/internal/x402"
)

// Paging and range limits: every query is bounded.
const (
	defaultPageSize = 50
	maxPageSize     = 200
	defaultRange    = 30 * 24 * time.Hour
	maxRange        = 92 * 24 * time.Hour
)

type paymentView struct {
	ID        string    `json:"id"`
	Rail      string    `json:"rail"` // x402 | bank
	At        time.Time `json:"at"`
	AccountID string    `json:"account_id"`
	AgentID   string    `json:"agent_id"`
	AgentName string    `json:"agent_name"`
	Tool      string    `json:"tool"`
	Status    string    `json:"status"`  // the audit status (x402) or bank payment state (bank)
	Outcome   string    `json:"outcome"` // paid | refused | failed | pending
	Amount    usd       `json:"amount"`  // what the payment was for
	Charged   usd       `json:"charged"` // what left the account
	Payee     string    `json:"payee"`
	// Gate's policy decision: allow | deny | approval, its rule and reason.
	Decision string `json:"decision"`
	Rule     string `json:"rule"`
	Reason   string `json:"reason"`
	// QuorumVault's answer (x402 on a chain): signed | refused | bad_signature
	// | unavailable | error, and Vault's refusal code.
	VaultOutcome string `json:"vault_outcome"`
	VaultCode    string `json:"vault_code"`
	// VaultCredentialID is the Gate credential of the Vault attempt recorded
	// on this payment's own audit row (null when Vault was not asked, on the
	// bank rail, and for a row from before migration 0014). Read from that
	// row, never joined from another: at most one attempt per request.
	VaultCredentialID *string `json:"vault_credential_id"`
	TxHash            string  `json:"tx_hash"`  // x402: the settlement transaction
	BankRef           string  `json:"bank_ref"` // bank: Mercury's transaction (or request) id
	// Network is the CAIP-2 chain an x402 payment was signed for, from the
	// authorization recorded on its hold (null when nothing was signed, for
	// a payment recorded before the chain was stored, and on the bank rail).
	// It is never inferred from the token address: Circle's USDC has the
	// same address on Base Sepolia and on the 31337 stand-in.
	Network *string `json:"network"`
}

// Outcome of an x402 request row, from its audit status and Vault outcome.
var x402Outcome = `CASE
	WHEN e.status = 'ok' THEN 'paid'
	WHEN e.status IN ('approval_required', 'settlement_pending') THEN 'pending'
	WHEN e.vault_outcome = 'refused' OR e.status IN ('policy_denied', 'approval_denied', 'approval_expired',
		'approval_mismatch', 'killed', 'insufficient_funds', 'account_inactive', 'unauthorized') THEN 'refused'
	ELSE 'failed' END`

var bankOutcome = `CASE
	WHEN b.state IN ('sent', 'settled') THEN 'paid'
	WHEN b.state = 'refused' THEN 'refused'
	WHEN b.state IN ('cancelled', 'failed', 'returned') THEN 'failed'
	ELSE 'pending' END`

// payments is both rails, one row per payment request, newest first. The
// reconciler's own audit rows are not requests and are left out. $1 is
// always the tenant's account ids.
var paymentsUnion = `SELECT 'x402:' || e.id AS id, 'x402' AS rail, e.at, e.account_id, e.agent_id,
		COALESCE(g.name, '') AS agent_name, e.model AS tool, e.status, ` + x402Outcome + ` AS outcome,
		COALESCE(NULLIF(d.amount_nanos, 0), e.cost_nanos) AS amount, e.cost_nanos AS charged,
		COALESCE(NULLIF(e.vault_payee, ''), d.payee, '') AS payee,
		COALESCE(d.decision, '') AS decision, COALESCE(d.rule, '') AS rule, COALESCE(d.reason, '') AS reason,
		COALESCE(e.vault_outcome, '') AS vault_outcome, COALESCE(e.vault_code, '') AS vault_code, e.vault_credential_id,
		e.upstream_id AS tx_hash, '' AS bank_ref,
		(SELECT h.upstream_id FROM holds h WHERE h.id = NULLIF(e.hold_id, '') AND h.provider = 'x402') AS auth_ref
	FROM audit_events e
	LEFT JOIN agents g ON g.id = e.agent_id
	LEFT JOIN LATERAL (SELECT d.decision, d.rule, d.reason, d.payee, d.amount_nanos FROM policy_decisions d
		WHERE d.request_id = e.request_id ORDER BY d.id DESC LIMIT 1) d ON true
	WHERE e.account_id = ANY($1) AND e.kind = 'payment' AND e.provider = 'x402' AND e.status NOT LIKE 'reconciled_%'
	UNION ALL
	SELECT b.id, 'bank', b.created_at, b.account_id, b.agent_id, COALESCE(g.name, ''), 'mercury/' || b.method, b.state, ` + bankOutcome + `,
		b.amount_nanos, CASE WHEN b.state IN ('sent', 'settled') THEN b.amount_nanos ELSE 0 END, b.recipient_id,
		CASE WHEN b.state = 'refused' THEN 'deny' WHEN b.state = 'awaiting_gate_approval' THEN 'approval' ELSE 'allow' END,
		b.rule, '', '', '', NULL::text, '', COALESCE(NULLIF(b.mercury_txn_id, ''), b.mercury_request_id), NULL::text
	FROM bank_payments b LEFT JOIN agents g ON g.id = b.agent_id
	WHERE b.account_id = ANY($1)`

// refNetwork is the chain an x402 authorization ref names, parsed here and
// not in SQL: a ref that is not valid JSON, or names no chain, gives null for
// its row and never fails the list.
func refNetwork(ref *string) *string {
	if ref == nil || *ref == "" {
		return nil
	}
	r, err := x402.DecodeAuthRef(*ref)
	if err != nil || r.Chain == "" {
		return nil
	}
	return &r.Chain
}

type paymentFilter struct {
	Rail, Outcome, Agent string
	From, To             time.Time
	Limit                int
	After                *cursor
}

// cursor is the last row of a page: (at, id), newest first.
type cursor struct {
	At time.Time
	ID string
}

func (c cursor) encode() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.At.UnixMicro(), 10) + "|" + c.ID))
}

func decodeCursor(s string) (*cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	us, id, ok := strings.Cut(string(raw), "|")
	n, err := strconv.ParseInt(us, 10, 64)
	if !ok || err != nil || id == "" || len(id) > 200 {
		return nil, fmt.Errorf("bad cursor")
	}
	at := time.UnixMicro(n).UTC()
	// Only a time a page could have ended on: keeps Postgres' timestamp range out of reach.
	if at.Year() < 2000 || at.Year() > 2999 {
		return nil, fmt.Errorf("bad cursor")
	}
	return &cursor{At: at, ID: id}, nil
}

func (s *Server) parsePaymentFilter(r *http.Request) (paymentFilter, error) {
	q := r.URL.Query()
	f := paymentFilter{Rail: q.Get("rail"), Outcome: q.Get("outcome"), Agent: q.Get("agent"), Limit: defaultPageSize}
	switch f.Rail {
	case "", "x402", "bank":
	default:
		return f, fmt.Errorf("rail must be x402 or bank")
	}
	switch f.Outcome {
	case "", "paid", "refused", "failed", "pending":
	default:
		return f, fmt.Errorf("outcome must be paid, refused, failed or pending")
	}
	if len(f.Agent) > 200 {
		return f, fmt.Errorf("agent is too long")
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxPageSize {
			return f, fmt.Errorf("limit must be 1 to %d", maxPageSize)
		}
		f.Limit = n
	}
	f.To = s.now().UTC()
	for _, p := range []struct {
		name string
		dst  *time.Time
	}{{"from", &f.From}, {"to", &f.To}} {
		if v := q.Get(p.name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return f, fmt.Errorf("%s must be an RFC 3339 time", p.name)
			}
			*p.dst = t.UTC()
		}
	}
	if f.From.IsZero() {
		f.From = f.To.Add(-defaultRange)
	}
	if !f.From.Before(f.To) {
		return f, fmt.Errorf("from must be before to")
	}
	if f.To.Sub(f.From) > maxRange {
		return f, fmt.Errorf("the time range may be at most 92 days")
	}
	if v := q.Get("cursor"); v != "" {
		c, err := decodeCursor(v)
		if err != nil {
			return f, fmt.Errorf("bad cursor")
		}
		f.After = c
	}
	return f, nil
}

func (s *Server) handlePayments(w http.ResponseWriter, r *http.Request, p Principal) {
	f, err := s.parsePaymentFilter(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	ctx, cancel := s.ctx(r)
	defer cancel()
	args := []any{p.Accounts, f.From, f.To}
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	q := `SELECT id, rail, at, account_id, agent_id, agent_name, tool, status, outcome, amount, charged, payee,
		decision, rule, reason, vault_outcome, vault_code, vault_credential_id, tx_hash, bank_ref, auth_ref
		FROM (` + paymentsUnion + `) p WHERE at >= $2 AND at < $3`
	if f.Rail != "" {
		q += ` AND rail = ` + arg(f.Rail)
	}
	if f.Outcome != "" {
		q += ` AND outcome = ` + arg(f.Outcome)
	}
	if f.Agent != "" {
		a := arg(f.Agent)
		q += ` AND (agent_id = ` + a + ` OR agent_name = ` + a + `)`
	}
	if f.After != nil {
		q += ` AND (at, id) < (` + arg(f.After.At) + `, ` + arg(f.After.ID) + `)`
	}
	q += ` ORDER BY at DESC, id DESC LIMIT ` + arg(f.Limit+1)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		s.fail(w, err)
		return
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (paymentView, error) {
		var v paymentView
		var amount, charged int64
		var ref *string
		err := row.Scan(&v.ID, &v.Rail, &v.At, &v.AccountID, &v.AgentID, &v.AgentName, &v.Tool, &v.Status, &v.Outcome,
			&amount, &charged, &v.Payee, &v.Decision, &v.Rule, &v.Reason, &v.VaultOutcome, &v.VaultCode, &v.VaultCredentialID, &v.TxHash, &v.BankRef, &ref)
		v.At, v.Amount, v.Charged, v.Network = v.At.UTC(), dollars(amount), dollars(charged), refNetwork(ref)
		return v, err
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	out := map[string]any{"payments": []paymentView{}, "next_cursor": nil}
	if len(list) > f.Limit {
		list = list[:f.Limit]
		last := list[len(list)-1]
		out["next_cursor"] = cursor{At: last.At, ID: last.ID}.encode()
	}
	if len(list) > 0 {
		out["payments"] = list
	}
	writeJSON(w, http.StatusOK, out)
}
