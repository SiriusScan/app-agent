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
	"strings"
	"sync"
	"time"

	"github.com/SiriusScan/app-agent/enrollment"
	"github.com/SiriusScan/app-agent/internal/debugtrace"
	valkey "github.com/valkey-io/valkey-go"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	"github.com/SiriusScan/app-agent/internal/command"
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
	Status       string // "pending", "sent", "completed", "failed"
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

type agentConn struct {
	stream   pb.HelloService_ConnectStreamServer
	sendSlot chan struct{}
}

func newAgentConn(stream pb.HelloService_ConnectStreamServer) *agentConn {
	return &agentConn{stream: stream, sendSlot: make(chan struct{}, 1)}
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
	commandsMutex sync.RWMutex
	commands      map[string]*CommandStatus

	// Queue processing
	queueCtx    context.Context
	queueCancel context.CancelFunc
	// Optional per-server reply transport for isolated command-routing tests.
	commandReplyPublisher func(queueName, message string, private bool) error

	// Response storage
	responseStore store.ResponseStore

	// Map to correlate command string with unique command ID for queue commands
	pendingCommandsMutex sync.Mutex
	pendingCommands      map[string]string // Key: agentID:commandString, Value: agentID:timestampID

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
		logger:          logger,
		config:          cfg,
		logFile:         logFile,
		agents:          make(map[string]*agentConn),
		commands:        make(map[string]*CommandStatus),
		responseStore:   responseStore,
		valkeyClient:    valkeyClient,
		pendingCommands: make(map[string]string),
		kvStore:         kvStore,
		syncCtx:         syncCtx,
		syncCancel:      syncCancel,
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

// ConnectStream implements the bidirectional streaming RPC
func (s *Server) ConnectStream(stream pb.HelloService_ConnectStreamServer) error {
	var agentID string

	// Wait for the first message to get the agent ID
	msg, err := stream.Recv()
	if err != nil {
		s.logger.Error("Failed to receive initial message", zap.Error(err))
		return fmt.Errorf("failed to receive initial message: %w", err)
	}

	// Extract the agent ID from the message
	agentID = msg.AgentId
	if agentID == "" {
		s.logger.Error("Agent ID missing from initial message")
		return fmt.Errorf("agent ID missing from initial message")
	}

	s.logger.Info("Agent connected to stream", zap.String("agent_id", agentID))
	fmt.Printf("Agent connected to stream: %s\n", agentID)

	// Authentication must succeed before the stream is registered or welcomed.
	issuedToken, err := s.authenticateAgent(stream.Context(), agentID, msg.GetAuthToken(), msg.GetEnrollmentCredential())
	if err != nil {
		s.logger.Warn("Agent token authentication failed", zap.String("agent_id", agentID), zap.Error(err))
		return fmt.Errorf("agent token authentication failed: %w", err)
	}

	conn := newAgentConn(stream)
	// Send welcome message - trigger initial status update/scan.
	// If a token was issued, include it so the agent can persist it.
	welcomeMsg := &pb.ServerMessage{
		Id:   "welcome-status",
		Type: pb.MessageType_COMMAND,
		Payload: &pb.ServerMessage_Command{
			Command: &pb.CommandRequest{
				Command: "internal:status",
			},
		},
		AuthToken: issuedToken, // Non-empty only when a new token was generated.
	}

	if err := s.sendOnStream(stream.Context(), conn, welcomeMsg); err != nil {
		s.logger.Error("Failed to send initial status command", zap.String("agent_id", agentID), zap.Error(err))
		return fmt.Errorf("failed to send initial status command: %w", err)
	}
	s.logger.Info("Sent initial status command to agent", zap.String("agent_id", agentID))

	// Register the agent
	s.agentsMutex.Lock()
	s.agents[agentID] = conn
	s.agentsMutex.Unlock()
	s.syncConnectedAgentsToValKey()

	// Cleanup when the function exits - only remove if THIS stream is still registered
	defer func() {
		s.agentsMutex.Lock()
		if s.agents[agentID] == conn {
			delete(s.agents, agentID)
			s.logger.Info("Agent disconnected from stream", zap.String("agent_id", agentID))
		} else {
			s.logger.Info("Agent stream replaced by newer connection, skipping cleanup",
				zap.String("agent_id", agentID))
		}
		s.agentsMutex.Unlock()
		s.syncConnectedAgentsToValKey()
	}()

	// Process incoming messages
	for {
		msg, err := stream.Recv()
		if err != nil {
			s.logger.Error("Error receiving message from agent",
				zap.String("agent_id", agentID),
				zap.Error(err))
			return fmt.Errorf("error receiving message from agent: %w", err)
		}

		// Process message based on type
		switch msg.Type {
		case pb.MessageType_HEARTBEAT:
			s.handleHeartbeat(agentID, msg.GetHeartbeat())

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
func (s *Server) handleHeartbeat(agentID string, heartbeat *pb.HeartbeatMessage) {
	if heartbeat == nil {
		s.logger.Warn("Received empty heartbeat", zap.String("agent_id", agentID))
		return
	}

	s.logger.Debug("Received heartbeat from agent",
		zap.String("agent_id", agentID),
		zap.Int64("timestamp", heartbeat.Timestamp),
		zap.Float64("cpu_usage", heartbeat.CpuUsage),
		zap.Float64("memory_usage", heartbeat.MemoryUsage))

	// Refresh connected_agents key TTL on heartbeat
	s.syncConnectedAgentsToValKey()
}

// handleCommandResult processes command result messages from agents
func (s *Server) handleCommandResult(agentID string, result *pb.CommandResult, conn *agentConn) {
	if result == nil {
		s.logger.Warn("Received empty command result", zap.String("agent_id", agentID))
		return
	}

	// Look up the original command ID (agentID:timestamp) using agentID and command string
	pendingKey := agentID + ":" + result.Command
	s.pendingCommandsMutex.Lock()
	commandID, found := s.pendingCommands[pendingKey]
	if found {
		delete(s.pendingCommands, pendingKey) // Remove entry once processed
	}
	s.pendingCommandsMutex.Unlock()

	if !found {
		// If not found, check if it's the initial status command
		if result.Command == "internal:status" {
			s.logger.Info("Received result for initial 'internal:status' command",
				zap.String("agent_id", agentID),
				zap.Int32("exit_code", result.ExitCode))
			// Optionally process/log the result.Output here if needed
			// Don't store in ResponseStore as there's no queue command ID
			s.sendCommandAcknowledgment(agentID, result, conn)
			return // Handled, exit function
		}

		// If not found and not the initial status command, log the warning
		s.logger.Warn("Could not find pending command mapping for result",
			zap.String("lookup_key", pendingKey),
			zap.String("agent_id", agentID),
			zap.String("command", result.Command))
		// Optionally, could attempt the old s.commands lookup here as a fallback if needed
		// Send acknowledgment even if not found, agent did its job
		s.sendCommandAcknowledgment(agentID, result, conn)
		return // Cannot proceed with storage
	}

	// Create and store command response using the retrieved commandID
	response := command.NewCommandResponse(commandID, agentID, result.Command)
	if result.ExitCode == 0 {
		response.SetCompleted(result.Output, int(result.ExitCode))
	} else {
		if result.Error != "" {
			response.SetFailed(fmt.Errorf("%s", result.Error))
		} else {
			response.SetFailed(fmt.Errorf("command failed with exit code %d", result.ExitCode))
		}
	}

	// Store the response
	ctx := context.Background()
	if err := s.responseStore.Store(ctx, response); err != nil {
		s.logger.Error("Failed to store command response",
			zap.String("command_id", commandID),
			zap.String("agent_id", agentID),
			zap.Error(err))
	} else {
		// Add explicit nil check before logging and calling GenerateKey
		if response == nil {
			s.logger.Error("BUG: CommandResponse object is nil before logging storage success",
				zap.String("command_id", commandID),
				zap.String("agent_id", agentID))
			return // Avoid panic
		}
		s.logger.Info("Stored command response",
			zap.String("command_id", commandID),
			zap.String("key", response.GenerateKey()), // Log the key used for storage
			zap.String("agent_id", agentID))
	}

	s.logger.Info("Received command result from agent",
		zap.String("agent_id", agentID),
		zap.String("command", result.Command),
		zap.Int32("exit_code", result.ExitCode),
		zap.Int64("execution_time", result.ExecutionTime))

	// Check if this is a coordinated scan result (contains --scan-id)
	if scanID := extractScanID(result.Command); scanID != "" {
		s.logger.Info("Coordinated scan result detected, merging into currentScan",
			zap.String("scan_id", scanID),
			zap.String("agent_id", agentID))
		go s.mergeAgentScanResults(agentID, scanID, result)
	}

	// Print to stdout
	fmt.Printf("\n===== COMMAND EXECUTION RESULT =====\n")
	fmt.Printf("Agent: %s\n", agentID)
	fmt.Printf("Command: %s\n", result.Command)
	fmt.Printf("Exit Code: %d\n", result.ExitCode)
	fmt.Printf("Execution Time: %dms\n", result.ExecutionTime)
	fmt.Printf("==================================\n\n")
	fmt.Printf("Output:\n%s\n", result.Output)
	if result.Error != "" {
		fmt.Printf("Error:\n%s\n", result.Error)
	}
	fmt.Printf("\n==================================\n")

	// Log to file
	if s.logFile != nil {
		timestamp := fmt.Sprintf("[%s] ", time.Now().Format(time.RFC3339))
		header := "\n===== COMMAND EXECUTION RESULT =====\n"
		agentLine := fmt.Sprintf("Agent: %s\n", agentID)
		commandLine := fmt.Sprintf("Command: %s\n", result.Command)
		exitCodeLine := fmt.Sprintf("Exit Code: %d\n", result.ExitCode)
		executionTimeLine := fmt.Sprintf("Execution Time: %dms\n", result.ExecutionTime)
		separator := "==================================\n\n"
		outputPrefix := "Output:\n"
		output := result.Output

		var errorSection string
		if result.Error != "" {
			errorSection = "\nError:\n" + result.Error + "\n"
		}

		footer := "\n==================================\n"

		fmt.Fprintf(s.logFile, "%s%s%s%s%s%s%s%s%s%s%s%s",
			timestamp, header, agentLine, commandLine, exitCodeLine, executionTimeLine,
			separator, outputPrefix, output, errorSection, footer, "\n")

		fmt.Printf("Command output logged to %s\n", "server_commands.log")
	}

	// Send acknowledgment back to the agent
	s.sendCommandAcknowledgment(agentID, result, conn)
}

// sendCommandAcknowledgment sends an acknowledgment message back to the agent
func (s *Server) sendCommandAcknowledgment(agentID string, result *pb.CommandResult, conn *agentConn) {
	ackMsg := &pb.ServerMessage{
		Id:   fmt.Sprintf("ack-%d", time.Now().Unix()),
		Type: pb.MessageType_ACKNOWLEDGMENT,
		Payload: &pb.ServerMessage_Acknowledgment{
			Acknowledgment: &pb.Acknowledgment{
				CommandId: result.Command,
				Status:    "completed",
			},
		},
	}

	if err := s.sendOnStream(conn.stream.Context(), conn, ackMsg); err != nil {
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

	ctx := conn.stream.Context()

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
	s.queueCtx, s.queueCancel = context.WithCancel(ctx)

	go func() {
		queue.Listen(AGENT_COMMAND_QUEUE, s.processQueueCommand)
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
	// #region agent log
	debugtrace.Log("ui-pre-fix", "H6,H9", "internal/server/server.go:701", "server_handle_list_agents", map[string]interface{}{
		"count": agentIDsCount(agentIDs),
		"ids":   agentIDs,
	})
	// #endregion

	s.replyToCommand(cmd, agentIDs)
	s.logger.Info("Sent agent list response", zap.Strings("agents", agentIDs))
	// #region agent log
	debugtrace.Log("ui-pre-fix", "H6,H9", "internal/server/server.go:720", "server_sent_agent_list_response", map[string]interface{}{
		"agents": agentIDs,
	})
	// #endregion
}

func agentIDsCount(ids []string) int {
	return len(ids)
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

	s.agentsMutex.RLock()
	conn, exists := s.agents[targetAgentID]
	s.agentsMutex.RUnlock()

	if !exists {
		s.logger.Warn("Execute command failed: Agent not connected via stream", zap.String("agentId", targetAgentID))
		s.replyToCommand(cmd, CommandResponse{Success: false, Error: "Agent " + targetAgentID + " not connected"})
		return
	}

	// Generate the unique command ID.
	commandID := fmt.Sprintf("%s:%s", targetAgentID, cmd.Timestamp)

	// Store the mapping before sending.
	pendingKey := targetAgentID + ":" + cmd.Command
	s.pendingCommandsMutex.Lock()
	s.pendingCommands[pendingKey] = commandID
	s.pendingCommandsMutex.Unlock()

	// Forward the command to the actual agent via gRPC stream.
	commandToSend := &pb.ServerMessage{
		Id:   commandID, // Use the generated unique ID
		Type: pb.MessageType_COMMAND,
		Payload: &pb.ServerMessage_Command{
			Command: &pb.CommandRequest{
				Command: cmd.Command,
			},
		},
	}

	s.logger.Info("Forwarding command to agent stream", zap.String("agentId", targetAgentID), zap.String("commandId", commandID), zap.String("command", cmd.Command))
	sendCtx, cancel := context.WithTimeout(context.Background(), s.effectiveNotifyTimeout())
	defer cancel()
	if err := s.sendOnStream(sendCtx, conn, commandToSend); err != nil {
		s.logger.Error("Failed to send command to agent stream", zap.String("agentId", targetAgentID), zap.Error(err))
		// Remove from pending map if send fails
		s.pendingCommandsMutex.Lock()
		if s.pendingCommands[pendingKey] == commandID {
			delete(s.pendingCommands, pendingKey)
		}
		s.pendingCommandsMutex.Unlock()
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			s.agentsMutex.Lock()
			if s.agents[targetAgentID] == conn {
				delete(s.agents, targetAgentID)
			}
			s.agentsMutex.Unlock()
		}
		s.replyToCommand(cmd, CommandResponse{Success: false, Error: "Failed to forward command to agent"})
		return
	}
	// Acknowledge dispatch only after the stream accepts the command.
	s.replyToCommand(cmd, CommandResponse{Success: true, Message: "Command forwarded to agent"})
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
	s.server = grpc.NewServer(
		grpc.Creds(creds),
		grpc.UnaryInterceptor(s.agentAuthUnaryInterceptor),
	)
	pb.RegisterHelloServiceServer(s.server, s)
	reflection.Register(s.server)

	// Create a context for the server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start the queue processor
	s.StartQueueProcessor(ctx)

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
	if s.queueCancel != nil {
		s.queueCancel()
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

// syncConnectedAgentsToValKey writes the current list of connected agent IDs to ValKey
// so that the frontend can discover agents without going through RabbitMQ.
func (s *Server) syncConnectedAgentsToValKey() {
	if s.valkeyClient == nil {
		return
	}
	s.agentsMutex.RLock()
	agentIDs := make([]string, 0, len(s.agents))
	for id := range s.agents {
		agentIDs = append(agentIDs, id)
	}
	s.agentsMutex.RUnlock()

	agentsJSON, _ := json.Marshal(agentIDs)
	ctx := context.Background()
	cmd := s.valkeyClient.B().Set().Key("connected_agents").Value(string(agentsJSON)).Ex(120 * time.Second).Build()
	if err := s.valkeyClient.Do(ctx, cmd).Error(); err != nil {
		s.logger.Warn("Failed to sync connected agents to ValKey", zap.Error(err))
	}
}

const defaultAgentNotifyTimeout = 10 * time.Second

func (s *Server) effectiveNotifyTimeout() time.Duration {
	if s.agentNotifyTimeout > 0 {
		return s.agentNotifyTimeout
	}
	return defaultAgentNotifyTimeout
}

// sendOnStream acquires the stream's send slot before starting a send. A
// cancelled caller leaves an in-flight Send holding the slot until it returns.
func (s *Server) sendOnStream(ctx context.Context, conn *agentConn, msg *pb.ServerMessage) error {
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

	sendResult := make(chan error, 1)
	go func() {
		defer func() { <-conn.sendSlot }()
		// Cancellation may race with slot acquisition or goroutine startup.
		select {
		case <-ctx.Done():
			sendResult <- ctx.Err()
		case <-streamCtx.Done():
			sendResult <- streamCtx.Err()
		case <-serverDone:
			sendResult <- s.syncCtx.Err()
		default:
			sendResult <- conn.stream.Send(msg)
		}
	}()

	select {
	case err := <-sendResult:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-streamCtx.Done():
		return streamCtx.Err()
	case <-serverDone:
		return s.syncCtx.Err()
	}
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

	s.agentsMutex.RLock()
	conn, ok := s.agents[agentID]
	s.agentsMutex.RUnlock()

	if !ok {
		s.logger.Error("Agent not connected", zap.String("agent_id", agentID))
		return fmt.Errorf("agent %s not connected", agentID)
	}

	// Generate command ID
	cmdID := fmt.Sprintf("cmd-%d", time.Now().UnixNano())

	// Create command status
	cmdStatus := &CommandStatus{
		ID:        cmdID,
		AgentID:   agentID,
		Command:   command,
		Status:    "pending",
		StartTime: time.Now(),
	}

	// Store command status
	s.commandsMutex.Lock()
	if s.commands == nil {
		s.commands = make(map[string]*CommandStatus)
	}
	s.commands[cmdID] = cmdStatus
	s.commandsMutex.Unlock()

	// Create command message
	cmdMsg := &pb.ServerMessage{
		Id:   cmdID,
		Type: pb.MessageType_COMMAND,
		Payload: &pb.ServerMessage_Command{
			Command: &pb.CommandRequest{
				Command: command,
			},
		},
	}

	// Send the command with a bounded deadline observing ctx and server shutdown.
	s.logger.Info("Sending command to agent",
		zap.String("command_id", cmdID),
		zap.String("agent_id", agentID),
		zap.String("command", command))

	sendCtx, cancel := context.WithTimeout(ctx, s.effectiveNotifyTimeout())
	defer cancel()

	if sendErr := s.sendOnStream(sendCtx, conn, cmdMsg); sendErr != nil {
		s.logger.Warn("Failed to send command to agent",
			zap.String("command_id", cmdID),
			zap.String("agent_id", agentID),
			zap.String("command", command),
			zap.Error(sendErr))

		// Update command status
		s.commandsMutex.Lock()
		cmdStatus.Status = "failed"
		cmdStatus.Error = sendErr
		s.commandsMutex.Unlock()

		return fmt.Errorf("failed to send command: %w", sendErr)
	}

	// Update command status
	s.commandsMutex.Lock()
	cmdStatus.Status = "sent"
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
	return s.commands[cmdID]
}

// ListPendingCommands returns a list of pending commands
func (s *Server) ListPendingCommands() []*CommandStatus {
	s.commandsMutex.RLock()
	defer s.commandsMutex.RUnlock()

	var pending []*CommandStatus
	for _, cmd := range s.commands {
		if cmd.Status == "pending" || cmd.Status == "sent" {
			pending = append(pending, cmd)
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
func (s *Server) resolveAgentHostIP(agentID, agentHostname, agentPrimaryIP string, scanResult *goapistore.ScanResult) string {
	claimedIPs := buildAgentClaimedIPs(scanResult)

	// Strategy 1: Primary IP vs targets (supports CIDR targets)
	if agentPrimaryIP != "" && isConcreteHostIP(agentPrimaryIP) {
		for _, target := range scanResult.Targets {
			if primaryIPMatchesTarget(agentPrimaryIP, target) {
				s.logger.Info("Matched agent primary IP to scan target",
					zap.String("agent_id", agentID),
					zap.String("primary_ip", agentPrimaryIP),
					zap.String("target", target))
				return agentPrimaryIP
			}
		}
	}

	// Strategy 2: Hostname against existing host entries (require concrete IP)
	if agentHostname != "" {
		for _, h := range scanResult.Hosts {
			if !isConcreteHostIP(h.IP) {
				continue
			}
			if h.Hostname != "" && h.Hostname == agentHostname {
				s.logger.Info("Matched agent to existing host by hostname",
					zap.String("agent_id", agentID),
					zap.String("hostname", agentHostname),
					zap.String("matched_ip", h.IP))
				return h.IP
			}
		}
	}

	// Strategy 3: Agent ID as concrete IP matching a target
	if isConcreteHostIP(agentID) {
		for _, target := range scanResult.Targets {
			if primaryIPMatchesTarget(agentID, target) {
				s.logger.Info("Agent ID matches a scan target as concrete IP",
					zap.String("agent_id", agentID))
				return agentID
			}
		}
	}

	// Strategy 4: DNS-resolve agentHostname and match against targets
	if agentHostname != "" {
		if ips, err := net.LookupHost(agentHostname); err == nil {
			for _, ip := range ips {
				for _, target := range scanResult.Targets {
					if agentIPMatchesTarget(ip, target) {
						s.logger.Info("Resolved agent hostname to target IP via DNS",
							zap.String("agent_id", agentID),
							zap.String("hostname", agentHostname),
							zap.String("resolved_ip", ip))
						return ip
					}
				}
			}
		}
	}

	// Strategy 5: DNS-resolve agentID if it differs from hostname
	if agentID != agentHostname && agentID != "" && !isConcreteHostIP(agentID) {
		if ips, err := net.LookupHost(agentID); err == nil {
			for _, ip := range ips {
				for _, target := range scanResult.Targets {
					if agentIPMatchesTarget(ip, target) {
						s.logger.Info("Resolved agent ID to target IP via DNS",
							zap.String("agent_id", agentID),
							zap.String("resolved_ip", ip))
						return ip
					}
				}
			}
		}
	}

	// Strategy 6: First existing host with concrete IP not yet claimed by another agent
	for _, h := range scanResult.Hosts {
		if !isConcreteHostIP(h.IP) || claimedIPs[h.IP] {
			continue
		}
		s.logger.Info("Using first unclaimed discovered host for agent",
			zap.String("agent_id", agentID),
			zap.String("host_ip", h.IP))
		return h.IP
	}

	// Strategy 7: First concrete single-IP target not yet claimed
	for _, target := range scanResult.Targets {
		if !isConcreteHostIP(target) || claimedIPs[target] {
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
		zap.String("primary_ip", agentPrimaryIP))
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

// mergeAgentScanResults merges agent scan results into the unified currentScan ValKey key
func (s *Server) mergeAgentScanResults(agentID, scanID string, result *pb.CommandResult) {
	if result == nil || agentID == "" || scanID == "" {
		s.logger.Warn("Cannot merge agent scan results without result, agent ID, and scan ID")
		return
	}
	if s.valkeyClient == nil {
		s.logger.Warn("Cannot merge agent scan results: ValKey client not available")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Parse the agent's scan output FIRST (before reading currentScan)
	// The output is JSON from the template scan command
	var agentOutput AgentScanOutputEntry
	var matchedVulns []goapistore.VulnerabilitySummary
	agentHostname := ""
	agentPrimaryIP := ""

	if result.Output != "" {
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

		if err := json.Unmarshal([]byte(result.Output), &agentOutput); err != nil {
			s.logger.Warn("Failed to parse agent scan output as JSON, trying to extract embedded JSON",
				zap.Error(err),
				zap.Int("output_length", len(result.Output)))
			// Output might be wrapped or have extra text; best effort
		}

		// Extract the agent's hostname and primary IP from summary
		if agentOutput.Summary != nil {
			if agentOutput.Summary.Host != "" {
				agentHostname = agentOutput.Summary.Host
			}
			if agentOutput.Summary.PrimaryIP != "" {
				agentPrimaryIP = agentOutput.Summary.PrimaryIP
			}
		}

		// Convert matched template results to vulnerability entries
		for _, tmplResult := range agentOutput.Results {
			if !tmplResult.Matched {
				continue
			}

			// Use the host from the result if available
			if tmplResult.Host != "" && agentHostname == "" {
				agentHostname = tmplResult.Host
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

			vuln := goapistore.VulnerabilitySummary{
				ID:          vulnID,
				Severity:    severity,
				Title:       title,
				Description: tmplResult.Description,
				CVSSScore:   tmplResult.RiskScore,
				RiskScore:   tmplResult.RiskScore,
				ScanSource:  "agent",
				AgentID:     agentID,
			}
			matchedVulns = append(matchedVulns, vuln)
		}

		s.logger.Info("Parsed agent scan output",
			zap.Int("total_results", len(agentOutput.Results)),
			zap.Int("matched_vulns", len(matchedVulns)),
			zap.String("agent_hostname", agentHostname))
	}

	merged, err := s.mergeAgentScanState(ctx, valkeyScanStateStore{s.valkeyClient}, agentID, scanID,
		result, agentHostname, agentPrimaryIP, matchedVulns)
	if err != nil {
		s.logger.Error("Failed to merge agent scan results", zap.String("scan_id", scanID), zap.Error(err))
		return
	}
	if merged == nil {
		return
	}

	// Publish the projection only after the authoritative CAS succeeds. It has
	// its own CAS so concurrent agent callbacks cannot lose each other's results.
	if err := updateAgentScanProjection(ctx, valkeyScanStateStore{s.valkeyClient}, scanID, merged.metadata, merged.dispatching); err != nil {
		s.logger.Error("Failed to update agent scan status", zap.String("scan_id", scanID), zap.Error(err))
	}
	s.logger.Info("Successfully merged agent scan results into currentScan",
		zap.String("scan_id", scanID),
		zap.String("agent_id", agentID),
		zap.Int("vulnerabilities_added", merged.vulnsAdded),
		zap.String("host_ip", merged.hostIP))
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
