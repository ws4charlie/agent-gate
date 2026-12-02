-- The claim row of the model and x402 routes is keyed per agent (G6): a second agent in the
-- same account that reuses a key is a different request, and is never told the first one's id.
-- Fail fast rather than block live claims behind the table lock.
SET LOCAL lock_timeout = '5s';

-- The default stays: an old replica's insert (no agent) still works while replicas roll. The
-- gateway ignores such a row unless its request is the caller's own.
ALTER TABLE gateway_requests ADD COLUMN agent_id text NOT NULL DEFAULT '';

-- Rows already there belong to the agent that made the request; its audit row says which
-- (a request has one agent; min() keeps the lookup on the audit_events_request index, where ORDER BY id LIMIT 1 walks the primary key).
UPDATE gateway_requests g SET agent_id = COALESCE(
    (SELECT min(a.agent_id) FROM audit_events a WHERE a.request_id = g.request_id AND a.agent_id <> ''), '');

ALTER TABLE gateway_requests DROP CONSTRAINT gateway_requests_pkey;
ALTER TABLE gateway_requests ADD PRIMARY KEY (account_id, agent_id, idem_key);
