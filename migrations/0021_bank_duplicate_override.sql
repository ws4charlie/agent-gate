-- A deliberate repeat payment: filed at Mercury with duplicateCheckOverride, which skips the
-- bank's 24-hour same-payment guard. Only a payment a Gate human approved may carry it.
ALTER TABLE bank_payments ADD COLUMN duplicate_override boolean NOT NULL DEFAULT false;
