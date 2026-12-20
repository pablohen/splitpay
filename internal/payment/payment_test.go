package payment_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pablohen/splitpay/internal/ledger"
	"github.com/pablohen/splitpay/internal/money"
	"github.com/pablohen/splitpay/internal/payment"
	"github.com/pablohen/splitpay/internal/store"
	"github.com/pablohen/splitpay/internal/testdb"
)

func validCNPJ(t *testing.T, root string) string {
	for a := '0'; a <= '9'; a++ {
		for b := '0'; b <= '9'; b++ {
			if c := root + string(a) + string(b); payment.ValidCNPJ(c) {
				return c
			}
		}
	}
	t.Fatalf("no cnpj for root %s", root)
	return ""
}

type env struct {
	ctx  context.Context
	pool *pgxpool.Pool
	t    *testing.T
}

func newEnv(t *testing.T) *env {
	e := &env{ctx: context.Background(), pool: testdb.New(t), t: t}
	e.tx(func(tx pgx.Tx) error { return payment.Bootstrap(e.ctx, tx) })
	t.Cleanup(func() {
		r, err := ledger.Reconcile(e.ctx, e.pool)
		if err != nil || !r.OK {
			t.Errorf("reconcile: %+v %v", r, err)
		}
	})
	return e
}

func (e *env) tx(fn func(pgx.Tx) error) {
	e.t.Helper()
	if err := store.WithTx(e.ctx, e.pool, fn); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) company(root, name, uf, ibge string, funds money.Cents) payment.Participant {
	e.t.Helper()
	var p payment.Participant
	e.tx(func(tx pgx.Tx) error {
		var err error
		p, err = payment.CreateParticipant(e.ctx, tx, payment.NewParticipant{
			CNPJ: validCNPJ(e.t, root), Name: name, UF: uf, MunicipioIBGE: ibge,
		})
		if err != nil || funds == 0 {
			return err
		}
		_, err = payment.Deposit(e.ctx, tx, p.ID, funds)
		return err
	})
	return p
}

func (e *env) pay(req payment.PayRequest) (payment.Payment, error) {
	var p payment.Payment
	err := store.WithTx(e.ctx, e.pool, func(tx pgx.Tx) error {
		var err error
		p, err = payment.Pay(e.ctx, tx, req)
		return err
	})
	return p, err
}

func (e *env) balances(id string) payment.Balances {
	b, err := payment.GetBalances(e.ctx, e.pool, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *env) balance(account string) money.Cents {
	b, err := ledger.Balance(e.ctx, e.pool, account)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func TestSimpleSplit(t *testing.T) {
	e := newEnv(t)
	ind := e.company("111111110001", "Indústria", "MG", "3106200", 0)
	dist := e.company("222222220001", "Distribuidora", "SP", "3550308", 2_000_000)

	p, err := e.pay(payment.PayRequest{PayerID: dist.ID, SupplierID: ind.ID, Base: 1_000_000, Profile: "ilustrativo-pleno"})
	if err != nil {
		t.Fatal(err)
	}
	// R$10.000 + CBS 9% (900) + IBS-UF 10% (1.000) + IBS-Mun 7,5% (750) = R$12.650
	if p.Split.Total != 1_265_000 || p.Split.ToSupplier != 1_000_000 {
		t.Fatalf("split %+v", p.Split)
	}
	if got := e.balances(dist.ID); got.Wallet != 735_000 || got.CBSCredit != 90_000 || got.IBSCredit != 175_000 {
		t.Fatalf("payer balances %+v", got)
	}
	if got := e.balances(ind.ID); got.Wallet != 1_000_000 || got.CBSCredit != 0 {
		t.Fatalf("supplier balances %+v", got)
	}
	// IBS goes to the buyer's location (SP / São Paulo), not the seller's.
	if e.balance(ledger.GovCBS) != 90_000 || e.balance(ledger.GovIBSUF("SP")) != 100_000 || e.balance(ledger.GovIBSMun("3550308")) != 75_000 {
		t.Fatal("government accounts")
	}
	got, err := payment.GetPayment(e.ctx, e.pool, p.ID)
	if err != nil || got.Split != p.Split {
		t.Fatalf("GetPayment = %+v, %v", got, err)
	}
}

// A chain: the distributor buys from the factory (earning credits), then a
// retailer buys from the distributor in smart mode, so the distributor's
// credits cut what is withheld and come back as cash.
func TestSmartSplitAlongChain(t *testing.T) {
	e := newEnv(t)
	ind := e.company("111111110001", "Indústria", "MG", "3106200", 0)
	dist := e.company("222222220001", "Distribuidora", "SP", "3550308", 2_000_000)
	varejo := e.company("333333330001", "Varejo", "RJ", "3304557", 5_000_000)

	if _, err := e.pay(payment.PayRequest{PayerID: dist.ID, SupplierID: ind.ID, Base: 1_000_000, Profile: "ilustrativo-pleno"}); err != nil {
		t.Fatal(err)
	}
	p, err := e.pay(payment.PayRequest{PayerID: varejo.ID, SupplierID: dist.ID, Base: 1_500_000, Mode: "smart", Profile: "ilustrativo-pleno"})
	if err != nil {
		t.Fatal(err)
	}
	s := p.Split
	// Tax on R$15.000: CBS 1.350, IBS 2.625. Dist has 900 CBS and 1.750 IBS credit.
	if s.CBSCreditUsed != 90_000 || s.IBSCreditUsed != 175_000 {
		t.Fatalf("credits used %+v", s)
	}
	if s.WithheldCBS != 45_000 || s.WithheldIBSUF+s.WithheldIBSMun != 87_500 {
		t.Fatalf("withheld %+v", s)
	}
	if s.ToSupplier != 1_500_000+265_000 {
		t.Fatalf("to supplier %d", s.ToSupplier)
	}
	d := e.balances(dist.ID)
	if d.CBSCredit != 0 || d.IBSCredit != 0 || d.Wallet != 735_000+1_765_000 {
		t.Fatalf("dist %+v", d)
	}
	v := e.balances(varejo.ID)
	if v.CBSCredit != 135_000 || v.IBSCredit != 262_500 {
		t.Fatalf("varejo credits %+v", v)
	}
	// Over the whole chain the government got exactly the tax on the final
	// sale: 9% + 17,5% of R$15.000, split by where each buyer is.
	gov := e.balance(ledger.GovCBS) + e.balance(ledger.GovIBSUF("SP")) + e.balance(ledger.GovIBSMun("3550308")) +
		e.balance(ledger.GovIBSUF("RJ")) + e.balance(ledger.GovIBSMun("3304557"))
	if gov != 135_000+262_500 {
		t.Fatalf("government total %d", gov)
	}
}

func TestPayErrors(t *testing.T) {
	e := newEnv(t)
	a := e.company("111111110001", "A", "SP", "3550308", 100)
	b := e.company("222222220001", "B", "SP", "3550308", 0)

	var verr payment.ValidationError
	cases := []struct {
		req  payment.PayRequest
		want func(error) bool
	}{
		{payment.PayRequest{PayerID: a.ID, SupplierID: b.ID, Base: 100_000}, func(err error) bool { return errors.Is(err, ledger.ErrInsufficientFunds) }},
		{payment.PayRequest{PayerID: a.ID, SupplierID: a.ID, Base: 1}, func(err error) bool { return errors.As(err, &verr) }},
		{payment.PayRequest{PayerID: a.ID, SupplierID: b.ID, Base: 0}, func(err error) bool { return errors.As(err, &verr) }},
		{payment.PayRequest{PayerID: a.ID, SupplierID: b.ID, Base: 1, Mode: "x"}, func(err error) bool { return errors.As(err, &verr) }},
		{payment.PayRequest{PayerID: a.ID, SupplierID: b.ID, Base: 1, Profile: "x"}, func(err error) bool { return errors.As(err, &verr) }},
		{payment.PayRequest{PayerID: "nope", SupplierID: b.ID, Base: 1}, func(err error) bool { return errors.Is(err, payment.ErrNotFound) }},
	}
	for i, c := range cases {
		if _, err := e.pay(c.req); !c.want(err) {
			t.Errorf("case %d: got %v", i, err)
		}
	}
	err := store.WithTx(e.ctx, e.pool, func(tx pgx.Tx) error {
		_, err := payment.CreateParticipant(e.ctx, tx, payment.NewParticipant{CNPJ: a.CNPJ, Name: "dup", UF: "SP", MunicipioIBGE: "3550308"})
		return err
	})
	if !errors.Is(err, payment.ErrDuplicateCNPJ) {
		t.Fatalf("dup cnpj: %v", err)
	}
}

// Many payers race to buy from the same supplier in smart mode while the
// supplier's credits run out. Credits must never be spent twice.
func TestConcurrentSmartPaymentsNeverDoubleSpendCredits(t *testing.T) {
	e := newEnv(t)
	ind := e.company("111111110001", "Indústria", "MG", "3106200", 0)
	dist := e.company("222222220001", "Distribuidora", "SP", "3550308", 2_000_000)
	if _, err := e.pay(payment.PayRequest{PayerID: dist.ID, SupplierID: ind.ID, Base: 100_000, Profile: "ilustrativo-pleno"}); err != nil {
		t.Fatal(err)
	}
	// dist now holds 9.000 CBS + 17.500 IBS credit; each sale below owes
	// 900 CBS + 1.750 IBS, so exactly 10 sales can be fully covered.
	const n = 30
	buyers := make([]payment.Participant, n)
	for i := range buyers {
		buyers[i] = e.company(fmt.Sprintf("%08d0001", 40_000_000+i), "Comprador", "SP", "3550308", 100_000)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var cbsUsed, ibsUsed money.Cents
	for _, b := range buyers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := e.pay(payment.PayRequest{PayerID: b.ID, SupplierID: dist.ID, Base: 10_000, Mode: "smart", Profile: "ilustrativo-pleno"})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			cbsUsed += p.Split.CBSCreditUsed
			ibsUsed += p.Split.IBSCreditUsed
			mu.Unlock()
		}()
	}
	wg.Wait()
	if cbsUsed != 9_000 || ibsUsed != 17_500 {
		t.Fatalf("credits used: cbs %d ibs %d", cbsUsed, ibsUsed)
	}
	if d := e.balances(dist.ID); d.CBSCredit != 0 || d.IBSCredit != 0 {
		t.Fatalf("dist credits %+v", d)
	}
}

// While another transaction holds the supplier's wallet, a payment with a
// lock timeout must give up quickly with ErrLockTimeout and write nothing.
func TestLockTimeout(t *testing.T) {
	e := newEnv(t)
	sup := e.company("111111110001", "Fornecedor", "MG", "3106200", 0)
	buyer := e.company("222222220001", "Comprador", "SP", "3550308", 100_000)

	blocker, err := e.pool.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Lock(e.ctx, blocker, ledger.Wallet(sup.ID)); err != nil {
		t.Fatal(err)
	}

	payment.SetLockTimeout(50 * time.Millisecond)
	t.Cleanup(func() { payment.SetLockTimeout(0) })
	start := time.Now()
	_, err = e.pay(payment.PayRequest{PayerID: buyer.ID, SupplierID: sup.ID, Base: 10_000})
	if !errors.Is(err, ledger.ErrLockTimeout) {
		t.Fatalf("want ErrLockTimeout, got %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("gave up after %v", took)
	}
	if b := e.balances(buyer.ID); b.Wallet != 100_000 {
		t.Fatalf("timed-out payment moved money: %+v", b)
	}

	if err := blocker.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pay(payment.PayRequest{PayerID: buyer.ID, SupplierID: sup.ID, Base: 10_000}); err != nil {
		t.Fatalf("after release: %v", err)
	}
}
