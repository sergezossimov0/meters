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

var _ storage.GatewayRepository = (*Gateways)(nil)

// Gateways is the PostgreSQL storage.GatewayRepository. Every operation is
// one statement, repeated on connection errors.
//
// A retried Create whose first attempt was committed before the connection
// broke reports ErrConflict (the key hash is taken by itself); the admin sees
// an error and an extra gateway with an unknown key, which can be blocked.
type Gateways struct {
	db    *pgxpool.Pool
	retry retry.Retrier
}

// NewGateways returns a repository over pool; log receives retry warnings.
func NewGateways(pool *pgxpool.Pool, log *zap.Logger) *Gateways {
	return &Gateways{db: pool, retry: newRetrier(log)}
}

// gatewaySelect reads gateways g with the report interval of their last
// snapshot, which the link state needs.
const gatewaySelect = `SELECT g.id, g.name, g.blocked, g.last_heartbeat_at, g.created_at, s.report_interval_s
	FROM gateways g LEFT JOIN gateway_status s ON s.gateway_id = g.id`

func scanGateway(row pgx.Row) (domain.Gateway, error) {
	var (
		g        domain.Gateway
		interval *int32
	)
	err := row.Scan(&g.ID, &g.Name, &g.Blocked, &g.LastHeartbeatAt, &g.CreatedAt, &interval)
	if interval != nil {
		g.ReportInterval = time.Duration(*interval) * time.Second
	}
	return g, err
}

// Create implements storage.GatewayRepository.
func (r *Gateways) Create(ctx context.Context, g domain.Gateway, keyHash []byte) (domain.Gateway, error) {
	var out domain.Gateway
	err := r.retry.Do(ctx, func(ctx context.Context) (err error) {
		out, err = scanGateway(r.db.QueryRow(ctx,
			`INSERT INTO gateways (name, key_hash, blocked) VALUES ($1, $2, $3)
			 RETURNING id, name, blocked, last_heartbeat_at, created_at, NULL::integer`,
			g.Name, keyHash, g.Blocked))
		return err
	})
	if err != nil {
		return domain.Gateway{}, fmt.Errorf("create gateway: %w", mapError(err))
	}
	return out, nil
}

// List implements storage.GatewayRepository.
func (r *Gateways) List(ctx context.Context) ([]domain.Gateway, error) {
	var list []domain.Gateway
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		rows, err := r.db.Query(ctx, gatewaySelect+` ORDER BY g.id`)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Gateway, error) {
			return scanGateway(row)
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list gateways: %w", mapError(err))
	}
	if list == nil {
		list = []domain.Gateway{}
	}
	return list, nil
}

// ByKeyHash implements storage.GatewayRepository.
func (r *Gateways) ByKeyHash(ctx context.Context, keyHash []byte) (domain.Gateway, error) {
	var g domain.Gateway
	err := r.retry.Do(ctx, func(ctx context.Context) (err error) {
		g, err = scanGateway(r.db.QueryRow(ctx,
			gatewaySelect+` WHERE g.key_hash = $1`, keyHash))
		return err
	})
	if err != nil {
		return domain.Gateway{}, fmt.Errorf("gateway by key: %w", mapError(err))
	}
	return g, nil
}

// SetBlocked implements storage.GatewayRepository.
func (r *Gateways) SetBlocked(ctx context.Context, id int64, blocked bool) (domain.Gateway, error) {
	var g domain.Gateway
	err := r.retry.Do(ctx, func(ctx context.Context) (err error) {
		g, err = scanGateway(r.db.QueryRow(ctx,
			`WITH g AS (UPDATE gateways SET blocked = $2 WHERE id = $1 RETURNING *)
			 SELECT g.id, g.name, g.blocked, g.last_heartbeat_at, g.created_at, s.report_interval_s
			 FROM g LEFT JOIN gateway_status s ON s.gateway_id = g.id`, id, blocked))
		return err
	})
	if err != nil {
		return domain.Gateway{}, fmt.Errorf("set gateway %d blocked=%v: %w", id, blocked, mapError(err))
	}
	return g, nil
}

// ApplyHeartbeat implements storage.GatewayRepository with one statement of
// two data-modifying CTEs (spec п. 6.1, 10.3): touch moves last_heartbeat_at
// and locks the gateway row, so heartbeats of one gateway apply one after
// another; up inserts or replaces the snapshot only where the rules allow.
// No read before the write, no race.
func (r *Gateways) ApplyHeartbeat(ctx context.Context, id int64, hb domain.Heartbeat) (bool, error) {
	var found, applied int
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		return r.db.QueryRow(ctx, `
			WITH touch AS (
			    UPDATE gateways SET last_heartbeat_at = now() WHERE id = $1 RETURNING id
			), up AS (
			    INSERT INTO gateway_status (gateway_id, boot_id, seq, sent_at, report_interval_s,
			        uptime_s, buffered_readings, devices_heard,
			        readings_collected, batches_sent, send_errors, send_retries,
			        mem_total_bytes, mem_free_bytes, cpu_pct, disk_free_bytes,
			        heap_alloc_bytes, goroutines, received_at)
			    SELECT id, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, now()
			    FROM touch
			    ON CONFLICT (gateway_id) DO UPDATE SET
			        boot_id = EXCLUDED.boot_id, seq = EXCLUDED.seq, sent_at = EXCLUDED.sent_at,
			        report_interval_s = EXCLUDED.report_interval_s, uptime_s = EXCLUDED.uptime_s,
			        buffered_readings = EXCLUDED.buffered_readings, devices_heard = EXCLUDED.devices_heard,
			        readings_collected = EXCLUDED.readings_collected, batches_sent = EXCLUDED.batches_sent,
			        send_errors = EXCLUDED.send_errors, send_retries = EXCLUDED.send_retries,
			        mem_total_bytes = EXCLUDED.mem_total_bytes, mem_free_bytes = EXCLUDED.mem_free_bytes,
			        cpu_pct = EXCLUDED.cpu_pct, disk_free_bytes = EXCLUDED.disk_free_bytes,
			        heap_alloc_bytes = EXCLUDED.heap_alloc_bytes, goroutines = EXCLUDED.goroutines,
			        received_at = EXCLUDED.received_at
			    WHERE (gateway_status.boot_id = EXCLUDED.boot_id AND EXCLUDED.seq > gateway_status.seq)
			       OR (gateway_status.boot_id <> EXCLUDED.boot_id AND EXCLUDED.sent_at > gateway_status.sent_at)
			    RETURNING 1
			)
			SELECT (SELECT count(*) FROM touch), (SELECT count(*) FROM up)`,
			// pgx encodes the unsigned values into bigint and integer and
			// refuses any out of range; Validate has already checked them.
			id, hb.BootID, hb.Seq, hb.SentAt, hb.ReportIntervalS,
			hb.UptimeS, hb.BufferedReadings, hb.DevicesHeard,
			hb.Totals.ReadingsCollected, hb.Totals.BatchesSent,
			hb.Totals.SendErrors, hb.Totals.SendRetries,
			hb.Host.MemTotalBytes, hb.Host.MemFreeBytes, hb.Host.CPUPct,
			hb.Host.DiskFreeBytes, hb.Runtime.HeapAllocBytes, hb.Runtime.Goroutines,
		).Scan(&found, &applied)
	})
	if err != nil {
		return false, fmt.Errorf("apply heartbeat of gateway %d: %w", id, mapError(err))
	}
	if found == 0 {
		return false, fmt.Errorf("apply heartbeat of gateway %d: %w", id, domain.ErrNotFound)
	}
	return applied == 1, nil
}

// statusColumns are the gateway_status columns in scanStatus order.
const statusColumns = `boot_id::text, seq, sent_at, report_interval_s, uptime_s, buffered_readings, devices_heard,
	readings_collected, batches_sent, send_errors, send_retries,
	mem_total_bytes, mem_free_bytes, cpu_pct, disk_free_bytes, heap_alloc_bytes, goroutines, received_at`

// statusDest returns scan destinations for statusColumns. pgx scans bigint
// and integer straight into the unsigned fields, checking the range; the
// columns are non-negative by their CHECKs.
func statusDest(st *domain.GatewayStatus) []any {
	h := &st.Heartbeat
	return []any{&h.BootID, &h.Seq, &h.SentAt, &h.ReportIntervalS, &h.UptimeS, &h.BufferedReadings, &h.DevicesHeard,
		&h.Totals.ReadingsCollected, &h.Totals.BatchesSent, &h.Totals.SendErrors, &h.Totals.SendRetries,
		&h.Host.MemTotalBytes, &h.Host.MemFreeBytes, &h.Host.CPUPct, &h.Host.DiskFreeBytes,
		&h.Runtime.HeapAllocBytes, &h.Runtime.Goroutines, &st.ReceivedAt}
}

// Status implements storage.GatewayRepository.
func (r *Gateways) Status(ctx context.Context, id int64) (domain.GatewayStatus, error) {
	var st domain.GatewayStatus
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		st = domain.GatewayStatus{}
		return r.db.QueryRow(ctx, `SELECT `+statusColumns+` FROM gateway_status WHERE gateway_id = $1`, id).
			Scan(statusDest(&st)...)
	})
	if err != nil {
		return domain.GatewayStatus{}, fmt.Errorf("status of gateway %d: %w", id, mapError(err))
	}
	return st, nil
}
