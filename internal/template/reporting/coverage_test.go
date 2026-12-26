package reporting

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/SiriusScan/app-agent/internal/template/types"
)

const testRevision = "sha256:50d858e0985ecc7f60418aaf0cc5ab587f42c2570a884095a9e8ccacd0f6545c"

func fileTemplate(id string) *types.Template {
	return stepTemplate(id, "file_content", map[string]any{"path": filepath.Join(os.TempDir(), "sshd_config")})
}

func stepTemplate(id, stepType string, config map[string]any) *types.Template {
	return &types.Template{ID: id, Info: types.TemplateInfo{VulnerabilityID: "CWE-1"}, Detection: types.DetectionConfig{Steps: []types.DetectionStep{{Type: stepType, Config: config}}}}
}

func resultOf(id, findingID string) *types.Result {
	return &types.Result{TemplateID: id, VulnerabilityID: findingID, Revision: testRevision, Steps: []types.StepResult{{}}}
}

func cleanResult(id, findingID string) *types.Result {
	result := resultOf(id, findingID)
	result.Clean = true
	return result
}

// templatesOf returns the templates behind results. They may not be legacy.
func templatesOf(results []*types.Result) []*types.Template {
	var templates []*types.Template
	for _, result := range results {
		templates = append(templates, stepTemplate(result.TemplateID, "version_cmd", nil))
	}
	return templates
}

func TestCoverageListsOnlyCleanChecks(t *testing.T) {
	matched := resultOf("MATCHED", "CWE-1")
	matched.Matched = true
	noRevision := cleanResult("NO-REVISION", "CWE-1")
	noRevision.Revision = ""
	started := time.Now()
	run := ScanRun{
		Results: []*types.Result{
			cleanResult("SSH-001", "CWE-250"), matched, resultOf("SILENT", "CWE-1"), noRevision,
			cleanResult("", "CWE-1"), cleanResult("bad\nname", "CWE-1"), cleanResult("x ", "CWE-1"),
			cleanResult(strings.Repeat("x", 192), "CWE-1"), // 201 characters with "template:"
		},
		StartedAt:     started,
		CompletedAt:   started.Add(time.Second),
		EveryTemplate: true,
	}
	run.Templates = templatesOf(run.Results)

	got := BuildCoverage(run, "web-01", "agent:web-01")
	want := []CleanCheck{{Check: Check{ID: "template:SSH-001", Revision: testRevision, Context: "agent:web-01"}}}
	if !reflect.DeepEqual(got.CleanChecks, want) {
		t.Errorf("clean checks = %+v, want %+v", got.CleanChecks, want)
	}
	if !got.StartedAt.Equal(started) || !got.CompletedAt.Equal(started.Add(time.Second)) {
		t.Errorf("unexpected coverage: %+v", got)
	}

	run.Results = []*types.Result{matched}
	run.Templates = templatesOf(run.Results)
	if data, _ := json.Marshal(BuildCoverage(run, "web-01", "agent:web-01")); !strings.Contains(string(data), `"clean_checks":[]`) {
		t.Errorf("clean_checks must be an empty list: %s", data)
	}
	if BuildCoverage(run, "", "") != nil {
		t.Error("a run without a context must have no coverage")
	}
}

func TestRunThatMayNotCoverAnything(t *testing.T) {
	for name, change := range map[string]func(run *ScanRun){
		"partial":      func(run *ScanRun) { run.Partial = true },
		"cancelled":    func(run *ScanRun) { run.Cancelled = true },
		"no result":    func(run *ScanRun) { run.Results = run.Results[:1] },
		"no templates": func(run *ScanRun) { run.Templates, run.Results = nil, nil },
	} {
		t.Run(name, func(t *testing.T) {
			run := twoTemplates()
			change(&run)
			if got := BuildCoverage(run, "web-01", "agent:web-01"); got != nil || run.HasClean() {
				t.Errorf("coverage = %+v, want none", got)
			}
		})
	}
}

// twoTemplates is a run in which SSH-001 and SSH-002, which report the same
// finding, are both clean.
func twoTemplates() ScanRun {
	started := time.Now()
	return ScanRun{
		Templates: []*types.Template{fileTemplate("SSH-001"), fileTemplate("SSH-002")},
		Results:   []*types.Result{cleanResult("SSH-001", "CWE-1"), cleanResult("SSH-002", "CWE-1")},
		StartedAt: started, CompletedAt: started, EveryTemplate: true, ScanID: "scan-1",
	}
}

// A template that failed is never clean, even if its result says so. It does not
// stop the others, but their shared older finding stays.
func TestFailedTemplateIsNotClean(t *testing.T) {
	for name, change := range map[string]func(run *ScanRun){
		"lost result":     func(run *ScanRun) { run.Results[1] = nil },
		"other result":    func(run *ScanRun) { run.Results[1] = cleanResult("OTHER", "CWE-1") },
		"template error":  func(run *ScanRun) { run.Results[1].Errors = []string{"step 0: file not found"} },
		"step error":      func(run *ScanRun) { run.Results[1].Steps[0].Error = "file not found" },
		"step incomplete": func(run *ScanRun) { run.Results[1].Steps[0].Incomplete = true },
		"also matched":    func(run *ScanRun) { run.Results[1].Matched, run.Results[1].Errors = true, []string{"timeout"} },
		"lost template":   func(run *ScanRun) { run.Templates[1] = nil },
	} {
		t.Run(name, func(t *testing.T) {
			run := twoTemplates()
			if got := BuildCoverage(run, "web-01", "agent:web-01"); len(got.CleanChecks) != 2 || got.Legacy == nil || got.ScanID != "scan-1" {
				t.Fatalf("coverage = %+v, want two clean checks", got)
			}
			change(&run)
			got := BuildCoverage(run, "web-01", "agent:web-01")
			if got == nil || len(got.CleanChecks) != 1 || got.CleanChecks[0].ID != "template:SSH-001" {
				t.Fatalf("coverage = %+v, want only SSH-001", got)
			}
			if got.Legacy != nil {
				t.Errorf("legacy = %+v, want none", got.Legacy)
			}
		})
	}
}

func TestLegacyFindings(t *testing.T) {
	matched := resultOf("B", "CWE-1")
	matched.Matched = true
	notHere := resultOf("B", "CWE-1")
	notHere.Steps = nil
	notHereA := resultOf("A", "CWE-1")
	notHereA.Steps = nil

	tests := []struct {
		name   string
		change func(run *ScanRun)
		want   bool
	}{
		{"both clean", func(*ScanRun) {}, true},
		{"other one found it", func(run *ScanRun) { run.Results[1] = matched }, true},
		{"other one has no step here", func(run *ScanRun) { run.Results[1] = notHere }, true},
		{"other one is not clean", func(run *ScanRun) { run.Results[1] = resultOf("B", "CWE-1") }, false},
		{"other finding is not clean", func(run *ScanRun) {
			run.Results[1] = resultOf("B", "CWE-2")
			run.Templates[1].Info.VulnerabilityID = "CWE-2"
		}, true},
		{"nothing is clean", func(run *ScanRun) { run.Results = []*types.Result{notHereA, notHere} }, false},
		{"templates may be missing", func(run *ScanRun) { run.EveryTemplate = false }, false},
		{"version_cmd", func(run *ScanRun) { run.Templates[1] = stepTemplate("B", "version_cmd", nil) }, false},
		{"relative path", func(run *ScanRun) {
			run.Templates[1] = stepTemplate("B", "file_content", map[string]any{"path": "$HOME/.docker/config.json"})
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := ScanRun{
				Templates:     []*types.Template{fileTemplate("A"), fileTemplate("B")},
				Results:       []*types.Result{cleanResult("A", "CWE-1"), cleanResult("B", "CWE-1")},
				EveryTemplate: true,
			}
			tt.change(&run)
			legacy := BuildCoverage(run, "web-01", "agent:web-01").Legacy
			if !tt.want {
				if legacy != nil {
					t.Errorf("legacy = %+v, want none", legacy)
				}
				return
			}
			if want := (&Legacy{AgentID: "web-01", Findings: []string{"CWE-1"}}); !reflect.DeepEqual(legacy, want) {
				t.Errorf("legacy = %+v, want %+v", legacy, want)
			}
		})
	}

	t.Run("scan root set", func(t *testing.T) {
		t.Setenv(scanRootEnv, t.TempDir())
		run := ScanRun{Templates: []*types.Template{fileTemplate("A")}, Results: []*types.Result{cleanResult("A", "CWE-1")}, EveryTemplate: true}
		if legacy := BuildCoverage(run, "web-01", "agent:web-01").Legacy; legacy != nil {
			t.Errorf("legacy = %+v, want none", legacy)
		}
	})
}

func TestForSend(t *testing.T) {
	// Built as in a scan, so that a lost monotonic reading shows here.
	started := time.Now()
	results := []*types.Result{cleanResult("SSH-001", "CWE-250")}
	cov := BuildCoverage(ScanRun{
		Templates: templatesOf(results), Results: results, EveryTemplate: true, StartedAt: started, CompletedAt: started,
	}, "web-01", "agent:web-01")
	if cov == nil {
		t.Fatal("no coverage")
	}
	now := time.Now().Add(20 * time.Second)

	sent := cov.ForSend(now)
	if sent == nil || !sent.SentAt.Equal(now) || !cov.SentAt.IsZero() {
		t.Fatalf("sent = %+v, original = %+v", sent, cov)
	}
	for _, tt := range []struct {
		shift time.Duration
		used  bool
	}{{4 * time.Second, true}, {6 * time.Second, false}, {-4 * time.Second, true}, {-6 * time.Second, false}} {
		if got := cov.ForSend(shiftWallClock(now, tt.shift)) != nil; got != tt.used {
			t.Errorf("clock moved by %v: used = %v, want %v", tt.shift, got, tt.used)
		}
	}
}

// shiftWallClock returns t as time.Now would after somebody set the clock. The
// time package has no way to change only one of its two readings.
func shiftWallClock(t time.Time, shift time.Duration) time.Time {
	t = t.Add(shift)
	(*[2]int64)(unsafe.Pointer(&t))[1] -= int64(shift) // the monotonic reading
	return t
}

func TestContext(t *testing.T) {
	t.Setenv("HOME", "/home/private-name")
	t.Setenv(scanRootEnv, "")
	base := CheckContext("web-01")
	if !regexp.MustCompile(`^agent:web-01;uid:[^;]+;env:[0-9a-f]{16}$`).MatchString(base) {
		t.Fatalf("context = %q", base)
	}
	if strings.Contains(base, "private-name") {
		t.Error("the context shows the home folder")
	}
	if CheckContext("web-01") != base {
		t.Error("the context is not stable")
	}
	if CheckContext("web-02") == base || CheckContext("") != "" {
		t.Error("the context must name the host")
	}

	t.Setenv(scanRootEnv, "/srv")
	if CheckContext("web-01") == base {
		t.Error("the scan root does not change the context")
	}
	t.Setenv(scanRootEnv, "")
	t.Setenv("HOME", "/home/other")
	if CheckContext("web-01") == base {
		t.Error("HOME does not change the context")
	}
}

func TestReadMachineID(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "machine-id")
	if err := os.WriteFile(file, []byte("0123abcd\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, path, want string
		fails            bool
	}{
		{"present", file, "0123abcd", false},
		{"no file", filepath.Join(dir, "missing"), "", false},
		{"cannot be read", dir, "", true}, // a folder fails for root too
	} {
		got, err := readMachineID(tt.path)
		if got != tt.want || (err != nil) != tt.fails {
			t.Errorf("%s: got %q and %v", tt.name, got, err)
		}
	}
}

// testdata/coverage-valid.json is the fixture of the contract in go-api.
func TestCoverageHasTheContractShape(t *testing.T) {
	fixture, err := os.ReadFile("testdata/coverage-valid.json")
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(strings.NewReader(string(fixture)))
	decoder.DisallowUnknownFields()
	var cov Coverage
	if err := decoder.Decode(&cov); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(cov)
	if err != nil {
		t.Fatal(err)
	}

	var got, want map[string]any
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fixture, &want); err != nil {
		t.Fatal(err)
	}
	want["completed_at"] = "2026-12-24T10:00:12.25Z" // Go drops the last zero
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}
