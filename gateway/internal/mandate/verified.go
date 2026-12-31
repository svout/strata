package mandate

import (
	"slices"

	"github.com/google/uuid"
)

// VerifiedIntent and VerifiedCart are how a mandate leaves this package:
// Verifier.VerifyIntent and VerifyCart are the only exported way to obtain
// one with ok set (TestExportedAPI_OnlyVerifyParses), and they set it only
// once the mandate's signature has verified (ADR-130 amendment). A downstream check that
// takes one of these, rather than bytes, can rely on that.
//
// Three rules keep that guarantee from leaking (TestVerified_*):
//   - No exported fields. The parsed mandate sits in an unexported field and
//     is read through getters, so code elsewhere can neither assign to its
//     fields nor decode bytes into it with encoding/json (json can't see
//     unexported fields). Assigning a whole value, *p = VerifiedIntent{},
//     is still possible but harmless: it yields the zero value, with ok
//     unset, which consumers refuse.
//   - Value receivers. A getter works on a copy of the value, so a caller
//     holding one can't reach the original through it.
//   - A getter that returns a slice, map or pointer returns a copy. Otherwise
//     a caller could change the backing array and the held mandate would no
//     longer match the signed bytes. A copy of []Item is deep only while
//     Item holds value fields, so that is pinned too
//     (TestVerified_ReturnedTypesHoldOnlyValues).
//
// These are guarantees against ordinary Go code. Package unsafe, which can
// write any memory, is out of scope: no type-level guarantee survives it.
//
// Why not embed the unexported struct and let callers read v.Amount by field
// promotion: promotion through an unexported embedded type is not
// encapsulation. Promoted fields are assignable from any package, and
// json.Unmarshal into a verified value overwrites them while it still counts
// as verified. TestVerified_NoExportedFields and TestVerified_JSONCantWrite
// both go red on that design (ADR-130's consequence records the evidence).
//
// The zero value, VerifiedIntent{}, is still legal outside the package, since
// a struct with only unexported fields has a zero literal. It has ok unset
// (TestVerified_ZeroValueNotOK). The rule for consumers inside this package
// (the nonce check and the intent-cart subset check, SPEC-003 subtasks 3
// and 4) is that each refuses a value whose ok is unset, with its own test.
// Code outside the package can't read ok, so it is not meant to receive a
// bare Verified* at all: it gets the result of this package's checks, a type
// that exists only when they passed. That mechanism is SPEC-003 subtask 5's;
// until then these two types' visibility is provisional.
type VerifiedIntent struct {
	m  intent
	s  Signed
	ok bool
}

// VerifiedCart is VerifiedIntent for a cart mandate.
type VerifiedCart struct {
	m  cart
	s  Signed
	ok bool
}

// The getters, one per field of the parsed struct and named after it
// (TestVerified_GetterPerField). Signed is the one addition: which key signed
// the mandate and the digest of its payload, kept with the mandate so a caller
// doesn't have to keep the two paired itself.

func (v VerifiedIntent) V() int                    { return v.m.V }
func (v VerifiedIntent) Type() string              { return v.m.Type }
func (v VerifiedIntent) MandateID() uuid.UUID      { return v.m.MandateID }
func (v VerifiedIntent) PayerAccountID() uuid.UUID { return v.m.PayerAccountID }
func (v VerifiedIntent) AgentID() uuid.UUID        { return v.m.AgentID }
func (v VerifiedIntent) MaxAmount() int64          { return v.m.MaxAmount }
func (v VerifiedIntent) Currency() string          { return v.m.Currency }
func (v VerifiedIntent) Payees() []uuid.UUID       { return slices.Clone(v.m.Payees) }
func (v VerifiedIntent) IssuedAt() int64           { return v.m.IssuedAt }
func (v VerifiedIntent) ExpiresAt() int64          { return v.m.ExpiresAt }
func (v VerifiedIntent) Nonce() string             { return v.m.Nonce }
func (v VerifiedIntent) Signed() Signed            { return v.s }

func (v VerifiedCart) V() int                    { return v.m.V }
func (v VerifiedCart) Type() string              { return v.m.Type }
func (v VerifiedCart) MandateID() uuid.UUID      { return v.m.MandateID }
func (v VerifiedCart) IntentDigest() string      { return v.m.IntentDigest }
func (v VerifiedCart) AgentID() uuid.UUID        { return v.m.AgentID }
func (v VerifiedCart) PayeeAccountID() uuid.UUID { return v.m.PayeeAccountID }

// Items is a copy, and a deep one, because Item holds only value fields
// (TestVerified_ReturnedTypesHoldOnlyValues).
func (v VerifiedCart) Items() []Item    { return slices.Clone(v.m.Items) }
func (v VerifiedCart) Amount() int64    { return v.m.Amount }
func (v VerifiedCart) Currency() string { return v.m.Currency }
func (v VerifiedCart) IssuedAt() int64  { return v.m.IssuedAt }
func (v VerifiedCart) ExpiresAt() int64 { return v.m.ExpiresAt }
func (v VerifiedCart) Nonce() string    { return v.m.Nonce }
func (v VerifiedCart) Signed() Signed   { return v.s }
