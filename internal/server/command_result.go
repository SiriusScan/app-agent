package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/SiriusScan/app-agent/internal/command"
	pb "github.com/SiriusScan/app-agent/proto/hello"
	goapistore "github.com/SiriusScan/go-api/sirius/store"
)

const (
	// defaultResultRetryWindow is how long a result is retried while Valkey is unavailable.
	defaultResultRetryWindow = 2 * time.Minute
	defaultResultRetryDelay  = time.Second
	maxResultRetryDelay      = 15 * time.Second
	resultAttemptTimeout     = 10 * time.Second
)

// receivedResult is a command result matched to the command it answers.
type receivedResult struct {
	agentID    string
	result     *pb.CommandResult
	response   *command.CommandResponse // nil when no requester waits for the output
	scanID     string
	dispatched bool // this process sent the scan to this agent
}

// handleCommandResult hands a result to a background worker, so heartbeats keep
// flowing while Valkey is slow or unavailable. When too much is being saved it
// waits, and the agent's next messages wait too.
func (s *Server) handleCommandResult(agentID string, result *pb.CommandResult, conn *agentConn) {
	if result == nil {
		s.logger.Warn("Received empty command result", zap.String("agent_id", agentID))
		return
	}
	sent := conn.take(result)
	received := receivedResult{agentID: agentID, result: result}
	commandID, commandText := result.CommandId, result.Command
	store := false
	switch {
	case sent != nil:
		commandID, commandText, store = sent.id, sent.command, sent.stored
		s.completeCommand(sent.id, result)
	case ownsCommandID(agentID, commandID):
		// Sent on an earlier connection or by an earlier server process.
		store = true
	default:
		s.logger.Info("Result does not belong to a requested command",
			zap.String("agent_id", agentID), zap.String("command", commandText))
	}
	if store {
		received.response = commandResponse(commandID, agentID, commandText, result)
	}
	release := func() {}
	if received.scanID = extractScanID(commandText); received.scanID != "" {
		received.dispatched = sent != nil || s.dispatchedScan(agentID, received.scanID)
		release = s.holdScan(agentID, received.scanID)
	}

	size := proto.Size(result)
	if !conn.saving.wait(size, maxResultsInProgress, maxResultBytes, conn.ctx.Done(), s.stopping()) {
		release()
		return
	}
	if !s.savingResults.wait(size, math.MaxInt, maxServerResultBytes, conn.ctx.Done(), s.stopping()) {
		conn.saving.release(size)
		release()
		return
	}
	started := s.goBackground(func() {
		defer conn.saving.release(size)
		defer release()
		err := s.saveResult(received)
		// An agent that does not read its acknowledgment must not hold up others.
		s.savingResults.release(size)
		s.finishResult(received, conn, err)
	})
	if !started {
		s.savingResults.release(size)
		conn.saving.release(size)
		release()
	}
}

func commandResponse(commandID, agentID, commandText string, result *pb.CommandResult) *command.CommandResponse {
	response := command.NewCommandResponse(commandID, agentID, commandText)
	switch {
	case result.ExitCode == 0:
		response.SetCompleted(result.Output, int(result.ExitCode))
	case result.Error != "":
		response.SetFailed(errors.New(result.Error))
	default:
		response.SetFailed(fmt.Errorf("command failed with exit code %d", result.ExitCode))
	}
	return response
}

// finishResult acknowledges a result once it is saved or definitely refused.
func (s *Server) finishResult(received receivedResult, conn *agentConn, err error) {
	if received.scanID != "" {
		conn.finishScan(received.scanID)
	}
	if err != nil {
		s.logger.Error("Command result was not saved and is not acknowledged",
			zap.String("agent_id", received.agentID),
			zap.String("command", received.result.Command),
			zap.Error(err))
		if conn.redeliversResults() {
			conn.end(&streamError{code: codes.Unavailable,
				reason: "the server could not store a command result, reconnect and send it again", cause: err})
		}
		return
	}
	if received.response != nil {
		s.printResult(received)
	}
	s.sendCommandAcknowledgment(received.agentID, received.result, conn)
}

// saveResult retries while Valkey is unavailable. It returns nil when the result
// is saved or can never be saved.
func (s *Server) saveResult(received receivedResult) error {
	window, delay := s.resultRetryWindow, s.resultRetryDelay
	if window <= 0 {
		window = defaultResultRetryWindow
	}
	if delay <= 0 {
		delay = defaultResultRetryDelay
	}
	deadline := time.Now().Add(window)

	response := received.response
	if response != nil {
		if err := response.Validate(); err != nil {
			s.logger.Warn("Refusing invalid command result", zap.String("agent_id", received.agentID), zap.Error(err))
			response = nil
		}
	}
	var output agentScanOutput
	if received.scanID != "" {
		output = s.parseAgentScanOutput(received.agentID, received.scanID, received.result)
	}

	for {
		err := func() error {
			ctx, cancel := context.WithTimeout(context.Background(), resultAttemptTimeout)
			defer cancel()
			if response != nil {
				if err := s.responseStore.Store(ctx, response); err != nil {
					return err
				}
				s.logger.Info("Stored command response",
					zap.String("command_id", response.CommandID),
					zap.String("key", response.GenerateKey()),
					zap.String("agent_id", received.agentID))
				response = nil
			}
			if received.scanID == "" {
				return nil
			}
			return s.mergeAgentScanResults(ctx, received, output)
		}()
		if err == nil {
			return nil
		}
		if time.Now().Add(delay).After(deadline) {
			if errors.Is(err, errAgentHostUnknown) {
				return s.failUnmatchedResult(received)
			}
			return err
		}
		s.logger.Warn("Could not save command result, trying again",
			zap.String("agent_id", received.agentID), zap.Duration("retry_in", delay), zap.Error(err))
		select {
		case <-time.After(delay):
		case <-s.stopping():
			return err
		}
		delay = min(delay*2, maxResultRetryDelay)
	}
}

// failUnmatchedResult ends the agent's part of a scan whose findings cannot be
// matched to a host.
func (s *Server) failUnmatchedResult(received receivedResult) error {
	received.result = &pb.CommandResult{ExitCode: 1, Error: fmt.Sprintf(
		"The findings of agent %s could not be matched to a host, because the agent reported no IPv4 address and DNS did not answer for all of its names. Check DNS on the agent server, then scan again.",
		received.agentID)}
	ctx, cancel := context.WithTimeout(context.Background(), resultAttemptTimeout)
	defer cancel()
	return s.mergeAgentScanResults(ctx, received, agentScanOutput{})
}

// agentScanOutput is what a scan result contributes to currentScan.
type agentScanOutput struct {
	hostname, primaryIP string
	vulnerabilities     []goapistore.VulnerabilitySummary
}

func (s *Server) parseAgentScanOutput(agentID, scanID string, result *pb.CommandResult) agentScanOutput {
	var parsed agentScanOutput
	if result.Output == "" {
		return parsed
	}
	// Debug: log first 500 chars of agent output for verification
	outputPreview := result.Output
	if len(outputPreview) > 500 {
		outputPreview = outputPreview[:500] + "...(truncated)"
	}
	s.logger.Info("Agent scan raw output preview",
		zap.String("agent_id", agentID),
		zap.String("scan_id", scanID),
		zap.Int("output_length", len(result.Output)),
		zap.String("output_preview", outputPreview))

	var agentOutput AgentScanOutputEntry
	if err := json.Unmarshal([]byte(result.Output), &agentOutput); err != nil {
		s.logger.Warn("Failed to parse agent scan output as JSON",
			zap.Error(err),
			zap.Int("output_length", len(result.Output)))
		// Output might be wrapped or have extra text; best effort
	}
	if agentOutput.Summary != nil {
		parsed.hostname = agentOutput.Summary.Host
		parsed.primaryIP = agentOutput.Summary.PrimaryIP
	}

	// Convert matched template results to vulnerability entries
	for _, tmplResult := range agentOutput.Results {
		if !tmplResult.Matched {
			continue
		}
		if parsed.hostname == "" {
			parsed.hostname = tmplResult.Host
		}
		vulnID := tmplResult.VulnerabilityID
		if vulnID == "" {
			vulnID = tmplResult.TemplateID
		}
		title := tmplResult.TemplateName
		if title == "" {
			title = tmplResult.TemplateID
		}
		severity := tmplResult.Severity
		if severity == "" {
			severity = "info"
		}
		parsed.vulnerabilities = append(parsed.vulnerabilities, goapistore.VulnerabilitySummary{
			ID:          vulnID,
			Severity:    severity,
			Title:       title,
			Description: tmplResult.Description,
			CVSSScore:   tmplResult.RiskScore,
			RiskScore:   tmplResult.RiskScore,
			ScanSource:  "agent",
			AgentID:     agentID,
		})
	}
	s.logger.Info("Parsed agent scan output",
		zap.Int("total_results", len(agentOutput.Results)),
		zap.Int("matched_vulns", len(parsed.vulnerabilities)),
		zap.String("agent_hostname", parsed.hostname))
	return parsed
}

// mergeAgentScanResults merges agent scan results into the unified currentScan
// ValKey key. It returns an error only when trying again can help.
func (s *Server) mergeAgentScanResults(ctx context.Context, received receivedResult, output agentScanOutput) error {
	kv := s.scanStateStore()
	if kv == nil {
		return errScanStoreUnavailable
	}
	agentID, scanID := received.agentID, received.scanID
	merged, err := s.mergeAgentScanState(ctx, kv, agentID, scanID, received.result,
		output.hostname, output.primaryIP, output.vulnerabilities, received.dispatched)
	if errors.Is(err, errScanStoreUnavailable) || errors.Is(err, errAgentHostUnknown) {
		return err
	}
	if err != nil {
		s.logger.Error("Failed to merge agent scan results", zap.String("scan_id", scanID), zap.Error(err))
		return nil
	}
	if merged == nil {
		s.logger.Info("Ignored agent scan result: the scan or this agent's part of it has already ended",
			zap.String("scan_id", scanID), zap.String("agent_id", agentID))
		return nil
	}

	// Publish the projection only after the authoritative CAS succeeds. It has
	// its own CAS so concurrent agent callbacks cannot lose each other's results.
	// The supervisor repairs a projection that could not be written.
	if err := updateAgentScanProjection(ctx, kv, scanID, merged.metadata, merged.dispatching); err != nil {
		s.logger.Error("Failed to update agent scan status", zap.String("scan_id", scanID), zap.Error(err))
	}
	s.logger.Info("Successfully merged agent scan results into currentScan",
		zap.String("scan_id", scanID),
		zap.String("agent_id", agentID),
		zap.Int("vulnerabilities_added", merged.vulnsAdded),
		zap.String("host_ip", merged.hostIP))
	return nil
}

// printResult writes a requested command's output to stdout and the command log.
func (s *Server) printResult(received receivedResult) {
	result := received.result
	s.logger.Info("Received command result from agent",
		zap.String("agent_id", received.agentID),
		zap.String("command", result.Command),
		zap.Int32("exit_code", result.ExitCode),
		zap.Int64("execution_time", result.ExecutionTime))

	text := fmt.Sprintf("\n===== COMMAND EXECUTION RESULT =====\n"+
		"Agent: %s\nCommand: %s\nExit Code: %d\nExecution Time: %dms\n"+
		"==================================\n\nOutput:\n%s\n",
		received.agentID, result.Command, result.ExitCode, result.ExecutionTime, result.Output)
	if result.Error != "" {
		text += "Error:\n" + result.Error + "\n"
	}
	text += "\n==================================\n"
	fmt.Print(text)
	if s.logFile != nil {
		_, _ = fmt.Fprintf(s.logFile, "[%s] %s\n", time.Now().Format(time.RFC3339), text)
	}
}

// goBackground runs work that Stop waits for. It returns false once the server is stopping.
func (s *Server) goBackground(work func()) bool {
	s.backgroundMutex.Lock()
	defer s.backgroundMutex.Unlock()
	if s.backgroundClosed {
		return false
	}
	s.background.Add(1)
	go func() {
		defer s.background.Done()
		work()
	}()
	return true
}

// stopping returns a channel that is closed when the server shuts down.
func (s *Server) stopping() <-chan struct{} {
	if s.syncCtx == nil {
		return nil
	}
	return s.syncCtx.Done()
}

// maxCommandHistory bounds the command statuses kept for the server console.
const maxCommandHistory = 500

func (s *Server) recordCommand(entry *CommandStatus) {
	s.commandsMutex.Lock()
	defer s.commandsMutex.Unlock()
	if s.commands == nil {
		s.commands = make(map[string]*CommandStatus)
	}
	s.commands[entry.ID] = entry
	s.commandOrder = append(s.commandOrder, entry.ID)
	if len(s.commandOrder) > maxCommandHistory {
		delete(s.commands, s.commandOrder[0])
		s.commandOrder = append([]string(nil), s.commandOrder[1:]...)
	}
}

func (s *Server) completeCommand(commandID string, result *pb.CommandResult) {
	s.commandsMutex.Lock()
	defer s.commandsMutex.Unlock()
	entry, ok := s.commands[commandID]
	if !ok {
		return
	}
	entry.Status, entry.CompleteTime = "completed", time.Now()
	if result.ExitCode != 0 {
		entry.Status = "failed"
		entry.Error = fmt.Errorf("exit code %d: %s", result.ExitCode, result.Error)
	}
}
