package agent

import (
	"context"
	"slices"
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
	maxResultAge      = 15 * time.Minute
	// The server saves at most 32 results per connection at the same time and
	// reads nothing more until there is room, so only a few may await
	// acknowledgment. Otherwise heartbeats would wait as well.
	maxUnacknowledged = 8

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
		// The answer to the welcome command must not push out a real result.
		oldest := max(0, slices.IndexFunc(w.results, func(r *heldResult) bool { return r.msg.CommandId == welcomeCommandID }))
		w.logDropped(w.results[oldest], "too many results are waiting for the server")
		total -= w.results[oldest].size
		w.results = slices.Delete(w.results, oldest, oldest+1)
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
	signal(w.resultReady) // the scan's results may have filled the window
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

// nextResult returns the oldest result not yet sent in this session. It returns
// nil if there is none or if too many sent ones are not acknowledged yet.
func (w *workList) nextResult() *pb.CommandResult {
	w.mu.Lock()
	defer w.mu.Unlock()
	var next *heldResult
	unacknowledged := 0
	for _, r := range w.results {
		if r.session == w.session {
			unacknowledged++
		} else if next == nil {
			next = r
		}
	}
	if next == nil || unacknowledged >= maxUnacknowledged {
		return nil
	}
	next.session = w.session
	next.sends++
	return next.msg
}

// acknowledge forgets a result and makes room to send another one. Older
// servers send the command text as the ID.
func (w *workList) acknowledge(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	match := func(key func(*pb.CommandResult) string) bool {
		for i, r := range w.results {
			if r.session == w.session && key(r.msg) == id {
				w.results = append(w.results[:i:i], w.results[i+1:]...)
				signal(w.resultReady)
				return true
			}
		}
		return false
	}
	if !match((*pb.CommandResult).GetCommandId) {
		match((*pb.CommandResult).GetCommand)
	}
}

// replaceTooLarge swaps the result the server refused for a small failed one, so
// that it cannot end every following session as well. refused selects it.
func (w *workList) replaceTooLarge(refused func(*pb.CommandResult) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, r := range w.results {
		if r.session != w.session || !refused(r.msg) {
			continue
		}
		w.logger.Error("The server refused a command result because it is too large; reporting the command as failed",
			zap.String("command_id", r.msg.CommandId), zap.Int("size_bytes", r.size))
		r.msg = &pb.CommandResult{
			Command:       r.msg.Command,
			CommandId:     r.msg.CommandId,
			ExitCode:      1,
			ExecutionTime: r.msg.ExecutionTime,
			Error:         "The command finished, but its result was too large for the server to accept.",
		}
		r.size = proto.Size(r.msg)
		return
	}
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
