-- agentgate:no-transaction
-- The console API lists one tenant's payments, newest first, paged
-- (agentgate console-api, GET /console/v1/payments). Without this index that
-- scans every audit row of the period. Built CONCURRENTLY so a running
-- gateway keeps writing audit rows; that needs no transaction (see
-- internal/db noTxMarker). If an earlier attempt was interrupted it may have
-- left an INVALID index of this name: drop it first, so a rerun rebuilds it.
DROP INDEX CONCURRENTLY IF EXISTS audit_events_account_kind_at;
CREATE INDEX CONCURRENTLY audit_events_account_kind_at ON audit_events (account_id, kind, at DESC);
