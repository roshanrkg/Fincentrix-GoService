package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"fincentrix-ledger/internal/emi"
	"fincentrix-ledger/internal/events"
	"fincentrix-ledger/internal/ledger"
)

type Handler struct {
	db        *sql.DB
	emiSvc    *emi.Service
	ledgerSvc *ledger.Service
	publisher *events.Publisher
}

func NewHandler(db *sql.DB, emiSvc *emi.Service, ledgerSvc *ledger.Service, publisher *events.Publisher) *Handler {
	return &Handler{
		db:        db,
		emiSvc:    emiSvc,
		ledgerSvc: ledgerSvc,
		publisher: publisher,
	}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, internalKey string) {
	// Public health check
	mux.HandleFunc("GET /health", h.Health)

	// Internal authenticated endpoints (Node.js -> Go)
	internalMux := http.NewServeMux()
	internalMux.HandleFunc("POST /internal/loans/disburse", h.DisburseLoan)
	internalMux.HandleFunc("GET /internal/loans/{applicationId}/schedule", h.GetSchedule)
	internalMux.HandleFunc("POST /internal/loans/{applicationId}/pay-emi", h.PayEMI)
	internalMux.HandleFunc("GET /internal/loans/{applicationId}/ledger", h.GetLedger)
	internalMux.HandleFunc("POST /internal/jobs/sweep-overdue", h.TriggerOverdueSweep)

	mux.Handle("/internal/", RequireInternalKey(internalKey, internalMux))
}

func (h *Handler) Health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	mysqlStatus := "up"
	if err := h.db.PingContext(ctx); err != nil {
		mysqlStatus = "down: " + err.Error()
	}

	redisStatus := "up"
	if err := h.publisher.Ping(ctx); err != nil {
		redisStatus = "down: " + err.Error()
	}

	code := http.StatusOK
	if mysqlStatus != "up" {
		code = http.StatusServiceUnavailable
	}

	writeJSON(w, code, map[string]any{
		"success": mysqlStatus == "up",
		"service": "fincentrix-ledger",
		"mysql":   mysqlStatus,
		"redis":   redisStatus,
		"time":    time.Now().UTC().Format(time.RFC3339),
	})
}

func (h *Handler) DisburseLoan(w http.ResponseWriter, r *http.Request) {
	var req emi.DisburseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid JSON body: " + err.Error(),
		})
		return
	}

	resp, err := h.emiSvc.DisburseLoan(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	status := http.StatusCreated
	if resp.AlreadyInitialized {
		status = http.StatusOK
	}

	writeJSON(w, status, map[string]any{
		"success": true,
		"data":    resp,
	})
}

func (h *Handler) GetSchedule(w http.ResponseWriter, r *http.Request) {
	appID, err := parseUint64Param(r.PathValue("applicationId"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid applicationId parameter.",
		})
		return
	}

	sched, err := h.emiSvc.GetSchedule(r.Context(), appID)
	if err != nil {
		if errors.Is(err, emi.ErrScheduleNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"success": false,
				"code":    "SCHEDULE_NOT_FOUND",
				"message": err.Error(),
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    sched,
	})
}

type payEMIBody struct {
	UserID        uint64 `json:"user_id"`
	InstallmentNo int    `json:"installment_no"`
	PaymentMethod string `json:"payment_method"`
}

func (h *Handler) PayEMI(w http.ResponseWriter, r *http.Request) {
	appID, err := parseUint64Param(r.PathValue("applicationId"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid applicationId parameter.",
		})
		return
	}

	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Idempotency-Key header is required.",
		})
		return
	}

	var body payEMIBody
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}

	resp, err := h.emiSvc.PayEMI(r.Context(), emi.PayEMIRequest{
		ApplicationID:  appID,
		UserID:         body.UserID,
		InstallmentNo:  body.InstallmentNo,
		PaymentMethod:  body.PaymentMethod,
		IdempotencyKey: idemKey,
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, emi.ErrIdempotencyConflict):
			status = http.StatusConflict
		case errors.Is(err, emi.ErrEMIAlreadyPaid), errors.Is(err, emi.ErrNoPendingEMI):
			status = http.StatusBadRequest
		case errors.Is(err, emi.ErrMissingIdempotency):
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    resp,
	})
}

func (h *Handler) GetLedger(w http.ResponseWriter, r *http.Request) {
	appID, err := parseUint64Param(r.PathValue("applicationId"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid applicationId parameter.",
		})
		return
	}

	txns, err := h.ledgerSvc.GetApplicationLedger(r.Context(), appID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    txns,
	})
}

func (h *Handler) TriggerOverdueSweep(w http.ResponseWriter, r *http.Request) {
	count, err := h.emiSvc.SweepOverdueEMIs(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"marked_overdue": count,
	})
}

func parseUint64Param(raw string) (uint64, error) {
	return strconv.ParseUint(raw, 10, 64)
}
