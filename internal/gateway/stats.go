package gateway

import (
	"sync/atomic"

	"github.com/sergezossimov0/meters/internal/domain"
)

// Stats are the gateway's own counters (spec п. 7.1): totals since this
// start, never reset, and the devices heard in the last poll. Updated by
// several goroutines, read by the heartbeat; sync/atomic keeps that free of
// races without a lock. The zero value is ready to use.
type Stats struct {
	readingsCollected atomic.Uint64
	batchesSent       atomic.Uint64
	sendErrors        atomic.Uint64
	sendRetries       atomic.Uint64
	devicesHeard      atomic.Uint32
}

// Totals returns the counters for a heartbeat. The four loads are not one
// snapshot; a counter that moves in between shows up in the next heartbeat.
func (s *Stats) Totals() domain.Totals {
	return domain.Totals{
		ReadingsCollected: s.readingsCollected.Load(),
		BatchesSent:       s.batchesSent.Load(),
		SendErrors:        s.sendErrors.Load(),
		SendRetries:       s.sendRetries.Load(),
	}
}

// DevicesHeard returns how many devices reported in the last poll that had
// readings.
func (s *Stats) DevicesHeard() uint32 { return s.devicesHeard.Load() }
