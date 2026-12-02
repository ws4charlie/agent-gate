-- The bank rail pays by a method: ACH (every row so far) or domestic wire. A wire
-- carries Mercury's simple purpose; ACH has none. A later method is one more
-- value in the method column, with no further change here.
ALTER TABLE bank_payments
    ADD COLUMN method           text NOT NULL DEFAULT 'ach',
    ADD COLUMN purpose_category text NOT NULL DEFAULT '',
    ADD COLUMN purpose_info     text NOT NULL DEFAULT '',
    ADD CONSTRAINT bank_payments_wire_purpose CHECK (method <> 'wire' OR purpose_category <> '');

-- An idempotency key belongs to the agent that used it. Keyed by account alone, a second
-- agent in the account that sent the first agent's key got the first agent's payment back
-- without a decision of its own.
ALTER TABLE bank_payments DROP CONSTRAINT bank_payments_account_id_idem_key_key;
ALTER TABLE bank_payments ADD CONSTRAINT bank_payments_agent_idem_key UNIQUE (account_id, agent_id, idem_key);
