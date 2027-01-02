package main

// Settlement wiring (SPEC-002 10a-ii-b). The gateway starts serving at once;
// the rail is wired in the background once the schema is at the version
// this binary needs (SPEC-002 14a) and its clearing account is known, and
// until then /readyz is not ready and /v1/payments answers 503.
// This file is the one place that maps the startup lookup's errors to
// "retry" or "exit" (ADR-125 §3, as amended).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/svout/strata/gateway/internal/config"
	"github.com/svout/strata/gateway/internal/httpx"
	"github.com/svout/strata/gateway/internal/idem"
	"github.com/svout/strata/gateway/internal/ledger"
	"github.com/svout/strata/gateway/internal/payments"
	"github.com/svout/strata/gateway/internal/rail"
	"github.com/svout/strata/gateway/internal/store"
)

// timings are the wiring's delays; tests shorten them.
type timings struct {
	// lookupRetry spaces clearing-account lookups while the database is
	// down or not migrated. Capped at 30 s so a stack that gets migrated is
	// ready within half a minute.
	lookupRetry backoff
	// lookupTimeout bounds one lookup attempt (both queries).
	lookupTimeout time.Duration
	// recoverEvery is the gap between successful Recover passes. It is not
	// tied to payments' grace period (defaultRecoverGrace, also 15 s): the
	// grace decides which payments a pass may touch, the interval how often
	// passes run, and neither constrains the other. Together they bound
	// recovery: while passes succeed and finish the backlog, a stuck
	// payment is resolved at most about grace + recoverEvery (+ one pass)
	// after its last update, ~30 s with both at 15 s. Failed passes (backoff
	// up to 30 s) and passes cut short by recoverTimeout push that out. A
	// shorter interval only costs more backlog queries; a longer one only
	// delays recovery.
	recoverEvery time.Duration
	// recoverRetry spaces passes after one fails.
	recoverRetry backoff
	// recoverTimeout bounds one pass. A pass cut short leaves the rest of
	// the backlog settling for the next one, which Recover is built for.
	recoverTimeout time.Duration
	// observeAcquire bounds waiting for a connection for the cart_nonces
	// estimate, and observeTimeout bounds the read once it has one. They
	// are separate so that waiting for a connection is never reported as the
	// read failing (gateway CLAUDE.md, the acquisition rule; see
	// readCartNonces).
	observeAcquire time.Duration
	observeTimeout time.Duration
}

// defaultTimings: the lookup and Recover values are the ones Ivan approved
// at 10a-ii-b planning (2026-10-21): lookup 1 s doubling to 30 s; Recover
// every 15 s, 1 s doubling to 30 s after a failure. observeTimeout (1 s) is
// SPEC-003 5b-iii's read budget (Ivan, 2027-01-02). observeAcquire (5 s) is
// assumed, not measured: the same ceiling as lookupTimeout, approved as an
// inherited value (Ivan, 2027-01-02). The observer logs how long each half
// took (acquire_us, read_us), so it can be narrowed on data later.
var defaultTimings = timings{
	lookupRetry:    backoff{first: time.Second, max: 30 * time.Second},
	lookupTimeout:  5 * time.Second,
	recoverEvery:   15 * time.Second,
	recoverRetry:   backoff{first: time.Second, max: 30 * time.Second},
	recoverTimeout: time.Minute,
	observeAcquire: 5 * time.Second,
	observeTimeout: time.Second,
}

// wiring is what wireSettlement builds the payments Service from: settings
// decided once at startup.
type wiring struct {
	allowFake bool
	// webhookBound is the Service's webhook bound (payments.WithWebhookBound),
	// derived from or checked against the pool by wiringFor (ADR-127).
	webhookBound int
	// fakeSteps scripts the fake rail's outcomes. It is test-only and
	// unreachable from configuration: wiringFor never sets it, nothing
	// reads it from the environment, and only a test in this package can
	// construct a wiring with it (SPEC-002 10b-ii). In production the fake
	// runs unscripted (it settles at once), and only when allowFake.
	fakeSteps []rail.Step
}

// Webhook pool share (ADR-127): the payment path keeps the majority of the
// pool, so the webhook's bound is a minority fraction of it. A fraction
// rather than "below the pool", because a webhook gives its slot back
// before its write (payments, ADR-124 addendum), so in-flight webhook
// writes come on top of the bound. assumed: both fractions (not measured;
// revisit with P6's load numbers).
const (
	webhookPoolDivisor = 4 // default bound: a quarter of the pool
	webhookPoolMaxDiv  = 2 // an explicit bound may take at most half
	maxDefaultBound    = 64
)

// errPoolTooSmall is errConfig's text when the pool has fewer than 2
// connections: it can't give payments the majority and the webhook a
// share, and the default bound of 1 would break the half-pool rule below.
var errPoolTooSmall = errors.New("the PostgreSQL pool (pool_max_conns) needs at least 2 connections: " +
	"one route can't keep the majority of a one-connection pool while another has a share")

// errWebhookBoundTooLarge is errConfig's text when GATEWAY_WEBHOOK_BOUND
// would take more than half the pool. Fixed text: the numbers stay out, as
// with every errConfig error.
var errWebhookBoundTooLarge = errors.New("GATEWAY_WEBHOOK_BOUND is more than half the PostgreSQL pool (pool_max_conns); " +
	"the payments API must keep the majority, so lower the bound or raise pool_max_conns")

// wiringFor decides the wiring from cfg and the pool's size (maxConns,
// from pool.Config(), which opens no connection). An unset bound is a
// quarter of the pool, clamped to 1..64; an explicit one above half the
// pool is an errConfig error and the gateway exits, as is a pool below 2.
// The derived default always passes the check explicit values get
// (ADR-127's invariant): with at least 2 connections, the clamped quarter
// is at most half.
func wiringFor(cfg config.Config, maxConns int32) (wiring, error) {
	if maxConns < 2 {
		return wiring{}, fmt.Errorf("%w: %w", errConfig, errPoolTooSmall)
	}
	w := wiring{allowFake: cfg.AllowFakeRail, webhookBound: cfg.WebhookBound}
	if w.webhookBound == 0 {
		w.webhookBound = min(max(int(maxConns)/webhookPoolDivisor, 1), maxDefaultBound)
		return w, nil
	}
	if w.webhookBound*webhookPoolMaxDiv > int(maxConns) {
		return wiring{}, fmt.Errorf("%w: %w", errConfig, errWebhookBoundTooLarge)
	}
	return w, nil
}

// railName is the one rail this process registers. The fake replaces the
// internal rail rather than sitting beside it: choosing a rail per payment
// is a P2 decision (mandates, policy), not a flag.
func railName(allowFake bool) string {
	if allowFake {
		return rail.FakeName
	}
	return rail.InternalName
}

// wireSettlement wires the payments API to its rail and then runs recovery
// until ctx ends. It returns nil when ctx ends, and an errConfig error if
// the gateway must exit. It runs in the background, so /readyz answers
// throughout and reports "rail" as failing until pay is set. hooks (the
// rail webhook) opens first, so a ready gateway serves both; the gap
// between the two sets is harmless (see compose).
func wireSettlement(ctx context.Context, pool *pgxpool.Pool, w wiring, locker idem.Locker, log *slog.Logger, pay, hooks *gate, tm timings) error {
	// goose (store.SchemaVersion) works over database/sql; this wraps the
	// same pool, and closing it leaves the pool open.
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()

	name := railName(w.allowFake)
	id, err := resolveClearing(ctx, pool, db, name, log, tm.lookupRetry, tm.lookupTimeout)
	if err == nil {
		err = checkClearing(name, id)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil // shutting down before the rail was wired
		}
		// Logged here as well as returned: run prints the returned error to
		// stderr only, and an operator's log pipeline collects the JSON log,
		// so without this line the exit would be invisible to monitoring.
		// The text is safe to log: errConfig only wraps fixed-text errors.
		log.LogAttrs(ctx, slog.LevelError, "rail wiring failed; the gateway will exit",
			slog.String("rail", name), slog.String("error", err.Error()))
		return err
	}
	var adapter rail.Adapter
	if w.allowFake {
		// The fake keeps its records in fake_rail_operations (migration
		// 00006). Wiring needs the latest schema (14a), so the table is
		// always there by now.
		adapter = rail.NewFake(pool, w.fakeSteps...)
		log.LogAttrs(ctx, slog.LevelWarn, "fake rail registered: payments settle without moving real money (GATEWAY_ALLOW_FAKE_RAIL=1)")
	} else {
		adapter = rail.NewInternal(pool, id)
	}
	svc := payments.New(pool, payments.WithLocker(locker), payments.WithRail(adapter, id), payments.WithLogger(log),
		payments.WithWebhookBound(w.webhookBound))
	hooks.set(svc.Webhook(log))
	pay.set(svc.Handler(log))
	log.LogAttrs(ctx, slog.LevelInfo, "rail wired", slog.String("rail", name))

	// Once per process, after the gates open, so it never holds up
	// readiness. A slow connection or a hung read delays the first Recover
	// pass by at most observeAcquire + observeTimeout (6 s by default): the
	// two deadlines run one after the other, not together.
	//
	// It must not return early or skip what follows on any outcome: it is a
	// log line, and the next line is settlement recovery. An observer that
	// could stop recoverLoop would switch off a critical path silently for a
	// non-critical note. observeCartNonces returns nothing for that reason,
	// and TestWireSettlement_ObserverFailureStillWires checks that recovery
	// still runs after a failed estimate.
	//
	// This position is what makes a not_checked line mean a real failure:
	// wiring gets here only once resolveClearing has seen the schema at
	// store.LatestVersion or later, and migration 00009 creates
	// cart_nonces, so the table exists. That is a dependency on the wiring
	// rule (SPEC-002 14a), not a property of the observer. If wiring is ever
	// allowed on an older schema, move this until the schema is at 00009,
	// or every start of a stack not migrated yet logs a false not_checked
	// Warn. TestWireSettlement_NonceObserverWaitsForItsTable pins it.
	observeCartNonces(ctx, pool, log, tm.observeAcquire, tm.observeTimeout)

	recoverLoop(ctx, svc, log, tm.recoverEvery, tm.recoverRetry, tm.recoverTimeout)
	return nil
}

// cartNoncesMsg is the observer's one line. It says it is read once: a
// gateway started while the table was small never looks again, and P6's
// load work (restarts included) is the trigger that actually fires (SPEC-003
// 5b decision 7). There is no ticker: a goroutine lifecycle isn't worth it
// for a non-urgent threshold.
const cartNoncesMsg = "cart_nonces row estimate (read once at startup; not re-checked while running)"

// errObserveAcquire means no pooled connection came within observeAcquire.
var errObserveAcquire = errors.New("no database connection for the cart_nonces estimate")

// errObserveReadTimeout means the read itself ran past observeTimeout, told
// apart from the other read failures (a missing table, a broken
// connection) because an operator acts on them differently.
var errObserveReadTimeout = errors.New("the cart_nonces estimate read timed out")

// cartNonceObservation is one run of the observer: the estimate, or why
// there is none, and how long each half took. The durations are logged so
// observeAcquire, an assumed value, can be narrowed on measurements.
type cartNonceObservation struct {
	rows    int64
	known   bool
	err     error
	acquire time.Duration // waiting for a connection, whether or not one came
	read    time.Duration // the read; meaningful only if readRan
	readRan bool
}

// observeCartNonces logs the cart_nonces row estimate once (SPEC-003 5b-iii),
// the observer of decision 7's sweep trigger. It is a log line only, never
// readiness: the threshold is "start thinking", and failing readiness over it
// would turn a capacity note into an outage.
func observeCartNonces(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, acquireWithin, readWithin time.Duration) {
	obs := readCartNonces(ctx, pool, acquireWithin, readWithin)
	if ctx.Err() != nil {
		return // shutting down: a not_checked line would be noise
	}
	logCartNonces(ctx, log, obs)
}

// readCartNonces acquires a connection under its own bound, then reads the
// estimate under readWithin, so the read's budget covers the read alone.
//
// Usually the pool is warm here: resolveClearing's last attempt has just
// used a connection and returned it (the stdlib *sql.DB built from the pool
// keeps no idle connections of its own, SetMaxIdleConns(0) in
// stdlib.OpenDBFromPool), and ledger.ClearingAccount read through the pool
// directly. But warm is not guaranteed: the gates are open by now, so
// payments and /readyz's pool.Ping compete for that connection, and a
// busy or emptied pool makes this call wait or dial. Under one shared
// 1-second deadline that wait would be reported as not_checked, a Warn, on
// an ordinary start, which is how a reader learns to ignore the field
// (gateway CLAUDE.md, the acquisition rule). TestReadCartNonces_AcquireOutsideReadBudget
// pins the separation.
func readCartNonces(ctx context.Context, pool *pgxpool.Pool, acquireWithin, readWithin time.Duration) cartNonceObservation {
	var obs cartNonceObservation
	start := time.Now()
	actx, cancel := context.WithTimeout(ctx, acquireWithin)
	conn, err := pool.Acquire(actx) // actx bounds only the wait; the connection outlives it
	cancel()
	obs.acquire = time.Since(start)
	if err != nil {
		obs.err = errObserveAcquire
		return obs
	}
	defer conn.Release()
	rctx, cancel := context.WithTimeout(ctx, readWithin)
	defer cancel()
	start = time.Now()
	obs.rows, obs.known, obs.err = idem.EstimateCartNonces(rctx, conn)
	obs.read, obs.readRan = time.Since(start), true
	// idem's error is fixed text with the cause dropped, so the read's own
	// deadline is checked here rather than through the error.
	if obs.err != nil && errors.Is(rctx.Err(), context.DeadlineExceeded) {
		obs.err = errObserveReadTimeout
	}
	return obs
}

// logCartNonces writes the observer's line. cart_nonces_estimate is a string
// on purpose: a count, "unknown" (never analysed) or "not_checked" (the
// read failed, with a reason), so the field can never show 0 for a table
// nobody has measured. That suits a line a person reads, and no other
// consumer: a string can't be thresholded. When SPEC-002 13's metrics export
// lands, the metric is a number plus a separate status, not this field
// copied across.
//
// Levels: Info for a count below the threshold or unknown; Warn at or above
// idem.CartNonceSweepThreshold, and for not_checked, because a check that
// didn't run says so. acquire_us is always logged; read_us only when the
// read ran.
func logCartNonces(ctx context.Context, log *slog.Logger, obs cartNonceObservation) {
	level := slog.LevelInfo
	attrs := make([]slog.Attr, 0, 5)
	switch {
	case obs.err != nil:
		level = slog.LevelWarn
		// The error's text is not logged: fixed reasons only, one per cause
		// an operator would act on differently.
		reason := "estimate could not be read"
		switch {
		case errors.Is(obs.err, errObserveAcquire):
			reason = "no database connection within the acquire bound"
		case errors.Is(obs.err, errObserveReadTimeout):
			reason = "the read exceeded its budget"
		case errors.Is(obs.err, idem.ErrCartNonceEstimateUnsupported):
			reason = "server older than PostgreSQL 14"
		}
		attrs = append(attrs, slog.String("cart_nonces_estimate", "not_checked"), slog.String("reason", reason))
	case !obs.known:
		attrs = append(attrs, slog.String("cart_nonces_estimate", "unknown"))
	default:
		if obs.rows >= idem.CartNonceSweepThreshold {
			level = slog.LevelWarn
		}
		attrs = append(attrs, slog.String("cart_nonces_estimate", strconv.FormatInt(obs.rows, 10)))
	}
	attrs = append(attrs, slog.Int64("threshold", idem.CartNonceSweepThreshold),
		slog.Int64("acquire_us", obs.acquire.Microseconds()))
	if obs.readRan {
		attrs = append(attrs, slog.Int64("read_us", obs.read.Microseconds()))
	}
	log.LogAttrs(ctx, level, cartNoncesMsg, attrs...)
}

// errSchemaBehind means the database's schema is older than this binary
// needs (store.LatestVersion): not migrated yet, so retry. Wiring there
// would serve 500s once a request reached a column or table the code
// expects (SPEC-002 14a, ADR-126's version skew).
var errSchemaBehind = errors.New("schema older than this binary needs")

// backoff is a capped exponential retry delay: first, then doubling up to
// max. The zero value is not usable; see defaultTimings.
type backoff struct {
	first, max, cur time.Duration
}

// next returns the delay before the next attempt and doubles the one after.
func (b *backoff) next() time.Duration {
	if b.cur == 0 {
		b.cur = b.first
	}
	d := b.cur
	b.cur = min(2*b.cur, b.max)
	return d
}

func (b *backoff) reset() { b.cur = 0 }

// sleep waits d or until ctx ends, and reports whether it waited the full d.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// errConfig marks a startup failure that retrying can't fix: the gateway
// exits with it. Its text is logged and printed to stderr, so it only ever
// wraps errors with fixed text (ledger's and our own), never a driver error.
var errConfig = errors.New("configuration error")

// resolveClearing looks up railName's clearing account, retrying until it
// can tell the answer is final:
//
//   - found: return it. A schema newer than this binary knows is accepted
//     (the gate is a minimum, ADR-125 §3's second amendment) with one Warn.
//   - the version couldn't be read (database unreachable): transient; retry.
//   - the schema is behind store.LatestVersion: not migrated yet; retry.
//   - no account at the latest schema: the seed row was removed: errConfig,
//     the gateway exits.
//   - the account couldn't be read: transient; retry.
//
// Every retry logs one fixed line; the schema-behind one names `make
// migrate`, the usual cause on a fresh `make dev` stack, and the other names
// no remedy, since an unreachable database has several. The underlying error
// is never logged: a driver
// error on the first connection names host, user and database. It returns
// ctx's error if ctx ends first.
func resolveClearing(ctx context.Context, pool *pgxpool.Pool, db *sql.DB, railName string, log *slog.Logger, wait backoff, timeout time.Duration) (ledger.ClearingAccountID, error) {
	for {
		id, version, err := lookupClearing(ctx, pool, db, railName, timeout)
		required := store.LatestVersion()
		switch {
		case err == nil:
			if version > required {
				// Not an error: migrate-then-deploy means a schema briefly
				// ahead of an old binary. Still worth a line, since a
				// binary older than its schema is ADR-126's known break.
				log.LogAttrs(ctx, slog.LevelWarn, "schema is newer than this binary knows; deploy the binary that matches it",
					slog.Int64("schema_version", version), slog.Int64("binary_version", required))
			}
			return id, nil
		case errors.Is(err, errSchemaBehind):
			d := wait.next()
			log.LogAttrs(ctx, slog.LevelWarn, "rail not wired yet: schema older than this binary needs; retrying (run `make migrate`)",
				slog.String("rail", railName), slog.Int64("schema_version", version),
				slog.Int64("required_version", required), slog.Int64("retry_in_ms", d.Milliseconds()))
			if !sleep(ctx, d) {
				return ledger.ClearingAccountID{}, ctx.Err()
			}
			continue
		case errors.Is(err, ledger.ErrNoClearingAccount):
			// lookupClearing only reads the account at the latest schema,
			// where 00005 has seeded it, so the row was removed.
			return ledger.ClearingAccountID{}, fmt.Errorf("%w: %w at schema version %d", errConfig, err, version)
		}
		// ErrSchemaVersion or ErrClearingLookup: a read failed, so all we
		// know is that the database didn't answer as expected.
		d := wait.next()
		log.LogAttrs(ctx, slog.LevelWarn, "rail not wired yet: clearing account unavailable; retrying",
			slog.String("rail", railName), slog.String("reason", "database unreachable or not answering as expected"), slog.Int64("retry_in_ms", d.Milliseconds()))
		if !sleep(ctx, d) {
			return ledger.ClearingAccountID{}, ctx.Err()
		}
	}
}

// lookupClearing is one attempt, under its own deadline: the schema
// version, then (only at the latest schema) the clearing account. A schema
// behind store.LatestVersion returns errSchemaBehind with the version read.
//
// The order matters; don't swap it. The two reads are separate statements,
// each seeing the database as it is when it runs, and `make migrate` may
// commit between them (the usual way: migrating a running `make dev`
// stack). Each of today's migrations commits with its version row (a future
// `-- +goose NO TRANSACTION` one would not), and 00005 seeds the clearing
// accounts, so:
//
//   - Version first: at least the latest version means the seeds are
//     already visible, so "no account" after it really is a configuration
//     error.
//     An older version is a retry, whatever lands after the read.
//   - Account first: "no account", then the migrations commit, then the
//     latest version, and a correctly migrated gateway exits. That is the
//     case ADR-125 §3 says must retry.
//
// The version read is on every attempt's path, which is one more reason
// store.SchemaVersion must not go through a goose Provider with a session
// locker: each attempt would wait behind a running `make migrate`.
func lookupClearing(ctx context.Context, pool *pgxpool.Pool, db *sql.DB, railName string, timeout time.Duration) (ledger.ClearingAccountID, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	v, err := store.SchemaVersion(ctx, db)
	if err != nil {
		return ledger.ClearingAccountID{}, 0, err
	}
	if testHookBetweenReads != nil {
		testHookBetweenReads()
	}
	if v < store.LatestVersion() {
		return ledger.ClearingAccountID{}, v, errSchemaBehind
	}
	id, err := ledger.ClearingAccount(ctx, pool, railName)
	return id, v, err
}

// testHookBetweenReads, if set, runs right after lookupClearing's first read
// (before the version is judged), so a test can land a migration in the
// window. Always nil outside tests.
var testHookBetweenReads func()

// checkClearing is the non-zero assertion (SPEC-002 10a-ii-b, a2 review
// nit 3), run before the id reaches payments.WithRail or rail.NewInternal.
// ClearingAccount never returns a zero id, so a zero means a wiring
// mistake; the constructors don't check (ADR-125), so startup does.
func checkClearing(railName string, id ledger.ClearingAccountID) error {
	if id == (ledger.ClearingAccountID{}) {
		return fmt.Errorf("%w: zero clearing account id for rail %q", errConfig, railName)
	}
	return nil
}

// recoverer is the part of payments.Service the recovery loop needs.
type recoverer interface {
	Recover(context.Context) (payments.RecoverStats, error)
}

// recoverLoop runs Recover now and then every `every`, until ctx ends. A
// pass that fails (it couldn't read the backlog) is retried on wait's
// backoff instead, and the backoff resets after a pass succeeds.
//
// One pass at startup isn't enough: Recover skips payments settling for
// less than its grace period (15 s), so the ones in flight when the last
// process died are only picked up by a later pass. The error isn't logged,
// for the same reason as in resolveClearing; Recover logs its own outcomes.
func recoverLoop(ctx context.Context, svc recoverer, log *slog.Logger, every time.Duration, wait backoff, timeout time.Duration) {
	for {
		d := every
		if err := recoverPass(ctx, svc, timeout); err != nil {
			if ctx.Err() != nil {
				return
			}
			d = wait.next()
			log.LogAttrs(ctx, slog.LevelWarn, "settlement recovery pass failed; retrying",
				slog.Int64("retry_in_ms", d.Milliseconds()))
		} else {
			wait.reset()
		}
		if !sleep(ctx, d) {
			return
		}
	}
}

func recoverPass(ctx context.Context, svc recoverer, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := svc.Recover(ctx)
	return err
}

// gate serves an API once it is wired and 503 before that, so no payment is
// ever created, and no webhook handled, without a rail. There is one per
// mount (/v1/payments, /v1/rail/webhooks), each with its own 503 title, so
// an integrator reading the webhook's 503 isn't told about payments.
//
// It covers the whole /v1/payments mount, GET included, although only POST
// needs a rail. "Not ready, so 503 for everything" is a simpler contract
// for a client than per-route rules, and the window is the same one in
// which /readyz keeps a load balancer's traffic away anyway.
//
// atomic.Pointer needs a concrete type, so it holds a pointer to the
// handler interface value; ServeHTTP dereferences it.
type gate struct {
	title string // the 503's problem title until set
	h     atomic.Pointer[http.Handler]
}

func newGate(title string) *gate { return &gate{title: title} }

// set opens the gate. A nil handler panics here, at startup, rather than on
// the first request after the gate opened: a missing handler is a wiring
// bug, and it should fail where it was made.
func (g *gate) set(h http.Handler) {
	if h == nil {
		panic("gate: nil handler")
	}
	g.h.Store(&h)
}

func (g *gate) ready() bool { return g.h.Load() != nil }

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h := g.h.Load(); h != nil {
		(*h).ServeHTTP(w, r)
		return
	}
	// Same code and Retry-After as the payments API's own 503s.
	w.Header().Set("Retry-After", "1")
	httpx.WriteProblem(w, http.StatusServiceUnavailable, "try_again_later", g.title)
}

// errNotWired is the readiness check's failure until the rail is wired.
// /readyz never shows check errors, only "fail".
var errNotWired = errors.New("rail not wired yet")

// readyCheck reports the gate on /readyz as "rail".
func (g *gate) readyCheck() httpx.ReadyCheck {
	return httpx.ReadyCheck{Name: "rail", Check: func(context.Context) error {
		if !g.ready() {
			return errNotWired
		}
		return nil
	}}
}
