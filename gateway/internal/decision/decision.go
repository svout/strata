// Package decision owns the decision record and the closed set of reason
// codes (SPEC-003 subtask 5a).
//
// A decision is the gateway's answer to one payment request from an
// identified agent: accepted, refused, unavailable (fail-closed: we could not
// find out) or error (our own bug). Every decision carries a reason code
// (root CLAUDE.md), and the codes are a contract (SPEC-003 Design notes):
// they are defined once, in this file. Adding a code is additive; renaming
// or removing one is a breaking change for every agent platform that
// branches on it.
//
// The record is append-only (store.go, migration 00008). The package's only
// write is Insert.
package decision

import (
	"errors"
	"slices"

	"github.com/svout/strata/gateway/internal/mandate"
)

// Outcome is what happened to the payment request. Every outcome except
// Accepted is a record that references no payment (the database pins that);
// the rule 5d's wiring must follow is that none was created.
type Outcome string

const (
	// Accepted: every check passed. Its record references the payment and is
	// to be inserted in that payment's transaction (the rule for 5d).
	Accepted Outcome = "accepted"
	// Refused: a check said no. The agent can act on the code.
	Refused Outcome = "refused"
	// Unavailable: a check could not complete (a store did not answer), so
	// the payment is refused without knowing whether it was authorised
	// (fail closed, SPEC-003 AC5). Kept apart from Refused so that "we could
	// not find out" is never reported as "you were not authorised".
	Unavailable Outcome = "unavailable"
	// Error: the gateway's own code went wrong (for example an unverified
	// value reached a check). A programming error, not a client fault, so
	// the edge is to answer 500 (the rule for 5d).
	Error Outcome = "error"
)

// outcomes is every Outcome. Migration 00008 spells the same list in its
// CHECK; TestInsert_EveryCodeAndOutcome inserts each one, so the two can't drift
// without a test failing.
var outcomes = []Outcome{Accepted, Refused, Unavailable, Error}

// Code is a reason code: the `code` member of a refusal's problem+json and
// the code column of its record.
//
// Rules for the closed set (Ivan, 2026-12-31):
//
//   - Lower snake case. The gateway's problem codes are canonical (httpx:
//     "internal_error", "try_again_later"); the console prototype's upper
//     case (SPLIT_PURCHASE) is what changes at P7, never the API.
//   - The prefix says whose fault it is, and nothing else. A prefixed code
//     (mandate_, cart_) is about what the caller sent; an unprefixed one
//     (nonce_store_unavailable, internal_error) is about us. Every Refused
//     code is prefixed and every Unavailable or Error code is not
//     (TestCodes_PrefixMeansFault).
//   - Whether to retry is a separate, explicit property of each code (retry,
//     below), not inferred from the prefix. Fault and retryability are
//     different axes: mandate_not_yet_valid is the caller's, yet the same
//     bytes pass a moment later once clock skew is absorbed. 5d publishes
//     each code's value in the OpenAPI document so clients don't infer it.
//   - The database checks only a code's format, not its membership, so a row
//     written by an older binary can hold a code this set no longer has.
//     Consumers of the record (P5's audit export, the console) must tolerate
//     an unknown code rather than fail on it.
type Code string

// retry says whether a request refused with a code may succeed if sent
// again. Unexported until 5d's OpenAPI work gives it a caller.
type retry string

const (
	// retryImmediate: ours and transient; send the same request again.
	retryImmediate retry = "immediate"
	// retryDeferred: the same bytes may pass later with no change: once the
	// clock reaches issued_at (mandate_not_yet_valid), or once the key is
	// registered (mandate_unknown_key, from SPEC-003 subtask 8).
	retryDeferred retry = "deferred"
	// retryNever: the request must change. mandate_expired and
	// mandate_replayed included: time only makes an expired mandate more
	// expired, and a used nonce stays used.
	retryNever retry = "never"
)

// The closed set. The mandate codes name the check that failed, and the
// chain codes name the field (SPEC-003 AC1).
const (
	CodeAccepted Code = "accepted"

	// Reading the mandate: the envelope or a verified payload is not a valid
	// mandate. Distinct from the signature codes below (SPEC-003 AC3).
	CodeMandateTooLarge           Code = "mandate_too_large"
	CodeMandateTooDeep            Code = "mandate_too_deep"
	CodeMandateMalformed          Code = "mandate_malformed"
	CodeMandateUnsupportedVersion Code = "mandate_unsupported_version"
	CodeMandateWrongType          Code = "mandate_wrong_type"
	CodeMandateTooManyItems       Code = "mandate_too_many_items"
	CodeMandateDescriptionTooLong Code = "mandate_description_too_long"
	// CodeMandateFieldInvalid is the one catch-all: a schema field failed
	// validation (about 15 fields can, parse.go). Its problem detail must
	// name the field, from mandate.FieldError (SPEC-003 5d; AC1's point is
	// that a code names what failed).
	CodeMandateFieldInvalid Code = "mandate_field_invalid"

	// Signature: the mandate could be read, but its signature did not
	// establish authority. Deliberately two codes, unlike a login form that
	// says "wrong user or password" for both, which hides which usernames
	// exist. A kid is not private: the agent knows its own, and an attacker
	// learns only whether a kid is registered (assumed: a kid is an
	// identifier, not a credential). Telling them apart helps when
	// debugging a key rollout, so the no-collapsing rule applies here too.
	CodeMandateBadSignature Code = "mandate_bad_signature"
	CodeMandateUnknownKey   Code = "mandate_unknown_key"

	// Freshness and replay.
	CodeMandateLifetimeTooLong Code = "mandate_lifetime_too_long"
	CodeMandateNotYetValid     Code = "mandate_not_yet_valid"
	CodeMandateExpired         Code = "mandate_expired"
	CodeMandateReplayed        Code = "mandate_replayed"
	// CodeNonceStoreUnavailable is the Unavailable outcome's code. Provisional:
	// once 5b claims the nonce inside the payment's transaction, a store that
	// can't answer is the database not answering, and 5b decides whether this
	// code, and the Unavailable outcome, still exist. Removing them before
	// the contract is published is free; afterwards it is a breaking change.
	CodeNonceStoreUnavailable Code = "nonce_store_unavailable"

	// Chain: both mandates verified, but the cart is not within its intent.
	// Each names the cart field that failed. cart_agent_id_not_signer is the
	// declared agent_id disagreeing with the verified signing key: the body
	// field carries no authority, and the name says so.
	CodeCartIntentDigestMismatch Code = "cart_intent_digest_mismatch"
	CodeCartSignerNotIntentAgent Code = "cart_signer_not_intent_agent"
	CodeCartAgentIDNotSigner     Code = "cart_agent_id_not_signer"
	CodeCartCurrencyMismatch     Code = "cart_currency_mismatch"
	CodeCartAmountExceedsMax     Code = "cart_amount_exceeds_max"
	CodeCartPayeeNotAllowed      Code = "cart_payee_not_allowed"
	CodeCartOutlivesIntent       Code = "cart_outlives_intent"

	// CodeInternalError is the Error outcome's code: the same string as the
	// code in httpx's internal-error problem body (router.go), so to an
	// agent a 500 has one code.
	CodeInternalError Code = "internal_error"
)

// mandateRule maps one mandate error to its decision and says whether a
// request refused with its code may pass if sent again.
type mandateRule struct {
	err     error
	outcome Outcome
	code    Code
	retry   retry
}

// mandateRules has one row per exported mandate error. TestForMandate_
// EverySentinel parses package mandate and fails if an exported Err* has no
// row, so a new mandate error can't silently fall through to "unknown".
var mandateRules = []mandateRule{
	{mandate.ErrTooLarge, Refused, CodeMandateTooLarge, retryNever},
	{mandate.ErrTooDeep, Refused, CodeMandateTooDeep, retryNever},
	{mandate.ErrMalformed, Refused, CodeMandateMalformed, retryNever},
	{mandate.ErrUnsupportedVersion, Refused, CodeMandateUnsupportedVersion, retryNever},
	{mandate.ErrWrongType, Refused, CodeMandateWrongType, retryNever},
	{mandate.ErrTooManyItems, Refused, CodeMandateTooManyItems, retryNever},
	{mandate.ErrDescriptionTooLong, Refused, CodeMandateDescriptionTooLong, retryNever},
	{mandate.ErrInvalidField, Refused, CodeMandateFieldInvalid, retryNever},

	{mandate.ErrBadSignature, Refused, CodeMandateBadSignature, retryNever},
	{mandate.ErrUnknownKey, Refused, CodeMandateUnknownKey, retryDeferred},

	// Our bug, not the agent's (Ivan, 2026-12-31).
	{mandate.ErrNotVerified, Error, CodeInternalError, retryImmediate},

	{mandate.ErrLifetimeTooLong, Refused, CodeMandateLifetimeTooLong, retryNever},
	{mandate.ErrNotYetValid, Refused, CodeMandateNotYetValid, retryDeferred},
	{mandate.ErrExpired, Refused, CodeMandateExpired, retryNever},
	{mandate.ErrReplayed, Refused, CodeMandateReplayed, retryNever},
	{mandate.ErrNonceStoreUnavailable, Unavailable, CodeNonceStoreUnavailable, retryImmediate},

	{mandate.ErrIntentDigestMismatch, Refused, CodeCartIntentDigestMismatch, retryNever},
	{mandate.ErrAgentNotAuthorised, Refused, CodeCartSignerNotIntentAgent, retryNever},
	{mandate.ErrCartAgentMismatch, Refused, CodeCartAgentIDNotSigner, retryNever},
	{mandate.ErrCurrencyMismatch, Refused, CodeCartCurrencyMismatch, retryNever},
	{mandate.ErrAmountExceedsMax, Refused, CodeCartAmountExceedsMax, retryNever},
	{mandate.ErrPayeeNotAllowed, Refused, CodeCartPayeeNotAllowed, retryNever},
	{mandate.ErrCartOutlivesIntent, Refused, CodeCartOutlivesIntent, retryNever},
}

// codes is the closed set: CodeAccepted plus every code a rule can give.
// Built from mandateRules rather than listed again, so a code exists exactly
// when something produces it.
var codes = func() []Code {
	set := []Code{CodeAccepted}
	for _, r := range mandateRules {
		if !slices.Contains(set, r.code) {
			set = append(set, r.code)
		}
	}
	return set
}()

// retryOf gives c's retry property, and false for a code with none:
// CodeAccepted (nothing to retry) or a code outside the set.
func retryOf(c Code) (retry, bool) {
	for _, r := range mandateRules {
		if r.code == c {
			return r.retry, true
		}
	}
	return "", false
}

// Codes returns the closed set of reason codes (a copy). For the OpenAPI
// file's enum and for tests.
func Codes() []Code { return slices.Clone(codes) }

// Valid reports whether c is in the closed set.
func (c Code) Valid() bool { return slices.Contains(codes, c) }

// Valid reports whether o is one of the four outcomes.
func (o Outcome) Valid() bool { return slices.Contains(outcomes, o) }

// ForMandate maps an error from package mandate to its outcome and reason
// code. ok is false for any other error, including a context error (the
// client went away or the request deadline passed): that is not a judgement
// about the mandate, and the caller decides what it means (SPEC-003 5d).
//
// Matching is errors.Is, so a wrapped sentinel (a FieldError wrapping
// ErrInvalidField) maps like the bare one. No mandate sentinel wraps
// another, so the rules' order does not matter; TestForMandate_RulesDisjoint
// pins that.
func ForMandate(err error) (outcome Outcome, code Code, ok bool) {
	if err == nil {
		return "", "", false
	}
	for _, r := range mandateRules {
		if errors.Is(err, r.err) {
			return r.outcome, r.code, true
		}
	}
	return "", "", false
}
