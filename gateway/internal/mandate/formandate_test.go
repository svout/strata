package mandate_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/svout/strata/gateway/internal/decision"
	"github.com/svout/strata/gateway/internal/mandate"
	"github.com/svout/strata/gateway/internal/testutil"
)

// AC5 (SPEC-003 5b-ii): a replay is a refusal, and a nonce store that can't
// answer is never reported as one. Both sides are checkCart's real output
// against PostgreSQL, mapped by decision.ForMandate, which 5d wires into
// the payment path.
//
// A store failure is not mapped (ok=false): it is not a judgement about the
// mandate, so it produces no decision. What the request then gets (503 or
// 500) is ForMandate's doc, and 5d's test. The errors.As check below is what
// keeps the 40001 reachable for store.Serializable's retry.
//
// No rule can match a driver error by construction, so no test is needed
// for that shape: ForMandate matches with errors.Is against each rule's
// package-level sentinel (TestForMandate_EverySentinel ties each rule's
// text to one of mandate's errors.New values), the driver makes a new
// *pgconn.PgError per failure, and nothing in the chain has an Is method
// (not fmt's %w wrapper; claimError's methods are pinned by
// TestExportedAPI_OnlyVerifyParses; *pgconn.PgError has none at pgx
// v5.11.0). The shape that isn't structural is a match by errors.As, and
// this test covers it.
//
// Fails if checkCart reports a store error as ErrReplayed, if claimError
// gains an Is method matching a mapped sentinel, if ForMandate falls back to
// an outcome for an error it has no rule for, or if ForMandate gains an
// errors.As match on the driver's error.
func TestForMandate_ReplayedVsUnavailable(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)

	replay := mandate.ClaimCartTwice(t, pool)
	if o, c, ok := decision.ForMandate(replay); !ok || o != decision.Refused || c != decision.CodeMandateReplayed {
		t.Errorf("replay (%v) = %q, %q, %v; want refused, %q", replay, o, c, ok, decision.CodeMandateReplayed)
	}

	failure := mandate.ClaimCartAfterSnapshot(t, pool)
	// First, evidence that the store really failed as intended: without it
	// the ok=false check below could pass on some other error.
	var pgErr *pgconn.PgError
	if !errors.As(failure, &pgErr) || pgErr.Code != "40001" {
		t.Fatalf("store failure = %v; want a 40001 the driver returned, reachable by errors.As", failure)
	}
	if errors.Is(failure, mandate.ErrReplayed) {
		t.Errorf("store failure %v is ErrReplayed", failure)
	}
	if o, c, ok := decision.ForMandate(failure); ok {
		t.Errorf("store failure mapped to %q, %q; want not mapped", o, c)
	}
}
