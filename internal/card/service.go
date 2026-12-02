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
	Log     *slog.Logger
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
	issued, err := s.Rail.Issue(ctx, IssueReq{UserID: in.UserID, Nickname: in.Nickname, LimitCents: in.LimitCents, Interval: in.Period})
	if err != nil {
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

// Report is what one reconciliation pass did.
type Report struct {
	Seen, Matched, Unmatched, Expired int
}

// Reconcile reads Mercury's card transactions and settles what it can: each
// swipe is matched to a purchase Gate approved (card, amount, window, and the
// merchant when the bank gives one) or recorded as unmatched, and purchases
// whose window ended with no swipe expire. Every result is an event in an
// append-only chain plus an audit row, and the budget charge of a matched
// purchase is closed at the real amount. It is safe to run again and again.
func (s *Service) Reconcile(ctx context.Context) (Report, error) {
	var rep Report
	txns, err := s.Rail.Txns(ctx, s.now().Add(-s.lookback()))
	if err != nil {
		return rep, fmt.Errorf("card reconcile: reading Mercury: %w", err)
	}
	cands, err := s.Store.Expected(ctx)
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
		i := Match(cands, t)
		if i >= 0 {
			p := cands[i]
			np, changed, err := s.Store.Transition(ctx, p.ID, PurchaseMatched, "reconciler", map[string]any{"txn_id": t.ID, "amount_cents": t.Cents, "merchant": t.Merchant},
				Change{MatchedTx: t.ID}, func(ctx context.Context, tx pgx.Tx, p *Purchase) error {
					return s.Charges.CloseChargeTx(ctx, tx, p.HoldID, money.Nanos(t.Cents)*10_000_000)
				})
			if err != nil {
				return rep, fmt.Errorf("card reconcile: purchase %s: %w", p.ID, err)
			}
			cands = append(cands[:i], cands[i+1:]...)
			if changed {
				s.freeHold(ctx, np)
			}
			if _, err := s.Store.RecordSwipe(ctx, t, ResultMatched, p.ID, p.AccountID, p.AgentID, "reconciler", map[string]any{"purchase_id": p.ID}); err != nil {
				return rep, err
			}
			rep.Matched++
			continue
		}
		c, ok := cards[t.CardID]
		if !ok {
			if cc, err := s.Store.Card(ctx, t.CardID); err == nil {
				c = cc
			}
			cards[t.CardID] = c
		}
		changed, err := s.Store.RecordSwipe(ctx, t, ResultUnmatched, "", c.AccountID, "", "reconciler",
			map[string]any{"amount_cents": t.Cents, "merchant": t.Merchant, "known_card": c.ID != ""})
		if err != nil {
			return rep, err
		}
		if changed {
			rep.Unmatched++
			s.log().Warn("card swipe Gate never approved", "txn", t.ID, "card", t.CardID, "cents", t.Cents, "merchant", t.Merchant)
		}
	}
	// A purchase whose window ended with no swipe: free its budget estimate.
	for _, p := range cands {
		if p.ExpiresAt == nil || s.now().Before(*p.ExpiresAt) {
			continue
		}
		np, changed, err := s.Store.Transition(ctx, p.ID, PurchaseExpired, "reconciler", map[string]any{"reason": "no swipe in the window"}, Change{Rule: "no_swipe"},
			func(ctx context.Context, tx pgx.Tx, p *Purchase) error {
				return s.Charges.CloseChargeTx(ctx, tx, p.HoldID, 0)
			})
		if err != nil {
			return rep, fmt.Errorf("card reconcile: purchase %s: %w", p.ID, err)
		}
		if changed {
			s.freeHold(ctx, np)
			rep.Expired++
		}
	}
	return rep, nil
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
			} else if rep.Matched+rep.Unmatched+rep.Expired > 0 {
				s.log().Info("card reconcile", "seen", rep.Seen, "matched", rep.Matched, "unmatched", rep.Unmatched, "expired", rep.Expired)
			}
		}
	}
}
