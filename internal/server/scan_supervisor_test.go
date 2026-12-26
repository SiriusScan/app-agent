package server

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	pb "github.com/SiriusScan/app-agent/proto/hello"
	goapistore "github.com/SiriusScan/go-api/sirius/store"
	"go.uber.org/zap"
)

func (f *fakeScanStateStore) value(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.values[key]
}

// editScan sets the scan status and, when given, the agent sub-scan status.
func (f *fakeScanStateStore) editScan(t *testing.T, scanStatus, agentStatus string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	scan := decodeTestScan(t, f.values["currentScan"])
	scan.Status = scanStatus
	if agentStatus != "" {
		agent := scan.SubScans["agent"]
		agent.Status = agentStatus
		scan.SubScans["agent"] = agent
	}
	f.values["currentScan"] = encodeTestScan(t, scan)
}

type supervisorFixture struct {
	*scanSupervisor
	t     *testing.T
	state *fakeScanStateStore
	clock time.Time
}

func newSupervisorFixture(t *testing.T, network string, agents ...string) *supervisorFixture {
	t.Helper()
	f := &supervisorFixture{t: t, clock: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
		state: &fakeScanStateStore{values: map[string]string{"currentScan": testScan(t, network, agents...)}}}
	f.restartServer()
	return f
}

// restartServer replaces everything that lives in the server process.
func (f *supervisorFixture) restartServer() {
	srv := &Server{logger: zap.NewNop(), agents: map[string]*agentConn{}, scanState: f.state}
	f.scanSupervisor = &scanSupervisor{server: srv, kv: f.state, now: func() time.Time { return f.clock },
		grace: 90 * time.Second, maxDuration: 6 * time.Hour}
}

func (f *supervisorFixture) connect(agentID string, scans ...string) *scriptedStream {
	stream := &scriptedStream{ctx: f.t.Context(), frames: make(chan *pb.ServerMessage, 8)}
	conn := newAgentConn(stream)
	conn.noteHeartbeat(&pb.HeartbeatMessage{ActiveScanIds: scans})
	f.server.registerAgent(agentID, conn)
	return stream
}

func (f *supervisorFixture) disconnect(agentID string) {
	f.server.unregisterAgent(agentID, f.server.agentConnection(agentID))
}

// advance checks every five seconds for d, as the running server does.
func (f *supervisorFixture) advance(d time.Duration) {
	f.t.Helper()
	for end := f.clock.Add(d); f.clock.Before(end); {
		f.clock = f.clock.Add(scanSupervisorInterval)
		f.check(f.t.Context())
	}
}

func (f *supervisorFixture) scan() (goapistore.ScanResult, map[string]AgentStatusEntry) {
	f.t.Helper()
	scan := decodeTestScan(f.t, f.state.value("currentScan"))
	meta, err := decodeAgentMetadata(scan.SubScans["agent"].Metadata)
	if err != nil {
		f.t.Fatal(err)
	}
	rows := make(map[string]AgentStatusEntry)
	for _, row := range meta.AgentStatuses {
		rows[row.AgentID] = row
	}
	return scan, rows
}

func (f *supervisorFixture) edit(change func(*goapistore.ScanResult, *AgentSubScanMetadata)) {
	f.t.Helper()
	scan := decodeTestScan(f.t, f.state.value("currentScan"))
	agent := scan.SubScans["agent"]
	meta, err := decodeAgentMetadata(agent.Metadata)
	if err != nil {
		f.t.Fatal(err)
	}
	change(&scan, &meta)
	agent = scan.SubScans["agent"]
	agent.Metadata, _ = json.Marshal(meta)
	scan.SubScans["agent"] = agent
	f.state.mu.Lock()
	defer f.state.mu.Unlock()
	f.state.values["currentScan"] = encodeTestScan(f.t, scan)
}

func (f *supervisorFixture) expectRunning() {
	f.t.Helper()
	if scan, rows := f.scan(); scan.Status != "running" || scan.SubScans["agent"].Status != "running" {
		f.t.Fatalf("scan ended early: %s, %+v", scan.Status, rows)
	}
}

func expectCancel(t *testing.T, stream *scriptedStream, scanID string) {
	t.Helper()
	msg := awaitTestValue(t, stream.frames)
	if msg.Type != pb.MessageType_CANCEL_SCAN || msg.GetCancelScan().GetScanId() != scanID || msg.GetCancelScan().GetReason() == "" {
		t.Fatalf("got %v, want CANCEL_SCAN for %s", msg, scanID)
	}
}

func TestSupervisorFailsAgentThatStaysAway(t *testing.T) {
	f := newSupervisorFixture(t, "completed", "web-01", "192.0.2.2")
	f.edit(func(_ *goapistore.ScanResult, meta *AgentSubScanMetadata) {
		meta.AgentStatuses = []AgentStatusEntry{{AgentID: "web-01", Status: "running"}}
	})
	f.connect("web-01", "scan-a")
	f.connect("192.0.2.2", "scan-a")
	f.advance(10 * time.Minute)
	f.expectRunning()
	testMerge(t, f.state, "192.0.2.2", 0)

	f.disconnect("web-01")
	f.advance(90 * time.Second)
	f.expectRunning()
	f.advance(5 * time.Second)
	scan, rows := f.scan()
	want := "Agent web-01 disconnected during the scan and did not come back within 90 seconds."
	if rows["web-01"].Status != "failed" || rows["web-01"].Error != want || rows["web-01"].CompletedAt == "" {
		t.Fatalf("row %+v", rows["web-01"])
	}
	if scan.Status != "failed" || scan.EndTime == "" || scan.SubScans["agent"].Status != "failed" {
		t.Fatalf("scan not settled: %+v", scan)
	}
	// The other agent's findings stay.
	if len(scan.Hosts) != 1 || len(scan.Vulnerabilities) != 1 || rows["192.0.2.2"].Status != "completed" {
		t.Fatalf("partial results lost: %+v", scan)
	}
	projection := readProjection(t, f.state)
	if projection["status"] != "failed" || projection["completedAgents"] != float64(2) || projection["failedAgents"] != float64(1) {
		t.Fatalf("agent_scan out of step: %v", projection)
	}

	// The first final status wins.
	before := f.state.value("currentScan")
	if testMerge(t, f.state, "web-01", 0) != nil || f.state.value("currentScan") != before {
		t.Fatal("late result replaced the failure")
	}
	reads := f.state.writes
	f.advance(time.Hour)
	if f.state.writes != reads {
		t.Fatal("ended scan is written again")
	}
}

func TestSupervisorAcceptsReturnWithinGrace(t *testing.T) {
	f := newSupervisorFixture(t, "completed", "web-01")
	for range 3 {
		f.connect("web-01", "scan-a")
		f.advance(5 * time.Second)
		f.disconnect("web-01")
		f.advance(85 * time.Second)
	}
	f.expectRunning()
	// Connected again, but the process restarted and lost the scan.
	f.connect("web-01")
	f.advance(10 * time.Second)
	if _, rows := f.scan(); rows["web-01"].Status != "failed" || !strings.Contains(rows["web-01"].Error, "connected but has not been running") {
		t.Fatalf("row %+v", rows["web-01"])
	}
}

func TestSupervisorGivesFullGraceAfterServerRestart(t *testing.T) {
	f := newSupervisorFixture(t, "completed", "web-01")
	f.advance(80 * time.Second)
	f.restartServer()
	f.advance(80 * time.Second)
	f.expectRunning()
	f.advance(15 * time.Second)
	if scan, rows := f.scan(); scan.Status != "failed" || rows["web-01"].Status != "failed" {
		t.Fatalf("abandoned scan still open: %+v", scan)
	}
}

func TestSupervisorChangesNothingWhileValkeyFails(t *testing.T) {
	f := newSupervisorFixture(t, "completed", "web-01")
	stream := f.connect("other", "old-scan")
	f.advance(80 * time.Second)
	expectCancel(t, stream, "old-scan")
	f.disconnect("other")
	stream = f.connect("other", "old-scan")
	before := f.state.value("currentScan")
	f.state.readErr = errors.New("synthetic outage")
	f.advance(10 * time.Minute)
	if f.state.value("currentScan") != before || len(stream.frames) != 0 {
		t.Fatal("outage changed state or cancelled work")
	}
	f.state.readErr = nil
	f.advance(80 * time.Second) // Agents could not sign in either, so the clock restarts.
	f.expectRunning()
	f.advance(20 * time.Second)
	if scan, _ := f.scan(); scan.Status != "failed" {
		t.Fatal("scan still open after the outage")
	}
}

func TestSupervisorLimitsScanDuration(t *testing.T) {
	f := newSupervisorFixture(t, "completed", "web-01")
	f.edit(func(_ *goapistore.ScanResult, meta *AgentSubScanMetadata) {
		meta.AgentStatuses = []AgentStatusEntry{{AgentID: "web-01", Status: "running",
			StartedAt: f.clock.Add(-6*time.Hour + time.Minute).Format(time.RFC3339)}}
	})
	stream := f.connect("web-01", "scan-a")
	f.advance(50 * time.Second)
	f.expectRunning()
	f.advance(10 * time.Second)
	if _, rows := f.scan(); rows["web-01"].Error != "Agent web-01 did not finish the scan within 6 hours." {
		t.Fatalf("row %+v", rows["web-01"])
	}
	expectCancel(t, stream, "scan-a")
}

func TestSupervisorCancels(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		network, scanStatus, agent    string
		wantScan, wantAgent, wantText string
	}{
		{"scan cancelling, network done", "cancelled", "cancelling", "", "cancelled", "cancelled", "cancelled"},
		{"scan cancelling, network busy", "running", "cancelling", "", "cancelling", "cancelled", "cancelled"},
		{"agent part cancelling", "completed", "running", "cancelling", "cancelled", "cancelled", "cancelled"},
		{"force stopped", "failed", "cancelled", "", "cancelled", "cancelled", "cancelled"},
		{"scan ended without agents", "failed", "failed", "", "failed", "cancelled", "ended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSupervisorFixture(t, tc.network, "web-01", "gone", "192.0.2.2")
			testMerge(t, f.state, "192.0.2.2", 0)
			stream := f.connect("web-01", "scan-a")
			f.state.editScan(t, tc.scanStatus, tc.agent)
			f.state.values["agent_scan:scan-a"] = `{"scanId":"scan-a","status":"cancelling","totalAgents":3,"agentStatuses":[]}`
			f.advance(5 * time.Second)
			scan, rows := f.scan()
			if scan.Status != tc.wantScan || scan.SubScans["agent"].Status != tc.wantAgent {
				t.Fatalf("scan %s, agent part %s", scan.Status, scan.SubScans["agent"].Status)
			}
			for _, id := range []string{"web-01", "gone"} {
				if rows[id].Status != "cancelled" || !strings.Contains(rows[id].Error, tc.wantText) {
					t.Fatalf("%s: %+v", id, rows[id])
				}
			}
			if rows["192.0.2.2"].Status != "completed" || len(scan.Hosts) != 1 {
				t.Fatal("finished agent lost its result")
			}
			if p := readProjection(t, f.state); p["status"] != "cancelled" || p["completedAgents"] != float64(3) {
				t.Fatalf("agent_scan out of step: %v", p)
			}
			expectCancel(t, stream, "scan-a")
			f.advance(20 * time.Second)
			if len(stream.frames) != 0 {
				t.Fatal("cancellation repeated at once")
			}
		})
	}
}

func TestSupervisorKeepsFinishedPartsOnCancel(t *testing.T) {
	for _, finished := range []string{"completed", "failed"} {
		t.Run(finished, func(t *testing.T) {
			f := newSupervisorFixture(t, finished, "gone", "192.0.2.2")
			testMerge(t, f.state, "192.0.2.2", 0)
			f.state.editScan(t, "cancelling", finished)
			f.advance(5 * time.Second)
			scan, rows := f.scan()
			if scan.SubScans["agent"].Status != finished || scan.SubScans["network"].Status != finished {
				t.Fatalf("finished part changed: %+v", scan.SubScans)
			}
			if scan.Status != "cancelled" || rows["gone"].Status != "cancelled" || rows["192.0.2.2"].Status != "completed" {
				t.Fatalf("scan %s, rows %+v", scan.Status, rows)
			}
		})
	}
}

func TestSupervisorFailsNetworkPartThatNeverStarts(t *testing.T) {
	newFixture := func(t *testing.T) *supervisorFixture {
		f := newSupervisorFixture(t, "pending", "192.0.2.2")
		f.connect("192.0.2.2", "scan-a")
		return f
	}
	setNetwork := func(f *supervisorFixture, change func(*goapistore.SubScan)) {
		f.edit(func(scan *goapistore.ScanResult, _ *AgentSubScanMetadata) {
			network := scan.SubScans["network"]
			change(&network)
			scan.SubScans["network"] = network
		})
	}
	expectNetwork := func(f *supervisorFixture, scanStatus, networkStatus string) {
		f.t.Helper()
		if scan, _ := f.scan(); scan.Status != scanStatus || scan.SubScans["network"].Status != networkStatus {
			f.t.Fatalf("scan %s, network %s", scan.Status, scan.SubScans["network"].Status)
		}
	}

	t.Run("agents already finished", func(t *testing.T) {
		f := newFixture(t)
		setNetwork(f, func(n *goapistore.SubScan) { n.Metadata = json.RawMessage(`{"future":1}`) })
		testMerge(t, f.state, "192.0.2.2", 0)
		f.advance(5 * time.Minute) // The first check starts the clock.
		expectNetwork(f, "running", "pending")
		f.advance(5 * time.Second)
		expectNetwork(f, "failed", "failed")
		scan, rows := f.scan()
		if scan.EndTime == "" || scan.SubScans["agent"].Status != "completed" || rows["192.0.2.2"].Status != "completed" ||
			len(scan.Hosts) != 1 || len(scan.Vulnerabilities) != 1 {
			t.Fatalf("agent results changed: %+v", scan)
		}
		var metadata map[string]any
		_ = json.Unmarshal(scan.SubScans["network"].Metadata, &metadata)
		if metadata["submission_error"] != "not_started" || metadata["future"] != float64(1) {
			t.Fatalf("network metadata %v", metadata)
		}
	})
	t.Run("agent still works", func(t *testing.T) {
		f := newFixture(t)
		f.advance(6 * time.Minute)
		expectNetwork(f, "running", "failed")
		if testMerge(t, f.state, "192.0.2.2", 0) == nil {
			t.Fatal("agent result refused")
		}
		expectNetwork(f, "failed", "failed")
		if scan, _ := f.scan(); scan.SubScans["agent"].Status != "completed" || len(scan.Vulnerabilities) != 1 {
			t.Fatalf("agent result lost: %+v", scan)
		}
	})
	t.Run("cancelled before it started", func(t *testing.T) {
		f := newFixture(t)
		f.state.editScan(t, "cancelling", "")
		f.advance(6 * time.Minute)
		expectNetwork(f, "cancelled", "failed")
	})
	t.Run("started in time", func(t *testing.T) {
		f := newFixture(t)
		f.advance(4 * time.Minute)
		setNetwork(f, func(n *goapistore.SubScan) { n.Status = "running" })
		f.advance(time.Hour)
		expectNetwork(f, "running", "running")
	})
	t.Run("starts while the failure is written", func(t *testing.T) {
		f := newFixture(t)
		f.advance(5 * time.Minute)
		f.state.beforeCAS = func(state *fakeScanStateStore, key string) {
			state.beforeCAS = nil
			scan := decodeTestScan(t, state.values[key])
			network := scan.SubScans["network"]
			network.Status = "running"
			scan.SubScans["network"] = network
			state.values[key] = encodeTestScan(t, scan)
		}
		f.advance(5 * time.Second)
		if f.state.beforeCAS != nil {
			t.Fatal("no write was tried")
		}
		expectNetwork(f, "running", "running")
	})
	t.Run("new scan has its own clock", func(t *testing.T) {
		f := newFixture(t)
		f.advance(4 * time.Minute)
		f.edit(func(scan *goapistore.ScanResult, _ *AgentSubScanMetadata) { scan.ID = "scan-b" })
		f.connect("192.0.2.2", "scan-b")
		f.advance(4 * time.Minute)
		expectNetwork(f, "running", "pending")
	})
	t.Run("valkey outage restarts the clock", func(t *testing.T) {
		f := newFixture(t)
		f.advance(4 * time.Minute)
		f.state.readErr = errors.New("synthetic outage")
		f.advance(5 * time.Second)
		f.state.readErr = nil
		f.advance(4 * time.Minute)
		expectNetwork(f, "running", "pending")
	})
	t.Run("network-only scan", func(t *testing.T) {
		f := newSupervisorFixture(t, "pending")
		scan := decodeTestScan(t, f.state.values["currentScan"])
		delete(scan.SubScans, "agent")
		before := encodeTestScan(t, scan)
		f.state.values["currentScan"] = before
		f.advance(time.Hour)
		if f.state.value("currentScan") != before {
			t.Fatal("scan without agents was changed")
		}
	})
}

func TestSupervisorStopsWorkOnReplacedOrResetScan(t *testing.T) {
	f := newSupervisorFixture(t, "completed", "web-01")
	stream := f.connect("web-01", "scan-a", "scan-old")
	f.advance(5 * time.Second)
	expectCancel(t, stream, "scan-old")
	f.edit(func(scan *goapistore.ScanResult, _ *AgentSubScanMetadata) { scan.ID = "scan-b" })
	f.advance(5 * time.Second)
	expectCancel(t, stream, "scan-a")
	f.expectRunning() // The new scan has its own clock.

	f.server.agentConnection("web-01").noteHeartbeat(&pb.HeartbeatMessage{ActiveScanIds: []string{"scan-b"}})
	delete(f.state.values, "currentScan")
	f.advance(5 * time.Second)
	expectCancel(t, stream, "scan-b")
	if f.state.value("currentScan") != "" {
		t.Fatal("reset scan was recreated")
	}
}

func TestSupervisorRechecksReplacedScanBeforeWriting(t *testing.T) {
	f := newSupervisorFixture(t, "completed", "web-01")
	f.advance(90 * time.Second)
	replacement := ""
	f.state.beforeCAS = func(state *fakeScanStateStore, key string) {
		state.beforeCAS = nil
		scan := decodeTestScan(t, state.values[key])
		scan.ID = "scan-b"
		replacement = encodeTestScan(t, scan)
		state.values[key] = replacement
	}
	f.advance(5 * time.Second)
	if replacement == "" || f.state.value("currentScan") != replacement {
		t.Fatal("new scan was changed by the old scan's failure")
	}
}

func TestSupervisorSettlesAbandonedDispatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []AgentStatusEntry
		want string
	}{
		{"every row final", []AgentStatusEntry{{AgentID: "web-01", Status: "completed"}}, "completed"},
		{"nobody was dispatched", nil, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSupervisorFixture(t, "completed")
			f.edit(func(scan *goapistore.ScanResult, meta *AgentSubScanMetadata) {
				meta.AgentStatuses = tc.rows
				for _, row := range tc.rows {
					meta.DispatchedAgents = append(meta.DispatchedAgents, row.AgentID)
				}
			})
			f.state.editScan(t, "running", "dispatching")
			// An agent the older UI has not listed yet keeps the dispatch open.
			f.connect("unlisted", "scan-a")
			f.advance(5 * time.Minute)
			f.disconnect("unlisted")
			f.advance(90 * time.Second)
			if scan, _ := f.scan(); scan.SubScans["agent"].Status != "dispatching" {
				t.Fatal("dispatch closed too early")
			}
			f.advance(5 * time.Second)
			if scan, _ := f.scan(); scan.SubScans["agent"].Status != tc.want || scan.Status != tc.want {
				t.Fatalf("scan %s, agent part %s", scan.Status, scan.SubScans["agent"].Status)
			}
		})
	}
}

func TestSupervisorRepairsOverwrittenProjection(t *testing.T) {
	f := newSupervisorFixture(t, "running", "192.0.2.1", "192.0.2.2")
	f.connect("192.0.2.2", "scan-a")
	testMerge(t, f.state, "192.0.2.1", 0)
	// An older UI writes this key without looking at early results.
	f.state.values["agent_scan:scan-a"] = `{"scanId":"scan-a","status":"running","totalAgents":2,"agentStatuses":[` +
		`{"agentId":"192.0.2.1","status":"running"},{"agentId":"192.0.2.2","status":"running"}]}`
	f.advance(5 * time.Second)
	if p := readProjection(t, f.state); p["status"] != "running" || p["completedAgents"] != float64(1) {
		t.Fatalf("early result still missing: %v", p)
	}
}

func TestPlainDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		90 * time.Second: "90 seconds", time.Minute: "1 minute", 5 * time.Minute: "5 minutes",
		time.Hour: "1 hour", 6 * time.Hour: "6 hours", 90 * time.Minute: "90 minutes",
	} {
		if got := plainDuration(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}
