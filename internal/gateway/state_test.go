package gateway

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
)

// readingsOf polls the fleet for span and returns the readings of the
// device with the given profile.
func readingsOf(t *testing.T, f *Fleet, p Profile, span time.Duration) []Reading {
	t.Helper()
	var serial string
	for _, d := range f.devices {
		if d.profile == p {
			serial = d.Serial
		}
	}
	if serial == "" {
		t.Fatalf("no %s device", p)
	}
	return byDevice(f.Poll(t0.Add(span)))[serial]
}

// Every reading carries a full, valid state.
func TestFleet_StateIsValid(t *testing.T) {
	f := NewFleet(testGatewayKey, 6, t0, nil)
	for _, r := range f.Poll(t0.Add(20 * day)) {
		s := r.State
		if s == nil || s.BatteryPct == nil || s.RSSI == nil || s.ErrorCodes == nil {
			t.Fatalf("%s at %v: incomplete state %+v", r.Serial, r.MeasuredAt, s)
		}
		if *s.BatteryPct < domain.BatteryMin || *s.BatteryPct > domain.BatteryMax ||
			*s.RSSI < rssiMin || *s.RSSI > rssiMin+rssiSpan-1 || *s.RSSI > domain.RSSIMax {
			t.Fatalf("%s at %v: state out of range: battery %d, rssi %d", r.Serial, r.MeasuredAt, *s.BatteryPct, *s.RSSI)
		}
	}
}

// A normal battery loses 0.01 % per hour and never goes up.
func TestFleet_NormalBattery(t *testing.T) {
	f := NewFleet(testGatewayKey, 6, t0, nil)
	rs := readingsOf(t, f, ProfileNormal, 30*day)
	first, last := *rs[0].State.BatteryPct, *rs[len(rs)-1].State.BatteryPct
	if first < 70 || first > 100 || first-last < 6 || first-last > 8 { // 720 h × 0.01 %
		t.Errorf("normal battery %d %% → %d %% over 30 days", first, last)
	}
	for i := 1; i < len(rs); i++ {
		if *rs[i].State.BatteryPct > *rs[i-1].State.BatteryPct {
			t.Fatalf("normal battery went up at %v", rs[i].MeasuredAt)
		}
	}
}

// The drain battery loses 1 % per hour, falls below 15 % and is replaced at
// 5 %: low_battery opens and closes on the server.
func TestFleet_DrainBattery(t *testing.T) {
	f := NewFleet(testGatewayKey, 6, t0, nil)
	rs := readingsOf(t, f, ProfileDrain, 10*day)
	var pct []int
	for _, r := range rs {
		pct = append(pct, *r.State.BatteryPct)
	}
	if pct[0] != 99 || pct[1] != 98 {
		t.Errorf("drain starts %v, want 99, 98, …", pct[:2])
	}
	low, replaced := 0, 0
	for i := 1; i < len(pct); i++ {
		switch {
		case pct[i] < domain.LowBatteryOpen:
			low++
		case pct[i] == 100 && pct[i-1] < 10:
			replaced++
		case pct[i] != pct[i-1]-1:
			t.Fatalf("hour %d: %d %% after %d %%", i, pct[i], pct[i-1])
		}
		if pct[i] < 6 {
			t.Fatalf("hour %d: %d %%, the battery is replaced at 5 %%", i, pct[i])
		}
	}
	if replaced < 2 || low < 2*8 {
		t.Errorf("in 10 days: %d replacements, %d hours below 15 %%; want ≥ 2 and ≥ 16", replaced, low)
	}
}

// The faulty device reports E07 on every third model day, [] otherwise;
// the others never report errors.
func TestFleet_FaultyDevice(t *testing.T) {
	f := NewFleet(testGatewayKey, 6, t0, nil)
	byDev := byDevice(f.Poll(t0.Add(9 * day)))
	for _, d := range f.devices {
		for _, r := range byDev[d.Serial] {
			faultyDay := int(r.MeasuredAt.Sub(d.Since)/(24*time.Hour))%3 == 2
			want := []string{}
			if d.profile == ProfileFaulty && faultyDay {
				want = []string{"E07"}
			}
			if !slices.Equal(*r.State.ErrorCodes, want) {
				t.Fatalf("%s (%s) at %v: codes %v, want %v", d.Serial, d.profile, r.MeasuredAt, *r.State.ErrorCodes, want)
			}
		}
	}
}

// The charge survives a restart; a state saved before it was modelled
// starts afresh instead of at 0 %.
func TestFleet_ChargeRestore(t *testing.T) {
	f := NewFleet(testGatewayKey, 6, t0, nil)
	f.Poll(t0.Add(2 * day))
	saved := f.States()
	restored := NewFleet(testGatewayKey, 6, t0, saved)
	if !slices.Equal(restored.States(), saved) {
		t.Errorf("charge lost on restore")
	}

	var old []DeviceState // as written before L6: no charge
	if err := json.Unmarshal([]byte(`[{"serial":"`+saved[0].Serial+`","value":"1.000","since":"2026-10-01T00:00:00Z"}]`), &old); err != nil {
		t.Fatal(err)
	}
	g := NewFleet(testGatewayKey, 6, t0, old)
	if g.devices[0].Charge < 70*100 {
		t.Errorf("an old saved device got charge %d", g.devices[0].Charge)
	}
}

// A batch item carries the state of its latest reading; readings from an
// old buffer file without a state leave the item without one.
func TestBuffer_ItemState(t *testing.T) {
	st := func(pct int) *domain.DeviceState { return &domain.DeviceState{BatteryPct: &pct} }
	buf := NewBuffer([]Reading{
		{Serial: "A", Model: "M", MeasuredAt: t0, Value: 1, State: st(50)},
		{Serial: "A", Model: "M", MeasuredAt: t0.Add(time.Hour), Value: 2, State: st(49)},
		{Serial: "B", Model: "M", MeasuredAt: t0, Value: 1}, // old file
	})
	b, ok := buf.Take(10)
	if !ok || len(b.Request.Items) != 2 {
		t.Fatalf("batch %+v", b)
	}
	if s := b.Request.Items[0].DeviceStatus; s == nil || *s.BatteryPct != 49 {
		t.Errorf("item A state %+v, want the latest reading's 49 %%", s)
	}
	if s := b.Request.Items[1].DeviceStatus; s != nil {
		t.Errorf("item B state %+v, want none", s)
	}
}
