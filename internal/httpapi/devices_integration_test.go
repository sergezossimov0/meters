//go:build integration

package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	"github.com/sergezossimov0/meters/internal/auth"
	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/service"
	"github.com/sergezossimov0/meters/internal/storage/postgres"
	"github.com/sergezossimov0/meters/internal/storage/postgres/pgtest"
)

// The whole path on PostgreSQL: a gateway creates a device, the admin
// approves it, readings arrive, and consumption is split at the real
// midnights of Asia/Almaty (spec п. 8.2).
func TestDevices_Postgres(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Start(t)
	log := zap.NewNop()
	almaty, err := time.LoadLocation("Asia/Almaty")
	if err != nil {
		t.Fatal(err)
	}
	passwords, err := auth.NewPasswords(bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := auth.NewTokens([]byte(strings.Repeat("k", auth.MinSecretBytes)), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e := apiEnv{tokens: tokens, h: NewRouter(Deps{
		Log: log, MaxBodyBytes: 1 << 10, Tokens: tokens,
		Users:   service.NewUsers(postgres.NewUsers(pool, log), passwords, tokens),
		Devices: service.NewDevices(postgres.NewDevices(pool, log), almaty),
	})}
	admin := e.issue(t, 1000, domain.RoleAdmin)
	alice := e.token(t, e.post("/api/user/register", creds("alice", testPw)))
	bob := e.token(t, e.post("/api/user/register", creds("bob", testPw)))

	gw, err := postgres.NewGateways(pool, log).Create(ctx, domain.Gateway{Name: "gw"}, []byte("hash"))
	if err != nil {
		t.Fatal(err)
	}
	ingest := service.NewIngest(postgres.NewReadings(pool, log))
	send := func(id string, rs ...domain.ReadingRequest) domain.BatchResult {
		t.Helper()
		res, _, err := ingest.Batch(ctx, gw.ID, domain.BatchRequest{BatchID: id, Items: []domain.ItemRequest{{
			DeviceSerial: "WM-1", Model: "WM-X1", Readings: rs, DeviceStatus: &domain.DeviceState{}}}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	send("create")
	list := jsonOf(t, e.do(t, http.MethodGet, "/api/devices?status=pending", "", admin), http.StatusOK).([]any)
	if len(list) != 1 {
		t.Fatalf("pending devices: %v", list)
	}
	id := int64(list[0].(map[string]any)["id"].(float64))
	rec := e.do(t, http.MethodPost, fmt.Sprintf("/api/admin/devices/%d/approve", id),
		`{"subtype_code":"cold_water","owner_login":"alice","address":"Алматы","initial_value":"100"}`, admin)
	if d := jsonOf(t, rec, http.StatusOK).(map[string]any); d["unit"] != "m3" || d["owner_login"] != "alice" {
		t.Fatalf("approved %v", d)
	}

	// Approval moved back to 23:00 the day before D0, five local days ago,
	// so the history below lies after it.
	today := time.Now().In(almaty)
	d0 := time.Date(today.Year(), today.Month(), today.Day()-5, 0, 0, 0, 0, almaty)
	if _, err := pool.Exec(ctx, `UPDATE devices SET activated_at = $2 WHERE id = $1`, id, d0.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	day := func(n int, h int) time.Time { return time.Date(d0.Year(), d0.Month(), d0.Day()+n, h, 0, 0, 0, almaty) }
	res := send("readings",
		domain.ReadingRequest{MeasuredAt: day(0, 0), Value: "110"}, // exactly at midnight: belongs to D0
		domain.ReadingRequest{MeasuredAt: day(0, 12), Value: "120"},
		domain.ReadingRequest{MeasuredAt: day(1, 0), Value: "130"},
		domain.ReadingRequest{MeasuredAt: day(2, 6), Value: "125"}, // decrease: skipped
		domain.ReadingRequest{MeasuredAt: day(2, 18), Value: "140"},
	)
	if res.Accepted != 5 {
		t.Fatalf("batch: %+v", res)
	}

	date := func(n int) string { return day(n, 0).Format(time.DateOnly) }
	q := func(g string) string {
		return fmt.Sprintf("/api/devices/%d/consumption?from=%s&to=%s&granularity=%s", id, date(0), date(5), g)
	}
	var days consumptionJSON
	if err := json.Unmarshal(e.do(t, http.MethodGet, q("day"), "", alice).Body.Bytes(), &days); err != nil {
		t.Fatal(err)
	}
	want := []string{"20.000", "10.000", "10.000", "0.000", "0.000"}
	var sum domain.Value
	for i, p := range days.Periods {
		if p.From != date(i) || p.To != date(i+1) || i >= len(want) || p.Consumption.String() != want[i] {
			t.Errorf("day %d: %+v, want %s from %s", i, p, want[min(i, len(want)-1)], date(i))
		}
		sum += p.Consumption
	}
	if len(days.Periods) != 5 || days.Unit == nil || *days.Unit != "m3" {
		t.Errorf("report %+v", days)
	}

	var months consumptionJSON
	if err := json.Unmarshal(e.do(t, http.MethodGet, q("month"), "", alice).Body.Bytes(), &months); err != nil {
		t.Fatal(err)
	}
	var monthSum domain.Value
	for _, p := range months.Periods {
		monthSum += p.Consumption
	}
	if sum != monthSum || sum.String() != "40.000" {
		t.Errorf("days add up to %v, months to %v; want 40.000 both", sum, monthSum)
	}

	// Local times carry "+05:00": the "+" must be escaped in a query, or it
	// reads as a space.
	rec = e.do(t, http.MethodGet, fmt.Sprintf("/api/devices/%d/readings?from=%s&to=%s", id,
		url.QueryEscape(day(2, 0).Format(time.RFC3339)), url.QueryEscape(day(3, 0).Format(time.RFC3339))), "", alice)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"value":"125.000","is_decrease":true`) {
		t.Errorf("readings of D2: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, http.MethodGet, q("day"), "", bob); rec.Code != http.StatusNotFound {
		t.Errorf("bob: %d, want 404", rec.Code)
	}

	// Block: the next reading is refused; unblock: accepted again.
	if rec := e.do(t, http.MethodPost, fmt.Sprintf("/api/admin/devices/%d/block", id), "", admin); rec.Code != http.StatusOK {
		t.Fatalf("block: %d %s", rec.Code, rec.Body)
	}
	next := domain.ReadingRequest{MeasuredAt: time.Now().Add(-time.Minute), Value: "150"}
	if res := send("blocked", next); len(res.Rejected) != 1 || res.Rejected[0].Reason != domain.ReasonDeviceBlocked {
		t.Errorf("reading of a blocked device: %+v", res)
	}
	if rec := e.do(t, http.MethodPost, fmt.Sprintf("/api/admin/devices/%d/unblock", id), "", admin); rec.Code != http.StatusOK {
		t.Fatalf("unblock: %d %s", rec.Code, rec.Body)
	}
	if res := send("unblocked", next); res.Accepted != 1 {
		t.Errorf("reading after unblocking: %+v", res)
	}
}
