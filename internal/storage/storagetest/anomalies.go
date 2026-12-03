package storagetest

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

// send ingests one item of serial with a state and readings.
func (w deviceWorld) send(t *testing.T, batchID string, it domain.ItemRequest) {
	t.Helper()
	ingest(t, w.Readings, w.gw, batchID, it)
}

func codesOf(as []domain.Anomaly) []string {
	out := []string{}
	for _, a := range as {
		out = append(out, fmt.Sprintf("%s:%s:%s", a.Serial, a.Code, a.Status))
	}
	return out
}

// AnomalyRepository checks a storage.AnomalyRepository and the state of
// devices. newStores must return empty repositories over one storage,
// Anomalies included.
func AnomalyRepository(t *testing.T, newStores func(t *testing.T) DeviceStores) {
	t.Run("list: owners, filters, order", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		a := w.approved(t, "A", "alice", "0")
		b := w.approved(t, "B", "bob", "0")
		w.send(t, "a1", withState(dev("A", in(1, "100"), in(2, "90")), domain.DeviceState{BatteryPct: ip(5)})) // decrease at 2h, low_battery at 2h
		w.send(t, "b1", withState(dev("B", in(1, "1")), domain.DeviceState{ErrorCodes: cp("E1")}))             // device_error at 1h
		w.send(t, "b2", withState(dev("B", in(3, "2")), domain.DeviceState{ErrorCodes: cp()}))                 // resolved

		list := func(f storage.AnomalyFilter) []string {
			t.Helper()
			got, err := w.Anomalies.List(t.Context(), f)
			if err != nil || got == nil {
				t.Fatalf("List(%+v) = %v, %v", f, got, err)
			}
			return codesOf(got)
		}
		all := list(storage.AnomalyFilter{})
		// Latest started first; A's two started together, the later ID first.
		want := []string{"A:low_battery:open", "A:decrease:open", "B:device_error:resolved"}
		if !slices.Equal(all, want) {
			t.Errorf("all = %v, want %v", all, want)
		}
		for _, tt := range []struct {
			name string
			f    storage.AnomalyFilter
			want []string
		}{
			{"alice", storage.AnomalyFilter{OwnerID: &w.alice.ID}, want[:2]},
			{"bob, open", storage.AnomalyFilter{OwnerID: &w.bob.ID, Status: domain.AnomalyOpen}, []string{}},
			{"resolved", storage.AnomalyFilter{Status: domain.AnomalyResolved}, want[2:]},
			{"device B", storage.AnomalyFilter{DeviceID: &b.ID}, want[2:]},
			{"alice asks for B", storage.AnomalyFilter{OwnerID: &w.alice.ID, DeviceID: &b.ID}, []string{}},
			{"root owns nothing", storage.AnomalyFilter{OwnerID: &w.root.ID}, []string{}},
		} {
			if got := list(tt.f); !slices.Equal(got, tt.want) {
				t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
			}
		}
		got, _ := w.Anomalies.List(t.Context(), storage.AnomalyFilter{DeviceID: &a.ID, Status: domain.AnomalyOpen})
		for _, an := range got {
			if an.DeviceID != a.ID || !an.StartedAt.Equal(hr(2)) || an.ResolvedAt != nil || an.Details == nil {
				t.Errorf("anomaly %+v", an)
			}
		}
	})

	t.Run("readings measured before approval are not compared with the initial value", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		w.approved(t, "A", "alice", "100") // approved now; the readings are two days old
		w.send(t, "a1", dev("A", in(1, "95"), in(2, "90"), in(3, "96")))
		var flags []bool
		for _, r := range w.Fixture.StoredReadings(t, "A") {
			flags = append(flags, r.IsDecrease)
		}
		if want := []bool{false, true, false}; !slices.Equal(flags, want) {
			t.Errorf("decrease flags %v, want %v: 95 is not below anything earlier, 90 rolls back from 95", flags, want)
		}
		all, _ := w.Anomalies.List(t.Context(), storage.AnomalyFilter{})
		if got := codesOf(all); !slices.Equal(got, []string{"A:decrease:open"}) {
			t.Errorf("anomalies %v, want only the roll-back 95 -> 90", got)
		}
	})
	t.Run("resolve: once, again, unknown; the rule opens a new one", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		w.approved(t, "A", "alice", "0")
		w.send(t, "a1", dev("A", in(0, "100"), in(1, "90")))
		open, _ := w.Anomalies.List(t.Context(), storage.AnomalyFilter{})
		if len(open) != 1 {
			t.Fatalf("anomalies %v", codesOf(open))
		}
		before := time.Now()
		got, err := w.Anomalies.Resolve(t.Context(), open[0].ID)
		if err != nil || got.Status != domain.AnomalyResolved || got.ResolvedAt == nil || got.Serial != "A" ||
			got.ResolvedAt.Sub(before) < -time.Second || got.ResolvedAt.Sub(before) > time.Minute {
			t.Fatalf("Resolve = %+v, %v", got, err)
		}
		again, err := w.Anomalies.Resolve(t.Context(), open[0].ID)
		if err != nil || again.Status != domain.AnomalyResolved || !again.ResolvedAt.Equal(*got.ResolvedAt) {
			t.Errorf("resolve again = %+v, %v; want unchanged", again, err)
		}
		if _, err := w.Anomalies.Resolve(t.Context(), open[0].ID+100); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("unknown: err = %v, want ErrNotFound", err)
		}
		w.send(t, "a2", dev("A", in(2, "80")))
		all, _ := w.Anomalies.List(t.Context(), storage.AnomalyFilter{})
		if got := codesOf(all); !slices.Equal(got, []string{"A:decrease:open", "A:decrease:resolved"}) {
			t.Errorf("after a new roll-back: %v", got)
		}
	})

	t.Run("no_data: by the last reading or activation, active only, once", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		a := w.approved(t, "A", "alice", "0")
		w.send(t, "a1", dev("A", in(1, "1"), in(3, "2")))
		c := w.approved(t, "C", "alice", "0") // no readings: activated just now
		bl := w.approved(t, "BL", "bob", "0")
		if _, err := w.Devices.SetStatus(t.Context(), bl.ID, domain.DeviceActive, domain.DeviceBlocked); err != nil {
			t.Fatal(err)
		}
		w.pending(t, "P")

		n, err := w.Anomalies.OpenNoData(t.Context(), hr(3)) // A's last reading is not before 3h
		if err != nil || n != 0 {
			t.Errorf("cutoff at the last reading: %d, %v; want 0", n, err)
		}
		n, err = w.Anomalies.OpenNoData(t.Context(), hr(3).Add(time.Microsecond))
		if err != nil || n != 1 {
			t.Fatalf("cutoff after A's last reading: %d, %v; want 1", n, err)
		}
		got, _ := w.Anomalies.List(t.Context(), storage.AnomalyFilter{DeviceID: &a.ID})
		want := map[string]any{"last_reading_at": hr(3).UTC().Format(domain.DetailsTime)}
		if len(got) != 1 || got[0].Code != domain.AnomalyNoData || !got[0].StartedAt.Equal(hr(3)) || !reflect.DeepEqual(got[0].Details, want) {
			t.Errorf("no_data of A = %+v; want started at the last reading, details %v", got, want)
		}

		future := time.Now().Add(time.Hour) // past C's activation too
		n, err = w.Anomalies.OpenNoData(t.Context(), future)
		if err != nil || n != 1 {
			t.Fatalf("cutoff after C's activation: %d, %v; want 1 (A already has one)", n, err)
		}
		got, _ = w.Anomalies.List(t.Context(), storage.AnomalyFilter{DeviceID: &c.ID})
		if len(got) != 1 || !got[0].StartedAt.Equal(*c.ActivatedAt) {
			t.Errorf("no_data of C = %+v; want started at activation %v", got, c.ActivatedAt)
		}
		all, _ := w.Anomalies.List(t.Context(), storage.AnomalyFilter{})
		if len(all) != 2 {
			t.Errorf("anomalies %v; the blocked and the pending device get none", codesOf(all))
		}
	})

	t.Run("old batches are deleted; their batch_id is new again", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		w.approved(t, "A", "alice", "0")
		w.send(t, "x1", dev("A", in(1, "1")))
		if n, err := w.Anomalies.DeleteBatchesBefore(t.Context(), time.Now().Add(-time.Hour)); err != nil || n != 0 {
			t.Errorf("nothing older than an hour: %d, %v", n, err)
		}
		n, err := w.Anomalies.DeleteBatchesBefore(t.Context(), time.Now().Add(time.Minute))
		if err != nil || n != 2 { // create-A and x1
			t.Fatalf("delete all: %d, %v; want 2", n, err)
		}
		b, rej := checked(t, "x1", dev("A", in(2, "2")))
		if _, replayed, err := w.Readings.IngestBatch(t.Context(), w.gw, b, rej); err != nil || replayed {
			t.Errorf("x1 after cleanup: replayed=%v, %v; want processed anew", replayed, err)
		}
	})

	t.Run("devices carry their last state", func(t *testing.T) {
		w := newDeviceWorld(t, newStores)
		a := w.approved(t, "A", "alice", "0")
		p := w.pending(t, "P")
		w.send(t, "s1", withState(dev("A", in(1, "1")), domain.DeviceState{BatteryPct: ip(55), RSSI: ip(-101)}))
		d, err := w.Devices.ByID(t.Context(), a.ID, nil)
		if err != nil || d.State == nil || *d.State.BatteryPct != 55 || *d.State.RSSI != -101 ||
			d.State.ErrorCodes == nil || len(*d.State.ErrorCodes) != 0 || !d.State.ReportedAt.Equal(hr(1)) || d.State.UpdatedAt.IsZero() {
			t.Errorf("device A = %+v (state %+v), %v", d, d.State, err)
		}
		list, _ := w.Devices.List(t.Context(), storage.DeviceFilter{})
		for _, x := range list {
			if (x.ID == p) != (x.State == nil) {
				t.Errorf("device %s state %+v: only P has none", x.Serial, x.State)
			}
		}
	})
}

// overviewCounts checks the device-state part of the overview.
func overviewCounts(t *testing.T, newStores func(t *testing.T) OverviewStores) {
	t.Run("low battery, errors, open anomalies", func(t *testing.T) {
		s := newStores(t)
		gw := s.Fixture.NewGateway(t)
		activate(t, s.Readings, s.Fixture, gw, "LOW", "100")
		activate(t, s.Readings, s.Fixture, gw, "ERR", "0")
		activate(t, s.Readings, s.Fixture, gw, "OK", "0")
		ingest(t, s.Readings, gw, "b1",
			withState(dev("LOW", in(1, "50")), domain.DeviceState{BatteryPct: ip(9)}), // + decrease
			withState(dev("ERR", in(1, "1")), domain.DeviceState{ErrorCodes: cp("E1")}),
			withState(dev("OK", in(1, "1")), domain.DeviceState{BatteryPct: ip(90), ErrorCodes: cp()}),
			withState(dev("PEND", in(1, "1")), domain.DeviceState{BatteryPct: ip(1), ErrorCodes: cp("E9")}), // pending: not counted
		)
		o, err := s.Overview.Overview(t.Context(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		want := map[domain.AnomalyCode]int{domain.AnomalyDecrease: 1, domain.AnomalyLowBattery: 1, domain.AnomalyDeviceError: 1}
		if o.LowBattery != 1 || o.WithErrors != 1 || !reflect.DeepEqual(o.OpenAnomalies, want) {
			t.Errorf("low %d, errors %d, open %v; want 1, 1, %v", o.LowBattery, o.WithErrors, o.OpenAnomalies, want)
		}
	})
}
