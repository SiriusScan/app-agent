package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/SiriusScan/app-agent/internal/commands"
	"github.com/SiriusScan/app-agent/internal/config"
	siriusruntime "github.com/SiriusScan/app-agent/internal/family/sirius/runtime"
	"github.com/SiriusScan/app-agent/internal/shell"
	templateagent "github.com/SiriusScan/app-agent/internal/template/agent"
	pb "github.com/SiriusScan/app-agent/proto/hello"
)

// Agent is the client side of HelloService. One Agent lives as long as the
// process. Run RunCommands once, and RunSession again for every connection.
type Agent struct {
	logger    *zap.Logger
	config    *config.AgentConfig
	agentInfo commands.AgentInfo // Dependencies to pass to commands

	// PowerShell related fields
	powerShellPath   string // Detected or configured path to PowerShell/pwsh
	scriptingEnabled bool   // Whether scripting is available and enabled

	syncManager *templateagent.AgentSyncManager
	token       *agentToken
	work        *workList
	instanceID  string // Random per process

	heartbeatInterval time.Duration
	initialSyncDelay  time.Duration
	welcomeTimeout    time.Duration
}

// NewAgent creates a new HelloService client (agent)
func NewAgent(cfg *config.AgentConfig, logger *zap.Logger) *Agent {
	runtimeCtx := siriusruntime.NewContext(cfg, logger)
	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails

	return &Agent{
		logger:           logger,
		config:           cfg,
		powerShellPath:   runtimeCtx.PowerShellPath,
		scriptingEnabled: runtimeCtx.ScriptingEnabled,
		agentInfo:        runtimeCtx.AgentInfo,
		token:            newAgentToken(cfg, logger),
		work:             newWorkList(logger),
		instanceID:       hex.EncodeToString(id),

		heartbeatInterval: defaultHeartbeatInterval,
		initialSyncDelay:  defaultInitialSyncDelay,
		welcomeTimeout:    defaultWelcomeTimeout,
	}
}

// SetSyncManager sets the template sync manager. Call it before RunCommands.
func (a *Agent) SetSyncManager(syncManager *templateagent.AgentSyncManager) {
	a.syncManager = syncManager
	a.agentInfo.TemplateSync = &templateSyncAdapter{manager: syncManager}
}

// ReloadToken reads the token file again. Call it between sessions.
func (a *Agent) ReloadToken() {
	a.token.reload()
}

// RunCommands runs received commands one after the other until ctx ends.
func (a *Agent) RunCommands(ctx context.Context) {
	for {
		j, jobCtx := a.work.next(ctx)
		if j == nil {
			return
		}
		a.logger.Info("Running command", zap.String("command_id", j.id), zap.String("command", preview(j.command)))
		a.work.finish(j, a.execute(jobCtx, j.command))
	}
}

func (a *Agent) execute(ctx context.Context, command string) *pb.CommandResult {
	output, err := commands.Dispatch(ctx, a.agentInfo, command)
	if errors.Is(err, commands.ErrUnknownCommand) {
		return a.executeScript(ctx, command)
	}
	if err != nil {
		a.logger.Error("Internal command execution failed", zap.String("command", preview(command)), zap.Error(err))
		return &pb.CommandResult{Error: err.Error(), ExitCode: 1}
	}
	return &pb.CommandResult{Output: output}
}

// executeScript runs a command that is not an internal one via PowerShell.
func (a *Agent) executeScript(ctx context.Context, script string) *pb.CommandResult {
	if !a.scriptingEnabled {
		a.logger.Warn("Script execution requested but scripting is disabled or PowerShell not found")
		return &pb.CommandResult{Error: "Scripting is disabled on this agent", ExitCode: 1}
	}

	startTime := time.Now()
	stdout, stderr, exitCode, err := shell.ExecuteScript(ctx, a.powerShellPath, script)
	result := &pb.CommandResult{
		Output:        stdout,
		ExitCode:      int32(exitCode),
		ExecutionTime: time.Since(startTime).Milliseconds(),
	}
	if err != nil {
		result.Error = err.Error()
		a.logger.Error("Script execution failed",
			zap.Error(err), zap.Int("exit_code", exitCode), zap.String("stderr", stderr))
	}
	return result
}

func preview(command string) string {
	return command[:min(len(command), 50)]
}
