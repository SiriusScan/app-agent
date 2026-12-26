package connector

import (
	"context"
	"time"

	"github.com/SiriusScan/app-agent/internal/agent"
	"github.com/SiriusScan/app-agent/internal/config"
	"github.com/SiriusScan/app-agent/internal/repository"
	"go.uber.org/zap"
)

// shutdownGrace is how long a cancelled command may take to stop. The process
// exits afterwards even if the command ignores the cancellation.
const shutdownGrace = 3 * time.Second

// Runner keeps one agent connected to its server.
type Runner struct {
	logger *zap.Logger
	cfg    *config.AgentConfig
	// wait pauses between sessions and returns false when ctx ended.
	wait func(ctx context.Context, delay time.Duration) bool
}

func NewRunner(cfg *config.AgentConfig, logger *zap.Logger) *Runner {
	return &Runner{logger: logger, cfg: cfg, wait: wait}
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Run connects to the server and reconnects whenever the connection ends, until
// ctx is cancelled; then it returns nil. It returns an error only for a local
// configuration that can never work.
func (r *Runner) Run(ctx context.Context) error {
	a := agent.NewAgent(r.cfg, r.logger)
	if err := a.CheckTransport(); err != nil {
		return err
	}

	templates := repository.NewRepositoryIntegration(r.logger)
	if err := templates.Initialize(ctx, r.cfg.AgentID, r.cfg.ServerAddress); err != nil {
		r.logger.Warn("Failed to initialize template cache; templates are not synchronized", zap.Error(err))
	} else {
		a.SetSyncManager(templates.GetSyncManager())
	}

	commandsDone := make(chan struct{})
	go func() {
		defer close(commandsDone)
		a.RunCommands(ctx)
	}()

	r.keepConnected(ctx, a)

	select {
	case <-commandsDone:
	case <-time.After(shutdownGrace):
		r.logger.Warn("The running command did not stop in time; exiting without it")
	}
	return nil
}

func (r *Runner) keepConnected(ctx context.Context, a *agent.Agent) {
	var delays backoff
	lastAdvice := ""
	for {
		r.logger.Info("Connecting to server", zap.String("address", r.cfg.ServerAddress))
		end := a.RunSession(ctx)
		if ctx.Err() != nil {
			return
		}
		if end.Uptime > 0 {
			lastAdvice = ""
		}
		if end.Uptime >= stableAfter {
			delays.reset()
		}

		if !end.Class.NeedsOperator() {
			delay := delays.next()
			r.logger.Warn("Not connected to the server; reconnecting",
				zap.Duration("retry_in", delay.Round(time.Millisecond)), zap.Error(end.Err))
			lastAdvice = ""
			if !r.wait(ctx, delay) {
				return
			}
			continue
		}

		delay := delays.slow()
		retry := zap.Duration("retry_in", delay.Round(time.Second))
		if advice := a.Advice(end.Class); advice != lastAdvice {
			r.logger.Error(advice, retry, zap.Error(end.Err))
			lastAdvice = advice
		} else {
			r.logger.Warn("Still "+end.Class.String()+"; see the earlier error", retry)
		}
		if !r.wait(ctx, delay) {
			return
		}
		a.ReloadToken()
	}
}
