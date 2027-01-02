package decision

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// All of this package's SQL (ADR-117). It touches the decisions table only
// (migration 00008). The record is append-only: the package exports no
// update or delete (TestDecision_ExportedAPI), and the table's triggers
// refuse them from any client, unless triggers are disabled (for example
// session_replication_role = replica; locking that down is P5's).
//
// The record holds what was decided, not what was seen (Ivan, 2027-01-02).
// A request that produced no decision leaves no row, deliberately: the
// nonce store failing during the claim is one (SPEC-003 5b-ii; ForMandate
// does not map it). Such a request leaves an access-log line with its
// status and request ID (httpx.requestLog), but nothing countable until the
// metrics export (SPEC-002 subtask 13). Until then an outage and a quiet
// period look alike in the numbers, so that subtask is what the argument
// that this absence is principled rests on, not a deferred extra.
//
// A different gap is not covered by this: a verified agent's unparseable
// payload is decided (mandate_malformed) yet leaves no row, because the
// verifier drops the signer on a parse error and there is no mandate id to
// record. That is a decision the record can't yet hold, open for SPEC-003
// 5c.

// Ref identifies a mandate that was judged: its id and the SHA-256 of its
// payload bytes (mandate.Signed.Digest). Never its content (SPEC-003 AC6).
type Ref struct {
	MandateID uuid.UUID
	Digest    [sha256.Size]byte
}

// Record is one decision.
//
// Which transaction it goes in is the caller's rule, not this package's
// (Ivan, 2026-12-31): an acceptance is to be inserted in the payment's own
// transaction (5d), and a refusal may be inserted in a transaction of its
// own.
// Losing a refusal's record to a crash is a monitoring gap, since nothing
// happened; committing an acceptance apart from its payment could leave a
// record of an approval for a payment that never existed. The payment_id
// foreign key and decisions_payment_iff_accepted make that last case fail
// in the database.
type Record struct {
	// SignerAgentID is the agent the verified signing key belongs to
	// (mandate.Signed.AgentID), not a payload's agent_id field: the signing
	// key is the authority and the body's agent_id only defence in depth
	// (ADR-130 decision 4(i)). Named for its source so that
	// `SignerAgentID: body.AgentID` reads as wrong at the call site. 5c/5d
	// decide whether the record takes the verified type instead, as ADR-130's
	// 2026-12-30 amendment asks. Required: a request is recorded only once it is
	// attributable (decision 3, Ivan, 2026-12-31). A request whose signature
	// did not verify is logged and counted, not inserted.
	SignerAgentID uuid.UUID
	Outcome       Outcome
	Code          Code
	// PaymentID is set exactly when Outcome is Accepted.
	PaymentID uuid.UUID
	// Intent and Cart are nil for a mandate that was not verified.
	Intent *Ref
	Cart   *Ref
	// MandateTime is the time spent verifying the mandates, stored in whole
	// microseconds.
	MandateTime time.Duration
}

// ErrInvalidRecord means Insert refused a Record before reaching the
// database: no agent, an outcome or code outside the closed sets, a payment
// id or code that doesn't match the outcome, a Ref with no mandate id, or a
// negative duration. A programming
// error in the caller. Its text is fixed.
var ErrInvalidRecord = errors.New("decision: invalid record")

// Insert appends r and returns the new row's id.
//
// Database errors are wrapped with %w, never replaced by a sentinel: Insert
// runs inside the caller's transaction, often store.Serializable's, which
// must see a serialization failure (40001) to retry it. Collapsing it into
// one error would turn a retryable race into a failed request (Ivan,
// 2026-12-31: an error a caller must act on differently is not collapsed
// into a sentinel). payments/store.go wraps its statements' errors the same
// way.
func Insert(ctx context.Context, tx pgx.Tx, r Record) (uuid.UUID, error) {
	if err := r.validate(); err != nil {
		return uuid.Nil, err
	}
	intentID, intentDigest := refArgs(r.Intent)
	cartID, cartDigest := refArgs(r.Cart)

	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		INSERT INTO decisions (agent_id, outcome, code, payment_id,
			intent_mandate_id, intent_digest, cart_mandate_id, cart_digest, mandate_us)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id`,
		r.SignerAgentID, string(r.Outcome), string(r.Code), nullUUID(r.PaymentID),
		intentID, intentDigest, cartID, cartDigest, r.MandateTime.Microseconds(),
	).Scan(&id)
	if err != nil {
		return uuid.Nil, fmt.Errorf("decision: insert: %w", err)
	}
	return id, nil
}

// validate checks in Go what the table's constraints also check, so a bad
// Record fails with ErrInvalidRecord rather than an opaque constraint
// violation. Code membership in the closed set is checked only here: the
// database checks the format (00008's comment says why).
func (r Record) validate() error {
	switch {
	case r.SignerAgentID == uuid.Nil,
		!r.Outcome.Valid(),
		!r.Code.Valid(),
		(r.Outcome == Accepted) != (r.PaymentID != uuid.Nil),
		(r.Outcome == Accepted) != (r.Code == CodeAccepted),
		r.MandateTime < 0,
		r.Intent != nil && r.Intent.MandateID == uuid.Nil,
		r.Cart != nil && r.Cart.MandateID == uuid.Nil:
		return ErrInvalidRecord
	}
	return nil
}

// refArgs gives a Ref's two columns, both NULL for a nil Ref
// (decisions_*_ref_whole).
func refArgs(ref *Ref) (any, any) {
	if ref == nil {
		return nil, nil
	}
	return ref.MandateID, ref.Digest[:]
}

func nullUUID(u uuid.UUID) any {
	if u == uuid.Nil {
		return nil
	}
	return u
}
