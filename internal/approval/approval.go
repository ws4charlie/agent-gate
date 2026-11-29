// Package approval is the queue for requests a human must approve: anything
// over an agent's approval threshold.
//
// The life of one entry:
//
//	request over threshold --> pending   (the hold stays: the funds are locked)
//	pending  --Allow--> approved --Consume--> consumed   (the replay runs, once)
//	pending  --Deny---> denied                           (hold released)
//	pending or approved, past expires_at --> expired     (hold released)
//
// Every transition is one conditional UPDATE on the status, so two people
// pressing Allow and Deny, or an approval racing its expiry, resolve to one
// outcome.
//
// An approval authorizes one exact request, never "something like it": the row
// stores a fingerprint of kind, model or tool, payee, amount, network, task and
// request body, and a replay whose fingerprint differs is refused. The
// approver is a person with direct access to the database (the CLI) or with
// the Approver role in the console API; an agent credential reaches neither,
// so it cannot approve itself.
package approval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ws4charlie/agent-gate/internal/ledger"
	"github.com/ws4charlie/agent-gate/internal/money"
)

type Status string

const (
	Pending  Status = "pending"
	Approved Status = "approved"
	Denied   Status = "denied"
	Expired  Status = "expired"
	Consumed Status = "consumed"
)

// DefaultTTL is how long a request may wait for a decision, and how long an
// approval stays usable.
const DefaultTTL = 15 * time.Minute

var (
	ErrNotFound   = errors.New("approval: no such approval")
	ErrNotPending = errors.New("approval: not pending")
	ErrExpired    = errors.New("approval: expired")
)

type Approval struct {
	ID, AgentID, AccountID, IdemKey, RequestID string
	Kind, Subject, Payee, TaskID               string
	Amount                                     money.Nanos
	Fingerprint, HoldID                        string
	// Network and Asset name a payment's chain and token (CAIP-2, CAIP-19);
	// Reason is the engine's reason and Threshold the approval threshold that
	// was hit (nil for an entry queued before they were recorded).
	Network, Asset, Reason string
	Threshold              *money.Nanos
	Status                 Status
	DecidedBy              string
	DecidedAt              *time.Time
	ConsumedAt             *time.Time // when a retry spent the approval
	CreatedAt, ExpiresAt   time.Time
}

// Fingerprint hashes the fields that define a request. Fields are
// length-prefixed so ("ab","c") and ("a","bc") differ.
func Fingerprint(fields ...string) string {
	h := sha256.New()
	for _, f := range fields {
		h.Write([]byte(strconv.Itoa(len(f)) + ":"))
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool, now: time.Now} }

// SetClock is for tests.
func (s *Store) SetClock(f func() time.Time) { s.now = f }

const cols = `id, agent_id, account_id, idem_key, request_id, kind, subject, payee, amount_nanos, task_id,
	fingerprint, hold_id, status, decided_by, decided_at, created_at, expires_at, consumed_at, network, asset, reason, threshold_nanos`

// Cols is the column list Scan reads, for queries outside this package.
const Cols = cols

func scan(row pgx.Row) (Approval, error) {
	var a Approval
	var st string
	err := row.Scan(&a.ID, &a.AgentID, &a.AccountID, &a.IdemKey, &a.RequestID, &a.Kind, &a.Subject, &a.Payee, &a.Amount,
		&a.TaskID, &a.Fingerprint, &a.HoldID, &st, &a.DecidedBy, &a.DecidedAt, &a.CreatedAt, &a.ExpiresAt, &a.ConsumedAt,
		&a.Network, &a.Asset, &a.Reason, &a.Threshold)
	a.Status = Status(st)
	return a, err
}

// Scan reads one row of Cols.
func Scan(row pgx.Row) (Approval, error) { return scan(row) }

// Create queues a pending approval for (agent, idem key). If one exists, it is
// returned with created=false: the same request asking twice is one entry.
func (s *Store) Create(ctx context.Context, a Approval, ttl time.Duration) (Approval, bool, error) {
	now := s.now().UTC().Truncate(time.Microsecond)
	var threshold *int64
	if a.Threshold != nil {
		v := int64(*a.Threshold)
		threshold = &v
	}
	got, err := scan(s.pool.QueryRow(ctx, `INSERT INTO approvals (agent_id, account_id, idem_key, request_id, kind, subject, payee,
		amount_nanos, task_id, fingerprint, hold_id, created_at, expires_at, network, asset, reason, threshold_nanos)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		ON CONFLICT (agent_id, idem_key) DO NOTHING RETURNING `+cols,
		a.AgentID, a.AccountID, a.IdemKey, a.RequestID, a.Kind, a.Subject, a.Payee, int64(a.Amount), a.TaskID,
		a.Fingerprint, a.HoldID, now, now.Add(ttl), a.Network, a.Asset, a.Reason, threshold))
	if err == nil {
		return got, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Approval{}, false, err
	}
	cur, found, ferr := s.Find(ctx, a.AgentID, a.IdemKey)
	if ferr != nil || !found {
		return Approval{}, false, fmt.Errorf("approval: create: %v", ferr)
	}
	return cur, false, nil
}

// Find looks an approval up by the request's identity.
func (s *Store) Find(ctx context.Context, agentID, idemKey string) (Approval, bool, error) {
	a, err := scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM approvals WHERE agent_id=$1 AND idem_key=$2`, agentID, idemKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return Approval{}, false, nil
	}
	return a, err == nil, err
}

func (s *Store) Get(ctx context.Context, id string) (Approval, error) {
	a, err := scan(s.pool.QueryRow(ctx, `SELECT `+cols+` FROM approvals WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Approval{}, ErrNotFound
	}
	return a, err
}

// List returns approvals, newest first. An empty status lists all.
func (s *Store) List(ctx context.Context, status Status) ([]Approval, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+cols+` FROM approvals WHERE ($1 = '' OR status = $1) ORDER BY created_at DESC, id`, string(status))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Approval
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// querier is a pool or a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// decide moves pending -> to, recording who decided, on db (the pool, or the
// caller's transaction). A failure returns the entry as it is now, read on db.
func (s *Store) decide(ctx context.Context, db querier, id, by string, to Status) (Approval, error) {
	if by == "" {
		return Approval{}, errors.New("approval: the approver must be named")
	}
	a, err := scan(db.QueryRow(ctx, `UPDATE approvals SET status=$2, decided_by=$3, decided_at=$4
		WHERE id=$1 AND status='pending' AND expires_at > $4 RETURNING `+cols, id, string(to), by, s.now().UTC().Truncate(time.Microsecond)))
	if err == nil {
		return a, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Approval{}, err
	}
	cur, gerr := scan(db.QueryRow(ctx, `SELECT `+cols+` FROM approvals WHERE id=$1`, id))
	if errors.Is(gerr, pgx.ErrNoRows) {
		return Approval{}, ErrNotFound
	}
	if gerr != nil {
		return Approval{}, gerr
	}
	if cur.Status == Pending { // still pending, so the time ran out
		return cur, ErrExpired
	}
	return cur, fmt.Errorf("%w: it is %s", ErrNotPending, cur.Status)
}

// Consume spends an approved approval, once. It returns false if the entry is
// not approved (anymore): never approved, denied, expired, or already used.
// This is what makes a replay one execution.
func (s *Store) Consume(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE approvals SET status='consumed', consumed_at=$2
		WHERE id=$1 AND status='approved' AND expires_at > $2`, id, s.now().UTC().Truncate(time.Microsecond))
	return tag.RowsAffected() == 1, err
}

// ExpireDue marks pending and approved entries past their expiry as expired
// and returns them, so the caller can release their holds.
func (s *Store) ExpireDue(ctx context.Context) ([]Approval, error) {
	rows, err := s.pool.Query(ctx, `UPDATE approvals SET status='expired'
		WHERE status IN ('pending','approved') AND expires_at <= $1 RETURNING `+cols, s.now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Approval
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Queue ties the store to the ledger: deciding and expiring also settle the
// money side (the hold).
type Queue struct {
	*Store
	Ledger ledger.Ledger
	// Log gets every failed release, with the approval and hold ids (nil:
	// slog.Default()). A failed release is retried by the next Sweep.
	Log *slog.Logger
}

func (q *Queue) log() *slog.Logger {
	if q.Log != nil {
		return q.Log
	}
	return slog.Default()
}

// ReleaseKey is the idempotency key every release of a hold uses, so the
// request handler, deny and expiry all release the same hold the same way.
func ReleaseKey(holdID string) string { return "release:" + holdID }

// Allow approves a pending request. The hold stays; the agent replays the
// request with the same Idempotency-Key and it runs.
func (q *Queue) Allow(ctx context.Context, id, by string) (Approval, error) {
	return q.inTx(ctx, func(tx pgx.Tx) (Approval, error) { return q.AllowTx(ctx, tx, id, by) })
}

// Deny refuses a pending request and releases its hold.
func (q *Queue) Deny(ctx context.Context, id, by string) (Approval, error) {
	return q.inTx(ctx, func(tx pgx.Tx) (Approval, error) { return q.DenyTx(ctx, tx, id, by) })
}

// AllowTx and DenyTx are Allow and Deny inside the caller's transaction, so
// the caller can write its own record (an audit row) in the same commit. The
// money side runs after the commit: the caller must then call AfterDecision
// with the result, as Allow and Deny do.
func (q *Queue) AllowTx(ctx context.Context, tx pgx.Tx, id, by string) (Approval, error) {
	return q.decide(ctx, tx, id, by, Approved)
}

func (q *Queue) DenyTx(ctx context.Context, tx pgx.Tx, id, by string) (Approval, error) {
	return q.decide(ctx, tx, id, by, Denied)
}

// AfterDecision settles the money side of a decision once it is committed:
// a deny releases the hold; an entry found past its time is expired and its
// hold released (Sweep). An allow keeps the hold for the replay.
func (q *Queue) AfterDecision(ctx context.Context, a Approval, err error) {
	switch {
	case errors.Is(err, ErrExpired):
		_, _ = q.Sweep(ctx)
	case err == nil && a.Status == Denied:
		q.release(ctx, a, "approval denied")
	}
}

// Settle reads an entry as stored and, when it is denied or expired, releases
// its hold. It is for a caller that cannot tell whether its decision
// committed (the commit returned an error): release is idempotent, so calling
// it for a hold already released does nothing.
func (q *Queue) Settle(ctx context.Context, id string) (Approval, error) {
	a, err := q.Get(ctx, id)
	if err != nil {
		return a, err
	}
	switch a.Status {
	case Denied:
		q.release(ctx, a, "approval denied")
	case Expired:
		q.release(ctx, a, "approval expired")
	}
	return a, nil
}

// inTx runs one decision in its own transaction on the store's pool, then
// AfterDecision.
func (q *Queue) inTx(ctx context.Context, f func(pgx.Tx) (Approval, error)) (Approval, error) {
	tx, err := q.pool.Begin(ctx)
	if err != nil {
		return Approval{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	a, err := f(tx)
	if err == nil {
		err = tx.Commit(ctx)
	} else {
		_ = tx.Rollback(context.WithoutCancel(ctx)) // the entry as read stays valid for the caller
	}
	q.AfterDecision(ctx, a, err)
	return a, err
}

// Sweep expires everything past its time and releases the holds.
// It also retries the release of every denied or expired entry whose hold is
// still active (a release that failed before, or a decision whose caller
// never got to release).
func (q *Queue) Sweep(ctx context.Context) (int, error) {
	due, err := q.ExpireDue(ctx)
	for _, a := range due {
		q.release(ctx, a, "approval expired")
	}
	left, lerr := q.decidedWithActiveHold(ctx)
	for _, a := range left {
		q.release(ctx, a, "approval "+string(a.Status))
	}
	return len(due), errors.Join(err, lerr)
}

// decidedWithActiveHold lists denied and expired entries whose hold is still
// active: nothing will use those holds, so they must be released.
func (q *Queue) decidedWithActiveHold(ctx context.Context) ([]Approval, error) {
	rows, err := q.pool.Query(ctx, `SELECT `+prefixedCols("a")+` FROM approvals a JOIN holds h ON h.id = a.hold_id
		WHERE a.status IN ('denied','expired') AND h.status = 'active' ORDER BY a.created_at LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Approval
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// prefixedCols is cols qualified with a table alias.
func prefixedCols(alias string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// release returns the funds. A failure is logged and is not fatal: the next
// Sweep retries it, and the hold's own expiry and the reconciler (I6) close
// it in any case.
func (q *Queue) release(ctx context.Context, a Approval, reason string) {
	if _, err := q.Ledger.Release(context.WithoutCancel(ctx), a.HoldID, ReleaseKey(a.HoldID), reason); err != nil {
		q.log().Error("approval: release failed; the next sweep retries it", "approval_id", a.ID, "hold_id", a.HoldID, "reason", reason, "err", err)
	}
}
