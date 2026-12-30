package mandate

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// SPEC-003 subtask 1: the internal mandate format and its strict parser.

//go:embed testdata/*.json
var vectors embed.FS

func vector(t testing.TB, name string) []byte {
	t.Helper()
	b, err := vectors.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// with returns b with old replaced by repl, and fails the test unless old
// occurs exactly once, so a case can't silently stop testing anything.
func with(t testing.TB, b []byte, old, repl string) []byte {
	t.Helper()
	if n := strings.Count(string(b), old); n != 1 {
		t.Fatalf("%q occurs %d times in the vector, want 1", old, n)
	}
	return []byte(strings.Replace(string(b), old, repl, 1))
}

func TestVectors_Parse(t *testing.T) {
	t.Parallel()
	in, err := parseIntent(vector(t, "intent.json"))
	if err != nil {
		t.Fatalf("intent.json: %v", err)
	}
	c, err := parseCart(vector(t, "cart.json"))
	if err != nil {
		t.Fatalf("cart.json: %v", err)
	}
	if in.MaxAmount != 50000 || len(in.Payees) != 2 || c.Amount != 3499 || len(c.Items) != 2 || c.Items[1].Description != "TEST-ONLY synthetic item två ✓" {
		t.Fatalf("parsed values wrong: %+v %+v", in, c)
	}
}

// The cart vector is bound to the intent vector's bytes as committed, not to
// a re-serialisation of the parsed intent (ADR-130).
func TestVectors_CartBindsIntentBytes(t *testing.T) {
	t.Parallel()
	c, err := parseCart(vector(t, "cart.json"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(vector(t, "intent.json"))
	if c.IntentDigest != hex.EncodeToString(sum[:]) {
		t.Fatalf("intent_digest = %s, want the SHA-256 of intent.json's bytes", c.IntentDigest)
	}
}

type parseCase struct {
	name  string
	in    []byte
	want  error  // a sentinel, matched with errors.Is
	field string // for ErrInvalidField: the member a FieldError must name
}

func checkParse(t *testing.T, tc parseCase, parse func([]byte) error) {
	t.Helper()
	err := parse(tc.in)
	if !errors.Is(err, tc.want) {
		t.Fatalf("err = %v, want %v", err, tc.want)
	}
	if tc.field != "" {
		var fe *FieldError
		if !errors.As(err, &fe) || fe.Field != tc.field {
			t.Fatalf("err = %v, want a FieldError for %q", err, tc.field)
		}
	}
}

// Each case breaks one rule, so removing that rule's check makes its case
// parse (or fail with a different error) and the test fail.
func TestParseCart_Rejects(t *testing.T) {
	t.Parallel()
	c := vector(t, "cart.json")
	intent := vector(t, "intent.json")
	cases := []parseCase{
		// Strictness: one meaning per payload.
		{name: "duplicate member", in: with(t, c, `"amount":3499`, `"amount":3499,"amount":1`), want: ErrMalformed},
		{name: "case-variant member", in: with(t, c, `"currency"`, `"Currency"`), want: ErrMalformed},
		{name: "case-variant version", in: with(t, c, `"v":1`, `"V":1`), want: ErrUnsupportedVersion},
		{name: "case-variant type", in: with(t, c, `"type":"cart"`, `"TYPE":"cart"`), want: ErrWrongType},
		{name: "null number", in: with(t, c, `"amount":3499`, `"amount":null`), want: ErrMalformed},
		{name: "null in an item", in: with(t, c, `"quantity":2`, `"quantity":null`), want: ErrMalformed},
		{name: "null top level", in: []byte(`null`), want: ErrMalformed},
		{name: "array top level", in: []byte(`[]`), want: ErrMalformed},
		{name: "empty", in: nil, want: ErrMalformed},
		{name: "truncated object", in: c[:len(c)/2], want: ErrMalformed},
		{name: "unclosed object", in: []byte(`{"v":1`), want: ErrMalformed},
		{name: "trailing object", in: append(append([]byte{}, c...), "{}"...), want: ErrMalformed},
		{name: "trailing bracket", in: append(append([]byte{}, c...), ']'), want: ErrMalformed},
		{name: "invalid UTF-8", in: with(t, c, "två", "tv\xff"), want: ErrMalformed},
		{name: "byte order mark", in: append([]byte("\xef\xbb\xbf"), c...), want: ErrMalformed},
		{name: "unknown member", in: with(t, c, `"v":1,`, `"v":1,"extra":1,`), want: ErrMalformed},
		{name: "unknown item member", in: with(t, c, `"quantity":2,`, `"quantity":2,"sku":"x",`), want: ErrMalformed},
		{name: "float amount", in: with(t, c, `"amount":3499`, `"amount":3499.0`), want: ErrMalformed},
		{name: "exponent amount", in: with(t, c, `"amount":3499`, `"amount":3.499e3`), want: ErrMalformed},
		{name: "amount over int64", in: with(t, c, `"amount":3499`, `"amount":9223372036854775808`), want: ErrMalformed},
		{name: "string amount", in: with(t, c, `"amount":3499`, `"amount":"3499"`), want: ErrMalformed},
		// Version and type.
		{name: "version 2", in: with(t, c, `"v":1`, `"v":2`), want: ErrUnsupportedVersion},
		{name: "an intent as a cart", in: intent, want: ErrWrongType},
		// Values.
		{name: "nil mandate_id", in: with(t, c, `"mandate_id":"7e570000-0000-4000-8000-00000000a002"`, `"mandate_id":"00000000-0000-0000-0000-000000000000"`), want: ErrInvalidField, field: "mandate_id"},
		{name: "upper-case digest", in: with(t, c, "6a7628348e9603ed", "6A7628348E9603ED"), want: ErrInvalidField, field: "intent_digest"},
		{name: "short digest", in: with(t, c, "6a7628348e9603ed", "6a76"), want: ErrInvalidField, field: "intent_digest"},
		{name: "long digest", in: with(t, c, "8e5f2bd5", "8e5f2bd500"), want: ErrInvalidField, field: "intent_digest"},
		{name: "nil agent_id", in: with(t, c, `"agent_id":"7e570000-0000-4000-8000-00000000c001"`, `"agent_id":"00000000-0000-0000-0000-000000000000"`), want: ErrInvalidField, field: "agent_id"},
		{name: "nil payee", in: with(t, c, `"payee_account_id":"7e570000-0000-4000-8000-00000000d001"`, `"payee_account_id":"00000000-0000-0000-0000-000000000000"`), want: ErrInvalidField, field: "payee_account_id"},
		// IDs have one spelling: uuid.UUID alone would accept each of these.
		{name: "upper-case id", in: with(t, c, `"payee_account_id":"7e570000-0000-4000-8000-00000000d001"`, `"payee_account_id":"7E570000-0000-4000-8000-00000000D001"`), want: ErrMalformed},
		{name: "braced id", in: with(t, c, `"payee_account_id":"7e570000-0000-4000-8000-00000000d001"`, `"payee_account_id":"{7e570000-0000-4000-8000-00000000d001}"`), want: ErrMalformed},
		{name: "urn id", in: with(t, c, `"payee_account_id":"7e570000-0000-4000-8000-00000000d001"`, `"payee_account_id":"urn:uuid:7e570000-0000-4000-8000-00000000d001"`), want: ErrMalformed},
		{name: "unhyphenated id", in: with(t, c, `"payee_account_id":"7e570000-0000-4000-8000-00000000d001"`, `"payee_account_id":"`+strings.ReplaceAll("7e570000-0000-4000-8000-00000000d001", "-", "")+`"`), want: ErrMalformed},
		{name: "no items", in: with(t, c, string(c[strings.Index(string(c), `[{"description"`):strings.Index(string(c), `],"amount"`)+1]), `[]`), want: ErrInvalidField, field: "items"},
		{name: "lower-case currency", in: with(t, c, `"GBP"`, `"gbp"`), want: ErrInvalidField, field: "currency"},
		{name: "two-letter currency", in: with(t, c, `"GBP"`, `"GB"`), want: ErrInvalidField, field: "currency"},
		{name: "zero issued_at", in: with(t, c, `"issued_at":1795000100`, `"issued_at":0`), want: ErrInvalidField, field: "issued_at"},
		{name: "expiry not after issue", in: with(t, c, `"expires_at":1795001000`, `"expires_at":1795000100`), want: ErrInvalidField, field: "expires_at"},
		{name: "short nonce", in: with(t, c, `"VEVTVC1PTkxZLWNhcnQwMA"`, `"VEVTVC1PTkxZLWNhcnQw"`), want: ErrInvalidField, field: "nonce"},
		{name: "padded nonce", in: with(t, c, `"VEVTVC1PTkxZLWNhcnQwMA"`, `"VEVTVC1PTkxZLWNhcnQwMA=="`), want: ErrInvalidField, field: "nonce"},
		{name: "nonce trailing bits", in: with(t, c, `"VEVTVC1PTkxZLWNhcnQwMA"`, `"VEVTVC1PTkxZLWNhcnQwMB"`), want: ErrInvalidField, field: "nonce"},
		{name: "standard base64 nonce", in: with(t, c, `"VEVTVC1PTkxZLWNhcnQwMA"`, `"VEVTVC1PTkxZLWNhcnQw+A"`), want: ErrInvalidField, field: "nonce"},
		// Strict base64 decoding skips CR and LF (TestBase64_StrictIgnoresNewlines),
		// so without an alphabet check these would be second spellings of the
		// same 16 bytes: a replay that re-spells its nonce (SPEC-003 review B1).
		{name: "LF in nonce", in: with(t, c, `"VEVTVC1PTkxZLWNhcnQwMA"`, `"VEVTVC1PTkxZ\nLWNhcnQwMA"`), want: ErrInvalidField, field: "nonce"},
		{name: "CRLF in nonce", in: with(t, c, `"VEVTVC1PTkxZLWNhcnQwMA"`, `"VEVTVC1PTkxZ\r\nLWNhcnQwMA"`), want: ErrInvalidField, field: "nonce"},
		{name: "empty description", in: with(t, c, `"TEST-ONLY synthetic item, not a real product"`, `""`), want: ErrInvalidField, field: "description"},
		{name: "zero quantity", in: with(t, c, `"quantity":2`, `"quantity":0`), want: ErrInvalidField, field: "quantity"},
		{name: "negative unit_amount", in: with(t, c, `"unit_amount":999`, `"unit_amount":-999`), want: ErrInvalidField, field: "unit_amount"},
		{name: "amount not the sum", in: with(t, c, `"amount":3499`, `"amount":3500`), want: ErrInvalidField, field: "amount"},
		// Each overflow case sets amount to the wrapped sum, so only that
		// overflow guard can refuse it: without the guard, amount == sum holds
		// and the cart parses. 4 × (2^62+1) wraps to 4, and 4 + 999 = 1003;
		// MaxInt64 + MaxInt64 wraps to -2, and -2 + 999 = 997.
		{name: "line overflows", in: with(t, with(t, c, `"quantity":2,"unit_amount":1250`, `"quantity":4,"unit_amount":4611686018427387905`), `"amount":3499`, `"amount":1003`), want: ErrInvalidField, field: "amount"},
		{name: "sum overflows", in: with(t, with(t, c, `"quantity":2,"unit_amount":1250`, `"quantity":1,"unit_amount":9223372036854775807},{"description":"x","quantity":1,"unit_amount":9223372036854775807`), `"amount":3499`, `"amount":997`), want: ErrInvalidField, field: "amount"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkParse(t, tc, func(b []byte) error { _, err := parseCart(b); return err })
		})
	}
}

// prescan's nil means "one complete object". Through parseCart these inputs
// are also refused by the head read, so only a direct test shows that prescan
// itself refuses them.
func TestPrescan_TopLevelMustBeObject(t *testing.T) {
	t.Parallel()
	for _, in := range []string{`[]`, `[{}]`, `1`, `"x"`, `true`} {
		if err := prescan([]byte(in)); !errors.Is(err, ErrMalformed) {
			t.Errorf("prescan(%q) = %v, want ErrMalformed", in, err)
		}
	}
}

func TestPrescan_ReadErrorsAreMalformed(t *testing.T) {
	t.Parallel()
	c := vector(t, "cart.json")
	for name, in := range map[string][]byte{
		"empty":     nil,
		"truncated": c[:len(c)/2],
		"unclosed":  []byte(`{"v":1`),
		"open only": []byte(`{`),
		"bad token": []byte(`{"v":tru}`),
	} {
		if err := prescan(in); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: prescan = %v, want ErrMalformed", name, err)
		}
	}
}

func TestParseIntent_Rejects(t *testing.T) {
	t.Parallel()
	in := vector(t, "intent.json")
	payees := `["7e570000-0000-4000-8000-00000000d001","7e570000-0000-4000-8000-00000000d002"]`
	cases := []parseCase{
		{name: "a cart as an intent", in: vector(t, "cart.json"), want: ErrWrongType},
		{name: "nil payer", in: with(t, in, `"payer_account_id":"7e570000-0000-4000-8000-00000000b001"`, `"payer_account_id":"00000000-0000-0000-0000-000000000000"`), want: ErrInvalidField, field: "payer_account_id"},
		{name: "zero max_amount", in: with(t, in, `"max_amount":50000`, `"max_amount":0`), want: ErrInvalidField, field: "max_amount"},
		{name: "no payees", in: with(t, in, payees, `[]`), want: ErrInvalidField, field: "payees"},
		{name: "duplicate payee", in: with(t, in, payees, `["7e570000-0000-4000-8000-00000000d001","7e570000-0000-4000-8000-00000000d001"]`), want: ErrInvalidField, field: "payees"},
		{name: "nil payee", in: with(t, in, payees, `["00000000-0000-0000-0000-000000000000"]`), want: ErrInvalidField, field: "payees"},
		{name: "null payee", in: with(t, in, payees, `[null]`), want: ErrMalformed},
		{name: "upper-case payee", in: with(t, in, payees, `["7E570000-0000-4000-8000-00000000D001"]`), want: ErrMalformed},
		{name: "expiry not after issue", in: with(t, in, `"expires_at":1795003600`, `"expires_at":1795000000`), want: ErrInvalidField, field: "expires_at"},
		{name: "bad nonce", in: with(t, in, `"VEVTVC1PTkxZLWludGVudA"`, `"not a nonce"`), want: ErrInvalidField, field: "nonce"},
		{name: "LF in nonce", in: with(t, in, `"VEVTVC1PTkxZLWludGVudA"`, `"VEVTVC1PTkxZ\nLWludGVudA"`), want: ErrInvalidField, field: "nonce"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkParse(t, tc, func(b []byte) error { _, err := parseIntent(b); return err })
		})
	}
}

// Every member is required: removing any one is rejected.
func TestParse_EveryMemberRequired(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		file  string
		of    any
		parse func([]byte) error
	}{
		{"intent.json", Intent{}, func(b []byte) error { _, err := parseIntent(b); return err }},
		{"cart.json", Cart{}, func(b []byte) error { _, err := parseCart(b); return err }},
	} {
		var m map[string]stdjson.RawMessage
		if err := stdjson.Unmarshal(vector(t, tc.file), &m); err != nil {
			t.Fatal(err)
		}
		names, _ := jsonMembers(t, reflect.TypeOf(tc.of))
		for _, name := range names {
			without := make(map[string]stdjson.RawMessage, len(m))
			for k, v := range m {
				if k != name {
					without[k] = v
				}
			}
			b, err := stdjson.Marshal(without)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.parse(b); err == nil {
				t.Errorf("%s without %q parsed", tc.file, name)
			}
		}
	}
}

// cartWithItems returns a valid cart with n items whose descriptions are
// desc, and the sum as its amount.
func cartWithItems(t testing.TB, n int, desc string) []byte {
	t.Helper()
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf(`{"description":%q,"quantity":1,"unit_amount":1}`, desc)
	}
	c := vector(t, "cart.json")
	start, end := strings.Index(string(c), `"items":`), strings.Index(string(c), `,"currency"`)
	return []byte(string(c[:start]) + `"items":[` + strings.Join(items, ",") + fmt.Sprintf(`],"amount":%d`, n) + string(c[end:]))
}

// Each limit's off-by-one pair uses an input where that limit is the one
// that binds, and asserts that limit's own error, so a pair can't pass
// because a different limit refused it (Ivan, 2026-11-26).
func TestLimits_EachBinding(t *testing.T) {
	t.Parallel()
	c := vector(t, "cart.json")
	parse := func(b []byte) error { _, err := parseCart(b); return err }

	t.Run("payload size", func(t *testing.T) {
		// Trailing whitespace after the value is allowed, so padding with it
		// moves only the size.
		pad := func(n int) []byte { return append(append([]byte{}, c...), strings.Repeat(" ", n-len(c))...) }
		if err := parse(pad(MaxPayloadBytes)); err != nil {
			t.Fatalf("exactly MaxPayloadBytes: %v", err)
		}
		if err := parse(pad(MaxPayloadBytes + 1)); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("MaxPayloadBytes+1: %v, want ErrTooLarge", err)
		}
	})
	t.Run("item count", func(t *testing.T) {
		at, over := cartWithItems(t, MaxItems, "x"), cartWithItems(t, MaxItems+1, "x")
		if len(over) > MaxPayloadBytes {
			t.Fatalf("MaxItems+1 short items take %d bytes: the size cap would bind first", len(over))
		}
		if err := parse(at); err != nil {
			t.Fatalf("MaxItems: %v", err)
		}
		if err := parse(over); !errors.Is(err, ErrTooManyItems) {
			t.Fatalf("MaxItems+1: %v, want ErrTooManyItems", err)
		}
	})
	t.Run("description length", func(t *testing.T) {
		if err := parse(cartWithItems(t, 1, strings.Repeat("d", MaxDescriptionBytes))); err != nil {
			t.Fatalf("MaxDescriptionBytes: %v", err)
		}
		if err := parse(cartWithItems(t, 1, strings.Repeat("d", MaxDescriptionBytes+1))); !errors.Is(err, ErrDescriptionTooLong) {
			t.Fatalf("MaxDescriptionBytes+1: %v, want ErrDescriptionTooLong", err)
		}
		// Bytes, not characters: 129 two-byte characters are 258 bytes.
		if err := parse(cartWithItems(t, 1, strings.Repeat("å", MaxDescriptionBytes/2+1))); !errors.Is(err, ErrDescriptionTooLong) {
			t.Fatalf("multi-byte description over the limit: %v, want ErrDescriptionTooLong", err)
		}
	})
	t.Run("nesting depth", func(t *testing.T) {
		// An unknown member nested to exactly MaxDepth passes the scan and is
		// then refused as unknown (ErrMalformed); one level deeper is refused
		// by the depth limit itself.
		nest := func(depth int) []byte {
			arrays := depth - 1 // the top-level object is depth 1
			return with(t, c, `"v":1,`, `"v":1,"x":`+strings.Repeat("[", arrays)+strings.Repeat("]", arrays)+",")
		}
		if err := parse(nest(MaxDepth)); !errors.Is(err, ErrMalformed) {
			t.Fatalf("depth MaxDepth: %v, want ErrMalformed (scan passed, unknown member refused)", err)
		}
		if err := parse(nest(MaxDepth + 1)); !errors.Is(err, ErrTooDeep) {
			t.Fatalf("depth MaxDepth+1: %v, want ErrTooDeep", err)
		}
	})
}

// The limits are one envelope: short items reach MaxItems well inside the
// payload cap, while MaxItems items at the maximum description length don't
// fit, so there the payload cap binds first (the package doc's claim).
func TestLimits_Envelope(t *testing.T) {
	t.Parallel()
	if n := len(cartWithItems(t, MaxItems, "x")); n > MaxPayloadBytes {
		t.Fatalf("MaxItems short items take %d bytes, over MaxPayloadBytes: MaxItems is unreachable", n)
	}
	full := cartWithItems(t, MaxItems, strings.Repeat("d", MaxDescriptionBytes))
	if len(full) <= MaxPayloadBytes {
		t.Fatalf("MaxItems maximum-length items take %d bytes, within MaxPayloadBytes: the doc's envelope claim is wrong", len(full))
	}
	if _, err := parseCart(full); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("MaxItems maximum-length items: %v, want ErrTooLarge", err)
	}
}

// A parse error's text never contains the input (SPEC-003 AC6: an error is
// logged verbatim, and a mandate's content must not reach the logs).
func TestParse_ErrorsDontQuoteInput(t *testing.T) {
	t.Parallel()
	const canary = "CANARY7f3a"
	fixed := map[string]bool{}
	for _, e := range []error{ErrTooLarge, ErrTooDeep, ErrMalformed, ErrUnsupportedVersion, ErrWrongType, ErrTooManyItems, ErrDescriptionTooLong} {
		fixed[e.Error()] = true
	}
	c := vector(t, "cart.json")
	for name, in := range map[string][]byte{
		"unknown member name":  with(t, c, `"v":1,`, `"v":1,"`+canary+`":1,`),
		"unknown member value": with(t, c, `"v":1,`, `"v":1,"x":"`+canary+`",`),
		"bad currency":         with(t, c, `"GBP"`, `"`+canary+`"`),
		"long description":     cartWithItems(t, 1, canary+strings.Repeat("d", MaxDescriptionBytes)),
		"string amount":        with(t, c, `"amount":3499`, `"amount":"`+canary+`"`),
		"bad uuid":             with(t, c, `"7e570000-0000-4000-8000-00000000d001"`, `"`+canary+`"`),
		"trailing data":        append(append([]byte{}, c...), canary...),
		"string version":       with(t, c, `"v":1,`, `"v":"`+canary+`",`),
	} {
		_, err := parseCart(in)
		if err == nil {
			t.Errorf("%s: parsed", name)
			continue
		}
		if strings.Contains(err.Error(), canary) {
			t.Errorf("%s: error %q quotes the input", name, err)
		}
		// The canary alone can't catch a decoder error that quotes only part
		// of the input (v2's trailing-data error quotes one character), so
		// the text must also be exactly one of the package's fixed texts.
		var fe *FieldError
		isField := errors.As(err, &fe) && err.Error() == fe.Error()
		if !fixed[err.Error()] && !isField {
			t.Errorf("%s: error %q is not one of the fixed texts", name, err)
		}
	}
}

// Anything the strict parser accepts decodes to the same value under the
// lenient encoding/json v1: a check that the bytes have one reading
// (ADR-130), as far as fuzzing finds counterexamples.
func FuzzParseCart(f *testing.F) {
	f.Add(vector(f, "cart.json"))
	f.Add(cartWithItems(f, 3, "x"))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := parseCart(b)
		if err != nil {
			return
		}
		var v1 Cart
		if err := stdjson.Unmarshal(b, &v1); err != nil || !reflect.DeepEqual(got, v1) {
			t.Fatalf("accepted %q, but v1 reads %+v (%v), not %+v", b, v1, err, got)
		}
	})
}

func FuzzParseIntent(f *testing.F) {
	f.Add(vector(f, "intent.json"))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := parseIntent(b)
		if err != nil {
			return
		}
		var v1 Intent
		if err := stdjson.Unmarshal(b, &v1); err != nil || !reflect.DeepEqual(got, v1) {
			t.Fatalf("accepted %q, but v1 reads %+v (%v), not %+v", b, v1, err, got)
		}
	})
}

// Parsing counts toward the mandate stage's 3 ms p99 budget (SPEC-003 AC7).
// This is a local check, not AC7's figure: that comes from the make bench run
// recorded at SPEC-003 subtask 7.
// The two largest inputs the limits allow: the most items, and the most
// bytes.
func BenchmarkParseCart(b *testing.B) {
	most := 1
	for len(cartWithItems(b, most+1, strings.Repeat("d", MaxDescriptionBytes))) <= MaxPayloadBytes {
		most++
	}
	for name, in := range map[string][]byte{
		"max_items":   cartWithItems(b, MaxItems, "x"),
		"max_payload": cartWithItems(b, most, strings.Repeat("d", MaxDescriptionBytes)),
	} {
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(in)))
			for b.Loop() {
				if _, err := parseCart(in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
