package httpapi

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
)

type staticOverview struct {
	o   domain.Overview
	err error
}

func (s staticOverview) Overview(context.Context, time.Duration) (domain.Overview, error) {
	return s.o, s.err
}

func TestIndex_Overview(t *testing.T) {
	now := time.Now()
	recent := now.Add(-5 * time.Second)
	o := domain.Overview{
		Gateways: []domain.GatewayOverview{
			{
				Gateway: domain.Gateway{ID: 3, Name: "Шлюз <script>alert(1)</script>", LastHeartbeatAt: &recent,
					ReportInterval: 10 * time.Second},
				Status: &domain.GatewayStatus{Heartbeat: domain.Heartbeat{
					BootID: "8f1c2a4e-5b7d-4c1e-9a3f-2d6b8e0c4a17", Seq: 9, ReportIntervalS: 10,
					UptimeS: 3*86400 + 4*3600 + 59, BufferedReadings: 340, DevicesHeard: 49,
					Totals: domain.Totals{ReadingsCollected: 15000, BatchesSent: 300, SendErrors: 2, SendRetries: 17},
					Host: domain.HostStats{MemTotalBytes: 8 << 30, MemFreeBytes: 2 << 30, CPUPct: []float64{10, 30},
						DiskFreeBytes: 50 << 30},
					Runtime: domain.RuntimeStats{HeapAllocBytes: 4 << 20, Goroutines: 12},
				}},
			},
			{Gateway: domain.Gateway{ID: 4, Name: "gw-silent"}},
			{Gateway: domain.Gateway{ID: 5, Name: "gw-blocked", Blocked: true}},
		},
		Devices:        map[domain.DeviceStatus]int{domain.DevicePending: 100, domain.DeviceActive: 2},
		RecentReadings: 4321,
		LowBattery:     3,
		WithErrors:     7,
		OpenAnomalies:  map[domain.AnomalyCode]int{domain.AnomalyNoData: 2, domain.AnomalyDecrease: 1},
	}
	h := NewRouter(Deps{Log: zap.NewNop(), MaxBodyBytes: 1 << 10, Version: "v1.2", Overview: staticOverview{o: o}})
	rec := do(h, http.MethodGet, "/", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("status %d, Content-Type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Сервер v1.2",
		`class="state online">на связи`,
		`class="state no_data">нет данных`,
		`class="state blocked">заблокирован`,
		"снимков состояния ещё не было",
		"3 д 4 ч",          // uptime
		"6.0 ГБ из 8.0 ГБ", // memory used of total
		"20.0 % (макс. 30.0 %, CPU: 2)",
		"50.0 ГБ", "4.0 МБ / 12",
		"2 / 17", // errors / retries
		"<b>100</b>ожидают одобрения",
		"<b>2</b>активны",
		"<b>0</b>заблокированы",
		"<b>4321</b>показаний за последний час",
		"<b>3</b>с зарядом ниже 15 %",
		"<b>7</b>сообщают об ошибках",
		"<b>2</b>нет показаний больше 48 ч",
		"<b>1</b>уменьшение показаний",
		"<b>0</b>низкий заряд",
		"<b>0</b>ошибки прибора",
		"5 с назад",
		"интервал 10 с",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") || !strings.Contains(body, "&lt;script&gt;") {
		t.Error("the gateway name must be HTML-escaped")
	}
}

func TestIndex_Empty(t *testing.T) {
	h := NewRouter(Deps{Log: zap.NewNop(), MaxBodyBytes: 1 << 10, Overview: staticOverview{o: domain.Overview{}}})
	rec := do(h, http.MethodGet, "/", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Шлюзов пока нет") {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
}

func TestIndex_StorageError(t *testing.T) {
	h := NewRouter(Deps{Log: zap.NewNop(), MaxBodyBytes: 1 << 10, Overview: staticOverview{err: errDBDown}})
	rec := do(h, http.MethodGet, "/", nil)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "<html") {
		t.Errorf("got %d %s; want a 500 without half a page", rec.Code, rec.Body)
	}
}

func TestFormatters(t *testing.T) {
	for n, want := range map[uint64]string{
		0: "0 Б", 1023: "1023 Б", 1024: "1.0 КБ", 1536: "1.5 КБ", 5 << 20: "5.0 МБ", 3 << 40: "3.0 ТБ",
		^uint64(0): "16.0 ЭБ",
	} {
		if got := formatBytes(n); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", n, got, want)
		}
	}
	for s, want := range map[uint64]string{
		0: "0 с", 59: "59 с", 60: "1 мин", 61: "1 мин 1 с", 3*3600 + 59: "3 ч", 26 * 3600: "1 д 2 ч",
		math.MaxInt64: "106751991167300 д 15 ч", // no overflow at the largest valid uptime
	} {
		if got := formatSeconds(s); got != want {
			t.Errorf("formatSeconds(%d) = %q, want %q", s, got, want)
		}
	}
	if got := formatAgo(1500 * time.Millisecond); got != "1 с назад" {
		t.Errorf("formatAgo(1.5 s) = %q", got)
	}
	if got := formatAgo(-time.Minute); got != "только что" {
		t.Errorf("formatAgo(future) = %q", got)
	}
	if got := formatCPU(nil); got != "—" {
		t.Errorf("formatCPU(nil) = %q", got)
	}
	if got := formatTime(time.Date(2026, 11, 21, 20, 0, 0, 0, time.FixedZone("UTC+5", 5*3600))); got != "2026-11-21 15:00:00 UTC" {
		t.Errorf("formatTime = %q", got)
	}
}
