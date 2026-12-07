package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"google.golang.org/grpc"

	"github.com/Mentigen/go-labs/internal/config"
	"github.com/Mentigen/go-labs/internal/container"
	"github.com/Mentigen/go-labs/internal/infra/telemetry"
)

func main() {
	os.Exit(run())
}

func run() int {
	bootstrapLogger := telemetry.NewLogger(os.Stdout, slog.LevelInfo, config.DefaultServiceName)

	cfg, err := config.Load()
	if err != nil {
		bootstrapLogger.Error("load config", slog.String("error", err.Error()))
		return 1
	}

	signalContext, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app, err := container.New(signalContext, cfg)
	if err != nil {
		bootstrapLogger.Error("build container", slog.String("error", err.Error()))
		return 1
	}

	logger := app.Logger

	serverErrors := make(chan error, 2)
	go func() {
		var lc net.ListenConfig
		listener, err := lc.Listen(signalContext, "tcp", cfg.GRPCAddr)
		if err != nil {
			serverErrors <- err
			return
		}

		logger.Info("gRPC server starting", "addr", cfg.GRPCAddr)
		serverErrors <- app.GRPC.Serve(listener)
	}()

	go func() {
		logger.Info("trip-service starting", slog.String("addr", cfg.HTTPAddr))
		serverErrors <- app.Server.ListenAndServe()
	}()

	exitCode := 0

	select {
	case err := <-serverErrors:
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, grpc.ErrServerStopped) {
			logger.Error("server stopped", slog.String("error", err.Error()))
			exitCode = 1
		}

	case <-signalContext.Done():
		logger.Info("shutdown signal received")
	}

	shutdownContext, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	if err := app.Shutdown(shutdownContext); err != nil {
		logger.Error("shutdown budget exceeded, forcing exit",
			slog.String("budget", cfg.ShutdownTimeout.String()),
			slog.String("error", err.Error()),
		)

		return 1
	}

	logger.Info("trip-service stopped")

	return exitCode
}
