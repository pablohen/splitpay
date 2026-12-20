package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// result is what a handler produced, ready to be stored and replayed.
type result struct {
	status   int
	body     []byte
	replayed bool
}

var errKeyReused = errors.New("idempotency key reused with a different request")

// idempotent runs fn at most once per (scope, key).
//
// The key row is inserted in the same transaction as fn's writes. A
// concurrent request with the same key blocks on the unique index until the
// first transaction ends, then sees its stored response. A crash or a 5xx
// rolls everything back, key included, so the client can simply retry.
// Business errors (4xx) are stored too: a retry gets the same answer.
func idempotent(ctx context.Context, tx pgx.Tx, scope, key string, request []byte,
	fn func(pgx.Tx) (int, any, error),
) (result, error) {
	hash := sha256.Sum256(append([]byte(scope+"\x00"), request...))

	tag, err := tx.Exec(ctx, `
		INSERT INTO idempotency_keys (scope, key, request_hash) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, scope, key, hash[:])
	if err != nil {
		return result{}, err
	}
	if tag.RowsAffected() == 0 {
		var stored []byte
		var r result
		err := tx.QueryRow(ctx, `SELECT request_hash, status, body FROM idempotency_keys WHERE scope = $1 AND key = $2`,
			scope, key).Scan(&stored, &r.status, &r.body)
		if err != nil {
			return result{}, err
		}
		if !bytes.Equal(stored, hash[:]) {
			return result{}, errKeyReused
		}
		r.replayed = true
		return r, nil
	}

	// Run fn under a savepoint: on a business error we undo its writes but
	// keep the key row, and store the error response.
	sp, err := tx.Begin(ctx)
	if err != nil {
		return result{}, err
	}
	status, payload, err := fn(sp)
	if err != nil {
		_ = sp.Rollback(ctx)
		return result{}, err
	}
	if status >= 400 {
		err = sp.Rollback(ctx)
	} else {
		err = sp.Commit(ctx)
	}
	if err != nil {
		return result{}, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return result{}, fmt.Errorf("encode response: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE idempotency_keys SET status = $3, body = $4 WHERE scope = $1 AND key = $2`,
		scope, key, status, body); err != nil {
		return result{}, err
	}
	return result{status: status, body: body}, nil
}
