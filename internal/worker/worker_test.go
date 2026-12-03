package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/sergezossimov0/meters/internal/domain"
)

// fakeStore records the calls; err fails every call while set.
type fakeStore struct {
	mu      sync.Mutex
	noData  []time.Time // cutoffs
	deletes []time.Time
	calls   []time.Time // when OpenNoData was called
	err     error
}

func (f *fakeStore) OpenNoData(_ context.Context, cutoff time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.noData = append(f.noData, cutoff)
	f.calls = append(f.calls, time.Now())
	return 2, f.err
}

func (f *fakeStore) DeleteBatchesBefore(_ context.Context, t time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, t)
	return 3, f.err
}

func TestRunOnce_Cutoffs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeStore{}
		core, logs := observer.New(zapcore.InfoLevel)
		New(f, time.Minute, 7, zap.New(core)).RunOnce(t.Context())
		now := time.Now()
		if len(f.noData) != 1 || !f.noData[0].Equal(now.Add(-domain.NoDataAfter)) {
			t.Errorf("no_data cutoff %v, want now - 48h", f.noData)
		}
		if len(f.deletes) != 1 || !f.deletes[0].Equal(now.Add(-7*24*time.Hour)) {
			t.Errorf("batches cutoff %v, want now - 7 days", f.deletes)
		}
		if logs.FilterMessage("no_data anomalies opened").Len() != 1 || logs.FilterMessage("old batches deleted").Len() != 1 {
			t.Errorf("logs %v", logs.All())
		}
	})
}

// A failing job is logged; the other job still runs.
func TestRunOnce_Errors(t *testing.T) {
	f := &fakeStore{err: errors.New("db down")}
	core, logs := observer.New(zapcore.ErrorLevel)
	New(f, time.Minute, 7, zap.New(core)).RunOnce(t.Context())
	if len(f.noData) != 1 || len(f.deletes) != 1 {
		t.Errorf("calls: %d no_data, %d deletes; want both", len(f.noData), len(f.deletes))
	}
	if logs.Len() != 2 {
		t.Errorf("logged %d errors, want 2", logs.Len())
	}

	// A cancelled context is a shutdown, not an error worth logging.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	core, logs = observer.New(zapcore.ErrorLevel)
	New(f, time.Minute, 7, zap.New(core)).RunOnce(ctx)
	if logs.Len() != 0 {
		t.Errorf("shutdown logged as errors: %v", logs.All())
	}
}

// A round at once, then every interval; errors do not stop it; it returns
// when the context is done.
func TestRun_Schedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeStore{err: errors.New("db down")}
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		done := make(chan struct{})
		go func() { New(f, 30*time.Second, 7, zap.NewNop()).Run(ctx); close(done) }()

		time.Sleep(95 * time.Second)
		cancel()
		<-done
		f.mu.Lock()
		defer f.mu.Unlock()
		want := []time.Duration{0, 30 * time.Second, 60 * time.Second, 90 * time.Second}
		if len(f.calls) != len(want) {
			t.Fatalf("%d rounds in 95 s, want %d", len(f.calls), len(want))
		}
		for i, at := range f.calls {
			if at.Sub(start) != want[i] {
				t.Errorf("round %d at %v, want %v", i, at.Sub(start), want[i])
			}
		}
	})
}
