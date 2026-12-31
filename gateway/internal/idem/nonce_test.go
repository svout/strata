package idem

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/svout/strata/gateway/internal/testutil"
)

// SPEC-003 3b: the nonce store. The mandate-level tests (replay, the
// 32-way race, fail closed) drive it through mandate's checkCart; these pin
// the store's own behaviour.

func newNonces(t *testing.T, rdb *redis.Client) *RedisNonces {
	t.Helper()
	n, err := NewRedisNonces(rdb)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// review N6: a client without ContextTimeoutEnabled is refused, because the
// 50 ms per-call budget doesn't hold on it; one with it is accepted.
func TestNewRedisNonces_RequiresContextTimeout(t *testing.T) {
	t.Parallel()
	without := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	with := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = without.Close(); _ = with.Close() })
	if n, err := NewRedisNonces(without); err == nil || n != nil {
		t.Fatal("accepted a client without ContextTimeoutEnabled")
	}
	if _, err := NewRedisNonces(with); err != nil {
		t.Fatalf("refused a client with ContextTimeoutEnabled: %v", err)
	}
}

// A free key is claimed with the given TTL; a second claim is refused and
// leaves the first claim's value and TTL as they were.
func TestRedisNonces_ClaimOnce(t *testing.T) {
	t.Parallel()
	rdb := testutil.Redis(t)
	n := newNonces(t, rdb)
	ctx := t.Context()
	const ttl = 660 * time.Second

	if ok, err := n.Claim(ctx, "cart:a:n1", ttl); err != nil || !ok {
		t.Fatalf("first claim = %v (%v), want true", ok, err)
	}
	name := noncePrefix + "cart:a:n1"
	first := rdb.Get(ctx, name).Val()
	if d := rdb.PTTL(ctx, name).Val(); d <= ttl-time.Second || d > ttl {
		t.Fatalf("PTTL = %s, want about %s", d, ttl)
	}
	if ok, err := n.Claim(ctx, "cart:a:n1", ttl); err != nil || ok {
		t.Fatalf("second claim = %v (%v), want false", ok, err)
	}
	if got := rdb.Get(ctx, name).Val(); got != first {
		t.Fatal("a refused claim overwrote the stored token")
	}
	if ok, err := n.Claim(ctx, "cart:a:n2", ttl); err != nil || !ok {
		t.Fatalf("another key = %v (%v), want true", ok, err)
	}
}

// NX: a key someone else set is not ours, and claiming it changes neither
// its value nor its TTL. Without NX, SET GET would still report "not ours"
// but overwrite the value and restart the TTL, so this is the test that
// fails when NX is dropped.
func TestRedisNonces_HeldKeyUntouched(t *testing.T) {
	t.Parallel()
	rdb := testutil.Redis(t)
	ctx := t.Context()
	name := noncePrefix + "cart:a:held"
	if err := rdb.Set(ctx, name, "theirs", 30*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	if ok, err := newNonces(t, rdb).Claim(ctx, "cart:a:held", 660*time.Second); err != nil || ok {
		t.Fatalf("claim of a held key = %v (%v), want false", ok, err)
	}
	if got := rdb.Get(ctx, name).Val(); got != "theirs" {
		t.Fatalf("value = %q, want %q", got, "theirs")
	}
	if d := rdb.PTTL(ctx, name).Val(); d > 30*time.Second {
		t.Fatalf("PTTL = %s: the TTL was reset", d)
	}
}

// retryHook sends every command twice, the way go-redis's retry does when a
// connection drops after Redis applied the command: the same Cmd, so the
// same arguments, sent again, and the caller sees only the second reply.
// The first reply is discarded whatever it was, because in the real case it
// was lost. (It must not stop on the first error: a SET NX GET on a free key
// replies redis.Nil, which go-redis returns as an error, and stopping there
// meant this test never retried; the "own token" mutant found that.)
type retryHook struct{}

func (retryHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (retryHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (retryHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		_ = next(ctx, cmd) // applied, reply lost
		return next(ctx, cmd)
	}
}

// SPEC-003 3b, decision 2 (Ivan, 2026-12-31): a retried SET that had already
// landed finds this call's own token and is a claim, not a replay. With
// SETNX, or a token compared wrongly, this first submission would come back
// as a replay. A second Claim is a new call with a new token, and is refused.
func TestRedisNonces_RetriedSetIsClaimed(t *testing.T) {
	t.Parallel()
	rdb := testutil.Redis(t)
	rdb.AddHook(retryHook{})
	n := newNonces(t, rdb)
	if ok, err := n.Claim(t.Context(), "cart:a:retried", 660*time.Second); err != nil || !ok {
		t.Fatalf("retried first claim = %v (%v), want true", ok, err)
	}
	if ok, err := n.Claim(t.Context(), "cart:a:retried", 660*time.Second); err != nil || ok {
		t.Fatalf("a new call = %v (%v), want false: that is a replay", ok, err)
	}
}

// A retention under one second is refused before Redis is called: go-redis
// would send no expiry for zero or less, keeping the key forever. One
// second, the smallest accepted, is a real expiry.
func TestRedisNonces_RetentionBothEnds(t *testing.T) {
	t.Parallel()
	rdb := testutil.Redis(t)
	n := newNonces(t, rdb)
	ctx := t.Context()
	for _, ttl := range []time.Duration{-time.Second, 0, time.Second - time.Millisecond} {
		if ok, err := n.Claim(ctx, "cart:a:short", ttl); err == nil || ok {
			t.Errorf("ttl %s: claim = %v (%v), want an error", ttl, ok, err)
		}
	}
	if rdb.Exists(ctx, noncePrefix+"cart:a:short").Val() != 0 {
		t.Fatal("a refused retention wrote the key")
	}
	if ok, err := n.Claim(ctx, "cart:a:short", time.Second); err != nil || !ok {
		t.Fatalf("ttl 1s: claim = %v (%v), want true", ok, err)
	}
	if d := rdb.PTTL(ctx, noncePrefix+"cart:a:short").Val(); d <= 0 || d > time.Second {
		t.Fatalf("PTTL = %s, want an expiry of at most 1s", d)
	}
}

// Redis down or silent: Claim returns ErrNonceStore, not "already claimed",
// without the Redis address in its text (review S2), and within about the
// call budget. The caller turns the error into
// mandate.ErrNonceStoreUnavailable (TestCheckCart_StoreErrorFailsClosed).
func TestRedisNonces_UnavailableIsAnError(t *testing.T) {
	t.Parallel()
	down := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = down.Close() })
	for name, rdb := range map[string]*redis.Client{"down": down, "silent": silentRedis(t, true)} {
		start := time.Now()
		ok, err := newNonces(t, rdb).Claim(t.Context(), "cart:a:n", 660*time.Second)
		if !errors.Is(err, ErrNonceStore) || ok {
			t.Errorf("%s: claim = %v (%v), want ErrNonceStore", name, ok, err)
		}
		if err != nil && strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: address in error text: %v", name, err)
		}
		if d := time.Since(start); d > 200*time.Millisecond {
			t.Errorf("%s: took %s, want about the %s budget", name, d, redisCallTimeout)
		}
	}
}
