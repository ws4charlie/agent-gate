package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ws4charlie/agent-gate/internal/money"
)

// ReserveMarker makes a zero-amount hold: it reserves no money and changes no
// balance. It exists for work that moves no Gate money but must hang a budget
// charge and an approval on a hold (a card purchase: the card is paid from the
// company's bank account, not from this ledger). It is a real hold in every
// other way: it has its hold entry (so I3 holds), it is released like any
// hold, and the reconciler frees it when it expires.
//
// The same (account, key) returns the same hold, as Reserve does.
func (p *Postgres) ReserveMarker(ctx context.Context, accountID, idemKey string, ttl time.Duration) (Hold, error) {
	if accountID == "" || idemKey == "" || ttl <= 0 {
		return Hold{}, fmt.Errorf("%w: a marker hold needs account, key and ttl", ErrInvalidRequest)
	}
	var h Hold
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		expires := p.now().Add(ttl).UTC().Truncate(time.Microsecond)
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO holds (account_id, idem_key, kind, amount_nanos, expires_at)
			VALUES ($1,$2,'payment',0,$3) ON CONFLICT (account_id, idem_key) DO NOTHING RETURNING id`,
			accountID, idemKey, expires).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) { // a replay
			prev, err := scanHold(tx.QueryRow(ctx, holdSelect+` WHERE account_id=$1 AND idem_key=$2`, accountID, idemKey))
			if err != nil {
				return err
			}
			if prev.Amount != 0 {
				return ErrIdempotencyConflict
			}
			h = prev.toHold()
			return nil
		}
		if err != nil {
			return err
		}
		// The entry records the account as it is now; nothing changes. The row is
		// locked so the numbers cannot move between the read and the entry.
		var bal, held money.Nanos
		if err := tx.QueryRow(ctx, `SELECT balance_nanos, held_nanos FROM accounts WHERE id=$1 FOR UPDATE`, accountID).Scan(&bal, &held); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrAccountNotFound
			}
			return err
		}
		if err := insertEntry(ctx, tx, accountID, &id, "hold", 0, bal, held, idemKey, "marker hold"); err != nil {
			return err
		}
		h = Hold{ID: id, AccountID: accountID, IdemKey: idemKey, Kind: KindPayment, Status: "active", ExpiresAt: expires}
		return nil
	})
	return h, err
}
