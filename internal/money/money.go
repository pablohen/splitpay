// Package money holds the integer types used for every amount and rate.
// Floats never touch money: amounts are centavos and rates are parts per
// million, so every result is exact or rounded once, on purpose.
package money

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Cents is an amount in centavos (BRL).
type Cents int64

// String formats as a plain decimal, e.g. 1234.56.
func (c Cents) String() string {
	sign := ""
	v := int64(c)
	if v < 0 {
		sign = "-"
		v = -v
	}
	return fmt.Sprintf("%s%d.%02d", sign, v/100, v%100)
}

// Rate is a proportion in parts per million: 1% = 10_000.
type Rate int64

const ppm = 1_000_000

// ParsePercent reads "0.9" or "17.5" (percent, up to 4 decimals) into a Rate.
func ParsePercent(s string) (Rate, error) {
	s = strings.TrimSpace(s)
	whole, frac, _ := strings.Cut(s, ".")
	if len(frac) > 4 {
		return 0, fmt.Errorf("percent %q: more than 4 decimal places", s)
	}
	frac += strings.Repeat("0", 4-len(frac))
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("percent %q: %w", s, err)
	}
	f, err := strconv.ParseInt(frac, 10, 64)
	if err != nil || w < 0 || f < 0 || strings.ContainsAny(whole+frac, "+-") {
		return 0, fmt.Errorf("percent %q: invalid", s)
	}
	return Rate(w*10_000 + f), nil
}

// MustPercent is ParsePercent for constants.
func MustPercent(s string) Rate {
	r, err := ParsePercent(s)
	if err != nil {
		panic(err)
	}
	return r
}

// String formats as a percent, e.g. 0.9%.
func (r Rate) String() string {
	s := fmt.Sprintf("%d.%04d", r/10_000, r%10_000)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	return s + "%"
}

// ErrNegative is returned when an operation needs a non-negative amount.
var ErrNegative = errors.New("money: negative amount")

// Apply returns c × r, rounded half up to the centavo. c must be >= 0.
func (r Rate) Apply(c Cents) Cents {
	if c < 0 || r < 0 {
		panic(ErrNegative)
	}
	return Cents((int64(c)*int64(r) + ppm/2) / ppm)
}

// Allocate splits total across weights in proportion, by largest remainder,
// so the parts always add up to total exactly. Zero total weight gives zeros.
func Allocate(total Cents, weights ...int64) []Cents {
	out := make([]Cents, len(weights))
	var sum int64
	for _, w := range weights {
		if w < 0 {
			panic(ErrNegative)
		}
		sum += w
	}
	if sum == 0 || total == 0 {
		return out
	}
	type rem struct {
		i int
		r int64
	}
	rems := make([]rem, len(weights))
	var given Cents
	for i, w := range weights {
		q := int64(total) * w
		out[i] = Cents(q / sum)
		rems[i] = rem{i, q % sum}
		given += out[i]
	}
	// Hand out the leftover centavos to the largest remainders, ties to the
	// earliest weight, so the result is deterministic.
	for left := total - given; left > 0; left-- {
		best := -1
		for j, x := range rems {
			if x.r >= 0 && (best < 0 || x.r > rems[best].r) {
				best = j
			}
		}
		out[rems[best].i]++
		rems[best].r = -1
	}
	return out
}
