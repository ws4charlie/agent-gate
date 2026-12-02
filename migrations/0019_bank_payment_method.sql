-- The bank rail pays by a method: ACH (every row so far) or domestic wire. A wire
-- carries Mercury's simple purpose; ACH has none. A later method is one more
-- value in the method column, with no further change here.
ALTER TABLE bank_payments
    ADD COLUMN method           text NOT NULL DEFAULT 'ach',
    ADD COLUMN purpose_category text NOT NULL DEFAULT '',
    ADD COLUMN purpose_info     text NOT NULL DEFAULT '',
    ADD CONSTRAINT bank_payments_wire_purpose CHECK (method <> 'wire' OR purpose_category <> '');
