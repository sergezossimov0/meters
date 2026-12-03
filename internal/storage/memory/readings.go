package memory

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

var _ storage.ReadingRepository = (*Readings)(nil)

// Readings is an in-memory storage.ReadingRepository holding devices,
// readings, their states, anomalies and processed batches. One mutex makes
// every batch atomic and serial, which is what row locks give in PostgreSQL.
type Readings struct {
	mu        sync.Mutex
	devices   map[string]*domain.Device  // by serial
	readings  map[int64][]domain.Reading // by device ID, sorted by MeasuredAt
	states    map[int64]domain.DeviceStateRecord
	anomalies []domain.Anomaly // by ID, IDs from 1
	batches   map[batchKey]batchRecord
	received  []time.Time // when each stored reading arrived, for Overview
	nextID    int64
}

type batchRecord struct {
	result  domain.BatchResult
	created time.Time
}

type batchKey struct {
	gatewayID int64
	batchID   string
}

// NewReadings returns an empty repository.
func NewReadings() *Readings {
	return &Readings{
		devices:  map[string]*domain.Device{},
		readings: map[int64][]domain.Reading{},
		states:   map[int64]domain.DeviceStateRecord{},
		batches:  map[batchKey]batchRecord{},
	}
}

// IngestBatch implements storage.ReadingRepository.
func (r *Readings) IngestBatch(_ context.Context, gatewayID int64, b domain.Batch, rejected []domain.Rejected) (domain.BatchResult, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := batchKey{gatewayID, b.ID}
	if rec, ok := r.batches[key]; ok {
		return cloneResult(rec.result), true, nil
	}
	now := time.Now().UTC()

	res := domain.BatchResult{}
	rejected = slices.Clone(rejected)
	// Work on copies: the batch must leave no trace if it fails half-way.
	type pending struct {
		id   int64
		rows []domain.Reading
	}
	var writes []pending
	var changes []domain.AnomalyChange
	type stateWrite struct {
		device *domain.Device
		item   domain.BatchItem
	}
	var states []stateWrite
	var created []*domain.Device
	nextID := r.nextID
	for _, it := range b.Items {
		d, ok := r.devices[it.Serial]
		if !ok {
			nextID++
			d = &domain.Device{ID: nextID, Serial: it.Serial, Model: it.Model, Status: domain.DevicePending,
				GatewayID: gatewayID, CreatedAt: time.Now().UTC()}
			created = append(created, d)
		}
		if it.State != nil {
			states = append(states, stateWrite{d, it}) // whatever the status (spec п. 5)
		}
		if len(it.Readings) == 0 {
			continue
		}
		if reason := domain.DeviceRejection(d.Status); reason != "" {
			rejected = append(rejected, domain.RejectAll(it, reason)...)
			continue
		}
		if d.InitialValue == nil || d.ActivatedAt == nil {
			return domain.BatchResult{}, false, errors.New("active device without initial value or activation time")
		}
		incoming := domain.Readings(it.Readings)
		first, last := incoming[0].MeasuredAt, incoming[len(incoming)-1].MeasuredAt
		stored := r.readings[d.ID]
		var before *domain.Reading
		var inRange []domain.Reading
		for i := range stored {
			s := stored[i]
			switch {
			case s.MeasuredAt.Before(first):
				if !s.IsDecrease {
					before = &stored[i]
				}
			case !s.MeasuredAt.After(last):
				inRange = append(inRange, s)
			}
		}
		accepted, dups := domain.Classify(*d.InitialValue, *d.ActivatedAt, before, inRange, incoming)
		res.Accepted += len(accepted)
		res.Duplicates += dups
		writes = append(writes, pending{d.ID, accepted})
		changes = append(changes, domain.ReadingChanges(d.ID, accepted, now)...)
	}

	// Commit.
	r.nextID = nextID
	for _, d := range created {
		r.devices[d.Serial] = d
	}
	for _, w := range writes {
		rows := append(r.readings[w.id], w.rows...)
		slices.SortFunc(rows, func(x, y domain.Reading) int { return x.MeasuredAt.Compare(y.MeasuredAt) })
		r.readings[w.id] = rows
		for range w.rows {
			r.received = append(r.received, now)
		}
	}
	for _, w := range states {
		at := domain.ReportedAt(w.item, now)
		var stored *domain.DeviceStateRecord
		if rec, ok := r.states[w.device.ID]; ok {
			stored = &rec
		}
		merged, ok := domain.AcceptState(stored, *w.item.State, at)
		if !ok {
			continue
		}
		r.states[w.device.ID] = domain.DeviceStateRecord{DeviceState: merged, ReportedAt: at, UpdatedAt: now}
		if w.device.Status == domain.DeviceActive { // rules only for active devices (spec п. 8.1)
			changes = append(changes, domain.StateChanges(w.device.ID, *w.item.State, at)...)
		}
	}
	r.applyChanges(changes, now)
	res.Rejected = domain.SortRejected(b, rejected)
	r.batches[key] = batchRecord{result: cloneResult(res), created: now}
	return res, false, nil
}

// applyChanges opens and resolves anomalies; the caller holds r.mu. An open
// anomaly with the same device and code makes Open a no-op, as the unique
// index on open anomalies does in PostgreSQL.
func (r *Readings) applyChanges(changes []domain.AnomalyChange, now time.Time) {
	for _, c := range changes {
		i := slices.IndexFunc(r.anomalies, func(a domain.Anomaly) bool {
			return a.DeviceID == c.DeviceID && a.Code == c.Code && a.Status == domain.AnomalyOpen
		})
		switch {
		case c.Open && i < 0:
			r.anomalies = append(r.anomalies, domain.Anomaly{ID: int64(len(r.anomalies) + 1), DeviceID: c.DeviceID,
				Code: c.Code, Status: domain.AnomalyOpen, StartedAt: c.StartedAt, Details: c.Details})
		case !c.Open && i >= 0:
			at := now
			r.anomalies[i].Status, r.anomalies[i].ResolvedAt = domain.AnomalyResolved, &at
		}
	}
}

// State returns the stored state of the device with this serial. For tests.
func (r *Readings) State(serial string) (domain.DeviceStateRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[serial]
	if !ok {
		return domain.DeviceStateRecord{}, false
	}
	rec, ok := r.states[d.ID]
	return rec, ok
}

// DeviceAnomalies returns the anomalies of the device with this serial by
// ID. For tests.
func (r *Readings) DeviceAnomalies(serial string) []domain.Anomaly {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[serial]
	if !ok {
		return nil
	}
	var out []domain.Anomaly
	for _, a := range r.anomalies {
		if a.DeviceID == d.ID {
			a.Serial = d.Serial
			out = append(out, a)
		}
	}
	return out
}

// OpenAnomaly opens an anomaly of the device with this serial, as the worker
// would. For tests.
func (r *Readings) OpenAnomaly(serial string, code domain.AnomalyCode, startedAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[serial]
	if !ok {
		return domain.ErrNotFound
	}
	r.applyChanges([]domain.AnomalyChange{{DeviceID: d.ID, Code: code, Open: true, StartedAt: startedAt,
		Details: map[string]any{}}}, time.Now().UTC())
	return nil
}

func cloneResult(res domain.BatchResult) domain.BatchResult {
	res.Rejected = slices.Clone(res.Rejected)
	return res
}

// SetDevice changes the status and the initial value of a known device, as
// approval does (L5), and dates the approval ApprovedLongAgo before now. For
// tests. An unknown serial gives domain.ErrNotFound.
func (r *Readings) SetDevice(serial string, status domain.DeviceStatus, initial domain.Value) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[serial]
	if !ok {
		return domain.ErrNotFound
	}
	activated := time.Now().UTC().Add(-ApprovedLongAgo)
	d.Status = status
	d.InitialValue = &initial
	d.ActivatedAt = &activated
	return nil
}

// ApprovedLongAgo is how long before now SetDevice dates the approval:
// earlier than any reading the server accepts (too_old is 90 days), so the
// first reading of a test is compared with the initial value.
const ApprovedLongAgo = 100 * 24 * time.Hour

// Device returns a copy of the device with this serial. For tests.
func (r *Readings) Device(serial string) (domain.Device, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[serial]
	if !ok {
		return domain.Device{}, false
	}
	return *d, true
}

// StoredReadings returns the readings of the device with this serial in time
// order. For tests.
func (r *Readings) StoredReadings(serial string) []domain.Reading {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[serial]
	if !ok {
		return nil
	}
	return slices.Clone(r.readings[d.ID])
}

// counts returns the device and reading part of the overview: devices by
// status, readings received after since, active devices with a low charge or
// with errors, open anomalies by code.
func (r *Readings) counts(since time.Time) domain.Overview {
	r.mu.Lock()
	defer r.mu.Unlock()
	o := domain.Overview{Devices: map[domain.DeviceStatus]int{}, OpenAnomalies: map[domain.AnomalyCode]int{}}
	for _, d := range r.devices {
		o.Devices[d.Status]++
		st, ok := r.states[d.ID]
		if !ok || d.Status != domain.DeviceActive {
			continue
		}
		if st.BatteryPct != nil && *st.BatteryPct < domain.LowBatteryOpen {
			o.LowBattery++
		}
		if st.ErrorCodes != nil && len(*st.ErrorCodes) > 0 {
			o.WithErrors++
		}
	}
	for _, t := range r.received {
		if t.After(since) {
			o.RecentReadings++
		}
	}
	for _, a := range r.anomalies {
		if a.Status == domain.AnomalyOpen {
			o.OpenAnomalies[a.Code]++
		}
	}
	return o
}
