package gateway

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/sergezossimov0/meters/internal/config"
)

// The device poll runs every -p (spec п. 7.2, 10.4): nothing before the first
// interval, more readings on every tick, a log line when the model time
// catches up, and nothing after the stop.
func TestPoll_EveryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const p = 2 * time.Second
		clock := NewClock(10*time.Hour, 3600) // catches up after 10 s
		buf := NewBuffer(nil)
		src := NewSource(clock, NewFleet("key", 4, clock.Now(), nil), buf, &Stats{})
		saver := NewSaver(filepath.Join(t.TempDir(), "buffer.json"), time.Hour, src, zap.NewNop())
		core, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { poll(ctx, p, src, clock, saver, zap.New(core)); close(done) }()

		time.Sleep(p - time.Millisecond)
		synctest.Wait()
		if n := buf.Len(); n != 0 {
			t.Fatalf("%d readings before the first -p", n)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		first := buf.Len()
		if first == 0 {
			t.Fatal("no readings after the first -p")
		}
		time.Sleep(p)
		synctest.Wait()
		if n := buf.Len(); n <= first {
			t.Errorf("%d readings after the second -p, want more than %d", n, first)
		}

		caught := func() int { return logs.FilterMessage("model time caught up with real time").Len() }
		if caught() != 0 {
			t.Error("caught up too early")
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if caught() != 1 {
			t.Errorf("caught-up log lines: %d, want 1", caught())
		}

		cancel()
		<-done
		n := buf.Len()
		time.Sleep(5 * p)
		if buf.Len() != n {
			t.Error("polled after the stop")
		}
	})
}

// hungServer never answers: each request waits until it is cancelled.
type hungServer struct{}

func (hungServer) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// okServer answers every batch and heartbeat at once.
type okServer struct{}

func (okServer) RoundTrip(req *http.Request) (*http.Response, error) {
	zr, err := gzip.NewReader(req.Body)
	if err != nil {
		return nil, err
	}
	sent, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	body := acceptAll(sent)
	return &http.Response{StatusCode: http.StatusOK, Request: req,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(body))}, nil
}

// Graceful shutdown of the whole simulator (spec п. 7.2, 10.4): sends that
// finish are not waited for, hung ones get exactly ShutdownGrace and are
// cancelled, and their readings are saved with the buffer.
func TestRun_ShutdownGrace(t *testing.T) {
	for _, tt := range []struct {
		name      string
		transport http.RoundTripper
		wait      time.Duration
		inFlight  bool // the hung batch must be saved
	}{
		{"server answers: no wait", okServer{}, 0, false},
		{"server hangs: grace, then cancel", hungServer{}, ShutdownGrace, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				file := filepath.Join(t.TempDir(), "buffer.json")
				cfg := config.Gateway{
					ServerURL: "http://server.test", GatewayKey: "gwk_test",
					PollInterval: time.Second, ReportInterval: 2 * time.Second, RateLimit: 1,
					StoreInterval: time.Minute, FileStoragePath: file,
					Devices: 4, Speed: 3600, Backfill: 48 * time.Hour, BatchSize: 100,
				}
				probes := Probes{
					Memory: func(context.Context) (uint64, uint64, error) { return 8 << 30, 4 << 30, nil },
					CPU:    func(context.Context) ([]float64, error) { return []float64{10}, nil },
					Disk:   func(context.Context) (uint64, error) { return 1 << 30, nil },
				}
				ctx, cancel := context.WithCancel(t.Context())
				errc := make(chan error, 1)
				go func() { errc <- run(ctx, cfg, zap.NewNop(), tt.transport, probes) }()

				time.Sleep(5 * time.Second) // polled, a batch is being sent
				synctest.Wait()
				cancel()
				stopped := time.Now()
				if err := <-errc; err != nil {
					t.Fatalf("run: %v", err)
				}
				if waited := time.Since(stopped); waited != tt.wait {
					t.Errorf("stopped after %v, want %v", waited, tt.wait)
				}
				state, ok, err := Load(file)
				if err != nil || !ok {
					t.Fatalf("buffer file: ok=%v err=%v", ok, err)
				}
				if tt.inFlight && len(state.Readings) == 0 {
					t.Error("the readings of the cancelled send are not saved")
				}
			})
		})
	}
}
