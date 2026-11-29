// Package agents stores agent identities: one credential, one scope and one
// ledger account each. It also keeps the spend counters the policy engine
// reads and the atomic charge that enforces them.
//
// Credentials follow I9: the secret is 256 random bits, shown once, and only
// its SHA-256 is stored.
package agents

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"github.com/ws4charlie/agent-gate/internal/money"
	"github.com/ws4charlie/agent-gate/internal/policy"
)

const keyPrefix = "ag_"

var (
	ErrUnauthorized = errors.New("agents: unauthorized")
	ErrNotFound     = errors.New("agents: no such agent")
	ErrBadName      = errors.New("agents: name must be 1-64 characters of letters, digits, '.', '_' or '-'")
	ErrBadState     = errors.New("agents: wrong state for this change")
	ErrBadTTL       = errors.New("agents: a key lifetime or grace period cannot be negative")
	ErrNameTaken    = errors.New("agents: another agent has this name")
	ErrBadSpiffeID  = errors.New("agents: not a valid SPIFFE ID")
	ErrSpiffeTaken  = errors.New("agents: another agent has this SPIFFE ID")
	// ErrKeyExpired is an ErrUnauthorized: the key was valid once and its time
	// is over. The gateway answers it with its own error code.
	ErrKeyExpired = fmt.Errorf("%w: key expired", ErrUnauthorized)
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidName says whether s may be an agent's name (the console API checks it
// before it opens a transaction).
func ValidName(s string) bool { return nameRE.MatchString(s) }

// Agent is one stored identity. The secret is never part of it.
type Agent struct {
	ID, AccountID, Name string
	Scope               policy.Scope
	Status              policy.Status
	CreatedAt           time.Time
	SpiffeID            string     // "" when the agent has no SPIFFE identity
	APIKeyEnabled       bool       // false: the API key is refused, SPIFFE is the only way in
	KeyExpiresAt        *time.Time // when the current key stops working; nil: never

	// UsedKeyExpiresAt is set only by Authenticate: when the key that just
	// authenticated stops working (the current key's expiry, or the end of the
	// grace period when the previous key was used). nil: it does not expire.
	UsedKeyExpiresAt *time.Time
	UsedPrevKey      bool // the request used the key a rotation replaced
}

type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
	// Log gets the warning for a scope from a writer older than migration
	// 0017 (nil: slog.Default()), once per agent per process.
	Log    *slog.Logger
	warned sync.Map // agent id -> true
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool, now: time.Now} }

// SetClock is for tests (day windows and the velocity minute).
func (s *Store) SetClock(f func() time.Time) { s.now = f }

// Create makes an agent and returns its secret, the only time it exists in
// plaintext.
func (s *Store) Create(ctx context.Context, accountID, name string, scope policy.Scope) (secret string, a Agent, err error) {
	return s.CreateWithTTL(ctx, accountID, name, scope, 0)
}

// CreateWithTTL is Create with a key that expires after ttl (0: never).
func (s *Store) CreateWithTTL(ctx context.Context, accountID, name string, scope policy.Scope, ttl time.Duration) (secret string, a Agent, err error) {
	if ttl < 0 {
		return "", Agent{}, ErrBadTTL
	}
	if !nameRE.MatchString(name) {
		return "", Agent{}, ErrBadName
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", Agent{}, err
	}
	secret = keyPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	h := sha256.Sum256([]byte(secret))
	scope.Stamp()
	sj, err := json.Marshal(scope)
	if err != nil {
		return "", Agent{}, err
	}
	exp := s.expiry(ttl)
	err = s.pool.QueryRow(ctx, `INSERT INTO agents (account_id, name, key_hash, scope, key_expires_at) VALUES ($1,$2,$3,$4,$5)
		RETURNING id, created_at`, accountID, name, h[:], sj, exp).Scan(&a.ID, &a.CreatedAt)
	if err != nil {
		return "", Agent{}, fmt.Errorf("create agent: %w", err)
	}
	a.AccountID, a.Name, a.Scope, a.Status, a.APIKeyEnabled, a.KeyExpiresAt = accountID, name, scope, policy.StatusActive, true, exp
	return secret, a, nil
}

// expiry is now+ttl, or nil (never) for ttl 0.
func (s *Store) expiry(ttl time.Duration) *time.Time {
	if ttl <= 0 {
		return nil
	}
	t := s.now().Add(ttl)
	return &t
}

const agentCols = `id, account_id, name, scope, status, created_at, COALESCE(spiffe_id, ''), api_key_enabled, key_expires_at`

func scan(row pgx.Row) (Agent, error) { return scanMore(row) }

// scanMore reads agentCols followed by the extra destinations.
func scanMore(row pgx.Row, extra ...any) (Agent, error) {
	var a Agent
	var sj []byte
	var st string
	dst := append([]any{&a.ID, &a.AccountID, &a.Name, &sj, &st, &a.CreatedAt, &a.SpiffeID, &a.APIKeyEnabled, &a.KeyExpiresAt}, extra...)
	if err := row.Scan(dst...); err != nil {
		return Agent{}, err
	}
	a.Status = policy.Status(st)
	sc, _, err := policy.DecodeScope(sj) // the warning is logged where the scope is enforced (Snapshot)
	if err != nil {
		return Agent{}, fmt.Errorf("agent %s: bad scope: %w", a.ID, err)
	}
	a.Scope = sc
	return a, nil
}

// Authenticate resolves a bearer secret to its agent. A killed or revoked
// agent still authenticates: the policy engine refuses it with a rule id, so
// the refusal is audited like any other decision.
//
// The lookup is an indexed equality on SHA-256(secret), not a constant-time
// compare: the secret has 256 bits of entropy and the database only ever sees
// its hash, so timing cannot walk toward a valid hash without a preimage.
func (s *Store) Authenticate(ctx context.Context, token string) (Agent, error) {
	if token == "" {
		return Agent{}, ErrUnauthorized
	}
	h := sha256.Sum256([]byte(token))
	var prevExp *time.Time
	var isCurrent bool
	row := s.pool.QueryRow(ctx, `SELECT `+agentCols+`, prev_key_expires_at, key_hash=$1 FROM agents
		WHERE key_hash=$1 OR prev_key_hash=$1`, h[:])
	// scan reads agentCols; the two extra columns follow it.
	a, err := scanMore(row, &prevExp, &isCurrent)
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrUnauthorized
	}
	if err != nil {
		return Agent{}, err
	}
	if !a.APIKeyEnabled {
		return Agent{}, ErrUnauthorized // keys are turned off for this agent
	}
	now := s.now()
	if isCurrent {
		if a.KeyExpiresAt != nil && !now.Before(*a.KeyExpiresAt) {
			return Agent{}, ErrKeyExpired
		}
		a.UsedKeyExpiresAt = a.KeyExpiresAt
		return a, nil
	}
	if prevExp == nil || !now.Before(*prevExp) {
		return Agent{}, ErrKeyExpired
	}
	a.UsedKeyExpiresAt, a.UsedPrevKey = prevExp, true
	return a, nil
}

// RotateKey replaces an agent's key and returns the new secret, shown once.
// The old key keeps working for grace (0: it stops now), but never past its
// own expiry; a key from an earlier rotation stops now. ttl sets the new key's
// lifetime (0: never expires). A revoked agent cannot be changed.
func (s *Store) RotateKey(ctx context.Context, ref string, grace, ttl time.Duration) (string, Agent, error) {
	if grace < 0 || ttl < 0 {
		return "", Agent{}, ErrBadTTL
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", Agent{}, err
	}
	secret := keyPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	h := sha256.Sum256([]byte(secret))
	now := s.now()
	var prevUntil *time.Time
	if grace > 0 {
		t := now.Add(grace)
		prevUntil = &t
	}
	// prev_* follow the old key only when there is a grace period. The old
	// key's own expiry caps it.
	a, err := scan(s.pool.QueryRow(ctx, `UPDATE agents SET
			prev_key_hash = CASE WHEN $3::timestamptz IS NULL THEN NULL ELSE key_hash END,
			prev_key_expires_at = CASE WHEN $3::timestamptz IS NULL THEN NULL ELSE LEAST($3::timestamptz, COALESCE(key_expires_at, $3::timestamptz)) END,
			key_hash = $2, key_expires_at = $4
		WHERE (id=$1 OR name=$1) AND status <> 'revoked' RETURNING `+agentCols, ref, h[:], prevUntil, s.expiry(ttl)))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", Agent{}, s.notChangeable(ctx, ref)
	}
	if err != nil {
		return "", Agent{}, err
	}
	return secret, a, nil
}

// SetKeyExpiry sets the current key's expiry to now+ttl, or clears it (ttl 0:
// never). The key itself does not change. A revoked agent cannot be changed.
func (s *Store) SetKeyExpiry(ctx context.Context, ref string, ttl time.Duration) (Agent, error) {
	if ttl < 0 {
		return Agent{}, ErrBadTTL
	}
	a, err := scan(s.pool.QueryRow(ctx, `UPDATE agents SET key_expires_at=$2
		WHERE (id=$1 OR name=$1) AND status <> 'revoked' RETURNING `+agentCols, ref, s.expiry(ttl)))
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, s.notChangeable(ctx, ref)
	}
	return a, err
}

// AuthenticateSPIFFE resolves a SPIFFE ID the TLS layer has already verified
// to its agent. Like Authenticate, a killed or revoked agent still resolves:
// policy refuses it with a rule id.
func (s *Store) AuthenticateSPIFFE(ctx context.Context, id string) (Agent, error) {
	if id == "" {
		return Agent{}, ErrUnauthorized
	}
	a, err := scan(s.pool.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE spiffe_id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrUnauthorized
	}
	return a, err
}

// SetSpiffeID maps a SPIFFE ID to an agent; "" clears the mapping. One ID
// names one agent. A revoked agent cannot be changed.
func (s *Store) SetSpiffeID(ctx context.Context, ref, id string) (Agent, error) {
	var arg *string
	if id != "" {
		if _, err := spiffeid.FromString(id); err != nil {
			return Agent{}, fmt.Errorf("%w: %v", ErrBadSpiffeID, err)
		}
		arg = &id
	}
	a, err := scan(s.pool.QueryRow(ctx, `UPDATE agents SET spiffe_id=$2
		WHERE (id=$1 OR name=$1) AND status <> 'revoked' RETURNING `+agentCols, ref, arg))
	var pe *pgconn.PgError
	switch {
	case errors.As(err, &pe) && pe.Code == "23505":
		return Agent{}, fmt.Errorf("%w: %s", ErrSpiffeTaken, id)
	case errors.Is(err, pgx.ErrNoRows):
		return Agent{}, s.notChangeable(ctx, ref)
	}
	return a, err
}

// SetAPIKeyEnabled turns the API key on or off for an agent. Turning it off
// does not delete the key; turning it on again restores it. A revoked agent
// cannot be changed.
func (s *Store) SetAPIKeyEnabled(ctx context.Context, ref string, on bool) (Agent, error) {
	a, err := scan(s.pool.QueryRow(ctx, `UPDATE agents SET api_key_enabled=$2
		WHERE (id=$1 OR name=$1) AND status <> 'revoked' RETURNING `+agentCols, ref, on))
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, s.notChangeable(ctx, ref)
	}
	return a, err
}

// notChangeable explains why an UPDATE matched no row: no such agent, or a
// revoked one.
func (s *Store) notChangeable(ctx context.Context, ref string) error {
	cur, err := s.Get(ctx, ref)
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: agent %s is %s", ErrBadState, cur.Name, cur.Status)
}

// Get finds an agent by id or by name.
func (s *Store) Get(ctx context.Context, ref string) (Agent, error) {
	a, err := scan(s.pool.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id=$1 OR name=$1`, ref))
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	return a, err
}

func (s *Store) List(ctx context.Context) ([]Agent, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+agentCols+` FROM agents ORDER BY created_at, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Revoke ends a credential for good. Idempotent.
func (s *Store) Revoke(ctx context.Context, ref string) (Agent, error) {
	return s.setStatus(ctx, ref, policy.StatusRevoked, "status <> 'revoked'")
}

// Kill is the kill switch (I12): the next request is refused, and a running
// gateway cancels the agent's in-flight calls. Idempotent. A revoked agent
// stays revoked.
func (s *Store) Kill(ctx context.Context, ref string) (Agent, error) {
	return s.setStatus(ctx, ref, policy.StatusKilled, "status = 'active'")
}

// Resume undoes a kill. A revoked agent cannot be resumed.
func (s *Store) Resume(ctx context.Context, ref string) (Agent, error) {
	return s.setStatus(ctx, ref, policy.StatusActive, "status = 'killed'")
}

// EditScope changes an agent's scope: edit gets the stored scope and changes
// what it means to change; everything else stays. Read, edit and write run in
// one transaction with the row locked, so two edits cannot lose each other's
// changes and no caller can drop a field it did not mention (there is no
// whole-scope replace). The next request is judged by the new scope: the
// policy snapshot reads it on every request. Spend already counted in the
// budget windows stays, so lowering a budget below today's spend refuses the
// next request. A revoked agent cannot be changed. An error from edit aborts
// the change and is returned as it is.
func (s *Store) EditScope(ctx context.Context, ref string, edit func(*policy.Scope) error) (Agent, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Agent{}, err
	}
	defer tx.Rollback(ctx)
	var id string
	var sj []byte
	err = tx.QueryRow(ctx, `SELECT id, scope FROM agents WHERE (id=$1 OR name=$1) AND status <> 'revoked' FOR UPDATE`, ref).Scan(&id, &sj)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(ctx)
		return Agent{}, s.notChangeable(ctx, ref)
	}
	if err != nil {
		return Agent{}, err
	}
	sc, err := s.decodeScope(id, sj)
	if err != nil {
		return Agent{}, err
	}
	if err := edit(&sc); err != nil {
		return Agent{}, err
	}
	sc.Stamp()
	nj, err := json.Marshal(sc)
	if err != nil {
		return Agent{}, err
	}
	a, err := scan(tx.QueryRow(ctx, `UPDATE agents SET scope=$2 WHERE id=$1 RETURNING `+agentCols, id, nj))
	if err != nil {
		return Agent{}, err
	}
	return a, tx.Commit(ctx)
}

// decodeScope reads a stored scope (policy.DecodeScope) and logs one warning
// when it was written by a writer from before migration 0017.
func (s *Store) decodeScope(agentID string, b []byte) (policy.Scope, error) {
	sc, legacy, err := policy.DecodeScope(b)
	if err != nil {
		return policy.Scope{}, fmt.Errorf("agent %s: bad scope: %w", agentID, err)
	}
	if len(legacy) == 0 {
		return sc, nil
	}
	if _, seen := s.warned.LoadOrStore(agentID, true); !seen {
		s.log().Warn("agent scope written by a writer from before migration 0017: its 0 limits are read as no limit; save the policy again to fix it",
			"agent_id", agentID, "limits", strings.Join(legacy, ","))
	}
	return sc, nil
}

func (s *Store) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// setStatus moves an agent to `to` when `from` (a SQL condition) holds. If the
// agent is already there, it returns it unchanged; any other state is ErrBadState.
// Rename changes an agent's name. The key, id, scope and history stay, so
// clients that hold the key keep working. A revoked agent that still holds the
// name gives it up: it becomes name.revoked.<id prefix>, since nothing can use
// a revoked agent and its history is tied to its id, not its name.
func (s *Store) Rename(ctx context.Context, ref, name string) (Agent, error) {
	if !nameRE.MatchString(name) {
		return Agent{}, ErrBadName
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Agent{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var oldID string
	err = tx.QueryRow(ctx, `SELECT id FROM agents WHERE name=$1 AND status = 'revoked' AND id <> $2 FOR UPDATE`, name, ref).Scan(&oldID)
	switch {
	case err == nil:
		parked := revokedName(name, oldID)
		if _, err := tx.Exec(ctx, `UPDATE agents SET name=$2 WHERE id=$1`, oldID, parked); err != nil {
			return Agent{}, err
		}
	case !errors.Is(err, pgx.ErrNoRows):
		return Agent{}, err
	}
	a, err := scan(tx.QueryRow(ctx, `UPDATE agents SET name=$2
		WHERE (id=$1 OR name=$1) AND status <> 'revoked' RETURNING `+agentCols, ref, name))
	var pe *pgconn.PgError
	switch {
	case errors.As(err, &pe) && pe.Code == "23505":
		return Agent{}, fmt.Errorf("%w: %s", ErrNameTaken, name)
	case errors.Is(err, pgx.ErrNoRows):
		_ = tx.Rollback(ctx)
		cur, gerr := s.Get(ctx, ref)
		if gerr != nil {
			return Agent{}, gerr
		}
		return Agent{}, fmt.Errorf("%w: agent %s is %s", ErrBadState, cur.Name, cur.Status)
	case err != nil:
		return Agent{}, err
	}
	return a, tx.Commit(ctx)
}

// revokedName is the name a revoked agent moves to when its name is reused.
func revokedName(name, id string) string {
	suffix := ".revoked." + strings.ReplaceAll(id, "-", "")
	if len(suffix) > 17 {
		suffix = suffix[:17]
	}
	if len(name)+len(suffix) > 64 {
		name = name[:64-len(suffix)]
	}
	return name + suffix
}

func (s *Store) setStatus(ctx context.Context, ref string, to policy.Status, from string) (Agent, error) {
	a, err := scan(s.pool.QueryRow(ctx, `UPDATE agents SET status=$2, status_at=now()
		WHERE (id=$1 OR name=$1) AND `+from+` RETURNING `+agentCols, ref, string(to)))
	if err == nil {
		return a, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, err
	}
	cur, gerr := s.Get(ctx, ref)
	if gerr != nil {
		return Agent{}, gerr
	}
	if cur.Status == to {
		return cur, nil
	}
	return Agent{}, fmt.Errorf("%w: agent %s is %s", ErrBadState, cur.Name, cur.Status)
}

// NotActive returns the ids, out of the given ones, that are killed or revoked.
// The gateway polls it to cancel in-flight calls (I12).
func (s *Store) NotActive(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT id FROM agents WHERE id = ANY($1) AND status <> 'active'`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ---- budget windows, velocity ----

const velocityWindow = time.Minute

func dayKey(t time.Time) string { return "day:" + t.UTC().Format("2006-01-02") }

// monthKey is the UTC calendar month.
func monthKey(t time.Time) string { return "month:" + t.UTC().Format("2006-01") }

// taskKey: a request without X-AgentGate-Task counts as the task "default", so
// leaving the header out cannot dodge a task budget.
func taskKey(id string) string {
	if id == "" {
		id = "default"
	}
	return "task:" + id
}

// Snapshot loads the agent's current status, scope, account policy and
// counters for one task. It is a read: Charge is what enforces.
func (s *Store) Snapshot(ctx context.Context, agentID, taskID string) (policy.Snapshot, error) {
	now := s.now()
	var sj, pj []byte
	var st, acct string
	var daily, month, task, vel, aDaily, aMonth int64
	err := s.pool.QueryRow(ctx, `SELECT a.status, a.scope, a.account_id,
		(SELECT policy FROM account_policies WHERE account_id=a.account_id),
		COALESCE((SELECT spent_nanos FROM budget_windows WHERE agent_id=a.id AND window_key=$2), 0),
		COALESCE((SELECT spent_nanos FROM budget_windows WHERE agent_id=a.id AND window_key=$3), 0),
		COALESCE((SELECT spent_nanos FROM budget_windows WHERE agent_id=a.id AND window_key=$4), 0),
		COALESCE((SELECT sum(amount_nanos) FROM budget_charges WHERE agent_id=a.id AND at > $5), 0)::bigint,
		COALESCE((SELECT spent_nanos FROM account_budget_windows WHERE account_id=a.account_id AND window_key=$2), 0),
		COALESCE((SELECT spent_nanos FROM account_budget_windows WHERE account_id=a.account_id AND window_key=$3), 0)
		FROM agents a WHERE a.id=$1`, agentID, dayKey(now), monthKey(now), taskKey(taskID), now.Add(-velocityWindow).UTC()).
		Scan(&st, &sj, &acct, &pj, &daily, &month, &task, &vel, &aDaily, &aMonth)
	if errors.Is(err, pgx.ErrNoRows) {
		return policy.Snapshot{}, ErrNotFound
	}
	if err != nil {
		return policy.Snapshot{}, err
	}
	snap := policy.Snapshot{AgentID: agentID, Status: policy.Status(st),
		DailySpent: money.Nanos(daily), MonthlySpent: money.Nanos(month), TaskSpent: money.Nanos(task), VelocitySpent: money.Nanos(vel),
		AccountDailySpent: money.Nanos(aDaily), AccountMonthlySpent: money.Nanos(aMonth)}
	if snap.Scope, err = s.decodeScope(agentID, sj); err != nil {
		return policy.Snapshot{}, err
	}
	if pj != nil {
		if err := json.Unmarshal(pj, &snap.Account); err != nil {
			return policy.Snapshot{}, fmt.Errorf("account %s: bad policy: %w", acct, err)
		}
	}
	return snap, nil
}

// ChargeReq counts one admitted request against the agent's windows.
type ChargeReq struct {
	HoldID  string // the funding hold; one charge per hold
	AgentID string // its account's windows are counted too (read from the agent, not given)
	TaskID  string
	Amount  money.Nanos
	Scope   policy.Scope         // the agent's limits to enforce
	Account policy.AccountPolicy // the account's limits to enforce
}

// Charge first re-reads the agent's status: a killed or revoked agent is
// refused (agent_killed, agent_revoked) and nothing is counted.
//
// Charge counts Amount against the velocity minute, the agent's task, day and
// month windows and the account's day and month windows, all or none, and
// returns "" on success or the rule id that refused, in the engine's order
// (velocity, budget_task, budget_daily, budget_monthly, account_budget_daily,
// account_budget_monthly).
//
// Each window is one conditional statement, not a read followed by a write
// (I5 for budgets): the upsert only changes the row when the new total still
// fits, so N parallel requests cannot all pass a check that holds one. A row
// that is changed stays locked until the transaction ends, so the windows of
// one agent or one account serialize their admissions. The velocity sum spans
// many rows, which a row-level conditional cannot guard, so that statement
// runs under a per-agent advisory lock taken in the same transaction.
//
// A limit of nil is no limit; a set limit, 0 included, is enforced.
func (s *Store) Charge(ctx context.Context, c ChargeReq) (string, error) {
	now := s.now()
	amt := int64(c.Amount)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	// The agent as it is now, its row locked (FOR SHARE) until this
	// transaction ends. A kill or revoke that committed after the request's
	// snapshot refuses the charge here, before any window is touched (I12);
	// one that comes later waits for this commit, and the gateway's kill
	// watch then cancels the call. The account is the agent's own, read here
	// so a caller cannot count a charge against another account.
	var acct, status string
	if err := tx.QueryRow(ctx, `SELECT account_id, status FROM agents WHERE id=$1 FOR SHARE`, c.AgentID).Scan(&acct, &status); err != nil {
		return "", fmt.Errorf("charge: agent %s: %w", c.AgentID, err)
	}
	switch policy.Status(status) {
	case policy.StatusActive:
	case policy.StatusKilled:
		return policy.RuleKilled, nil
	default:
		return policy.RuleRevoked, nil
	}
	vel := policy.EffectiveVelocity(c.Scope, c.Account)
	if vel != nil {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, c.AgentID); err != nil {
			return "", err
		}
	}
	dk, mk, tk := dayKey(now), monthKey(now), taskKey(c.TaskID)
	// 1. velocity: the charge row itself, written only when the minute still fits.
	tag, err := tx.Exec(ctx, `INSERT INTO budget_charges (hold_id, agent_id, account_id, day_key, month_key, task_key, amount_nanos, at)
		SELECT $1::text, $2::text, $3::text, $4::text, $5::text, $6::text, $7::bigint, $8::timestamptz
		WHERE $9::bigint IS NULL OR (SELECT COALESCE(sum(amount_nanos), 0) FROM budget_charges WHERE agent_id=$2 AND at > $10::timestamptz) + $7::bigint <= $9::bigint`,
		c.HoldID, c.AgentID, acct, dk, mk, tk, amt, now.UTC(), limitArg(vel), now.Add(-velocityWindow).UTC())
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return policy.RuleVelocity, nil
	}
	window := func(table, owner, id, key string, limit *money.Nanos) (bool, error) {
		var spent int64
		err := tx.QueryRow(ctx, `INSERT INTO `+table+` (`+owner+`, window_key, spent_nanos)
			SELECT $1::text, $2::text, $3::bigint WHERE ($4::bigint IS NULL OR $3::bigint <= $4::bigint)
			ON CONFLICT (`+owner+`, window_key) DO UPDATE
			SET spent_nanos = `+table+`.spent_nanos + $3::bigint
			WHERE $4::bigint IS NULL OR `+table+`.spent_nanos + $3::bigint <= $4::bigint
			RETURNING spent_nanos`, id, key, amt, limitArg(limit)).Scan(&spent)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	steps := []struct {
		table, owner, id, key string
		limit                 *money.Nanos
		rule                  string
	}{
		{"budget_windows", "agent_id", c.AgentID, tk, policy.EffectiveTask(c.Scope, c.Account), policy.RuleBudgetTask},
		{"budget_windows", "agent_id", c.AgentID, dk, c.Scope.DailyBudget, policy.RuleBudgetDaily},
		{"budget_windows", "agent_id", c.AgentID, mk, c.Scope.MonthlyBudget, policy.RuleBudgetMonthly},
		{"account_budget_windows", "account_id", acct, dk, c.Account.DailyBudget, policy.RuleAccountDaily},
		{"account_budget_windows", "account_id", acct, mk, c.Account.MonthlyBudget, policy.RuleAccountMonthly},
	}
	for _, st := range steps {
		if ok, err := window(st.table, st.owner, st.id, st.key, st.limit); err != nil || !ok {
			return st.rule, err
		}
	}
	return "", tx.Commit(ctx)
}

// limitArg is a limit as a SQL argument: NULL for no limit.
func limitArg(l *money.Nanos) *int64 {
	if l == nil {
		return nil
	}
	v := int64(*l)
	return &v
}

// CloseCharge corrects the windows once the real cost of a hold is known: the
// windows held the estimate, and now they hold `actual` (0 for a release). It
// runs once per hold, whoever gets there first (the request handler or the
// reconciler), and does nothing for a hold that was never charged.
func (s *Store) CloseCharge(ctx context.Context, holdID string, actual money.Nanos) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := s.CloseChargeTx(ctx, tx, holdID, actual); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CloseChargeTx is CloseCharge inside the caller's transaction (it takes no
// connection of its own).
func (s *Store) CloseChargeTx(ctx context.Context, tx pgx.Tx, holdID string, actual money.Nanos) error {
	var agent, acct, dk, mk, tk string
	var old int64
	err := tx.QueryRow(ctx, `WITH o AS (SELECT hold_id, agent_id, account_id, day_key, month_key, task_key, amount_nanos AS old
			FROM budget_charges WHERE hold_id=$1 AND status='open' FOR UPDATE),
		u AS (UPDATE budget_charges c SET status='closed', amount_nanos=$2::bigint FROM o WHERE c.hold_id=o.hold_id RETURNING c.hold_id)
		SELECT o.agent_id, o.account_id, o.day_key, o.month_key, o.task_key, o.old FROM o JOIN u USING (hold_id)`, holdID, int64(actual)).
		Scan(&agent, &acct, &dk, &mk, &tk, &old)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // never charged, or already closed
	}
	if err != nil {
		return err
	}
	if delta := int64(actual) - old; delta != 0 {
		for _, k := range []string{dk, mk, tk} {
			if _, err := tx.Exec(ctx, `UPDATE budget_windows SET spent_nanos = spent_nanos + $3::bigint
				WHERE agent_id=$1 AND window_key=$2`, agent, k, delta); err != nil {
				return err
			}
		}
		for _, k := range []string{dk, mk} {
			if _, err := tx.Exec(ctx, `UPDATE account_budget_windows SET spent_nanos = spent_nanos + $3::bigint
				WHERE account_id=$1 AND window_key=$2`, acct, k, delta); err != nil {
				return err
			}
		}
	}
	return nil
}

// RecordSpendTx counts money that really left against the agent's windows,
// whatever the limits say, inside the caller's transaction. It is for a payment
// the bank already sent whose original hold (and charge) was released: the
// limit check happened when the payment was allowed, and refusing now would
// not bring the money back. The charge row is open, as a normal sent payment's
// is, so a later return can free it.
func (s *Store) RecordSpendTx(ctx context.Context, tx pgx.Tx, agentID, taskID, holdID string, amount money.Nanos) error {
	now := s.now()
	dk, mk, tk := dayKey(now), monthKey(now), taskKey(taskID)
	var acct string
	if err := tx.QueryRow(ctx, `SELECT account_id FROM agents WHERE id=$1`, agentID).Scan(&acct); err != nil {
		return fmt.Errorf("record spend: agent %s: %w", agentID, err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO budget_charges (hold_id, agent_id, account_id, day_key, month_key, task_key, amount_nanos, at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (hold_id) DO NOTHING`, holdID, agentID, acct, dk, mk, tk, int64(amount), now.UTC()); err != nil {
		return err
	}
	for _, k := range []string{dk, mk, tk} {
		if _, err := tx.Exec(ctx, `INSERT INTO budget_windows (agent_id, window_key, spent_nanos) VALUES ($1,$2,$3)
			ON CONFLICT (agent_id, window_key) DO UPDATE SET spent_nanos = budget_windows.spent_nanos + $3`, agentID, k, int64(amount)); err != nil {
			return err
		}
	}
	for _, k := range []string{dk, mk} {
		if _, err := tx.Exec(ctx, `INSERT INTO account_budget_windows (account_id, window_key, spent_nanos) VALUES ($1,$2,$3)
			ON CONFLICT (account_id, window_key) DO UPDATE SET spent_nanos = account_budget_windows.spent_nanos + $3`, acct, k, int64(amount)); err != nil {
			return err
		}
	}
	return nil
}

// ---- account policy ----

// AccountPolicy returns the policy of an account; ok is false when it has none.
func (s *Store) AccountPolicy(ctx context.Context, accountID string) (p policy.AccountPolicy, ok bool, err error) {
	var pj []byte
	err = s.pool.QueryRow(ctx, `SELECT policy FROM account_policies WHERE account_id=$1`, accountID).Scan(&pj)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	return p, true, json.Unmarshal(pj, &p)
}

// SetAccountPolicy replaces an account's policy. The next request of any of
// its agents is judged by it.
func (s *Store) SetAccountPolicy(ctx context.Context, accountID string, p policy.AccountPolicy) error {
	pj, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO account_policies (account_id, policy) VALUES ($1,$2)
		ON CONFLICT (account_id) DO UPDATE SET policy=$2, updated_at=now()`, accountID, pj)
	return err
}

// ---- decision log ----

// Decision is one row of the decision log.
type Decision struct {
	RequestID, AgentID, AccountID, Kind, Subject, Payee, TaskID string
	Amount                                                      money.Nanos
	Verdict                                                     policy.Verdict
	Rule, Reason, ApprovalID                                    string
	// CedarVerdict and CedarRule are what the Cedar shadow engine decided for
	// the same request: empty when shadow is off, "error" when Cedar failed.
	CedarVerdict, CedarRule string
	// GoVerdict and GoRule are what the Go engine decided when Cedar enforces
	// (Verdict and Rule are then the decision that counted, Cedar's). Empty in
	// shadow mode, where Verdict and Rule are the Go engine's.
	GoVerdict policy.Verdict
	GoRule    string
	At        time.Time
}

// LogDecision appends one row. Every decision is logged, allow included.
func (s *Store) LogDecision(ctx context.Context, d Decision) error {
	if d.At.IsZero() {
		d.At = s.now()
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO policy_decisions (request_id, agent_id, account_id, kind, subject, payee, task_id,
		amount_nanos, decision, rule, reason, approval_id, at, cedar_verdict, cedar_rule, go_verdict, go_rule) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
		d.RequestID, d.AgentID, d.AccountID, d.Kind, d.Subject, d.Payee, d.TaskID, int64(d.Amount),
		string(d.Verdict), d.Rule, d.Reason, d.ApprovalID, d.At.UTC().Truncate(time.Microsecond), d.CedarVerdict, d.CedarRule, string(d.GoVerdict), d.GoRule)
	return err
}

// Decisions returns the logged decisions of one request, oldest first.
func (s *Store) Decisions(ctx context.Context, requestID string) ([]Decision, error) {
	rows, err := s.pool.Query(ctx, `SELECT request_id, agent_id, account_id, kind, subject, payee, task_id, amount_nanos,
		decision, rule, reason, approval_id, at, cedar_verdict, cedar_rule, go_verdict, go_rule FROM policy_decisions WHERE request_id=$1 ORDER BY id`, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Decision
	for rows.Next() {
		var d Decision
		var v, gv string
		if err := rows.Scan(&d.RequestID, &d.AgentID, &d.AccountID, &d.Kind, &d.Subject, &d.Payee, &d.TaskID, &d.Amount,
			&v, &d.Rule, &d.Reason, &d.ApprovalID, &d.At, &d.CedarVerdict, &d.CedarRule, &gv, &d.GoRule); err != nil {
			return nil, err
		}
		d.Verdict, d.GoVerdict = policy.Verdict(v), policy.Verdict(gv)
		out = append(out, d)
	}
	return out, rows.Err()
}
