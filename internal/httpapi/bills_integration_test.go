//go:build integration

package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	"github.com/sergezossimov0/meters/internal/auth"
	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/service"
	"github.com/sergezossimov0/meters/internal/storage/postgres"
	"github.com/sergezossimov0/meters/internal/storage/postgres/pgtest"
)

// The bill on PostgreSQL for last month in Asia/Almaty (spec п. 8.2): the
// line's consumption is the one GET …/consumption gives for the month, the
// amount is consumption × the tariff on the first day, rounded half-up, and
// a decrease within the month asks for review.
func TestBills_Postgres(t *testing.T) {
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
		Tariffs: service.NewTariffs(postgres.NewTariffs(pool, log)),
		Bills:   service.NewBills(postgres.NewBilling(pool, log), postgres.NewUsers(pool, log), almaty),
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

	// Last month in Almaty, whole and in the past.
	now := time.Now().In(almaty)
	m, err := domain.ParseMonth(time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, almaty).Format("2006-01"), almaty)
	if err != nil {
		t.Fatal(err)
	}

	send("create")
	var id int64
	if err := pool.QueryRow(ctx, `SELECT id FROM devices WHERE serial = 'WM-1'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	rec := e.do(t, http.MethodPost, fmt.Sprintf("/api/admin/devices/%d/approve", id),
		`{"subtype_code":"cold_water","owner_login":"alice","address":"Алматы","initial_value":"100"}`, admin)
	jsonOf(t, rec, http.StatusOK)
	// Approved ten days before the month, so the history below lies after it.
	if _, err := pool.Exec(ctx, `UPDATE devices SET activated_at = $2 WHERE id = $1`, id, m.From.AddDate(0, 0, -10)); err != nil {
		t.Fatal(err)
	}
	mid := m.From.Add(m.To.Sub(m.From) / 2)
	res := send("readings",
		domain.ReadingRequest{MeasuredAt: m.From.AddDate(0, 0, -1), Value: "105"}, // the count at the start
		domain.ReadingRequest{MeasuredAt: m.From, Value: "110"},                   // exactly at the start: in the month
		domain.ReadingRequest{MeasuredAt: mid, Value: "120"},
		domain.ReadingRequest{MeasuredAt: mid.Add(time.Hour), Value: "115"}, // decrease: skipped, needs review
		domain.ReadingRequest{MeasuredAt: m.To.Add(-time.Hour), Value: "130.5"},
	)
	if res.Accepted != 5 {
		t.Fatalf("batch: %+v", res)
	}

	for _, body := range []string{
		fmt.Sprintf(`{"subtype_code":"cold_water","price":"100","valid_from":%q}`, m.FirstDay.AddDate(0, -1, 0).Format(time.DateOnly)),
		fmt.Sprintf(`{"subtype_code":"cold_water","price":"12.3456","valid_from":%q}`, m.FirstDay.Format(time.DateOnly)),
		fmt.Sprintf(`{"subtype_code":"cold_water","price":"999","valid_from":%q}`, m.FirstDay.AddDate(0, 0, 1).Format(time.DateOnly)),
	} {
		jsonOf(t, e.do(t, http.MethodPost, "/api/admin/tariffs", body, admin), http.StatusCreated)
	}

	var report consumptionJSON
	rec = e.do(t, http.MethodGet, fmt.Sprintf("/api/devices/%d/consumption?from=%s&to=%s&granularity=month",
		id, m.From.Format(time.DateOnly), m.To.Format(time.DateOnly)), "", alice)
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil || len(report.Periods) != 1 {
		t.Fatalf("consumption: %d %s", rec.Code, rec.Body)
	}

	var b billJSON
	if err := json.Unmarshal(e.do(t, http.MethodGet, "/api/bills/"+m.Name, "", alice).Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if len(b.Lines) != 1 {
		t.Fatalf("bill %+v", b)
	}
	l := b.Lines[0]
	consumption := report.Periods[0].Consumption
	price := decimal.RequireFromString("12.3456")
	wantAmount := decimal.New(int64(consumption), -3).Mul(price).Round(2).StringFixed(2)
	if consumption.String() != "25.500" || l.Consumption != consumption {
		t.Errorf("consumption: bill %v, report %v; want 25.500 both", l.Consumption, consumption)
	}
	if l.Price == nil || *l.Price != "12.3456" || l.Amount == nil || *l.Amount != wantAmount || wantAmount != "314.81" {
		t.Errorf("line %+v; want price 12.3456, amount %s (25.5 × 12.3456 = 314.8128)", l, wantAmount)
	}
	if b.Total != "314.81" || !b.NeedsReview || !l.NeedsReview || len(l.Reasons) != 1 || l.Reasons[0] != domain.ReasonDecrease {
		t.Errorf("bill %+v; want total 314.81 and review for the decrease", b)
	}

	var other billJSON
	if err := json.Unmarshal(e.do(t, http.MethodGet, "/api/bills/"+m.Name, "", bob).Body.Bytes(), &other); err != nil {
		t.Fatal(err)
	}
	if len(other.Lines) != 0 || other.Total != "0.00" || other.NeedsReview {
		t.Errorf("bob's bill %+v, want empty", other)
	}
	if err := json.Unmarshal(e.do(t, http.MethodGet, "/api/bills/"+m.Name+"?owner=alice", "", admin).Body.Bytes(), &other); err != nil {
		t.Fatal(err)
	}
	if len(other.Lines) != 1 || other.Total != "314.81" {
		t.Errorf("admin's bill of alice %+v", other)
	}
}
