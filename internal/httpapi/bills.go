package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/httpapi/middleware"
)

// TariffService is what the tariff handlers need; *service.Tariffs
// implements it.
type TariffService interface {
	Create(ctx context.Context, subtypeCode, price, validFrom string) (domain.Tariff, error)
	List(ctx context.Context, subtypeCode string) ([]domain.Tariff, error)
}

// BillService is what the bill handler needs; *service.Bills implements
// it. owner nil means the admin.
type BillService interface {
	Month(ctx context.Context, month string, owner *int64, ownerLogin string) (domain.Bill, error)
}

// Money and readings are JSON strings, never numbers: a float on the way
// would lose kopecks (spec п. 6, 8.2).

type tariffJSON struct {
	ID          int64  `json:"id"`
	SubtypeCode string `json:"subtype_code"`
	Unit        string `json:"unit"`
	Price       string `json:"price"`
	ValidFrom   string `json:"valid_from"`
}

func toTariffJSON(t domain.Tariff) tariffJSON {
	return tariffJSON{ID: t.ID, SubtypeCode: t.SubtypeCode, Unit: t.Unit,
		Price: domain.FormatPrice(t.Price), ValidFrom: t.ValidFrom.Format("2006-01-02")}
}

type createTariffRequest struct {
	SubtypeCode string `json:"subtype_code"`
	Price       string `json:"price"`
	ValidFrom   string `json:"valid_from"`
}

// createTariff: POST /api/admin/tariffs {subtype_code, price, valid_from} →
// 201 with the tariff; 400 bad input, 409 the subtype already has a tariff
// on that date, 422 unknown subtype.
func createTariff(log *zap.Logger, tariffs TariffService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req createTariffRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		t, err := tariffs.Create(r.Context(), req.SubtypeCode, req.Price, req.ValidFrom)
		reason, _ := errors.AsType[*domain.ReasonError](err)
		switch {
		case err == nil:
			log.Info("tariff created", zap.Int64("tariff_id", t.ID), zap.String("subtype", t.SubtypeCode),
				zap.String("price", domain.FormatPrice(t.Price)), zap.String("valid_from", req.ValidFrom))
			writeJSON(w, log, http.StatusCreated, toTariffJSON(t))
		case writeInvalid(w, err):
		case errors.Is(err, domain.ErrConflict):
			middleware.WriteError(w, http.StatusConflict, "the subtype already has a tariff from this date")
		case reason != nil && errors.Is(err, domain.ErrBadReference):
			middleware.WriteError(w, http.StatusUnprocessableEntity, reason.Error())
		default:
			writeInternal(w, r, log, err)
		}
	}
}

// listTariffs: GET /api/admin/tariffs[?subtype=] → 200 [tariff, ...] by
// subtype and date.
func listTariffs(log *zap.Logger, tariffs TariffService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		list, err := tariffs.List(r.Context(), r.URL.Query().Get("subtype"))
		if err != nil {
			writeInternal(w, r, log, err)
			return
		}
		out := make([]tariffJSON, 0, len(list))
		for _, t := range list {
			out = append(out, toTariffJSON(t))
		}
		writeJSON(w, log, http.StatusOK, out)
	}
}

type billLineJSON struct {
	DeviceID    int64               `json:"device_id"`
	Serial      string              `json:"serial"`
	OwnerLogin  string              `json:"owner_login"`
	Subtype     string              `json:"subtype"`
	Unit        string              `json:"unit"`
	Consumption domain.Value        `json:"consumption"`
	Price       *string             `json:"price"`  // null without a tariff
	Amount      *string             `json:"amount"` // null without a tariff
	NeedsReview bool                `json:"needs_review"`
	Reasons     []domain.BillReason `json:"reasons"`
}

type billJSON struct {
	Period      string         `json:"period"`
	Lines       []billLineJSON `json:"lines"`
	Total       string         `json:"total"`
	NeedsReview bool           `json:"needs_review"`
}

func formatOpt(d *decimal.Decimal, format func(decimal.Decimal) string) *string {
	if d == nil {
		return nil
	}
	s := format(*d)
	return &s
}

func toBillJSON(b domain.Bill) billJSON {
	out := billJSON{Period: b.Month, Lines: make([]billLineJSON, 0, len(b.Lines)),
		Total: domain.FormatMoney(b.Total), NeedsReview: b.NeedsReview}
	for _, l := range b.Lines {
		out.Lines = append(out.Lines, billLineJSON{
			DeviceID: l.DeviceID, Serial: l.Serial, OwnerLogin: l.OwnerLogin, Subtype: l.Subtype, Unit: l.Unit,
			Consumption: l.Consumption,
			Price:       formatOpt(l.Price, domain.FormatPrice),
			Amount:      formatOpt(l.Amount, domain.FormatMoney),
			NeedsReview: len(l.Reasons) > 0, Reasons: l.Reasons,
		})
	}
	return out
}

// getBill: GET /api/bills/{month}[?owner=login] → 200 with the bill of the
// month (spec п. 6.2, 8.2): the caller's devices, all for the admin, who may
// narrow it to one owner. 400 bad month or owner.
func getBill(log *zap.Logger, bills BillService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := bills.Month(r.Context(), chi.URLParam(r, "month"), owner(r), r.URL.Query().Get("owner"))
		if err != nil {
			if !writeInvalid(w, err) {
				writeInternal(w, r, log, err)
			}
			return
		}
		writeJSON(w, log, http.StatusOK, toBillJSON(b))
	}
}
