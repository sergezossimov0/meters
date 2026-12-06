package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/httpapi/middleware"
)

// OverviewSource is what the status page reads; *postgres.Overview and
// *memory.Overview implement it. The page has no rules of its own, so it
// reads the repository directly, without a service in between.
type OverviewSource interface {
	Overview(ctx context.Context, window time.Duration) (domain.Overview, error)
}

// RecentWindow is the "readings in the last hour" of the status page.
const RecentWindow = time.Hour

// deviceOrder is the life cycle order of the device counters on the page.
var deviceOrder = []struct {
	status domain.DeviceStatus
	label  string
}{
	{domain.DevicePending, "ожидают одобрения"},
	{domain.DeviceActive, "активны"},
	{domain.DeviceBlocked, "заблокированы"},
	{domain.DeviceRejected, "отклонены"},
}

// anomalyOrder is the order and the labels of the open anomaly counters.
var anomalyOrder = []struct {
	code  domain.AnomalyCode
	label string
}{
	{domain.AnomalyNoData, "нет показаний больше 48 ч"},
	{domain.AnomalyDecrease, "уменьшение показаний"},
	{domain.AnomalyLowBattery, "низкий заряд"},
	{domain.AnomalyDeviceError, "ошибки прибора"},
}

var connectionLabels = map[domain.Connection]string{
	domain.ConnOnline:  "на связи",
	domain.ConnOffline: "нет связи",
	domain.ConnNoData:  "нет данных",
	domain.ConnBlocked: "заблокирован",
}

type indexPage struct {
	Title          string
	Version        string
	Generated      string
	Gateways       []gatewayRow
	Devices        []deviceCount
	Health         []deviceCount // active devices with a low charge or errors
	Anomalies      []deviceCount // open anomalies by code
	RecentReadings int
}

type deviceCount struct {
	Label string
	Count int
}

// gatewayRow is a gateway as the page shows it: everything already
// formatted, so the template only places values.
type gatewayRow struct {
	ID            int64
	Name          string
	State         string // CSS class: online, offline, no_data, blocked
	StateLabel    string
	LastHeartbeat string
	HasStatus     bool
	Uptime        string
	Interval      string
	Buffered      uint64
	DevicesHeard  uint32
	Totals        domain.Totals
	Memory        string
	CPU           string
	DiskFree      string
	Heap          string
	Goroutines    uint32
	BootID        string
}

// index renders the status page (spec п. 6.3). It renders into a buffer
// first, so an error still yields a clean 500 instead of half a page.
func index(log *zap.Logger, version string, overview OverviewSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		o, err := overview.Overview(r.Context(), RecentWindow)
		if err != nil {
			writeInternal(w, r, log, err)
			return
		}
		now := time.Now()
		page := indexPage{
			Title:          "meters — состояние системы",
			Version:        version,
			Generated:      formatTime(now),
			RecentReadings: o.RecentReadings,
		}
		for _, d := range deviceOrder {
			page.Devices = append(page.Devices, deviceCount{Label: d.label, Count: o.Devices[d.status]})
		}
		page.Health = []deviceCount{
			{Label: fmt.Sprintf("с зарядом ниже %d %%", domain.LowBatteryOpen), Count: o.LowBattery},
			{Label: "сообщают об ошибках", Count: o.WithErrors},
		}
		for _, a := range anomalyOrder {
			page.Anomalies = append(page.Anomalies, deviceCount{Label: a.label, Count: o.OpenAnomalies[a.code]})
		}
		for _, g := range o.Gateways {
			page.Gateways = append(page.Gateways, newGatewayRow(g, now))
		}
		var buf bytes.Buffer
		if err := pages.ExecuteTemplate(&buf, "index.html", page); err != nil {
			log.Error("render index", zap.Error(err))
			middleware.WriteError(w, http.StatusInternalServerError, "internal error")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = buf.WriteTo(w)
	}
}

func newGatewayRow(g domain.GatewayOverview, now time.Time) gatewayRow {
	state := g.Connection(now)
	row := gatewayRow{ID: g.ID, Name: g.Name, State: string(state), StateLabel: connectionLabels[state],
		LastHeartbeat: "—"}
	if g.LastHeartbeatAt != nil {
		row.LastHeartbeat = formatTime(*g.LastHeartbeatAt) + " (" + formatAgo(now.Sub(*g.LastHeartbeatAt)) + ")"
	}
	if g.Status == nil {
		return row
	}
	h := g.Status.Heartbeat
	row.HasStatus = true
	row.Uptime = formatSeconds(h.UptimeS)
	row.Interval = formatSeconds(uint64(h.ReportIntervalS))
	row.Buffered, row.DevicesHeard, row.Totals = h.BufferedReadings, h.DevicesHeard, h.Totals
	row.Memory = formatBytes(h.Host.MemTotalBytes-h.Host.MemFreeBytes) + " из " + formatBytes(h.Host.MemTotalBytes)
	row.CPU = formatCPU(h.Host.CPUPct)
	row.DiskFree = formatBytes(h.Host.DiskFreeBytes)
	row.Heap = formatBytes(h.Runtime.HeapAllocBytes)
	row.Goroutines = h.Runtime.Goroutines
	row.BootID = h.BootID
	return row
}

// formatBytes: 1536 → "1.5 КБ", binary units.
func formatBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d Б", n)
	}
	units := []string{"КБ", "МБ", "ГБ", "ТБ", "ПБ", "ЭБ"}
	v, i := float64(n)/unit, 0
	for v >= unit && i < len(units)-1 {
		v /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

// formatSeconds: whole units, the two largest: "3 д 4 ч", "5 мин 7 с".
// Seconds, not time.Duration: uptime_s may be up to MaxInt64 seconds, which
// a Duration (nanoseconds) cannot hold.
func formatSeconds(s uint64) string {
	parts := []struct {
		n    uint64
		name string
	}{{s / 86400, "д"}, {s % 86400 / 3600, "ч"}, {s % 3600 / 60, "мин"}, {s % 60, "с"}}
	for i, p := range parts {
		if p.n == 0 {
			continue
		}
		out := fmt.Sprintf("%d %s", p.n, p.name)
		if i+1 < len(parts) && parts[i+1].n > 0 {
			out += fmt.Sprintf(" %d %s", parts[i+1].n, parts[i+1].name)
		}
		return out
	}
	return "0 с"
}

// formatAgo: "12 с назад"; a time in the future (clocks apart) is "только что".
func formatAgo(d time.Duration) string {
	s := d / time.Second
	if s < 1 {
		return "только что"
	}
	return formatSeconds(uint64(s)) + " назад"
}

// formatCPU: the mean load and the busiest CPU, "12.5 % (макс. 40.0 %)".
func formatCPU(pct []float64) string {
	if len(pct) == 0 {
		return "—"
	}
	var sum, peak float64
	for _, p := range pct {
		sum += p
		peak = max(peak, p)
	}
	return fmt.Sprintf("%.1f %% (макс. %.1f %%, CPU: %d)", sum/float64(len(pct)), peak, len(pct))
}

// formatTime shows server-side times in UTC, stated explicitly.
func formatTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") + " UTC" }
