package service

import (
	"context"
	"fmt"
	"strconv"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

// Anomalies reads and resolves anomalies (spec п. 6.2, 8.1). As with
// devices, an owner of nil means the admin, who sees everything; a customer
// sees only anomalies of devices owned by them.
type Anomalies struct {
	repo storage.AnomalyRepository
}

// NewAnomalies wires the service.
func NewAnomalies(repo storage.AnomalyRepository) *Anomalies {
	return &Anomalies{repo: repo}
}

// List returns the owner's anomalies, latest first. status is "", "open" or
// "resolved"; deviceID is "" or a positive id. A device the customer does not
// own simply yields nothing: it is a filter, not an address. Bad parameters
// are domain.ErrInvalid.
func (s *Anomalies) List(ctx context.Context, owner *int64, status, deviceID string) ([]domain.Anomaly, error) {
	f := storage.AnomalyFilter{OwnerID: owner, Status: domain.AnomalyStatus(status)}
	switch f.Status {
	case "", domain.AnomalyOpen, domain.AnomalyResolved:
	default:
		return nil, domain.Invalidf("status must be open or resolved")
	}
	if deviceID != "" {
		id, err := strconv.ParseInt(deviceID, 10, 64)
		if err != nil || id <= 0 {
			return nil, domain.Invalidf("device_id must be a positive integer")
		}
		f.DeviceID = &id
	}
	list, err := s.repo.List(ctx, f)
	if err != nil {
		return nil, fmt.Errorf("list anomalies: %w", err)
	}
	return list, nil
}

// Resolve closes an anomaly (admin only); resolving it again is not an
// error. An unknown id is domain.ErrNotFound.
func (s *Anomalies) Resolve(ctx context.Context, id int64) (domain.Anomaly, error) {
	a, err := s.repo.Resolve(ctx, id)
	if err != nil {
		return domain.Anomaly{}, fmt.Errorf("resolve anomaly %d: %w", id, err)
	}
	return a, nil
}
