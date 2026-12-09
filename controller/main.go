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
	addr := flag.String("addr", envOrDefault("ADDR", ":8080"), "HTTP listen address (default :8080)")
	brokerAddr := flag.String("broker", envOrDefault("BROKER_ADDR", "tcp://127.0.0.1:5556"), "ZeroMQ Broker frontend address")
	poolSize := flag.Int("zmq-pool", envIntOrDefault("ZMQ_POOL_SIZE", 8), "Maximum concurrent ZeroMQ REQ connections in pool")
	zmqTimeoutSec := flag.Int("zmq-timeout", envIntOrDefault("ZMQ_TIMEOUT_SEC", 10), "Per-request ZeroMQ timeout in seconds")
	maxUploadMB := flag.Int("max-upload-mb", envIntOrDefault("MAX_UPLOAD_MB", 5), "Maximum uploaded image size in MB")
	corsOrigin := flag.String("cors-origin", envOrDefault("CORS_ORIGIN", ""), "Optional Access-Control-Allow-Origin header (e.g. *)")
	logLevel := flag.String("log-level", envOrDefault("LOG_LEVEL", "info"), "Log level: debug, info, warn, error")
	flag.Parse()

	logger := buildLogger(*logLevel)

	pool := NewZMQPool(
		*brokerAddr,
		*poolSize,
		time.Duration(*zmqTimeoutSec)*time.Second,
		logger,
	)
	defer pool.Close()

	handler := NewAPIHandler(pool, int64(*maxUploadMB)<<20, logger)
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

	// Graceful shutdown listener
	stopCh := make(chan os.Signal, 1)
	signal.Notify(stopCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		logger.Info("go_controller_started",
			"addr", *addr,
			"broker", *brokerAddr,
			"zmq_pool", *poolSize,
			"zmq_timeout_sec", *zmqTimeoutSec,
			"max_upload_mb", *maxUploadMB,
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
