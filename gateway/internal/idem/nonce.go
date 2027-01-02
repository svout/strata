package idem

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TxNonces claims cart nonces in cart_nonces, inside one transaction: the
// payment's own (ADR-131). Package mandate's checkCart calls it through its
// nonceStore interface, so mandate needs no database driver. What a nonce's
// scope is (the agent that owns the signing key) is mandate's decision; this
// only stores it.
//
// It replaces 3b's Redis store. As a row in the payment's transaction, a
// claim commits with the payment or rolls back with it: a refused or failed
// payment doesn't use up its nonce, and a transaction that store.Serializable
// runs again doesn't find its own earlier claim, because that attempt was
// rolled back (TestNonces_RetryAfterSerializationFailure).
type TxNonces struct {
	tx pgx.Tx
}

// NoncesIn returns the nonce store for tx. It holds tx only, so it is used
// within the function store.Serializable runs, and not kept past it.
func NoncesIn(tx pgx.Tx) TxNonces {
	return TxNonces{tx: tx}
}

// Claim records nonce as used by agent, and reports whether this call did:
// true for the first claim, false when the nonce is already claimed for that
// agent (committed, or in this transaction). An error means it couldn't
// tell; it is the database's, wrapped, so a serialization failure reaches
// store.Serializable. A claim in a transaction that then rolls back is gone.
func (n TxNonces) Claim(ctx context.Context, agent uuid.UUID, nonce string) (bool, error) {
	return claimCartNonce(ctx, n.tx, agent, nonce)
}

// CartNonceSweepThreshold is SPEC-003 5b decision 7's trigger for building
// the cart_nonces sweep: a "start thinking" threshold, not a limit. Decision
// 7 holds that a btree on a random leading column handles a table this size
// comfortably (assumed: not measured here; the largest table measured is
// 100k rows, ADR-126), so reaching it is a capacity note, not a sign the
// design breaks. It is a constant rather than configuration: decision 7
// fixes it as a design note, and nobody should tune it.
const CartNonceSweepThreshold = 1_000_000

// minEstimateServerVersion is the lowest server_version_num whose reltuples
// tells "never analysed" (-1) from "empty" (0). Before PostgreSQL 14 both
// read 0, and an estimate of 0 would silently mean either. The version is
// pinned to a major only, and only for dev and test: postgres:16-alpine in
// infra/compose/compose.yml and testutil.postgresImage. Nothing pins a
// deployment's server, so EstimateCartNonces checks it at runtime instead of
// trusting this comment.
const minEstimateServerVersion = 140000

// ErrCartNonceEstimate means the estimate couldn't be read (no connection,
// a timeout, or no cart_nonces table). Its text is fixed: a driver error can
// name host, user and database (root CLAUDE.md, error text).
var ErrCartNonceEstimate = errors.New("idem: could not read the cart_nonces row estimate")

// ErrCartNonceEstimateUnsupported means the server is older than PostgreSQL
// 14, where the estimate can't tell "never analysed" from "empty".
var ErrCartNonceEstimateUnsupported = errors.New("idem: the cart_nonces row estimate needs PostgreSQL 14 or later")

// queryRower is what EstimateCartNonces reads through: a pool, a pooled
// connection or a transaction. It repeats ledger.Querier's one method on
// purpose (payments.querier is a third copy): using ledger's would make idem
// import ledger, coupling two data-layer packages for one method signature,
// and a shared package for it would couple all three. The Registry records
// the duplication as deliberate.
type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// EstimateCartNonces returns the planner's estimate of cart_nonces' row
// count (pg_class.reltuples), which the gateway logs at startup so decision
// 7's trigger has an observer. It is a catalog read of one row, so its cost
// doesn't grow with the table, and it counts nothing itself.
//
// known is false when the table has never been analysed (reltuples = -1):
// that is "unknown", and never reported as 0. The estimate is as fresh as
// the last ANALYZE, manual or autovacuum's.
func EstimateCartNonces(ctx context.Context, q queryRower) (rows int64, known bool, err error) {
	reltuples, serverVersion, err := estimateCartNonces(ctx, q)
	if err != nil {
		return 0, false, ErrCartNonceEstimate
	}
	return interpretEstimate(reltuples, serverVersion)
}

// interpretEstimate turns the raw catalog values into EstimateCartNonces'
// result. The version is checked first: below 14 a 0 is ambiguous, so it
// can't be trusted as a count or as "never analysed".
func interpretEstimate(reltuples float64, serverVersion int) (int64, bool, error) {
	if serverVersion < minEstimateServerVersion {
		return 0, false, ErrCartNonceEstimateUnsupported
	}
	if reltuples < 0 {
		return 0, false, nil
	}
	return int64(reltuples), true, nil
}
