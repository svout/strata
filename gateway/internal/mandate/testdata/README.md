# TEST-ONLY mandate vectors

Synthetic mandate payloads for `gateway/internal/mandate`'s tests. Every ID uses
the `7e570000-…` ("test") prefix, every description says TEST-ONLY, and the
nonces decode to the ASCII text `TEST-ONLY-intent` and `TEST-ONLY-cart00`.
None of it describes a real person, merchant or purchase (ADR-105; Data
Management Plan §1). `cart.json`'s `intent_digest` is the SHA-256 of
`intent.json`'s bytes exactly as committed, trailing newline included
(ADR-130), which `TestVectors_CartBindsIntentBytes` checks.

`key.json` is the TEST-ONLY Ed25519 public key, kid `test-only-key-1`, and
the label it comes from. It holds no private key material: the tests derive
the private key from the seed SHA-256 of the public label `TEST-ONLY strata
mandate key 1`, so committing the seed would add nothing but a file that
looks like a leaked key. `intent.jws` and `cart.jws` are
`intent.json` and `cart.json` signed with it (header
`{"alg":"EdDSA","kid":"test-only-key-1","typ":"mandate+jws"}`), so their
digests are the digests above. The generator is `TestVectors_Regenerate` in
`verify_test.go` (SPEC-003 open question 2): it checks these three files
against its output on every test run, and rewrites them with this, run from
`gateway/`:

    go test ./internal/mandate -run TestVectors_Regenerate -update

The `.jws` files have no trailing newline: a newline isn't in the base64url
alphabet, so the files are valid JWS as they stand.
