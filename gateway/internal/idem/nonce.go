package idem

import (
	"context"
	"crypto/rand"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// noncePrefix namespaces the nonce keys. The rest of the key is chosen by
// package mandate ("cart:<agent>:<nonce>"), which owns what a nonce's scope
// is; this package only stores it (gateway/CLAUDE.md: Redis sits behind
// idem).
const noncePrefix = "nonce:"

// errNonceTTL refuses a retention under one second. go-redis sends no expiry
// at all for a TTL of zero or less, so such a call would keep the key
// forever (SetArgs, go-redis v9.22.0 string_commands.go).
var errNonceTTL = errors.New("idem: nonce retention under one second")

// ErrNonceStore is Claim's error when Redis doesn't answer. Its text is
// fixed: go-redis's own error can carry the Redis address, and an error's
// text is logged verbatim wherever a caller logs it (review S2).
var ErrNonceStore = errors.New("idem: nonce store unavailable")

// errNoContextTimeout refuses a client without ContextTimeoutEnabled, on
// which redisCallTimeout wouldn't bound a call (review N6).
var errNoContextTimeout = errors.New("idem: redis client needs ContextTimeoutEnabled")

// RedisNonces claims single-use keys in Redis for package mandate's nonce
// check. Unlike RedisLocker it doesn't fail open: Claim returns Redis's
// error, and the caller refuses the mandate (SPEC-003 3b; ADR-119's
// fail-open is for an optimisation, and this is an authorisation check).
// It doesn't log; the caller decides what a failure means.
type RedisNonces struct {
	rdb *redis.Client
}

// NewRedisNonces returns a RedisNonces on rdb. It refuses a client without
// ContextTimeoutEnabled, because without it a stalled Redis holds each call
// for the client's own dial and read timeouts instead of redisCallTimeout.
func NewRedisNonces(rdb *redis.Client) (*RedisNonces, error) {
	if !rdb.Options().ContextTimeoutEnabled {
		return nil, errNoContextTimeout
	}
	return &RedisNonces{rdb: rdb}, nil
}

// Claim sets key for ttl if it is unset, and reports whether this call set
// it. It returns ErrNonceStore when Redis didn't answer, so whether the key
// was set is unknown, and errNonceTTL, without calling Redis, for a ttl
// under one second.
//
// It is SET NX GET with a random token, not SETNX, for the reason tryLock
// is (lock.go; SPEC-002 8b-iii should 1). go-redis retries a command whose
// connection dropped by sending the same command again, and if Redis had
// applied the first SET, the retry finds the key already set. SETNX would
// call that a replay, reporting an authorisation refusal for what was a
// network failure, which SPEC-003 AC5 forbids. GET returns the value the key
// held, so finding our own token means this call set it. NX with GET needs
// Redis 7.0 or later; an older server rejects it, so every claim errors and
// every cart is refused: closed, not open.
//
// The token lives for this one call, and that is the point: go-redis's
// internal retry resends this call's command, so it carries this token
// (TestRedisNonces_RetriedSetIsClaimed). A client retrying the request is a
// new call with a new token, so it gets "already claimed", which is correct,
// because that is a replay. Don't widen the token's lifetime (per request,
// per client) to make client retries succeed: that would turn a replay into
// a claim.
func (n *RedisNonces) Claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	if ttl < time.Second {
		return false, errNonceTTL
	}
	ctx, cancel := context.WithTimeout(ctx, redisCallTimeout)
	defer cancel()
	token := rand.Text()
	prev, err := n.rdb.SetArgs(ctx, noncePrefix+key, token, redis.SetArgs{Mode: "NX", TTL: ttl, Get: true}).Result()
	switch {
	case errors.Is(err, redis.Nil):
		return true, nil // the key was free, and is now ours
	case err != nil:
		return false, ErrNonceStore
	default:
		return prev == token, nil
	}
}
