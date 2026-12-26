package templatescan

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/SiriusScan/app-agent/internal/commands"
	"github.com/SiriusScan/app-agent/internal/config"
	templateagent "github.com/SiriusScan/app-agent/internal/template/agent"
	"github.com/SiriusScan/app-agent/internal/template/reporting"
	"github.com/SiriusScan/app-agent/internal/template/types"
	pb "github.com/SiriusScan/app-agent/proto/hello"
)

func TestParseArgsExactTemplateID(t *testing.T) {
	command := &ScanCommand{}
	for _, args := range []string{"--template-id selected", "--template-id=selected", "--template-id=selected --workers=1 --timeout=10"} {
		config, err := command.parseArgs(args)
		if err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		if config.TemplateID != "selected" || config.TemplatePath != "" || config.Directory != "" {
			t.Fatalf("%q selected unexpected scope: %+v", args, config)
		}
	}
	for _, args := range []string{
		"--template-id", "--template-id=", "--template-id --all",
		"--template-id=selected --all", "--all --template-id=selected",
		"--template-id=selected --template file.yaml", "--template-id=selected --directory templates",
		"--template-id=one --template-id=two", "--template-id one --template-id two",
	} {
		if config, err := command.parseArgs(args); err == nil {
			t.Fatalf("%q should fail instead of broadening scope: %+v", args, config)
		}
	}
}

func TestParseArgsPreservesLegacySelectors(t *testing.T) {
	command := &ScanCommand{}
	for _, args := range []string{"", "--all", "--template file.yaml", "--directory fixtures"} {
		config, err := command.parseArgs(args)
		if err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		if config.TemplateID != "" {
			t.Fatalf("legacy selector became an ID: %+v", config)
		}
		if args == "--template file.yaml" && config.TemplatePath != "file.yaml" {
			t.Fatal("lost legacy file selector")
		}
	}
}

// These fixtures are only parsed. No detection module, command, or network call
// is executed, and all storage is confined to t.TempDir().
func TestLoadTemplateByIDUsesExactIDAndSourcePrecedence(t *testing.T) {
	base := t.TempDir()
	t.Setenv("SIRIUS_TEMPLATE_DIR", base)
	write := func(source, filename, id, name string) {
		t.Helper()
		dir := filepath.Join(base, source)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		content := fmt.Sprintf(`id: %s
info:
  name: %s
  severity: high
detection:
  logic: any
  steps:
    - type: file_content
      config:
        path: /fixture-not-executed
        regex: fixture
`, id, name)
		if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("server", "different-filename.yaml", "selected", "Server version")
	write("custom", "custom-name.yaml", "selected", "Custom version")
	write("custom", "unrelated.yaml", "selected-extra", "Must not run")

	template, err := loadTemplateByID(context.Background(), zap.NewNop(), "selected")
	if err != nil {
		t.Fatal(err)
	}
	if template.ID != "selected" || template.Info.Name != "Custom version" {
		t.Fatalf("wrong template or precedence: %+v", template)
	}
	if template.FilePath != filepath.Join(base, "custom", "custom-name.yaml") {
		t.Fatalf("ID was treated as a filename: %s", template.FilePath)
	}
	for _, id := range []string{"missing", "select", "*", "selected,selected-extra"} {
		template, err := loadTemplateByID(context.Background(), zap.NewNop(), id)
		if err == nil || template != nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("ID %q must fail closed, got template=%v error=%v", id, template, err)
		}
	}
}

// scanSetup is an agent whose server has the template SSH-001, which reports CWE-250.
type scanSetup struct {
	agent   commands.AgentInfo
	target  string // the file the template reads
	reports chan map[string]any
}

func newScanSetup(t *testing.T) *scanSetup {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root uses the system template folder")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ProgramData", t.TempDir())
	t.Setenv("SIRIUS_TEMPLATE_DIR", "")
	t.Setenv("SIRIUS_API_KEY", "test-key")

	setup := &scanSetup{target: filepath.Join(t.TempDir(), "sshd_config"), reports: make(chan map[string]any, 1)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var report map[string]any
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			t.Error(err)
		}
		setup.reports <- report
	}))
	t.Cleanup(server.Close)
	setup.agent = commands.AgentInfo{
		Logger:    zap.NewNop(),
		Config:    &config.AgentConfig{AgentID: "agent-1", HostID: "web-01", ApiBaseURL: server.URL},
		APIClient: commands.NewAPIClientAdapter(),
	}

	setup.syncManifest(t, 1, map[string]string{"SSH-001": setup.checksum("SSH-001")})
	setup.sync(t, &pb.TemplateUpdate{TemplateId: "SSH-001", Content: setup.template("SSH-001")})
	setup.write(t, "PermitRootLogin no\n")
	return setup
}

func (s *scanSetup) checksum(id string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(s.template(id))))
}

func (s *scanSetup) syncManifest(t *testing.T, total int32, checksums map[string]string) {
	t.Helper()
	templates := make(map[string]*pb.TemplateMetadata)
	for id, checksum := range checksums {
		templates[id] = &pb.TemplateMetadata{Id: id, Checksum: checksum}
	}
	s.sync(t, &pb.TemplateUpdate{Manifest: &pb.TemplateManifest{Templates: templates, Statistics: &pb.TemplateStatistics{TotalTemplates: total}}})
}

func (s *scanSetup) template(id string) string {
	return fmt.Sprintf(`id: %s
info:
  name: Root login
  severity: high
  vulnerability_id: CWE-250
detection:
  steps:
    - type: file_content
      config:
        path: '%s'
        regex: "^PermitRootLogin yes"
        clean_regex: "^PermitRootLogin no"
`, id, s.target)
}

func (s *scanSetup) sync(t *testing.T, update *pb.TemplateUpdate) {
	t.Helper()
	manager, err := templateagent.NewAgentSyncManager(zap.NewNop(), "server", "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.HandleTemplateUpdate(context.Background(), update); err != nil {
		t.Fatal(err)
	}
}

func (s *scanSetup) write(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(s.target, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// scan runs the command and returns the report it sent.
func (s *scanSetup) scan(t *testing.T, args string) (coverage map[string]any, findings []any) {
	t.Helper()
	if _, err := (&ScanCommand{}).Execute(context.Background(), s.agent, "", args); err != nil {
		t.Fatal(err)
	}
	select {
	case report := <-s.reports:
		coverage, _ = report["coverage"].(map[string]any)
		findings, _ = report["host"].(map[string]any)["vulnerabilities"].([]any)
		return coverage, findings
	case <-time.After(60 * time.Second):
		t.Fatal("no report was sent")
		return nil, nil
	}
}

func TestScanReportsWhatIsClean(t *testing.T) {
	setup := newScanSetup(t)

	setup.write(t, "PermitRootLogin yes\n")
	coverage, findings := setup.scan(t, "--all")
	if len(findings) != 1 || len(coverage["clean_checks"].([]any)) != 0 || coverage["legacy"] != nil {
		t.Fatalf("vulnerable host: findings %v, coverage %v", findings, coverage)
	}
	check := findings[0].(map[string]any)["metadata"].(map[string]any)["check"].(map[string]any)
	if check["id"] != "template:SSH-001" {
		t.Errorf("check = %v", check)
	}

	setup.write(t, "PermitRootLogin no\n")
	coverage, findings = setup.scan(t, "--all")
	check["port"], check["protocol"] = 0.0, ""
	if want := []any{check}; len(findings) != 0 || !reflect.DeepEqual(coverage["clean_checks"], want) {
		t.Errorf("clean host: findings %v, clean checks %v, want %v", findings, coverage["clean_checks"], want)
	}
	if want := map[string]any{"agent_id": "web-01", "findings": []any{"CWE-250"}}; !reflect.DeepEqual(coverage["legacy"], want) {
		t.Errorf("legacy = %v, want %v", coverage["legacy"], want)
	}
}

func TestPartialScanSendsNoCoverage(t *testing.T) {
	setup := newScanSetup(t)
	setup.write(t, "PermitRootLogin yes\n")
	folder := t.TempDir() // the cache path has a space on macOS, which arguments cannot have
	writeFile(t, filepath.Join(folder, "SSH-001.yaml"), setup.template("SSH-001"))
	for _, args := range []string{
		"--template-id SSH-001",
		"--template " + filepath.Join(folder, "SSH-001.yaml"),
		"--directory " + folder,
		"--all --templates=SSH-001",
		"--all --templates SSH-001",
	} {
		t.Run(args, func(t *testing.T) {
			coverage, findings := setup.scan(t, args)
			if coverage != nil || len(findings) != 1 {
				t.Errorf("want one finding and no coverage, got %v and %v", findings, coverage)
			}
		})
	}
}

func TestShouldSubmitToAPI(t *testing.T) {
	t.Setenv("SIRIUS_API_KEY", "test-key")
	agent := commands.AgentInfo{
		Logger:    zap.NewNop(),
		Config:    &config.AgentConfig{ApiBaseURL: "http://localhost"},
		APIClient: commands.NewAPIClientAdapter(),
	}
	matched, clean, silent := &types.Result{Matched: true}, &types.Result{Clean: true}, &types.Result{}
	for name, tt := range map[string]struct {
		run  reporting.ScanRun
		want bool
	}{
		"clean":              {reporting.ScanRun{Results: []*types.Result{silent, clean}}, true},
		"neither":            {reporting.ScanRun{Results: []*types.Result{silent}}, false},
		"clean, partial":     {reporting.ScanRun{Results: []*types.Result{clean}, Partial: true}, false},
		"matched, cancelled": {reporting.ScanRun{Results: []*types.Result{matched, nil}, Cancelled: true}, true},
	} {
		if got := shouldSubmitToAPI(agent, tt.run, ""); got != tt.want {
			t.Errorf("%s: submit = %v, want %v", name, got, tt.want)
		}
	}
}

func TestScanLeavesOutLegacyWhenTemplatesMayBeMissing(t *testing.T) {
	tests := []struct {
		name   string
		args   string
		change func(t *testing.T, setup *scanSetup)
	}{
		{"broken custom template", "--all", func(t *testing.T, setup *scanSetup) {
			writeFile(t, filepath.Join(templateagent.GetCustomTemplatesPath(), "broken.yaml"), "id: [")
		}},
		{"template that did not arrive", "--all", func(t *testing.T, setup *scanSetup) {
			setup.syncManifest(t, 2, map[string]string{"SSH-001": setup.checksum("SSH-001"), "SSH-002": setup.checksum("SSH-002")})
		}},
		{"incomplete manifest", "--all", func(t *testing.T, setup *scanSetup) {
			setup.syncManifest(t, 2, map[string]string{"SSH-001": setup.checksum("SSH-001")})
		}},
		{"server has other content", "--all", func(t *testing.T, setup *scanSetup) {
			setup.syncManifest(t, 1, map[string]string{"SSH-001": setup.checksum("SSH-002")})
		}},
		{"manifest without checksum", "--all", func(t *testing.T, setup *scanSetup) {
			setup.syncManifest(t, 1, map[string]string{"SSH-001": ""})
		}},
		{"template changed on disk", "--all", func(t *testing.T, setup *scanSetup) {
			path := filepath.Join(templateagent.GetStandardTemplatesPath(), "SSH-001.yaml")
			writeFile(t, path, setup.template("SSH-001")+"# edited\n")
		}},
		{"other template folder", "--all", func(t *testing.T, setup *scanSetup) {
			dir := t.TempDir()
			t.Setenv("SIRIUS_TEMPLATE_DIR", dir)
			if err := os.Mkdir(filepath.Join(dir, "server"), 0700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "server", "SSH-001.yaml"), setup.template("SSH-001"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setup := newScanSetup(t)
			tt.change(t, setup)
			coverage, _ := setup.scan(t, tt.args)
			if coverage["legacy"] != nil || len(coverage["clean_checks"].([]any)) != 1 {
				t.Errorf("want one clean check and no legacy, got %v", coverage)
			}
		})
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
