// Package worker runs the server's background jobs (spec п. 8.1): it opens
// no_data for silent devices and deletes processed gateway batches past
// their retention.
package worker

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
)

// Store is what the worker writes; storage.AnomalyRepository implements it.
type Store interface {
	OpenNoData(ctx context.Context, cutoff time.Time) (int, error)
	DeleteBatchesBefore(ctx context.Context, t time.Time) (int, error)
}

// Worker runs both jobs every Interval.
type Worker struct {
	store     Store
	interval  time.Duration // ANOMALY_INTERVAL
	retention time.Duration // BATCH_RETENTION_DAYS
	log       *zap.Logger
}

// New returns a worker; retentionDays is BATCH_RETENTION_DAYS.
func New(store Store, interval time.Duration, retentionDays int, log *zap.Logger) *Worker {
	return &Worker{store: store, interval: interval, retention: time.Duration(retentionDays) * 24 * time.Hour, log: log}
}

// RunOnce does one round. A failure of one job is logged and does not stop
// the other or the next round: the jobs are idempotent.
func (w *Worker) RunOnce(ctx context.Context) {
	now := time.Now()
	if n, err := w.store.OpenNoData(ctx, now.Add(-domain.NoDataAfter)); err != nil {
		if ctx.Err() == nil {
			w.log.Error("no_data check failed", zap.Error(err))
		}
	} else if n > 0 {
		w.log.Info("no_data anomalies opened", zap.Int("devices", n))
	}
	if n, err := w.store.DeleteBatchesBefore(ctx, now.Add(-w.retention)); err != nil {
		if ctx.Err() == nil {
			w.log.Error("old batches not deleted", zap.Error(err))
		}
	} else if n > 0 {
		w.log.Info("old batches deleted", zap.Int("batches", n))
	}
}

// Run does a round at once, then every interval, until ctx is done; it
// returns only then, so the caller can close the pool afterwards.
func (w *Worker) Run(ctx context.Context) {
	w.log.Info("anomaly worker started", zap.Duration("interval", w.interval), zap.Duration("batch_retention", w.retention))
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		w.RunOnce(ctx)
		select {
		case <-ctx.Done():
			w.log.Info("anomaly worker stopped")
			return
		case <-t.C:
		}
	}
}
