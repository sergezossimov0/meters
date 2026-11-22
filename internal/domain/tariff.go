package domain

import (
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Price limits: numeric(14,4) holds at most 10 integer and 4 fraction digits.
const (
	priceIntDigits  = 10
	priceFracDigits = 4
	priceMinShown   = 2 // "180" is shown as "180.00"
)

// Tariff is the price per unit of a subtype from ValidFrom on (spec п. 8.2).
// Money is decimal: never float64.
type Tariff struct {
	ID          int64
	SubtypeCode string
	Unit        string // filled by reads from the catalogue
	Price       decimal.Decimal
	ValidFrom   time.Time // a calendar date: midnight UTC
}

// ParsePrice parses a non-negative decimal "180", "180.5" or "12.3456".
// Like ParseValue, it never rounds: a sign, an exponent, "1.", ".5", more
// than 4 fraction or 10 integer digits are errors.
func ParsePrice(s string) (decimal.Decimal, error) {
	intPart, fracPart, hasPoint := strings.Cut(s, ".")
	if hasPoint && fracPart == "" {
		return decimal.Decimal{}, Invalidf("price %q: no digits after the point", s)
	}
	if intPart == "" || len(intPart) > priceIntDigits || !allDigits(intPart) {
		return decimal.Decimal{}, Invalidf("price %q: want 1 to %d digits before the point", s, priceIntDigits)
	}
	if len(fracPart) > priceFracDigits || !allDigits(fracPart) {
		return decimal.Decimal{}, Invalidf("price %q: want at most %d digits after the point", s, priceFracDigits)
	}
	// The text is checked above: the library cannot fail on it.
	return decimal.RequireFromString(s), nil
}

// FormatPrice shows the price as stored, but with at least two fraction
// digits: "180.00", "12.3456", "0.50".
func FormatPrice(p decimal.Decimal) string {
	s := p.String() // trailing zeros trimmed: "180", "12.3456", "0.5"
	_, frac, _ := strings.Cut(s, ".")
	if len(frac) < priceMinShown {
		return p.StringFixed(priceMinShown)
	}
	return s
}

// ParseDay reads "YYYY-MM-DD" as a calendar date (midnight UTC): tariffs
// start on a date, not at a moment.
func ParseDay(field, s string) (time.Time, error) {
	return ParseDate(field, s, time.UTC)
}
