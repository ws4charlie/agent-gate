package card

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	mercury "github.com/MercuryTechnologies/mercury-go"
	"github.com/MercuryTechnologies/mercury-go/option"

	"github.com/ws4charlie/agent-gate/internal/bank"
)

// MercuryConfig configures the Mercury card rail. The token is read from the
// environment by the caller and held by the SDK client only; it is never logged.
type MercuryConfig struct {
	BaseURL   string // default the sandbox
	AccountID string // the checking account cards are issued on and transactions are read from
	Token     string
}

// Mercury is the Rail on Mercury's official Go SDK (cards and transactions).
type Mercury struct {
	c       mercury.Client
	account string
	base    string
}

func NewMercury(cfg MercuryConfig) (*Mercury, error) {
	if cfg.Token == "" {
		return nil, errors.New("card: Mercury token is empty")
	}
	if cfg.AccountID == "" {
		return nil, errors.New("card: Mercury account id is empty")
	}
	base := cfg.BaseURL
	if base == "" {
		base = bank.SandboxBaseURL
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	hc := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone(), Timeout: 30 * time.Second}
	c := mercury.NewClient(option.WithBaseURL(base), option.WithAPIKey(cfg.Token), option.WithHTTPClient(hc))
	return &Mercury{c: c, account: cfg.AccountID, base: base}, nil
}

// IsSandbox reports whether this rail talks to Mercury's sandbox.
func (m *Mercury) IsSandbox() bool { return bank.IsSandbox(m.base) }

func fromSDK(c *mercury.Card) BankCard {
	b := BankCard{ID: c.ID, AccountID: c.AccountID, Last4: c.LastFour, Nickname: c.Nickname, Status: string(c.Status), AgentCard: c.IsAgentCard}
	// Only these fields are copied. The SDK's raw JSON is never kept.
	if c.SpendLimit.Interval != "" || c.SpendLimit.AmountCents != 0 {
		v := c.SpendLimit.AmountCents
		b.LimitCents, b.Interval = &v, string(c.SpendLimit.Interval)
	}
	return b
}

var intervals = map[string]mercury.SpendLimitInterval{
	PeriodDay: "daily", PeriodWeek: "weekly", PeriodMonth: "monthly",
}

func (m *Mercury) Issue(ctx context.Context, r IssueReq) (BankCard, error) {
	if !m.IsSandbox() {
		return BankCard{}, ErrNotSandbox
	}
	if strings.TrimSpace(r.UserID) == "" {
		return BankCard{}, errors.New("card: issue needs the Mercury user id of the cardholder")
	}
	p := mercury.CardNewParams{CreateCardRequest: mercury.CreateCardRequestParam{
		Kind: mercury.CardKindDebit, Type: mercury.CreateCardRequestTypeVirtual, UserID: r.UserID,
		AccountID: mercury.String(m.account),
	}}
	if r.Nickname != "" {
		p.CreateCardRequest.Nickname = mercury.String(r.Nickname)
	}
	if r.LimitCents > 0 {
		iv, ok := intervals[r.Interval]
		if !ok {
			return BankCard{}, fmt.Errorf("card: period %q: want day, week or month", r.Interval)
		}
		p.CreateCardRequest.SpendLimit = mercury.CreateCardRequestSpendLimitParam{AmountCents: r.LimitCents, Interval: iv}
	}
	c, err := m.c.Cards.New(ctx, p)
	if err != nil {
		return BankCard{}, redact(err)
	}
	return fromSDK(c), nil
}

func (m *Mercury) Get(ctx context.Context, id string) (BankCard, error) {
	c, err := m.c.Cards.Get(ctx, id)
	if err != nil {
		return BankCard{}, redact(err)
	}
	return fromSDK(c), nil
}

// HTTPError is what a caller sees of a failed Mercury call: the HTTP status
// and Mercury's error code (a short identifier such as tokenNotInScope), and
// nothing else of the response.
type HTTPError struct {
	Status int
	Code   string
}

func (e *HTTPError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("mercury: http %d %s", e.Status, e.Code)
	}
	return fmt.Sprintf("mercury: http %d", e.Status)
}

// Definitive reports whether Mercury refused the request (a 4xx other than
// 408 and 429): it did not act on it, so asking again is safe.
func (e *HTTPError) Definitive() bool {
	return e.Status >= 400 && e.Status < 500 && e.Status != 408 && e.Status != 429
}

// redact reduces every error from the SDK to something that cannot carry card
// data. An SDK error holds the request and response dumps, and a decode error
// can quote the body, so anything that is not an HTTP status plus an error
// code, a cancellation or a plain transport failure becomes a fixed message.
func redact(err error) error {
	var he *HTTPError
	if errors.As(err, &he) {
		return he
	}
	var ae *mercury.Error
	if errors.As(err, &ae) {
		return &HTTPError{Status: ae.StatusCode, Code: errorCode(ae.RawJSON())}
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Timeout() {
		return errors.New("mercury: request timed out")
	}
	return errors.New("mercury: the request failed or the answer could not be read")
}

func (m *Mercury) Txns(ctx context.Context, since time.Time) ([]Txn, error) {
	it := m.c.Transactions.ListAutoPaging(ctx, mercury.TransactionListParams{
		AccountID: []string{m.account},
		Start:     mercury.String(since.UTC().Format(time.RFC3339)),
		Order:     mercury.TransactionListParamsOrderAsc,
	})
	var out []Txn
	for it.Next() {
		t := it.Current()
		if t.CardID == "" || t.Amount >= 0 { // not card spend, or a refund
			continue
		}
		switch string(t.Status) {
		case "failed", "cancelled", "blocked", "reversed":
			continue // no money went out
		}
		at, _ := time.Parse(time.RFC3339, t.CreatedAt)
		out = append(out, Txn{ID: t.ID, CardID: t.CardID, Merchant: t.CounterpartyName, Status: string(t.Status),
			Cents: int64(math.Round(-t.Amount * 100)), At: at})
	}
	if err := it.Err(); err != nil {
		return nil, redact(err)
	}
	return out, nil
}

// CardholderUser returns the Mercury user to put a card under: the given id, or
// the only user of the organisation. It only reads; it never creates a user.
func (m *Mercury) CardholderUser(ctx context.Context, given string) (string, error) {
	if given != "" {
		return given, nil
	}
	it := m.c.Users.ListAutoPaging(ctx, mercury.UserListParams{})
	var ids []string
	for it.Next() {
		ids = append(ids, it.Current().UserID)
	}
	if err := it.Err(); err != nil {
		return "", redact(err)
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("card: the organisation has %d users; say which one holds the card (--user-id or $AG_MERCURY_CARD_USER)", len(ids))
	}
	return ids[0], nil
}

var errorCodeRe = regexp.MustCompile(`"errorCode"\s*:\s*"([A-Za-z]{1,40})"`)

// errorCode pulls Mercury's errorCode out of an error body. It accepts only a
// short run of letters, so a body that carries something else yields nothing.
func errorCode(body string) string {
	if m := errorCodeRe.FindStringSubmatch(body); m != nil {
		return m[1]
	}
	return ""
}
