package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	pb "github.com/SiriusScan/app-agent/proto/hello"
)

const (
	defaultHeartbeatInterval = 30 * time.Second
	defaultInitialSyncDelay  = 3 * time.Second
	defaultWelcomeTimeout    = time.Minute
)

var errNoWelcome = errors.New("the server accepted the connection but did not answer")

// SessionEnd says why a session ended.
type SessionEnd struct {
	Class FailureClass
	// Uptime is how long the server had accepted the agent; 0 if it never did.
	Uptime time.Duration
	Err    error
}

// CheckTransport reports a local configuration that can never work.
func (a *Agent) CheckTransport() error {
	t := newGRPCTransport(zap.NewNop())
	if err := t.Connect(a.config); err != nil {
		return err
	}
	return t.Close()
}

// RunSession connects once and serves the connection until it ends or ctx is
// cancelled. Every goroutine it starts has ended when it returns. Commands run
// in RunCommands and are not affected by the end of a session.
func (a *Agent) RunSession(ctx context.Context) SessionEnd {
	a.token.save()
	a.work.beginSession()

	t := newGRPCTransport(a.logger)
	if err := t.Connect(a.config); err != nil {
		// The settings were valid at startup, so a certificate file changed.
		return SessionEnd{Class: FailureCertificate, Err: err}
	}
	defer func() { _ = t.Close() }()

	var accepted time.Time
	err := a.serve(ctx, t, &accepted)

	end := SessionEnd{Class: classifyStreamError(err), Err: err}
	if !accepted.IsZero() {
		end.Uptime = time.Since(accepted)
	} else if certErr := t.handshake.certificateError(); certErr != nil {
		end.Class, end.Err = FailureCertificate, certErr
	}
	a.replaceRefused(err)
	return end
}

// replaceRefused replaces the result that ended the session by its size, if one did.
func (a *Agent) replaceRefused(err error) {
	if size, ok := refusedMessageSize(err); ok {
		a.work.replaceTooLarge(func(r *pb.CommandResult) bool { return proto.Size(a.resultMessage(r)) == size })
	}
}

func (a *Agent) serve(parent context.Context, t *grpcTransport, accepted *time.Time) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	err := a.converse(ctx, cancel, t, accepted)
	// Prefer our own reason over the "context canceled" it causes.
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

func (a *Agent) converse(ctx context.Context, cancel context.CancelCauseFunc, t *grpcTransport, accepted *time.Time) error {
	welcomeTimer := time.AfterFunc(a.welcomeTimeout, func() { cancel(errNoWelcome) })
	defer welcomeTimer.Stop()

	stream, err := t.OpenStream(ctx, map[string]string{
		"agent_id":          a.config.AgentID,
		"scripting_enabled": strconv.FormatBool(a.scriptingEnabled),
	})
	if err != nil {
		return err
	}

	// The first message authenticates the agent. When the send fails because
	// the server ended the stream, Recv returns the server's reason.
	if err := t.Send(a.authMessage()); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("failed to send initial heartbeat: %w", err)
	}
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	welcomeTimer.Stop()
	*accepted = time.Now()
	a.logger.Info("Connected to server", zap.String("address", a.config.ServerAddress))
	if token := msg.GetAuthToken(); token != "" {
		a.token.issued(token)
	}

	if a.syncManager != nil {
		a.syncManager.SetStreamSendFunc(t.Send)
		defer a.syncManager.SetStreamSendFunc(nil)
	}
	senderDone := make(chan struct{})
	go func() {
		defer close(senderDone)
		if err := a.sendLoop(ctx, t); err != nil && !errors.Is(err, io.EOF) {
			cancel(err)
		}
	}()
	defer func() {
		cancel(nil)
		<-senderDone
	}()

	for {
		a.handleMessage(ctx, msg)
		if msg, err = stream.Recv(); err != nil {
			return err
		}
	}
}

// sendLoop sends heartbeats and results, and requests templates once.
func (a *Agent) sendLoop(ctx context.Context, t *grpcTransport) error {
	heartbeat := time.NewTicker(a.heartbeatInterval)
	defer heartbeat.Stop()
	initialSync := time.NewTimer(a.initialSyncDelay)
	defer initialSync.Stop()

	for {
		for result := a.work.nextResult(); result != nil; result = a.work.nextResult() {
			if err := t.Send(a.resultMessage(result)); err != nil {
				return err
			}
			a.logger.Info("Command result sent to server", zap.String("command_id", result.CommandId))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-a.work.resultReady:
		case <-heartbeat.C:
			a.work.dropExpired()
			if err := t.Send(a.heartbeatMessage()); err != nil {
				return err
			}
		case <-initialSync.C:
			if a.syncManager == nil {
				continue
			}
			if err := a.syncManager.SyncFromServer(ctx); err != nil {
				a.logger.Warn("Template sync request failed; the agent asks again after the next reconnect", zap.Error(err))
			}
		}
	}
}

// handleMessage must not block: while it runs, the agent notices neither a
// lost connection nor a cancelled scan.
func (a *Agent) handleMessage(ctx context.Context, msg *pb.ServerMessage) {
	switch msg.Type {
	case pb.MessageType_COMMAND:
		if msg.GetCommand() == nil {
			a.logger.Warn("Received a command message without a command")
			return
		}
		a.logger.Info("Received command from server", zap.String("command_id", msg.Id))
		a.work.enqueue(msg.Id, msg.GetCommand().Command)
	case pb.MessageType_ACKNOWLEDGMENT:
		a.work.acknowledge(msg.GetAcknowledgment().GetCommandId())
	case pb.MessageType_CANCEL_SCAN:
		scanID := msg.GetCancelScan().GetScanId()
		if a.work.cancelScan(scanID) {
			a.logger.Info("Cancelled scan on request of the server",
				zap.String("scan_id", scanID), zap.String("reason", msg.GetCancelScan().GetReason()))
		}
	case pb.MessageType_TEMPLATE_UPDATE:
		a.handleTemplateUpdate(ctx, msg.GetTemplateUpdate())
	default:
		a.logger.Warn("Received unknown message type", zap.Int32("type", int32(msg.Type)))
	}
}

func (a *Agent) handleTemplateUpdate(ctx context.Context, update *pb.TemplateUpdate) {
	if update == nil || a.syncManager == nil {
		a.logger.Warn("Cannot process template update: empty update or no template cache")
		return
	}
	if err := a.syncManager.HandleTemplateUpdate(ctx, update); err != nil {
		a.logger.Error("Failed to process template update",
			zap.String("template_id", update.TemplateId), zap.Error(err))
	}
}

// authMessage is the first message of a session. The enrollment credential is
// only sent by an agent without a token.
func (a *Agent) authMessage() *pb.AgentMessage {
	msg := a.heartbeatMessage()
	msg.AuthToken = a.token.value
	if msg.AuthToken == "" {
		msg.EnrollmentCredential = a.config.EnrollmentCredential
	}
	return msg
}

func (a *Agent) heartbeatMessage() *pb.AgentMessage {
	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	return &pb.AgentMessage{
		AgentId: a.config.AgentID,
		Type:    pb.MessageType_HEARTBEAT,
		Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.HeartbeatMessage{
			Timestamp:     time.Now().Unix(),
			CpuUsage:      0.0, // This should be replaced with actual CPU usage
			MemoryUsage:   float64(memStats.Alloc) / 1024 / 1024,
			InstanceId:    a.instanceID,
			ActiveScanIds: a.work.activeScans(),
		}},
	}
}

func (a *Agent) resultMessage(result *pb.CommandResult) *pb.AgentMessage {
	return &pb.AgentMessage{
		AgentId: a.config.AgentID,
		Type:    pb.MessageType_RESULT,
		Payload: &pb.AgentMessage_Result{Result: result},
	}
}
