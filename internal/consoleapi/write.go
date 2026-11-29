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
func (a agentState) version() string {
	b, _ := json.Marshal(a)
	h := sha256.Sum256(b)
	return `"` + hex.EncodeToString(h[:8]) + `"`
}

// mutation turns the current state into the next one, or refuses.
type mutation func(cur agentState) (agentState, error)

// writeAgent runs one write. allowStar lets If-Match: * through (kill only:
// an emergency stop must not fail on a stale page).
func (s *Server) writeAgent(w http.ResponseWriter, r *http.Request, p Principal, action, id string, allowStar bool, m mutation) {
	match := strings.TrimSpace(r.Header.Get("If-Match"))
	if match == "" {
		writeErr(w, http.StatusPreconditionRequired, "precondition_required",
			"send If-Match with the agent's version (its ETag); a write without it could overwrite a change you have not seen")
		return
	}
	if match == "*" && !allowStar {
		writeErr(w, http.StatusPreconditionRequired, "precondition_required", "If-Match: * is accepted only for kill; send the agent's version")
		return
	}
	ctx, cancel := s.ctx(r)
	defer cancel()
	reqID := uuid.NewString()
	w.Header().Set("X-Request-Id", reqID)

	err := func() error {
		tx, err := s.wpool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

		// The tenant filter: the same account list every read uses.
		var acct string
		var cur agentState
		var scope []byte
		err = tx.QueryRow(ctx, `SELECT account_id, name, status, scope FROM agents
			WHERE id = $1 AND account_id = ANY($2) AND status <> 'revoked' FOR UPDATE`, id, p.Accounts).
			Scan(&acct, &cur.Name, &cur.Status, &scope)
		if errors.Is(err, pgx.ErrNoRows) {
			return &apiErr{http.StatusNotFound, "not_found", "no such agent"}
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(scope, &cur.Scope); err != nil {
			return err
		}
		if match != "*" && match != cur.version() {
			return &apiErr{http.StatusConflict, "version_conflict", "the agent changed since you read it; here is its current state"}
		}
		next, err := m(cur)
		if err != nil {
			return err
		}
		changed := next.version() != cur.version()
		if changed {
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
		return tx.Commit(ctx)
	}()

	var ae *apiErr
	switch {
	case errors.As(err, &ae) && ae.code == "version_conflict":
		// 409 carries the current state and its version, so the console can
		// show what changed and retry on top of it.
		cur, gerr := s.agents(ctx, p.Accounts, id)
		if gerr != nil || len(cur) != 1 {
			writeErr(w, ae.status, ae.code, ae.msg)
			return
		}
		w.Header().Set("ETag", cur[0].Version)
		writeJSON(w, http.StatusConflict, map[string]any{"error": ae.code, "message": ae.msg, "current": cur[0]})
	case errors.As(err, &ae):
		writeErr(w, ae.status, ae.code, ae.msg)
	case err != nil:
		s.fail(w, err)
	default:
		s.cfg.Log.Info("console-api: write", "action", action, "agent", id, "actor", p.Subject, "tenant", p.Tenant, "request_id", reqID)
		list, err := s.agents(ctx, p.Accounts, id)
		if err != nil || len(list) != 1 {
			s.fail(w, errors.Join(err, errors.New("agent gone after write")))
			return
		}
		w.Header().Set("ETag", list[0].Version)
		writeJSON(w, http.StatusOK, list[0])
	}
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
		writeAPIErr(w, err)
		return
	}
	if body.Name == nil || !agents.ValidName(*body.Name) {
		writeErr(w, http.StatusBadRequest, "bad_request", "name is required: 1 to 64 of letters, digits and . _ -")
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
		writeAPIErr(w, err)
		return
	}
	sc, err := e.scope()
	if err != nil {
		writeAPIErr(w, err)
		return
	}
	s.writeAgent(w, r, p, "set_policy", r.PathValue("id"), false, func(cur agentState) (agentState, error) {
		cur.Scope = sc
		return cur, nil
	})
}

func writeAPIErr(w http.ResponseWriter, err error) {
	var ae *apiErr
	if errors.As(err, &ae) {
		writeErr(w, ae.status, ae.code, ae.msg)
		return
	}
	writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
}
