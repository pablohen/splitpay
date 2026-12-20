// Package tax computes CBS/IBS on a B2B operation and how a split payment
// divides the money between the supplier and the tax authorities.
//
// This is a didactic model of the reform (LC 214/2025), not tax advice:
// rates come from named profiles, CBS and IBS are charged "por fora" (on top
// of the base), and IBS goes to the buyer's state and municipality
// (destination principle).
package tax

import (
	"fmt"
	"sort"

	"github.com/pablohen/splitpay/internal/money"
)

// Profile is a named set of rates.
type Profile struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	CBS         money.Rate `json:"cbs_ppm"`
	IBSUF       money.Rate `json:"ibs_uf_ppm"`
	IBSMun      money.Rate `json:"ibs_mun_ppm"`
}

var profiles = map[string]Profile{
	"teste-2026": {
		Name:        "teste-2026",
		Description: "Ano de teste 2026: CBS 0,9% e IBS 0,1% (aqui dividido 0,05% UF / 0,05% município)",
		CBS:         money.MustPercent("0.9"),
		IBSUF:       money.MustPercent("0.05"),
		IBSMun:      money.MustPercent("0.05"),
	},
	"ilustrativo-pleno": {
		Name:        "ilustrativo-pleno",
		Description: "Alíquotas redondas e NÃO oficiais, só para ver o split com valores próximos do regime pleno",
		CBS:         money.MustPercent("9"),
		IBSUF:       money.MustPercent("10"),
		IBSMun:      money.MustPercent("7.5"),
	},
}

// DefaultProfile is used when a request names none.
const DefaultProfile = "teste-2026"

// LookupProfile returns a profile by name.
func LookupProfile(name string) (Profile, error) {
	if name == "" {
		name = DefaultProfile
	}
	p, ok := profiles[name]
	if !ok {
		return Profile{}, fmt.Errorf("unknown rate profile %q", name)
	}
	return p, nil
}

// Profiles lists every profile, sorted by name.
func Profiles() []Profile {
	out := make([]Profile, 0, len(profiles))
	for _, p := range profiles {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Breakdown is the tax due on one operation.
type Breakdown struct {
	Base   money.Cents `json:"base"`
	CBS    money.Cents `json:"cbs"`
	IBSUF  money.Cents `json:"ibs_uf"`
	IBSMun money.Cents `json:"ibs_mun"`
	Total  money.Cents `json:"total"`
}

// TaxDue is CBS + IBS.
func (b Breakdown) TaxDue() money.Cents { return b.CBS + b.IBSUF + b.IBSMun }

// IBS is the IBS due, state plus municipality.
func (b Breakdown) IBS() money.Cents { return b.IBSUF + b.IBSMun }

// Compute applies the profile to base. Each tax is rounded on its own.
func Compute(base money.Cents, p Profile) Breakdown {
	b := Breakdown{
		Base:   base,
		CBS:    p.CBS.Apply(base),
		IBSUF:  p.IBSUF.Apply(base),
		IBSMun: p.IBSMun.Apply(base),
	}
	b.Total = b.Base + b.TaxDue()
	return b
}

// Mode is how the split decides what to withhold.
type Mode string

const (
	// Simple withholds all the tax on the operation.
	Simple Mode = "simple"
	// Smart withholds the tax minus the supplier's available credits; the
	// credits used are released to the supplier as cash.
	Smart Mode = "smart"
)

// ParseMode validates a mode, defaulting to Simple.
func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case "", Simple:
		return Simple, nil
	case Smart:
		return Smart, nil
	}
	return "", fmt.Errorf("unknown split mode %q", s)
}

// Credits are tax credits a company holds from tax already paid upstream.
type Credits struct {
	CBS money.Cents `json:"cbs"`
	IBS money.Cents `json:"ibs"`
}

// Split is the result of settling one payment.
type Split struct {
	Breakdown
	Mode           Mode        `json:"mode"`
	CBSCreditUsed  money.Cents `json:"cbs_credit_used"`
	IBSCreditUsed  money.Cents `json:"ibs_credit_used"`
	WithheldCBS    money.Cents `json:"withheld_cbs"`
	WithheldIBSUF  money.Cents `json:"withheld_ibs_uf"`
	WithheldIBSMun money.Cents `json:"withheld_ibs_mun"`
	ToSupplier     money.Cents `json:"to_supplier"`
}

// Withheld is all the cash sent to the tax authorities.
func (s Split) Withheld() money.Cents { return s.WithheldCBS + s.WithheldIBSUF + s.WithheldIBSMun }

// ComputeSplit decides who gets what out of b.Total.
//
// Invariants (checked by the fuzz test):
//
//	ToSupplier + Withheld() == Total
//	ToSupplier == Base + CBSCreditUsed + IBSCreditUsed
//	0 <= credit used <= min(available, tax due), per tax
func ComputeSplit(b Breakdown, mode Mode, available Credits) Split {
	s := Split{Breakdown: b, Mode: mode}
	if mode == Smart {
		s.CBSCreditUsed = max(0, min(available.CBS, b.CBS))
		s.IBSCreditUsed = max(0, min(available.IBS, b.IBS()))
	}
	// IBS credit is one pool; spread it over the state and municipal parts
	// in proportion so both entities lose the same share.
	used := money.Allocate(s.IBSCreditUsed, int64(b.IBSUF), int64(b.IBSMun))
	s.WithheldCBS = b.CBS - s.CBSCreditUsed
	s.WithheldIBSUF = b.IBSUF - used[0]
	s.WithheldIBSMun = b.IBSMun - used[1]
	s.ToSupplier = b.Base + s.CBSCreditUsed + s.IBSCreditUsed
	return s
}
