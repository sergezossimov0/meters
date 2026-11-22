package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/retry"
	"github.com/sergezossimov0/meters/internal/storage"
)

var _ storage.DeviceRepository = (*Devices)(nil)

// Devices is the PostgreSQL storage.DeviceRepository. Every operation is
// one statement (Approve and SetStatus read the result back with a second
// one), repeated on connection errors.
//
// A repeated Approve or SetStatus may answer ErrWrongStatus for a change
// that the lost attempt did commit: the connection broke after the commit.
// The device then is in the wanted status, which a reload shows.
type Devices struct {
	db    *pgxpool.Pool
	retry retry.Retrier
}

// NewDevices returns a repository over pool; log receives retry warnings.
func NewDevices(pool *pgxpool.Pool, log *zap.Logger) *Devices {
	return &Devices{db: pool, retry: newRetrier(log)}
}

const deviceSelect = `
	SELECT d.id, d.serial, d.model, d.status, d.subtype_id, s.code, s.unit, d.owner_id, u.login,
	       d.address, d.initial_value::text, d.gateway_id, d.created_at, d.activated_at,
	       st.battery_pct, st.rssi, st.error_codes, st.reported_at, st.updated_at
	FROM devices d
	LEFT JOIN meter_subtypes s ON s.id = d.subtype_id
	LEFT JOIN users u ON u.id = d.owner_id
	LEFT JOIN device_status st ON st.device_id = d.id`

func scanDevice(row pgx.Row) (domain.Device, error) {
	var (
		d                                   domain.Device
		code, unit, login, address, initial *string
		battery, rssi                       *int
		codes                               []string
		reported, updated                   *time.Time
	)
	err := row.Scan(&d.ID, &d.Serial, &d.Model, &d.Status, &d.SubtypeID, &code, &unit, &d.OwnerID, &login,
		&address, &initial, &d.GatewayID, &d.CreatedAt, &d.ActivatedAt,
		&battery, &rssi, &codes, &reported, &updated)
	if err != nil {
		return domain.Device{}, err
	}
	if reported != nil { // a device_status row exists
		if codes == nil {
			codes = []string{}
		}
		d.State = &domain.DeviceStateRecord{
			DeviceState: domain.DeviceState{BatteryPct: battery, RSSI: rssi, ErrorCodes: &codes},
			ReportedAt:  *reported, UpdatedAt: *updated,
		}
	}
	d.SubtypeCode, d.Unit, d.OwnerLogin, d.Address = deref(code), deref(unit), deref(login), deref(address)
	if initial != nil {
		v, err := domain.ParseValue(*initial)
		if err != nil {
			return domain.Device{}, fmt.Errorf("initial_value %q: %w", *initial, err)
		}
		d.InitialValue = &v
	}
	return d, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// List implements storage.DeviceRepository.
func (r *Devices) List(ctx context.Context, f storage.DeviceFilter) ([]domain.Device, error) {
	var out []domain.Device
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		rows, err := r.db.Query(ctx, deviceSelect+`
			WHERE ($1::bigint IS NULL OR d.owner_id = $1) AND ($2 = '' OR d.status = $2)
			ORDER BY d.id`, f.OwnerID, string(f.Status))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Device, error) { return scanDevice(row) })
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", mapError(err))
	}
	if out == nil {
		out = []domain.Device{}
	}
	return out, nil
}

// ByID implements storage.DeviceRepository.
func (r *Devices) ByID(ctx context.Context, id int64, ownerID *int64) (domain.Device, error) {
	var d domain.Device
	err := r.retry.Do(ctx, func(ctx context.Context) (err error) {
		d, err = scanDevice(r.db.QueryRow(ctx, deviceSelect+`
			WHERE d.id = $1 AND ($2::bigint IS NULL OR d.owner_id = $2)`, id, ownerID))
		return err
	})
	if err != nil {
		return domain.Device{}, fmt.Errorf("device %d: %w", id, mapError(err))
	}
	return d, nil
}

// Approve implements storage.DeviceRepository with one conditional UPDATE:
// it changes the device only while it is pending and both the subtype and
// the owner exist, so it races neither another approval nor an ingest
// (which locks the device row). The same statement reports why nothing
// changed.
func (r *Devices) Approve(ctx context.Context, id int64, a domain.Approval) (domain.Device, error) {
	var (
		updated, hasSubtype, hasOwner bool
		status                        *domain.DeviceStatus
	)
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		return r.db.QueryRow(ctx, `
			WITH s AS (SELECT id FROM meter_subtypes WHERE code = $2),
			     o AS (SELECT id FROM users WHERE login = $3 AND role = 'customer'),
			     up AS (
			         UPDATE devices SET status = 'active', subtype_id = (SELECT id FROM s),
			             owner_id = (SELECT id FROM o), address = $4, initial_value = $5::numeric,
			             activated_at = now()
			         WHERE id = $1 AND status = 'pending' AND EXISTS (SELECT 1 FROM s) AND EXISTS (SELECT 1 FROM o)
			         RETURNING id)
			SELECT EXISTS (SELECT 1 FROM up), (SELECT status FROM devices WHERE id = $1),
			       EXISTS (SELECT 1 FROM s), EXISTS (SELECT 1 FROM o)`,
			id, a.SubtypeCode, a.OwnerLogin, a.Address, a.InitialValue.String(),
		).Scan(&updated, &status, &hasSubtype, &hasOwner)
	})
	if err != nil {
		return domain.Device{}, fmt.Errorf("approve device %d: %w", id, mapError(err))
	}
	switch {
	case updated:
		return r.ByID(ctx, id, nil)
	case status == nil:
		return domain.Device{}, fmt.Errorf("approve device %d: %w", id, domain.ErrNotFound)
	case *status != domain.DevicePending:
		_, _, err := domain.Transition(*status, domain.ActionApprove)
		return domain.Device{}, err
	case !hasSubtype:
		return domain.Device{}, domain.BadReferencef("unknown subtype_code %q", a.SubtypeCode)
	case !hasOwner:
		return domain.Device{}, domain.BadReferencef("owner_login %q is not a registered customer", a.OwnerLogin)
	}
	// Pending in the statement's snapshot, but changed by a parallel
	// request before the UPDATE got the row: report what it is now.
	d, err := r.ByID(ctx, id, nil)
	if err != nil {
		return domain.Device{}, err
	}
	if _, _, err := domain.Transition(d.Status, domain.ActionApprove); err != nil {
		return domain.Device{}, err
	}
	return domain.Device{}, domain.WrongStatusf("the device changed while approving")
}

// SetStatus implements storage.DeviceRepository with a conditional UPDATE.
func (r *Devices) SetStatus(ctx context.Context, id int64, from, to domain.DeviceStatus) (domain.Device, error) {
	var (
		updated bool
		status  *domain.DeviceStatus
	)
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		return r.db.QueryRow(ctx, `
			WITH up AS (UPDATE devices SET status = $3 WHERE id = $1 AND status = $2 RETURNING id)
			SELECT EXISTS (SELECT 1 FROM up), (SELECT status FROM devices WHERE id = $1)`,
			id, from, to).Scan(&updated, &status)
	})
	if err != nil {
		return domain.Device{}, fmt.Errorf("set device %d status %s: %w", id, to, mapError(err))
	}
	switch {
	case updated:
		return r.ByID(ctx, id, nil)
	case status == nil:
		return domain.Device{}, fmt.Errorf("set device %d status: %w", id, domain.ErrNotFound)
	}
	return domain.Device{}, domain.WrongStatusf("the device is no longer %s", from)
}

// Readings implements storage.DeviceRepository.
func (r *Devices) Readings(ctx context.Context, id int64, from, to time.Time) ([]domain.Reading, error) {
	var out []domain.Reading
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		rows, err := r.db.Query(ctx, `
			SELECT measured_at, value::text, is_decrease FROM readings
			WHERE device_id = $1 AND measured_at >= $2 AND measured_at < $3
			ORDER BY measured_at`, id, from, to)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Reading, error) {
			var (
				rd domain.Reading
				v  string
			)
			if err := row.Scan(&rd.MeasuredAt, &v, &rd.IsDecrease); err != nil {
				return rd, err
			}
			var err error
			rd.Value, err = domain.ParseValue(v)
			return rd, err
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("readings of device %d: %w", id, mapError(err))
	}
	if out == nil {
		out = []domain.Reading{}
	}
	return out, nil
}

// ValuesBefore implements storage.DeviceRepository in one query: for every
// moment, the newest unflagged reading before it, found by the primary key
// (device_id, measured_at) backwards.
func (r *Devices) ValuesBefore(ctx context.Context, id int64, ts []time.Time) ([]*domain.Value, error) {
	out := make([]*domain.Value, len(ts))
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		rows, err := r.db.Query(ctx, `
			SELECT b.i, r.value::text
			FROM unnest($2::timestamptz[]) WITH ORDINALITY AS b (t, i)
			CROSS JOIN LATERAL (
			    SELECT value FROM readings
			    WHERE device_id = $1 AND measured_at < b.t AND NOT is_decrease
			    ORDER BY measured_at DESC LIMIT 1) r`, id, ts)
		if err != nil {
			return err
		}
		defer rows.Close()
		clear(out)
		for rows.Next() {
			var (
				i int
				v string
			)
			if err := rows.Scan(&i, &v); err != nil {
				return err
			}
			val, err := domain.ParseValue(v)
			if err != nil {
				return err
			}
			if i < 1 || i > len(out) {
				return errors.New("ordinality out of range")
			}
			out[i-1] = &val
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("values of device %d: %w", id, mapError(err))
	}
	return out, nil
}
