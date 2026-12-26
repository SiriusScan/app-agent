//go:build faults

package faulttest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The parts of currentScan that the scenarios look at. Written the way the UI server does it.
type scanState struct {
	ID              string              `json:"id"`
	Status          string              `json:"status"`
	Targets         []string            `json:"targets"`
	Hosts           []any               `json:"hosts"`
	HostsCompleted  int                 `json:"hosts_completed"`
	Vulnerabilities []scanFinding       `json:"vulnerabilities"`
	StartTime       string              `json:"start_time"`
	EndTime         string              `json:"end_time,omitempty"`
	SubScans        map[string]*subScan `json:"sub_scans"`
}

type scanFinding struct {
	ID      string `json:"id"`
	AgentID string `json:"agent_id"`
}

type subScan struct {
	Type     string         `json:"type"`
	Enabled  bool           `json:"enabled"`
	Status   string         `json:"status"`
	Progress map[string]any `json:"progress"`
	Metadata scanMetadata   `json:"metadata"`
}

type scanMetadata struct {
	Mode       string     `json:"mode"`
	Dispatched []string   `json:"dispatched_agents"`
	Statuses   []agentRow `json:"agent_statuses"`
}

type agentRow struct {
	AgentID         string `json:"agent_id"`
	Status          string `json:"status"`
	StartedAt       string `json:"started_at,omitempty"`
	CompletedAt     string `json:"completed_at,omitempty"`
	HostsFound      int    `json:"hosts_found"`
	Vulnerabilities int    `json:"vulnerabilities_found"`
	Error           string `json:"error,omitempty"`
}

func terminal(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

func (s *scanState) row(agentID string) agentRow {
	if sub := s.SubScans["agent"]; sub != nil {
		for _, row := range sub.Metadata.Statuses {
			if row.AgentID == agentID {
				return row
			}
		}
	}
	return agentRow{}
}

func (s *scanState) hasFinding(agentID string) bool {
	for _, finding := range s.Vulnerabilities {
		if finding.AgentID == agentID && finding.ID == templateID {
			return true
		}
	}
	return false
}

func (s *scanState) String() string {
	parts := []string{"scan " + s.Status}
	if sub := s.SubScans["agent"]; sub != nil {
		parts = append(parts, "agent part "+sub.Status)
		for _, row := range sub.Metadata.Statuses {
			text := row.AgentID + " " + row.Status
			if row.Error != "" {
				text += fmt.Sprintf(" (%s)", row.Error)
			}
			parts = append(parts, text)
		}
	}
	return strings.Join(append(parts, fmt.Sprintf("%d findings", len(s.Vulnerabilities))), ", ")
}

func (l *lab) scan() (*scanState, map[string]any, string) {
	l.t.Helper()
	raw, exists := l.get("currentScan")
	if !exists {
		return &scanState{}, nil, ""
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		l.t.Fatalf("decode currentScan: %v", err)
	}
	state, fields := &scanState{}, map[string]any{}
	if err := json.Unmarshal(decoded, state); err != nil {
		l.t.Fatalf("read currentScan: %v", err)
	}
	if err := json.Unmarshal(decoded, &fields); err != nil {
		l.t.Fatalf("read currentScan: %v", err)
	}
	return state, fields, raw
}

// updateScan changes currentScan with compare-and-set. It keeps fields this test does not know.
func (l *lab) updateScan(change func(*scanState, map[string]any) bool) {
	l.t.Helper()
	const swap = `if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end redis.call('SET', KEYS[1], ARGV[2], 'KEEPTTL') return 1`
	for attempt := 0; attempt < 20; attempt++ {
		state, fields, raw := l.scan()
		if !change(state, fields) {
			return
		}
		data, err := json.Marshal(fields)
		if err != nil {
			l.t.Fatal(err)
		}
		ctx, cancel := l.ctx()
		swapped, err := l.kv.Do(ctx, l.kv.B().Eval().Script(swap).Numkeys(1).Key("currentScan").
			Arg(raw, base64.StdEncoding.EncodeToString(data)).Build()).ToInt64()
		cancel()
		if err != nil {
			l.t.Fatalf("update currentScan: %v", err)
		}
		if swapped == 1 {
			return
		}
	}
	l.t.Fatal("currentScan changed too often")
}

// startScan records the complete roster first and then sends the commands, like the UI server.
func (l *lab) startScan(agents ...*agent) string {
	l.t.Helper()
	id := "fault-" + randomID()
	now := time.Now().UTC().Format(time.RFC3339)
	state := scanState{ID: id, Status: "running", Hosts: []any{}, Vulnerabilities: []scanFinding{}, StartTime: now}
	sub := &subScan{Type: "agent", Enabled: true, Status: "running",
		Progress: map[string]any{"completed": 0, "total": len(agents), "label": "agents"},
		Metadata: scanMetadata{Mode: "comprehensive"}}
	projection := map[string]any{"scanId": id, "status": "running", "totalAgents": len(agents), "completedAgents": 0, "failedAgents": 0, "dispatchedAt": now}
	var rows []map[string]any
	for _, a := range agents {
		state.Targets = append(state.Targets, a.id)
		sub.Metadata.Dispatched = append(sub.Metadata.Dispatched, a.id)
		sub.Metadata.Statuses = append(sub.Metadata.Statuses, agentRow{AgentID: a.id, Status: "pending", StartedAt: now})
		rows = append(rows, map[string]any{"agentId": a.id, "status": "pending", "hostsFound": 0, "vulnerabilitiesFound": 0})
	}
	projection["agentStatuses"] = rows
	state.SubScans = map[string]*subScan{"agent": sub}
	encoded, _ := json.Marshal(state)
	l.set("currentScan", base64.StdEncoding.EncodeToString(encoded))
	encoded, _ = json.Marshal(projection)
	l.set("agent_scan:"+id, string(encoded))

	for _, a := range agents {
		answer, _, err := l.request(a.id, fmt.Sprintf("internal:template-scan --template-id=%s --scan-id=%s --workers=1 --timeout=300", templateID, id))
		if err != nil {
			l.fatalf("start scan on agent %s: %v", a.id, err)
		}
		if !answer.Success {
			l.fatalf("start scan on agent %s: refused: %s", a.id, answer.Error)
		}
		l.updateScan(func(_ *scanState, fields map[string]any) bool {
			changed := false
			agentPart := fields["sub_scans"].(map[string]any)["agent"].(map[string]any)
			for _, item := range agentPart["metadata"].(map[string]any)["agent_statuses"].([]any) {
				if row := item.(map[string]any); row["agent_id"] == a.id && row["status"] == "pending" {
					row["status"], changed = "running", true
				}
			}
			return changed
		})
	}
	l.event("scan %s sent to %d agents", id, len(agents))
	return id
}

// waitScan waits until the scan with this ID satisfies the check and returns it.
func (l *lab) waitScan(id, what string, limit time.Duration, check func(*scanState) bool) *scanState {
	l.t.Helper()
	begin := time.Now()
	var state *scanState
	if !eventually(limit, func() bool {
		state, _, _ = l.scan()
		return state.ID == id && check(state)
	}) {
		l.fatalf("no %s within %s: %s", what, limit, state)
	}
	l.event("%s after %.1f s: %s", what, time.Since(begin).Seconds(), state)
	return state
}

func settled(s *scanState) bool {
	if !terminal(s.Status) || s.SubScans["agent"] == nil || !terminal(s.SubScans["agent"].Status) {
		return false
	}
	for _, row := range s.SubScans["agent"].Metadata.Statuses {
		if !terminal(row.Status) {
			return false
		}
	}
	return true
}

// expect checks a finished scan. Each agent is given with the status its row must have;
// a completed row must also have its finding.
func (l *lab) expect(s *scanState, scanStatus string, rows map[*agent]string) {
	l.t.Helper()
	if s.Status != scanStatus {
		l.errorf("the scan is %s, want %s", s.Status, scanStatus)
	}
	for a, want := range rows {
		row := s.row(a.id)
		if row.Status != want {
			l.errorf("agent %s is %s, want %s", a.id, row.Status, want)
		}
		if want == "completed" && !s.hasFinding(a.id) {
			l.errorf("the finding of agent %s is lost", a.id)
		}
		if want == "failed" && row.Error == "" {
			l.errorf("agent %s failed without a reason", a.id)
		}
	}
	// The older per-scan record must agree.
	if !eventually(10*time.Second, func() bool {
		raw, _ := l.get("agent_scan:" + s.ID)
		var record struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal([]byte(raw), &record)
		return terminal(record.Status)
	}) {
		l.errorf("agent_scan:%s never reached a final state", s.ID)
	}
}

// twoAgentScan starts a scan on two agents: one has finished with a finding, the other still works.
func (l *lab) twoAgentScan(busy, done *agent) string {
	l.t.Helper()
	busy.hold()
	done.write("release", "")
	id := l.startScan(busy, done)
	l.waitScan(id, "first result", 30*time.Second, func(s *scanState) bool {
		return s.row(done.id).Status == "completed" && s.hasFinding(done.id) && busy.working()
	})
	return id
}

// checkNewScan proves that a new scan can start and complete.
func (l *lab) checkNewScan(agents ...*agent) {
	l.t.Helper()
	rows := map[*agent]string{}
	for _, a := range agents {
		a.write("release", "")
		rows[a] = "completed"
	}
	id := l.startScan(agents...)
	l.expect(l.waitScan(id, "end of the new scan", 60*time.Second, settled), "completed", rows)
}
