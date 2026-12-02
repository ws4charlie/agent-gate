// Package bank is the bank rail: an agent asks Gate to pay a bank recipient by
// ACH, Gate decides first, and the payment goes to the bank as a request that a
// human approves there. Gate tracks it through every state and writes each
// step to an append-only chain.
//
// The bank is behind the Rail interface. Mercury is the one implementation
// (sandbox only for now); Fake is the in-memory one for tests.
package bank

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Request statuses of a bank payment request (Mercury's request-send-money).
const (
	ReqPending   = "pendingApproval"
	ReqApproved  = "approved"
	ReqRejected  = "rejected"
	ReqCancelled = "cancelled"
)

// Transaction statuses.
const (
	TxnPending   = "pending"
	TxnSent      = "sent"
	TxnCancelled = "cancelled"
	TxnFailed    = "failed"
	TxnReversed  = "reversed"
	TxnBlocked   = "blocked"
)

// Review is one approval decision recorded at the bank.
type Review struct {
	Reviewer string `json:"reviewer"`
	Status   string `json:"status"`
	At       string `json:"at,omitempty"`
}

// Request is the bank's view of a payment request.
type Request struct {
	ID      string
	Status  string // one of the Req* values; anything else is unknown
	Reviews []Review
	// Tag is the external memo the request was filed with. Mercury echoes it back (as "memo")
	// in a lookup and in the list, which is how Gate recognises its own request.
	Tag string
	// What the request is for, as the bank has it: a person who adopts a request by hand
	// is checked against these.
	Method      Method
	RecipientID string
	Cents       int64
}

// Txn is the bank's view of the money movement a request turns into.
type Txn struct {
	ID     string
	Status string // one of the Txn* values; anything else is unknown
	Posted bool   // the bank has posted it
}

// Method is how the bank moves the money. The rail and the route take it as a
// parameter; one more method is one more entry in methods below.
type Method string

const (
	MethodACH  Method = "ach"
	MethodWire Method = "wire" // Mercury's domesticWire
	MethodRTP  Method = "rtp"  // Mercury's realTimePayment: instant and irrevocable
)

// methodInfo is what differs between methods.
type methodInfo struct {
	// ReturnWindow is how long a settled payment is still watched for a bad
	// ending. Zero: settled is the end.
	ReturnWindow time.Duration
	// AlarmWindow is how long a settled payment is still watched for an alarm only: nothing
	// changes state or money, a person is told.
	AlarmWindow time.Duration
	// NeedsPurpose: the bank requires a purpose on the request.
	NeedsPurpose bool
	// Irrevocable: the money cannot be called back once it is sent. A bad status after
	// sent is then an alarm for a human, never a refund; and an ambiguous answer to the
	// request is looked up at the bank before anything is sent again.
	Irrevocable bool
	// NeedsEligibility: the paying account must be eligible to send by this method.
	NeedsEligibility bool
}

var methods = map[Method]methodInfo{
	MethodACH:  {ReturnWindow: 5 * 24 * time.Hour}, // an ACH return can take five days
	MethodWire: {NeedsPurpose: true},               // a wire is final once it posts
	// RTP settles at once and cannot be undone. Its account must be one at Mercury's RTP bank.
	MethodRTP: {Irrevocable: true, NeedsEligibility: true, AlarmWindow: 24 * time.Hour},
}

// ParseMethod reads a method as an agent writes it. Empty is ACH, the method
// of every request that existed before methods did.
func ParseMethod(s string) (Method, bool) {
	if s == "" {
		return MethodACH, true
	}
	m := Method(s)
	_, ok := methods[m]
	return m, ok
}

// Norm treats the zero value as ACH.
func (m Method) Norm() Method {
	if m == "" {
		return MethodACH
	}
	return m
}

// Tool is the tool name the agent's scope and the AI Registry see.
func (m Method) Tool() string { return "mercury/" + string(m.Norm()) }

// Network is what the payee rule sees.
func (m Method) Network() string { return string(m.Norm()) }

// NeedsPurpose reports whether a request by this method must carry a purpose.
func (m Method) NeedsPurpose() bool { return methods[m.Norm()].NeedsPurpose }

// RefusedRule is the rule of a payment the bank refused outright on its first, clean attempt.
func (m Method) RefusedRule() string {
	if m.Norm() == MethodRTP {
		return "rtp_refused"
	}
	return "bank_refused"
}

// Irrevocable reports whether a sent payment of this method cannot be called back.
func (m Method) Irrevocable() bool { return methods[m.Norm()].Irrevocable }

// NeedsEligibility reports whether the account must be eligible to send by this method.
func (m Method) NeedsEligibility() bool { return methods[m.Norm()].NeedsEligibility }

// AlarmWindow is how long Gate keeps watching a settled payment of this method for an alarm.
func (m Method) AlarmWindow() time.Duration { return methods[m.Norm()].AlarmWindow }

// WatchWindow is how long a settled payment is watched at all: for a return, for an alarm, or both.
func (m Method) WatchWindow() time.Duration { return max(m.ReturnWindow(), m.AlarmWindow()) }

// ReturnWindow is how long Gate keeps watching a settled payment of this method.
func (m Method) ReturnWindow() time.Duration { return methods[m.Norm()].ReturnWindow }

// Methods lists every method.
func Methods() []Method {
	out := make([]Method, 0, len(methods))
	for m := range methods {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Purpose is why the money is paid, as Mercury's simple purpose has it.
type Purpose struct {
	Category       string `json:"category"`
	AdditionalInfo string `json:"additional_info,omitempty"`
}

// purposeInfo lists the categories Mercury accepts and what each says about
// additional information: "required", "optional" or "no" (refused).
var purposeInfo = map[string]string{
	"employee": "no", "landlord": "no", "vendor": "required", "contractor": "required", "subsidiary": "optional",
	"transferToMyExternalAccount": "no", "familyMemberOrFriend": "no", "forGoodsOrServices": "no",
	"angelInvestment": "no", "savingsOrInvestments": "no", "expenses": "no", "travel": "no", "other": "required",
}

// Validate checks a purpose against Mercury's rules, so a bad one is a 400
// here and not a refusal from the bank.
func (p Purpose) Validate() error {
	rule, ok := purposeInfo[p.Category]
	if !ok {
		return fmt.Errorf("purpose.category %q is not one Mercury accepts", p.Category)
	}
	info := strings.TrimSpace(p.AdditionalInfo)
	switch {
	case rule == "required" && info == "":
		return fmt.Errorf("purpose.additional_info is required for category %q", p.Category)
	case rule == "no" && info != "":
		return fmt.Errorf("purpose.additional_info is not accepted for category %q", p.Category)
	}
	return nil
}

// IsZero reports whether no purpose was given.
func (p Purpose) IsZero() bool { return p.Category == "" && p.AdditionalInfo == "" }

// SendReq asks the bank for a payment that waits for approval.
type SendReq struct {
	// Method is how to pay; empty means ACH.
	Method Method
	// Purpose is required by methods that need one (a wire).
	Purpose Purpose
	// DuplicateOverride sets Mercury's duplicateCheckOverride: the bank's 24-hour
	// same-payment guard is skipped. Only an approved payment may carry it.
	DuplicateOverride bool
	// ExternalMemo is sent as Mercury's externalMemo. For an irrevocable method it is the
	// idempotency key ("ag-<payment id>"): the one field Mercury returns on a lookup.
	ExternalMemo string
	RecipientID  string
	Cents        int64
	// IdempotencyKey is passed through: the bank collapses a repeat of the same
	// key into one request, so a retry after a lost answer cannot pay twice.
	IdempotencyKey string
	Note           string
}

// ErrRejected means the bank refused the request itself (a 4xx): sending it
// again will not help.
var ErrRejected = errors.New("bank: request rejected")

// Rail is the part of a bank Gate needs.
type Rail interface {
	// RequestSend files a payment request. It never moves money by itself.
	RequestSend(ctx context.Context, r SendReq) (Request, error)
	GetRequest(ctx context.Context, id string) (Request, error)
	// TxnForRequest returns the transaction an approved request created, or
	// nil when there is none yet.
	TxnForRequest(ctx context.Context, requestID string) (*Txn, error)
}

// Found is what a lookup of a request finds.
type Found struct {
	// Exact is the request that carries this payment's own tag. Only an exact match is ever adopted.
	Exact *Request
	// Unmatched are requests that look like this payment (same method, recipient and amount,
	// filed since) but carry no tag. They are never adopted: they may be anyone's.
	Unmatched []Request
}

// Finder is a Rail that can look a request up when the answer to RequestSend was
// lost. It is used for an irrevocable method: before such a request is sent again,
// Gate asks the bank whether the first one arrived.
type Finder interface {
	// FindRequest scans the account's requests filed at or after notBefore for the one
	// tagged r.ExternalMemo. More than one tagged request is ErrAmbiguousLookup.
	FindRequest(ctx context.Context, r SendReq, notBefore time.Time) (Found, error)
}

// ErrAmbiguousLookup means the bank shows more than one request that could be the one asked for.
var ErrAmbiguousLookup = errors.New("bank: more than one request matches")

// Eligibility is a Rail that knows whether the paying account may send by a method.
type Eligibility interface {
	CanSend(ctx context.Context, m Method) (bool, error)
}

// State is where a bank payment is.
type State string

const (
	// Received is the claim on an idempotency key: the payment exists, nothing
	// is held yet or the decision is not made. Only the request that created
	// the row may reserve, charge or release.
	Received             State = "received"
	Refused              State = "refused"
	AwaitingGateApproval State = "awaiting_gate_approval"
	AwaitingBankApproval State = "awaiting_bank_approval"
	BankApproved         State = "bank_approved"
	Sent                 State = "sent"
	Settled              State = "settled"
	Cancelled            State = "cancelled"
	Failed               State = "failed"
	Returned             State = "returned"
)

// Final reports whether no further change is expected. Settled is not final:
// an ACH can still come back for its ReturnWindow. A settled wire is, in
// practice, the end: the poller stops watching it (see Method.ReturnWindow).
func (s State) Final() bool {
	switch s {
	case Refused, Cancelled, Failed, Returned:
		return true
	}
	return false
}

// order lists the forward path of a payment that goes through.
var order = []State{AwaitingBankApproval, BankApproved, Sent, Settled}

func rank(s State) int {
	for i, o := range order {
		if o == s {
			return i
		}
	}
	return -1
}

// allowed reports whether from -> to is a legal single step.
func allowed(from, to State) bool {
	switch from {
	case Received:
		return to == AwaitingGateApproval || to == AwaitingBankApproval || to == Refused || to == Failed
	case AwaitingGateApproval:
		return to == AwaitingBankApproval || to == Refused
	case AwaitingBankApproval:
		return to == BankApproved || to == Cancelled || to == Failed
	case BankApproved:
		return to == Sent || to == Cancelled || to == Failed
	case Sent:
		return to == Settled || to == Returned
	case Settled:
		return to == Returned
	}
	return false
}
