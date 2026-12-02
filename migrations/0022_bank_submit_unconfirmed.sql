-- An irrevocable method (real-time payments) whose request got no clear answer (a timeout, a 5xx,
-- a dropped connection, a crash) is not known to be unpaid. The payment stays held and marked
-- unconfirmed until Gate has asked the bank what became of the request. The mark is written before
-- the request is sent, so a crash cannot lose it.
ALTER TABLE bank_payments
    ADD COLUMN submit_unconfirmed  boolean     NOT NULL DEFAULT false,
    ADD COLUMN unconfirmed_at      timestamptz,
    -- one sender at a time: the request handler and the poller both file requests
    ADD COLUMN submit_lease_until  timestamptz,
    -- an alarm is a flag for a person: what is wrong, and when it was raised
    ADD COLUMN alarm               text        NOT NULL DEFAULT '',
    ADD COLUMN alarm_at            timestamptz;

-- Two payments can never own the same bank request.
CREATE UNIQUE INDEX bank_payments_request_once ON bank_payments (bank_env, mercury_request_id) WHERE mercury_request_id <> '';
