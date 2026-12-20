// Package ledger is a double-entry ledger on Postgres.
//
// Every movement is an entry whose postings sum to zero per asset (checked
// here and again by a deferred constraint trigger at commit). Balances of
// normal accounts are kept on the account row, updated under a row lock in
// the same transaction as the postings. Hot accounts skip that row and are
// summed from postings instead.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/pablohen/splitpay/internal/money"
)

var tracer = otel.Tracer("github.com/pablohen/splitpay/internal/ledger")

func endSpan(span trace.Span, err error) {
	if errors.Is(err, ErrLockTimeout) {
		span.SetAttributes(attribute.Bool("ledger.lock_timeout", true))
	}
	if err != nil && !errors.Is(err, ErrInsufficientFunds) && !errors.Is(err, ErrLockTimeout) {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// Asset is what an account holds.
type Asset string

const (
	BRL     Asset = "BRL"
	CredCBS Asset = "CRED_CBS"
	CredIBS Asset = "CRED_IBS"
)

// Account kinds. IDs are readable on purpose: they show up in statements.
func Wallet(participant string) string    { return "wallet:" + participant }
func CBSCredit(participant string) string { return "cred_cbs:" + participant }
func IBSCredit(participant string) string { return "cred_ibs:" + participant }
func GovIBSUF(uf string) string           { return "gov:ibs_uf:" + uf }
func GovIBSMun(ibge string) string        { return "gov:ibs_mun:" + ibge }

const (
	GovCBS          = "gov:cbs"
	ExternalFunding = "ext:funding"  // money entering the system (deposits)
	CBSCreditSource = "gov:cred_cbs" // issues and takes back CBS credits
	IBSCreditSource = "gov:cred_ibs" // issues and takes back IBS credits
)

// Spec describes an account to create.
type Spec struct {
	ID            string
	Asset         Asset
	AllowNegative bool
	Hot           bool
}

// ParticipantAccounts are the accounts every company gets.
func ParticipantAccounts(id string) []Spec {
	return []Spec{
		{ID: Wallet(id), Asset: BRL},
		{ID: CBSCredit(id), Asset: CredCBS},
		{ID: IBSCredit(id), Asset: CredIBS},
	}
}

// SystemAccounts are created on startup. Government accounts that depend on
// the location (IBS per UF and municipality) are created on first use.
func SystemAccounts() []Spec {
	return []Spec{
		{ID: GovCBS, Asset: BRL, Hot: true},
		{ID: ExternalFunding, Asset: BRL, AllowNegative: true, Hot: true},
		{ID: CBSCreditSource, Asset: CredCBS, AllowNegative: true, Hot: true},
		{ID: IBSCreditSource, Asset: CredIBS, AllowNegative: true, Hot: true},
	}
}

// GovIBSAccounts are the destination entity accounts for one location.
func GovIBSAccounts(uf, ibge string) []Spec {
	return []Spec{
		{ID: GovIBSUF(uf), Asset: BRL, Hot: true},
		{ID: GovIBSMun(ibge), Asset: BRL, Hot: true},
	}
}

// Ensure creates the accounts that don't exist yet.
func Ensure(ctx context.Context, tx pgx.Tx, specs ...Spec) error {
	for _, s := range specs {
		_, err := tx.Exec(ctx, `
			INSERT INTO accounts (id, asset, allow_negative, hot) VALUES ($1, $2, $3, $4)
			ON CONFLICT (id) DO NOTHING`, s.ID, s.Asset, s.AllowNegative, s.Hot)
		if err != nil {
			return fmt.Errorf("ensure account %s: %w", s.ID, err)
		}
	}
	return nil
}

// Account is a locked view of one account.
type Account struct {
	ID            string
	Asset         Asset
	AllowNegative bool
	Hot           bool
	Balance       money.Cents
}

var (
	ErrUnknownAccount    = errors.New("ledger: unknown account")
	ErrUnbalanced        = errors.New("ledger: entry does not balance")
	ErrInsufficientFunds = errors.New("ledger: insufficient funds")
	ErrEmptyEntry        = errors.New("ledger: entry has no postings")
	// ErrLockTimeout means another transaction held one of the accounts for
	// longer than the transaction's lock_timeout. Nothing was written; the
	// caller may retry later.
	ErrLockTimeout = errors.New("ledger: account busy (lock timeout)")
)

// lockErr turns Postgres' lock_not_available (raised when lock_timeout
// expires) into ErrLockTimeout.
func lockErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.SQLState() == "55P03" {
		return fmt.Errorf("%w: %s", ErrLockTimeout, pgErr.Message)
	}
	return err
}

// Lock loads the accounts and locks the rows of the non-hot ones until the
// transaction ends. Rows are locked in ID order, the same order in every
// transaction, so two transactions can never wait on each other in a cycle.
func Lock(ctx context.Context, tx pgx.Tx, ids ...string) (_ map[string]Account, err error) {
	ctx, span := tracer.Start(ctx, "ledger.lock", trace.WithAttributes(attribute.Int("ledger.accounts", len(ids))))
	defer func() { endSpan(span, err) }()
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)

	out := make(map[string]Account, len(ids))
	rows, err := tx.Query(ctx, `
		SELECT id, asset, allow_negative, hot, balance FROM accounts
		WHERE id = ANY($1) AND NOT hot
		ORDER BY id
		FOR UPDATE`, ids)
	if err != nil {
		return nil, lockErr(err)
	}
	if err := scanAccounts(rows, out); err != nil {
		return nil, lockErr(err)
	}
	rows, err = tx.Query(ctx, `
		SELECT id, asset, allow_negative, hot, 0 FROM accounts
		WHERE id = ANY($1) AND hot`, ids)
	if err != nil {
		return nil, err
	}
	if err := scanAccounts(rows, out); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			return nil, fmt.Errorf("%w: %s", ErrUnknownAccount, id)
		}
	}
	return out, nil
}

func scanAccounts(rows pgx.Rows, out map[string]Account) error {
	defer rows.Close()
	for rows.Next() {
		var a Account
		if err := rows.Scan(&a.ID, &a.Asset, &a.AllowNegative, &a.Hot, &a.Balance); err != nil {
			return err
		}
		out[a.ID] = a
	}
	return rows.Err()
}

// Posting moves Amount into Account (negative moves it out).
type Posting struct {
	Account string      `json:"account"`
	Amount  money.Cents `json:"amount"`
}

// Post writes one balanced entry and updates balances. Zero postings are
// dropped. It returns ErrInsufficientFunds, without writing, when a
// non-negative account would go below zero.
func Post(ctx context.Context, tx pgx.Tx, kind, ref string, postings []Posting) (_ int64, err error) {
	ctx, span := tracer.Start(ctx, "ledger.post", trace.WithAttributes(
		attribute.String("ledger.kind", kind), attribute.Int("ledger.postings", len(postings))))
	defer func() { endSpan(span, err) }()
	postings = slices.DeleteFunc(slices.Clone(postings), func(p Posting) bool { return p.Amount == 0 })
	if len(postings) == 0 {
		return 0, ErrEmptyEntry
	}
	ids := make([]string, len(postings))
	for i, p := range postings {
		ids[i] = p.Account
	}
	accts, err := Lock(ctx, tx, ids...)
	if err != nil {
		return 0, err
	}

	sums := map[Asset]money.Cents{}
	delta := map[string]money.Cents{}
	for _, p := range postings {
		a := accts[p.Account]
		sums[a.Asset] += p.Amount
		delta[p.Account] += p.Amount
	}
	for asset, s := range sums {
		if s != 0 {
			return 0, fmt.Errorf("%w: %s sums to %s", ErrUnbalanced, asset, s)
		}
	}
	for id, d := range delta {
		a := accts[id]
		if !a.Hot && !a.AllowNegative && a.Balance+d < 0 {
			return 0, fmt.Errorf("%w: %s has %s, needs %s", ErrInsufficientFunds, id, a.Balance, -d)
		}
	}

	var entryID int64
	if err := tx.QueryRow(ctx, `INSERT INTO entries (kind, ref) VALUES ($1, $2) RETURNING id`, kind, ref).Scan(&entryID); err != nil {
		return 0, err
	}
	batch := &pgx.Batch{}
	for _, p := range postings {
		batch.Queue(`INSERT INTO postings (entry_id, account_id, amount) VALUES ($1, $2, $3)`, entryID, p.Account, p.Amount)
	}
	for id, d := range delta {
		if !accts[id].Hot && d != 0 {
			batch.Queue(`UPDATE accounts SET balance = balance + $2 WHERE id = $1`, id, d)
		}
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return 0, err
	}
	return entryID, nil
}

// Querier is a pool or a transaction.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Balance is an account's current balance, read without locking.
func Balance(ctx context.Context, q Querier, id string) (money.Cents, error) {
	var b money.Cents
	err := q.QueryRow(ctx, `
		SELECT CASE WHEN a.hot THEN COALESCE((SELECT SUM(amount) FROM postings WHERE account_id = a.id), 0)
		            ELSE a.balance END
		FROM accounts a WHERE a.id = $1`, id).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("%w: %s", ErrUnknownAccount, id)
	}
	return b, err
}

// Line is one posting with its entry, for statements.
type Line struct {
	EntryID int64       `json:"entry_id"`
	Kind    string      `json:"kind"`
	Ref     string      `json:"ref"`
	Amount  money.Cents `json:"amount"`
	At      string      `json:"at"`
}

// Statement lists the latest postings of an account, newest first.
func Statement(ctx context.Context, q Querier, id string, limit int) ([]Line, error) {
	rows, err := q.Query(ctx, `
		SELECT e.id, e.kind, e.ref, p.amount, to_char(e.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM postings p JOIN entries e ON e.id = p.entry_id
		WHERE p.account_id = $1
		ORDER BY p.id DESC LIMIT $2`, id, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Line, error) {
		var l Line
		err := r.Scan(&l.EntryID, &l.Kind, &l.Ref, &l.Amount, &l.At)
		return l, err
	})
}

// Report is the result of a full reconciliation.
type Report struct {
	OK                bool                  `json:"ok"`
	Entries           int64                 `json:"entries"`
	Postings          int64                 `json:"postings"`
	UnbalancedEntries []int64               `json:"unbalanced_entries"`
	DriftedAccounts   []Drift               `json:"drifted_accounts"`
	AssetTotals       map[Asset]money.Cents `json:"asset_totals"`
}

// Drift is an account whose stored balance disagrees with its postings.
type Drift struct {
	Account  string      `json:"account"`
	Stored   money.Cents `json:"stored"`
	Postings money.Cents `json:"postings"`
}

// Reconcile recomputes everything from the postings and compares. It runs
// in a REPEATABLE READ snapshot so concurrent payments can't skew it.
func Reconcile(ctx context.Context, db interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}) (Report, error) {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Report{}, err
	}
	defer tx.Rollback(ctx)

	r := Report{UnbalancedEntries: []int64{}, DriftedAccounts: []Drift{}, AssetTotals: map[Asset]money.Cents{}}
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM entries), (SELECT count(*) FROM postings)`).Scan(&r.Entries, &r.Postings); err != nil {
		return r, err
	}

	rows, err := tx.Query(ctx, `
		SELECT p.entry_id FROM postings p JOIN accounts a ON a.id = p.account_id
		GROUP BY p.entry_id, a.asset HAVING SUM(p.amount) <> 0`)
	if err != nil {
		return r, err
	}
	if r.UnbalancedEntries, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
		return r, err
	}
	if r.UnbalancedEntries == nil {
		r.UnbalancedEntries = []int64{}
	}

	rows, err = tx.Query(ctx, `
		SELECT a.id, a.balance, COALESCE(SUM(p.amount), 0)
		FROM accounts a LEFT JOIN postings p ON p.account_id = a.id
		WHERE NOT a.hot
		GROUP BY a.id HAVING a.balance <> COALESCE(SUM(p.amount), 0)`)
	if err != nil {
		return r, err
	}
	drifts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Drift, error) {
		var d Drift
		return d, row.Scan(&d.Account, &d.Stored, &d.Postings)
	})
	if err != nil {
		return r, err
	}
	if drifts != nil {
		r.DriftedAccounts = drifts
	}

	rows, err = tx.Query(ctx, `
		SELECT a.asset, COALESCE(SUM(p.amount), 0)
		FROM accounts a LEFT JOIN postings p ON p.account_id = a.id GROUP BY a.asset`)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	totalsOK := true
	for rows.Next() {
		var asset Asset
		var total money.Cents
		if err := rows.Scan(&asset, &total); err != nil {
			return r, err
		}
		r.AssetTotals[asset] = total
		totalsOK = totalsOK && total == 0
	}
	if err := rows.Err(); err != nil {
		return r, err
	}
	r.OK = totalsOK && len(r.UnbalancedEntries) == 0 && len(r.DriftedAccounts) == 0
	return r, nil
}
