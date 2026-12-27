package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envIntOrDefault(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			return parsed
		}
	}
	return fallback
}

func envFloatOrDefault(key string, fallback float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if parsed, err := strconv.ParseFloat(v, 64); err == nil {
			return parsed
		}
	}
	return fallback
}

func envBoolOrDefault(key string, fallback bool) bool {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if parsed, err := strconv.ParseBool(v); err == nil {
			return parsed
		}
	}
	return fallback
}

func buildLogger(levelStr string) *slog.Logger {
	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}

func main() {
	// Default bind 127.0.0.1:8080 agar aman di belakang Nginx Reverse Proxy
	addr := flag.String("addr", envOrDefault("ADDR", "127.0.0.1:8080"), "HTTP listen address (default 127.0.0.1:8080)")
	brokerAddr := flag.String("broker", envOrDefault("BROKER_ADDR", "tcp://127.0.0.1:5556"), "ZeroMQ Broker frontend address")
	poolSize := flag.Int("zmq-pool", envIntOrDefault("ZMQ_POOL_SIZE", 8), "Maximum concurrent ZeroMQ REQ connections in pool")
	zmqTimeoutSec := flag.Int("zmq-timeout", envIntOrDefault("ZMQ_TIMEOUT_SEC", 10), "Per-request ZeroMQ timeout in seconds")
	maxUploadMB := flag.Int("max-upload-mb", envIntOrDefault("MAX_UPLOAD_MB", 5), "Maximum uploaded image size in MB")
	corsOrigin := flag.String("cors-origin", envOrDefault("CORS_ORIGIN", ""), "Optional Access-Control-Allow-Origin header")
	logLevel := flag.String("log-level", envOrDefault("LOG_LEVEL", "info"), "Log level: debug, info, warn, error")

	// Auth & JWT flags
	jwtSecret := flag.String("jwt-secret", envOrDefault("JWT_SECRET", ""), "Secret key for signing JWT HS256 (min 16 chars)")
	jwtTTLHours := flag.Int("jwt-ttl-hours", envIntOrDefault("JWT_TTL_HOURS", 12), "JWT token lifetime in hours")

	// Bootstrap Admin flags
	seedAdmin := flag.Bool("seed-admin", false, "Create initial ADMIN account via worker and exit")
	adminID := flag.String("admin-id", envOrDefault("BOOTSTRAP_ADMIN_ID", "ADMIN-001"), "Initial ADMIN user_id")
	adminName := flag.String("admin-name", envOrDefault("BOOTSTRAP_ADMIN_NAME", "System Administrator"), "Initial ADMIN full_name")
	adminPass := flag.String("admin-pass", envOrDefault("BOOTSTRAP_ADMIN_PASSWORD", ""), "Initial ADMIN password (min 6 chars)")

	// Geofence flags
	geofenceEnabled := flag.Bool("geofence-enabled", envBoolOrDefault("GEOFENCE_ENABLED", false), "Enable Haversine GPS geofencing on /verify")
	officeLat := flag.Float64("office-lat", envFloatOrDefault("OFFICE_LAT", -6.2088), "Office latitude")
	officeLng := flag.Float64("office-lng", envFloatOrDefault("OFFICE_LNG", 106.8456), "Office longitude")
	officeRadius := flag.Float64("office-radius", envFloatOrDefault("OFFICE_RADIUS_METERS", 100.0), "Allowed check-in radius in meters")

	// Work Schedule & Cooldown flags
	workStartStr := flag.String("work-start", envOrDefault("WORK_START", "08:00"), "Work start time in WIB (HH:MM)")
	workEndStr := flag.String("work-end", envOrDefault("WORK_END", "17:00"), "Work end time in WIB (HH:MM)")
	lateTolMin := flag.Int("late-tolerance", envIntOrDefault("LATE_TOLERANCE_MIN", 15), "Late check-in tolerance in minutes")
	defaultCooldown := flag.Int("default-cooldown", envIntOrDefault("DEFAULT_COOLDOWN_SEC", 60), "Default anti-double-tap cooldown in seconds")

	// Kiosk Mode flags (1:N shared terminal protected by X-Kiosk-Key)
	kioskAPIKey := flag.String("kiosk-api-key", envOrDefault("KIOSK_API_KEY", ""), "Shared secret key (X-Kiosk-Key) to enable Kiosk Mode endpoints")
	kioskCooldown := flag.Int("kiosk-cooldown", envIntOrDefault("KIOSK_COOLDOWN_SEC", 120), "Anti-double-scan cooldown in seconds for Kiosk Mode")

	flag.Parse()
	logger := buildLogger(*logLevel)

	pool := NewZMQPool(
		*brokerAddr,
		*poolSize,
		time.Duration(*zmqTimeoutSec)*time.Second,
		logger,
	)
	defer pool.Close()

	// Mode CLI khusus membuat akun Admin pertama lalu keluar:
	// ./absen-controller --seed-admin --admin-id ADMIN-001 --admin-pass rahasia123
	if *seedAdmin {
		if *adminPass == "" {
			logger.Error("seed_admin_failed", "error", "--admin-pass (or BOOTSTRAP_ADMIN_PASSWORD) is required")
			os.Exit(1)
		}
		tmpAuth := &AuthService{}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := BootstrapAdmin(ctx, pool, tmpAuth, *adminID, *adminName, *adminPass, logger); err != nil {
			logger.Error("seed_admin_failed", "error", err)
			os.Exit(1)
		}
		return
	}

	authSvc, err := NewAuthService(*jwtSecret, time.Duration(*jwtTTLHours)*time.Hour)
	if err != nil {
		logger.Error("auth_init_failed", "error", err, "hint", "Set --jwt-secret or JWT_SECRET (minimum 16 characters)")
		os.Exit(1)
	}

	startH, startM, err := ParseHHMM(*workStartStr)
	if err != nil {
		logger.Error("invalid_work_start", "error", err)
		os.Exit(1)
	}
	endH, endM, err := ParseHHMM(*workEndStr)
	if err != nil {
		logger.Error("invalid_work_end", "error", err)
		os.Exit(1)
	}

	geofence := GeofenceConfig{
		Enabled:      *geofenceEnabled,
		OfficeLat:    *officeLat,
		OfficeLng:    *officeLng,
		RadiusMeters: *officeRadius,
	}
	if geofence.Enabled {
		if err := ValidateCoords(geofence.OfficeLat, geofence.OfficeLng); err != nil || geofence.RadiusMeters <= 0 {
			logger.Error("invalid_geofence_config", "lat", geofence.OfficeLat, "lng", geofence.OfficeLng, "radius", geofence.RadiusMeters)
			os.Exit(1)
		}
	}

	schedule := WorkSchedule{
		StartHour:        startH,
		StartMinute:      startM,
		EndHour:          endH,
		EndMinute:        endM,
		LateToleranceMin: *lateTolMin,
		DefaultCooldown:  *defaultCooldown,
	}

	// Opsional: jika BOOTSTRAP_ADMIN_PASSWORD diset saat start server, pastikan admin awal tersedia
	if *adminPass != "" {
		go func() {
			for attempt := 1; attempt <= 5; attempt++ {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err := BootstrapAdmin(ctx, pool, authSvc, *adminID, *adminName, *adminPass, logger)
				cancel()
				if err == nil {
					return
				}
				logger.Warn("bootstrap_admin_retry", "attempt", attempt, "error", err)
				time.Sleep(1 * time.Second)
			}
			logger.Error("bootstrap_admin_exhausted_retries")
		}()
	}

	handler := NewAPIHandler(pool, authSvc, geofence, schedule, int64(*maxUploadMB)<<20, logger)
	handler.SetKioskConfig(*kioskAPIKey, *kioskCooldown)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           withMiddlewares(mux, logger, *corsOrigin),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      time.Duration(*zmqTimeoutSec+5) * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	stopCh := make(chan os.Signal, 1)
	signal.Notify(stopCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		logger.Info("go_controller_started",
			"addr", *addr,
			"broker", *brokerAddr,
			"zmq_pool", *poolSize,
			"geofence_enabled", geofence.Enabled,
			"office_radius_m", geofence.RadiusMeters,
			"work_hours", *workStartStr+"-"+*workEndStr,
			"default_cooldown_s", schedule.DefaultCooldown,
			"kiosk_enabled", strings.TrimSpace(*kioskAPIKey) != "",
			"kiosk_cooldown_s", *kioskCooldown,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http_server_failed", "error", err)
			os.Exit(1)
		}
	}()

	sig := <-stopCh
	logger.Info("shutdown_signal_received", "signal", sig.String())

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("http_shutdown_error", "error", err)
	}
	_ = pool.Close()
	logger.Info("go_controller_stopped")
}
