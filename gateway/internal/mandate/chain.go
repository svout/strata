package mandate

import (
	"encoding/hex"
	"slices"
)

// checkChain reports whether a verified cart may be executed under a verified
// intent: whether the cart is bound to this intent, was signed by the agent
// the intent authorises, and stays inside the intent's limits (SPEC-003
// subtask 4, AC1; ADR-130 §2, §4). It compares two parsed mandates field by
// field, with plain equality. That is sound because every field it compares
// has one accepted spelling at parse time:
//   - identifiers are canonical UUIDs (unmarshalID), compared as decoded values;
//   - the currency is three upper-case letters (validCurrency);
//   - intent_digest is lowercase hex (validDigest).
//
// It is pure: no store, no context, no clock. It claims nothing, so a cart it
// refuses keeps its nonce. That is why subtask 5 is to run it before checkCart,
// which is the only check that claims a nonce. The intended order (subtask 5,
// not yet wired) is verify → checkIntent → checkChain → checkCart. Each
// mandate's own window is checked once, the intent's by checkIntent and the
// cart's by checkCart. For a pair checkChain accepts, check 7 makes the
// cart's expiry the earlier of the two, so min(intent, cart) needs no separate
// computation (ADR-130 §4(v)).
//
// Each failure is its own fixed-text sentinel that names the field, never a
// type that carries the value. A field-error type tempts the next change to
// attach the offending amount, payee or agent. Mandate content must not reach
// error text, because error text is logged verbatim (SPEC-003 AC6;
// CLAUDE.md). checkChain returns the sentinel itself, unwrapped, so its error
// text is fixed (TestCheckChain_ReturnsBareSentinels). The rule then holds by
// construction rather than by discipline. A secondary reason: the sentinels
// form a closed set, which subtask 5 maps to reason codes with errors.Is.
//
// It is unexported until subtask 5 designs what code outside the package
// receives (3a's ⚠), the same as checkCart.
func checkChain(in VerifiedIntent, c VerifiedCart) error {
	// 0. Both values came from a successful verify (verified.go's rule for
	// consumers inside this package).
	if !in.ok || !c.ok {
		return ErrNotVerified
	}

	// 1. The precondition, not one check among several. The cart commits to
	// one exact signed intent through intent_digest, the SHA-256 of that
	// intent's payload bytes as received (ADR-130 §2). Until this holds, the
	// cart hasn't referenced this intent, and checks 2–7 would compare it
	// against an intent it never named. So this comes first, and reordering
	// it is not harmless (TestCheckChain_DigestReportedFirst fails every
	// check at once and expects this one).
	//
	// A plain comparison is correct here, not a constant-time one. Both the
	// intent and the digest arrive with the request, and whoever submitted
	// them already knows both. A timing difference leaks nothing they don't
	// have, so there is no secret to recover byte by byte. Both sides are in
	// one spelling: the parser accepts only lowercase canonical hex
	// (validDigest), and hex.EncodeToString writes lowercase.
	if hex.EncodeToString(in.s.Digest[:]) != c.m.IntentDigest {
		return ErrIntentDigestMismatch
	}

	// 2. Authority: the key that signed the cart belongs to the agent the
	// intent names (ADR-130 §4(i)). Signed().AgentID comes from the key
	// record, never the payload (TestVerify_AgentFromKeyNotPayload).
	//
	// 2 runs before 3 on purpose. A cart signed by an unauthorised key fails
	// here with the authority error, the more important signal, even if its
	// body copies the intent's agent_id. Only a cart whose key is authorised
	// but whose body names another agent reaches 3. With the order reversed,
	// an unauthorised agent would be reported as a body inconsistency
	// (TestCheckChain_UnauthorisedKeyReportedFirst).
	if c.s.AgentID != in.m.AgentID {
		return ErrAgentNotAuthorised
	}

	// 3. Defence in depth: the cart's own agent_id names the signer. With 2,
	// this also makes it equal the intent's agent_id, so comparing those two
	// as well would be a check no test could tell apart from its absence.
	if c.m.AgentID != c.s.AgentID {
		return ErrCartAgentMismatch
	}

	// 4. Currency before amount: comparing amounts in different currencies
	// means nothing, so a cart wrong in both is reported for currency.
	if c.m.Currency != in.m.Currency {
		return ErrCurrencyMismatch
	}

	// 5. Amounts are int64 minor units, both > 0 (parse.go), so this is an
	// exact integer comparison. Inclusive: a cart for the full max_amount is
	// allowed.
	if c.m.Amount > in.m.MaxAmount {
		return ErrAmountExceedsMax
	}

	// 6. Linear scan. The payload cap (MaxPayloadBytes) bounds the list to a
	// few hundred entries.
	if !slices.Contains(in.m.Payees, c.m.PayeeAccountID) {
		return ErrPayeeNotAllowed
	}

	// 7. Inclusive: a cart may expire at the same second as its intent.
	if c.m.ExpiresAt > in.m.ExpiresAt {
		return ErrCartOutlivesIntent
	}
	return nil
}
