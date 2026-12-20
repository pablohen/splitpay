package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pablohen/splitpay/internal/store"
	"github.com/pablohen/splitpay/internal/testdb"
)

// With every connection taken, WithTx must give up after the acquire
// timeout with ErrPoolBusy, run nothing, and work again once one is free.
func TestAcquireTimeout(t *testing.T) {
	base := testdb.New(t)
	cfg := base.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := context.Background()

	held, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	store.SetAcquireTimeout(50 * time.Millisecond)
	t.Cleanup(func() { store.SetAcquireTimeout(0) })

	ran := false
	start := time.Now()
	err = store.WithTx(ctx, pool, func(pgx.Tx) error { ran = true; return nil })
	if !errors.Is(err, store.ErrPoolBusy) || ran {
		t.Fatalf("err=%v ran=%v", err, ran)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("waited %v", took)
	}

	held.Release()
	if err := store.WithTx(ctx, pool, func(pgx.Tx) error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("after release: err=%v ran=%v", err, ran)
	}
}

// A caller's own deadline is not reported as ErrPoolBusy.
func TestAcquireRespectsCallerContext(t *testing.T) {
	base := testdb.New(t)
	cfg := base.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	held, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	store.SetAcquireTimeout(time.Second)
	t.Cleanup(func() { store.SetAcquireTimeout(0) })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err = store.WithTx(ctx, pool, func(pgx.Tx) error { return nil })
	if errors.Is(err, store.ErrPoolBusy) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}
