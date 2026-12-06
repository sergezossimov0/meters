package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/retry"
	"github.com/sergezossimov0/meters/internal/storage"
)

var (
	_ storage.TariffRepository  = (*Tariffs)(nil)
	_ storage.BillingRepository = (*Billing)(nil)
)

// dayLayout passes calendar dates to PostgreSQL as text: a time.Time would
// be converted by its location.
const dayLayout = "2006-01-02"

// Tariffs is the PostgreSQL storage.TariffRepository. Prices travel as text
// to and from numeric, like reading values: no float on the way.
//
// A repeated Create may answer ErrConflict for the tariff that the lost
// attempt did store: the connection broke after the commit.
type Tariffs struct {
	db    *pgxpool.Pool
	retry retry.Retrier
}

// NewTariffs returns a repository over pool; log receives retry warnings.
func NewTariffs(pool *pgxpool.Pool, log *zap.Logger) *Tariffs {
	return &Tariffs{db: pool, retry: newRetrier(log)}
}

// Create implements storage.TariffRepository with one statement: the
// subtype is looked up in it, so no row back means an unknown subtype.
func (r *Tariffs) Create(ctx context.Context, t domain.Tariff) (domain.Tariff, error) {
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		return r.db.QueryRow(ctx, `
			WITH ins AS (
			    INSERT INTO tariffs (subtype_id, price, valid_from)
			    SELECT id, $2::numeric, $3::date FROM meter_subtypes WHERE code = $1
			    RETURNING id, subtype_id)
			SELECT ins.id, s.unit FROM ins JOIN meter_subtypes s ON s.id = ins.subtype_id`,
			t.SubtypeCode, t.Price.String(), t.ValidFrom.Format(dayLayout),
		).Scan(&t.ID, &t.Unit)
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return domain.Tariff{}, domain.BadReferencef("unknown subtype_code %q", t.SubtypeCode)
	case err != nil:
		return domain.Tariff{}, fmt.Errorf("create tariff: %w", mapError(err))
	}
	return t, nil
}

// List implements storage.TariffRepository.
func (r *Tariffs) List(ctx context.Context, subtypeCode string) ([]domain.Tariff, error) {
	var out []domain.Tariff
	err := r.retry.Do(ctx, func(ctx context.Context) error {
		rows, err := r.db.Query(ctx, `
			SELECT t.id, s.code, s.unit, t.price::text, t.valid_from
			FROM tariffs t JOIN meter_subtypes s ON s.id = t.subtype_id
			WHERE $1 = '' OR s.code = $1
			ORDER BY s.code, t.valid_from`, subtypeCode)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Tariff, error) {
			var (
				t     domain.Tariff
				price string
			)
			if err := row.Scan(&t.ID, &t.SubtypeCode, &t.Unit, &price, &t.ValidFrom); err != nil {
				return domain.Tariff{}, err
			}
			p, err := decimal.NewFromString(price)
			if err != nil {
				return domain.Tariff{}, fmt.Errorf("price %q: %w", price, err)
			}
			t.Price = p
			return t, nil
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list tariffs: %w", mapError(err))
	}
	if out == nil {
		out = []domain.Tariff{}
	}
	return out, nil
}

// Billing is the PostgreSQL storage.BillingRepository.
type Billing struct {
	db    *pgxpool.Pool
	retry retry.Retrier
}

// NewBilling returns a repository over pool; log receives retry warnings.
func NewBilling(pool *pgxpool.Pool, log *zap.Logger) *Billing {
	return &Billing{db: pool, retry: newRetrier(log)}
}

// MonthSources implements storage.BillingRepository with one query: each
// subquery is a short index scan — readings backwards by the primary key
// (device_id, measured_at), tariffs by UNIQUE (subtype_id, valid_from).
func (b *Billing) MonthSources(ctx context.Context, owner *int64, from, to, firstDay time.Time) ([]domain.BillSource, error) {
	var out []domain.BillSource
	err := b.retry.Do(ctx, func(ctx context.Context) error {
		rows, err := b.db.Query(ctx, `
			SELECT d.id, d.serial, u.login, s.code, s.unit, d.initial_value::text, d.activated_at,
			       (SELECT r.value::text FROM readings r
			        WHERE r.device_id = d.id AND NOT r.is_decrease AND r.measured_at < $2
			        ORDER BY r.measured_at DESC LIMIT 1),
			       (SELECT r.value::text FROM readings r
			        WHERE r.device_id = d.id AND NOT r.is_decrease AND r.measured_at < $3
			        ORDER BY r.measured_at DESC LIMIT 1),
			       (SELECT t.price::text FROM tariffs t
			        WHERE t.subtype_id = d.subtype_id AND t.valid_from <= $4::date
			        ORDER BY t.valid_from DESC LIMIT 1),
			       EXISTS (SELECT 1 FROM anomalies a
			               WHERE a.device_id = d.id AND a.code = 'no_data'
			                 AND a.started_at < $3 AND (a.resolved_at IS NULL OR a.resolved_at > $2)),
			       EXISTS (SELECT 1 FROM anomalies a
			               WHERE a.device_id = d.id AND a.code = 'decrease'
			                 AND a.started_at < $3 AND (a.resolved_at IS NULL OR a.resolved_at > $2))
			FROM devices d
			JOIN users u ON u.id = d.owner_id
			JOIN meter_subtypes s ON s.id = d.subtype_id
			WHERE d.activated_at < $3 AND ($1::bigint IS NULL OR d.owner_id = $1)
			ORDER BY d.id`,
			owner, from, to, firstDay.Format(dayLayout))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.BillSource, error) { return scanBillSource(row) })
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("month sources: %w", mapError(err))
	}
	if out == nil {
		out = []domain.BillSource{}
	}
	return out, nil
}

func scanBillSource(row pgx.Row) (domain.BillSource, error) {
	var (
		s                   domain.BillSource
		initial             string
		atFrom, atTo, price *string
	)
	err := row.Scan(&s.DeviceID, &s.Serial, &s.OwnerLogin, &s.SubtypeCode, &s.Unit, &initial, &s.ActivatedAt,
		&atFrom, &atTo, &price, &s.NoData, &s.Decrease)
	if err != nil {
		return domain.BillSource{}, err
	}
	if s.InitialValue, err = domain.ParseValue(initial); err != nil {
		return domain.BillSource{}, fmt.Errorf("initial_value %q: %w", initial, err)
	}
	if s.AtFrom, err = optValue(atFrom); err != nil {
		return domain.BillSource{}, err
	}
	if s.AtTo, err = optValue(atTo); err != nil {
		return domain.BillSource{}, err
	}
	if price != nil {
		p, err := decimal.NewFromString(*price)
		if err != nil {
			return domain.BillSource{}, fmt.Errorf("price %q: %w", *price, err)
		}
		s.Price = &p
	}
	return s, nil
}

func optValue(s *string) (*domain.Value, error) {
	if s == nil {
		return nil, nil
	}
	v, err := domain.ParseValue(*s)
	if err != nil {
		return nil, fmt.Errorf("reading value %q: %w", *s, err)
	}
	return &v, nil
}
