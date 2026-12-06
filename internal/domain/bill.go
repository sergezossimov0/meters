package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// Money is rounded to kopecks (spec п. 8.2).
const moneyPlaces = 2

// Month is a billing month: [From, To) in TIMEZONE and its first day as a
// calendar date for the tariff lookup.
type Month struct {
	Name     string    // "2026-10"
	From, To time.Time // the starts of this and the next month in TIMEZONE
	FirstDay time.Time // the first day as a date (midnight UTC), like Tariff.ValidFrom
}

// ParseMonth reads "YYYY-MM" exactly (month 01–12) in loc.
func ParseMonth(s string, loc *time.Location) (Month, error) {
	if len(s) != len("2006-01") || s[4] != '-' || !allDigits(s[:4]) || !allDigits(s[5:]) {
		return Month{}, Invalidf("month must be YYYY-MM")
	}
	t, err := time.ParseInLocation("2006-01", s, loc)
	if err != nil {
		return Month{}, Invalidf("month must be YYYY-MM")
	}
	y, m, _ := t.Date()
	return Month{
		Name:     s,
		From:     t,
		To:       time.Date(y, m+1, 1, 0, 0, 0, 0, loc),
		FirstDay: time.Date(y, m, 1, 0, 0, 0, 0, time.UTC),
	}, nil
}

// BillReason says why a bill line needs a look.
type BillReason string

// Bill reasons (spec п. 8.2).
const (
	ReasonNoTariff BillReason = "no_tariff"
	ReasonNoData   BillReason = "no_data"
	ReasonDecrease BillReason = "decrease"
)

// BillSource is what storage gives for one approved device and a month.
type BillSource struct {
	DeviceID     int64
	Serial       string
	OwnerLogin   string
	SubtypeCode  string
	Unit         string
	InitialValue Value
	ActivatedAt  time.Time
	// The last reading without the decrease flag strictly before Month.From
	// and Month.To; nil if there is none.
	AtFrom, AtTo *Value
	Price        *decimal.Decimal // the tariff on Month.FirstDay; nil if none
	// An anomaly of this code overlapped the month: started before its end
	// and not resolved before its start, whatever its status now.
	NoData, Decrease bool
}

// BillLine is one device's charge for the month. Price and Amount are nil
// without a tariff; such a line stays out of the total.
type BillLine struct {
	DeviceID    int64
	Serial      string
	OwnerLogin  string
	Subtype     string
	Unit        string
	Consumption Value
	Price       *decimal.Decimal
	Amount      *decimal.Decimal
	Reasons     []BillReason // empty, non-nil when all is well
}

// Bill is the charge for a month (spec п. 6.2, 8.2).
type Bill struct {
	Month       string
	Lines       []BillLine
	Total       decimal.Decimal // the sum of the rounded amounts
	NeedsReview bool
}

// BuildBill charges each device: consumption over the month (spec п. 8.2,
// the same CountAt as GET …/consumption) times the tariff on the first day,
// rounded half-up to kopecks. The total adds up the rounded amounts, so it
// always equals the sum of the lines.
func BuildBill(m Month, src []BillSource) Bill {
	b := Bill{Month: m.Name, Lines: make([]BillLine, 0, len(src))}
	for _, s := range src {
		act := s.ActivatedAt
		l := BillLine{
			DeviceID:    s.DeviceID,
			Serial:      s.Serial,
			OwnerLogin:  s.OwnerLogin,
			Subtype:     s.SubtypeCode,
			Unit:        s.Unit,
			Consumption: CountAt(s.InitialValue, &act, s.AtTo, m.To) - CountAt(s.InitialValue, &act, s.AtFrom, m.From),
			Reasons:     []BillReason{},
		}
		if s.Price == nil {
			l.Reasons = append(l.Reasons, ReasonNoTariff)
		} else {
			price := *s.Price
			// Round is half away from zero: half-up for what is not negative.
			amount := decimal.New(int64(l.Consumption), -valueFracDigits).Mul(price).Round(moneyPlaces)
			l.Price, l.Amount = &price, &amount
			b.Total = b.Total.Add(amount)
		}
		if s.NoData {
			l.Reasons = append(l.Reasons, ReasonNoData)
		}
		if s.Decrease {
			l.Reasons = append(l.Reasons, ReasonDecrease)
		}
		b.NeedsReview = b.NeedsReview || len(l.Reasons) > 0
		b.Lines = append(b.Lines, l)
	}
	return b
}

// FormatMoney shows an amount with exactly two fraction digits: "1335.60".
func FormatMoney(d decimal.Decimal) string { return d.StringFixed(moneyPlaces) }
