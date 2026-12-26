package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/SiriusScan/app-agent/internal/config"
	pb "github.com/SiriusScan/app-agent/proto/hello"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestClassifyStreamError(t *testing.T) {
	old := func(format string, args ...any) error {
		return status.Error(codes.Unknown, fmt.Sprintf(format, args...))
	}
	cases := []struct {
		name string
		err  error
		want FailureClass
	}{
		{"unauthenticated", status.Error(codes.Unauthenticated, "agent token authentication failed"), FailureRejected},
		{"permission denied", status.Error(codes.PermissionDenied, "enrollment refused"), FailureRejected},
		{"duplicate", status.Error(codes.Aborted, "replaced"), FailureDuplicate},
		{"too large", status.Error(codes.ResourceExhausted, "error receiving message from agent: rpc error: code = ResourceExhausted desc = grpc: received message larger than max (5242900 vs. 4194304)"), FailureTooLarge},
		{"server overloaded", status.Error(codes.ResourceExhausted, "too many results in progress"), FailureNetwork},
		{"stopping", status.Error(codes.Unavailable, "agent token authentication failed: store unavailable"), FailureNetwork},
		{"text of a known code is ignored", status.Error(codes.Unavailable, "agent token authentication failed: token mismatch"), FailureNetwork},
		{"plain error", errors.New("agent token validation failed"), FailureNetwork},

		{"v1.1 unknown token", old("agent token validation failed: no token found for agent a: key 'agent_token:a' not found"), FailureRejected},
		{"v1.1 store down", old("agent token validation failed: no token found for agent a: valkey GET for key 'agent_token:a' failed: dial tcp: connection refused"), FailureNetwork},
		{"v1.1 no token sent", old("agent a must present auth_token"), FailureRejected},
		{"v1.1 enrollment not stored", old("failed to store agent token: EOF"), FailureNetwork},
		{"v1.2 wrong token", old("agent token authentication failed: invalid agent token: token mismatch for agent a"), FailureRejected},
		{"v1.2 credential", old("agent token authentication failed: enrollment credential rejected"), FailureRejected},
		{"v1.2 store missing", old("agent token authentication failed: agent authentication store unavailable"), FailureNetwork},
		{"v1.2 lookup", old("agent token authentication failed: agent token lookup failed: failed to check agent token: EOF"), FailureNetwork},
		{"v1.2 enrollment not stored", old("agent token authentication failed: failed to enroll agent: EOF"), FailureNetwork},
		{"other", old("error receiving message from agent: EOF"), FailureNetwork},
	}
	for _, tc := range cases {
		if got := classifyStreamError(tc.err); got != tc.want {
			t.Errorf("%s: class %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestHandshakeCutShortIsNetworkFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	end := NewAgent(&config.AgentConfig{ServerAddress: listener.Addr().String()}, zap.NewNop()).RunSession(ctx)
	if ctx.Err() != nil || end.Class != FailureNetwork {
		t.Fatalf("class %d: %v", end.Class, end.Err)
	}
}

func tokenAgent(t *testing.T, cfg *config.AgentConfig) *agentToken {
	t.Helper()
	return newAgentToken(cfg, zap.NewNop())
}

func writeToken(t *testing.T, path, token string) {
	t.Helper()
	if err := config.WriteTokenFile(path, token); err != nil {
		t.Fatal(err)
	}
}

func TestTokenFollowsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, "first")
	token := tokenAgent(t, &config.AgentConfig{TokenFilePath: path, AuthToken: "first"})

	writeToken(t, path, "second")
	token.reload()
	if token.value != "second" {
		t.Fatalf("replaced file ignored: %q", token.value)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	token.reload()
	if token.value != "" {
		t.Fatal("token kept after the operator deleted its file")
	}
	token.issued("third")
	if stored, _ := config.ReadTokenFile(path); stored != "third" {
		t.Fatalf("issued token not stored: %q", stored)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatalf("token file mode: %v %v", info, err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

func TestTokenHeldOnlyInMemoryIsKept(t *testing.T) {
	// A file where the token directory should be makes every write fail.
	blocker := filepath.Join(t.TempDir(), "dir")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, "token")
	token := tokenAgent(t, &config.AgentConfig{TokenFilePath: path})
	token.issued("only-copy")
	token.reload()
	if token.value != "only-copy" {
		t.Fatal("unsaved token was dropped")
	}

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	token.reload()
	if token.value != "only-copy" {
		t.Fatal("unsaved token was dropped because the file is missing")
	}
	token.save()
	if stored, _ := config.ReadTokenFile(path); stored != "only-copy" {
		t.Fatal("token not saved once the directory became writable")
	}
}

func TestTokenFromEnvironmentIgnoresFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	writeToken(t, path, "from-file")
	token := tokenAgent(t, &config.AgentConfig{TokenFilePath: path, AuthToken: "from-env", AuthTokenFromEnv: true})
	token.reload()
	token.save()
	if stored, _ := config.ReadTokenFile(path); token.value != "from-env" || stored != "from-file" {
		t.Fatal("environment token and token file were mixed up")
	}
}

// complete runs the next command of w as if it had produced output.
func complete(t *testing.T, w *workList, output string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	j, _ := w.next(ctx)
	if j == nil {
		t.Fatal("no command waiting")
	}
	w.finish(j, &pb.CommandResult{Output: output})
}

func sentIDs(w *workList) []string {
	ids := []string{}
	for r := w.nextResult(); r != nil; r = w.nextResult() {
		ids = append(ids, r.CommandId)
	}
	return ids
}

func TestResultIsSentOncePerSessionUntilAcknowledged(t *testing.T) {
	w := newWorkList(zap.NewNop())
	w.enqueue("c1", "scan --scan-id=s1")
	complete(t, w, "done")
	for i := range 10 {
		w.beginSession()
		if got := sentIDs(w); !reflect.DeepEqual(got, []string{"c1"}) {
			t.Fatalf("session %d sent %v", i+1, got)
		}
		if len(w.activeScans()) != 1 {
			t.Fatalf("session %d: scan no longer active", i+1)
		}
	}
	w.acknowledge("c1")
	w.beginSession()
	if got := sentIDs(w); len(got) != 0 {
		t.Fatalf("sent %v after the acknowledgment", got)
	}
}

func TestUnacknowledgedResultsAreLimited(t *testing.T) {
	w := newWorkList(zap.NewNop())
	for i := range maxUnacknowledged + 3 {
		w.enqueue(fmt.Sprint(i), fmt.Sprintf("scan --scan-id=s%d", i))
		complete(t, w, "done")
	}
	w.beginSession()
	if got := sentIDs(w); len(got) != maxUnacknowledged {
		t.Fatalf("sent %v", got)
	}
	<-w.resultReady
	for name, free := range map[string]func(){
		"acknowledged": func() { w.acknowledge("3") },
		"cancelled":    func() { w.cancelScan("s4") },
	} {
		free()
		select {
		case <-w.resultReady:
		default:
			t.Fatalf("%s: sender not woken", name)
		}
		if got := sentIDs(w); len(got) != 1 {
			t.Fatalf("%s: sent %v, want one more", name, got)
		}
	}
}

func TestWelcomeAnswerDoesNotReplaceRealResult(t *testing.T) {
	w := newWorkList(zap.NewNop())
	for i := range maxHeldResults {
		w.enqueue(fmt.Sprint(i), "command")
		complete(t, w, "done")
	}
	w.enqueue(welcomeCommandID, "internal:status")
	complete(t, w, "ok")
	if len(w.results) != maxHeldResults || w.results[0].msg.CommandId != "0" {
		t.Fatalf("%d results held, oldest %s", len(w.results), w.results[0].msg.CommandId)
	}
}

func TestOnlyTheRefusedResultIsReplaced(t *testing.T) {
	a := NewAgent(&config.AgentConfig{AgentID: "agent"}, zap.NewNop())
	for i, size := range []int{3 << 20, 2 << 20} {
		a.work.enqueue(fmt.Sprint(i), "command")
		complete(t, a.work, strings.Repeat("x", size))
	}
	a.work.beginSession()
	sentIDs(a.work)
	size := proto.Size(a.resultMessage(a.work.results[1].msg))
	for _, tc := range []struct {
		text     string
		replaced bool
	}{
		{"too many results in progress", false},
		{"grpc: received message larger than max (99 vs. 10)", false},
		{fmt.Sprintf("grpc: received message larger than max (%d vs. 10)", size), true},
	} {
		a.replaceRefused(status.Error(codes.ResourceExhausted, tc.text))
		if a.work.results[0].msg.ExitCode != 0 || (a.work.results[1].msg.ExitCode != 0) != tc.replaced {
			t.Fatalf("%s: wrong result replaced", tc.text)
		}
	}
}

func TestResultExpires(t *testing.T) {
	now := time.Now()
	w := newWorkList(zap.NewNop())
	w.now = func() time.Time { return now }
	w.enqueue("c1", "scan")
	complete(t, w, "done")
	now = now.Add(maxResultAge - time.Second)
	w.dropExpired()
	if len(w.results) != 1 {
		t.Fatal("result dropped too early")
	}
	now = now.Add(time.Second)
	w.dropExpired()
	if len(w.results) != 0 {
		t.Fatal("old result kept")
	}
}

func TestAcknowledgeByIDOrCommandText(t *testing.T) {
	w := newWorkList(zap.NewNop())
	w.beginSession()
	for _, id := range []string{"c1", "c2", "c3"} {
		w.enqueue(id, "same text")
		complete(t, w, "done")
	}
	w.acknowledge("same text")
	if len(w.results) != 3 {
		t.Fatal("acknowledged a result that was never sent")
	}
	sentIDs(w)
	w.acknowledge("c2")
	w.acknowledge("same text")
	w.acknowledge("unrelated")
	w.beginSession()
	if got := sentIDs(w); !reflect.DeepEqual(got, []string{"c3"}) {
		t.Fatalf("left %v, want c3", got)
	}
}

func TestWelcomeCommandsDoNotPileUp(t *testing.T) {
	w := newWorkList(zap.NewNop())
	w.enqueue("c1", "long scan")
	for range 5 {
		w.enqueue(welcomeCommandID, "internal:status")
	}
	complete(t, w, "")
	complete(t, w, "old status")
	w.enqueue(welcomeCommandID, "internal:status")
	if len(w.queue) != 1 || len(w.results) != 1 || w.results[0].msg.CommandId != "c1" {
		t.Fatalf("%d queued, %d results", len(w.queue), len(w.results))
	}
}

func TestQueueAndResultsAreBounded(t *testing.T) {
	w := newWorkList(zap.NewNop())
	for i := range maxQueuedCommands + 1 {
		w.enqueue(fmt.Sprint(i), "command")
	}
	if len(w.queue) != maxQueuedCommands || len(w.results) != 1 || w.results[0].msg.ExitCode == 0 {
		t.Fatalf("%d queued, results %v", len(w.queue), w.results)
	}
	big := strings.Repeat("x", maxHeldBytes/4)
	for range 5 {
		complete(t, w, big)
	}
	if len(w.results) != 3 {
		t.Fatalf("%d large results held", len(w.results))
	}
}

func TestCancelScan(t *testing.T) {
	w := newWorkList(zap.NewNop())
	w.enqueue("done", "scan --scan-id=s1")
	complete(t, w, "done")
	w.enqueue("running", "scan --scan-id=s1")
	w.enqueue("other", "scan --scan-id=s2")
	w.enqueue("queued", "scan --scan-id=s1")
	j, ctx := w.next(context.Background())
	if got := w.activeScans(); !reflect.DeepEqual(got, []string{"s1", "s2"}) {
		t.Fatalf("active scans %v", got)
	}
	if !w.cancelScan("s1") || w.cancelScan("unknown") || w.cancelScan("") {
		t.Fatal("wrong scan cancelled")
	}
	if ctx.Err() == nil {
		t.Fatal("running command not cancelled")
	}
	if got := w.activeScans(); !reflect.DeepEqual(got, []string{"s2"}) {
		t.Fatalf("active scans after cancel %v", got)
	}
	w.finish(j, &pb.CommandResult{Output: "partial"})
	if len(w.results) != 0 || len(w.queue) != 1 || w.queue[0].id != "other" {
		t.Fatal("cancelled scan left a result or a queued command")
	}
}

func TestFinishedScanKeepsItsContext(t *testing.T) {
	w := newWorkList(zap.NewNop())
	w.enqueue("c1", "scan --scan-id=s1")
	j, ctx := w.next(context.Background())
	w.finish(j, &pb.CommandResult{})
	w.beginSession()
	sentIDs(w)
	w.acknowledge("c1")
	if ctx.Err() != nil {
		t.Fatal("a scan's background API submission would have been cancelled")
	}
}
