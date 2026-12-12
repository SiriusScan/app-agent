package server

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	pb "github.com/SiriusScan/app-agent/proto/hello"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type channelAgentStream struct {
	pb.HelloService_ConnectStreamServer
	ctx      context.Context
	initial  *pb.AgentMessage
	recvLoop chan struct{}
	frames   chan *pb.ServerMessage
	before   func(*pb.ServerMessage)
}

func (s *channelAgentStream) Context() context.Context { return s.ctx }

func (s *channelAgentStream) Recv() (*pb.AgentMessage, error) {
	if s.initial != nil {
		msg := s.initial
		s.initial = nil
		return msg, nil
	}
	close(s.recvLoop)
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (s *channelAgentStream) Send(msg *pb.ServerMessage) error {
	if s.before != nil {
		s.before(msg)
	}
	s.frames <- msg
	return nil
}

func newChannelAgentStream(ctx context.Context, token string) *channelAgentStream {
	return &channelAgentStream{
		ctx: ctx, initial: &pb.AgentMessage{AgentId: "fixture", AuthToken: token},
		recvLoop: make(chan struct{}), frames: make(chan *pb.ServerMessage, 8),
	}
}

func awaitTestValue[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case value := <-c:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for test synchronization")
		var zero T
		return zero
	}
}

func TestConnectStreamSendsWelcomeBeforeEnrollment(t *testing.T) {
	srv := authTestServer(&agentAuthKV{})
	stream := newChannelAgentStream(t.Context(), "")
	welcomeStarted := make(chan struct{})
	releaseWelcome := make(chan struct{})
	stream.before = func(msg *pb.ServerMessage) {
		if msg.GetId() == "welcome-status" {
			close(welcomeStarted)
			select {
			case <-releaseWelcome:
			case <-stream.ctx.Done():
			}
		}
	}
	go func() { _ = srv.ConnectStream(stream) }()
	awaitTestValue(t, welcomeStarted)

	// Both a direct command and a repository notification run while the
	// welcome is on the wire, before the agent can be discovered.
	notifyDone := make(chan bool, 1)
	rm := newRepositoryManagerWithStore(nil, srv.logger, t.TempDir(), srv, nil)
	go func() { notifyDone <- rm.notifyAgents(t.Context()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := srv.SendCommandToAgentContext(ctx, "fixture", "test-before-welcome"); err == nil || ctx.Err() != nil {
		t.Fatalf("command should find no registered agent while welcome is blocked: %v", err)
	}
	if !awaitTestValue(t, notifyDone) {
		t.Fatal("notification did not observe an empty connected-agent set")
	}

	close(releaseWelcome)
	awaitTestValue(t, stream.recvLoop)
	welcome := awaitTestValue(t, stream.frames)
	if welcome.GetId() != "welcome-status" || welcome.GetAuthToken() != "fake-new-token" {
		t.Fatalf("first frame should be the token-bearing welcome: %v", welcome)
	}
	if err := srv.SendCommandToAgentContext(t.Context(), "fixture", "test-after-welcome"); err != nil {
		t.Fatal(err)
	}
	if got := awaitTestValue(t, stream.frames).GetCommand().GetCommand(); got != "test-after-welcome" {
		t.Fatalf("unexpected second frame: %q", got)
	}
}

func TestReconnectKeepsSendSlotBoundToOriginalStream(t *testing.T) {
	srv := authTestServer(&agentAuthKV{})
	oldCtx, cancelOld := context.WithCancel(t.Context())
	defer cancelOld()
	oldStream := newChannelAgentStream(oldCtx, "")
	started := make(chan struct{})
	release := make(chan struct{})
	oldStream.before = func(msg *pb.ServerMessage) {
		if msg.GetCommand().GetCommand() == "old-in-flight" {
			close(started)
			select {
			case <-release:
			case <-oldCtx.Done():
			}
		}
	}
	oldDone := make(chan error, 1)
	go func() { oldDone <- srv.ConnectStream(oldStream) }()
	awaitTestValue(t, oldStream.recvLoop)
	token := awaitTestValue(t, oldStream.frames).GetAuthToken()

	srv.agentsMutex.RLock()
	oldConn := srv.agents["fixture"]
	srv.agentsMutex.RUnlock()
	sendDone := make(chan error, 1)
	go func() { sendDone <- srv.SendCommandToAgentContext(t.Context(), "fixture", "old-in-flight") }()
	awaitTestValue(t, started)

	newStream := newChannelAgentStream(t.Context(), token)
	go func() { _ = srv.ConnectStream(newStream) }()
	awaitTestValue(t, newStream.recvLoop)
	awaitTestValue(t, newStream.frames)
	if err := srv.SendCommandToAgentContext(t.Context(), "fixture", "new-stream"); err != nil {
		t.Fatal(err)
	}
	if got := awaitTestValue(t, newStream.frames).GetCommand().GetCommand(); got != "new-stream" {
		t.Fatalf("command landed on wrong stream: %q", got)
	}
	wait, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := srv.sendOnStream(wait, oldConn, &pb.ServerMessage{Id: "old-ack"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("old connection lost send serialization during reconnect: %v", err)
	}
	close(release)
	if err := awaitTestValue(t, sendDone); err != nil {
		t.Fatal(err)
	}
	if got := awaitTestValue(t, oldStream.frames).GetCommand().GetCommand(); got != "old-in-flight" {
		t.Fatalf("unexpected frame on old stream: %q", got)
	}
	cancelOld()
	_ = awaitTestValue(t, oldDone)
	if err := srv.SendCommandToAgentContext(t.Context(), "fixture", "after-old-disconnect"); err != nil {
		t.Fatalf("old disconnect removed the new stream: %v", err)
	}
}

func TestExpiredCommandDoesNotSendAfterStalledStreamUnblocks(t *testing.T) {
	srv := authTestServer(nil)
	stream := newChannelAgentStream(t.Context(), "")
	srv.agents["fixture"] = newAgentConn(stream)
	entered := make(chan struct{})
	release := make(chan struct{})
	stream.before = func(msg *pb.ServerMessage) {
		if msg.GetCommand().GetCommand() == "in-flight" {
			close(entered)
			select {
			case <-release:
			case <-stream.ctx.Done():
			}
		}
	}
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	firstDone := make(chan error, 1)
	go func() { firstDone <- srv.SendCommandToAgentContext(firstCtx, "fixture", "in-flight") }()
	awaitTestValue(t, entered)
	cancelFirst()
	if err := awaitTestValue(t, firstDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected caller cancellation while Send is blocked, got %v", err)
	}

	secondCtx, cancelSecond := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancelSecond()
	if err := srv.SendCommandToAgentContext(secondCtx, "fixture", "expired"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second command should expire without sending, got %v", err)
	}
	close(release)
	if err := srv.SendCommandToAgentContext(t.Context(), "fixture", "still-valid"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"in-flight", "still-valid"} {
		if got := awaitTestValue(t, stream.frames).GetCommand().GetCommand(); got != want {
			t.Fatalf("got command %q, want %q", got, want)
		}
	}
	select {
	case msg := <-stream.frames:
		t.Fatalf("expired command reached stream: %v", msg)
	case <-time.After(30 * time.Millisecond):
	}
}

func TestServerStopForcesDrainOfLiveConnectStream(t *testing.T) {
	srv := authTestServer(&agentAuthKV{})
	srv.server = grpc.NewServer()
	srv.grpcDrainTimeout = 30 * time.Millisecond
	pb.RegisterHelloServiceServer(srv.server, srv)
	listener := bufconn.Listen(1024 * 1024)
	t.Cleanup(srv.server.Stop)
	go func() { _ = srv.server.Serve(listener) }()

	client, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	stream, err := pb.NewHelloServiceClient(client).ConnectStream(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&pb.AgentMessage{AgentId: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if msg, err := stream.Recv(); err != nil || msg.GetId() != "welcome-status" {
		t.Fatalf("stream did not receive welcome: %v, %v", msg, err)
	}

	stopped := make(chan struct{})
	go func() {
		srv.Stop()
		close(stopped)
	}()
	awaitTestValue(t, stopped)
	if _, err := stream.Recv(); err == nil {
		t.Fatal("live stream stayed open after Stop")
	}
}
