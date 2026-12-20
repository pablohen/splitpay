// Package payment registers companies, funds wallets and settles B2B
// payments with split of CBS/IBS. Every function runs inside a caller's
// transaction, so the HTTP layer can tie it to an idempotency key.
package payment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/pablohen/splitpay/internal/ledger"
	"github.com/pablohen/splitpay/internal/money"
	"github.com/pablohen/splitpay/internal/store"
	"github.com/pablohen/splitpay/internal/tax"
)

var lockTimeout atomic.Int64 // nanoseconds; 0 waits forever

// SetLockTimeout bounds how long Pay waits for row locks held by other
// transactions; past it Pay fails with ledger.ErrLockTimeout. Zero disables.
func SetLockTimeout(d time.Duration) { lockTimeout.Store(int64(d)) }

// LockTimeout returns the current bound.
func LockTimeout() time.Duration { return time.Duration(lockTimeout.Load()) }

var (
	ErrNotFound      = errors.New("not found")
	ErrDuplicateCNPJ = errors.New("cnpj already registered")
)

// ValidationError is a bad request.
type ValidationError struct{ Msg string }

func (e ValidationError) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return ValidationError{fmt.Sprintf(format, a...)} }

// Participant is a company.
type Participant struct {
	ID            string    `json:"id"`
	CNPJ          string    `json:"cnpj"`
	Name          string    `json:"name"`
	UF            string    `json:"uf"`
	MunicipioIBGE string    `json:"municipio_ibge"`
	CreatedAt     time.Time `json:"created_at"`
}

// NewParticipant is the input to CreateParticipant.
type NewParticipant struct {
	CNPJ          string `json:"cnpj"`
	Name          string `json:"name"`
	UF            string `json:"uf"`
	MunicipioIBGE string `json:"municipio_ibge"`
}

// Bootstrap creates the system accounts.
func Bootstrap(ctx context.Context, tx pgx.Tx) error {
	return ledger.Ensure(ctx, tx, ledger.SystemAccounts()...)
}

// CreateParticipant registers a company and opens its accounts.
func CreateParticipant(ctx context.Context, tx pgx.Tx, in NewParticipant) (Participant, error) {
	in.CNPJ = digits(in.CNPJ)
	in.UF = strings.ToUpper(strings.TrimSpace(in.UF))
	in.Name = strings.TrimSpace(in.Name)
	switch {
	case !ValidCNPJ(in.CNPJ):
		return Participant{}, invalid("cnpj inválido")
	case in.Name == "":
		return Participant{}, invalid("name é obrigatório")
	case len(in.UF) != 2:
		return Participant{}, invalid("uf deve ter 2 letras")
	case len(digits(in.MunicipioIBGE)) != 7:
		return Participant{}, invalid("municipio_ibge deve ter 7 dígitos")
	}
	in.MunicipioIBGE = digits(in.MunicipioIBGE)

	var p Participant
	err := tx.QueryRow(ctx, `
		INSERT INTO participants (cnpj, name, uf, municipio_ibge) VALUES ($1, $2, $3, $4)
		RETURNING id, cnpj, name, uf, municipio_ibge, created_at`,
		in.CNPJ, in.Name, in.UF, in.MunicipioIBGE,
	).Scan(&p.ID, &p.CNPJ, &p.Name, &p.UF, &p.MunicipioIBGE, &p.CreatedAt)
	if store.IsUniqueViolation(err) {
		return Participant{}, ErrDuplicateCNPJ
	}
	if err != nil {
		return Participant{}, err
	}
	if err := ledger.Ensure(ctx, tx, ledger.ParticipantAccounts(p.ID)...); err != nil {
		return Participant{}, err
	}
	return p, nil
}

// GetParticipant loads a company.
func GetParticipant(ctx context.Context, q ledger.Querier, id string) (Participant, error) {
	var p Participant
	err := q.QueryRow(ctx, `
		SELECT id, cnpj, name, uf, municipio_ibge, created_at FROM participants WHERE id::text = $1`, id,
	).Scan(&p.ID, &p.CNPJ, &p.Name, &p.UF, &p.MunicipioIBGE, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, fmt.Errorf("participant %s: %w", id, ErrNotFound)
	}
	return p, err
}

// Balances of one company.
type Balances struct {
	Wallet    money.Cents `json:"wallet"`
	CBSCredit money.Cents `json:"cbs_credit"`
	IBSCredit money.Cents `json:"ibs_credit"`
}

// GetBalances reads a company's balances.
func GetBalances(ctx context.Context, q ledger.Querier, id string) (Balances, error) {
	if _, err := GetParticipant(ctx, q, id); err != nil {
		return Balances{}, err
	}
	var b Balances
	var err error
	if b.Wallet, err = ledger.Balance(ctx, q, ledger.Wallet(id)); err != nil {
		return b, err
	}
	if b.CBSCredit, err = ledger.Balance(ctx, q, ledger.CBSCredit(id)); err != nil {
		return b, err
	}
	b.IBSCredit, err = ledger.Balance(ctx, q, ledger.IBSCredit(id))
	return b, err
}

// Deposit puts money in a company's wallet, as if it came from its bank.
func Deposit(ctx context.Context, tx pgx.Tx, participantID string, amount money.Cents) (int64, error) {
	if amount <= 0 {
		return 0, invalid("amount deve ser positivo (centavos)")
	}
	if _, err := GetParticipant(ctx, tx, participantID); err != nil {
		return 0, err
	}
	return ledger.Post(ctx, tx, "deposit", participantID, []ledger.Posting{
		{Account: ledger.ExternalFunding, Amount: -amount},
		{Account: ledger.Wallet(participantID), Amount: amount},
	})
}

// PayRequest asks to settle a purchase: the payer buys from the supplier.
type PayRequest struct {
	PayerID    string      `json:"payer_id"`
	SupplierID string      `json:"supplier_id"`
	Base       money.Cents `json:"base"`
	Mode       string      `json:"mode"`
	Profile    string      `json:"profile"`
}

// Payment is a settled payment.
type Payment struct {
	ID         string    `json:"id"`
	PayerID    string    `json:"payer_id"`
	SupplierID string    `json:"supplier_id"`
	Profile    string    `json:"profile"`
	Split      tax.Split `json:"split"`
	IBSUFCode  string    `json:"ibs_uf_code"`
	IBSMunCode string    `json:"ibs_mun_code"`
	EntryID    int64     `json:"entry_id"`
	CreatedAt  time.Time `json:"created_at"`
}

// Pay settles a payment in one ledger entry:
//
//   - the payer's wallet pays base + taxes;
//   - CBS goes to the Union and IBS to the payer's state and municipality
//     (destination), minus whatever the supplier's credits cover in smart
//     mode; the supplier gets the base plus the credits it used, as cash;
//   - the supplier's used credits are consumed, and the payer earns credits
//     for all the tax on this purchase, since it is now extinguished.
func Pay(ctx context.Context, tx pgx.Tx, req PayRequest) (p Payment, err error) {
	ctx, span := tracer.Start(ctx, "payment.settle", trace.WithAttributes(
		attribute.String("splitpay.mode", req.Mode),
		attribute.String("splitpay.profile", req.Profile),
	))
	defer func() {
		observe(ctx, span, req, p, err)
		span.End()
	}()
	return pay(ctx, tx, req)
}

func pay(ctx context.Context, tx pgx.Tx, req PayRequest) (Payment, error) {
	mode, err := tax.ParseMode(req.Mode)
	if err != nil {
		return Payment{}, invalid("%v", err)
	}
	profile, err := tax.LookupProfile(req.Profile)
	if err != nil {
		return Payment{}, invalid("%v", err)
	}
	if req.Base <= 0 {
		return Payment{}, invalid("base deve ser positiva (centavos)")
	}
	if req.PayerID == req.SupplierID {
		return Payment{}, invalid("payer e supplier devem ser diferentes")
	}
	payer, err := GetParticipant(ctx, tx, req.PayerID)
	if err != nil {
		return Payment{}, err
	}
	supplier, err := GetParticipant(ctx, tx, req.SupplierID)
	if err != nil {
		return Payment{}, err
	}
	if err := ledger.Ensure(ctx, tx, ledger.GovIBSAccounts(payer.UF, payer.MunicipioIBGE)...); err != nil {
		return Payment{}, err
	}

	// Bound how long we wait for another payment's row locks. Without this, a
	// queue on one very busy supplier holds pool connections and stalls every
	// other request (see README, load test). set_config(..., true) lasts until
	// the transaction ends.
	if d := LockTimeout(); d > 0 {
		if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, fmt.Sprintf("%dms", d.Milliseconds())); err != nil {
			return Payment{}, err
		}
	}

	// Lock every non-hot account this payment touches before reading any
	// balance, so the credits we read are the credits we spend.
	accts, err := ledger.Lock(ctx, tx,
		ledger.Wallet(payer.ID), ledger.Wallet(supplier.ID),
		ledger.CBSCredit(payer.ID), ledger.IBSCredit(payer.ID),
		ledger.CBSCredit(supplier.ID), ledger.IBSCredit(supplier.ID),
	)
	if err != nil {
		return Payment{}, err
	}
	b := tax.Compute(req.Base, profile)
	if have := accts[ledger.Wallet(payer.ID)].Balance; have < b.Total {
		return Payment{}, fmt.Errorf("%w: carteira do pagador tem %s, total é %s", ledger.ErrInsufficientFunds, have, b.Total)
	}
	s := tax.ComputeSplit(b, mode, tax.Credits{
		CBS: accts[ledger.CBSCredit(supplier.ID)].Balance,
		IBS: accts[ledger.IBSCredit(supplier.ID)].Balance,
	})

	var p Payment
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&p.ID); err != nil {
		return Payment{}, err
	}
	postings := []ledger.Posting{
		// money
		{Account: ledger.Wallet(payer.ID), Amount: -b.Total},
		{Account: ledger.Wallet(supplier.ID), Amount: s.ToSupplier},
		{Account: ledger.GovCBS, Amount: s.WithheldCBS},
		{Account: ledger.GovIBSUF(payer.UF), Amount: s.WithheldIBSUF},
		{Account: ledger.GovIBSMun(payer.MunicipioIBGE), Amount: s.WithheldIBSMun},
		// supplier spends credits
		{Account: ledger.CBSCredit(supplier.ID), Amount: -s.CBSCreditUsed},
		{Account: ledger.CBSCreditSource, Amount: s.CBSCreditUsed},
		{Account: ledger.IBSCredit(supplier.ID), Amount: -s.IBSCreditUsed},
		{Account: ledger.IBSCreditSource, Amount: s.IBSCreditUsed},
		// payer earns credits
		{Account: ledger.CBSCredit(payer.ID), Amount: b.CBS},
		{Account: ledger.CBSCreditSource, Amount: -b.CBS},
		{Account: ledger.IBSCredit(payer.ID), Amount: b.IBS()},
		{Account: ledger.IBSCreditSource, Amount: -b.IBS()},
	}
	entryID, err := ledger.Post(ctx, tx, "payment", p.ID, postings)
	if err != nil {
		return Payment{}, err
	}

	p.PayerID, p.SupplierID, p.Profile, p.Split, p.EntryID = payer.ID, supplier.ID, profile.Name, s, entryID
	p.IBSUFCode, p.IBSMunCode = payer.UF, payer.MunicipioIBGE
	err = tx.QueryRow(ctx, `
		INSERT INTO payments (id, payer_id, supplier_id, profile, mode, base, cbs, ibs_uf, ibs_mun, total,
			cbs_credit_used, ibs_credit_used, withheld_cbs, withheld_ibs_uf, withheld_ibs_mun, to_supplier,
			ibs_uf_code, ibs_mun_code, entry_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
		RETURNING created_at`,
		p.ID, p.PayerID, p.SupplierID, p.Profile, s.Mode, s.Base, s.CBS, s.IBSUF, s.IBSMun, s.Total,
		s.CBSCreditUsed, s.IBSCreditUsed, s.WithheldCBS, s.WithheldIBSUF, s.WithheldIBSMun, s.ToSupplier,
		p.IBSUFCode, p.IBSMunCode, p.EntryID,
	).Scan(&p.CreatedAt)
	if err != nil {
		return Payment{}, err
	}
	return p, nil
}

// GetPayment loads a payment.
func GetPayment(ctx context.Context, q ledger.Querier, id string) (Payment, error) {
	var p Payment
	s := &p.Split
	err := q.QueryRow(ctx, `
		SELECT id, payer_id, supplier_id, profile, mode, base, cbs, ibs_uf, ibs_mun, total,
			cbs_credit_used, ibs_credit_used, withheld_cbs, withheld_ibs_uf, withheld_ibs_mun, to_supplier,
			ibs_uf_code, ibs_mun_code, entry_id, created_at
		FROM payments WHERE id::text = $1`, id,
	).Scan(&p.ID, &p.PayerID, &p.SupplierID, &p.Profile, &s.Mode, &s.Base, &s.CBS, &s.IBSUF, &s.IBSMun, &s.Total,
		&s.CBSCreditUsed, &s.IBSCreditUsed, &s.WithheldCBS, &s.WithheldIBSUF, &s.WithheldIBSMun, &s.ToSupplier,
		&p.IBSUFCode, &p.IBSMunCode, &p.EntryID, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, fmt.Errorf("payment %s: %w", id, ErrNotFound)
	}
	return p, err
}

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ValidCNPJ checks the length and both check digits of a numeric CNPJ.
func ValidCNPJ(s string) bool {
	if len(s) != 14 || strings.Count(s, s[:1]) == 14 {
		return false
	}
	check := func(n int) byte {
		weights := []int{6, 5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2}[13-n:]
		sum := 0
		for i, w := range weights {
			sum += int(s[i]-'0') * w
		}
		r := sum % 11
		if r < 2 {
			return '0'
		}
		return byte('0' + 11 - r)
	}
	return s[12] == check(12) && s[13] == check(13)
}
