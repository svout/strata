package mandate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/svout/strata/gateway/internal/idem"
	"github.com/svout/strata/gateway/internal/testutil"
)

// SPEC-003 subtask 3b: per-mandate expiry (AC4) and the cart nonce (AC2).
// Every test drives checkIntent or checkCart, the functions subtask 5 will
// call, not checkWindow on its own.

func redisNonces(t testing.TB, rdb *redis.Client) *idem.RedisNonces {
	t.Helper()
	n, err := idem.NewRedisNonces(rdb)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// fakeStore is a nonceStore in memory. It counts calls, records keys, and
// returns err if set.
type fakeStore struct {
	mu    sync.Mutex
	held  map[string]bool
	keys  []string
	calls int
	err   error
	// ctxDone records whether the context Claim received had ended.
	ctxDone bool
}

func (s *fakeStore) Claim(ctx context.Context, key string, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.ctxDone = ctx.Err() != nil
	s.keys = append(s.keys, key)
	if s.err != nil {
		return false, s.err
	}
	if s.held == nil {
		s.held = map[string]bool{}
	}
	if s.held[key] {
		return false, nil
	}
	s.held[key] = true
	return true, nil
}

// The committed vectors' window and nonce, replaced by mandateAt. Each must
// occur once in its vector (mandateAt checks).
const (
	cartWindow   = `"issued_at":1795000100,"expires_at":1795001000,"nonce":"VEVTVC1PTkxZLWNhcnQwMA"`
	intentWindow = `"issued_at":1795000000,"expires_at":1795003600,"nonce":"VEVTVC1PTkxZLWludGVudA"`
)

// freshNonce returns a new valid nonce: 16 random bytes, base64url.
func freshNonce(t testing.TB) string {
	t.Helper()
	b := make([]byte, nonceBytes)
	_, _ = rand.Read(b)
	return enc(b)
}

// mandateAt returns vector name with its window and nonce replaced, signed
// with priv under kid. edit, if set, changes the payload further.
func mandateAt(t testing.TB, priv ed25519.PrivateKey, kid, name string, issued, expires int64, nonce string, edit func(string) string) []byte {
	t.Helper()
	old := cartWindow
	if name == "intent.json" {
		old = intentWindow
	}
	p := string(vector(t, name))
	if strings.Count(p, old) != 1 {
		t.Fatalf("%s: window not found once", name)
	}
	p = strings.Replace(p, old, fmt.Sprintf(`"issued_at":%d,"expires_at":%d,"nonce":%q`, issued, expires, nonce), 1)
	if edit != nil {
		p = edit(p)
	}
	return sign(priv, `{"alg":"EdDSA","kid":"`+kid+`"}`, []byte(p))
}

func cartAt(t testing.TB, v *Verifier, issued, expires int64, nonce string) VerifiedCart {
	t.Helper()
	c, err := v.VerifyCart(mandateAt(t, testPriv, testKid, "cart.json", issued, expires, nonce, nil))
	if err != nil {
		t.Fatalf("cart [%d, %d]: %v", issued, expires, err)
	}
	return c
}

func intentAt(t testing.TB, v *Verifier, issued, expires int64) VerifiedIntent {
	t.Helper()
	in, err := v.VerifyIntent(mandateAt(t, testPriv, testKid, "intent.json", issued, expires, freshNonce(t), nil))
	if err != nil {
		t.Fatalf("intent [%d, %d]: %v", issued, expires, err)
	}
	return in
}

const (
	t0   = int64(1795000000) // a "now" for the boundary tests
	skew = int64(ClockSkew / time.Second)
)

// AC4: each bound is inclusive, accepted at the boundary and refused one
// second past it, with its own error, for both mandate types. Lifetime is
// checked against each type's own maximum, so a cart at the intent's maximum
// is refused.
func TestCheck_WindowBoundaries(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	now := time.Unix(t0, 0)
	cartMax := int64(CartMaxLifetime / time.Second)
	intentMax := int64(IntentMaxLifetime / time.Second)
	type window struct{ issued, expires int64 }
	type tc struct {
		name string
		w    window
		want error
	}
	// cases are the same for both types except the lifetime cap.
	cases := func(maxLife int64) []tc {
		return []tc{
			{"expires at now-skew", window{t0 - skew - 60, t0 - skew}, nil},
			{"expires 1s before now-skew", window{t0 - skew - 61, t0 - skew - 1}, ErrExpired},
			{"issued at now+skew", window{t0 + skew, t0 + skew + 60}, nil},
			{"issued 1s after now+skew", window{t0 + skew + 1, t0 + skew + 61}, ErrNotYetValid},
			{"lifetime at max", window{t0 - 10, t0 - 10 + maxLife}, nil},
			{"lifetime max+1s", window{t0 - 10, t0 - 9 + maxLife}, ErrLifetimeTooLong},
			{"expires_at MaxInt64", window{t0, math.MaxInt64}, ErrLifetimeTooLong},
		}
	}
	for _, kind := range []struct {
		name  string
		max   int64
		check func(window) error
	}{
		{"cart", cartMax, func(w window) error {
			return checkCart(t.Context(), &fakeStore{}, now, cartAt(t, v, w.issued, w.expires, freshNonce(t)))
		}},
		{"intent", intentMax, func(w window) error {
			return checkIntent(now, intentAt(t, v, w.issued, w.expires))
		}},
	} {
		for _, c := range cases(kind.max) {
			err := kind.check(c.w)
			if (c.want == nil && err != nil) || !errors.Is(err, c.want) {
				t.Errorf("%s, %s: err = %v, want %v", kind.name, c.name, err, c.want)
			}
		}
	}
	// A cart at the intent's lifetime is too long: the caps are per type.
	err := checkCart(t.Context(), &fakeStore{}, now, cartAt(t, v, t0-10, t0-10+intentMax, freshNonce(t)))
	if !errors.Is(err, ErrLifetimeTooLong) {
		t.Errorf("cart at the intent's max lifetime: err = %v, want ErrLifetimeTooLong", err)
	}
}

// The window's end is compared with now rounded up, its start with now
// rounded down, so the window is exactly [issued_at - skew, expires_at +
// skew] in real time. Rounding the end down would accept a cart for up to a
// second more, when its nonce may already have expired from the store.
func TestCheckWindow_EndRoundsUp(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	issued, expires := t0, t0+60
	at := func(sec int64, nsec int64) error {
		return checkCart(t.Context(), &fakeStore{}, time.Unix(sec, nsec), cartAt(t, v, issued, expires, freshNonce(t)))
	}
	if err := at(expires+skew, 0); err != nil {
		t.Errorf("at expires_at+skew: %v", err)
	}
	if err := at(expires+skew, 1); !errors.Is(err, ErrExpired) {
		t.Errorf("1ns after expires_at+skew: err = %v, want ErrExpired", err)
	}
	if err := at(issued-skew, 0); err != nil {
		t.Errorf("at issued_at-skew: %v", err)
	}
	if err := at(issued-skew-1, 999_999_999); !errors.Is(err, ErrNotYetValid) {
		t.Errorf("1ns before issued_at-skew: err = %v, want ErrNotYetValid", err)
	}
}

// AC2: NonceRetention covers every instant at which a cart of the longest
// lifetime is accepted, found through checkCart itself rather than from the
// constants, so the rule in NonceRetention's comment is checked against the
// code it describes.
func TestCheckCart_RetentionCoversWindow(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	issued := t0
	expires := issued + int64(CartMaxLifetime/time.Second)
	accepted := func(at time.Time) bool {
		return checkCart(t.Context(), &fakeStore{}, at, cartAt(t, v, issued, expires, freshNonce(t))) == nil
	}
	first, last := time.Unix(issued-skew, 0), time.Unix(expires+skew, 0)
	if !accepted(first) || accepted(first.Add(-time.Nanosecond)) {
		t.Fatalf("the window does not start at %v", first)
	}
	if !accepted(last) || accepted(last.Add(time.Nanosecond)) {
		t.Fatalf("the window does not end at %v", last)
	}
	// review B1: the retention must exceed the window by the margin, not
	// merely equal it, because the TTL starts on Redis's clock.
	if w := last.Sub(first); w+retentionMargin > NonceRetention || retentionMargin < ClockSkew {
		t.Fatalf("window %s + margin %s exceeds retention %s, or the margin is under ClockSkew", w, retentionMargin, NonceRetention)
	}
}

// A value that didn't come from a successful verify is refused, and the
// store is never asked.
func TestCheck_NotVerifiedRefused(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	now := time.Unix(t0, 0)
	failedCart, err := v.VerifyCart(mandateAt(t, otherPriv, testKid, "cart.json", t0, t0+60, freshNonce(t), nil))
	if err == nil {
		t.Fatal("a cart signed by the wrong key verified")
	}
	failedIntent, err := v.VerifyIntent(mandateAt(t, otherPriv, testKid, "intent.json", t0, t0+60, freshNonce(t), nil))
	if err == nil {
		t.Fatal("an intent signed by the wrong key verified")
	}
	for name, c := range map[string]VerifiedCart{"zero cart": {}, "failed cart": failedCart} {
		s := &fakeStore{}
		if err := checkCart(t.Context(), s, now, c); !errors.Is(err, ErrNotVerified) || s.calls != 0 {
			t.Errorf("%s: err = %v, store calls = %d; want ErrNotVerified, 0", name, err, s.calls)
		}
	}
	for name, in := range map[string]VerifiedIntent{"zero intent": {}, "failed intent": failedIntent} {
		if err := checkIntent(now, in); !errors.Is(err, ErrNotVerified) {
			t.Errorf("%s: err = %v, want ErrNotVerified", name, err)
		}
	}
}

// The claim is the last check, so a cart refused for its window doesn't
// use up its nonce: the same cart presented in its window is still accepted.
func TestCheckCart_RefusedCartClaimsNothing(t *testing.T) {
	t.Parallel()
	v := testVerifier(t)
	s := &fakeStore{}
	n := freshNonce(t)
	for name, c := range map[string]VerifiedCart{
		"expired":                  cartAt(t, v, t0-200, t0-100, n),
		"early":                    cartAt(t, v, t0+100, t0+200, n),
		"too long":                 cartAt(t, v, t0, t0+int64(CartMaxLifetime/time.Second)+1, n),
		"too long, ends in window": cartAt(t, v, t0-1, t0+int64(CartMaxLifetime/time.Second), n),
	} {
		if err := checkCart(t.Context(), s, time.Unix(t0, 0), c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if s.calls != 0 {
		t.Fatalf("store called %d times for refused carts", s.calls)
	}
	if err := checkCart(t.Context(), s, time.Unix(t0, 0), cartAt(t, v, t0, t0+60, n)); err != nil {
		t.Fatalf("the same nonce in its window: %v", err)
	}
}

// A store error is ErrNonceStoreUnavailable, never ErrReplayed (AC5 keeps
// "not authorised" and "couldn't tell" apart), and carries none of the
// store error's text, which can hold an address.
func TestCheckCart_StoreErrorFailsClosed(t *testing.T) {
	t.Parallel()
	s := &fakeStore{err: errors.New("dial tcp 10.0.0.7:6379: connection refused")}
	err := checkCart(t.Context(), s, time.Unix(t0, 0), cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t)))
	if !errors.Is(err, ErrNonceStoreUnavailable) || errors.Is(err, ErrReplayed) {
		t.Fatalf("err = %v, want ErrNonceStoreUnavailable only", err)
	}
	if strings.Contains(err.Error(), "10.0.0.7") {
		t.Fatalf("store error text leaked: %v", err)
	}
}

// review S3: when the caller's context has ended, the store's error is the
// context's, not an outage: checkCart returns ctx.Err(), never
// ErrNonceStoreUnavailable or ErrReplayed. Still a refusal.
func TestCheckCart_CancelledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := &fakeStore{err: errors.New("context canceled")}
	err := checkCart(ctx, s, time.Unix(t0, 0), cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t)))
	if !s.ctxDone {
		t.Fatal("the store did not see the ended context: the test checks nothing")
	}
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrNonceStoreUnavailable) || errors.Is(err, ErrReplayed) {
		t.Fatalf("err = %v, want context.Canceled only", err)
	}
	// A live context with a failing store is still an outage.
	if err := checkCart(t.Context(), &fakeStore{err: errors.New("x")}, time.Unix(t0, 0), cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t))); !errors.Is(err, ErrNonceStoreUnavailable) {
		t.Fatalf("live context: err = %v, want ErrNonceStoreUnavailable", err)
	}
}

// The nonce is scoped to the agent that owns the signing key (ADR-130 §5;
// Ivan, 2026-12-31):
//   - the key uses Signed().AgentID even when the payload's agent_id names
//     someone else;
//   - two agents may use the same nonce value, so agent B can't make agent
//     A's genuine cart look like a replay by using A's nonce first;
//   - each agent's second use is still a replay.
func TestCheckCart_NonceScopedByKeyAgent(t *testing.T) {
	t.Parallel()
	agentB := uuid.MustParse("7e570000-0000-4000-8000-00000000c002")
	vA := testVerifier(t)
	vB, err := NewVerifier("test-only-key-2", otherPriv.Public().(ed25519.PublicKey), agentB)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(t0, 0)
	n := freshNonce(t)
	s := &fakeStore{}

	// A cart from A whose payload claims to be from agent c999.
	lying, err := vA.VerifyCart(mandateAt(t, testPriv, testKid, "cart.json", t0, t0+60, n, func(p string) string {
		return strings.Replace(p, testAgent.String(), "7e570000-0000-4000-8000-00000000c999", 1)
	}))
	if err != nil {
		t.Fatal(err)
	}
	if lying.AgentID() == testAgent {
		t.Fatal("payload agent_id not replaced: the test checks nothing")
	}
	if err := checkCart(t.Context(), s, now, lying); err != nil {
		t.Fatal(err)
	}
	if want := "cart:" + testAgent.String() + ":" + n; s.keys[0] != want {
		t.Fatalf("store key = %q, want %q (the key's agent, not the payload's)", s.keys[0], want)
	}

	// B, first with A's nonce: its own namespace, so accepted.
	fromB, err := vB.VerifyCart(mandateAt(t, otherPriv, "test-only-key-2", "cart.json", t0, t0+60, n, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkCart(t.Context(), s, now, fromB); err != nil {
		t.Fatalf("agent B with agent A's nonce: %v", err)
	}
	if err := checkCart(t.Context(), s, now, fromB); !errors.Is(err, ErrReplayed) {
		t.Fatalf("agent B's replay: err = %v, want ErrReplayed", err)
	}
	if err := checkCart(t.Context(), s, now, cartAt(t, vA, t0, t0+60, n)); !errors.Is(err, ErrReplayed) {
		t.Fatalf("agent A's replay: err = %v, want ErrReplayed", err)
	}
}

// AC2, against Redis: a replay is refused, a fresh nonce is accepted, and
// the stored key is the agent-scoped one with NonceRetention as its TTL.
func TestCheckCart_ReplayRedis(t *testing.T) {
	t.Parallel()
	rdb := testutil.Redis(t)
	store := redisNonces(t, rdb)
	v := testVerifier(t)
	now := time.Unix(t0, 0)
	n := freshNonce(t)
	c := cartAt(t, v, t0, t0+60, n)

	if err := checkCart(t.Context(), store, now, c); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := checkCart(t.Context(), store, now, c); !errors.Is(err, ErrReplayed) {
		t.Fatalf("replay: err = %v, want ErrReplayed", err)
	}
	if err := checkCart(t.Context(), store, now, cartAt(t, v, t0, t0+60, freshNonce(t))); err != nil {
		t.Fatalf("fresh nonce: %v", err)
	}
	key := "nonce:cart:" + testAgent.String() + ":" + n
	if d := rdb.PTTL(t.Context(), key).Val(); d <= NonceRetention-time.Second || d > NonceRetention {
		t.Fatalf("PTTL(%s) = %s, want about %s", key, d, NonceRetention)
	}
}

// burstSize is how many concurrent submissions of one cart the burst tests
// make.
const burstSize = 32

// claimBurst submits one cart burstSize times at once, through checkCart and
// Redis, and counts the outcomes. Any other error fails the test.
func claimBurst(t *testing.T, store *idem.RedisNonces) (ok, replayed, unavailable int) {
	t.Helper()
	c := cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t))
	errs := make(chan error, burstSize)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range burstSize {
		wg.Go(func() {
			<-start
			errs <- checkCart(t.Context(), store, time.Unix(t0, 0), c)
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrReplayed):
			replayed++
		case errors.Is(err, ErrNonceStoreUnavailable):
			unavailable++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	return ok, replayed, unavailable
}

// warmPool opens n connections on rdb and leaves them idle in its pool, under
// a deadline far longer than redisCallTimeout. The dials and handshakes then
// happen here, not inside a claim's 50 ms.
//
// Each connection is held (rdb.Conn) until all n are open, so they are n
// distinct connections. Concurrent PINGs don't guarantee that: a PING that
// finishes first returns its connection, and a later one reuses it instead of
// dialing (in CI that warmed 31 of 32, caught by the count below). Conn.Close
// puts a healthy connection back in rdb's pool (go-redis StickyConnPool
// freeConn). go-redis keeps idle connections (MaxIdleConns 0 closes none;
// ConnMaxIdleTime is 30 min), and the count is checked, so a pool that dropped
// them fails here rather than letting the burst dial again.
func warmPool(t *testing.T, rdb *redis.Client, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	held := make([]*redis.Conn, 0, n)
	for range n {
		cn := rdb.Conn()
		held = append(held, cn)
		if err := cn.Ping(ctx).Err(); err != nil {
			t.Fatalf("warm: %v", err)
		}
	}
	for _, cn := range held {
		if err := cn.Close(); err != nil {
			t.Fatalf("warm: return connection: %v", err)
		}
	}
	if got := int(rdb.PoolStats().IdleConns); got < n {
		t.Fatalf("warm: %d idle connections in the pool, want at least %d", got, n)
	}
}

// AC2: burstSize concurrent submissions of one cart give exactly one success
// and every other is a replay, through checkCart and Redis.
//
// The pool is warmed first, so this measures the claim, not connection set-up.
// Cold, each submission had to dial a new connection inside its own 50 ms
// budget. On a CI runner, just after the Redis container started, 16 of 32
// came back unavailable (2026-12-31; go-redis waits for the dial on the
// caller's context, internal/pool/pool.go queuedNewConn). The pool is larger
// than the burst (warmPool checks), so no submission waits for a connection
// either. Shedding under load is TestCheckCart_BurstShedsAsUnavailable's.
func TestCheckCart_ConcurrentClaimOnce(t *testing.T) {
	t.Parallel()
	base := testutil.Redis(t)
	opts := *base.Options()
	opts.PoolSize = 2 * burstSize
	rdb := redis.NewClient(&opts)
	t.Cleanup(func() { _ = rdb.Close() })
	warmPool(t, rdb, burstSize)

	ok, replayed, unavailable := claimBurst(t, redisNonces(t, rdb))
	if ok != 1 || replayed != burstSize-1 {
		t.Fatalf("%d accepted, %d replays, %d unavailable; want 1, %d, 0", ok, replayed, unavailable, burstSize-1)
	}
}

// slowConn delays every write by delay, so a command holds its connection at
// least that long.
type slowConn struct {
	net.Conn
	delay time.Duration
}

func (c slowConn) Write(b []byte) (int, error) {
	time.Sleep(c.delay)
	return c.Conn.Write(b)
}

// A documented capacity characteristic, not a bug: when acquiring a
// connection takes longer than redisCallTimeout, a claim is refused as
// unavailable, and since checkCart fails closed, so is the payment. What
// still holds under load is that at most one submission succeeds, and every
// other is a replay or unavailable, never a second success. The acquisition
// is made slow on purpose, in the two ways it happens:
//   - cold dial: every dial takes longer than the budget (what CI hit);
//   - pool wait: a pool of 4 serves the burst, each command holding its
//     connection for 10 ms, so later submissions queue past 50 ms.
//
// The production consequence and the store decision are SPEC-003's (3b,
// subtask 5) and ADR-130's.
func TestCheckCart_BurstShedsAsUnavailable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		opts func(*redis.Options)
		warm bool
	}{
		{"cold dial", func(o *redis.Options) {
			d := &net.Dialer{}
			o.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
				time.Sleep(60 * time.Millisecond) // longer than redisCallTimeout (50 ms)
				return d.DialContext(ctx, network, addr)
			}
		}, false},
		{"pool wait", func(o *redis.Options) {
			o.PoolSize = 4
			d := &net.Dialer{}
			o.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
				cn, err := d.DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return slowConn{cn, 10 * time.Millisecond}, nil
			}
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := testutil.Redis(t)
			opts := *base.Options()
			tc.opts(&opts)
			rdb := redis.NewClient(&opts)
			t.Cleanup(func() { _ = rdb.Close() })
			if tc.warm {
				warmPool(t, rdb, opts.PoolSize)
			}
			ok, replayed, unavailable := claimBurst(t, redisNonces(t, rdb))
			if ok > 1 {
				t.Fatalf("%d accepted; at most one submission of a cart may succeed", ok)
			}
			if ok+replayed+unavailable != burstSize {
				t.Fatalf("%d + %d + %d outcomes, want %d", ok, replayed, unavailable, burstSize)
			}
			if unavailable == 0 {
				t.Fatalf("no submission shed (%d accepted, %d replays): the slowed acquisition didn't reach the budget, so this test measured nothing", ok, replayed)
			}
			t.Logf("%d accepted, %d replays, %d unavailable", ok, replayed, unavailable)
		})
	}
}

// Redis down, end to end: the cart is refused as unavailable, and the error
// doesn't carry the address.
func TestCheckCart_RedisDownFailsClosed(t *testing.T) {
	t.Parallel()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	err := checkCart(t.Context(), redisNonces(t, rdb), time.Unix(t0, 0), cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t)))
	if !errors.Is(err, ErrNonceStoreUnavailable) {
		t.Fatalf("err = %v, want ErrNonceStoreUnavailable", err)
	}
	if strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("address leaked: %v", err)
	}
}

// BenchmarkCheckCart is the mandate stage as subtask 5 will run it for a
// cart: verify, then the window and the Redis claim. Each iteration has its
// own nonce, signed before the timer starts. Local figure, needs Docker;
// SPEC-003 AC7's number is subtask 7's.
func BenchmarkCheckCart(b *testing.B) {
	store := redisNonces(b, testutil.Redis(b))
	v := testVerifier(b)
	now := time.Unix(t0, 0)
	jws := make([][]byte, b.N)
	for i := range jws {
		jws[i] = mandateAt(b, testPriv, testKid, "cart.json", t0, t0+60, freshNonce(b), nil)
	}
	lat := make([]time.Duration, b.N)
	b.ResetTimer()
	for i := range b.N {
		start := time.Now()
		c, err := v.VerifyCart(jws[i])
		if err == nil {
			err = checkCart(context.Background(), store, now, c)
		}
		lat[i] = time.Since(start)
		if err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	testutil.ReportLatency(b, "", lat)
}
