-- P5: a real zero, monthly and per-payment limits, asset allowlists, and
-- account-level policy. One transaction (the runner applies each file in one).

-- 1. A real zero. Until now a limit of 0 (or below) meant "no limit". From
-- here on an absent limit means "no limit" and a stored 0 means "nothing may
-- be spent". Every limit that meant "no limit" is removed, so no agent's
-- behaviour changes.
UPDATE agents SET scope = scope - 'daily_budget_nanos'
WHERE scope ? 'daily_budget_nanos'
  AND (jsonb_typeof(scope->'daily_budget_nanos') <> 'number' OR (scope->>'daily_budget_nanos')::numeric <= 0);
UPDATE agents SET scope = scope - 'task_budget_nanos'
WHERE scope ? 'task_budget_nanos'
  AND (jsonb_typeof(scope->'task_budget_nanos') <> 'number' OR (scope->>'task_budget_nanos')::numeric <= 0);
UPDATE agents SET scope = scope - 'velocity_per_minute_nanos'
WHERE scope ? 'velocity_per_minute_nanos'
  AND (jsonb_typeof(scope->'velocity_per_minute_nanos') <> 'number' OR (scope->>'velocity_per_minute_nanos')::numeric <= 0);
UPDATE agents SET scope = scope - 'approval_threshold_nanos'
WHERE scope ? 'approval_threshold_nanos'
  AND (jsonb_typeof(scope->'approval_threshold_nanos') <> 'number' OR (scope->>'approval_threshold_nanos')::numeric <= 0);

-- Every scope is now in the new format: mark it (policy.ScopeSchema). A scope
-- written later without the mark comes from an old binary still running
-- during the deploy; the new reader then treats its 0 limits as "no limit".
UPDATE agents SET scope = scope || '{"schema": 17}'::jsonb;

-- 2. Account-level policy: the policy.AccountPolicy JSON. No row: no account
-- policy. An agent's effective limit is the stricter of its own and this.
CREATE TABLE account_policies (
    account_id text PRIMARY KEY REFERENCES accounts (id),
    policy     jsonb NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- 3. Monthly windows. window_key gains 'month:YYYY-MM' (UTC calendar month)
-- beside 'day:YYYY-MM-DD' and 'task:<id>'. Each charge records its month and
-- its account, so settling or releasing it corrects every window it counted in.
ALTER TABLE budget_charges ADD COLUMN month_key text NOT NULL DEFAULT '';
ALTER TABLE budget_charges ADD COLUMN account_id text NOT NULL DEFAULT '';
UPDATE budget_charges SET month_key = 'month:' || substr(day_key, 5, 7);
UPDATE budget_charges c SET account_id = a.account_id FROM agents a WHERE a.id = c.agent_id;
ALTER TABLE budget_charges ALTER COLUMN month_key DROP DEFAULT;
ALTER TABLE budget_charges ALTER COLUMN account_id DROP DEFAULT;

-- This month so far, from the day windows (what the daily budget counted).
INSERT INTO budget_windows (agent_id, window_key, spent_nanos)
SELECT agent_id, 'month:' || substr(window_key, 5, 7), sum(spent_nanos)
FROM budget_windows WHERE window_key LIKE 'day:%'
GROUP BY agent_id, substr(window_key, 5, 7);

-- 4. Account windows: the account's daily and monthly budgets count every
-- agent of the account together. Same conditional upsert as budget_windows.
CREATE TABLE account_budget_windows (
    account_id  text NOT NULL REFERENCES accounts (id),
    window_key  text NOT NULL,
    spent_nanos bigint NOT NULL DEFAULT 0 CHECK (spent_nanos >= 0),
    PRIMARY KEY (account_id, window_key)
);
INSERT INTO account_budget_windows (account_id, window_key, spent_nanos)
SELECT a.account_id, w.window_key, sum(w.spent_nanos)
FROM budget_windows w JOIN agents a ON a.id = w.agent_id
WHERE w.window_key LIKE 'day:%' OR w.window_key LIKE 'month:%'
GROUP BY a.account_id, w.window_key;
