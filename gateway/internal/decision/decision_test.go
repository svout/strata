package decision

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/svout/strata/gateway/internal/mandate"
)

// codeFormat is migration 00008's CHECK on decisions.code, spelled again so
// a code the database would refuse fails here without Docker.
// TestInsert_EveryCodeAndOutcome checks the database itself.
var codeFormat = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// parseDir parses the non-test Go files in dir. It fails the test if there
// are none, so a test built on it can't pass by checking nothing.
func parseDir(t *testing.T, dir string) []*ast.File {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatalf("no source files in %s: the test would check nothing", dir)
	}
	return files
}

// exportedErrorTexts returns the text of every exported package-level
// `ErrX = errors.New("...")` in files. Matching by text, not by name, ties
// the source to the values the rules hold (the texts are unique: checked).
func exportedErrorTexts(t *testing.T, files []*ast.File) []string {
	t.Helper()
	var texts []string
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if !name.IsExported() || !strings.HasPrefix(name.Name, "Err") {
						continue
					}
					// Every sentinel today is errors.New with one string
					// literal. Anything else stops the test rather than
					// being skipped (or panicking, for `var ErrX error`).
					if i >= len(vs.Values) {
						t.Fatalf("%s has no errors.New(\"...\") value: extend this test", name.Name)
					}
					call, ok := vs.Values[i].(*ast.CallExpr)
					if !ok || len(call.Args) != 1 {
						t.Fatalf("%s is not errors.New(\"...\"): extend this test", name.Name)
					}
					lit, ok := call.Args[0].(*ast.BasicLit)
					if !ok {
						t.Fatalf("%s is not errors.New(\"...\"): extend this test", name.Name)
					}
					s, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					texts = append(texts, s)
				}
			}
		}
	}
	return texts
}

// Every exported mandate error has exactly one rule, and every rule is for
// an exported mandate error. A new sentinel without a rule fails here, which
// is what stops it falling through ForMandate as "unknown".
func TestForMandate_EverySentinel(t *testing.T) {
	t.Parallel()
	source := exportedErrorTexts(t, parseDir(t, "../mandate"))
	if len(source) == 0 {
		t.Fatal("found no exported Err* in package mandate: the test would check nothing")
	}
	var ruled []string
	for _, r := range mandateRules {
		ruled = append(ruled, r.err.Error())
	}
	slices.Sort(source)
	slices.Sort(ruled)
	if len(slices.Compact(slices.Clone(source))) != len(source) {
		t.Fatalf("two mandate errors share a text; match them some other way: %q", source)
	}
	if !slices.Equal(source, ruled) {
		t.Errorf("mandate errors and rules differ:\n source: %q\n rules:  %q", source, ruled)
	}
}

// AC1: each of checkChain's seven errors names its own field, so each has
// its own code, and each is a refusal.
func TestForMandate_ChainSentinelsOwnCodes(t *testing.T) {
	t.Parallel()
	chain := []error{
		mandate.ErrIntentDigestMismatch, mandate.ErrAgentNotAuthorised, mandate.ErrCartAgentMismatch,
		mandate.ErrCurrencyMismatch, mandate.ErrAmountExceedsMax, mandate.ErrPayeeNotAllowed,
		mandate.ErrCartOutlivesIntent,
	}
	seen := map[Code]error{}
	for _, e := range chain {
		outcome, code, ok := ForMandate(e)
		if !ok || outcome != Refused {
			t.Errorf("ForMandate(%v) = %q, %q, %v; want a refusal", e, outcome, code, ok)
			continue
		}
		if prev, dup := seen[code]; dup {
			t.Errorf("%v and %v share code %q", prev, e, code)
		}
		seen[code] = e
	}
	if len(seen) != 7 {
		t.Errorf("%d distinct chain codes, want 7", len(seen))
	}
}

// AC3: "we could not read it" is never reported as "it was not
// authorised". No reading-class code equals a signature-class code.
func TestForMandate_MalformedAndUnauthorisedDistinct(t *testing.T) {
	t.Parallel()
	reading := []error{
		mandate.ErrTooLarge, mandate.ErrTooDeep, mandate.ErrMalformed, mandate.ErrUnsupportedVersion,
		mandate.ErrWrongType, mandate.ErrTooManyItems, mandate.ErrDescriptionTooLong, mandate.ErrInvalidField,
	}
	signature := []error{mandate.ErrBadSignature, mandate.ErrUnknownKey}
	sigCodes := map[Code]bool{}
	for _, e := range signature {
		_, c, ok := ForMandate(e)
		if !ok {
			t.Fatalf("ForMandate(%v) not mapped", e)
		}
		sigCodes[c] = true
	}
	for _, e := range reading {
		_, c, ok := ForMandate(e)
		if !ok {
			t.Fatalf("ForMandate(%v) not mapped", e)
		}
		if sigCodes[c] {
			t.Errorf("reading error %v has signature code %q", e, c)
		}
	}
}

// AC5's test, TestForMandate_ReplayedVsUnavailable, lives in package
// mandate_test (mandate/formandate_test.go): it drives checkCart's real
// store error, which this package can't build.

// Unavailable is reserved, not in use: no rule gives it (see its doc), so
// no code can claim "we could not find out" until a check is given that
// outcome on purpose. Fails if a rule with the Unavailable outcome is added
// without this test being changed with it.
func TestOutcome_UnavailableUnused(t *testing.T) {
	t.Parallel()
	if len(mandateRules) == 0 {
		t.Fatal("no rules: the test would check nothing")
	}
	for _, r := range mandateRules {
		if r.outcome == Unavailable {
			t.Errorf("rule %v gives Unavailable (%q): decide subtask 8's key store first", r.err, r.code)
		}
	}
	if !Unavailable.Valid() {
		t.Error("Unavailable is no longer a valid outcome, but migration 00008's CHECK still lists it")
	}
}

// ErrNotVerified means our code passed an unverified value: an internal
// error, not a client refusal (Ivan, 2026-12-31).
func TestForMandate_NotVerifiedIsInternalError(t *testing.T) {
	t.Parallel()
	o, c, ok := ForMandate(mandate.ErrNotVerified)
	if !ok || o != Error || c != CodeInternalError {
		t.Errorf("ForMandate(ErrNotVerified) = %q, %q, %v; want error, internal_error", o, c, ok)
	}
}

// Wrapped sentinels map like the bare ones; anything that is not a mandate
// error, context errors included, is not mapped.
func TestForMandate_WrappedAndUnknown(t *testing.T) {
	t.Parallel()
	if _, c, ok := ForMandate(&mandate.FieldError{Field: "amount"}); !ok || c != CodeMandateFieldInvalid {
		t.Errorf("FieldError = %q, %v; want %q", c, ok, CodeMandateFieldInvalid)
	}
	if _, c, ok := ForMandate(fmt.Errorf("verify cart: %w", mandate.ErrExpired)); !ok || c != CodeMandateExpired {
		t.Errorf("wrapped ErrExpired = %q, %v; want %q", c, ok, CodeMandateExpired)
	}
	for _, err := range []error{nil, context.Canceled, context.DeadlineExceeded, errors.New("mandate: expired")} {
		if o, c, ok := ForMandate(err); ok {
			t.Errorf("ForMandate(%v) = %q, %q; want not mapped", err, o, c)
		}
	}
}

// No rule's error matches another's, so ForMandate's result can't depend on
// the rules' order.
func TestForMandate_RulesDisjoint(t *testing.T) {
	t.Parallel()
	for i, a := range mandateRules {
		for j, b := range mandateRules {
			if i != j && errors.Is(a.err, b.err) {
				t.Errorf("rule %d (%v) also matches rule %d (%v)", i, a.err, j, b.err)
			}
		}
	}
}

// The closed set: every code is distinct across rules, has the database's
// format, and is Valid; nothing else is.
func TestCodes_ClosedSetUnique(t *testing.T) {
	t.Parallel()
	all := Codes()
	if len(all) != len(mandateRules)+1 {
		t.Errorf("%d codes for %d rules plus accepted: two rules share a code", len(all), len(mandateRules))
	}
	for _, c := range all {
		if !codeFormat.MatchString(string(c)) {
			t.Errorf("code %q breaks the decisions.code format", c)
		}
		if !c.Valid() {
			t.Errorf("code %q in Codes() but not Valid", c)
		}
	}
	for _, c := range []Code{"", "bogus", "Mandate_expired"} {
		if c.Valid() {
			t.Errorf("Code(%q).Valid() = true", c)
		}
	}
	all[0] = "changed"
	if Codes()[0] == "changed" {
		t.Error("Codes() returned the package's own slice")
	}
}

// The prefix rule: a Refused code is about what the caller sent (mandate_
// or cart_), an Unavailable or Error code is about us (no prefix). It says
// whose fault, not whether to retry: TestCodes_Retry pins that separately.
func TestCodes_PrefixMeansFault(t *testing.T) {
	t.Parallel()
	callerSide := regexp.MustCompile(`^(mandate|cart)_`)
	checked := 0
	for _, r := range mandateRules {
		prefixed := callerSide.MatchString(string(r.code))
		switch r.outcome {
		case Refused:
			if !prefixed {
				t.Errorf("refusal code %q has no mandate_/cart_ prefix", r.code)
			}
		case Unavailable, Error:
			if prefixed {
				t.Errorf("%s code %q is prefixed, but the fault is ours", r.outcome, r.code)
			}
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no rules: the test would check nothing")
	}
}

// Retryability, the axis the prefix doesn't carry (Ivan, 2026-12-31).
// The two short lists are pinned exactly; everything else must be never.
func TestCodes_Retry(t *testing.T) {
	t.Parallel()
	want := map[Code]retry{
		CodeInternalError:      retryImmediate,
		CodeMandateNotYetValid: retryDeferred,
		CodeMandateUnknownKey:  retryDeferred,
	}
	for _, c := range Codes() {
		got, ok := retryOf(c)
		if c == CodeAccepted {
			if ok {
				t.Errorf("accepted has retry %q, want none", got)
			}
			continue
		}
		w, listed := want[c]
		if !listed {
			w = retryNever
		}
		if !ok || got != w {
			t.Errorf("retryOf(%q) = %q, %v; want %q", c, got, ok, w)
		}
	}
	// Spot-check the two "never" codes most likely to be misread as
	// time-dependent.
	for _, c := range []Code{CodeMandateExpired, CodeMandateReplayed} {
		if got, _ := retryOf(c); got != retryNever {
			t.Errorf("retryOf(%q) = %q, want never", c, got)
		}
	}
	if _, ok := retryOf("bogus"); ok {
		t.Error("retryOf(bogus) reported a retry property")
	}
}

// Append-only starts with the package: its exported functions are the
// mapping, the set and Insert, and nothing that could change a record.
func TestDecision_ExportedAPI(t *testing.T) {
	t.Parallel()
	var funcs []string
	for _, f := range parseDir(t, ".") {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || !fd.Name.IsExported() {
				continue
			}
			name := fd.Name.Name
			if fd.Recv != nil {
				recv := fd.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				ident, ok := recv.(*ast.Ident)
				if !ok {
					t.Fatalf("%s: receiver is not a plain type: extend this test", name)
				}
				name = ident.Name + "." + name
			}
			funcs = append(funcs, name)
		}
	}
	slices.Sort(funcs)
	want := []string{"Code.Valid", "Codes", "ForMandate", "Insert", "Outcome.Valid"}
	if !slices.Equal(funcs, want) {
		t.Errorf("exported functions = %q, want %q", funcs, want)
	}
}
