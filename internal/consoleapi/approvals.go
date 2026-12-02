package consoleapi

// Gate's approval queue: requests above an agent's approval threshold that
// wait for a person (internal/approval). Anyone signed in may read the
// tenant's queue; only the Approver role decides (Admin does not imply it).
// A decision goes through approval.Queue in the write path's one transaction,
// with its console_audit row, and the money side (a deny releases the hold)
// runs after the commit, exactly as the CLI's `agentgate approve` does.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/bank"
)

// bankTool is the tool name of the bank rail (server.BankTool; a test keeps
// them equal).
const bankTool = "mercury/ach"

// isBankTool: every bank method has its own tool name (mercury/ach, mercury/wire).
func isBankTool(s string) bool {
	for _, m := range bank.Methods() {
		if m.Tool() == s {
			return true
		}
	}
	return false
}

const (
	approvalsPage = 50
	maxNoteLen    = 280
)

// Statuses the API shows. "waiting" is exactly what overview.open_approvals
// counts: pending and not yet past its expiry.
const (
	apprWaiting = "waiting"
	apprAllowed = "allowed" // allowed, the replay has not run yet
	apprUsed    = "used"    // allowed and the replay ran
	apprDenied  = "denied"
	apprExpired = "expired"
)

// waitingSQL is the one definition of a waiting approval, shared by the list
// and the overview count. $now is the parameter number of the current time.
func waitingSQL(alias, now string) string {
	return alias + `.status = 'pending' AND ` + alias + `.expires_at > ` + now
}

type approvalView struct {
	ID        string     `json:"id"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	AgentID   string     `json:"agent_id"`
	AgentName string     `json:"agent_name"`
	AccountID string     `json:"account_id"`
	Rail      string     `json:"rail"`    // x402 | bank | model | tool
	Subject   string     `json:"subject"` // the tool or model
	Amount    usd        `json:"amount"`
	Payee     string     `json:"payee"`
	Network   string     `json:"network"` // CAIP-2; "" when not recorded
	Asset     string     `json:"asset"`   // CAIP-19; "" on the bank rail or when not recorded
	Reason    string     `json:"reason"`
	Threshold *usd       `json:"threshold"` // the approval threshold that was hit; null when not recorded
	Status    string     `json:"status"`    // waiting | allowed | used | denied | expired
	DecidedBy string     `json:"decided_by"`
	DecidedAt *time.Time `json:"decided_at"`
	UsedAt    *time.Time `json:"used_at"`
}

func rail(a approval.Approval) string {
	switch {
	case a.Kind == "payment" && isBankTool(a.Subject):
		return "bank"
	case a.Kind == "payment":
		return "x402"
	}
	return a.Kind
}

func viewApproval(a approval.Approval, agentName string, now time.Time) approvalView {
	v := approvalView{ID: a.ID, CreatedAt: a.CreatedAt, ExpiresAt: a.ExpiresAt, AgentID: a.AgentID, AgentName: agentName,
		AccountID: a.AccountID, Rail: rail(a), Subject: a.Subject, Amount: dollars(int64(a.Amount)), Payee: a.Payee,
		Network: a.Network, Asset: a.Asset, Reason: a.Reason, Threshold: optDollars(a.Threshold),
		DecidedBy: a.DecidedBy, DecidedAt: a.DecidedAt, UsedAt: a.ConsumedAt}
	switch a.Status {
	case approval.Pending:
		v.Status = apprWaiting
		if !now.Before(a.ExpiresAt) {
			v.Status = apprExpired // past its time; the queue marks it on its next sweep
		}
	case approval.Approved:
		v.Status = apprAllowed
	case approval.Consumed:
		v.Status = apprUsed
	case approval.Denied:
		v.Status = apprDenied
	default:
		v.Status = apprExpired
	}
	return v
}

// approvalsOn reads approvals of the caller's accounts on the read pool or a
// write's transaction: one by id, or a page by status.
func (s *Server) approvalsOn(ctx context.Context, db querier, accts []string, id, status string, after *cursor) ([]approvalView, error) {
	now := s.now().UTC()
	q := `SELECT ` + prefixed("a", approval.Cols) + `, COALESCE(g.name, '') FROM approvals a LEFT JOIN agents g ON g.id = a.agent_id
		WHERE a.account_id = ANY($1)`
	args := []any{accts}
	arg := func(v any) string { args = append(args, v); return "$" + strconv.Itoa(len(args)) }
	switch status {
	case apprWaiting:
		q += ` AND ` + waitingSQL("a", arg(now))
	case "decided":
		q += ` AND NOT (` + waitingSQL("a", arg(now)) + `)`
	}
	if id != "" {
		q += ` AND a.id = ` + arg(id)
	} else if after != nil {
		q += ` AND (a.created_at, a.id) < (` + arg(after.At) + `, ` + arg(after.ID) + `)`
	}
	q += ` ORDER BY a.created_at DESC, a.id DESC LIMIT ` + strconv.Itoa(approvalsPage+1)
	rows, err := db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []approvalView{}
	for rows.Next() {
		var name string
		a, err := approval.Scan(scanWith{rows, &name})
		if err != nil {
			return nil, err
		}
		out = append(out, viewApproval(a, name, now))
	}
	return out, rows.Err()
}

// scanWith appends extra destinations to a row's scan.
type scanWith struct {
	pgx.Row
	extra *string
}

func (r scanWith) Scan(dst ...any) error { return r.Row.Scan(append(dst, r.extra)...) }

// prefixed qualifies a column list with a table alias.
func prefixed(alias, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

func (s *Server) handleApprovals(w http.ResponseWriter, r *http.Request, p Principal) {
	q := r.URL.Query()
	status := q.Get("status")
	switch status {
	case "":
		status = apprWaiting
	case apprWaiting, "decided":
	default:
		writeErr(w, http.StatusBadRequest, "bad_request", "status must be waiting or decided")
		return
	}
	var after *cursor
	if v := q.Get("cursor"); v != "" {
		c, err := decodeCursor(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "bad cursor")
			return
		}
		after = c
	}
	ctx, cancel := s.ctx(r)
	defer cancel()
	list, err := s.approvalsOn(ctx, s.pool, p.Accounts, "", status, after)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := map[string]any{"approvals": list, "next_cursor": nil}
	if len(list) > approvalsPage {
		out["approvals"] = list[:approvalsPage]
		last := list[approvalsPage-1]
		out["next_cursor"] = cursor{At: last.CreatedAt, ID: last.ID}.encode()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleApproval(w http.ResponseWriter, r *http.Request, p Principal) {
	ctx, cancel := s.ctx(r)
	defer cancel()
	list, err := s.approvalsOn(ctx, s.pool, p.Accounts, r.PathValue("id"), "", nil)
	switch {
	case err != nil:
		s.fail(w, err)
	case len(list) != 1:
		writeErr(w, http.StatusNotFound, "not_found", "no such approval")
	default:
		writeJSON(w, http.StatusOK, list[0])
	}
}

// requesterOf names the person who caused an approval, for the separation
// of duties check: a person may not decide their own request. Gate's
// requests come from agents, and today neither an approval nor an agent
// records a human requester or owner, so it returns "" (no one to compare).
// When such data exists, return it here; TestSelfApprovalIsRefused already
// covers the check through Server.requester.
func requesterOf(_ context.Context, _ pgx.Tx, _ approval.Approval) (string, error) { return "", nil }

// requesterFunc is the type of requesterOf; tests set Server.requester.
type requesterFunc func(ctx context.Context, tx pgx.Tx, a approval.Approval) (string, error)

func (s *Server) handleAllow(w http.ResponseWriter, r *http.Request, p Principal) {
	s.decideApproval(w, r, p, "approval_allow", true)
}

func (s *Server) handleDeny(w http.ResponseWriter, r *http.Request, p Principal) {
	s.decideApproval(w, r, p, "approval_deny", false)
}

// decideApproval allows or denies one waiting approval, once. The decision's
// state is the precondition (waiting -> decided happens once), so there is
// no If-Match: a second decision, or one past the expiry, gets 409 with the
// entry as it is.
func (s *Server) decideApproval(w http.ResponseWriter, r *http.Request, p Principal, action string, allow bool) {
	id := r.PathValue("id")
	var body struct {
		Note *string `json:"note"`
	}
	// The body is optional: none at all, or only whitespace, is {} whatever
	// the Content-Type says.
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		s.refusedBody(w, p, action, id, bad("cannot read the body"))
		return
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if err := decodeBody(r, &body); err != nil {
			s.refusedBody(w, p, action, id, err)
			return
		}
	}
	note := ""
	if body.Note != nil {
		note = strings.TrimSpace(*body.Note)
	}
	if utf8.RuneCountInString(note) > maxNoteLen {
		s.refusedBody(w, p, action, id, bad("note is longer than %d characters", maxNoteLen))
		return
	}
	ctx, cancel := s.ctx(r)
	defer cancel()
	reqID := uuid.NewString()
	w.Header().Set("X-Request-Id", reqID)
	by := "console:" + p.Subject // the CLI's actor string, with the console's prefix
	q := s.approvalQueue()

	var view approvalView
	var decided approval.Approval
	var decErr error
	err = s.inWriteTx(ctx, func(tx pgx.Tx) error {
		// The tenant filter, and a lock so two decisions of one entry queue.
		cur, err := approval.Scan(tx.QueryRow(ctx, `SELECT `+approval.Cols+` FROM approvals WHERE id = $1 AND account_id = ANY($2) FOR UPDATE`,
			id, p.Accounts))
		if errors.Is(err, pgx.ErrNoRows) {
			return &apiErr{http.StatusNotFound, "not_found", "no such approval"}
		}
		if err != nil {
			return err
		}
		find := s.requester
		if find == nil {
			find = requesterOf
		}
		who, err := find(ctx, tx, cur)
		if err != nil {
			return err
		}
		if who != "" && who == p.Subject {
			return &apiErr{http.StatusForbidden, "self_approval", "you caused this request, so someone else must decide it"}
		}
		if allow {
			decided, decErr = q.AllowTx(ctx, tx, id, by)
		} else {
			decided, decErr = q.DenyTx(ctx, tx, id, by)
		}
		if errors.Is(decErr, approval.ErrExpired) || errors.Is(decErr, approval.ErrNotPending) {
			return &apiErr{http.StatusConflict, "already_decided", "this approval is no longer waiting; here is its current state"}
		}
		if decErr != nil {
			return decErr
		}
		before, _ := json.Marshal(map[string]any{"status": string(cur.Status)})
		after, _ := json.Marshal(map[string]any{"status": string(decided.Status), "decided_by": by, "note": note,
			"amount_nanos": int64(decided.Amount), "agent_id": decided.AgentID})
		if _, err := tx.Exec(ctx, `INSERT INTO console_audit (request_id, actor_sub, actor_name, tenant, action,
			target_type, target_id, account_id, changed, before, after) VALUES ($1,$2,$3,$4,$5,'approval',$6,$7,true,$8,$9)`,
			reqID, p.Subject, p.Name, p.Tenant, action, id, decided.AccountID, before, after); err != nil {
			return err
		}
		v, err := s.approvalsOn(ctx, tx, p.Accounts, id, "", nil)
		if err != nil || len(v) != 1 {
			return errors.Join(err, errors.New("console-api: the decided approval is not visible in its own transaction"))
		}
		view = v[0]
		return nil
	})
	// The money side, after the commit (or after a refusal that found the entry past its time).
	var ae0 *apiErr
	switch {
	case err == nil || errors.Is(decErr, approval.ErrExpired):
		q.AfterDecision(context.WithoutCancel(ctx), decided, decErr)
	case decErr == nil && decided.ID != "" && !errors.As(err, &ae0):
		// The decision was made in the transaction and then something failed,
		// the commit itself perhaps: it may have committed. Read the entry as
		// stored; a denied or expired one gets its hold released (idempotent).
		if a, serr := q.Settle(context.WithoutCancel(ctx), id); serr != nil {
			s.cfg.Log.Error("console-api: approval state unknown after a failed write; the next sweep releases a denied hold",
				"approval_id", id, "hold_id", decided.HoldID, "err", serr)
		} else {
			s.cfg.Log.Warn("console-api: approval write failed", "approval_id", id, "hold_id", a.HoldID, "stored_status", string(a.Status), "err", err)
		}
	}

	var ae *apiErr
	switch {
	case errors.As(err, &ae) && ae.status == http.StatusConflict:
		s.logRefusedWrite(p, action, id, ae.code)
		if v, rerr := s.approvalsOn(ctx, s.pool, p.Accounts, id, "", nil); rerr == nil && len(v) == 1 {
			writeJSON(w, http.StatusConflict, map[string]any{"error": ae.code, "message": ae.msg, "current": v[0]})
			return
		}
		writeErr(w, ae.status, ae.code, ae.msg)
	case errors.As(err, &ae):
		s.logRefusedWrite(p, action, id, ae.code)
		writeErr(w, ae.status, ae.code, ae.msg)
	case err != nil:
		s.fail(w, err)
	default:
		s.cfg.Log.Info("console-api: write", "action", action, "approval", id, "actor", p.Subject, "tenant", p.Tenant, "request_id", reqID)
		writeJSON(w, http.StatusOK, view)
	}
}
