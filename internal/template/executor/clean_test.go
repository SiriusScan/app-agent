package executor

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/SiriusScan/app-agent/internal/modules"
	"github.com/SiriusScan/app-agent/internal/modules/registry"
	"github.com/SiriusScan/app-agent/internal/template/parser"
	"github.com/SiriusScan/app-agent/internal/template/types"
)

type moduleFunc func(context.Context) *modules.Result

func (f moduleFunc) Execute(ctx context.Context, _ modules.StepConfig) (*modules.Result, error) {
	return f(ctx), nil
}

func init() {
	for name, module := range map[string]moduleFunc{
		"test_clean":             func(context.Context) *modules.Result { return &modules.Result{Clean: true} },
		"test_clean_and_matched": func(context.Context) *modules.Result { return &modules.Result{Clean: true, Matched: true} },
		"test_clean_and_error":   func(context.Context) *modules.Result { return &modules.Result{Clean: true, Error: "failed"} },
		"test_step_panic":        func(context.Context) *modules.Result { panic("broken module") },
		"test_match_too_late": func(ctx context.Context) *modules.Result {
			<-ctx.Done()
			return &modules.Result{Matched: true}
		},
		"test_clean_too_late": func(ctx context.Context) *modules.Result {
			<-ctx.Done()
			return &modules.Result{Clean: true}
		},
	} {
		descriptor := modules.Descriptor{
			Name: name, Type: name, Version: "1.0.0", Description: "for tests", SupportedOS: []string{"linux", "darwin", "windows"},
		}
		if err := registry.Register(module, descriptor); err != nil {
			panic(err)
		}
	}
}

func TestTemplateClean(t *testing.T) {
	tests := []struct {
		name  string
		steps []string
		clean bool
	}{
		{"one clean step", []string{"test_clean"}, true},
		{"all steps clean", []string{"test_clean", "test_clean"}, true},
		{"one step only did not match", []string{"test_clean", "test_no_match"}, false},
		{"one step matched", []string{"test_clean", "test_match"}, false},
		{"one step failed", []string{"test_clean", "test_error"}, false},
		{"one step panicked", []string{"test_clean", "test_step_panic"}, false},
		{"unknown module", []string{"test_clean", "test_unknown"}, false},
		{"clean and matched", []string{"test_clean_and_matched"}, false},
		{"clean and failed", []string{"test_clean_and_error"}, false},
		{"finished after the timeout", []string{"test_clean_too_late"}, false},
		{"no step for this system", []string{"elsewhere"}, false},
		{"a step for another system", []string{"test_clean", "elsewhere"}, true},
	}
	for _, tt := range tests {
		for _, logic := range []types.DetectionLogic{types.LogicAll, types.LogicAny} {
			t.Run(tt.name+"/"+string(logic), func(t *testing.T) {
				template := &types.Template{ID: "T", Detection: types.DetectionConfig{Logic: logic}}
				for _, name := range tt.steps {
					step := types.DetectionStep{Type: name}
					if name == "elsewhere" {
						step = types.DetectionStep{Type: "test_no_match", Platforms: []types.Platform{"plan9"}}
					}
					template.Detection.Steps = append(template.Detection.Steps, step)
				}
				result, err := NewWithTimeout(200*time.Millisecond).ExecuteTemplate(context.Background(), template)
				if err != nil {
					t.Fatal(err)
				}
				if result.Clean != tt.clean {
					t.Errorf("clean=%v, want %v: %+v", result.Clean, tt.clean, result.Steps)
				}
			})
		}
	}
}

// A timeout must be visible, but not as an error: that would change the match.
func TestStepTimeoutIsIncomplete(t *testing.T) {
	for name, want := range map[string]bool{"test_clean": false, "test_match": false, "test_clean_too_late": true, "test_match_too_late": true} {
		template := &types.Template{ID: "T", Detection: types.DetectionConfig{Steps: []types.DetectionStep{{Type: name}}}}
		result, err := NewWithTimeout(200*time.Millisecond).ExecuteTemplate(context.Background(), template)
		if err != nil {
			t.Fatal(err)
		}
		step := result.Steps[0]
		if step.Incomplete != want || step.Error != "" || result.Matched != strings.HasPrefix(name, "test_match") {
			t.Errorf("%s: %+v", name, result)
		}
	}
}

func TestStepPanicIsAnError(t *testing.T) {
	template := &types.Template{ID: "T", Detection: types.DetectionConfig{Steps: []types.DetectionStep{{Type: "test_step_panic"}}}}
	result, err := New().ExecuteTemplate(context.Background(), template)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Errors) != 1 || !strings.Contains(result.Errors[0], "broken module") || result.Steps[0].Type != "test_step_panic" {
		t.Errorf("the panic was lost: %+v", result)
	}
}

func TestRevision(t *testing.T) {
	const base = `id: SSH-001
info:
  name: SSH
  severity: high
  description: old text
  vulnerability_id: CWE-250
detection:
  logic: any
  steps:
    - type: file_content
      platforms: [plan9]
      config:
        path: /etc/ssh/sshd_config
        regex: "yes"
        clean_regex: "no"
`
	revisionOf := func(old, new string) string {
		t.Helper()
		if !strings.Contains(base, old) {
			t.Fatalf("%q is not in the template", old)
		}
		template, err := parser.ParseTemplateBytes([]byte(strings.Replace(base, old, new, 1)))
		if err != nil {
			t.Fatal(err)
		}
		result, err := New().ExecuteTemplate(context.Background(), template)
		if err != nil {
			t.Fatal(err)
		}
		return result.Revision
	}

	// Fixed on purpose: a changed value stops the resolving of all stored
	// findings. Change it only together with engineVersion.
	const want = "sha256:7f0535dc24f2df6144be3995f70433588b322cf144cf2d89752027a1066310ea"
	if got := revisionOf("", ""); got != want {
		t.Fatalf("revision = %s, want %s", got, want)
	}

	for _, tt := range []struct {
		old, new string
		same     bool
	}{
		{"old text", "new text", true},
		{"severity: high", "severity: low", true},
		{`clean_regex: "no"`, `clean_regex: "never"`, true},
		{"        clean_regex: \"no\"\n", "", true},
		{`clean_regex: "no"`, "clean_regex: \"no\"\n        clean_before: \"^Match\"", true},
		{`clean_regex: "no"`, "clean_regex: \"no\"\n        clean_unless: \"^Include\"", true},
		{`regex: "yes"`, `regex: "YES"`, false},
		{"path: /etc/ssh/sshd_config", "path: /etc/sshd_config", false},
		{"type: file_content", "type: file_search", false},
		{"platforms: [plan9]", "platforms: [plan9, linux]", false},
		{"logic: any", "logic: all", false},
		{"CWE-250", "CWE-251", false},
	} {
		if got := revisionOf(tt.old, tt.new); (got == want) != tt.same {
			t.Errorf("%q -> %q: same revision = %v, want %v", tt.old, tt.new, got == want, tt.same)
		}
	}
}

func TestRevisionOfUnencodableConfigIsEmpty(t *testing.T) {
	detection := types.DetectionConfig{Steps: []types.DetectionStep{{Config: map[string]any{"x": math.NaN()}}}} // .nan in YAML
	if got := revision("ID", detection); got != "" {
		t.Errorf("revision = %q, want none", got)
	}
}
