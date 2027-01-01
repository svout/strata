-- The cart nonce store (SPEC-003 subtask 5b-i, ADR-131).
--
-- A cart nonce is claimed by inserting a row here inside the payment's own
-- SERIALIZABLE transaction (idem.NoncesIn(tx).Claim), so a refused or failed
-- payment rolls its claim back, and the guarantee sits in PostgreSQL with
-- every other one (ADR-118). It replaces 3b's Redis store. Package idem owns
-- the table (idem/store.go, ADR-117).
--
-- Columns:
--   nonce: the cart's nonce in its one canonical spelling, 16 bytes as
--     unpadded base64url (mandate.validNonce). COLLATE "C": an opaque token
--     compared only for equality, so a locale collation would make the index
--     larger and comparisons slower for nothing. The CHECK pins the whole
--     canonical form, not only the length: 21 characters of the base64url
--     alphabet, then one of A, Q, g, w, because 22 characters carry 132 bits
--     for 128 and the decoder (Strict) refuses non-zero unused bits. The
--     database is what the future sweep and any other reader rely on, so the
--     form is held here too (TestCartNonces_DatabaseConstraints, and
--     mandate's TestNonceForm_SchemaAgreesWithParser against validNonce).
--   agent_id: the agent the verified signing key belongs to
--     (mandate.Signed.AgentID), never a payload's agent_id (ADR-130 §5). No
--     foreign key: there is no agents table until SPEC-003 subtask 8.
--   claimed_at: when the claim was made, on the database's clock. It is for
--     the future sweep, which may delete a row only once its acceptance
--     window has closed (mandate.NonceRetention; ADR-131).
--
-- Unique on (agent, nonce), so agent B can't use up agent A's nonce, but the
-- key is ordered (nonce, agent_id): the same uniqueness, and the nonce is 128
-- random bits, so inserts spread across the index's leaf pages instead of
-- meeting on one (ADR-126's lesson, free here because the value is already
-- random; TestUpAppliesSchema pins the column order).
--
-- No sweep yet (Ivan, 2027-01-01): expired rows are harmless, because the
-- window check refuses their carts before any claim, and the trigger for
-- building it is in SPEC-003 under 5b.

-- +goose Up
CREATE TABLE cart_nonces (
    nonce      text COLLATE "C" NOT NULL
               CONSTRAINT cart_nonces_nonce_form CHECK (nonce ~ '^[A-Za-z0-9_-]{21}[AQgw]$'),
    agent_id   uuid NOT NULL,
    claimed_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT cart_nonces_pkey PRIMARY KEY (nonce, agent_id)
);

-- +goose Down
DROP TABLE cart_nonces;
