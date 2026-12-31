package mandate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"math"

	"github.com/google/uuid"
)

// strict are the options every mandate is decoded with. encoding/json/v2
// already rejects duplicate member names, invalid UTF-8 and trailing data by
// default (TestJSONv2_* pin each property relied on). These add: unknown
// members rejected; case-sensitive names, which is v2's default, set
// explicitly so a changed default can't loosen it; and IDs in one spelling
// only.
var strict = json.JoinOptions(json.RejectUnknownMembers(true), caseSensitive, json.WithUnmarshalers(json.UnmarshalFunc(unmarshalID)))

// caseSensitive is also used alone, to read the version and type before the
// strict decode, so "V" or "TYPE" can't stand in for them there either.
var caseSensitive = json.MatchCaseInsensitiveNames(false)

// errNonCanonicalID never leaves this package: decode maps every decoder
// error to ErrMalformed.
var errNonCanonicalID = errors.New("mandate: id not in canonical form")

// unmarshalID accepts a UUID only in its canonical form, lowercase and
// hyphenated, as the schema's format: uuid states. uuid.UUID's own decoding
// also takes upper case, braces, a urn:uuid: prefix and no hyphens; one
// spelling per value is the same rule as for digests and nonces.
func unmarshalID(data []byte, id *uuid.UUID) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	u, err := uuid.Parse(s)
	if err != nil || u.String() != s {
		return errNonCanonicalID
	}
	*id = u
	return nil
}

// parseIntent and parseCart turn a mandate's payload bytes into its parsed
// form. They are unexported on purpose: the bytes must be verified first
// (ADR-130). VerifyIntent and VerifyCart call them after they verify
// (TestVerify_BeforeParse), and are the only exported way to reach them
// (TestExportedAPI_OnlyVerifyParses).
func parseIntent(payload []byte) (intent, error) {
	var m intent
	if err := decode(payload, TypeIntent, &m); err != nil {
		return intent{}, err
	}
	if err := m.validate(); err != nil {
		return intent{}, err
	}
	return m, nil
}

func parseCart(payload []byte) (cart, error) {
	var m cart
	if err := decode(payload, TypeCart, &m); err != nil {
		return cart{}, err
	}
	if err := m.validate(); err != nil {
		return cart{}, err
	}
	return m, nil
}

// decode checks the payload's size and shape, then its version and type, and
// only then decodes it strictly into out. Version and type are read first so
// that an intent offered as a cart, or a newer version, is reported as such
// rather than as an unknown member. No decoder error is returned as is: they
// can quote the input (an unknown member's name), so each maps to a fixed
// sentinel.
func decode(payload []byte, typ string, out any) error {
	if len(payload) > MaxPayloadBytes {
		return ErrTooLarge
	}
	if err := prescan(payload); err != nil {
		return err
	}
	var head struct {
		V    int    `json:"v"`
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &head, caseSensitive) != nil {
		return ErrMalformed
	}
	if head.V != Version {
		return ErrUnsupportedVersion
	}
	if head.Type != typ {
		return ErrWrongType
	}
	if json.Unmarshal(payload, out, strict) != nil {
		return ErrMalformed
	}
	return nil
}

// prescan reads the first JSON value token by token, before any decode into
// a struct. It rejects a null anywhere, which decoding would let through (v2
// decodes null into a number or string as its zero value,
// TestJSONv2_NullIsZero), and nesting deeper than MaxDepth, which it reports
// as ErrTooDeep rather than leaving the strict decode to refuse it as an
// unknown member. Anything after the first value is left to json.Unmarshal,
// which rejects trailing data.
//
// It returns nil only on the token that closes the top-level object; every
// ReadToken error, including a payload that ends early, is ErrMalformed.
func prescan(payload []byte) error {
	dec := jsontext.NewDecoder(bytes.NewReader(payload))
	for first := true; ; first = false {
		tok, err := dec.ReadToken()
		if err != nil {
			return ErrMalformed
		}
		switch {
		// The head read in decode also refuses a non-object, but prescan's
		// nil means "one complete object", so it checks this itself
		// (TestPrescan_TopLevelMustBeObject).
		case first && tok.Kind() != '{':
			return ErrMalformed
		case tok.Kind() == 'n':
			return ErrMalformed
		case dec.StackDepth() > MaxDepth:
			return ErrTooDeep
		case dec.StackDepth() == 0:
			return nil // the top-level object is closed
		}
	}
}

// validate checks each member's value. Times only need a positive issue time
// before the expiry here: how long a mandate may live, and the clock skew
// allowed, are SPEC-003 subtask 3's constants.
func (m intent) validate() error {
	switch {
	case m.MandateID == uuid.Nil:
		return &FieldError{"mandate_id"}
	case m.PayerAccountID == uuid.Nil:
		return &FieldError{"payer_account_id"}
	case m.AgentID == uuid.Nil:
		return &FieldError{"agent_id"}
	case m.MaxAmount <= 0:
		return &FieldError{"max_amount"}
	case !validCurrency(m.Currency):
		return &FieldError{"currency"}
	case !validPayees(m.Payees):
		return &FieldError{"payees"}
	case m.IssuedAt <= 0:
		return &FieldError{"issued_at"}
	case m.ExpiresAt <= m.IssuedAt:
		return &FieldError{"expires_at"}
	case !validNonce(m.Nonce):
		return &FieldError{"nonce"}
	}
	return nil
}

func (m cart) validate() error {
	switch {
	case m.MandateID == uuid.Nil:
		return &FieldError{"mandate_id"}
	case !validDigest(m.IntentDigest):
		return &FieldError{"intent_digest"}
	case m.AgentID == uuid.Nil:
		return &FieldError{"agent_id"}
	case m.PayeeAccountID == uuid.Nil:
		return &FieldError{"payee_account_id"}
	case len(m.Items) == 0:
		return &FieldError{"items"}
	case len(m.Items) > MaxItems:
		return ErrTooManyItems
	case !validCurrency(m.Currency):
		return &FieldError{"currency"}
	case m.IssuedAt <= 0:
		return &FieldError{"issued_at"}
	case m.ExpiresAt <= m.IssuedAt:
		return &FieldError{"expires_at"}
	case !validNonce(m.Nonce):
		return &FieldError{"nonce"}
	}
	var sum int64
	for _, it := range m.Items {
		switch {
		case it.Description == "":
			return &FieldError{"description"}
		case len(it.Description) > MaxDescriptionBytes:
			return ErrDescriptionTooLong
		case it.Quantity <= 0:
			return &FieldError{"quantity"}
		case it.UnitAmount <= 0:
			return &FieldError{"unit_amount"}
		}
		// Both are positive, so the division detects any overflow of the
		// product, and the subtraction any overflow of the sum.
		if it.Quantity > math.MaxInt64/it.UnitAmount {
			return &FieldError{"amount"}
		}
		line := it.Quantity * it.UnitAmount
		if sum > math.MaxInt64-line {
			return &FieldError{"amount"}
		}
		sum += line
	}
	if m.Amount != sum {
		return &FieldError{"amount"}
	}
	return nil
}

// validCurrency accepts three upper-case ASCII letters, the shape of an ISO
// 4217 code. Which currencies are payable is the payments service's rule, not
// the format's.
func validCurrency(c string) bool {
	if len(c) != 3 {
		return false
	}
	for i := range len(c) {
		if c[i] < 'A' || c[i] > 'Z' {
			return false
		}
	}
	return true
}

// validPayees accepts a non-empty list of distinct, non-nil account IDs.
func validPayees(ps []uuid.UUID) bool {
	if len(ps) == 0 {
		return false
	}
	seen := make(map[uuid.UUID]bool, len(ps))
	for _, p := range ps {
		if p == uuid.Nil || seen[p] {
			return false
		}
		seen[p] = true
	}
	return true
}

// nonceBytes is the nonce's decoded length: 128 bits.
const nonceBytes = 16

// validNonce accepts exactly nonceBytes bytes in unpadded base64url, so each
// nonce has one spelling: b64 rejects non-zero trailing bits, and the
// alphabet check rejects the CR and LF that b64 would skip
// (TestParseCart_Rejects "LF in nonce").
func validNonce(n string) bool {
	if !base64URLAlphabet([]byte(n)) {
		return false
	}
	b, err := b64.DecodeString(n)
	return err == nil && len(b) == nonceBytes
}

// validDigest accepts a SHA-256 digest in lowercase hex only, so each digest
// has one spelling (hex.DecodeString alone would also take upper case).
func validDigest(d string) bool {
	b, err := hex.DecodeString(d)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == d
}
