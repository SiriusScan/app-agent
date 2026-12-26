package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/SiriusScan/app-agent/proto/hello"
)

const (
	// maxPendingCommands bounds the commands one connection may leave unanswered.
	maxPendingCommands = 1024
	// Results being saved. At a limit the server stops reading from the
	// connection until there is room, so one more message waits in memory.
	maxResultsInProgress = 32                      // per connection
	maxResultBytes       = 2 * maxAgentMessageSize // per connection
	maxServerResultBytes = 8 * maxAgentMessageSize // all connections
	// maxFirstMessages bounds the connections whose first message is being read.
	// Nothing is known about their senders yet. See firstMessageQueue.
	maxFirstMessages           = 32
	defaultFirstMessageTimeout = 10 * time.Second
	// maxReportedScans bounds the scan IDs taken from one heartbeat.
	maxReportedScans = 64
	maxScanIDLength  = 256
	// cancelRepeatInterval is how long an agent gets to act on CANCEL_SCAN
	// before a heartbeat that still lists the scan causes another one.
	cancelRepeatInterval = 30 * time.Second
)

var (
	errTooManyPending = errors.New("agent has too many unanswered commands")
	// errSendOutcomeUnknown means that the caller stopped waiting for a send that
	// had started, so the agent may have received the message.
	errSendOutcomeUnknown = errors.New("the agent may have received the message")
)

// streamError carries the gRPC status an agent receives. The cause may contain
// internal details, so it is only available to the server.
type streamError struct {
	code   codes.Code
	reason string
	cause  error
}

func (e *streamError) Error() string {
	if e.cause == nil {
		return e.reason
	}
	return e.reason + ": " + e.cause.Error()
}
func (e *streamError) Unwrap() error              { return e.cause }
func (e *streamError) GRPCStatus() *status.Status { return status.New(e.code, e.reason) }

// resultBudget counts results that are being saved.
type resultBudget struct {
	mu             sync.Mutex
	results, bytes int
	freed          chan struct{} // closed when a waiting caller should try again
}

// wait takes room for a result. It returns false when stop or stopping ends first.
func (b *resultBudget) wait(size, maxResults, maxBytes int, stop, stopping <-chan struct{}) bool {
	for {
		b.mu.Lock()
		if b.results < maxResults && b.bytes+size <= maxBytes {
			b.results++
			b.bytes += size
			b.mu.Unlock()
			return true
		}
		if b.freed == nil {
			b.freed = make(chan struct{})
		}
		freed := b.freed
		b.mu.Unlock()
		select {
		case <-freed:
		case <-stop:
			return false
		case <-stopping:
			return false
		}
	}
}

func (b *resultBudget) release(size int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.results--
	b.bytes -= size
	if b.freed != nil {
		close(b.freed)
		b.freed = nil
	}
}

func (b *resultBudget) inUse() (results, bytes int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.results, b.bytes
}

// pendingCommand is a command sent on one connection that has no result yet.
type pendingCommand struct {
	id      string
	command string
	// stored commands were requested through the queue. Their output is kept
	// for the requester under the command ID.
	stored bool
}

// agentConn is one authenticated stream. The context ends when the stream does,
// or earlier when the server gives up on the connection; its cause is then the
// error the handler returns.
type agentConn struct {
	stream   pb.HelloService_ConnectStreamServer
	sendSlot chan struct{}
	ctx      context.Context
	end      context.CancelCauseFunc
	saving   resultBudget

	mu      sync.Mutex
	pending []*pendingCommand // in the order they were sent
	// Agents that send an instance ID keep a result until it is acknowledged
	// and deliver it again after they reconnect.
	redelivers    bool
	sentScans     map[string]bool
	reportedScans map[string]bool
	cancelSent    map[string]time.Time
}

func newAgentConn(stream pb.HelloService_ConnectStreamServer) *agentConn {
	ctx, end := context.WithCancelCause(stream.Context())
	return &agentConn{
		stream: stream, sendSlot: make(chan struct{}, 1), ctx: ctx, end: end,
		sentScans: make(map[string]bool), reportedScans: make(map[string]bool),
		cancelSent: make(map[string]time.Time),
	}
}

// track must run while the send slot is held, so the order here is the order
// in which the agent receives the commands.
func (c *agentConn) track(cmd *pendingCommand) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) >= maxPendingCommands {
		return errTooManyPending
	}
	c.pending = append(c.pending, cmd)
	if scanID := extractScanID(cmd.command); scanID != "" {
		c.sentScans[scanID] = true
	}
	return nil
}

func (c *agentConn) forget(cmd *pendingCommand) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropPending(func(p *pendingCommand) bool { return p == cmd })
	if scanID := extractScanID(cmd.command); scanID != "" {
		delete(c.sentScans, scanID)
	}
}

func (c *agentConn) dropPending(drop func(*pendingCommand) bool) {
	kept := c.pending[:0]
	for _, p := range c.pending {
		if !drop(p) {
			kept = append(kept, p)
		}
	}
	clear(c.pending[len(kept):])
	c.pending = kept
}

// take removes and returns the command a result answers. Agents that do not
// echo the command ID run commands in order, so the oldest command with the
// same text is the one they answered.
func (c *agentConn) take(result *pb.CommandResult) *pendingCommand {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, p := range c.pending {
		if (result.CommandId != "" && p.id == result.CommandId) ||
			(result.CommandId == "" && p.command == result.Command) {
			c.pending = append(c.pending[:i], c.pending[i+1:]...)
			return p
		}
	}
	return nil
}

func (c *agentConn) noteHeartbeat(heartbeat *pb.HeartbeatMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if heartbeat.GetInstanceId() != "" {
		c.redelivers = true
	}
	c.reportedScans = make(map[string]bool)
	for _, id := range heartbeat.GetActiveScanIds() {
		if id != "" && len(id) <= maxScanIDLength && len(c.reportedScans) < maxReportedScans {
			c.reportedScans[id] = true
		}
	}
}

func (c *agentConn) redeliversResults() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.redelivers
}

func (c *agentConn) hasScan(scanID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sentScans[scanID] || c.reportedScans[scanID]
}

func (c *agentConn) scans() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	ids := make([]string, 0, len(c.sentScans)+len(c.reportedScans))
	for id := range c.sentScans {
		ids = append(ids, id)
	}
	for id := range c.reportedScans {
		if !c.sentScans[id] {
			ids = append(ids, id)
		}
	}
	return ids
}

func (c *agentConn) finishScan(scanID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sentScans, scanID)
	delete(c.reportedScans, scanID)
}

// claimCancel reports whether CANCEL_SCAN is due. The agent sends no result for
// a cancelled scan, so its command stops being pending.
func (c *agentConn) claimCancel(scanID string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sentScans, scanID)
	c.dropPending(func(p *pendingCommand) bool { return extractScanID(p.command) == scanID })
	for id, at := range c.cancelSent {
		if now.Sub(at) >= cancelRepeatInterval {
			delete(c.cancelSent, id)
		}
	}
	if _, recent := c.cancelSent[scanID]; recent {
		return false
	}
	c.cancelSent[scanID] = now
	return true
}

// registerAgent makes conn the only connection of the agent.
func (s *Server) registerAgent(agentID string, conn *agentConn) {
	s.agentsMutex.Lock()
	older := s.agents[agentID]
	s.agents[agentID] = conn
	s.agentsMutex.Unlock()
	if older != nil {
		older.end(&streamError{code: codes.Aborted,
			reason: "a newer connection with the same agent ID replaced this one; give each host its own AGENT_ID"})
	}
	s.syncConnectedAgentsToValKey()
}

// unregisterAgent reports whether conn was still the agent's connection.
func (s *Server) unregisterAgent(agentID string, conn *agentConn) bool {
	s.agentsMutex.Lock()
	current := s.agents[agentID] == conn
	if current {
		delete(s.agents, agentID)
	}
	s.agentsMutex.Unlock()
	if current {
		s.syncConnectedAgentsToValKey()
	}
	return current
}

func (s *Server) agentConnection(agentID string) *agentConn {
	s.agentsMutex.RLock()
	defer s.agentsMutex.RUnlock()
	return s.agents[agentID]
}

// sendCommand sends a command and remembers it until its result arrives, also
// when it is unknown whether the agent received it.
func (s *Server) sendCommand(ctx context.Context, agentID string, conn *agentConn, cmd *pendingCommand) error {
	msg := commandMessage(cmd)
	return s.sendWithSlot(ctx, conn, func() error {
		if err := conn.track(cmd); err != nil {
			return err
		}
		if scanID := extractScanID(cmd.command); scanID != "" {
			s.noteScanDispatch(agentID, scanID)
		}
		if err := conn.stream.Send(msg); err != nil {
			conn.forget(cmd)
			return err
		}
		return nil
	})
}

func commandMessage(cmd *pendingCommand) *pb.ServerMessage {
	return &pb.ServerMessage{
		Id:      cmd.id,
		Type:    pb.MessageType_COMMAND,
		Payload: &pb.ServerMessage_Command{Command: &pb.CommandRequest{Command: cmd.command}},
	}
}

// maxRememberedScans is enough because only one scan is current at a time.
const maxRememberedScans = 8

type scanDispatch struct {
	scanID string
	agents map[string]bool
}

type agentScanKey struct{ agentID, scanID string }

// noteScanDispatch remembers which agents this process sent a scan to, also
// after they reconnect.
func (s *Server) noteScanDispatch(agentID, scanID string) {
	s.scansMutex.Lock()
	defer s.scansMutex.Unlock()
	for _, d := range s.scanDispatches {
		if d.scanID == scanID {
			d.agents[agentID] = true
			return
		}
	}
	s.scanDispatches = append(s.scanDispatches, scanDispatch{scanID, map[string]bool{agentID: true}})
	if len(s.scanDispatches) > maxRememberedScans {
		s.scanDispatches = append([]scanDispatch(nil), s.scanDispatches[1:]...)
	}
}

func (s *Server) dispatchedScan(agentID, scanID string) bool {
	s.scansMutex.Lock()
	defer s.scansMutex.Unlock()
	for _, d := range s.scanDispatches {
		if d.scanID == scanID {
			return d.agents[agentID]
		}
	}
	return false
}

// holdScan keeps the scan active for the agent while its result is being saved.
func (s *Server) holdScan(agentID, scanID string) (release func()) {
	key := agentScanKey{agentID, scanID}
	s.scansMutex.Lock()
	defer s.scansMutex.Unlock()
	if s.savingScans == nil {
		s.savingScans = make(map[agentScanKey]int)
	}
	s.savingScans[key]++
	return func() {
		s.scansMutex.Lock()
		defer s.scansMutex.Unlock()
		if s.savingScans[key]--; s.savingScans[key] == 0 {
			delete(s.savingScans, key)
		}
	}
}

// agentWorksOn reports whether the agent is connected and has the scan, or its
// result is being saved right now.
func (s *Server) agentWorksOn(agentID, scanID string) bool {
	s.scansMutex.Lock()
	saving := s.savingScans[agentScanKey{agentID, scanID}] > 0
	s.scansMutex.Unlock()
	if saving {
		return true
	}
	conn := s.agentConnection(agentID)
	return conn != nil && conn.hasScan(scanID)
}

type agentWork struct {
	agentID, scanID string
	conn            *agentConn
}

func (s *Server) connectedAgentWork() []agentWork {
	s.agentsMutex.RLock()
	defer s.agentsMutex.RUnlock()
	var work []agentWork
	for agentID, conn := range s.agents {
		for _, scanID := range conn.scans() {
			work = append(work, agentWork{agentID, scanID, conn})
		}
	}
	return work
}

// cancelAgentScan tells an agent to stop work whose outcome is already recorded.
func (s *Server) cancelAgentScan(work agentWork, reason string) error {
	ctx, cancel := context.WithTimeout(work.conn.ctx, s.effectiveNotifyTimeout())
	defer cancel()
	return s.sendOnStream(ctx, work.conn, &pb.ServerMessage{
		Id:         fmt.Sprintf("cancel-%d", time.Now().UnixNano()),
		Type:       pb.MessageType_CANCEL_SCAN,
		CancelScan: &pb.CancelScan{ScanId: work.scanID, Reason: reason},
	})
}

// ownsCommandID accepts only IDs this server gives to queue commands of that agent.
func ownsCommandID(agentID, commandID string) bool {
	suffix, ok := strings.CutPrefix(commandID, agentID+":")
	return ok && suffix != "" && len(suffix) <= 128
}

// agentsWorkingOn lists the agents for which agentWorksOn is true.
func (s *Server) agentsWorkingOn(scanID string) []string {
	var ids []string
	s.scansMutex.Lock()
	for key := range s.savingScans {
		if key.scanID == scanID {
			ids = append(ids, key.agentID)
		}
	}
	s.scansMutex.Unlock()
	for _, w := range s.connectedAgentWork() {
		if w.scanID == scanID {
			ids = append(ids, w.agentID)
		}
	}
	return ids
}
