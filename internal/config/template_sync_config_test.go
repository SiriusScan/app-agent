package config

import (
	"testing"
	"time"
)

func TestServerConfigTemplateSyncSchedule(t *testing.T) {
	t.Run("defaults when unset", func(t *testing.T) {
		t.Setenv("AGENT_TEMPLATE_SYNC_INTERVAL", "")
		t.Setenv("AGENT_TEMPLATE_AUTO_SYNC", "")

		interval, enabled, warn := (&ServerConfig{}).TemplateSyncSchedule()
		if !enabled || interval != time.Hour || warn != "" {
			t.Fatalf("got (%v, %v, %q), want (1h, true, \"\")", interval, enabled, warn)
		}
	})

	t.Run("custom duration from env via LoadServerConfig", func(t *testing.T) {
		t.Setenv("AGENT_TEMPLATE_SYNC_INTERVAL", "15m")
		t.Setenv("AGENT_TEMPLATE_AUTO_SYNC", "true")

		cfg := LoadServerConfig()
		interval, enabled, warn := cfg.TemplateSyncSchedule()
		if !enabled || interval != 15*time.Minute || warn != "" {
			t.Fatalf("got (%v, %v, %q), want (15m, true, \"\")", interval, enabled, warn)
		}
	})

	t.Run("zero duration disables periodic sync", func(t *testing.T) {
		for _, raw := range []string{"0", "0s", "0m"} {
			t.Run(raw, func(t *testing.T) {
				t.Setenv("AGENT_TEMPLATE_SYNC_INTERVAL", raw)
				t.Setenv("AGENT_TEMPLATE_AUTO_SYNC", "")

				interval, enabled, warn := LoadServerConfig().TemplateSyncSchedule()
				if enabled || interval != 0 || warn != "" {
					t.Fatalf("got (%v, %v, %q), want (0, false, \"\")", interval, enabled, warn)
				}
			})
		}
	})

	t.Run("auto sync false disables periodic sync", func(t *testing.T) {
		t.Setenv("AGENT_TEMPLATE_SYNC_INTERVAL", "5m")
		t.Setenv("AGENT_TEMPLATE_AUTO_SYNC", "false")

		interval, enabled, warn := LoadServerConfig().TemplateSyncSchedule()
		if enabled || interval != 0 || warn != "" {
			t.Fatalf("got (%v, %v, %q), want (0, false, \"\")", interval, enabled, warn)
		}
	})

	t.Run("invalid values fall back safely with warning", func(t *testing.T) {
		t.Setenv("AGENT_TEMPLATE_SYNC_INTERVAL", "not-a-duration")
		t.Setenv("AGENT_TEMPLATE_AUTO_SYNC", "")

		interval, enabled, warn := LoadServerConfig().TemplateSyncSchedule()
		if !enabled || interval != time.Hour || warn == "" {
			t.Fatalf("got (%v, %v, %q), want (1h, true, non-empty warning)", interval, enabled, warn)
		}
	})

	t.Run("negative duration disables with warning", func(t *testing.T) {
		t.Setenv("AGENT_TEMPLATE_SYNC_INTERVAL", "-5m")
		t.Setenv("AGENT_TEMPLATE_AUTO_SYNC", "")

		interval, enabled, warn := LoadServerConfig().TemplateSyncSchedule()
		if enabled || interval != 0 || warn == "" {
			t.Fatalf("got (%v, %v, %q), want (0, false, non-empty warning)", interval, enabled, warn)
		}
	})
}
