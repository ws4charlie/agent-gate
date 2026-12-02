package bank

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Fake is an in-memory Rail for tests. Nothing here talks to a network.
type Fake struct {
	mu       sync.Mutex
	n        int
	byKey    map[string]string // idempotency key -> request id
	requests map[string]*Request
	txns     map[string]*Txn // by request id
	// Sent counts RequestSend calls that created a request (a repeat of a key does not count).
	Sent int
	// Calls counts every RequestSend call, repeats included.
	Calls int
	// Reqs records every RequestSend call in order, with its method and purpose.
	Reqs []SendReq
	// SendErr, when set, is returned by RequestSend (ErrRejected or a transport error).
	SendErr error
	// LoseAnswers is how many of the next RequestSend calls reach the bank and create the
	// request, but fail on the way back (a timeout after the bank has the request).
	LoseAnswers int
	// FindErr, when set, is returned by FindRequest. Finds counts its calls.
	FindErr error
	Finds   int
	// Strangers are requests the lookup reports as untagged look-alikes.
	Strangers []Request
	// Delay holds every RequestSend call for this long, to let a second sender arrive.
	Delay time.Duration
	// NoRTP makes the account ineligible to send real-time payments.
	NoRTP bool
}

// CanSend implements Eligibility.
func (f *Fake) CanSend(_ context.Context, m Method) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !(m == MethodRTP && f.NoRTP), nil
}

// FindRequest implements Finder, by the idempotency key the request was filed under.
func (f *Fake) FindRequest(_ context.Context, r SendReq, _ time.Time) (Found, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Finds++
	if f.FindErr != nil {
		return Found{}, f.FindErr
	}
	out := Found{Unmatched: append([]Request(nil), f.Strangers...)}
	if id, ok := f.byKey[r.IdempotencyKey]; ok {
		c := *f.requests[id]
		out.Exact = &c
	}
	return out, nil
}

func NewFake() *Fake {
	return &Fake{byKey: map[string]string{}, requests: map[string]*Request{}, txns: map[string]*Txn{}}
}

func (f *Fake) RequestSend(ctx context.Context, r SendReq) (Request, error) {
	if f.Delay > 0 {
		select {
		case <-time.After(f.Delay):
		case <-ctx.Done():
			return Request{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	f.Reqs = append(f.Reqs, r)
	if f.SendErr != nil {
		return Request{}, f.SendErr
	}
	if id, ok := f.byKey[r.IdempotencyKey]; ok {
		if f.LoseAnswers > 0 {
			f.LoseAnswers--
			return Request{}, context.DeadlineExceeded
		}
		return *f.requests[id], nil
	}
	f.n++
	id := fmt.Sprintf("req-%d", f.n)
	f.byKey[r.IdempotencyKey] = id
	f.requests[id] = &Request{ID: id, Status: ReqPending, Tag: r.ExternalMemo, Method: r.Method.Norm(), RecipientID: r.RecipientID, Cents: r.Cents}
	f.Sent++
	if f.LoseAnswers > 0 {
		f.LoseAnswers--
		return Request{}, context.DeadlineExceeded
	}
	return *f.requests[id], nil
}

func (f *Fake) GetRequest(_ context.Context, id string) (Request, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.requests[id]
	if !ok {
		return Request{}, errors.New("fake: no such request")
	}
	return *r, nil
}

func (f *Fake) TxnForRequest(_ context.Context, id string) (*Txn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.txns[id]
	if !ok {
		return nil, nil
	}
	c := *t
	return &c, nil
}

// SetRequest sets the status (and reviews) the bank reports for a request.
func (f *Fake) SetRequest(id, status string, reviews ...Review) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.requests[id]
	r.Status, r.Reviews = status, reviews
}

// SetTxn sets the transaction the bank reports for a request.
func (f *Fake) SetTxn(requestID, status string, posted bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.txns[requestID] = &Txn{ID: "txn-" + requestID, Status: status, Posted: posted}
}
