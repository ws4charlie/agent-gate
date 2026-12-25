-- What a payment pilot has to record and no table did: per-stage times, tries, RPC errors and
-- the code version. Every column is nullable, and NULL means "not recorded", never zero and
-- never an estimate. None of them is read by a decision, a settlement or the reconciler.
-- Fail fast rather than block live audit inserts behind the table lock.
SET LOCAL lock_timeout = '5s';

ALTER TABLE audit_events
    ADD COLUMN vault_minted_at timestamptz,
    ADD COLUMN vault_attempts  integer,
    ADD COLUMN submitted_at    timestamptz,
    ADD COLUMN tool_rpc_errors integer,
    ADD COLUMN version         text;

COMMENT ON COLUMN audit_events.vault_minted_at IS
    'Gate''s clock right after it minted the credential for QuorumVault. NULL: no credential was minted, or not recorded.';
COMMENT ON COLUMN audit_events.vault_attempts IS
    'Tries of the one QuorumVault signing call, the first included; a try that failed before reaching Vault (token, TLS) counts. 0: the call failed inside Gate first. NULL: Vault was not asked, or not recorded.';
COMMENT ON COLUMN audit_events.submitted_at IS
    'THE SELLER''S WORD, by the seller''s clock: when the paid tool was about to send the settlement transaction. Stored only when it lies between the request''s start and 5 s after the answer. It proves neither that the transaction was sent nor that it was mined. NULL: the seller did not say, said something unusable, or its answer was lost.';
COMMENT ON COLUMN audit_events.tool_rpc_errors IS
    'THE SELLER''S WORD: JSON-RPC calls that failed while the paid tool settled this payment (0 to 10000). A revert and a receipt that is not there yet are answers, not errors. NULL: the seller did not say, said something unusable, or its answer was lost.';
COMMENT ON COLUMN audit_events.version IS
    'Version of the agentgate binary that wrote the row (main.version, set at build time; dev when it was not). NULL: written before this column, or by the bank or card side.';
