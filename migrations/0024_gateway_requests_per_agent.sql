-- The claim row of the model and x402 routes is keyed per agent (G6): a second agent in the
-- same account that reuses a key is a different request, and is never told the first one's id.
ALTER TABLE gateway_requests ADD COLUMN agent_id text NOT NULL DEFAULT '';

-- Rows already there belong to the agent that made the request; its audit row says which.
UPDATE gateway_requests g SET agent_id = a.agent_id
FROM (SELECT DISTINCT ON (request_id) request_id, agent_id FROM audit_events WHERE agent_id <> '' ORDER BY request_id, id) a
WHERE a.request_id = g.request_id;

ALTER TABLE gateway_requests ALTER COLUMN agent_id DROP DEFAULT;
ALTER TABLE gateway_requests DROP CONSTRAINT gateway_requests_pkey;
ALTER TABLE gateway_requests ADD PRIMARY KEY (account_id, agent_id, idem_key);
