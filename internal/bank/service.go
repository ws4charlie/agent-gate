package bank

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ws4charlie/agent-gate/internal/approval"
	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
)

// Charges is the budget side of a payment, inside the caller's transaction
// (agents.Store implements it).
type Charges interface {
	// CloseChargeTx closes the hold's budget charge at what was really spent.
	CloseChargeTx(ctx context.Context, tx pgx.Tx, holdID string, actual money.Nanos) error
	// RecordSpendTx counts money that left whatever the limits say.
	RecordSpendTx(ctx context.Context, tx pgx.Tx, agentID, taskID, holdID string, amount money.Nanos) error
}

// TxLedger is the ledger with its operations that run in the caller's
// transaction. *ledger.Postgres implements it. The bank and the ledger share
// one database, so a payment's money and its state commit as one.
type TxLedger interface {
	ledger.Ledger
	ReserveTx(ctx context.Context, tx pgx.Tx, r ledger.ReserveReq) (ledger.Hold, error)
	SettleTx(ctx context.Context, tx pgx.Tx, r ledger.SettleReq) (ledger.Settlement, error)
	ReleaseTx(ctx context.Context, tx pgx.Tx, holdID, idemKey, reason string) (ledger.Settlement, error)
	DepositTx(ctx context.Context, tx pgx.Tx, accountID string, amount money.Nanos, idemKey, memo string) error
	HoldStatusTx(ctx context.Context, tx pgx.Tx, holdID string) (string, error)
}

// ApprovalFinder looks up the Gate approval queued for a request.
type ApprovalFinder interface {
	Find(ctx context.Context, agentID, idemKey string) (approval.Approval, bool, error)
}

// Service moves payments through their states. The route, the poller and the
// simulated return all go through it, so every path writes the same events
// and does the same ledger work.
type Service struct {
	Store     *Store
	Rail      Rail // nil in the CLI, which only simulates a return
	Ledger    TxLedger
	Charges   Charges
	Approvals ApprovalFinder
	Log       *slog.Logger
	// HoldTTL is how long a bank payment's hold lives; the poller extends it
	// on every pass while the payment waits.
	HoldTTL time.Duration
	// FaultAfterMoney is for tests: when set, it is called inside the
	// transaction after the ledger work and before the state is written; an
	// error rolls everything back, as a crash at that point would.
	FaultAfterMoney func(to State) error
	// FaultAfterMark and FaultAfterSend are for tests: they stand for a crash of the process
	// right after an irrevocable request was marked unconfirmed (before it is sent), and right
	// after it was sent (before the answer is recorded). An error returned stops Submit there.
	FaultAfterMark func() error
	// SendTimeout bounds one irrevocable RequestSend (default 45 s); the lease is derived from it.
	SendTimeout time.Duration
	// LookupTimeout bounds one lookup of a request at the bank (default 30 s).
	LookupTimeout  time.Duration
	FaultAfterSend func() error
	// Env is where this gateway's bank is: "sandbox" or "production". Every
	// payment records it, and a simulated return is allowed only on a sandbox payment.
	Env string
}

func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return s.Log
}

func (s *Service) holdTTL() time.Duration {
	if s.HoldTTL > 0 {
		return s.HoldTTL
	}
	return 30 * 24 * time.Hour
}

// HoldTTLDefault is the lease a new payment's hold gets.
func (s *Service) HoldLease() time.Duration { return s.holdTTL() }

// Target maps what the bank reports to the state the payment should be in.
// The transaction, when there is one, is the more advanced fact. ok=false
// means a status Gate does not know: the caller logs it and keeps the state.
func Target(cur State, req Request, txn *Txn) (to State, ok bool) {
	return TargetFor(MethodACH, cur, req, txn)
}

// TargetFor is Target for a payment of the given method. The mapping is the
// same for every method, with one difference: a settled wire is final, so a
// status Mercury reports after that is not acted on (the poller stops watching
// it; this keeps a late read from moving it).
func TargetFor(m Method, cur State, req Request, txn *Txn) (to State, ok bool) {
	if cur == Settled && m.ReturnWindow() <= 0 {
		return cur, true
	}
	late := cur == Sent || cur == Settled // money already left: a bad ending is a return
	if txn != nil && late && m.Irrevocable() && badTxn(txn.Status) {
		// Money that left by an irrevocable method does not come back, whatever the bank says
		// now: no return, no refund. The poller raises an alarm instead (see alarm).
		return cur, true
	}
	if txn != nil {
		switch txn.Status {
		case TxnPending:
			return BankApproved, true
		case TxnSent:
			if txn.Posted {
				return Settled, true
			}
			return Sent, true
		case TxnCancelled:
			return Cancelled, true
		case TxnFailed, TxnBlocked, TxnReversed:
			if late {
				return Returned, true
			}
			return Failed, true
		}
		return cur, false
	}
	switch req.Status {
	case ReqPending:
		return AwaitingBankApproval, true
	case ReqApproved:
		return BankApproved, true
	case ReqRejected:
		return Failed, true
	case ReqCancelled:
		return Cancelled, true
	}
	return cur, false
}

// badTxn: a transaction status that is not a success.
func badTxn(st string) bool {
	return st == TxnFailed || st == TxnBlocked || st == TxnReversed || st == TxnCancelled
}

// Alarm codes: what a person has to look at. An alarm changes no state and no money.
const (
	// AlarmAfterSent: an irrevocable payment the bank had sent is reported failed, reversed,
	// blocked or cancelled. The money is not refunded.
	AlarmAfterSent = "after_sent"
	// AlarmUnmatched: a request that looks like the payment's but carries no tag. It is never adopted.
	AlarmUnmatched = "unmatched_candidate"
	// AlarmAmbiguous: more than one request carries the payment's tag.
	AlarmAmbiguous = "ambiguous_lookup"
	// AlarmUnconfirmed: no clear answer about the request for longer than unconfirmedAlarmAfter.
	AlarmUnconfirmed = "unconfirmed_timeout"
	// AlarmUntagged: a payment filed before requests carried a tag, whose request may or may not be at
	// the bank. It is never resent and nothing is adopted for it; a person resolves it.
	AlarmUntagged = "untagged_payment"
	// AlarmRejectedAfterUnclear: the bank refused a request that may already have been sent.
	AlarmRejectedAfterUnclear = "rejected_after_unclear"
)

// alarmedLookupEvery is how often the bank is asked about a held payment that already has an alarm.
const alarmedLookupEvery = 10 * time.Minute

// unconfirmedAlarmAfter is how long a payment may stay unconfirmed before an alarm is raised.
const unconfirmedAlarmAfter = 15 * time.Minute

// defaultSendTimeout bounds one irrevocable RequestSend. The lease on the payment is derived from it,
// so a send can never outlive the lease that protects it.
const defaultSendTimeout = 45 * time.Second

// leaseMargin is how much longer than the send the lease lasts.
const leaseMargin = 30 * time.Second

// SubmitTimeout is how long one irrevocable RequestSend may take.
func (s *Service) SubmitTimeout() time.Duration {
	if s.SendTimeout > 0 {
		return s.SendTimeout
	}
	return defaultSendTimeout
}

// defaultLookupTimeout bounds one lookup.
const defaultLookupTimeout = 30 * time.Second

// SubmitLookup is how long one lookup of a request may take.
func (s *Service) SubmitLookup() time.Duration {
	if s.LookupTimeout > 0 {
		return s.LookupTimeout
	}
	return defaultLookupTimeout
}

// SubmitLease is how long a sender holds a payment's right to file its request: the send
// timeout plus a margin.
func (s *Service) SubmitLease() time.Duration { return s.SubmitTimeout() + leaseMargin }

// ErrNotEligible means the account may not send by the payment's method (any more).
var ErrNotEligible = errors.New("bank: the account cannot send by this method")

// errHeld means the payment is held, unconfirmed, until a person or the bank settles what became of its request.
var errHeld = errors.New("bank: the request is unconfirmed; the payment stays held")

// effect does the money side of entering state `to`, inside the transaction
// that writes the state. A crash or an error rolls both back; the next pass
// does both again. It may change p.HoldID (a re-debit); the state write then
// stores the new id.
func (s *Service) effect(ctx context.Context, tx pgx.Tx, p *Payment, to State, code string) error {
	switch to {
	case Sent:
		return s.debit(ctx, tx, p)
	case Settled:
		// A method with no return window is final once settled. One with a
		// window is closed later, by closeExpired.
		if p.Method.ReturnWindow() <= 0 {
			return s.closeSpent(ctx, tx, *p)
		}
	case Cancelled, Failed, Refused:
		if p.HoldID == "" {
			return nil
		}
		_, err := s.Ledger.ReleaseTx(ctx, tx, p.HoldID, approval.ReleaseKey(p.HoldID), "bank payment "+string(to))
		if err != nil && !errors.Is(err, ledger.ErrHoldNotActive) {
			return err
		}
		return s.closeCharge(ctx, tx, *p)
	case Returned:
		// Never create money: only a payment whose debit exists can be refunded.
		if st, err := s.Ledger.HoldStatusTx(ctx, tx, p.HoldID); err != nil || st != "settled" {
			return fmt.Errorf("no debit to reverse for payment %s (hold is %q): %v", p.ID, st, err)
		}
		memo := strings.ToUpper(string(p.Method.Norm())) + " return of bank payment " + p.ID
		if code != "" {
			memo += " (" + code + ")"
		}
		if err := s.Ledger.DepositTx(ctx, tx, p.AccountID, p.Amount, "bank-return:"+p.ID, memo); err != nil {
			return err
		}
		return s.closeCharge(ctx, tx, *p)
	}
	return nil
}

// debit takes the money for a payment that was sent. A hold that is already
// settled is our own earlier debit. A hold that was released is not: the bank
// went on after the money was freed. Then the debit is taken again from a new
// hold that is reserved and settled in this same transaction, so it can never
// be left half done or expire unsettled, and the spend is counted against the
// budget again. If the money is not there the transaction fails and the
// payment does not advance.
func (s *Service) debit(ctx context.Context, tx pgx.Tx, p *Payment) error {
	st, err := s.Ledger.HoldStatusTx(ctx, tx, p.HoldID)
	if err != nil {
		return err
	}
	switch st {
	case "settled":
		return nil
	case "active":
		_, err := s.Ledger.SettleTx(ctx, tx, ledger.SettleReq{HoldID: p.HoldID, Actual: p.Amount, IdemKey: "settle:" + p.HoldID, Memo: "bank payment " + p.ID})
		return err
	}
	h, err := s.Ledger.ReserveTx(ctx, tx, ledger.ReserveReq{AccountID: p.AccountID, Amount: p.Amount, IdemKey: "bank-redebit:" + p.ID,
		Kind: ledger.KindPayment, TTL: time.Hour, Memo: "re-debit of sent bank payment " + p.ID})
	if err != nil {
		return fmt.Errorf("re-debit of sent payment %s: %w", p.ID, err)
	}
	if _, err := s.Ledger.SettleTx(ctx, tx, ledger.SettleReq{HoldID: h.ID, Actual: p.Amount, IdemKey: "settle:" + h.ID, Memo: "bank payment " + p.ID}); err != nil {
		return err
	}
	old := p.HoldID
	p.HoldID = h.ID
	if s.Charges == nil {
		return nil
	}
	// The released hold's charge may still be open (whoever released it may
	// not have closed it): close it first, so the spend is counted once.
	if old != "" {
		if err := s.Charges.CloseChargeTx(ctx, tx, old, 0); err != nil {
			return err
		}
	}
	return s.Charges.RecordSpendTx(ctx, tx, p.AgentID, p.TaskID, h.ID, p.Amount)
}

func (s *Service) closeCharge(ctx context.Context, tx pgx.Tx, p Payment) error {
	if s.Charges == nil || p.HoldID == "" {
		return nil
	}
	return s.Charges.CloseChargeTx(ctx, tx, p.HoldID, 0)
}

// closeSpent closes the charge of a payment that can no longer come back, at
// what was paid: the spend stays in the windows and nothing can free it.
func (s *Service) closeSpent(ctx context.Context, tx pgx.Tx, p Payment) error {
	if s.Charges == nil || p.HoldID == "" {
		return nil
	}
	return s.Charges.CloseChargeTx(ctx, tx, p.HoldID, p.Amount)
}

// errNothingToClose aborts closeExpired's transaction: another pass got there first.
var errNothingToClose = errors.New("bank: the charge is already closed")

// closeExpired closes the charges of settled payments whose return window has
// passed, which is when Open stops returning them, and of an RTP that Open
// dropped while it was still sent (it never posted). Both close at the amount:
// the money may have left, so it stays counted. It also closes the charges
// left open by versions that never closed one. The close and its note in the
// chain commit together.
func (s *Service) closeExpired(ctx context.Context) error {
	if s.Charges == nil {
		return nil
	}
	ps, err := s.Store.Expired(ctx)
	if err != nil {
		return err
	}
	for _, p := range ps {
		if ctx.Err() != nil {
			break
		}
		_, err := s.Store.NoteWith(ctx, p.ID, "gate", map[string]any{"budget_charge": "closed at the amount paid: the payment can no longer come back"}, Change{},
			func(ctx context.Context, tx pgx.Tx, row *Payment) error {
				// The row is locked now: a return may have got in since the list was read.
				if row.State != Settled && !s.Store.droppedSent(*row) {
					return errNothingToClose
				}
				if open, err := s.Store.chargeOpen(ctx, tx, row.HoldID); err != nil {
					return err
				} else if !open {
					return errNothingToClose
				}
				if err := s.closeSpent(ctx, tx, *row); err != nil {
					return err
				}
				if s.FaultAfterMoney != nil {
					return s.FaultAfterMoney(row.State)
				}
				return nil
			})
		if err != nil && !errors.Is(err, errNothingToClose) {
			s.log().Warn("bank: closing the budget charge", "payment", p.ID, "err", err)
		}
	}
	return nil
}

// Hold reserves the payment's money and records the hold on the payment in one
// transaction, so a hold never exists without an owner the poller can find.
func (s *Service) Hold(ctx context.Context, p Payment) (ledger.Hold, Payment, error) {
	var h ledger.Hold
	np, err := s.Store.NoteWith(ctx, p.ID, "gate", map[string]any{"held": true}, Change{}, func(ctx context.Context, tx pgx.Tx, row *Payment) (err error) {
		h, err = s.Ledger.ReserveTx(ctx, tx, ledger.ReserveReq{AccountID: p.AccountID, Amount: p.Amount, IdemKey: "bank:" + p.AgentID + ":" + p.IdemKey,
			Kind: ledger.KindPayment, TTL: s.holdTTL(), Memo: "bank payment " + p.RecipientID})
		if err == nil && h.Status == "active" {
			row.HoldID = h.ID
		}
		return err
	})
	return h, np, err
}

// Move takes a payment to `to`, stepping through the states in between (a
// transaction seen first as sent passes bank_approved), one event per step.
// Each step is one transaction: its money, its state row, its event and its
// audit row.
func (s *Service) Move(ctx context.Context, p Payment, to State, actor string, detail map[string]any, ch Change) (Payment, error) {
	steps := []State{to}
	if a, b := rank(p.State), rank(to); a >= 0 && b > a+1 {
		steps = append(append([]State{}, order[a+1:b]...), to)
	}
	code, _ := detail["code"].(string)
	for i, st := range steps {
		d, c := map[string]any{"via": "skipped-ahead"}, Change{}
		if i == len(steps)-1 {
			d, c = detail, ch
		}
		np, _, err := s.Store.TransitionWith(ctx, p.ID, st, actor, d, c, func(ctx context.Context, tx pgx.Tx, row *Payment) error {
			if err := s.effect(ctx, tx, row, st, code); err != nil {
				return err
			}
			if s.FaultAfterMoney != nil {
				return s.FaultAfterMoney(st)
			}
			return nil
		})
		if err != nil {
			return p, err
		}
		p = np
	}
	return p, nil
}

// Submit files the payment request at the bank. The rule is the same for every method: an answer
// that is not clear (a timeout, a 5xx, a dropped connection, a crash) is never read as "not paid".
// See submit.
func (s *Service) Submit(ctx context.Context, p Payment) (Payment, error) {
	return s.submit(ctx, p)
}

// submit files a payment's request, for every method (ACH, wire and RTP alike).
//
// An answer that is not clear (a timeout, a 5xx, a dropped connection, a crash) is never read
// as "not paid". So the payment is marked unconfirmed (committed) BEFORE the request leaves,
// and the mark is cleared only by a clear answer or by finding the request at the bank. While
// it is set, nothing is sent until the bank has been asked: the request is looked up by its
// tag (its idempotency key, in the external memo). An exact match is adopted. Nothing found:
// the same request is sent again under the same key and the same method. A look-alike without
// the tag, two tagged requests, or a lookup that fails: the payment stays held and, for the
// first two, an alarm is raised. A bank refusal after an unclear answer is also held and
// alarmed (the first request may be out there); only a refusal of a clean first attempt ends
// the payment as failed. One sender at a time holds the payment's lease.
func (s *Service) submit(ctx context.Context, p Payment) (Payment, error) {
	token, ok, err := s.Store.Lease(ctx, p.ID, s.SubmitLease())
	if err != nil {
		return p, err
	} else if !ok {
		return p, nil // another sender (the request or the poller) is filing it
	}
	defer func() { _ = s.Store.Unlease(context.WithoutCancel(ctx), p.ID, token) }()
	// What the other sender left is the truth, not the copy this call was handed.
	cur, err := s.Store.Get(ctx, p.ID)
	if err != nil {
		return p, err
	}
	p = cur
	if p.RequestID != "" || p.State.Final() || (p.State != AwaitingBankApproval && p.State != Received) {
		return p, nil
	}
	req := SendReq{Method: p.Method, Purpose: p.Purpose, DuplicateOverride: p.DuplicateOverride, RecipientID: p.RecipientID,
		Cents: p.Cents(), IdempotencyKey: "ag-" + p.ID, ExternalMemo: "ag-" + p.ID, Note: p.Memo}
	clean := !p.SubmitUnconfirmed

	if p.Untagged {
		// Filed before requests carried a tag: it cannot be looked up, so nothing is resent and no
		// look-alike is adopted. A person ends it with `agentgate bank resolve`.
		np, _ := s.raiseAlarm(ctx, p, AlarmUntagged, map[string]any{
			"action": "none taken: this payment's request carries no tag, so it cannot be found; nothing is resent. Look at it at the bank, then run: agentgate bank resolve " + p.ID})
		return np, nil // the alarm says it; the poller does not log it again on every pass
	}
	if !clean {
		f, ok := s.Rail.(Finder)
		if !ok { // a rail that cannot look a request up cannot be asked: wait, never resend blind
			np, _ := s.staleAlarm(ctx, p)
			return np, errHeld
		}
		// A payment that has an alarm is asked about at most every ten minutes.
		if p.Alarm != "" && p.LastLookupAt != nil && s.Store.at().Sub(*p.LastLookupAt) < alarmedLookupEvery {
			return p, nil
		}
		_ = s.Store.TouchLookup(ctx, p.ID)
		lctx, lcancel := context.WithTimeout(ctx, s.SubmitLookup())
		found, err := f.FindRequest(lctx, req, p.CreatedAt)
		lcancel()
		switch {
		case errors.Is(err, ErrAmbiguousLookup):
			np, _ := s.raiseAlarm(ctx, p, AlarmAmbiguous, map[string]any{"error": err.Error()})
			return np, err
		case err != nil:
			s.log().Warn("bank: lookup of an unconfirmed request failed, payment stays held", "payment", p.ID, "err", err)
			np, _ := s.staleAlarm(ctx, p)
			return np, err
		case found.Exact != nil:
			return s.confirmed(ctx, p, *found.Exact, "lookup")
		case len(found.Unmatched) > 0:
			ids := make([]string, 0, len(found.Unmatched))
			for _, u := range found.Unmatched {
				ids = append(ids, u.ID)
			}
			np, _ := s.raiseAlarm(ctx, p, AlarmUnmatched, map[string]any{"candidates": ids,
				"action": "none taken: untagged requests that look like this payment are never adopted; nothing is resent until a person decides"})
			return np, errHeld
		}
		if p.ResendBlocked { // the bank refused a resend that may duplicate an earlier request: do not keep trying
			return p, errHeld
		}
		// nothing at the bank: it is sent again, same key, same method
	} else {
		// Eligibility again, right before the first send: it can have changed while an approval waited.
		ok, err := s.CanSend(ctx, p.Method)
		if err != nil {
			return p, err
		}
		if !ok {
			np, merr := s.Move(ctx, p, Failed, "gate", map[string]any{"error": "the account cannot send by " + string(p.Method)}, Change{Rule: string(p.Method) + "_not_eligible"})
			if merr != nil {
				return p, merr
			}
			return np, ErrNotEligible
		}
		// Marked before the request leaves, with its own event, committed on its own: a crash cannot lose
		// it, and a first attempt whose outcome is unknown leaves a trace.
		yes := true
		if p, err = s.Store.Note(ctx, p.ID, "gate", map[string]any{"submit_attempt": true}, Change{Unconfirmed: &yes}); err != nil {
			return p, err
		}
	}
	if s.FaultAfterMark != nil {
		if err := s.FaultAfterMark(); err != nil {
			return p, err
		}
	}

	// The lookup can have taken long enough for the lease to run out and be taken by another sender.
	// The lease is renewed here, only if it is still this sender's: if not, nothing is sent.
	if ok, rerr := s.Store.RenewLease(ctx, p.ID, token, s.SubmitTimeout()+leaseMargin); rerr != nil {
		return p, rerr
	} else if !ok {
		s.log().Warn("bank: lease lost before the send, nothing sent", "payment", p.ID)
		return p, nil
	}
	sctx, cancel := context.WithTimeout(ctx, s.SubmitTimeout())
	res, err := s.Rail.RequestSend(sctx, req)
	cancel()
	if err == nil && s.FaultAfterSend != nil {
		if ferr := s.FaultAfterSend(); ferr != nil {
			return p, ferr
		}
	}
	switch {
	case errors.Is(err, ErrRejected) && clean:
		// A clear refusal of a clean first attempt (for RTP often: the recipient's bank takes neither RTP nor FedNow).
		no := false
		np, merr := s.Move(ctx, p, Failed, "mercury", map[string]any{"error": err.Error()}, Change{Rule: p.Method.RefusedRule(), Unconfirmed: &no})
		if merr != nil {
			return p, merr
		}
		return np, err
	case errors.Is(err, ErrRejected):
		np, _ := s.raiseAlarm(ctx, p, AlarmRejectedAfterUnclear, map[string]any{"error": err.Error(), "resend_blocked": true,
			"action": "none taken: an earlier request may already be at the bank, so the payment is not failed and nothing more is sent"})
		return np, errHeld // not ErrRejected: the payment is not failed
	case err != nil:
		np, _ := s.staleAlarm(ctx, p)
		return np, err
	}
	return s.confirmed(ctx, p, res, "send")
}

// staleAlarm raises the alarm for a payment that has been unconfirmed for too long.
func (s *Service) staleAlarm(ctx context.Context, p Payment) (Payment, error) {
	if p.UnconfirmedAt == nil || s.Store.at().Sub(*p.UnconfirmedAt) < unconfirmedAlarmAfter {
		return p, nil
	}
	return s.raiseAlarm(ctx, p, AlarmUnconfirmed, map[string]any{"unconfirmed_since": p.UnconfirmedAt.UTC().Format(time.RFC3339),
		"action": "none taken: the payment stays held until the bank answers"})
}

// confirmed records that the bank has the request, and clears the unconfirmed mark.
func (s *Service) confirmed(ctx context.Context, p Payment, req Request, via string) (Payment, error) {
	no := false
	d := map[string]any{"submitted": true, "mercury_request_id": req.ID, "mercury_status": req.Status, "via": via}
	return s.Store.Note(ctx, p.ID, "gate", d, Change{RequestID: req.ID, Unconfirmed: &no})
}

// raiseAlarm records an alarm once per code: the log says error, the chain gets a note, the audit
// row says bank_alarm, and the row's alarm column says what. Nothing else changes: no state, no money.
func (s *Service) raiseAlarm(ctx context.Context, p Payment, code string, detail map[string]any) (Payment, error) {
	block := code == AlarmRejectedAfterUnclear // the one alarm that also stops all resends, for good
	if p.Alarm == code && (!block || p.ResendBlocked) {
		return p, nil
	}
	s.log().Error("bank: ALARM, a person has to look at this payment at the bank", "payment", p.ID, "method", string(p.Method), "alarm", code)
	d := map[string]any{"alarm": code, "mercury_request_id": p.RequestID}
	for k, v := range detail {
		d[k] = v
	}
	ch := Change{Alarm: code, BlockResend: block}
	if t, _ := detail["txn_id"].(string); t != "" {
		ch.TxnID = t
	}
	np, err := s.Store.Note(ctx, p.ID, "mercury", d, ch)
	if err != nil {
		return p, err
	}
	return np, nil
}

// CanSend reports whether the paying account may send by the method. A rail that cannot say is
// taken NOT to allow it (a method that needs eligibility is closed unless the rail confirms it).
func (s *Service) CanSend(ctx context.Context, m Method) (bool, error) {
	if !m.NeedsEligibility() {
		return true, nil
	}
	if e, ok := s.Rail.(Eligibility); ok {
		return e.CanSend(ctx, m)
	}
	return false, nil
}

func reviewsDetail(rs []Review) []map[string]string {
	var out []map[string]string
	for _, r := range rs {
		out = append(out, map[string]string{"reviewer": r.Reviewer, "status": r.Status, "at": r.At})
	}
	return out
}

// Poll makes one pass over the payments that are not final, then closes the
// budget charges of those that can no longer come back.
func (s *Service) Poll(ctx context.Context) (int, error) {
	open, err := s.Store.Open(ctx)
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, p := range open {
		if ctx.Err() != nil {
			break
		}
		np, err := s.step(ctx, p)
		if err != nil {
			s.log().Warn("bank poll", "payment", p.ID, "err", err)
		}
		if np.State != p.State {
			changed++
		}
	}
	return changed, s.closeExpired(ctx)
}

func (s *Service) step(ctx context.Context, p Payment) (Payment, error) {
	if p.State == Received {
		return s.stepReceived(ctx, p)
	}
	if p.State == AwaitingGateApproval {
		return s.stepGate(ctx, p)
	}
	// The debit is taken when a payment enters sent, and the state is written
	// right after. A crash between the two leaves the money taken with the
	// state behind. The stored debit is the fact: finish the step first, so a
	// later reversal is a return and is refunded.
	if p.State == AwaitingBankApproval || p.State == BankApproved {
		if st, err := s.Store.HoldStatus(ctx, p.HoldID); err != nil {
			return p, err
		} else if st == "settled" {
			np, err := s.Move(ctx, p, Sent, "gate", map[string]any{"recovered": "the debit was committed before the state"}, Change{})
			if err != nil {
				return p, err
			}
			p = np
		}
	}
	if p.State == AwaitingBankApproval || p.State == BankApproved {
		if p.HoldID != "" { // the wait can be long: keep the hold alive
			if err := s.Ledger.Extend(ctx, p.HoldID, s.holdTTL()); err != nil && !errors.Is(err, ledger.ErrHoldNotActive) {
				s.log().Warn("bank hold extend", "payment", p.ID, "err", err)
			}
		}
	}
	if s.Rail == nil {
		return p, errors.New("no bank rail configured")
	}
	if p.RequestID == "" { // submission was lost or failed: send again, same key
		return s.Submit(ctx, p)
	}
	req, err := s.Rail.GetRequest(ctx, p.RequestID)
	if err != nil {
		return p, err
	}
	var txn *Txn
	if req.Status == ReqApproved || p.State == BankApproved || p.State == Sent || p.State == Settled {
		if txn, err = s.Rail.TxnForRequest(ctx, p.RequestID); err != nil {
			return p, err
		}
	}
	if p.Method.Irrevocable() && (p.State == Sent || p.State == Settled) {
		// After it was sent the money is gone and cannot be called back: a bad report is an alarm,
		// never a refund and never a silent failure.
		switch {
		case txn != nil && badTxn(txn.Status):
			return s.raiseAlarm(ctx, p, AlarmAfterSent, map[string]any{"mercury_txn_status": txn.Status, "txn_id": txn.ID,
				"action": "none taken: the money is not refunded; check it at the bank"})
		case req.Status == ReqRejected || req.Status == ReqCancelled:
			return s.raiseAlarm(ctx, p, "request_"+req.Status+"_after_sent", map[string]any{"mercury_request_status": req.Status,
				"action": "none taken: the payment was already sent; check it at the bank"})
		}
	}
	to, ok := TargetFor(p.Method, p.State, req, txn)
	if !ok {
		s.log().Warn("bank: unknown status, state kept", "payment", p.ID, "request_status", req.Status, "txn_status", txnStatus(txn))
		return p, nil
	}
	// Never go backwards on the forward path (a late read of an older status).
	if a, b := rank(p.State), rank(to); a >= 0 && b >= 0 && b <= a {
		return p, nil
	}
	d := map[string]any{"mercury_request_status": req.Status, "mercury_request_id": p.RequestID}
	if len(req.Reviews) > 0 {
		d["mercury_reviews"] = reviewsDetail(req.Reviews)
	}
	ch := Change{}
	if txn != nil {
		d["mercury_txn_status"], ch.TxnID = txn.Status, txn.ID
	}
	if to == Failed && req.Status == ReqRejected && txn == nil {
		ch.Rule = "bank_rejected"
	}
	return s.Move(ctx, p, to, "mercury", d, ch)
}

func txnStatus(t *Txn) string {
	if t == nil {
		return ""
	}
	return t.Status
}

// stalledReceived is how long a payment may stay in received before the poller
// gives up on it: its request died between the claim and the decision.
const stalledReceived = 10 * time.Minute

// stepReceived frees a claim whose request died before it decided: the hold, if
// it got one, is released and the payment ends failed.
func (s *Service) stepReceived(ctx context.Context, p Payment) (Payment, error) {
	if s.Store.at().Sub(p.UpdatedAt) < stalledReceived {
		return p, nil
	}
	return s.Move(ctx, p, Failed, "gate", map[string]any{"reason": "the request ended before a decision"}, Change{Rule: "abandoned"})
}

// consumedAt is when the approval was spent (the payment's last change for an
// approval spent before that time was recorded).
func consumedAt(a approval.Approval, p Payment) time.Time {
	if a.ConsumedAt != nil {
		return *a.ConsumedAt
	}
	return p.UpdatedAt
}

// stepGate watches a payment that waits for a Gate human: when the approval
// was denied or expired the payment is refused (the queue already released the hold).
func (s *Service) stepGate(ctx context.Context, p Payment) (Payment, error) {
	if s.Approvals == nil {
		return p, nil
	}
	a, found, err := s.Approvals.Find(ctx, p.AgentID, p.IdemKey)
	if err != nil {
		return p, err
	}
	switch {
	case found && a.Status == approval.Denied:
		return s.Move(ctx, p, Refused, "gate-approver:"+a.DecidedBy, map[string]any{"approval_id": a.ID}, Change{Rule: "approval_denied"})
	case found && a.Status == approval.Expired:
		return s.Move(ctx, p, Refused, "gate", map[string]any{"approval_id": a.ID}, Change{Rule: "approval_expired"})
	case found && a.Status == approval.Consumed && s.Store.at().Sub(consumedAt(a, p)) > stalledReceived:
		// The approval was spent by a retry that died before the payment moved. The
		// deadline runs from the moment it was spent: retries cannot extend it (a
		// retry that finds the approval consumed is turned away). Nothing else will
		// finish it: refuse it and free the hold. The agent may ask again with a new key.
		return s.Move(ctx, p, Refused, "gate", map[string]any{"approval_id": a.ID, "reason": "the approved request was interrupted"}, Change{Rule: "approval_interrupted"})
	case !found && s.Store.at().Sub(p.CreatedAt) > 24*time.Hour:
		return s.Move(ctx, p, Refused, "gate", map[string]any{"reason": "no approval was queued"}, Change{Rule: "approval_missing"})
	}
	return p, nil
}

// Return records an ACH return on a payment that was sent. A real return is
// found by Poll (the bank reports the transaction reversed); the sandbox
// cannot produce one, so the CLI calls this with actor "simulated-return"
// after checking the base URL is the sandbox. Both paths run the same Move.
func (s *Service) Return(ctx context.Context, id, code, actor string) (Payment, error) {
	p, err := s.Store.Get(ctx, id)
	if err != nil {
		return Payment{}, err
	}
	if p.Env != "sandbox" {
		return p, fmt.Errorf("payment %s was made on %s, not the sandbox: a return of it must come from the bank", p.ID, p.Env)
	}
	if p.Method.ReturnWindow() <= 0 {
		return p, fmt.Errorf("payment %s is a %s: it has no return window, so a return cannot be simulated (a bad ending comes from the bank as a failed or reversed transaction)", p.ID, p.Method.Norm())
	}
	if p.State != Sent && p.State != Settled {
		return p, fmt.Errorf("payment is %s: only a sent or settled payment can be returned", p.State)
	}
	d := map[string]any{"code": code}
	if actor == "simulated-return" {
		d["simulated"] = true
	}
	return s.Move(ctx, p, Returned, actor, d, Change{Rule: "ach_return"})
}

// Run polls until ctx ends. It only reads the database, so a restart picks
// every open payment up again.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.Poll(ctx); err != nil {
				s.log().Error("bank poll", "err", err)
			}
		}
	}
}

// Resolve ends a held payment by hand: a person who has looked at the bank either adopts the
// request that is the payment's (it must match the payment's method, recipient and amount, and
// carry no other payment's tag) or fails the payment, which frees its hold. Either is written to the
// chain and the audit as "human:<by>". Only a payment held with no request id can be resolved.
func (s *Service) Resolve(ctx context.Context, id, adopt string, fail bool, by string) (Payment, error) {
	by = strings.TrimSpace(by)
	switch {
	case by == "":
		return Payment{}, errors.New("resolve: say who is deciding (--by)")
	case (adopt != "") == fail:
		return Payment{}, errors.New("resolve: give exactly one of --adopt <request id> or --fail")
	}
	p, err := s.Store.Get(ctx, id)
	if err != nil {
		return Payment{}, fmt.Errorf("resolve: no payment %q", id)
	}
	if p.RequestID != "" || p.State != AwaitingBankApproval || !(p.SubmitUnconfirmed || p.Alarm != "" || p.ResendBlocked) {
		return p, fmt.Errorf("resolve: payment %s is not held (state %s, request %q): only a held payment with no request id can be resolved", p.ID, p.State, p.RequestID)
	}
	token, ok, err := s.Store.Lease(ctx, p.ID, s.SubmitLease())
	if err != nil {
		return p, err
	}
	if !ok {
		return p, errors.New("resolve: a sender is working on this payment right now; try again in a minute")
	}
	defer func() { _ = s.Store.Unlease(context.WithoutCancel(ctx), p.ID, token) }()
	d := map[string]any{"resolved_by": by}
	no := false
	if fail {
		d["resolution"] = "failed"
		return s.Move(ctx, p, Failed, "human:"+by, d, Change{Rule: "resolved_failed", Unconfirmed: &no})
	}
	if s.Rail == nil {
		return p, errors.New("resolve: no bank rail configured to read the request")
	}
	req, err := s.Rail.GetRequest(ctx, adopt)
	if err != nil {
		return p, fmt.Errorf("resolve: cannot read request %s: %w", adopt, err)
	}
	switch {
	case req.Method != p.Method.Norm():
		return p, fmt.Errorf("resolve: request %s is a %q payment, this one is %q (method does not match)", adopt, req.Method, p.Method.Norm())
	case req.RecipientID != p.RecipientID:
		return p, fmt.Errorf("resolve: request %s is for another recipient (recipient does not match)", adopt)
	case req.Cents != p.Cents():
		return p, fmt.Errorf("resolve: request %s is for %d cents, this payment is %d (amount does not match)", adopt, req.Cents, p.Cents())
	case req.Tag != "" && req.Tag != "ag-"+p.ID:
		return p, fmt.Errorf("resolve: request %s is tagged %q, which is another payment's", adopt, req.Tag)
	}
	d["resolution"], d["mercury_request_id"], d["mercury_status"] = "adopted", req.ID, req.Status
	return s.Store.Note(ctx, p.ID, "human:"+by, d, Change{RequestID: req.ID, Unconfirmed: &no})
}
