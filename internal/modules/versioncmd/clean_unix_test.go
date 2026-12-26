//go:build unix

package versioncmd

import (
	"context"
	"testing"
	"time"

	"github.com/SiriusScan/app-agent/internal/modules"
)

func TestCommandVersionClean(t *testing.T) {
	const safe = `(?m)^SAFE$`
	tests := []struct {
		name    string
		script  string
		config  modules.StepConfig
		matched bool
		clean   bool
	}{
		{"safe", "echo SAFE", modules.StepConfig{"clean_regex": safe}, false, true},
		{"unsafe", "echo BAD", modules.StepConfig{"clean_regex": safe}, true, false},
		{"both", "echo SAFE; echo BAD", modules.StepConfig{"clean_regex": safe}, true, false},
		{"neither", "true", modules.StepConfig{"clean_regex": safe}, false, false},
		{"no clean_regex", "echo SAFE", modules.StepConfig{}, false, false},
		{"invalid clean_regex", "echo SAFE", modules.StepConfig{"clean_regex": "("}, false, false},
		{"other exit code", "echo SAFE; exit 3", modules.StepConfig{"clean_regex": safe}, false, false},
		{"declared exit code", "echo SAFE; exit 3", modules.StepConfig{"clean_regex": safe, "exit_code": 3}, false, true},
		{"not the declared exit code", "echo SAFE", modules.StepConfig{"clean_regex": safe, "exit_code": 3}, false, false},
		{"killed", "echo SAFE; kill -9 $$", modules.StepConfig{"clean_regex": safe, "exit_code": -1}, false, false},
		{"stderr output", "echo SAFE; echo oops >&2", modules.StepConfig{"clean_regex": safe}, false, false},
		{"safe only on stderr", "echo SAFE >&2", modules.StepConfig{"clean_regex": safe}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.config["command"] = []string{"/bin/sh", "-c", tt.script}
			tt.config["regex"] = "BAD"
			result, err := (&CommandVersionModule{}).Execute(context.Background(), tt.config)
			if err != nil {
				t.Fatal(err)
			}
			if result.Matched != tt.matched || result.Clean != tt.clean {
				t.Errorf("matched=%v clean=%v, want %v and %v (error %q)", result.Matched, result.Clean, tt.matched, tt.clean, result.Error)
			}
		})
	}
}

func TestCommandThatDidNotRunIsIncomplete(t *testing.T) {
	for _, tt := range []struct {
		script     string
		config     modules.StepConfig
		matched    bool
		incomplete bool
	}{
		{"echo SAFE", modules.StepConfig{}, false, false},
		{"echo SAFE; exit 1", modules.StepConfig{}, false, true},
		{"echo SAFE", modules.StepConfig{"exit_code": 1}, false, true},
		{"/missing/program", modules.StepConfig{}, false, true},
		{"/missing/program", modules.StepConfig{"exit_code": 0}, false, true},
		{"echo SAFE; exit 127", modules.StepConfig{"exit_code": 127}, false, false},
		{"echo SAFE; kill -9 $$", modules.StepConfig{}, false, true},
		{"echo BAD; kill -9 $$", modules.StepConfig{}, true, true},
	} {
		tt.config["command"] = []string{"/bin/sh", "-c", tt.script}
		tt.config["regex"] = "BAD"
		tt.config["clean_regex"] = "SAFE"
		result, err := (&CommandVersionModule{}).Execute(context.Background(), tt.config)
		if err != nil {
			t.Fatal(err)
		}
		if result.Matched != tt.matched || result.Incomplete != tt.incomplete || result.Clean && tt.incomplete {
			t.Errorf("%s: got %+v", tt.script, result)
		}
	}
}

func TestCommandWithoutAbsolutePathIsNotClean(t *testing.T) {
	t.Chdir("/bin")
	for _, command := range []string{"sh", "./sh"} {
		for _, tt := range []struct {
			script  string
			matched bool
		}{{"echo SAFE", false}, {"echo BAD", true}} {
			t.Run(command+" "+tt.script, func(t *testing.T) {
				result, err := (&CommandVersionModule{}).Execute(context.Background(), modules.StepConfig{
					"command": []string{command, "-c", tt.script}, "regex": "BAD", "clean_regex": "SAFE",
				})
				if err != nil {
					t.Fatal(err)
				}
				if result.Clean || result.Matched != tt.matched || result.Error != "" {
					t.Errorf("got %+v", result)
				}
			})
		}
	}
}

func TestCommandVersionTimeout(t *testing.T) {
	tests := []struct {
		name      string
		script    string
		config    modules.StepConfig
		matched   bool
		wantError string
	}{
		{"no answer yet", "echo SAFE; exec sleep 20", modules.StepConfig{}, false, "command execution timed out"},
		{"declared exit code", "echo SAFE; exec sleep 20", modules.StepConfig{"exit_code": 0}, false, "command execution timed out"},
		{"already found", "echo BAD; exec sleep 20", modules.StepConfig{}, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			tt.config["command"] = []string{"/bin/sh", "-c", tt.script}
			tt.config["regex"] = "BAD"
			tt.config["clean_regex"] = "SAFE"
			result, err := (&CommandVersionModule{}).Execute(ctx, tt.config)
			if err != nil {
				t.Fatal(err)
			}
			if result.Clean || result.Matched != tt.matched || result.Error != tt.wantError {
				t.Errorf("got %+v", result)
			}
		})
	}
}
