package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"

	"github.com/sergezossimov0/meters/internal/auth"
	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/service"
	"github.com/sergezossimov0/meters/internal/storage/memory"
)

// devicesEnv is the router over memory storage with users, the subtype
// cold_water (m3) and the device service; devices are created through the
// ingest service, as a gateway would.
type devicesEnv struct {
	apiEnv
	ingest   *service.Ingest
	readings *memory.Readings
	admin    string
	alice    string // customer tokens
	bob      string
}

func newDevicesAPI(t *testing.T) devicesEnv {
	t.Helper()
	passwords, err := auth.NewPasswords(bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := auth.NewTokens([]byte(strings.Repeat("k", auth.MinSecretBytes)), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	users, types, readings := memory.NewUsers(), memory.NewMeterTypes(), memory.NewReadings()
	if _, err := types.CreateType(t.Context(), domain.MeterType{Code: "water", Name: "Вода"}); err != nil {
		t.Fatal(err)
	}
	if _, err := types.CreateSubtype(t.Context(), "water", domain.MeterSubtype{Code: "cold_water", Name: "Холодная вода", Unit: "m3"}); err != nil {
		t.Fatal(err)
	}
	tariffs := memory.NewTariffs(types)
	e := devicesEnv{
		apiEnv: apiEnv{tokens: tokens, h: NewRouter(Deps{
			Log: zap.NewNop(), MaxBodyBytes: 1 << 10, Tokens: tokens,
			Users:     service.NewUsers(users, passwords, tokens),
			Devices:   service.NewDevices(memory.NewDevices(readings, users, types), time.UTC),
			Anomalies: service.NewAnomalies(memory.NewAnomalies(readings)),
			Tariffs:   service.NewTariffs(tariffs),
			Bills:     service.NewBills(memory.NewBilling(readings, tariffs), users, time.UTC),
		})},
		ingest: service.NewIngest(readings), readings: readings,
	}
	e.admin = e.issue(t, 1000, domain.RoleAdmin)
	e.alice = e.token(t, e.post("/api/user/register", creds("alice", testPw)))
	e.bob = e.token(t, e.post("/api/user/register", creds("bob", testPw)))
	return e
}

// device creates a device through a batch, with readings if given, and
// returns its id.
func (e devicesEnv) device(t *testing.T, serial string, rs ...domain.ReadingRequest) int64 {
	t.Helper()
	_, _, err := e.ingest.Batch(t.Context(), 1, domain.BatchRequest{BatchID: fmt.Sprintf("%s-%d", serial, time.Now().UnixNano()),
		Items: []domain.ItemRequest{{DeviceSerial: serial, Model: "WM-1", Readings: rs, DeviceStatus: &domain.DeviceState{}}}})
	if err != nil {
		t.Fatal(err)
	}
	d, ok := e.readings.Device(serial)
	if !ok {
		t.Fatalf("%s not created", serial)
	}
	return d.ID
}

func approveBody(owner, initial string) string {
	return fmt.Sprintf(`{"subtype_code":"cold_water","owner_login":%q,"address":"ул. Абая 1, кв. 5","initial_value":%q}`, owner, initial)
}

// approved creates a device and approves it for owner.
func (e devicesEnv) approved(t *testing.T, serial, owner, initial string) int64 {
	t.Helper()
	id := e.device(t, serial)
	if rec := e.do(t, http.MethodPost, fmt.Sprintf("/api/admin/devices/%d/approve", id), approveBody(owner, initial), e.admin); rec.Code != http.StatusOK {
		t.Fatalf("approve %s: %d %s", serial, rec.Code, rec.Body)
	}
	return id
}

// jsonOf decodes a response with the wanted status into a generic value.
func jsonOf(t *testing.T, rec *httptest.ResponseRecorder, want int) any {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d (body %s), want %d", rec.Code, rec.Body, want)
	}
	var v any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("body %s: %v", rec.Body, err)
	}
	return v
}

func TestDevicesAPI_ListAndApprove(t *testing.T) {
	e := newDevicesAPI(t)
	if rec := e.do(t, http.MethodGet, "/api/devices", "", e.admin); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("empty list: %d %s", rec.Code, rec.Body)
	}
	id := e.device(t, "WM-1")

	// The admin sees the pending device with nulls for what approval fills.
	list := jsonOf(t, e.do(t, http.MethodGet, "/api/devices", "", e.admin), http.StatusOK).([]any)
	pending := list[0].(map[string]any)
	for _, key := range []string{"subtype_code", "unit", "address", "initial_value", "activated_at", "owner_login", "state"} {
		if v, ok := pending[key]; !ok || v != nil {
			t.Errorf("pending device: %s = %v (present %v), want null", key, v, ok)
		}
	}
	if pending["status"] != "pending" || pending["serial"] != "WM-1" || pending["model"] != "WM-1" || pending["id"] != float64(id) {
		t.Errorf("pending device %v", pending)
	}
	if rec := e.do(t, http.MethodGet, "/api/devices", "", e.alice); strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("alice sees %s before approval", rec.Body)
	}

	approved := jsonOf(t, e.do(t, http.MethodPost, fmt.Sprintf("/api/admin/devices/%d/approve", id),
		approveBody("Alice", "12.5"), e.admin), http.StatusOK).(map[string]any)
	if approved["status"] != "active" || approved["owner_login"] != "alice" || approved["subtype_code"] != "cold_water" ||
		approved["unit"] != "m3" || approved["initial_value"] != "12.500" || approved["address"] != "ул. Абая 1, кв. 5" ||
		approved["activated_at"] == nil {
		t.Errorf("approved device %v", approved)
	}

	// The owner sees it without owner_login; another customer does not.
	mine := jsonOf(t, e.do(t, http.MethodGet, "/api/devices", "", e.alice), http.StatusOK).([]any)
	if len(mine) != 1 {
		t.Fatalf("alice sees %v", mine)
	}
	if _, ok := mine[0].(map[string]any)["owner_login"]; ok {
		t.Errorf("a customer must not get owner_login: %v", mine[0])
	}
	if rec := e.do(t, http.MethodGet, "/api/devices", "", e.bob); strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("bob sees %s", rec.Body)
	}

	// ?status= filters, for a customer only within their devices.
	e.device(t, "WM-2")
	for _, tt := range []struct {
		token, query string
		want         int
	}{
		{e.admin, "?status=pending", 1}, {e.admin, "?status=active", 1}, {e.admin, "", 2},
		{e.alice, "?status=active", 1}, {e.alice, "?status=pending", 0}, {e.bob, "?status=active", 0},
	} {
		got := jsonOf(t, e.do(t, http.MethodGet, "/api/devices"+tt.query, "", tt.token), http.StatusOK).([]any)
		if len(got) != tt.want {
			t.Errorf("list%s: %d devices, want %d", tt.query, len(got), tt.want)
		}
	}
	if rec := e.do(t, http.MethodGet, "/api/devices?status=deleted", "", e.admin); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown status: %d, want 400", rec.Code)
	}
}

func TestDevicesAPI_ApproveErrors(t *testing.T) {
	e := newDevicesAPI(t)
	id := e.device(t, "WM-1")
	path := fmt.Sprintf("/api/admin/devices/%d/approve", id)
	tests := []struct {
		name, path, body string
		want             int
		text             string
	}{
		{"bad id", "/api/admin/devices/abc/approve", approveBody("alice", "0"), 400, "id"},
		{"unknown device", "/api/admin/devices/999/approve", approveBody("alice", "0"), 404, "device not found"},
		{"malformed JSON", path, `{"subtype_code":`, 400, "malformed"},
		{"unknown field", path, `{"subtype":"cold_water"}`, 400, "unknown field"},
		{"initial_value as a number", path, `{"subtype_code":"cold_water","owner_login":"alice","address":"a","initial_value":1}`, 400, "initial_value"},
		{"empty address", path, `{"subtype_code":"cold_water","owner_login":"alice","address":" ","initial_value":"0"}`, 400, "address"},
		{"negative initial value", path, approveBody("alice", "-1"), 400, "initial_value"},
		{"unknown subtype", path, `{"subtype_code":"hot_water","owner_login":"alice","address":"a","initial_value":"0"}`, 422, "hot_water"},
		{"unknown owner", path, approveBody("nobody", "0"), 422, "nobody"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := e.do(t, http.MethodPost, tt.path, tt.body, e.admin)
			if rec.Code != tt.want || !strings.Contains(errorBody(t, rec), tt.text) {
				t.Errorf("%d %s; want %d about %q", rec.Code, rec.Body, tt.want, tt.text)
			}
		})
	}
	if rec := e.do(t, http.MethodPost, path, approveBody("alice", "0"), e.admin); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	rec := e.do(t, http.MethodPost, path, approveBody("bob", "0"), e.admin)
	if rec.Code != http.StatusConflict || errorBody(t, rec) != "cannot approve a device in status active" {
		t.Errorf("approve again: %d %s; want 409 with the reason", rec.Code, rec.Body)
	}
}

func TestDevicesAPI_Status(t *testing.T) {
	e := newDevicesAPI(t)
	id := e.approved(t, "WM-1", "alice", "0")
	p := e.device(t, "WM-2")
	path := func(id int64, action string) string { return fmt.Sprintf("/api/admin/devices/%d/%s", id, action) }
	for _, step := range []struct {
		id     int64
		action string
		code   int
		status string // in the answer, for 200
	}{
		{id, "block", 200, "blocked"}, {id, "block", 200, "blocked"}, {id, "reject", 409, ""},
		{id, "unblock", 200, "active"}, {id, "unblock", 200, "active"},
		{p, "block", 409, ""}, {p, "reject", 200, "rejected"}, {p, "reject", 200, "rejected"}, {p, "unblock", 409, ""},
		{999, "block", 404, ""}, {999, "reject", 404, ""}, {999, "unblock", 404, ""},
	} {
		rec := e.do(t, http.MethodPost, path(step.id, step.action), "", e.admin)
		if rec.Code != step.code {
			t.Errorf("%s %d: %d %s, want %d", step.action, step.id, rec.Code, rec.Body, step.code)
			continue
		}
		if step.code == http.StatusOK {
			if d := jsonOf(t, rec, http.StatusOK).(map[string]any); d["status"] != step.status {
				t.Errorf("%s %d: status %v, want %s", step.action, step.id, d["status"], step.status)
			}
		}
	}
}

func TestDevicesAPI_Roles(t *testing.T) {
	e := newDevicesAPI(t)
	id := e.approved(t, "WM-1", "alice", "0")
	reads := []string{
		"/api/devices",
		fmt.Sprintf("/api/devices/%d/readings?from=2026-10-01T00:00:00Z&to=2026-10-02T00:00:00Z", id),
		fmt.Sprintf("/api/devices/%d/consumption?from=2026-10-01&to=2026-10-02&granularity=day", id),
	}
	for _, p := range reads {
		if rec := e.do(t, http.MethodGet, p, "", ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without a token: %d, want 401", p, rec.Code)
		}
	}
	for _, action := range []string{"approve", "reject", "block", "unblock"} {
		p := fmt.Sprintf("/api/admin/devices/%d/%s", id, action)
		if rec := e.do(t, http.MethodPost, p, approveBody("alice", "0"), e.alice); rec.Code != http.StatusForbidden {
			t.Errorf("customer %s: %d, want 403", action, rec.Code)
		}
		if rec := e.do(t, http.MethodPost, p, approveBody("alice", "0"), ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a token: %d, want 401", action, rec.Code)
		}
	}
	// A foreign device is 404, not 403 (spec п. 4).
	for _, p := range reads[1:] {
		if rec := e.do(t, http.MethodGet, p, "", e.bob); rec.Code != http.StatusNotFound {
			t.Errorf("bob GET %s: %d, want 404", p, rec.Code)
		}
	}
}

func TestDevicesAPI_Readings(t *testing.T) {
	e := newDevicesAPI(t)
	h := time.Now().UTC().Truncate(time.Hour).Add(-5 * time.Hour)
	id := e.approved(t, "WM-1", "alice", "10")
	e.device(t, "WM-1", domain.ReadingRequest{MeasuredAt: h, Value: "12"},
		domain.ReadingRequest{MeasuredAt: h.Add(time.Hour), Value: "11.5"}, // below 12: decrease
		domain.ReadingRequest{MeasuredAt: h.Add(2 * time.Hour), Value: "13.25"})
	q := fmt.Sprintf("/api/devices/%d/readings?from=%s&to=%s", id, h.Format(time.RFC3339), h.Add(3*time.Hour).Format(time.RFC3339))

	rec := e.do(t, http.MethodGet, q, "", e.alice)
	want := fmt.Sprintf(`[{"measured_at":%q,"value":"12.000","is_decrease":false},`+
		`{"measured_at":%q,"value":"11.500","is_decrease":true},`+
		`{"measured_at":%q,"value":"13.250","is_decrease":false}]`,
		h.Format(time.RFC3339), h.Add(time.Hour).Format(time.RFC3339), h.Add(2*time.Hour).Format(time.RFC3339))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("readings: %d %s\n want %s", rec.Code, rec.Body, want)
	}
	if rec := e.do(t, http.MethodGet, q, "", e.admin); rec.Code != http.StatusOK {
		t.Errorf("admin reads: %d", rec.Code)
	}
	for _, bad := range []string{
		fmt.Sprintf("/api/devices/%d/readings", id),
		fmt.Sprintf("/api/devices/%d/readings?from=yesterday&to=2026-10-02T00:00:00Z", id),
		fmt.Sprintf("/api/devices/%d/readings?from=2026-10-02T00:00:00Z&to=2026-10-01T00:00:00Z", id),
		fmt.Sprintf("/api/devices/%d/readings?from=2026-01-01T00:00:00Z&to=2027-01-03T00:00:00Z", id),
	} {
		if rec := e.do(t, http.MethodGet, bad, "", e.alice); rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s: %d %s, want 400", bad, rec.Code, rec.Body)
		}
	}
}

func TestDevicesAPI_Consumption(t *testing.T) {
	e := newDevicesAPI(t)
	id := e.approved(t, "WM-1", "alice", "10")
	now := time.Now().UTC()
	e.device(t, "WM-1", domain.ReadingRequest{MeasuredAt: now.Add(-time.Minute), Value: "12.5"})
	today := now.Format(time.DateOnly)
	tomorrow := now.AddDate(0, 0, 1).Format(time.DateOnly)
	yesterday := now.AddDate(0, 0, -1).Format(time.DateOnly)

	rec := e.do(t, http.MethodGet, fmt.Sprintf("/api/devices/%d/consumption?from=%s&to=%s&granularity=day", id, yesterday, tomorrow), "", e.alice)
	want := fmt.Sprintf(`{"unit":"m3","granularity":"day","periods":[`+
		`{"from":%q,"to":%q,"consumption":"0.000"},{"from":%q,"to":%q,"consumption":"2.500"}]}`,
		yesterday, today, today, tomorrow)
	// The reading came a minute ago, the approval just before it.
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("consumption: %d %s\n want %s", rec.Code, rec.Body, want)
	}

	p := e.device(t, "WM-2")
	rec = e.do(t, http.MethodGet, fmt.Sprintf("/api/devices/%d/consumption?from=%s&to=%s&granularity=month", p, today, tomorrow), "", e.admin)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"unit":null`) || !strings.Contains(rec.Body.String(), `"consumption":"0.000"`) {
		t.Errorf("pending device: %d %s; want unit null and zero", rec.Code, rec.Body)
	}
	for _, bad := range []string{"?from=2026-10-01&to=2026-11-01", "?from=2026-10-01&to=2026-11-01&granularity=week",
		"?from=2026-10-01T00:00:00Z&to=2026-11-01&granularity=day", "?from=2026-01-01&to=2027-01-03&granularity=day"} {
		if rec := e.do(t, http.MethodGet, fmt.Sprintf("/api/devices/%d/consumption%s", id, bad), "", e.alice); rec.Code != http.StatusBadRequest {
			t.Errorf("consumption%s: %d %s, want 400", bad, rec.Code, rec.Body)
		}
	}
}

type brokenDevices struct{}

func (brokenDevices) List(context.Context, *int64, string) ([]domain.Device, error) {
	return nil, errDBDown
}
func (brokenDevices) Approve(context.Context, int64, string, string, string, string) (domain.Device, error) {
	return domain.Device{}, errDBDown
}
func (brokenDevices) Reject(context.Context, int64) (domain.Device, error) {
	return domain.Device{}, errDBDown
}
func (brokenDevices) Block(context.Context, int64) (domain.Device, error) {
	return domain.Device{}, errDBDown
}
func (brokenDevices) Unblock(context.Context, int64) (domain.Device, error) {
	return domain.Device{}, errDBDown
}
func (brokenDevices) Readings(context.Context, int64, *int64, string, string) ([]domain.Reading, error) {
	return nil, errDBDown
}
func (brokenDevices) Consumption(context.Context, int64, *int64, string, string, string) (domain.ConsumptionReport, error) {
	return domain.ConsumptionReport{}, errDBDown
}

func TestDevicesAPI_InternalError(t *testing.T) {
	e := newAPI(t)
	e.h = NewRouter(Deps{Log: zap.NewNop(), MaxBodyBytes: 1 << 10, Tokens: e.tokens, Devices: brokenDevices{}})
	admin := e.issue(t, 1, domain.RoleAdmin)
	for _, rec := range []*httptest.ResponseRecorder{
		e.do(t, http.MethodGet, "/api/devices", "", admin),
		e.do(t, http.MethodGet, "/api/devices/1/readings?from=2026-10-01T00:00:00Z&to=2026-10-02T00:00:00Z", "", admin),
		e.do(t, http.MethodGet, "/api/devices/1/consumption?from=2026-10-01&to=2026-10-02&granularity=day", "", admin),
		e.do(t, http.MethodPost, "/api/admin/devices/1/approve", approveBody("alice", "0"), admin),
		e.do(t, http.MethodPost, "/api/admin/devices/1/reject", "", admin),
		e.do(t, http.MethodPost, "/api/admin/devices/1/block", "", admin),
		e.do(t, http.MethodPost, "/api/admin/devices/1/unblock", "", admin),
	} {
		if rec.Code != http.StatusInternalServerError || errorBody(t, rec) != "internal error" {
			t.Errorf("%d %s, want 500 internal error", rec.Code, rec.Body)
		}
	}
}
