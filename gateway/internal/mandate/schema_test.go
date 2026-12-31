package mandate

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	stdjson "encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The published schema (gateway/api/mandate.schema.json) and the Go types
// that enforce it can't drift: each object's properties and required list
// are exactly the struct's JSON members, each refuses unknown members, and
// the limits and version it states are the package's constants (ADR-129's
// pattern, as TestOpenAPI_PaymentSchemaMatchesStruct does for payments).
func TestSchema_MatchesTypes(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../api/mandate.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	type object struct {
		Type                 string                        `json:"type"`
		Properties           map[string]stdjson.RawMessage `json:"properties"`
		Required             []string                      `json:"required"`
		AdditionalProperties *bool                         `json:"additionalProperties"`
	}
	var schema struct {
		Defs map[string]object `json:"$defs"`
	}
	if err := stdjson.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	// The schema's $defs names and the Go types they map to, stated rather
	// than derived: the Go types are unexported (intent, cart) while the
	// schema keeps its published names. The key sets must be equal, so a
	// object $def renamed or added on the schema side isn't silently left
	// out. The other $defs (Uuid, Currency, ...) are shared value types.
	types := map[string]any{"Intent": intent{}, "Cart": cart{}, "Item": Item{}}
	var objects []string
	for name, d := range schema.Defs {
		if d.Type == "object" {
			objects = append(objects, name)
		}
	}
	slices.Sort(objects)
	if want := slices.Sorted(maps.Keys(types)); !slices.Equal(objects, want) {
		t.Fatalf("schema object $defs = %v, want exactly %v", objects, want)
	}
	for name, of := range types {
		s, ok := schema.Defs[name]
		if !ok {
			t.Fatalf("schema has no %s", name)
		}
		names, always := jsonMembers(t, reflect.TypeOf(of))
		if got := slices.Sorted(maps.Keys(s.Properties)); !slices.Equal(got, names) {
			t.Errorf("%s properties = %v, want %v", name, got, names)
		}
		// Every member is required: the parser rejects a missing one
		// (TestParse_EveryMemberRequired).
		if got := slices.Sorted(slices.Values(s.Required)); !slices.Equal(got, always) || !slices.Equal(always, names) {
			t.Errorf("%s required = %v, want all of %v", name, got, names)
		}
		if s.AdditionalProperties == nil || *s.AdditionalProperties {
			t.Errorf("%s must set additionalProperties: false", name)
		}
	}

	var limits struct {
		Defs struct {
			Intent struct {
				Properties struct {
					V struct {
						Const int `json:"const"`
					} `json:"v"`
				} `json:"properties"`
			} `json:"Intent"`
			Cart struct {
				Properties struct {
					V struct {
						Const int `json:"const"`
					} `json:"v"`
					Items struct {
						MaxItems int `json:"maxItems"`
					} `json:"items"`
				} `json:"properties"`
			} `json:"Cart"`
		} `json:"$defs"`
	}
	if err := stdjson.Unmarshal(raw, &limits); err != nil {
		t.Fatal(err)
	}
	if v := limits.Defs.Intent.Properties.V.Const; v != Version {
		t.Errorf("Intent v = %d, want %d", v, Version)
	}
	if v := limits.Defs.Cart.Properties.V.Const; v != Version {
		t.Errorf("Cart v = %d, want %d", v, Version)
	}
	if n := limits.Defs.Cart.Properties.Items.MaxItems; n != MaxItems {
		t.Errorf("Cart items maxItems = %d, want %d", n, MaxItems)
	}

	// The type consts and the patterns whose lengths come from the parser's
	// constants: a changed nonceBytes or digest size must change the schema.
	var values struct {
		Defs struct {
			Uuid struct {
				Pattern string `json:"pattern"`
			} `json:"Uuid"`
			Nonce struct {
				Pattern string `json:"pattern"`
			} `json:"Nonce"`
			Intent struct {
				Properties struct {
					Type struct {
						Const string `json:"const"`
					} `json:"type"`
				} `json:"properties"`
			} `json:"Intent"`
			Cart struct {
				Properties struct {
					Type struct {
						Const string `json:"const"`
					} `json:"type"`
					IntentDigest struct {
						Pattern string `json:"pattern"`
					} `json:"intent_digest"`
				} `json:"properties"`
			} `json:"Cart"`
		} `json:"$defs"`
	}
	if err := stdjson.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ what, got, want string }{
		{"Intent type", values.Defs.Intent.Properties.Type.Const, TypeIntent},
		{"Cart type", values.Defs.Cart.Properties.Type.Const, TypeCart},
		{"Nonce pattern", values.Defs.Nonce.Pattern, fmt.Sprintf("^[A-Za-z0-9_-]{%d}$", base64.RawURLEncoding.EncodedLen(nonceBytes))},
		{"intent_digest pattern", values.Defs.Cart.Properties.IntentDigest.Pattern, fmt.Sprintf("^[0-9a-f]{%d}$", hex.EncodedLen(sha256.Size))},
		// unmarshalID accepts uuid.UUID's String() form only.
		{"Uuid pattern", values.Defs.Uuid.Pattern, "^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.what, c.got, c.want)
		}
	}

	// The limits JSON Schema can't express are stated in prose, so pin the
	// prose to the constants too.
	var prose struct {
		Description string `json:"description"`
		Defs        struct {
			Item struct {
				Properties struct {
					Description struct {
						Description string `json:"description"`
					} `json:"description"`
				} `json:"properties"`
			} `json:"Item"`
		} `json:"$defs"`
	}
	if err := stdjson.Unmarshal(raw, &prose); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		fmt.Sprintf("at most %d bytes", MaxPayloadBytes),
		fmt.Sprintf("nested at most %d levels", MaxDepth),
	} {
		if !strings.Contains(prose.Description, want) {
			t.Errorf("schema description doesn't state %q", want)
		}
	}
	if want := fmt.Sprintf("At most %d bytes", MaxDescriptionBytes); !strings.Contains(prose.Defs.Item.Properties.Description.Description, want) {
		t.Errorf("Item description doesn't state %q", want)
	}
}

// jsonMembers returns the member names encoding/json uses for struct type
// typ, and those it always writes (no omitempty or omitzero), both sorted.
// A copy of the payments test helper of the same name (internal/payments
// http_test.go); a third copy should move it into testutil.
func jsonMembers(t *testing.T, typ reflect.Type) (names, always []string) {
	t.Helper()
	for f := range typ.Fields() {
		if f.Anonymous {
			t.Fatalf("%s embeds %s: jsonMembers doesn't follow promoted fields", typ, f.Name)
		}
		if !f.IsExported() {
			continue
		}
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" && opts == "" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		names = append(names, name)
		if o := strings.Split(opts, ","); !slices.Contains(o, "omitempty") && !slices.Contains(o, "omitzero") {
			always = append(always, name)
		}
	}
	slices.Sort(names)
	slices.Sort(always)
	return names, always
}
