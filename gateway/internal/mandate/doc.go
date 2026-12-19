// Package mandate is the gateway's internal mandate format: the only package
// that knows mandate wire formats (root CLAUDE.md, ADR-104). Protocol
// adapters (AP2, Visa TAP) will map onto these types.
//
// # What the signature covers (ADR-130)
//
// A mandate travels as a JWS in compact serialisation, and its payload is
// the mandate's JSON exactly as the signer wrote it. The signature covers
// those payload bytes as received. The rule is that they are verified before
// they are parsed, and never re-serialised for verification, so there is no
// canonical form and nothing to canonicalise. Verification arrives in
// SPEC-003 subtask 2; until then the parsers are unexported, so nothing
// outside the package can parse a payload at all. A mandate's digest is the
// SHA-256 of the same received bytes; a cart's intent_digest is its intent's
// digest, which commits the cart to one exact signed intent.
//
// The header is pinned (enforced from SPEC-003 subtask 2): alg must be
// exactly "EdDSA" (Ed25519), so a missing alg, "none" or any other value is
// rejected; kid is required; crit is rejected, as is any member other than
// alg, kid and typ. EdDSA-only is revisited at SPEC-003 subtask 13, since AP2
// uses ES256 (ADR-130 §3, ADR-109).
//
// # Parsing
//
// The parsed form is strict, so the bytes have one meaning: duplicate
// members, case-variant member names, null, unknown members, trailing data
// and invalid UTF-8 are all rejected, and amounts are integers in minor
// units. encoding/json/v2 provides part of this, so it is part of what the
// signature check trusts; the TestJSONv2_* tests pin each property relied on.
// Parse errors never quote the input.
//
// # Vocabulary
//
// "intent" and "cart" are this package's names. AP2 calls the corresponding
// mandates open and closed (ADR-109, proposed, decided at SPEC-003 subtask
// 13); that correspondence is documentation, not a contract, and the
// internal format doesn't follow AP2's naming (ADR-104 keeps protocol formats
// behind adapters).
//
// # Limits
//
// MaxPayloadBytes is checked first, then MaxDepth while scanning, then
// MaxItems and MaxDescriptionBytes after decoding. They are one envelope, not
// four independent limits: 100 items with short descriptions fit well under
// the payload cap, so there MaxItems binds, but 100 items with 256-byte
// descriptions don't fit, so there the payload cap binds first
// (TestLimits_Envelope pins both). Each limit's own test uses an input where
// that limit is the binding one.
package mandate
