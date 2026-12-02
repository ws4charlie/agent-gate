// Package card is the card side of the Mercury account: the buying side, where
// the company pays for API credits, cloud and software with cards.
//
// Three things are kept apart.
//
//   - Issuance: a regular virtual debit card can be issued through Mercury's API
//     (sandbox only for now). An Agent Card is created by a person in Mercury's
//     dashboard; Gate can only register it. No code here issues an Agent Card or
//     changes a card's limit.
//   - Spend control: before a purchase Gate decides (policy, budget, approval).
//     At the swipe, Mercury enforces the card's own limit. Gate's per-card limit
//     is a Gate policy number, not a block on a swipe.
//   - Reconciliation: after the spend, Mercury's card transactions are matched
//     to the purchases Gate approved. A swipe with no purchase is the alert.
//
// Gate never stores or logs a card number, CVV or expiry. Mercury returns them
// only from a separate reveal call, which nothing here makes.
package card

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Kinds of card, and who issued it.
const (
	KindDebitVirtual = "debit_virtual"
	KindAgentCard    = "agent_card"

	IssuedByGate   = "gate_api" // issued through the API by Gate
	IssuedByPerson = "person"   // issued by a person in Mercury; Gate only registered it
)

// Periods of a Gate limit, and Mercury's own interval names for a limit.
const (
	PeriodDay   = "day"
	PeriodWeek  = "week"
	PeriodMonth = "month"
)

// ErrNotSandbox is returned by anything that issues or changes a card while
// the Mercury base URL is not the sandbox.
var ErrNotSandbox = errors.New("card: refused, the Mercury base URL is not the sandbox (issuing cards on the live account is not turned on)")

// ErrNotFound is a card Gate does not know.
var ErrNotFound = errors.New("card: no such card")

// Card is one row of cards: what Gate keeps about a Mercury card. There is no
// field for a number, CVV or expiry, so there is nowhere to put one.
type Card struct {
	ID, AccountID, Kind, IssuedBy, Last4, Nickname, Status string
	MercuryLimitCents                                      *int64
	MercuryInterval                                        string
	GateLimitCents                                         *int64
	GatePeriod                                             string
	Env                                                    string
	CreatedAt, UpdatedAt                                   time.Time
}

// BankCard is Mercury's view of a card, as read back. It carries no number.
type BankCard struct {
	ID, AccountID, Last4, Nickname, Status string
	AgentCard                              bool
	LimitCents                             *int64 // Mercury's own limit; nil when budgets govern the card
	Interval                               string
}

// IssueReq asks Mercury for a virtual debit card.
type IssueReq struct {
	UserID     string // the Mercury user who holds the card
	Nickname   string
	LimitCents int64  // 0: no Mercury limit is set at issuance
	Interval   string // day | week | month (mapped to Mercury's daily, weekly, monthly)
}

// Txn is a card transaction as Mercury reports it.
type Txn struct {
	ID, CardID, Merchant, Status string
	Cents                        int64 // positive: money out
	At                           time.Time
}

// Rail is Mercury, behind an interface. Mercury is the real one, Fake the
// in-memory one for tests. Note what is missing: there is no way to issue an
// Agent Card, raise a limit, or unfreeze a card, and no reveal.
type Rail interface {
	// Issue creates a virtual debit card. It is refused unless the base URL is the sandbox.
	Issue(ctx context.Context, r IssueReq) (BankCard, error)
	// Get reads a card back.
	Get(ctx context.Context, id string) (BankCard, error)
	// Txns lists the account's card transactions created at or after since,
	// oldest first. Transactions that are not card spend are left out.
	Txns(ctx context.Context, since time.Time) ([]Txn, error)
}

// normMerchant lowercases and drops everything but letters and digits, so
// "OPENAI *CHATGPT SUBSCR" and "OpenAI" can be compared.
func normMerchant(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// merchantFits reports whether two merchant names can be the same merchant.
// An empty name is "not available": it fits anything.
func merchantFits(purchase, swipe string) bool {
	p, s := normMerchant(purchase), normMerchant(swipe)
	if p == "" || s == "" {
		return true
	}
	return strings.Contains(s, p) || strings.Contains(p, s)
}

// Skew is how much earlier than the purchase's approval a swipe may be dated
// and still match (clocks and Mercury's createdAt differ by a little).
const Skew = 2 * time.Minute

// Match picks the purchase a swipe belongs to, or -1. cands are the purchases
// still waiting for a swipe, oldest approval first. A purchase fits when the
// card, the amount to the cent and the time window agree, and the merchant
// agrees when the bank gave one. Among several that fit, one whose merchant
// agrees on a name wins over one that fits only because a name was missing;
// after that, the oldest. So two purchases of the same amount are matched to
// two swipes one each, in order.
func Match(cands []Purchase, t Txn) int {
	best, bestNamed := -1, false
	for i, p := range cands {
		if p.CardID != t.CardID || p.AmountCents != t.Cents || p.State != PurchaseExpected || p.ExpectedAt == nil || p.ExpiresAt == nil {
			continue
		}
		if t.At.Before(p.ExpectedAt.Add(-Skew)) || t.At.After(*p.ExpiresAt) {
			continue
		}
		if !merchantFits(p.Merchant, t.Merchant) {
			continue
		}
		named := normMerchant(p.Merchant) != "" && normMerchant(t.Merchant) != ""
		if best == -1 || (named && !bestNamed) {
			best, bestNamed = i, named
		}
	}
	return best
}
