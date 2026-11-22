package memory

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

var _ storage.DeviceRepository = (*Devices)(nil)

// Devices is an in-memory storage.DeviceRepository over the devices and
// readings of a Readings store; users and meter types resolve the owner
// and the subtype on approval. Approval keeps the subtype code, unit and
// owner login on the device: none of them can change later.
type Devices struct {
	r     *Readings
	users *Users
	types *MeterTypes
}

// NewDevices returns a repository over the given stores.
func NewDevices(r *Readings, users *Users, types *MeterTypes) *Devices {
	return &Devices{r: r, users: users, types: types}
}

// byID finds a device; the caller holds r.mu.
func (d *Devices) byID(id int64) (*domain.Device, bool) {
	for _, dev := range d.r.devices {
		if dev.ID == id {
			return dev, true
		}
	}
	return nil, false
}

// List implements storage.DeviceRepository.
func (d *Devices) List(_ context.Context, f storage.DeviceFilter) ([]domain.Device, error) {
	d.r.mu.Lock()
	defer d.r.mu.Unlock()
	out := []domain.Device{}
	for _, dev := range d.r.devices {
		if (f.OwnerID == nil || (dev.OwnerID != nil && *dev.OwnerID == *f.OwnerID)) &&
			(f.Status == "" || dev.Status == f.Status) {
			out = append(out, d.withState(dev))
		}
	}
	slices.SortFunc(out, func(a, b domain.Device) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

// ByID implements storage.DeviceRepository.
func (d *Devices) ByID(_ context.Context, id int64, ownerID *int64) (domain.Device, error) {
	d.r.mu.Lock()
	defer d.r.mu.Unlock()
	dev, ok := d.byID(id)
	if !ok || (ownerID != nil && (dev.OwnerID == nil || *dev.OwnerID != *ownerID)) {
		return domain.Device{}, domain.ErrNotFound
	}
	return d.withState(dev), nil
}

// withState copies the device with its stored state; the caller holds r.mu.
func (d *Devices) withState(dev *domain.Device) domain.Device {
	out := *dev
	if rec, ok := d.r.states[dev.ID]; ok {
		out.State = &rec
	}
	return out
}

// Approve implements storage.DeviceRepository. The subtype and the owner are
// looked up before taking the lock: neither is ever deleted.
func (d *Devices) Approve(ctx context.Context, id int64, a domain.Approval) (domain.Device, error) {
	subtype, subErr := d.subtype(ctx, a.SubtypeCode)
	owner, ownerErr := d.users.ByLogin(ctx, a.OwnerLogin)
	if ownerErr == nil && owner.Role != domain.RoleCustomer {
		ownerErr = domain.ErrNotFound
	}

	d.r.mu.Lock()
	defer d.r.mu.Unlock()
	dev, ok := d.byID(id)
	switch {
	case !ok:
		return domain.Device{}, domain.ErrNotFound
	case dev.Status != domain.DevicePending:
		_, _, err := domain.Transition(dev.Status, domain.ActionApprove)
		return domain.Device{}, err
	case subErr != nil:
		return domain.Device{}, badSubtype(a.SubtypeCode, subErr)
	case ownerErr != nil:
		return domain.Device{}, badOwner(a.OwnerLogin, ownerErr)
	}
	now := time.Now().UTC()
	initial := a.InitialValue
	dev.Status = domain.DeviceActive
	dev.SubtypeID, dev.SubtypeCode, dev.Unit = &subtype.ID, subtype.Code, subtype.Unit
	dev.OwnerID, dev.OwnerLogin = &owner.ID, owner.Login
	dev.Address = a.Address
	dev.InitialValue = &initial
	dev.ActivatedAt = &now
	return d.withState(dev), nil
}

func (d *Devices) subtype(ctx context.Context, code string) (domain.MeterSubtype, error) {
	types, err := d.types.List(ctx)
	if err != nil {
		return domain.MeterSubtype{}, err
	}
	for _, t := range types {
		for _, s := range t.Subtypes {
			if s.Code == code {
				return s, nil
			}
		}
	}
	return domain.MeterSubtype{}, domain.ErrNotFound
}

func badSubtype(code string, err error) error {
	if errors.Is(err, domain.ErrNotFound) {
		return domain.BadReferencef("unknown subtype_code %q", code)
	}
	return err
}

func badOwner(login string, err error) error {
	if errors.Is(err, domain.ErrNotFound) {
		return domain.BadReferencef("owner_login %q is not a registered customer", login)
	}
	return err
}

// SetStatus implements storage.DeviceRepository.
func (d *Devices) SetStatus(_ context.Context, id int64, from, to domain.DeviceStatus) (domain.Device, error) {
	d.r.mu.Lock()
	defer d.r.mu.Unlock()
	dev, ok := d.byID(id)
	switch {
	case !ok:
		return domain.Device{}, domain.ErrNotFound
	case dev.Status != from:
		return domain.Device{}, domain.WrongStatusf("the device is %s, not %s", dev.Status, from)
	}
	dev.Status = to
	return d.withState(dev), nil
}

// Readings implements storage.DeviceRepository.
func (d *Devices) Readings(_ context.Context, id int64, from, to time.Time) ([]domain.Reading, error) {
	d.r.mu.Lock()
	defer d.r.mu.Unlock()
	out := []domain.Reading{}
	for _, rd := range d.r.readings[id] { // in time order
		if !rd.MeasuredAt.Before(from) && rd.MeasuredAt.Before(to) {
			out = append(out, rd)
		}
	}
	return out, nil
}

// ValuesBefore implements storage.DeviceRepository.
func (d *Devices) ValuesBefore(_ context.Context, id int64, ts []time.Time) ([]*domain.Value, error) {
	d.r.mu.Lock()
	defer d.r.mu.Unlock()
	rs := d.r.readings[id]
	out := make([]*domain.Value, len(ts))
	for i, t := range ts {
		for j := len(rs) - 1; j >= 0; j-- {
			if rs[j].MeasuredAt.Before(t) && !rs[j].IsDecrease {
				v := rs[j].Value
				out[i] = &v
				break
			}
		}
	}
	return out, nil
}
