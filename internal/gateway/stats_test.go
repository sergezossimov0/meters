package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
)

// Polls count the readings and the devices heard; a poll with nothing due
// keeps devices_heard.
func TestStats_Poll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stats := &Stats{}
		clock := NewClock(2*time.Hour, 3600)
		src := NewSource(clock, NewFleet(testGatewayKey, 4, clock.Now(), nil), NewBuffer(nil), stats)
		time.Sleep(time.Second) // one model hour
		n := src.Poll()
		if n == 0 || stats.Totals().ReadingsCollected != uint64(n) || stats.DevicesHeard() != 4 {
			t.Fatalf("after a poll of %d: %+v, heard %d", n, stats.Totals(), stats.DevicesHeard())
		}
		if src.Poll() != 0 || stats.DevicesHeard() != 4 {
			t.Errorf("an empty poll must keep devices_heard: %d", stats.DevicesHeard())
		}
	})
}

// Success, poison and other failures count as sent and errors; a shutdown
// does not count as an error.
func TestStats_Sender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		buf := NewBuffer(nil)
		stats := &Stats{}
		answers := []error{nil, fmt.Errorf("%w: 400", ErrPoison), nil, fmt.Errorf("%w: 401", ErrAuth)}
		srv := &fakeSender{answer: func(call int, _ domain.BatchRequest) error { return answers[call-1] }}
		s := NewSender(buf, srv, 1, 10*time.Second, 1, nil, stats, zap.NewNop())
		stop := runSender(t, s)
		// Readings come at 5, 15, 25, 35 s, between the rounds at 10, 20,
		// 30, 40 s: one batch per round, and the stop at 45 s meets no tick.
		time.Sleep(5 * time.Second)
		for i := range 4 {
			fill(buf, i, 1)
			time.Sleep(10 * time.Second)
		}
		stop()
		if got := stats.Totals(); got.BatchesSent != 2 || got.SendErrors != 2 {
			t.Errorf("totals = %+v, want 2 sent and 2 errors", got)
		}

		// A send cut by the shutdown is not an error.
		stats2 := &Stats{}
		slow := &fakeSender{delay: time.Minute}
		buf2 := NewBuffer(nil)
		fill(buf2, 0, 1)
		s2 := NewSender(buf2, slow, 10, time.Second, 1, nil, stats2, zap.NewNop())
		ctx, cancel := context.WithCancel(t.Context())
		sendCtx, cancelSends := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { s2.Run(ctx, sendCtx); close(done) }()
		time.Sleep(2 * time.Second)
		cancel()
		cancelSends()
		<-done
		if got := stats2.Totals(); got.SendErrors != 0 {
			t.Errorf("a cancelled send counted as an error: %+v", got)
		}
	})
}

func TestStats_ClientRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := reply{code: 503, body: `{}`}
		stats := &Stats{}
		c := NewClient(ClientOptions{BaseURL: "http://s", GatewayKey: "k", SignKey: signKey,
			Transport: newFake(t, signKey, e, e), Stats: stats, Log: zap.NewNop()})
		if _, err := c.SendBatch(t.Context(), testBatch()); err != nil {
			t.Fatal(err)
		}
		if got := stats.Totals().SendRetries; got != 2 {
			t.Errorf("send_retries = %d, want 2", got)
		}
	})
}

// slowServer answers 200 after delay, or 503 at once for the first fail
// calls, and records how many requests were open at the same time.
type slowServer struct {
	delay time.Duration
	fail  int

	mu      sync.Mutex
	calls   int
	open    int
	maxOpen int
	starts  []time.Duration
	t0      time.Time
}

func (s *slowServer) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.open++
	s.maxOpen = max(s.maxOpen, s.open)
	s.starts = append(s.starts, time.Since(s.t0))
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.open--; s.mu.Unlock() }()

	srv := newFake(nil, nil)
	if call <= s.fail {
		srv.script = []reply{{code: 503, body: `{}`}}
	} else {
		select {
		case <-time.After(s.delay):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return srv.RoundTrip(req)
}

// No more than -l requests on the wire, whoever sends them.
func TestClient_ConcurrencyLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &slowServer{delay: 2 * time.Second, t0: time.Now()}
		c := NewClient(ClientOptions{BaseURL: "http://s", GatewayKey: "k", MaxConcurrent: 2, Transport: srv, Log: zap.NewNop()})
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if _, err := c.SendBatch(t.Context(), testBatch()); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if srv.maxOpen != 2 || srv.calls != 5 {
			t.Errorf("%d calls, max %d at once; want 5 and 2", srv.calls, srv.maxOpen)
		}
	})
}

// A pause between repeats does not hold the slot: with -l 1, a second
// request goes while the first one waits to repeat.
func TestClient_PauseFreesTheSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &slowServer{delay: 500 * time.Millisecond, fail: 1, t0: time.Now()}
		c := NewClient(ClientOptions{BaseURL: "http://s", GatewayKey: "k", MaxConcurrent: 1, Transport: srv, Log: zap.NewNop()})
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = c.SendBatch(t.Context(), testBatch()) }) // 503, then repeats after 1 s
		synctest.Wait()
		wg.Go(func() { _, _ = c.SendBatch(t.Context(), testBatch()) })
		wg.Wait()
		// call 1 at 0 s (503), call 2 at 0 s (the other request, in the pause),
		// call 3 at 1 s (the repeat).
		if len(srv.starts) != 3 || srv.starts[1] != 0 || srv.starts[2] != time.Second {
			t.Errorf("requests started at %v; want [0s 0s 1s]", srv.starts)
		}
	})
}

// A cancelled context does not wait for a slot.
func TestClient_CancelWhileWaitingForSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &slowServer{delay: time.Hour, t0: time.Now()}
		c := NewClient(ClientOptions{BaseURL: "http://s", GatewayKey: "k", MaxConcurrent: 1, Transport: srv, Log: zap.NewNop()})
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = c.SendBatch(ctx, testBatch()) }) // holds the only slot
		synctest.Wait()
		waiting, stop := context.WithCancel(t.Context())
		go func() { time.Sleep(time.Second); stop() }()
		if _, err := c.SendBatch(waiting, testBatch()); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		cancel()
		wg.Wait()
	})
}

func TestCollector(t *testing.T) {
	var memErr, cpuErr, diskErr error
	cpuPct := []float64{12.5, 101, -3, math.NaN()}
	probes := Probes{
		Memory: func(context.Context) (uint64, uint64, error) { return 8 << 30, 9 << 30, memErr },
		CPU:    func(context.Context) ([]float64, error) { return cpuPct, cpuErr },
		Disk:   func(context.Context) (uint64, error) { return 50 << 30, diskErr },
	}
	c := NewCollector(probes, zap.NewNop())
	if h, _ := c.Latest(); len(h.CPUPct) != max(runtime.NumCPU(), 1) {
		t.Errorf("before collecting: %d CPUs, want one zero per CPU", len(h.CPUPct))
	}

	c.CollectHost(t.Context())
	h, _ := c.Latest()
	if h.MemTotalBytes != 8<<30 || h.MemFreeBytes != 8<<30 || h.DiskFreeBytes != 50<<30 {
		t.Errorf("host = %+v; available above total must be capped", h)
	}
	if fmt.Sprint(h.CPUPct) != "[12.5 100 0 0]" {
		t.Errorf("cpu = %v; want values clamped to 0…100", h.CPUPct)
	}
	hb := domain.Heartbeat{BootID: domain.NewBootID(), Seq: 1, SentAt: time.Now(), ReportIntervalS: 1, Host: h}
	if err := hb.Validate(time.Now()); err != nil {
		t.Errorf("collected values are refused by the server: %v", err)
	}

	// Failing probes keep the previous values; the others still update.
	memErr, diskErr = errors.New("no /proc"), errors.New("no disk")
	cpuPct = []float64{50}
	c.CollectHost(t.Context())
	h, _ = c.Latest()
	if h.MemTotalBytes != 8<<30 || h.DiskFreeBytes != 50<<30 || fmt.Sprint(h.CPUPct) != "[50]" {
		t.Errorf("after failures: %+v", h)
	}
	cpuErr, cpuPct = nil, nil // an empty answer keeps the previous list
	c.CollectHost(t.Context())
	if h, _ := c.Latest(); fmt.Sprint(h.CPUPct) != "[50]" {
		t.Errorf("empty cpu answer: %v", h.CPUPct)
	}
	cpuPct = make([]float64, 300)
	c.CollectHost(t.Context())
	if h, _ := c.Latest(); len(h.CPUPct) != domain.MaxCPUs {
		t.Errorf("%d CPUs kept, want at most %d", len(h.CPUPct), domain.MaxCPUs)
	}

	c.CollectRuntime()
	if _, r := c.Latest(); r.HeapAllocBytes == 0 || r.Goroutines == 0 {
		t.Errorf("runtime = %+v", r)
	}
}

// The real probes work on this machine.
func TestHostProbes(t *testing.T) {
	c := NewCollector(HostProbes(t.TempDir()+"/buffer.json"), zap.NewNop())
	c.CollectHost(t.Context())
	h, _ := c.Latest()
	if h.MemTotalBytes == 0 || h.DiskFreeBytes == 0 || len(h.CPUPct) == 0 {
		t.Errorf("host = %+v", h)
	}
}

func TestCollector_Run(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		var mu sync.Mutex
		probes := Probes{
			Memory: func(context.Context) (uint64, uint64, error) { mu.Lock(); calls++; mu.Unlock(); return 1, 1, nil },
			CPU:    func(context.Context) ([]float64, error) { return []float64{1}, nil },
			Disk:   func(context.Context) (uint64, error) { return 1, nil },
		}
		c := NewCollector(probes, zap.NewNop())
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { c.Run(ctx, 2*time.Second); close(done) }()
		time.Sleep(5 * time.Second) // at 0, 2 and 4 s
		cancel()
		<-done
		if calls != 3 {
			t.Errorf("host collected %d times in 5 s at a 2 s interval, want 3", calls)
		}
	})
}
