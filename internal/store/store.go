// Package store opens the database, runs migrations and wraps transactions.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"sync/atomic"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var txRetries, _ = otel.Meter("github.com/pablohen/splitpay/internal/store").Int64Counter("splitpay.tx.retries",
	metric.WithDescription("Transactions retried after a deadlock or serialization failure"), metric.WithUnit("{retry}"))

var acquireTimeouts, _ = otel.Meter("github.com/pablohen/splitpay/internal/store").Int64Counter("splitpay.pool.acquire_timeouts",
	metric.WithDescription("Transactions shed because no pool connection freed up in time"), metric.WithUnit("{request}"))

// RecordPoolStats exports pgxpool metrics (call once, for the app's pool).
func RecordPoolStats(pool *pgxpool.Pool) error { return otelpgx.RecordStats(pool) }

//go:embed migrations/*.sql
var migrations embed.FS

// Open connects and migrates.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.Tracer = otelpgx.NewTracer()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// Migrate applies the embedded migrations not yet applied, in name order,
// under an advisory lock so concurrent starts don't race.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	return WithTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7426001)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		for _, name := range names {
			var done bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)`, name).Scan(&done); err != nil {
				return err
			}
			if done {
				continue
			}
			sql, err := migrations.ReadFile(name)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("migration %s: %w", name, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, name); err != nil {
				return err
			}
		}
		return nil
	})
}

// ErrPoolBusy means no database connection freed up within the acquire
// timeout. Nothing ran; the caller may retry later.
var ErrPoolBusy = errors.New("store: no database connection available (acquire timeout)")

var acquireTimeout atomic.Int64 // nanoseconds; 0 waits as long as ctx allows

// SetAcquireTimeout bounds how long WithTx waits for a pool connection.
// Under overload this sheds requests at the door instead of letting a queue
// build in front of the pool, which is what turns a short hiccup into a
// collapse that never recovers. Zero disables it.
func SetAcquireTimeout(d time.Duration) { acquireTimeout.Store(int64(d)) }

// WithTx runs fn in a READ COMMITTED transaction and commits it. It retries
// a few times when Postgres reports a deadlock or serialization failure,
// which is safe because fn's writes were rolled back.
func WithTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	const attempts = 5
	var err error
	for i := range attempts {
		err = runTx(ctx, pool, fn)
		code, ok := retryable(err)
		if !ok {
			return err
		}
		txRetries.Add(ctx, 1, metric.WithAttributes(attribute.String("sqlstate", code)))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(i+1) * 10 * time.Millisecond):
		}
	}
	return err
}

func runTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	if acquireTimeout.Load() <= 0 {
		return pgx.BeginFunc(ctx, pool, fn)
	}
	return WithConn(ctx, pool, func(conn *pgxpool.Conn) error {
		return pgx.BeginFunc(ctx, conn, fn)
	})
}

// WithConn runs fn on a pool connection, waiting for one no longer than the
// acquire timeout (ErrPoolBusy otherwise). Reads must go through it too:
// otherwise they queue without limit and take the connections that the
// shed writes gave up on.
func WithConn(ctx context.Context, pool *pgxpool.Pool, fn func(*pgxpool.Conn) error) error {
	acqCtx := ctx
	if d := time.Duration(acquireTimeout.Load()); d > 0 {
		var cancel context.CancelFunc
		acqCtx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	conn, err := pool.Acquire(acqCtx)
	if err != nil {
		if ctx.Err() == nil && errors.Is(acqCtx.Err(), context.DeadlineExceeded) {
			acquireTimeouts.Add(ctx, 1)
			return ErrPoolBusy
		}
		return err
	}
	defer conn.Release()
	return fn(conn)
}

func retryable(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch code := pgErr.SQLState(); code {
		case "40001", "40P01": // serialization_failure, deadlock_detected
			return code, true
		}
	}
	return "", false
}

// IsUniqueViolation reports a duplicate key error.
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.SQLState() == "23505"
}
