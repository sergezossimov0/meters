package service

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage/memory"
)

func TestTariffs(t *testing.T) {
	w := newDevicesWorld(t, time.UTC)
	ctx := t.Context()
	s := NewTariffs(memory.NewTariffs(w.types))

	got, err := s.Create(ctx, "cold_water", "180.5", "2026-01-01")
	if err != nil || got.ID <= 0 || got.Unit != "m3" || domain.FormatPrice(got.Price) != "180.50" ||
		!got.ValidFrom.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("Create = %+v, %v", got, err)
	}
	for _, bad := range [][3]string{
		{"", "1", "2026-01-01"}, {"Cold", "1", "2026-01-01"},
		{"cold_water", "-1", "2026-01-01"}, {"cold_water", "1.23456", "2026-01-01"}, {"cold_water", "", "2026-01-01"},
		{"cold_water", "1", "2026-13-01"}, {"cold_water", "1", "01.01.2026"}, {"cold_water", "1", ""},
	} {
		if _, err := s.Create(ctx, bad[0], bad[1], bad[2]); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("Create(%q, %q, %q): err = %v, want ErrInvalid", bad[0], bad[1], bad[2], err)
		}
	}
	if _, err := s.Create(ctx, "hot_water", "1", "2026-01-01"); !errors.Is(err, domain.ErrBadReference) {
		t.Errorf("unknown subtype: err = %v, want ErrBadReference", err)
	}
	if _, err := s.Create(ctx, "cold_water", "200", "2026-01-01"); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("same date: err = %v, want ErrConflict", err)
	}
	if list, err := s.List(ctx, "cold_water"); err != nil || len(list) != 1 {
		t.Errorf("List(cold_water) = %v, %v", list, err)
	}
	if list, err := s.List(ctx, "nope"); err != nil || list == nil || len(list) != 0 {
		t.Errorf("List(nope) = %#v, %v; want empty", list, err)
	}
}

func serials(b domain.Bill) []string {
	out := []string{}
	for _, l := range b.Lines {
		out = append(out, l.Serial)
	}
	return out
}

func TestBills(t *testing.T) {
	almaty, err := time.LoadLocation("Asia/Almaty")
	if err != nil {
		t.Fatal(err)
	}
	w := newDevicesWorld(t, almaty)
	ctx := t.Context()
	if _, err := w.types.CreateSubtype(ctx, "water", domain.MeterSubtype{Code: "hot_water", Name: "Горячая", Unit: "m3"}); err != nil {
		t.Fatal(err)
	}
	tariffRepo := memory.NewTariffs(w.types)
	if _, err := NewTariffs(tariffRepo).Create(ctx, "cold_water", "180", "2026-01-01"); err != nil {
		t.Fatal(err)
	}
	bills := NewBills(memory.NewBilling(w.readings, tariffRepo), w.users, almaty)

	// The current month in Almaty; readings inside it and in the past.
	now := time.Now().In(almaty)
	m, err := domain.ParseMonth(now.Format("2006-01"), almaty)
	if err != nil {
		t.Fatal(err)
	}
	inMonth := func(frac int) time.Time { return m.From.Add(now.Sub(m.From) * time.Duration(frac) / 4) }

	a := w.pending(t, "A")
	w.approve(t, a, "alice", "100")
	w.send(t, "a1", "A", at(inMonth(1), "101.5"), at(inMonth(2), "103.25"))
	w.approve(t, w.pending(t, "B"), "bob", "0") // no readings
	c := w.pending(t, "C")
	if _, err := w.s.Approve(ctx, c, "hot_water", "alice", "ул. Абая 1", "0"); err != nil {
		t.Fatal(err)
	}
	w.send(t, "c1", "C", at(inMonth(3), "2"))
	w.pending(t, "D") // pending: never billed

	all, err := bills.Month(ctx, m.Name, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(serials(all), []string{"A", "B", "C"}) || domain.FormatMoney(all.Total) != "585.00" || !all.NeedsReview {
		t.Fatalf("admin bill: %v, total %s, needs_review %v", serials(all), domain.FormatMoney(all.Total), all.NeedsReview)
	}
	la, lc := all.Lines[0], all.Lines[2]
	if la.Consumption.String() != "3.250" || la.Amount == nil || domain.FormatMoney(*la.Amount) != "585.00" || len(la.Reasons) != 0 {
		t.Errorf("line A = %+v", la)
	}
	if lc.Price != nil || !slices.Equal(lc.Reasons, []domain.BillReason{domain.ReasonNoTariff}) {
		t.Errorf("line C = %+v, want no tariff", lc)
	}

	// The bill uses the same consumption as GET …/consumption for the month.
	for _, l := range all.Lines {
		rep, err := w.s.Consumption(ctx, l.DeviceID, nil, m.From.Format("2006-01-02"), m.To.Format("2006-01-02"), "month")
		if err != nil || len(rep.Periods) != 1 || rep.Periods[0].Consumption != l.Consumption {
			t.Errorf("%s: consumption report %+v, %v; bill line %v", l.Serial, rep, err, l.Consumption)
		}
	}

	for _, tt := range []struct {
		name       string
		owner      *int64
		ownerLogin string
		want       []string
		review     bool
	}{
		{"alice", &w.alice, "", []string{"A", "C"}, true},
		{"alice cannot look at bob", &w.alice, "bob", []string{"A", "C"}, true},
		{"bob", &w.bob, "", []string{"B"}, false},
		{"admin, owner bob", nil, "bob", []string{"B"}, false},
		{"admin, owner Alice", nil, "Alice", []string{"A", "C"}, true},
		{"admin, unknown owner", nil, "nobody", []string{}, false},
	} {
		b, err := bills.Month(ctx, m.Name, tt.owner, tt.ownerLogin)
		if err != nil || !slices.Equal(serials(b), tt.want) || b.NeedsReview != tt.review || b.Month != m.Name {
			t.Errorf("%s: %v, needs_review %v, %v; want %v, %v", tt.name, serials(b), b.NeedsReview, err, tt.want, tt.review)
		}
	}

	if b, err := bills.Month(ctx, "2000-01", nil, ""); err != nil || len(b.Lines) != 0 {
		t.Errorf("a month before every approval: %v, %v", serials(b), err)
	}
	for _, bad := range []struct{ month, owner string }{{"2026-13", ""}, {"2026-1", ""}, {"", ""}, {m.Name, "x!"}} {
		if _, err := bills.Month(ctx, bad.month, nil, bad.owner); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("Month(%q, owner %q): err = %v, want ErrInvalid", bad.month, bad.owner, err)
		}
	}
}
