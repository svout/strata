package mandate

import (
	stdjson "encoding/json"
	"encoding/json/v2"
	"reflect"
	"slices"
	"testing"
)

// SPEC-003 subtask 3a: the verified types (ADR-130 amendment). A
// VerifiedIntent or VerifiedCart outside this package must mean "this is the
// content whose signature verified", not "this was verified once".

// verifiedPair is one verified type with the parsed struct it holds.
type verifiedPair struct {
	name     string
	verified any           // a value built by Verify*, so ok is set
	inner    reflect.Type  // the parsed struct's type
	held     reflect.Value // the parsed struct it holds, read directly in-package
}

func verifiedPairs(t *testing.T) []verifiedPair {
	t.Helper()
	v := testVerifier(t)
	in, err := v.VerifyIntent(jwsVector(t, "intent.jws"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := v.VerifyCart(jwsVector(t, "cart.jws"))
	if err != nil {
		t.Fatal(err)
	}
	return []verifiedPair{
		{"VerifiedIntent", in, reflect.TypeFor[intent](), reflect.ValueOf(in.m)},
		{"VerifiedCart", c, reflect.TypeFor[cart](), reflect.ValueOf(c.m)},
	}
}

// No exported fields, so code elsewhere can't assign to one. This is what
// embedding the parsed struct got wrong: its fields were promoted, and so
// assignable from any package (TestVerified_JSONCantWrite shows the other
// half).
func TestVerified_NoExportedFields(t *testing.T) {
	t.Parallel()
	for _, p := range verifiedPairs(t) {
		typ := reflect.TypeOf(p.verified)
		if typ.NumField() == 0 {
			t.Fatalf("%s has no fields: the test would check nothing", p.name)
		}
		for i := range typ.NumField() {
			if f := typ.Field(i); f.IsExported() || f.Anonymous {
				t.Errorf("%s.%s is exported or embedded; its fields would be assignable from outside", p.name, f.Name)
			}
		}
	}
}

// One getter per field of the parsed struct, with the field's name and type,
// plus Signed and nothing else. It reads the value type's method set, so a
// getter with a pointer receiver is missing here and turns this red: a value
// receiver means a caller only ever reaches a copy.
//
// The drift this catches: a field added to the schema and the parsed struct
// (TestSchema_MatchesTypes pins those two) but given no getter. It also pins
// each getter's value against its field, so a getter returning the wrong
// field of the same type (AgentID returning PayerAccountID) turns it red.
// That needs fields of one type to differ in the vectors, which it checks
// first, so a vector edit can't quietly blind it.
func TestVerified_GetterPerField(t *testing.T) {
	t.Parallel()
	for _, p := range verifiedPairs(t) {
		typ := reflect.TypeOf(p.verified)
		if p.inner.NumField() == 0 {
			t.Fatalf("%s: parsed struct has no fields: the test would check nothing", p.name)
		}
		seen := map[reflect.Type][]any{}
		for i := range p.inner.NumField() {
			fv := p.held.Field(i).Interface()
			for _, other := range seen[p.inner.Field(i).Type] {
				if reflect.DeepEqual(fv, other) {
					t.Fatalf("%s vector: %s repeats another field's value, so a swapped getter would pass", p.name, p.inner.Field(i).Name)
				}
			}
			seen[p.inner.Field(i).Type] = append(seen[p.inner.Field(i).Type], fv)
		}
		val := reflect.ValueOf(p.verified)
		want := []string{"Signed"}
		for i := range p.inner.NumField() {
			f := p.inner.Field(i)
			want = append(want, f.Name)
			m, ok := typ.MethodByName(f.Name)
			if !ok {
				t.Errorf("%s has no value-receiver getter %s()", p.name, f.Name)
				continue
			}
			// m.Type includes the receiver as its first argument.
			if m.Type.NumIn() != 1 || m.Type.NumOut() != 1 || m.Type.Out(0) != f.Type {
				t.Errorf("%s.%s is %v, want func() %v", p.name, f.Name, m.Type, f.Type)
				continue
			}
			got := val.MethodByName(f.Name).Call(nil)[0].Interface()
			if field := p.held.Field(i).Interface(); !reflect.DeepEqual(got, field) {
				t.Errorf("%s.%s() = %v, want the %s field, %v", p.name, f.Name, got, f.Name, field)
			}
		}
		var got []string
		for i := range typ.NumMethod() {
			got = append(got, typ.Method(i).Name)
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s methods = %v, want %v", p.name, got, want)
		}
	}
}

// The getter rule from doc.go: one that returns a slice, map or pointer
// returns a copy. For each such getter it changes the first element of what
// came back, then calls the getter again: the second result must still be the
// first. Without slices.Clone the caller's change reaches the held mandate,
// which would then no longer match the signed bytes.
//
// It finds the getters by their result kind rather than by name, so a new
// slice getter is covered without editing this test; a map or pointer
// getter fails until the test learns to change one.
func TestVerified_ReferenceGettersCopy(t *testing.T) {
	t.Parallel()
	for _, p := range verifiedPairs(t) {
		val := reflect.ValueOf(p.verified)
		found := 0
		for i := range val.NumMethod() {
			name := val.Type().Method(i).Name
			m := val.Method(i)
			switch m.Type().Out(0).Kind() {
			case reflect.Slice:
			case reflect.Map, reflect.Pointer:
				t.Errorf("%s.%s returns a %v: teach this test to change one", p.name, name, m.Type().Out(0).Kind())
				continue
			default:
				continue
			}
			found++
			first := m.Call(nil)[0]
			if first.Len() == 0 {
				t.Errorf("%s.%s is empty in the vector, so a change can't be tested", p.name, name)
				continue
			}
			before := reflect.MakeSlice(first.Type(), first.Len(), first.Len())
			reflect.Copy(before, first)
			first.Index(0).SetZero()
			if after := m.Call(nil)[0].Interface(); !reflect.DeepEqual(after, before.Interface()) {
				t.Errorf("%s.%s: changing a returned slice changed the held mandate", p.name, name)
			}
		}
		if found == 0 {
			t.Errorf("%s: no slice getters found: the test checked nothing", p.name)
		}
	}
}

// The second hole in the embedded design: json.Unmarshal into a verified
// value overwrote its promoted fields and left ok set. With no exported
// fields neither encoding/json version can reach the mandate, whatever it
// returns.
func TestVerified_JSONCantWrite(t *testing.T) {
	t.Parallel()
	payload := []byte(`{"max_amount":5,"amount":5,"m":{"max_amount":5,"amount":5},"MaxAmount":5,"Amount":5}`)
	for _, p := range verifiedPairs(t) {
		for _, dec := range []struct {
			name string
			fn   func([]byte, any) error
		}{
			{"encoding/json", stdjson.Unmarshal},
			{"encoding/json/v2", func(b []byte, out any) error { return json.Unmarshal(b, out) }},
		} {
			ptr := reflect.New(reflect.TypeOf(p.verified))
			ptr.Elem().Set(reflect.ValueOf(p.verified))
			_ = dec.fn(payload, ptr.Interface()) // the error doesn't matter, only what it wrote
			if !reflect.DeepEqual(ptr.Elem().Interface(), p.verified) {
				t.Errorf("%s: %s changed a verified %s", p.name, dec.name, p.name)
			}
		}
	}
}

// The zero value is the one verified value code elsewhere can still write,
// so it must have ok unset; so must what Verify* returns on either error
// path, a failed signature and a verified payload that doesn't parse. Each
// consumer in this package must refuse !ok with its own test
// (VerifiedIntent's doc).
func TestVerified_ZeroValueNotOK(t *testing.T) {
	t.Parallel()
	// Go zeroes a bool, so this can only fail if ok is renamed or inverted
	// (ok meaning "not verified"); it pins the field's meaning.
	if (VerifiedIntent{}).ok || (VerifiedCart{}).ok {
		t.Fatal("a zero verified value has ok set")
	}
	v := testVerifier(t)
	in, err := v.VerifyIntent(sign(otherPriv, testHeader, vector(t, "intent.json")))
	if err == nil || in.ok {
		t.Errorf("VerifyIntent with the wrong key: err = %v, ok = %v; want an error and ok unset", err, in.ok)
	}
	c, err := v.VerifyCart(vector(t, "cart.json")) // not a JWS at all
	if err == nil || c.ok {
		t.Errorf("VerifyCart of a bare payload: err = %v, ok = %v; want an error and ok unset", err, c.ok)
	}
	// Signed by the right key, so verification passes and parsing fails.
	unparseable := sign(testPriv, testHeader, []byte(`{}`))
	if in, err := v.VerifyIntent(unparseable); err == nil || in.ok {
		t.Errorf("VerifyIntent of a signed, unparseable payload: err = %v, ok = %v; want an error and ok unset", err, in.ok)
	}
	if c, err := v.VerifyCart(unparseable); err == nil || c.ok {
		t.Errorf("VerifyCart of a signed, unparseable payload: err = %v, ok = %v; want an error and ok unset", err, c.ok)
	}
	for _, p := range verifiedPairs(t) {
		if !reflect.ValueOf(p.verified).FieldByName("ok").Bool() {
			t.Errorf("%s from a valid vector has ok unset", p.name)
		}
	}
}

// What a getter returns must hold no reference a caller could write through,
// all the way down: the slice getters' copies are deep only because their
// elements (uuid.UUID, Item) hold value fields, and Signed is returned by
// value. A slice, map or pointer added inside Item or Signed turns this red,
// and whoever adds it has to deepen the copy (and teach
// TestVerified_ReferenceGettersCopy to change it).
//
// It walks the getters' result types rather than naming Item and Signed, so a
// new getter is covered too; it fails if it never reaches either struct, or
// reaches one with no fields.
func TestVerified_ReturnedTypesHoldOnlyValues(t *testing.T) {
	t.Parallel()
	structFields := map[reflect.Type]int{}
	var valueOnly func(typ reflect.Type, path string)
	valueOnly = func(typ reflect.Type, path string) {
		switch typ.Kind() {
		case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64, reflect.String:
			// Values; a Go string can't be written through.
		case reflect.Array:
			valueOnly(typ.Elem(), path+"[i]")
		case reflect.Struct:
			structFields[typ] = typ.NumField()
			for i := range typ.NumField() {
				valueOnly(typ.Field(i).Type, path+"."+typ.Field(i).Name)
			}
		default:
			t.Errorf("%s is a %v: a caller could write through it", path, typ.Kind())
		}
	}
	for _, p := range verifiedPairs(t) {
		typ := reflect.TypeOf(p.verified)
		for i := range typ.NumMethod() {
			m := typ.Method(i)
			out := m.Type.Out(0)
			path := p.name + "." + m.Name + "()"
			if out.Kind() == reflect.Slice {
				// The slice itself is cloned (TestVerified_ReferenceGettersCopy);
				// its elements are copied by value, so they must be values.
				valueOnly(out.Elem(), path+"[i]")
				continue
			}
			valueOnly(out, path)
		}
	}
	for _, want := range []reflect.Type{reflect.TypeFor[Item](), reflect.TypeFor[Signed]()} {
		if n, ok := structFields[want]; !ok || n == 0 {
			t.Errorf("never reached %v's fields (found %d): the test checked nothing there", want, n)
		}
	}
}
