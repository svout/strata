package mandate

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// Tests for checkChain (SPEC-003 subtask 4, AC1 at mandate level). Every
// case drives checkChain itself, on mandates verified by a real Verifier.
// The variants are the committed TEST-ONLY vectors, edited and re-signed in
// the test with the TEST-ONLY keys. Nothing is added to testdata.

// Values from the committed vectors that the cases edit. Each must occur
// once in the payload it is replaced in (replaceOnce checks).
const (
	vecIntentMax     = `"max_amount":50000`
	vecIntentExpires = `"expires_at":1795003600`
	vecCartCurrency  = `"currency":"GBP"`
	vecCartPayee     = "7e570000-0000-4000-8000-00000000d001"
	vecCartDigest    = "6a7628348e9603ed67a212da983a961a3cc1fef1f18317acb1a199a18e5f2bd5"
	agentBKid        = "test-only-key-2"
)

// agentB owns otherPriv's key under agentBVerifier. It is not the vectors'
// agent, so a cart it signs is not authorised by intent.json.
var agentB = uuid.MustParse("7e570000-0000-4000-8000-00000000c002")

// agentC owns no key. It is only ever written into a cart's body.
var agentC = uuid.MustParse("7e570000-0000-4000-8000-00000000c003")

func replaceOnce(t testing.TB, s, old, new string) string {
	t.Helper()
	if strings.Count(s, old) != 1 {
		t.Fatalf("%q not found once", old)
	}
	return strings.Replace(s, old, new, 1)
}

func agentBVerifier(t testing.TB) *Verifier {
	t.Helper()
	v, err := NewVerifier(agentBKid, otherPriv.Public().(ed25519.PublicKey), agentB)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// chainSpec describes one variant pair. Zero fields mean "as committed".
type chainSpec struct {
	// The edits take the t of the test that builds the pair, so a failed
	// edit is reported by that test, naming the string it didn't find (review
	// N1).
	intentEdit func(testing.TB, string) string // edits intent.json before signing
	cartEdit   func(testing.TB, string) string // edits cart.json after its digest is set
	// keepDigest leaves the cart's committed intent_digest in place instead
	// of rebinding it to the edited intent's bytes.
	keepDigest bool
	// byAgentB signs the cart with otherPriv, verified as agent B's key.
	byAgentB bool
}

// chainPair builds and verifies the pair spec describes. Unless keepDigest
// is set, the cart's intent_digest is the SHA-256 of the intent's payload
// bytes as signed, so the pair stays bound and only the edited field differs.
func chainPair(t testing.TB, spec chainSpec) (VerifiedIntent, VerifiedCart) {
	t.Helper()
	ip := string(vector(t, "intent.json"))
	if spec.intentEdit != nil {
		ip = spec.intentEdit(t, ip)
	}
	in, err := testVerifier(t).VerifyIntent(sign(testPriv, testHeader, []byte(ip)))
	if err != nil {
		t.Fatalf("intent: %v", err)
	}

	cp := string(vector(t, "cart.json"))
	if !spec.keepDigest {
		sum := sha256.Sum256([]byte(ip))
		cp = replaceOnce(t, cp, vecCartDigest, hex.EncodeToString(sum[:]))
	}
	if spec.cartEdit != nil {
		cp = spec.cartEdit(t, cp)
	}
	v, priv, kid := testVerifier(t), testPriv, testKid
	if spec.byAgentB {
		v, priv, kid = agentBVerifier(t), otherPriv, agentBKid
	}
	c, err := v.VerifyCart(sign(priv, `{"alg":"EdDSA","kid":"`+kid+`"}`, []byte(cp)))
	if err != nil {
		t.Fatalf("cart: %v", err)
	}
	return in, c
}

// edit returns an edit that replaces old with new once.
func edit(old, new string) func(testing.TB, string) string {
	return func(t testing.TB, s string) string {
		t.Helper()
		return replaceOnce(t, s, old, new)
	}
}

// edits applies several edits in order.
func edits(fs ...func(testing.TB, string) string) func(testing.TB, string) string {
	return func(t testing.TB, s string) string {
		t.Helper()
		for _, f := range fs {
			s = f(t, s)
		}
		return s
	}
}

type chainCase struct {
	name string
	spec chainSpec
	want error // nil: the pair is accepted
}

// chainCases has one refusal per check, each built so that only that check
// fails, plus the accepted boundaries. With any check removed, its refusal
// case passes the remaining checks and returns nil, so the test goes red.
func chainCases() []chainCase {
	agentAStr := testAgent.String()
	return []chainCase{
		{"committed pair", chainSpec{}, nil},

		// 1. The intent was edited and re-signed (a valid intent), but the
		// cart still names the original intent's bytes.
		{"digest names another intent", chainSpec{
			intentEdit: edit(vecIntentMax, `"max_amount":40000`),
			keepDigest: true,
		}, ErrIntentDigestMismatch},

		// 2. Agent B signs a cart that says it is B's, under A's intent.
		// The body is consistent with its key, so only 2 catches it.
		{"signer is not the intent's agent", chainSpec{
			cartEdit: edit(agentAStr, agentB.String()),
			byAgentB: true,
		}, ErrAgentNotAuthorised},

		// 3. A's key signs a cart whose body names agent B.
		{"cart agent_id is not its signer", chainSpec{
			cartEdit: edit(agentAStr, agentB.String()),
		}, ErrCartAgentMismatch},

		// 4. EUR against a GBP intent.
		{"currency differs", chainSpec{
			cartEdit: edit(vecCartCurrency, `"currency":"EUR"`),
		}, ErrCurrencyMismatch},

		// 5. The cart's amount is 3499; max_amount at the cart's amount is
		// accepted, one below it is refused.
		{"amount equals max_amount", chainSpec{
			intentEdit: edit(vecIntentMax, `"max_amount":3499`),
		}, nil},
		{"amount is max_amount + 1", chainSpec{
			intentEdit: edit(vecIntentMax, `"max_amount":3498`),
		}, ErrAmountExceedsMax},

		// 6. d002 is intent.json's second payee: accepted, so a check that
		// looked only at payees[0] goes red. d003 is not listed.
		{"payee is the second listed", chainSpec{
			cartEdit: edit(vecCartPayee, "7e570000-0000-4000-8000-00000000d002"),
		}, nil},
		{"payee not listed", chainSpec{
			cartEdit: edit(vecCartPayee, "7e570000-0000-4000-8000-00000000d003"),
		}, ErrPayeeNotAllowed},

		// 7. The cart expires at 1795001000. The intent is moved to expire
		// at that second (accepted) and one second before it (refused), so
		// the cart stays inside its own lifetime cap.
		{"cart expires with the intent", chainSpec{
			intentEdit: edit(vecIntentExpires, `"expires_at":1795001000`),
		}, nil},
		{"cart outlives the intent by 1 s", chainSpec{
			intentEdit: edit(vecIntentExpires, `"expires_at":1795000999`),
		}, ErrCartOutlivesIntent},
	}
}

// AC1: each check refuses with its own error, and the boundaries hold.
func TestCheckChain_EachCheckRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range chainCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in, c := chainPair(t, tc.spec)
			if err := checkChain(in, c); !errors.Is(err, tc.want) {
				t.Fatalf("checkChain = %v, want %v", err, tc.want)
			}
		})
	}
}

// The error is the sentinel itself, not a wrapper, so its text is fixed and
// can't carry a mandate's values (chain.go's comment; SPEC-003 AC6).
func TestCheckChain_ReturnsBareSentinels(t *testing.T) {
	t.Parallel()
	for _, tc := range chainCases() {
		if tc.want == nil {
			continue
		}
		in, c := chainPair(t, tc.spec)
		if err := checkChain(in, c); err != tc.want { //nolint:errorlint // identity is the point
			t.Errorf("%s: checkChain = %#v, want the bare sentinel %v", tc.name, err, tc.want)
		}
	}
}

// 3a's rule: a value whose ok is unset is refused, for either argument. The
// values are real verified ones with only ok cleared, so check 0 is the only
// check they fail, and this test isolates it. Zero values would fail check 1
// too, so a test on them would go red for the wrong reason (review S1).
func TestCheckChain_NotVerifiedRefused(t *testing.T) {
	t.Parallel()
	in, c := chainPair(t, chainSpec{})
	if err := checkChain(in, c); err != nil {
		t.Fatalf("committed pair: %v", err)
	}
	badIn := in
	badIn.ok = false
	if err := checkChain(badIn, c); !errors.Is(err, ErrNotVerified) {
		t.Errorf("intent with ok unset: %v, want ErrNotVerified", err)
	}
	badC := c
	badC.ok = false
	if err := checkChain(in, badC); !errors.Is(err, ErrNotVerified) {
		t.Errorf("cart with ok unset: %v, want ErrNotVerified", err)
	}
}

// Check 1 is first absolutely, not only before one neighbour (review S2;
// Ivan, 2026-12-31). The pair fails every content check at once: the
// cart names another intent, is signed by agent B, its body names a third
// agent, and its currency, amount, payee and expiry are all outside the
// intent. With check 1 in any other position, an earlier check would report
// first, so only the digest error at this position passes. Check 0 passes
// here, because both values are verified.
func TestCheckChain_DigestReportedFirst(t *testing.T) {
	t.Parallel()
	in, c := chainPair(t, chainSpec{
		intentEdit: edits(
			edit(vecIntentMax, `"max_amount":3498`),
			edit(vecIntentExpires, `"expires_at":1795000999`),
		),
		keepDigest: true,
		byAgentB:   true,
		cartEdit: edits(
			edit(testAgent.String(), agentC.String()),
			edit(vecCartCurrency, `"currency":"EUR"`),
			edit(vecCartPayee, "7e570000-0000-4000-8000-00000000d003"),
		),
	})
	// Setup: each of checks 1-7 would refuse this pair on its own. These
	// read the same values checkChain reads, so a setup that stopped failing
	// one of them is caught here, not by a weaker passing test.
	sum := in.Signed().Digest
	switch {
	case hex.EncodeToString(sum[:]) == c.IntentDigest():
		t.Fatal("setup: digest matches")
	case c.Signed().AgentID == in.AgentID():
		t.Fatal("setup: signer is the intent's agent")
	case c.AgentID() == c.Signed().AgentID:
		t.Fatal("setup: cart agent_id is its signer")
	case c.Currency() == in.Currency():
		t.Fatal("setup: currency matches")
	case c.Amount() <= in.MaxAmount():
		t.Fatal("setup: amount within max")
	case slices.Contains(in.Payees(), c.PayeeAccountID()):
		t.Fatal("setup: payee allowed")
	case c.ExpiresAt() <= in.ExpiresAt():
		t.Fatal("setup: cart expires with or before the intent")
	}
	if err := checkChain(in, c); !errors.Is(err, ErrIntentDigestMismatch) {
		t.Fatalf("checkChain = %v, want ErrIntentDigestMismatch", err)
	}
}

// Order of 2 and 3: agent B signs a cart whose body copies the intent's
// agent_id (A). Both checks fail. The authority error is the one reported,
// because the agent is unauthorised; the body's claim is secondary.
func TestCheckChain_UnauthorisedKeyReportedFirst(t *testing.T) {
	t.Parallel()
	in, c := chainPair(t, chainSpec{byAgentB: true})
	if c.AgentID() != testAgent || c.Signed().AgentID != agentB {
		t.Fatalf("setup: body agent %s, signer %s", c.AgentID(), c.Signed().AgentID)
	}
	if err := checkChain(in, c); !errors.Is(err, ErrAgentNotAuthorised) {
		t.Fatalf("checkChain = %v, want ErrAgentNotAuthorised", err)
	}
}

// Order of 4 and 5: a cart in the wrong currency and over max_amount is
// reported for currency, since its amount is not comparable.
func TestCheckChain_CurrencyBeforeAmount(t *testing.T) {
	t.Parallel()
	in, c := chainPair(t, chainSpec{
		intentEdit: edit(vecIntentMax, `"max_amount":3498`),
		cartEdit:   edit(vecCartCurrency, `"currency":"EUR"`),
	})
	if err := checkChain(in, c); !errors.Is(err, ErrCurrencyMismatch) {
		t.Fatalf("checkChain = %v, want ErrCurrencyMismatch", err)
	}
}

// The committed JWS vectors are a bound pair, unedited.
func TestCheckChain_CommittedJWSVectors(t *testing.T) {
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
	if err := checkChain(in, c); err != nil {
		t.Fatalf("checkChain = %v, want nil", err)
	}
}
