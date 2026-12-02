-- ACH and wire requests now carry the payment's tag (ag-<payment id>) in the external memo, as RTP's do.
-- A payment that was already waiting for its request to be filed, before the tag existed, may have had its
-- request sent with no tag and no mark. It cannot be looked up by tag, so Gate never resends it and never
-- adopts a look-alike for it: it is marked untagged and unconfirmed, held with an alarm, and a person ends it
-- with `agentgate bank resolve`.
ALTER TABLE bank_payments ADD COLUMN untagged boolean NOT NULL DEFAULT false;

UPDATE bank_payments
   SET untagged = true, submit_unconfirmed = true, unconfirmed_at = now()
 WHERE method <> 'rtp' AND state = 'awaiting_bank_approval' AND mercury_request_id = '';
