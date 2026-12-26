package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/SiriusScan/app-agent/internal/command"
	"github.com/SiriusScan/app-agent/internal/template/types"
	pb "github.com/SiriusScan/app-agent/proto/hello"
	goapistore "github.com/SiriusScan/go-api/sirius/store"
	"go.uber.org/zap"
)

// scriptedStream delivers the messages a test puts in incoming.
type scriptedStream struct {
	pb.HelloService_ConnectStreamServer
	ctx      context.Context
	incoming chan *pb.AgentMessage
	frames   chan *pb.ServerMessage
	onSend   func(*pb.ServerMessage)
}

func (s *scriptedStream) Context() context.Context { return s.ctx }
func (s *scriptedStream) Recv() (*pb.AgentMessage, error) {
	select {
	case msg, ok := <-s.incoming:
		if !ok {
			return nil, io.EOF
		}
		return msg, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}
func (s *scriptedStream) Send(msg *pb.ServerMessage) error {
	if s.onSend != nil {
		s.onSend(msg)
	}
	s.frames <- msg
	return nil
}
func (s *scriptedStream) result(result *pb.CommandResult) {
	s.incoming <- &pb.AgentMessage{Type: pb.MessageType_RESULT, Payload: &pb.AgentMessage_Result{Result: result}}
}
func (s *scriptedStream) heartbeat(scans ...string) {
	s.incoming <- heartbeatMessage("", scans...)
}

func heartbeatMessage(token string, scans ...string) *pb.AgentMessage {
	return &pb.AgentMessage{AgentId: "fixture", AuthToken: token, Type: pb.MessageType_HEARTBEAT,
		Payload: &pb.AgentMessage_Heartbeat{Heartbeat: &pb.HeartbeatMessage{InstanceId: "instance", ActiveScanIds: scans}}}
}

type fakeResponseStore struct {
	mu        sync.Mutex
	err       error
	attempts  int
	responses map[string]*command.CommandResponse
}

func (f *fakeResponseStore) Store(_ context.Context, r *command.CommandResponse) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if f.err != nil {
		return f.err
	}
	if f.responses == nil {
		f.responses = make(map[string]*command.CommandResponse)
	}
	f.responses[r.GenerateKey()] = r
	return nil
}
func (f *fakeResponseStore) output(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.responses[key]; r != nil {
		return r.Output
	}
	return "<missing>"
}
func (f *fakeResponseStore) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}
func (f *fakeResponseStore) attemptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts
}
func (f *fakeResponseStore) Get(context.Context, string) (*command.CommandResponse, error) {
	return nil, errors.New("unexpected")
}
func (f *fakeResponseStore) List(context.Context, string) ([]*command.CommandResponse, error) {
	return nil, errors.New("unexpected")
}
func (f *fakeResponseStore) Delete(context.Context, string) error { return errors.New("unexpected") }
func (f *fakeResponseStore) Close() error                         { return nil }

const fixtureToken = "fake-existing"

func sessionTestServer(scan string) (*Server, *fakeResponseStore, *fakeScanStateStore, *commandReplyCapture) {
	srv := authTestServer(&agentAuthKV{present: true, value: `{"agent_id":"fixture","token":"` + fixtureToken + `"}`})
	responses, replies := &fakeResponseStore{}, &commandReplyCapture{}
	state := &fakeScanStateStore{values: map[string]string{}}
	if scan != "" {
		state.values["currentScan"] = scan
	}
	srv.responseStore, srv.scanState, srv.commandReplyPublisher = responses, state, replies.publish
	srv.resultRetryDelay = 5 * time.Millisecond
	srv.lookupHost = func(context.Context, string) ([]string, error) { // no real DNS in tests
		return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
	}
	return srv, responses, state, replies
}

// connect opens an authenticated stream and consumes the welcome.
func connect(t *testing.T, srv *Server, scans ...string) (*scriptedStream, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	stream := &scriptedStream{ctx: ctx, incoming: make(chan *pb.AgentMessage, 64), frames: make(chan *pb.ServerMessage, 64)}
	stream.incoming <- heartbeatMessage(fixtureToken, scans...)
	before := srv.agentConnection("fixture")
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		done <- srv.ConnectStream(stream)
		close(finished)
	}()
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	if msg := awaitTestValue(t, stream.frames); msg.GetId() != "welcome-status" {
		t.Fatalf("no welcome: %v", msg)
	}
	eventually(t, "stream registration", func() bool {
		conn := srv.agentConnection("fixture")
		return conn != nil && conn != before
	})
	return stream, done
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func commandReplies(t *testing.T, capture *commandReplyCapture) map[string]CommandResponse {
	t.Helper()
	replies := make(map[string]CommandResponse)
	for _, reply := range capture.snapshot() {
		var envelope struct {
			CorrelationID string          `json:"correlationId"`
			Response      CommandResponse `json:"response"`
		}
		if err := json.Unmarshal([]byte(reply.body), &envelope); err != nil {
			t.Fatal(err)
		}
		replies[envelope.CorrelationID] = envelope.Response
	}
	return replies
}

func queueCommand(t *testing.T, srv *Server, text, id string) {
	t.Helper()
	srv.processQueueCommand(commandReplyJSON(t, correlatedCommand(map[string]interface{}{
		"command": text, "timestamp": "same-time", "target": map[string]string{"type": "agent", "id": "fixture"},
	}, id)))
}

func TestConnectStreamStatusCodes(t *testing.T) {
	outage := errors.New("synthetic outage at 10.0.0.9")
	enrolled := `{"agent_id":"fixture","token":"fake-existing","credential_id":"ref"}`
	for _, tc := range []struct {
		name  string
		kv    *agentAuthKV
		token string
		deny  bool
		want  codes.Code
	}{
		{"read outage with token", &agentAuthKV{readErr: outage}, "fake-existing", false, codes.Unavailable},
		{"read outage without token", &agentAuthKV{readErr: outage}, "", false, codes.Unavailable},
		{"write outage", &agentAuthKV{createErr: outage}, "", false, codes.Unavailable},
		{"no store", nil, "fake-existing", false, codes.Unavailable},
		{"unknown token", &agentAuthKV{}, "fake-existing", false, codes.Unauthenticated},
		{"wrong token", &agentAuthKV{present: true, value: enrolled}, "fake-wrong", false, codes.Unauthenticated},
		{"malformed record", &agentAuthKV{present: true, value: "{"}, "fake-existing", false, codes.Unauthenticated},
		{"token required", &agentAuthKV{present: true, value: enrolled}, "", false, codes.Unauthenticated},
		{"enrollment refused", &agentAuthKV{}, "", true, codes.PermissionDenied},
		{"credential revoked", &agentAuthKV{present: true, value: enrolled}, "fake-existing", true, codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := authTestServer(nil)
			if tc.kv != nil {
				srv.kvStore = tc.kv
			}
			srv.SetEnrollmentAuthorizer(&fixedEnrollmentAuthorizer{reject: tc.deny, revoked: tc.deny})
			if !tc.deny {
				srv.SetEnrollmentAuthorizer(nil)
			}
			err := srv.ConnectStream(authTestStream(tc.token))
			got := status.Convert(err)
			if got.Code() != tc.want {
				t.Fatalf("got %s, want %s: %v", got.Code(), tc.want, err)
			}
			if !strings.Contains(got.Message(), "agent token authentication failed") {
				t.Fatalf("old agents cannot recognise %q", got.Message())
			}
			if strings.Contains(got.Message(), "synthetic") || strings.Contains(got.Message(), "fake-") {
				t.Fatalf("internal detail sent to agent: %q", got.Message())
			}
		})
	}
}

func TestTokenCheckKeepsLastSeenRefresh(t *testing.T) {
	kv := &casAuthKV{agentAuthKV: agentAuthKV{present: true, value: `{"agent_id":"fixture","token":"fake-existing"}`}}
	srv := authTestServer(kv)
	if err := srv.ConnectStream(authTestStream("fake-existing")); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if kv.swaps != 1 {
		t.Fatalf("last-seen refreshed %d times, want 1", kv.swaps)
	}
}

type casAuthKV struct {
	agentAuthKV
	swaps int
}

func (s *casAuthKV) CompareAndSetValue(context.Context, string, string, string) (bool, error) {
	s.swaps++
	return true, nil
}

func TestNewerConnectionEndsOlderAtOnce(t *testing.T) {
	srv, _, _, _ := sessionTestServer("")
	_, oldDone := connect(t, srv)
	connect(t, srv)
	if err := awaitTestValue(t, oldDone); status.Code(err) != codes.Aborted {
		t.Fatalf("older stream ended with %v, want Aborted", err)
	}
	if srv.agentConnection("fixture") == nil {
		t.Fatal("older stream removed the newer one")
	}
}

func TestServerStopEndsStreamsAsUnavailable(t *testing.T) {
	srv, _, _, _ := sessionTestServer("")
	srv.syncCtx, srv.syncCancel = context.WithCancel(context.Background())
	_, done := connect(t, srv)
	srv.Stop()
	if err := awaitTestValue(t, done); status.Code(err) != codes.Unavailable {
		t.Fatalf("got %v, want Unavailable", err)
	}
}

func TestConnectedAgentsAreWrittenInOrder(t *testing.T) {
	srv, _, _, _ := sessionTestServer("")
	firstWrite, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var written []string
	srv.writeAgentList = func(_ context.Context, list string) error {
		mu.Lock()
		first := len(written) == 0
		mu.Unlock()
		if first {
			close(firstWrite)
			<-release
		}
		mu.Lock()
		defer mu.Unlock()
		written = append(written, list)
		return nil
	}
	a, b := newAgentConn(authTestStream("")), newAgentConn(authTestStream(""))
	srv.registerAgent("a", a)
	awaitTestValue(t, firstWrite)
	// These return although the first write hangs, and only the last state counts.
	srv.registerAgent("b", b)
	srv.unregisterAgent("a", a)
	close(release)
	srv.background.Wait()
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(written) != `[["a"] ["b"]]` {
		t.Fatalf("lists written: %v", written)
	}
}

func TestIdenticalCommandsKeepTheirOwnOutput(t *testing.T) {
	for _, newAgent := range []bool{true, false} {
		t.Run(fmt.Sprintf("echoes command ID=%v", newAgent), func(t *testing.T) {
			srv, responses, _, replies := sessionTestServer("")
			stream, _ := connect(t, srv)
			var sent []*pb.ServerMessage
			var wg sync.WaitGroup
			for _, id := range []string{"user-one", "user-two"} {
				wg.Add(1)
				go func() { defer wg.Done(); queueCommand(t, srv, "whoami", id) }()
			}
			wg.Wait()
			for range 2 {
				sent = append(sent, awaitTestValue(t, stream.frames))
			}
			order := []int{0, 1} // Old agents answer in order.
			if newAgent {
				order = []int{1, 0}
			}
			for _, i := range order {
				result := &pb.CommandResult{Command: "whoami", Output: "output for " + sent[i].Id}
				if newAgent {
					result.CommandId = sent[i].Id
				}
				stream.result(result)
				ack := awaitTestValue(t, stream.frames).GetAcknowledgment()
				want := "whoami"
				if newAgent {
					want = sent[i].Id
				}
				if ack.GetCommandId() != want {
					t.Fatalf("acknowledged %q, want %q", ack.GetCommandId(), want)
				}
			}
			for _, id := range []string{"user-one", "user-two"} {
				commandID := "fixture:" + id
				if got := commandReplies(t, replies)[id].CommandID; got != commandID {
					t.Fatalf("reply names command %q, want %q", got, commandID)
				}
				if got := responses.output("cmd:response:fixture:" + commandID); got != "output for "+commandID {
					t.Fatalf("%s got %q", id, got)
				}
			}
		})
	}
}

func TestLegacyRequestKeepsTimestampCommandID(t *testing.T) {
	srv, _, _, replies := sessionTestServer("")
	stream, _ := connect(t, srv)
	srv.processQueueCommand(`{"command":"whoami","timestamp":"T1","target":{"type":"agent","id":"fixture"}}`)
	if got := awaitTestValue(t, stream.frames).Id; got != "fixture:T1" {
		t.Fatalf("command ID %q", got)
	}
	var reply CommandResponse
	if err := json.Unmarshal([]byte(replies.snapshot()[0].body), &reply); err != nil || reply.CommandID != "fixture:T1" {
		t.Fatalf("reply %+v, %v", reply, err)
	}
}

func TestResultAfterReconnectIsStoredOnlyUnderOwnID(t *testing.T) {
	srv, responses, _, _ := sessionTestServer("")
	first, _ := connect(t, srv)
	queueCommand(t, srv, "whoami", "request")
	id := awaitTestValue(t, first.frames).Id

	second, _ := connect(t, srv)
	second.result(&pb.CommandResult{Command: "whoami", CommandId: id, Output: "late"})
	awaitTestValue(t, second.frames)
	second.result(&pb.CommandResult{Command: "whoami", CommandId: "other:request", Output: "forged"})
	awaitTestValue(t, second.frames)
	if got := responses.output("cmd:response:fixture:fixture:request"); got != "late" {
		t.Fatalf("result after reconnect: %q", got)
	}
	if n := responses.attemptCount(); n != 1 {
		t.Fatalf("stored %d results, want only the agent's own", n)
	}
}

func TestPendingCommandsAreBounded(t *testing.T) {
	srv, _, _, replies := sessionTestServer("")
	stream, _ := connect(t, srv)
	conn := srv.agentConnection("fixture")
	for i := 1; i < maxPendingCommands; i++ { // The welcome is the first one.
		if err := conn.track(&pendingCommand{id: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	queueCommand(t, srv, "whoami", "one-too-many")
	if reply := commandReplies(t, replies)["one-too-many"]; reply.Success || !strings.Contains(reply.Error, "unanswered") {
		t.Fatalf("reply %+v", reply)
	}
	if len(stream.frames) != 0 || srv.agentConnection("fixture") != conn {
		t.Fatal("command sent, or healthy connection dropped")
	}
	for i := range 2 * maxCommandHistory {
		srv.recordCommand(&CommandStatus{ID: fmt.Sprint(i)})
	}
	if len(srv.commands) != maxCommandHistory {
		t.Fatalf("history holds %d commands", len(srv.commands))
	}
}

func TestStalledSendEndsConnectionWithUnknownOutcome(t *testing.T) {
	srv, responses, state, replies := sessionTestServer(testScan(t, "completed", "fixture"))
	srv.agentNotifyTimeout = 50 * time.Millisecond
	stream, done := connect(t, srv)
	started, release := make(chan struct{}), make(chan struct{})
	stream.onSend = func(*pb.ServerMessage) {
		close(started)
		<-release
	}
	defer close(release)
	queueCommand(t, srv, scanCommand, "stalled")
	awaitTestValue(t, started)

	reply := commandReplies(t, replies)["stalled"]
	if reply.Success || !reply.OutcomeUnknown || reply.CommandID != "fixture:stalled" || !strings.Contains(reply.Error, "may still have run") {
		t.Fatalf("reply %+v", reply)
	}
	if strings.Contains(reply.Error, "not connected") {
		t.Fatalf("the UI would send this command again: %q", reply.Error)
	}
	if err := awaitTestValue(t, done); status.Code(err) != codes.Unavailable {
		t.Fatalf("got %v, want Unavailable", err)
	}
	if srv.agentConnection("fixture") != nil {
		t.Fatal("stalled connection is still in use")
	}

	// The agent did receive it. Its result counts after it reconnects.
	second, _ := connect(t, srv, "scan-a")
	second.result(&pb.CommandResult{Command: scanCommand, Output: scanOutput, CommandId: reply.CommandID})
	awaitTestValue(t, second.frames)
	if responses.output("cmd:response:fixture:fixture:stalled") != scanOutput {
		t.Fatal("output was not stored")
	}
	if scan := decodeTestScan(t, state.value("currentScan")); scan.Status != "completed" {
		t.Fatalf("scan %s", scan.Status)
	}
}

func TestCommandThatNeverStartedIsAPlainFailure(t *testing.T) {
	srv, _, _, replies := sessionTestServer("")
	srv.agentNotifyTimeout = 30 * time.Millisecond
	stream, _ := connect(t, srv)
	conn := srv.agentConnection("fixture")
	conn.sendSlot <- struct{}{} // Another message is being sent.
	queueCommand(t, srv, "whoami", "waiting")
	<-conn.sendSlot
	if reply := commandReplies(t, replies)["waiting"]; reply.Success || reply.OutcomeUnknown || reply.Error == "" {
		t.Fatalf("reply %+v", reply)
	}
	if srv.agentConnection("fixture") != conn || conn.ctx.Err() != nil {
		t.Fatal("connection ended although nothing was sent")
	}
	queueCommand(t, srv, "whoami", "next")
	if got := awaitTestValue(t, stream.frames).Id; got != "fixture:next" {
		t.Fatalf("agent received %q", got)
	}
}

func TestTemplatePushLetsAgentsConnect(t *testing.T) {
	srv, stream := newTestServerWithAgent(zap.NewNop())
	defer srv.syncCancel()
	free := false
	stream.onSend = func() error {
		// A new connection needs this lock.
		if free = srv.agentsMutex.TryLock(); free {
			srv.agentsMutex.Unlock()
		}
		return nil
	}
	manager := &ServerTemplateManager{server: srv, logger: srv.logger}
	if err := manager.pushToAgents(t.Context(), &types.Template{ID: "fixture"}, nil); err != nil {
		t.Fatal(err)
	}
	if !free {
		t.Fatal("agent list is locked while a command is sent")
	}
}

const (
	scanCommand = "internal:template-scan --all --scan-id=scan-a"
	// The address matches the scan target, so no name lookup is needed.
	scanOutput = `{"summary":{"primary_ip":"192.0.2.7"}}`
)

func TestResultIsMergedAndAcknowledgedAfterOutage(t *testing.T) {
	srv, responses, state, _ := sessionTestServer(testScan(t, "completed", "fixture"))
	stream, _ := connect(t, srv)
	queueCommand(t, srv, scanCommand, "scan-request")
	id := awaitTestValue(t, stream.frames).Id
	responses.setErr(errors.New("synthetic outage"))
	stream.result(&pb.CommandResult{Command: scanCommand, Output: scanOutput, CommandId: id})
	eventually(t, "retries", func() bool { return responses.attemptCount() > 2 })

	// Heartbeats are still handled, and the scan stays active although this
	// heartbeat does not list it.
	conn := srv.agentConnection("fixture")
	conn.finishScan("scan-a")
	stream.heartbeat("other-scan")
	eventually(t, "heartbeat during outage", func() bool { return conn.hasScan("other-scan") })
	if !srv.agentWorksOn("fixture", "scan-a") {
		t.Fatal("scan counts as abandoned while its result is being saved")
	}
	if len(stream.frames) != 0 {
		t.Fatal("result acknowledged before it was stored")
	}

	responses.setErr(nil)
	if got := awaitTestValue(t, stream.frames).GetAcknowledgment().GetCommandId(); got != id {
		t.Fatalf("acknowledged %q", got)
	}
	if scan := decodeTestScan(t, state.value("currentScan")); scan.Status != "completed" {
		t.Fatalf("result not merged: %+v", scan)
	}
	eventually(t, "release of the scan", func() bool { return !srv.agentWorksOn("fixture", "scan-a") })
}

func TestUnsavedResultMakesAgentSendItAgain(t *testing.T) {
	srv, responses, _, _ := sessionTestServer("")
	srv.resultRetryWindow = 20 * time.Millisecond
	stream, done := connect(t, srv)
	responses.setErr(errors.New("synthetic outage"))
	stream.result(&pb.CommandResult{Command: "whoami", CommandId: "fixture:request"})
	if err := awaitTestValue(t, done); status.Code(err) != codes.Unavailable {
		t.Fatalf("got %v, want Unavailable", err)
	}
	if len(stream.frames) != 0 {
		t.Fatal("unsaved result acknowledged")
	}
}

func TestTooManyResultsWaitInsteadOfEndingTheConnection(t *testing.T) {
	srv, responses, _, _ := sessionTestServer("")
	stream, done := connect(t, srv)
	conn := srv.agentConnection("fixture")
	responses.setErr(errors.New("synthetic outage"))
	const sent = maxResultsInProgress + 8
	for i := range sent {
		stream.result(&pb.CommandResult{Command: "whoami", CommandId: fmt.Sprintf("fixture:%d", i)})
	}
	stream.heartbeat("after-results")
	eventually(t, "full budget", func() bool { n, _ := conn.saving.inUse(); return n == maxResultsInProgress })
	time.Sleep(20 * time.Millisecond)
	if n, _ := conn.saving.inUse(); n != maxResultsInProgress || len(done) != 0 || conn.hasScan("after-results") {
		t.Fatalf("%d results in progress, connection ended=%v", n, len(done) != 0)
	}
	if len(stream.frames) != 0 {
		t.Fatal("unsaved result acknowledged")
	}

	responses.setErr(nil)
	acknowledged := make(map[string]bool)
	for range sent {
		acknowledged[awaitTestValue(t, stream.frames).GetAcknowledgment().GetCommandId()] = true
	}
	if len(acknowledged) != sent {
		t.Fatalf("%d results acknowledged, want %d", len(acknowledged), sent)
	}
	eventually(t, "heartbeat after the results", func() bool { return conn.hasScan("after-results") })
}

func TestWaitingResultDoesNotBlockTheEndOfTheConnection(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("server stops=%v", stop), func(t *testing.T) {
			srv, _, _, _ := sessionTestServer("")
			srv.syncCtx, srv.syncCancel = context.WithCancel(context.Background())
			defer srv.syncCancel()
			stream, done := connect(t, srv)
			conn := srv.agentConnection("fixture")
			if !conn.saving.wait(maxResultBytes, 1, maxResultBytes, nil, nil) {
				t.Fatal("no room")
			}
			stream.result(&pb.CommandResult{Command: scanCommand, CommandId: "fixture:1"})
			eventually(t, "waiting result", func() bool { return srv.agentWorksOn("fixture", "scan-a") })
			if stop {
				srv.syncCancel()
			} else {
				conn.end(&streamError{code: codes.Aborted, reason: "replaced"})
			}
			if err := awaitTestValue(t, done); err == nil {
				t.Fatal("stream ended without a reason")
			}
			if srv.agentWorksOn("fixture", "scan-a") {
				t.Fatal("scan is still held for a result that was dropped")
			}
		})
	}
}

func TestResultBytesAreBounded(t *testing.T) {
	srv, responses, _, _ := sessionTestServer("")
	responses.setErr(errors.New("synthetic outage"))
	payload := make([]byte, 30<<20)
	var conns []*agentConn
	var handlers sync.WaitGroup
	// Three large results from each of five agents.
	for i := range 5 {
		agentID := fmt.Sprintf("agent-%d", i)
		stream := &scriptedStream{ctx: t.Context(), frames: make(chan *pb.ServerMessage, 8)}
		conn := newAgentConn(stream)
		conns = append(conns, conn)
		handlers.Add(1)
		go func() {
			defer handlers.Done()
			for n := range 3 {
				result := &pb.CommandResult{Command: "whoami", CommandId: fmt.Sprintf("%s:%d", agentID, n)}
				result.ProtoReflect().SetUnknown(append(protowire.AppendVarint(
					protowire.AppendTag(nil, 1000, protowire.BytesType), uint64(len(payload))), payload...))
				srv.handleCommandResult(agentID, result, conn)
			}
		}()
	}
	eventually(t, "full budget", func() bool { n, _ := srv.savingResults.inUse(); return n == 8 })
	time.Sleep(20 * time.Millisecond)
	if n, size := srv.savingResults.inUse(); n != 8 || size > maxServerResultBytes {
		t.Fatalf("server saves %d results with %d bytes", n, size)
	}
	for _, conn := range conns {
		if n, size := conn.saving.inUse(); n > 2 || size > maxResultBytes {
			t.Fatalf("connection saves %d results with %d bytes", n, size)
		}
	}
	responses.setErr(nil)
	handlers.Wait()
	srv.background.Wait()
	if n, size := srv.savingResults.inUse(); n != 0 || size != 0 {
		t.Fatalf("budget not returned: %d results, %d bytes", n, size)
	}
	if len(responses.responses) != 15 {
		t.Fatalf("%d results stored, want 15", len(responses.responses))
	}
}

func TestSilentConnectionsAreBounded(t *testing.T) {
	srv, _, _, _ := sessionTestServer("")
	port := 40000
	open := func(address string, first ...*pb.AgentMessage) (*scriptedStream, <-chan error) {
		// As in gRPC, the stream context ends when the handler returns.
		ctx, cancel := context.WithCancel(t.Context())
		port++
		ctx = peer.NewContext(ctx, &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(address), Port: port}})
		stream := &scriptedStream{ctx: ctx, incoming: make(chan *pb.AgentMessage, 1), frames: make(chan *pb.ServerMessage, 8)}
		for _, msg := range first {
			stream.incoming <- msg
		}
		done := make(chan error, 1)
		go func() {
			err := srv.ConnectStream(stream)
			cancel()
			done <- err
		}()
		return stream, done
	}
	srv.firstMessageLimit = time.Second
	// Slow agent from its own address, older than the flood.
	slow, slowDone := open("192.0.2.10")
	eventually(t, "slow agent", func() bool { return srv.firstMessages.size() == 1 })
	const extra = 5
	var silent []<-chan error
	for i := range maxFirstMessages + extra {
		_, done := open("192.0.2.66")
		silent = append(silent, done)
		eventually(t, "silent connection", func() bool { return srv.firstMessages.size() == min(i+2, maxFirstMessages) })
		if i >= maxFirstMessages-1 { // full: the oldest silent connection makes room
			victim := silent[i-(maxFirstMessages-1)]
			if err := awaitTestValue(t, victim); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "too many") {
				t.Fatalf("got %v, want a replaced connection", err)
			}
		}
	}
	// Agents still get in, also from the address of the silent connections.
	slow.incoming <- heartbeatMessage(fixtureToken)
	if msg := awaitTestValue(t, slow.frames); msg.GetId() != "welcome-status" {
		t.Fatalf("no welcome: %v", msg)
	}
	next, _ := open("192.0.2.66", heartbeatMessage(fixtureToken))
	if msg := awaitTestValue(t, next.frames); msg.GetId() != "welcome-status" {
		t.Fatalf("no welcome: %v", msg)
	}
	if err := awaitTestValue(t, slowDone); status.Code(err) != codes.Aborted {
		t.Fatalf("got %v, want the older connection replaced by the newer", err)
	}
	if err := awaitTestValue(t, silent[len(silent)-1]); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "in time") {
		t.Fatalf("got %v, want a timeout", err)
	}
	eventually(t, "free places", func() bool { return srv.firstMessages.size() == 0 })
	time.Sleep(100 * time.Millisecond)
	if srv.agentConnection("fixture") == nil {
		t.Fatal("the limit for the first message ended a working connection")
	}
}

type hangingAuthKV struct {
	agentAuthKV
	reading, release chan struct{}
}

func (s *hangingAuthKV) GetValue(context.Context, string) (goapistore.ValkeyResponse, error) {
	close(s.reading)
	<-s.release // like a client that does not watch its context
	return goapistore.ValkeyResponse{}, errors.New("late")
}

func TestServerStopDoesNotWaitForTokenCheck(t *testing.T) {
	kv := &hangingAuthKV{reading: make(chan struct{}), release: make(chan struct{})}
	defer close(kv.release)
	srv := authTestServer(kv)
	srv.syncCtx, srv.syncCancel = context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.ConnectStream(authTestStream(fixtureToken)) }()
	awaitTestValue(t, kv.reading)
	srv.syncCancel()
	if err := awaitTestValue(t, done); status.Code(err) != codes.Unavailable {
		t.Fatalf("got %v, want Unavailable", err)
	}
}

func TestResultOfUnknownDispatchNeedsRosterEntry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		roster []string
		want   bool
	}{{"in roster", []string{"fixture", "other"}, true}, {"not in roster", []string{"other"}, false}} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, state, _ := sessionTestServer(testScan(t, "completed", tc.roster...))
			before := state.value("currentScan")
			stream, _ := connect(t, srv, "scan-a")
			stream.result(&pb.CommandResult{Command: scanCommand, Output: scanOutput, CommandId: "fixture:earlier-process"})
			awaitTestValue(t, stream.frames)
			if merged := state.value("currentScan") != before; merged != tc.want {
				t.Fatalf("merged=%v, want %v", merged, tc.want)
			}
		})
	}
	t.Run("sent before reconnect", func(t *testing.T) {
		srv, _, state, _ := sessionTestServer(testScan(t, "completed", "other"))
		state.editScan(t, "running", "dispatching") // An older UI lists the agent later.
		before := state.value("currentScan")
		first, _ := connect(t, srv)
		queueCommand(t, srv, scanCommand, "scan-request")
		id := awaitTestValue(t, first.frames).Id
		second, _ := connect(t, srv, "scan-a")
		second.result(&pb.CommandResult{Command: scanCommand, Output: scanOutput, CommandId: id})
		awaitTestValue(t, second.frames)
		if state.value("currentScan") == before {
			t.Fatal("result of a command this server sent was refused")
		}
	})
}

func TestScanCommandNeedsCurrentScanWithThisAgent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*fakeScanStateStore)
		sends bool
	}{
		{"running", func(*fakeScanStateStore) {}, true},
		{"cancelling", func(f *fakeScanStateStore) { f.editScan(t, "cancelling", "") }, false},
		{"completed", func(f *fakeScanStateStore) { f.editScan(t, "completed", "") }, false},
		{"agent part failed", func(f *fakeScanStateStore) { f.editScan(t, "running", "failed") }, false},
		{"read error", func(f *fakeScanStateStore) { f.editScan(t, "completed", ""); f.readErr = errors.New("synthetic") }, true},
		{"reset", func(f *fakeScanStateStore) { delete(f.values, "currentScan") }, false},
		{"replaced", func(f *fakeScanStateStore) {
			scan := decodeTestScan(t, f.values["currentScan"])
			scan.ID = "scan-b"
			f.values["currentScan"] = encodeTestScan(t, scan)
		}, false},
		{"damaged", func(f *fakeScanStateStore) { f.values["currentScan"] = "not base64" }, false},
		{"damaged agent list", func(f *fakeScanStateStore) {
			scan := decodeTestScan(t, f.values["currentScan"])
			agent := scan.SubScans["agent"]
			agent.Metadata = json.RawMessage(`[]`)
			scan.SubScans["agent"] = agent
			f.values["currentScan"] = encodeTestScan(t, scan)
		}, false},
		{"network only", func(f *fakeScanStateStore) {
			scan := decodeTestScan(t, f.values["currentScan"])
			delete(scan.SubScans, "agent")
			f.values["currentScan"] = encodeTestScan(t, scan)
		}, false},
		{"not in roster", func(f *fakeScanStateStore) { f.values["currentScan"] = testScan(t, "running", "other") }, false},
		{"older UI still dispatching", func(f *fakeScanStateStore) {
			f.values["currentScan"] = testScan(t, "running")
			f.editScan(t, "running", "dispatching")
		}, true},
		{"agent already done", func(f *fakeScanStateStore) {
			f.values["currentScan"] = testScan(t, "running", "fixture", "other")
			testMerge(t, f, "fixture", 0)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, state, replies := sessionTestServer(testScan(t, "running", "fixture"))
			stream, _ := connect(t, srv)
			tc.edit(state)
			queueCommand(t, srv, scanCommand, "scan-request")
			reply := commandReplies(t, replies)["scan-request"]
			if reply.Success != tc.sends || (len(stream.frames) == 1) != tc.sends {
				t.Fatalf("reply %+v, frames %d, want sent=%v", reply, len(stream.frames), tc.sends)
			}
			if !tc.sends && (reply.Error == "" || strings.Contains(reply.Error, "not connected")) {
				t.Fatalf("the UI would send this command again: %q", reply.Error)
			}
			if srv.agentWorksOn("fixture", "scan-a") != tc.sends {
				t.Fatal("scan activity does not match the dispatch")
			}
		})
	}
}

func TestStreamAcceptsLargeResultsAndReportsTooLargeOnes(t *testing.T) {
	srv, responses, _, _ := sessionTestServer("")
	server := grpc.NewServer(srv.streamOptions()...)
	pb.RegisterHelloServiceServer(server, srv)
	// The server prints results. One line of megabytes freezes the CI runner.
	line := strings.Repeat("x", 1023) + "\n"
	listener := bufconn.Listen(1 << 20)
	t.Cleanup(server.Stop)
	go func() { _ = server.Serve(listener) }()
	client, err := grpc.NewClient("passthrough:///bufnet", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	open := func() pb.HelloService_ConnectStreamClient {
		stream, err := pb.NewHelloServiceClient(client).ConnectStream(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(heartbeatMessage(fixtureToken)); err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(); err != nil {
			t.Fatal(err)
		}
		return stream
	}
	send := func(stream pb.HelloService_ConnectStreamClient, size int) error {
		_ = stream.Send(&pb.AgentMessage{Type: pb.MessageType_RESULT, Payload: &pb.AgentMessage_Result{
			Result: &pb.CommandResult{Command: "whoami", CommandId: "fixture:big", Output: strings.Repeat(line, size/len(line))}}})
		_, err := stream.Recv()
		return err
	}
	old := open()
	if err := send(old, 5<<20); err != nil {
		t.Fatalf("5 MB result refused: %v", err)
	}
	if got := len(responses.output("cmd:response:fixture:fixture:big")); got != 5<<20 {
		t.Fatalf("stored %d bytes", got)
	}
	current := open()
	if _, err := old.Recv(); status.Code(err) != codes.Aborted {
		t.Fatalf("replaced agent sees %v, want Aborted", err)
	}
	if err := send(current, maxAgentMessageSize); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("oversized result: %v, want ResourceExhausted", err)
	}
}

func TestStreamsOfOneConnectionPushOutTheirOwn(t *testing.T) {
	var q firstMessageQueue
	agent := q.enter("192.0.2.66:1000") // same address as the flood
	for range 10 * maxFirstMessages {
		q.enter("192.0.2.66:2000")
	}
	select {
	case <-agent.evicted:
		t.Fatal("a flood over one connection pushed out an agent on another")
	default:
	}
	if q.size() != maxFirstMessages {
		t.Fatalf("%d waiting", q.size())
	}
}

func TestFindingsWithoutHostWaitForDNSAndThenFail(t *testing.T) {
	silence := &net.DNSError{Err: "i/o timeout", IsTimeout: true}
	unknown := &net.DNSError{Err: "no such host", IsNotFound: true}
	resolved := &net.DNSError{Err: "server misbehaving", IsTemporary: true} // systemd-resolved, short name
	free := []goapistore.HostEntry{{ID: "192.0.2.50", IP: "192.0.2.50"}}    // of another machine
	const output = `{"summary":{"host":"web-01"},"results":[{"template_id":"CVE-1","matched":true}]}`
	for _, tc := range []struct {
		name, status string
		dns          error
		recovers     bool
		findings     int
		reason       string
		hosts        []goapistore.HostEntry
	}{
		{"DNS recovers", "completed", silence, true, 1, "", nil},
		{"DNS stays away", "failed", silence, false, 0, "DNS did not answer", free},
		{"name unknown", "failed", unknown, false, 0, "does not lead to a host", nil},
		{"short name, server failure", "failed", resolved, false, 0, "does not lead to a host", free},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := decodeTestScan(t, testScan(t, "completed", "fixture"))
			before.Hosts = tc.hosts
			srv, _, state, _ := sessionTestServer(encodeTestScan(t, before))
			srv.resultRetryWindow = 100 * time.Millisecond
			if tc.recovers {
				srv.resultRetryWindow = 0 // default
			}
			var lookups atomic.Int32
			srv.lookupHost = func(_ context.Context, name string) ([]string, error) {
				if lookups.Add(1) > 4 && tc.recovers {
					return []string{"192.0.2.9"}, nil
				}
				if name == "fixture" && !errors.Is(tc.dns, resolved) {
					return nil, unknown
				}
				return nil, tc.dns
			}
			if err := srv.saveResult(receivedResult{agentID: "fixture", scanID: "scan-a",
				result: &pb.CommandResult{Output: output}}); err != nil {
				t.Fatal(err)
			}
			scan := decodeTestScan(t, state.value("currentScan"))
			meta, err := decodeAgentMetadata(scan.SubScans["agent"].Metadata)
			if err != nil {
				t.Fatal(err)
			}
			row := agentRow(&meta, "fixture")
			if scan.Status != tc.status || len(scan.Vulnerabilities) != tc.findings || row == nil || row.Status != tc.status {
				t.Fatalf("scan %s, findings %v, row %+v", scan.Status, scan.Vulnerabilities, row)
			}
			if tc.hosts != nil && len(scan.Hosts[0].Sources) != 0 {
				t.Fatalf("a failed agent claimed another machine: %+v", scan.Hosts)
			}
			if !tc.recovers && errors.Is(tc.dns, resolved) && lookups.Load() > 2 {
				t.Fatalf("%d lookups, want no retry", lookups.Load())
			}
			if !strings.Contains(row.Error, tc.reason) {
				t.Fatalf("reason %q", row.Error)
			}
		})
	}
}
