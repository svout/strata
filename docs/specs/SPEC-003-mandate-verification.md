---
type: spec
id: SPEC-003
phase: "P2 Mandate Verification"
track: A
status: approved
owner: ivan
adr:
  - ADR-104
  - ADR-105
  - ADR-113
  - ADR-115
  - ADR-117
  - ADR-106
  - ADR-109
  - ADR-110
  - ADR-118
  - ADR-129
  - ADR-130
created: 2026-11-20
---
<!-- DO NOT EDIT: exported from vault "Specs/SPEC-003 Mandate Verification.md" by make export-docs | source-sha256: 712ff18efec568136c73ae86bd7dda648c44bafbeebb5eb7bc0f1a131da6c5c4 | content-sha256: 760390d3e921432ab97d9eca0e4bdd9aa26056a1ef3148a95be6555575846742 -->

# SPEC-003 Mandate Verification

## Problem
P1 moves money correctly but asks no questions: anyone who can reach `POST /v1/payments` gets a payment. The product's claim starts here — an agent may spend only what it was authorised to spend, and a tampered, replayed or over-scoped authorisation is refused with a reason. This is also the first phase whose content is the dissertation's contribution rather than its foundation.

**Sequencing (Ivan, 2026-11-20):** the subtasks are ordered **slice first**. Subtasks 1–7 are a vertical slice that ends in a working demo — an agent is refused for a real reason, on the real gateway, visible in the console. They are all P2 deliverables, not a detour; taking them first means something demonstrable exists about two weeks in, before the S1 progress report. Subtasks 8 onward complete P2's full scope.

## Goal and non-goals
**Goal:** a payment is created only when it presents a verifiable mandate chain. The gateway verifies an Ed25519 JWS signature over the mandate's payload bytes exactly as received, before parsing them (no canonicalisation, nothing re-serialised: open question 1, ADR-130), rejects a replayed nonce, rejects a cart that is not a subset of its intent, and records every decision with a reason code. Agent keys, merchant binding, protocol adapters and the remaining threat-model attacks follow in the same phase.

**Non-goals:** policy limits, velocity and split-purchase detection (P3); risk scoring (P4); the hash-chained audit log (P5) — this phase writes a plain decision record; the load and attack evaluation (P6); the real console (P7) — this phase wires one existing screen only; real money or real card data (ADR-105).

## User stories
1. As a person delegating to an agent, I can be sure the agent cannot buy something my mandate did not authorise.
2. As an agent platform, a refusal tells me which check failed and why, in a reason code I can act on.
3. As the operator, I can see a refused payment in the console and read the chain that caused the refusal.
4. As the developer, I can run one command and watch a prompt-injected cart be rejected.

## Acceptance criteria
Each maps to at least one automated test in CI unless marked *local*.

- [ ] **AC1 Subset:** a cart mandate that is not a subset of its intent mandate is always rejected, with a reason code naming the field that failed. (Threat model attack 1.)
  - **Not ticked (Ivan, 2026-12-31, at 4's planning): met at mandate level, not yet on the payment path.** Same pattern as AC2/AC4.
    - *Met at 4:*
      - `checkChain` refuses each of the eight checks with its own fixed-text sentinel naming the field (`TestCheckChain_EachCheckRefuses`, 11 subtests, including the boundaries amount = max, second payee, expiry = intent's);
      - the error is the bare sentinel (`TestCheckChain_ReturnsBareSentinels`);
      - `ok` unset on either value is refused (`TestCheckChain_NotVerifiedRefused`);
      - order is pinned: digest first absolutely (`TestCheckChain_DigestReportedFirst`), authority before body agent (`TestCheckChain_UnauthorisedKeyReportedFirst`), currency before amount (`TestCheckChain_CurrencyBeforeAmount`);
      - the committed vectors are a bound pair (`TestCheckChain_CommittedJWSVectors`).
    - *Remaining, subtask 5:* the payment-path wiring and the reason-code mapping.
- [ ] **AC2 Replay:** a replayed mandate never succeeds twice, including under concurrent submission of the same nonce. (Attack 2.)
  - **Not ticked (Ivan, 2026-12-31, 3b decision 3): met at mandate level, not yet on the payment path.**
    - *Met at 3b:*
      - a cart's replay gives `ErrReplayed` through `checkCart` and Redis (`TestCheckCart_ReplayRedis`);
      - 32 concurrent submissions give 1 accept and 31 replays (`TestCheckCart_ConcurrentClaimOnce`);
      - the scope is the key's agent (`TestCheckCart_NonceScopedByKeyAgent`, `TestVerify_AgentFromKeyNotPayload`);
      - retention covers the window plus margin (`TestCheckCart_RetentionCoversWindow`);
      - a retried SET counts as a claim (`TestRedisNonces_RetriedSetIsClaimed`);
      - a refused cart claims nothing (`TestCheckCart_RefusedCartClaimsNothing`).
    - Only carts are single-use (decision 4; ADR-130 §5): an intent is a permission.
    - *Remaining, subtask 5:* the payment-path wiring.
    - *Assumed:* Redis doesn't evict or lose nonce keys within their TTL (ADR-130 consequence, review S7).
- [ ] **AC3 Signature:** a mandate with a tampered body, a wrong key or an absent signature is rejected. A malformed mandate and a failed signature give **distinct** reason codes, so "we could not parse it" is never reported as "it was not authorised".
  - **Not ticked (Ivan, 2026-12-30): two clauses, one met.** *Met at subtask 2:* tampered body, tampered or swapped header, wrong key, absent, wrong-length or re-spelt signature and unknown kid are all rejected (`TestVerify_Rejects`); malformed and unauthorised are distinct **sentinel errors**, `ErrMalformed`/`ErrTooLarge` vs `ErrBadSignature`/`ErrUnknownKey`, and no input in either class matches the other's (`TestVerify_MalformedAndUnauthorisedDistinct`), with header-rule and shape failures all in the malformed class (`TestVerify_HeaderRules`, `TestVerify_Shape`). *Remaining, subtask 5:* the closed reason-code set and the mapping of these sentinels onto distinct codes. Subtask 5 proves only that mapping, not the rejection paths again.
- [ ] **AC4 Expiry and skew:** a mandate past its expiry is rejected; the accepted clock skew is a stated constant with a test at each boundary.
  - **Not ticked (Ivan, 2026-12-31, 3b decision 3): met at mandate level, not yet on the payment path.**
    - *Met at 3b:* `ClockSkew` (30 s) and per-type maximum lifetimes are stated constants. For intent and cart, each bound is accepted at its exact value and refused 1 s past it: `expires_at` = now − skew, `issued_at` = now + skew, lifetime = max. An `expires_at` of MaxInt64 is refused (`TestCheck_WindowBoundaries`). The window is exact to the nanosecond (`TestCheckWindow_EndRoundsUp`).
    - *Remaining, subtask 5:* calling `checkIntent`/`checkCart` on the payment path and mapping the errors to reason codes.
- [ ] **AC5 Fail closed:** when verification cannot complete — a key store that is unreachable, a nonce store that is down — the payment is refused, never allowed. Refusal and unavailability give distinct reason codes.
  - *Nonce-store part met at mandate level (3b):*
    - a store error gives `ErrNonceStoreUnavailable`, never `ErrReplayed`, with no address in the text (`TestCheckCart_StoreErrorFailsClosed`, `TestCheckCart_RedisDownFailsClosed`, `TestRedisNonces_UnavailableIsAnError`);
    - an ended caller ctx is not reported as an outage (`TestCheckCart_CancelledContext`).
  - *Remaining:* the key store (subtask 8); the reason codes and refusal on the payment path (subtask 5).
- [ ] **AC6 No mandate content in logs:** structured logs carry mandate and agent identifiers and digests, never mandate bodies, payer names, merchant names or item descriptions. A canary value in a mandate never appears in log output. (ADR-105, ADR-110; the Data Management Plan's claim depends on this.)
- [ ] **AC7 Budget:** mandate verification, **including the JWS signature check**, adds under **3 ms at p99** in a microbenchmark (the mandate stage's budget in Strata/Project/Architecture). Measured with `make bench` and recorded in the baseline note. The 2 ms in Architecture is the RFC 9421 transport signature, measured at subtask 12. *(Restated 2026-11-26, Ivan: it read "2 ms signature + 3 ms mandate", which put the JWS check in the transport signature's budget.)*
- [ ] **AC8 Demo:** one command runs the slice end to end — an agent submits a prompt-injected cart, the gateway refuses it, and the console's Decisions screen shows the refusal and its reason, reading the real gateway. *local*
- [ ] **AC9 Honesty label:** the console's prototype notice names exactly what the gateway now implements. Anything still simulated is still declared simulated. The notice's positive list grows only in the step that ships the thing it names.
- [ ] **AC10 Registry and key rotation:** an agent key can be rotated and revoked; a revoked key's mandate is rejected even if otherwise valid.
- [ ] **AC11 Merchant binding:** a checkout host that differs from the mandate's merchant is rejected. (Attack 4.)
- [ ] **AC12 Scope:** a mandate scoped to one category cannot authorise another. (Attack 6.)
- [ ] **AC13 Adapters:** AP2 and Visa TAP inputs map onto the internal mandate format behind one interface (ADR-104), and each adapter passes a shared contract suite.

## Design notes
**API:** `POST /v1/payments` gains a mandate envelope. Refusals are RFC 9457 problems with a `code` member drawn from a closed set of reason codes. The OpenAPI file (ADR-129) is extended in the same step as each change, not after.

**Data:** new tables owned by their own package per ADR-117 — agents and their keys, nonces (Redis for single-use plus expiry, PostgreSQL for the revocation list), and a plain `decisions` record with the reason code, the mandate digests and the timing. `payments.mandate_id` stops being nullable at the end of the phase, not at its start.

**Reason codes are a contract.** The closed set is defined once, in one place, with the same discipline as the idempotency hash scope (ADR-118): adding a code is additive, changing or removing one is a breaking change.

**Rules carried from P1's exit review.** Every new check gets a test that fails when the check is removed — the mutation standard, not the coverage standard. No guard may fail silently: a verification path that cannot run reports that it could not run, and never reports success. No comment states a reason that is not verifiable from the code or a cited ADR.

**Performance budget:** 3 ms p99 for mandate verification including the JWS check (AC7), plus 2 ms for the RFC 9421 transport signature at subtask 12: 5 ms of the 25 ms total. Measured, not asserted.

## Reuse plan
| Need | Reuse / extend / new | Registry item or new home |
|---|---|---|
| Transaction helper, serializable retries | reuse | `store.Serializable` |
| Payment creation and its idempotency | reuse | `payments.CreateIdempotent`, `idem` |
| Failing a payment that never reached the rail | none needed (corrected 2026-11-26) | SPEC-002/19 removed `MarkFailed` and added no "fail before rail" call (Ivan's shape B). Subtask 5 refuses **before** a payment is created, so there is no payment to fail; if P2 ever needs a failed row, it adds the edge, reason value and migration with that caller (P2 Mandate Verification) |
| HTTP edge, problem responses, redacting logger | reuse | `httpx` |
| Rate limiting a public endpoint | reuse | `httpx.RateLimiter` |
| Nonce store | extend | Redis, alongside the idempotency lock |
| Mandate format, JWS over the received payload bytes (no canonicalisation, ADR-130), Ed25519 | new | `gateway/internal/mandate` |
| Agent registry and key rotation | new | `gateway/internal/agent` |
| Decision record | new | `gateway/internal/decision` |
| Protocol adapters | new | `mandate/ap2`, `mandate/tap` behind one interface (ADR-104) |
| Console Decisions screen | extend | `console/src/api` — swap the mock for the real client on this path only |

## Subtasks
Each ≤ 1 day, one session, leaves the build green. See Strata/Workflow/Step Loop.

**The slice (subtasks 1–7): ends in a demo.**
- [x] 1. Internal mandate format and JSON schema, with a stated answer to "what exactly does the signature cover": the payload bytes as received, never a canonical form (ADR-130). *(Title reworded 2026-11-26: it read "canonicalisation rule", which open question 1 removed.)*
  - **Settled by open question 1 (Ivan, 2026-11-26):** there is no canonicalisation rule. The signature covers **the payload bytes as received** (JWS, payload = base64url of the literal JSON), verified before parsing; nothing is re-serialised for verification. The step writes that down as the format's stated answer.
  - **Same step (open question 4):** the Data Management Plan states mandate content is synthetic only, before any mandate data exists, and Ethics Answers is checked to agree.
  - **Decisions at planning (Ivan, 2026-11-26; ADR-130):**
    1. **Vocabulary:** `type` is `intent` or `cart`. That is our vocabulary; the AP2 open/closed correspondence is documentation, not a contract (otherwise subtask 13 would feel obliged to make the internal format track AP2's naming, which inverts ADR-104). ADR-109 stays proposed, decided at 13. The payment mandate (the phase note and Architecture list three types) is outside the slice.
    2. **Fields, frozen at `v: 1`.** Unknown members are rejected, so any new field is a version bump. Intent: `v`, `type`, `mandate_id`, `payer_account_id`, `agent_id`, `max_amount` (int64 minor units, > 0), `currency` (ISO 4217; GBP-only stays a `payments` rule), `payees`, `issued_at`, `expires_at` (Unix seconds), `nonce` (128-bit, base64url). Cart: `v`, `type`, `mandate_id`, `intent_digest` (SHA-256 of the intent's received payload bytes), `agent_id`, `payee_account_id`, `items[{description, quantity, unit_amount}]`, `amount` (= Σ items, overflow-checked), `currency`, `issued_at`, `expires_at`, `nonce`. **`payees` is the slice's deliberate simplification:** a real mandate scopes by merchant class or category rather than enumerating accounts, which is what subtasks 10 and 11 add. Merchant host and category are not added now as optional fields (dead schema, as open question 5 rejects).
    3. **Algorithm and header:** see subtask 2 (`EdDSA` only, `kid` required, `crit` rejected). Written down in `doc.go` and ADR-130 here; enforced in 2.
    4. **Source of truth:** the Go types and strict parser enforce; `gateway/api/mandate.schema.json` (JSON Schema 2020-12) is the published contract, kept in step by a drift test. No runtime schema validator (ADR-129).
    5. **Schema location:** `gateway/api/mandate.schema.json` now; referenced from `openapi.json` in 5, when the envelope reaches `POST /v1/payments` (it can't be the request body schema itself: the payload travels base64url-encoded inside the JWS).
    6. **Strict JSON via `encoding/json/v2`** (available without a GOEXPERIMENT flag in Go 1.27.1, checked 2026-11-26): it rejects duplicate members, trailing data and invalid UTF-8, and its default name matching is case-sensitive. It accepts `null` as 0, so `null` gets an explicit check; case sensitivity is set explicitly anyway (`MatchCaseInsensitiveNames(false)`), so a changed default can't loosen it. *(Corrected at verify, 2026-11-26: this said v2 matches `{"A":…}` to field `a`. Claude's probe had reused one variable across calls, so a value left by the previous call looked like a match; the tester's fresh probe and `TestJSONv2_DefaultIsCaseSensitive` show the default is case-sensitive.)* **The standard library is now part of the trusted computing base for signature verification:** separate tests assert each strictness property relied on (duplicates, trailing data, invalid UTF-8, case variants, `null` rejected), apart from the mutants. Mutants test our code; these test `encoding/json/v2`'s behaviour, so a Go upgrade that loosens one turns a test red instead of quietly widening the parser.
    7. **Limits form one envelope, with the binding limit documented.** Payload ≤ 16 KiB, ≤ 100 items, nesting depth ≤ 4, description ≤ 256 bytes. These aren't independent: 100 items at 256-byte descriptions is ~25 KB, past the 16 KiB cap, so at maximum description length the item limit is unreachable. `doc.go` states which limit binds first for which input, and **each off-by-one test uses an input where that limit is the binding one** (e.g. 101 short items well under 16 KiB), so "101 items rejected" can't pass because of the size cap. The JWS edge limit (subtask 2) is derived in code from the payload limit, not set separately.
  - **As built (2026-11-26, reviewed and fixed 2026-12-19):** `gateway/internal/mandate/` (`doc.go`, `mandate.go`, `parse.go`, tests, `testdata/` vectors marked TEST-ONLY) and `gateway/api/mandate.schema.json`. Decisions 1–7 met as planned; parsers stay unexported (since subtask 2 reached only through `VerifyIntent`/`VerifyCart`, after verification). Open question 4: the Data Management Plan §1 and Ethics Answers both state mandate content is synthetic (checked at review). Built and verified on 2026-11-26 in a session that ended without `/wrap-up`; reconciled 2026-12-19.
  - **Review (2026-12-19):** 0 blockers, 7 shoulds, 5 nits. Applied: S1 `prescan` returns `ErrMalformed` on every `ReadToken` error (the `io.EOF` success branch is gone); S2 the top-level-object check kept and given its own test (`TestPrescan_TopLevelMustBeObject`); S3 the drift test also pins the `type` consts and the nonce, digest and UUID patterns to the parser's constants; S4 the schema's `Uuid` gains the lowercase pattern the parser enforces; S5 two why-comments reworded to what the code shows; nit 1 one property per stdlib probe (unknown members and case sensitivity split, invalid UTF-8 in a member name added, each with only the option that provides it); nits 3–5 comments (benchmark is not AC7's figure; ADR-109 cited; schema no longer claims verification that doesn't exist yet). Nit 2: Registry note only (second `jsonMembers` copy). S6: the `CLAUDE.md` edits from the P1 exit review committed separately. S7: Repo Kit copies synced. Mutants: S1 (error → nil, and the old `io.EOF` branch), S2 (check disabled) and S3 (`nonceBytes` changed) each turn a test red. 86 PASS lines, `-race`, `vet`, golangci-lint clean.
  - **Carried to subtask 2 (done there, 2026-12-30: `TestVerify_BeforeParse`, both entry points):** add a test that pins verify-before-parse (a payload that fails verification is never handed to `parseIntent`/`parseCart`); only then may `mandate.schema.json` and `doc.go` state it as fact.
- [x] 2. Ed25519 verification over the received payload bytes, before parsing (ADR-130); distinct reason codes for malformed and unauthorised (AC3). A single hard-coded test key, no registry yet. *(Reworded 2026-11-26: it read "over the canonical form".)*
  - The test key is a committed, test-only fixed vector made by a committed generator script (open question 2).
  - **Header (Ivan, 2026-11-26, planning of 1):** `alg` must be exactly `EdDSA`; a missing `alg`, `none` or any other value is rejected. `kid` is **required** from the format's first version (subtask 8's registry needs it to find the key, and adding it later would be a version bump). `crit` is rejected outright, and so is any header member other than `alg`, `kid` and `typ`. JWS compact parsing lives here, not in 1: a split-and-decode without verification would hand back unverified bytes.
  - **Decisions at planning (Ivan, 2026-12-30, "go" to the planner's five):** (1) a concrete `NewVerifier(kid, pub)` holding one key, a different `kid` → `ErrUnknownKey`; no key-lookup interface until subtask 8 designs it; (2) header-rule violations → `ErrMalformed`; an absent, undecodable, wrong-length or failing signature → `ErrBadSignature`; (3) header ≤ 256 bytes, `kid` 1–64 bytes of `[A-Za-z0-9._-]`, `typ` optional but, if present, `mandate+jws`; (4) the vector generator is a test (`TestVectors_Regenerate`, `-update` rewrites), the key derived from a public TEST-ONLY label; (5) `BenchmarkVerifyCart` joins `make bench`. Gates acknowledged: Registry interface (new `MandateVerifier` exports) and crypto.
  - **As built (2026-12-30):** `gateway/internal/mandate/verify.go` (`Verifier`, `NewVerifier`, `VerifyIntent`, `VerifyCart`, `Signed{KeyID, Digest}`, `Alg`, `Typ`; limits derived from `MaxPayloadBytes` with `EncodedLen`), `ErrBadSignature`/`ErrUnknownKey` in `mandate.go`, `verify_test.go`, stdlib pins for `encoding/base64` and `crypto/ed25519` in `stdlib_test.go`, `testdata/{key.json,intent.jws,cart.jws}` (public key and label only, no seed), `.gitattributes` `*.jws -text`, `make bench` line. `doc.go` and `mandate.schema.json` now state verify-before-parse as fact. No JOSE library, no new dependency, no migration. Two planned checks were dropped as behaviourally redundant (an extra-dot check, which the alphabet check covers; our own signature-length check, which `ed25519.Verify` makes, pinned by `TestEd25519_VerifyRejectsWrongLengthSignature` after reading the Go 1.27.1 source). Mutants: 19 of 20 red; the 20th (ignoring the signature's decode error) is equivalent, since a partial decode never verifies, and the check stays. Bench (Apple M5): ~0.07 ms/op at 100 items, ~0.09 ms at the largest payload, p99 ~0.15 ms; local, not AC7's figure (subtask 7).
  - **Review (2026-12-30):** 2 blockers, 6 shoulds, 8 nits; all applied (Ivan). **B1:** `validNonce` (from subtask 1) accepted a nonce with embedded CR/LF, since `Strict()` base64 still skips them: a second spelling of the same 16 bytes, which subtask 3's nonce store would have turned into a replay. Guard tests written first and seen to fail, then the fix (alphabet check plus the shared `b64` decoder). Promoted to `gateway/CLAUDE.md` as the uniqueness-key rule. **B2:** `TestVerify_BeforeParse` drove only `VerifyCart`; it now drives both, and the `VerifyIntent` mutant turns it red (Friction Log). **S6:** `key.json` no longer holds the private seed (never committed). **S5:** the benchmark reports p50/p99/max (second `reportLatency` copy). **N2:** `TestExportedAPI_OnlyVerifyParses` pins the exported API (two disguised-parser mutants each red). Full `make lint test-cold` green with Docker.
  - **Carried to subtask 3 (Ivan, 2026-12-30): the verified types.** `Intent` and `Cart` are plain exported structs, so code outside the package could decode bytes into them with `encoding/json` and skip verification; today only the package doc forbids it (the interim guard). At the **start of subtask 3**, before its nonce check is written, `VerifyIntent`/`VerifyCart` return types that can only be built inside the package (e.g. `VerifiedIntent`, `VerifiedCart`, unexported fields), and **every downstream function takes the verified type, not the bare struct**: the nonce check (3), the subset check (4, `VerifiedIntent` and `VerifiedCart`), the decision record (5). A wrapper every caller unwraps at once is decoration: if the threading is awkward anywhere, stop and ask Ivan rather than widening the accessor. A Registry interface change, recorded as one; ADR-130's consequence says what it replaces.
- [x] 3. Nonce single-use and expiry in Redis, correct under concurrent submission; expiry and skew constants with boundary tests (AC2, AC4).
  - **Nonce retention is derived, not set** (open question 3): maximum mandate lifetime + 2 × clock-skew tolerance, computed in code, with an assertion that it holds.
  - ~~**Namespace the two nonces in the store** (Ivan, 2026-11-26): intent and cart nonces use distinct key prefixes, so an intent's nonce can't be replayed as a cart's. Test: the same nonce value is accepted once as an intent and once as a cart, and refused the second time in each.~~ **Superseded by decision 4 below (Ivan, 2026-12-30): only cart nonces are stored.**
  - **Split (Ivan, 2026-12-30, planning):** **3a** the verified types (subtask 2's carry, a Registry interface change); **3b** the nonce store and expiry. The full step was 9 files, past the ~8 guideline.
  - [x] **3a. Verified types (ADR-130 amendment).**
    - **Decisions at planning (Ivan, 2026-12-30):**
      1. **Shape: getters over a held struct** (called (b′)). `Intent`/`Cart` become unexported `intent`/`cart`; `VerifiedIntent`/`VerifiedCart` hold the parsed struct in an unexported field (no copy step: `parseIntent` unmarshals straight into it), read through one value-receiver getter per field. Rejected: (a) an accessor returning a plain copy (the wrapper everyone unwraps, as the amendment says); (c) embedding the unexported struct and reading `v.Amount` by promotion. Ivan chose (c) first; Claude compiled it as a two-package test before building, which showed promoted fields are assignable from outside and `json.Unmarshal` overwrites them with `ok` still set (evidence in ADR-130's consequence). Ivan then chose (b′): "a type that only proves 'was verified once' is not worth the ceremony". His objection to getters, a field-by-field copy into the verified type that `TestSchema_MatchesTypes` wouldn't catch, doesn't apply when the getters read the held struct directly.
      2. **The `ok` flag** is the backstop for the zero value (`VerifiedCart{}` is still a legal literal outside the package), with a test pinning the zero value and the error results as not-ok.
      - Built in with them (Ivan): any getter returning a slice, map or pointer returns a copy, written as a rule in `doc.go` and tested; every reflection test fails when it enumerates nothing; value receivers only.
    - **Decisions at verify and review (Ivan, 2026-12-31):**
      - **Outside consumers never receive a bare `Verified*`** (rejected: an exported `Valid() bool`, "the same class of guard as prose in doc.go: it works until someone doesn't"). They receive the result of `mandate`'s own checks, a type that exists only when those checks passed; the mechanism is settled at subtask 5 with the real consumer. Only consumers **inside** the package refuse `!ok` (3b's nonce check, 4's subset check).
      - **⚠ For subtask 5: the visibility of `VerifiedIntent`/`VerifiedCart` is provisional.** If nothing outside the package ever takes one, they may not need exporting at all, and the package's exported surface becomes a single post-check type. That would shrink 3a's exports and change `TestExportedAPI_OnlyVerifyParses` and ADR-130's consequence. Don't treat them as a stable interface.
      - The schema `$defs` → Go type mapping in `TestSchema_MatchesTypes` is stated, not derived by capitalising, and the set of object `$defs` must equal it.
      - Review nits N1–N3 applied; N1 as a reflection check, not a softened comment ("we've now watched seven conventions fail").
    - **As built (2026-12-31):** new `gateway/internal/mandate/verified.go` (`VerifiedIntent`, `VerifiedCart`: unexported `m`, `s Signed`, `ok`; 12 and 13 value-receiver getters incl. `Signed()`; `Payees()`/`Items()` return `slices.Clone`). `VerifyIntent`/`VerifyCart` return `(Verified*, error)`, the zero value on every error. `Signed` moved into the verified type rather than returned beside it, so a digest can't travel with the wrong mandate (Claude's call; subtask 4 compares `c.IntentDigest()` with `in.Signed().Digest`). `doc.go`'s prose guard replaced by the type rule. Tests (`verified_test.go`): `TestVerified_NoExportedFields`, `_GetterPerField` (name, type **and value** of each getter; vectors' same-typed fields must differ), `_ReferenceGettersCopy`, `_ReturnedTypesHoldOnlyValues`, `_JSONCantWrite` (v1 and v2), `_ZeroValueNotOK` (zero literal, failed signature, signed-but-unparseable, both entry points); `TestExportedAPI_OnlyVerifyParses` now requires methods on verified types to be value-receiver getters with no arguments. `TestSchema_MatchesTypes` pins the object `$defs` set both ways. No dependency, no migration, nothing outside the package used the old types.
    - **Verify (2026-12-31):** `make lint test-cold` green, Docker required (`STRATA_REQUIRE_DOCKER=1`); mandate package 47 tests with `-race`. ~30 mutants across build, verify and review, all red (design (c) itself red on `NoExportedFields` and `JSONCantWrite`). Bench (Apple M5, `BenchmarkVerifyCart`, 2000×): p99 0.12–0.13 ms. **Local figure only, not AC7's** (subtask 7 measures that with `make bench`), as a reference point against the 3 ms budget.
    - **Review (2026-12-31):** 0 blockers, 4 shoulds, 5 nits; all applied. S1 a getter returning the wrong same-typed field (`AgentID` → `PayerAccountID`) survived: values now pinned. S3 the parse-error path's `ok` was untested. S2/S4 comments stated subtask 5's design, or ADR-130 text not yet written, as present fact (Friction Log).
    - **AC mapping:** no AC is ticked by 3a; AC3 still met by its tests, AC2/AC4 are 3b's.
  - [x] **3b. Nonce store and expiry** (AC2, AC4). Plan from 2026-12-30, reshaped by these decisions:
    - **Decisions (Ivan, 2026-12-30):**
      3. **Separate lifetimes:** an intent may live up to 24 h; a cart is a purchase being executed now and lives minutes. Clock skew 30 s. Retention is cart max lifetime + 2 × skew (minutes), so the Redis memory concern goes away. Exact cart lifetime set at 3b's planning.
      4. **Only the cart nonce is single-use; intents aren't claimed.** An intent is a permission, not an effect: replaying one moves no money, and the cart's nonce stops cart replay. A single-use intent would make threat-model attack 3 (six £40 purchases against a £50 cap) impossible by construction and P3's split-purchase detection dead code. A stolen intent paired with an attacker's cart fails subtask 4's key-binding check. The intent is bounded by its expiry and by `max_amount` against accumulated spend, which is what P3 measures. Drop the `intent:` prefix; amends ADR-130 §5.
      5. **Per-mandate expiry here, and subtask 4's chain check as an addition, not a replacement.** §4(v)'s "checked once" means don't re-check the same thing in several layers.
      6. **Leaning (confirm at 3b): accept the fail-closed cost** of a nonce burned by a failed downstream step or a timed-out SET that landed. A client retrying with the same Idempotency-Key gets the stored response and never reaches the nonce check (subtask 5). The Lua option is moot with one nonce; a per-request token would import `lock.go`'s complexity.
    - **Decisions at 3b's planning (Ivan, 2026-12-31):**
      1. **Cart max lifetime 10 min; intent 24 h; skew 30 s; bounds inclusive in whole seconds.** Retention = 10 min + 2 × 30 s = 660 s, by the derived rule.
         - **Named consequence: the cart's lifetime bounds human review.** P3's review queue sits inside the cart's lifetime, so a flagged payment must be approved before the cart expires. If review takes 20 minutes, that cart can't proceed, and the agent presents a fresh cart. This is intended: "buy this now" shouldn't be executable half an hour later because a human dithered. P3 designs its queue around it, and doesn't discover it.
         - **Found while building (Claude, 2026-12-31):** comparing a truncated `now.Unix()` with the end of the window would accept a cart for up to 1 s after `expires_at + skew`, past the 660 s retention, when its nonce may be gone. So the window's end compares `now` rounded **up** and its start `now` rounded down. The window is then exactly `[issued_at − skew, expires_at + skew]` and 660 s holds (`TestCheckWindow_EndRoundsUp`, `TestCheckCart_RetentionCoversWindow`). This replaces the "up to 1 s more lenient" accepted at planning.
         - **Amended at review B1 (Ivan, 2026-12-31): retention is 690 s, the window plus a margin of `ClockSkew`.** With 660 s the margin was zero. The window is judged on the gateway's `now`, but the TTL starts when the SET lands in Redis. So a claim at the window's first instant and a replay at its last, with the replay's SET landing milliseconds later than the first one's had, would find the key gone. Across gateways the gap also includes their clock offset. `NonceRetention = CartMaxLifetime + 2 × ClockSkew + retentionMargin`, where `retentionMargin = ClockSkew`. Assumed, and stated in the code: gateways' clocks agree within 30 s, and `now` is read for the decision. `TestCheckCart_RetentionCoversWindow` asserts window + margin ≤ retention and margin ≥ `ClockSkew`; the zero-margin and 1 s mutants are red.
      2. **Decision 6 settled: (b), a per-call token (`SET NX GET`), not accepting the cost.** The reason isn't DoS. Accepting it breaks AC5: `ErrReplayed` for "the store may or may not have recorded this" reports an authorisation failure for an availability problem. It is also the bug already fixed once at SPEC-002 8b-iii should 1, where a dropped connection after the SET applied made a request see its own token and report not-acquired. **Token scope:** it lives for a single call. go-redis's internal retry resends that call's command, so it reproduces the token. A client retry is a new call with a new token and correctly gets `ErrReplayed`, because it is a replay. The code comment says so, so nobody widens the token's lifetime. The fail-closed cost of a nonce burned by a failed downstream step stays, as decision 6 described.
      3. **Unexported until subtask 5:** `checkCart`, `checkIntent`, `nonceStore`. **AC2 and AC4 are not ticked**, following AC3's pattern: what is proven at the mandate level is recorded with test names, and the payment-path wiring comes at 5.
      4. **Nonce scope: the agent identified by the verified signing key.** Key `nonce:cart:<agent>:<nonce>`. A global scope reintroduces a cross-agent DoS: agent B signs its own cart with a nonce observed from A, submits first, and A's genuine cart comes back as a replay. A scope by kid resets on rotation, so from subtask 9 an agent could replay its old nonces by rotating its key. The agent survives rotation. **The agent comes from the verified key's record, never the payload's `agent_id`.** With one hard-coded key both look the same, which is why reading the payload now would only fail at subtask 8. So the key-to-agent lookup is written now (`Verifier.key`, returning one value). Shape (Ivan, 2026-12-31): `NewVerifier(kid, pub, agent)`, refusing `uuid.Nil`, and `Signed.AgentID`, which subtask 4's authority check also reads. This is a Registry interface change to MandateVerifier. Amends ADR-130 §5.
    - From the plan: `NonceStore` interface in `mandate` (no go-redis import), `RedisNonces` in `idem` with `SET NX EX`, failing **closed** with a fixed-text `ErrNonceStoreUnavailable` (not ADR-119's fail-open pattern); `CheckCart` takes a `VerifiedCart` and refuses `!ok`; boundary tests at `expires_at` = now − skew, `issued_at` = now + skew, lifetime = max, each ±1 s; 32-way concurrent claim gives exactly one success.
    - **As built (2026-12-31):**
      - New `gateway/internal/mandate/fresh.go`:
        - consts `ClockSkew` 30 s, `IntentMaxLifetime` 24 h, `CartMaxLifetime` 10 min, `NonceRetention` = cart max + 2 × skew + `retentionMargin` (`ClockSkew`) = 690 s;
        - unexported `nonceStore` (`Claim(ctx, key, ttl) (bool, error)`), `checkIntent(now, VerifiedIntent)` (claims nothing), `checkCart(ctx, store, now, VerifiedCart)` (`!ok` → window → claim, key `cart:<Signed().AgentID>:<nonce>`), `checkWindow` (start compares `now` rounded down, end rounded up);
        - six fixed-text sentinels in `mandate.go`: `ErrNotVerified`, `ErrLifetimeTooLong`, `ErrNotYetValid`, `ErrExpired`, `ErrReplayed`, `ErrNonceStoreUnavailable`;
        - a store error with the caller's ctx ended returns `ctx.Err()`, not unavailable (review S3).
      - **Key → agent (decision 4):** `NewVerifier(kid, pub, agent)` refuses `uuid.Nil`; `Verifier.key(kid)` is the one lookup subtask 8 replaces; `Signed{KeyID, AgentID, Digest}`, with `AgentID` from the key record.
      - New `gateway/internal/idem/nonce.go`: `RedisNonces`, `NewRedisNonces(rdb) (*RedisNonces, error)`, which refuses a client without `ContextTimeoutEnabled`.
        - `Claim` does `SET nonce:<key> <per-call token> NX EX <ttl> GET` under `redisCallTimeout` (50 ms) and fails **closed**.
        - It returns fixed-text `ErrNonceStore`, never go-redis's error, and refuses a ttl under 1 s (go-redis sends no expiry for ≤ 0).
      - `BenchmarkCheckCart` added to `make bench`. `doc.go` has a "Freshness and replay" section.
      - 9 files: `verify.go`/`verify_test.go` were added to the plan's 8 by decision 4.
    - **Verify (2026-12-31):** `make lint test-cold` green, Docker required. Scoped tests: `mandate` and `idem` with `-race`, 155 PASS including subtests, 0 skips.
      - **Mutants:** 21, each red on a named test. Five were first run as non-compiling variants (unused variables, a vet format error) and re-run as compiling ones before being counted.
      - **The own-token mutant survived once.** The test's retry hook stopped on the first reply's `redis.Nil`, which go-redis returns as an error, so the test never retried. The hook was fixed.
      - **Bench** (Apple M5, `BenchmarkCheckCart`: verify plus Redis claim, 2000× × 5): p50 0.136 ms, p99 0.16–0.21 ms, max 0.38 ms. **Local figure only, not AC7's.**
    - **Review (2026-12-31):** 1 blocker, 7 shoulds, 6 nits.
      - **B1, zero retention margin:** fixed by `retentionMargin`, 690 s (decision 1 amendment above).
      - **Applied:** S2–S6 and N1–N6.
      - **Carried:**
        - **S1:** `Claim` repeats `tryLock`'s SET NX GET body; a shared helper would touch `lock.go`, outside this plan.
        - **S7:** AC2 depends on Redis keeping keys for their TTL; recorded as an ADR-130 consequence.
    - **AC mapping:** no AC is ticked (decision 3); the mandate-level part is recorded under AC2, AC4 and AC5.
    - **⚠ For subtask 5:**
      - Read `now` once, for the decision.
      - Run subtask 4's subset and binding checks **before** `checkCart`, or a cart they refuse uses up its nonce.
      - Map `ErrReplayed`, `ErrNonceStoreUnavailable` and a ctx error to distinct outcomes.
      - Wire one shared client (`ContextTimeoutEnabled`) into `NewRedisNonces`.
    - **Found in CI after merge (2026-12-31, on subtask 4's PR): a burst sheds as unavailable.** `TestCheckCart_ConcurrentClaimOnce` failed in CI: 1 accepted, 15 replays, 16 `ErrNonceStoreUnavailable`. Locally it had never failed.
      - **Ivan's hypothesis, disproved:** pool waiting. The runner (16 GB, so GitHub's 4-vCPU Linux runner) gives go-redis a default pool of 10 × 4 = 40, larger than the 32 claims. A pool pinned to 4 didn't reproduce it locally either: round trips are sub-millisecond.
      - **Cause:** each test gets a fresh client with no connections, and Redis had become ready a second before. Each of the 32 claims dialed a new connection inside `Claim`'s 50 ms. go-redis dials on a background context but the caller waits only until its own deadline (`internal/pool/pool.go` `queuedNewConn`, v9.22.0), and the new connection's handshake runs on the caller's context.
      - **Confirmed locally:** with a dialer slowed to 60 ms, a cold pool sheds all 32 and a warmed pool sheds none. Inferred, not measured: CI's actual dial times.
      - **Fix (Ivan):** the test is split. `TestCheckCart_ConcurrentClaimOnce` warms a pool of 64 first (checked) and keeps the strict 1 + 31. The new `TestCheckCart_BurstShedsAsUnavailable` pins the shedding on purpose, for a cold dial and for pool waiting (pool 4, 10 ms per command): at most one accepted, every other a replay or unavailable, at least one unavailable. The 50 ms budget is unchanged: it exists so a stalled Redis can't eat the request deadline. Mutants red: fail open; unavailable reported as replay; a warm loop opening fewer connections than it checks for.
      - **Second CI run (2026-12-31): the warm-up's own guard fired.** "warm: 31 connections in the pool, want at least 32". 32 concurrent PINGs don't guarantee 32 distinct connections: one that finishes first returns its connection and a later one reuses it. `warmPool` now holds each connection (`rdb.Conn()`) until all n are open, then returns them; go-redis's `StickyConnPool.freeConn` puts a healthy one back with `Put`. It checks `IdleConns ≥ n`. Mutant red: releasing each connection before opening the next leaves 1 idle, and the count catches it. The guard reported that it couldn't do its job, rather than letting the burst dial again.
      - **Production consequence, a capacity characteristic, not a bug:** a burst that needs new connections (gateway start, or after go-redis closes connections idle for 30 min) or more connections than the pool has gets claims refused as unavailable. The path fails closed, so legitimate payments are refused. The rule is now in `gateway/CLAUDE.md`, with the 10b-i instance; the decision is subtask 5's; P6 measures it.
- [x] 4. Cart ⊆ intent subset check, with the failing field named in the reason code (AC1).
  - **Semantic comparison of two parsed mandates, field by field, not canonicalisation** (open question 1, consequence 1).
  - **Binding checks (Ivan, 2026-11-26; ADR-130).** `intent_digest` binds the cart to the exact signed intent bytes, so a cart can't be paired with a different version of its intent. But the digest binds **content, not the actor**: a cart signed by agent B could reference agent A's intent by digest. So this step also checks, each with its own reason code and a test that fails when the check is removed:
    1. **The key that signed the cart belongs to the agent named in the intent.** This is the real authority check. The cart's `agent_id` is defence in depth: it must equal both the signing key's owner and the intent's `agent_id`.
    2. Cart `amount` ≤ intent `max_amount`.
    3. Cart `currency` = intent `currency` (otherwise a cart in a weaker currency runs against a GBP ceiling).
    4. Cart `payee_account_id` ∈ intent `payees`.
    5. **The effective expiry is the earlier of the two,** ~~computed once as a derived value (`min(intent.expires_at, cart.expires_at)`) and checked once~~, not two independent checks (the open-question-3 lesson).
       - **Amended at 4 (Ivan, 2026-12-31): refuse, don't clip.** The chain refuses a cart whose `expires_at` is later than its intent's. Each mandate's own window is checked once, by `checkIntent` and `checkCart` (3b). For a pair the chain accepts, the earlier of the two is therefore the cart's expiry, and no `min()` is computed. Clipping would silently shorten a cart's validity without the agent ever learning its cart was inconsistent with its intent; refusing fails loudly and says what to fix. Pinned by `TestCheckChain_EachCheckRefuses` ("cart expires with the intent", "cart outlives the intent by 1 s"). ADR-130 consequence "Built at SPEC-003 subtask 4".
  - **Takes `VerifiedIntent` and `VerifiedCart`, and refuses either with `ok` unset,** with its own test (3a). Per-mandate expiry is 3b's; this step adds the relationship (cart expiry no later than intent expiry) on top of it, not instead (decision 5 at 3b).
  - **Decisions at planning (Ivan, 2026-12-31, "go" with five additions):**
    1. **`intent_digest` is checked first, as the precondition:** until it holds, the cart hasn't committed to this intent, and every later check compares against an intent it never referenced. A plain comparison is correct: both sides arrive with the request, so there is no secret to leak.
    2. **Unexported `checkChain`,** as in 3b, until 5 designs the post-check type. AC1 not ticked.
    3. **Plain fixed-text sentinels, for redaction first:** a field-error type invites carrying the offending value, and mandate content must not reach error text (AC6). The closed set for 5's mapping is secondary.
    4. **Expiry stated precisely:** see bullet 5's amendment.
    5. **Deferred:** who signed the intent (subtask 8, with key ownership); the composed check-then-claim function (subtask 5); cart `issued_at` ≥ intent `issued_at`, recorded under subtask 8 as a required check with its trigger.
    - Order of 2 before 3: an unauthorised key reports the authority error even if the body copies the intent's agent; reversed, it would read as a body inconsistency.
  - **As built (2026-12-31):**
    - New `gateway/internal/mandate/chain.go`: unexported `checkChain(in VerifiedIntent, c VerifiedCart) error`. It is pure: no store, ctx or clock. Order: (0) `ok` → (1) `intent_digest` = hex of `in.Signed().Digest` → (2) `c.Signed().AgentID` = intent `agent_id` → (3) cart `agent_id` = its signer → (4) currency → (5) amount ≤ `max_amount` (inclusive, int64 minor units) → (6) payee ∈ `payees` → (7) cart `expires_at` ≤ intent `expires_at` (inclusive).
    - Seven fixed-text sentinels in `mandate.go`: `ErrIntentDigestMismatch`, `ErrAgentNotAuthorised`, `ErrCartAgentMismatch`, `ErrCurrencyMismatch`, `ErrAmountExceedsMax`, `ErrPayeeNotAllowed`, `ErrCartOutlivesIntent` (an additive Registry interface change, approved at planning). `doc.go` has a "Chain binding" section, and the stale "subtask 4 doesn't exist yet" comments in `fresh.go`/`verify.go` were reworded.
    - New `chain_test.go`: variants of the committed vectors are edited and re-signed in the test with the TEST-ONLY keys. Nothing was added to `testdata/`.
    - 7 files, as planned.
  - **Verify (2026-12-31):** `make lint test-cold` green (run again after the review fixes). Scoped `mandate` with `-race`: 145 PASS, 0 skips (Redis tests ran via testcontainers).
    - **Mutants:** 22, each red on a named test: each check removed; only one `ok` checked (×2); `>`→`>=` on amount and expiry; first payee only; the sentinel wrapped with its value; 2↔3 and 4↔5 swapped; check 1 moved after each of checks 2–7 (6, added at review S2).
    - **Bench** (throwaway, via `-overlay`, not in the repo; Apple M5): `checkChain` 40–45 ns/op, 2 allocs (the hex encode). Local figure only, not AC7's.
  - **Review (2026-12-31):** 0 blockers, 4 shoulds, 4 nits. All applied (Ivan).
    - **S2:** nothing pinned "digest first": moving check 1 to the end stayed green. Ivan strengthened the proposed test: a pair that fails *every* check at once, so the test pins the position absolutely, not relative to one neighbour (`TestCheckChain_DigestReportedFirst`).
    - **S1:** a wrong "why" in a test comment (zero values would have gone red, for the wrong reason).
    - **S3:** three comments described 5's wiring in the present tense; now conditional.
    - **S4:** §4(v) realised as a refusal, recorded in ADR-130 and bullet 5 above.
    - **N1:** edits captured the parent `t`, so a failed edit reported "FailNow on a parent" instead of the missing string. Now each subtest passes its own `t`, demonstrated with a broken edit.
    - **N2:** the comparison's reason is now the canonical-form rule (`unmarshalID`, `validCurrency`, `validDigest`).
    - **N3, N4:** test citation, line wrap.
  - **AC mapping:** AC1 met at mandate level, not ticked (decision 2); recorded under AC1.
  - **⚠ For subtask 5:** run verify → `checkIntent` → `checkChain` → `checkCart`, the claim last, so a cart the chain refuses never uses up its nonce. Map each chain sentinel to its own reason code.
- [ ] 5. `decisions` record and the closed reason-code set; wired into the payment path so a refusal is recorded and a payment is not created. Fail-closed behaviour and its distinct codes (AC5). Log canary test (AC6).
  - **Order (from 3b and 4, Ivan, 2026-12-31):** verify → `checkIntent` → `checkChain` → `checkCart`. The nonce claim is last, so a cart refused by any earlier check never uses up its nonce. Each of `checkChain`'s seven sentinels gets its own reason code (AC1).
  - **Decide the nonce store, not a mitigation (Ivan, 2026-12-31, after 3b's CI finding).** The fail-closed nonce check makes Redis load-bearing for payment availability: Redis down or slow now means payments refused. That reverses P1's choice in ADR-119, where the lock fails open because PostgreSQL holds the guarantee. It is defensible for an authorisation check (a nonce that can't be checked is a replay that can't be ruled out), but it is an architectural change (ADR-130 consequence). Elsewhere PostgreSQL holds the guarantees (ADR-118, ADR-120, ADR-123) and Redis, where it appears, is an optimisation (ADR-119). The nonce store breaks that pattern by making Redis the only guarantee for an authorisation property. This subtask is where the nonce check meets the payment transaction, so the question can be answered here.
    - **Option to weigh: claim the nonce as a row in the payment's SERIALIZABLE transaction,** with a unique constraint on (agent, nonce), as `idem` does for idempotency keys. If it works, in one move it:
      - makes a refused cart roll back its claim, which dissolves 3b decision 6's burned-nonce cost;
      - removes the per-call-budget exposure, because there is no separate store call;
      - removes the per-call token and lost-reply handling built at 3b;
      - puts the guarantee where every other guarantee in the system lives.
    - **Its costs:** expiry needs a sweep, not a TTL; 3b's `RedisNonces` becomes a fast path or goes away; the claim's cost moves into the payment transaction (measure it against the budgets).
    - **If Redis stays the store, the targeted mitigation for 3b's finding is `MinIdleConns`** (connections opened ahead, so no claim dials inside its budget). **An ADR-127-style concurrency bound does not fix it:** the problem is that each call must dial, not that too many calls run at once. Four bounded calls on a cold pool still make four dials inside four budgets. The bound addresses only the pool-wait half.
  - **Outside consumers get a post-check type, not a bare `Verified*`** (Ivan, 2026-12-31, at 3a): decide the mechanism here, and whether `VerifiedIntent`/`VerifiedCart` stay exported (see 3a's ⚠).
  - **Append-only from day one** (open question 5): no updates, no deletes, enforced by the package that owns the table. **No `prev_hash` or `seq` columns:** P5 adds the chain columns in its own migration, which is only meaningful because the rows underneath were never mutable.
- [ ] 6. Wire the console's Decisions screen and detail drawer to the real gateway for this path only; update the prototype notice's positive list (AC9).
  - **Before any screenshot (scheduled here by Ivan, 2026-12-31, from the Queued list at carry 2):** (i) `.claude/settings.json` and the Repo Kit template, `pnpm` → npm; (ii) the demo-owner rename in `console/src/api/mock` (SPEC-002 18 review N6; Ivan's edit, denied to Claude). Both block a console screenshot, and this is where the console first shows real data, the first screenshot worth taking for the demo and marketing material.
- [ ] 7. `make demo`: the prompt-injected cart refused end to end (AC8). Record the first `make bench` figure for AC7.

**Completing P2 (subtasks 8 onward).**
- [ ] 8. Agent registry: registration and key storage, replacing the hard-coded key from subtask 2.
  - **Required check, triggered here (Ivan, 2026-12-31, at 4): cart `issued_at` ≥ intent `issued_at`.** It is unexploitable while one key signs both mandates. It stops being unexploitable once this subtask lets the intent be signed by the user and the cart by the agent: a user authorising spending from tomorrow could have an agent present a cart today, and nothing would catch it. Deferring was safe until now because 3b's not-yet-valid check on the intent itself (`checkIntent`) refuses an intent whose `issued_at` is more than `ClockSkew` in the future, which limits the damage. Add it to `checkChain` with its own sentinel and boundary tests.
  - **Also decide here:** who may sign an intent (whether its `Signed().AgentID` must equal its `agent_id`, or a payer key signs it). Deferred from 4.
- [ ] 9. Key rotation and the revocation list (AC10).
- [ ] 10. Merchant identity binding (AC11, attack 4).
- [ ] 11. Category scope in the intent mandate (AC12, attack 6).
- [ ] 12. RFC 9421 HTTP Message Signatures on agent requests.
- [ ] 13. AP2 adapter behind the internal interface, plus the shared adapter contract suite (AC13).
- [ ] 14. Visa TAP adapter against the same contract (AC13).
- [ ] 15. Attacks 1, 2, 4 and 6 as harness scripts, run in CI.
- [ ] 16. `payments.mandate_id` becomes non-nullable; the OpenAPI file and the budget measurement are brought up to date.

## Open questions
- [x] 1. **Canonicalisation.** Our own canonical JSON, or JCS (RFC 8785)? JCS is specified and citable, which is worth something in a dissertation; our own is less code. Affects every signature in the phase, so decide before subtask 1.
  - **Answer (Ivan, 2026-11-26): neither. The question is malformed; the answer removes the problem rather than choosing between its options.** Mandates are carried as **JWS with the payload as the exact received bytes**: base64url of the literal JSON, **verified before parsing**. Then there is nothing to canonicalise. Canonicalisation is only needed when a parsed object is signed and re-serialised, and that step produces the worst class of signature bug: two implementations disagreeing on number formatting, key order, Unicode escaping or duplicate keys, so a signature verifies intermittently depending on the data. **Verify over the bytes, then parse. Never re-serialise for verification.** P2's deliverables already name JWS, and AP2 v0.2 is SD-JWT, which is JWS-based, so this is also the interop-friendly path for subtask 13.
  - **Consequence 1:** the subset check (subtask 4) compares two parsed mandates field by field. That is semantic comparison, not canonicalisation: don't reach for a canonical form to do it.
  - **Consequence 2:** if a future adapter genuinely requires signing a parsed object, use RFC 8785 (JCS) then, because it is specified and has test vectors. Never hand-roll one.
- [x] 2. **Key material in tests.** Fixed test vectors committed to the repository, or generated per run? Fixed vectors are reproducible and citable; generated ones can't accidentally become a real key. Recommend fixed, clearly marked, generated by a committed script.
  - **Answer (Ivan, 2026-11-26): fixed test vectors, committed, generated by a committed script, marked unmistakably test-only.** Reproducible and citable, and a committed generator means nobody is tempted to paste in a real key.
- [x] 3. **Nonce retention versus mandate expiry.** The nonce must outlive the mandate it protects or replay becomes possible in the gap. State the relationship as an inequality, not two independent constants — the lesson from the two 15 s values in SPEC-002/10a-ii-b.
  - **Answer (Ivan, 2026-11-26): one derived constant, not two.** Nonce retention is **derived in code** as maximum mandate lifetime plus twice the clock-skew tolerance, with an assertion that it holds. Not two independent constants and a comment saying "keep these in step": that is the failure from the two 15-second values in SPEC-002/10a-ii-b, and here the consequence would be a replay window rather than a drifting comment.
- [x] 4. **Mandate content and the Data Management Plan.** Mandates carry merchant names, item descriptions and amounts. Synthetic only (ADR-105), but the DMP and Ethics Answers should say so explicitly before this phase's data exists, as the source-IP line did.
  - **Answer (Ivan, 2026-11-26): do the Data Management Plan edit in the same step as subtask 1, before any mandate data exists.** State synthetic-only explicitly in the DMP (mandates carry merchant names, item descriptions and amounts) and check Ethics Answers agrees, as was done for the source-IP line.
- [x] 5. **Where the decision record goes at P5.** The plain `decisions` table here becomes the hash-chained audit in P5. Decide now whether P5 migrates this table or writes a new one, so subtask 5 doesn't design something P5 has to throw away.
  - **Answer (Ivan, 2026-11-26): the one thing that cannot be retrofitted is immutability.** The `decisions` table is **append-only from day one**: no updates, no deletes, enforced by the package that owns it. **No unused `prev_hash` or `seq` columns now:** dead schema invites someone to fill it in wrongly. P5 adds the chain columns in its own migration, and it can only do that meaningfully if the rows underneath were never mutable. Recorded in subtask 5's note so P5 doesn't inherit a surprise.
- [x] 6. **SPEC-002 stretch.** Subtasks 12 (Stripe) and 13 (OpenTelemetry) left P1 (Ivan, 2026-11-19, closing SPEC-002 Q6): Stripe is gated on SPEC-002 Q5 and Q10 and is now optional and late; OpenTelemetry lands immediately before P6, where its instrumentation is used. Confirm nothing in P2 depends on either.
  - **Answer (Ivan, 2026-11-26): confirmed, nothing in P2 depends on Stripe or OpenTelemetry.** Both left P1 on 2026-11-19.
