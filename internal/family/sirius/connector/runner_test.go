package connector

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SiriusScan/app-agent/internal/commands"
	"github.com/SiriusScan/app-agent/internal/config"
	pb "github.com/SiriusScan/app-agent/proto/hello"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const testTimeout = 20 * time.Second

type commandFunc func(ctx context.Context, info commands.AgentInfo, args string) (string, error)

func (f commandFunc) Execute(ctx context.Context, info commands.AgentInfo, _, args string) (string, error) {
	return f(ctx, info, args)
}

var (
	gateStarted = make(chan struct{}, 10)
	gateOpen    = make(chan struct{})
	counted     = make(chan struct{}, 1)
)

func init() {
	commands.Register("internal:status", commandFunc(func(context.Context, commands.AgentInfo, string) (string, error) {
		return "ok", nil
	}))
	// Ends when the test opens the gate, or with the context.
	commands.Register("test:gate", commandFunc(func(ctx context.Context, _ commands.AgentInfo, _ string) (string, error) {
		gateStarted <- struct{}{}
		select {
		case <-gateOpen:
			return "gate passed", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}))
	// Ignores cancellation.
	commands.Register("test:stubborn", commandFunc(func(context.Context, commands.AgentInfo, string) (string, error) {
		gateStarted <- struct{}{}
		<-gateOpen
		return "", nil
	}))
	commands.Register("test:count", commandFunc(func(context.Context, commands.AgentInfo, string) (string, error) {
		counted <- struct{}{}
		return "counted", nil
	}))
	commands.Register("test:big", commandFunc(func(context.Context, commands.AgentInfo, string) (string, error) {
		return strings.Repeat("x", 5<<20), nil
	}))
	commands.Register("test:binary", commandFunc(func(context.Context, commands.AgentInfo, string) (string, error) {
		return "a\xffb", nil
	}))
	commands.Register("test:sync", commandFunc(func(ctx context.Context, info commands.AgentInfo, _ string) (string, error) {
		_ = info.TemplateSync.SyncFromServer(ctx) // fails while disconnected
		return "synced", nil
	}))
}

// session is one accepted stream, seen from the server.
type session struct {
	stream  pb.HelloService_ConnectStreamServer
	first   *pb.AgentMessage
	results chan *pb.CommandResult // without the answers to the welcome command
	ended   chan struct{}
}

func (s *session) command(t *testing.T, id, command string) {
	t.Helper()
	s.send(t, &pb.ServerMessage{Id: id, Type: pb.MessageType_COMMAND,
		Payload: &pb.ServerMessage_Command{Command: &pb.CommandRequest{Command: command}}})
}

func (s *session) acknowledge(t *testing.T, id string) {
	t.Helper()
	s.send(t, &pb.ServerMessage{Type: pb.MessageType_ACKNOWLEDGMENT,
		Payload: &pb.ServerMessage_Acknowledgment{Acknowledgment: &pb.Acknowledgment{CommandId: id}}})
}

func (s *session) send(t *testing.T, msg *pb.ServerMessage) {
	t.Helper()
	if err := s.stream.Send(msg); err != nil {
		t.Fatal(err)
	}
}

func (s *session) result(t *testing.T) *pb.CommandResult {
	t.Helper()
	return receive(t, s.results, "a command result")
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for " + what)
		panic("unreachable")
	}
}

// fakeServer is an agent server that can be stopped and started again on the
// same address.
type fakeServer struct {
	pb.UnimplementedHelloServiceServer
	addr     string
	grpc     *grpc.Server
	sessions chan *session

	attempts  atomic.Int32
	streams   atomic.Int32
	overlaps  atomic.Int32
	mu        sync.Mutex
	authorize func(first *pb.AgentMessage) (newToken string, err error)
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	s := &fakeServer{addr: "127.0.0.1:0", sessions: make(chan *session, 10)}
	s.start(t)
	t.Cleanup(func() { s.grpc.Stop() })
	return s
}

func (s *fakeServer) start(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	s.addr = listener.Addr().String()
	s.grpc = grpc.NewServer()
	pb.RegisterHelloServiceServer(s.grpc, s)
	server := s.grpc
	go func() { _ = server.Serve(listener) }()
}

func (s *fakeServer) setAuthorize(f func(*pb.AgentMessage) (string, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authorize = f
}

func (s *fakeServer) ConnectStream(stream pb.HelloService_ConnectStreamServer) error {
	if s.streams.Add(1) > 1 {
		s.overlaps.Add(1)
	}
	defer s.streams.Add(-1)
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	s.attempts.Add(1)
	s.mu.Lock()
	authorize := s.authorize
	s.mu.Unlock()
	welcome := &pb.ServerMessage{Id: "welcome-status", Type: pb.MessageType_COMMAND,
		Payload: &pb.ServerMessage_Command{Command: &pb.CommandRequest{Command: "internal:status"}}}
	if authorize != nil {
		if welcome.AuthToken, err = authorize(first); err != nil {
			return err
		}
	}
	if err := stream.Send(welcome); err != nil {
		return err
	}
	current := &session{stream: stream, first: first, results: make(chan *pb.CommandResult, 100), ended: make(chan struct{})}
	defer close(current.ended)
	s.sessions <- current
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		if r := msg.GetResult(); r != nil && r.CommandId != "welcome-status" {
			current.results <- r
		}
	}
}

type running struct {
	runner *Runner
	stop   context.CancelFunc
	done   chan error
	logs   *observer.ObservedLogs
}

func (s *fakeServer) config(t *testing.T) *config.AgentConfig {
	t.Helper()
	return &config.AgentConfig{
		ServerAddress: s.addr, GRPCTransport: config.GRPCTransportInsecureLoopback,
		AgentID: "agent", AuthToken: "token", TokenFilePath: filepath.Join(t.TempDir(), "token"),
	}
}

func soon(ctx context.Context, _ time.Duration) bool { return wait(ctx, 5*time.Millisecond) }

func startRunner(t *testing.T, cfg *config.AgentConfig, waitFunc func(context.Context, time.Duration) bool) *running {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // template cache
	core, logs := observer.New(zapcore.InfoLevel)
	r := NewRunner(cfg, zap.New(core))
	r.wait = waitFunc
	ctx, cancel := context.WithCancel(context.Background())
	run := &running{runner: r, stop: cancel, done: make(chan error, 1), logs: logs}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		run.done <- r.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	return run
}

func TestReconnectsWithoutLeaksOrDuplicateStreams(t *testing.T) {
	server := newFakeServer(t)
	startRunner(t, server.config(t), soon)

	instance := ""
	baseline := 0
	for i := range 21 {
		s := receive(t, server.sessions, "a session")
		beat := s.first.GetHeartbeat()
		if i == 0 {
			instance = beat.GetInstanceId()
		}
		if instance == "" || beat.GetInstanceId() != instance {
			t.Fatalf("instance ID changed from %q to %q", instance, beat.GetInstanceId())
		}
		s.command(t, "c", "test:sync")
		if r := s.result(t); r.CommandId != "c" || r.Output != "synced" {
			t.Fatalf("result %v", r)
		}
		s.acknowledge(t, "c")
		if i == 2 {
			baseline = settledGoroutines(0)
		}
		if i == 20 {
			if n := settledGoroutines(baseline); n > baseline {
				buf := make([]byte, 1<<20)
				t.Fatalf("%d goroutines after 20 reconnects, %d after 2\n%s", n, baseline, buf[:runtime.Stack(buf, true)])
			}
			break
		}
		server.grpc.Stop()
		server.start(t)
	}
	if n := server.overlaps.Load(); n != 0 {
		t.Fatalf("%d streams were opened while another was open", n)
	}
}

// settledGoroutines waits until the goroutine count is at most want, or until
// it stops changing, and returns it.
func settledGoroutines(want int) int {
	n := runtime.NumGoroutine()
	for same := 0; same < 20 && n > want; {
		time.Sleep(10 * time.Millisecond)
		if now := runtime.NumGoroutine(); now == n {
			same++
		} else {
			n, same = now, 0
		}
	}
	return n
}

func TestResultFinishedWhileDisconnectedIsDeliveredOnce(t *testing.T) {
	server := newFakeServer(t)
	startRunner(t, server.config(t), soon)

	s := receive(t, server.sessions, "a session")
	s.command(t, "c1", "test:gate --scan-id=s1")
	receive(t, gateStarted, "the command to start")
	server.grpc.Stop()
	gateOpen <- struct{}{} // still running although the session ended
	server.start(t)

	s = receive(t, server.sessions, "a second session")
	if got := s.first.GetHeartbeat().GetActiveScanIds(); !reflect.DeepEqual(got, []string{"s1"}) {
		t.Fatalf("active scans %v", got)
	}
	if r := s.result(t); r.CommandId != "c1" || r.Output != "gate passed" || r.ExitCode != 0 {
		t.Fatalf("result %v", r)
	}
	s.acknowledge(t, "c1")
	s.command(t, "c2", "test:sync")
	if r := s.result(t); r.CommandId != "c2" {
		t.Fatalf("result sent twice: %v", r)
	}
	server.grpc.Stop()
	server.start(t)

	s = receive(t, server.sessions, "a third session")
	if got := s.first.GetHeartbeat().GetActiveScanIds(); len(got) != 0 {
		t.Fatalf("active scans %v", got)
	}
	// c2 was not acknowledged, so it comes again; c1 was.
	if r := s.result(t); r.CommandId != "c2" {
		t.Fatalf("expected c2 again, got %v", r)
	}
}

// A server that saves slowly ends the connection when more than 32 results are
// in progress, so a backlog must arrive in small portions.
func TestBacklogIsDeliveredToSlowServer(t *testing.T) {
	for _, total := range []int{33, 100} {
		t.Run(strconv.Itoa(total), func(t *testing.T) {
			server := newFakeServer(t)
			startRunner(t, server.config(t), soon)
			s := receive(t, server.sessions, "a session")
			for i := range total {
				s.command(t, strconv.Itoa(i), "test:count")
				receive(t, counted, "the command to run")
			}
			server.grpc.Stop() // nothing was acknowledged
			server.start(t)

			s = receive(t, server.sessions, "a second session")
			seen := map[string]bool{}
			for len(seen) < total {
				batch := []*pb.CommandResult{s.result(t)}
				for quiet := false; !quiet; {
					select {
					case r := <-s.results:
						batch = append(batch, r)
					case <-time.After(30 * time.Millisecond):
						quiet = true
					}
				}
				if len(batch) > 8 {
					t.Fatalf("%d results sent without an acknowledgment", len(batch))
				}
				for _, r := range batch {
					if seen[r.CommandId] || r.Output != "counted" {
						t.Fatalf("result %v repeated or changed", r)
					}
					seen[r.CommandId] = true
					s.acknowledge(t, r.CommandId)
				}
			}
			if n := server.attempts.Load(); n != 2 {
				t.Fatalf("%d connections, want 2", n)
			}
		})
	}
}

// steps lets a test control the pauses between sessions.
type steps struct {
	delays chan time.Duration
	next   chan struct{}
}

func newSteps() *steps {
	return &steps{delays: make(chan time.Duration), next: make(chan struct{})}
}

func (s *steps) wait(ctx context.Context, delay time.Duration) bool {
	select {
	case s.delays <- delay:
	case <-ctx.Done():
		return false
	}
	select {
	case <-s.next:
		return true
	case <-ctx.Done():
		return false
	}
}

func isSlow(d time.Duration) bool { return d >= 270*time.Second && d <= 330*time.Second }

func TestRejectedTokenRetriesSlowlyAndRecovers(t *testing.T) {
	server := newFakeServer(t)
	server.setAuthorize(func(first *pb.AgentMessage) (string, error) {
		if first.AuthToken == "good" {
			return "", nil
		}
		return "", status.Error(codes.Unauthenticated, "agent token authentication failed")
	})
	cfg := server.config(t)
	cfg.AuthToken = "bad"
	if err := config.WriteTokenFile(cfg.TokenFilePath, "bad"); err != nil {
		t.Fatal(err)
	}
	pause := newSteps()
	run := startRunner(t, cfg, pause.wait)

	for i := int32(1); i <= 3; i++ {
		if d := receive(t, pause.delays, "a pause"); !isSlow(d) {
			t.Fatalf("retry after %s", d)
		}
		if n := server.attempts.Load(); n != i {
			t.Fatalf("%d attempts in %d periods", n, i)
		}
		if i == 3 {
			if err := config.WriteTokenFile(cfg.TokenFilePath, "good"); err != nil {
				t.Fatal(err)
			}
		}
		pause.next <- struct{}{}
	}
	receive(t, server.sessions, "a session with the new token")

	errorLogs := run.logs.FilterLevelExact(zapcore.ErrorLevel).All()
	if len(errorLogs) != 1 || !strings.Contains(errorLogs[0].Message, cfg.TokenFilePath) {
		t.Fatalf("want one error naming the token file, got %v", errorLogs)
	}
	for _, entry := range run.logs.All() {
		for _, value := range entry.ContextMap() {
			if value == "bad" || value == "good" {
				t.Fatalf("token logged: %v", entry)
			}
		}
	}
}

func TestDeletedTokenFileEnrollsAgain(t *testing.T) {
	server := newFakeServer(t)
	server.setAuthorize(func(first *pb.AgentMessage) (string, error) {
		switch {
		case first.AuthToken == "fresh":
			return "", nil
		case first.AuthToken == "" && first.EnrollmentCredential == "credential":
			return "fresh", nil
		}
		return "", status.Error(codes.Unauthenticated, "agent token authentication failed")
	})
	cfg := server.config(t)
	cfg.AuthToken, cfg.EnrollmentCredential = "revoked", "credential"
	if err := config.WriteTokenFile(cfg.TokenFilePath, "revoked"); err != nil {
		t.Fatal(err)
	}
	pause := newSteps()
	startRunner(t, cfg, pause.wait)

	receive(t, pause.delays, "a pause")
	pause.next <- struct{}{}
	receive(t, pause.delays, "a second pause: a rejected agent must not enroll by itself")
	if err := os.Remove(cfg.TokenFilePath); err != nil {
		t.Fatal(err)
	}
	pause.next <- struct{}{}
	s := receive(t, server.sessions, "an enrolled session")
	s.command(t, "c1", "test:sync")
	s.result(t)
	if stored, _ := config.ReadTokenFile(cfg.TokenFilePath); stored != "fresh" {
		t.Fatal("new token not stored")
	}

	server.grpc.Stop()
	receive(t, pause.delays, "a pause after the server stopped")
	server.start(t)
	pause.next <- struct{}{}
	if s := receive(t, server.sessions, "a session with the token"); s.first.AuthToken != "fresh" || s.first.EnrollmentCredential != "" {
		t.Fatal("agent did not come back with its token")
	}
}

func TestUnavailableAuthStoreIsNotARejection(t *testing.T) {
	server := newFakeServer(t)
	server.setAuthorize(func(*pb.AgentMessage) (string, error) {
		return "", status.Error(codes.Unknown, "agent token authentication failed: agent authentication store unavailable")
	})
	pause := newSteps()
	run := startRunner(t, server.config(t), pause.wait)
	for range 8 {
		if d := receive(t, pause.delays, "a pause"); d > time.Minute {
			t.Fatalf("retry after %s", d)
		}
		pause.next <- struct{}{}
	}
	receive(t, pause.delays, "a pause")
	if n := run.logs.FilterLevelExact(zapcore.ErrorLevel).Len(); n != 0 {
		t.Fatalf("%d errors logged for a passing failure", n)
	}
}

func TestDuplicateAgentRetriesSlowly(t *testing.T) {
	server := newFakeServer(t)
	server.setAuthorize(func(*pb.AgentMessage) (string, error) {
		return "", status.Error(codes.Aborted, "replaced by a newer connection")
	})
	pause := newSteps()
	startRunner(t, server.config(t), pause.wait)
	if d := receive(t, pause.delays, "a pause"); !isSlow(d) {
		t.Fatalf("retry after %s", d)
	}
}

func TestCancelScanStopsRunningCommand(t *testing.T) {
	server := newFakeServer(t)
	startRunner(t, server.config(t), soon)
	s := receive(t, server.sessions, "a session")
	s.command(t, "c1", "test:gate --scan-id=s1")
	receive(t, gateStarted, "the scan to start")
	s.command(t, "c2", "test:sync")
	s.send(t, &pb.ServerMessage{Type: pb.MessageType_CANCEL_SCAN, CancelScan: &pb.CancelScan{ScanId: "s1"}})
	if r := s.result(t); r.CommandId != "c2" {
		t.Fatalf("result for a cancelled scan: %v", r)
	}
	server.grpc.Stop()
	server.start(t)
	if got := receive(t, server.sessions, "a session").first.GetHeartbeat().GetActiveScanIds(); len(got) != 0 {
		t.Fatalf("active scans %v", got)
	}
}

func TestTooLargeResultIsReportedAsFailed(t *testing.T) {
	server := newFakeServer(t) // accepts 4 MB, like older servers
	startRunner(t, server.config(t), soon)
	s := receive(t, server.sessions, "a session")
	s.command(t, "c1", "test:big")
	s = receive(t, server.sessions, "a session after the large result")
	if r := s.result(t); r.CommandId != "c1" || r.ExitCode == 0 || !strings.Contains(r.Error, "too large") {
		t.Fatalf("result %v", r)
	}
}

func TestBinaryOutputDoesNotEndTheSession(t *testing.T) {
	server := newFakeServer(t)
	startRunner(t, server.config(t), soon)
	s := receive(t, server.sessions, "a session")
	s.command(t, "c1", "test:binary")
	if r := s.result(t); r.Output != "a\uFFFDb" {
		t.Fatalf("output %q", r.Output)
	}
}

func TestStopsPromptlyInEveryState(t *testing.T) {
	stopAndCheck := func(t *testing.T, run *running) {
		t.Helper()
		start := time.Now()
		run.stop()
		if err := receive(t, run.done, "the agent to stop"); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("stopping took %s", took)
		}
	}

	t.Run("waiting", func(t *testing.T) {
		server := newFakeServer(t)
		server.grpc.Stop()
		waiting := make(chan struct{}, 1)
		run := startRunner(t, server.config(t), func(ctx context.Context, _ time.Duration) bool {
			waiting <- struct{}{}
			return wait(ctx, time.Hour)
		})
		receive(t, waiting, "the pause")
		stopAndCheck(t, run)
	})
	t.Run("connecting", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = listener.Close() }()
		// TLS to a peer that accepts and then says nothing.
		run := startRunner(t, &config.AgentConfig{ServerAddress: listener.Addr().String(), AgentID: "agent"}, soon)
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		stopAndCheck(t, run)
	})
	t.Run("waiting for the welcome", func(t *testing.T) {
		server := newFakeServer(t)
		asked, release := make(chan struct{}, 1), make(chan struct{})
		defer close(release)
		server.setAuthorize(func(*pb.AgentMessage) (string, error) {
			asked <- struct{}{}
			<-release
			return "", nil
		})
		run := startRunner(t, server.config(t), soon)
		receive(t, asked, "the first message")
		stopAndCheck(t, run)
	})
	t.Run("connected", func(t *testing.T) {
		server := newFakeServer(t)
		run := startRunner(t, server.config(t), soon)
		s := receive(t, server.sessions, "a session")
		stopAndCheck(t, run)
		receive(t, s.ended, "the stream to end")
	})
	t.Run("running a command that ignores cancellation", func(t *testing.T) {
		server := newFakeServer(t)
		run := startRunner(t, server.config(t), soon)
		receive(t, server.sessions, "a session").command(t, "c1", "test:stubborn")
		receive(t, gateStarted, "the command to start")
		stopAndCheck(t, run)
		gateOpen <- struct{}{}
	})
}

func TestInvalidLocalConfigurationEndsRun(t *testing.T) {
	for name, cfg := range map[string]*config.AgentConfig{
		"transport": {ServerAddress: "127.0.0.1:1", GRPCTransport: "plaintext"},
		"CA file":   {ServerAddress: "127.0.0.1:1", TLSCAFile: filepath.Join(t.TempDir(), "missing.pem")},
	} {
		if err := NewRunner(cfg, zap.NewNop()).Run(context.Background()); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestBackoffDelays(t *testing.T) {
	for range 200 {
		var b backoff
		for _, full := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
			full *= time.Second
			if d := b.next(); d < full/2 || d > full {
				t.Fatalf("delay %s, want %s to %s", d, full/2, full)
			}
		}
		if d := b.slow(); !isSlow(d) {
			t.Fatalf("slow delay %s", d)
		}
		b.next()
		b.reset()
		if d := b.next(); d > time.Second {
			t.Fatalf("delay after reset %s", d)
		}
	}
}
