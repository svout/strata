package mandate

import (
	"errors"

	"github.com/google/uuid"
)

// Version is the internal mandate format's version, the "v" member. Unknown
// members are rejected, so adding any field is a new version (SPEC-003 1).
const Version = 1

// Mandate types, the "type" member. This is the gateway's own vocabulary; see
// the package doc for how it relates to AP2's.
const (
	TypeIntent = "intent"
	TypeCart   = "cart"
)

// Limits on a mandate payload. They form one envelope, and which one binds
// first depends on the input (see the package doc and TestLimits_Envelope).
const (
	// MaxPayloadBytes caps the payload bytes, checked before anything else.
	MaxPayloadBytes = 16 << 10
	// MaxItems caps a cart's items.
	MaxItems = 100
	// MaxDepth caps nesting: a cart's item objects are at depth 3 (top-level
	// object, items array, item), so 4 leaves one level of slack and nothing
	// valid comes near it. Deeper nesting is refused by the token scan,
	// before any decode into a struct.
	MaxDepth = 4
	// MaxDescriptionBytes caps one item's description, in UTF-8 bytes.
	MaxDescriptionBytes = 256
)

// Parse errors. Their text is fixed: a parse error never quotes the input,
// because a mandate's content (merchant names, item descriptions) must not
// reach the logs (SPEC-003 AC6), and an error's text is logged verbatim.
var (
	ErrTooLarge           = errors.New("mandate: payload too large")
	ErrTooDeep            = errors.New("mandate: payload nested too deeply")
	ErrMalformed          = errors.New("mandate: malformed payload")
	ErrUnsupportedVersion = errors.New("mandate: unsupported version")
	ErrWrongType          = errors.New("mandate: wrong mandate type")
	ErrTooManyItems       = errors.New("mandate: too many items")
	ErrDescriptionTooLong = errors.New("mandate: item description too long")
	// ErrInvalidField is wrapped by a FieldError naming the member.
	ErrInvalidField = errors.New("mandate: invalid field")
)

// Verification errors: the JWS's shape and header could be read, but its
// signature did not establish authority. The payload was not examined: it
// is decoded only after the signature verifies (TestVerify_BeforeParse), so
// these errors say nothing about whether it would have parsed. They are kept
// apart from the parse errors above, so "we could not read it"
// is never reported as "it was not authorised", or the other way round
// (SPEC-003 AC3; TestVerify_MalformedAndUnauthorisedDistinct). Mapping them
// to reason codes is SPEC-003 subtask 5.
var (
	// ErrBadSignature: the signature is absent, does not decode, is the
	// wrong length, or does not verify under the key the header names.
	ErrBadSignature = errors.New("mandate: signature not valid")
	// ErrUnknownKey: the header's kid names no key this verifier holds.
	ErrUnknownKey = errors.New("mandate: unknown signing key")
)

// Freshness errors (fresh.go): the mandate verified, but it is not usable
// now. Like the errors above their text is fixed.
//
// ErrReplayed is an authorisation refusal (this cart was already used). A
// nonce store that can't answer is kept apart from it: reporting one as the
// other is what SPEC-003 AC5 forbids. Since SPEC-003 5b-i that failure is
// the store's error passed through (checkCart's claimError), because the
// store is the payment's own database transaction (ADR-131). Both refuse the
// payment: the check fails closed, because a nonce that can't be claimed is
// a replay that can't be ruled out.
var (
	// ErrNotVerified: the value did not come from a successful VerifyIntent
	// or VerifyCart (its ok flag is unset, e.g. the zero value).
	ErrNotVerified = errors.New("mandate: not verified")
	// ErrLifetimeTooLong: expires_at - issued_at exceeds the type's maximum.
	ErrLifetimeTooLong = errors.New("mandate: lifetime too long")
	// ErrNotYetValid: issued_at is later than now plus ClockSkew.
	ErrNotYetValid = errors.New("mandate: not yet valid")
	// ErrExpired: expires_at is earlier than now minus ClockSkew.
	ErrExpired = errors.New("mandate: expired")
	// ErrReplayed: this agent's cart nonce has already been claimed.
	ErrReplayed = errors.New("mandate: nonce already used")
	// ErrNonceStoreUnavailable: the nonce store did not answer, so whether
	// the nonce was used is unknown. Returned by nothing since SPEC-003 5b-i
	// (checkCart passes the store's error through); removed with its reason
	// code at 5b-ii (Ivan, 2027-01-01).
	ErrNonceStoreUnavailable = errors.New("mandate: nonce store unavailable")
)

// Chain errors (chain.go): both mandates verified, but the cart may not be
// executed under this intent (SPEC-003 AC1). Each names the field that
// failed and never its value. checkChain's comment explains why these are
// sentinels and not a type that carries the value.
var (
	// ErrIntentDigestMismatch: the cart's intent_digest is not this intent's
	// payload digest, so the cart did not commit to this intent.
	ErrIntentDigestMismatch = errors.New("mandate: intent_digest does not match the intent")
	// ErrAgentNotAuthorised: the cart's signing key belongs to an agent other
	// than the intent's agent_id.
	ErrAgentNotAuthorised = errors.New("mandate: cart signer is not the intent's agent_id")
	// ErrCartAgentMismatch: the cart's agent_id is not the agent that owns
	// its signing key.
	ErrCartAgentMismatch = errors.New("mandate: cart agent_id does not match its signer")
	// ErrCurrencyMismatch: the cart's currency differs from the intent's.
	ErrCurrencyMismatch = errors.New("mandate: cart currency does not match the intent")
	// ErrAmountExceedsMax: the cart's amount is above the intent's max_amount.
	ErrAmountExceedsMax = errors.New("mandate: cart amount exceeds max_amount")
	// ErrPayeeNotAllowed: the cart's payee_account_id is not in the intent's
	// payees.
	ErrPayeeNotAllowed = errors.New("mandate: cart payee_account_id not in payees")
	// ErrCartOutlivesIntent: the cart's expires_at is later than the
	// intent's.
	ErrCartOutlivesIntent = errors.New("mandate: cart expires_at is after the intent's")
)

// FieldError reports which member failed validation. Field is a member name
// from this package's own schema, never taken from the input.
type FieldError struct{ Field string }

func (e *FieldError) Error() string { return "mandate: invalid field " + e.Field }
func (e *FieldError) Unwrap() error { return ErrInvalidField }

// intent is what a payer authorises an agent to do: spend up to MaxAmount in
// Currency, paying only the accounts in Payees, between IssuedAt and
// ExpiresAt (Unix seconds). It is unexported so that only this package can
// fill one; code elsewhere reads it through VerifiedIntent (verified.go).
//
// Payees is the slice's deliberate simplification: a real mandate scopes by
// merchant class or category rather than enumerating accounts, which SPEC-003
// subtasks 10 and 11 add.
type intent struct {
	V              int         `json:"v"`
	Type           string      `json:"type"`
	MandateID      uuid.UUID   `json:"mandate_id"`
	PayerAccountID uuid.UUID   `json:"payer_account_id"`
	AgentID        uuid.UUID   `json:"agent_id"`
	MaxAmount      int64       `json:"max_amount"` // minor units
	Currency       string      `json:"currency"`   // ISO 4217
	Payees         []uuid.UUID `json:"payees"`
	IssuedAt       int64       `json:"issued_at"`
	ExpiresAt      int64       `json:"expires_at"`
	Nonce          string      `json:"nonce"` // 16 random bytes, base64url
}

// cart is one purchase an agent makes under an intent, read elsewhere
// through VerifiedCart. IntentDigest is the
// SHA-256, in lowercase hex, of the intent's payload bytes as received, so a
// cart is committed to one exact signed intent (ADR-130). Amount must equal
// the sum of the items.
type cart struct {
	V              int       `json:"v"`
	Type           string    `json:"type"`
	MandateID      uuid.UUID `json:"mandate_id"`
	IntentDigest   string    `json:"intent_digest"`
	AgentID        uuid.UUID `json:"agent_id"`
	PayeeAccountID uuid.UUID `json:"payee_account_id"`
	Items          []Item    `json:"items"`
	Amount         int64     `json:"amount"`   // minor units
	Currency       string    `json:"currency"` // ISO 4217
	IssuedAt       int64     `json:"issued_at"`
	ExpiresAt      int64     `json:"expires_at"`
	Nonce          string    `json:"nonce"`
}

// Item is one line of a cart.
type Item struct {
	Description string `json:"description"`
	Quantity    int64  `json:"quantity"`
	UnitAmount  int64  `json:"unit_amount"` // minor units
}
