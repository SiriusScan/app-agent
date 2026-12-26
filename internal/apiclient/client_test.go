package apiclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
	"unsafe"

	"github.com/SiriusScan/app-agent/internal/template/reporting"
	"github.com/SiriusScan/go-api/sirius"
)

// report sends one report and returns the body the API got and the answer.
func report(t *testing.T, cov *reporting.Coverage, response string) (map[string]any, reporting.CoverageAnswer) {
	t.Helper()
	t.Setenv("SIRIUS_API_KEY", "test-key")
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/host/with-source" || r.Header.Get("X-API-Key") != "test-key" {
			t.Errorf("unexpected request %s", r.URL)
		}
		body, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()

	answer, err := UpdateHostRecordWithEnhancedData(context.Background(), server.URL, sirius.Host{HID: "web-01"}, nil, nil, nil, cov)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	return got, answer
}

func TestCoverageRequest(t *testing.T) {
	started := time.Now().UTC()
	cov := &reporting.Coverage{
		Version:     1,
		StartedAt:   started,
		CompletedAt: started,
		CleanChecks: []reporting.CleanCheck{{Check: reporting.Check{ID: "template:SSH-001", Revision: "sha256:1", Context: "agent:web-01"}}},
		Legacy:      &reporting.Legacy{AgentID: "web-01", Findings: []string{"CWE-250"}},
	}
	body, answer := report(t, cov, `{"message":"ok","coverage":{"status":"ignored","reason":"invalid"}}`)

	got := body["coverage"].(map[string]any)
	sentAt, err := time.Parse(time.RFC3339, got["sent_at"].(string))
	if err != nil || sentAt.Before(started) || sentAt.After(time.Now()) {
		t.Errorf("sent_at = %v (%v)", got["sent_at"], err)
	}
	want := map[string]any{
		"version":      1.0,
		"started_at":   started.Format(time.RFC3339Nano),
		"completed_at": started.Format(time.RFC3339Nano),
		"sent_at":      got["sent_at"],
		"clean_checks": []any{map[string]any{
			"id": "template:SSH-001", "revision": "sha256:1", "context": "agent:web-01", "port": 0.0, "protocol": "",
		}},
		"legacy": map[string]any{"agent_id": "web-01", "findings": []any{"CWE-250"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("coverage = %v\nwant       %v", got, want)
	}
	if answer != (reporting.CoverageAnswer{Status: "ignored", Reason: "invalid"}) {
		t.Errorf("answer = %+v", answer)
	}
}

func TestReportWithoutCoverage(t *testing.T) {
	// Move only the monotonic reading (the second word), as after a clock change.
	moved := &reporting.Coverage{Version: 1, StartedAt: time.Now()}
	(*[2]int64)(unsafe.Pointer(&moved.StartedAt))[1] -= int64(time.Minute)

	for _, tt := range []struct {
		name     string
		cov      *reporting.Coverage
		response string
		answer   reporting.CoverageAnswer
	}{
		{"none given", nil, `{"coverage":{"status":"absent"}}`, reporting.CoverageAnswer{Status: "absent"}},
		{"older API", nil, "", reporting.CoverageAnswer{}},
		{"clock changed", moved, `{"coverage":{"status":"absent"}}`, reporting.CoverageAnswer{Status: "ignored", Reason: "clock"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body, answer := report(t, tt.cov, tt.response)
			if _, exists := body["coverage"]; exists || body["host"] == nil || body["source"] == nil {
				t.Errorf("unexpected body %v", body)
			}
			if answer != tt.answer {
				t.Errorf("answer = %+v, want %+v", answer, tt.answer)
			}
		})
	}
}
