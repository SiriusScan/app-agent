//go:build faults

package faulttest

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Agent IDs are addresses so that the server maps each agent to its own host without DNS.
const (
	busyID = "10.77.0.1"
	doneID = "10.77.0.2"
)

func oneAgent(t *testing.T) (*lab, *agent) {
	t.Helper()
	l := newLab(t)
	l.startServer()
	a := l.newAgent(busyID)
	a.start()
	a.waitConnected(30 * time.Second)
	return l, a
}

func twoAgents(t *testing.T, grace time.Duration) (l *lab, busy, done *agent) {
	t.Helper()
	l = newLab(t)
	l.grace = grace
	l.startServer()
	busy, done = l.newAgent(busyID), l.newAgent(doneID)
	busy.start()
	done.start()
	busy.waitConnected(30 * time.Second)
	done.waitConnected(30 * time.Second)
	return l, busy, done
}

// back waits until agents are connected after a server restart. Agents from before automatic
// reconnection end with the server; whoever runs them has to start them again.
func (l *lab) back(agents ...*agent) {
	l.t.Helper()
	for _, a := range agents {
		if oldAgent {
			// It runs a scan in its receive loop and sees the lost server only after the scan.
			a.release()
			if !a.waitExit(30 * time.Second) {
				l.fatalf("the old agent %s neither reconnected nor ended", a.id)
			}
			l.event("old agent %s ended with the server, as expected; starting it again", a.id)
			a.start()
		}
	}
	for _, a := range agents {
		a.waitConnected(reconnectLimit)
	}
}

type footprint struct{ goroutines, threads, sockets, established, serverStreams int }

func (f footprint) String() string {
	return fmt.Sprintf("agent goroutines %d, threads %d, TCP sockets %d, connections to the server %d; server streams %d",
		f.goroutines, f.threads, f.sockets, f.established, f.serverStreams)
}

func (l *lab) measure(a *agent) footprint {
	var f footprint
	f.goroutines, _ = a.goroutines()
	f.threads = a.threads()
	f.sockets, f.established = a.connections(l.serverPort)
	_, stacks := l.server.goroutines()
	f.serverStreams = strings.Count(stacks, "server.(*Server).ConnectStream(")
	return f
}

// quietFootprint waits for work after a connect to end (the first template sync starts
// 3 s later) and returns the lowest goroutine count seen.
func (l *lab) quietFootprint(a *agent) footprint {
	time.Sleep(4 * time.Second)
	best := l.measure(a)
	for i := 0; i < 6; i++ {
		time.Sleep(500 * time.Millisecond)
		if next := l.measure(a); next.goroutines < best.goroutines {
			best = next
		}
	}
	return best
}

// A. The server goes away and comes back. The same agent process connects again and works.
func TestReconnect(t *testing.T) {
	l, a := oneAgent(t)
	l.mustRunCommand(a)
	first := l.quietFootprint(a)
	l.event("before: %s", first)
	pid := a.pid()

	for round := 1; round <= rounds; round++ {
		l.stopServer(syscall.SIGTERM)
		time.Sleep(downtime)
		l.event("round %d: the server was away for %s", round, downtime)
		l.startServer()
		listening := time.Now()
		l.back(a)
		took := time.Since(listening)
		if !oldAgent && a.pid() != pid {
			l.fatalf("round %d: the agent is another process", round)
		}
		if ids := l.connectedAgents(); len(ids) != 1 {
			l.fatalf("round %d: one agent is listed as %v", round, ids)
		}
		l.mustRunCommand(a)

		now := l.quietFootprint(a)
		l.event("round %d: reconnected in %.1f s; %s", round, took.Seconds(), now)
		if now.established != 1 {
			l.errorf("round %d: %d connections to the server, want 1", round, now.established)
		}
		if now.serverStreams > 1 {
			l.errorf("round %d: the server has %d streams, want 1", round, now.serverStreams)
		}
		if oldAgent {
			continue // a new process each round
		}
		// A leak adds at least one per round and passes the allowance by the last one.
		if now.goroutines > first.goroutines+2 {
			_, stacks := a.goroutines()
			l.errorf("round %d: goroutines grew from %d to %d\n%s", round, first.goroutines, now.goroutines, stacks)
		}
		if now.sockets > first.sockets {
			l.errorf("round %d: TCP sockets grew from %d to %d", round, first.sockets, now.sockets)
		}
		if now.threads > first.threads+8 {
			l.errorf("round %d: threads grew from %d to %d", round, first.threads, now.threads)
		}
	}
}

// B1. The server is killed during a scan. The working agent comes back and finishes.
func TestServerKilledDuringScanAgentReturns(t *testing.T) {
	l, busy, done := twoAgents(t, disconnectGrace)
	id := l.twoAgentScan(busy, done)
	l.stopServer(syscall.SIGKILL)
	time.Sleep(2 * time.Second)
	l.startServer()
	l.back(busy, done)

	if oldServer {
		// An old server forgets which commands it sent, so this scan cannot end.
		// The agent must still be usable.
		busy.release()
		l.checkNewScan(busy, done)
		return
	}
	if oldAgent {
		// The agent that did the work is gone and its replacement knows nothing about the scan.
		state := l.waitScan(id, "end of the scan", l.grace+supervisorSlack, settled)
		l.expect(state, "failed", map[*agent]string{busy: "failed", done: "completed"})
		l.checkNewScan(busy, done)
		return
	}

	// The agent is back and still works, so the grace period must not end its part.
	time.Sleep(l.grace + 8*time.Second)
	if state, _, _ := l.scan(); terminal(state.row(busy.id).Status) || terminal(state.Status) {
		l.fatalf("the scan ended while its agent was connected and working: %s", state)
	}
	l.event("still running after the grace period of %s", l.grace)
	busy.release()
	state := l.waitScan(id, "end of the scan", 30*time.Second, settled)
	l.expect(state, "completed", map[*agent]string{busy: "completed", done: "completed"})
	if runs := busy.runs(); runs != 1 {
		l.errorf("the agent ran the scan %d times, want 1", runs)
	}
	l.checkNewScan(busy, done)
}

// B2. The server is killed during a scan and the working agent never comes back.
func TestServerAndAgentKilledDuringScan(t *testing.T) {
	if oldServer {
		t.Skip("an old server has no limit for a lost agent")
	}
	l, busy, done := twoAgents(t, disconnectGrace)
	id := l.twoAgentScan(busy, done)
	l.stopServer(syscall.SIGKILL)
	busy.kill()
	l.event("agent %s killed", busy.id)
	time.Sleep(2 * time.Second)
	l.startServer()
	l.back(done)

	state := l.waitScan(id, "end of the scan", l.grace+supervisorSlack, settled)
	l.expect(state, "failed", map[*agent]string{busy: "failed", done: "completed"})
	l.checkNewScan(done)
	busy.start()
	busy.waitConnected(30 * time.Second)
	l.checkNewScan(busy, done)
}

// B3. Only the agent is lost; the server keeps running.
func TestAgentKilledDuringScan(t *testing.T) {
	if oldServer {
		t.Skip("an old server has no limit for a lost agent")
	}
	l, busy, done := twoAgents(t, disconnectGrace)
	id := l.twoAgentScan(busy, done)
	busy.kill()
	l.event("agent %s killed", busy.id)
	state := l.waitScan(id, "end of the scan", l.grace+supervisorSlack, settled)
	l.expect(state, "failed", map[*agent]string{busy: "failed", done: "completed"})
	l.checkNewScan(done)
}

// C1. The broker restarts during a scan and the agent finishes while it is away.
func TestBrokerRestartDuringScan(t *testing.T) {
	l, busy, done := twoAgents(t, disconnectGrace)
	id := l.twoAgentScan(busy, done)
	container := os.Getenv("FAULT_RABBITMQ_CONTAINER")
	t.Cleanup(func() { l.docker("start", container); _ = waitBroker(90 * time.Second) })
	l.docker("stop", "-t", "10", container)
	l.event("RabbitMQ stopped")
	busy.release()
	time.Sleep(brokerDowntime)
	l.docker("start", container)
	if err := waitBroker(90 * time.Second); err != nil {
		l.fatalf("RabbitMQ did not come back: %v", err)
	}
	l.event("RabbitMQ is back")
	state := l.waitScan(id, "end of the scan", 30*time.Second, settled)
	l.expect(state, "completed", map[*agent]string{busy: "completed", done: "completed"})

	// The server looks for the broker again with a delay of up to 30 s.
	var err error
	if !eventually(75*time.Second, func() bool { err = l.runCommand(busy); return err == nil }) {
		l.fatalf("no command works after the broker restart: %v", err)
	}
	l.event("commands work again")
	l.checkNewScan(busy, done)
}

// C2. Valkey restarts during a scan, keeps its data, and the result arrives while it is away.
func TestValkeyRestartDuringScan(t *testing.T) {
	l, busy, done := twoAgents(t, disconnectGrace)
	id := l.twoAgentScan(busy, done)
	container := os.Getenv("FAULT_VALKEY_CONTAINER")
	t.Cleanup(func() { l.docker("start", container); l.waitValkey() })
	l.docker("stop", "-t", "10", container)
	l.event("Valkey stopped")
	busy.release()
	time.Sleep(valkeyDowntime)
	l.docker("start", container)
	l.waitValkey()
	l.event("Valkey is back after %s", valkeyDowntime)
	for _, a := range []*agent{busy, done} {
		if !a.running() {
			l.fatalf("agent %s ended while Valkey was away", a.id)
		}
	}
	if oldServer {
		// An old server drops a result it cannot store.
		l.checkNewScan(busy, done)
		return
	}
	state := l.waitScan(id, "end of the scan", 60*time.Second, settled)
	l.expect(state, "completed", map[*agent]string{busy: "completed", done: "completed"})
	l.checkNewScan(busy, done)
}

func (l *lab) waitValkey() {
	l.t.Helper()
	if !eventually(60*time.Second, func() bool {
		ctx, cancel := l.ctx()
		defer cancel()
		return l.kv.Do(ctx, l.kv.B().Ping().Build()).Error() == nil
	}) {
		l.fatalf("Valkey did not come back")
	}
}

func (l *lab) cancelScan() {
	l.t.Helper()
	l.updateScan(func(state *scanState, fields map[string]any) bool {
		if state.Status != "running" {
			l.fatalf("cannot cancel, the scan is %s", state.Status)
		}
		fields["status"] = "cancelling"
		return true
	})
	l.event("cancel requested")
}

// D1. Cancel works when the agent is gone.
func TestCancelWhileAgentIsGone(t *testing.T) {
	if oldServer {
		t.Skip("an old server does not act on a cancelled agent scan")
	}
	// The grace period is long, so only the cancellation can end the scan.
	l, busy, done := twoAgents(t, 10*time.Minute)
	id := l.twoAgentScan(busy, done)
	busy.kill()
	l.event("agent %s killed", busy.id)
	time.Sleep(time.Second)
	l.cancelScan()
	state := l.waitScan(id, "end of the scan", cancelLimit, settled)
	l.expect(state, "cancelled", map[*agent]string{busy: "cancelled", done: "completed"})
	l.checkNewScan(done)
}

// D2. Cancel stops the work on the agent and the agent stays usable.
func TestCancelWhileAgentWorks(t *testing.T) {
	if oldServer {
		t.Skip("an old server does not act on a cancelled agent scan")
	}
	l, busy, done := twoAgents(t, 10*time.Minute)
	id := l.twoAgentScan(busy, done)
	l.cancelScan()
	state := l.waitScan(id, "end of the scan", cancelLimit, settled)
	l.expect(state, "cancelled", map[*agent]string{busy: "cancelled", done: "completed"})
	if oldAgent {
		l.event("the old agent does not know how to cancel; its late result must change nothing")
	} else {
		if !eventually(cancelLimit, func() bool { return !busy.working() }) {
			l.fatalf("the agent still works %s after the cancellation", cancelLimit)
		}
		// The template has more steps; none of them may start.
		time.Sleep(2 * time.Second)
		if busy.working() {
			l.fatalf("the agent went on with the next step")
		}
		l.event("the agent stopped its work")
	}
	busy.release()
	time.Sleep(3 * time.Second)
	if state, _, _ := l.scan(); state.Status != "cancelled" || state.hasFinding(busy.id) {
		l.errorf("a late result changed the cancelled scan: %s", state)
	}
	l.mustRunCommand(busy)
	l.checkNewScan(busy, done)
}

// E. The server no longer knows the agent's token.
func TestRejectedToken(t *testing.T) {
	l := newLab(t)
	l.startServer()
	port := freePort(t)
	between := startRelay(l, l.ca, port, l.serverPort)
	a := l.newAgent(busyID)
	a.address = fmt.Sprintf("127.0.0.1:%d", port)
	a.start()
	a.waitConnected(30 * time.Second)
	// The server lists the agent before the agent has saved the token.
	eventually(5*time.Second, func() bool { return a.token() != "" })
	token := a.token()
	if token == "" {
		l.fatalf("the agent did not save a token")
	}
	if first := between.seen(); len(first) != 1 || first[0].token || !first[0].credential {
		l.fatalf("first enrollment: %+v", first)
	}

	between.stop()
	l.stopServer(syscall.SIGTERM)
	l.kvDo(l.kv.B().Del().Key("agent_token:" + a.id).Build())
	l.event("token of agent %s deleted on the server", a.id)
	if oldAgent {
		if !a.waitExit(10 * time.Second) {
			l.fatalf("the old agent neither reconnected nor ended")
		}
		l.event("old agent ended with the server, as expected; starting it again")
	}
	l.startServer()
	between = startRelay(l, l.ca, port, l.serverPort)
	if oldAgent {
		a.start()
	}
	offset := len(a.log())

	if !eventually(reconnectLimit, func() bool { return len(between.seen()) > 0 || !a.running() }) || len(between.seen()) == 0 {
		l.fatalf("the agent never tried again (still running: %v)", a.running())
	}
	l.event("first attempt with the deleted token")
	time.Sleep(rejectedWindow)
	attempts := between.seen()
	l.event("%d attempts and %d TCP connections in %s", len(attempts), between.accepted.Load(), rejectedWindow)
	if len(attempts) != 1 {
		l.errorf("%d attempts in %s, want 1", len(attempts), rejectedWindow)
	}
	for _, attempt := range attempts {
		if attempt.credential {
			l.errorf("the agent sent its enrollment credential although nobody asked it to enroll again")
		}
		if !attempt.token {
			l.errorf("the agent connected without its token")
		}
	}
	if between.accepted.Load() > 2 {
		l.errorf("%d TCP connections, the agent loops", between.accepted.Load())
	}
	for _, p := range l.procs {
		if log := p.log(); strings.Contains(log, token) || strings.Contains(log, enrollmentCredential) {
			l.errorf("%s logs a secret", p.name)
		}
	}
	if !oldAgent {
		if !a.running() {
			l.fatalf("the agent ended by itself")
		}
		messages := a.logged(offset, `(?i)"level":"(warn|error)".*token`)
		l.event("%d messages about the token", len(messages))
		for _, message := range messages {
			l.event("agent: %s", message)
		}
		if len(messages) != 1 {
			l.errorf("%d messages about the rejected token, want 1", len(messages))
		}
	}

	// The operator allows a new enrollment by removing the token file.
	if err := os.Remove(a.path("token")); err != nil {
		l.fatalf("remove the token file: %v", err)
	}
	l.event("token file removed")
	if oldAgent {
		if !a.waitExit(10 * time.Second) {
			l.fatalf("the old agent hangs after a rejected token")
		}
		a.start()
	}
	a.waitConnected(rejectedRetryLimit)
	if !eventually(5*time.Second, func() bool { renewed := a.token(); return renewed != "" && renewed != token }) {
		l.errorf("the agent did not save a new token")
	}
	l.mustRunCommand(a)
}

// F. The certificate of the server is not trusted.
func TestUntrustedCertificate(t *testing.T) {
	l := newLab(t)
	a := l.newAgent(busyID)
	a.write("token", "fault-test-secret-token\n")

	// First the same endpoint with a good certificate: it must see the token,
	// otherwise the check below would prove nothing.
	trusted := startRelay(l, l.ca, l.serverPort, 0)
	a.start()
	if !eventually(20*time.Second, func() bool { seen := trusted.seen(); return len(seen) > 0 && seen[0].token }) {
		l.fatalf("the control endpoint did not receive a token")
	}
	l.event("control: a trusted endpoint receives the token")
	a.kill()
	trusted.stop()

	untrusted := startRelay(l, newAuthority(t, l.dir, "other"), l.serverPort, 0)
	a.start()
	time.Sleep(untrustedWindow)
	l.event("%d TCP connections, %d streams in %s", untrusted.accepted.Load(), len(untrusted.seen()), untrustedWindow)
	if untrusted.accepted.Load() == 0 {
		l.errorf("the agent never tried to connect")
	}
	if untrusted.accepted.Load() > 3 {
		l.errorf("%d connections in %s, the agent loops", untrusted.accepted.Load(), untrustedWindow)
	}
	if len(untrusted.seen()) != 0 {
		l.errorf("the agent opened a stream to a server it cannot trust")
	}
	if len(a.logged(0, `(?i)"level":"(warn|error|fatal)".*certificate`)) == 0 {
		l.errorf("the log does not mention the certificate")
	}
	if !oldAgent && !a.running() {
		l.errorf("the agent ended by itself instead of trying again slowly")
	}
}

// G. SIGTERM ends the agent quickly in every state.
func TestTerminate(t *testing.T) {
	terminate := func(l *lab, a *agent) {
		l.t.Helper()
		if !a.running() {
			l.fatalf("the agent had already ended by itself")
		}
		begin := time.Now()
		a.signal(syscall.SIGTERM)
		if !a.waitExit(termLimit) {
			l.fatalf("the agent still runs %s after SIGTERM", termLimit)
		}
		l.event("agent ended %.1f s after SIGTERM", time.Since(begin).Seconds())
	}
	t.Run("Connected", func(t *testing.T) {
		l, a := oneAgent(t)
		terminate(l, a)
		if !eventually(10*time.Second, func() bool { return !a.connected() }) {
			l.errorf("the server still lists the agent")
		}
	})
	t.Run("WaitingToReconnect", func(t *testing.T) {
		if oldAgent {
			t.Skip("an old agent does not wait for the server")
		}
		l, a := oneAgent(t)
		l.stopServer(syscall.SIGTERM)
		time.Sleep(10 * time.Second) // several attempts have failed, the delay has grown
		terminate(l, a)
	})
	t.Run("DuringScan", func(t *testing.T) {
		l, a := oneAgent(t)
		l.startScan(a)
		if !eventually(20*time.Second, a.working) {
			l.fatalf("the scan did not start")
		}
		terminate(l, a)
		if a.working() {
			l.event("note: the command started by the scan outlived the agent")
		}
	})
}
