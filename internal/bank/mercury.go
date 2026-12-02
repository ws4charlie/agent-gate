package bank

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	mercury "github.com/MercuryTechnologies/mercury-go"
	"github.com/MercuryTechnologies/mercury-go/option"
)

// SandboxBaseURL is Mercury's sandbox API. The rail is sandbox-only for now.
const SandboxBaseURL = "https://api-sandbox.mercury.com/api/v1/"

// IsSandbox reports whether base points at Mercury's sandbox. Anything that
// simulates bank behaviour (a return) is refused unless this is true.
func IsSandbox(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	return err == nil && u.Scheme == "https" && u.Hostname() == "api-sandbox.mercury.com"
}

// MercuryConfig configures the Mercury rail.
type MercuryConfig struct {
	BaseURL   string // default SandboxBaseURL
	AccountID string // the checking account payments are paid from
	Token     string // API token; read from the environment, never logged
	Proxy     string // optional egress proxy URL (production wants a fixed IP); empty = direct
}

// Mercury is the Mercury Rail. It uses the official Go SDK: the SDK has
// request-send-money (Payments.Request/Get/GetTransactions), so no raw calls.
type Mercury struct {
	c       mercury.Client
	account string

	mu       sync.Mutex
	rtpKnown bool
	rtpOK    bool
	rtpAt    time.Time
	now      func() time.Time
}

// rtpTTL is how long the account's RTP eligibility is trusted before it is read again.
const rtpTTL = 10 * time.Minute

// maxFindScan caps how many requests FindRequest reads. The order Mercury lists them in is
// not relied on, so the cap is on the count, not on a creation time.
const maxFindScan = 1000

// NewMercury builds the rail. The token is held by the SDK client only.
func NewMercury(cfg MercuryConfig) (*Mercury, error) {
	if cfg.Token == "" {
		return nil, errors.New("bank: Mercury token is empty")
	}
	if cfg.AccountID == "" {
		return nil, errors.New("bank: Mercury account id is empty")
	}
	base := cfg.BaseURL
	if base == "" {
		base = SandboxBaseURL
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.Proxy != "" {
		pu, err := url.Parse(cfg.Proxy)
		if err != nil || pu.Host == "" {
			return nil, errors.New("bank: AG_MERCURY_PROXY is not a URL")
		}
		tr.Proxy = http.ProxyURL(pu)
	}
	hc := &http.Client{Transport: tr, Timeout: 30 * time.Second}
	c := mercury.NewClient(option.WithBaseURL(base), option.WithAPIKey(cfg.Token), option.WithHTTPClient(hc))
	return &Mercury{c: c, account: cfg.AccountID}, nil
}

func fromSDK(a *mercury.SendMoneyApproval) Request {
	r := Request{ID: a.RequestID, Status: string(a.Status)}
	for _, v := range a.Reviews {
		r.Reviews = append(r.Reviews, Review{Reviewer: v.ReviewerUserID, Status: string(v.Status), At: v.ReviewedAt})
	}
	return r
}

// classify turns a 4xx from the bank into ErrRejected.
func classify(err error) error {
	var ae *mercury.Error
	if errors.As(err, &ae) && ae.StatusCode >= 400 && ae.StatusCode < 500 && ae.StatusCode != 408 && ae.StatusCode != 429 {
		return fmt.Errorf("%w: http %d", ErrRejected, ae.StatusCode)
	}
	return err
}

// sdkMethod maps a method to the SDK's payment method. A method with no
// mapping is an error, never a silent ACH.
func sdkMethod(m Method) (mercury.SendMoneyPaymentMethod, error) {
	switch m.Norm() {
	case MethodACH:
		return mercury.SendMoneyPaymentMethodACH, nil
	case MethodWire:
		return mercury.SendMoneyPaymentMethodDomesticWire, nil
	case MethodRTP:
		return mercury.SendMoneyPaymentMethodRealTimePayment, nil
	}
	return "", fmt.Errorf("bank: no Mercury payment method for %q", m)
}

func (m *Mercury) RequestSend(ctx context.Context, r SendReq) (Request, error) {
	pm, err := sdkMethod(r.Method)
	if err != nil {
		return Request{}, err
	}
	p := mercury.PaymentRequestParams{
		Amount:         float64(r.Cents) / 100,
		IdempotencyKey: r.IdempotencyKey,
		PaymentMethod:  pm,
		RecipientID:    r.RecipientID,
	}
	if r.DuplicateOverride {
		p.DuplicateCheckOverride = mercury.Bool(true)
	}
	if r.Method.NeedsPurpose() {
		if err := r.Purpose.Validate(); err != nil {
			return Request{}, fmt.Errorf("%w: %v", ErrRejected, err)
		}
		simple := mercury.PostTransactionSendMoneyPurposeSimpleParam{Category: r.Purpose.Category}
		if info := strings.TrimSpace(r.Purpose.AdditionalInfo); info != "" {
			simple.AdditionalInfo = mercury.String(info)
		}
		p.Purpose = mercury.PostTransactionSendMoneyPurposeParam{Simple: simple}
	}
	if r.Note != "" {
		p.Note = mercury.String(r.Note)
	}
	res, err := m.c.Payments.Request(ctx, m.account, p)
	if err != nil {
		return Request{}, classify(err)
	}
	return fromSDK(res), nil
}

func (m *Mercury) GetRequest(ctx context.Context, id string) (Request, error) {
	res, err := m.c.Payments.Get(ctx, id)
	if err != nil {
		return Request{}, classify(err)
	}
	return fromSDK(res), nil
}

func (m *Mercury) TxnForRequest(ctx context.Context, requestID string) (*Txn, error) {
	res, err := m.c.Payments.GetTransactions(ctx, m.account, mercury.PaymentGetTransactionsParams{
		RequestID: mercury.String(requestID),
	})
	if err != nil {
		return nil, classify(err)
	}
	if len(res.Transactions) == 0 {
		return nil, nil
	}
	t := res.Transactions[0]
	return &Txn{ID: t.ID, Status: string(t.Status), Posted: t.PostedAt != ""}, nil
}

// CanSend implements Eligibility. Only RTP depends on the account: Mercury's
// canSendRealTimePayments says whether its partner bank supports it. The answer is
// read when first asked and again when it is older than rtpTTL; when a refresh
// fails the last answer is used, and with none the error is returned.
func (m *Mercury) CanSend(ctx context.Context, method Method) (bool, error) {
	if method != MethodRTP {
		return true, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now
	if m.now != nil {
		now = m.now
	}
	if m.rtpKnown && now().Sub(m.rtpAt) < rtpTTL {
		return m.rtpOK, nil
	}
	acct, err := m.c.Accounts.Get(ctx, m.account)
	if err != nil {
		if m.rtpKnown {
			return m.rtpOK, nil
		}
		return false, err
	}
	m.rtpKnown, m.rtpOK, m.rtpAt = true, acct.CanSendRealTimePayments, now()
	return m.rtpOK, nil
}

// FindRequest implements Finder: the account's recent requests, matched on method,
// recipient and amount, created at or after notBefore. It never guesses: more than
// one match is ErrAmbiguousLookup.
func (m *Mercury) FindRequest(ctx context.Context, r SendReq, notBefore time.Time) (*Request, error) {
	pm, err := sdkMethod(r.Method)
	if err != nil {
		return nil, err
	}
	pager := m.c.Payments.ListAutoPaging(ctx, mercury.PaymentListParams{AccountID: mercury.String(m.account), Limit: mercury.Int(200)})
	var found []*mercury.SendMoneyApproval
	for scanned := 0; pager.Next() && len(found) < 2 && scanned < maxFindScan; scanned++ {
		a := pager.Current()
		created, perr := time.Parse(time.RFC3339, a.CreatedAt)
		if perr != nil {
			return nil, fmt.Errorf("bank: request %s has no usable creation time", a.RequestID)
		}
		if created.Before(notBefore.Add(-time.Minute)) {
			continue // older than the payment: not its request
		}
		if a.PaymentMethod == pm && a.RecipientID == r.RecipientID && int64(math.Round(a.Amount*100)) == r.Cents {
			c := a
			found = append(found, &c)
		}
	}
	if err := pager.Err(); err != nil {
		return nil, classify(err)
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		req := fromSDK(found[0])
		return &req, nil
	}
	return nil, ErrAmbiguousLookup
}
