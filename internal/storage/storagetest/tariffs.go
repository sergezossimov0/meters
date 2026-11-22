package storagetest

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

func day(s string) time.Time {
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return d
}

func tariff(subtype, price, validFrom string) domain.Tariff {
	return domain.Tariff{SubtypeCode: subtype, Price: decimal.RequireFromString(price), ValidFrom: day(validFrom)}
}

func mustTariff(t *testing.T, repo storage.TariffRepository, subtype, price, validFrom string) domain.Tariff {
	t.Helper()
	got, err := repo.Create(t.Context(), tariff(subtype, price, validFrom))
	if err != nil {
		t.Fatalf("Create tariff %s %s: %v", subtype, validFrom, err)
	}
	return got
}

func tariffKeys(ts []domain.Tariff) []string {
	out := []string{}
	for _, t := range ts {
		out = append(out, fmt.Sprintf("%s:%s:%s", t.SubtypeCode, t.ValidFrom.Format("2006-01-02"), domain.FormatPrice(t.Price)))
	}
	return out
}

// TariffRepository checks a storage.TariffRepository. newStores must return
// empty repositories over one storage, Tariffs included.
func TariffRepository(t *testing.T, newStores func(t *testing.T) DeviceStores) {
	t.Run("create returns the tariff", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		got := mustTariff(t, w.Tariffs, "test_water", "12.3456", "2026-10-01")
		if got.ID <= 0 || got.SubtypeCode != "test_water" || got.Unit != "m3" ||
			!got.Price.Equal(decimal.RequireFromString("12.3456")) || !got.ValidFrom.Equal(day("2026-10-01")) {
			t.Errorf("Create = %+v", got)
		}
	})

	t.Run("list: order, filter, exact prices", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		if list, err := w.Tariffs.List(t.Context(), ""); err != nil || list == nil || len(list) != 0 {
			t.Fatalf("empty List = %#v, %v; want empty non-nil", list, err)
		}
		mustSubtype(t, w.MeterTypes, "testtype", "test_gas", "Test gas", "m3")
		mustTariff(t, w.Tariffs, "test_water", "120.5", "2026-03-01")
		mustTariff(t, w.Tariffs, "test_gas", "0", "2026-05-01")
		mustTariff(t, w.Tariffs, "test_water", "100", "2026-01-01")

		all, err := w.Tariffs.List(t.Context(), "")
		want := []string{"test_gas:2026-05-01:0.00", "test_water:2026-01-01:100.00", "test_water:2026-03-01:120.50"}
		if err != nil || !slices.Equal(tariffKeys(all), want) {
			t.Errorf("List = %v, %v; want %v", tariffKeys(all), err, want)
		}
		for _, tr := range all {
			if tr.ID <= 0 || tr.Unit != "m3" {
				t.Errorf("listed tariff %+v", tr)
			}
		}
		water, err := w.Tariffs.List(t.Context(), "test_water")
		if err != nil || !slices.Equal(tariffKeys(water), want[1:]) {
			t.Errorf("List(test_water) = %v, %v", tariffKeys(water), err)
		}
		none, err := w.Tariffs.List(t.Context(), "nope")
		if err != nil || none == nil || len(none) != 0 {
			t.Errorf("List(nope) = %#v, %v; want empty non-nil", none, err)
		}
	})

	t.Run("one tariff per subtype and date", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		mustSubtype(t, w.MeterTypes, "testtype", "test_gas", "Test gas", "m3")
		mustTariff(t, w.Tariffs, "test_water", "100", "2026-01-01")
		if _, err := w.Tariffs.Create(t.Context(), tariff("test_water", "200", "2026-01-01")); !errors.Is(err, domain.ErrConflict) {
			t.Errorf("same date: error = %v, want ErrConflict", err)
		}
		mustTariff(t, w.Tariffs, "test_gas", "100", "2026-01-01") // another subtype: fine
		list, _ := w.Tariffs.List(t.Context(), "test_water")
		if !slices.Equal(tariffKeys(list), []string{"test_water:2026-01-01:100.00"}) {
			t.Errorf("first tariff was overwritten: %v", tariffKeys(list))
		}
	})

	t.Run("unknown subtype", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		_, err := w.Tariffs.Create(t.Context(), tariff("nope", "1", "2026-01-01"))
		if !errors.Is(err, domain.ErrBadReference) {
			t.Errorf("error = %v, want ErrBadReference", err)
		}
	})
}

// sources reads the bill sources and indexes them by serial.
func (w deviceWorld) sources(t *testing.T, owner *int64, from, to time.Time, firstDay string) map[string]domain.BillSource {
	t.Helper()
	list, err := w.Billing.MonthSources(t.Context(), owner, from, to, day(firstDay))
	if err != nil {
		t.Fatalf("MonthSources: %v", err)
	}
	if list == nil {
		t.Fatal("MonthSources returned nil, want a non-nil slice")
	}
	out := map[string]domain.BillSource{}
	for i, s := range list {
		if i > 0 && list[i-1].DeviceID >= s.DeviceID {
			t.Errorf("sources not ordered by device ID: %d after %d", s.DeviceID, list[i-1].DeviceID)
		}
		out[s.Serial] = s
	}
	return out
}

func valueOr(v *domain.Value) string {
	if v == nil {
		return "nil"
	}
	return v.String()
}

func priceOr(p *decimal.Decimal) string {
	if p == nil {
		return "nil"
	}
	return domain.FormatPrice(*p)
}

// BillingRepository checks a storage.BillingRepository. newStores must
// return empty repositories over one storage, Tariffs and Billing included.
func BillingRepository(t *testing.T, newStores func(t *testing.T) DeviceStores) {
	far := time.Now().Add(time.Hour) // after every approval in the test

	t.Run("devices, counts and their boundaries", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		a := w.approved(t, "A", "alice", "100")
		w.approved(t, "B", "bob", "0")
		w.pending(t, "C")
		w.send(t, "a1", dev("A", in(1, "101"), in(5, "105"), in(6, "103"))) // 103 is a decrease

		got := w.sources(t, nil, hr(5), far, "2026-10-01")
		if len(got) != 2 {
			t.Fatalf("sources %v, want A and B (C is pending)", got)
		}
		sa := got["A"]
		if sa.DeviceID != a.ID || sa.OwnerLogin != "alice" || sa.SubtypeCode != "test_water" || sa.Unit != "m3" ||
			sa.InitialValue != 100_000 || !sa.ActivatedAt.Equal(*a.ActivatedAt) {
			t.Errorf("A = %+v", sa)
		}
		// Strictly before hr(5): the reading at hr(5) belongs to the period.
		// Before far: 105, the decrease 103 does not count.
		if valueOr(sa.AtFrom) != "101.000" || valueOr(sa.AtTo) != "105.000" {
			t.Errorf("A counts %s, %s; want 101.000, 105.000", valueOr(sa.AtFrom), valueOr(sa.AtTo))
		}
		if sb := got["B"]; sb.AtFrom != nil || sb.AtTo != nil || sb.OwnerLogin != "bob" {
			t.Errorf("B without readings = %+v", sb)
		}
		if s := w.sources(t, nil, hr(0), hr(1), "2026-10-01"); len(s) != 0 {
			t.Errorf("a period before the approval: %v, want none", s)
		}
		if s := w.sources(t, &w.bob.ID, hr(5), far, "2026-10-01"); len(s) != 1 || s["B"].DeviceID == 0 {
			t.Errorf("bob's sources = %v, want only B", s)
		}
	})

	t.Run("tariff on the first day", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		mustSubtype(t, w.MeterTypes, "testtype", "test_gas", "Test gas", "m3")
		w.approved(t, "A", "alice", "0")
		mustTariff(t, w.Tariffs, "test_water", "100", "2026-01-01")
		mustTariff(t, w.Tariffs, "test_water", "120.5", "2026-03-01")
		mustTariff(t, w.Tariffs, "test_gas", "999", "2025-01-01") // another subtype
		for firstDay, want := range map[string]string{
			"2025-12-01": "nil",
			"2026-01-01": "100.00",
			"2026-02-01": "100.00",
			"2026-03-01": "120.50",
			"2027-01-01": "120.50",
		} {
			if got := priceOr(w.sources(t, nil, hr(0), far, firstDay)["A"].Price); got != want {
				t.Errorf("price on %s = %s, want %s", firstDay, got, want)
			}
		}
	})

	t.Run("anomalies overlapping the period", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		w.approved(t, "A", "alice", "100")
		w.approved(t, "B", "bob", "0")
		w.send(t, "a1", withState(dev("A", in(5, "105"), in(6, "103")), domain.DeviceState{BatteryPct: ip(5)})) // decrease at hr(6), low_battery
		w.Fixture.OpenAnomaly(t, "B", domain.AnomalyNoData, hr(3))

		flags := func(from, to time.Time) string {
			s := w.sources(t, nil, from, to, "2026-10-01")
			return fmt.Sprintf("A:%v/%v B:%v/%v", s["A"].NoData, s["A"].Decrease, s["B"].NoData, s["B"].Decrease)
		}
		if got := flags(hr(7), far); got != "A:false/true B:true/false" {
			t.Errorf("open anomalies started before the period: %s", got)
		}
		later := time.Now().Add(2 * time.Hour)
		if got := flags(far, later); got != "A:false/true B:true/false" {
			t.Errorf("still open after the period start: %s", got)
		}

		open, err := w.Anomalies.List(t.Context(), storage.AnomalyFilter{Status: domain.AnomalyOpen})
		if err != nil {
			t.Fatal(err)
		}
		for _, an := range open {
			if _, err := w.Anomalies.Resolve(t.Context(), an.ID); err != nil {
				t.Fatal(err)
			}
		}
		if got := flags(hr(7), far); got != "A:false/true B:true/false" {
			t.Errorf("resolved within the period still count: %s", got)
		}
		if got := flags(far, later); got != "A:false/false B:false/false" {
			t.Errorf("resolved before the period: %s", got)
		}
	})

	t.Run("an anomaly starting at the period end does not count", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		w.approved(t, "A", "alice", "0")
		// The device is approved now, so the period has to reach past now.
		w.Fixture.OpenAnomaly(t, "A", domain.AnomalyNoData, far)
		if s := w.sources(t, nil, hr(0), far, "2026-10-01")["A"]; s.NoData {
			t.Errorf("no_data started exactly at the end counts: %+v", s)
		}
		if s := w.sources(t, nil, hr(0), far.Add(time.Second), "2026-10-01")["A"]; !s.NoData {
			t.Errorf("no_data started inside the period is not seen: %+v", s)
		}
	})
}
