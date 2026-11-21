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

var _ storage.OverviewRepository = (*Overview)(nil)

// Overview is the PostgreSQL storage.OverviewRepository.
type Overview struct {
	db    *pgxpool.Pool
	retry retry.Retrier
}

// NewOverview returns a repository over pool; log receives retry warnings.
func NewOverview(pool *pgxpool.Pool, log *zap.Logger) *Overview {
	return &Overview{db: pool, retry: newRetrier(log)}
}

// Overview implements storage.OverviewRepository: four reads sent in one
// round trip (pgx.Batch). They are not one snapshot; for a status page a
// difference of milliseconds between the numbers does not matter.
func (r *Overview) Overview(ctx context.Context, window time.Duration) (domain.Overview, error) {
	var out domain.Overview
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		out = domain.Overview{Gateways: []domain.GatewayOverview{}, Devices: map[domain.DeviceStatus]int{}}
		statuses := map[int64]*domain.GatewayStatus{}
		var b pgx.Batch
		b.Queue(gatewaySelect + ` ORDER BY g.id`).Query(func(rows pgx.Rows) error {
			for rows.Next() {
				g, err := scanGateway(rows)
				if err != nil {
					return err
				}
				out.Gateways = append(out.Gateways, domain.GatewayOverview{Gateway: g})
			}
			return rows.Err()
		})
		b.Queue(`SELECT gateway_id, ` + statusColumns + ` FROM gateway_status`).Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var (
					id int64
					st domain.GatewayStatus
				)
				if err := rows.Scan(append([]any{&id}, statusDest(&st)...)...); err != nil {
					return err
				}
				statuses[id] = &st
			}
			return rows.Err()
		})
		b.Queue(`SELECT status, count(*) FROM devices GROUP BY status`).Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var (
					status domain.DeviceStatus
					n      int
				)
				if err := rows.Scan(&status, &n); err != nil {
					return err
				}
				out.Devices[status] = n
			}
			return rows.Err()
		})
		// now() of the database: received_at comes from its clock too.
		b.Queue(`SELECT count(*) FROM readings WHERE received_at > now() - $1::interval`, window).
			QueryRow(func(row pgx.Row) error { return row.Scan(&out.RecentReadings) })
		if err := r.db.SendBatch(ctx, &b).Close(); err != nil {
			return err
		}
		for i := range out.Gateways {
			out.Gateways[i].Status = statuses[out.Gateways[i].ID]
		}
		return nil
	})
	if err != nil {
		return domain.Overview{}, fmt.Errorf("overview: %w", mapError(err))
	}
	return out, nil
}
