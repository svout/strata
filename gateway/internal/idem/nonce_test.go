package idem

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/svout/strata/gateway/internal/store"
	"github.com/svout/strata/gateway/internal/testutil"
)

// SPEC-003 5b-i: the cart nonce store in PostgreSQL (ADR-131). The
// mandate-level tests (replay, the 32-way race with its retry bound) drive it
// through mandate's checkCart; these pin the store's own behaviour.

// newNonce returns a valid nonce: 16 random bytes, unpadded base64url, the
// form mandate.validNonce accepts and cart_nonces_nonce_form pins.
func newNonce(t testing.TB) string {
	t.Helper()
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// claimIn claims (agent, nonce) in its own SERIALIZABLE transaction and
// commits it.
func claimIn(t *testing.T, pool *pgxpool.Pool, agent uuid.UUID, nonce string) bool {
	t.Helper()
	var claimed bool
	err := store.Serializable(t.Context(), pool, func(tx pgx.Tx) error {
		var err error
		claimed, err = NoncesIn(tx).Claim(t.Context(), agent, nonce)
		return err
	})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return claimed
}

// beginSerializable starts a SERIALIZABLE transaction the test drives by
// hand, rolled back at cleanup if still open.
func beginSerializable(t *testing.T, pool *pgxpool.Pool) pgx.Tx {
	t.Helper()
	tx, err := pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// nonceRows counts the rows held for (agent, nonce).
func nonceRows(t *testing.T, pool *pgxpool.Pool, agent uuid.UUID, nonce string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM cart_nonces WHERE nonce = $1 AND agent_id = $2`, nonce, agent).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The first claim is true; a second, in the same transaction or after the
// first committed, is false; another nonce is free. One row is stored.
func TestNonces_ClaimOnce(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	agent, n := uuid.New(), newNonce(t)

	err := store.Serializable(t.Context(), pool, func(tx pgx.Tx) error {
		s := NoncesIn(tx)
		if ok, err := s.Claim(t.Context(), agent, n); err != nil || !ok {
			t.Fatalf("first claim = %v (%v), want true", ok, err)
		}
		if ok, err := s.Claim(t.Context(), agent, n); err != nil || ok {
			t.Fatalf("second claim in the same tx = %v (%v), want false", ok, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if claimIn(t, pool, agent, n) {
		t.Fatal("claim after the first committed = true, want false")
	}
	if !claimIn(t, pool, agent, newNonce(t)) {
		t.Fatal("another nonce = false, want true")
	}
	if got := nonceRows(t, pool, agent, n); got != 1 {
		t.Fatalf("%d rows for the nonce, want 1", got)
	}
}

// ADR-130 §5: the nonce is unique per agent, so agent B claiming A's nonce
// first doesn't make A's genuine cart a replay. Each agent's second claim is
// still refused.
func TestNonces_ScopedByAgent(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	a, b, n := uuid.New(), uuid.New(), newNonce(t)
	if !claimIn(t, pool, b, n) {
		t.Fatal("agent B's first claim = false")
	}
	if !claimIn(t, pool, a, n) {
		t.Fatal("agent A's claim of the nonce B used = false, want true")
	}
	if claimIn(t, pool, a, n) || claimIn(t, pool, b, n) {
		t.Fatal("a second claim by the same agent = true, want false")
	}
}

// ADR-131: a claim in a transaction that rolls back is gone, so a refused or
// failed payment doesn't use up its nonce (dissolving 3b decision 6's cost).
func TestNonces_RolledBackClaimIsFree(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	agent, n := uuid.New(), newNonce(t)
	refused := errors.New("the payment was refused after the claim")
	err := store.Serializable(t.Context(), pool, func(tx pgx.Tx) error {
		if ok, err := NoncesIn(tx).Claim(t.Context(), agent, n); err != nil || !ok {
			t.Fatalf("claim = %v (%v), want true", ok, err)
		}
		return refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the fn's error", err)
	}
	if !claimIn(t, pool, agent, n) {
		t.Fatal("the nonce is still held after its transaction rolled back")
	}
}

// ADR-131's reason for a row: store.Serializable may run fn again after a
// serialization failure, and the second attempt must not find the first
// attempt's claim. It doesn't, because that attempt was rolled back. With a
// claim outside the transaction (3b's Redis store) this attempt 2 saw its own
// claim and refused the payment as a replay.
func TestNonces_RetryAfterSerializationFailure(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	agent, n := uuid.New(), newNonce(t)
	var attempts atomic.Int32
	var second bool
	err := store.Serializable(t.Context(), pool, func(tx pgx.Tx) error {
		ok, err := NoncesIn(tx).Claim(t.Context(), agent, n)
		if err != nil {
			return err
		}
		if attempts.Add(1) == 1 {
			if !ok {
				t.Fatal("attempt 1's claim = false, want true")
			}
			return &pgconn.PgError{Code: "40001"} // what commit under contention returns
		}
		second = ok
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 || !second {
		t.Fatalf("attempts = %d, attempt 2's claim = %v; want 2, true", attempts.Load(), second)
	}
	if got := nonceRows(t, pool, agent, n); got != 1 {
		t.Fatalf("%d rows, want 1", got)
	}
}

// A claim that can't run is an error, not "already claimed": here the
// transaction is already aborted. A false would be a replay verdict for a
// database failure (gateway/CLAUDE.md, the collapsing rule).
func TestNonces_ErrorIsNotFalse(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	tx := beginSerializable(t, pool)
	if _, err := tx.Exec(t.Context(), "SELECT 1/0"); err == nil {
		t.Fatal("setup: the failing statement succeeded")
	}
	ok, err := NoncesIn(tx).Claim(t.Context(), uuid.New(), newNonce(t))
	var pgErr *pgconn.PgError
	if ok || !errors.As(err, &pgErr) || pgErr.Code != "25P02" {
		t.Fatalf("claim on an aborted tx = %v (%v), want false and SQLSTATE 25P02 wrapped", ok, err)
	}
}

// How a racing claim of the same nonce ends under SERIALIZABLE, found by
// running it rather than from the documentation (Ivan, 2027-01-01).
// claimCartNonce handles every outcome: false is a replay; 40001 goes back
// to store.Serializable, whose next attempt, with a new snapshot, says
// false; true means this claim is the only one.
//
// Observed on the pinned postgres:16-alpine (2027-01-01), and asserted:
//   - the other claim committed after this transaction's snapshot: 40001;
//   - the other claim in flight, then committed: this claim waits on it,
//     then 40001;
//   - the other claim in flight, then rolled back: this claim waits, then
//     true.
//
// "No row inserted" happens only when the other claim committed before this
// transaction's snapshot, which is not a race (TestNonces_ClaimOnce's
// second claim). The test asserts the observed outcomes, so a version that
// behaves differently turns this red and says so, instead of passing either
// way. A second true is what must never happen.
//
// "Waits" is checked, not slept on (review S1): awaitLockWait finds the
// second claim's backend waiting on a lock before the first is committed or
// rolled back, and fails the test if it never does.
func TestClaimCartNonce_RaceOutcomes(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)

	// want40001 fails the test unless the racing claim raised a wrapped
	// serialization failure.
	want40001 := func(t *testing.T, ok bool, err error) {
		t.Helper()
		var pgErr *pgconn.PgError
		if ok || !errors.As(err, &pgErr) || pgErr.Code != "40001" {
			t.Fatalf("racing claim = %v (%v), want SQLSTATE 40001 wrapped (observed on PostgreSQL 16)", ok, err)
		}
	}

	// awaitLockWait returns once the backend pid is waiting on a lock, and
	// fails the test if that doesn't happen within 5 s: not finding the
	// evidence and carrying on would commit before the claim reached the
	// server, and test a different order from the one named. It pins
	// wait_event_type only and logs wait_event: the event's name is the
	// version-fragile part (Ivan, 2027-01-01).
	awaitLockWait := func(t *testing.T, pid uint32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			var typ, event *string
			err := pool.QueryRow(t.Context(),
				`SELECT wait_event_type, wait_event FROM pg_stat_activity WHERE pid = $1`, int64(pid)).Scan(&typ, &event)
			if err != nil {
				t.Fatalf("read pg_stat_activity: %v", err)
			}
			if typ != nil && *typ == "Lock" {
				name := ""
				if event != nil {
					name = *event
				}
				t.Logf("second claim waiting: wait_event_type Lock, wait_event %q", name)
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the second claim never waited on a lock within 5 s: the race this case names didn't happen")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	t.Run("other claim committed after this snapshot", func(t *testing.T) {
		agent, n := uuid.New(), newNonce(t)
		late := beginSerializable(t, pool)
		// The snapshot is taken at the transaction's first statement.
		if _, err := late.Exec(t.Context(), "SELECT 1"); err != nil {
			t.Fatal(err)
		}
		if !claimIn(t, pool, agent, n) {
			t.Fatal("the other claim = false")
		}
		ok, err := NoncesIn(late).Claim(t.Context(), agent, n)
		want40001(t, ok, err)
		// store.Serializable's retry, with a new snapshot: a replay.
		if claimIn(t, pool, agent, n) {
			t.Fatal("after the race, a fresh transaction's claim = true")
		}
	})

	t.Run("other claim in flight, then committed", func(t *testing.T) {
		agent, n := uuid.New(), newNonce(t)
		first := beginSerializable(t, pool)
		if ok, err := NoncesIn(first).Claim(t.Context(), agent, n); err != nil || !ok {
			t.Fatalf("first claim = %v (%v)", ok, err)
		}
		type result struct {
			ok  bool
			err error
		}
		done := make(chan result, 1)
		second := beginSerializable(t, pool)
		pid := second.Conn().PgConn().PID()
		go func() {
			ok, err := NoncesIn(second).Claim(t.Context(), agent, n) // waits for first
			done <- result{ok, err}
		}()
		awaitLockWait(t, pid)
		if err := first.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		r := <-done
		want40001(t, r.ok, r.err)
	})

	t.Run("other claim in flight, then rolled back", func(t *testing.T) {
		agent, n := uuid.New(), newNonce(t)
		first := beginSerializable(t, pool)
		if ok, err := NoncesIn(first).Claim(t.Context(), agent, n); err != nil || !ok {
			t.Fatalf("first claim = %v (%v)", ok, err)
		}
		done := make(chan bool, 1)
		second := beginSerializable(t, pool)
		pid := second.Conn().PgConn().PID()
		go func() {
			ok, err := NoncesIn(second).Claim(t.Context(), agent, n)
			if err != nil {
				t.Errorf("second claim: %v", err)
			}
			done <- ok
		}()
		awaitLockWait(t, pid)
		if err := first.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !<-done {
			t.Fatal("the second claim = false after the first rolled back, want true")
		}
	})
}

// cart_nonces' constraints, at the schema level (Ivan, 2027-01-01): the
// database holds the durable guarantee, so the canonical form is pinned
// there, not only in mandate.validNonce. Every accepted ending is accepted,
// so a CHECK that blocks everything fails here too.
func TestCartNonces_DatabaseConstraints(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	ctx := t.Context()
	insert := func(nonce, agent any) error {
		_, err := pool.Exec(ctx, `INSERT INTO cart_nonces (nonce, agent_id) VALUES ($1, $2)`, nonce, agent)
		return err
	}
	body := strings.Repeat("a", 20)
	for _, n := range []string{body + "-A", body + "_Q", body + "Zg", body + "9w", newNonce(t)} {
		if err := insert(n, uuid.New()); err != nil {
			t.Errorf("valid nonce %q: %v", n, err)
		}
	}
	for name, c := range map[string]struct {
		nonce, agent any
		code         string
	}{
		"21 characters":        {body + "A", uuid.New(), "23514"},
		"23 characters":        {body + "aaA", uuid.New(), "23514"},
		"22 percent signs":     {strings.Repeat("%", 22), uuid.New(), "23514"},
		"non-zero unused bits": {body + "aB", uuid.New(), "23514"},
		"standard alphabet +":  {body + "+A", uuid.New(), "23514"},
		"standard alphabet /":  {body + "/A", uuid.New(), "23514"},
		"padded":               {body + "A=", uuid.New(), "23514"},
		"trailing newline":     {body + "aA\n", uuid.New(), "23514"},
		"no nonce":             {nil, uuid.New(), "23502"},
		"no agent":             {newNonce(t), nil, "23502"},
	} {
		err := insert(c.nonce, c.agent)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != c.code {
			t.Errorf("%s: err = %v, want SQLSTATE %s", name, err, c.code)
		}
	}
	// claimed_at is what the future sweep measures a row's age from
	// (mandate.NonceRetention; ADR-131): a row without one could never be
	// judged past its window, so it must not exist. The DEFAULT fills it on
	// Claim's insert; only an explicit NULL reaches the NOT NULL.
	var pgErr *pgconn.PgError
	if _, err := pool.Exec(ctx, `INSERT INTO cart_nonces (nonce, agent_id, claimed_at) VALUES ($1, $2, NULL)`, newNonce(t), uuid.New()); !errors.As(err, &pgErr) || pgErr.Code != "23502" {
		t.Errorf("no claimed_at: err = %v, want SQLSTATE 23502", err)
	}
	// And its default is the database's now(), not merely some value: a
	// default that became the epoch would pass the NOT NULL case above and
	// make the future sweep delete live rows (review nit 7).
	claimedN, claimedAgent := newNonce(t), uuid.New()
	if !claimIn(t, pool, claimedAgent, claimedN) {
		t.Fatal("claim for the default check = false")
	}
	var age float64 // seconds
	if err := pool.QueryRow(ctx, `SELECT extract(epoch FROM now() - claimed_at)::float8 FROM cart_nonces WHERE nonce = $1 AND agent_id = $2`, claimedN, claimedAgent).Scan(&age); err != nil {
		t.Fatal(err)
	}
	if age < 0 || age > 5 {
		t.Errorf("claimed_at is %.3f s before now(), want within 5 s: the default isn't the database's now()", age)
	}
	agent, n := uuid.New(), newNonce(t)
	if err := insert(n, agent); err != nil {
		t.Fatal(err)
	}
	if err := insert(n, agent); !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Errorf("duplicate (nonce, agent): err = %v, want 23505", err)
	}
	if err := insert(n, uuid.New()); err != nil {
		t.Errorf("same nonce, another agent: %v", err)
	}
}

// Identifiers don't reach logs (root CLAUDE.md), and error text is logged
// verbatim. Pinned against real PostgreSQL errors rather than by reading
// pgconn (Ivan, 2027-01-01), for the three classes a canonical nonce can
// meet: a check violation and a serialization failure through Claim, and a
// unique violation on the table (which ON CONFLICT keeps Claim from
// raising, but a later change could). Scoped, not absolute: idem's error
// embeds PgError.Message, and some messages quote the input (an invalid
// UTF-8 nonce, 22021, would). On the payment path validNonce runs first, and
// mandate's claimError keeps the cause's text out whatever it holds
// (TestCheckCart_StoreErrorPassesThrough). For the unique
// violation the test also checks that PostgreSQL did put the values in
// Detail, so the assertion isn't vacuous: they were there, and Error() left
// them out. SPEC-003 5e's end-to-end canary (AC6) carries these values too.
func TestNonces_ErrorTextCarriesNoValues(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	agent := uuid.New()
	leaks := func(t *testing.T, what string, err error, values ...string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: no error", what)
		}
		for _, v := range values {
			if strings.Contains(err.Error(), v) {
				t.Errorf("%s: error text carries %q: %v", what, v, err)
			}
		}
	}

	// Check violation, through Claim.
	bad := "CANARYnonce" + strings.Repeat("%", 11)
	tx := beginSerializable(t, pool)
	_, err := NoncesIn(tx).Claim(t.Context(), agent, bad)
	leaks(t, "check violation", err, bad, agent.String())

	// Serialization failure, through Claim (the race above, first case).
	n := newNonce(t)
	late := beginSerializable(t, pool)
	if _, err := late.Exec(t.Context(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if !claimIn(t, pool, agent, n) {
		t.Fatal("setup claim = false")
	}
	_, err = NoncesIn(late).Claim(t.Context(), agent, n)
	leaks(t, "serialization failure", err, n, agent.String())

	// Unique violation, on the table directly.
	_, err = pool.Exec(t.Context(), `INSERT INTO cart_nonces (nonce, agent_id) VALUES ($1, $2)`, n, agent)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("duplicate insert: err = %v, want 23505", err)
	}
	if !strings.Contains(pgErr.Detail, n) {
		t.Fatalf("Detail = %q: the values weren't there, so this checks nothing", pgErr.Detail)
	}
	leaks(t, "unique violation", err, n, agent.String())
}

// BenchmarkClaimCartNonceConcurrent measures ADR-131's named risk: claims of
// distinct nonces conflicting under SERIALIZABLE through predicate locks on
// shared index pages, as idempotency keys did before ADR-126. Each iteration
// is a batch of k concurrent claims, each of a new random nonce for one
// agent, each in its own store.Serializable transaction. retries/claim
// counts the extra attempts Serializable made (a serialization failure
// each); the (nonce, agent_id) order, random leading column, is the
// mitigation being measured. Local figures, needs Docker.
//
// What the figures are, so they aren't quoted as something else (review
// nit 4; Ivan, 2027-01-01):
//   - "empty" starts from a fresh table and grows by k rows a batch, so it
//     is ADR-126's cold start up to b.N*k rows and depends on -benchtime:
//     quote it with the batch count (make bench: 200 batches, 1,600 rows).
//     "prefilled" holds 100k claimed nonces first.
//   - Each claim runs in its own transaction, so this is the claim's
//     contention alone and a lower bound for its cost inside a payment
//     transaction, which holds more locks for longer. It is not the
//     payment path's rollback rate; that is 5d's benchmark and P6's.
//   - The pool's k connections are opened before the timer, so no dial
//     lands in the latencies (the SPEC-002 10b lesson).
func BenchmarkClaimCartNonceConcurrent(b *testing.B) {
	const k = 8
	for _, prefill := range []int{0, 100_000} {
		name := "empty"
		if prefill > 0 {
			name = "prefilled"
		}
		b.Run(name, func(b *testing.B) {
			base := testutil.Postgres(b)
			cfg := base.Config()
			cfg.MaxConns = k
			pool, err := pgxpool.NewWithConfig(b.Context(), cfg)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(pool.Close)
			warm := make([]*pgxpool.Conn, 0, k)
			for range k {
				c, err := pool.Acquire(b.Context())
				if err != nil {
					b.Fatal(err)
				}
				warm = append(warm, c) // held, so each Acquire opens a new one
			}
			for _, c := range warm {
				c.Release()
			}
			if got := pool.Stat().IdleConns(); got != k {
				b.Fatalf("warm: %d idle connections, want %d", got, k)
			}
			agent := uuid.New()
			if prefill > 0 {
				prefillNonces(b, pool, prefill)
			}
			nonces := make([]string, b.N*k)
			for i := range nonces {
				nonces[i] = newNonce(b)
			}
			var attempts atomic.Int64
			lat := make([]time.Duration, b.N*k)
			b.ResetTimer()
			for i := range b.N {
				var wg sync.WaitGroup
				for j := range k {
					wg.Go(func() {
						idx := i*k + j
						start := time.Now()
						var claimed bool
						err := store.Serializable(context.Background(), pool, func(tx pgx.Tx) error {
							attempts.Add(1)
							var err error
							claimed, err = NoncesIn(tx).Claim(context.Background(), agent, nonces[idx])
							return err
						})
						lat[idx] = time.Since(start)
						if err != nil || !claimed {
							b.Errorf("claim: %v (claimed %v)", err, claimed)
						}
					})
				}
				wg.Wait()
			}
			b.StopTimer()
			claims := int64(b.N * k)
			b.ReportMetric(float64(attempts.Load()-claims)/float64(claims), "retries/claim")
			testutil.ReportLatency(b, "", lat)
		})
	}
}

// prefillNonces inserts n distinct claimed nonces in one COPY, then runs
// ANALYZE so the planner (and reltuples) sees the table as it now is.
func prefillNonces(tb testing.TB, pool *pgxpool.Pool, n int) {
	tb.Helper()
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{newNonce(tb), uuid.New()}
	}
	if _, err := pool.CopyFrom(tb.Context(), pgx.Identifier{"cart_nonces"}, []string{"nonce", "agent_id"}, pgx.CopyFromRows(rows)); err != nil {
		tb.Fatal(err)
	}
	if _, err := pool.Exec(tb.Context(), "ANALYZE cart_nonces"); err != nil {
		tb.Fatal(err)
	}
}

// SPEC-003 5b-iii: the row estimate that decision 7's sweep trigger reads.

// rawReltuples reads cart_nonces' reltuples directly, for a test's
// precondition.
func rawReltuples(t *testing.T, pool *pgxpool.Pool) float32 {
	t.Helper()
	var r float32
	if err := pool.QueryRow(t.Context(), "SELECT reltuples FROM pg_class WHERE oid = 'cart_nonces'::regclass").Scan(&r); err != nil {
		t.Fatal(err)
	}
	return r
}

// A table that has never been analysed reports unknown, not 0.
//
// No row is ever inserted into this test's table, and none may be: once a
// table has rows, autovacuum can analyse it in the background, and the
// precondition below would then fail intermittently. The precondition
// checks the raw reltuples first, so if a fresh table ever stops reading -1
// (a PostgreSQL change, or a fixture row), the test fails instead of
// passing without exercising the "never analysed" case.
func TestEstimateCartNonces_NeverAnalysedIsUnknown(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	if r := rawReltuples(t, pool); r != -1 {
		t.Fatalf("precondition: a fresh cart_nonces has reltuples %v, want -1 (never analysed)", r)
	}
	rows, known, err := EstimateCartNonces(t.Context(), pool)
	if err != nil || known || rows != 0 {
		t.Fatalf("EstimateCartNonces = (%d, known %v, %v), want (0, known false, nil)", rows, known, err)
	}
}

// After ANALYZE the estimate is the table's row count, exactly.
//
// The tolerance is zero on purpose; don't widen it. ANALYZE samples
// 300 x default_statistics_target rows, 30,000 at the default of 100
// (checked below as a precondition, not assumed), so a 2,000-row table is
// read in full and reltuples is a count, not an extrapolation. A tolerance
// would let a wrong reading pass. If this ever fails by a few rows, find
// out why before loosening it.
func TestEstimateCartNonces_AfterAnalyzeIsExact(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	const n = 2_000
	var target string
	if err := pool.QueryRow(t.Context(), "SHOW default_statistics_target").Scan(&target); err != nil {
		t.Fatal(err)
	}
	if target != "100" {
		t.Fatalf("precondition: default_statistics_target = %s, want 100 (the sample size this test's exactness rests on)", target)
	}
	prefillNonces(t, pool, n)
	rows, known, err := EstimateCartNonces(t.Context(), pool)
	if err != nil || !known || rows != n {
		t.Fatalf("EstimateCartNonces = (%d, known %v, %v), want (%d, known true, nil)", rows, known, err, n)
	}
}

// With no cart_nonces table the read fails, and the error is the fixed
// sentinel: not a count, and no driver text (the relation's name, a
// SQLSTATE or a server message).
func TestEstimateCartNonces_TableMissingIsError(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	if _, err := pool.Exec(t.Context(), "ALTER TABLE cart_nonces RENAME TO cart_nonces_elsewhere"); err != nil {
		t.Fatal(err)
	}
	rows, known, err := EstimateCartNonces(t.Context(), pool)
	if !errors.Is(err, ErrCartNonceEstimate) || known || rows != 0 {
		t.Fatalf("EstimateCartNonces = (%d, known %v, %v), want (0, known false, ErrCartNonceEstimate)", rows, known, err)
	}
	if err.Error() != ErrCartNonceEstimate.Error() {
		t.Fatalf("error text %q carries more than the sentinel's", err)
	}
}

// The interpretation at both ends of the version guard, and -1 against 0
// on either side of it.
func TestInterpretEstimate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		reltuples float64
		version   int
		rows      int64
		known     bool
		err       error
	}{
		{"never analysed", -1, 160000, 0, false, nil},
		{"analysed empty", 0, 160000, 0, true, nil},
		{"analysed", 2000, 160000, 2000, true, nil},
		{"lowest supported, never analysed", -1, 140000, 0, false, nil},
		{"lowest supported, empty", 0, 140000, 0, true, nil},
		{"below 14, a 0 is ambiguous", 0, 139999, 0, false, ErrCartNonceEstimateUnsupported},
		{"below 14, version checked before -1", -1, 139999, 0, false, ErrCartNonceEstimateUnsupported},
		{"below 14, even a count", 2000, 139999, 0, false, ErrCartNonceEstimateUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, known, err := interpretEstimate(tc.reltuples, tc.version)
			if rows != tc.rows || known != tc.known || !errors.Is(err, tc.err) || (tc.err == nil && err != nil) {
				t.Fatalf("interpretEstimate(%v, %d) = (%d, %v, %v), want (%d, %v, %v)",
					tc.reltuples, tc.version, rows, known, err, tc.rows, tc.known, tc.err)
			}
		})
	}
}
