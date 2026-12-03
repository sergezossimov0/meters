package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
)

func ip(v int) *int { return &v }

// sendState ingests one item of serial with a state and one reading at.
func (e devicesEnv) sendState(t *testing.T, serial string, at time.Time, value string, s domain.DeviceState) {
	t.Helper()
	_, _, err := e.ingest.Batch(t.Context(), 1, domain.BatchRequest{BatchID: fmt.Sprintf("%s-%d", serial, time.Now().UnixNano()),
		Items: []domain.ItemRequest{{DeviceSerial: serial, Model: "WM-1", DeviceStatus: &s,
			Readings: []domain.ReadingRequest{{MeasuredAt: at, Value: value}}}}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAnomaliesAPI(t *testing.T) {
	e := newDevicesAPI(t)
	h := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
	a := e.approved(t, "A", "alice", "0")
	b := e.approved(t, "B", "bob", "0")
	e.sendState(t, "A", h.Add(-time.Hour), "100", domain.DeviceState{})                          // reference for the roll-back
	e.sendState(t, "A", h, "90", domain.DeviceState{BatteryPct: ip(5)})                          // decrease + low_battery
	e.sendState(t, "B", h.Add(time.Hour), "1", domain.DeviceState{ErrorCodes: &[]string{"E07"}}) // device_error

	list := func(token, query string) []any {
		t.Helper()
		return jsonOf(t, e.do(t, http.MethodGet, "/api/anomalies"+query, "", token), http.StatusOK).([]any)
	}
	all := list(e.admin, "")
	if len(all) != 3 {
		t.Fatalf("admin sees %v", all)
	}
	first := all[0].(map[string]any) // B's device_error started latest
	if first["code"] != "device_error" || first["status"] != "open" || first["device_serial"] != "B" ||
		first["device_id"] != float64(b) || first["resolved_at"] != nil ||
		fmt.Sprint(first["details"]) != "map[error_codes:[E07]]" || first["started_at"] != h.Add(time.Hour).Format(time.RFC3339) {
		t.Errorf("first anomaly %v", first)
	}
	for _, tt := range []struct {
		token, query string
		want         int
	}{
		{e.alice, "", 2}, {e.bob, "", 1}, {e.alice, "?status=open", 2}, {e.alice, "?status=resolved", 0},
		{e.admin, fmt.Sprintf("?device_id=%d", a), 2}, {e.alice, fmt.Sprintf("?device_id=%d", b), 0},
	} {
		if got := list(tt.token, tt.query); len(got) != tt.want {
			t.Errorf("list%s: %d anomalies, want %d", tt.query, len(got), tt.want)
		}
	}
	for _, q := range []string{"?status=closed", "?device_id=abc", "?device_id=0"} {
		if rec := e.do(t, http.MethodGet, "/api/anomalies"+q, "", e.alice); rec.Code != http.StatusBadRequest {
			t.Errorf("list%s: %d %s, want 400", q, rec.Code, rec.Body)
		}
	}

	id := int64(first["id"].(float64))
	path := fmt.Sprintf("/api/admin/anomalies/%d/resolve", id)
	if rec := e.do(t, http.MethodPost, path, "", e.bob); rec.Code != http.StatusForbidden {
		t.Errorf("customer resolves: %d, want 403", rec.Code)
	}
	if rec := e.do(t, http.MethodPost, path, "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("resolve without a token: %d, want 401", rec.Code)
	}
	if rec := e.do(t, http.MethodGet, "/api/anomalies", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("list without a token: %d, want 401", rec.Code)
	}
	var resolvedAt any
	for i := range 2 { // a repeat is no error and changes nothing
		got := jsonOf(t, e.do(t, http.MethodPost, path, "", e.admin), http.StatusOK).(map[string]any)
		if got["status"] != "resolved" || got["resolved_at"] == nil || (i == 1 && got["resolved_at"] != resolvedAt) {
			t.Errorf("resolve #%d: %v", i+1, got)
		}
		resolvedAt = got["resolved_at"]
	}
	if rec := e.do(t, http.MethodPost, "/api/admin/anomalies/999/resolve", "", e.admin); rec.Code != http.StatusNotFound {
		t.Errorf("unknown anomaly: %d, want 404", rec.Code)
	}
	if got := list(e.bob, "?status=resolved"); len(got) != 1 {
		t.Errorf("bob's resolved anomalies: %v", got)
	}
}

// The device list carries the last state; a device without one has null.
func TestDevicesAPI_State(t *testing.T) {
	e := newDevicesAPI(t)
	h := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	e.approved(t, "A", "alice", "0")
	e.device(t, "P")
	e.sendState(t, "A", h, "1", domain.DeviceState{BatteryPct: ip(55), RSSI: ip(-101)})

	list := jsonOf(t, e.do(t, http.MethodGet, "/api/devices", "", e.admin), http.StatusOK).([]any)
	a, p := list[0].(map[string]any), list[1].(map[string]any)
	st, ok := a["state"].(map[string]any)
	if !ok || st["battery_pct"] != 55.0 || st["rssi"] != -101.0 || fmt.Sprint(st["error_codes"]) != "[]" ||
		st["reported_at"] != h.Format(time.RFC3339) || st["updated_at"] == nil {
		t.Errorf("state of A: %v", a["state"])
	}
	if p["state"] != nil {
		t.Errorf("state of a device that reported none: %v, want null", p["state"])
	}
	// A field never reported is null, not 0.
	e.sendState(t, "P", h, "1", domain.DeviceState{RSSI: ip(-90)})
	list = jsonOf(t, e.do(t, http.MethodGet, "/api/devices?status=pending", "", e.admin), http.StatusOK).([]any)
	if st := list[0].(map[string]any)["state"].(map[string]any); st["battery_pct"] != nil || st["rssi"] != -90.0 {
		t.Errorf("state of P: %v", st)
	}
}

type brokenAnomalies struct{}

func (brokenAnomalies) List(context.Context, *int64, string, string) ([]domain.Anomaly, error) {
	return nil, errDBDown
}
func (brokenAnomalies) Resolve(context.Context, int64) (domain.Anomaly, error) {
	return domain.Anomaly{}, errDBDown
}

func TestAnomaliesAPI_InternalError(t *testing.T) {
	e := newAPI(t)
	e.h = NewRouter(Deps{Log: zap.NewNop(), MaxBodyBytes: 1 << 10, Tokens: e.tokens, Anomalies: brokenAnomalies{}})
	admin := e.issue(t, 1, domain.RoleAdmin)
	for _, rec := range []*httptest.ResponseRecorder{
		e.do(t, http.MethodGet, "/api/anomalies", "", admin),
		e.do(t, http.MethodPost, "/api/admin/anomalies/1/resolve", "", admin),
	} {
		if rec.Code != http.StatusInternalServerError || !strings.Contains(errorBody(t, rec), "internal error") {
			t.Errorf("%d %s, want 500", rec.Code, rec.Body)
		}
	}
}
