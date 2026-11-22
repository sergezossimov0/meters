package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

// MaxReadingsPeriod bounds GET /api/devices/{id}/readings: a year of hourly
// readings is about 8800 rows, small enough without paging.
const MaxReadingsPeriod = 366 * 24 * time.Hour

// statusRetries bounds how often a status change is tried again when the
// device changed between reading and writing it.
const statusRetries = 3

// Devices runs the device life cycle (spec п. 5) and reads devices,
// readings and consumption (spec п. 6.2, 8.2). An owner of nil means the
// admin, who sees every device; a customer sees only devices owned by them,
// and any other device is domain.ErrNotFound (spec п. 4: 404, not 403).
type Devices struct {
	repo storage.DeviceRepository
	loc  *time.Location // TIMEZONE: day and month boundaries
}

// NewDevices wires the service; loc is the TIMEZONE of the calculations.
func NewDevices(repo storage.DeviceRepository, loc *time.Location) *Devices {
	return &Devices{repo: repo, loc: loc}
}

// List returns the owner's devices, or all for the admin, optionally only
// those in status ("" — any). An unknown status is domain.ErrInvalid.
func (s *Devices) List(ctx context.Context, owner *int64, status string) ([]domain.Device, error) {
	st := domain.DeviceStatus(status)
	switch st {
	case "", domain.DevicePending, domain.DeviceActive, domain.DeviceBlocked, domain.DeviceRejected:
	default:
		return nil, domain.Invalidf("status must be pending, active, blocked or rejected")
	}
	list, err := s.repo.List(ctx, storage.DeviceFilter{OwnerID: owner, Status: st})
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	return list, nil
}

// Get returns a device visible to owner.
func (s *Devices) Get(ctx context.Context, id int64, owner *int64) (domain.Device, error) {
	d, err := s.repo.ByID(ctx, id, owner)
	if err != nil {
		return domain.Device{}, fmt.Errorf("get device %d: %w", id, err)
	}
	return d, nil
}

// Approve makes a pending device active (admin only). Errors:
// domain.ErrInvalid (400) for the input format, domain.ErrNotFound (404),
// domain.ErrWrongStatus (409) when not pending, domain.ErrBadReference
// (422) for an unknown subtype or an owner who is not a customer.
func (s *Devices) Approve(ctx context.Context, id int64, subtypeCode, ownerLogin, address, initialValue string) (domain.Device, error) {
	a, err := domain.NewApproval(subtypeCode, ownerLogin, address, initialValue)
	if err != nil {
		return domain.Device{}, err
	}
	d, err := s.repo.Approve(ctx, id, a)
	if err != nil {
		return domain.Device{}, fmt.Errorf("approve device %d: %w", id, err)
	}
	return d, nil
}

// Reject, Block and Unblock change the status (admin only). A device already
// in the target status is returned unchanged; a status the action does not
// apply to is domain.ErrWrongStatus (409).
func (s *Devices) Reject(ctx context.Context, id int64) (domain.Device, error) {
	return s.act(ctx, id, domain.ActionReject)
}

// Block stops accepting the device's readings (device_blocked).
func (s *Devices) Block(ctx context.Context, id int64) (domain.Device, error) {
	return s.act(ctx, id, domain.ActionBlock)
}

// Unblock makes a blocked device active again.
func (s *Devices) Unblock(ctx context.Context, id int64) (domain.Device, error) {
	return s.act(ctx, id, domain.ActionUnblock)
}

// act reads the device, decides by domain.Transition and writes only from
// the status it saw. If the device changed in between, it decides again.
func (s *Devices) act(ctx context.Context, id int64, action domain.DeviceAction) (domain.Device, error) {
	var err error
	for range statusRetries {
		var d domain.Device
		if d, err = s.repo.ByID(ctx, id, nil); err != nil {
			return domain.Device{}, fmt.Errorf("%s device %d: %w", action, id, err)
		}
		to, repeat, terr := domain.Transition(d.Status, action)
		switch {
		case terr != nil:
			return domain.Device{}, terr
		case repeat:
			return d, nil
		}
		if d, err = s.repo.SetStatus(ctx, id, d.Status, to); err == nil {
			return d, nil
		}
		if !errors.Is(err, domain.ErrWrongStatus) {
			break
		}
	}
	return domain.Device{}, fmt.Errorf("%s device %d: %w", action, id, err)
}

// Readings returns the device's readings with from <= measured_at < to.
// from and to are RFC 3339 and at most MaxReadingsPeriod apart.
func (s *Devices) Readings(ctx context.Context, id int64, owner *int64, from, to string) ([]domain.Reading, error) {
	f, err := parseTime("from", from)
	if err != nil {
		return nil, err
	}
	t, err := parseTime("to", to)
	if err != nil {
		return nil, err
	}
	switch {
	case !f.Before(t):
		return nil, domain.Invalidf("from must be before to")
	case t.Sub(f) > MaxReadingsPeriod:
		return nil, domain.Invalidf("the period must not exceed 366 days")
	}
	if _, err := s.Get(ctx, id, owner); err != nil {
		return nil, err
	}
	rs, err := s.repo.Readings(ctx, id, f, t)
	if err != nil {
		return nil, fmt.Errorf("readings of device %d: %w", id, err)
	}
	return rs, nil
}

func parseTime(field, s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, domain.Invalidf("%s must be a time in RFC 3339, e.g. 2026-10-01T00:00:00Z", field)
	}
	return t, nil
}

// ConsumptionReport is the device's consumption split by days or months.
type ConsumptionReport struct {
	Unit        string // "" for a device not yet approved
	Granularity domain.Granularity
	Periods     []domain.Period // boundaries in TIMEZONE
}

// Consumption computes the device's consumption over [from, to) by the
// formula of spec п. 8.2: the count at the end minus the count at the
// start of every period. from and to are dates YYYY-MM-DD in TIMEZONE. A
// device never approved has consumed nothing.
func (s *Devices) Consumption(ctx context.Context, id int64, owner *int64, from, to, granularity string) (ConsumptionReport, error) {
	g, err := domain.ParseGranularity(granularity)
	if err != nil {
		return ConsumptionReport{}, err
	}
	f, err := domain.ParseDate("from", from, s.loc)
	if err != nil {
		return ConsumptionReport{}, err
	}
	t, err := domain.ParseDate("to", to, s.loc)
	if err != nil {
		return ConsumptionReport{}, err
	}
	bounds, err := domain.Boundaries(f, t, g)
	if err != nil {
		return ConsumptionReport{}, err
	}
	d, err := s.Get(ctx, id, owner)
	if err != nil {
		return ConsumptionReport{}, err
	}

	counts := make([]domain.Value, len(bounds))
	if d.InitialValue != nil {
		before, err := s.repo.ValuesBefore(ctx, id, bounds)
		if err != nil {
			return ConsumptionReport{}, fmt.Errorf("consumption of device %d: %w", id, err)
		}
		for i, b := range bounds {
			counts[i] = domain.CountAt(*d.InitialValue, d.ActivatedAt, before[i], b)
		}
	}
	return ConsumptionReport{Unit: d.Unit, Granularity: g, Periods: domain.Consumption(bounds, counts)}, nil
}
