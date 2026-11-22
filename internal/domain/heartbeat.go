package domain

import (
	"crypto/rand"
	"fmt"
	"math"
	"regexp"
	"time"
)

// Heartbeat is a full snapshot of a gateway's state (spec п. 6.1, 7.1),
// shared by the server and the gateway. Gauge fields carry the current
// value; Totals are counters since the gateway started with this BootID, so
// a lost snapshot loses nothing and a repeated one doubles nothing.
type Heartbeat struct {
	BootID           string       `json:"boot_id"`           // UUID v4, new at every start
	Seq              uint64       `json:"seq"`               // snapshot number within BootID, from 1
	SentAt           time.Time    `json:"sent_at"`           // when the snapshot was taken, gateway clock
	ReportIntervalS  uint32       `json:"report_interval_s"` // heartbeat interval (-r), seconds
	UptimeS          uint64       `json:"uptime_s"`
	BufferedReadings uint64       `json:"buffered_readings"`
	DevicesHeard     uint32       `json:"devices_heard"` // devices that reported in the last poll
	Totals           Totals       `json:"totals"`
	Host             HostStats    `json:"host"`
	Runtime          RuntimeStats `json:"runtime"`
}

// Totals are counters since the gateway started; they only grow.
type Totals struct {
	ReadingsCollected uint64 `json:"readings_collected"`
	BatchesSent       uint64 `json:"batches_sent"`
	SendErrors        uint64 `json:"send_errors"`
	SendRetries       uint64 `json:"send_retries"`
}

// HostStats are gauges of the machine the gateway runs on (gopsutil).
type HostStats struct {
	MemTotalBytes uint64    `json:"mem_total_bytes"`
	MemFreeBytes  uint64    `json:"mem_free_bytes"`
	CPUPct        []float64 `json:"cpu_pct"` // load of each CPU, %
	DiskFreeBytes uint64    `json:"disk_free_bytes"`
}

// RuntimeStats are gauges of the gateway's own process (runtime).
type RuntimeStats struct {
	HeapAllocBytes uint64 `json:"heap_alloc_bytes"`
	Goroutines     uint32 `json:"goroutines"`
}

// GatewayStatus is the last applied snapshot of a gateway.
type GatewayStatus struct {
	Heartbeat  Heartbeat
	ReceivedAt time.Time
}

// Heartbeat limits (spec п. 6.1).
const (
	MaxReportIntervalS = 3600
	MaxCPUs            = 256
	maxBigint          = math.MaxInt64 // bigint columns
	maxInteger         = math.MaxInt32 // integer columns
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Validate checks a snapshot received at now; any violation is an
// InvalidError naming the field (400 for the whole snapshot). Negative
// numbers never get here: encoding/json refuses them for unsigned fields.
func (h Heartbeat) Validate(now time.Time) error {
	switch {
	case !uuidPattern.MatchString(h.BootID):
		return Invalidf("boot_id must be a UUID")
	case h.Seq == 0:
		return Invalidf("seq must be at least 1")
	case h.ReportIntervalS == 0 || h.ReportIntervalS > MaxReportIntervalS:
		return Invalidf("report_interval_s must be 1 to %d", MaxReportIntervalS)
	case h.SentAt.IsZero():
		return Invalidf("sent_at is required")
	case h.SentAt.After(now.Add(FutureTolerance)):
		return Invalidf("sent_at is in the future")
	case len(h.Host.CPUPct) == 0 || len(h.Host.CPUPct) > MaxCPUs:
		return Invalidf("host.cpu_pct must hold 1 to %d values", MaxCPUs)
	case h.Host.MemFreeBytes > h.Host.MemTotalBytes:
		return Invalidf("host.mem_free_bytes is above host.mem_total_bytes")
	}
	for _, p := range h.Host.CPUPct {
		if !(p >= 0 && p <= 100) { // also false for NaN
			return Invalidf("host.cpu_pct values must be 0 to 100")
		}
	}
	for _, f := range []struct {
		name string
		v    uint64
	}{
		{"seq", h.Seq}, {"uptime_s", h.UptimeS}, {"buffered_readings", h.BufferedReadings},
		{"totals.readings_collected", h.Totals.ReadingsCollected}, {"totals.batches_sent", h.Totals.BatchesSent},
		{"totals.send_errors", h.Totals.SendErrors}, {"totals.send_retries", h.Totals.SendRetries},
		{"host.mem_total_bytes", h.Host.MemTotalBytes}, {"host.mem_free_bytes", h.Host.MemFreeBytes},
		{"host.disk_free_bytes", h.Host.DiskFreeBytes}, {"runtime.heap_alloc_bytes", h.Runtime.HeapAllocBytes},
	} {
		if f.v > maxBigint {
			return Invalidf("%s is too large", f.name)
		}
	}
	if h.DevicesHeard > maxInteger {
		return Invalidf("devices_heard is too large")
	}
	if h.Runtime.Goroutines > maxInteger {
		return Invalidf("runtime.goroutines is too large")
	}
	return nil
}

// NewBootID returns a random UUID v4 (RFC 9562) in the canonical form.
func NewBootID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])  // never fails since Go 1.24
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Connection is a gateway's link state as the admin sees it.
type Connection string

// Link states.
const (
	ConnBlocked Connection = "blocked" // blocked by the admin
	ConnNoData  Connection = "no_data" // no heartbeat ever
	ConnOnline  Connection = "online"
	ConnOffline Connection = "offline" // silent for more than 3 report intervals
)

// MissedIntervals is how many report intervals may pass without a heartbeat
// before a gateway is offline (spec п. 6.1).
const MissedIntervals = 3

// GatewayConnection derives the link state. reportInterval comes from the
// gateway's last snapshot: the server does not know its -r otherwise.
func GatewayConnection(blocked bool, lastHeartbeat *time.Time, reportInterval time.Duration, now time.Time) Connection {
	switch {
	case blocked:
		return ConnBlocked
	case lastHeartbeat == nil || reportInterval <= 0:
		return ConnNoData
	case now.Sub(*lastHeartbeat) > MissedIntervals*reportInterval:
		return ConnOffline
	default:
		return ConnOnline
	}
}

// Overview is what the status page shows (spec п. 6.3).
type Overview struct {
	Gateways       []GatewayOverview    // ordered by ID
	Devices        map[DeviceStatus]int // count by status
	RecentReadings int                  // readings received within the window
	LowBattery     int                  // active devices with a charge below LowBatteryOpen
	WithErrors     int                  // active devices reporting error codes
	OpenAnomalies  map[AnomalyCode]int  // open anomalies by code
}

// GatewayOverview is a gateway with its last snapshot, if any.
type GatewayOverview struct {
	Gateway
	Status *GatewayStatus
}
