package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Minimal valid 1x1 JPEG header + EOI (terdeteksi sebagai image/jpeg oleh http.DetectContentType)
var sampleJPEG = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xFF, 0xD9}

type mockWorkerClient struct {
	fn func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error)
}

func (m *mockWorkerClient) Call(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
	return m.fn(ctx, header, imageFrames...)
}

func (m *mockWorkerClient) Close() error { return nil }

func newTestServer(mock *mockWorkerClient) http.Handler {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewAPIHandler(mock, 5<<20, logger)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return withMiddlewares(mux, logger, "*")
}

func buildMultipartRequest(t *testing.T, url string, fields map[string]string, files [][]byte) *http.Request {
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

func TestHealthEndpoint(t *testing.T) {
	t.Run("UP when worker and engine alive", func(t *testing.T) {
		srv := newTestServer(&mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				return map[string]any{
					"success":     true,
					"status":      "ALIVE",
					"worker_id":   "worker-1",
					"face_engine": "ALIVE",
				}, nil
			},
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		body := decodeBody(t, rec)
		if body["status"] != "UP" {
			t.Fatalf("expected status UP, got %v", body["status"])
		}
	})

	t.Run("503 when broker unreachable", func(t *testing.T) {
		srv := newTestServer(&mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				return nil, ErrWorkerUnavailable
			},
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d", rec.Code)
		}
	})
}

func TestEnrollEndpoint(t *testing.T) {
	t.Run("201 Created on successful single-photo enroll", func(t *testing.T) {
		var capturedHeader map[string]any
		var capturedFrames int
		srv := newTestServer(&mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				capturedHeader = header
				capturedFrames = len(imageFrames)
				return map[string]any{
					"success":      true,
					"status":       "ENROLLED",
					"is_overwrite": false,
					"user_id":      "EMP-001",
				}, nil
			},
		})

		req := buildMultipartRequest(t, "/api/v1/enroll", map[string]string{
			"user_id":   "EMP-001",
			"full_name": "Budi Santoso",
		}, [][]byte{sampleJPEG})
		req.Header.Set("X-Request-ID", "java-trace-001")

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d (body: %s)", rec.Code, rec.Body.String())
		}
		if capturedFrames != 1 {
			t.Fatalf("expected 1 image frame, got %d", capturedFrames)
		}
		if capturedHeader["request_id"] != "java-trace-001" {
			t.Fatalf("expected propagated request_id, got %v", capturedHeader["request_id"])
		}
		if rec.Header().Get("X-Request-ID") != "java-trace-001" {
			t.Fatalf("expected X-Request-ID response header")
		}
	})

	t.Run("409 Conflict on DUPLICATE_FACE", func(t *testing.T) {
		srv := newTestServer(&mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				return map[string]any{
					"success":          false,
					"status":           "DUPLICATE_FACE",
					"conflict_user_id": "EMP-001",
				}, nil
			},
		})
		req := buildMultipartRequest(t, "/api/v1/enroll", map[string]string{"user_id": "EMP-002"}, [][]byte{sampleJPEG})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("expected 409, got %d", rec.Code)
		}
	})

	t.Run("400 Bad Request when uploading >1 image", func(t *testing.T) {
		srv := newTestServer(&mockWorkerClient{})
		req := buildMultipartRequest(t, "/api/v1/enroll", map[string]string{"user_id": "EMP-001"}, [][]byte{sampleJPEG, sampleJPEG})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rec.Code)
		}
	})

	t.Run("415 Unsupported Media Type when uploading non-image text", func(t *testing.T) {
		srv := newTestServer(&mockWorkerClient{})
		req := buildMultipartRequest(t, "/api/v1/enroll", map[string]string{"user_id": "EMP-001"}, [][]byte{[]byte("this is plain text not an image")})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("expected 415, got %d", rec.Code)
		}
	})
}

func TestVerifyEndpoint(t *testing.T) {
	cases := []struct {
		name         string
		workerStatus string
		workerErr    error
		wantHTTP     int
	}{
		{"MATCH returns 200", "MATCH", nil, http.StatusOK},
		{"MISMATCH returns 200", "MISMATCH", nil, http.StatusOK},
		{"USER_NOT_FOUND returns 404", "USER_NOT_FOUND", nil, http.StatusNotFound},
		{"COOLDOWN returns 429", "COOLDOWN", nil, http.StatusTooManyRequests},
		{"MULTIPLE_FACES returns 422", "MULTIPLE_FACES", nil, http.StatusUnprocessableEntity},
		{"Timeout returns 504", "", ErrWorkerTimeout, http.StatusGatewayTimeout},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(&mockWorkerClient{
				fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
					if tc.workerErr != nil {
						return nil, tc.workerErr
					}
					return map[string]any{
						"success":  tc.workerStatus == "MATCH",
						"is_match": tc.workerStatus == "MATCH",
						"status":   tc.workerStatus,
					}, nil
				},
			})

			req := buildMultipartRequest(t, "/api/v1/verify", map[string]string{
				"user_id":    "EMP-001",
				"check_type": "CHECK_IN",
				"latitude":   "-6.2088",
				"longitude":  "106.8456",
			}, [][]byte{sampleJPEG})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != tc.wantHTTP {
				t.Fatalf("expected HTTP %d, got %d (body: %s)", tc.wantHTTP, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestProfileAndLogsEndpoints(t *testing.T) {
	t.Run("GET profile returns 200 when exists", func(t *testing.T) {
		srv := newTestServer(&mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				if header["action"] != "get_profile" || header["user_id"] != "EMP-001" {
					t.Fatalf("unexpected header: %v", header)
				}
				return map[string]any{"success": true, "exists": true, "profile": map[string]any{"user_id": "EMP-001"}}, nil
			},
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/profiles/EMP-001", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
	})

	t.Run("DELETE profile defaults to soft deactivate", func(t *testing.T) {
		var gotAction string
		srv := newTestServer(&mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				gotAction, _ = header["action"].(string)
				return map[string]any{"success": true, "status": "DEACTIVATED"}, nil
			},
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/profiles/EMP-001", nil))
		if rec.Code != http.StatusOK || gotAction != "deactivate_profile" {
			t.Fatalf("expected 200 + deactivate_profile, got %d / %s", rec.Code, gotAction)
		}
	})

	t.Run("DELETE profile with hard=true calls delete_profile", func(t *testing.T) {
		var gotAction string
		srv := newTestServer(&mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				gotAction, _ = header["action"].(string)
				return map[string]any{"success": true, "status": "DELETED"}, nil
			},
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/profiles/EMP-001?hard=true", nil))
		if rec.Code != http.StatusOK || gotAction != "delete_profile" {
			t.Fatalf("expected 200 + delete_profile, got %d / %s", rec.Code, gotAction)
		}
	})

	t.Run("GET logs validates limit", func(t *testing.T) {
		srv := newTestServer(&mockWorkerClient{
			fn: func(ctx context.Context, header map[string]any, imageFrames ...[]byte) (map[string]any, error) {
				return map[string]any{"success": true, "count": 0, "logs": []any{}}, nil
			},
		})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/logs?limit=9999", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for limit=9999, got %d", rec.Code)
		}
	})
}
