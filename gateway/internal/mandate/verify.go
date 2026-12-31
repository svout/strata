package mandate

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"

	"github.com/google/uuid"
)

// A mandate arrives as a JWS in compact serialisation:
//
//	BASE64URL(header) "." BASE64URL(payload) "." BASE64URL(signature)
//
// The signature is Ed25519 over the first two segments and the dot between
// them, as received: RFC 7515 §2 defines the JWS Signing Input as
// "ASCII(BASE64URL(UTF8(JWS Protected Header)) || '.' || BASE64URL(JWS
// Payload))" (ADR-130). Nothing here re-encodes anything:
// the signing input is a slice of the input itself.
//
// There is no JOSE library (ADR-130 §3): one pinned algorithm needs only a
// split, base64url and crypto/ed25519, and a library would bring algorithm
// agility, the classic algorithm-confusion surface.

// Header values. Alg is the only algorithm accepted; Typ is optional, but if
// present must be exactly this value.
const (
	Alg = "EdDSA"
	Typ = "mandate+jws"
)

// Header limits. maxHeaderBytes leaves room for the plain form: the longest
// header written {"alg":"EdDSA","kid":<64 bytes>,"typ":"mandate+jws"}, with
// no whitespace or escapes, is 108 bytes (TestHeader_LongestPlainFits). A
// header can be longer and still mean the same, since JSON allows
// whitespace and \u escapes; past 256 bytes it is refused as ErrTooLarge.
const (
	maxHeaderBytes = 256
	maxKidBytes    = 64
)

// b64 is the only base64 decoding a mandate gets: unpadded base64url, with
// non-zero trailing bits rejected, so each segment has one spelling. Strict
// still skips CR and LF (TestBase64_StrictIgnoresNewlines), which is why
// verify (for the JWS segments) and validNonce check the alphabet first.
var b64 = base64.RawURLEncoding.Strict()

// The segment limits, derived from the byte limits rather than set
// separately (SPEC-003 subtask 1, decision 7), and the whole input's limit
// derived from them. The whole-input check runs first, so an oversized input
// is refused before it is scanned for dots.
var (
	maxHeaderSegment  = b64.EncodedLen(maxHeaderBytes)
	maxPayloadSegment = b64.EncodedLen(MaxPayloadBytes)
	signatureSegment  = b64.EncodedLen(ed25519.SignatureSize)
	maxCompactBytes   = maxHeaderSegment + 1 + maxPayloadSegment + 1 + signatureSegment
)

// errBadVerifierKey is a configuration error from NewVerifier, never a
// verdict on a mandate.
var errBadVerifierKey = errors.New("mandate: verifier key or kid not valid")

// Verifier checks mandates signed with one Ed25519 key, owned by one agent.
// It is the slice's single hard-coded key (SPEC-003 subtask 2); subtask 8's
// agent registry replaces it with a lookup by kid. A key lookup interface
// isn't introduced now, because its shape (context, the "key store
// unavailable" error of AC5) belongs to that design. The lookup itself is
// already one function, key, so subtask 8 replaces key's body and gives it a
// context and an error, and its one call site in verify follows.
//
// The zero Verifier holds no key and rejects every mandate: one that gets as
// far as the key check is refused with ErrUnknownKey, since no valid kid is
// empty (TestVerify_ZeroVerifierRejects).
type Verifier struct {
	kid   string
	pub   ed25519.PublicKey
	agent uuid.UUID
}

// NewVerifier returns a Verifier for one key and the agent that owns it. It
// refuses a public key of the wrong length here, where it is a configuration
// error, because ed25519.Verify panics on one. It refuses uuid.Nil as the
// agent, because the nonce check scopes by the owning agent, and agents with
// no owner set would all share one nonce namespace.
func NewVerifier(kid string, pub ed25519.PublicKey, agent uuid.UUID) (*Verifier, error) {
	if !validKid(kid) || len(pub) != ed25519.PublicKeySize || agent == uuid.Nil {
		return nil, errBadVerifierKey
	}
	return &Verifier{kid: kid, pub: bytes.Clone(pub), agent: agent}, nil
}

// key looks up a kid: its public key and the agent that owns it. The owner
// comes from the key record, never from a mandate's payload, so it says who
// signed, not who the signer claims to be (ADR-130 §4(i), §5). With one
// hard-coded key it returns one value; subtask 8 makes it a registry lookup.
func (v *Verifier) key(kid string) (ed25519.PublicKey, uuid.UUID, bool) {
	if kid != v.kid {
		return nil, uuid.Nil, false
	}
	return v.pub, v.agent, true
}

// Signed is what verification establishes about a mandate, beyond its
// content: which key signed it, the agent that owns that key, and the digest
// of its payload bytes as received (ADR-130 §2). checkChain (chain.go)
// compares a cart's IntentDigest against its intent's Signed().Digest, and
// the cart's AgentID against the intent's agent_id (ADR-130 §4). AgentID
// also scopes the cart's nonce (fresh.go). It comes from the verifier's key
// record, not the payload (TestVerify_AgentFromKeyNotPayload).
type Signed struct {
	KeyID   string
	AgentID uuid.UUID
	Digest  [sha256.Size]byte
}

// VerifyIntent verifies an intent mandate's signature and only then parses
// its payload. A failed check returns ErrBadSignature or ErrUnknownKey; a
// JWS that cannot be read returns ErrTooLarge or ErrMalformed; a verified
// payload that is not a valid intent returns a parse error. On any error the
// result is the zero VerifiedIntent, which consumers refuse.
func (v *Verifier) VerifyIntent(compact []byte) (VerifiedIntent, error) {
	payload, s, err := v.verify(compact)
	if err != nil {
		return VerifiedIntent{}, err
	}
	m, err := parseIntent(payload)
	if err != nil {
		return VerifiedIntent{}, err
	}
	return VerifiedIntent{m: m, s: s, ok: true}, nil
}

// VerifyCart is VerifyIntent for a cart mandate.
func (v *Verifier) VerifyCart(compact []byte) (VerifiedCart, error) {
	payload, s, err := v.verify(compact)
	if err != nil {
		return VerifiedCart{}, err
	}
	m, err := parseCart(payload)
	if err != nil {
		return VerifiedCart{}, err
	}
	return VerifiedCart{m: m, s: s, ok: true}, nil
}

// verify returns the payload bytes only once the signature over them has
// verified: nothing in the payload is decoded or parsed before that
// (TestVerify_BeforeParse). The header is read first, because it says which
// key to verify with, and it is checked as strictly as a payload.
//
// The order of checks decides which error a bad input gets: size, then
// shape, then header, then key, then signature.
func (v *Verifier) verify(compact []byte) ([]byte, Signed, error) {
	if len(compact) > maxCompactBytes {
		return nil, Signed{}, ErrTooLarge
	}
	// Exactly three segments. Cutting at the first two dots leaves any
	// further dot in the signature segment, where the alphabet check below
	// refuses it.
	hSeg, rest, ok1 := bytes.Cut(compact, []byte{'.'})
	pSeg, sSeg, ok2 := bytes.Cut(rest, []byte{'.'})
	if !ok1 || !ok2 {
		return nil, Signed{}, ErrMalformed
	}
	// RFC 7515 §2 defines Base64url Encoding as "Base64 encoding using the
	// URL- and filename-safe character set defined in Section 5 of RFC 4648,
	// with all trailing '=' characters omitted ... and without the inclusion
	// of any line breaks, whitespace, or other additional characters".
	if !base64URLAlphabet(hSeg) || !base64URLAlphabet(pSeg) || !base64URLAlphabet(sSeg) {
		return nil, Signed{}, ErrMalformed
	}
	if len(hSeg) > maxHeaderSegment || len(pSeg) > maxPayloadSegment {
		return nil, Signed{}, ErrTooLarge
	}

	kid, err := parseHeader(hSeg)
	if err != nil {
		return nil, Signed{}, err
	}
	pub, agent, ok := v.key(kid)
	if !ok {
		return nil, Signed{}, ErrUnknownKey
	}

	// A signature that doesn't decode, or decodes to the wrong length, is
	// unauthorised, not malformed. That includes an absent one ("h.p."), the
	// shape of an unsecured JWS. ed25519.Verify refuses a signature of the
	// wrong length itself (TestEd25519_VerifyRejectsWrongLengthSignature).
	sig, err := decodeSegment(sSeg)
	if err != nil {
		return nil, Signed{}, ErrBadSignature
	}
	signingInput := compact[:len(hSeg)+1+len(pSeg)]
	if !ed25519.Verify(pub, signingInput, sig) {
		return nil, Signed{}, ErrBadSignature
	}

	// Verified: from here on the payload segment is the signer's. It is still
	// decoded strictly, so a signer can't give one payload two spellings.
	payload, err := decodeSegment(pSeg)
	if err != nil {
		return nil, Signed{}, ErrMalformed
	}
	return payload, Signed{KeyID: kid, AgentID: agent, Digest: sha256.Sum256(payload)}, nil
}

// parseHeader decodes and checks the protected header, returning its kid.
// It uses the payload's strict options, so duplicate, case-variant and
// unknown members (crit among them) and null are all refused. Every failure
// is ErrMalformed: a header that breaks these rules isn't a version 1
// mandate JWS, whatever it was signed with.
func parseHeader(seg []byte) (string, error) {
	raw, err := decodeSegment(seg)
	if err != nil {
		return "", ErrMalformed
	}
	if err := prescan(raw); err != nil {
		return "", ErrMalformed
	}
	var h struct {
		Alg string  `json:"alg"`
		Kid string  `json:"kid"`
		Typ *string `json:"typ"` // a pointer, so an absent typ differs from ""
	}
	if json.Unmarshal(raw, &h, strict) != nil {
		return "", ErrMalformed
	}
	if h.Alg != Alg || !validKid(h.Kid) || (h.Typ != nil && *h.Typ != Typ) {
		return "", ErrMalformed
	}
	return h.Kid, nil
}

// decodeSegment decodes one JWS segment with b64, without first copying it
// into a string. The caller has already checked the alphabet.
func decodeSegment(seg []byte) ([]byte, error) {
	out := make([]byte, b64.DecodedLen(len(seg)))
	n, err := b64.Decode(out, seg)
	return out[:n], err
}

// validKid accepts 1 to maxKidBytes bytes of [A-Za-z0-9._-]. A kid is meant
// to be logged as an identifier, so it is limited to characters that can't
// break a log line or carry markup.
func validKid(k string) bool {
	if len(k) == 0 || len(k) > maxKidBytes {
		return false
	}
	for i := range len(k) {
		if !base64URLByte(k[i]) && k[i] != '.' {
			return false
		}
	}
	return true
}

// base64URLAlphabet reports whether s uses only the unpadded base64url
// alphabet. It is the check Strict decoding doesn't make for CR and LF.
func base64URLAlphabet(s []byte) bool {
	for _, c := range s {
		if !base64URLByte(c) {
			return false
		}
	}
	return true
}

// base64URLByte reports whether c is in the base64url alphabet,
// [A-Za-z0-9_-] (RFC 4648 §5).
func base64URLByte(c byte) bool {
	switch {
	case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_':
		return true
	}
	return false
}
