-- Every change made through the console API (agentgate console-api): who,
-- in which tenant, what, to which object, the state before and after, and the
-- request id. Written in the same transaction as the change, so a change
-- without its row cannot commit. Append-only, like the other audit tables.
CREATE TABLE console_audit (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id  text NOT NULL,
    at          timestamptz NOT NULL DEFAULT now(),
    actor_sub   text NOT NULL,
    actor_name  text NOT NULL DEFAULT '',
    tenant      text NOT NULL,
    action      text NOT NULL,
    target_type text NOT NULL,
    target_id   text NOT NULL,
    account_id  text NOT NULL,
    changed     boolean NOT NULL,
    before      jsonb NOT NULL,
    after       jsonb NOT NULL
);

CREATE INDEX console_audit_account_at ON console_audit (account_id, at);

CREATE FUNCTION console_audit_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'console_audit is append-only (% rejected)', TG_OP
        USING ERRCODE = 'restrict_violation';
END;
$$;

CREATE TRIGGER console_audit_no_update_delete
    BEFORE UPDATE OR DELETE ON console_audit
    FOR EACH ROW EXECUTE FUNCTION console_audit_append_only();

CREATE TRIGGER console_audit_no_truncate
    BEFORE TRUNCATE ON console_audit
    FOR EACH STATEMENT EXECUTE FUNCTION console_audit_append_only();
