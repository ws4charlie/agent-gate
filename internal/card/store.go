package card

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/ledger"
)

// PurchaseState is where a purchase Gate was asked to approve stands.
type PurchaseState string

const (
	PurchaseReceived         PurchaseState = "received"
	PurchaseRefused          PurchaseState = "refused"
	PurchaseAwaitingApproval PurchaseState = "awaiting_gate_approval"
	PurchaseExpected         PurchaseState = "expected" // allowed; Gate waits for the swipe
	PurchaseMatched          PurchaseState = "matched"  // the swipe was seen
	PurchaseExpired          PurchaseState = "expired"  // no swipe in the window
	PurchaseFailed           PurchaseState = "failed"
)

func (s PurchaseState) Final() bool {
	switch s {
	case PurchaseRefused, PurchaseMatched, PurchaseExpired, PurchaseFailed:
		return true
	}
	return false
}

var transitions = map[PurchaseState][]PurchaseState{
	PurchaseReceived:         {PurchaseRefused, PurchaseAwaitingApproval, PurchaseExpected, PurchaseFailed},
	PurchaseAwaitingApproval: {PurchaseExpected, PurchaseRefused, PurchaseFailed},
	PurchaseExpected:         {PurchaseMatched, PurchaseExpired},
}

func allowed(from, to PurchaseState) bool {
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// ErrIllegal is a state change the purchase state machine does not allow.
var ErrIllegal = errors.New("card: illegal state change")

// ErrGateLimit is returned by the expect step when the purchase would take the
// card past Gate's own limit for it. The caller refuses with RuleCardLimit.
var ErrGateLimit = errors.New("card: Gate's limit for this card would be exceeded")

// RuleCardLimit is the rule id of a refusal by Gate's per-card limit.
const RuleCardLimit = "card_limit"

// Purchase is one row of card_purchases.
type Purchase struct {
	ID, AccountID, AgentID, CardID, IdemKey, Fingerprint string
	AmountCents                                          int64
	Merchant, Purpose, TaskID                            string
	State                                                PurchaseState
	Rule, HoldID, MatchedTxn                             string
	CreatedAt, UpdatedAt                                 time.Time
	ExpectedAt, ExpiresAt                                *time.Time
}

// PurchaseEvent is one step of a purchase's chain.
type PurchaseEvent struct {
	PurchaseID string
	Seq        int
	From, To   PurchaseState
	Actor      string
	Detail     string // JSON
	At         time.Time
}

// Swipe is a Mercury card transaction Gate has looked at, with what the matcher concluded.
type Swipe struct {
	TxnID, CardID, Merchant, Status string
	Cents                           int64
	SwipedAt                        time.Time
	Result                          string // matched | unmatched
	PurchaseID                      string
	FirstSeen, UpdatedAt            time.Time
}

const (
	ResultMatched   = "matched"
	ResultUnmatched = "unmatched"
)

// Store keeps cards, purchases, swipes and their chains.
type Store struct {
	pool *pgxpool.Pool
	led  *ledger.Postgres
	now  func() time.Time
	// FaultInMatch is for tests: called inside the match transaction, between
	// the purchase update and the swipe record. An error rolls both back.
	FaultInMatch func() error
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, led: ledger.New(pool), now: time.Now}
}

// SetClock replaces the clock (tests).
func (s *Store) SetClock(f func() time.Time) { s.now = f }

func (s *Store) at() time.Time { return s.now().UTC().Truncate(time.Microsecond) }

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

// ---- cards ----

const cardCols = `id, account_id, kind, issued_by, last4, nickname, status, mercury_limit_cents, mercury_limit_interval,
	gate_limit_cents, gate_limit_period, bank_env, created_at, updated_at`

func scanCard(row pgx.Row) (Card, error) {
	var c Card
	err := row.Scan(&c.ID, &c.AccountID, &c.Kind, &c.IssuedBy, &c.Last4, &c.Nickname, &c.Status, &c.MercuryLimitCents, &c.MercuryInterval,
		&c.GateLimitCents, &c.GatePeriod, &c.Env, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

// SaveCard inserts a card, or refreshes what Mercury says about one Gate
// already has (status, last four, limit as read back). Gate's own limit is
// only changed when the new value is given.
func (s *Store) SaveCard(ctx context.Context, c Card) (Card, error) {
	now := s.at()
	if c.Env != "sandbox" {
		c.Env = "production"
	}
	return scanCard(s.pool.QueryRow(ctx, `INSERT INTO cards (`+cardCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$13)
		ON CONFLICT (id) DO UPDATE SET status=EXCLUDED.status, last4=EXCLUDED.last4, nickname=EXCLUDED.nickname,
			mercury_limit_cents=EXCLUDED.mercury_limit_cents, mercury_limit_interval=EXCLUDED.mercury_limit_interval,
			gate_limit_cents=COALESCE(EXCLUDED.gate_limit_cents, cards.gate_limit_cents),
			gate_limit_period=CASE WHEN EXCLUDED.gate_limit_cents IS NULL THEN cards.gate_limit_period ELSE EXCLUDED.gate_limit_period END,
			updated_at=EXCLUDED.updated_at
		WHERE cards.account_id = EXCLUDED.account_id AND cards.kind = EXCLUDED.kind
		RETURNING `+cardCols,
		c.ID, c.AccountID, c.Kind, c.IssuedBy, c.Last4, c.Nickname, c.Status, c.MercuryLimitCents, c.MercuryInterval,
		c.GateLimitCents, c.GatePeriod, c.Env, now))
}

func (s *Store) Card(ctx context.Context, id string) (Card, error) {
	c, err := scanCard(s.pool.QueryRow(ctx, `SELECT `+cardCols+` FROM cards WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Card{}, ErrNotFound
	}
	return c, err
}

func (s *Store) Cards(ctx context.Context) ([]Card, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+cardCols+` FROM cards ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Card
	for rows.Next() {
		c, err := scanCard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---- purchases ----

const pCols = `id, account_id, agent_id, card_id, idem_key, fingerprint, amount_cents, merchant, purpose, task_id, state, rule,
	hold_id, matched_txn, created_at, updated_at, expected_at, expires_at`

func scanPurchase(row pgx.Row) (Purchase, error) {
	var p Purchase
	var st string
	err := row.Scan(&p.ID, &p.AccountID, &p.AgentID, &p.CardID, &p.IdemKey, &p.Fingerprint, &p.AmountCents, &p.Merchant, &p.Purpose, &p.TaskID,
		&st, &p.Rule, &p.HoldID, &p.MatchedTxn, &p.CreatedAt, &p.UpdatedAt, &p.ExpectedAt, &p.ExpiresAt)
	p.State = PurchaseState(st)
	return p, err
}

// writeAudit adds the audit row of a card step. cost is 0: a card purchase
// never touches Gate's ledger, so it must not look like spend there.
func writeAudit(ctx context.Context, tx pgx.Tx, requestID, account, agent, status, rule, holdID string, at time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO audit_events (request_id, account_id, agent_id, kind, model, provider, status, cost_source, cost_nanos, hold_id, err, at)
		VALUES ($1,$2,$3,'payment','mercury/card','mercury',$4,'bank',0,$5,$6,$7)`,
		requestID, account, agent, status, holdID, rule, at)
	return err
}

func writePurchaseEvent(ctx context.Context, tx pgx.Tx, p Purchase, from, to PurchaseState, actor, detail string, at time.Time) error {
	var seq int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(seq),0)+1 FROM card_purchase_events WHERE purchase_id=$1`, p.ID).Scan(&seq); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO card_purchase_events (purchase_id, seq, from_state, to_state, actor, detail, at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		p.ID, seq, string(from), string(to), actor, detail, at); err != nil {
		return err
	}
	return writeAudit(ctx, tx, "card:"+p.ID, p.AccountID, p.AgentID, "card_"+string(to), p.Rule, p.HoldID, at)
}

// CreatePurchase claims (agent, idempotency key). A second call with the same
// key inserts nothing and returns the stored row with created=false.
func (s *Store) CreatePurchase(ctx context.Context, p Purchase, actor string, detail map[string]any) (Purchase, bool, error) {
	p.ID, p.CreatedAt, p.UpdatedAt = "cp_"+uuid.NewString(), s.at(), s.at()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Purchase{}, false, err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `INSERT INTO card_purchases (`+pCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
		ON CONFLICT (agent_id, idem_key) DO NOTHING`,
		p.ID, p.AccountID, p.AgentID, p.CardID, p.IdemKey, p.Fingerprint, p.AmountCents, p.Merchant, p.Purpose, p.TaskID, string(p.State), p.Rule,
		p.HoldID, p.MatchedTxn, p.CreatedAt, p.UpdatedAt, p.ExpectedAt, p.ExpiresAt)
	if err != nil {
		return Purchase{}, false, err
	}
	if tag.RowsAffected() == 0 {
		old, err := scanPurchase(tx.QueryRow(ctx, `SELECT `+pCols+` FROM card_purchases WHERE agent_id=$1 AND idem_key=$2`, p.AgentID, p.IdemKey))
		return old, false, err
	}
	if err := writePurchaseEvent(ctx, tx, p, "", p.State, actor, js(detail), p.CreatedAt); err != nil {
		return Purchase{}, false, err
	}
	return p, true, tx.Commit(ctx)
}

func (s *Store) PurchaseByIdem(ctx context.Context, agent, idem string) (Purchase, error) {
	return scanPurchase(s.pool.QueryRow(ctx, `SELECT `+pCols+` FROM card_purchases WHERE agent_id=$1 AND idem_key=$2`, agent, idem))
}

func (s *Store) Purchase(ctx context.Context, id string) (Purchase, error) {
	return scanPurchase(s.pool.QueryRow(ctx, `SELECT `+pCols+` FROM card_purchases WHERE id=$1`, id))
}

func (s *Store) Purchases(ctx context.Context, limit int) ([]Purchase, error) {
	return s.queryPurchases(ctx, `SELECT `+pCols+` FROM card_purchases ORDER BY created_at DESC, id LIMIT $1`, limit)
}

// Expected returns the purchases still waiting for a swipe, oldest approval first.
func (s *Store) Expected(ctx context.Context) ([]Purchase, error) {
	return s.queryPurchases(ctx, `SELECT `+pCols+` FROM card_purchases WHERE state='expected' ORDER BY expected_at, id`)
}

func (s *Store) queryPurchases(ctx context.Context, q string, args ...any) ([]Purchase, error) {
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Purchase
	for rows.Next() {
		p, err := scanPurchase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) PurchaseEvents(ctx context.Context, id string) ([]PurchaseEvent, error) {
	rows, err := s.pool.Query(ctx, `SELECT purchase_id, seq, from_state, to_state, actor, detail, at FROM card_purchase_events WHERE purchase_id=$1 ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PurchaseEvent
	for rows.Next() {
		var e PurchaseEvent
		var f, t string
		if err := rows.Scan(&e.PurchaseID, &e.Seq, &f, &t, &e.Actor, &e.Detail, &e.At); err != nil {
			return nil, err
		}
		e.From, e.To = PurchaseState(f), PurchaseState(t)
		out = append(out, e)
	}
	return out, rows.Err()
}

// MarkerHold makes the zero-amount hold a purchase hangs its budget charge and
// its approval on (both tables point at a hold). It goes through the ledger, so
// it has its hold entry and the ledger audit holds. No money is reserved. The
// key carries the agent: two agents may use the same idempotency key.
func (s *Store) MarkerHold(ctx context.Context, account, agent, idem string, ttl time.Duration) (string, error) {
	// Length-prefixed, so ids that contain ":" cannot make two different
	// (agent, key) pairs build the same string.
	h, err := s.led.ReserveMarker(ctx, account, fmt.Sprintf("card:%d:%s:%d:%s", len(agent), agent, len(idem), idem), ttl)
	return h.ID, err
}

// ExtendHold lengthens a marker hold's life; it never shortens one.
func (s *Store) ExtendHold(ctx context.Context, holdID string, ttl time.Duration) error {
	_, err := s.pool.Exec(ctx, `UPDATE holds SET expires_at = GREATEST(expires_at, $2) WHERE id=$1 AND status='active'`, holdID, s.at().Add(ttl))
	return err
}

// Change is what a transition may also set on the row.
type Change struct {
	Rule      string
	HoldID    string
	MatchedTx string
	// Expect: the swipe window, set when the purchase becomes expected.
	Window time.Duration
	// Swipe, with a move to matched, records the swipe in the same transaction:
	// the purchase and the transaction are consumed together or not at all.
	Swipe *SwipeRecord
}

// SwipeRecord is the swipe a match consumes.
type SwipeRecord struct {
	Txn    Txn
	Detail map[string]any
}

// ErrSwipeTaken is returned when the swipe was already matched to another purchase.
var ErrSwipeTaken = errors.New("card: that swipe is already matched to another purchase")

// Money is work that must commit with the state change, in its transaction.
type Money func(ctx context.Context, tx pgx.Tx, p *Purchase) error

// Transition moves a purchase to `to`, appends the event and the audit row in
// one transaction. Already in `to`: no change, changed=false. A step the state
// machine does not allow is ErrIllegal. m, when given, runs in the same
// transaction before the write; an error from it rolls everything back.
func (s *Store) Transition(ctx context.Context, id string, to PurchaseState, actor string, detail map[string]any, ch Change, m Money) (Purchase, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Purchase{}, false, err
	}
	defer tx.Rollback(ctx)
	p, err := scanPurchase(tx.QueryRow(ctx, `SELECT `+pCols+` FROM card_purchases WHERE id=$1 FOR UPDATE`, id))
	if err != nil {
		return Purchase{}, false, err
	}
	from := p.State
	if from == to {
		return p, false, nil
	}
	if !allowed(from, to) {
		return p, false, fmt.Errorf("%w: %s -> %s", ErrIllegal, from, to)
	}
	now := s.at()
	if to == PurchaseExpected {
		w := ch.Window
		if w <= 0 {
			w = DefaultWindow
		}
		exp := now.Add(w)
		p.ExpectedAt, p.ExpiresAt = &now, &exp
		// Gate's own limit for the card, checked and counted under one lock per
		// card so two purchases cannot both fit the last of it.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "card:"+p.CardID); err != nil {
			return Purchase{}, false, err
		}
		if err := checkGateLimit(ctx, tx, p, now); err != nil {
			return p, false, err
		}
	}
	if m != nil {
		if err := m(ctx, tx, &p); err != nil {
			return Purchase{}, false, err
		}
	}
	p.State, p.UpdatedAt = to, now
	if ch.Rule != "" {
		p.Rule = ch.Rule
	}
	if ch.HoldID != "" {
		p.HoldID = ch.HoldID
	}
	if ch.MatchedTx != "" {
		p.MatchedTxn = ch.MatchedTx
	}
	if _, err := tx.Exec(ctx, `UPDATE card_purchases SET state=$2, rule=$3, hold_id=$4, matched_txn=$5, updated_at=$6, expected_at=$7, expires_at=$8 WHERE id=$1`,
		id, string(p.State), p.Rule, p.HoldID, p.MatchedTxn, p.UpdatedAt, p.ExpectedAt, p.ExpiresAt); err != nil {
		return Purchase{}, false, err
	}
	if err := writePurchaseEvent(ctx, tx, p, from, to, actor, js(detail), now); err != nil {
		return Purchase{}, false, err
	}
	if ch.Swipe != nil {
		if s.FaultInMatch != nil {
			if err := s.FaultInMatch(); err != nil {
				return Purchase{}, false, err
			}
		}
		if _, err := recordSwipeTx(ctx, tx, now, ch.Swipe.Txn, ResultMatched, p.ID, p.AccountID, p.AgentID, actor, ch.Swipe.Detail); err != nil {
			return Purchase{}, false, err
		}
	}
	return p, true, tx.Commit(ctx)
}

// DefaultWindow is how long Gate waits for the swipe of an allowed purchase.
const DefaultWindow = 7 * 24 * time.Hour

// periodStart is the start (UTC) of the period that holds t.
func periodStart(period string, t time.Time) time.Time {
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	switch period {
	case PeriodWeek:
		return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7)) // Monday
	case PeriodMonth:
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	return day
}

func checkGateLimit(ctx context.Context, tx pgx.Tx, p Purchase, now time.Time) error {
	var limit *int64
	var period string
	if err := tx.QueryRow(ctx, `SELECT gate_limit_cents, gate_limit_period FROM cards WHERE id=$1`, p.CardID).Scan(&limit, &period); err != nil {
		return err
	}
	if limit == nil {
		return nil
	}
	var used int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(amount_cents),0)::bigint FROM card_purchases
		WHERE card_id=$1 AND state IN ('expected','matched') AND expected_at >= $2 AND id <> $3`,
		p.CardID, periodStart(period, now), p.ID).Scan(&used); err != nil {
		return err
	}
	if used+p.AmountCents > *limit {
		return ErrGateLimit
	}
	return nil
}

// ---- swipes ----

// RecordSwipe writes what the matcher concluded about a Mercury transaction:
// the swipe row and one chain event, plus an audit row. The same result again
// writes nothing (changed=false); a swipe that was unmatched and later matches
// appends a second event.
func (s *Store) RecordSwipe(ctx context.Context, t Txn, result, purchaseID, account, agent, actor string, detail map[string]any) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	changed, err := recordSwipeTx(ctx, tx, s.at(), t, result, purchaseID, account, agent, actor, detail)
	if err != nil || !changed {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func recordSwipeTx(ctx context.Context, tx pgx.Tx, now time.Time, t Txn, result, purchaseID, account, agent, actor string, detail map[string]any) (bool, error) {
	var cur, curP string
	err := tx.QueryRow(ctx, `SELECT result, purchase_id FROM card_swipes WHERE txn_id=$1 FOR UPDATE`, t.ID).Scan(&cur, &curP)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if _, err := tx.Exec(ctx, `INSERT INTO card_swipes (txn_id, card_id, amount_cents, merchant, status, swiped_at, result, purchase_id, first_seen, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)`, t.ID, t.CardID, t.Cents, t.Merchant, t.Status, t.At.UTC(), result, purchaseID, now); err != nil {
			return false, err
		}
	case err != nil:
		return false, err
	case cur == result && curP == purchaseID:
		return false, nil
	case cur == ResultMatched:
		if result == ResultMatched {
			return false, ErrSwipeTaken
		}
		return false, nil // a matched swipe is never overwritten by "unmatched"
	default:
		if _, err := tx.Exec(ctx, `UPDATE card_swipes SET result=$2, purchase_id=$3, status=$4, updated_at=$5 WHERE txn_id=$1`, t.ID, result, purchaseID, t.Status, now); err != nil {
			return false, err
		}
	}
	var seq int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(seq),0)+1 FROM card_swipe_events WHERE txn_id=$1`, t.ID).Scan(&seq); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO card_swipe_events (txn_id, seq, result, purchase_id, actor, detail, at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		t.ID, seq, result, purchaseID, actor, js(detail), now); err != nil {
		return false, err
	}
	rule := ""
	if result == ResultUnmatched {
		rule = "unmatched_card_swipe"
	}
	if err := writeAudit(ctx, tx, "cardswipe:"+t.ID, account, agent, "card_swipe_"+result, rule, "", now); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) Swipes(ctx context.Context, onlyUnmatched bool, limit int) ([]Swipe, error) {
	q := `SELECT txn_id, card_id, amount_cents, merchant, status, swiped_at, result, purchase_id, first_seen, updated_at FROM card_swipes`
	if onlyUnmatched {
		q += ` WHERE result='unmatched'`
	}
	rows, err := s.pool.Query(ctx, q+` ORDER BY swiped_at DESC, txn_id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Swipe
	for rows.Next() {
		var w Swipe
		if err := rows.Scan(&w.TxnID, &w.CardID, &w.Cents, &w.Merchant, &w.Status, &w.SwipedAt, &w.Result, &w.PurchaseID, &w.FirstSeen, &w.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// SwipeResult returns what Gate concluded for a transaction so far ("" if unseen).
func (s *Store) SwipeResult(ctx context.Context, txnID string) (string, error) {
	var r string
	err := s.pool.QueryRow(ctx, `SELECT result FROM card_swipes WHERE txn_id=$1`, txnID).Scan(&r)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return r, err
}

// SetHold records the marker hold of a purchase that has not changed state
// yet (a state change carries its own hold in Change).
func (s *Store) SetHold(ctx context.Context, id, holdID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE card_purchases SET hold_id=$2 WHERE id=$1 AND hold_id=''`, id, holdID)
	return err
}

// reconcileLock is the advisory-lock key of a reconciliation pass.
const reconcileLock = "card:reconcile"

// LockReconcile tries to take the lock that makes reconciliation passes take
// turns, across processes too. ok=false means another pass holds it: the
// caller skips (a reconciler is periodic, so one skipped pass costs nothing).
// It never waits, so a pass that cannot run does not sit on a pooled
// connection. The lock is session-level on a connection of its own, which the
// pass keeps until unlock: a pass therefore needs two pooled connections, the
// lock's and one for its work, and it holds no transaction across the call to
// Mercury.
func (s *Store) LockReconcile(ctx context.Context) (unlock func(), ok bool, err error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, reconcileLock).Scan(&got); err != nil {
		conn.Release()
		return nil, false, err
	}
	if !got {
		conn.Release() // at once: nothing else may be starved by this attempt
		return nil, false, nil
	}
	return func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(uctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, reconcileLock); err != nil {
			_ = conn.Hijack().Close(uctx) // closing the session drops the lock
			return
		}
		conn.Release()
	}, true, nil
}

// InStates returns the purchases in any of the given states, oldest first.
func (s *Store) InStates(ctx context.Context, states ...PurchaseState) ([]Purchase, error) {
	names := make([]string, len(states))
	for i, st := range states {
		names[i] = string(st)
	}
	return s.queryPurchases(ctx, `SELECT `+pCols+` FROM card_purchases WHERE state = ANY($1) ORDER BY created_at, id`, names)
}

// ---- issue requests ----

// StartIssue claims an issue idempotency key. created=false means the key was
// used before: state is "done" (card is its card) or "started" (an attempt that
// may or may not have created a card at Mercury).
func (s *Store) StartIssue(ctx context.Context, key, account string) (state, cardID, acct string, created bool, err error) {
	tag, err := s.pool.Exec(ctx, `INSERT INTO card_issue_requests (idem_key, account_id, state, created_at) VALUES ($1,$2,'started',$3) ON CONFLICT DO NOTHING`, key, account, s.at())
	if err != nil {
		return "", "", "", false, err
	}
	if tag.RowsAffected() == 1 {
		return "started", "", account, true, nil
	}
	err = s.pool.QueryRow(ctx, `SELECT state, card_id, account_id FROM card_issue_requests WHERE idem_key=$1`, key).Scan(&state, &cardID, &acct)
	return state, cardID, acct, false, err
}

func (s *Store) FinishIssue(ctx context.Context, key, cardID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE card_issue_requests SET state='done', card_id=$2 WHERE idem_key=$1`, key, cardID)
	return err
}

// ForgetIssue frees a key whose attempt Mercury definitely refused.
func (s *Store) ForgetIssue(ctx context.Context, key string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM card_issue_requests WHERE idem_key=$1 AND state='started'`, key)
	return err
}

// RefreshCard stores what Mercury says about a card now: status, last four,
// limit as read back.
func (s *Store) RefreshCard(ctx context.Context, id string, b BankCard) (Card, error) {
	return scanCard(s.pool.QueryRow(ctx, `UPDATE cards SET status=$2, last4=$3, nickname=$4, mercury_limit_cents=$5, mercury_limit_interval=$6, updated_at=$7
		WHERE id=$1 RETURNING `+cardCols, id, b.Status, b.Last4, b.Nickname, b.LimitCents, b.Interval, s.at()))
}

// HoldStatus returns the ledger status of a hold ("" when there is none).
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
