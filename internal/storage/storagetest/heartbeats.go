package storagetest

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

const (
	bootA = "8f1c2a4e-5b7d-4c1e-9a3f-2d6b8e0c4a17"
	bootB = "0d2b9c4e-1a3f-4b5c-8d7e-6f5a4b3c2d1e"
)

// hb builds a snapshot of boot with seq, sent at base + sentSec seconds.
func hb(boot string, seq uint64, sentSec int) domain.Heartbeat {
	return domain.Heartbeat{
		BootID: boot, Seq: seq, SentAt: base.Add(time.Duration(sentSec) * time.Second),
		ReportIntervalS: 10, UptimeS: seq * 10, BufferedReadings: 7, DevicesHeard: 3,
		Totals: domain.Totals{ReadingsCollected: seq * 100, BatchesSent: seq, SendErrors: 1, SendRetries: 2},
		Host: domain.HostStats{MemTotalBytes: 8 << 30, MemFreeBytes: 2 << 30, CPUPct: []float64{12.5, 99.75},
			DiskFreeBytes: 50 << 30},
		Runtime: domain.RuntimeStats{HeapAllocBytes: 4 << 20, Goroutines: 12},
	}
}

func sameHeartbeat(a, b domain.Heartbeat) bool {
	a.SentAt, b.SentAt = a.SentAt.Truncate(time.Microsecond), b.SentAt.Truncate(time.Microsecond)
	return a.BootID == b.BootID && a.Seq == b.Seq && a.SentAt.Equal(b.SentAt) &&
		a.ReportIntervalS == b.ReportIntervalS && a.UptimeS == b.UptimeS &&
		a.BufferedReadings == b.BufferedReadings && a.DevicesHeard == b.DevicesHeard &&
		a.Totals == b.Totals && a.Runtime == b.Runtime &&
		a.Host.MemTotalBytes == b.Host.MemTotalBytes && a.Host.MemFreeBytes == b.Host.MemFreeBytes &&
		a.Host.DiskFreeBytes == b.Host.DiskFreeBytes && slices.Equal(a.Host.CPUPct, b.Host.CPUPct)
}

func mustApply(t *testing.T, repo storage.GatewayRepository, id int64, h domain.Heartbeat) bool {
	t.Helper()
	applied, err := repo.ApplyHeartbeat(t.Context(), id, h)
	if err != nil {
		t.Fatalf("ApplyHeartbeat(%s #%d): %v", h.BootID[:4], h.Seq, err)
	}
	return applied
}

func wantStatus(t *testing.T, repo storage.GatewayRepository, id int64, want domain.Heartbeat) domain.GatewayStatus {
	t.Helper()
	st, err := repo.Status(t.Context(), id)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !sameHeartbeat(st.Heartbeat, want) {
		t.Errorf("stored snapshot = %+v\n               want %+v", st.Heartbeat, want)
	}
	return st
}

// HeartbeatRules checks ApplyHeartbeat and Status of a
// storage.GatewayRepository against the table of spec п. 6.1.
func HeartbeatRules(t *testing.T, newRepo func(t *testing.T) storage.GatewayRepository) {
	t.Run("the table of spec 6.1", func(t *testing.T) {
		repo := newRepo(t)
		g := mustGateway(t, repo, "gw", "key")
		steps := []struct {
			name    string
			hb      domain.Heartbeat
			applied bool
			stored  domain.Heartbeat
		}{
			{"no record yet: store", hb(bootA, 5, 0), true, hb(bootA, 5, 0)},
			{"same boot, higher seq: replace", hb(bootA, 6, 10), true, hb(bootA, 6, 10)},
			{"same boot, same seq: repeat", hb(bootA, 6, 10), false, hb(bootA, 6, 10)},
			{"same boot, lower seq: late", hb(bootA, 4, 20), false, hb(bootA, 6, 10)},
			{"other boot, earlier sent_at: late from the past", hb(bootB, 1, 5), false, hb(bootA, 6, 10)},
			{"other boot, same sent_at: not later", hb(bootB, 1, 10), false, hb(bootA, 6, 10)},
			{"other boot, later sent_at: restart", hb(bootB, 1, 11), true, hb(bootB, 1, 11)},
			// Another boot is judged by sent_at only: a high seq does not help.
			{"previous boot, high seq, earlier sent_at: late", hb(bootA, 99, 9), false, hb(bootB, 1, 11)},
			{"new boot, seq continues", hb(bootB, 2, 21), true, hb(bootB, 2, 21)},
		}
		for _, s := range steps {
			if got := mustApply(t, repo, g.ID, s.hb); got != s.applied {
				t.Errorf("%s: applied = %v, want %v", s.name, got, s.applied)
			}
			wantStatus(t, repo, g.ID, s.stored)
		}
	})

	t.Run("last_heartbeat_at moves for a dropped snapshot too", func(t *testing.T) {
		repo := newRepo(t)
		g := mustGateway(t, repo, "gw", "key")
		mustApply(t, repo, g.ID, hb(bootA, 1, 0))
		first := wantStatus(t, repo, g.ID, hb(bootA, 1, 0))
		list, _ := repo.List(t.Context())
		before := *list[0].LastHeartbeatAt

		time.Sleep(20 * time.Millisecond)
		if mustApply(t, repo, g.ID, hb(bootA, 1, 0)) {
			t.Fatal("a repeat must not apply")
		}
		list, _ = repo.List(t.Context())
		if after := *list[0].LastHeartbeatAt; !after.After(before) {
			t.Errorf("last_heartbeat_at %v did not move from %v", after, before)
		}
		if again := wantStatus(t, repo, g.ID, hb(bootA, 1, 0)); !again.ReceivedAt.Equal(first.ReceivedAt) {
			t.Errorf("received_at changed for a dropped snapshot: %v -> %v", first.ReceivedAt, again.ReceivedAt)
		}
	})

	t.Run("report interval and link state in the list", func(t *testing.T) {
		repo := newRepo(t)
		g := mustGateway(t, repo, "gw", "key")
		list, _ := repo.List(t.Context())
		if list[0].ReportInterval != 0 || list[0].LastHeartbeatAt != nil || list[0].Connection(time.Now()) != domain.ConnNoData {
			t.Errorf("before heartbeats: %+v", list[0])
		}
		h := hb(bootA, 1, 0)
		h.ReportIntervalS = 30
		mustApply(t, repo, g.ID, h)
		list, _ = repo.List(t.Context())
		if list[0].ReportInterval != 30*time.Second || list[0].Connection(time.Now()) != domain.ConnOnline {
			t.Errorf("after a heartbeat: %+v", list[0])
		}
		if list[0].Connection(time.Now().Add(91*time.Second)) != domain.ConnOffline {
			t.Error("silent for more than 3 intervals must be offline")
		}
		blocked, err := repo.SetBlocked(t.Context(), g.ID, true)
		if err != nil || blocked.ReportInterval != 30*time.Second || blocked.Connection(time.Now()) != domain.ConnBlocked {
			t.Errorf("SetBlocked = %+v, %v", blocked, err)
		}
	})

	t.Run("parallel snapshots of one gateway: the highest seq stays", func(t *testing.T) {
		repo := newRepo(t)
		g := mustGateway(t, repo, "gw", "key")
		seqs := []uint64{1, 2, 3, 4, 5, 6, 7, 8}
		var wg sync.WaitGroup
		errs := make([]error, len(seqs))
		for i, seq := range seqs {
			wg.Go(func() { _, errs[i] = repo.ApplyHeartbeat(t.Context(), g.ID, hb(bootA, seq, i)) })
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("snapshot %d: %v", i+1, err)
			}
		}
		wantStatus(t, repo, g.ID, hb(bootA, 8, 7))
	})

	t.Run("gateways do not mix", func(t *testing.T) {
		repo := newRepo(t)
		a := mustGateway(t, repo, "a", "key-a")
		b := mustGateway(t, repo, "b", "key-b")
		mustApply(t, repo, a.ID, hb(bootA, 5, 0))
		if !mustApply(t, repo, b.ID, hb(bootA, 1, 0)) {
			t.Error("the same boot_id on another gateway is another snapshot")
		}
		wantStatus(t, repo, a.ID, hb(bootA, 5, 0))
	})

	t.Run("not found", func(t *testing.T) {
		repo := newRepo(t)
		g := mustGateway(t, repo, "gw", "key")
		if _, err := repo.Status(t.Context(), g.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("Status without snapshots: %v, want ErrNotFound", err)
		}
		if _, err := repo.Status(t.Context(), 424242); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("Status of an unknown gateway: %v, want ErrNotFound", err)
		}
		if _, err := repo.ApplyHeartbeat(t.Context(), 424242, hb(bootA, 1, 0)); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("ApplyHeartbeat of an unknown gateway: %v, want ErrNotFound", err)
		}
	})
}

// OverviewStores are the repositories behind one storage for the overview
// test; activate approves a device as in L5.
type OverviewStores struct {
	Gateways storage.GatewayRepository
	Readings storage.ReadingRepository
	Overview storage.OverviewRepository
	Fixture  IngestFixture
}

// OverviewRepository checks a storage.OverviewRepository; newStores must
// return empty repositories sharing one storage.
func OverviewRepository(t *testing.T, newStores func(t *testing.T) OverviewStores) {
	t.Run("empty", func(t *testing.T) {
		s := newStores(t)
		o, err := s.Overview.Overview(t.Context(), time.Hour)
		if err != nil || o.Gateways == nil || len(o.Gateways) != 0 || len(o.Devices) != 0 || o.RecentReadings != 0 {
			t.Errorf("Overview = %+v, %v", o, err)
		}
	})

	t.Run("gateways, devices and recent readings", func(t *testing.T) {
		s := newStores(t)
		ctx := t.Context()
		a := mustGateway(t, s.Gateways, "a", "key-a")
		b := mustGateway(t, s.Gateways, "b", "key-b")
		mustApply(t, s.Gateways, b.ID, hb(bootA, 3, 0))

		gw := s.Fixture.NewGateway(t) // the readings side may keep its own gateways
		activate(t, s.Readings, s.Fixture, gw, "ACT", "0")
		ingest(t, s.Readings, gw, "b1", dev("ACT", in(1, "1"), in(2, "2")), dev("NEW-1", in(1, "1")), statusOnly("NEW-2"))
		ingest(t, s.Readings, gw, "b2", dev("ACT", in(3, "3")))

		o, err := s.Overview.Overview(ctx, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, g := range o.Gateways {
			ids = append(ids, g.ID)
		}
		if !slices.Contains(ids, a.ID) || !slices.Contains(ids, b.ID) || !slices.IsSorted(ids) {
			t.Errorf("gateways %v: want %d and %d, ordered", ids, a.ID, b.ID)
		}
		for _, g := range o.Gateways {
			switch g.ID {
			case a.ID:
				if g.Status != nil {
					t.Errorf("gateway a has a snapshot: %+v", g.Status)
				}
			case b.ID:
				if g.Status == nil || !sameHeartbeat(g.Status.Heartbeat, hb(bootA, 3, 0)) || g.ReportInterval != 10*time.Second {
					t.Errorf("gateway b = %+v", g)
				}
			}
		}
		if o.Devices[domain.DeviceActive] != 1 || o.Devices[domain.DevicePending] != 2 {
			t.Errorf("devices = %v, want 1 active and 2 pending", o.Devices)
		}
		if o.RecentReadings != 3 {
			t.Errorf("recent readings in the last hour = %d, want 3", o.RecentReadings)
		}
		// The window is counted back from the storage's own now: once it
		// has passed, nothing is recent. No server clock is involved.
		time.Sleep(300 * time.Millisecond)
		if o, err := s.Overview.Overview(ctx, 200*time.Millisecond); err != nil || o.RecentReadings != 0 {
			t.Errorf("recent readings in the last 200 ms = %d, %v; want 0", o.RecentReadings, err)
		}
	})

	overviewCounts(t, newStores)
}
