package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
)

// newTestHeartbeater wires a heartbeater over client with a buffer of 3
// readings and a collector that has not collected yet.
func newTestHeartbeater(client HeartbeatSender, interval time.Duration) (*Heartbeater, *Stats) {
	stats := &Stats{}
	buf := NewBuffer(nil)
	buf.Add(rdg("SIM-1", 1, 1), rdg("SIM-1", 2, 2), rdg("SIM-2", 1, 1))
	return NewHeartbeater(client, interval, buf, stats, NewCollector(Probes{}, zap.NewNop()), zap.NewNop()), stats
}

// seqs decodes the seq of every request body.
func seqs(t *testing.T, bodies [][]byte) []uint64 {
	t.Helper()
	var out []uint64
	for _, b := range bodies {
		var hb domain.Heartbeat
		if err := json.Unmarshal(b, &hb); err != nil {
			t.Fatalf("body %s: %v", b, err)
		}
		out = append(out, hb.Seq)
	}
	return out
}

// A snapshot carries the gateway's state, passes the server's checks, and
// seq grows by one on every snapshot under one boot_id.
func TestHeartbeater_Snapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, stats := newTestHeartbeater(nil, 10*time.Second)
		stats.readingsCollected.Add(7)
		stats.devicesHeard.Store(2)
		time.Sleep(90 * time.Second)

		hb := h.Snapshot()
		if err := hb.Validate(time.Now()); err != nil {
			t.Fatalf("own snapshot is invalid: %v", err)
		}
		if hb.BootID != h.BootID() || hb.Seq != 1 || hb.ReportIntervalS != 10 || hb.UptimeS != 90 ||
			hb.BufferedReadings != 3 || hb.DevicesHeard != 2 || hb.Totals.ReadingsCollected != 7 ||
			!hb.SentAt.Equal(time.Now()) || hb.SentAt.Location() != time.UTC {
			t.Errorf("snapshot %+v", hb)
		}
		for want := uint64(2); want <= 4; want++ {
			if got := h.Snapshot(); got.Seq != want || got.BootID != hb.BootID {
				t.Errorf("snapshot %d: seq %d, boot_id %s", want, got.Seq, got.BootID)
			}
		}
	})
}

// Every start has its own boot_id.
func TestHeartbeater_NewBootIDPerStart(t *testing.T) {
	a, _ := newTestHeartbeater(nil, time.Second)
	b, _ := newTestHeartbeater(nil, time.Second)
	if a.BootID() == b.BootID() {
		t.Error("two starts got one boot_id")
	}
}

func TestReportIntervalS(t *testing.T) {
	for d, want := range map[time.Duration]uint32{
		50 * time.Millisecond: 1, time.Second: 1, 1400 * time.Millisecond: 1,
		1600 * time.Millisecond: 2, 10 * time.Second: 10, time.Hour: 3600, 2 * time.Hour: 3600,
	} {
		if got := reportIntervalS(d); got != want {
			t.Errorf("reportIntervalS(%v) = %d, want %d", d, got, want)
		}
	}
}

// Repeats of a snapshot carry the same seq; the next snapshot has the next.
func TestHeartbeater_RepeatsKeepSeq(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := reply{code: 503, body: `{"error":"database unavailable"}`}
		srv := newFake(t, signKey, e, e, reply{code: 200, body: `{"applied":true}`}, reply{code: 200, body: `{"applied":false}`})
		stats := &Stats{}
		c := NewClient(ClientOptions{BaseURL: "http://s", GatewayKey: "k", SignKey: signKey, Transport: srv, Stats: stats, Log: zap.NewNop()})
		h, _ := newTestHeartbeater(c, time.Second)
		h.stats = stats

		h.Beat(t.Context())
		h.Beat(t.Context())
		if got := seqs(t, srv.bodies); len(got) != 4 || got[0] != 1 || got[1] != 1 || got[2] != 1 || got[3] != 2 {
			t.Errorf("seq of the requests %v, want [1 1 1 2]", got)
		}
		if tot := stats.Totals(); tot.SendRetries != 2 || tot.SendErrors != 0 {
			t.Errorf("totals %+v, want 2 retries and no errors", tot)
		}
	})
}

// A snapshot that failed is dropped and counted; the next one has a new seq.
func TestHeartbeater_FailureDropsTheSnapshot(t *testing.T) {
	e := reply{code: 503, body: `{"error":"database unavailable"}`}
	tests := map[string][]reply{
		"5xx after all repeats": {e, e, e, e},
		"400":                   {{code: 400, body: `{"error":"seq must be at least 1"}`}},
		"401":                   {{code: 401, body: `{"error":"unknown gateway"}`}},
		"unexpected answer":     {{code: 404, body: `{"error":"not found"}`}},
	}
	for name, script := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := newFake(t, signKey, append(script, reply{code: 200, body: `{"applied":true}`})...)
				c := NewClient(ClientOptions{BaseURL: "http://s", GatewayKey: "k", SignKey: signKey, Transport: srv, Log: zap.NewNop()})
				h, stats := newTestHeartbeater(c, time.Second)

				h.Beat(t.Context())
				if got := stats.Totals().SendErrors; got != 1 {
					t.Errorf("send_errors %d after a failed heartbeat, want 1", got)
				}
				h.Beat(t.Context())
				got := seqs(t, srv.bodies)
				if got[len(got)-1] != 2 || stats.Totals().SendErrors != 1 {
					t.Errorf("seq of the requests %v, totals %+v; want the next snapshot with seq 2", got, stats.Totals())
				}
			})
		})
	}
}

// fakeBeats records the heartbeats; err is returned for each.
type fakeBeats struct {
	mu  sync.Mutex
	got []domain.Heartbeat
	at  []time.Time
	err error
}

func (f *fakeBeats) SendHeartbeat(ctx context.Context, hb domain.Heartbeat) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, hb)
	f.at = append(f.at, time.Now())
	if f.err != nil {
		return false, f.err
	}
	return true, ctx.Err()
}

// A heartbeat cut by shutdown is not a send error.
func TestHeartbeater_ShutdownIsNotAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h, stats := newTestHeartbeater(&fakeBeats{err: context.Canceled}, time.Second)
	h.Beat(ctx)
	if got := stats.Totals().SendErrors; got != 0 {
		t.Errorf("send_errors %d after shutdown, want 0", got)
	}
}

// A snapshot that would get 400 is not sent at all, and the bug is counted.
func TestHeartbeater_InvalidSnapshotNotSent(t *testing.T) {
	f := &fakeBeats{}
	h, stats := newTestHeartbeater(f, time.Second)
	h.metrics = &Collector{} // no CPU values: invalid
	h.Beat(t.Context())
	if len(f.got) != 0 || stats.Totals().SendErrors != 1 {
		t.Errorf("sent %d, totals %+v; want nothing sent and 1 error", len(f.got), stats.Totals())
	}
}

// Run sends every interval, the first one interval after the start, and
// stops with ctx.
func TestHeartbeater_Run(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeBeats{}
		h, _ := newTestHeartbeater(f, 10*time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		done := make(chan struct{})
		go func() { h.Run(ctx); close(done) }()

		time.Sleep(35 * time.Second)
		cancel()
		<-done
		if len(f.got) != 3 {
			t.Fatalf("%d heartbeats in 35 s at -r 10, want 3", len(f.got))
		}
		for i, hb := range f.got {
			if hb.Seq != uint64(i+1) || f.at[i].Sub(start) != time.Duration(i+1)*10*time.Second {
				t.Errorf("heartbeat %d: seq %d at %v", i, hb.Seq, f.at[i].Sub(start))
			}
		}
	})
}

// The client decodes "applied"; a refusal comes back as an error.
func TestClient_SendHeartbeat(t *testing.T) {
	srv := newFake(t, signKey, reply{code: 200, body: `{"applied":true}`}, reply{code: 200, body: `{"applied":false}`},
		reply{code: 400, body: `{"error":"bad"}`})
	c := NewClient(ClientOptions{BaseURL: "http://s", GatewayKey: "k", SignKey: signKey, Transport: srv, Log: zap.NewNop()})
	h, _ := newTestHeartbeater(c, time.Second)
	hb := h.Snapshot()
	if applied, err := c.SendHeartbeat(t.Context(), hb); !applied || err != nil {
		t.Errorf("first = %v, %v; want applied", applied, err)
	}
	if applied, err := c.SendHeartbeat(t.Context(), hb); applied || err != nil {
		t.Errorf("repeat = %v, %v; want not applied, no error", applied, err)
	}
	if _, err := c.SendHeartbeat(t.Context(), hb); !errors.Is(err, ErrPoison) {
		t.Errorf("400: err = %v, want ErrPoison", err)
	}
}
