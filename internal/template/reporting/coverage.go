package reporting

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/SiriusScan/app-agent/internal/modules"
	"github.com/SiriusScan/app-agent/internal/template/types"
)

const (
	coverageVersion = 1
	maxEntries      = 5000
	maxNameLength   = 200
	maxClockDrift   = 5 * time.Second

	// CoverageIgnored is the API's answer when it did not use the coverage.
	CoverageIgnored = "ignored"
)

// Coverage is the "coverage" object of a host report: it says which checks came
// back clean. The rules are in go-api/docs/finding-resolution.md. Everything in
// it is a positive claim from a result that was seen, and doubt leaves it out.
type Coverage struct {
	Version     int          `json:"version"`
	StartedAt   time.Time    `json:"started_at"`
	CompletedAt time.Time    `json:"completed_at"`
	SentAt      time.Time    `json:"sent_at"`
	CleanChecks []CleanCheck `json:"clean_checks"`
	Legacy      *Legacy      `json:"legacy,omitempty"`

	// ScanID names the coordinated scan. The API uses the coverage only if that
	// scan was not cancelled and did not fail, which the agent cannot know.
	ScanID string `json:"scan_id,omitempty"`
}

// Check names a check. It is also the "check" in a finding's metadata.
type Check struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
	Context  string `json:"context"`
}

// CleanCheck is a check that saw the safe state. Agent templates always speak
// about the host itself, which is port 0 without a protocol.
type CleanCheck struct {
	Check
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
}

// Legacy lists the findings that may be resolved although they were stored
// before findings named their check.
type Legacy struct {
	AgentID  string   `json:"agent_id"`
	Findings []string `json:"findings"`
}

// CoverageAnswer is what the API did with the coverage.
type CoverageAnswer struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// ScanRun is one finished template scan.
type ScanRun struct {
	Templates   []*types.Template
	Results     []*types.Result // in the order of Templates, nil if a result was lost
	StartedAt   time.Time       // before the first template, straight from time.Now
	CompletedAt time.Time       // after the last one
	ScanID      string          // the coordinated scan this run belongs to, if any
	Cancelled   bool
	Partial     bool // only selected templates were asked for

	// EveryTemplate means Templates is known to hold every template that the
	// agent and the server have, with the server's content, and that all their
	// files loaded. Only findings from before the contract depend on it.
	EveryTemplate bool
}

// MayCover reports whether the run may say what is clean at all.
func (r ScanRun) MayCover() bool {
	return !r.Partial && !r.Cancelled && len(r.Templates) > 0 && len(r.Results) == len(r.Templates)
}

// Clean reports whether template i finished without any error and saw the safe
// state. What became of the other templates does not matter.
func (r ScanRun) Clean(i int) bool {
	result := r.Results[i]
	return r.answered(i) && result.Clean && !result.Matched
}

// answered reports whether template i ran to its end without any error.
func (r ScanRun) answered(i int) bool {
	result := r.Results[i]
	return result != nil && r.Templates[i] != nil && result.TemplateID == r.Templates[i].ID && len(result.Errors) == 0 &&
		!slices.ContainsFunc(result.Steps, func(step types.StepResult) bool { return step.Error != "" || step.Incomplete })
}

// HasClean reports whether the run may say of at least one template that it is clean.
func (r ScanRun) HasClean() bool {
	if !r.MayCover() {
		return false
	}
	for i := range r.Results {
		if r.Clean(i) {
			return true
		}
	}
	return false
}

// BuildCoverage returns the coverage of a run, or nil if the run says nothing about what
// is clean.
func BuildCoverage(run ScanRun, hostID, checkContext string) *Coverage {
	if !run.MayCover() || !validName(checkContext) {
		return nil
	}

	coverage := &Coverage{
		Version: coverageVersion,
		// Not UTC yet: that drops the monotonic reading, which ForSend needs.
		StartedAt:   run.StartedAt,
		CompletedAt: run.CompletedAt,
		CleanChecks: []CleanCheck{},
		ScanID:      run.ScanID,
	}
	for i, result := range run.Results {
		if !run.Clean(i) || len(coverage.CleanChecks) == maxEntries {
			continue
		}
		if check, ok := checkOf(result, checkContext); ok {
			coverage.CleanChecks = append(coverage.CleanChecks, CleanCheck{Check: check})
		}
	}
	if findings := legacyFindings(run); len(findings) > 0 && validName(hostID) {
		coverage.Legacy = &Legacy{AgentID: hostID, Findings: findings}
	}
	return coverage
}

// checkOf names the check behind a result. It returns false if the result cannot
// be named by the rules, because one bad name makes a whole coverage unusable.
func checkOf(result *types.Result, checkContext string) (Check, bool) {
	check := Check{ID: "template:" + result.TemplateID, Revision: result.Revision, Context: checkContext}
	return check, result.TemplateID != "" && validName(check.ID) && check.Revision != "" && validName(checkContext)
}

// ForSend returns the coverage for a request that is sent now, or nil if the
// clock was changed since the run started.
func (c *Coverage) ForSend(now time.Time) *Coverage {
	wall := now.Round(0).Sub(c.StartedAt.Round(0)) // Round(0) drops the monotonic reading
	if (wall - now.Sub(c.StartedAt)).Abs() > maxClockDrift {
		return nil
	}
	sent := *c
	sent.StartedAt = c.StartedAt.UTC()
	sent.CompletedAt = c.CompletedAt.UTC()
	sent.SentAt = now.UTC()
	return &sent
}

// legacyFindings returns the finding IDs for which every template that can
// report them is clean, found it, or has no step for this system. One template
// that is missing or failed is enough to leave its finding out.
func legacyFindings(run ScanRun) []string {
	if !run.EveryTemplate || os.Getenv(scanRootEnv) != "" {
		return nil
	}

	clean := make(map[string]bool)
	unknown := make(map[string]bool)
	for i, result := range run.Results {
		template := run.Templates[i]
		if template == nil {
			return nil // it could report any finding
		}
		id := template.FindingID()
		if run.Clean(i) {
			clean[id] = true
		}
		definite := run.Clean(i) || run.answered(i) && (result.Matched || len(result.Steps) == 0)
		if !definite || !readsOnlyFixedFiles(template) {
			unknown[id] = true
		}
	}

	var findings []string
	for id := range clean {
		if !unknown[id] && validName(id) {
			findings = append(findings, id)
		}
	}
	slices.Sort(findings)
	return findings[:min(len(findings), maxEntries)]
}

// readsOnlyFixedFiles reports whether a template looks at the same files for
// every user and folder. An old finding does not say who looked.
func readsOnlyFixedFiles(template *types.Template) bool {
	for _, step := range template.Detection.Steps {
		if step.Type != "file_content" || !filepath.IsAbs(modules.StepConfig(step.Config).GetString("path")) {
			return false
		}
	}
	return true
}

func validName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= maxNameLength && strings.TrimSpace(name) == name &&
		!strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) })
}
