// Package storage declares the repositories the services depend on.
// Implementations: postgres (production) and memory (unit tests).
// Repositories store what they are given: validation is the services' job.
// Errors are reported as domain.ErrNotFound / domain.ErrConflict.
package storage

import (
	"context"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
)

// UserRepository keeps accounts.
type UserRepository interface {
	// Create stores u and returns it with ID and CreatedAt set.
	// A taken login gives domain.ErrConflict.
	Create(ctx context.Context, u domain.User) (domain.User, error)
	// ByLogin finds a user by the (already normalized) login.
	ByLogin(ctx context.Context, login string) (domain.User, error)
	// ByID finds a user by ID.
	ByID(ctx context.Context, id int64) (domain.User, error)
}

// MeterTypeRepository keeps the reference data of meter types and subtypes.
type MeterTypeRepository interface {
	// List returns all types ordered by code, each with its subtypes ordered
	// by code. An empty catalogue is an empty, non-nil slice.
	List(ctx context.Context) ([]domain.MeterType, error)
	// CreateType stores a type; a taken code gives domain.ErrConflict.
	CreateType(ctx context.Context, t domain.MeterType) (domain.MeterType, error)
	// CreateSubtype stores a subtype of the type with typeCode. An unknown
	// type gives domain.ErrNotFound, a taken subtype code domain.ErrConflict.
	CreateSubtype(ctx context.Context, typeCode string, s domain.MeterSubtype) (domain.MeterSubtype, error)
}

// GatewayRepository keeps gateways. The API key itself is never passed here,
// only its sha256.
type GatewayRepository interface {
	// Create stores g with keyHash and returns it with ID and CreatedAt set.
	// A taken keyHash gives domain.ErrConflict.
	Create(ctx context.Context, g domain.Gateway, keyHash []byte) (domain.Gateway, error)
	// List returns all gateways ordered by ID; none is an empty, non-nil slice.
	List(ctx context.Context) ([]domain.Gateway, error)
	// ByKeyHash finds the gateway whose key has this sha256.
	ByKeyHash(ctx context.Context, keyHash []byte) (domain.Gateway, error)
	// SetBlocked sets the flag and returns the gateway; setting the current
	// value again is not an error. An unknown id gives domain.ErrNotFound.
	SetBlocked(ctx context.Context, id int64, blocked bool) (domain.Gateway, error)
	// ApplyHeartbeat stores a checked snapshot by the rules of spec п. 6.1
	// in one atomic step: the first one, a higher seq of the same boot_id or
	// a later sent_at of another boot_id replaces the stored snapshot
	// (applied = true); anything else is a repeat or late and is dropped.
	// last_heartbeat_at moves in both cases. An unknown id gives
	// domain.ErrNotFound.
	ApplyHeartbeat(ctx context.Context, id int64, hb domain.Heartbeat) (applied bool, err error)
	// Status returns the last applied snapshot. No snapshot or no gateway
	// gives domain.ErrNotFound.
	Status(ctx context.Context, id int64) (domain.GatewayStatus, error)
}

// OverviewRepository reads the summary for the status page.
type OverviewRepository interface {
	// Overview returns all gateways with their snapshots, the number of
	// devices by status and of readings received within the last window.
	// The window is measured by the storage's own clock: received_at is set
	// by the database, whose clock may differ from the server's.
	Overview(ctx context.Context, window time.Duration) (domain.Overview, error)
}

// ReadingRepository stores readings from gateways.
type ReadingRepository interface {
	// IngestBatch processes a checked batch from the gateway atomically
	// (spec п. 6.1, 10.3):
	//   - a batch_id already processed for this gateway returns the stored
	//     result with replayed = true and changes nothing;
	//   - unknown serials become pending devices with the model from b;
	//   - readings of non-active devices are rejected (domain.DeviceRejection);
	//   - readings of active devices go through domain.Classify: duplicates
	//     are counted, the rest stored with the decrease flag.
	// rejected are the rejections found while checking b; they become part of
	// the stored result so a replay answers exactly the same.
	IngestBatch(ctx context.Context, gatewayID int64, b domain.Batch, rejected []domain.Rejected) (res domain.BatchResult, replayed bool, err error)
}

// DeviceFilter narrows DeviceRepository.List; zero fields do not filter.
type DeviceFilter struct {
	OwnerID *int64              // only this owner's devices
	Status  domain.DeviceStatus // only devices in this status
}

// DeviceRepository keeps the devices' life cycle and reads their readings
// (spec п. 5, 6.2, 8.2). Devices themselves appear through
// ReadingRepository.IngestBatch. Reads fill SubtypeCode, Unit, OwnerLogin
// and State.
type DeviceRepository interface {
	// List returns the devices matching f ordered by ID; none is an empty,
	// non-nil slice.
	List(ctx context.Context, f DeviceFilter) ([]domain.Device, error)
	// ByID returns the device; with ownerID only if it belongs to that
	// owner. An unknown or foreign device gives domain.ErrNotFound.
	ByID(ctx context.Context, id int64, ownerID *int64) (domain.Device, error)
	// Approve makes a pending device active with the subtype, owner, address
	// and initial value of a; activated_at is set to now. In one atomic step,
	// in this order of errors: an unknown device — domain.ErrNotFound; not
	// pending — domain.ErrWrongStatus; an unknown subtype or an owner login
	// that is not a customer — domain.ErrBadReference.
	Approve(ctx context.Context, id int64, a domain.Approval) (domain.Device, error)
	// SetStatus moves the device from status from to status to and returns
	// it. If the device is no longer in from (changed meanwhile) it gives
	// domain.ErrWrongStatus; an unknown device domain.ErrNotFound. Whether
	// the move is allowed is the caller's business (domain.Transition).
	SetStatus(ctx context.Context, id int64, from, to domain.DeviceStatus) (domain.Device, error)
	// Readings returns the device's readings with from <= measured_at < to
	// in time order; none is an empty, non-nil slice.
	Readings(ctx context.Context, id int64, from, to time.Time) ([]domain.Reading, error)
	// ValuesBefore returns, for each moment of ts, the value of the device's
	// last reading without the decrease flag measured strictly before it,
	// or nil if there is none (spec п. 8.2). The result has len(ts) items.
	ValuesBefore(ctx context.Context, id int64, ts []time.Time) ([]*domain.Value, error)
}

// MaxAnomalies bounds AnomalyRepository.List.
const MaxAnomalies = 1000

// AnomalyFilter narrows AnomalyRepository.List; zero fields do not filter.
type AnomalyFilter struct {
	OwnerID  *int64               // only anomalies of this owner's devices
	DeviceID *int64               // only of this device
	Status   domain.AnomalyStatus // only in this status
}

// AnomalyRepository reads and resolves anomalies (spec п. 6.2, 8.1) and does
// the background worker's writes. Anomalies of readings and states are
// opened by ReadingRepository.IngestBatch.
type AnomalyRepository interface {
	// List returns at most MaxAnomalies anomalies matching f, the latest
	// started first (then by ID descending), with Serial filled; none is an
	// empty, non-nil slice.
	List(ctx context.Context, f AnomalyFilter) ([]domain.Anomaly, error)
	// Resolve closes an open anomaly now and returns it; a resolved one is
	// returned unchanged. An unknown id gives domain.ErrNotFound.
	Resolve(ctx context.Context, id int64) (domain.Anomaly, error)
	// OpenNoData opens no_data for every active device whose last reading
	// (or activated_at, without readings) is earlier than cutoff and that
	// has no open no_data, in one step; started_at is that last moment. It
	// returns how many were opened.
	OpenNoData(ctx context.Context, cutoff time.Time) (int, error)
	// DeleteBatchesBefore deletes processed batches created before t and
	// returns how many: their batch_id may be reused afterwards.
	DeleteBatchesBefore(ctx context.Context, t time.Time) (int, error)
}

// TariffRepository keeps tariffs (spec п. 6.2, 8.2). Tariffs are never
// changed or deleted.
type TariffRepository interface {
	// Create stores a tariff of t.SubtypeCode with t.Price from t.ValidFrom
	// and returns it with ID and Unit set. An unknown subtype gives
	// domain.ErrBadReference, a tariff of that subtype on that date already
	// there — domain.ErrConflict.
	Create(ctx context.Context, t domain.Tariff) (domain.Tariff, error)
	// List returns the tariffs of subtypeCode ("" — of all subtypes) ordered
	// by subtype code and valid_from; none is an empty, non-nil slice.
	List(ctx context.Context, subtypeCode string) ([]domain.Tariff, error)
}

// BillingRepository reads what a monthly bill is built from (spec п. 8.2).
type BillingRepository interface {
	// MonthSources returns, ordered by device ID, a domain.BillSource for
	// every device approved before to (activated_at < to; with owner, only
	// that owner's): the values of the last readings without the decrease
	// flag strictly before from and before to, the tariff of its subtype on
	// firstDay (the latest with valid_from <= firstDay) and whether a
	// no_data or decrease anomaly overlapped [from, to): started before to
	// and not resolved by from. None is an empty, non-nil slice.
	MonthSources(ctx context.Context, owner *int64, from, to, firstDay time.Time) ([]domain.BillSource, error)
}
