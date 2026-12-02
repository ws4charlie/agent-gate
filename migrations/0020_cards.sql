-- Card side (Mercury cards): the cards Gate knows, the purchases it approved
-- before a swipe, and the reconciliation of Mercury's card transactions.
-- Never a card number, CVV or expiry: Mercury hands those out only through a
-- separate "reveal" call, and Gate never makes it. Only the last four digits
-- are kept.
CREATE TABLE cards (
    id            text PRIMARY KEY,           -- Mercury's card id
    account_id    text NOT NULL REFERENCES accounts (id),
    kind          text NOT NULL CHECK (kind IN ('debit_virtual','agent_card')),
    issued_by     text NOT NULL CHECK (issued_by IN ('gate_api','person')),
    last4         text NOT NULL CHECK (last4 ~ '^[0-9]{4}$'),
    nickname      text NOT NULL DEFAULT '',
    status        text NOT NULL,              -- Mercury's status, read back
    -- Mercury's own limit, as read back. NULL: Mercury reported none (budget-governed card).
    mercury_limit_cents    bigint,
    mercury_limit_interval text NOT NULL DEFAULT '',
    -- Gate's limit for purchases Gate approves on this card: a Gate policy number,
    -- not something that stops a swipe. NULL: no Gate limit.
    gate_limit_cents bigint CHECK (gate_limit_cents IS NULL OR gate_limit_cents > 0),
    gate_limit_period text NOT NULL DEFAULT '' CHECK (gate_limit_period IN ('','day','week','month')),
    bank_env      text NOT NULL CHECK (bank_env IN ('sandbox','production')),
    created_at    timestamptz NOT NULL,
    updated_at    timestamptz NOT NULL
);

-- One row per purchase Gate was asked to approve. The row says where it is now;
-- the events say how it got there.
CREATE TABLE card_purchases (
    id            text PRIMARY KEY,
    account_id    text NOT NULL,
    agent_id      text NOT NULL,
    card_id       text NOT NULL REFERENCES cards (id),
    idem_key      text NOT NULL,
    fingerprint   text NOT NULL,
    amount_cents  bigint NOT NULL CHECK (amount_cents > 0),
    merchant      text NOT NULL,
    purpose       text NOT NULL DEFAULT '',
    task_id       text NOT NULL DEFAULT '',
    -- received: the claim. awaiting_gate_approval: a person decides in Gate.
    -- expected: allowed, Gate waits for the swipe. matched: the swipe was seen.
    -- expired: no swipe within the window. refused / failed: never allowed.
    state         text NOT NULL CHECK (state IN ('received','refused','awaiting_gate_approval','expected','matched','expired','failed')),
    rule          text NOT NULL DEFAULT '',
    -- a zero-amount marker hold (ledger.ReserveMarker): no money is reserved, it is the key the budget charge and the approval hang on
    hold_id       text NOT NULL DEFAULT '',
    matched_txn   text NOT NULL DEFAULT '',
    created_at    timestamptz NOT NULL,
    updated_at    timestamptz NOT NULL,
    expected_at   timestamptz,                -- when it became expected
    expires_at    timestamptz,                -- end of the swipe window
    UNIQUE (agent_id, idem_key)   -- a key belongs to one agent, as an approval's does
);
CREATE INDEX card_purchases_hold ON card_purchases (hold_id) WHERE hold_id <> ''; -- the ledger reconciler looks a hold up here
CREATE INDEX card_purchases_open ON card_purchases (card_id, state) WHERE state = 'expected';

CREATE TABLE card_purchase_events (
    purchase_id text NOT NULL REFERENCES card_purchases (id),
    seq         integer NOT NULL,
    from_state  text NOT NULL,
    to_state    text NOT NULL,
    actor       text NOT NULL,
    detail      text NOT NULL DEFAULT '{}',
    at          timestamptz NOT NULL,
    PRIMARY KEY (purchase_id, seq)
);

-- Mercury card transactions Gate has looked at. result says what the matcher
-- concluded; the chain below says how it got there. An unmatched swipe is a
-- swipe Gate never approved: the alert.
CREATE TABLE card_swipes (
    txn_id       text PRIMARY KEY,            -- Mercury's transaction id
    card_id      text NOT NULL,
    amount_cents bigint NOT NULL,             -- positive = money out
    merchant     text NOT NULL DEFAULT '',
    status       text NOT NULL DEFAULT '',
    swiped_at    timestamptz NOT NULL,
    result       text NOT NULL CHECK (result IN ('matched','unmatched')),
    purchase_id  text NOT NULL DEFAULT '',
    first_seen   timestamptz NOT NULL,
    updated_at   timestamptz NOT NULL
);

CREATE TABLE card_swipe_events (
    txn_id      text NOT NULL REFERENCES card_swipes (txn_id),
    seq         integer NOT NULL,
    result      text NOT NULL CHECK (result IN ('matched','unmatched')),
    purchase_id text NOT NULL DEFAULT '',
    actor       text NOT NULL,
    detail      text NOT NULL DEFAULT '{}',
    at          timestamptz NOT NULL,
    PRIMARY KEY (txn_id, seq)
);

CREATE FUNCTION card_chain_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only (% rejected)', TG_TABLE_NAME, TG_OP
        USING ERRCODE = 'restrict_violation';
END;
$$;
CREATE TRIGGER card_purchase_events_no_update_delete BEFORE UPDATE OR DELETE ON card_purchase_events
    FOR EACH ROW EXECUTE FUNCTION card_chain_append_only();
CREATE TRIGGER card_purchase_events_no_truncate BEFORE TRUNCATE ON card_purchase_events
    FOR EACH STATEMENT EXECUTE FUNCTION card_chain_append_only();
CREATE TRIGGER card_swipe_events_no_update_delete BEFORE UPDATE OR DELETE ON card_swipe_events
    FOR EACH ROW EXECUTE FUNCTION card_chain_append_only();
CREATE TRIGGER card_swipe_events_no_truncate BEFORE TRUNCATE ON card_swipe_events
    FOR EACH STATEMENT EXECUTE FUNCTION card_chain_append_only();

-- One row per `card issue --idempotency-key`: the key is written before Mercury is
-- asked, so a retry after a lost answer cannot create a second card.
CREATE TABLE card_issue_requests (
    idem_key   text PRIMARY KEY,
    account_id text NOT NULL,
    state      text NOT NULL CHECK (state IN ('started','done')),
    card_id    text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL
);
