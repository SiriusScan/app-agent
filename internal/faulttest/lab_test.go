//go:build faults

// Package faulttest runs the real server and agent binaries against a real
// RabbitMQ and Valkey and breaks things. Start it with testing/run-fault-tests.sh.
// It uses only interfaces that every version has, so it can test any checkout.
package faulttest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/streadway/amqp"
	valkey "github.com/valkey-io/valkey-go"
)

// Limits and lengths, each settable through the environment.
var (
	// How long the server stays away in the reconnect test, and how often.
	downtime = duration("FAULT_DOWNTIME", 5*time.Second)
	rounds   = number("FAULT_ROUNDS", 5)
	// The backoff is capped at 60 s; the rest is for connecting and registering.
	reconnectLimit = duration("FAULT_RECONNECT_LIMIT", 75*time.Second)
	// Handed to the server as AGENT_SCAN_DISCONNECT_GRACE.
	disconnectGrace = duration("FAULT_DISCONNECT_GRACE", 10*time.Second)
	// The supervisor looks every 5 s. This is what a scenario may take beyond the grace.
	supervisorSlack = duration("FAULT_SUPERVISOR_SLACK", 20*time.Second)
	cancelLimit     = duration("FAULT_CANCEL_LIMIT", 15*time.Second)
	brokerDowntime  = duration("FAULT_BROKER_DOWNTIME", 5*time.Second)
	// Longer than the 10 s the server spends on one attempt to store a result.
	valkeyDowntime = duration("FAULT_VALKEY_DOWNTIME", 15*time.Second)
	// How long to count connection attempts.
	rejectedWindow  = duration("FAULT_REJECTED_WINDOW", 60*time.Second)
	untrustedWindow = duration("FAULT_UNTRUSTED_WINDOW", 60*time.Second)
	// A rejected agent tries again after 5 minutes with jitter.
	rejectedRetryLimit = duration("FAULT_REJECTED_RETRY_LIMIT", 8*time.Minute)
	termLimit          = duration("FAULT_TERM_LIMIT", 5*time.Second)

	oldAgent  = os.Getenv("FAULT_OLD_AGENT") != ""
	oldServer = os.Getenv("FAULT_OLD_SERVER") != ""
)

const enrollmentCredential = "fault-test-enrollment-credential"

func duration(name string, fallback time.Duration) time.Duration {
	if raw := os.Getenv(name); raw != "" {
		value, err := time.ParseDuration(raw)
		if err != nil {
			panic(name + ": " + err.Error())
		}
		return value
	}
	return fallback
}

func number(name string, fallback int) int {
	if raw := os.Getenv(name); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			panic(name + ": " + err.Error())
		}
		return value
	}
	return fallback
}

func TestMain(m *testing.M) {
	for _, name := range []string{"FAULT_SERVER_BIN", "FAULT_AGENT_BIN", "FAULT_RABBITMQ_URL", "FAULT_VALKEY_ADDR",
		"FAULT_RABBITMQ_CONTAINER", "FAULT_VALKEY_CONTAINER"} {
		if os.Getenv(name) == "" {
			fmt.Fprintf(os.Stderr, "%s is not set; start the suite with testing/run-fault-tests.sh\n", name)
			os.Exit(2)
		}
	}
	if err := waitBroker(90 * time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "RabbitMQ did not start:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// lab is one scenario: a clean store, a clean broker, its own certificates and processes.
type lab struct {
	t       *testing.T
	dir     string
	started time.Time
	kv      valkey.Client

	serverPort int
	ca         *authority
	grace      time.Duration
	server     *process
	servers    int
	agents     []*agent
	procs      []*process
}

func newLab(t *testing.T) *lab {
	t.Helper()
	dir, err := os.MkdirTemp(os.Getenv("FAULT_WORK"), "lab")
	if err != nil {
		t.Fatal(err)
	}
	l := &lab{t: t, dir: dir, started: time.Now(), serverPort: freePort(t), grace: disconnectGrace}
	t.Cleanup(l.close)

	l.kv, err = valkey.NewClient(valkey.ClientOption{InitAddress: []string{os.Getenv("FAULT_VALKEY_ADDR")}, DisableCache: true})
	if err != nil {
		t.Fatalf("connect to Valkey: %v", err)
	}
	l.kvDo(l.kv.B().Flushall().Build())
	// An empty repository list keeps the server from cloning templates from the internet.
	l.set("sirius:agent-templates:repositories",
		`{"repositories":[],"version":"1.0","updated_at":"2026-01-01T00:00:00Z"}`)
	l.dropQueues()

	l.ca = newAuthority(t, dir, "trusted")
	return l
}

func (l *lab) close() {
	for _, p := range l.procs {
		p.kill()
	}
	for _, p := range l.procs {
		log := p.log()
		for _, bad := range []string{"WARNING: DATA RACE", "panic: ", "fatal error: "} {
			if strings.Contains(log, bad) {
				l.t.Errorf("%s: its log contains %q", p.name, bad)
			}
		}
	}
	if l.t.Failed() {
		for _, p := range l.procs {
			fmt.Printf("---- last lines of %s ----\n%s\n", p.name, tail(p.log(), 15))
		}
	}
	if target := os.Getenv("FAULT_ARTIFACTS"); target != "" {
		target = filepath.Join(target, strings.ReplaceAll(l.t.Name(), "/", "-"))
		_ = os.MkdirAll(target, 0o755)
		for _, p := range l.procs {
			_ = os.WriteFile(filepath.Join(target, p.name+".log"), []byte(p.log()), 0o644)
		}
	}
	if l.kv != nil {
		l.kv.Close()
	}
	_ = os.RemoveAll(l.dir)
}

// event writes one line of the timeline.
func (l *lab) event(format string, args ...any) {
	fmt.Printf("%-44s %7.1f s  %s\n", l.t.Name(), time.Since(l.started).Seconds(), fmt.Sprintf(format, args...))
}

func (l *lab) fatalf(format string, args ...any) {
	l.t.Helper()
	l.event("FAIL "+format, args...)
	l.t.Fatalf(format, args...)
}

func (l *lab) errorf(format string, args ...any) {
	l.t.Helper()
	l.event("FAIL "+format, args...)
	l.t.Errorf(format, args...)
}

// ---- processes ----

type process struct {
	name    string
	cmd     *exec.Cmd
	logPath string
	socket  string
	done    chan struct{}
}

func (l *lab) start(name, binary string, args []string, dir string, env ...string) *process {
	l.t.Helper()
	p := &process{name: name, logPath: filepath.Join(l.dir, name+".log"), socket: filepath.Join(l.dir, name+".sock"), done: make(chan struct{})}
	output, err := os.Create(p.logPath)
	if err != nil {
		l.t.Fatal(err)
	}
	defer output.Close()
	p.cmd = exec.Command(binary, args...)
	p.cmd.Dir = dir
	// Nothing is inherited from the person's own environment except the search path.
	p.cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "FAULT_PROBE_SOCKET=" + p.socket}, env...)
	p.cmd.Stdout, p.cmd.Stderr = output, output
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.cmd.Start(); err != nil {
		l.t.Fatalf("start %s: %v", name, err)
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.done)
	}()
	l.procs = append(l.procs, p)
	return p
}

func (p *process) pid() int { return p.cmd.Process.Pid }

func (p *process) running() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *process) signal(s syscall.Signal) { _ = p.cmd.Process.Signal(s) }

func (p *process) waitExit(limit time.Duration) bool {
	select {
	case <-p.done:
		return true
	case <-time.After(limit):
		return false
	}
}

// kill also ends commands that the process started.
func (p *process) kill() {
	_ = syscall.Kill(-p.pid(), syscall.SIGKILL)
	<-p.done
}

func (p *process) log() string {
	data, _ := os.ReadFile(p.logPath)
	return string(data)
}

// logged returns the log lines after offset that match the expression.
func (p *process) logged(offset int, expression string) []string {
	var found []string
	match := regexp.MustCompile(expression)
	for _, line := range strings.Split(p.log()[offset:], "\n") {
		if match.MatchString(line) {
			found = append(found, line)
		}
	}
	return found
}

// goroutines asks the probe that run-fault-tests.sh builds into the binaries. It
// returns -1 for a binary without the probe.
func (p *process) goroutines() (int, string) {
	conn, err := net.DialTimeout("unix", p.socket, time.Second)
	if err != nil {
		return -1, ""
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	data, _ := io.ReadAll(conn)
	head, stacks, _ := strings.Cut(string(data), "\n")
	count, err := strconv.Atoi(strings.TrimPrefix(head, "goroutines "))
	if err != nil {
		return -1, ""
	}
	return count, stacks
}

func (p *process) threads() int {
	if runtime.GOOS == "linux" {
		entries, _ := os.ReadDir(fmt.Sprintf("/proc/%d/task", p.pid()))
		return len(entries)
	}
	output, _ := exec.Command("ps", "-M", "-p", strconv.Itoa(p.pid())).Output()
	return bytes.Count(output, []byte("\n")) - 1
}

// connections counts all TCP sockets of the process and those established to the port.
func (p *process) connections(port int) (all, established int) {
	output, _ := exec.Command("lsof", "-nP", "-a", "-p", strconv.Itoa(p.pid()), "-iTCP").Output()
	for _, line := range strings.Split(string(output), "\n") {
		if strings.Contains(line, "TCP") {
			all++
		}
		if strings.Contains(line, fmt.Sprintf("->127.0.0.1:%d ", port)) && strings.Contains(line, "(ESTABLISHED)") {
			established++
		}
	}
	return all, established
}

// ---- server ----

// startServer starts the server on its fixed port and waits until it listens.
func (l *lab) startServer() {
	l.t.Helper()
	host, port, _ := net.SplitHostPort(os.Getenv("FAULT_VALKEY_ADDR"))
	dir := filepath.Join(l.dir, "server")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		l.t.Fatal(err)
	}
	cert, key := l.ca.issue(l.t)
	l.servers++
	l.server = l.start(fmt.Sprintf("server-%d", l.servers), os.Getenv("FAULT_SERVER_BIN"), nil, dir,
		fmt.Sprintf("SERVER_ADDRESS=127.0.0.1:%d", l.serverPort),
		"SERVER_ENROLLMENT_CREDENTIAL="+enrollmentCredential,
		"GRPC_TLS_CERT_FILE="+cert, "GRPC_TLS_KEY_FILE="+key,
		"VALKEY_HOST="+host, "VALKEY_PORT="+port,
		"RABBITMQ_URL="+os.Getenv("FAULT_RABBITMQ_URL"),
		"AGENT_TEMPLATE_AUTO_SYNC=false",
		"AGENT_SCAN_DISCONNECT_GRACE="+l.grace.String(),
	)
	if !eventually(30*time.Second, func() bool {
		return !l.server.running() || strings.Contains(l.server.log(), "Server listening")
	}) || !l.server.running() {
		l.fatalf("the server did not start")
	}
	l.event("server started, PID %d", l.server.pid())
}

func (l *lab) stopServer(s syscall.Signal) {
	l.t.Helper()
	l.server.signal(s)
	if !l.server.waitExit(30 * time.Second) {
		l.fatalf("the server did not stop within 30 s of %v", s)
	}
	// A killed server leaves the list behind for up to two minutes.
	l.kvDo(l.kv.B().Del().Key("connected_agents").Build())
	l.event("server stopped (%v)", s)
}

// ---- agent ----

type agent struct {
	*process
	lab     *lab
	id      string
	dir     string
	address string // server the agent connects to
	caFile  string
	starts  int
}

// The template runs this script. It works until the "release" file appears and then
// prints what the template looks for. Each of the four steps may take 30 s.
const workScript = `#!/bin/sh
dir=$1
[ "$2" = 1 ] && echo started >>"$dir/runs"
echo $$ >"$dir/pid"
i=0
while [ ! -f "$dir/release" ] && [ $i -lt 400 ]; do
  sleep 0.1
  i=$((i + 1))
done
[ -f "$dir/release" ] && echo "fault version 1.2.3"
`

const templateID = "FAULT-HOLD"

// newAgent prepares an agent with its own home, token file and templates.
func (l *lab) newAgent(id string) *agent {
	l.t.Helper()
	a := &agent{lab: l, id: id, dir: filepath.Join(l.dir, "agent-"+id), address: fmt.Sprintf("127.0.0.1:%d", l.serverPort), caFile: l.ca.file}
	custom := filepath.Join(a.dir, "templates", "custom")
	if err := os.MkdirAll(custom, 0o755); err != nil {
		l.t.Fatal(err)
	}
	template := "id: " + templateID + `
info:
  name: Fault test finding
  author: fault test
  severity: high
  description: Matches when the test lets it
  version: "1.0.0"
detection:
  logic: any
  steps:
`
	for step := 1; step <= 4; step++ {
		template += fmt.Sprintf("    - type: version_cmd\n      weight: 1.0\n      config:\n        command: [%q, %q, %q, \"%d\"]\n        regex: 'fault version (\\d+)'\n",
			"/bin/sh", a.path("work.sh"), a.dir, step)
	}
	a.write("work.sh", workScript)
	a.write("templates/custom/hold.yaml", template)
	// Stands in for PowerShell: commands arrive on standard input.
	a.write("pwsh", "#!/bin/sh\nexec /bin/sh -s\n")
	l.agents = append(l.agents, a)
	return a
}

func (a *agent) path(name string) string { return filepath.Join(a.dir, name) }

func (a *agent) write(name, content string) {
	if err := os.WriteFile(a.path(name), []byte(content), 0o755); err != nil {
		a.lab.t.Fatal(err)
	}
}

func (a *agent) start() {
	a.lab.t.Helper()
	a.starts++
	a.process = a.lab.start(fmt.Sprintf("agent-%s-%d", a.id, a.starts), os.Getenv("FAULT_AGENT_BIN"), []string{"server"}, a.dir,
		"SERVER_ADDRESS="+a.address,
		"GRPC_TLS_CA_FILE="+a.caFile,
		"AGENT_ID="+a.id, "HOST_ID="+a.id,
		"AGENT_TOKEN_FILE="+a.path("token"),
		"AGENT_ENROLLMENT_CREDENTIAL="+enrollmentCredential,
		"SIRIUS_TEMPLATE_DIR="+a.path("templates"),
		"POWERSHELL_PATH="+a.path("pwsh"),
		"API_BASE_URL=http://127.0.0.1:9",
	)
	a.lab.event("agent %s started, PID %d", a.id, a.pid())
}

func (a *agent) connected() bool { return slices.Contains(a.lab.connectedAgents(), a.id) }

func (a *agent) waitConnected(limit time.Duration) {
	a.lab.t.Helper()
	pid, begin := a.pid(), time.Now()
	ok := eventually(limit, func() bool { return !a.running() || a.connected() })
	if !a.running() {
		a.lab.fatalf("agent %s ended by itself instead of connecting", a.id)
	}
	if !ok {
		a.lab.fatalf("agent %s was not connected after %s", a.id, limit)
	}
	a.lab.event("agent %s is connected after %.1f s, PID %d", a.id, time.Since(begin).Seconds(), pid)
}

func (a *agent) token() string {
	data, _ := os.ReadFile(a.path("token"))
	return strings.TrimSpace(string(data))
}

func (a *agent) release() {
	a.lab.event("agent %s may finish its work", a.id)
	a.write("release", "")
}

func (a *agent) hold() { _ = os.Remove(a.path("release")) }

// working reports whether the command of the template is running.
func (a *agent) working() bool {
	data, err := os.ReadFile(a.path("pid"))
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	return err == nil && syscall.Kill(pid, 0) == nil
}

// runs counts how often the template was started.
func (a *agent) runs() int {
	data, _ := os.ReadFile(a.path("runs"))
	return bytes.Count(data, []byte("\n"))
}

// ---- Valkey ----

func (l *lab) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}

func (l *lab) kvDo(command valkey.Completed) {
	l.t.Helper()
	ctx, cancel := l.ctx()
	defer cancel()
	if err := l.kv.Do(ctx, command).Error(); err != nil {
		l.t.Fatalf("Valkey: %v", err)
	}
}

func (l *lab) set(key, value string) {
	l.t.Helper()
	l.kvDo(l.kv.B().Set().Key(key).Value(value).Build())
}

func (l *lab) get(key string) (string, bool) {
	l.t.Helper()
	ctx, cancel := l.ctx()
	defer cancel()
	value, err := l.kv.Do(ctx, l.kv.B().Get().Key(key).Build()).ToString()
	if valkey.IsValkeyNil(err) {
		return "", false
	}
	if err != nil {
		l.t.Fatalf("Valkey GET %s: %v", key, err)
	}
	return value, true
}

func (l *lab) connectedAgents() []string {
	l.t.Helper()
	raw, _ := l.get("connected_agents")
	var ids []string
	_ = json.Unmarshal([]byte(raw), &ids)
	return ids
}

// ---- RabbitMQ ----

func waitBroker(limit time.Duration) error {
	var last error
	eventually(limit, func() bool {
		var conn *amqp.Connection
		if conn, last = amqp.Dial(os.Getenv("FAULT_RABBITMQ_URL")); last == nil {
			_ = conn.Close()
		}
		return last == nil
	})
	return last
}

func (l *lab) channel() (*amqp.Channel, func()) {
	l.t.Helper()
	conn, err := amqp.Dial(os.Getenv("FAULT_RABBITMQ_URL"))
	if err != nil {
		l.t.Fatalf("connect to RabbitMQ: %v", err)
	}
	channel, err := conn.Channel()
	if err != nil {
		l.t.Fatalf("open RabbitMQ channel: %v", err)
	}
	return channel, func() { _ = conn.Close() }
}

func (l *lab) dropQueues() {
	l.t.Helper()
	channel, done := l.channel()
	defer done()
	for _, name := range []string{"agent_commands", "agent_response", "agent.template.sync.jobs", "engine.commands", "scan_control"} {
		if _, err := channel.QueueDelete(name, false, false, false); err != nil {
			l.t.Fatalf("delete queue %s: %v", name, err)
		}
	}
}

type reply struct {
	Success   bool   `json:"success"`
	Error     string `json:"error"`
	CommandID string `json:"commandId"`
}

// request sends a command to an agent the way the UI does, through a private reply queue.
// It returns the reply and the key under which the final output will be stored.
func (l *lab) request(agentID, command string) (reply, string, error) {
	l.t.Helper()
	channel, done := l.channel()
	defer done()
	id := randomID()
	queue := "agent_response.rpc." + id
	if _, err := channel.QueueDeclare(queue, false, true, true, false, nil); err != nil {
		return reply{}, "", err
	}
	replies, err := channel.Consume(queue, "", true, true, false, false, nil)
	if err != nil {
		return reply{}, "", err
	}
	if _, err := channel.QueueDeclare("agent_commands", false, false, false, false, nil); err != nil {
		return reply{}, "", err
	}
	timestamp := time.Now().UTC().Format(time.RFC3339Nano)
	body, _ := json.Marshal(map[string]any{
		"command": command, "userId": "fault-test", "timestamp": timestamp,
		"target":        map[string]string{"type": "agent", "id": agentID},
		"responseQueue": queue, "correlationId": id,
	})
	if err := channel.Publish("", "agent_commands", false, false, amqp.Publishing{ContentType: "application/json", Expiration: "20000", Body: body}); err != nil {
		return reply{}, "", err
	}
	select {
	case message, open := <-replies:
		if !open {
			return reply{}, "", fmt.Errorf("the broker closed the reply queue")
		}
		var envelope struct {
			CorrelationID string `json:"correlationId"`
			Response      reply  `json:"response"`
		}
		if err := json.Unmarshal(message.Body, &envelope); err != nil {
			return reply{}, "", err
		}
		if envelope.CorrelationID != id {
			return reply{}, "", fmt.Errorf("reply for another request")
		}
		commandID := envelope.Response.CommandID
		if commandID == "" {
			commandID = agentID + ":" + timestamp
		}
		return envelope.Response, "cmd:response:" + agentID + ":" + commandID, nil
	case <-time.After(35 * time.Second):
		return reply{}, "", fmt.Errorf("no reply within 35 s")
	}
}

// runCommand sends a shell command and waits for its output.
func (l *lab) runCommand(a *agent) error {
	l.t.Helper()
	nonce := randomID()
	// The shell computes 42, so the stored command text alone cannot satisfy the check.
	answer, key, err := l.request(a.id, "echo answer-$((40 + 2))-"+nonce)
	if err != nil {
		return err
	}
	if !answer.Success {
		return fmt.Errorf("refused: %s", answer.Error)
	}
	if !eventually(20*time.Second, func() bool {
		stored, _ := l.get(key)
		return strings.Contains(stored, "answer-42-"+nonce)
	}) {
		return fmt.Errorf("the command was accepted but its output never arrived")
	}
	return nil
}

func (l *lab) mustRunCommand(a *agent) {
	l.t.Helper()
	if err := l.runCommand(a); err != nil {
		l.fatalf("command on agent %s: %v", a.id, err)
	}
	l.event("agent %s ran a command and returned its output", a.id)
}

// ---- containers ----

func (l *lab) docker(args ...string) {
	l.t.Helper()
	if output, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		l.t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, output)
	}
}

// ---- certificates ----

type authority struct {
	dir, file string
	cert      *x509.Certificate
	key       *ecdsa.PrivateKey
	issued    int
}

func newAuthority(t *testing.T, dir, name string) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fault test " + name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	a := &authority{dir: dir, file: filepath.Join(dir, name+"-ca.pem"), cert: cert, key: key}
	writePEM(t, a.file, "CERTIFICATE", der)
	return a
}

// issue makes a server certificate for 127.0.0.1.
func (a *authority) issue(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a.issued++
	template := &x509.Certificate{
		SerialNumber: big.NewInt(int64(a.issued + 1)), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSuffix(a.file, "-ca.pem") + fmt.Sprintf("-%d", a.issued)
	writePEM(t, base+".pem", "CERTIFICATE", der)
	writePEM(t, base+".key", "EC PRIVATE KEY", keyDER)
	return base + ".pem", base + ".key"
}

func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ---- small helpers ----

func eventually(limit time.Duration, check func() bool) bool {
	deadline := time.Now().Add(limit)
	for {
		if check() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

var (
	portMu    sync.Mutex
	usedPorts = map[int]bool{}
)

func freePort(t *testing.T) int {
	t.Helper()
	portMu.Lock()
	defer portMu.Unlock()
	for {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		if !usedPorts[port] {
			usedPorts[port] = true
			return port
		}
	}
}

func randomID() string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

func tail(text string, lines int) string {
	all := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	for i, line := range all {
		if len(line) > 400 {
			all[i] = line[:400] + "..."
		}
	}
	return strings.Join(all, "\n")
}
