package tax

import (
	"testing"

	"github.com/pablohen/splitpay/internal/money"
)

func TestComputeTeste2026(t *testing.T) {
	p, _ := LookupProfile("teste-2026")
	b := Compute(1_000_000, p) // R$ 10.000,00
	want := Breakdown{Base: 1_000_000, CBS: 9_000, IBSUF: 500, IBSMun: 500, Total: 1_010_000}
	if b != want {
		t.Fatalf("got %+v, want %+v", b, want)
	}
}

func TestSplitSimpleWithholdsEverything(t *testing.T) {
	p, _ := LookupProfile("ilustrativo-pleno")
	b := Compute(100_000, p) // R$1.000: CBS 90, IBS-UF 100, IBS-Mun 75
	s := ComputeSplit(b, Simple, Credits{CBS: 999_999, IBS: 999_999})
	if s.CBSCreditUsed != 0 || s.IBSCreditUsed != 0 {
		t.Fatalf("simple mode must ignore credits: %+v", s)
	}
	if s.WithheldCBS != 9_000 || s.WithheldIBSUF != 10_000 || s.WithheldIBSMun != 7_500 || s.ToSupplier != 100_000 {
		t.Fatalf("got %+v", s)
	}
}

func TestSplitSmartUsesCredits(t *testing.T) {
	p, _ := LookupProfile("ilustrativo-pleno")
	b := Compute(100_000, p)
	s := ComputeSplit(b, Smart, Credits{CBS: 4_000, IBS: 7_000})
	if s.CBSCreditUsed != 4_000 || s.WithheldCBS != 5_000 {
		t.Fatalf("cbs: %+v", s)
	}
	// 7.000 de crédito IBS repartidos 100:75 → 4.000 UF / 3.000 Mun
	if s.WithheldIBSUF != 6_000 || s.WithheldIBSMun != 4_500 {
		t.Fatalf("ibs: %+v", s)
	}
	if s.ToSupplier != 111_000 {
		t.Fatalf("to supplier: %d", s.ToSupplier)
	}
}

func TestSplitSmartCreditsCappedAtTaxDue(t *testing.T) {
	p, _ := LookupProfile("teste-2026")
	b := Compute(10_000, p) // CBS 90, IBS 5+5
	s := ComputeSplit(b, Smart, Credits{CBS: 1_000_000, IBS: 1_000_000})
	if s.Withheld() != 0 || s.CBSCreditUsed != 90 || s.IBSCreditUsed != 10 || s.ToSupplier != b.Total {
		t.Fatalf("got %+v", s)
	}
}

func TestLookupProfile(t *testing.T) {
	if p, err := LookupProfile(""); err != nil || p.Name != DefaultProfile {
		t.Fatal(p, err)
	}
	if _, err := LookupProfile("nope"); err == nil {
		t.Fatal("want error")
	}
	if len(Profiles()) != 2 {
		t.Fatal("profiles")
	}
}

func FuzzSplitInvariants(f *testing.F) {
	f.Add(int64(100_000), int64(4_000), int64(7_000), true, uint8(1))
	f.Add(int64(1), int64(0), int64(0), false, uint8(0))
	f.Fuzz(func(t *testing.T, base, cbsCred, ibsCred int64, smart bool, prof uint8) {
		if base < 0 || base > 1e13 || cbsCred < 0 || ibsCred < 0 {
			t.Skip()
		}
		ps := Profiles()
		p := ps[int(prof)%len(ps)]
		mode := Simple
		if smart {
			mode = Smart
		}
		b := Compute(money.Cents(base), p)
		s := ComputeSplit(b, mode, Credits{CBS: money.Cents(cbsCred), IBS: money.Cents(ibsCred)})
		if s.ToSupplier+s.Withheld() != b.Total {
			t.Fatalf("money leaked: %+v", s)
		}
		if s.ToSupplier != b.Base+s.CBSCreditUsed+s.IBSCreditUsed {
			t.Fatalf("supplier share: %+v", s)
		}
		if s.WithheldCBS < 0 || s.WithheldIBSUF < 0 || s.WithheldIBSMun < 0 {
			t.Fatalf("negative withholding: %+v", s)
		}
		if s.CBSCreditUsed > money.Cents(cbsCred) || s.IBSCreditUsed > money.Cents(ibsCred) {
			t.Fatalf("used more credit than available: %+v", s)
		}
	})
}
