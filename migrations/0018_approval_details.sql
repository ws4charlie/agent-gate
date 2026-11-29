-- U4a: what the console's approvals page shows about a waiting request. The
-- network and asset of a payment (CAIP-2 and CAIP-19; '' for a model or tool
-- call, and the asset '' on the bank rail), the reason the engine gave, and the
-- approval threshold that was hit (NULL for rows queued before this column).
ALTER TABLE approvals ADD COLUMN network text NOT NULL DEFAULT '';
ALTER TABLE approvals ADD COLUMN asset text NOT NULL DEFAULT '';
ALTER TABLE approvals ADD COLUMN reason text NOT NULL DEFAULT '';
ALTER TABLE approvals ADD COLUMN threshold_nanos bigint;

-- The console lists one tenant's approvals by status, newest first.
CREATE INDEX approvals_account_created ON approvals (account_id, created_at DESC, id DESC);
