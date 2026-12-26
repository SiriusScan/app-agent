package server

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"go.uber.org/zap"

	goapistore "github.com/SiriusScan/go-api/sirius/store"
)

const (
	scanSupervisorInterval = 5 * time.Second
	scanSupervisorTimeout  = 10 * time.Second
	// networkStartLimit is how long the network part of a scan with agents may
	// wait for the scanner.
	networkStartLimit = 5 * time.Minute
)

// scanSupervisor ends agent work that no agent will finish, so every agent scan
// reaches a final state. Its clocks start when it first sees a problem. They are
// not stored, so a new server process gives agents a full grace period to return.
type scanSupervisor struct {
	server      *Server
	kv          scanStateStore
	now         func() time.Time
	grace       time.Duration
	maxDuration time.Duration

	scanID       string
	firstSeen    map[string]time.Time // unfinished agents
	missingSince map[string]time.Time // unfinished agents that do not work on the scan
	idleSince    time.Time            // no agent has work left, but the sub-scan is open
	networkSince time.Time            // the network part waits for the scanner
	projected    string               // ended scan whose agent_scan key is up to date
}

func (s *Server) startScanSupervisor(ctx context.Context) {
	kv := s.scanStateStore()
	if kv == nil {
		s.logger.Error("Valkey is not available: unfinished agent scans will not be ended. Restart the server when Valkey is up.")
		return
	}
	grace, maxDuration, warn := s.config.AgentScanLimits()
	if warn != "" {
		s.logger.Warn(warn)
	}
	supervisor := &scanSupervisor{server: s, kv: kv, now: time.Now, grace: grace, maxDuration: maxDuration}
	go func() {
		ticker := time.NewTicker(scanSupervisorInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.stopping():
				return
			case <-ticker.C:
				tickCtx, cancel := context.WithTimeout(ctx, scanSupervisorTimeout)
				supervisor.check(tickCtx)
				cancel()
			}
		}
	}()
}

func (v *scanSupervisor) check(ctx context.Context) {
	// Listed before currentScan is read: a scan is stored before it is sent to
	// agents, so work seen here belongs to the scan read below or to an older one.
	work := v.server.connectedAgentWork()

	raw, exists, err := v.kv.Get(ctx, "currentScan")
	var scan *goapistore.ScanResult
	var meta AgentSubScanMetadata
	if err == nil && exists {
		if _, scan, err = decodeCurrentScan(raw); err == nil {
			meta, err = decodeAgentMetadata(scan.SubScans["agent"].Metadata)
		}
	}
	if err != nil {
		// Agents cannot sign in either while Valkey is down, so give them the
		// whole grace period again. The scanner cannot start its part either.
		v.missingSince, v.idleSince, v.networkSince = nil, time.Time{}, time.Time{}
		v.server.logger.Warn("Could not read the current scan, no agent scan was changed", zap.Error(err))
		return
	}

	if scan != nil {
		v.observe(scan, meta)
		if scan, meta, err = v.settle(ctx, scan, meta); err != nil {
			v.server.logger.Warn("Could not update the current scan", zap.String("scan_id", v.scanID), zap.Error(err))
			return
		}
		v.project(ctx, scan, meta)
	}

	for _, w := range work {
		reason := stopReason(scan, meta, w)
		if reason == "" || !w.conn.claimCancel(w.scanID, v.now()) {
			continue
		}
		go func() {
			if err := v.server.cancelAgentScan(w, reason); err != nil {
				v.server.logger.Warn("Could not tell agent to stop a scan",
					zap.String("agent_id", w.agentID), zap.String("scan_id", w.scanID), zap.Error(err))
			}
		}()
	}
}

// observe updates the clocks.
func (v *scanSupervisor) observe(scan *goapistore.ScanResult, meta AgentSubScanMetadata) {
	now := v.now()
	if scan.ID != v.scanID {
		v.scanID, v.firstSeen, v.missingSince = scan.ID, nil, nil
		v.idleSince, v.networkSince = time.Time{}, time.Time{}
	}
	firstSeen, missingSince := make(map[string]time.Time), make(map[string]time.Time)
	open := unfinishedAgents(meta)
	for _, id := range open {
		firstSeen[id] = now
		if at, ok := v.firstSeen[id]; ok {
			firstSeen[id] = at
		}
		if v.server.agentWorksOn(id, scan.ID) {
			continue
		}
		missingSince[id] = now
		if at, ok := v.missingSince[id]; ok {
			missingSince[id] = at
		}
	}
	v.firstSeen, v.missingSince = firstSeen, missingSince

	agent, ok := scan.SubScans["agent"]
	if !ok || terminalScanStatus(agent.Status) || len(open) > 0 || v.unlistedWork(scan.ID, meta) {
		v.idleSince = time.Time{}
	} else if v.idleSince.IsZero() {
		v.idleSince = now
	}
	if !agent.Enabled || !networkWaits(scan) {
		v.networkSince = time.Time{}
	} else if v.networkSince.IsZero() {
		v.networkSince = now
	}
}

func networkWaits(scan *goapistore.ScanResult) bool {
	network := scan.SubScans["network"]
	return network.Enabled && network.Status == "pending" && !terminalScanStatus(scan.Status)
}

// failWaitingNetwork ends a network part that the scanner never started, because
// its message was lost or never sent.
func (v *scanSupervisor) failWaitingNetwork(scan *goapistore.ScanResult, now time.Time) bool {
	if !networkWaits(scan) || v.networkSince.IsZero() || now.Sub(v.networkSince) < networkStartLimit {
		return false
	}
	network := scan.SubScans["network"]
	metadata := json.RawMessage(`{"submission_error":"not_started"}`)
	if merged, err := overlayJSONFields(network.Metadata, metadata); err == nil {
		metadata = merged
	}
	network.Status, network.Metadata = "failed", metadata
	scan.SubScans["network"] = network
	return true
}

// unlistedWork reports whether an agent without a status row works on the scan.
// An older UI adds the rows only after it has sent every command.
func (v *scanSupervisor) unlistedWork(scanID string, meta AgentSubScanMetadata) bool {
	for _, id := range v.server.agentsWorkingOn(scanID) {
		if agentRow(&meta, id) == nil {
			return true
		}
	}
	return false
}

// settle writes the outcome of agents that will not finish and returns the scan
// as it is stored now.
func (v *scanSupervisor) settle(ctx context.Context, scan *goapistore.ScanResult, meta AgentSubScanMetadata) (*goapistore.ScanResult, AgentSubScanMetadata, error) {
	networkFailed := false
	changed, err := updateScanState(ctx, v.kv, "currentScan", false, func(raw string, _ bool) (string, bool, error) {
		networkFailed = false
		decoded, fresh, err := decodeCurrentScan(raw)
		if err != nil {
			return "", false, err
		}
		agent, ok := fresh.SubScans["agent"]
		freshMeta, err := decodeAgentMetadata(agent.Metadata)
		if err != nil {
			return "", false, err
		}
		scan, meta = fresh, freshMeta
		if fresh.ID != v.scanID || !ok || !agent.Enabled {
			return "", false, nil
		}
		networkFailed = v.failWaitingNetwork(fresh, v.now())
		if !v.apply(fresh, &agent, &freshMeta, networkFailed) {
			return "", false, nil
		}
		updated, err := encodeCurrentScan(decoded, fresh, agent, freshMeta)
		meta = freshMeta
		return updated, err == nil, err
	})
	if changed && networkFailed {
		v.server.logger.Warn("The scanner did not start the network part of the scan, it counts as failed",
			zap.String("scan_id", scan.ID), zap.String("waited", plainDuration(networkStartLimit)))
	}
	return scan, meta, err
}

// apply changes the scan by the rules in documentation/scan-state-updates.md. It
// may run several times on fresh copies of the scan. changed says that the scan
// already differs from the stored one.
func (v *scanSupervisor) apply(scan *goapistore.ScanResult, agent *goapistore.SubScan, meta *AgentSubScanMetadata, changed bool) bool {
	now := v.now()
	stamp := now.UTC().Format(time.RFC3339)
	open := unfinishedAgents(*meta)
	scanEnded := terminalScanStatus(scan.Status)
	cancelling := !scanEnded && (scan.Status == "cancelling" || agent.Status == "cancelling")

	if scanEnded || cancelling {
		reason := "The scan was cancelled before this agent finished."
		if scan.Status == "completed" || scan.Status == "failed" {
			reason = "The scan ended before this agent finished."
		}
		for _, id := range open {
			endAgentRow(meta, id, "cancelled", reason, stamp)
		}
		if len(open) > 0 || !terminalScanStatus(agent.Status) {
			if !terminalScanStatus(agent.Status) {
				agent.Status = "cancelled"
			}
			changed = true
			countProgress(agent, *meta)
		}
		if cancelling && terminalScanStatus(enabledScanStatus(scan, agent.Status)) {
			scan.Status, changed = "cancelled", true
			if scan.EndTime == "" {
				scan.EndTime = stamp
			}
		}
		return changed
	}

	if !terminalScanStatus(agent.Status) && v.settleAgents(scan.ID, agent, meta, open, now) {
		changed = true
	}
	if !changed {
		return false
	}
	if status := enabledScanStatus(scan, agent.Status); terminalScanStatus(status) {
		scan.Status = status
		if scan.EndTime == "" {
			scan.EndTime = stamp
		}
	}
	return true
}

// settleAgents fails agents that will not finish and updates the agent part.
func (v *scanSupervisor) settleAgents(scanID string, agent *goapistore.SubScan, meta *AgentSubScanMetadata, open []string, now time.Time) bool {
	changed := false
	for _, id := range open {
		if reason := v.failureReason(*meta, id, scanID, now); reason != "" {
			endAgentRow(meta, id, "failed", reason, now.UTC().Format(time.RFC3339))
			changed = true
		}
	}
	idle := len(open) == 0 && !v.idleSince.IsZero() && now.Sub(v.idleSince) >= v.grace
	if !changed && !idle {
		return false
	}
	countProgress(agent, *meta)
	// While an older UI is dispatching, its roster can still grow.
	if agent.Status != "dispatching" || idle {
		agent.Status, _, _ = aggregateScanStatuses(rosterStatuses(*meta))
		if !terminalScanStatus(agent.Status) && idle {
			agent.Status = "failed" // No agent was ever given the scan.
		}
	}
	return true
}

// failureReason returns why an unfinished agent counts as failed, or "".
func (v *scanSupervisor) failureReason(meta AgentSubScanMetadata, agentID, scanID string, now time.Time) string {
	row := agentRow(&meta, agentID)
	since, missing := v.missingSince[agentID]
	if missing && now.Sub(since) >= v.grace && !v.server.agentWorksOn(agentID, scanID) {
		limit := plainDuration(v.grace)
		switch {
		case v.server.agentConnection(agentID) != nil:
			return fmt.Sprintf("Agent %s is connected but has not been running this scan for %s. It may have restarted. Start a new scan.", agentID, limit)
		case row == nil || row.Status == "pending":
			return fmt.Sprintf("Agent %s was not connected and did not come back within %s.", agentID, limit)
		default:
			return fmt.Sprintf("Agent %s disconnected during the scan and did not come back within %s.", agentID, limit)
		}
	}
	started, seen := v.firstSeen[agentID]
	if row != nil {
		if at, err := time.Parse(time.RFC3339, row.StartedAt); err == nil {
			started, seen = at, true
		}
	}
	if seen && now.Sub(started) >= v.maxDuration {
		return fmt.Sprintf("Agent %s did not finish the scan within %s.", agentID, plainDuration(v.maxDuration))
	}
	return ""
}

// project keeps agent_scan:<id> in step with currentScan. Other writers replace
// or fail to update that key, so it is compared on every check while the scan runs.
func (v *scanSupervisor) project(ctx context.Context, scan *goapistore.ScanResult, meta AgentSubScanMetadata) {
	agent, ok := scan.SubScans["agent"]
	ended := terminalScanStatus(agent.Status)
	if !ok || !agent.Enabled || scan.ID == "" || (ended && v.projected == scan.ID) {
		return
	}
	// The UI creates the key. Until there is an outcome there is nothing to add.
	if !ended && len(unfinishedAgents(meta)) == len(rosterStatuses(meta)) {
		return
	}
	if err := projectAgentScan(ctx, v.kv, scan.ID, meta, agent.Status); err != nil {
		v.server.logger.Warn("Could not update agent scan status", zap.String("scan_id", scan.ID), zap.Error(err))
		return
	}
	if ended {
		v.projected = scan.ID
	}
}

// stopReason returns why an agent must stop working on a scan, or "".
func stopReason(scan *goapistore.ScanResult, meta AgentSubScanMetadata, w agentWork) string {
	if scan == nil || scan.ID == "" {
		return "The scan was reset."
	}
	if scan.ID != w.scanID {
		return "A newer scan replaced this one."
	}
	for _, status := range []string{scan.Status, scan.SubScans["agent"].Status} {
		if status == "cancelling" || status == "cancelled" {
			return "The scan was cancelled."
		}
		if terminalScanStatus(status) {
			return "The scan has ended."
		}
	}
	// A result for this row would be ignored.
	if row := agentRow(&meta, w.agentID); row != nil && (row.Status == "failed" || row.Status == "cancelled") {
		return "This agent's part of the scan has already ended."
	}
	return ""
}

func agentRow(meta *AgentSubScanMetadata, agentID string) *AgentStatusEntry {
	for i := range meta.AgentStatuses {
		if meta.AgentStatuses[i].AgentID == agentID {
			return &meta.AgentStatuses[i]
		}
	}
	return nil
}

// unfinishedAgents lists agents in the roster or with a row that have no final status.
func unfinishedAgents(meta AgentSubScanMetadata) []string {
	var open []string
	seen := make(map[string]bool)
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		if row := agentRow(&meta, id); row == nil || !terminalScanStatus(row.Status) {
			open = append(open, id)
		}
	}
	for _, id := range meta.DispatchedAgents {
		add(id)
	}
	for _, row := range meta.AgentStatuses {
		add(row.AgentID)
	}
	return open
}

func endAgentRow(meta *AgentSubScanMetadata, agentID, status, reason, stamp string) {
	row := agentRow(meta, agentID)
	if row == nil {
		meta.AgentStatuses = append(meta.AgentStatuses, AgentStatusEntry{AgentID: agentID})
		row = &meta.AgentStatuses[len(meta.AgentStatuses)-1]
	}
	row.Status, row.Error, row.CompletedAt = status, reason, stamp
}

func countProgress(agent *goapistore.SubScan, meta AgentSubScanMetadata) {
	statuses := rosterStatuses(meta)
	_, agent.Progress.Completed, _ = aggregateScanStatuses(statuses)
	agent.Progress.Total = max(agent.Progress.Total, len(statuses))
}

func plainDuration(d time.Duration) string {
	value, unit := int(d.Round(time.Second)/time.Second), "second"
	switch {
	case value%3600 == 0:
		value, unit = value/3600, "hour"
	case value%60 == 0:
		value, unit = value/60, "minute"
	}
	if value != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%d %s", value, unit)
}
