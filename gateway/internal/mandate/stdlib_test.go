package mandate

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/v2"
	"testing"
)

// The standard library is part of what the signature check trusts (ADR-130):
// the parser relies on encoding/json/v2 for these properties instead of
// checking them itself. These tests pin v2's behaviour, separately from the
// parser's own tests, so a Go upgrade that loosens one turns a test red
// instead of quietly widening the parser (Ivan, 2026-11-26).

type probe struct {
	N int64  `json:"n"`
	S string `json:"s"`
}

func unmarshalProbe(in string) error {
	var p probe
	return json.Unmarshal([]byte(in), &p, strict)
}

func TestJSONv2_RejectsDuplicateMembers(t *testing.T) {
	t.Parallel()
	if err := unmarshalProbe(`{"n":1,"n":2}`); err == nil {
		t.Fatal("duplicate member accepted")
	}
	// Also with only caseSensitive, the options decode's version and type
	// read uses: there it relies on v2's default rejection of duplicates.
	var p probe
	if err := json.Unmarshal([]byte(`{"n":1,"n":2}`), &p, caseSensitive); err == nil {
		t.Fatal("duplicate member accepted with only caseSensitive")
	}
}

func TestJSONv2_RejectsTrailingData(t *testing.T) {
	t.Parallel()
	for _, in := range []string{`{"n":1}{}`, `{"n":1}]`, `{"n":1} 1`} {
		if err := unmarshalProbe(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

// With no options, so the result shows v2's default UTF-8 check and nothing
// else: under strict, an invalid member name would also be refused as
// unknown.
func TestJSONv2_RejectsInvalidUTF8(t *testing.T) {
	t.Parallel()
	for name, in := range map[string]string{
		"in a value":       "{\"s\":\"a\xffb\"}",
		"in a member name": "{\"s\xff\":\"a\"}",
	} {
		var p probe
		if err := json.Unmarshal([]byte(in), &p); err == nil {
			t.Errorf("invalid UTF-8 %s accepted", name)
		}
	}
}

// Each probe below pins one property, with only the option that provides it,
// so a red test names the property that changed.

func TestJSONv2_RejectsUnknownMembers(t *testing.T) {
	t.Parallel()
	var p probe
	if err := json.Unmarshal([]byte(`{"x":1}`), &p, json.RejectUnknownMembers(true)); err == nil {
		t.Fatal("unknown member accepted with RejectUnknownMembers(true)")
	}
}

// With only caseSensitive, unknown members are skipped rather than refused,
// so the probe can see whether "N" reached field n: it must not.
func TestJSONv2_CaseSensitiveDoesNotMatchVariants(t *testing.T) {
	t.Parallel()
	var p probe
	if err := json.Unmarshal([]byte(`{"N":5,"S":"a"}`), &p, caseSensitive); err != nil || p.N != 0 || p.S != "" {
		t.Fatalf(`{"N":5,"S":"a"} with caseSensitive: err=%v, got %+v; want no error and both fields zero`, err, p)
	}
}

// v2's default name matching is case-sensitive: with no options, "N" does
// not reach field n. The parser sets caseSensitive explicitly anyway, so if
// this default changes the parser is still strict and only this test (and
// strict's comment) needs revisiting. Probed 2026-11-26 on Go 1.27.1, after
// an earlier probe that reused one variable across calls misread it.
func TestJSONv2_DefaultIsCaseSensitive(t *testing.T) {
	t.Parallel()
	var p probe
	if err := json.Unmarshal([]byte(`{"N":5}`), &p); err != nil || p.N != 0 {
		t.Fatalf(`{"N":5} with no options: err=%v, n=%d; want no error and n=0`, err, p.N)
	}
}

func TestJSONv2_IntegersOnly(t *testing.T) {
	t.Parallel()
	for _, in := range []string{`{"n":1.0}`, `{"n":1e2}`, `{"n":9223372036854775808}`, `{"n":"1"}`} {
		if err := unmarshalProbe(in); err == nil {
			t.Errorf("%q accepted into an int64", in)
		}
	}
}

// Why prescan rejects null itself: v2 decodes null into a number or string
// as its zero value. If this changes, the prescan is still correct; only its
// comment needs updating.
func TestJSONv2_NullIsZero(t *testing.T) {
	t.Parallel()
	p := probe{N: 7, S: "x"}
	if err := json.Unmarshal([]byte(`{"n":null,"s":null}`), &p, strict); err != nil || p.N != 0 || p.S != "" {
		t.Fatalf("null: err=%v, got %+v; prescan's comment says v2 zeroes it", err, p)
	}
}

// encoding/base64 and crypto/ed25519 are trusted the same way by the JWS
// check (verify.go). Each test pins one property relied on, or the hazard a
// check exists for.

// The hazard base64URLAlphabet guards: Strict decoding still skips CR and LF
// (encoding/base64's Decode doc). If this turns red, Go now refuses them and
// verify.go's comment on b64 should say so; the alphabet check stays.
func TestBase64_StrictIgnoresNewlines(t *testing.T) {
	t.Parallel()
	got, err := b64.DecodeString("QUJD\nREVG\r")
	if err != nil || string(got) != "ABCDEF" {
		t.Fatalf("got %q, %v: Strict no longer skips CR/LF", got, err)
	}
}

func TestBase64_RawRejectsPadding(t *testing.T) {
	t.Parallel()
	if _, err := b64.DecodeString("QQ=="); err == nil {
		t.Fatal("padded input accepted")
	}
	if _, err := b64.DecodeString("QQ"); err != nil {
		t.Fatalf("unpadded input refused: %v", err)
	}
}

func TestBase64_StrictRejectsNonZeroTrailingBits(t *testing.T) {
	t.Parallel()
	// "QR" and "QQ" decode to the same byte non-strictly; R sets an unused bit.
	if _, err := b64.DecodeString("QR"); err == nil {
		t.Fatal("non-zero trailing bits accepted")
	}
}

// The committed vectors are regenerated and compared byte for byte
// (TestVectors_Regenerate), which needs deterministic signing (RFC 8032).
func TestEd25519_SignIsDeterministic(t *testing.T) {
	t.Parallel()
	msg := []byte("TEST-ONLY")
	if !bytes.Equal(ed25519.Sign(testPriv, msg), ed25519.Sign(testPriv, msg)) {
		t.Fatal("two signatures of one message differ")
	}
}

// The reason NewVerifier checks the key's length: ed25519.Verify panics on a
// public key of the wrong length rather than returning false.
func TestEd25519_VerifyPanicsOnShortPublicKey(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Fatal("no panic: NewVerifier's comment on why it checks the length is out of date")
		}
	}()
	ed25519.Verify(make([]byte, 31), []byte("m"), make([]byte, ed25519.SignatureSize))
}

// verify relies on ed25519.Verify to refuse a signature that isn't exactly
// SignatureSize bytes, including an empty one, rather than checking the
// length itself.
func TestEd25519_VerifyRejectsWrongLengthSignature(t *testing.T) {
	t.Parallel()
	pub := testPriv.Public().(ed25519.PublicKey)
	msg := []byte("TEST-ONLY")
	sig := ed25519.Sign(testPriv, msg)
	for _, bad := range [][]byte{nil, sig[:ed25519.SignatureSize-1], append(bytes.Clone(sig), 0)} {
		if ed25519.Verify(pub, msg, bad) {
			t.Fatalf("signature of %d bytes accepted", len(bad))
		}
	}
}
