package mandate

// Test-only bridge for package mandate_test (formandate_test.go), which
// needs real checkCart output and decision.ForMandate together. Package
// decision imports mandate, so mandate's own tests can't import decision;
// an external test package can, and this file lends it what it needs.
//
// Test-only exports like these pile up into a shadow API that nothing
// reviews as one. So each entry below states the test that needs it, and
// an entry without a stated reason doesn't go in (Ivan, 2027-01-02).

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/svout/strata/gateway/internal/idem"
)

// ClaimCartTwice claims one fresh cart's nonce against PostgreSQL twice and
// returns the second claim's error: a real replay.
// For TestForMandate_ReplayedVsUnavailable's replay side.
func ClaimCartTwice(t *testing.T, pool *pgxpool.Pool) error {
	t.Helper()
	now := time.Unix(t0, 0)
	c := cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t))
	if err := checkCartTx(t.Context(), pool, now, c); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	return checkCartTx(t.Context(), pool, now, c)
}

// ClaimCartAfterSnapshot returns checkCart's error when the store fails
// with a serialization failure the driver really returned, rather than one
// built by hand (a synthesised driver error drifts from what the driver
// returns, and the test then pins the synthesis). No goroutines: a
// serializable transaction takes its snapshot, a second connection claims
// and commits the same nonce, then the first transaction's claim conflicts
// with a row its snapshot can't see, which PostgreSQL reports as 40001.
// checkCart's output is returned as is, not through store.Serializable,
// which would retry it. For TestForMandate_ReplayedVsUnavailable's store
// side.
func ClaimCartAfterSnapshot(t *testing.T, pool *pgxpool.Pool) error {
	t.Helper()
	ctx, now := t.Context(), time.Unix(t0, 0)
	c := cartAt(t, testVerifier(t), t0, t0+60, freshNonce(t))
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// A serializable transaction's snapshot is taken at its first
	// statement, not at BEGIN.
	if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err := checkCartTx(ctx, pool, now, c); err != nil {
		t.Fatalf("concurrent claim: %v", err)
	}
	return checkCart(ctx, idem.NoncesIn(tx), now, c)
}
