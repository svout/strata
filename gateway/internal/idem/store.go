package idem

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// All of this package's SQL (ADR-117). It touches idempotency_keys and
// cart_nonces only, plus one read of cart_nonces' statistics in pg_class
// and the server version (estimateCartNonces).

// claim reads the key first, then inserts or overwrites it. Reading first
// matters under SERIALIZABLE: when two transactions race to insert the same
// new key, the one that read "no row" and then hits the other's committed
// insert gets a serialization failure (40001), which store.Serializable
// retries, rather than a plain unique violation it would not.
//
// Every statement finds the row by key_hash, the primary key (ADR-126), and
// never by (scope, key): a lookup by (scope, key) has no index to use since
// migration 00007, so it would scan the table and take a predicate lock on
// all of it, which brings back the conflicts the hash removed.
//
// The extra "scope = ... AND key = ..." on each lookup is load-bearing, not
// redundant. If two keys ever had the same SHA-256, the filter makes the
// second key's read miss, so its insert hits the first key's primary key.
// That insert fails: with 23505, which store.Serializable does not retry, or,
// under concurrent load, possibly with a serialization failure (40001) first.
// store.Serializable retries a 40001, but every retry's read misses the same
// way, so the request still ends in 23505 or, after the last attempt,
// ErrRetryLimit. Every path is a failed request; none replays. Without the
// filter the read would find the other key's row and replay that caller's
// stored response. A forced SHA-256 collision is not a practical attack, but
// this keeps it a failure rather than a disclosure (ADR-126, Q11-ii design).
func claim(ctx context.Context, tx pgx.Tx, key Key, hash [32]byte) (Response, bool, error) {
	var (
		stored  []byte
		status  string
		code    *int
		body    []byte
		expired bool
	)
	kh := keyHash(key)
	err := tx.QueryRow(ctx, `
		SELECT request_hash, status, response_code, response_body,
		       created_at < now() - make_interval(secs => $4)
		FROM idempotency_keys
		WHERE key_hash = $1 AND scope = $2 AND key = $3`,
		kh[:], key.Scope, key.Value, Retention.Seconds()).Scan(&stored, &status, &code, &body, &expired)

	switch {
	case errors.Is(err, pgx.ErrNoRows):
		_, err = tx.Exec(ctx, `
			INSERT INTO idempotency_keys (key_hash, scope, key, request_hash, status)
			VALUES ($1, $2, $3, $4, 'in_progress')`,
			kh[:], key.Scope, key.Value, hash[:])
		if err != nil {
			return Response{}, false, fmt.Errorf("idem: insert key: %w", err)
		}
		return Response{}, false, nil
	case err != nil:
		return Response{}, false, fmt.Errorf("idem: read key: %w", err)
	case expired:
		// Past retention the key is free again: overwrite it as a new claim.
		_, err = tx.Exec(ctx, `
			UPDATE idempotency_keys
			SET request_hash = $4, status = 'in_progress', response_code = NULL,
			    response_body = NULL, created_at = now()
			WHERE key_hash = $1 AND scope = $2 AND key = $3`,
			kh[:], key.Scope, key.Value, hash[:])
		if err != nil {
			return Response{}, false, fmt.Errorf("idem: reclaim expired key: %w", err)
		}
		return Response{}, false, nil
	case !bytes.Equal(stored, hash[:]):
		return Response{}, false, ErrMismatch
	case status != "completed" || code == nil:
		return Response{}, false, errClaimedNotCompleted
	}
	return Response{Status: *code, Body: body}, true, nil
}

func complete(ctx context.Context, tx pgx.Tx, key Key, hash [32]byte, resp Response) error {
	kh := keyHash(key) // by key_hash, with the same load-bearing filter as claim
	tag, err := tx.Exec(ctx, `
		UPDATE idempotency_keys
		SET status = 'completed', response_code = $5, response_body = $6
		WHERE key_hash = $1 AND scope = $2 AND key = $3 AND request_hash = $4 AND status = 'in_progress'`,
		kh[:], key.Scope, key.Value, hash[:], resp.Status, resp.Body)
	if err != nil {
		return fmt.Errorf("idem: complete key: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("idem: complete: key was not claimed for this request in this transaction")
	}
	return nil
}

// claimCartNonce inserts (nonce, agent) into cart_nonces unless it is already
// there, and reports whether this call inserted it. One statement, unlike
// claim above: ON CONFLICT DO NOTHING is the read-then-insert done by the
// database, and no stored value has to be read back.
//
// What a claim of an already-claimed nonce returns under SERIALIZABLE
// depends on when the other claim committed relative to this transaction's
// snapshot. Observed on the pinned PostgreSQL 16, and pinned by
// TestClaimCartNonce_RaceOutcomes and TestNonces_ClaimOnce:
//   - committed before the snapshot (not a race): no row inserted, false;
//   - committed after the snapshot, or still in flight and then committed
//     (this claim waits on it): a serialization failure, 40001;
//   - still in flight and then rolled back: this claim waits, then inserts,
//     true.
//
// Every outcome is handled by design. The error is wrapped with %w, so
// store.Serializable finds the 40001 and runs the transaction again, and
// the new snapshot sees the row: false.
func claimCartNonce(ctx context.Context, tx pgx.Tx, agent uuid.UUID, nonce string) (bool, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO cart_nonces (nonce, agent_id) VALUES ($1, $2)
		ON CONFLICT (nonce, agent_id) DO NOTHING`,
		nonce, agent)
	if err != nil {
		return false, fmt.Errorf("idem: claim cart nonce: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// estimateCartNonces reads cart_nonces' reltuples and the server's version
// in one statement. 'cart_nonces'::regclass resolves through search_path, as
// claimCartNonce's INSERT does, so it reads the table the claims write to;
// a missing table fails the cast (42P01), which is an error, not a count.
// pg_class is readable by every role, so no grant is needed. reltuples is a
// real (float4), scanned as float32: exact for whole numbers up to 2^24
// (about 16.7 million), well above CartNonceSweepThreshold; past that it
// rounds, which an estimate does anyway. The error is returned as is:
// EstimateCartNonces replaces it with fixed text.
func estimateCartNonces(ctx context.Context, q queryRower) (float64, int, error) {
	var (
		reltuples     float32
		serverVersion int
	)
	err := q.QueryRow(ctx, `
		SELECT c.reltuples, current_setting('server_version_num')::int
		FROM pg_class c
		WHERE c.oid = 'cart_nonces'::regclass`).Scan(&reltuples, &serverVersion)
	if err != nil {
		return 0, 0, err
	}
	return float64(reltuples), serverVersion, nil
}
