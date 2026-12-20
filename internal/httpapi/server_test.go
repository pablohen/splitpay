package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pablohen/splitpay/internal/httpapi"
	"github.com/pablohen/splitpay/internal/ledger"
	"github.com/pablohen/splitpay/internal/payment"
	"github.com/pablohen/splitpay/internal/store"
	"github.com/pablohen/splitpay/internal/testdb"
)

type client struct {
	t    *testing.T
	url  string
	pool *pgxpool.Pool
}

func newClient(t *testing.T) *client {
	pool := testdb.New(t)
	if err := store.WithTx(context.Background(), pool, func(tx pgx.Tx) error {
		return payment.Bootstrap(context.Background(), tx)
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(httpapi.New(pool, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(srv.Close)
	return &client{t: t, url: srv.URL, pool: pool}
}

func (c *client) do(method, path, key string, body any, out any) *http.Response {
	c.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.url+path, r)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			c.t.Fatalf("%s %s: decode: %v", method, path, err)
		}
	}
	return res
}

func (c *client) company(key, cnpj, uf, ibge string) payment.Participant {
	c.t.Helper()
	var p payment.Participant
	res := c.do("POST", "/participants", key, map[string]string{"cnpj": cnpj, "name": key, "uf": uf, "municipio_ibge": ibge}, &p)
	if res.StatusCode != http.StatusCreated {
		c.t.Fatalf("create participant: %d", res.StatusCode)
	}
	return p
}

func TestPaymentFlow(t *testing.T) {
	c := newClient(t)
	sup := c.company("sup", "11222333000181", "MG", "3106200")
	buyer := c.company("buyer", "11444777000161", "SP", "3550308")

	if res := c.do("POST", "/participants/"+buyer.ID+"/deposits", "dep-1", map[string]int{"amount": 50_000}, nil); res.StatusCode != http.StatusCreated {
		t.Fatalf("deposit: %d", res.StatusCode)
	}
	var p payment.Payment
	res := c.do("POST", "/payments", "pay-1", map[string]any{"payer_id": buyer.ID, "supplier_id": sup.ID, "base": 10_000}, &p)
	if res.StatusCode != http.StatusCreated || p.Split.Total != 10_100 || p.Split.ToSupplier != 10_000 {
		t.Fatalf("pay: %d %+v", res.StatusCode, p)
	}

	var got payment.Payment
	if c.do("GET", "/payments/"+p.ID, "", nil, &got); got.Split != p.Split {
		t.Fatalf("get payment: %+v", got)
	}
	var bal payment.Balances
	c.do("GET", "/participants/"+buyer.ID+"/balances", "", nil, &bal)
	if bal.Wallet != 39_900 || bal.CBSCredit != 90 || bal.IBSCredit != 10 {
		t.Fatalf("balances %+v", bal)
	}
	var st struct {
		Lines []map[string]any `json:"lines"`
	}
	c.do("GET", "/participants/"+buyer.ID+"/statement", "", nil, &st)
	if len(st.Lines) != 2 || st.Lines[0]["kind"] != "payment" {
		t.Fatalf("statement %+v", st)
	}
	var rep map[string]any
	if res := c.do("GET", "/reconciliation", "", nil, &rep); res.StatusCode != 200 || rep["ok"] != true {
		t.Fatalf("reconciliation %d %+v", res.StatusCode, rep)
	}
}

func TestIdempotency(t *testing.T) {
	c := newClient(t)
	sup := c.company("sup", "11222333000181", "MG", "3106200")
	buyer := c.company("buyer", "11444777000161", "SP", "3550308")
	c.do("POST", "/participants/"+buyer.ID+"/deposits", "dep", map[string]int{"amount": 1_000_000}, nil)
	body := map[string]any{"payer_id": buyer.ID, "supplier_id": sup.ID, "base": 10_000}

	// 20 concurrent retries of the same request: one payment, same answer.
	var wg sync.WaitGroup
	ids := make([]string, 20)
	replays := make([]bool, 20)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var p payment.Payment
			res := c.do("POST", "/payments", "same-key", body, &p)
			if res.StatusCode != http.StatusCreated {
				t.Errorf("status %d", res.StatusCode)
			}
			ids[i], replays[i] = p.ID, res.Header.Get("Idempotent-Replayed") == "true"
		}()
	}
	wg.Wait()
	fresh := 0
	for i, id := range ids {
		if id != ids[0] {
			t.Fatalf("different payment ids: %v", ids)
		}
		if !replays[i] {
			fresh++
		}
	}
	if fresh != 1 {
		t.Fatalf("want exactly 1 fresh response, got %d", fresh)
	}
	var bal payment.Balances
	c.do("GET", "/participants/"+buyer.ID+"/balances", "", nil, &bal)
	if bal.Wallet != 1_000_000-10_100 {
		t.Fatalf("charged more than once: %+v", bal)
	}

	// Same key, different body: refused.
	body["base"] = 20_000
	if res := c.do("POST", "/payments", "same-key", body, nil); res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("reused key: %d", res.StatusCode)
	}
	// No key: refused.
	if res := c.do("POST", "/payments", "", body, nil); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing key: %d", res.StatusCode)
	}
}

func TestBusinessErrorsAreStoredAndReplayed(t *testing.T) {
	c := newClient(t)
	sup := c.company("sup", "11222333000181", "MG", "3106200")
	buyer := c.company("buyer", "11444777000161", "SP", "3550308")
	body := map[string]any{"payer_id": buyer.ID, "supplier_id": sup.ID, "base": 10_000}

	if res := c.do("POST", "/payments", "k", body, nil); res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("no funds: %d", res.StatusCode)
	}
	// Funding the wallet afterwards does not change the answer for that key.
	c.do("POST", "/participants/"+buyer.ID+"/deposits", "dep", map[string]int{"amount": 1_000_000}, nil)
	res := c.do("POST", "/payments", "k", body, nil)
	if res.StatusCode != http.StatusUnprocessableEntity || res.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay: %d", res.StatusCode)
	}
	if res := c.do("POST", "/payments", "k2", body, nil); res.StatusCode != http.StatusCreated {
		t.Fatalf("new key: %d", res.StatusCode)
	}
}

func TestValidationAndNotFound(t *testing.T) {
	c := newClient(t)
	if res := c.do("POST", "/participants", "x", map[string]string{"cnpj": "123", "name": "x", "uf": "SP", "municipio_ibge": "3550308"}, nil); res.StatusCode != 400 {
		t.Fatalf("bad cnpj: %d", res.StatusCode)
	}
	if res := c.do("POST", "/participants", "y", map[string]any{"cnpj": "11222333000181", "bogus": 1}, nil); res.StatusCode != 400 {
		t.Fatalf("unknown field: %d", res.StatusCode)
	}
	if res := c.do("GET", "/payments/00000000-0000-0000-0000-000000000000", "", nil, nil); res.StatusCode != 404 {
		t.Fatalf("missing payment: %d", res.StatusCode)
	}
	c.company("a", "11222333000181", "SP", "3550308")
	if res := c.do("POST", "/participants", "dup", map[string]string{"cnpj": "11.222.333/0001-81", "name": "b", "uf": "SP", "municipio_ibge": "3550308"}, nil); res.StatusCode != 409 {
		t.Fatalf("duplicate: %d", res.StatusCode)
	}
}

// A payment that times out on a busy account answers 503 + Retry-After and
// does not burn the idempotency key: the same key works once it is free.
func TestBusyAccountReturns503AndKeyStaysUsable(t *testing.T) {
	payment.SetLockTimeout(50 * time.Millisecond)
	t.Cleanup(func() { payment.SetLockTimeout(0) })
	c := newClient(t)
	sup := c.company("sup", "11222333000181", "MG", "3106200")
	buyer := c.company("buyer", "11444777000161", "SP", "3550308")
	c.do("POST", "/participants/"+buyer.ID+"/deposits", "dep", map[string]int{"amount": 100_000}, nil)

	ctx := context.Background()
	blocker, err := c.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Lock(ctx, blocker, ledger.Wallet(sup.ID)); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"payer_id": buyer.ID, "supplier_id": sup.ID, "base": 10_000}
	res := c.do("POST", "/payments", "busy-key", body, nil)
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "1" {
		t.Fatalf("busy: %d retry-after=%q", res.StatusCode, res.Header.Get("Retry-After"))
	}
	_ = blocker.Rollback(ctx)

	var p payment.Payment
	res = c.do("POST", "/payments", "busy-key", body, &p)
	if res.StatusCode != http.StatusCreated || res.Header.Get("Idempotent-Replayed") != "" || p.ID == "" {
		t.Fatalf("retry with same key: %d replayed=%q", res.StatusCode, res.Header.Get("Idempotent-Replayed"))
	}
}

// With the pool exhausted, a mutation answers 503 + Retry-After without
// storing the key, and the same key succeeds once connections free up.
func TestPoolBusyReturns503AndKeyStaysUsable(t *testing.T) {
	c := newClient(t)
	sup := c.company("sup", "11222333000181", "MG", "3106200")
	buyer := c.company("buyer", "11444777000161", "SP", "3550308")
	c.do("POST", "/participants/"+buyer.ID+"/deposits", "dep", map[string]int{"amount": 100_000}, nil)

	store.SetAcquireTimeout(50 * time.Millisecond)
	t.Cleanup(func() { store.SetAcquireTimeout(0) })
	ctx := context.Background()
	var held []*pgxpool.Conn
	for range c.pool.Config().MaxConns {
		conn, err := c.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	body := map[string]any{"payer_id": buyer.ID, "supplier_id": sup.ID, "base": 10_000}
	res := c.do("POST", "/payments", "pool-key", body, nil)
	for _, conn := range held {
		conn.Release()
	}
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "1" {
		t.Fatalf("busy pool: %d", res.StatusCode)
	}
	res = c.do("POST", "/payments", "pool-key", body, nil)
	if res.StatusCode != http.StatusCreated || res.Header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("retry: %d replayed=%q", res.StatusCode, res.Header.Get("Idempotent-Replayed"))
	}
}

// Reads are bounded by the same acquire timeout, so they cannot queue
// forever and starve writes of connections.
func TestReadsShedWhenPoolBusy(t *testing.T) {
	c := newClient(t)
	buyer := c.company("buyer", "11444777000161", "SP", "3550308")
	store.SetAcquireTimeout(50 * time.Millisecond)
	t.Cleanup(func() { store.SetAcquireTimeout(0) })
	ctx := context.Background()
	var held []*pgxpool.Conn
	for range c.pool.Config().MaxConns {
		conn, err := c.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	res := c.do("GET", "/participants/"+buyer.ID+"/balances", "", nil, nil)
	for _, conn := range held {
		conn.Release()
	}
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "1" {
		t.Fatalf("busy read: %d", res.StatusCode)
	}
	if res := c.do("GET", "/participants/"+buyer.ID+"/balances", "", nil, nil); res.StatusCode != http.StatusOK {
		t.Fatalf("read after release: %d", res.StatusCode)
	}
}
