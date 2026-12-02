package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/audit"
	"github.com/ws4charlie/agent-gate/internal/card"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
	"github.com/ws4charlie/agent-gate/internal/provider"
	"github.com/ws4charlie/agent-gate/internal/run"
)

// Card purchase names. The tool name is what the agent's tool scope and the AI
// Registry see; the network is what the payee rule sees; the payee is the merchant.
const (
	CardTool    = "mercury/card"
	CardNetwork = "card"
)

// Audit status of a purchase Gate allowed: it is now expected at the card.
const StatusCardExpected = "card_expected"

type cardReq struct {
	CardID    string      `json:"card_id"`
	AmountUSD json.Number `json:"amount_usd"`
	Merchant  string      `json:"merchant"`
	Purpose   string      `json:"purpose"`
	IdemKey   string      `json:"idempotency_key"`
}

func cardView(p card.Purchase, last4 string, replay bool) map[string]any {
	v := map[string]any{"purchase_id": p.ID, "state": string(p.State), "card_id": p.CardID, "card_last4": last4,
		"amount_usd": money.Nanos(p.AmountCents * 10_000_000).String(), "merchant": p.Merchant}
	if p.State == card.PurchaseExpected {
		v["decision"] = "allowed"
		v["expires_at"] = p.ExpiresAt.UTC().Format(time.RFC3339)
		v["note"] = "Gate recorded the expected spend and moved no money. The swipe happens at Mercury, which enforces the card's own limit; Gate matches it afterwards."
	}
	if p.Rule != "" {
		v["rule"] = p.Rule
	}
	if replay {
		v["idempotent_replay"] = true
	}
	return v
}

// handleCardPurchase: POST /v1/card/purchases. Only routed when Server.Cards is set.
func (s *Server) handleCardPurchase(w http.ResponseWriter, r *http.Request) {
	reqID := uuid.NewString()
	ctx, span := s.Tracer.Start(r.Context(), "gateway.card_purchase", trace.WithAttributes(attribute.String("request.id", reqID)))
	c := &call{s: s, w: w, r: r, f: provider.FormatOpenAI, ctx: ctx, span: span, start: time.Now(),
		ev: audit.Event{RequestID: reqID, Kind: "payment", Provider: "mercury", Model: CardTool, At: time.Now()}}
	w.Header().Set("X-Request-Id", reqID)
	c.cardPurchase()
}

// handleCardGet: GET /v1/card/purchases/{id}, for the agent that owns the purchase's account.
func (s *Server) handleCardGet(w http.ResponseWriter, r *http.Request) {
	agent, err := s.authenticate(r.Context(), r)
	if err != nil {
		code, msg := authFailure(err)
		if !errors.Is(err, errUnauthorized) {
			code, msg = "internal_error", "internal error"
		}
		writeErr(w, provider.FormatOpenAI, http.StatusUnauthorized, code, msg, nil)
		return
	}
	p, err := s.Cards.Store.Purchase(r.Context(), r.PathValue("id"))
	if err != nil || p.AccountID != agent.AccountID { // not yours reads as not found
		writeErr(w, provider.FormatOpenAI, http.StatusNotFound, "not_found", "no such purchase", nil)
		return
	}
	last4 := ""
	if cd, err := s.Cards.Store.Card(r.Context(), p.CardID); err == nil {
		last4 = cd.Last4
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cardView(p, last4, false))
}

func cardRefusedStatus(rule string) int {
	switch rule {
	case policy.RuleBudgetDaily, policy.RuleBudgetTask, policy.RuleBudgetMonthly, policy.RuleVelocity,
		policy.RuleAccountDaily, policy.RuleAccountMonthly, card.RuleCardLimit:
		return http.StatusTooManyRequests
	}
	return http.StatusForbidden
}

func (c *call) cardPurchase() {
	s, cs := c.s, c.s.Cards
	agent, err := s.authenticate(c.ctx, c.r)
	if err != nil {
		if errors.Is(err, errUnauthorized) {
			code, msg := authFailure(err)
			c.fail(http.StatusUnauthorized, audit.StatusUnauthorized, code, msg, nil)
		} else {
			s.Log.Error("auth lookup", "err", err)
			c.fail(http.StatusInternalServerError, audit.StatusInternal, "internal_error", "internal error", nil)
		}
		return
	}
	c.agent = agent
	s.noteKeyExpiry(c.w, agent)
	acct := agent.AccountID
	c.ev.AccountID, c.ev.AgentID = acct, agent.ID
	if c.refuseInactive(policy.KindPayment) {
		return
	}
	if !c.beginRun(run.KindPayment) {
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, 1<<16))
	var in cardReq
	if err != nil || json.Unmarshal(body, &in) != nil || strings.TrimSpace(in.CardID) == "" || len(in.CardID) > 128 ||
		strings.TrimSpace(in.Merchant) == "" || len(in.Merchant) > 200 || len(in.Purpose) > 500 {
		c.fail(http.StatusBadRequest, audit.StatusBadRequest, "bad_request", "need JSON {card_id, amount_usd, merchant, purpose, idempotency_key}", nil)
		return
	}
	amount, err := money.FromUSD(in.AmountUSD.String())
	if err != nil || amount <= 0 || int64(amount)%10_000_000 != 0 { // cards settle in whole cents
		c.fail(http.StatusBadRequest, audit.StatusBadRequest, "bad_request", "amount_usd must be a positive amount in whole cents", nil)
		return
	}
	idem := strings.TrimSpace(in.IdemKey)
	if idem == "" {
		idem = strings.TrimSpace(c.r.Header.Get("Idempotency-Key"))
	}
	if idem == "" || len(idem) > 255 {
		c.fail(http.StatusBadRequest, audit.StatusBadRequest, "bad_request", "idempotency_key is required (at most 255 characters)", nil)
		return
	}
	task, ok := c.taskID()
	if !ok {
		return
	}
	in.CardID, in.Merchant = strings.TrimSpace(in.CardID), strings.TrimSpace(in.Merchant)
	cd, err := cs.Store.Card(c.ctx, in.CardID)
	if err != nil || cd.AccountID != acct { // another account's card reads as not found
		if err != nil && !errors.Is(err, card.ErrNotFound) {
			s.Log.Error("card lookup", "err", err)
			c.fail(http.StatusInternalServerError, audit.StatusInternal, "internal_error", "internal error", nil)
			return
		}
		c.fail(http.StatusNotFound, audit.StatusBadRequest, "card_not_found", "no such card", nil)
		return
	}
	cents := int64(amount) / 10_000_000
	fp := approval.Fingerprint("card", CardNetwork, cd.ID, itoa(int64(amount)), strings.ToLower(in.Merchant), task, in.Purpose)

	// Claim the key first: the purchase row is the claim, so a second request
	// with the same key finds it and never decides twice.
	actor := "agent:" + agent.ID
	row, created := card.Purchase{}, false
	base := card.Purchase{AccountID: acct, AgentID: agent.ID, CardID: cd.ID, IdemKey: idem, Fingerprint: fp, AmountCents: cents,
		Merchant: in.Merchant, Purpose: in.Purpose, TaskID: task, State: card.PurchaseReceived}
	if p, err := cs.Store.PurchaseByIdem(c.ctx, agent.ID, idem); err == nil {
		row = p
	} else if errors.Is(err, pgx.ErrNoRows) {
		row, created, err = cs.Store.CreatePurchase(c.ctx, base, actor, map[string]any{"request_id": c.ev.RequestID,
			"amount_usd": amount.String(), "merchant": in.Merchant, "card_id": cd.ID})
		if err != nil {
			s.Log.Error("card claim", "err", err)
			c.fail(http.StatusInternalServerError, audit.StatusInternal, "internal_error", "internal error", nil)
			return
		}
	} else {
		s.Log.Error("card lookup", "err", err)
		c.fail(http.StatusInternalServerError, audit.StatusInternal, "internal_error", "internal error", nil)
		return
	}
	if !created {
		switch {
		case row.Fingerprint != fp:
			c.fail(http.StatusUnprocessableEntity, audit.StatusIdempotencyConflict, "idempotency_conflict", "idempotency_key was used for a different purchase",
				map[string]any{"purchase_id": row.ID})
			return
		case row.State == card.PurchaseRefused:
			c.fail(cardRefusedStatus(row.Rule), StatusPolicyDenied, row.Rule, "this purchase was refused",
				map[string]any{"type": "policy_denied", "rule": row.Rule, "purchase_id": row.ID, "request_id": c.ev.RequestID})
			return
		case row.State == card.PurchaseFailed:
			c.fail(http.StatusConflict, audit.StatusDuplicate, "purchase_failed", "this purchase failed ("+row.Rule+"); send a new request with a new idempotency_key",
				map[string]any{"purchase_id": row.ID, "rule": row.Rule})
			return
		case row.State == card.PurchaseExpired:
			c.fail(http.StatusGone, audit.StatusDuplicate, "purchase_expired", "this purchase expired with no swipe; send a new request with a new idempotency_key",
				map[string]any{"purchase_id": row.ID})
			return
		case row.State == card.PurchaseReceived:
			c.fail(http.StatusConflict, audit.StatusDuplicate, "request_in_flight", "a request with this idempotency_key is being decided; retry shortly",
				map[string]any{"purchase_id": row.ID})
			return
		case row.State != card.PurchaseAwaitingApproval:
			c.writeJSON(http.StatusOK, cardView(row, cd.Last4, true))
			c.finish(audit.StatusDuplicate)
			return
		}
	}
	dctx := context.WithoutCancel(c.ctx)
	move := func(to card.PurchaseState, ch card.Change, facts map[string]any) (card.Purchase, error) {
		np, _, err := cs.Store.Transition(dctx, row.ID, to, actor, facts, ch, nil)
		if err != nil {
			s.Log.Error("card move", "request_id", c.ev.RequestID, "purchase", row.ID, "to", string(to), "err", err)
			return row, err
		}
		row = np
		return np, nil
	}

	cd = cs.Fresh(c.ctx, cd)   // the status as Mercury has it, when the stored one is old
	if cd.Status != "active" { // a frozen, cancelled or expired card is not spent from
		_, _ = move(card.PurchaseRefused, card.Change{Rule: "card_not_active"}, map[string]any{"card_status": cd.Status})
		c.fail(http.StatusForbidden, StatusPolicyDenied, "card_not_active", "the card is "+cd.Status,
			map[string]any{"type": "policy_denied", "rule": "card_not_active", "purchase_id": row.ID, "request_id": c.ev.RequestID})
		return
	}

	approved, approvalID, stop := c.checkApproval(idem, fp)
	if stop {
		if created {
			_, _ = move(card.PurchaseFailed, card.Change{Rule: "approval_lookup"}, nil)
		}
		return
	}

	// The purchase hangs its budget charge and its approval on a zero-amount
	// marker hold: no money is reserved. It lives through the approval wait and
	// the swipe window.
	if row.HoldID != "" {
		// A replay never reuses a hold that is gone (released with a denied or
		// expired approval, or by a sweep): the purchase fails.
		if st, err := cs.Store.HoldStatus(dctx, row.HoldID); err != nil || st != "active" {
			if err != nil {
				s.Log.Error("card hold status", "request_id", c.ev.RequestID, "err", err)
				c.fail(http.StatusInternalServerError, audit.StatusInternal, "internal_error", "internal error", nil)
				return
			}
			_, _ = move(card.PurchaseFailed, card.Change{Rule: "hold_not_active"}, nil)
			c.fail(http.StatusConflict, audit.StatusDuplicate, "purchase_failed", "the hold of this purchase is no longer active; send a new request with a new idempotency_key",
				map[string]any{"purchase_id": row.ID, "rule": "hold_not_active"})
			return
		}
	}
	if row.HoldID == "" {
		hid, err := cs.Store.MarkerHold(dctx, acct, agent.ID, idem, s.ApprovalTTL+cs.WindowFor()+time.Hour)
		if err == nil {
			err = cs.Store.SetHold(dctx, row.ID, hid)
			row.HoldID = hid
		}
		if err != nil {
			s.Log.Error("card hold", "request_id", c.ev.RequestID, "err", err)
			_, _ = move(card.PurchaseFailed, card.Change{Rule: "internal_error"}, nil)
			c.fail(http.StatusInternalServerError, audit.StatusInternal, "internal_error", "internal error", nil)
			return
		}
	}
	hold := ledger.Hold{ID: row.HoldID, AccountID: acct, Amount: 0, Status: "active"}
	c.ext.HoldID = hold.ID

	preq := policy.Request{AgentID: agent.ID, Kind: policy.KindPayment, Tool: CardTool, Payee: in.Merchant, Network: CardNetwork,
		Amount: amount, TaskID: task, HoldID: hold.ID, Approved: approved}
	d, ok := c.evaluate(preq, approvalID)
	c.notePayment(CardNetwork, int64(amount))
	if ok {
		c.noteDecision(d)
	}
	if !ok {
		c.release(hold, "policy unavailable")
		_, _ = move(card.PurchaseFailed, card.Change{Rule: "policy_unavailable"}, nil)
		return
	}
	facts := map[string]any{"request_id": c.ev.RequestID, "amount_usd": amount.String(), "merchant": in.Merchant, "card_id": cd.ID,
		"verdict": string(d.Verdict), "rule": d.Rule, "approval_id": approvalID}
	switch d.Verdict {
	case policy.Deny:
		c.release(hold, "policy: "+d.Rule)
		_, _ = move(card.PurchaseRefused, card.Change{Rule: d.Rule}, facts)
		c.denyResponse(d)
		return
	case policy.RequireApproval:
		if row.State == card.PurchaseReceived {
			if _, err := move(card.PurchaseAwaitingApproval, card.Change{Rule: d.Rule}, facts); err != nil {
				c.release(hold, "card purchase not recorded")
				_, _ = move(card.PurchaseFailed, card.Change{Rule: "internal_error"}, nil)
				c.fail(http.StatusInternalServerError, audit.StatusInternal, "internal_error", "internal error", nil)
				return
			}
		}
		c.queueCardApproval(hold, preq, idem, fp, d)
		return
	}
	if _, proof := d.Allowed(); !proof {
		nd := policy.Decision{Verdict: policy.Deny, Rule: RuleCedarNoProof, Reason: "no Go approval to sign with"}
		c.logDecision(preq, nd, approvalID)
		c.release(hold, "policy: "+nd.Rule)
		_, _ = move(card.PurchaseRefused, card.Change{Rule: nd.Rule}, facts)
		c.denyResponse(nd)
		return
	}
	if !c.charge(hold, preq) { // a lost budget race: the response is written, the hold released
		_, _ = move(card.PurchaseRefused, card.Change{Rule: c.ev.Err}, facts)
		return
	}

	// Allowed. Gate's own limit for the card is the last check, counted under a
	// lock per card; the purchase becomes "expected" in the same step.
	who := actor
	if row.State == card.PurchaseAwaitingApproval {
		by := ""
		if a, err := s.Approvals.Store.Get(dctx, approvalID); err == nil {
			by = a.DecidedBy
		}
		facts["approved_by"] = by
		who = "gate-approver:" + by
	}
	np, _, err := cs.Store.Transition(dctx, row.ID, card.PurchaseExpected, who, facts, card.Change{Rule: d.Rule, Window: cs.WindowFor()}, nil)
	switch {
	case errors.Is(err, card.ErrGateLimit):
		c.release(hold, "card_limit")
		_, _ = move(card.PurchaseRefused, card.Change{Rule: card.RuleCardLimit}, facts)
		c.fail(http.StatusTooManyRequests, StatusPolicyDenied, card.RuleCardLimit, "this purchase would take the card past the limit Gate holds for it",
			map[string]any{"type": "policy_denied", "rule": card.RuleCardLimit, "purchase_id": row.ID, "request_id": c.ev.RequestID})
		return
	case err != nil:
		s.Log.Error("card expect", "request_id", c.ev.RequestID, "err", err)
		c.release(hold, "card purchase not recorded")
		_, _ = move(card.PurchaseFailed, card.Change{Rule: "internal_error"}, nil)
		c.fail(http.StatusInternalServerError, audit.StatusInternal, "internal_error", "internal error", nil)
		return
	}
	c.writeJSON(http.StatusOK, cardView(np, cd.Last4, false))
	c.finish(StatusCardExpected)
}

// queueCardApproval parks a purchase that needs a Gate approver. It is
// queueApproval without the ledger step: a purchase has no funds to lock.
func (c *call) queueCardApproval(h ledger.Hold, req policy.Request, idem, fp string, d policy.Decision) {
	a, _, err := c.s.Approvals.Create(c.ctx, approval.Approval{AgentID: c.agent.ID, AccountID: c.agent.AccountID, IdemKey: idem,
		RequestID: c.ev.RequestID, Kind: string(req.Kind), Subject: req.Tool, Payee: req.Payee, Amount: req.Amount, TaskID: req.TaskID,
		Fingerprint: fp, HoldID: h.ID, Network: req.Network, Reason: d.Reason,
		Threshold: policy.EffectiveApproval(c.snap.Scope, c.snap.Account)}, c.s.ApprovalTTL)
	if err != nil {
		c.s.Log.Error("approval create", "request_id", c.ev.RequestID, "err", err)
		c.release(h, "approval queue failed")
		c.fail(http.StatusInternalServerError, audit.StatusInternal, "internal_error", "internal error", nil)
		return
	}
	c.ev.Err = d.Rule
	c.respondApprovalRequired(a)
}
