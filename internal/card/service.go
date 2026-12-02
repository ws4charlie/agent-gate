package card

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

// Charges is the budget side: closing a purchase's charge at what was really
// spent (agents.Store implements it).
type Charges interface {
	CloseChargeTx(ctx context.Context, tx pgx.Tx, holdID string, actual money.Nanos) error
}

// ApprovalFinder looks up the Gate approval queued for a request.
type ApprovalFinder interface {
	Find(ctx context.Context, agentID, idemKey string) (approval.Approval, bool, error)
}

// Releaser frees a hold (the ledger implements it). A purchase's hold is a
// zero-amount marker, so this moves no money.
type Releaser interface {
	Release(ctx context.Context, holdID, idemKey, reason string) (ledger.Settlement, error)
}

// Service issues and registers cards, and reconciles card spend. The gateway
// route (internal/server/card.go) and the CLI both use it.
type Service struct {
	Store   *Store
	Rail    Rail
	Charges Charges
	Ledger  Releaser
	// Approvals finds the Gate approval queued for a purchase, so a purchase
	// whose approval was denied or expired does not wait forever.
	Approvals ApprovalFinder
	Log       *slog.Logger
	// ApprovalTTL is how long a Gate approval waits for a person (the server's
	// ApprovalTTL; default approval.DefaultTTL). A purchase with no approval row
	// after that long is failed.
	ApprovalTTL time.Duration
	// MercuryAccount is the Mercury account cards must be on. A card on another
	// account is not registered. Empty: not checked.
	MercuryAccount string
	// StatusMaxAge is how old a card's stored status may be before a purchase
	// re-reads it from Mercury (default 5 minutes). If Mercury cannot be reached
	// the stored status is used, so a freeze made at Mercury inside this window,
	// or while Mercury is unreachable, is not seen by Gate; Mercury itself still
	// declines the swipe.
	StatusMaxAge time.Duration
	// Env is where this gateway's bank is: "sandbox" or "production".
	Env string
	// Window is how long Gate waits for the swipe of an allowed purchase (default 7 days).
	Window time.Duration
	// Lookback is how far back a reconciliation pass reads Mercury's card transactions (default 30 days).
	Lookback time.Duration
	Now      func() time.Time
}

func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return s.Log
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) window() time.Duration {
	if s.Window > 0 {
		return s.Window
	}
	return DefaultWindow
}

func (s *Service) approvalTTL() time.Duration {
	if s.ApprovalTTL > 0 {
		return s.ApprovalTTL
	}
	return approval.DefaultTTL
}

func (s *Service) lookback() time.Duration {
	if s.Lookback > 0 {
		return s.Lookback
	}
	return 30 * 24 * time.Hour
}

// WindowFor is the swipe window a new purchase gets.
func (s *Service) WindowFor() time.Duration { return s.window() }

// GateLimit is Gate's own limit for a card: a policy number for purchases Gate
// approves. It does not stop a swipe; Mercury enforces the card's real limit.
type GateLimit struct {
	Cents  int64 // 0: none
	Period string
}

func (g GateLimit) valid() error {
	if g.Cents < 0 {
		return errors.New("card: the Gate limit cannot be negative")
	}
	if g.Cents == 0 {
		return nil
	}
	switch g.Period {
	case PeriodDay, PeriodWeek, PeriodMonth:
		return nil
	}
	return fmt.Errorf("card: period %q: want day, week or month", g.Period)
}

func toCard(account, kind, issuedBy, env string, b BankCard, g GateLimit) Card {
	c := Card{ID: b.ID, AccountID: account, Kind: kind, IssuedBy: issuedBy, Last4: b.Last4, Nickname: b.Nickname, Status: b.Status,
		MercuryLimitCents: b.LimitCents, MercuryInterval: b.Interval, Env: env}
	if g.Cents > 0 {
		v := g.Cents
		c.GateLimitCents, c.GatePeriod = &v, g.Period
	}
	return c
}

// IssueIn is a request for a virtual debit card.
type IssueIn struct {
	// IdemKey makes a retry safe: the same key never creates a second card.
	IdemKey    string
	AccountID  string // the Gate account the card belongs to
	Nickname   string
	UserID     string // Mercury cardholder
	LimitCents int64  // Mercury's limit, set at issuance (0: none)
	Period     string // its interval: day | week | month
	Gate       GateLimit
}

// Issue issues a virtual debit card through Mercury (sandbox only), reads it
// back, and records it. The row holds the last four digits and nothing else of
// the number.
func (s *Service) Issue(ctx context.Context, in IssueIn) (Card, error) {
	if s.Env != "sandbox" {
		return Card{}, ErrNotSandbox
	}
	if err := in.Gate.valid(); err != nil {
		return Card{}, err
	}
	if strings.TrimSpace(in.AccountID) == "" {
		return Card{}, errors.New("card: issue needs the Gate account the card belongs to")
	}
	if strings.TrimSpace(in.IdemKey) == "" {
		return Card{}, errors.New("card: issue needs an idempotency key, so that a retry cannot create a second card")
	}
	state, prev, prevAcct, created, err := s.Store.StartIssue(ctx, in.IdemKey, in.AccountID)
	if err != nil {
		return Card{}, err
	}
	if !created {
		if prevAcct != in.AccountID {
			return Card{}, errors.New("card: that idempotency key was used for another account")
		}
		if state == "done" {
			return s.Store.Card(ctx, prev) // a retry: the card of the first attempt
		}
		return Card{}, errors.New("card: an earlier attempt with this key did not finish and may have created a card at Mercury; look for it there and `card register` it, or use a new key")
	}
	issued, err := s.Rail.Issue(ctx, IssueReq{UserID: in.UserID, Nickname: in.Nickname, LimitCents: in.LimitCents, Interval: in.Period})
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.Definitive() {
			_ = s.Store.ForgetIssue(ctx, in.IdemKey) // Mercury refused: nothing was created, the key is free
		}
		return Card{}, fmt.Errorf("card: Mercury refused the issue: %w", err)
	}
	back, err := s.Rail.Get(ctx, issued.ID) // the limit as Mercury has it, not as we asked
	if err != nil {
		return Card{}, fmt.Errorf("card %s was issued but reading it back failed: %w (register it with: card register %s --kind debit_virtual)", issued.ID, err, issued.ID)
	}
	c, err := s.Store.SaveCard(ctx, toCard(in.AccountID, KindDebitVirtual, IssuedByGate, s.Env, back, in.Gate))
	if err != nil {
		return Card{}, fmt.Errorf("card %s was issued but recording it failed: %w", issued.ID, err)
	}
	if err := s.Store.FinishIssue(ctx, in.IdemKey, c.ID); err != nil {
		return Card{}, fmt.Errorf("card %s was issued and recorded but its key was not closed: %w", c.ID, err)
	}
	s.log().Info("card issued", "card", c.ID, "last4", c.Last4, "kind", c.Kind)
	return c, nil
}

// Register records a card that already exists at Mercury: an Agent Card a
// person created in the dashboard, or a debit card a person issued. Gate reads
// it back and refuses a card whose type is not the one claimed. It changes
// nothing at Mercury: no limit, no freeze, no unfreeze.
func (s *Service) Register(ctx context.Context, accountID, cardID, kind string, g GateLimit) (Card, error) {
	if kind != KindAgentCard && kind != KindDebitVirtual {
		return Card{}, fmt.Errorf("card: kind %q: want %s or %s", kind, KindDebitVirtual, KindAgentCard)
	}
	if err := g.valid(); err != nil {
		return Card{}, err
	}
	if strings.TrimSpace(accountID) == "" {
		return Card{}, errors.New("card: register needs the Gate account the card belongs to")
	}
	b, err := s.Rail.Get(ctx, cardID)
	if err != nil {
		return Card{}, fmt.Errorf("card: reading %s from Mercury: %w", cardID, err)
	}
	if s.MercuryAccount != "" && b.AccountID != s.MercuryAccount { // no account id from Mercury is not a pass
		return Card{}, fmt.Errorf("card: %s is not on the configured Mercury account", cardID)
	}
	if b.AgentCard != (kind == KindAgentCard) {
		return Card{}, fmt.Errorf("card: Mercury says card %s is %s; refusing to register it as %s", cardID, kindName(b.AgentCard), kind)
	}
	c, err := s.Store.SaveCard(ctx, toCard(accountID, kind, IssuedByPerson, s.Env, b, g))
	if errors.Is(err, pgx.ErrNoRows) {
		return Card{}, fmt.Errorf("card: %s is already registered under another account or kind", cardID)
	}
	if err != nil {
		return Card{}, err
	}
	s.log().Info("card registered", "card", c.ID, "last4", c.Last4, "kind", c.Kind)
	return c, nil
}

func kindName(agent bool) string {
	if agent {
		return "an Agent Card"
	}
	return "not an Agent Card"
}

// Report is what one reconciliation pass did. UnknownCard counts unmatched
// swipes on cards Gate never registered: a different alert from an unmatched
// swipe on a card Gate knows.
type Report struct {
	Seen, Matched, Unmatched, UnknownCard, Expired, Swept int
	// Skipped: another pass held the lock, so this one did nothing.
	Skipped bool
}

// ReceivedTTL is how long a purchase may sit in "received" (the claim, before
// the decision) before a sweep fails it: the request that made it is gone.
const ReceivedTTL = 5 * time.Minute

// LostApprovalTTL is how long a purchase may stay in awaiting_gate_approval
// after its approval was consumed (a crash between the two) before it fails.
const LostApprovalTTL = 5 * time.Minute

// Reconcile reads Mercury's card transactions and settles what it can: each
// swipe is matched to a purchase Gate approved (card, amount, window, and the
// merchant when the bank gives one) or recorded as unmatched, and purchases
// whose window ended with no swipe expire. Every result is an event in an
// append-only chain plus an audit row, and the budget charge of a matched
// purchase is closed at the real amount. It is safe to run again and again,
// and two runs at once do not overlap: a Postgres advisory lock covers the pass, and a run that finds it taken returns at once with Skipped set.
func (s *Service) Reconcile(ctx context.Context) (Report, error) {
	var rep Report
	unlock, ok, err := s.Store.LockReconcile(ctx)
	if err != nil {
		return rep, err
	}
	if !ok {
		rep.Skipped = true // another pass is running; this one is not needed
		return rep, nil
	}
	defer unlock()

	if rep.Swept, err = s.Sweep(ctx); err != nil {
		return rep, err
	}
	txns, err := s.Rail.Txns(ctx, s.now().Add(-s.lookback()))
	if err != nil {
		return rep, fmt.Errorf("card reconcile: reading Mercury: %w", err)
	}
	cands, err := s.Store.Expected(ctx) // read under the lock: no other pass can change them meanwhile
	if err != nil {
		return rep, err
	}
	cards := map[string]Card{}
	for _, t := range txns {
		rep.Seen++
		if prev, err := s.Store.SwipeResult(ctx, t.ID); err != nil {
			return rep, err
		} else if prev == ResultMatched {
			continue
		}
		matched := false
		for !matched {
			i := Match(cands, t)
			if i < 0 {
				break
			}
			p := cands[i]
			cands = append(cands[:i], cands[i+1:]...) // used up, or not available: not a candidate again
			np, changed, err := s.Store.Transition(ctx, p.ID, PurchaseMatched, "reconciler", map[string]any{"txn_id": t.ID, "amount_cents": t.Cents, "merchant": t.Merchant},
				Change{MatchedTx: t.ID, Swipe: &SwipeRecord{Txn: t, Detail: map[string]any{"purchase_id": p.ID}}}, func(ctx context.Context, tx pgx.Tx, p *Purchase) error {
					return s.Charges.CloseChargeTx(ctx, tx, p.HoldID, money.Nanos(t.Cents)*10_000_000)
				})
			if errors.Is(err, ErrSwipeTaken) {
				matched = true // the swipe is matched already; nothing more to do for it
				break
			}
			if errors.Is(err, ErrIllegal) || (err == nil && !changed) {
				continue // someone else got it first: look at the next candidate
			}
			if err != nil {
				return rep, fmt.Errorf("card reconcile: purchase %s: %w", p.ID, err)
			}
			s.freeHold(ctx, np)
			rep.Matched++
			matched = true
		}
		if matched {
			continue
		}
		c, ok := cards[t.CardID]
		if !ok {
			if cc, err := s.Store.Card(ctx, t.CardID); err == nil {
				c = cc
			}
			cards[t.CardID] = c
		}
		known := c.ID != ""
		changed, err := s.Store.RecordSwipe(ctx, t, ResultUnmatched, "", c.AccountID, "", "reconciler",
			map[string]any{"amount_cents": t.Cents, "merchant": t.Merchant, "known_card": known})
		if err != nil {
			return rep, err
		}
		if !changed {
			continue
		}
		if known {
			rep.Unmatched++
			s.log().Warn("card swipe Gate never approved", "txn", t.ID, "card", t.CardID, "cents", t.Cents, "merchant", t.Merchant)
		} else {
			rep.UnknownCard++
			s.log().Warn("card swipe on a card Gate never registered", "txn", t.ID, "card", t.CardID, "cents", t.Cents, "merchant", t.Merchant)
		}
	}
	// A purchase whose window ended with no swipe: free its budget estimate.
	for _, p := range cands {
		if p.ExpiresAt == nil || s.now().Before(*p.ExpiresAt) {
			continue
		}
		if ok, err := s.end(ctx, p, PurchaseExpired, "no_swipe", "no swipe in the window"); err != nil {
			return rep, err
		} else if ok {
			rep.Expired++
		}
	}
	return rep, nil
}

// end finishes a purchase that will not be spent: it moves to `to`, its budget
// estimate is given back and its marker hold released.
func (s *Service) end(ctx context.Context, p Purchase, to PurchaseState, rule, reason string) (bool, error) {
	np, changed, err := s.Store.Transition(ctx, p.ID, to, "reconciler", map[string]any{"reason": reason}, Change{Rule: rule},
		func(ctx context.Context, tx pgx.Tx, p *Purchase) error {
			if p.HoldID == "" {
				return nil
			}
			return s.Charges.CloseChargeTx(ctx, tx, p.HoldID, 0)
		})
	if errors.Is(err, ErrIllegal) {
		return false, nil // it moved on by itself meanwhile
	}
	if err != nil {
		return false, fmt.Errorf("card reconcile: purchase %s: %w", p.ID, err)
	}
	if changed {
		s.freeHold(ctx, np)
	}
	return changed, nil
}

// Sweep finishes purchases that can no longer move on their own:
//   - received for longer than ReceivedTTL: the request that claimed it is gone -> failed;
//   - awaiting Gate approval whose approval was denied -> refused, expired -> failed,
//     or consumed long ago with no decision (a crash after the approval was spent) -> failed.
//
// Each frees the purchase's budget estimate and its marker hold.
func (s *Service) Sweep(ctx context.Context) (int, error) {
	ps, err := s.Store.InStates(ctx, PurchaseReceived, PurchaseAwaitingApproval)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range ps {
		to, rule := PurchaseState(""), ""
		switch {
		case p.State == PurchaseReceived:
			if s.now().Sub(p.UpdatedAt) > ReceivedTTL {
				to, rule = PurchaseFailed, "abandoned"
			}
		case s.Approvals != nil:
			a, found, err := s.Approvals.Find(ctx, p.AgentID, p.IdemKey)
			if err != nil {
				return n, err
			}
			switch {
			case !found:
				// no approval row: the request died between the claim and the queue
				if s.now().Sub(p.UpdatedAt) > s.approvalTTL() {
					to, rule = PurchaseFailed, "approval_missing"
				}
			case a.Status == approval.Denied:
				to, rule = PurchaseRefused, "approval_denied"
			case a.Status == approval.Expired || ((a.Status == approval.Pending || a.Status == approval.Approved) && !s.now().Before(a.ExpiresAt)):
				to, rule = PurchaseFailed, "approval_expired"
			case a.Status == approval.Consumed && a.ConsumedAt != nil && s.now().Sub(*a.ConsumedAt) > LostApprovalTTL:
				to, rule = PurchaseFailed, "approval_lost"
			}
		}
		if to == "" {
			continue
		}
		if ok, err := s.end(ctx, p, to, rule, "swept: "+rule); err != nil {
			return n, err
		} else if ok {
			n++
		}
	}
	return n, nil
}

func (s *Service) freeHold(ctx context.Context, p Purchase) {
	if p.HoldID == "" || s.Ledger == nil {
		return
	}
	if _, err := s.Ledger.Release(ctx, p.HoldID, approval.ReleaseKey(p.HoldID), "card purchase "+string(p.State)); err != nil && !errors.Is(err, ledger.ErrHoldNotActive) {
		s.log().Error("card hold release", "purchase", p.ID, "err", err) // the ledger reconciler closes it when it expires
	}
}

// Run reconciles every interval until ctx ends. A failed pass is logged and
// tried again on the next tick.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if rep, err := s.Reconcile(ctx); err != nil {
				s.log().Error("card reconcile", "err", err)
			} else if rep.Matched+rep.Unmatched+rep.UnknownCard+rep.Expired+rep.Swept > 0 {
				s.log().Info("card reconcile", "seen", rep.Seen, "matched", rep.Matched, "unmatched", rep.Unmatched,
					"unknown_card", rep.UnknownCard, "expired", rep.Expired, "swept", rep.Swept)
			}
		}
	}
}

func (s *Service) statusMaxAge() time.Duration {
	if s.StatusMaxAge > 0 {
		return s.StatusMaxAge
	}
	return 5 * time.Minute
}

// Fresh returns the card with its status re-read from Mercury when the stored
// one is older than StatusMaxAge. When Mercury cannot be read the stored card
// is returned and the failure is logged (see StatusMaxAge).
func (s *Service) Fresh(ctx context.Context, c Card) Card {
	if s.Rail == nil || s.now().Sub(c.UpdatedAt) <= s.statusMaxAge() {
		return c
	}
	gctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	b, err := s.Rail.Get(gctx, c.ID)
	if err != nil {
		s.log().Warn("card status not refreshed; using the stored one", "card", c.ID, "stored_status", c.Status, "err", err)
		return c
	}
	nc, err := s.Store.RefreshCard(ctx, c.ID, b)
	if err != nil {
		s.log().Warn("card status not stored", "card", c.ID, "err", err)
		return c
	}
	return nc
}
