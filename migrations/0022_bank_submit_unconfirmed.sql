-- An irrevocable method (real-time payments) whose request got no clear answer (a timeout, a 5xx,
-- a dropped connection) is not known to be unpaid. The payment stays held, marked unconfirmed,
-- until Gate has asked the bank what became of the request.
ALTER TABLE bank_payments ADD COLUMN submit_unconfirmed boolean NOT NULL DEFAULT false;
