package mandate

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Freshness: is a verified mandate usable now, and has this cart been used
// before (SPEC-003 subtask 3b, AC2 and AC4).
//
// Each mandate's own window is checked here, once. A cart's relation to its
// intent's expiry is checkChain's (chain.go), added on top of this check, not
// instead of it (decision 5). It requires the cart to expire no later than the
// intent, so for a pair checkChain accepted, the earlier of the two
// (ADR-130 §4(v)) is the cart's expiry, which checkCart checks.

// Lifetimes and skew (SPEC-003 3b, decision 3; Ivan, 2026-12-31). They are
// constants rather than settings: a value that differs between two gateways
// would let a cart one of them refuses through the other.
const (
	// ClockSkew is how far a signer's clock may be from ours, either way.
	ClockSkew = 30 * time.Second
	// IntentMaxLifetime caps expires_at - issued_at for an intent: a
	// permission an agent may hold for up to a day.
	IntentMaxLifetime = 24 * time.Hour
	// CartMaxLifetime caps it for a cart: a purchase being executed now.
	// It also bounds how long a human has to approve a flagged payment,
	// because P3's review queue sits inside it; a cart that expires during
	// review can't proceed, and the agent presents a fresh one (a named
	// consequence in SPEC-003 3b).
	CartMaxLifetime = 10 * time.Minute
	// NonceRetention is how long a claimed cart nonce is kept: the longest
	// acceptance window plus retentionMargin. It is derived, not chosen. A
	// cart is accepted from issued_at - ClockSkew to expires_at + ClockSkew,
	// a window of at most CartMaxLifetime + 2*ClockSkew measured on the
	// gateway's clock (TestCheckCart_RetentionCoversWindow).
	NonceRetention = CartMaxLifetime + 2*ClockSkew + retentionMargin
)

// retentionMargin is the gap allowed between the clock that measures the
// window and the one that runs the TTL (review B1; Ivan, 2026-12-31). The
// window is judged at the caller's now, but the key's TTL starts when the
// SET lands in Redis. With no margin, a claim at the window's first instant
// and a replay at its last, the replay's SET landing a few milliseconds
// later than the first one's had, would find the key gone. Across gateways
// the gap also includes their clock offset. Assumed: gateways' clocks agree
// within ClockSkew, and now is read for the decision, not long before it.
const retentionMargin = ClockSkew

// skewSeconds is ClockSkew in the mandates' unit, Unix seconds.
const skewSeconds = int64(ClockSkew / time.Second)

// nonceStore claims a key once. Claim reports true for the first claim of a
// key, false while that claim is held, and an error when it can't tell.
// It is an interface so that this package needs no Redis client
// (gateway/CLAUDE.md: Redis sits behind idem); idem.RedisNonces is the
// implementation. It is unexported until SPEC-003
// subtask 5 designs what code outside the package sees.
type nonceStore interface {
	Claim(ctx context.Context, key string, ttl time.Duration) (claimed bool, err error)
}

// checkIntent reports whether a verified intent is usable at now. An intent
// is not single-use, so it claims no nonce (decision 4, ADR-130 §5): it is a
// permission, not an effect, and is bounded by its expiry and by max_amount.
func checkIntent(now time.Time, v VerifiedIntent) error {
	if !v.ok {
		return ErrNotVerified
	}
	return checkWindow(now, v.m.IssuedAt, v.m.ExpiresAt, IntentMaxLifetime)
}

// checkCart reports whether a verified cart is usable at now, and claims its
// nonce if so. The claim comes after the window checks, so a cart refused by
// them doesn't use up its nonce (TestCheckCart_RefusedCartClaimsNothing).
// Subtask 5 must run checkChain (chain.go) before checkCart, or a cart it
// refuses would use up its nonce.
//
// The nonce is scoped to the agent that owns the signing key (Signed().AgentID,
// from the verifier's key record), never to the payload's agent_id
// (ADR-130 §5; Ivan, 2026-12-31). A global scope would let agent B use a
// nonce it saw from agent A first, so A's genuine cart came back as a replay;
// a scope by key would reset on key rotation and let an agent replay all its
// old carts by rotating. The agent survives rotation. The payload's agent_id
// is something the signer wrote; checkChain checks it against the key.
func checkCart(ctx context.Context, store nonceStore, now time.Time, v VerifiedCart) error {
	if !v.ok {
		return ErrNotVerified
	}
	if err := checkWindow(now, v.m.IssuedAt, v.m.ExpiresAt, CartMaxLifetime); err != nil {
		return err
	}
	claimed, err := store.Claim(ctx, cartNonceKey(v.s.AgentID, v.m.Nonce), NonceRetention)
	if err != nil {
		// The caller's context ended (client gone, request deadline): that
		// is the request's failure, not the store's, so it isn't reported as
		// an outage (review S3; lock.go's Lock does the same). Still a
		// refusal, and ctx.Err()'s text is fixed.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		// Fail closed, and say so: this is unavailability, not a replay.
		return ErrNonceStoreUnavailable
	}
	if !claimed {
		return ErrReplayed
	}
	return nil
}

// cartNonceKey is the store key for a cart nonce. The nonce is already in
// its one canonical spelling (validNonce), so two spellings of one nonce
// can't make two keys.
func cartNonceKey(agent uuid.UUID, nonce string) string {
	return "cart:" + agent.String() + ":" + nonce
}

// checkWindow applies the lifetime cap, then the not-yet-valid and expiry
// bounds, all inclusive at ClockSkew. The parser has already made
// 0 < issuedAt < expiresAt (parse.go), so expiresAt-issuedAt can't overflow
// and issuedAt-skewSeconds can't underflow. The end bound subtracts the skew
// from now rather than adding it to expiresAt, so it has no addition that
// could overflow. (An expires_at near MaxInt64 is refused earlier, by the
// lifetime cap: TestCheck_WindowBoundaries, "expires_at MaxInt64".)
//
// now is compared in whole seconds, rounded down for the start of the window
// and up for its end. Rounding the end down would accept a cart for up to a
// second after expires_at + ClockSkew, eating into retentionMargin
// (TestCheckWindow_EndRoundsUp).
func checkWindow(now time.Time, issuedAt, expiresAt int64, maxLifetime time.Duration) error {
	if expiresAt-issuedAt > int64(maxLifetime/time.Second) {
		return ErrLifetimeTooLong
	}
	floor := now.Unix()
	if issuedAt-skewSeconds > floor {
		return ErrNotYetValid
	}
	ceil := floor
	if now.Nanosecond() > 0 {
		ceil++
	}
	if ceil-skewSeconds > expiresAt {
		return ErrExpired
	}
	return nil
}
