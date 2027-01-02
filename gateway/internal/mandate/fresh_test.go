package mandate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/svout/strata/gateway/internal/idem"
	"github.com/svout/strata/gateway/internal/store"
	"github.com/svout/strata/gateway/internal/testutil"
)

// SPEC-003 subtask 3b: per-mandate expiry (AC4) and the cart nonce (AC2).
// Every test drives checkIntent or checkCart, the functions subtask 5 will
// call, not checkWindow on its own.

// fakeStore is a nonceStore in memory. It counts calls, records what was
// claimed ("<agent>:<nonce>"), and returns err if set.
type fakeStore struct {
	mu    sync.Mutex
	held  map[string]bool
	keys  []string
	calls int
	err   error
	// ctxDone records whether the context Claim received had ended.
	ctxDone bool
}

func (s *fakeStore) Claim(ctx context.Context, agent uuid.UUID, nonce string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.ctxDone = ctx.Err() != nil
	key := agent.String() + ":" + nonce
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

// checkCartTx runs checkCart against the PostgreSQL store inside a
// store.Serializable transaction, the way the payment path will (5d).
func checkCartTx(ctx context.Context, pool *pgxpool.Pool, now time.Time, c VerifiedCart) error {
	return store.Serializable(ctx, pool, func(tx pgx.Tx) error {
		return checkCart(ctx, idem.NoncesIn(tx), now, c)
	})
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
	// merely equal it, because a row's age is measured from claimed_at, on
	// the database's clock. This is the sweep's lower bound (ADR-131).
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

// A store error is passed through, never ErrReplayed (AC5 keeps "not
// authorised" and "couldn't tell" apart): a serialization failure is found
// by errors.As, as store.Serializable's retry needs (ADR-131), and any other
// error unwraps to itself. The text is fixed, with only the SQLSTATE added,
// so a network error's address (or a PgError's message) never reaches it.
// Removing the pass-through (returning a bare sentinel) or wrapping with
// %v turns the errors.As/Is checks red; wrapping with fmt's %w puts the
// cause's text in and turns the text checks red.
func TestCheckCart_StoreErrorPassesThrough(t *testing.T) {
	t.Parallel()
	serialization := &pgconn.PgError{Code: "40001", Message: "could not serialize access, row 10.0.0.7"}
	network := errors.New("write tcp 10.0.0.7:5432: broken pipe")
	for name, c := range map[string]struct {
		cause    error
		wantText string
	}{
		"serialization failure": {fmt.Errorf("idem: claim cart nonce: %w", serialization), "mandate: claim cart nonce: SQLSTATE 40001"},
		"network error":         {network, "mandate: claim cart nonce failed"},
	} {
		err := checkCart(t.Context(), &fakeStore{err: c.cause}, time.Unix(t0, 0), cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t)))
		if !errors.Is(err, c.cause) || errors.Is(err, ErrReplayed) || errors.Is(err, ErrNonceStoreUnavailable) {
			t.Errorf("%s: err = %v, want the store's error passed through, and not a replay", name, err)
		}
		if err != nil && err.Error() != c.wantText {
			t.Errorf("%s: text = %q, want %q", name, err.Error(), c.wantText)
		}
	}
	err := checkCart(t.Context(), &fakeStore{err: fmt.Errorf("x: %w", serialization)}, time.Unix(t0, 0), cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t)))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
		t.Fatalf("errors.As found no 40001 in %v: store.Serializable wouldn't retry", err)
	}
}

// review S3: when the caller's context has ended, the store's error is the
// context's, not the store's: checkCart returns ctx.Err(), never the store
// error or ErrReplayed. Still a refusal.
func TestCheckCart_CancelledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := &fakeStore{err: errors.New("context canceled")}
	err := checkCart(ctx, s, time.Unix(t0, 0), cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t)))
	if !s.ctxDone {
		t.Fatal("the store did not see the ended context: the test checks nothing")
	}
	if !errors.Is(err, context.Canceled) || errors.As(err, new(claimError)) || errors.Is(err, ErrReplayed) {
		t.Fatalf("err = %v, want context.Canceled only", err)
	}
	// A live context with a failing store is the store's error.
	cause := errors.New("x")
	if err := checkCart(t.Context(), &fakeStore{err: cause}, time.Unix(t0, 0), cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t))); !errors.Is(err, cause) {
		t.Fatalf("live context: err = %v, want the store's error", err)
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
	if want := testAgent.String() + ":" + n; s.keys[0] != want {
		t.Fatalf("claimed %q, want %q (the key's agent, not the payload's)", s.keys[0], want)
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

// AC2, against PostgreSQL through store.Serializable: a replay is refused,
// a fresh nonce is accepted, and the stored row is the agent-scoped one.
func TestCheckCart_ReplayPostgres(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	v := testVerifier(t)
	now := time.Unix(t0, 0)
	n := freshNonce(t)
	c := cartAt(t, v, t0, t0+60, n)

	if err := checkCartTx(t.Context(), pool, now, c); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := checkCartTx(t.Context(), pool, now, c); !errors.Is(err, ErrReplayed) {
		t.Fatalf("replay: err = %v, want ErrReplayed", err)
	}
	if err := checkCartTx(t.Context(), pool, now, cartAt(t, v, t0, t0+60, freshNonce(t))); err != nil {
		t.Fatalf("fresh nonce: %v", err)
	}
	// Two properties, so two checks (Ivan, 2027-01-01). The row count is the
	// only check that sees a double insert: exactly one row for (nonce, key
	// agent). It reads idem's table from here, a test-only exception to
	// ADR-117 rule 2.
	var rows int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM cart_nonces WHERE nonce = $1 AND agent_id = $2`, n, testAgent).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows for (nonce, key agent) = %d (%v), want 1", rows, err)
	}
	// Through the owner's API, the agent namespace behaves: held for the
	// key's agent, free for another. Claim checks state by changing it, so
	// this runs in a transaction that is always rolled back; don't reuse
	// the pattern where the claim would commit.
	probeDone := errors.New("probe: roll back")
	err := store.Serializable(t.Context(), pool, func(tx pgx.Tx) error {
		nonces := idem.NoncesIn(tx)
		if held, err := nonces.Claim(t.Context(), testAgent, n); err != nil || held {
			t.Errorf("claim for the key's agent = %v (%v), want false: held", held, err)
		}
		if free, err := nonces.Claim(t.Context(), uuid.New(), n); err != nil || !free {
			t.Errorf("claim for another agent = %v (%v), want true: free", free, err)
		}
		return probeDone
	})
	if !errors.Is(err, probeDone) {
		t.Fatalf("probe transaction: %v", err)
	}
}

// burstSize is how many concurrent submissions of one cart the burst test
// makes.
const burstSize = 32

// AC2: burstSize concurrent submissions of one cart give exactly one success
// and every other is a replay, through checkCart, the PostgreSQL store and
// store.Serializable, with nothing else (no retry-limit failure, no other
// error).
//
// The race is forced, not hoped for. Through testutil's 8-connection pool
// the winner committed before the others began, so every loser saw its row
// at once, no transaction retried, and the retry path went unexercised
// (2027-01-01, first run: 32 attempts). Here each submission has its own
// connection, and on its first attempt takes its snapshot and waits until
// all burstSize have, before it claims. Every loser's snapshot then predates
// the winner's commit.
//
// And at a bounded cost (Ivan, 2027-01-01): "1 accepted, 31 replayed" passes
// whether it took 32 attempts or 300, so an outcome-only assertion would
// hide a pathological retry loop. The bound is 2*burstSize - 1 attempts,
// from how a racing claim ends (idem's TestClaimCartNonce_RaceOutcomes): a
// loser whose snapshot predates the winner's commit gets 40001, and its
// retry's new snapshot sees the row (2 attempts); the winner takes 1. A
// loser can't retry twice, because only the winner's committed row fails
// it, and by its retry that row is visible. More than that means conflicts
// this reasoning doesn't cover. At least one retry must have happened, or
// the race didn't, and the bound was checked against nothing.
func TestCheckCart_ConcurrentClaimOnce(t *testing.T) {
	t.Parallel()
	base := testutil.Postgres(t)
	cfg := base.Config()
	cfg.MaxConns = burstSize
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	c := cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t))
	var attempts atomic.Int64
	// The barrier is released on every exit path and waited on against a
	// timeout (review S2; root CLAUDE.md): a submission whose BEGIN or
	// SELECT fails still arrives, through its deferred once, so the others
	// go on and the test fails on that error instead of hanging to go
	// test's 10-minute timeout.
	var arrived atomic.Int32
	release := make(chan struct{})
	arrive := func() {
		if arrived.Add(1) == burstSize {
			close(release)
		}
	}
	errBarrier := errors.New("barrier: not every submission took its snapshot within 10 s")
	errs := make(chan error, burstSize)
	var wg sync.WaitGroup
	for range burstSize {
		wg.Go(func() {
			var once sync.Once
			defer once.Do(arrive)
			first := true
			errs <- store.Serializable(t.Context(), pool, func(tx pgx.Tx) error {
				attempts.Add(1)
				if first {
					first = false
					// The snapshot is taken at the transaction's first statement.
					_, err := tx.Exec(t.Context(), "SELECT 1")
					once.Do(arrive)
					if err != nil {
						return err
					}
					select {
					case <-release:
					case <-t.Context().Done():
						return t.Context().Err()
					case <-time.After(10 * time.Second):
						return errBarrier
					}
				}
				return checkCart(t.Context(), idem.NoncesIn(tx), time.Unix(t0, 0), c)
			})
		})
	}
	wg.Wait()
	close(errs)
	var ok, replayed int
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrReplayed):
			replayed++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || replayed != burstSize-1 {
		t.Fatalf("%d accepted, %d replays; want 1, %d", ok, replayed, burstSize-1)
	}
	a := attempts.Load()
	t.Logf("%d transaction attempts for %d submissions", a, burstSize)
	if a > 2*burstSize-1 {
		t.Fatalf("%d transaction attempts for %d submissions, want at most %d", a, burstSize, 2*burstSize-1)
	}
	if a == burstSize {
		t.Fatal("no transaction retried: the race didn't happen, so the bound checked nothing")
	}
}

// The nonce's canonical form is held twice, by validNonce and by
// cart_nonces_nonce_form (migration 00009), and the two must agree: a form
// the parser accepts and the database refuses would fail a genuine cart,
// and the reverse would leave the database weaker than it says. Checked on
// every possible last character of a valid prefix (the unused-bits rule),
// the lengths either side, and characters outside the alphabet. Each
// candidate is claimed through the real store; the database's answer is
// "claimed" or a check violation.
func TestNonceForm_SchemaAgreesWithParser(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	// A fixed prefix, not a random one, and a 21-character candidate that
	// ends in A: only that one tells a CHECK loosened to {20,21} apart
	// (verify, 2027-01-01: with a random prefix it was caught about 1 run
	// in 16).
	prefix := strings.Repeat("b", 21)
	candidates := []string{freshNonce(t), prefix, prefix[:20] + "A", prefix + "AA", strings.Repeat("%", 22), prefix[:20] + "+A", prefix[:20] + "/A", prefix + "=", prefix + "A\n"}
	for _, r := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_" {
		candidates = append(candidates, prefix+string(r))
	}
	accepted := 0
	for _, n := range candidates {
		var claimErr error
		_ = store.Serializable(t.Context(), pool, func(tx pgx.Tx) error {
			_, claimErr = idem.NoncesIn(tx).Claim(t.Context(), uuid.New(), n)
			return nil
		})
		var pgErr *pgconn.PgError
		dbAccepts := claimErr == nil
		if !dbAccepts && (!errors.As(claimErr, &pgErr) || pgErr.Code != "23514") {
			t.Fatalf("%q: %v, want a claim or a check violation", n, claimErr)
		}
		if dbAccepts != validNonce(n) {
			t.Errorf("%q: database accepts = %v, validNonce = %v", n, dbAccepts, validNonce(n))
		}
		if dbAccepts {
			accepted++
		}
	}
	// 1 fresh nonce and 4 last characters (A, Q, g, w) are valid; a check
	// that accepted nothing, or everything, fails above, and this catches a
	// candidate list that lost its valid entries.
	if accepted != 5 {
		t.Fatalf("%d candidates accepted, want 5", accepted)
	}
}

// BenchmarkCheckCart is the mandate stage as the payment path will run it
// for a cart (5d): verify, then the window and the claim, the claim in its
// own SERIALIZABLE transaction on PostgreSQL. The transaction's begin and
// commit are included, so this overstates the claim's share of a payment
// transaction that would run them anyway. Each iteration has its own
// nonce, signed before the timer starts. Local figure, needs Docker;
// SPEC-003 AC7's number is subtask 7's.
func BenchmarkCheckCart(b *testing.B) {
	pool := testutil.Postgres(b)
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
			err = checkCartTx(context.Background(), pool, now, c)
		}
		lat[i] = time.Since(start)
		if err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	testutil.ReportLatency(b, "", lat)
}
