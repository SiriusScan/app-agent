package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SiriusScan/app-agent/enrollment"
	valkey "github.com/valkey-io/valkey-go"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"

	"github.com/SiriusScan/app-agent/internal/config"
	"github.com/SiriusScan/app-agent/internal/store"
	pb "github.com/SiriusScan/app-agent/proto/hello"
	"github.com/SiriusScan/go-api/sirius/queue"
	goapistore "github.com/SiriusScan/go-api/sirius/store"
	// "github.com/sirius-project/app-agent/internal/valkey" // Commented out due to import error
)

// Define queue names (should match frontend)
const AGENT_COMMAND_QUEUE = "agent_commands"
const AGENT_RESPONSE_QUEUE = "agent_response"
const TERMINAL_RESPONSE_QUEUE = "terminal_response" // Keep for potential direct terminal responses if needed

// Command represents a command to be executed
type Command struct {
	Command       string `json:"command"`
	UserID        string `json:"user_id"`
	Timestamp     string `json:"timestamp"`
	ResponseQueue string `json:"response_queue"`
}

// CommandStatus represents the current status of a command
type CommandStatus struct {
	ID           string
	AgentID      string
	Command      string
	Status       string // "pending", "sent", "unknown", "completed", "failed"
	StartTime    time.Time
	CompleteTime time.Time
	Result       *pb.CommandResult
	Error        error
}

// CommandMessage represents a message received from the queue
type CommandMessage struct {
	Action    string   `json:"action,omitempty"` // For special actions like list_agents, initialize_session
	Command   string   `json:"command,omitempty"`
	AgentID   string   `json:"agentId,omitempty"`
	UserID    string   `json:"userId"`
	Timestamp string   `json:"timestamp"`
	SessionID string   `json:"sessionId,omitempty"` // Used for initialize_session
	Target    struct { // Use inline struct temporarily
		Type string `json:"type"`
		ID   string `json:"id"`
	} `json:"target,omitempty"`
	ResponseQueue string `json:"responseQueue,omitempty"`
	CorrelationID string `json:"correlationId,omitempty"`
	NoReply       bool   `json:"noReply,omitempty"`
}

// Response structure
type CommandResponse struct {
	Success bool   `json:"success"`
	Output  string `json:"output,omitempty"`
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"` // Generic message
	// CommandID names the stored output of an accepted command.
	CommandID string `json:"commandId,omitempty"`
	// OutcomeUnknown says that the agent may have received the command although
	// Success is false.
	OutcomeUnknown bool `json:"outcomeUnknown,omitempty"`
}

// Agent structure (assuming basic details)
type Agent struct {
	ID        string
	Name      string
	Status    string
	LastSeen  time.Time
	SessionID string // Track active session
	// Add other necessary fields like connection details
}

// Server implements the HelloService gRPC server
type Server struct {
	pb.UnimplementedHelloServiceServer
	logger  *zap.Logger
	config  *config.ServerConfig
	server  *grpc.Server
	logFile *os.File

	// Track connected agents and their streams
	agentsMutex        sync.RWMutex
	agents             map[string]*agentConn
	grpcDrainTimeout   time.Duration
	agentNotifyTimeout time.Duration // Optional per-agent notification send deadline (default 10s)

	// Track command status
	commandsMutex   sync.RWMutex
	commands        map[string]*CommandStatus
	commandOrder    []string // Oldest first, to bound commands
	commandSequence atomic.Uint64

	// Coordinated scans sent to agents and results being saved
	scansMutex     sync.Mutex
	scanDispatches []scanDispatch
	savingScans    map[agentScanKey]int

	savingResults resultBudget // results of all connections
	firstMessages firstMessageQueue

	// Work that Stop waits for
	backgroundMutex  sync.Mutex
	backgroundClosed bool
	background       sync.WaitGroup

	// connected_agents has a single writer, so an older list never replaces a newer one
	agentListMutex   sync.Mutex
	agentListWriting bool
	agentListChanged bool

	// Queue processing
	queueMutex  sync.Mutex
	queueCtx    context.Context
	queueCancel context.CancelFunc
	queueDone   chan struct{}
	// Optional per-server reply transport for isolated command-routing tests.
	commandReplyPublisher func(queueName, message string, private bool) error

	// Response storage
	responseStore store.ResponseStore

	// Optional overrides for tests; zero values use Valkey and the documented limits.
	scanState         scanStateStore
	writeAgentList    func(ctx context.Context, agentsJSON string) error
	lookupHost        func(ctx context.Context, host string) ([]string, error)
	resultRetryWindow time.Duration
	resultRetryDelay  time.Duration
	firstMessageLimit time.Duration

	// Template management
	templateManager       *ServerTemplateManager
	repositoryManager     *RepositoryManager
	syncQueueProcessor    *TemplateSyncQueueProcessor
	engineCommandConsumer *EngineCommandQueueProcessor
	valkeyClient          valkey.Client
	syncCtx               context.Context
	syncCancel            context.CancelFunc
	periodicSyncDone      <-chan struct{}

	// KVStore for agent token authentication
	kvStore goapistore.KVStore
	// Optional per-server generator for deterministic enrollment tests.
	agentTokenGenerator  func() (string, error)
	enrollmentAuthorizer enrollment.Authorizer
}

// NewServer creates a new HelloService server
func NewServer(cfg *config.ServerConfig, logger *zap.Logger) (*Server, error) {
	// Reject invalid transport settings before opening files or starting external services.
	if _, err := cfg.GRPCTransportCredentials(); err != nil {
		return nil, fmt.Errorf("invalid gRPC transport configuration: %w", err)
	}

	// Create a log file for command output
	logFile, err := os.OpenFile("server_commands.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		logger.Error("Failed to open log file", zap.Error(err))
		// Print to console as well
		fmt.Printf("Failed to open log file: %v\n", err)
	} else {
		fmt.Printf("Successfully opened log file: %s\n", "server_commands.log")
	}

	// Initialize response store
	responseStore, err := store.NewResponseStore()
	if err != nil {
		logger.Error("Failed to create response store", zap.Error(err))
		return nil, fmt.Errorf("failed to create response store: %w", err)
	}

	// Initialize ValKey client for template storage
	valkeyClient, err := NewValkeyClient(logger)
	if err != nil {
		logger.Warn("Failed to initialize ValKey client, templates will not be stored",
			zap.Error(err))
		valkeyClient = nil
	}

	// Initialize go-api KVStore for agent token auth
	kvStore, err := goapistore.NewValkeyStore()
	if err != nil {
		logger.Warn("Failed to create KVStore for agent auth, agent streams will be rejected",
			zap.Error(err))
	}

	syncCtx, syncCancel := context.WithCancel(context.Background())

	// Create server instance first
	server := &Server{
		logger:        logger,
		config:        cfg,
		logFile:       logFile,
		agents:        make(map[string]*agentConn),
		commands:      make(map[string]*CommandStatus),
		responseStore: responseStore,
		valkeyClient:  valkeyClient,
		kvStore:       kvStore,
		syncCtx:       syncCtx,
		syncCancel:    syncCancel,
	}

	// Initialize template manager with server reference
	// Note: RepoURL is now deprecated in favor of RepositoryManager
	templateConfig := &TemplateConfig{
		RepoURL:         "", // Deprecated: Now managed by RepositoryManager
		RepoPath:        "/var/sirius/template-repos/sirius-agent-modules",
		RepoBranch:      "main",
		RepoID:          "sirius-agent-modules",
		SyncInterval:    24 * time.Hour,
		MaxTemplateSize: 1024 * 1024, // 1MB
	}

	templateManager := NewServerTemplateManager(valkeyClient, logger, templateConfig, server)
	server.templateManager = templateManager
	logger.Info("Template manager initialized (legacy - will be replaced by RepositoryManager)")

	// Initialize repository manager for multi-repo support
	if valkeyClient != nil {
		repositoryManager := NewRepositoryManager(
			valkeyClient,
			logger,
			"/opt/sirius/agent-templates/repos",
			server,
		)
		server.repositoryManager = repositoryManager

		// Initialize default repository if none exist
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := repositoryManager.InitializeDefaultRepository(ctx); err != nil {
			logger.Warn("Failed to initialize default repository", zap.Error(err))
		}
		cancel()

		// Create and start sync queue processor
		syncQueueProcessor := NewTemplateSyncQueueProcessor(repositoryManager, logger)
		server.syncQueueProcessor = syncQueueProcessor
		if err := syncQueueProcessor.StartListening(); err != nil {
			logger.Error("Failed to start sync queue processor", zap.Error(err))
		} else {
			logger.Info("Template sync queue processor started")
		}

		// Defense-in-depth: also consume the legacy engine.commands queue
		// so any producer that still publishes "internal:template upload"
		// or "internal:template delete" there gets routed back into the
		// notify-agents path. Strictly redundant with PR 3's canonical
		// agent.template.sync.jobs flow when everything works; catches
		// future drift without noise.
		engineCmdConsumer := NewEngineCommandQueueProcessor(repositoryManager, logger)
		server.engineCommandConsumer = engineCmdConsumer
		if err := engineCmdConsumer.StartListening(); err != nil {
			logger.Error("Failed to start engine.commands consumer", zap.Error(err))
		} else {
			logger.Info("engine.commands consumer started")
		}

		// Perform initial sync of all repositories (startup behavior unchanged;
		// tied to server lifecycle context so Stop cancels in-flight git work).
		go func() {
			ctx, cancel := context.WithTimeout(server.syncCtx, 10*time.Minute)
			defer cancel()

			logger.Info("Performing initial repository sync")
			if err := repositoryManager.SyncAllRepositories(ctx); err != nil {
				logger.Error("Initial repository sync failed", zap.Error(err))
			} else {
				logger.Info("Initial repository sync completed successfully")
			}
		}()

		// Start periodic repository sync if enabled by configuration.
		server.startPeriodicRepositorySync()
	} else {
		logger.Warn("ValKey client not available, repository management disabled")
	}

	return server, nil
}

// Ping implements the Ping RPC method
func (s *Server) Ping(ctx context.Context, req *pb.PingRequest) (*pb.PingResponse, error) {
	agentID := req.AgentId
	s.agentsMutex.RLock()
	_, exists := s.agents[agentID] // Check if stream exists
	s.agentsMutex.RUnlock()

	if !exists {
		return nil, fmt.Errorf("agent %s not connected", agentID)
	}

	// If stream exists, agent is considered connected.
	s.logger.Info("Received ping from agent", zap.String("agent_id", agentID))
	return &pb.PingResponse{Message: "Pong"}, nil
}

// receiveFirst reads the message that says who the agent is. The sender is not
// authenticated yet, so time and the number of such connections are limited.
func (s *Server) receiveFirst(stream pb.HelloService_ConnectStreamServer) (*pb.AgentMessage, error) {
	place := s.firstMessages.enter(peerAddress(stream.Context()))
	defer s.firstMessages.leave(place)
	limit := s.firstMessageLimit
	if limit <= 0 {
		limit = defaultFirstMessageTimeout
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()

	type received struct {
		msg *pb.AgentMessage
		err error
	}
	first := make(chan received, 1)
	go func() {
		// Recv returns when this handler does, because that ends the stream.
		msg, err := stream.Recv()
		first <- received{msg, err}
	}()
	select {
	case in := <-first:
		return in.msg, in.err
	case <-timer.C:
		return nil, &streamError{code: codes.Unavailable, reason: "the agent did not send its first message in time"}
	case <-place.evicted:
		select {
		case in := <-first: // It arrived at the same moment.
			return in.msg, in.err
		default:
		}
		return nil, &streamError{code: codes.Unavailable, reason: "too many agents are connecting at once, try again later"}
	case <-s.stopping():
		return nil, &streamError{code: codes.Unavailable, reason: "the server is stopping"}
	}
}

// ConnectStream implements the bidirectional streaming RPC
func (s *Server) ConnectStream(stream pb.HelloService_ConnectStreamServer) error {
	var agentID string

	// Wait for the first message to get the agent ID
	msg, err := s.receiveFirst(stream)
	if err != nil {
		s.logger.Error("Failed to receive initial message", zap.Error(err))
		var refused *streamError
		if errors.As(err, &refused) {
			return err
		}
		return fmt.Errorf("failed to receive initial message: %w", err)
	}

	// Extract the agent ID from the message
	agentID = msg.AgentId
	if agentID == "" {
		s.logger.Error("Agent ID missing from initial message")
		return &streamError{code: codes.InvalidArgument, reason: "agent ID missing from initial message"}
	}

	s.logger.Info("Agent connected to stream", zap.String("agent_id", agentID))
	fmt.Printf("Agent connected to stream: %s\n", agentID)

	// Authentication must succeed before the stream is registered or welcomed.
	issuedToken, err := s.authenticateUntilStop(stream.Context(), agentID, msg.GetAuthToken(), msg.GetEnrollmentCredential())
	if err != nil {
		s.logger.Warn("Agent token authentication failed", zap.String("agent_id", agentID),
			zap.String("code", status.Code(err).String()), zap.Error(err))
		return err
	}

	conn := newAgentConn(stream)
	defer conn.end(nil)
	conn.noteHeartbeat(msg.GetHeartbeat())

	// Send welcome message - trigger initial status update/scan.
	// If a token was issued, include it so the agent can persist it.
	welcome := &pendingCommand{id: "welcome-status", command: "internal:status"}
	welcomeMsg := commandMessage(welcome)
	welcomeMsg.AuthToken = issuedToken // Non-empty only when a new token was generated.
	if err := conn.track(welcome); err != nil {
		return err
	}
	if err := s.sendOnStream(stream.Context(), conn, welcomeMsg); err != nil {
		s.logger.Error("Failed to send initial status command", zap.String("agent_id", agentID), zap.Error(err))
		return fmt.Errorf("failed to send initial status command: %w", err)
	}
	s.logger.Info("Sent initial status command to agent", zap.String("agent_id", agentID))

	s.registerAgent(agentID, conn)
	defer func() {
		if s.unregisterAgent(agentID, conn) {
			s.logger.Info("Agent disconnected from stream", zap.String("agent_id", agentID))
		} else {
			s.logger.Info("Agent stream replaced by newer connection, skipping cleanup",
				zap.String("agent_id", agentID))
		}
	}()

	// Recv cannot be interrupted, so it runs apart from the handler. It returns
	// when the handler does, because that ends the stream.
	type received struct {
		msg *pb.AgentMessage
		err error
	}
	incoming := make(chan received)
	go func() {
		for {
			msg, err := stream.Recv()
			select {
			case incoming <- received{msg, err}:
			case <-conn.ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	// Process incoming messages
	for {
		var in received
		select {
		case in = <-incoming:
		case <-s.stopping():
			return &streamError{code: codes.Unavailable, reason: "the server is stopping"}
		case <-conn.ctx.Done():
			err := context.Cause(conn.ctx)
			s.logger.Warn("Closing agent stream", zap.String("agent_id", agentID), zap.Error(err))
			return err
		}
		if in.err != nil {
			s.logger.Error("Error receiving message from agent",
				zap.String("agent_id", agentID),
				zap.Error(in.err))
			return fmt.Errorf("error receiving message from agent: %w", in.err)
		}

		// Process message based on type
		msg := in.msg
		switch msg.Type {
		case pb.MessageType_HEARTBEAT:
			s.handleHeartbeat(agentID, msg.GetHeartbeat(), conn)

		case pb.MessageType_RESULT:
			s.handleCommandResult(agentID, msg.GetResult(), conn)

		case pb.MessageType_TEMPLATE_SYNC_REQUEST:
			s.handleTemplateSyncRequest(agentID, msg.GetSyncRequest(), conn)

		default:
			s.logger.Warn("Received unknown message type",
				zap.String("agent_id", agentID),
				zap.Int32("message_type", int32(msg.Type)))
		}
	}
}

// handleHeartbeat processes heartbeat messages from agents
func (s *Server) handleHeartbeat(agentID string, heartbeat *pb.HeartbeatMessage, conn *agentConn) {
	if heartbeat == nil {
		s.logger.Warn("Received empty heartbeat", zap.String("agent_id", agentID))
		return
	}

	s.logger.Debug("Received heartbeat from agent",
		zap.String("agent_id", agentID),
		zap.Int64("timestamp", heartbeat.Timestamp),
		zap.Float64("cpu_usage", heartbeat.CpuUsage),
		zap.Float64("memory_usage", heartbeat.MemoryUsage))

	conn.noteHeartbeat(heartbeat)

	// Refresh connected_agents key TTL on heartbeat
	s.syncConnectedAgentsToValKey()
}

// sendCommandAcknowledgment sends an acknowledgment message back to the agent
func (s *Server) sendCommandAcknowledgment(agentID string, result *pb.CommandResult, conn *agentConn) {
	commandID := result.CommandId
	if commandID == "" {
		commandID = result.Command
	}
	ackMsg := &pb.ServerMessage{
		Id:   fmt.Sprintf("ack-%d", time.Now().Unix()),
		Type: pb.MessageType_ACKNOWLEDGMENT,
		Payload: &pb.ServerMessage_Acknowledgment{
			Acknowledgment: &pb.Acknowledgment{
				CommandId: commandID,
				Status:    "completed",
			},
		},
	}

	if err := s.sendOnStream(conn.ctx, conn, ackMsg); err != nil {
		s.logger.Error("Failed to send command acknowledgment",
			zap.String("agent_id", agentID),
			zap.Error(err))
	}
}

// handleTemplateSyncRequest processes template sync requests from agents
func (s *Server) handleTemplateSyncRequest(agentID string, syncReq *pb.TemplateSyncRequest, conn *agentConn) {
	if syncReq == nil {
		s.logger.Warn("Received nil template sync request", zap.String("agent_id", agentID))
		return
	}

	s.logger.Info("Processing template sync request",
		zap.String("agent_id", agentID),
		zap.Int64("last_sync", syncReq.LastSync))

	ctx := conn.ctx

	// Get templates for sync from template manager
	manifest, templates, err := s.templateManager.GetTemplatesForSync(ctx, syncReq.LastSync)
	if err != nil {
		s.logger.Error("Failed to get templates for sync",
			zap.String("agent_id", agentID),
			zap.Error(err))

		// Send an empty manifest so the agent doesn't hang waiting for a response
		errorManifest := &pb.ServerMessage{
			Id:   fmt.Sprintf("template-manifest-error-%d", time.Now().Unix()),
			Type: pb.MessageType_TEMPLATE_UPDATE,
			Payload: &pb.ServerMessage_TemplateUpdate{
				TemplateUpdate: &pb.TemplateUpdate{
					Manifest: &pb.TemplateManifest{
						Version:   "1.0.0",
						Updated:   time.Now().Unix(),
						Templates: make(map[string]*pb.TemplateMetadata),
						Statistics: &pb.TemplateStatistics{
							TotalTemplates:    0,
							StandardTemplates: 0,
							CustomTemplates:   0,
						},
					},
				},
			},
		}
		if sendErr := s.sendOnStream(ctx, conn, errorManifest); sendErr != nil {
			s.logger.Error("Failed to send error manifest to agent",
				zap.String("agent_id", agentID),
				zap.Error(sendErr))
		}
		return
	}

	s.logger.Info("Retrieved templates for sync",
		zap.String("agent_id", agentID),
		zap.Int("template_count", len(templates)))

	// Send manifest as first message (with empty template content)
	manifestMsg := &pb.ServerMessage{
		Id:   fmt.Sprintf("template-manifest-%d", time.Now().Unix()),
		Type: pb.MessageType_TEMPLATE_UPDATE,
		Payload: &pb.ServerMessage_TemplateUpdate{
			TemplateUpdate: &pb.TemplateUpdate{
				Manifest: manifest,
			},
		},
	}

	if err := s.sendOnStream(ctx, conn, manifestMsg); err != nil {
		s.logger.Error("Failed to send template manifest",
			zap.String("agent_id", agentID),
			zap.Error(err))
		return
	}

	s.logger.Info("Sent template manifest to agent",
		zap.String("agent_id", agentID))

	// Stream templates one-by-one
	successCount := 0
	errorCount := 0

	for _, template := range templates {
		templateMsg := &pb.ServerMessage{
			Id:   fmt.Sprintf("template-%s-%d", template.TemplateId, time.Now().Unix()),
			Type: pb.MessageType_TEMPLATE_UPDATE,
			Payload: &pb.ServerMessage_TemplateUpdate{
				TemplateUpdate: template,
			},
		}

		if err := s.sendOnStream(ctx, conn, templateMsg); err != nil {
			s.logger.Error("Failed to send template",
				zap.String("agent_id", agentID),
				zap.String("template_id", template.TemplateId),
				zap.Error(err))
			errorCount++
			continue
		}

		successCount++
		s.logger.Debug("Sent template to agent",
			zap.String("agent_id", agentID),
			zap.String("template_id", template.TemplateId))
	}

	s.logger.Info("Template sync completed",
		zap.String("agent_id", agentID),
		zap.Int("success", successCount),
		zap.Int("errors", errorCount))
}

// StartQueueProcessor starts listening for commands on the agent queue
func (s *Server) StartQueueProcessor(ctx context.Context) {
	s.logger.Info("Starting agent queue processor")
	queueCtx, queueCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.queueMutex.Lock()
	s.queueCtx = queueCtx
	s.queueCancel = queueCancel
	s.queueDone = done
	s.queueMutex.Unlock()

	go func() {
		defer close(done)
		queue.ListenWithRetry(queueCtx, AGENT_COMMAND_QUEUE, s.processQueueCommand)
		s.logger.Info("Agent queue processor stopped")
	}()
}

// handleListAgents returns connected IDs through the requested reply route.
func (s *Server) handleListAgents(cmd CommandMessage) {
	s.agentsMutex.RLock()
	agentIDs := make([]string, 0, len(s.agents))
	for id := range s.agents {
		agentIDs = append(agentIDs, id)
	}
	s.agentsMutex.RUnlock()

	s.replyToCommand(cmd, agentIDs)
	s.logger.Info("Sent agent list response", zap.Strings("agents", agentIDs))
}

// handleInitializeSession validates and confirms session start.
func (s *Server) handleInitializeSession(cmd CommandMessage) {
	s.agentsMutex.RLock()
	_, exists := s.agents[cmd.AgentID]
	s.agentsMutex.RUnlock()

	if !exists {
		s.logger.Warn("Initialize session failed: Agent not found", zap.String("agentId", cmd.AgentID))
		s.replyToCommand(cmd, CommandResponse{Success: false, Error: "Agent " + cmd.AgentID + " not found"})
		return
	}

	s.logger.Info("Initialized session for agent", zap.String("sessionId", cmd.SessionID), zap.String("agentId", cmd.AgentID))

	// Confirm using the same private/legacy/no-reply policy as other commands.
	s.replyToCommand(cmd, CommandResponse{Success: true, Message: "Session initialized successfully"})
}

// handleExecuteCommand forwards a command and acknowledges its dispatch result.
func (s *Server) handleExecuteCommand(cmd CommandMessage) {
	if cmd.Target.Type != "agent" || cmd.Target.ID == "" {
		s.logger.Error("Invalid target for agent command execution", zap.Any("target", cmd.Target))
		s.replyToCommand(cmd, CommandResponse{Success: false, Error: "Invalid target for agent command"})
		return
	}

	targetAgentID := cmd.Target.ID

	if refusal := s.refuseScanDispatch(targetAgentID, extractScanID(cmd.Command)); refusal != "" {
		s.logger.Warn("Refusing agent scan command", zap.String("agentId", targetAgentID), zap.String("reason", refusal))
		s.replyToCommand(cmd, CommandResponse{Success: false, Error: refusal})
		return
	}

	conn := s.agentConnection(targetAgentID)
	if conn == nil {
		s.logger.Warn("Execute command failed: Agent not connected via stream", zap.String("agentId", targetAgentID))
		s.replyToCommand(cmd, CommandResponse{Success: false, Error: "Agent " + targetAgentID + " not connected"})
		return
	}

	// The requester polls the output under this ID.
	commandID := targetAgentID + ":" + cmd.Timestamp
	if cmd.ResponseQueue != "" {
		commandID = targetAgentID + ":" + cmd.CorrelationID
	}

	s.logger.Info("Forwarding command to agent stream", zap.String("agentId", targetAgentID), zap.String("commandId", commandID), zap.String("command", cmd.Command))
	sendCtx, cancel := context.WithTimeout(context.Background(), s.effectiveNotifyTimeout())
	defer cancel()
	err := s.sendCommand(sendCtx, targetAgentID, conn, &pendingCommand{id: commandID, command: cmd.Command, stored: true})
	if errors.Is(err, errTooManyPending) {
		s.logger.Warn("Agent has too many unanswered commands", zap.String("agentId", targetAgentID))
		s.replyToCommand(cmd, CommandResponse{Success: false, Error: "Agent " + targetAgentID + " has too many unanswered commands. Try again later.", CommandID: commandID})
		return
	}
	if errors.Is(err, errSendOutcomeUnknown) {
		s.logger.Error("Agent may have received a command", zap.String("agentId", targetAgentID), zap.String("commandId", commandID), zap.Error(err))
		s.unregisterAgent(targetAgentID, conn)
		s.replyToCommand(cmd, CommandResponse{Success: false, OutcomeUnknown: true, CommandID: commandID,
			Error: "Agent " + targetAgentID + " stopped responding. The command may still have run. Check the agent before you send it again."})
		return
	}
	if err != nil {
		s.logger.Error("Failed to send command to agent stream", zap.String("agentId", targetAgentID), zap.Error(err))
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			conn.end(&streamError{code: codes.Unavailable, reason: "the server could not send on this connection", cause: err})
			s.unregisterAgent(targetAgentID, conn)
		}
		s.replyToCommand(cmd, CommandResponse{Success: false, Error: "Failed to forward command to agent", CommandID: commandID})
		return
	}
	// Acknowledge dispatch only after the stream accepts the command.
	s.replyToCommand(cmd, CommandResponse{Success: true, Message: "Command forwarded to agent", CommandID: commandID})
}

// refuseScanDispatch returns why a coordinated scan command must not run, or ""
// when it may. Commands can wait in the queue while the scan is reset or
// replaced. A failed read does not block the command.
func (s *Server) refuseScanDispatch(agentID, scanID string) string {
	kv := s.scanStateStore()
	if scanID == "" || kv == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), scanStateReadTimeout)
	defer cancel()
	raw, exists, err := kv.Get(ctx, "currentScan")
	if err != nil {
		s.logger.Warn("Could not check the scan before sending its command", zap.String("scan_id", scanID), zap.Error(err))
		return ""
	}
	if !exists {
		return "This scan was reset. Start a new scan."
	}
	_, scan, err := decodeCurrentScan(raw)
	if err != nil {
		s.logger.Error("Current scan is not valid", zap.String("scan_id", scanID), zap.Error(err))
		return "The stored scan is damaged. Start a new scan."
	}
	if scan.ID != scanID {
		return "A newer scan replaced this one. Start a new scan."
	}
	agent, ok := scan.SubScans["agent"]
	for _, state := range []string{scan.Status, agent.Status} {
		if state == "cancelling" || state == "cancelled" {
			return "This scan is being cancelled or was cancelled. Start a new scan."
		}
		if terminalScanStatus(state) {
			return "This scan has already ended. Start a new scan."
		}
	}
	if !ok || !agent.Enabled {
		return "This scan does not include agents. Start a new scan."
	}
	meta, err := decodeAgentMetadata(agent.Metadata)
	if err != nil {
		s.logger.Error("Agent list of the current scan is not valid", zap.String("scan_id", scanID), zap.Error(err))
		return "The stored scan is damaged. Start a new scan."
	}
	// An older UI adds the agents only after it has sent every command.
	if agent.Status != "dispatching" && !slices.Contains(meta.DispatchedAgents, agentID) {
		return "Agent " + agentID + " is not part of this scan. Start a new scan."
	}
	if row := agentRow(&meta, agentID); row != nil && (terminalScanStatus(row.Status) || row.Status == "cancelling") {
		return "Agent " + agentID + " has already ended its part of this scan. Start a new scan."
	}
	return ""
}

// sendSuccessResponse sends a generic success message to the specified queue
func (s *Server) sendSuccessResponse(queueName string, message string) {
	response := CommandResponse{
		Success: true,
		Message: message,
	}
	responseBytes, _ := json.Marshal(response)
	if err := queue.Send(queueName, string(responseBytes)); err != nil {
		s.logger.Error("Failed to send success response", zap.String("queue", queueName), zap.Error(err))
	}
}

// sendErrorResponse sends an error message to the specified queue
func (s *Server) sendErrorResponse(queueName string, errorMsg string) {
	response := CommandResponse{
		Success: false,
		Error:   errorMsg,
	}
	responseBytes, _ := json.Marshal(response)
	if err := queue.Send(queueName, string(responseBytes)); err != nil {
		s.logger.Error("Failed to send error response", zap.String("queue", queueName), zap.Error(err))
	}
}

// agentAuthUnaryInterceptor validates that the calling agent has an active,
// authenticated stream before allowing unary RPCs such as Ping.  If the
// KVStore is unavailable, the interceptor falls back to only checking
// that the agent has a registered stream (backward-compatible behaviour).
func (s *Server) agentAuthUnaryInterceptor(
	ctx context.Context,
	req interface{},
	info *grpc.UnaryServerInfo,
	handler grpc.UnaryHandler,
) (interface{}, error) {
	// Only intercept HelloService methods; allow reflection etc. through.
	if !strings.Contains(info.FullMethod, "HelloService") {
		return handler(ctx, req)
	}

	// Extract agent_id from PingRequest (currently the only unary RPC).
	type agentIDGetter interface{ GetAgentId() string }
	getter, ok := req.(agentIDGetter)
	if !ok {
		return handler(ctx, req) // Unknown request type — let the handler decide.
	}
	agentID := getter.GetAgentId()
	if agentID == "" {
		return nil, fmt.Errorf("agent_id is required")
	}

	// Check that the agent has an active stream (implies they already passed
	// stream-level token authentication).
	s.agentsMutex.RLock()
	_, connected := s.agents[agentID]
	s.agentsMutex.RUnlock()
	if !connected {
		return nil, fmt.Errorf("agent %s has no active stream — authenticate via ConnectStream first", agentID)
	}

	return handler(ctx, req)
}

const maxAgentMessageSize = 32 << 20

// streamOptions finds dead peers within 50 seconds and accepts agents that ping
// while idle, at most every 20 seconds.
func (s *Server) streamOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.UnaryInterceptor(s.agentAuthUnaryInterceptor),
		grpc.MaxRecvMsgSize(maxAgentMessageSize),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 20 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 20 * time.Second, PermitWithoutStream: true}),
	}
}

// Start starts the gRPC server and command processors
func (s *Server) Start() error {
	// Validate again before binding; never fall back to plaintext on a TLS error.
	creds, err := s.config.GRPCTransportCredentials()
	if err != nil {
		return fmt.Errorf("invalid gRPC transport configuration: %w", err)
	}
	if creds.Info().SecurityProtocol == "insecure" {
		s.logger.Warn("Using plaintext gRPC on loopback for local development; server identity is not verified")
	}
	s.server = grpc.NewServer(append(s.streamOptions(), grpc.Creds(creds))...)
	pb.RegisterHelloServiceServer(s.server, s)
	reflection.Register(s.server)

	// Create a context for the server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start the queue processor
	s.StartQueueProcessor(ctx)

	// End agent scans whose agents are gone
	s.startScanSupervisor(ctx)

	// Start command input processing
	go s.commandInputLoop()

	// Create listener
	lis, err := net.Listen("tcp", s.config.Address)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}

	s.logger.Info("Server listening",
		zap.String("address", s.config.Address))

	// Serve gRPC
	return s.server.Serve(lis)
}

// commandInputLoop reads commands from stdin and sends them to connected agents
func (s *Server) commandInputLoop() {
	scanner := bufio.NewScanner(os.Stdin)
	fmt.Println("\nAvailable commands:")
	fmt.Println("  <agent_id> <command>  - Send command to specific agent")
	fmt.Println("  list                  - Show connected agents")
	fmt.Println("  status [cmd_id]       - Show status of all or specific command")
	fmt.Println("  pending               - Show pending commands")
	fmt.Println("Press Ctrl+C to exit")
	fmt.Print("> ")

	for scanner.Scan() {
		input := scanner.Text()
		if input == "" {
			fmt.Print("> ")
			continue
		}

		parts := strings.Fields(input)
		if len(parts) == 0 {
			fmt.Print("> ")
			continue
		}

		switch parts[0] {
		case "list":
			s.listConnectedAgents()

		case "status":
			if len(parts) > 1 {
				// Show specific command status
				if cmd := s.GetCommandStatus(parts[1]); cmd != nil {
					fmt.Printf("Command ID: %s\n", cmd.ID)
					fmt.Printf("Agent: %s\n", cmd.AgentID)
					fmt.Printf("Command: %s\n", cmd.Command)
					fmt.Printf("Status: %s\n", cmd.Status)
					fmt.Printf("Start Time: %s\n", cmd.StartTime.Format(time.RFC3339))
					if cmd.CompleteTime != (time.Time{}) {
						fmt.Printf("Complete Time: %s\n", cmd.CompleteTime.Format(time.RFC3339))
					}
					if cmd.Error != nil {
						fmt.Printf("Error: %s\n", cmd.Error)
					}
				} else {
					fmt.Printf("Command %s not found\n", parts[1])
				}
			} else {
				// Show all command statuses
				s.commandsMutex.RLock()
				for _, cmd := range s.commands {
					fmt.Printf("Command ID: %s, Agent: %s, Status: %s\n",
						cmd.ID, cmd.AgentID, cmd.Status)
				}
				s.commandsMutex.RUnlock()
			}

		case "pending":
			pending := s.ListPendingCommands()
			if len(pending) == 0 {
				fmt.Println("No pending commands")
			} else {
				fmt.Println("Pending commands:")
				for _, cmd := range pending {
					fmt.Printf("ID: %s, Agent: %s, Command: %s, Status: %s\n",
						cmd.ID, cmd.AgentID, cmd.Command, cmd.Status)
				}
			}

		default:
			// Assume it's a command for an agent
			if len(parts) < 2 {
				fmt.Println("Invalid format. Use: <agent_id> <command>")
			} else {
				agentID := parts[0]
				command := strings.Join(parts[1:], " ")
				if err := s.SendCommandToAgent(agentID, command); err != nil {
					fmt.Printf("Error: %s\n", err)
				}
			}
		}

		fmt.Print("> ")
	}

	if err := scanner.Err(); err != nil {
		s.logger.Error("Error reading user input", zap.Error(err))
	}
}

// listConnectedAgents prints a list of all connected agents
func (s *Server) listConnectedAgents() {
	s.agentsMutex.RLock()
	defer s.agentsMutex.RUnlock()

	if len(s.agents) == 0 {
		fmt.Println("No agents connected")
		return
	}

	fmt.Println("Connected agents:")
	for agentID := range s.agents {
		fmt.Printf("- %s\n", agentID)
	}
}

// Stop gracefully stops the server
func (s *Server) Stop() {
	s.logger.Info("Stopping server")

	// Cancel queue processing
	s.queueMutex.Lock()
	queueCancel := s.queueCancel
	s.queueMutex.Unlock()
	if queueCancel != nil {
		queueCancel()
	}

	// Stop periodic and startup repository syncs
	if s.syncCancel != nil {
		s.syncCancel()
	}
	if s.periodicSyncDone != nil {
		<-s.periodicSyncDone
	}

	// Stop sync queue processor
	if s.syncQueueProcessor != nil {
		s.syncQueueProcessor.Stop()
	}

	// Stop legacy engine.commands consumer
	if s.engineCommandConsumer != nil {
		s.engineCommandConsumer.Stop()
	}

	// Stop the gRPC server
	if s.server != nil {
		timeout := s.grpcDrainTimeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		drained := make(chan struct{})
		go func() {
			s.server.GracefulStop()
			close(drained)
		}()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-drained:
		case <-timer.C:
			s.server.Stop()
		}
	}

	// Let results that are being saved finish, then refuse new work.
	s.backgroundMutex.Lock()
	s.backgroundClosed = true
	s.backgroundMutex.Unlock()
	saved := make(chan struct{})
	go func() {
		s.background.Wait()
		close(saved)
	}()
	select {
	case <-saved:
	case <-time.After(5 * time.Second):
		s.logger.Warn("Stopping before all command results were saved")
	}

	// Close the log file
	if s.logFile != nil {
		if err := s.logFile.Close(); err != nil {
			s.logger.Error("Failed to close log file", zap.Error(err))
		}
	}

	// Close the response store
	if s.responseStore != nil {
		if err := s.responseStore.Close(); err != nil {
			s.logger.Error("Failed to close response store", zap.Error(err))
		}
	}

	s.logger.Info("Server stopped")
}

const agentListWriteTimeout = 5 * time.Second

// syncConnectedAgentsToValKey writes the current list of connected agent IDs to ValKey
// so that the frontend can discover agents without going through RabbitMQ. It does
// not wait for the write; changes during a write cause one more write.
func (s *Server) syncConnectedAgentsToValKey() {
	write := s.writeAgentList
	if write == nil {
		if s.valkeyClient == nil {
			return
		}
		write = func(ctx context.Context, agentsJSON string) error {
			return s.valkeyClient.Do(ctx, s.valkeyClient.B().Set().Key("connected_agents").
				Value(agentsJSON).Ex(120*time.Second).Build()).Error()
		}
	}

	s.agentListMutex.Lock()
	defer s.agentListMutex.Unlock()
	s.agentListChanged = true
	if s.agentListWriting {
		return
	}
	s.agentListWriting = s.goBackground(func() {
		for {
			s.agentListMutex.Lock()
			if !s.agentListChanged {
				s.agentListWriting = false
				s.agentListMutex.Unlock()
				return
			}
			s.agentListChanged = false
			s.agentListMutex.Unlock()

			s.agentsMutex.RLock()
			agentIDs := make([]string, 0, len(s.agents))
			for id := range s.agents {
				agentIDs = append(agentIDs, id)
			}
			s.agentsMutex.RUnlock()
			agentsJSON, _ := json.Marshal(agentIDs)
			ctx, cancel := context.WithTimeout(context.Background(), agentListWriteTimeout)
			err := write(ctx, string(agentsJSON))
			cancel()
			if err != nil {
				s.logger.Warn("Failed to sync connected agents to ValKey", zap.Error(err))
			}
		}
	})
}

const defaultAgentNotifyTimeout = 10 * time.Second

func (s *Server) effectiveNotifyTimeout() time.Duration {
	if s.agentNotifyTimeout > 0 {
		return s.agentNotifyTimeout
	}
	return defaultAgentNotifyTimeout
}

// sendOnStream acquires the stream's send slot before starting a send. A
// cancelled caller leaves an in-flight Send holding the slot until it returns,
// and gets errSendOutcomeUnknown. A send that takes too long ends the connection.
func (s *Server) sendOnStream(ctx context.Context, conn *agentConn, msg *pb.ServerMessage) error {
	return s.sendWithSlot(ctx, conn, func() error { return conn.stream.Send(msg) })
}

func (s *Server) sendWithSlot(ctx context.Context, conn *agentConn, send func() error) error {
	streamCtx := conn.stream.Context()
	var serverDone <-chan struct{}
	if s.syncCtx != nil {
		serverDone = s.syncCtx.Done()
	}

	select {
	case conn.sendSlot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-streamCtx.Done():
		return streamCtx.Err()
	case <-serverDone:
		return s.syncCtx.Err()
	}

	// Cancellation may race with slot acquisition.
	for _, err := range []error{ctx.Err(), streamCtx.Err(), s.stopErr()} {
		if err != nil {
			<-conn.sendSlot
			return err
		}
	}

	sendResult := make(chan error, 1)
	go func() {
		defer func() { <-conn.sendSlot }()
		sendResult <- send()
	}()

	var cause error
	select {
	case err := <-sendResult:
		return err
	case <-ctx.Done():
		cause = ctx.Err()
	case <-streamCtx.Done():
		cause = streamCtx.Err()
	case <-serverDone:
		cause = s.syncCtx.Err()
	}
	select {
	case err := <-sendResult:
		return err
	default:
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		// The agent does not read. Nothing else can be sent until this send returns.
		conn.end(&streamError{code: codes.Unavailable, reason: "the server could not send on this connection in time", cause: cause})
	}
	return fmt.Errorf("%w: %w", errSendOutcomeUnknown, cause)
}

func (s *Server) stopErr() error {
	if s.syncCtx == nil {
		return nil
	}
	return s.syncCtx.Err()
}

// SendCommandToAgent sends a command to a specific agent
func (s *Server) SendCommandToAgent(agentID, command string) error {
	return s.SendCommandToAgentContext(context.Background(), agentID, command)
}

// SendCommandToAgentContext sends a command to a specific agent with per-stream
// send serialization, a bounded deadline, and cancellation on ctx or server
// shutdown so a stalled agent cannot block repository locks or Server.Stop.
func (s *Server) SendCommandToAgentContext(ctx context.Context, agentID, command string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.syncCtx != nil {
		if err := s.syncCtx.Err(); err != nil {
			return err
		}
	}

	conn := s.agentConnection(agentID)
	if conn == nil {
		s.logger.Error("Agent not connected", zap.String("agent_id", agentID))
		return fmt.Errorf("agent %s not connected", agentID)
	}

	// Generate command ID
	cmdID := fmt.Sprintf("cmd-%d-%d", time.Now().UnixNano(), s.commandSequence.Add(1))

	// Create command status
	cmdStatus := &CommandStatus{
		ID:        cmdID,
		AgentID:   agentID,
		Command:   command,
		Status:    "pending",
		StartTime: time.Now(),
	}

	s.recordCommand(cmdStatus)

	// Send the command with a bounded deadline observing ctx and server shutdown.
	s.logger.Info("Sending command to agent",
		zap.String("command_id", cmdID),
		zap.String("agent_id", agentID),
		zap.String("command", command))

	sendCtx, cancel := context.WithTimeout(ctx, s.effectiveNotifyTimeout())
	defer cancel()

	if sendErr := s.sendCommand(sendCtx, agentID, conn, &pendingCommand{id: cmdID, command: command}); sendErr != nil {
		s.logger.Warn("Failed to send command to agent",
			zap.String("command_id", cmdID),
			zap.String("agent_id", agentID),
			zap.String("command", command),
			zap.Error(sendErr))

		// Update command status
		s.commandsMutex.Lock()
		if errors.Is(sendErr, errSendOutcomeUnknown) {
			if cmdStatus.Status == "pending" { // The result may already be here.
				cmdStatus.Status, cmdStatus.Error = "unknown", sendErr
			}
		} else {
			cmdStatus.Status, cmdStatus.Error = "failed", sendErr
		}
		s.commandsMutex.Unlock()

		return fmt.Errorf("failed to send command: %w", sendErr)
	}

	// Update command status
	s.commandsMutex.Lock()
	if cmdStatus.Status == "pending" { // The result may already be here.
		cmdStatus.Status = "sent"
	}
	s.commandsMutex.Unlock()

	// Log to file
	if s.logFile != nil {
		fmt.Fprintf(s.logFile, "[%s] Sending command '%s' (ID: %s) to agent %s\n",
			time.Now().Format(time.RFC3339), command, cmdID, agentID)
	}

	return nil
}

// GetCommandStatus returns the status of a command
func (s *Server) GetCommandStatus(cmdID string) *CommandStatus {
	s.commandsMutex.RLock()
	defer s.commandsMutex.RUnlock()
	entry, ok := s.commands[cmdID]
	if !ok {
		return nil
	}
	snapshot := *entry
	return &snapshot
}

// ListPendingCommands returns a list of pending commands
func (s *Server) ListPendingCommands() []*CommandStatus {
	s.commandsMutex.RLock()
	defer s.commandsMutex.RUnlock()

	var pending []*CommandStatus
	for _, cmd := range s.commands {
		if cmd.Status == "pending" || cmd.Status == "sent" {
			snapshot := *cmd
			pending = append(pending, &snapshot)
		}
	}
	return pending
}

// extractScanID extracts the --scan-id value from a command string
func extractScanID(command string) string {
	parts := strings.Fields(command)
	for _, part := range parts {
		if strings.HasPrefix(part, "--scan-id=") {
			return strings.TrimPrefix(part, "--scan-id=")
		}
	}
	return ""
}

// AgentSubScanMetadata is the agent-specific metadata stored in SubScan.Metadata
type AgentSubScanMetadata struct {
	Mode             string             `json:"mode,omitempty"`
	DispatchedAgents []string           `json:"dispatched_agents"`
	AgentStatuses    []AgentStatusEntry `json:"agent_statuses"`
}

type AgentStatusEntry struct {
	AgentID              string `json:"agent_id"`
	Status               string `json:"status"`
	StartedAt            string `json:"started_at,omitempty"`
	CompletedAt          string `json:"completed_at,omitempty"`
	HostsFound           int    `json:"hosts_found"`
	VulnerabilitiesFound int    `json:"vulnerabilities_found"`
	Error                string `json:"error,omitempty"`
}

// AgentScanOutputEntry represents the JSON output from an agent template scan
type AgentScanOutputEntry struct {
	Summary *AgentScanSummaryEntry `json:"summary,omitempty"`
	Results []AgentTemplateResult  `json:"results,omitempty"`
}

// AgentScanSummaryEntry is the scan summary from agent output
type AgentScanSummaryEntry struct {
	TotalTemplates  int    `json:"total_templates"`
	Matched         int    `json:"matched"`
	NotMatched      int    `json:"not_matched"`
	Errors          int    `json:"errors"`
	ExecutionTimeMs int64  `json:"execution_time_ms"`
	Host            string `json:"host,omitempty"`
	PrimaryIP       string `json:"primary_ip,omitempty"`
}

// AgentTemplateResult is a single template result from agent output
type AgentTemplateResult struct {
	TemplateID      string   `json:"template_id"`
	TemplateName    string   `json:"template_name,omitempty"`
	VulnerabilityID string   `json:"vulnerability_id,omitempty"`
	Description     string   `json:"description,omitempty"`
	Severity        string   `json:"severity,omitempty"`
	RiskScore       float64  `json:"risk_score"`
	CVE             []string `json:"cve,omitempty"`
	Matched         bool     `json:"matched"`
	Host            string   `json:"host,omitempty"`
	Errors          []string `json:"errors,omitempty"`
}

// isConcreteHostIP returns true only for a single IPv4/IPv6 address string (not CIDR, range, or hostname).
func isConcreteHostIP(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.Contains(s, "/") || strings.Contains(s, "-") {
		return false
	}
	return net.ParseIP(s) != nil
}

// primaryIPMatchesTarget reports whether a concrete primary IP falls under a scan target
// (exact match for single-IP targets, or membership for CIDR targets).
func primaryIPMatchesTarget(primary, target string) bool {
	primary = strings.TrimSpace(primary)
	target = strings.TrimSpace(target)
	if primary == "" || target == "" || !isConcreteHostIP(primary) {
		return false
	}
	if isConcreteHostIP(target) {
		return primary == target
	}
	if _, ipNet, err := net.ParseCIDR(target); err == nil {
		ip := net.ParseIP(primary)
		return ip != nil && ipNet.Contains(ip)
	}
	return false
}

// agentIPMatchesTarget checks whether a resolved IP string matches a target (exact or CIDR).
func agentIPMatchesTarget(ipStr, target string) bool {
	ipStr = strings.TrimSpace(ipStr)
	target = strings.TrimSpace(target)
	if ipStr == "" || target == "" || !isConcreteHostIP(ipStr) {
		return false
	}
	return primaryIPMatchesTarget(ipStr, target)
}

func appendUniqueString(slice []string, s string) []string {
	if s == "" {
		return slice
	}
	for _, x := range slice {
		if x == s {
			return slice
		}
	}
	return append(slice, s)
}

func buildAgentClaimedIPs(scanResult *goapistore.ScanResult) map[string]bool {
	claimedIPs := make(map[string]bool)
	for _, h := range scanResult.Hosts {
		for _, src := range h.Sources {
			if src == "agent" && isConcreteHostIP(h.IP) {
				claimedIPs[h.IP] = true
				break
			}
		}
	}
	return claimedIPs
}

// knownAgentHostIP applies the strategies of resolveAgentHostIP that come before
// DNS, and says what matched.
func knownAgentHostIP(agentID, agentHostname, agentPrimaryIP string, scanResult *goapistore.ScanResult) (string, string) {
	// Strategy 1: Primary IP vs targets (supports CIDR targets)
	if isConcreteHostIP(agentPrimaryIP) {
		for _, target := range scanResult.Targets {
			if primaryIPMatchesTarget(agentPrimaryIP, target) {
				return agentPrimaryIP, "primary IP"
			}
		}
	}
	// Strategy 2: Hostname against existing host entries (require concrete IP)
	if agentHostname != "" {
		for _, h := range scanResult.Hosts {
			if isConcreteHostIP(h.IP) && h.Hostname == agentHostname {
				return h.IP, "hostname"
			}
		}
	}
	// Strategy 3: Agent ID as concrete IP matching a target
	if isConcreteHostIP(agentID) {
		for _, target := range scanResult.Targets {
			if primaryIPMatchesTarget(agentID, target) {
				return agentID, "agent ID"
			}
		}
	}
	return "", ""
}

// hostLookupTimeout bounds the DNS lookups for one result, which run at the same time.
const hostLookupTimeout = time.Second

// agentLookup is what DNS says about an agent's names.
type agentLookup struct {
	addresses []string
	// uncertain says that DNS gave no answer for a name. That is not the same as
	// an answer that the name does not exist.
	uncertain bool
	// retry says that DNS may answer later.
	retry bool
}

// lookupFailure says whether DNS left it open if a name exists, and whether asking
// again can help. Many resolvers, such as systemd-resolved, always report a server
// failure for a name without a dot that they do not know, so that is no outage.
func lookupFailure(name string, err error) (uncertain, retry bool) {
	if err == nil {
		return false, false
	}
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) {
		return true, true
	}
	if dnsErr.IsNotFound {
		return false, false
	}
	return true, strings.Contains(name, ".") || dnsErr.Err != "server misbehaving"
}

// agentAddresses resolves the agent's names when only DNS can match it to a scan
// target. It must run before the scan is updated: a slow lookup between read and
// write would make the update lose to other writers.
func (s *Server) agentAddresses(ctx context.Context, kv scanStateStore, agentID, scanID, agentHostname, agentPrimaryIP string) (agentLookup, error) {
	raw, exists, err := kv.Get(ctx, "currentScan")
	if err != nil {
		return agentLookup{}, fmt.Errorf("read currentScan: %w: %w", errScanStoreUnavailable, err)
	}
	if !exists {
		return agentLookup{}, nil
	}
	_, scan, err := decodeCurrentScan(raw)
	if err != nil {
		return agentLookup{}, err
	}
	if scan.ID != scanID || terminalScanStatus(scan.Status) || len(scan.Targets) == 0 {
		return agentLookup{}, nil
	}
	if ip, _ := knownAgentHostIP(agentID, agentHostname, agentPrimaryIP, scan); ip != "" {
		return agentLookup{}, nil
	}

	lookup := s.lookupHost
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	ctx, cancel := context.WithTimeout(ctx, hostLookupTimeout)
	defer cancel()
	var names []string
	if agentHostname != "" {
		names = append(names, agentHostname)
	}
	if agentID != agentHostname && !isConcreteHostIP(agentID) {
		names = append(names, agentID)
	}
	found := make([][]string, len(names))
	uncertain, retry := make([]bool, len(names)), make([]bool, len(names))
	var lookups sync.WaitGroup
	for i, name := range names {
		lookups.Add(1)
		go func() {
			defer lookups.Done()
			addresses, err := lookup(ctx, name)
			uncertain[i], retry[i] = lookupFailure(name, err)
			found[i] = addresses
		}()
	}
	lookups.Wait()
	return agentLookup{addresses: slices.Concat(found...), uncertain: slices.Contains(uncertain, true),
		retry: slices.Contains(retry, true)}, nil
}

// resolveAgentHostIP determines the correct target IP for an agent that reported scan results.
// It never returns CIDR/range strings — only a concrete IP or empty string if unresolved.
// Priority order:
//  1. Primary IP matches a scan target (exact or CIDR membership)
//  2. Hostname matches an existing host entry with a concrete IP
//  3. Agent ID is a concrete IP and matches a target
//     4–5. DNS-resolve hostname / agent ID and match targets
//  6. First existing scan host with concrete IP not yet claimed by another agent
//  7. First concrete single-IP scan target not yet claimed
//  8. Primary IP if concrete (last resort)
//  9. Empty string — caller must not create a fake host row
//
// Strategies 4 and 5 use the addresses that agentAddresses looked up before.
// Strategies 6 and 7 are guesses, so they are skipped when DNS gave no answer:
// the findings could end up on another machine.
func (s *Server) resolveAgentHostIP(agentID, agentHostname, agentPrimaryIP string, dns agentLookup, scanResult *goapistore.ScanResult) string {
	claimedIPs := buildAgentClaimedIPs(scanResult)

	if ip, match := knownAgentHostIP(agentID, agentHostname, agentPrimaryIP, scanResult); ip != "" {
		s.logger.Info("Matched agent to scan by "+match,
			zap.String("agent_id", agentID),
			zap.String("hostname", agentHostname),
			zap.String("host_ip", ip))
		return ip
	}

	// Strategies 4 and 5: resolved addresses of hostname and agent ID
	for _, ip := range dns.addresses {
		for _, target := range scanResult.Targets {
			if agentIPMatchesTarget(ip, target) {
				s.logger.Info("Resolved agent name to target IP via DNS",
					zap.String("agent_id", agentID),
					zap.String("hostname", agentHostname),
					zap.String("resolved_ip", ip))
				return ip
			}
		}
	}

	// Strategy 6: First existing host with concrete IP not yet claimed by another agent
	for _, h := range scanResult.Hosts {
		if dns.uncertain || !isConcreteHostIP(h.IP) || claimedIPs[h.IP] {
			continue
		}
		s.logger.Info("Using first unclaimed discovered host for agent",
			zap.String("agent_id", agentID),
			zap.String("host_ip", h.IP))
		return h.IP
	}

	// Strategy 7: First concrete single-IP target not yet claimed
	for _, target := range scanResult.Targets {
		if dns.uncertain || !isConcreteHostIP(target) || claimedIPs[target] {
			continue
		}
		s.logger.Info("Using first unclaimed concrete scan target for agent",
			zap.String("agent_id", agentID),
			zap.String("target_ip", target))
		return target
	}

	// Strategy 8: Last resort — primary IP if concrete (may be outside stated targets)
	if agentPrimaryIP != "" && isConcreteHostIP(agentPrimaryIP) {
		s.logger.Warn("Could not align primary IP to targets; using primary IP as host key",
			zap.String("agent_id", agentID),
			zap.String("primary_ip", agentPrimaryIP))
		return agentPrimaryIP
	}

	s.logger.Warn("Could not resolve agent to a concrete host IP; skipping host/vuln merge for this result",
		zap.String("agent_id", agentID),
		zap.String("hostname", agentHostname),
		zap.String("primary_ip", agentPrimaryIP),
		zap.Bool("dns_gave_no_answer", dns.uncertain))
	return ""
}

// appendAgentVulnerabilitiesDeduped appends agent vulnerabilities keyed by (host_id, vuln id, agent_id).
func appendAgentVulnerabilitiesDeduped(
	existing []goapistore.VulnerabilitySummary,
	newOnes []goapistore.VulnerabilitySummary,
	hostIP, agentID string,
) ([]goapistore.VulnerabilitySummary, int) {
	keys := make(map[string]struct{})
	for _, v := range existing {
		if v.ScanSource != "agent" {
			continue
		}
		keys[fmt.Sprintf("%s|%s|%s", v.HostID, v.ID, v.AgentID)] = struct{}{}
	}
	added := 0
	for i := range newOnes {
		newOnes[i].HostID = hostIP
		key := fmt.Sprintf("%s|%s|%s", hostIP, newOnes[i].ID, agentID)
		if _, dup := keys[key]; dup {
			continue
		}
		keys[key] = struct{}{}
		existing = append(existing, newOnes[i])
		added++
	}
	return existing, added
}

// base64Decode decodes a base64-encoded string
func base64Decode(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}

// base64Encode encodes bytes to base64
func base64Encode(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

// startPeriodicRepositorySync starts the periodic repository sync loop when
// enabled by AGENT_TEMPLATE_AUTO_SYNC and AGENT_TEMPLATE_SYNC_INTERVAL.
func (s *Server) startPeriodicRepositorySync() bool {
	if s.repositoryManager == nil {
		return false
	}
	if s.syncCtx == nil {
		s.syncCtx, s.syncCancel = context.WithCancel(context.Background())
	}

	interval, enabled, warn := s.config.TemplateSyncSchedule()
	if warn != "" {
		s.logger.Warn(warn)
	}
	if !enabled || interval <= 0 {
		s.logger.Info("Periodic template repository sync disabled",
			zap.Bool("auto_sync", enabled),
			zap.Duration("interval", interval))
		return false
	}

	s.periodicSyncDone = s.repositoryManager.StartPeriodicSync(s.syncCtx, interval)
	return true
}
