package agent

import (
	"github.com/SiriusScan/app-agent/internal/config"
	"go.uber.org/zap"
)

// agentToken is the token this process presents. It belongs to the goroutine
// that runs the sessions.
type agentToken struct {
	logger  *zap.Logger
	path    string
	fromEnv bool
	value   string
	// inFile is true once value was read from or written to path. Only then
	// does a missing file mean that the operator removed the token.
	inFile bool
}

func newAgentToken(cfg *config.AgentConfig, logger *zap.Logger) *agentToken {
	t := &agentToken{logger: logger, path: cfg.TokenFilePath, fromEnv: cfg.AuthTokenFromEnv, value: cfg.AuthToken}
	if !t.fromEnv {
		stored, err := config.ReadTokenFile(t.path)
		if err != nil {
			logger.Warn("Cannot read the agent token file; check its owner and permissions",
				zap.String("token_file", t.path), zap.Error(err))
		}
		t.inFile = stored != "" && stored == t.value
	}
	return t
}

// reload picks up what the operator did to the token file.
func (t *agentToken) reload() {
	if t.fromEnv {
		return
	}
	stored, err := config.ReadTokenFile(t.path)
	switch {
	case err != nil:
		t.logger.Warn("Cannot read the agent token file; keeping the current token",
			zap.String("token_file", t.path), zap.Error(err))
	case stored != "":
		if stored != t.value {
			t.logger.Info("Using the new token from the agent token file", zap.String("token_file", t.path))
		}
		t.value, t.inFile = stored, true
	case t.inFile:
		t.logger.Info("The agent token file was removed; connecting as a new agent", zap.String("token_file", t.path))
		t.value, t.inFile = "", false
	}
}

func (t *agentToken) issued(token string) {
	t.value, t.inFile = token, false
	t.save()
}

// save writes a token that so far exists only in memory. It never replaces a
// token an operator put into the file.
func (t *agentToken) save() {
	if t.fromEnv || t.inFile || t.value == "" {
		return
	}
	if stored, err := config.ReadTokenFile(t.path); err == nil && stored != "" {
		return
	}
	if err := config.WriteTokenFile(t.path, t.value); err != nil {
		t.logger.Error("Could not save the agent token. The agent works until it restarts, then the server will reject it. Make the token file writable; the agent tries again on every connection",
			zap.String("token_file", t.path), zap.Error(err))
		return
	}
	t.inFile = true
	t.logger.Info("Saved the agent token", zap.String("token_file", t.path))
}

func (t *agentToken) rejectedAdvice() string {
	switch {
	case t.fromEnv:
		return "The server rejected the token in AGENT_AUTH_TOKEN. Set a valid token and restart the agent."
	case t.value == "":
		return "The server refused to enroll this agent. Either it already has a token record for this agent ID, or the enrollment credential is missing or wrong. " +
			"Restore the token file " + t.path + ", or remove the record on the server and check AGENT_ENROLLMENT_CREDENTIAL."
	default:
		return "The server rejected this agent's token. Restore the agent's token record on the server; or, to enroll the agent again, remove that record and delete the token file " + t.path + "."
	}
}
