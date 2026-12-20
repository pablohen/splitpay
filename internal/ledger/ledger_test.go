package ledger_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pablohen/splitpay/internal/ledger"
	"github.com/pablohen/splitpay/internal/money"
	"github.com/pablohen/splitpay/internal/store"
	"github.com/pablohen/splitpay/internal/testdb"
)

func setup(t *testing.T) (context.Context, func(func(pgx.Tx) error) error) {
	pool := testdb.New(t)
	ctx := context.Background()
	tx := func(fn func(pgx.Tx) error) error { return store.WithTx(ctx, pool, fn) }
	err := tx(func(tx pgx.Tx) error {
		specs := append(ledger.SystemAccounts(), ledger.ParticipantAccounts("a")...)
		specs = append(specs, ledger.ParticipantAccounts("b")...)
		return ledger.Ensure(ctx, tx, specs...)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		r, err := ledger.Reconcile(ctx, pool)
		if err != nil || !r.OK {
			t.Errorf("reconcile after test: %+v %v", r, err)
		}
	})
	return ctx, tx
}

func deposit(ctx context.Context, tx pgx.Tx, who string, c money.Cents) error {
	_, err := ledger.Post(ctx, tx, "deposit", who, []ledger.Posting{
		{Account: ledger.ExternalFunding, Amount: -c},
		{Account: ledger.Wallet(who), Amount: c},
	})
	return err
}

func TestPostMovesMoney(t *testing.T) {
	ctx, run := setup(t)
	err := run(func(tx pgx.Tx) error {
		if err := deposit(ctx, tx, "a", 1_000); err != nil {
			return err
		}
		_, err := ledger.Post(ctx, tx, "transfer", "t1", []ledger.Posting{
			{Account: ledger.Wallet("a"), Amount: -300},
			{Account: ledger.Wallet("b"), Amount: 300},
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = run(func(tx pgx.Tx) error {
		a, _ := ledger.Balance(ctx, tx, ledger.Wallet("a"))
		b, _ := ledger.Balance(ctx, tx, ledger.Wallet("b"))
		f, _ := ledger.Balance(ctx, tx, ledger.ExternalFunding)
		if a != 700 || b != 300 || f != -1_000 {
			t.Errorf("balances a=%d b=%d funding=%d", a, b, f)
		}
		return nil
	})
}

func TestPostRejectsUnbalancedAndMixedAssets(t *testing.T) {
	ctx, run := setup(t)
	err := run(func(tx pgx.Tx) error {
		_, err := ledger.Post(ctx, tx, "bad", "x", []ledger.Posting{
			{Account: ledger.ExternalFunding, Amount: -100},
			{Account: ledger.Wallet("a"), Amount: 99},
		})
		return err
	})
	if !errors.Is(err, ledger.ErrUnbalanced) {
		t.Fatalf("want ErrUnbalanced, got %v", err)
	}
	// Money and credits must not net: -100 BRL +100 CRED_CBS is unbalanced twice.
	err = run(func(tx pgx.Tx) error {
		_, err := ledger.Post(ctx, tx, "bad", "y", []ledger.Posting{
			{Account: ledger.ExternalFunding, Amount: -100},
			{Account: ledger.CBSCredit("a"), Amount: 100},
		})
		return err
	})
	if !errors.Is(err, ledger.ErrUnbalanced) {
		t.Fatalf("want ErrUnbalanced for mixed assets, got %v", err)
	}
}

func TestDatabaseRejectsUnbalancedEntry(t *testing.T) {
	ctx, run := setup(t)
	// Bypass Post and write a broken entry directly: the deferred trigger
	// must refuse it at commit.
	err := run(func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO entries (kind, ref) VALUES ('raw', 'x') RETURNING id`).Scan(&id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO postings (entry_id, account_id, amount) VALUES ($1, 'ext:funding', -5)`, id)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "does not balance") {
		t.Fatalf("want trigger error, got %v", err)
	}
}

func TestDatabaseForbidsEditingPostings(t *testing.T) {
	ctx, run := setup(t)
	if err := run(func(tx pgx.Tx) error { return deposit(ctx, tx, "a", 10) }); err != nil {
		t.Fatal(err)
	}
	err := run(func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE postings SET amount = 1`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("want append-only error, got %v", err)
	}
}

func TestInsufficientFunds(t *testing.T) {
	ctx, run := setup(t)
	if err := run(func(tx pgx.Tx) error { return deposit(ctx, tx, "a", 100) }); err != nil {
		t.Fatal(err)
	}
	err := run(func(tx pgx.Tx) error {
		_, err := ledger.Post(ctx, tx, "transfer", "t", []ledger.Posting{
			{Account: ledger.Wallet("a"), Amount: -101},
			{Account: ledger.Wallet("b"), Amount: 101},
		})
		return err
	})
	if !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("got %v", err)
	}
}

// Many transfers race over the same two wallets in both directions. Locking
// in ID order must avoid deadlocks, and no money may appear or vanish.
func TestConcurrentTransfersKeepTotals(t *testing.T) {
	ctx, run := setup(t)
	if err := run(func(tx pgx.Tx) error {
		if err := deposit(ctx, tx, "a", 10_000); err != nil {
			return err
		}
		return deposit(ctx, tx, "b", 10_000)
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			from, to := "a", "b"
			if i%2 == 1 {
				from, to = to, from
			}
			err := run(func(tx pgx.Tx) error {
				_, err := ledger.Post(ctx, tx, "transfer", "c", []ledger.Posting{
					{Account: ledger.Wallet(from), Amount: -37},
					{Account: ledger.Wallet(to), Amount: 37},
				})
				return err
			})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("transfer failed: %v", err)
	}
	_ = run(func(tx pgx.Tx) error {
		a, _ := ledger.Balance(ctx, tx, ledger.Wallet("a"))
		b, _ := ledger.Balance(ctx, tx, ledger.Wallet("b"))
		if a+b != 20_000 || a != 10_000 {
			t.Errorf("a=%d b=%d", a, b)
		}
		return nil
	})
}
