package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/httpapi/middleware"
)

// DeviceService is what the device handlers need; *service.Devices
// implements it. owner nil means the admin, who sees every device.
type DeviceService interface {
	List(ctx context.Context, owner *int64, status string) ([]domain.Device, error)
	Approve(ctx context.Context, id int64, subtypeCode, ownerLogin, address, initialValue string) (domain.Device, error)
	Reject(ctx context.Context, id int64) (domain.Device, error)
	Block(ctx context.Context, id int64) (domain.Device, error)
	Unblock(ctx context.Context, id int64) (domain.Device, error)
	Readings(ctx context.Context, id int64, owner *int64, from, to string) ([]domain.Reading, error)
	Consumption(ctx context.Context, id int64, owner *int64, from, to, granularity string) (domain.ConsumptionReport, error)
}

// stateJSON is the last technical state of a device (spec п. 6.2): a field
// never reported is null; error_codes is [] until codes are reported.
type stateJSON struct {
	BatteryPct *int      `json:"battery_pct"`
	RSSI       *int      `json:"rssi"`
	ErrorCodes []string  `json:"error_codes"`
	ReportedAt time.Time `json:"reported_at"` // the moment the state belongs to
	UpdatedAt  time.Time `json:"updated_at"`  // when the server stored it
}

func toStateJSON(s *domain.DeviceStateRecord) *stateJSON {
	if s == nil {
		return nil
	}
	codes := []string{}
	if s.ErrorCodes != nil {
		codes = append(codes, *s.ErrorCodes...)
	}
	return &stateJSON{BatteryPct: s.BatteryPct, RSSI: s.RSSI, ErrorCodes: codes, ReportedAt: s.ReportedAt, UpdatedAt: s.UpdatedAt}
}

// deviceJSON is a device as a customer sees it; state is null until the
// device reported one.
type deviceJSON struct {
	ID           int64               `json:"id"`
	Serial       string              `json:"serial"`
	Model        string              `json:"model"`
	Status       domain.DeviceStatus `json:"status"`
	SubtypeCode  *string             `json:"subtype_code"` // null until approval, as below
	Unit         *string             `json:"unit"`
	Address      *string             `json:"address"`
	InitialValue *domain.Value       `json:"initial_value"`
	GatewayID    int64               `json:"gateway_id"`
	CreatedAt    time.Time           `json:"created_at"`
	ActivatedAt  *time.Time          `json:"activated_at"`
	State        *stateJSON          `json:"state"`
}

// adminDeviceJSON adds the owner, which only the admin sees.
type adminDeviceJSON struct {
	deviceJSON
	OwnerLogin *string `json:"owner_login"`
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toDeviceJSON(d domain.Device) deviceJSON {
	return deviceJSON{ID: d.ID, Serial: d.Serial, Model: d.Model, Status: d.Status,
		SubtypeCode: nullable(d.SubtypeCode), Unit: nullable(d.Unit), Address: nullable(d.Address),
		InitialValue: d.InitialValue, GatewayID: d.GatewayID, CreatedAt: d.CreatedAt, ActivatedAt: d.ActivatedAt,
		State: toStateJSON(d.State)}
}

func toAdminDeviceJSON(d domain.Device) adminDeviceJSON {
	return adminDeviceJSON{deviceJSON: toDeviceJSON(d), OwnerLogin: nullable(d.OwnerLogin)}
}

// owner is the caller's user ID for customers and nil for the admin. Without
// claims (a route outside Authenticate) it fails closed: no device matches
// owner 0.
func owner(r *http.Request) *int64 {
	c, ok := middleware.ClaimsFrom(r.Context())
	if ok && c.Role == domain.RoleAdmin {
		return nil
	}
	id := c.UserID
	return &id
}

// writeDeviceError maps the device service errors: 400 bad input, 404 no
// such device (or a foreign one), 409 wrong status, 422 unknown subtype or
// owner; anything else is 500.
func writeDeviceError(w http.ResponseWriter, r *http.Request, log *zap.Logger, err error) {
	if writeInvalid(w, err) {
		return
	}
	reason, _ := errors.AsType[*domain.ReasonError](err)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		middleware.WriteError(w, http.StatusNotFound, "device not found")
	case reason != nil && errors.Is(err, domain.ErrWrongStatus):
		middleware.WriteError(w, http.StatusConflict, reason.Error())
	case reason != nil && errors.Is(err, domain.ErrBadReference):
		middleware.WriteError(w, http.StatusUnprocessableEntity, reason.Error())
	default:
		writeInternal(w, r, log, err)
	}
}

// listDevices: GET /api/devices[?status=] → 200 [device, ...] ordered by id:
// the caller's devices, all of them for the admin (with owner_login).
func listDevices(log *zap.Logger, devices DeviceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		own := owner(r)
		list, err := devices.List(r.Context(), own, r.URL.Query().Get("status"))
		if err != nil {
			writeDeviceError(w, r, log, err)
			return
		}
		if own == nil {
			out := make([]adminDeviceJSON, 0, len(list))
			for _, d := range list {
				out = append(out, toAdminDeviceJSON(d))
			}
			writeJSON(w, log, http.StatusOK, out)
			return
		}
		out := make([]deviceJSON, 0, len(list))
		for _, d := range list {
			out = append(out, toDeviceJSON(d))
		}
		writeJSON(w, log, http.StatusOK, out)
	}
}

type approveRequest struct {
	SubtypeCode  string `json:"subtype_code"`
	OwnerLogin   string `json:"owner_login"`
	Address      string `json:"address"`
	InitialValue string `json:"initial_value"`
}

// approveDevice: POST /api/admin/devices/{id}/approve {subtype_code,
// owner_login, address, initial_value} → 200 with the device; 400, 404,
// 409 (not pending), 422 (unknown subtype, owner not a customer).
func approveDevice(log *zap.Logger, devices DeviceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var req approveRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		d, err := devices.Approve(r.Context(), id, req.SubtypeCode, req.OwnerLogin, req.Address, req.InitialValue)
		if err != nil {
			writeDeviceError(w, r, log, err)
			return
		}
		log.Info("device approved", zap.Int64("device_id", id), zap.String("subtype", d.SubtypeCode),
			zap.Int64p("owner_id", d.OwnerID))
		writeJSON(w, log, http.StatusOK, toAdminDeviceJSON(d))
	}
}

// setDeviceStatus: POST /api/admin/devices/{id}/reject|block|unblock → 200
// with the device; a repeat is not an error; 404, 409 (wrong status).
func setDeviceStatus(log *zap.Logger, devices DeviceService, action domain.DeviceAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		// Picked per request: a router without devices must not panic.
		act := map[domain.DeviceAction]func(context.Context, int64) (domain.Device, error){
			domain.ActionReject: devices.Reject, domain.ActionBlock: devices.Block, domain.ActionUnblock: devices.Unblock,
		}[action]
		d, err := act(r.Context(), id)
		if err != nil {
			writeDeviceError(w, r, log, err)
			return
		}
		log.Info("device status set", zap.Int64("device_id", id), zap.String("action", string(action)),
			zap.String("status", string(d.Status)))
		writeJSON(w, log, http.StatusOK, toAdminDeviceJSON(d))
	}
}

type readingJSON struct {
	MeasuredAt time.Time    `json:"measured_at"`
	Value      domain.Value `json:"value"`
	IsDecrease bool         `json:"is_decrease"`
}

// deviceReadings: GET /api/devices/{id}/readings?from&to (RFC 3339, [from,
// to), at most 366 days) → 200 [{measured_at, value, is_decrease}, ...].
func deviceReadings(log *zap.Logger, devices DeviceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		rs, err := devices.Readings(r.Context(), id, owner(r), q.Get("from"), q.Get("to"))
		if err != nil {
			writeDeviceError(w, r, log, err)
			return
		}
		out := make([]readingJSON, 0, len(rs))
		for _, rd := range rs {
			out = append(out, readingJSON{MeasuredAt: rd.MeasuredAt, Value: rd.Value, IsDecrease: rd.IsDecrease})
		}
		writeJSON(w, log, http.StatusOK, out)
	}
}

type periodJSON struct {
	From        string       `json:"from"` // YYYY-MM-DD in TIMEZONE, like the query
	To          string       `json:"to"`
	Consumption domain.Value `json:"consumption"`
}

type consumptionJSON struct {
	Unit        *string            `json:"unit"`
	Granularity domain.Granularity `json:"granularity"`
	Periods     []periodJSON       `json:"periods"`
}

// deviceConsumption: GET /api/devices/{id}/consumption?from&to&granularity
// (dates YYYY-MM-DD in TIMEZONE, [from, to), day or month) → 200 {unit,
// granularity, periods: [{from, to, consumption}, ...]} (spec п. 8.2).
func deviceConsumption(log *zap.Logger, devices DeviceService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		q := r.URL.Query()
		rep, err := devices.Consumption(r.Context(), id, owner(r), q.Get("from"), q.Get("to"), q.Get("granularity"))
		if err != nil {
			writeDeviceError(w, r, log, err)
			return
		}
		out := consumptionJSON{Unit: nullable(rep.Unit), Granularity: rep.Granularity,
			Periods: make([]periodJSON, 0, len(rep.Periods))}
		for _, p := range rep.Periods {
			out.Periods = append(out.Periods, periodJSON{From: p.From.Format(time.DateOnly), To: p.To.Format(time.DateOnly),
				Consumption: p.Consumption})
		}
		writeJSON(w, log, http.StatusOK, out)
	}
}
