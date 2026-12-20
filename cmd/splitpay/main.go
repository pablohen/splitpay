// Command splitpay runs the split payment simulator API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/pablohen/splitpay/internal/httpapi"
	"github.com/pablohen/splitpay/internal/payment"
	"github.com/pablohen/splitpay/internal/store"
	"github.com/pablohen/splitpay/internal/telemetry"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	log := telemetry.Logger(os.Stdout, false, "")
	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTelemetry, otelOn, err := telemetry.Setup(ctx, "splitpay", version)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTelemetry(ctx); err != nil {
			log.Error("telemetry shutdown", "err", err)
		}
	}()
	log = telemetry.Logger(os.Stdout, otelOn, "github.com/pablohen/splitpay")
	log.Info("telemetry", "otlp", otelOn)

	url := os.Getenv("DATABASE_URL")
	if url == "" {
		url = "postgres://splitpay:splitpay@localhost:55432/splitpay?sslmode=disable"
	}
	pool, err := store.Open(ctx, url)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.RecordPoolStats(pool); err != nil {
		return err
	}
	if err := store.WithTx(ctx, pool, func(tx pgx.Tx) error { return payment.Bootstrap(ctx, tx) }); err != nil {
		return err
	}

	lockTimeout, err := time.ParseDuration(envOr("LOCK_TIMEOUT", "0"))
	if err != nil {
		return fmt.Errorf("LOCK_TIMEOUT: %w", err)
	}
	payment.SetLockTimeout(lockTimeout)
	acquireTimeout, err := time.ParseDuration(envOr("ACQUIRE_TIMEOUT", "0"))
	if err != nil {
		return fmt.Errorf("ACQUIRE_TIMEOUT: %w", err)
	}
	store.SetAcquireTimeout(acquireTimeout)
	log.Info("config", "lock_timeout", lockTimeout.String(), "acquire_timeout", acquireTimeout.String())

	addr := ":" + envOr("PORT", "8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           httpapi.New(pool, log),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", addr)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
