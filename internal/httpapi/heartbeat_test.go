package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/sign"
)

const heartbeatPath = "/gateway/v1/heartbeat"

// heartbeatBody is a valid snapshot as JSON; extra is spliced in.
func heartbeatBody(boot string, seq int, extra string) string {
	return fmt.Sprintf(`{"boot_id":%q,"seq":%d,"sent_at":%q,"report_interval_s":10,`+
		`"uptime_s":120,"buffered_readings":5,"devices_heard":3,`+
		`"totals":{"readings_collected":100,"batches_sent":4,"send_errors":0,"send_retries":1},`+
		`"host":{"mem_total_bytes":1000,"mem_free_bytes":400,"cpu_pct":[10.5,20],"disk_free_bytes":5000},`+
		`"runtime":{"heap_alloc_bytes":2048,"goroutines":9}%s}`,
		boot, seq, time.Now().UTC().Format(time.RFC3339), extra)
}

func (e gatewayEnv) heartbeat(body string) *httptest.ResponseRecorder {
	return e.send(heartbeatPath, body, e.key, sign.Sum([]byte(body), testSignKey))
}

// adminDo sends an admin request through the gateway env's router.
func (e gatewayEnv) adminDo(t *testing.T, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+e.adminToken(t))
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func TestHeartbeat_AppliedAndRepeated(t *testing.T) {
	e := newGatewayAPI(t, testSignKey)
	boot := domain.NewBootID()
	body := heartbeatBody(boot, 1, "")

	rec := e.heartbeat(body)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"applied":true}` {
		t.Fatalf("first: %d %s", rec.Code, rec.Body)
	}
	if !sign.Verify(rec.Body.Bytes(), testSignKey, rec.Header().Get(sign.Header)) {
		t.Error("the answer must be signed")
	}
	if rec := e.heartbeat(body); strings.TrimSpace(rec.Body.String()) != `{"applied":false}` {
		t.Errorf("repeat: %d %s, want applied false", rec.Code, rec.Body)
	}
	// A newer gateway may send fields this server does not know.
	if rec := e.heartbeat(heartbeatBody(boot, 2, `,"temperature_c":41`)); strings.TrimSpace(rec.Body.String()) != `{"applied":true}` {
		t.Errorf("unknown field: %d %s, want applied", rec.Code, rec.Body)
	}
}

func TestHeartbeat_Invalid(t *testing.T) {
	e := newGatewayAPI(t, testSignKey)
	boot := domain.NewBootID()
	tests := []struct{ name, body, wantErr string }{
		{"boot_id", heartbeatBody("not-a-uuid", 1, ""), "boot_id"},
		{"seq 0", heartbeatBody(boot, 0, ""), "seq"},
		{"negative seq", strings.Replace(heartbeatBody(boot, 1, ""), `"seq":1`, `"seq":-1`, 1), "seq"},
		{"cpu above 100", strings.Replace(heartbeatBody(boot, 1, ""), `[10.5,20]`, `[101]`, 1), "cpu_pct"},
		{"no sent_at", strings.Replace(heartbeatBody(boot, 1, ""), `"sent_at"`, `"sent_at_old"`, 1), "sent_at"},
		{"not JSON", `{"boot_id":`, "malformed JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := e.heartbeat(tt.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(errorBody(t, rec), tt.wantErr) {
				t.Errorf("got %d %s, want 400 about %q", rec.Code, rec.Body, tt.wantErr)
			}
		})
	}
	// The key is checked first, as for readings.
	if rec := e.send(heartbeatPath, heartbeatBody(boot, 1, ""), "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a key: %d, want 401", rec.Code)
	}
	if rec := e.send(heartbeatPath, heartbeatBody(boot, 1, ""), e.blocked, ""); rec.Code != http.StatusForbidden {
		t.Errorf("blocked gateway: %d, want 403", rec.Code)
	}
}

func TestGatewayStatus(t *testing.T) {
	e := newGatewayAPI(t, testSignKey)
	id := e.activeID(t)
	path := fmt.Sprintf("/api/admin/gateways/%d/status", id)

	if rec := e.adminDo(t, http.MethodGet, path); rec.Code != http.StatusNotFound {
		t.Fatalf("before any heartbeat: %d %s, want 404", rec.Code, rec.Body)
	}
	boot := domain.NewBootID()
	e.heartbeat(heartbeatBody(boot, 7, ""))

	rec := e.adminDo(t, http.MethodGet, path)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: %d %s", rec.Code, rec.Body)
	}
	var got struct {
		ReceivedAt time.Time        `json:"received_at"`
		Heartbeat  domain.Heartbeat `json:"heartbeat"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ReceivedAt.IsZero() || got.Heartbeat.BootID != boot || got.Heartbeat.Seq != 7 ||
		got.Heartbeat.Totals.SendRetries != 1 || len(got.Heartbeat.Host.CPUPct) != 2 {
		t.Errorf("status = %+v", got)
	}

	if rec := e.adminDo(t, http.MethodGet, "/api/admin/gateways/999/status"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown gateway: %d, want 404", rec.Code)
	}
	if rec := e.adminDo(t, http.MethodGet, "/api/admin/gateways/x/status"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad id: %d, want 400", rec.Code)
	}
}

// The list shows the link state: no_data, online, then offline once three
// report intervals pass without a heartbeat; blocked wins.
func TestGatewayList_Connection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newGatewayAPI(t, testSignKey)
		states := func() map[string]string {
			rec := e.adminDo(t, http.MethodGet, "/api/admin/gateways")
			var list []struct {
				Name       string `json:"name"`
				Connection string `json:"connection"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
				t.Fatalf("list %s: %v", rec.Body, err)
			}
			out := map[string]string{}
			for _, g := range list {
				out[g.Name] = g.Connection
			}
			return out
		}
		if s := states(); s["active"] != "no_data" || s["blocked"] != "blocked" {
			t.Fatalf("before heartbeats: %v", s)
		}
		e.heartbeat(heartbeatBody(domain.NewBootID(), 1, "")) // report_interval_s 10
		if s := states(); s["active"] != "online" {
			t.Errorf("after a heartbeat: %v", s)
		}
		time.Sleep(30 * time.Second)
		if s := states(); s["active"] != "online" {
			t.Errorf("after exactly 3 intervals: %v", s)
		}
		time.Sleep(time.Second)
		if s := states(); s["active"] != "offline" {
			t.Errorf("after 31 s: %v", s)
		}
	})
}

// adminToken issues an admin token for the env's router.
func (e gatewayEnv) adminToken(t *testing.T) string {
	t.Helper()
	token, err := e.tokens.Issue(1, domain.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// activeID returns the id of the active gateway.
func (e gatewayEnv) activeID(t *testing.T) int64 {
	t.Helper()
	g, err := e.svc.Authenticate(t.Context(), e.key)
	if err != nil {
		t.Fatal(err)
	}
	return g.ID
}
