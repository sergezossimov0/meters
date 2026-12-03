package memory

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

var _ storage.AnomalyRepository = (*Anomalies)(nil)

// Anomalies is an in-memory storage.AnomalyRepository over the anomalies,
// devices, readings and batches of a Readings store.
type Anomalies struct {
	r *Readings
}

// NewAnomalies returns a repository over r.
func NewAnomalies(r *Readings) *Anomalies { return &Anomalies{r: r} }

// List implements storage.AnomalyRepository.
func (a *Anomalies) List(_ context.Context, f storage.AnomalyFilter) ([]domain.Anomaly, error) {
	a.r.mu.Lock()
	defer a.r.mu.Unlock()
	byID := a.r.devicesByID()
	out := []domain.Anomaly{}
	for _, an := range a.r.anomalies {
		d := byID[an.DeviceID]
		if (f.OwnerID != nil && (d.OwnerID == nil || *d.OwnerID != *f.OwnerID)) ||
			(f.DeviceID != nil && an.DeviceID != *f.DeviceID) || (f.Status != "" && an.Status != f.Status) {
			continue
		}
		an.Serial = d.Serial
		out = append(out, an)
	}
	slices.SortFunc(out, func(x, y domain.Anomaly) int {
		if c := y.StartedAt.Compare(x.StartedAt); c != 0 {
			return c
		}
		return cmp.Compare(y.ID, x.ID)
	})
	return out[:min(len(out), storage.MaxAnomalies)], nil
}

// Resolve implements storage.AnomalyRepository.
func (a *Anomalies) Resolve(_ context.Context, id int64) (domain.Anomaly, error) {
	a.r.mu.Lock()
	defer a.r.mu.Unlock()
	i := int(id - 1) // IDs are positions from 1
	if id < 1 || i >= len(a.r.anomalies) {
		return domain.Anomaly{}, domain.ErrNotFound
	}
	an := &a.r.anomalies[i]
	if an.Status == domain.AnomalyOpen {
		now := time.Now().UTC()
		an.Status, an.ResolvedAt = domain.AnomalyResolved, &now
	}
	out := *an
	out.Serial = a.r.devicesByID()[an.DeviceID].Serial
	return out, nil
}

// OpenNoData implements storage.AnomalyRepository.
func (a *Anomalies) OpenNoData(_ context.Context, cutoff time.Time) (int, error) {
	a.r.mu.Lock()
	defer a.r.mu.Unlock()
	before := len(a.r.anomalies)
	var changes []domain.AnomalyChange
	for _, d := range a.r.devices {
		if d.Status != domain.DeviceActive || d.ActivatedAt == nil {
			continue
		}
		last := *d.ActivatedAt
		if rs := a.r.readings[d.ID]; len(rs) > 0 {
			last = rs[len(rs)-1].MeasuredAt
		}
		if last.Before(cutoff) {
			changes = append(changes, domain.NoDataChange(d.ID, last))
		}
	}
	a.r.applyChanges(changes, time.Now().UTC())
	return len(a.r.anomalies) - before, nil
}

// DeleteBatchesBefore implements storage.AnomalyRepository.
func (a *Anomalies) DeleteBatchesBefore(_ context.Context, t time.Time) (int, error) {
	a.r.mu.Lock()
	defer a.r.mu.Unlock()
	n := 0
	for k, rec := range a.r.batches {
		if rec.created.Before(t) {
			delete(a.r.batches, k)
			n++
		}
	}
	return n, nil
}

// devicesByID indexes the devices; the caller holds r.mu.
func (r *Readings) devicesByID() map[int64]*domain.Device {
	out := make(map[int64]*domain.Device, len(r.devices))
	for _, d := range r.devices {
		out[d.ID] = d
	}
	return out
}
