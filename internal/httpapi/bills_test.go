package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
)

func TestTariffsAPI(t *testing.T) {
	e := newDevicesAPI(t)
	const path = "/api/admin/tariffs"

	created := jsonOf(t, e.do(t, http.MethodPost, path, `{"subtype_code":"cold_water","price":"180","valid_from":"2026-01-01"}`, e.admin),
		http.StatusCreated).(map[string]any)
	if created["subtype_code"] != "cold_water" || created["unit"] != "m3" || created["price"] != "180.00" ||
		created["valid_from"] != "2026-01-01" || created["id"] == nil {
		t.Errorf("created tariff %v", created)
	}
	for _, tt := range []struct {
		body string
		want int
	}{
		{`{"subtype_code":"cold_water","price":"200","valid_from":"2026-01-01"}`, http.StatusConflict},
		{`{"subtype_code":"hot_water","price":"1","valid_from":"2026-01-01"}`, http.StatusUnprocessableEntity},
		{`{"subtype_code":"cold_water","price":"1.23456","valid_from":"2026-02-01"}`, http.StatusBadRequest},
		{`{"subtype_code":"cold_water","price":180,"valid_from":"2026-02-01"}`, http.StatusBadRequest}, // a number, not a string
		{`{"subtype_code":"cold_water","price":"1","valid_from":"2026-02-30"}`, http.StatusBadRequest},
		{`{"subtype_code":"cold_water","price":"1","valid_from":"2026-02-01","x":1}`, http.StatusBadRequest},
	} {
		if rec := e.do(t, http.MethodPost, path, tt.body, e.admin); rec.Code != tt.want {
			t.Errorf("POST %s: %d %s, want %d", tt.body, rec.Code, rec.Body, tt.want)
		}
	}
	e.do(t, http.MethodPost, path, `{"subtype_code":"cold_water","price":"12.3456","valid_from":"2026-03-01"}`, e.admin)

	list := jsonOf(t, e.do(t, http.MethodGet, path+"?subtype=cold_water", "", e.admin), http.StatusOK).([]any)
	var prices []string
	for _, x := range list {
		prices = append(prices, x.(map[string]any)["price"].(string))
	}
	if !slices.Equal(prices, []string{"180.00", "12.3456"}) {
		t.Errorf("listed prices %v", prices)
	}
	if got := jsonOf(t, e.do(t, http.MethodGet, path+"?subtype=nope", "", e.admin), http.StatusOK).([]any); len(got) != 0 {
		t.Errorf("unknown subtype lists %v", got)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if rec := e.do(t, method, path, `{}`, e.alice); rec.Code != http.StatusForbidden {
			t.Errorf("%s by a customer: %d, want 403", method, rec.Code)
		}
		if rec := e.do(t, method, path, `{}`, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a token: %d, want 401", method, rec.Code)
		}
	}
}

func TestBillsAPI(t *testing.T) {
	e := newDevicesAPI(t)
	now := time.Now().UTC()
	month := now.Format("2006-01")
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	inMonth := func(frac int) time.Time { return start.Add(now.Sub(start) * time.Duration(frac) / 4) }

	a := e.approved(t, "A", "alice", "100")
	e.approved(t, "B", "bob", "0")
	e.sendState(t, "A", inMonth(1), "101.5", domain.DeviceState{})
	e.sendState(t, "A", inMonth(2), "103.25", domain.DeviceState{})

	bill := func(token, query string) map[string]any {
		t.Helper()
		return jsonOf(t, e.do(t, http.MethodGet, "/api/bills/"+month+query, "", token), http.StatusOK).(map[string]any)
	}
	lineSerials := func(b map[string]any) []string {
		out := []string{}
		for _, l := range b["lines"].([]any) {
			out = append(out, l.(map[string]any)["serial"].(string))
		}
		return out
	}

	// No tariff yet: price and amount are null, the bill needs review.
	b := bill(e.alice, "")
	line := b["lines"].([]any)[0].(map[string]any)
	if b["period"] != month || b["total"] != "0.00" || b["needs_review"] != true ||
		line["price"] != nil || line["amount"] != nil || line["needs_review"] != true ||
		fmt.Sprint(line["reasons"]) != "[no_tariff]" || line["consumption"] != "3.250" {
		t.Errorf("bill without a tariff: %v", b)
	}

	e.do(t, http.MethodPost, "/api/admin/tariffs", `{"subtype_code":"cold_water","price":"180","valid_from":"2026-01-01"}`, e.admin)
	b = bill(e.alice, "")
	line = b["lines"].([]any)[0].(map[string]any)
	want := map[string]any{
		"device_id": float64(a), "serial": "A", "owner_login": "alice", "subtype": "cold_water", "unit": "m3",
		"consumption": "3.250", "price": "180.00", "amount": "585.00", "needs_review": false, "reasons": []any{},
	}
	if fmt.Sprint(line) != fmt.Sprint(want) || b["total"] != "585.00" || b["needs_review"] != false {
		t.Errorf("alice's bill: %v\nwant line %v", b, want)
	}

	for _, tt := range []struct {
		name, token, query string
		want               []string
	}{
		{"alice", e.alice, "", []string{"A"}},
		{"alice cannot filter", e.alice, "?owner=bob", []string{"A"}},
		{"bob", e.bob, "", []string{"B"}},
		{"admin", e.admin, "", []string{"A", "B"}},
		{"admin, owner", e.admin, "?owner=bob", []string{"B"}},
		{"admin, unknown owner", e.admin, "?owner=nobody", []string{}},
	} {
		if got := lineSerials(bill(tt.token, tt.query)); !slices.Equal(got, tt.want) {
			t.Errorf("%s: lines %v, want %v", tt.name, got, tt.want)
		}
	}
	for _, p := range []string{"/api/bills/2026-13", "/api/bills/2026-1", "/api/bills/" + month + "?owner=x!"} {
		if rec := e.do(t, http.MethodGet, p, "", e.admin); rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s: %d %s, want 400", p, rec.Code, rec.Body)
		}
	}
	if rec := e.do(t, http.MethodGet, "/api/bills/"+month, "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token: %d, want 401", rec.Code)
	}
}

type brokenBills struct{}

func (brokenBills) Month(context.Context, string, *int64, string) (domain.Bill, error) {
	return domain.Bill{}, errors.New("db down")
}

func (brokenBills) Create(context.Context, string, string, string) (domain.Tariff, error) {
	return domain.Tariff{}, errors.New("db down")
}

func (brokenBills) List(context.Context, string) ([]domain.Tariff, error) {
	return nil, errors.New("db down")
}

func TestBillsAPI_InternalError(t *testing.T) {
	e := newDevicesAPI(t)
	h := NewRouter(Deps{Log: zap.NewNop(), MaxBodyBytes: 1 << 10, Tokens: e.tokens, Tariffs: brokenBills{}, Bills: brokenBills{}})
	e.h = h
	for _, r := range [][3]string{
		{http.MethodGet, "/api/bills/2026-10", ""},
		{http.MethodGet, "/api/admin/tariffs", ""},
		{http.MethodPost, "/api/admin/tariffs", `{"subtype_code":"cold_water","price":"1","valid_from":"2026-01-01"}`},
	} {
		if rec := e.do(t, r[0], r[1], r[2], e.admin); rec.Code != http.StatusInternalServerError || rec.Body.String() == "" {
			t.Errorf("%s %s: %d %s, want 500", r[0], r[1], rec.Code, rec.Body)
		}
	}
}
