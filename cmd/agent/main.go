package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"go.uber.org/zap"

	"github.com/SiriusScan/app-agent/internal/config"
	siriusbootstrap "github.com/SiriusScan/app-agent/internal/family/sirius/bootstrap"
	"github.com/SiriusScan/app-agent/internal/family/sirius/connector"
)

func main() {
	// Initialize LOG_LEVEL-aware logger
	logger := config.NewLogger()
	defer func() {
		_ = logger.Sync()
	}()

	logger.Info("Starting gRPC Hello World Agent")

	// Load configuration
	cfg := config.LoadAgentConfig()
	logger.Info("Configuration loaded",
		zap.String("server_address", cfg.ServerAddress),
		zap.String("agent_id", cfg.AgentID))

	siriusbootstrap.LoadCompatibilityRuntime()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A second signal ends the process at once.
	context.AfterFunc(ctx, stop)

	if err := connector.NewRunner(cfg, logger).Run(ctx); err != nil {
		logger.Fatal("Agent cannot start", zap.Error(err))
	}
	logger.Info("Agent stopped")
}
