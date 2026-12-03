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

// AnomalyService is what the anomaly handlers need; *service.Anomalies
// implements it. owner nil means the admin.
type AnomalyService interface {
	List(ctx context.Context, owner *int64, status, deviceID string) ([]domain.Anomaly, error)
	Resolve(ctx context.Context, id int64) (domain.Anomaly, error)
}

type anomalyJSON struct {
	ID           int64                `json:"id"`
	DeviceID     int64                `json:"device_id"`
	DeviceSerial string               `json:"device_serial"`
	Code         domain.AnomalyCode   `json:"code"`
	Status       domain.AnomalyStatus `json:"status"`
	StartedAt    time.Time            `json:"started_at"`
	ResolvedAt   *time.Time           `json:"resolved_at"`
	Details      map[string]any       `json:"details"`
}

func toAnomalyJSON(a domain.Anomaly) anomalyJSON {
	details := a.Details
	if details == nil {
		details = map[string]any{}
	}
	return anomalyJSON{ID: a.ID, DeviceID: a.DeviceID, DeviceSerial: a.Serial, Code: a.Code, Status: a.Status,
		StartedAt: a.StartedAt, ResolvedAt: a.ResolvedAt, Details: details}
}

// listAnomalies: GET /api/anomalies[?status=open|resolved][&device_id=] →
// 200 [anomaly, ...], latest first; a customer gets only those of their
// devices (spec п. 6.2).
func listAnomalies(log *zap.Logger, anomalies AnomalyService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		list, err := anomalies.List(r.Context(), owner(r), q.Get("status"), q.Get("device_id"))
		if err != nil {
			if !writeInvalid(w, err) {
				writeInternal(w, r, log, err)
			}
			return
		}
		out := make([]anomalyJSON, 0, len(list))
		for _, a := range list {
			out = append(out, toAnomalyJSON(a))
		}
		writeJSON(w, log, http.StatusOK, out)
	}
}

// resolveAnomaly: POST /api/admin/anomalies/{id}/resolve → 200 with the
// anomaly, resolving again is not an error; 404 unknown.
func resolveAnomaly(log *zap.Logger, anomalies AnomalyService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		a, err := anomalies.Resolve(r.Context(), id)
		switch {
		case err == nil:
			log.Info("anomaly resolved", zap.Int64("anomaly_id", id), zap.String("code", string(a.Code)),
				zap.Int64("device_id", a.DeviceID))
			writeJSON(w, log, http.StatusOK, toAnomalyJSON(a))
		case errors.Is(err, domain.ErrNotFound):
			middleware.WriteError(w, http.StatusNotFound, "anomaly not found")
		default:
			writeInternal(w, r, log, err)
		}
	}
}
