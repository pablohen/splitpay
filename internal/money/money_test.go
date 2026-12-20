package money

import "testing"

func TestParsePercent(t *testing.T) {
	cases := map[string]Rate{"0.9": 9_000, "0.1": 1_000, "17.5": 175_000, "26.5": 265_000, "0.0001": 1, "100": 1_000_000}
	for in, want := range cases {
		got, err := ParsePercent(in)
		if err != nil || got != want {
			t.Errorf("ParsePercent(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "abc", "1.23456", "-1", "1.-2"} {
		if _, err := ParsePercent(bad); err == nil {
			t.Errorf("ParsePercent(%q): want error", bad)
		}
	}
}

func TestRateString(t *testing.T) {
	if s := MustPercent("0.9").String(); s != "0.9%" {
		t.Fatal(s)
	}
	if s := MustPercent("10").String(); s != "10%" {
		t.Fatal(s)
	}
}

func TestApplyRoundsHalfUp(t *testing.T) {
	r := MustPercent("0.9")
	cases := []struct{ in, want Cents }{
		{10_000, 90}, // R$100,00 × 0,9% = R$0,90
		{55, 0},      // 0,495 → 0
		{56, 1},      // 0,504 → 1
		{50, 0},      // 0,45  → 0
		{0, 0},
	}
	for _, c := range cases {
		if got := r.Apply(c.in); got != c.want {
			t.Errorf("Apply(%d) = %d, want %d", c.in, got, c.want)
		}
	}
	if got := MustPercent("1").Apply(50); got != 1 { // 0,5 exato → sobe
		t.Errorf("half: got %d", got)
	}
}

func TestAllocate(t *testing.T) {
	got := Allocate(100, 1, 1, 1)
	if got[0] != 34 || got[1] != 33 || got[2] != 33 {
		t.Fatalf("got %v", got)
	}
	got = Allocate(7, 0, 0)
	if got[0] != 0 || got[1] != 0 {
		t.Fatalf("zero weights: %v", got)
	}
}

func FuzzAllocateSumsToTotal(f *testing.F) {
	f.Add(int64(100), int64(1), int64(2), int64(3))
	f.Add(int64(1), int64(5), int64(5), int64(0))
	f.Fuzz(func(t *testing.T, total, a, b, c int64) {
		if total < 0 || a < 0 || b < 0 || c < 0 || total > 1e12 || a > 1e6 || b > 1e6 || c > 1e6 {
			t.Skip()
		}
		parts := Allocate(Cents(total), a, b, c)
		var sum Cents
		for _, p := range parts {
			if p < 0 {
				t.Fatalf("negative part %v", parts)
			}
			sum += p
		}
		if a+b+c > 0 && sum != Cents(total) {
			t.Fatalf("Allocate(%d, %d,%d,%d) = %v sums to %d", total, a, b, c, parts, sum)
		}
	})
}
