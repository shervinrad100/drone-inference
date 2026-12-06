package main

// Starts the registry: the HTTP server (handlers.go) and the cleanup loop (registry.go), and stops
// both on SIGINT or SIGTERM.

import (
	"context"
	"drone-inference/src/internal/platform"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

func run() error {
	// Start app
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app := &server{registry: newRegistry()}
	var wg sync.WaitGroup
	wg.Go(func() { app.registry.monitor(ctx) })

	// set up http server
	srv := &http.Server{
		Addr:              ":8080",
		Handler:           app.routes(),
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		slog.Info("listening", "local.address", srv.Addr)
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		slog.Info("shutting down", "reason", context.Cause(ctx))
	case err := <-serveErr:
		stop() // stop the app's context because http server has stopped
		wg.Wait()
		return err
	}

	// finish the inflight requests with a temp context
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)

	wg.Wait()
	return err

}

func main() {
	logger := platform.NewLogger()
	slog.SetDefault(logger)

	if err := run(); err != nil {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}

}
