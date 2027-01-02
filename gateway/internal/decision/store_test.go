package decision

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/svout/strata/gateway/internal/store"
	"github.com/svout/strata/gateway/internal/testutil"
)

// SQLSTATEs the table raises. raiseException is plpgsql's default for
// RAISE EXCEPTION, which decisions_append_only uses.
const (
	notNullViolation    = "23502"
	foreignKeyViolation = "23503"
	checkViolation      = "23514"
	raiseException      = "P0001"
)

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// insert runs Insert in a transaction of its own through store.Serializable,
// the path the gateway uses (review S6), and commits it.
func insert(ctx context.Context, pool *pgxpool.Pool, r Record) (uuid.UUID, error) {
	var id uuid.UUID
	err := store.Serializable(ctx, pool, func(tx pgx.Tx) error {
		var err error
		id, err = Insert(ctx, tx, r)
		return err
	})
	return id, err
}

func count(ctx context.Context, t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM decisions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func sqlState(err error) string {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code
	}
	return ""
}

func ref(b byte) *Ref {
	return &Ref{MandateID: uuid.New(), Digest: sha256.Sum256([]byte{b})}
}

func refusal() Record {
	return Record{
		SignerAgentID: uuid.New(), Outcome: Refused, Code: CodeCartAmountExceedsMax,
		Intent: ref(1), Cart: ref(2), MandateTime: 1234 * time.Microsecond,
	}
}

// A refusal goes in and comes back column for column.
func TestInsert_RoundTrip(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	ctx := testContext(t)
	r := refusal()

	id, err := insert(ctx, pool, r)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	var (
		agent, intentID, cartID  uuid.UUID
		outcome, code            string
		payment                  *uuid.UUID
		intentDigest, cartDigest []byte
		us                       int64
	)
	err = pool.QueryRow(ctx, `
		SELECT agent_id, outcome, code, payment_id, intent_mandate_id, intent_digest,
		       cart_mandate_id, cart_digest, mandate_us
		FROM decisions WHERE id = $1`, id).
		Scan(&agent, &outcome, &code, &payment, &intentID, &intentDigest, &cartID, &cartDigest, &us)
	if err != nil {
		t.Fatal(err)
	}
	if agent != r.SignerAgentID || Outcome(outcome) != r.Outcome || Code(code) != r.Code || payment != nil ||
		intentID != r.Intent.MandateID || !slices.Equal(intentDigest, r.Intent.Digest[:]) ||
		cartID != r.Cart.MandateID || !slices.Equal(cartDigest, r.Cart.Digest[:]) || us != 1234 {
		t.Errorf("row differs from the record inserted")
	}
}

// Every code in the closed set, with the outcome its rule gives, is accepted
// by the table, and between them the rules use every outcome. So the Go set
// and 00008's CHECKs (code format, the outcome list) agree.
func TestInsert_EveryCodeAndOutcome(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	ctx := testContext(t)
	payment := testutil.NewPayment(t, pool,
		testutil.NewAccount(t, pool, "user"), testutil.NewAccount(t, pool, "merchant"), 100)

	used := []Outcome{Accepted}
	if _, err := insert(ctx, pool, Record{SignerAgentID: uuid.New(), Outcome: Accepted, Code: CodeAccepted, PaymentID: payment}); err != nil {
		t.Fatalf("accepted: %v", err)
	}
	for _, r := range mandateRules {
		rec := Record{SignerAgentID: uuid.New(), Outcome: r.outcome, Code: r.code}
		if _, err := insert(ctx, pool, rec); err != nil {
			t.Errorf("%s/%s: %v", r.outcome, r.code, err)
		}
		used = append(used, r.outcome)
	}
	// No rule gives Unavailable (TestOutcome_UnavailableUnused), so it is
	// inserted here by hand, with a code only so the row is well formed:
	// this row probes the CHECK's outcome list, not a real decision.
	if _, err := insert(ctx, pool, Record{SignerAgentID: uuid.New(), Outcome: Unavailable, Code: CodeInternalError}); err != nil {
		t.Errorf("unavailable: %v", err)
	}
	used = append(used, Unavailable)
	slices.Sort(used)
	used = slices.Compact(used)
	want := slices.Clone(outcomes)
	slices.Sort(want)
	if !slices.Equal(used, want) {
		t.Errorf("outcomes exercised = %q, want all of %q", used, want)
	}
	if n := count(ctx, t, pool); n != len(mandateRules)+2 {
		t.Errorf("%d rows, want %d", n, len(mandateRules)+2)
	}
}

// Insert refuses a bad Record before the database, and writes nothing.
// Decision 3: no agent, no row.
func TestInsert_RejectsInvalid(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	ctx := testContext(t)
	payment := testutil.NewPayment(t, pool,
		testutil.NewAccount(t, pool, "user"), testutil.NewAccount(t, pool, "merchant"), 100)

	cases := map[string]func(*Record){
		"no agent":              func(r *Record) { r.SignerAgentID = uuid.Nil },
		"unknown outcome":       func(r *Record) { r.Outcome = "maybe" },
		"unknown code":          func(r *Record) { r.Code = "not_a_code" },
		"refusal with payment":  func(r *Record) { r.PaymentID = payment },
		"accepted no payment":   func(r *Record) { r.Outcome, r.Code = Accepted, CodeAccepted },
		"accepted refusal code": func(r *Record) { r.Outcome, r.PaymentID = Accepted, payment },
		"refusal accepted code": func(r *Record) { r.Code = CodeAccepted },
		"negative time":         func(r *Record) { r.MandateTime = -time.Microsecond },
		"intent without id":     func(r *Record) { r.Intent.MandateID = uuid.Nil },
		"cart without id":       func(r *Record) { r.Cart.MandateID = uuid.Nil },
	}
	for name, mutate := range cases {
		r := refusal()
		mutate(&r)
		if _, err := insert(ctx, pool, r); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("%s: err = %v, want ErrInvalidRecord", name, err)
		}
	}
	if n := count(ctx, t, pool); n != 0 {
		t.Errorf("%d rows written by invalid records", n)
	}
	// The baseline is valid, so the cases above fail for their mutation.
	if _, err := insert(ctx, pool, refusal()); err != nil {
		t.Errorf("baseline refusal: %v", err)
	}
}

// A database error reaches the caller with its SQLSTATE, not collapsed
// into a sentinel: store.Serializable must be able to see a 40001.
// A foreign key violation stands in for it, since it's what Insert can be
// made to raise on demand.
func TestInsert_DatabaseErrorKeepsSQLState(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	ctx := testContext(t)
	_, err := insert(ctx, pool, Record{SignerAgentID: uuid.New(), Outcome: Accepted, Code: CodeAccepted, PaymentID: uuid.New()})
	if got := sqlState(err); got != foreignKeyViolation {
		t.Errorf("acceptance for a payment that doesn't exist: SQLSTATE %q (err %v), want %s", got, err, foreignKeyViolation)
	}
}

// Append-only is enforced by the table, not only by the package: a raw
// UPDATE, DELETE or TRUNCATE is refused and the row survives.
func TestInsert_AppendOnly(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	ctx := testContext(t)
	id, err := insert(ctx, pool, refusal())
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`UPDATE decisions SET code = 'mandate_expired' WHERE id = $1`,
		`DELETE FROM decisions WHERE id = $1`,
		`TRUNCATE decisions`,
	} {
		var args []any
		if stmt != `TRUNCATE decisions` {
			args = []any{id}
		}
		if _, err := pool.Exec(ctx, stmt, args...); sqlState(err) != raiseException {
			t.Errorf("%s: err = %v, want SQLSTATE %s", stmt, err, raiseException)
		}
	}
	var code string
	if err := pool.QueryRow(ctx, `SELECT code FROM decisions WHERE id = $1`, id).Scan(&code); err != nil || Code(code) != CodeCartAmountExceedsMax {
		t.Errorf("row after the attempts: code %q, err %v; want it unchanged", code, err)
	}
}

// The table's own constraints, reached with raw SQL that bypasses
// validate. Each case breaks one constraint of a row that is otherwise
// valid; the baseline insert shows the row is valid without the break.
func TestDecisions_DatabaseConstraints(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	ctx := testContext(t)
	payment := testutil.NewPayment(t, pool,
		testutil.NewAccount(t, pool, "user"), testutil.NewAccount(t, pool, "merchant"), 100)
	digest := make([]byte, 32)

	type row struct {
		agent, outcome, code, payment any
		intentID, intentDigest        any
		cartID, cartDigest            any
		us                            int64
	}
	valid := func() row {
		return row{uuid.New(), "refused", "mandate_expired", nil, uuid.New(), digest, uuid.New(), digest, 0}
	}
	exec := func(r row) error {
		_, err := pool.Exec(ctx, `
			INSERT INTO decisions (agent_id, outcome, code, payment_id, intent_mandate_id, intent_digest,
				cart_mandate_id, cart_digest, mandate_us)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			r.agent, r.outcome, r.code, r.payment, r.intentID, r.intentDigest, r.cartID, r.cartDigest, r.us)
		return err
	}
	if err := exec(valid()); err != nil {
		t.Fatalf("baseline row: %v", err)
	}
	accepted := valid()
	accepted.outcome, accepted.code, accepted.payment = "accepted", "accepted", payment
	if err := exec(accepted); err != nil {
		t.Fatalf("baseline acceptance: %v", err)
	}
	// The code format's length bound at both ends: 64 characters is the
	// longest accepted.
	longest := valid()
	longest.code = "a" + strings.Repeat("b", 63)
	if err := exec(longest); err != nil {
		t.Fatalf("64-character code: %v", err)
	}
	// ON DELETE RESTRICT: deleting a payment with a decision is an honest
	// foreign key violation. Under CASCADE it would reach the row trigger
	// and fail as P0001 instead.
	if _, err := pool.Exec(ctx, `DELETE FROM payments WHERE id = $1`, payment); sqlState(err) != foreignKeyViolation {
		t.Errorf("delete a payment with an acceptance: err = %v, want SQLSTATE %s", err, foreignKeyViolation)
	}

	cases := []struct {
		name   string
		mutate func(*row)
		want   string
	}{
		{"null agent (decision 3)", func(r *row) { r.agent = nil }, notNullViolation},
		{"unknown outcome", func(r *row) { r.outcome = "maybe" }, checkViolation},
		{"code upper case", func(r *row) { r.code = "Mandate_expired" }, checkViolation},
		{"code empty", func(r *row) { r.code = "" }, checkViolation},
		{"code 65 characters", func(r *row) { r.code = "a" + strings.Repeat("b", 64) }, checkViolation},
		{"code starts with digit", func(r *row) { r.code = "1mandate" }, checkViolation},
		{"code starts with underscore", func(r *row) { r.code = "_mandate" }, checkViolation},
		{"refusal with payment", func(r *row) { r.payment = payment }, checkViolation},
		{"acceptance without payment", func(r *row) { r.outcome, r.code = "accepted", "accepted" }, checkViolation},
		{"acceptance for missing payment", func(r *row) { r.outcome, r.code, r.payment = "accepted", "accepted", uuid.New() }, foreignKeyViolation},
		{"id without digest", func(r *row) { r.intentDigest = nil }, checkViolation},
		{"digest without id", func(r *row) { r.intentID = nil }, checkViolation},
		{"digest 31 bytes", func(r *row) { r.intentDigest = make([]byte, 31) }, checkViolation},
		{"cart id without digest", func(r *row) { r.cartDigest = nil }, checkViolation},
		{"cart digest without id", func(r *row) { r.cartID = nil }, checkViolation},
		{"cart digest 31 bytes", func(r *row) { r.cartDigest = make([]byte, 31) }, checkViolation},
		{"negative time", func(r *row) { r.us = -1 }, checkViolation},
	}
	for _, c := range cases {
		r := valid()
		c.mutate(&r)
		if got := sqlState(exec(r)); got != c.want {
			t.Errorf("%s: SQLSTATE %q, want %s", c.name, got, c.want)
		}
	}
}

// The exact column set. No prev_hash or seq (P5 adds its chain in its own
// migration) and no column for mandate content (SPEC-003 AC6).
func TestDecisions_Columns(t *testing.T) {
	t.Parallel()
	pool := testutil.Postgres(t)
	ctx := testContext(t)
	rows, err := pool.Query(ctx, `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'decisions'
		ORDER BY column_name`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"agent_id", "cart_digest", "cart_mandate_id", "code", "created_at", "id",
		"intent_digest", "intent_mandate_id", "mandate_us", "outcome", "payment_id",
	}
	if !slices.Equal(got, want) {
		t.Errorf("decisions columns = %q, want %q", got, want)
	}
}

// Insert's share of the decision+audit budget (5 ms p99, root CLAUDE.md):
// one refusal per SERIALIZABLE transaction, as a refusal is written, timed
// per call and reported as p50/p99/max (review S7: a p99 budget needs a p99
// figure). Sequential, so no serialization conflicts arise here; contention
// is P6's measurement. A local figure, not SPEC-003 AC7's.
func BenchmarkInsert(b *testing.B) {
	pool := testutil.Postgres(b)
	ctx := context.Background()
	r := refusal()
	lat := make([]time.Duration, 0, b.N)
	for b.Loop() {
		start := time.Now()
		if _, err := insert(ctx, pool, r); err != nil {
			b.Fatal(err)
		}
		lat = append(lat, time.Since(start))
	}
	testutil.ReportLatency(b, "", lat)
}
