package payment

import "testing"

func TestValidCNPJ(t *testing.T) {
	for _, ok := range []string{"11222333000181", "11444777000161"} {
		if !ValidCNPJ(ok) {
			t.Errorf("%s should be valid", ok)
		}
	}
	for _, bad := range []string{"11222333000182", "00000000000000", "1122233300018", "abc"} {
		if ValidCNPJ(bad) {
			t.Errorf("%s should be invalid", bad)
		}
	}
}
