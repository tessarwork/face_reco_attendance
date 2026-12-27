package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// APIHandler menangani endpoint REST API, auth RBAC, geofencing, shift rules, dan ZMQ forwarding.
type APIHandler struct {
	client           WorkerClient
	auth             *AuthService
	geofence         GeofenceConfig
	schedule         WorkSchedule
	maxUploadBytes   int64
	logger           *slog.Logger
	nowFunc          func() time.Time
	kioskAPIKey      string
	kioskCooldownSec int
}

// NewAPIHandler menginisialisasi REST API handler lengkap untuk mode standalone.
func NewAPIHandler(
	client WorkerClient,
	auth *AuthService,
	geofence GeofenceConfig,
	schedule WorkSchedule,
	maxUploadBytes int64,
	logger *slog.Logger,
) *APIHandler {
	if maxUploadBytes <= 0 {
		maxUploadBytes = 5 << 20 // Default 5 MB
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &APIHandler{
		client:           client,
		auth:             auth,
		geofence:         geofence,
		schedule:         schedule,
		maxUploadBytes:   maxUploadBytes,
		logger:           logger,
		nowFunc:          time.Now,
		kioskCooldownSec: 120,
	}
}

// SetKioskConfig mengaktifkan/mengonfigurasi Kiosk Mode (X-Kiosk-Key & cooldown detik).
func (h *APIHandler) SetKioskConfig(apiKey string, cooldownSec int) {
	h.kioskAPIKey = strings.TrimSpace(apiKey)
	if cooldownSec >= 0 {
		h.kioskCooldownSec = cooldownSec
	}
}

// requireKioskKey memvalidasi header X-Kiosk-Key dengan constant-time compare.
func (h *APIHandler) requireKioskKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reqID := RequestIDFromContext(r.Context())
		if h.kioskAPIKey == "" {
			writeError(w, http.StatusServiceUnavailable, reqID, "KIOSK_DISABLED", "Kiosk mode is disabled (set KIOSK_API_KEY in .env)")
			return
		}
		provided := strings.TrimSpace(r.Header.Get("X-Kiosk-Key"))
		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(h.kioskAPIKey)) != 1 {
			writeError(w, http.StatusUnauthorized, reqID, "INVALID_KIOSK_KEY", "Invalid or missing X-Kiosk-Key")
			return
		}
		next(w, r)
	}
}

// RegisterRoutes mendaftarkan seluruh rute HTTP beserta proteksi RBAC (Go 1.22+ ServeMux).
func (h *APIHandler) RegisterRoutes(mux *http.ServeMux) {
	// Publik (tanpa token)
	mux.HandleFunc("GET /health", h.HandleHealth)
	mux.HandleFunc("POST /api/v1/auth/login", h.HandleLogin)

	// Karyawan & Admin (wajib JWT valid)
	mux.HandleFunc("POST /api/v1/verify", h.auth.RequireAuth(h.HandleVerify))
	mux.HandleFunc("GET /api/v1/logs/me", h.auth.RequireAuth(h.HandleGetMyLogs))

	// Khusus Perangkat Kiosk (wajib header X-Kiosk-Key; terisolasi dari Panel Admin)
	mux.HandleFunc("GET /api/v1/kiosk/status", h.requireKioskKey(h.HandleKioskStatus))
	mux.HandleFunc("POST /api/v1/kiosk/attend", h.requireKioskKey(h.HandleKioskAttend))

	// Khusus ADMIN (wajib JWT valid + role == ADMIN)
	mux.HandleFunc("POST /api/v1/admin/users", h.auth.RequireRole("ADMIN", h.HandleCreateUser))
	mux.HandleFunc("POST /api/v1/enroll", h.auth.RequireRole("ADMIN", h.HandleEnroll))
	mux.HandleFunc("POST /api/v1/identify", h.auth.RequireRole("ADMIN", h.HandleIdentify))
	mux.HandleFunc("GET /api/v1/profiles/{user_id}", h.auth.RequireRole("ADMIN", h.HandleGetProfile))
	mux.HandleFunc("DELETE /api/v1/profiles/{user_id}", h.auth.RequireRole("ADMIN", h.HandleDeleteProfile))
	mux.HandleFunc("GET /api/v1/logs", h.auth.RequireRole("ADMIN", h.HandleGetLogs))
	mux.HandleFunc("GET /api/v1/reports/export", h.auth.RequireRole("ADMIN", h.HandleExportReport))
}

// HandleHealth mengecek konektivitas end-to-end: Controller -> Broker -> Worker -> FaceEngine.
func (h *APIHandler) HandleHealth(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	resp, err := h.client.Call(r.Context(), map[string]any{"action": "ping"})
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":      "DOWN",
			"request_id":  reqID,
			"controller":  "ALIVE",
			"worker":      "UNREACHABLE",
			"face_engine": "UNKNOWN",
			"message":     err.Error(),
		})
		return
	}

	workerStatus, _ := resp["status"].(string)
	engineStatus, _ := resp["face_engine"].(string)
	workerID, _ := resp["worker_id"].(string)

	if workerStatus == "ALIVE" && engineStatus == "ALIVE" {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":      "UP",
			"request_id":  reqID,
			"controller":  "ALIVE",
			"worker":      workerStatus,
			"worker_id":   workerID,
			"face_engine": engineStatus,
		})
		return
	}

	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"status":      "DEGRADED",
		"request_id":  reqID,
		"controller":  "ALIVE",
		"worker":      workerStatus,
		"worker_id":   workerID,
		"face_engine": engineStatus,
		"message":     "Inference engine is unreachable from worker",
	})
}

// HandleEnroll menerima 1 foto wajah (multipart/form-data) untuk pendaftaran user baru / overwrite (ADMIN only).
func (h *APIHandler) HandleEnroll(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	imgBytes, statusCode, err := h.parseMultipartSingleImage(w, r, "image")
	if err != nil {
		writeError(w, statusCode, reqID, "INVALID_REQUEST", err.Error())
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	userID := strings.TrimSpace(r.FormValue("user_id"))
	if userID == "" {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Form field 'user_id' is required")
		return
	}

	header := map[string]any{
		"action":     "enroll",
		"request_id": reqID,
		"user_id":    userID,
		"full_name":  strings.TrimSpace(r.FormValue("full_name")),
	}

	if ok, val, err := parseOptionalBool(r.FormValue("overwrite")); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid boolean for 'overwrite'")
		return
	} else if ok {
		header["overwrite"] = val
	}

	if ok, val, err := parseOptionalBool(r.FormValue("check_duplicate")); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid boolean for 'check_duplicate'")
		return
	} else if ok {
		header["check_duplicate"] = val
	}

	if ok, val, err := parseOptionalFloat(r.FormValue("duplicate_threshold")); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid float for 'duplicate_threshold'")
		return
	} else if ok {
		header["duplicate_threshold"] = val
	}

	if err := attachOptionalMetadata(r, header); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", err.Error())
		return
	}

	resp, err := h.client.Call(r.Context(), header, imgBytes)
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	writeJSON(w, mapEnrollHTTPStatus(resp), resp)
}

// HandleVerify menerima foto selfie untuk verifikasi 1:1 absensi.
// user_id diambil PAKSA dari JWT (anti-impersonation), lalu melewati Geofence & Shift Rules.
func (h *APIHandler) HandleVerify(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	claims, ok := ClaimsFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, reqID, "UNAUTHORIZED", "Missing auth context")
		return
	}

	imgBytes, statusCode, err := h.parseMultipartSingleImage(w, r, "image")
	if err != nil {
		writeError(w, statusCode, reqID, "INVALID_REQUEST", err.Error())
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	// Anti-impersonation: selalu gunakan identitas dari token JWT, abaikan user_id dari form
	userID := claims.UserID
	isAdmin := strings.EqualFold(claims.Role, "ADMIN")

	checkType := strings.ToUpper(strings.TrimSpace(r.FormValue("check_type")))
	if checkType == "" {
		checkType = "CHECK_IN"
	}

	header := map[string]any{
		"action":     "verify",
		"request_id": reqID,
		"user_id":    userID,
		"check_type": checkType,
	}

	if err := attachOptionalMetadata(r, header); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", err.Error())
		return
	}

	// Validasi Geofence langsung di Go SEBELUM meneruskan gambar ke Python (hemat CPU AI)
	var extraMeta map[string]any
	if existing, ok := header["extra_meta"].(map[string]any); ok {
		extraMeta = existing
	} else {
		extraMeta = map[string]any{}
	}

	var distChecked bool
	var distMeters float64
	if h.geofence.Enabled {
		lat, hasLat := header["latitude"].(float64)
		lng, hasLng := header["longitude"].(float64)
		if !hasLat || !hasLng {
			writeError(w, http.StatusBadRequest, reqID, "LOCATION_REQUIRED", "Valid GPS latitude and longitude are required")
			return
		}
		if err := ValidateCoords(lat, lng); err != nil {
			writeError(w, http.StatusBadRequest, reqID, "INVALID_LOCATION", err.Error())
			return
		}
		dist, inside := h.geofence.Validate(lat, lng)
		if !inside {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"success":         false,
				"is_match":        false,
				"request_id":      reqID,
				"user_id":         userID,
				"action":          checkType,
				"status":          "OUT_OF_GEOFENCE",
				"distance_meters": dist,
				"allowed_radius":  h.geofence.RadiusMeters,
				"message":         fmt.Sprintf("Posisi Anda %.1f m dari kantor (batas maks %.0f m)", dist, h.geofence.RadiusMeters),
			})
			return
		}
		distChecked = true
		distMeters = dist
		extraMeta["distance_meters"] = dist
	} else if lat, hasLat := header["latitude"].(float64); hasLat {
		if lng, hasLng := header["longitude"].(float64); hasLng {
			if err := ValidateCoords(lat, lng); err != nil {
				writeError(w, http.StatusBadRequest, reqID, "INVALID_LOCATION", err.Error())
				return
			}
		}
	}

	// Evaluasi aturan jam kerja / shift
	eval := h.schedule.Evaluate(checkType, h.nowFunc())
	extraMeta["punctuality"] = eval.Punctuality
	extraMeta["diff_minutes"] = eval.DiffMinutes
	extraMeta["evaluated_at"] = eval.EvaluatedAt
	header["extra_meta"] = extraMeta

	// Anti-cheat: EMPLOYEE tidak diizinkan menurunkan threshold atau melewati cooldown
	cooldownSec := h.schedule.DefaultCooldown
	if isAdmin {
		if ok, val, err := parseOptionalFloat(r.FormValue("threshold")); err != nil {
			writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid float for 'threshold'")
			return
		} else if ok {
			header["threshold"] = val
		}
		if ok, val, err := parseOptionalInt(r.FormValue("cooldown_seconds")); err != nil || (ok && val < 0) {
			writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid integer for 'cooldown_seconds'")
			return
		} else if ok {
			cooldownSec = val
		}
	}
	if cooldownSec > 0 {
		header["cooldown_seconds"] = cooldownSec
	}

	resp, err := h.client.Call(r.Context(), header, imgBytes)
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	resp["attendance_eval"] = eval
	if distChecked {
		resp["distance_meters"] = distMeters
	}

	writeJSON(w, mapVerifyHTTPStatus(resp), resp)
}

// HandleIdentify menangani mode opsional 1:N identification (ADMIN only).
func (h *APIHandler) HandleIdentify(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	imgBytes, statusCode, err := h.parseMultipartSingleImage(w, r, "image")
	if err != nil {
		writeError(w, statusCode, reqID, "INVALID_REQUEST", err.Error())
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	checkType := strings.ToUpper(strings.TrimSpace(r.FormValue("check_type")))
	if checkType == "" {
		checkType = "IDENTIFY"
	}

	header := map[string]any{
		"action":     "identify",
		"request_id": reqID,
		"check_type": checkType,
	}

	if ok, val, err := parseOptionalFloat(r.FormValue("threshold")); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid float for 'threshold'")
		return
	} else if ok {
		header["threshold"] = val
	}

	if err := attachOptionalMetadata(r, header); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", err.Error())
		return
	}

	resp, err := h.client.Call(r.Context(), header, imgBytes)
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	writeJSON(w, mapIdentifyHTTPStatus(resp), resp)
}

// HandleKioskStatus memverifikasi kunci Kiosk dan mengembalikan konfigurasi jadwal kerja untuk UI Kiosk.
func (h *APIHandler) HandleKioskStatus(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"success":          true,
		"status":           "READY",
		"request_id":       reqID,
		"work_start":       fmt.Sprintf("%02d:%02d", h.schedule.StartHour, h.schedule.StartMinute),
		"work_end":         fmt.Sprintf("%02d:%02d", h.schedule.EndHour, h.schedule.EndMinute),
		"cooldown_seconds": h.kioskCooldownSec,
		"server_time_wib":  h.nowFunc().In(wibZone).Format(time.RFC3339),
	})
}

// HandleKioskAttend melayani absensi 1:N tanpa login per karyawan untuk perangkat Kiosk bersama.
func (h *APIHandler) HandleKioskAttend(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())

	imgBytes, statusCode, err := h.parseMultipartSingleImage(w, r, "image")
	if err != nil {
		writeError(w, statusCode, reqID, "INVALID_REQUEST", err.Error())
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	checkType := strings.ToUpper(strings.TrimSpace(r.FormValue("check_type")))
	if checkType == "" {
		checkType = "AUTO"
	}
	switch checkType {
	case "AUTO", "CHECK_IN", "CHECK_OUT":
	default:
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Field 'check_type' must be AUTO, CHECK_IN, or CHECK_OUT")
		return
	}

	// Default log_unknown=false untuk Kiosk agar orang lewat saat auto-scan tidak memenuhi tabel log
	logUnknown := false
	if ok, val, err := parseOptionalBool(r.FormValue("log_unknown")); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid boolean for 'log_unknown'")
		return
	} else if ok {
		logUnknown = val
	}

	deviceInfo := strings.TrimSpace(r.FormValue("device_info"))
	if deviceInfo == "" {
		deviceInfo = "Kiosk-Terminal"
	}

	now := h.nowFunc()
	evalIn := h.schedule.Evaluate("CHECK_IN", now)
	evalOut := h.schedule.Evaluate("CHECK_OUT", now)

	extraMeta := map[string]any{
		"source": "KIOSK",
	}

	header := map[string]any{
		"action":      "identify",
		"request_id":  reqID,
		"check_type":  checkType,
		"device_info": deviceInfo,
		"log_unknown": logUnknown,
	}
	if h.kioskCooldownSec > 0 {
		header["cooldown_seconds"] = h.kioskCooldownSec
	}

	if checkType == "AUTO" {
		header["schedule_evals"] = map[string]any{
			"CHECK_IN":  evalIn,
			"CHECK_OUT": evalOut,
		}
	} else {
		eval := evalIn
		if checkType == "CHECK_OUT" {
			eval = evalOut
		}
		extraMeta["punctuality"] = eval.Punctuality
		extraMeta["diff_minutes"] = eval.DiffMinutes
		extraMeta["evaluated_at"] = eval.EvaluatedAt
	}
	header["extra_meta"] = extraMeta

	resp, err := h.client.Call(r.Context(), header, imgBytes)
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	resolvedAction, _ := resp["action"].(string)
	switch strings.ToUpper(resolvedAction) {
	case "CHECK_IN":
		resp["attendance_eval"] = evalIn
	case "CHECK_OUT":
		resp["attendance_eval"] = evalOut
	}

	writeJSON(w, mapIdentifyHTTPStatus(resp), resp)
}

// HandleGetProfile mengambil metadata profil wajah user_id tertentu (ADMIN only).
func (h *APIHandler) HandleGetProfile(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	userID := strings.TrimSpace(r.PathValue("user_id"))
	if userID == "" {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Path parameter 'user_id' is required")
		return
	}

	resp, err := h.client.Call(r.Context(), map[string]any{
		"action":     "get_profile",
		"request_id": reqID,
		"user_id":    userID,
	})
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	exists, _ := resp["exists"].(bool)
	if !exists {
		writeJSON(w, http.StatusNotFound, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// HandleDeleteProfile menonaktifkan profil (soft delete default) atau menghapus permanen (?hard=true) (ADMIN only).
func (h *APIHandler) HandleDeleteProfile(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	userID := strings.TrimSpace(r.PathValue("user_id"))
	if userID == "" {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Path parameter 'user_id' is required")
		return
	}

	action := "deactivate_profile"
	if ok, hard, err := parseOptionalBool(r.URL.Query().Get("hard")); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid boolean for query param 'hard'")
		return
	} else if ok && hard {
		action = "delete_profile"
	}

	resp, err := h.client.Call(r.Context(), map[string]any{
		"action":     action,
		"request_id": reqID,
		"user_id":    userID,
	})
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	statusStr, _ := resp["status"].(string)
	if statusStr == "USER_NOT_FOUND" {
		writeJSON(w, http.StatusNotFound, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// HandleGetMyLogs mengambil riwayat log absensi milik user yang sedang login (terkunci ke JWT).
func (h *APIHandler) HandleGetMyLogs(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	claims, ok := ClaimsFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, reqID, "UNAUTHORIZED", "Missing auth context")
		return
	}

	limit := 50
	if ok, val, err := parseOptionalInt(r.URL.Query().Get("limit")); err != nil || (ok && (val < 1 || val > 200)) {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Query param 'limit' must be between 1 and 200")
		return
	} else if ok {
		limit = val
	}

	resp, err := h.client.Call(r.Context(), map[string]any{
		"action":     "get_logs",
		"request_id": reqID,
		"user_id":    claims.UserID,
		"limit":      limit,
	})
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

// HandleGetLogs mengambil riwayat log absensi dan audit biometrik semua karyawan (ADMIN only).
func (h *APIHandler) HandleGetLogs(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	q := r.URL.Query()

	header := map[string]any{
		"action":     "get_logs",
		"request_id": reqID,
	}

	if uid := strings.TrimSpace(q.Get("user_id")); uid != "" {
		header["user_id"] = uid
	}

	limit := 50
	if ok, val, err := parseOptionalInt(q.Get("limit")); err != nil || (ok && (val < 1 || val > 500)) {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Query param 'limit' must be between 1 and 500")
		return
	} else if ok {
		limit = val
	}
	header["limit"] = limit

	resp, err := h.client.Call(r.Context(), header)
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

// HandleExportReport menghasilkan file Excel (.xlsx) 3-sheet (Rekap Harian, Ringkasan Karyawan, Detail Audit Log) untuk ADMIN.
func (h *APIHandler) HandleExportReport(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	q := r.URL.Query()

	nowWIB := h.nowFunc().In(wibZone)
	defaultFrom := time.Date(nowWIB.Year(), nowWIB.Month(), 1, 0, 0, 0, 0, wibZone).Format("2006-01-02")
	defaultTo := nowWIB.Format("2006-01-02")

	fromStr := strings.TrimSpace(q.Get("from"))
	if fromStr == "" {
		fromStr = defaultFrom
	}
	toStr := strings.TrimSpace(q.Get("to"))
	if toStr == "" {
		toStr = defaultTo
	}

	fromTime, err := time.Parse("2006-01-02", fromStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Query param 'from' must use format YYYY-MM-DD")
		return
	}
	toTime, err := time.Parse("2006-01-02", toStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Query param 'to' must use format YYYY-MM-DD")
		return
	}
	if fromTime.After(toTime) {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Query param 'from' cannot be later than 'to'")
		return
	}

	header := map[string]any{
		"action":     "get_logs",
		"request_id": reqID,
		"start_date": fromStr,
		"end_date":   toStr,
		"order":      "ASC",
		"limit":      10000,
	}
	uid := strings.TrimSpace(q.Get("user_id"))
	if uid != "" {
		header["user_id"] = uid
	}

	resp, err := h.client.Call(r.Context(), header)
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	var rawLogs []any
	if logsSlice, ok := resp["logs"].([]any); ok {
		rawLogs = logsSlice
	}

	xlsxBytes, err := buildAttendanceReportXLSX(rawLogs)
	if err != nil {
		h.logger.Error("report_xlsx_build_failed", "request_id", reqID, "error", err)
		writeError(w, http.StatusInternalServerError, reqID, "REPORT_ERROR", "Failed to build Excel report")
		return
	}

	filename := fmt.Sprintf("laporan_absensi_%s_sd_%s.xlsx", fromStr, toStr)
	if uid != "" {
		safeUID := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				return r
			}
			return '_'
		}, uid)
		filename = fmt.Sprintf("laporan_absensi_%s_%s_sd_%s.xlsx", safeUID, fromStr, toStr)
	}

	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Report-Row-Count", strconv.Itoa(len(rawLogs)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(xlsxBytes)
}

// parseMultipartSingleImage memvalidasi batas ukuran, jumlah file (tepat 1), dan magic bytes gambar.
func (h *APIHandler) parseMultipartSingleImage(w http.ResponseWriter, r *http.Request, field string) ([]byte, int, error) {
	// Batasi ukuran total body untuk mencegah kehabisan memori (file + 1 MB overhead form)
	r.Body = http.MaxBytesReader(w, r.Body, h.maxUploadBytes+(1<<20))

	if err := r.ParseMultipartForm(h.maxUploadBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("request payload exceeds maximum limit of %d MB", h.maxUploadBytes>>20)
		}
		return nil, http.StatusBadRequest, fmt.Errorf("invalid multipart/form-data payload: %v", err)
	}

	files := r.MultipartForm.File[field]
	if len(files) == 0 {
		return nil, http.StatusBadRequest, fmt.Errorf("file field '%s' is required", field)
	}
	if len(files) > 1 {
		return nil, http.StatusBadRequest, fmt.Errorf("file field '%s' must contain exactly 1 image", field)
	}

	f, err := files[0].Open()
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("failed to open uploaded file: %v", err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, h.maxUploadBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("failed to read uploaded file: %v", err)
	}
	if len(data) == 0 {
		return nil, http.StatusBadRequest, errors.New("uploaded image file is empty")
	}
	if int64(len(data)) > h.maxUploadBytes {
		return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("image exceeds maximum size of %d MB", h.maxUploadBytes>>20)
	}

	// Validasi magic bytes gambar langsung di edge Go sebelum meneruskan ke Python
	mimeType := http.DetectContentType(data)
	switch mimeType {
	case "image/jpeg", "image/png", "image/webp":
		return data, http.StatusOK, nil
	default:
		return nil, http.StatusUnsupportedMediaType, fmt.Errorf("unsupported image type '%s' (allowed: image/jpeg, image/png, image/webp)", mimeType)
	}
}

func attachOptionalMetadata(r *http.Request, header map[string]any) error {
	if ok, lat, err := parseOptionalFloat(r.FormValue("latitude")); err != nil {
		return errors.New("invalid float for 'latitude'")
	} else if ok {
		header["latitude"] = lat
	}

	if ok, lng, err := parseOptionalFloat(r.FormValue("longitude")); err != nil {
		return errors.New("invalid float for 'longitude'")
	} else if ok {
		header["longitude"] = lng
	}

	if dev := strings.TrimSpace(r.FormValue("device_info")); dev != "" {
		header["device_info"] = dev
	}

	if snap := strings.TrimSpace(r.FormValue("snapshot_path")); snap != "" {
		header["snapshot_path"] = snap
	}

	if rawMeta := strings.TrimSpace(r.FormValue("extra_meta")); rawMeta != "" {
		var meta map[string]any
		if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
			return errors.New("invalid JSON object for 'extra_meta'")
		}
		header["extra_meta"] = meta
	}

	return nil
}

func parseOptionalFloat(s string) (bool, float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return false, 0, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	return true, v, err
}

func parseOptionalInt(s string) (bool, int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return false, 0, nil
	}
	v, err := strconv.Atoi(s)
	return true, v, err
}

func parseOptionalBool(s string) (bool, bool, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return false, false, nil
	}
	v, err := strconv.ParseBool(s)
	return true, v, err
}

func (h *APIHandler) handleWorkerError(w http.ResponseWriter, reqID string, err error) {
	h.logger.Error("worker_call_failed", "request_id", reqID, "error", err)

	switch {
	case errors.Is(err, ErrWorkerTimeout) || errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, reqID, "GATEWAY_TIMEOUT", "Request timed out waiting for AI worker")
	case errors.Is(err, ErrWorkerUnavailable) || errors.Is(err, ErrPoolClosed):
		writeError(w, http.StatusServiceUnavailable, reqID, "SERVICE_UNAVAILABLE", "AI worker service is currently unavailable")
	default:
		writeError(w, http.StatusBadGateway, reqID, "BAD_GATEWAY", "Failed to communicate with AI worker")
	}
}

func mapEnrollHTTPStatus(resp map[string]any) int {
	status, _ := resp["status"].(string)
	switch status {
	case "ENROLLED":
		if overwrite, _ := resp["is_overwrite"].(bool); overwrite {
			return http.StatusOK
		}
		return http.StatusCreated
	case "ALREADY_ENROLLED", "DUPLICATE_FACE":
		return http.StatusConflict
	case "ACCOUNT_NOT_FOUND":
		return http.StatusNotFound
	case "NO_FACE", "MULTIPLE_FACES", "FACE_TOO_SMALL", "LOW_CONFIDENCE":
		return http.StatusUnprocessableEntity
	case "INVALID_REQUEST":
		return http.StatusBadRequest
	case "ENGINE_UNAVAILABLE":
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func mapVerifyHTTPStatus(resp map[string]any) int {
	status, _ := resp["status"].(string)
	switch status {
	case "MATCH", "MISMATCH":
		return http.StatusOK
	case "USER_NOT_FOUND":
		return http.StatusNotFound
	case "USER_INACTIVE":
		return http.StatusForbidden
	case "COOLDOWN":
		return http.StatusTooManyRequests
	case "NO_FACE", "MULTIPLE_FACES", "FACE_TOO_SMALL", "LOW_CONFIDENCE":
		return http.StatusUnprocessableEntity
	case "INVALID_REQUEST":
		return http.StatusBadRequest
	case "ENGINE_UNAVAILABLE":
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func mapIdentifyHTTPStatus(resp map[string]any) int {
	status, _ := resp["status"].(string)
	switch status {
	case "MATCH", "UNKNOWN":
		return http.StatusOK
	case "AMBIGUOUS":
		return http.StatusConflict
	case "COOLDOWN":
		return http.StatusTooManyRequests
	case "NO_PROFILES":
		return http.StatusNotFound
	case "NO_FACE", "MULTIPLE_FACES", "FACE_TOO_SMALL", "LOW_CONFIDENCE":
		return http.StatusUnprocessableEntity
	case "INVALID_REQUEST":
		return http.StatusBadRequest
	case "ENGINE_UNAVAILABLE":
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func writeError(w http.ResponseWriter, statusCode int, reqID, code, message string) {
	writeJSON(w, statusCode, map[string]any{
		"success":    false,
		"request_id": reqID,
		"status":     code,
		"message":    message,
	})
}

func writeJSON(w http.ResponseWriter, statusCode int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(payload)
}
