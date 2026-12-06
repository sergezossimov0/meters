package gateway

import (
	"context"
	"math"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
)

// HeartbeatSender delivers a snapshot to the server; *Client implements it.
type HeartbeatSender interface {
	SendHeartbeat(ctx context.Context, hb domain.Heartbeat) (applied bool, err error)
}

// Heartbeater sends a full snapshot of the gateway every -r (spec п. 7.1).
// A snapshot is not buffered: after all repeats fail it is dropped, and the
// next one, with the next seq, carries the same totals anyway.
type Heartbeater struct {
	client   HeartbeatSender
	interval time.Duration
	bootID   string
	started  time.Time // monotonic, for uptime
	buf      *Buffer
	stats    *Stats
	metrics  *Collector
	log      *zap.Logger

	mu  sync.Mutex
	seq uint64
}

// NewHeartbeater returns a heartbeater with a fresh boot_id; uptime counts
// from now.
func NewHeartbeater(client HeartbeatSender, interval time.Duration, buf *Buffer, stats *Stats,
	metrics *Collector, log *zap.Logger) *Heartbeater {
	return &Heartbeater{client: client, interval: interval, bootID: domain.NewBootID(),
		started: time.Now(), buf: buf, stats: stats, metrics: metrics, log: log}
}

// BootID is the id of this start.
func (h *Heartbeater) BootID() string { return h.bootID }

// Snapshot takes the next snapshot: seq grows by one on every call. sent_at
// is real time, not model time: the server compares it with its own clock.
func (h *Heartbeater) Snapshot() domain.Heartbeat {
	h.mu.Lock()
	h.seq++
	seq := h.seq
	h.mu.Unlock()

	host, rt := h.metrics.Latest()
	return domain.Heartbeat{
		BootID:           h.bootID,
		Seq:              seq,
		SentAt:           time.Now().UTC().Truncate(time.Microsecond), // as PostgreSQL keeps it
		ReportIntervalS:  reportIntervalS(h.interval),
		UptimeS:          uint64(max(time.Since(h.started), 0) / time.Second), //nolint:gosec // not negative after max
		BufferedReadings: uint64(h.buf.Len()),                                 //nolint:gosec // a length is never negative
		DevicesHeard:     h.stats.DevicesHeard(),
		Totals:           h.stats.Totals(),
		Host:             host,
		Runtime:          rt,
	}
}

// reportIntervalS is -r in whole seconds within 1…3600, as the server wants;
// a sub-second interval (tests) reports 1.
func reportIntervalS(d time.Duration) uint32 {
	s := math.Round(d.Seconds())
	return uint32(min(max(s, 1), domain.MaxReportIntervalS))
}

// Beat takes a snapshot and sends it. A failure is counted in send_errors;
// a shutdown is not a failure.
func (h *Heartbeater) Beat(ctx context.Context) {
	hb := h.Snapshot()
	log := h.log.With(zap.Uint64("seq", hb.Seq))
	// The server would answer 400 to the whole snapshot: better to see the
	// bug in the gateway's own log.
	if err := hb.Validate(time.Now()); err != nil {
		h.stats.sendErrors.Add(1)
		log.Error("heartbeat is invalid, not sent", zap.Error(err))
		return
	}
	applied, err := h.client.SendHeartbeat(ctx, hb)
	switch {
	case err == nil:
		log.Debug("heartbeat sent", zap.Bool("applied", applied))
	case ctx.Err() != nil:
		log.Debug("heartbeat cancelled by shutdown")
	default:
		h.stats.sendErrors.Add(1)
		log.Warn("heartbeat not sent, dropped", zap.Error(err))
	}
}

// Run sends a heartbeat every interval until ctx is done. Beats go one at a
// time: one that is still repeating makes the ticker skip, so snapshots never
// overtake each other.
func (h *Heartbeater) Run(ctx context.Context) {
	h.log.Info("heartbeat started", zap.String("boot_id", h.bootID),
		zap.Uint32("report_interval_s", reportIntervalS(h.interval)))
	t := time.NewTicker(h.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.Beat(ctx)
		}
	}
}
