package card

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Fake is an in-memory Rail for tests. Like the sandbox, it cannot be told to
// issue an Agent Card: those are added with AddAgentCard, as a person would in
// Mercury's dashboard.
type Fake struct {
	mu    sync.Mutex
	cards map[string]BankCard
	txns  []Txn

	IssueErr error // returned by Issue when set
}

func NewFake() *Fake { return &Fake{cards: map[string]BankCard{}} }

func (f *Fake) Issue(_ context.Context, r IssueReq) (BankCard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.IssueErr != nil {
		return BankCard{}, f.IssueErr
	}
	c := BankCard{ID: uuid.NewString(), Last4: fmt.Sprintf("%04d", 1000+len(f.cards)), Nickname: r.Nickname, Status: "active"}
	if r.LimitCents > 0 {
		v := r.LimitCents
		c.LimitCents, c.Interval = &v, map[string]string{PeriodDay: "daily", PeriodWeek: "weekly", PeriodMonth: "monthly"}[r.Interval]
	}
	f.cards[c.ID] = c
	return c, nil
}

// AddAgentCard is a person creating an Agent Card in Mercury's dashboard.
func (f *Fake) AddAgentCard(c BankCard) BankCard {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.ID == "" {
		c.ID = uuid.NewString()
	}
	if c.Status == "" {
		c.Status = "active"
	}
	c.AgentCard = true
	f.cards[c.ID] = c
	return c
}

func (f *Fake) Get(_ context.Context, id string) (BankCard, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.cards[id]
	if !ok {
		return BankCard{}, fmt.Errorf("mercury: http 404")
	}
	return c, nil
}

// AddTxn is a swipe happening at the bank.
func (f *Fake) AddTxn(t Txn) Txn {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.ID == "" {
		t.ID = uuid.NewString()
	}
	if t.Status == "" {
		t.Status = "pending"
	}
	f.txns = append(f.txns, t)
	return t
}

func (f *Fake) Txns(_ context.Context, since time.Time) ([]Txn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Txn
	for _, t := range f.txns {
		if !t.At.Before(since) {
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

// SetStatus is Mercury freezing, cancelling or reactivating a card.
func (f *Fake) SetStatus(id, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.cards[id]
	c.Status = status
	f.cards[id] = c
}
