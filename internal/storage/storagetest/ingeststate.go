package storagetest

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

func ip(v int) *int { return &v }

func cp(c ...string) *[]string {
	if c == nil {
		c = []string{}
	}
	return &c
}

// withState adds a device_status to an item.
func withState(it domain.ItemRequest, s domain.DeviceState) domain.ItemRequest {
	it.DeviceStatus = &s
	return it
}

// anomaly is the part of an anomaly the tests compare.
type anomaly struct {
	code    domain.AnomalyCode
	status  domain.AnomalyStatus
	started time.Time
}

func wantAnomalies(t *testing.T, f IngestFixture, serial string, want ...anomaly) []domain.Anomaly {
	t.Helper()
	got := f.Anomalies(t, serial)
	same := len(got) == len(want)
	for i := 0; same && i < len(got); i++ {
		g := got[i]
		same = g.Code == want[i].code && g.Status == want[i].status && g.StartedAt.Equal(want[i].started) &&
			(g.Status == domain.AnomalyOpen) == (g.ResolvedAt == nil)
	}
	if !same {
		var short []string
		for _, a := range got {
			short = append(short, fmt.Sprintf("{%s %s %v resolved=%v}", a.Code, a.Status, a.StartedAt, a.ResolvedAt))
		}
		t.Errorf("anomalies of %s = %v\n want %+v", serial, short, want)
	}
	return got
}

func wantState(t *testing.T, f IngestFixture, serial string, want domain.DeviceState, at time.Time) {
	t.Helper()
	got, ok := f.State(t, serial)
	// A state never told its error codes is stored as "no errors".
	if want.ErrorCodes == nil {
		want.ErrorCodes = cp()
	}
	if !ok || !reflect.DeepEqual(got.DeviceState, want) || !got.ReportedAt.Equal(at) {
		t.Errorf("state of %s = %+v (%v), %v; want %+v at %v", serial, got.DeviceState, got.ReportedAt, ok, want, at)
	}
}

func open(c domain.AnomalyCode, at time.Time) anomaly {
	return anomaly{c, domain.AnomalyOpen, at}
}

func resolved(c domain.AnomalyCode, at time.Time) anomaly {
	return anomaly{c, domain.AnomalyResolved, at}
}

// stateAndAnomalies checks what ingest does with device_status and anomalies
// (spec п. 5, 6.1, 8.1).
func stateAndAnomalies(t *testing.T, newRepo func(t *testing.T) (storage.ReadingRepository, IngestFixture)) {
	t.Run("state of a pending device is kept, no anomalies", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		ingest(t, repo, gw, "b1", withState(dev("P", in(2, "1"), in(1, "1")),
			domain.DeviceState{BatteryPct: ip(5), RSSI: ip(-120), ErrorCodes: cp("E1")}))
		wantState(t, f, "P", domain.DeviceState{BatteryPct: ip(5), RSSI: ip(-120), ErrorCodes: cp("E1")}, hr(2))
		wantAnomalies(t, f, "P")
	})

	t.Run("status-only item: reported at the receiving time", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		before := time.Now()
		ingest(t, repo, gw, "b1", withState(dev("S"), domain.DeviceState{RSSI: ip(-90)}))
		got, ok := f.State(t, "S")
		if d := got.ReportedAt.Sub(before); !ok || d < -time.Second || d > time.Minute {
			t.Errorf("state = %+v, %v; want reported about now", got, ok)
		}
	})

	t.Run("blocked device: state kept, rules not applied", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		activate(t, repo, f, gw, "B", "0")
		f.SetDevice(t, "B", domain.DeviceBlocked, 0)
		ingest(t, repo, gw, "b1", withState(dev("B", in(1, "1")), domain.DeviceState{BatteryPct: ip(1), ErrorCodes: cp("E1")}))
		wantState(t, f, "B", domain.DeviceState{BatteryPct: ip(1), ErrorCodes: cp("E1")}, hr(1))
		wantAnomalies(t, f, "B")
	})

	t.Run("a late older state neither overwrites nor decides", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		activate(t, repo, f, gw, "A", "0")
		ingest(t, repo, gw, "b1", withState(dev("A", in(5, "5")), domain.DeviceState{BatteryPct: ip(50)}))
		ingest(t, repo, gw, "b2", withState(dev("A", in(3, "3")), domain.DeviceState{BatteryPct: ip(5)}))
		wantState(t, f, "A", domain.DeviceState{BatteryPct: ip(50)}, hr(5))
		wantAnomalies(t, f, "A")
		ingest(t, repo, gw, "b3", withState(dev("A", in(6, "6")), domain.DeviceState{BatteryPct: ip(5)}))
		wantAnomalies(t, f, "A", open(domain.AnomalyLowBattery, hr(6)))
	})

	t.Run("nil keeps, [] clears: device_error opens and closes", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		activate(t, repo, f, gw, "A", "0")
		ingest(t, repo, gw, "b1", withState(dev("A", in(1, "1")),
			domain.DeviceState{BatteryPct: ip(80), RSSI: ip(-100), ErrorCodes: cp("E1", "E2")}))
		got := wantAnomalies(t, f, "A", open(domain.AnomalyDeviceError, hr(1)))
		if len(got) == 1 && !reflect.DeepEqual(got[0].Details, map[string]any{"error_codes": []any{"E1", "E2"}}) {
			t.Errorf("details %v", got[0].Details)
		}
		ingest(t, repo, gw, "b2", withState(dev("A", in(2, "2")), domain.DeviceState{RSSI: ip(-90)}))
		wantState(t, f, "A", domain.DeviceState{BatteryPct: ip(80), RSSI: ip(-90), ErrorCodes: cp("E1", "E2")}, hr(2))
		wantAnomalies(t, f, "A", open(domain.AnomalyDeviceError, hr(1)))
		ingest(t, repo, gw, "b3", withState(dev("A", in(3, "3")), domain.DeviceState{ErrorCodes: cp()}))
		wantState(t, f, "A", domain.DeviceState{BatteryPct: ip(80), RSSI: ip(-90), ErrorCodes: cp()}, hr(3))
		wantAnomalies(t, f, "A", resolved(domain.AnomalyDeviceError, hr(1)))
	})

	t.Run("low_battery: opens below 15, holds at 17, closes at 21, opens anew", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		activate(t, repo, f, gw, "A", "0")
		for i, pct := range []int{14, 17, 21, 10} {
			ingest(t, repo, gw, fmt.Sprintf("b%d", i), withState(dev("A", in(i+1, "1")), domain.DeviceState{BatteryPct: ip(pct)}))
		}
		got := wantAnomalies(t, f, "A", resolved(domain.AnomalyLowBattery, hr(1)), open(domain.AnomalyLowBattery, hr(4)))
		if len(got) == 2 && !reflect.DeepEqual(got[0].Details, map[string]any{"battery_pct": 14.0}) {
			t.Errorf("details %v", got[0].Details)
		}
	})

	t.Run("decrease: one anomaly for a roll-back 100 -> 90 -> 91", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		activate(t, repo, f, gw, "A", "50")
		ingest(t, repo, gw, "b1", dev("A", in(1, "100")))
		wantAnomalies(t, f, "A")
		ingest(t, repo, gw, "b2", dev("A", in(2, "90")))
		ingest(t, repo, gw, "b3", dev("A", in(3, "91")))
		got := wantAnomalies(t, f, "A", open(domain.AnomalyDecrease, hr(2)))
		if len(got) == 1 && got[0].Details["value"] != "90.000" {
			t.Errorf("details %v", got[0].Details)
		}
	})

	t.Run("no_data closes on a fresh reading, not on a late old one", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		activate(t, repo, f, gw, "A", "0")
		f.OpenAnomaly(t, "A", domain.AnomalyNoData, hr(-10))
		ingest(t, repo, gw, "b1", dev("A", in(-2, "1"))) // 50 h old
		wantAnomalies(t, f, "A", open(domain.AnomalyNoData, hr(-10)))
		ingest(t, repo, gw, "b2", dev("A", in(5, "2")))
		wantAnomalies(t, f, "A", resolved(domain.AnomalyNoData, hr(-10)))
	})

	t.Run("a replayed batch changes neither state nor anomalies", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		activate(t, repo, f, gw, "A", "0")
		ingest(t, repo, gw, "b1", withState(dev("A", in(1, "1")), domain.DeviceState{BatteryPct: ip(5)}))
		b, rej := checked(t, "b1", withState(dev("A", in(2, "0.5")), domain.DeviceState{BatteryPct: ip(90), ErrorCodes: cp("E1")}))
		if _, replayed, err := repo.IngestBatch(t.Context(), gw, b, rej); err != nil || !replayed {
			t.Fatalf("replay: %v, %v", replayed, err)
		}
		wantState(t, f, "A", domain.DeviceState{BatteryPct: ip(5)}, hr(1))
		wantAnomalies(t, f, "A", open(domain.AnomalyLowBattery, hr(1)))
	})

	t.Run("parallel batches with decreases of one device: one anomaly", func(t *testing.T) {
		repo, f := newRepo(t)
		gw := f.NewGateway(t)
		activate(t, repo, f, gw, "A", "100")
		var wg sync.WaitGroup
		for i := range 6 {
			wg.Go(func() {
				b, rej := checked(t, fmt.Sprintf("p%d", i), dev("A", in(i+1, "50")))
				if _, _, err := repo.IngestBatch(t.Context(), gw, b, rej); err != nil {
					t.Errorf("batch %d: %v", i, err)
				}
			})
		}
		wg.Wait()
		got := f.Anomalies(t, "A")
		if len(got) != 1 || got[0].Code != domain.AnomalyDecrease || got[0].Status != domain.AnomalyOpen {
			t.Errorf("anomalies %+v; want one open decrease", got)
		}
	})
}
