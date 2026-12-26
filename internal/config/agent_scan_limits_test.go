package config

import (
	"strings"
	"testing"
	"time"
)

func TestAgentScanLimits(t *testing.T) {
	for _, tc := range []struct {
		grace, duration         string
		wantGrace, wantDuration time.Duration
		warnings                int
	}{
		{"", "", 90 * time.Second, 6 * time.Hour, 0},
		{" 2m ", "30m", 2 * time.Minute, 30 * time.Minute, 0},
		{"90", "forever", 90 * time.Second, 6 * time.Hour, 2},
		{"0s", "-1h", 90 * time.Second, 6 * time.Hour, 2},
		{"2h", "1000h", 90 * time.Second, 6 * time.Hour, 2},
	} {
		t.Setenv("AGENT_SCAN_DISCONNECT_GRACE", tc.grace)
		t.Setenv("AGENT_SCAN_MAX_DURATION", tc.duration)
		grace, duration, warn := LoadServerConfig().AgentScanLimits()
		if grace != tc.wantGrace || duration != tc.wantDuration || strings.Count(warn, "AGENT_SCAN_") != tc.warnings {
			t.Errorf("%q, %q: got %v, %v, %q", tc.grace, tc.duration, grace, duration, warn)
		}
	}
}
