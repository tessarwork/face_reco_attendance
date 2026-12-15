package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

const authClaimsKey ctxKey = "auth_claims"

// AuthClaims adalah payload standar di dalam JWT Access Token.
type AuthClaims struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"` // "ADMIN" atau "EMPLOYEE"
	jwt.RegisteredClaims
}

// ClaimsFromContext mengambil identitas user yang telah terverifikasi dari JWT.
func ClaimsFromContext(ctx context.Context) (*AuthClaims, bool) {
	c, ok := ctx.Value(authClaimsKey).(*AuthClaims)
	return c, ok && c != nil
}

// AuthService mengelola hashing bcrypt dan penerbitan/validasi JWT (HS256).
type AuthService struct {
	secret []byte
	ttl    time.Duration
}

// NewAuthService membuat AuthService baru dengan validasi panjang secret minimal 16 karakter.
func NewAuthService(secret string, ttl time.Duration) (*AuthService, error) {
	if len(secret) < 16 {
		return nil, errors.New("JWT_SECRET must be at least 16 characters")
	}
	if ttl <= 0 {
		ttl = 12 * time.Hour
	}
	return &AuthService{secret: []byte(secret), ttl: ttl}, nil
}

// HashPassword mengenkripsi password plaintext menggunakan bcrypt.
func (a *AuthService) HashPassword(plain string) (string, error) {
	if len(plain) < 6 {
		return "", errors.New("password must be at least 6 characters")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// VerifyPassword membandingkan password plaintext terhadap hash bcrypt tersimpan.
func (a *AuthService) VerifyPassword(hash, plain string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain)) == nil
}

// GenerateToken menerbitkan token JWT HS256 untuk user_id dan role tertentu.
func (a *AuthService) GenerateToken(userID, role string) (string, time.Time, error) {
	now := time.Now()
	exp := now.Add(a.ttl)
	claims := AuthClaims{
		UserID: userID,
		Role:   role,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
			Issuer:    "absen-controller",
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := tok.SignedString(a.secret)
	return signed, exp, err
}

// ParseToken memvalidasi tanda tangan HMAC dan masa berlaku JWT token.
func (a *AuthService) ParseToken(tokenStr string) (*AuthClaims, error) {
	claims := &AuthClaims{}
	parsed, err := jwt.ParseWithClaims(tokenStr, claims, func(t *jwt.Token) (any, error) {
		// Validasi ketat algoritma agar kebal serangan alg=none / key confusion
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return a.secret, nil
	})
	if err != nil || !parsed.Valid {
		return nil, errors.New("invalid or expired token")
	}
	return claims, nil
}

// RequireAuth memastikan request membawa header "Authorization: Bearer <jwt>" yang valid.
func (a *AuthService) RequireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reqID := RequestIDFromContext(r.Context())
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		if !strings.HasPrefix(authHdr, "Bearer ") {
			writeError(w, http.StatusUnauthorized, reqID, "UNAUTHORIZED", "Missing Bearer token")
			return
		}
		tokenStr := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
		claims, err := a.ParseToken(tokenStr)
		if err != nil {
			writeError(w, http.StatusUnauthorized, reqID, "INVALID_TOKEN", "Invalid or expired JWT token")
			return
		}
		ctx := context.WithValue(r.Context(), authClaimsKey, claims)
		next(w, r.WithContext(ctx))
	}
}

// RequireRole membatasi akses hanya untuk role tertentu (misal "ADMIN").
func (a *AuthService) RequireRole(requiredRole string, next http.HandlerFunc) http.HandlerFunc {
	return a.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		reqID := RequestIDFromContext(r.Context())
		claims, ok := ClaimsFromContext(r.Context())
		if !ok || !strings.EqualFold(claims.Role, requiredRole) {
			writeError(w, http.StatusForbidden, reqID, "FORBIDDEN", "Insufficient permissions")
			return
		}
		next(w, r)
	})
}

// BootstrapAdmin membuat akun ADMIN awal melalui ZMQ Worker (idempoten: aman jika sudah ada).
func BootstrapAdmin(
	ctx context.Context,
	client WorkerClient,
	auth *AuthService,
	userID, fullName, password string,
	logger *slog.Logger,
) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		userID = "ADMIN-001"
	}
	if fullName == "" {
		fullName = "System Administrator"
	}

	hash, err := auth.HashPassword(password)
	if err != nil {
		return fmt.Errorf("invalid bootstrap admin password: %w", err)
	}

	resp, err := client.Call(ctx, map[string]any{
		"action":        "create_account",
		"request_id":    "bootstrap-admin",
		"user_id":       userID,
		"full_name":     fullName,
		"password_hash": hash,
		"role":          "ADMIN",
	})
	if err != nil {
		return err
	}

	status, _ := resp["status"].(string)
	switch status {
	case "CREATED":
		logger.Info("bootstrap_admin_created", "user_id", userID)
		return nil
	case "ACCOUNT_EXISTS":
		logger.Info("bootstrap_admin_already_exists", "user_id", userID)
		return nil
	default:
		msg, _ := resp["message"].(string)
		return fmt.Errorf("unexpected bootstrap response (%s): %s", status, msg)
	}
}

// HandleLogin memverifikasi NIP + password dan menerbitkan JWT Access Token.
func (h *APIHandler) HandleLogin(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10) // Batasi body JSON login maks 64 KB

	var payload struct {
		UserID   string `json:"user_id"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid JSON payload")
		return
	}

	userID := strings.TrimSpace(payload.UserID)
	if userID == "" || payload.Password == "" {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "user_id and password are required")
		return
	}

	resp, err := h.client.Call(r.Context(), map[string]any{
		"action":     "get_account",
		"request_id": reqID,
		"user_id":    userID,
	})
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	exists, _ := resp["exists"].(bool)
	if !exists {
		writeError(w, http.StatusUnauthorized, reqID, "INVALID_CREDENTIALS", "Invalid user_id or password")
		return
	}

	acc, _ := resp["account"].(map[string]any)
	isActive, _ := acc["is_active"].(bool)
	if !isActive {
		writeError(w, http.StatusForbidden, reqID, "ACCOUNT_INACTIVE", "Account is disabled")
		return
	}

	passHash, _ := acc["password_hash"].(string)
	if !h.auth.VerifyPassword(passHash, payload.Password) {
		writeError(w, http.StatusUnauthorized, reqID, "INVALID_CREDENTIALS", "Invalid user_id or password")
		return
	}

	role, _ := acc["role"].(string)
	fullName, _ := acc["full_name"].(string)
	token, exp, err := h.auth.GenerateToken(userID, role)
	if err != nil {
		writeError(w, http.StatusInternalServerError, reqID, "TOKEN_ERROR", "Failed to issue token")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":      true,
		"request_id":   reqID,
		"access_token": token,
		"token_type":   "Bearer",
		"expires_at":   exp.Format(time.RFC3339),
		"user": map[string]any{
			"user_id":   userID,
			"full_name": fullName,
			"role":      role,
		},
	})
}

// HandleCreateUser digunakan khusus oleh ADMIN untuk membuat akun karyawan/admin baru.
func (h *APIHandler) HandleCreateUser(w http.ResponseWriter, r *http.Request) {
	reqID := RequestIDFromContext(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)

	var payload struct {
		UserID   string `json:"user_id"`
		FullName string `json:"full_name"`
		Password string `json:"password"`
		Role     string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "Invalid JSON payload")
		return
	}

	userID := strings.TrimSpace(payload.UserID)
	if userID == "" {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "user_id is required")
		return
	}

	role := strings.ToUpper(strings.TrimSpace(payload.Role))
	if role == "" {
		role = "EMPLOYEE"
	}
	if role != "ADMIN" && role != "EMPLOYEE" {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", "role must be ADMIN or EMPLOYEE")
		return
	}

	hash, err := h.auth.HashPassword(payload.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, reqID, "INVALID_REQUEST", err.Error())
		return
	}

	resp, err := h.client.Call(r.Context(), map[string]any{
		"action":        "create_account",
		"request_id":    reqID,
		"user_id":       userID,
		"full_name":     strings.TrimSpace(payload.FullName),
		"password_hash": hash,
		"role":          role,
	})
	if err != nil {
		h.handleWorkerError(w, reqID, err)
		return
	}

	if status, _ := resp["status"].(string); status == "ACCOUNT_EXISTS" {
		writeJSON(w, http.StatusConflict, resp)
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}
