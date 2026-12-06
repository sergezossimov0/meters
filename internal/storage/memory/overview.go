package memory

import (
	"context"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/storage"
)

var _ storage.OverviewRepository = (*Overview)(nil)

// Overview is an in-memory storage.OverviewRepository over the gateway and
// reading repositories it is given.
type Overview struct {
	gateways *Gateways
	readings *Readings
}

// NewOverview reads gateways and readings from the given repositories.
func NewOverview(gateways *Gateways, readings *Readings) *Overview {
	return &Overview{gateways: gateways, readings: readings}
}

// Overview implements storage.OverviewRepository.
func (o *Overview) Overview(_ context.Context, window time.Duration) (domain.Overview, error) {
	out := o.readings.counts(time.Now().Add(-window))
	out.Gateways = o.gateways.overview()
	return out, nil
}
