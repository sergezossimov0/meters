package domain

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"
)

func validHeartbeat() Heartbeat {
	return Heartbeat{
		BootID: "8f1c2a4e-5b7d-4c1e-9a3f-2d6b8e0c4a17", Seq: 1234, SentAt: now.Add(-time.Second),
		ReportIntervalS: 10, UptimeS: 12340, BufferedReadings: 340, DevicesHeard: 10,
		Totals:  Totals{ReadingsCollected: 15000, BatchesSent: 300, SendErrors: 2, SendRetries: 17},
		Host:    HostStats{MemTotalBytes: 8 << 30, MemFreeBytes: 2 << 30, CPUPct: []float64{12.5, 8}, DiskFreeBytes: 50 << 30},
		Runtime: RuntimeStats{HeapAllocBytes: 4 << 20, Goroutines: 12},
	}
}

func TestHeartbeat_Validate(t *testing.T) {
	big := uint64(math.MaxInt64)
	tests := []struct {
		name    string
		change  func(*Heartbeat)
		wantErr string // "" — valid
	}{
		{"spec example", func(*Heartbeat) {}, ""},
		{"upper-case UUID", func(h *Heartbeat) { h.BootID = strings.ToUpper(h.BootID) }, ""},
		{"empty boot_id", func(h *Heartbeat) { h.BootID = "" }, "boot_id"},
		{"boot_id without dashes", func(h *Heartbeat) { h.BootID = strings.ReplaceAll(h.BootID, "-", "") }, "boot_id"},
		{"boot_id not hex", func(h *Heartbeat) { h.BootID = "zf1c2a4e-5b7d-4c1e-9a3f-2d6b8e0c4a17" }, "boot_id"},
		{"seq 0", func(h *Heartbeat) { h.Seq = 0 }, "seq"},
		{"seq MaxInt64", func(h *Heartbeat) { h.Seq = big }, ""},
		{"seq MaxInt64+1", func(h *Heartbeat) { h.Seq = big + 1 }, "seq is too large"},
		{"interval 0", func(h *Heartbeat) { h.ReportIntervalS = 0 }, "report_interval_s"},
		{"interval 3600", func(h *Heartbeat) { h.ReportIntervalS = 3600 }, ""},
		{"interval 3601", func(h *Heartbeat) { h.ReportIntervalS = 3601 }, "report_interval_s"},
		{"no sent_at", func(h *Heartbeat) { h.SentAt = time.Time{} }, "sent_at"},
		{"sent_at now+5m", func(h *Heartbeat) { h.SentAt = now.Add(FutureTolerance) }, ""},
		{"sent_at now+5m+1s", func(h *Heartbeat) { h.SentAt = now.Add(FutureTolerance + time.Second) }, "sent_at"},
		{"sent_at long ago", func(h *Heartbeat) { h.SentAt = now.Add(-365 * 24 * time.Hour) }, ""},
		{"no CPUs", func(h *Heartbeat) { h.Host.CPUPct = nil }, "cpu_pct"},
		{"256 CPUs", func(h *Heartbeat) { h.Host.CPUPct = make([]float64, 256) }, ""},
		{"257 CPUs", func(h *Heartbeat) { h.Host.CPUPct = make([]float64, 257) }, "cpu_pct"},
		{"CPU 100", func(h *Heartbeat) { h.Host.CPUPct = []float64{0, 100} }, ""},
		{"CPU 100.01", func(h *Heartbeat) { h.Host.CPUPct = []float64{100.01} }, "cpu_pct"},
		{"CPU negative", func(h *Heartbeat) { h.Host.CPUPct = []float64{-0.1} }, "cpu_pct"},
		{"CPU NaN", func(h *Heartbeat) { h.Host.CPUPct = []float64{math.NaN()} }, "cpu_pct"},
		{"free = total", func(h *Heartbeat) { h.Host.MemFreeBytes = h.Host.MemTotalBytes }, ""},
		{"free > total", func(h *Heartbeat) { h.Host.MemFreeBytes = h.Host.MemTotalBytes + 1 }, "mem_free_bytes"},
		{"uptime too large", func(h *Heartbeat) { h.UptimeS = big + 1 }, "uptime_s"},
		{"retries too large", func(h *Heartbeat) { h.Totals.SendRetries = big + 1 }, "totals.send_retries"},
		{"disk too large", func(h *Heartbeat) { h.Host.DiskFreeBytes = big + 1 }, "disk_free_bytes"},
		{"heap too large", func(h *Heartbeat) { h.Runtime.HeapAllocBytes = big + 1 }, "heap_alloc_bytes"},
		{"mem too large", func(h *Heartbeat) { h.Host.MemTotalBytes, h.Host.MemFreeBytes = big+1, 0 }, "mem_total_bytes"},
		{"devices_heard MaxInt32", func(h *Heartbeat) { h.DevicesHeard = math.MaxInt32 }, ""},
		{"devices_heard MaxInt32+1", func(h *Heartbeat) { h.DevicesHeard = math.MaxInt32 + 1 }, "devices_heard"},
		{"goroutines MaxInt32+1", func(h *Heartbeat) { h.Runtime.Goroutines = math.MaxInt32 + 1 }, "goroutines"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := validHeartbeat()
			tt.change(&h)
			err := h.Validate(now)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want ErrInvalid about %q", err, tt.wantErr)
			}
		})
	}
}

// The spec's JSON example decodes into Heartbeat and is valid; negative
// numbers are refused by the decoder itself.
func TestHeartbeat_JSON(t *testing.T) {
	const example = `{
	  "boot_id": "8f1c2a4e-5b7d-4c1e-9a3f-2d6b8e0c4a17", "seq": 1234, "sent_at": "2026-11-21T11:59:00Z",
	  "report_interval_s": 10, "uptime_s": 12340, "buffered_readings": 340, "devices_heard": 10,
	  "totals": {"readings_collected": 15000, "batches_sent": 300, "send_errors": 2, "send_retries": 17},
	  "host": {"mem_total_bytes": 8589934592, "mem_free_bytes": 2147483648, "cpu_pct": [12.5, 8.0], "disk_free_bytes": 53687091200},
	  "runtime": {"heap_alloc_bytes": 4194304, "goroutines": 12}}`
	var h Heartbeat
	if err := json.Unmarshal([]byte(example), &h); err != nil {
		t.Fatal(err)
	}
	if err := h.Validate(now); err != nil || h.Totals.SendRetries != 17 || len(h.Host.CPUPct) != 2 {
		t.Errorf("decoded %+v: %v", h, err)
	}
	var neg Heartbeat
	if err := json.Unmarshal([]byte(`{"seq": -1}`), &neg); err == nil {
		t.Error("a negative seq must not decode")
	}
}

func TestNewBootID(t *testing.T) {
	v4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[string]bool{}
	for range 1000 {
		id := NewBootID()
		if !v4.MatchString(id) {
			t.Fatalf("%q is not a canonical UUID v4", id)
		}
		if seen[id] {
			t.Fatalf("%q repeated", id)
		}
		seen[id] = true
		h := validHeartbeat()
		h.BootID = id
		if err := h.Validate(now); err != nil {
			t.Fatalf("own boot_id refused: %v", err)
		}
	}
}

func TestGatewayConnection(t *testing.T) {
	last := now.Add(-time.Minute)
	at := func(d time.Duration) time.Time { return last.Add(d) }
	const interval = 10 * time.Second
	tests := []struct {
		name     string
		blocked  bool
		last     *time.Time
		interval time.Duration
		now      time.Time
		want     Connection
	}{
		{"blocked wins", true, &last, interval, at(time.Second), ConnBlocked},
		{"blocked without heartbeats", true, nil, 0, now, ConnBlocked},
		{"never reported", false, nil, 0, now, ConnNoData},
		{"time but no interval", false, &last, 0, now, ConnNoData},
		{"just reported", false, &last, interval, at(0), ConnOnline},
		{"exactly 3 intervals", false, &last, interval, at(30 * time.Second), ConnOnline},
		{"3 intervals + 1 ns", false, &last, interval, at(30*time.Second + 1), ConnOffline},
		{"long silent", false, &last, interval, at(time.Hour), ConnOffline},
		{"long interval keeps online", false, &last, time.Hour, at(2 * time.Hour), ConnOnline},
	}
	for _, tt := range tests {
		if got := GatewayConnection(tt.blocked, tt.last, tt.interval, tt.now); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}
