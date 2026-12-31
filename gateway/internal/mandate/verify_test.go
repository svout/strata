package mandate

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// SPEC-003 subtask 2: Ed25519 verification over the received payload bytes,
// before parsing (ADR-130), with distinct errors for malformed and
// unauthorised mandates (AC3).

var update = flag.Bool("update", false, "rewrite the TEST-ONLY key and JWS vectors in testdata")

// The test keys are derived from public labels, so anyone can recompute
// them: they are plainly not secret, and can't be mistaken for real keys
// (SPEC-003 open question 2). testKid's key signs the committed vectors;
// the other key is "a wrong key".
const (
	testKid       = "test-only-key-1"
	testSeedLabel = "TEST-ONLY strata mandate key 1"
	testHeader    = `{"alg":"EdDSA","kid":"` + testKid + `","typ":"mandate+jws"}`
)

// testAgent owns testKid's key. It is cart.json's and intent.json's
// agent_id, so the committed vectors are consistent; tests that need the
// payload and the key record to disagree change the payload.
var testAgent = uuid.MustParse("7e570000-0000-4000-8000-00000000c001")

var (
	testPriv  = keyFromLabel(testSeedLabel)
	otherPriv = keyFromLabel("TEST-ONLY strata mandate key 2")
)

func keyFromLabel(label string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte(label))
	return ed25519.NewKeyFromSeed(seed[:])
}

func enc(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// sign builds a compact JWS the way a signer would: the signature is over
// the encoded header, a dot and the encoded payload.
func sign(priv ed25519.PrivateKey, header string, payload []byte) []byte {
	in := enc([]byte(header)) + "." + enc(payload)
	return []byte(in + "." + enc(ed25519.Sign(priv, []byte(in))))
}

func testVerifier(t testing.TB) *Verifier {
	t.Helper()
	v, err := NewVerifier(testKid, testPriv.Public().(ed25519.PublicKey), testAgent)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// segments splits a compact JWS for tests that edit one segment.
func segments(t testing.TB, jws []byte) (h, p, s string) {
	t.Helper()
	parts := strings.Split(string(jws), ".")
	if len(parts) != 3 {
		t.Fatalf("%d segments", len(parts))
	}
	return parts[0], parts[1], parts[2]
}

// generated is what the committed key and JWS vectors must be. Ed25519
// signing is deterministic (TestEd25519_SignIsDeterministic), so the same
// key and payload always give the same JWS.
func generated(t testing.TB) map[string][]byte {
	t.Helper()
	key, err := stdjson.MarshalIndent(struct {
		Note         string `json:"note"`
		Kid          string `json:"kid"`
		SeedLabel    string `json:"seed_label"`
		PublicKeyHex string `json:"public_key_hex"`
	}{
		// No private key material: the tests derive the key from
		// seed_label, so committing the seed would add nothing but a file
		// that looks like a leaked key (review S6).
		Note:         "TEST-ONLY public key. The private key is derived in the tests as Ed25519 from seed SHA-256(seed_label). Never use outside tests.",
		Kid:          testKid,
		SeedLabel:    testSeedLabel,
		PublicKeyHex: hex.EncodeToString(testPriv.Public().(ed25519.PublicKey)),
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{
		"key.json":   append(key, '\n'),
		"intent.jws": sign(testPriv, testHeader, vector(t, "intent.json")),
		"cart.jws":   sign(testPriv, testHeader, vector(t, "cart.json")),
	}
}

// The committed vectors are exactly what the generator above produces, so
// the generator is the committed script open question 2 asks for, and CI
// checks it. Regenerate with: go test ./internal/mandate -run
// TestVectors_Regenerate -update
func TestVectors_Regenerate(t *testing.T) {
	for name, want := range generated(t) {
		path := "testdata/" + name
		if *update {
			// 0o600 is enough: git records only the executable bit.
			if err := os.WriteFile(path, want, 0o600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		// The embedded copy is the file as it was when the test binary was
		// built, which is why an -update run writes and doesn't compare.
		got := jwsVector(t, name)
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from the generator's output; regenerate with -update", path)
		}
	}
}

//go:embed testdata/*.jws testdata/key.json
var signedVectors embed.FS

func jwsVector(t testing.TB, name string) []byte {
	t.Helper()
	b, err := signedVectors.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestVerify_Vectors(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	in, err := v.VerifyIntent(jwsVector(t, "intent.jws"))
	if err != nil {
		t.Fatalf("intent.jws: %v", err)
	}
	c, err := v.VerifyCart(jwsVector(t, "cart.jws"))
	if err != nil {
		t.Fatalf("cart.jws: %v", err)
	}
	if in.MaxAmount() != 50000 || c.Amount() != 3499 || in.Signed().KeyID != testKid || c.Signed().KeyID != testKid {
		t.Fatalf("values wrong: %+v %+v", in, c)
	}
	if !in.ok || !c.ok {
		t.Fatal("a verified mandate has ok unset")
	}
}

// The digest is over the payload bytes as received, so the cart vector's
// intent_digest, made from intent.json's bytes, equals the intent JWS's
// digest (ADR-130 §2).
func TestVerify_DigestIsReceivedBytes(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	in, err := v.VerifyIntent(jwsVector(t, "intent.jws"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := v.VerifyCart(jwsVector(t, "cart.jws"))
	if err != nil {
		t.Fatal(err)
	}
	is, cs := in.Signed(), c.Signed()
	if is.Digest != sha256.Sum256(vector(t, "intent.json")) {
		t.Error("intent digest is not SHA-256 of intent.json's bytes")
	}
	if cs.Digest != sha256.Sum256(vector(t, "cart.json")) {
		t.Error("cart digest is not SHA-256 of cart.json's bytes")
	}
	if c.IntentDigest() != hex.EncodeToString(is.Digest[:]) {
		t.Error("cart's intent_digest is not the intent JWS's digest")
	}
}

// AC3: a tampered body, a wrong key or an absent signature is rejected as
// unauthorised.
func TestVerify_Rejects(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	cart := vector(t, "cart.json")
	good := sign(testPriv, testHeader, cart)
	h, p, s := segments(t, good)

	// Change one payload character mid-segment, staying in the alphabet.
	i := len(p) / 2
	repl := byte('A')
	if p[i] == 'A' {
		repl = 'B'
	}
	tampered := p[:i] + string(repl) + p[i+1:]

	// The same signature bytes with a second spelling: the last character
	// carries 4 unused bits, and setting one keeps the decoded bytes.
	last := strings.IndexByte(b64Alphabet, s[len(s)-1])
	respelt := s[:len(s)-1] + string(b64Alphabet[last|1])

	otherHeader := enc([]byte(`{"alg":"EdDSA","kid":"` + testKid + `"}`))
	unknownKid := `{"alg":"EdDSA","kid":"test-only-key-9"}`

	for name, tc := range map[string]struct {
		in   []byte
		want error
	}{
		"tampered payload":    {[]byte(h + "." + tampered + "." + s), ErrBadSignature},
		"header swapped":      {[]byte(otherHeader + "." + p + "." + s), ErrBadSignature},
		"wrong key":           {sign(otherPriv, testHeader, cart), ErrBadSignature},
		"absent signature":    {[]byte(h + "." + p + "."), ErrBadSignature},
		"signature 63 bytes":  {[]byte(h + "." + p + "." + enc(make([]byte, 63))), ErrBadSignature},
		"signature 65 bytes":  {[]byte(h + "." + p + "." + enc(make([]byte, 65))), ErrBadSignature},
		"signature respelt":   {[]byte(h + "." + p + "." + respelt), ErrBadSignature},
		"unknown kid, signed": {sign(testPriv, unknownKid, cart), ErrUnknownKey},
		// A kid is compared byte for byte: a case variant is another kid.
		"kid in upper case":          {sign(testPriv, `{"alg":"EdDSA","kid":"TEST-ONLY-KEY-1"}`, cart), ErrUnknownKey},
		"payload trailing bits set":  {signedSegments(t, h, respellLast(t, enc(padTo(t, cart, 565)))), ErrMalformed},
		"payload of an empty object": {sign(testPriv, testHeader, []byte(`{}`)), ErrUnsupportedVersion},
	} {
		_, err := v.VerifyCart(tc.in)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	if respelt == s {
		t.Fatal("respelt signature is unchanged: the case tests nothing")
	}
}

const b64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// respellLast sets an unused trailing bit in a segment's last character, so
// the segment decodes (non-strictly) to the same bytes. It fails the test if
// the segment has no unused bits.
func respellLast(t testing.TB, seg string) string {
	t.Helper()
	if len(seg)%4 == 0 { // a whole number of 3-byte groups: every bit is used
		t.Fatal("segment has no unused bits")
	}
	last := strings.IndexByte(b64Alphabet, seg[len(seg)-1])
	return seg[:len(seg)-1] + string(b64Alphabet[last|1])
}

// signedSegments signs already-encoded segments, for inputs a signer could
// produce but sign() wouldn't.
func signedSegments(t testing.TB, h, p string) []byte {
	t.Helper()
	in := h + "." + p
	return []byte(in + "." + enc(ed25519.Sign(testPriv, []byte(in))))
}

// Signed().AgentID is the key record's owner, not the payload's agent_id:
// a cart and an intent whose agent_id names someone else still report the
// key's owner (SPEC-003 3b; Ivan, 2026-12-31). With one hard-coded key the two
// agree in every committed vector, which is why this test changes the
// payload: otherwise reading agent_id would pass unnoticed until subtask 8.
func TestVerify_AgentFromKeyNotPayload(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	other := "7e570000-0000-4000-8000-00000000c999"
	swap := func(name string) []byte {
		b := bytes.Replace(vector(t, name), []byte(testAgent.String()), []byte(other), 1)
		if bytes.Equal(b, vector(t, name)) {
			t.Fatalf("%s: agent_id not found to replace", name)
		}
		return sign(testPriv, testHeader, b)
	}
	c, err := v.VerifyCart(swap("cart.json"))
	if err != nil {
		t.Fatal(err)
	}
	in, err := v.VerifyIntent(swap("intent.json"))
	if err != nil {
		t.Fatal(err)
	}
	if c.AgentID().String() != other || in.AgentID().String() != other {
		t.Fatal("the payload's agent_id was not replaced: the test checks nothing")
	}
	if c.Signed().AgentID != testAgent || in.Signed().AgentID != testAgent {
		t.Fatalf("Signed().AgentID = %s / %s, want the key's owner %s", c.Signed().AgentID, in.Signed().AgentID, testAgent)
	}
}

// The zero Verifier holds no key, so it refuses a validly signed mandate.
func TestVerify_ZeroVerifierRejects(t *testing.T) {
	t.Parallel()
	var v Verifier
	if _, err := v.VerifyCart(jwsVector(t, "cart.jws")); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("err = %v, want ErrUnknownKey", err)
	}
}

// AC3: "could not read it" and "not authorised" are separate classes. Each
// input's error is in its own class and in neither sentinel of the other.
func TestVerify_MalformedAndUnauthorisedDistinct(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	cart := vector(t, "cart.json")
	h, p, _ := segments(t, sign(testPriv, testHeader, cart))
	malformed := map[string][]byte{
		"not a JWS":        []byte("not a jws"),
		"alg none":         sign(testPriv, `{"alg":"none","kid":"`+testKid+`"}`, cart),
		"bad payload JSON": sign(testPriv, testHeader, []byte(`{`)),
	}
	unauthorised := map[string][]byte{
		"wrong key":        sign(otherPriv, testHeader, cart),
		"absent signature": []byte(h + "." + p + "."),
		"unknown kid":      sign(testPriv, `{"alg":"EdDSA","kid":"other"}`, cart),
	}
	for name, in := range malformed {
		_, err := v.VerifyCart(in)
		if !errors.Is(err, ErrMalformed) || errors.Is(err, ErrBadSignature) || errors.Is(err, ErrUnknownKey) {
			t.Errorf("%s: err = %v, want malformed only", name, err)
		}
	}
	for name, in := range unauthorised {
		_, err := v.VerifyCart(in)
		unauthorisedErr := errors.Is(err, ErrBadSignature) || errors.Is(err, ErrUnknownKey)
		if !unauthorisedErr || errors.Is(err, ErrMalformed) || errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want unauthorised only", name, err)
		}
	}
}

// ADR-130 §3: the header rules, one case per rule. Each input is validly
// signed with the right key, so only the header rule can refuse it.
func TestVerify_HeaderRules(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	cart := vector(t, "cart.json")
	k := `"kid":"` + testKid + `"`
	for name, header := range map[string]string{
		"alg missing":      `{` + k + `}`,
		"alg none":         `{"alg":"none",` + k + `}`,
		"alg HS256":        `{"alg":"HS256",` + k + `}`,
		"alg lower case":   `{"alg":"eddsa",` + k + `}`,
		"alg padded":       `{"alg":"EdDSA ",` + k + `}`,
		"alg not a string": `{"alg":1,` + k + `}`,
		"alg null":         `{"alg":null,` + k + `}`,
		"alg duplicated":   `{"alg":"EdDSA","alg":"EdDSA",` + k + `}`,
		"alg case variant": `{"ALG":"EdDSA",` + k + `}`,
		"kid missing":      `{"alg":"EdDSA"}`,
		"kid empty":        `{"alg":"EdDSA","kid":""}`,
		"kid null":         `{"alg":"EdDSA","kid":null}`,
		"kid 65 bytes":     `{"alg":"EdDSA","kid":"` + strings.Repeat("k", maxKidBytes+1) + `"}`,
		"kid with a space": `{"alg":"EdDSA","kid":"test only"}`,
		"kid with a slash": `{"alg":"EdDSA","kid":"test/key"}`,
		"crit":             `{"alg":"EdDSA",` + k + `,"crit":["exp"]}`,
		"other member":     `{"alg":"EdDSA",` + k + `,"x5u":"https://example.invalid"}`,
		"typ JWT":          `{"alg":"EdDSA",` + k + `,"typ":"JWT"}`,
		"typ empty":        `{"alg":"EdDSA",` + k + `,"typ":""}`,
		"typ null":         `{"alg":"EdDSA",` + k + `,"typ":null}`,
		"not an object":    `["EdDSA"]`,
		"not JSON":         `alg=EdDSA`,
		"trailing data":    `{"alg":"EdDSA",` + k + `}{}`,
		"unknown nested":   `{"alg":"EdDSA",` + k + `,"x":[[[[1]]]]}`,
	} {
		if _, err := v.VerifyCart(sign(testPriv, header, cart)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
	// typ is optional: without it the mandate verifies.
	if _, err := v.VerifyCart(sign(testPriv, `{"alg":"EdDSA",`+k+`}`, cart)); err != nil {
		t.Errorf("header without typ: %v", err)
	}
}

// A kid of maxKidBytes is accepted at both NewVerifier and in a header, and
// the longest plain header (no whitespace or escapes) fits in
// maxHeaderBytes, as the constant's comment says.
func TestHeader_LongestPlainFits(t *testing.T) {
	t.Parallel()
	kid := strings.Repeat("k", maxKidBytes)
	v, err := NewVerifier(kid, testPriv.Public().(ed25519.PublicKey), testAgent)
	if err != nil {
		t.Fatal(err)
	}
	header := `{"alg":"EdDSA","kid":"` + kid + `","typ":"` + Typ + `"}`
	if len(header) != 108 || len(header) > maxHeaderBytes {
		t.Fatalf("longest header is %d bytes, the comment says 108 (cap %d)", len(header), maxHeaderBytes)
	}
	if _, err := v.VerifyCart(sign(testPriv, header, vector(t, "cart.json"))); err != nil {
		t.Fatalf("longest header: %v", err)
	}
}

func TestNewVerifier_Rejects(t *testing.T) {
	t.Parallel()
	pub := testPriv.Public().(ed25519.PublicKey)
	for name, tc := range map[string]struct {
		kid   string
		pub   ed25519.PublicKey
		agent uuid.UUID
	}{
		"empty kid":      {"", pub, testAgent},
		"kid 65 bytes":   {strings.Repeat("k", maxKidBytes+1), pub, testAgent},
		"kid with space": {"a b", pub, testAgent},
		"nil key":        {testKid, nil, testAgent},
		"short key":      {testKid, pub[:31], testAgent},
		"long key":       {testKid, append(bytes.Clone(pub), 0), testAgent},
		"no agent":       {testKid, pub, uuid.Nil},
	} {
		if v, err := NewVerifier(tc.kid, tc.pub, tc.agent); err == nil || v != nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The JWS's shape and alphabet. CR and LF are tested in every segment:
// Strict decoding skips them (TestBase64_StrictIgnoresNewlines), so only
// base64URLAlphabet refuses them.
func TestVerify_Shape(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	h, p, s := segments(t, jwsVector(t, "cart.jws"))
	mid := func(seg, ins string) string { return seg[:len(seg)/2] + ins + seg[len(seg)/2:] }
	for name, in := range map[string]string{
		"empty":            "",
		"one segment":      h,
		"two segments":     h + "." + p,
		"four segments":    h + "." + p + "." + s + "." + s,
		"empty header":     "." + p + "." + s,
		"LF in header":     mid(h, "\n") + "." + p + "." + s,
		"CR in payload":    h + "." + mid(p, "\r") + "." + s,
		"CRLF in sig":      h + "." + p + "." + mid(s, "\r\n"),
		"padding":          h + "=." + p + "." + s,
		"standard base64":  h + "." + mid(p, "+") + "." + s,
		"space in payload": h + "." + mid(p, " ") + "." + s,
	} {
		if _, err := v.VerifyCart([]byte(in)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
}

// The carried test from subtask 1's review: a payload that fails
// verification is never parsed, for either mandate type. Each payload would
// be refused by its parser with that parser's own error, and is signed with
// the wrong key; through the real VerifyIntent and VerifyCart, all must give
// ErrBadSignature. Parsing before verifying would return the parse error
// instead.
func TestVerify_BeforeParse(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	cart, intent := vector(t, "cart.json"), vector(t, "intent.json")
	type entry struct {
		parse  func([]byte) error
		verify func([]byte) error
	}
	entries := map[string]entry{
		"cart": {
			parse:  func(b []byte) error { _, err := parseCart(b); return err },
			verify: func(b []byte) error { _, err := v.VerifyCart(b); return err },
		},
		"intent": {
			parse:  func(b []byte) error { _, err := parseIntent(b); return err },
			verify: func(b []byte) error { _, err := v.VerifyIntent(b); return err },
		},
	}
	for _, tc := range []struct {
		name     string
		entry    string
		payload  []byte
		parseErr error
	}{
		{"not JSON", "cart", []byte("not json"), ErrMalformed},
		{"too deep", "cart", []byte(`{"a":[[[[1]]]]}`), ErrTooDeep},
		{"version 2", "cart", with(t, cart, `"v":1`, `"v":2`), ErrUnsupportedVersion},
		{"an intent", "cart", intent, ErrWrongType},
		{"invalid field", "cart", with(t, cart, `"GBP"`, `"gbp"`), ErrInvalidField},
		{"not JSON", "intent", []byte("not json"), ErrMalformed},
		{"too deep", "intent", []byte(`{"a":[[[[1]]]]}`), ErrTooDeep},
		{"version 2", "intent", with(t, intent, `"v":1`, `"v":2`), ErrUnsupportedVersion},
		{"a cart", "intent", cart, ErrWrongType},
		{"invalid field", "intent", with(t, intent, `"GBP"`, `"gbp"`), ErrInvalidField},
	} {
		e := entries[tc.entry]
		// Guard: the parser really does refuse this payload with its own
		// error, so the case can tell the two orders apart.
		if err := e.parse(tc.payload); !errors.Is(err, tc.parseErr) {
			t.Fatalf("%s %s: parse err = %v, want %v", tc.entry, tc.name, err, tc.parseErr)
		}
		if err := e.verify(sign(otherPriv, testHeader, tc.payload)); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s %s: err = %v, want ErrBadSignature (parsed before verifying?)", tc.entry, tc.name, err)
		}
	}
}

// A validly signed mandate of the other type is refused by the parser, after
// verification: VerifyCart doesn't accept an intent, nor VerifyIntent a cart.
func TestVerify_TypeConfusion(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	if _, err := v.VerifyCart(jwsVector(t, "intent.jws")); !errors.Is(err, ErrWrongType) {
		t.Errorf("intent as cart: %v, want ErrWrongType", err)
	}
	if _, err := v.VerifyIntent(jwsVector(t, "cart.jws")); !errors.Is(err, ErrWrongType) {
		t.Errorf("cart as intent: %v, want ErrWrongType", err)
	}
}

// padTo pads a JSON object with spaces before its closing brace, to exactly
// n bytes. JSON allows the whitespace, so the meaning is unchanged.
func padTo(t testing.TB, obj []byte, n int) []byte {
	t.Helper()
	obj = bytes.TrimRight(obj, "\n")
	if len(obj) > n || obj[len(obj)-1] != '}' {
		t.Fatalf("can't pad %d bytes to %d", len(obj), n)
	}
	out := append(bytes.Clone(obj[:len(obj)-1]), bytes.Repeat([]byte(" "), n-len(obj))...)
	return append(out, '}')
}

// Each limit at both ends: at the limit the input gets past the check, and
// one over it is ErrTooLarge. The over-limit cases are chosen so that,
// without the check, a different error would come back.
func TestVerify_Limits(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	cart := vector(t, "cart.json")

	// The whole input. Without its check, a dot-less input is ErrMalformed.
	if _, err := v.VerifyCart(bytes.Repeat([]byte("A"), maxCompactBytes)); !errors.Is(err, ErrMalformed) {
		t.Errorf("input of maxCompactBytes: %v, want ErrMalformed", err)
	}
	if _, err := v.VerifyCart(bytes.Repeat([]byte("A"), maxCompactBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("input of maxCompactBytes+1: %v, want ErrTooLarge", err)
	}

	// The header, validly signed: without its check, the +1 case verifies.
	short := []byte(`{"alg":"EdDSA","kid":"` + testKid + `"}`)
	if _, err := v.VerifyCart(sign(testPriv, string(padTo(t, short, maxHeaderBytes)), cart)); err != nil {
		t.Errorf("header of maxHeaderBytes: %v", err)
	}
	if _, err := v.VerifyCart(sign(testPriv, string(padTo(t, short, maxHeaderBytes+1)), cart)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("header of maxHeaderBytes+1: %v, want ErrTooLarge", err)
	}

	// The payload. At the limit it verifies and parses. One over is signed
	// with the wrong key, so without the edge check it would be
	// ErrBadSignature (parseCart's own size check comes after verification).
	if _, err := v.VerifyCart(sign(testPriv, testHeader, padTo(t, cart, MaxPayloadBytes))); err != nil {
		t.Errorf("payload of MaxPayloadBytes: %v", err)
	}
	if _, err := v.VerifyCart(sign(otherPriv, testHeader, padTo(t, cart, MaxPayloadBytes+1))); !errors.Is(err, ErrTooLarge) {
		t.Errorf("payload of MaxPayloadBytes+1: %v, want ErrTooLarge", err)
	}
}

// A verification error's text never contains the input (SPEC-003 AC6): it
// is one of the package's fixed texts.
func TestVerify_ErrorsDontQuoteInput(t *testing.T) {
	t.Parallel()
	const canary = "CANARY7f3a"
	fixed := map[string]bool{}
	for _, e := range []error{ErrTooLarge, ErrMalformed, ErrBadSignature, ErrUnknownKey} {
		fixed[e.Error()] = true
	}
	v := testVerifier(t)
	cart := vector(t, "cart.json")
	h, p, _ := segments(t, sign(testPriv, testHeader, cart))
	for name, in := range map[string][]byte{
		"kid":         sign(testPriv, `{"alg":"EdDSA","kid":"`+canary+`"}`, cart),
		"bad kid":     sign(testPriv, `{"alg":"EdDSA","kid":"`+canary+` x"}`, cart),
		"alg":         sign(testPriv, `{"alg":"`+canary+`","kid":"`+testKid+`"}`, cart),
		"member name": sign(testPriv, `{"alg":"EdDSA","kid":"`+testKid+`","`+canary+`":1}`, cart),
		"signature":   []byte(h + "." + p + "." + canary),
		"segment":     []byte(h + "." + canary + "!." + canary),
	} {
		_, err := v.VerifyCart(in)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), canary) || !fixed[err.Error()] {
			t.Errorf("%s: error %q is not one of the fixed texts", name, err)
		}
	}
}

// Verification counts toward the mandate stage's 3 ms p99 budget (SPEC-003
// AC7): split, decode, Ed25519 verify and parse. Two inputs: the most items
// the limits allow, and the most bytes. Each op is timed, and p50, p99 and
// max are reported alongside ns/op, so make bench yields the p99 AC7 asks
// for; the figure AC7 records is the make bench run at SPEC-003 subtask 7.
// The cases are a slice so the output order is stable.
func BenchmarkVerifyCart(b *testing.B) {
	v := testVerifier(b)
	most := 1
	for len(cartWithItems(b, most+1, strings.Repeat("d", MaxDescriptionBytes))) <= MaxPayloadBytes {
		most++
	}
	for _, c := range []struct {
		name    string
		payload []byte
	}{
		{"max_items", cartWithItems(b, MaxItems, "x")},
		{"max_payload", cartWithItems(b, most, strings.Repeat("d", MaxDescriptionBytes))},
	} {
		in := sign(testPriv, testHeader, c.payload)
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(int64(len(in)))
			var lat []time.Duration
			for b.Loop() {
				start := time.Now()
				_, err := v.VerifyCart(in)
				lat = append(lat, time.Since(start))
				if err != nil {
					b.Fatal(err)
				}
			}
			reportLatency(b, "", lat)
		})
	}
}

// reportLatency reports the p50, p99 and max of lat in milliseconds. A copy
// of payments/bench_test.go's (the second; a third moves it into testutil,
// Registry Test fixtures note).
func reportLatency(b *testing.B, prefix string, lat []time.Duration) {
	b.Helper()
	slices.Sort(lat)
	at := func(p float64) float64 {
		i := max(int(math.Ceil(p*float64(len(lat))))-1, 0)
		return float64(lat[i]) / float64(time.Millisecond)
	}
	b.ReportMetric(at(0.50), prefix+"p50-ms")
	b.ReportMetric(at(0.99), prefix+"p99-ms")
	b.ReportMetric(at(1), prefix+"max-ms")
}

// The package exports no way to turn bytes into a mandate other than
// verifying them (SPEC-003 review N2). It reads the package's own non-test
// source and pins:
//   - the exported functions and methods are exactly the list below, plus
//     the getters on VerifiedIntent and VerifiedCart, so a new exported
//     parser turns this red;
//   - a getter takes no arguments and has a value receiver, so no method on
//     a verified type can accept bytes (or anything else) to parse;
//   - every exported variable is an errors.New sentinel, so a function value
//     such as `var Parse = parseCart` can't slip past the first check.
//
// That the getters are exactly one per field is TestVerified_GetterPerField;
// that code elsewhere can't fill a verified type is TestVerified_*.
func TestExportedAPI_OnlyVerifyParses(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, ".go") && !strings.HasSuffix(n, "_test.go") {
			f, err := parser.ParseFile(fset, n, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		t.Fatal("no source files found: the test would check nothing")
	}
	var funcs, getters, badVars []string
	for _, f := range files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				name := d.Name.Name
				if d.Recv != nil {
					recv := d.Recv.List[0].Type
					star, isPtr := recv.(*ast.StarExpr)
					if isPtr {
						recv = star.X
					}
					typ := recv.(*ast.Ident).Name
					name = typ + "." + name
					if typ == "VerifiedIntent" || typ == "VerifiedCart" {
						if isPtr || d.Type.Params.NumFields() != 0 || d.Type.Results.NumFields() != 1 {
							t.Errorf("%s: a verified type's method must be a getter: value receiver, no arguments, one result", name)
						}
						getters = append(getters, name)
						continue
					}
				}
				funcs = append(funcs, name)
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				for _, spec := range d.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if !n.IsExported() {
							continue
						}
						if i >= len(vs.Values) || !isErrorsNew(vs.Values[i]) {
							badVars = append(badVars, n.Name)
						}
					}
				}
			}
		}
	}
	slices.Sort(funcs)
	want := []string{"FieldError.Error", "FieldError.Unwrap", "NewVerifier", "Verifier.VerifyCart", "Verifier.VerifyIntent"}
	if !slices.Equal(funcs, want) {
		t.Errorf("exported functions = %v, want %v", funcs, want)
	}
	if len(getters) == 0 {
		t.Error("found no getters on VerifiedIntent or VerifiedCart: the getter rule checked nothing")
	}
	if len(badVars) > 0 {
		t.Errorf("exported variables that aren't errors.New sentinels: %v", badVars)
	}
}

func isErrorsNew(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "errors" && sel.Sel.Name == "New"
}
