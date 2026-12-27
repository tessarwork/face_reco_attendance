package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Minimal valid 1x1 JPEG header + EOI (terdeteksi sebagai image/jpeg oleh http.DetectContentType)
var sampleJPEG = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xFF, 0xD9}

const testJWTSecret = "super-secret-test-jwt-key-32-chars"

type mockWorkerClient struct {
	fn func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error)
}

func (m *mockWorkerClient) Call(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
	return m.fn(ctx, header, imageFrames...)
}

func (m *mockWorkerClient) Close() error { return nil }

type testEnv struct {
	srv      http.Handler
	handler  *APIHandler
	auth     *AuthService
	adminTok string
	empTok   string
}

func newTestEnv(t *testing.T, mock *mockWorkerClient, geo GeofenceConfig, fixedNow time.Time) *testEnv {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	auth, err := NewAuthService(testJWTSecret, time.Hour)
	if err != nil {
		t.Fatalf("NewAuthService failed: %v", err)
	}
	sched := WorkSchedule{
		StartHour:        8,
		StartMinute:      0,
		EndHour:          17,
		EndMinute:        0,
		LateToleranceMin: 15,
		DefaultCooldown:  60,
	}
	h := NewAPIHandler(mock, auth, geo, sched, 5<<20, logger)
	if !fixedNow.IsZero() {
		h.nowFunc = func() time.Time { return fixedNow }
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	adminTok, _, err := auth.GenerateToken("ADMIN-001", "ADMIN")
	if err != nil {
		t.Fatalf("admin token gen failed: %v", err)
	}
	empTok, _, err := auth.GenerateToken("EMP-001", "EMPLOYEE")
	if err != nil {
		t.Fatalf("employee token gen failed: %v", err)
	}

	return &testEnv{
		srv:      withMiddlewares(mux, logger, "*"),
		handler:  h,
		auth:     auth,
		adminTok: adminTok,
		empTok:   empTok,
	}
}

func buildMultipartRequest(t *testing.T, url, bearer string, fields map[string]string, files [][]byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	for k, v := range fields {
		if err := writer.WriteField(k, v); err != nil {
			t.Fatalf("WriteField failed: %v", err)
		}
	}
	for _, fBytes := range files {
		part, err := writer.CreateFormFile("image", "selfie.jpg")
		if err != nil {
			t.Fatalf("CreateFormFile failed: %v", err)
		}
		if _, err := part.Write(fBytes); err != nil {
			t.Fatalf("part.Write failed: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("writer.Close failed: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, url, &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return req
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid JSON response: %v (body: %s)", err, rec.Body.String())
	}
	return out
}

func TestGeofenceHaversine(t *testing.T) {
	geo := GeofenceConfig{
		Enabled:      true,
		OfficeLat:    -6.2088,
		OfficeLng:    106.8456,
		RadiusMeters: 100,
	}

	// Titik tepat di kantor (~0 m)
	dist, inside := geo.Validate(-6.2088, 106.8456)
	if !inside || dist != 0 {
		t.Fatalf("expected inside with 0m, got inside=%v dist=%v", inside, dist)
	}

	// ~55m utara kantor (0.0005 derajat lintang ~= 55.6 m)
	dist, inside = geo.Validate(-6.2083, 106.8456)
	if !inside || dist < 45 || dist > 65 {
		t.Fatalf("expected ~55m inside, got inside=%v dist=%.2f", inside, dist)
	}

	// ~1.1 km dari kantor
	dist, inside = geo.Validate(-6.2188, 106.8456)
	if inside || dist < 1000 {
		t.Fatalf("expected outside (>1000m), got inside=%v dist=%.2f", inside, dist)
	}
}

func TestWorkScheduleEvaluate(t *testing.T) {
	sched := WorkSchedule{StartHour: 8, StartMinute: 0, EndHour: 17, EndMinute: 0, LateToleranceMin: 15}

	onTime := time.Date(2026, 12, 14, 8, 10, 0, 0, wibZone)
	ev := sched.Evaluate("CHECK_IN", onTime)
	if ev.Punctuality != "ON_TIME" || ev.DiffMinutes != 0 {
		t.Fatalf("expected ON_TIME, got %+v", ev)
	}

	late := time.Date(2026, 12, 14, 8, 40, 0, 0, wibZone)
	ev = sched.Evaluate("CHECK_IN", late)
	if ev.Punctuality != "LATE" || ev.DiffMinutes != 25 {
		t.Fatalf("expected LATE 25m, got %+v", ev)
	}

	earlyOut := time.Date(2026, 12, 14, 16, 30, 0, 0, wibZone)
	ev = sched.Evaluate("CHECK_OUT", earlyOut)
	if ev.Punctuality != "EARLY_LEAVE" || ev.DiffMinutes != 30 {
		t.Fatalf("expected EARLY_LEAVE 30m, got %+v", ev)
	}

	normalOut := time.Date(2026, 12, 14, 17, 15, 0, 0, wibZone)
	ev = sched.Evaluate("CHECK_OUT", normalOut)
	if ev.Punctuality != "NORMAL" || ev.DiffMinutes != 0 {
		t.Fatalf("expected NORMAL, got %+v", ev)
	}
}

func TestLoginAndAdminUsers(t *testing.T) {
	authTmp, _ := NewAuthService(testJWTSecret, time.Hour)
	validHash, _ := authTmp.HashPassword("rahasia123")

	t.Run("Login success issues valid JWT", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				if header["action"] != "get_account" {
					t.Fatalf("expected get_account, got %v", header["action"])
				}
				return map[string]any{
					"success": true,
					"exists":  true,
					"account": map[string]any{
						"user_id":       "EMP-001",
						"full_name":     "Budi",
						"password_hash": validHash,
						"role":          "EMPLOYEE",
						"is_active":     true,
					},
				}, nil
			},
		}, GeofenceConfig{}, time.Time{})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"user_id":"EMP-001","password":"rahasia123"}`))
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		body := decodeBody(t, rec)
		tok, _ := body["access_token"].(string)
		claims, err := env.auth.ParseToken(tok)
		if err != nil || claims.UserID != "EMP-001" || claims.Role != "EMPLOYEE" {
			t.Fatalf("unexpected token claims: %+v err=%v", claims, err)
		}
	})

	t.Run("Login rejects wrong password with 401", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				return map[string]any{
					"success": true,
					"exists":  true,
					"account": map[string]any{
						"user_id":       "EMP-001",
						"password_hash": validHash,
						"role":          "EMPLOYEE",
						"is_active":     true,
					},
				}, nil
			},
		}, GeofenceConfig{}, time.Time{})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"user_id":"EMP-001","password":"wrongpassword"}`))
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", rec.Code)
		}
	})

	t.Run("EMPLOYEE forbidden from creating users (403)", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{}, GeofenceConfig{}, time.Time{})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users", strings.NewReader(`{"user_id":"EMP-002","password":"secret123"}`))
		req.Header.Set("Authorization", "Bearer "+env.empTok)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d", rec.Code)
		}
	})

	t.Run("ADMIN creates user with bcrypt hash (201)", func(t *testing.T) {
		var sentHash string
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				sentHash, _ = header["password_hash"].(string)
				return map[string]any{"success": true, "status": "CREATED"}, nil
			},
		}, GeofenceConfig{}, time.Time{})

		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/users", strings.NewReader(`{"user_id":"EMP-002","full_name":"Siti","password":"secret123","role":"EMPLOYEE"}`))
		req.Header.Set("Authorization", "Bearer "+env.adminTok)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d (%s)", rec.Code, rec.Body.String())
		}
		if !env.auth.VerifyPassword(sentHash, "secret123") {
			t.Fatalf("expected valid bcrypt hash to be sent to worker")
		}
	})
}

func TestEnrollRBACAndValidation(t *testing.T) {
	t.Run("Unauthenticated enroll returns 401", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{}, GeofenceConfig{}, time.Time{})
		req := buildMultipartRequest(t, "/api/v1/enroll", "", map[string]string{"user_id": "EMP-001"}, [][]byte{sampleJPEG})
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", rec.Code)
		}
	})

	t.Run("EMPLOYEE cannot enroll (403)", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{}, GeofenceConfig{}, time.Time{})
		req := buildMultipartRequest(t, "/api/v1/enroll", env.empTok, map[string]string{"user_id": "EMP-001"}, [][]byte{sampleJPEG})
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d", rec.Code)
		}
	})

	t.Run("ADMIN enroll succeeds (201) and non-image rejected (415)", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				return map[string]any{"success": true, "status": "ENROLLED", "is_overwrite": false}, nil
			},
		}, GeofenceConfig{}, time.Time{})

		req := buildMultipartRequest(t, "/api/v1/enroll", env.adminTok, map[string]string{"user_id": "EMP-001"}, [][]byte{sampleJPEG})
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d", rec.Code)
		}

		badReq := buildMultipartRequest(t, "/api/v1/enroll", env.adminTok, map[string]string{"user_id": "EMP-001"}, [][]byte{[]byte("plain text")})
		badRec := httptest.NewRecorder()
		env.srv.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("expected 415, got %d", badRec.Code)
		}
	})

	t.Run("ADMIN enroll returns 404 when ACCOUNT_NOT_FOUND", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				return map[string]any{"success": false, "status": "ACCOUNT_NOT_FOUND"}, nil
			},
		}, GeofenceConfig{}, time.Time{})

		req := buildMultipartRequest(t, "/api/v1/enroll", env.adminTok, map[string]string{"user_id": "TYPO-999"}, [][]byte{sampleJPEG})
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rec.Code)
		}
	})
}

func TestVerifyAntiImpersonationGeofenceAndSchedule(t *testing.T) {
	officeGeo := GeofenceConfig{
		Enabled:      true,
		OfficeLat:    -6.2088,
		OfficeLng:    106.8456,
		RadiusMeters: 100,
	}
	fixedMorning := time.Date(2026, 12, 14, 8, 30, 0, 0, wibZone) // 15 min past 08:15 deadline -> LATE

	t.Run("Rejects OUT_OF_GEOFENCE (403) without calling worker", func(t *testing.T) {
		workerCalled := false
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				workerCalled = true
				return nil, nil
			},
		}, officeGeo, fixedMorning)

		req := buildMultipartRequest(t, "/api/v1/verify", env.empTok, map[string]string{
			"check_type": "CHECK_IN",
			"latitude":   "-6.2200", // >1.2 km away
			"longitude":  "106.8456",
		}, [][]byte{sampleJPEG})
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d (%s)", rec.Code, rec.Body.String())
		}
		if workerCalled {
			t.Fatalf("worker should NOT be called when OUT_OF_GEOFENCE")
		}
		body := decodeBody(t, rec)
		if body["status"] != "OUT_OF_GEOFENCE" {
			t.Fatalf("expected OUT_OF_GEOFENCE, got %v", body["status"])
		}
	})

	t.Run("Forces JWT user_id, ignores employee threshold/cooldown spoof, injects schedule & distance", func(t *testing.T) {
		var captured map[string]any
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				captured = header
				return map[string]any{
					"success":          true,
					"is_match":         true,
					"status":           "MATCH",
					"similarity_score": 0.85,
				}, nil
			},
		}, officeGeo, fixedMorning)

		// Employee mencoba spoof user_id=EMP-999, threshold=0.01, cooldown_seconds=0
		req := buildMultipartRequest(t, "/api/v1/verify", env.empTok, map[string]string{
			"user_id":          "EMP-999",
			"threshold":        "0.01",
			"cooldown_seconds": "0",
			"check_type":       "CHECK_IN",
			"latitude":         "-6.2088",
			"longitude":        "106.8456",
		}, [][]byte{sampleJPEG})
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		if captured["user_id"] != "EMP-001" {
			t.Fatalf("expected forced JWT user_id EMP-001, got %v", captured["user_id"])
		}
		if _, hasThresh := captured["threshold"]; hasThresh {
			t.Fatalf("EMPLOYEE must not be allowed to override threshold")
		}
		if captured["cooldown_seconds"] != 60 {
			t.Fatalf("expected enforced default cooldown 60, got %v", captured["cooldown_seconds"])
		}
		meta, _ := captured["extra_meta"].(map[string]any)
		if meta["punctuality"] != "LATE" || meta["diff_minutes"] != 15 {
			t.Fatalf("unexpected schedule extra_meta: %+v", meta)
		}
		if meta["distance_meters"] != 0.0 {
			t.Fatalf("unexpected distance_meters: %v", meta["distance_meters"])
		}
	})
}

func TestLogsRBAC(t *testing.T) {
	t.Run("GET /api/v1/logs/me locks query to JWT user_id", func(t *testing.T) {
		var gotUID any
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				gotUID = header["user_id"]
				return map[string]any{"success": true, "count": 0, "logs": []any{}}, nil
			},
		}, GeofenceConfig{}, time.Time{})

		req := httptest.NewRequest(http.MethodGet, "/api/v1/logs/me?user_id=EMP-999", nil)
		req.Header.Set("Authorization", "Bearer "+env.empTok)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || gotUID != "EMP-001" {
			t.Fatalf("expected 200 & EMP-001, got %d / %v", rec.Code, gotUID)
		}
	})

	t.Run("GET /api/v1/logs forbidden for EMPLOYEE (403), allowed for ADMIN (200)", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				return map[string]any{"success": true, "count": 0, "logs": []any{}}, nil
			},
		}, GeofenceConfig{}, time.Time{})

		empReq := httptest.NewRequest(http.MethodGet, "/api/v1/logs", nil)
		empReq.Header.Set("Authorization", "Bearer "+env.empTok)
		empRec := httptest.NewRecorder()
		env.srv.ServeHTTP(empRec, empReq)
		if empRec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for EMPLOYEE, got %d", empRec.Code)
		}

		admReq := httptest.NewRequest(http.MethodGet, "/api/v1/logs", nil)
		admReq.Header.Set("Authorization", "Bearer "+env.adminTok)
		admRec := httptest.NewRecorder()
		env.srv.ServeHTTP(admRec, admReq)
		if admRec.Code != http.StatusOK {
			t.Fatalf("expected 200 for ADMIN, got %d", admRec.Code)
		}
	})
}

func TestReportExportXLSX(t *testing.T) {
	mockLogs := []any{
		map[string]any{
			"id":               float64(1),
			"request_id":       "req-1",
			"user_id":          "EMP-001",
			"full_name":        "Budi & Santoso",
			"action":           "CHECK_IN",
			"status":           "MATCH",
			"similarity_score": 0.8123,
			"det_score":        0.9102,
			"latency_ms":       25.4,
			"latitude":         -6.2088,
			"longitude":        106.8456,
			"device_info":      "Android Browser",
			"extra_meta": map[string]any{
				"punctuality":     "LATE",
				"diff_minutes":    float64(12),
				"distance_meters": 42.5,
			},
			"created_at": "2026-12-17T08:27:00.000+07:00",
		},
		map[string]any{
			"id":               float64(2),
			"request_id":       "req-2",
			"user_id":          "EMP-001",
			"full_name":        "Budi & Santoso",
			"action":           "CHECK_OUT",
			"status":           "MATCH",
			"similarity_score": 0.8451,
			"det_score":        0.8950,
			"latency_ms":       22.1,
			"device_info":      "Android Browser",
			"extra_meta": map[string]any{
				"punctuality":  "NORMAL",
				"diff_minutes": float64(0),
			},
			"created_at": "2026-12-17T17:27:00.000+07:00",
		},
		map[string]any{
			"id":          float64(3),
			"request_id":  "req-3",
			"user_id":     "EMP-001",
			"full_name":   "Budi & Santoso",
			"action":      "CHECK_IN",
			"status":      "COOLDOWN",
			"device_info": "Android Browser",
			"created_at":  "2026-12-17T08:27:30.000+07:00",
		},
	}

	var capturedHeader map[string]any
	env := newTestEnv(t, &mockWorkerClient{
		fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
			capturedHeader = header
			return map[string]any{"success": true, "count": len(mockLogs), "logs": mockLogs}, nil
		},
	}, GeofenceConfig{}, time.Date(2026, 12, 17, 12, 0, 0, 0, wibZone))

	t.Run("EMPLOYEE forbidden from exporting report (403)", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/reports/export", nil)
		req.Header.Set("Authorization", "Bearer "+env.empTok)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d", rec.Code)
		}
	})

	t.Run("Rejects invalid date range (400)", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/reports/export?from=2026-12-20&to=2026-12-10", nil)
		req.Header.Set("Authorization", "Bearer "+env.adminTok)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 when from > to, got %d", rec.Code)
		}
	})

	t.Run("ADMIN exports valid 3-sheet XLSX workbook", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/reports/export?from=2026-12-01&to=2026-12-17", nil)
		req.Header.Set("Authorization", "Bearer "+env.adminTok)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
		}
		if capturedHeader["start_date"] != "2026-12-01" || capturedHeader["end_date"] != "2026-12-17" {
			t.Fatalf("unexpected ZMQ date header: %+v", capturedHeader)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "spreadsheetml.sheet") {
			t.Fatalf("unexpected Content-Type: %s", rec.Header().Get("Content-Type"))
		}
		if !strings.Contains(rec.Header().Get("Content-Disposition"), "laporan_absensi_2026-12-01_sd_2026-12-17.xlsx") {
			t.Fatalf("unexpected Content-Disposition: %s", rec.Header().Get("Content-Disposition"))
		}

		// Verifikasi file adalah ZIP XLSX valid & seluruh XML di dalamnya well-formed
		zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
		if err != nil {
			t.Fatalf("output is not valid zip/xlsx: %v", err)
		}

		parts := map[string]string{}
		for _, f := range zr.File {
			rc, err := f.Open()
			if err != nil {
				t.Fatalf("open %s: %v", f.Name, err)
			}
			raw, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatalf("read %s: %v", f.Name, err)
			}
			// Pastikan XML well-formed
			dec := xml.NewDecoder(bytes.NewReader(raw))
			for {
				if _, err := dec.Token(); err == io.EOF {
					break
				} else if err != nil {
					t.Fatalf("malformed XML in %s: %v", f.Name, err)
				}
			}
			parts[f.Name] = string(raw)
		}

		for _, reqPart := range []string{
			"[Content_Types].xml",
			"_rels/.rels",
			"xl/workbook.xml",
			"xl/_rels/workbook.xml.rels",
			"xl/styles.xml",
			"xl/worksheets/sheet1.xml",
			"xl/worksheets/sheet2.xml",
			"xl/worksheets/sheet3.xml",
		} {
			if _, ok := parts[reqPart]; !ok {
				t.Fatalf("missing required XLSX part: %s", reqPart)
			}
		}

		// Verifikasi sheet1 (Rekap Harian): durasi 08:27 -> 17:27 = 9 jam, nama ter-escape XML
		if !strings.Contains(parts["xl/worksheets/sheet1.xml"], "Budi &amp; Santoso") {
			t.Fatalf("expected escaped full_name in sheet1")
		}
		if !strings.Contains(parts["xl/worksheets/sheet1.xml"], "08:27:00") || !strings.Contains(parts["xl/worksheets/sheet1.xml"], "17:27:00") {
			t.Fatalf("expected check-in & check-out times in sheet1")
		}
		if !strings.Contains(parts["xl/worksheets/sheet1.xml"], "<v>9</v>") {
			t.Fatalf("expected 9 hours duration in sheet1, got: %s", parts["xl/worksheets/sheet1.xml"])
		}
		// Verifikasi sheet3 (Detail Audit Log) memuat event COOLDOWN juga
		if !strings.Contains(parts["xl/worksheets/sheet3.xml"], "COOLDOWN") {
			t.Fatalf("expected COOLDOWN audit entry in sheet3")
		}
	})
}

func TestKioskEndpoints(t *testing.T) {
	const kioskKey = "secret-kiosk-key-12345"

	t.Run("Returns 503 when KIOSK_API_KEY is not configured", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				t.Fatal("worker must not be called when kiosk is disabled")
				return nil, nil
			},
		}, GeofenceConfig{}, time.Date(2026, 12, 27, 8, 5, 0, 0, wibZone))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/kiosk/status", nil)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 KIOSK_DISABLED, got %d", rec.Code)
		}
	})

	t.Run("Rejects wrong X-Kiosk-Key (401) and accepts valid key on /kiosk/status (200)", func(t *testing.T) {
		env := newTestEnv(t, &mockWorkerClient{}, GeofenceConfig{}, time.Date(2026, 12, 27, 8, 5, 0, 0, wibZone))
		env.handler.SetKioskConfig(kioskKey, 120)

		badReq := httptest.NewRequest(http.MethodGet, "/api/v1/kiosk/status", nil)
		badReq.Header.Set("X-Kiosk-Key", "wrong-key")
		badRec := httptest.NewRecorder()
		env.srv.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for wrong key, got %d", badRec.Code)
		}

		okReq := httptest.NewRequest(http.MethodGet, "/api/v1/kiosk/status", nil)
		okReq.Header.Set("X-Kiosk-Key", kioskKey)
		okRec := httptest.NewRecorder()
		env.srv.ServeHTTP(okRec, okReq)
		if okRec.Code != http.StatusOK {
			t.Fatalf("expected 200 READY, got %d (%s)", okRec.Code, okRec.Body.String())
		}
	})

	t.Run("POST /api/v1/kiosk/attend handles AUTO MATCH (200), COOLDOWN (429), and AMBIGUOUS (409)", func(t *testing.T) {
		var capturedHeader map[string]any
		var mockStatus string
		env := newTestEnv(t, &mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				capturedHeader = header
				return map[string]any{
					"success":   mockStatus == "MATCH",
					"is_match":  mockStatus == "MATCH",
					"user_id":   "EMP-001",
					"full_name": "Budi Santoso",
					"action":    "CHECK_IN",
					"status":    mockStatus,
				}, nil
			},
		}, GeofenceConfig{Enabled: true, OfficeLat: -6.2, OfficeLng: 106.8, RadiusMeters: 50}, time.Date(2026, 12, 27, 8, 5, 0, 0, wibZone))
		env.handler.SetKioskConfig(kioskKey, 120)

		sendKiosk := func(statusToReturn string) *httptest.ResponseRecorder {
			mockStatus = statusToReturn
			req := buildMultipartRequest(t, "/api/v1/kiosk/attend", "", map[string]string{
				"check_type":  "AUTO",
				"device_info": "Kiosk-Lobi",
			}, [][]byte{sampleJPEG})
			req.Header.Set("X-Kiosk-Key", kioskKey)
			rec := httptest.NewRecorder()
			env.srv.ServeHTTP(rec, req)
			return rec
		}

		// 1. MATCH (200) -> pastikan schedule_evals & cooldown dikirim, dan geofence tidak memblokir kiosk
		recMatch := sendKiosk("MATCH")
		if recMatch.Code != http.StatusOK {
			t.Fatalf("expected 200 MATCH, got %d (%s)", recMatch.Code, recMatch.Body.String())
		}
		if capturedHeader["action"] != "identify" || capturedHeader["check_type"] != "AUTO" || capturedHeader["cooldown_seconds"] != 120 {
			t.Fatalf("unexpected kiosk worker header: %+v", capturedHeader)
		}
		if _, hasEvals := capturedHeader["schedule_evals"].(map[string]any); !hasEvals {
			t.Fatalf("expected schedule_evals for AUTO mode, got: %+v", capturedHeader)
		}
		var out map[string]any
		_ = json.Unmarshal(recMatch.Body.Bytes(), &out)
		if _, ok := out["attendance_eval"].(map[string]any); !ok {
			t.Fatalf("expected attendance_eval in kiosk response, got: %+v", out)
		}

		// 2. COOLDOWN (429)
		recCD := sendKiosk("COOLDOWN")
		if recCD.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 COOLDOWN, got %d", recCD.Code)
		}

		// 3. AMBIGUOUS (409)
		recAmb := sendKiosk("AMBIGUOUS")
		if recAmb.Code != http.StatusConflict {
			t.Fatalf("expected 409 AMBIGUOUS, got %d", recAmb.Code)
		}
	})
}
