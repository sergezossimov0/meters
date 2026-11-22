package domain

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestParsePrice(t *testing.T) {
	ok := map[string]string{
		"0":               "0.00",
		"180":             "180.00",
		"180.5":           "180.50",
		"180.00":          "180.00",
		"12.3456":         "12.3456",
		"0.0001":          "0.0001",
		"9999999999":      "9999999999.00",
		"0012.3400":       "12.34",
		"9999999999.9999": "9999999999.9999",
	}
	for in, want := range ok {
		p, err := ParsePrice(in)
		if err != nil {
			t.Errorf("ParsePrice(%q): %v", in, err)
			continue
		}
		if got := FormatPrice(p); got != want {
			t.Errorf("FormatPrice(ParsePrice(%q)) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"", "-1", "+1", "1e3", "1.", ".5", "1.23456", "12345678901", " 1", "1,5", "1.2.3", "NaN"} {
		if _, err := ParsePrice(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParsePrice(%q): err = %v, want ErrInvalid", in, err)
		}
	}
}

func TestParseDay(t *testing.T) {
	d, err := ParseDay("valid_from", "2026-10-01")
	if err != nil || !d.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("ParseDay = %v, %v", d, err)
	}
	for _, in := range []string{"2026-10", "2026-02-30", "01.10.2026", ""} {
		if _, err := ParseDay("valid_from", in); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseDay(%q): err = %v, want ErrInvalid", in, err)
		}
	}
}

func TestParseMonth(t *testing.T) {
	almaty := mustLoad(t, "Asia/Almaty")
	m, err := ParseMonth("2026-10", almaty)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "2026-10" ||
		!m.From.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, almaty)) ||
		!m.To.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, almaty)) ||
		!m.FirstDay.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("ParseMonth(2026-10) = %+v", m)
	}
	if m, _ := ParseMonth("2026-12", almaty); !m.To.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, almaty)) {
		t.Errorf("December ends at %v, want 2027-01-01", m.To)
	}
	// A month with a daylight saving shift is still from the 1st to the 1st.
	berlin := mustLoad(t, "Europe/Berlin")
	if m, _ := ParseMonth("2026-10", berlin); m.From.Day() != 1 || m.To.Day() != 1 || m.To.Hour() != 0 {
		t.Errorf("Berlin October = [%v, %v)", m.From, m.To)
	}
	for _, in := range []string{"", "2026-13", "2026-00", "2026-1", "26-10", "2026/10", "2026-10-01", "２０２６-10", "+026-10"} {
		if _, err := ParseMonth(in, almaty); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseMonth(%q): err = %v, want ErrInvalid", in, err)
		}
	}
}

func TestBuildBill(t *testing.T) {
	almaty := mustLoad(t, "Asia/Almaty")
	m, err := ParseMonth("2026-10", almaty)
	if err != nil {
		t.Fatal(err)
	}
	v := func(x Value) *Value { return &x }
	price := func(s string) *decimal.Decimal { p := decimal.RequireFromString(s); return &p }
	before := m.From.AddDate(0, -1, 0)

	tests := []struct {
		name    string
		src     BillSource
		cons    string
		amount  string // "" — no tariff
		reasons []BillReason
	}{
		{"example of the spec", BillSource{InitialValue: 0, ActivatedAt: before, AtFrom: v(100_000), AtTo: v(107_420), Price: price("180.00")},
			"7.420", "1335.60", nil},
		{"half goes up", BillSource{ActivatedAt: before, AtFrom: v(0), AtTo: v(1), Price: price("5")},
			"0.001", "0.01", nil}, // 0.005
		{"below half goes down", BillSource{ActivatedAt: before, AtFrom: v(0), AtTo: v(1), Price: price("4.9999")},
			"0.001", "0.00", nil}, // 0.0049999
		{"no readings at all", BillSource{InitialValue: 5_000, ActivatedAt: before, Price: price("180")},
			"0.000", "0.00", nil},
		{"approved mid-month: from the initial value", BillSource{InitialValue: 5_000, ActivatedAt: m.From.AddDate(0, 0, 10), AtTo: v(6_500), Price: price("2")},
			"1.500", "3.00", nil},
		{"no tariff", BillSource{ActivatedAt: before, AtFrom: v(0), AtTo: v(2_000)},
			"2.000", "", []BillReason{ReasonNoTariff}},
		{"no_data", BillSource{ActivatedAt: before, AtFrom: v(0), AtTo: v(0), Price: price("1"), NoData: true},
			"0.000", "0.00", []BillReason{ReasonNoData}},
		{"decrease", BillSource{ActivatedAt: before, AtFrom: v(0), AtTo: v(1_000), Price: price("1"), Decrease: true},
			"1.000", "1.00", []BillReason{ReasonDecrease}},
		{"all three", BillSource{ActivatedAt: before, NoData: true, Decrease: true},
			"0.000", "", []BillReason{ReasonNoTariff, ReasonNoData, ReasonDecrease}},
	}
	for _, tt := range tests {
		b := BuildBill(m, []BillSource{tt.src})
		if len(b.Lines) != 1 {
			t.Fatalf("%s: %d lines", tt.name, len(b.Lines))
		}
		l := b.Lines[0]
		if l.Consumption.String() != tt.cons {
			t.Errorf("%s: consumption %v, want %s", tt.name, l.Consumption, tt.cons)
		}
		switch {
		case tt.amount == "" && (l.Amount != nil || l.Price != nil):
			t.Errorf("%s: price %v, amount %v, want none", tt.name, l.Price, l.Amount)
		case tt.amount != "" && (l.Amount == nil || FormatMoney(*l.Amount) != tt.amount):
			t.Errorf("%s: amount %v, want %s", tt.name, l.Amount, tt.amount)
		}
		if want := tt.reasons; !slices.Equal(l.Reasons, want) || l.Reasons == nil {
			t.Errorf("%s: reasons %v, want %v", tt.name, l.Reasons, want)
		}
		if b.NeedsReview != (len(tt.reasons) > 0) {
			t.Errorf("%s: needs_review %v", tt.name, b.NeedsReview)
		}
	}
}

func TestBuildBill_Total(t *testing.T) {
	m, err := ParseMonth("2026-10", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if b := BuildBill(m, nil); b.Lines == nil || len(b.Lines) != 0 || FormatMoney(b.Total) != "0.00" || b.NeedsReview || b.Month != "2026-10" {
		t.Errorf("empty bill = %+v", b)
	}

	v := func(x Value) *Value { return &x }
	p := decimal.RequireFromString("0.5")
	before := m.From.Add(-time.Hour)
	// Each line is 0.005 → 0.01: the total is 0.03, not round(0.015) = 0.02.
	src := []BillSource{
		{DeviceID: 1, ActivatedAt: before, AtFrom: v(0), AtTo: v(10), Price: &p},
		{DeviceID: 2, ActivatedAt: before, AtFrom: v(0), AtTo: v(10), Price: &p},
		{DeviceID: 3, ActivatedAt: before, AtFrom: v(0), AtTo: v(10), Price: &p},
		{DeviceID: 4, ActivatedAt: before, AtFrom: v(0), AtTo: v(999_999)}, // no tariff: out of the total
	}
	b := BuildBill(m, src)
	if FormatMoney(b.Total) != "0.03" || !b.NeedsReview {
		t.Errorf("total %s, needs_review %v; want 0.03, true", FormatMoney(b.Total), b.NeedsReview)
	}
	for i, l := range b.Lines {
		if l.DeviceID != src[i].DeviceID {
			t.Errorf("line %d is device %d: the order of the sources is kept", i, l.DeviceID)
		}
	}
}
