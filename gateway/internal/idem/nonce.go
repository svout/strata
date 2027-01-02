package idem

import (
	"context"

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
