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
// canonical form and nothing to canonicalise. Verifier.VerifyIntent and
// VerifyCart are the package's only exported functions that produce a
// mandate from bytes (TestExportedAPI_OnlyVerifyParses), and they parse only
// a payload whose signature has verified (TestVerify_BeforeParse).
//
// What they return, VerifiedIntent and VerifiedCart, has no exported fields
// and is read through value-receiver getters, so code elsewhere can't build
// one with content, assign to its fields, or decode bytes into one with
// encoding/json (TestVerified_*; package unsafe is out of scope). The rule for a getter: one that returns a
// slice, map or pointer returns a copy, so the held mandate keeps matching
// the signed bytes whatever a caller does with the result
// (TestVerified_ReferenceGettersCopy). The zero value is the one thing code
// elsewhere can still write; its ok flag is unset, and each consumer in this
// package must refuse it, with its own test (the first is SPEC-003 subtask
// 3's nonce check). Code elsewhere is meant to receive the result of this
// package's checks, not a bare verified value; that is subtask 5's, and
// until then these types' visibility is provisional (see VerifiedIntent).
//
// A mandate's digest is the SHA-256 of the same received bytes
// (Signed().Digest); a cart's intent_digest is its intent's digest, which
// commits the cart to one exact signed intent.
//
// The header is pinned: alg must be exactly "EdDSA" (Ed25519), so a missing
// alg, "none" or any other value is rejected; kid is required, 1 to 64 bytes
// of [A-Za-z0-9._-]; typ is optional but, if present, must be "mandate+jws";
// crit is rejected, as is any member other than alg, kid and typ
// (TestVerify_HeaderRules). EdDSA-only is revisited at SPEC-003 subtask 13,
// since AP2 uses ES256 (ADR-130 §3, ADR-109).
//
// # Errors
//
// A JWS that can't be read (ErrTooLarge, ErrMalformed, and the parse errors
// for a verified payload) and one that isn't authorised (ErrBadSignature,
// ErrUnknownKey) get distinct errors, so "we could not parse it" is never
// reported as "it was not authorised" (SPEC-003 AC3). A header that breaks
// the rules above is ErrMalformed, whatever it was signed with.
//
// # Freshness and replay (SPEC-003 3b)
//
// A verified mandate must also be usable now. Each type has a maximum
// lifetime (IntentMaxLifetime, CartMaxLifetime), and is accepted from
// issued_at - ClockSkew to expires_at + ClockSkew inclusive
// (TestCheck_WindowBoundaries). Only a cart's nonce is single-use: an intent
// is a permission, not an effect, so it claims nothing (ADR-130 §5). A cart's
// nonce is claimed after checkCart's window checks, so a cart refused by them
// doesn't use it up (TestCheckCart_RefusedCartClaimsNothing). It is scoped to the
// agent that owns the signing key, not to the payload's agent_id
// (TestCheckCart_NonceScopedByKeyAgent). The claim is a row in the payment's
// own transaction (idem.NoncesIn, ADR-131; since SPEC-003 5b-i), so a refused
// or failed payment rolls it back. NonceRetention, the longest window plus a
// margin for the gap between the gateway's clock and the database's, is the
// lower bound for the sweep that will remove old rows
// (TestCheckCart_RetentionCoversWindow). A store that can't answer refuses
// the cart with its error passed through, never as ErrReplayed (SPEC-003
// AC5), so a serialization failure reaches store.Serializable
// (TestCheckCart_StoreErrorPassesThrough).
//
// # Chain binding (SPEC-003 4)
//
// checkChain decides whether a verified cart may run under a verified intent.
// Its first check, the precondition for the rest, is that the cart's
// intent_digest is this intent's digest. Then come the authority check (the
// cart's signing key belongs to the intent's agent_id) and the agent_id
// consistency check. After those, currency, amount ≤ max_amount, payee in
// payees, and cart expires_at ≤ intent expires_at. Each failure is its own
// fixed-text error naming the field (SPEC-003 AC1;
// TestCheckChain_EachCheckRefuses, TestCheckChain_ReturnsBareSentinels).
// checkChain claims nothing and reads no clock. Subtask 5 is to run it before
// checkCart (3b's ⚠), so a cart it refuses keeps its nonce.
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
