package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/retry"
	"github.com/sergezossimov0/meters/internal/storage"
)

var _ storage.AnomalyRepository = (*Anomalies)(nil)

// Anomalies is the PostgreSQL storage.AnomalyRepository. Every operation is
// one statement (Resolve reads the result back with a second one),
// repeated on connection errors.
type Anomalies struct {
	db    *pgxpool.Pool
	retry retry.Retrier
}

// NewAnomalies returns a repository over pool; log receives retry warnings.
func NewAnomalies(pool *pgxpool.Pool, log *zap.Logger) *Anomalies {
	return &Anomalies{db: pool, retry: newRetrier(log)}
}

const anomalySelect = `
	SELECT a.id, a.device_id, d.serial, a.code, a.status, a.started_at, a.resolved_at, a.details
	FROM anomalies a JOIN devices d ON d.id = a.device_id`

func scanAnomaly(row pgx.Row) (domain.Anomaly, error) {
	var a domain.Anomaly
	err := row.Scan(&a.ID, &a.DeviceID, &a.Serial, &a.Code, &a.Status, &a.StartedAt, &a.ResolvedAt, &a.Details)
	if a.Details == nil {
		a.Details = map[string]any{}
	}
	return a, err
}

// List implements storage.AnomalyRepository.
func (r *Anomalies) List(ctx context.Context, f storage.AnomalyFilter) ([]domain.Anomaly, error) {
	var out []domain.Anomaly
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		rows, err := r.db.Query(ctx, anomalySelect+`
			WHERE ($1::bigint IS NULL OR d.owner_id = $1) AND ($2::bigint IS NULL OR a.device_id = $2)
			  AND ($3 = '' OR a.status = $3)
			ORDER BY a.started_at DESC, a.id DESC LIMIT $4`,
			f.OwnerID, f.DeviceID, string(f.Status), storage.MaxAnomalies)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Anomaly, error) { return scanAnomaly(row) })
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list anomalies: %w", mapError(err))
	}
	if out == nil {
		out = []domain.Anomaly{}
	}
	return out, nil
}

// Resolve implements storage.AnomalyRepository: a conditional UPDATE, then
// the row as it is now (a CTE would show the row from before the update).
func (r *Anomalies) Resolve(ctx context.Context, id int64) (domain.Anomaly, error) {
	var a domain.Anomaly
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		if _, err := r.db.Exec(ctx,
			`UPDATE anomalies SET status = 'resolved', resolved_at = $2 WHERE id = $1 AND status = 'open'`,
			id, time.Now().UTC()); err != nil {
			return err
		}
		var err error
		a, err = scanAnomaly(r.db.QueryRow(ctx, anomalySelect+` WHERE a.id = $1`, id))
		return err
	})
	if err != nil {
		return domain.Anomaly{}, fmt.Errorf("resolve anomaly %d: %w", id, mapError(err))
	}
	return a, nil
}

// OpenNoData implements storage.AnomalyRepository with one INSERT … SELECT:
// the last reading of each active device is found by the primary key
// (device_id, measured_at) backwards; the partial unique index on open
// anomalies skips devices that already have one.
//
// A batch committed while the statement runs may stay unseen and the
// device get no_data although a fresh reading has just arrived; the next
// fresh reading closes it (spec п. 8.1). Locking every active device for
// that is not worth it.
func (r *Anomalies) OpenNoData(ctx context.Context, cutoff time.Time) (int, error) {
	var n int64
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		tag, err := r.db.Exec(ctx, `
			INSERT INTO anomalies (device_id, code, started_at, details)
			SELECT d.id, 'no_data', l.last, jsonb_build_object('last_reading_at',
			       to_char(l.last AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'))
			FROM devices d
			CROSS JOIN LATERAL (
			    SELECT coalesce((SELECT measured_at FROM readings r WHERE r.device_id = d.id
			                     ORDER BY measured_at DESC LIMIT 1), d.activated_at) AS last) l
			WHERE d.status = 'active' AND l.last < $1
			ON CONFLICT (device_id, code) WHERE status = 'open' DO NOTHING`, cutoff)
		n = tag.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("open no_data: %w", mapError(err))
	}
	return int(n), nil
}

// DeleteBatchesBefore implements storage.AnomalyRepository.
func (r *Anomalies) DeleteBatchesBefore(ctx context.Context, t time.Time) (int, error) {
	var n int64
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		tag, err := r.db.Exec(ctx, `DELETE FROM gateway_batches WHERE created_at < $1`, t)
		n = tag.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("delete old batches: %w", mapError(err))
	}
	return int(n), nil
}
