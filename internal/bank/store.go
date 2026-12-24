package bank

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/money"
)

// Payment is one row of bank_payments.
type Payment struct {
	ID, AccountID, AgentID, IdemKey, Fingerprint string
	RecipientID, Memo, TaskID                    string
	Amount                                       money.Nanos
	State                                        State
	Rule, HoldID, RequestID, TxnID, Env          string
	// Method is how it is paid ("ach" for every payment before methods existed);
	// Purpose is set for the methods that need one.
	Method Method
	// DuplicateOverride: filed with Mercury's duplicateCheckOverride (needs a Gate approval).
	DuplicateOverride bool
	// SubmitUnconfirmed: the request to the bank got no clear answer, so it is not known
	// whether the bank has it. The payment stays held until Gate has asked the bank.
	SubmitUnconfirmed bool
	// UnconfirmedAt is when it became unconfirmed; Alarm is what a person has to look at
	// (see the Alarm* codes) and AlarmAt when it was raised.
	UnconfirmedAt *time.Time
	Alarm         string
	AlarmAt       *time.Time
	alarmNow      bool // set by the change that raises the alarm, for its audit row
	// ResendBlocked: the bank refused a resend that may duplicate an earlier request, so nothing
	// more is sent for this payment; a person resolves it. LastLookupAt is when the bank was last asked.
	ResendBlocked bool
	LastLookupAt  *time.Time
	// Untagged: filed before requests carried a tag, so it cannot be looked up (see migration 0023).
	Untagged             bool
	Purpose              Purpose
	CreatedAt, UpdatedAt time.Time
	SentAt               *time.Time
}

// Cents is the amount in whole cents (the route only accepts whole cents).
func (p Payment) Cents() int64 { return int64(p.Amount) / 10_000_000 }

// Event is one step of a payment's chain.
type Event struct {
	PaymentID string
	Seq       int
	From, To  State
	Actor     string
	Detail    string // JSON
	At        time.Time
}

// ErrIllegal is a state change the state machine does not allow.
var ErrIllegal = errors.New("bank: illegal state change")

// Store keeps payments and their event chain.
type Store struct {
	pool *pgxpool.Pool
	now  atomic.Pointer[func() time.Time] // swapped by SetClock while requests run (tests)
}

func NewStore(pool *pgxpool.Pool) *Store {
	s := &Store{pool: pool}
	f := time.Now
	s.now.Store(&f)
	return s
}

// SetClock replaces the clock (tests).
func (s *Store) SetClock(f func() time.Time) { s.now.Store(&f) }

func (s *Store) at() time.Time { return (*s.now.Load())().UTC().Truncate(time.Microsecond) }

const cols = `id, account_id, agent_id, idem_key, fingerprint, recipient_id, amount_nanos, memo, task_id, state, rule,
	hold_id, mercury_request_id, mercury_txn_id, created_at, updated_at, sent_at, bank_env, method, purpose_category, purpose_info, duplicate_override, submit_unconfirmed, unconfirmed_at, alarm, alarm_at, resend_blocked, last_lookup_at, untagged`

func scan(row pgx.Row) (Payment, error) {
	var p Payment
	var amt int64
	var st, method string
	err := row.Scan(&p.ID, &p.AccountID, &p.AgentID, &p.IdemKey, &p.Fingerprint, &p.RecipientID, &amt, &p.Memo, &p.TaskID, &st,
		&p.Rule, &p.HoldID, &p.RequestID, &p.TxnID, &p.CreatedAt, &p.UpdatedAt, &p.SentAt, &p.Env, &method, &p.Purpose.Category, &p.Purpose.AdditionalInfo, &p.DuplicateOverride, &p.SubmitUnconfirmed, &p.UnconfirmedAt, &p.Alarm, &p.AlarmAt, &p.ResendBlocked, &p.LastLookupAt, &p.Untagged)
	p.Amount, p.State, p.Method = money.Nanos(amt), State(st), Method(method)
	return p, err
}

// stamped adds duplicate_override to the detail of every event of a payment that
// carries it, so the chain shows the override wherever it is read from.
func stamped(p Payment, m map[string]any) map[string]any {
	if !p.DuplicateOverride {
		return m
	}
	out := map[string]any{"duplicate_override": true}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func js(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// writeEvent appends the chain row and its audit row inside tx. The audit row
// has request_id "bank:<payment id>", so one query pulls a payment's whole
// audit trail. Only a send carries a cost, so spend reports do not double-count.
func writeEvent(ctx context.Context, tx pgx.Tx, p Payment, from, to State, actor, detail string, at time.Time) error {
	var seq int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(seq),0)+1 FROM bank_payment_events WHERE payment_id=$1`, p.ID).Scan(&seq); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bank_payment_events (payment_id, seq, from_state, to_state, actor, detail, at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		p.ID, seq, string(from), string(to), actor, detail, at); err != nil {
		return err
	}
	status := "bank_" + string(to)
	if strings.HasPrefix(string(to), "bank_") {
		status = string(to)
	}
	if p.alarmNow {
		status = "bank_alarm" // not a success: a person must look
	}
	cost := int64(0)
	if to == Sent && from != Sent {
		cost = int64(p.Amount)
	}
	_, err := tx.Exec(ctx, `INSERT INTO audit_events (request_id, account_id, agent_id, kind, model, provider, status, cost_source, cost_nanos, hold_id, err, upstream_id, at)
		VALUES ($1,$2,$3,'payment',$10,'mercury',$4,'bank',$5,$6,$7,$8,$9)`,
		"bank:"+p.ID, p.AccountID, p.AgentID, status, cost, p.HoldID, p.Rule, p.RequestID, at, p.Method.Tool())
	return err
}

// Create inserts a payment in its first state and writes event 1. A second
// call with the same (account, agent, idempotency key) inserts nothing and returns
// the stored row with created=false.
func (s *Store) Create(ctx context.Context, p Payment, actor string, detail map[string]any) (Payment, bool, error) {
	p.ID, p.CreatedAt, p.UpdatedAt = "bp_"+uuid.NewString(), s.at(), s.at()
	p.Method = p.Method.Norm()
	if p.Env != "sandbox" { // anything else is production: the safe reading
		p.Env = "production"
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Payment{}, false, err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `INSERT INTO bank_payments (`+cols+`) VALUES (`+placeholders(29)+`)
		ON CONFLICT (account_id, agent_id, idem_key) DO NOTHING`,
		p.ID, p.AccountID, p.AgentID, p.IdemKey, p.Fingerprint, p.RecipientID, int64(p.Amount), p.Memo, p.TaskID, string(p.State), p.Rule,
		p.HoldID, p.RequestID, p.TxnID, p.CreatedAt, p.UpdatedAt, p.SentAt, p.Env, string(p.Method), p.Purpose.Category, p.Purpose.AdditionalInfo, p.DuplicateOverride, p.SubmitUnconfirmed, p.UnconfirmedAt, p.Alarm, p.AlarmAt, p.ResendBlocked, p.LastLookupAt, p.Untagged)
	if err != nil {
		return Payment{}, false, err
	}
	if tag.RowsAffected() == 0 {
		// Read through the transaction we already hold. Asking the pool for a
		// second connection here deadlocks when every connection is held by a
		// transaction waiting on the winner's row.
		old, err := scan(tx.QueryRow(ctx, `SELECT `+cols+` FROM bank_payments WHERE account_id=$1 AND agent_id=$2 AND idem_key=$3`, p.AccountID, p.AgentID, p.IdemKey))
		return old, false, err
	}
	if err := writeEvent(ctx, tx, p, "", p.State, actor, js(stamped(p, withTag(detail))), p.CreatedAt); err != nil {
		return Payment{}, false, err
	}
	return p, true, tx.Commit(ctx)
}

// ByIdem finds the payment an agent made with an idempotency key. The key is
// the agent's own: another agent's payment with the same key is not found.
func (s *Store) ByIdem(ctx context.Context, account, agent, idem string) (Payment, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM bank_payments WHERE account_id=$1 AND agent_id=$2 AND idem_key=$3`, account, agent, idem))
}

func (s *Store) Get(ctx context.Context, id string) (Payment, error) {
	return scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM bank_payments WHERE id=$1`, id))
}

// List returns the newest payments first.
func (s *Store) List(ctx context.Context, limit int) ([]Payment, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+cols+` FROM bank_payments ORDER BY created_at DESC, id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Payment
	for rows.Next() {
		p, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// alarmDropAfter is how long after it was sent a payment that has an alarm is still polled.
const alarmDropAfter = 24 * time.Hour

// Open returns the payments the poller still has to look at: not final, and a settled one only
// while a bad ending (an ACH return) or an alarm (RTP) is still possible for its method. A sent
// payment that has an alarm is dropped once its alarm window has passed.
func (s *Store) Open(ctx context.Context) ([]Payment, error) {
	now := s.at()
	args := []any{now.Add(-alarmDropAfter)}
	q := `SELECT ` + cols + ` FROM bank_payments
		WHERE state IN ('received','awaiting_gate_approval','awaiting_bank_approval','bank_approved')
		   OR (state='sent' AND NOT (alarm <> '' AND sent_at < $1))`
	for _, m := range Methods() {
		w := m.WatchWindow()
		if w <= 0 {
			continue
		}
		args = append(args, string(m), now.Add(-w))
		q += fmt.Sprintf(" OR (state='settled' AND method=$%d AND sent_at > $%d)", len(args)-1, len(args))
	}
	rows, err := s.pool.Query(ctx, q+" ORDER BY created_at, id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Payment
	for rows.Next() {
		p, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Expired returns the settled payments that are past their method's return
// window (at once, for a method with none) and still have an open budget charge.
// It is the other side of Open: what Open still watches for a return is not here.
// An irrevocable payment (RTP) that Open dropped while still sent (alarmed, past
// alarmDropAfter) is here too: it never posted, and no later poll will reach it.
func (s *Store) Expired(ctx context.Context) ([]Payment, error) {
	now := s.at()
	var args []any
	var past []string
	for _, m := range Methods() {
		args = append(args, string(m), now.Add(-m.ReturnWindow()))
		past = append(past, fmt.Sprintf("(method=$%d AND sent_at <= $%d)", len(args)-1, len(args)))
	}
	where := `state='settled' AND (` + strings.Join(past, " OR ") + `)`
	for _, m := range Methods() {
		if m.Irrevocable() {
			args = append(args, string(m))
			where = fmt.Sprintf("(%s) OR (state='sent' AND method=$%d AND alarm <> '' AND sent_at < $%d)", where, len(args), len(args)+1)
			args = append(args, now.Add(-alarmDropAfter))
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT `+cols+` FROM bank_payments p
		WHERE (`+where+`)
		  AND EXISTS (SELECT 1 FROM budget_charges c WHERE c.hold_id = p.hold_id AND c.status = 'open')
		ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Payment
	for rows.Next() {
		p, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// droppedSent reports whether a sent payment is one Open no longer returns and
// can never come back: irrevocable, alarmed, past alarmDropAfter.
func (s *Store) droppedSent(p Payment) bool {
	return p.State == Sent && p.Method.Irrevocable() && p.Alarm != "" && p.SentAt != nil && p.SentAt.Before(s.at().Add(-alarmDropAfter))
}

// chargeOpen reports whether the hold's budget charge is still open.
func (s *Store) chargeOpen(ctx context.Context, tx pgx.Tx, holdID string) (open bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM budget_charges WHERE hold_id=$1 AND status='open')`, holdID).Scan(&open)
	return open, err
}

// Events returns a payment's chain in order.
func (s *Store) Events(ctx context.Context, id string) ([]Event, error) {
	rows, err := s.pool.Query(ctx, `SELECT payment_id, seq, from_state, to_state, actor, detail, at FROM bank_payment_events WHERE payment_id=$1 ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var f, t string
		if err := rows.Scan(&e.PaymentID, &e.Seq, &f, &t, &e.Actor, &e.Detail, &e.At); err != nil {
			return nil, err
		}
		e.From, e.To = State(f), State(t)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Change is what a transition may also set on the row.
type Change struct {
	Rule      string
	RequestID string
	TxnID     string
	HoldID    string
	// Unconfirmed, when set, sets or clears the payment's submit_unconfirmed flag.
	Unconfirmed *bool
	// Alarm, when set, raises an alarm on the payment (one of the Alarm* codes).
	Alarm string
	// BlockResend stops all further resends of the payment's request.
	BlockResend bool
}

// Transition moves a payment to `to` and appends the event and the audit row
// in one transaction. Already in `to`: no change, changed=false. A step the
// state machine does not allow is ErrIllegal.
func (s *Store) Transition(ctx context.Context, id string, to State, actor string, detail map[string]any, ch Change) (Payment, bool, error) {
	return s.apply(ctx, id, to, actor, detail, ch, true, nil)
}

// Money is work on the ledger and the budget that must commit with a state
// change, in the caller's transaction (it takes no connection of its own). It
// sees the locked row and may change p.HoldID.
type Money func(ctx context.Context, tx pgx.Tx, p *Payment) error

// TransitionWith is Transition with its money: the ledger effect, the state
// row, the event and the audit row commit together or not at all.
func (s *Store) TransitionWith(ctx context.Context, id string, to State, actor string, detail map[string]any, ch Change, m Money) (Payment, bool, error) {
	return s.apply(ctx, id, to, actor, detail, ch, true, m)
}

// NoteWith is Note with money in the same transaction.
func (s *Store) NoteWith(ctx context.Context, id, actor string, detail map[string]any, ch Change, m Money) (Payment, error) {
	p, _, err := s.apply(ctx, id, "", actor, detail, ch, false, m)
	return p, err
}

// Note appends an event that does not change the state (the request was
// submitted, a review arrived) and may set the bank ids.
func (s *Store) Note(ctx context.Context, id, actor string, detail map[string]any, ch Change) (Payment, error) {
	p, _, err := s.apply(ctx, id, "", actor, detail, ch, false, nil)
	return p, err
}

func (s *Store) apply(ctx context.Context, id string, to State, actor string, detail map[string]any, ch Change, move bool, m Money) (Payment, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Payment{}, false, err
	}
	defer tx.Rollback(ctx)
	p, err := scan(tx.QueryRow(ctx, `SELECT `+cols+` FROM bank_payments WHERE id=$1 FOR UPDATE`, id))
	if err != nil {
		return Payment{}, false, err
	}
	from := p.State
	if !move {
		to = from
	} else if from == to {
		return p, false, nil
	} else if !allowed(from, to) {
		return p, false, fmt.Errorf("%w: %s -> %s", ErrIllegal, from, to)
	}
	if m != nil {
		if err := m(ctx, tx, &p); err != nil {
			return Payment{}, false, err
		}
	}
	now := s.at()
	p.State, p.UpdatedAt = to, now
	if ch.Rule != "" {
		p.Rule = ch.Rule
	}
	if ch.RequestID != "" {
		p.RequestID = ch.RequestID
	}
	if ch.TxnID != "" {
		p.TxnID = ch.TxnID
	}
	if ch.HoldID != "" {
		p.HoldID = ch.HoldID
	}
	if ch.Unconfirmed != nil {
		p.SubmitUnconfirmed = *ch.Unconfirmed
		switch {
		case !p.SubmitUnconfirmed:
			p.UnconfirmedAt = nil
		case p.UnconfirmedAt == nil:
			p.UnconfirmedAt = &now
		}
	}
	if ch.BlockResend {
		p.ResendBlocked = true
	}
	if ch.Alarm != "" {
		p.Alarm, p.AlarmAt, p.alarmNow = ch.Alarm, &now, true
	}
	if to == Sent && p.SentAt == nil {
		p.SentAt = &now
	}
	if _, err := tx.Exec(ctx, `UPDATE bank_payments SET state=$2, rule=$3, mercury_request_id=$4, mercury_txn_id=$5, updated_at=$6, sent_at=$7, hold_id=$8, submit_unconfirmed=$9, unconfirmed_at=$10, alarm=$11, alarm_at=$12, resend_blocked=$13 WHERE id=$1`,
		id, string(p.State), p.Rule, p.RequestID, p.TxnID, p.UpdatedAt, p.SentAt, p.HoldID, p.SubmitUnconfirmed, p.UnconfirmedAt, p.Alarm, p.AlarmAt, p.ResendBlocked); err != nil {
		return Payment{}, false, err
	}
	if err := writeEvent(ctx, tx, p, from, to, actor, js(stamped(p, detail)), now); err != nil {
		return Payment{}, false, err
	}
	return p, true, tx.Commit(ctx)
}

// HoldStatus returns the ledger status of a hold ("active", "settled",
// "released"), or "" when there is no such hold.
func (s *Store) HoldStatus(ctx context.Context, holdID string) (string, error) {
	if holdID == "" {
		return "", nil
	}
	var st string
	err := s.pool.QueryRow(ctx, `SELECT status FROM holds WHERE id=$1`, holdID).Scan(&st)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return st, err
}

func placeholders(n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("$%d", i+1)
	}
	return strings.Join(out, ",")
}

// Lease takes the right to file this payment's request at the bank for ttl, and returns the
// token that proves it. Only one holder at a time: the request handler and the poller both
// file requests. ok=false means someone else holds it.
func (s *Store) Lease(ctx context.Context, id string, ttl time.Duration) (token string, ok bool, err error) {
	token = uuid.NewString()
	tag, err := s.pool.Exec(ctx, `UPDATE bank_payments SET submit_lease_until=$2, submit_lease_token=$4
		WHERE id=$1 AND (submit_lease_until IS NULL OR submit_lease_until < $3)`, id, s.at().Add(ttl), s.at(), token)
	if err != nil {
		return "", false, err
	}
	return token, tag.RowsAffected() == 1, nil
}

// Unlease gives the right back, but only to the holder it was given to: a sender whose lease
// ran out and was taken by another must not clear the new holder's lease.
func (s *Store) Unlease(ctx context.Context, id, token string) error {
	_, err := s.pool.Exec(ctx, `UPDATE bank_payments SET submit_lease_until=NULL, submit_lease_token='' WHERE id=$1 AND submit_lease_token=$2`, id, token)
	return err
}

// withTag stamps the creation event of a payment made by code that tags its requests. A payment
// whose first event lacks it was made by an older binary and has no tag history.
func withTag(m map[string]any) map[string]any {
	out := map[string]any{"tagged": true}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// MarkUntagged marks, as migration 0023 did, the ACH and wire payments that are waiting for their
// request and have no tag history: made by a binary that did not tag its requests (one that kept
// running after the migration, during a rolling deploy). Run at gateway start. It is idempotent
// and touches only such rows: a payment made by tagging code has "tagged" on its first event, an
// RTP payment was always tagged, and a payment already marked is skipped. It returns how many it marked.
func (s *Store) MarkUntagged(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE bank_payments p
		SET untagged = true, submit_unconfirmed = true, unconfirmed_at = COALESCE(unconfirmed_at, $1)
		WHERE p.method <> 'rtp' AND p.state = 'awaiting_bank_approval' AND p.mercury_request_id = ''
		  AND NOT p.untagged
		  AND NOT EXISTS (SELECT 1 FROM bank_payment_events e WHERE e.payment_id = p.id AND e.seq = 1 AND e.detail LIKE '%"tagged":true%')`, s.at())
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// RenewLease extends the lease to ttl from now, but only for the holder of token, and only while
// the payment is still leased to it. false means it was lost: the caller must not send.
func (s *Store) RenewLease(ctx context.Context, id, token string, ttl time.Duration) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE bank_payments SET submit_lease_until=$3 WHERE id=$1 AND submit_lease_token=$2`, id, token, s.at().Add(ttl))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// TouchLookup records that the bank was just asked about this payment's request.
func (s *Store) TouchLookup(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE bank_payments SET last_lookup_at=$2 WHERE id=$1`, id, s.at())
	return err
}
