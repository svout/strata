-- The decision record (SPEC-003 subtask 5a).
--
-- One row per authorisation decision about a payment by an identified agent.
-- Package decision owns it (decision/store.go, ADR-117). It exports no
-- update or delete (TestDecision_ExportedAPI), and the triggers below refuse
-- them from any client (TestInsert_AppendOnly) unless triggers are disabled,
-- e.g. session_replication_role = replica; locking that down is P5's.
--
-- What gets a row (Ivan, 2026-12-31, SPEC-003 5a decision 3): a request is
-- recorded only once it is attributable to an agent, which happens when its
-- signature verifies (kid -> key -> agent). A malformed envelope or a forged
-- signature gets a log line and a counter, not a row: no payment was in play,
-- and recording it would let unauthenticated traffic fill an audit table on
-- an endpoint with no rate limiter. Hence agent_id NOT NULL.
--
-- The rule is enforced by requiring an agent (here and in decision.Insert),
-- not by which check failed, so it holds whatever order the checks run in.
-- What is reachable today: a payload that verifies but doesn't parse makes
-- VerifyIntent/VerifyCart return the zero value, losing the agent and the
-- digest, and an unparsed payload has no mandate id for the paired id and
-- digest columns. So that case gets no row. It is a known gap, a signed
-- agent leaving no audit trace, recorded in SPEC-003 as a question for 5c.
--
-- Append-only from day one (spec open question 5), so P5 can add its hash
-- chain over rows that were never mutable. There is deliberately no prev_hash
-- or seq column: P5 adds them in its own migration. The table grows without
-- bound; archival and retention are P5's problem, not an oversight here.
--
-- Columns:
--   agent_id: the agent the verified signing key belongs to (mandate.Signed;
--     decision.Record.SignerAgentID), not a payload's agent_id.
--     No foreign key: there is no agents table until SPEC-003 subtask 8.
--   outcome / code: the decision and its reason code. The closed set of codes
--     is defined once, in decision.go; the CHECK here is only their format,
--     so the set is not spelled twice. The trade: a row written by an older
--     binary can hold a code the current set has retired, so every consumer
--     must tolerate an unknown code. TestInsert_EveryCodeAndOutcome inserts
--     every code, so a code that breaks the format fails there.
--   payment_id: set exactly when the outcome is 'accepted'. An acceptance is
--     to be written inside the payment's own transaction (5d's rule), and the
--     foreign key makes
--     "an approval for a payment that never existed" unrepresentable.
--     ON DELETE RESTRICT, stated rather than defaulted: deleting a payment
--     that has a decision fails as a foreign key violation. CASCADE would
--     try to delete the audit record (and the trigger would block it with a
--     confusing error); the FK says what is meant. A refusal has no payment
--     and may be written in its own transaction ("refusals may be recorded
--     separately; acceptances never may").
--   intent_* / cart_*: which mandates were judged, by id and by the SHA-256
--     of their payload bytes (mandate.Signed.Digest). Null when that mandate
--     was not verified; an id and its digest are present together or not at
--     all. Never the mandate's content (SPEC-003 AC6, ADR-110).
--   mandate_us: time spent in mandate verification, in microseconds, for the
--     3 ms budget.

-- +goose Up
CREATE TABLE decisions (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    created_at        timestamptz NOT NULL DEFAULT now(),
    agent_id          uuid        NOT NULL,
    outcome           text        NOT NULL CHECK (outcome IN ('accepted', 'refused', 'unavailable', 'error')),
    code              text        NOT NULL CHECK (code ~ '^[a-z][a-z0-9_]{0,63}$'),
    payment_id        uuid        NULL REFERENCES payments (id) ON DELETE RESTRICT,
    intent_mandate_id uuid        NULL,
    intent_digest     bytea       NULL CHECK (octet_length(intent_digest) = 32),
    cart_mandate_id   uuid        NULL,
    cart_digest       bytea       NULL CHECK (octet_length(cart_digest) = 32),
    mandate_us        bigint      NOT NULL CHECK (mandate_us >= 0),
    CONSTRAINT decisions_payment_iff_accepted CHECK ((outcome = 'accepted') = (payment_id IS NOT NULL)),
    CONSTRAINT decisions_intent_ref_whole CHECK ((intent_mandate_id IS NULL) = (intent_digest IS NULL)),
    CONSTRAINT decisions_cart_ref_whole CHECK ((cart_mandate_id IS NULL) = (cart_digest IS NULL))
);

-- Append-only, enforced by the database and not only by the package: a raw
-- UPDATE, DELETE or TRUNCATE fails. Row triggers cannot see TRUNCATE, so it
-- has its own statement trigger. A table owner can still DISABLE TRIGGER or
-- DROP TABLE; stopping that is privilege separation, which is P5's job.
-- No test fixture truncates tables (testutil drops each test's database), so
-- refusing TRUNCATE breaks nothing.
-- +goose StatementBegin
CREATE FUNCTION decisions_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'decisions is append-only: % refused', TG_OP;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER decisions_no_update_delete
    BEFORE UPDATE OR DELETE ON decisions
    FOR EACH ROW EXECUTE FUNCTION decisions_append_only();

CREATE TRIGGER decisions_no_truncate
    BEFORE TRUNCATE ON decisions
    FOR EACH STATEMENT EXECUTE FUNCTION decisions_append_only();

-- +goose Down
-- Down destroys the record. It exists for development and the migration
-- tests, like every Down here; never run it against data that matters.
DROP TABLE decisions;
DROP FUNCTION decisions_append_only();
