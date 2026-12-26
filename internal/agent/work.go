package agent

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	pb "github.com/SiriusScan/app-agent/proto/hello"
)

const (
	maxQueuedCommands = 100
	maxHeldResults    = 100
	maxHeldBytes      = 64 << 20
	maxResultSends    = 3
	maxResultAge      = 15 * time.Minute
	// Results above this size are suspects when the server reports that a
	// message was too large. Older servers accept 4 MB.
	largeResultBytes = 1 << 20

	// welcomeCommandID marks the status command that opens every session.
	welcomeCommandID = "welcome-status"
)

type job struct {
	id        string
	command   string
	scanID    string
	cancel    context.CancelFunc
	cancelled bool
}

type heldResult struct {
	msg      *pb.CommandResult
	scanID   string
	size     int
	finished time.Time
	sends    int
	session  int // session that last sent it; 0 = none
}

// workList holds the commands and results of this process. It outlives
// sessions: commands keep running while the server is away, and results wait
// here until the server acknowledges them.
type workList struct {
	logger *zap.Logger
	now    func() time.Time

	jobReady    chan struct{}
	resultReady chan struct{}

	mu      sync.Mutex
	queue   []*job
	running *job
	results []*heldResult
	session int
}

func newWorkList(logger *zap.Logger) *workList {
	return &workList{
		logger:      logger,
		now:         time.Now,
		jobReady:    make(chan struct{}, 1),
		resultReady: make(chan struct{}, 1),
	}
}

// scanIDOf returns the coordinated scan a command belongs to, or "".
func scanIDOf(command string) string {
	for _, part := range strings.Fields(command) {
		if id, ok := strings.CutPrefix(part, "--scan-id="); ok {
			return id
		}
	}
	return ""
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// enqueue adds a command for the worker. It never blocks.
func (w *workList) enqueue(id, command string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if id == welcomeCommandID {
		// Every session asks again; an older answer is of no use to anyone.
		w.queue = remove(w.queue, func(j *job) bool { return j.id == id })
		w.results = remove(w.results, func(r *heldResult) bool { return r.msg.CommandId == id })
	}
	j := &job{id: id, command: command, scanID: scanIDOf(command)}
	if len(w.queue) >= maxQueuedCommands {
		w.logger.Warn("Too many commands are waiting; refusing a command", zap.String("command_id", id))
		w.holdLocked(j, &pb.CommandResult{Error: "The agent is busy: too many commands are waiting. Try again later.", ExitCode: 1})
		return
	}
	w.queue = append(w.queue, j)
	signal(w.jobReady)
}

// next waits for a command and marks it as running. It returns nil when ctx ends.
func (w *workList) next(ctx context.Context) (*job, context.Context) {
	for {
		if ctx.Err() != nil {
			return nil, nil
		}
		w.mu.Lock()
		if len(w.queue) > 0 {
			j := w.queue[0]
			w.queue = w.queue[1:]
			jobCtx := ctx
			if j.scanID != "" {
				// Cancelled only by cancelScan or shutdown: a finished scan
				// still submits results in the background with this context.
				jobCtx, j.cancel = context.WithCancel(ctx)
			}
			w.running = j
			w.mu.Unlock()
			return j, jobCtx
		}
		w.mu.Unlock()
		select {
		case <-w.jobReady:
		case <-ctx.Done():
		}
	}
}

// finish records the result of the running command, unless it was cancelled.
func (w *workList) finish(j *job, result *pb.CommandResult) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running = nil
	if !j.cancelled {
		w.holdLocked(j, result)
	}
}

func (w *workList) holdLocked(j *job, result *pb.CommandResult) {
	result.Command, result.CommandId = j.command, j.id
	// Invalid UTF-8 cannot be encoded and would end the stream.
	result.Output = strings.ToValidUTF8(result.Output, "\uFFFD")
	result.Error = strings.ToValidUTF8(result.Error, "\uFFFD")
	w.results = append(w.results, &heldResult{msg: result, scanID: j.scanID, size: proto.Size(result), finished: w.now()})

	total := 0
	for _, r := range w.results {
		total += r.size
	}
	for len(w.results) > 1 && (len(w.results) > maxHeldResults || total > maxHeldBytes) {
		w.logDropped(w.results[0], "too many results are waiting for the server")
		total -= w.results[0].size
		w.results = w.results[1:]
	}
	signal(w.resultReady)
}

// cancelScan stops and forgets a scan. No result is sent for it.
func (w *workList) cancelScan(scanID string) bool {
	if scanID == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	before := len(w.queue) + len(w.results)
	w.queue = remove(w.queue, func(j *job) bool { return j.scanID == scanID })
	w.results = remove(w.results, func(r *heldResult) bool { return r.scanID == scanID })
	found := len(w.queue)+len(w.results) < before
	if w.running != nil && w.running.scanID == scanID {
		w.running.cancelled = true
		w.running.cancel()
		found = true
	}
	return found
}

// activeScans lists scans that are running, queued or not yet acknowledged.
func (w *workList) activeScans() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	seen := map[string]bool{}
	if w.running != nil && !w.running.cancelled {
		seen[w.running.scanID] = true
	}
	for _, j := range w.queue {
		seen[j.scanID] = true
	}
	for _, r := range w.results {
		seen[r.scanID] = true
	}
	delete(seen, "")
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// beginSession makes every held result due for sending again.
func (w *workList) beginSession() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.session++
	w.results = remove(w.results, func(r *heldResult) bool {
		if r.sends < maxResultSends {
			return false
		}
		w.logDropped(r, "the server did not confirm it after 3 attempts")
		return true
	})
	w.dropExpiredLocked()
}

// dropExpired forgets results the server has not confirmed for too long.
func (w *workList) dropExpired() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dropExpiredLocked()
}

func (w *workList) dropExpiredLocked() {
	w.results = remove(w.results, func(r *heldResult) bool {
		if w.now().Sub(r.finished) < maxResultAge {
			return false
		}
		w.logDropped(r, "the server did not confirm it within 15 minutes")
		return true
	})
}

// nextResult returns the oldest result not yet sent in this session, or nil.
func (w *workList) nextResult() *pb.CommandResult {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, r := range w.results {
		if r.session != w.session {
			r.session = w.session
			r.sends++
			return r.msg
		}
	}
	return nil
}

// acknowledge forgets a result. Older servers send the command text as the ID.
func (w *workList) acknowledge(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	match := func(key func(*pb.CommandResult) string) bool {
		for i, r := range w.results {
			if r.sends > 0 && key(r.msg) == id {
				w.results = append(w.results[:i:i], w.results[i+1:]...)
				return true
			}
		}
		return false
	}
	if !match((*pb.CommandResult).GetCommandId) {
		match((*pb.CommandResult).GetCommand)
	}
}

// replaceTooLarge swaps the largest unconfirmed result of this session for a
// small failed one, so that it cannot end every following session as well. If
// any message was over the server's limit, the largest one was.
func (w *workList) replaceTooLarge() {
	w.mu.Lock()
	defer w.mu.Unlock()
	var largest *heldResult
	for _, r := range w.results {
		if r.session == w.session && r.size > largeResultBytes && (largest == nil || r.size > largest.size) {
			largest = r
		}
	}
	if largest == nil {
		return
	}
	w.logger.Error("The server refused a command result because it is too large; reporting the command as failed",
		zap.String("command_id", largest.msg.CommandId), zap.Int("size_bytes", largest.size))
	largest.msg = &pb.CommandResult{
		Command:       largest.msg.Command,
		CommandId:     largest.msg.CommandId,
		ExitCode:      1,
		ExecutionTime: largest.msg.ExecutionTime,
		Error:         "The command finished, but its result was too large for the server to accept.",
	}
	largest.size = proto.Size(largest.msg)
	largest.sends = 0
}

func (w *workList) logDropped(r *heldResult, reason string) {
	w.logger.Warn("Dropping a command result: "+reason,
		zap.String("command_id", r.msg.CommandId), zap.String("scan_id", r.scanID), zap.Int("sends", r.sends))
}

// remove returns items without those that drop selects, in a new slice.
func remove[T any](items []T, drop func(T) bool) []T {
	var kept []T
	for _, item := range items {
		if !drop(item) {
			kept = append(kept, item)
		}
	}
	return kept
}
