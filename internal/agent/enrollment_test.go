package agent

import (
	"testing"

	"github.com/SiriusScan/app-agent/internal/config"
	"go.uber.org/zap"
)

func TestEnrollmentCredentialOnlySentWithoutToken(t *testing.T) {
	agent := NewAgent(&config.AgentConfig{AgentID: "agent", EnrollmentCredential: "synthetic-credential"}, zap.NewNop())
	first := agent.authMessage()
	if first.GetEnrollmentCredential() != "synthetic-credential" || first.GetAuthToken() != "" {
		t.Fatal("missing enrollment credential")
	}
	agent.token.value = "synthetic-token"
	again := agent.authMessage()
	if again.GetEnrollmentCredential() != "" || again.GetAuthToken() != "synthetic-token" {
		t.Fatal("credential sent on reconnect")
	}
	if agent.heartbeatMessage().GetAuthToken() != "" {
		t.Fatal("token repeated in a later heartbeat")
	}
}
