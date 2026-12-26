package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	pb "github.com/SiriusScan/app-agent/proto/hello"
	goapistore "github.com/SiriusScan/go-api/sirius/store"
	valkey "github.com/valkey-io/valkey-go"
)

const (
	maxAgentScanUpdateAttempts = 8
	scanStateReadTimeout       = 3 * time.Second
)

// errScanStoreUnavailable marks failures that can go away when tried again,
// unlike malformed scan state.
var errScanStoreUnavailable = errors.New("scan state store unavailable")

// Keep the exact-value comparison and TTL semantics in sync with go-api's
// ValueCompareAndSetter. Using the existing client also supports older SDKs.
var agentScanCompareAndSet = valkey.NewLuaScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
    return 0
end
redis.call('SET', KEYS[1], ARGV[2], 'KEEPTTL')
return 1
`)

type scanStateStore interface {
	Get(context.Context, string) (string, bool, error)
	CompareAndSetValue(context.Context, string, string, string) (bool, error)
	Create(context.Context, string, string, time.Duration) (bool, error)
}

type valkeyScanStateStore struct{ client valkey.Client }

// scanStateStore returns nil when Valkey was not reachable at startup.
func (s *Server) scanStateStore() scanStateStore {
	if s.scanState != nil {
		return s.scanState
	}
	if s.valkeyClient != nil {
		return valkeyScanStateStore{s.valkeyClient}
	}
	return nil
}

func (s valkeyScanStateStore) Get(ctx context.Context, key string) (string, bool, error) {
	value, err := s.client.Do(ctx, s.client.B().Get().Key(key).Build()).ToString()
	if valkey.IsValkeyNil(err) {
		return "", false, nil
	}
	return value, err == nil, err
}

func (s valkeyScanStateStore) CompareAndSetValue(ctx context.Context, key, expected, value string) (bool, error) {
	result, err := agentScanCompareAndSet.Exec(ctx, s.client, []string{key}, []string{expected, value}).ToInt64()
	return result == 1 && err == nil, err
}

func (s valkeyScanStateStore) Create(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	err := s.client.Do(ctx, s.client.B().Set().Key(key).Value(value).Nx().Ex(ttl).Build()).Error()
	if valkey.IsValkeyNil(err) {
		return false, nil
	}
	return err == nil, err
}

// The mutation can run repeatedly after contention. It must not publish side
// effects, and must revalidate identity and lifecycle against each fresh value.
func updateScanState(ctx context.Context, kv scanStateStore, key string, allowCreate bool,
	mutate func(string, bool) (string, bool, error),
) (bool, error) {
	for attempt := 0; attempt < maxAgentScanUpdateAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("%w: %w", errScanStoreUnavailable, err)
		}
		raw, exists, err := kv.Get(ctx, key)
		if err != nil {
			return false, fmt.Errorf("read %s: %w: %w", key, errScanStoreUnavailable, err)
		}
		if !exists && !allowCreate {
			return false, nil
		}
		next, changed, err := mutate(raw, exists)
		if err != nil || !changed {
			return false, err
		}
		var swapped bool
		if exists {
			swapped, err = kv.CompareAndSetValue(ctx, key, raw, next)
		} else {
			swapped, err = kv.Create(ctx, key, next, time.Hour)
		}
		if err != nil {
			return false, fmt.Errorf("update %s: %w: %w", key, errScanStoreUnavailable, err)
		}
		if swapped {
			return true, nil
		}
	}
	return false, fmt.Errorf("%s changed too often during update: %w", key, errScanStoreUnavailable)
}

func terminalScanStatus(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

// Completion is not success: failure takes precedence over cancellation.
func aggregateScanStatuses(statuses []string) (string, int, int) {
	terminal, failed, cancelled := 0, 0, 0
	for _, status := range statuses {
		if terminalScanStatus(status) {
			terminal++
		}
		if status == "failed" {
			failed++
		}
		if status == "cancelled" {
			cancelled++
		}
	}
	if len(statuses) == 0 || terminal != len(statuses) {
		return "running", terminal, failed
	}
	if failed > 0 {
		return "failed", terminal, failed
	}
	if cancelled > 0 {
		return "cancelled", terminal, failed
	}
	return "completed", terminal, failed
}

func decodeCurrentScan(raw string) ([]byte, *goapistore.ScanResult, error) {
	decoded, err := base64Decode(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("decode currentScan: %w", err)
	}
	var scan *goapistore.ScanResult
	if err := json.Unmarshal(decoded, &scan); err != nil {
		return nil, nil, fmt.Errorf("decode currentScan: %w", err)
	}
	if scan == nil {
		return nil, nil, fmt.Errorf("currentScan is null")
	}
	return decoded, scan, nil
}

func decodeAgentMetadata(raw json.RawMessage) (AgentSubScanMetadata, error) {
	var meta AgentSubScanMetadata
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &meta); err != nil || string(raw) == "null" {
			return meta, fmt.Errorf("invalid agent metadata")
		}
	}
	return meta, nil
}

// encodeCurrentScan stores the agent sub-scan in the scan and keeps fields in
// decoded that this SDK does not know.
func encodeCurrentScan(decoded []byte, scan *goapistore.ScanResult, agent goapistore.SubScan, meta AgentSubScanMetadata) (string, error) {
	metadata, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	// Preserve agent metadata extensions from other writers.
	if len(agent.Metadata) > 0 {
		metadata, err = overlayJSONFields(agent.Metadata, metadata)
		if err != nil {
			return "", err
		}
	}
	agent.Metadata = metadata
	if scan.SubScans == nil {
		scan.SubScans = make(map[string]goapistore.SubScan)
	}
	scan.SubScans["agent"] = agent
	updated, err := json.Marshal(scan)
	if err != nil {
		return "", err
	}
	updated, err = overlayJSONFields(decoded, updated)
	if err != nil {
		return "", err
	}
	updated, err = keepEntryFields(decoded, updated, "hosts", "vulnerabilities")
	if err != nil {
		return "", err
	}
	return base64Encode(updated), nil
}

// rosterStatuses counts only unique dispatched agents, not duplicate/unrelated
// status rows. An agent without a row is pending.
func rosterStatuses(meta AgentSubScanMetadata) []string {
	statuses := make([]string, 0, len(meta.DispatchedAgents))
	seen := make(map[string]bool)
	for _, id := range meta.DispatchedAgents {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		status := "pending"
		for _, entry := range meta.AgentStatuses {
			if entry.AgentID == id {
				status = entry.Status
				break
			}
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// enabledScanStatus aggregates the enabled sub-scans, with the given status for
// the agent sub-scan.
func enabledScanStatus(scan *goapistore.ScanResult, agentStatus string) string {
	statuses := []string{agentStatus}
	for name, sub := range scan.SubScans {
		if name != "agent" && sub.Enabled {
			statuses = append(statuses, sub.Status)
		}
	}
	status, _, _ := aggregateScanStatuses(statuses)
	return status
}

type agentScanMerge struct {
	metadata    AgentSubScanMetadata
	hostIP      string
	vulnsAdded  int
	dispatching bool
}

// errAgentHostUnknown means that DNS gave no answer and nothing else says which
// host the findings belong to. DNS may answer later.
var errAgentHostUnknown = errors.New("no DNS answer for the agent's host name")

// dispatched says that this process sent the scan to the agent. Results of other
// commands count only for agents that already are in the scan's roster.
func (s *Server) mergeAgentScanState(ctx context.Context, kv scanStateStore, agentID, scanID string,
	result *pb.CommandResult, hostname, primaryIP string, vulns []goapistore.VulnerabilitySummary, dispatched bool,
) (*agentScanMerge, error) {
	if result == nil || agentID == "" || scanID == "" {
		return nil, fmt.Errorf("result, agent ID, and scan ID are required")
	}
	dns, err := s.agentAddresses(ctx, kv, agentID, scanID, hostname, primaryIP)
	if err != nil {
		return nil, err
	}
	if result.ExitCode != 0 {
		dns.uncertain = true // A failed agent has no findings, so never guess a host for it.
	}
	var merged *agentScanMerge
	changed, err := updateScanState(ctx, kv, "currentScan", false, func(raw string, _ bool) (string, bool, error) {
		merged = nil
		decoded, scan, err := decodeCurrentScan(raw)
		if err != nil {
			return "", false, err
		}
		if scan.ID != scanID || terminalScanStatus(scan.Status) || scan.Status == "cancelling" {
			return "", false, nil
		}
		agent, exists := scan.SubScans["agent"]
		if exists && (!agent.Enabled || terminalScanStatus(agent.Status) || agent.Status == "cancelling") {
			return "", false, nil
		}
		if !exists {
			agent = goapistore.SubScan{Type: "agent", Enabled: true,
				Progress: goapistore.SubScanProgress{Label: "agents"}}
		}
		meta, err := decodeAgentMetadata(agent.Metadata)
		if err != nil {
			return "", false, err
		}
		if !dispatched && !slices.Contains(meta.DispatchedAgents, agentID) {
			return "", false, nil
		}
		for _, status := range meta.AgentStatuses {
			if status.AgentID == agentID && (terminalScanStatus(status.Status) || status.Status == "cancelling") {
				return "", false, nil // Duplicate or late callback: first terminal result wins.
			}
		}
		hostIP := s.resolveAgentHostIP(agentID, hostname, primaryIP, dns, scan)
		// Never record success and drop the findings.
		unmatched := hostIP == "" && result.ExitCode == 0 && len(vulns) > 0
		if unmatched && dns.retry {
			return "", false, errAgentHostUnknown
		}
		now := time.Now().UTC().Format(time.RFC3339)
		meta.DispatchedAgents = appendUniqueString(meta.DispatchedAgents, agentID)
		entry := AgentStatusEntry{AgentID: agentID, CompletedAt: now, Status: "completed"}
		if result.ExitCode != 0 {
			entry.Status, entry.Error = "failed", result.Error
		} else if unmatched {
			entry.Status, entry.Error = "failed", fmt.Sprintf(
				"The findings of agent %s could not be matched to a host. The agent reported no IPv4 address, and its name does not lead to a host in this scan.", agentID)
		} else if hostIP != "" {
			entry.HostsFound, entry.VulnerabilitiesFound = 1, len(vulns)
		}
		found := false
		for i, status := range meta.AgentStatuses {
			if status.AgentID == agentID {
				entry.StartedAt = status.StartedAt
				meta.AgentStatuses[i], found = entry, true
				break
			}
		}
		if !found {
			meta.AgentStatuses = append(meta.AgentStatuses, entry)
		}
		statuses := rosterStatuses(meta)
		dispatching := agent.Status == "dispatching"
		agent.Status, agent.Progress.Completed, _ = aggregateScanStatuses(statuses)
		// The UI registers the complete roster only after dispatch returns. Early
		// callbacks must not finish an agent sub-scan while that roster is open.
		if dispatching {
			agent.Status = "dispatching"
		}
		agent.Progress.Total = len(statuses)
		if status := enabledScanStatus(scan, agent.Status); terminalScanStatus(status) {
			scan.Status = status
			if scan.EndTime == "" {
				scan.EndTime = now
			}
		}
		added := 0
		if hostIP != "" {
			hostIdx := -1
			for i, host := range scan.Hosts {
				if host.IP == hostIP {
					hostIdx = i
					break
				}
			}
			if hostIdx < 0 {
				scan.Hosts = append(scan.Hosts, goapistore.HostEntry{ID: hostIP, IP: hostIP, Hostname: hostname, Sources: []string{"agent"}})
			} else {
				host := &scan.Hosts[hostIdx]
				if hostname != "" {
					if host.Hostname == "" {
						host.Hostname = hostname
					} else if host.Hostname != hostname {
						host.Aliases = appendUniqueString(host.Aliases, hostname)
					}
				}
				host.Sources = appendUniqueString(host.Sources, "agent")
			}
			scan.Vulnerabilities, added = appendAgentVulnerabilitiesDeduped(scan.Vulnerabilities, vulns, hostIP, agentID)
		}
		updated, err := encodeCurrentScan(decoded, scan, agent, meta)
		if err != nil {
			return "", false, err
		}
		merged = &agentScanMerge{metadata: meta, hostIP: hostIP, vulnsAdded: added, dispatching: dispatching}
		return updated, true, nil
	})
	if err != nil || !changed {
		return nil, err
	}
	return merged, nil
}

// Preserve fields that this SDK does not understand, including sub-scan
// extensions. Arrays are replaced because their membership can change.
func overlayJSONFields(original, updated []byte) ([]byte, error) {
	var oldFields, newFields map[string]json.RawMessage
	if err := json.Unmarshal(original, &oldFields); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(updated, &newFields); err != nil {
		return nil, err
	}
	if oldFields == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}
	for key, value := range newFields {
		var oldObject, newObject map[string]json.RawMessage
		if json.Unmarshal(oldFields[key], &oldObject) == nil && oldObject != nil &&
			json.Unmarshal(value, &newObject) == nil && newObject != nil {
			merged, err := overlayJSONFields(oldFields[key], value)
			if err != nil {
				return nil, err
			}
			value = merged
		}
		oldFields[key] = value
	}
	return json.Marshal(oldFields)
}

// keepEntryFields does the same for the entries of lists that only grow at the
// end, so an entry's position identifies it.
func keepEntryFields(original, updated []byte, keys ...string) ([]byte, error) {
	var oldFields, newFields map[string]json.RawMessage
	if err := json.Unmarshal(original, &oldFields); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(updated, &newFields); err != nil {
		return nil, err
	}
	for _, key := range keys {
		if len(oldFields[key]) == 0 || len(newFields[key]) == 0 {
			continue
		}
		var oldEntries, newEntries []json.RawMessage
		if err := json.Unmarshal(oldFields[key], &oldEntries); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(newFields[key], &newEntries); err != nil {
			return nil, err
		}
		if len(oldEntries) == 0 || len(newEntries) < len(oldEntries) {
			continue
		}
		for i, entry := range oldEntries {
			if string(entry) == "null" || bytes.Equal(entry, newEntries[i]) {
				continue
			}
			merged, err := overlayJSONFields(entry, newEntries[i])
			if err != nil {
				return nil, err
			}
			newEntries[i] = merged
		}
		list, err := json.Marshal(newEntries)
		if err != nil {
			return nil, err
		}
		newFields[key] = list
	}
	return json.Marshal(newFields)
}

// Fold an accepted authoritative snapshot into the legacy projection. Merging
// per-agent terminal outcomes instead of replacing the snapshot also handles
// callbacks that reach this key in a different order than currentScan.
func updateAgentScanProjection(ctx context.Context, kv scanStateStore, scanID string, meta AgentSubScanMetadata, dispatching bool) error {
	subStatus := ""
	if dispatching {
		subStatus = "dispatching"
	}
	return projectAgentScan(ctx, kv, scanID, meta, subStatus)
}

// projectAgentScan also ends the projection when subStatus, the state of the
// agent sub-scan in currentScan, is terminal.
func projectAgentScan(ctx context.Context, kv scanStateStore, scanID string, meta AgentSubScanMetadata, subStatus string) error {
	dispatching, ended := subStatus == "dispatching", terminalScanStatus(subStatus)
	if scanID == "" {
		return fmt.Errorf("scan ID is required")
	}
	_, err := updateScanState(ctx, kv, "agent_scan:"+scanID, true, func(raw string, exists bool) (string, bool, error) {
		status := make(map[string]interface{})
		if exists {
			if err := json.Unmarshal([]byte(raw), &status); err != nil {
				return "", false, err
			}
			if status == nil {
				return "", false, fmt.Errorf("agent scan status is null")
			}
			if id, ok := status["scanId"].(string); ok && id != scanID {
				return "", false, fmt.Errorf("agent scan ID mismatch")
			}
			priorStatus, _ := status["status"].(string)
			if terminalScanStatus(priorStatus) || (priorStatus == "cancelling" && !ended) {
				return "", false, nil
			}
		}
		status["scanId"] = scanID
		entries := make([]interface{}, 0)
		indices := make(map[string]int)
		if existing, ok := status["agentStatuses"]; ok {
			rows, ok := existing.([]interface{})
			if !ok {
				return "", false, fmt.Errorf("invalid agentStatuses")
			}
			for _, row := range rows {
				entry, ok := row.(map[string]interface{})
				if !ok {
					return "", false, fmt.Errorf("invalid agent status entry")
				}
				id, ok := entry["agentId"].(string)
				if !ok || id == "" {
					return "", false, fmt.Errorf("missing agentId")
				}
				if _, duplicate := indices[id]; duplicate {
					return "", false, fmt.Errorf("duplicate agentId")
				}
				indices[id] = len(entries)
				entries = append(entries, entry)
			}
		}
		ensure := func(id string) map[string]interface{} {
			if i, ok := indices[id]; ok {
				return entries[i].(map[string]interface{})
			}
			entry := map[string]interface{}{"agentId": id, "status": "pending", "hostsFound": 0, "vulnerabilitiesFound": 0}
			indices[id] = len(entries)
			entries = append(entries, entry)
			return entry
		}
		for _, id := range meta.DispatchedAgents {
			if id != "" {
				ensure(id)
			}
		}
		for _, incoming := range meta.AgentStatuses {
			if incoming.AgentID == "" {
				continue
			}
			entry := ensure(incoming.AgentID)
			prior, _ := entry["status"].(string)
			if terminalScanStatus(prior) || (prior == "cancelling" && !ended) {
				continue
			}
			// Old snapshots must not turn a newer running status back into pending.
			if !terminalScanStatus(incoming.Status) {
				continue
			}
			entry["status"] = incoming.Status
			entry["hostsFound"], entry["vulnerabilitiesFound"] = incoming.HostsFound, incoming.VulnerabilitiesFound
			entry["completedAt"] = incoming.CompletedAt
			if incoming.Error != "" {
				entry["error"] = incoming.Error
			} else {
				delete(entry, "error")
			}
		}
		if ended {
			for _, row := range entries {
				entry := row.(map[string]interface{})
				if prior, _ := entry["status"].(string); !terminalScanStatus(prior) {
					entry["status"] = "cancelled"
				}
			}
		}
		total := len(entries)
		if prior, ok := status["totalAgents"].(float64); ok && int(prior) > total {
			total = int(prior)
		}
		statuses := make([]string, len(entries))
		for i, entry := range entries {
			statuses[i], _ = entry.(map[string]interface{})["status"].(string)
		}
		aggregate, completed, failed := aggregateScanStatuses(statuses)
		if completed < total {
			aggregate = "running"
		}
		if dispatching && (!exists || status["status"] == "dispatching") {
			aggregate = "dispatching"
		}
		if ended {
			aggregate = subStatus
		}
		status["agentStatuses"], status["totalAgents"] = entries, total
		status["completedAgents"], status["failedAgents"] = completed, failed
		status["status"] = aggregate
		if terminalScanStatus(aggregate) {
			if status["completedAt"] == nil || status["completedAt"] == "" {
				status["completedAt"] = time.Now().UTC().Format(time.RFC3339)
			}
		} else {
			delete(status, "completedAt")
		}
		updated, err := json.Marshal(status)
		if err != nil {
			return "", false, err
		}
		return string(updated), string(updated) != raw, nil
	})
	return err
}
