package memory

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

var (
	_ storage.TariffRepository  = (*Tariffs)(nil)
	_ storage.BillingRepository = (*Billing)(nil)
)

// Tariffs is an in-memory storage.TariffRepository; subtypes come from
// types.
type Tariffs struct {
	types   *MeterTypes
	mu      sync.Mutex
	tariffs []domain.Tariff // IDs from 1
}

// NewTariffs returns an empty repository over the catalogue types.
func NewTariffs(types *MeterTypes) *Tariffs { return &Tariffs{types: types} }

// Create implements storage.TariffRepository. The subtype is looked up
// before taking the lock: subtypes are never deleted.
func (r *Tariffs) Create(ctx context.Context, t domain.Tariff) (domain.Tariff, error) {
	s, err := subtypeByCode(ctx, r.types, t.SubtypeCode)
	if err != nil {
		return domain.Tariff{}, badSubtype(t.SubtypeCode, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.ContainsFunc(r.tariffs, func(x domain.Tariff) bool {
		return x.SubtypeCode == t.SubtypeCode && x.ValidFrom.Equal(t.ValidFrom)
	}) {
		return domain.Tariff{}, domain.ErrConflict
	}
	t.ID = int64(len(r.tariffs) + 1)
	t.Unit = s.Unit
	r.tariffs = append(r.tariffs, t)
	return t, nil
}

// List implements storage.TariffRepository.
func (r *Tariffs) List(_ context.Context, subtypeCode string) ([]domain.Tariff, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []domain.Tariff{}
	for _, t := range r.tariffs {
		if subtypeCode == "" || t.SubtypeCode == subtypeCode {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b domain.Tariff) int {
		return cmp.Or(cmp.Compare(a.SubtypeCode, b.SubtypeCode), a.ValidFrom.Compare(b.ValidFrom))
	})
	return out, nil
}

// on returns the price of the subtype's latest tariff with ValidFrom <= day.
func (r *Tariffs) on(subtypeCode string, day time.Time) *decimal.Decimal {
	r.mu.Lock()
	defer r.mu.Unlock()
	var best *domain.Tariff
	for i, t := range r.tariffs {
		if t.SubtypeCode == subtypeCode && !t.ValidFrom.After(day) && (best == nil || t.ValidFrom.After(best.ValidFrom)) {
			best = &r.tariffs[i]
		}
	}
	if best == nil {
		return nil
	}
	p := best.Price
	return &p
}

// Billing is an in-memory storage.BillingRepository over the devices,
// readings and anomalies of a Readings store and the tariffs.
type Billing struct {
	r       *Readings
	tariffs *Tariffs
}

// NewBilling returns a repository over r and tariffs.
func NewBilling(r *Readings, tariffs *Tariffs) *Billing { return &Billing{r: r, tariffs: tariffs} }

// MonthSources implements storage.BillingRepository. Approval keeps the
// subtype code, unit and owner login on the device (see Devices).
func (b *Billing) MonthSources(_ context.Context, owner *int64, from, to, firstDay time.Time) ([]domain.BillSource, error) {
	b.r.mu.Lock()
	defer b.r.mu.Unlock()
	out := []domain.BillSource{}
	for _, d := range b.r.devices {
		if d.ActivatedAt == nil || !d.ActivatedAt.Before(to) || d.InitialValue == nil ||
			(owner != nil && (d.OwnerID == nil || *d.OwnerID != *owner)) {
			continue
		}
		s := domain.BillSource{
			DeviceID:     d.ID,
			Serial:       d.Serial,
			OwnerLogin:   d.OwnerLogin,
			SubtypeCode:  d.SubtypeCode,
			Unit:         d.Unit,
			InitialValue: *d.InitialValue,
			ActivatedAt:  *d.ActivatedAt,
			AtFrom:       b.r.valueBefore(d.ID, from),
			AtTo:         b.r.valueBefore(d.ID, to),
			Price:        b.tariffs.on(d.SubtypeCode, firstDay),
		}
		for _, a := range b.r.anomalies {
			if a.DeviceID != d.ID || !a.StartedAt.Before(to) || (a.ResolvedAt != nil && !a.ResolvedAt.After(from)) {
				continue
			}
			switch a.Code {
			case domain.AnomalyNoData:
				s.NoData = true
			case domain.AnomalyDecrease:
				s.Decrease = true
			}
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(x, y domain.BillSource) int { return cmp.Compare(x.DeviceID, y.DeviceID) })
	return out, nil
}

// valueBefore is the value of the device's last reading without the
// decrease flag measured before t, or nil; the caller holds r.mu.
func (r *Readings) valueBefore(id int64, t time.Time) *domain.Value {
	rs := r.readings[id] // in time order
	for j := len(rs) - 1; j >= 0; j-- {
		if rs[j].MeasuredAt.Before(t) && !rs[j].IsDecrease {
			v := rs[j].Value
			return &v
		}
	}
	return nil
}
