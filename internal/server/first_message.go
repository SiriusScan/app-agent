package server

import (
	"context"
	"net"
	"sync"

	"google.golang.org/grpc/peer"
)

// firstMessageQueue holds the streams whose first message is being read. When it is
// full, a new stream takes the place of the oldest one from the TCP connection that
// holds most places, or else from the address that does. A sender that opens streams
// and stays silent therefore pushes out its own first. This does not stop a flood
// from the agents' own address, or from many addresses.
type firstMessageQueue struct {
	mu      sync.Mutex
	waiting []*firstMessage // oldest first
}

type firstMessage struct {
	connection, address string
	evicted             chan struct{} // closed when the place went to another connection
}

func (q *firstMessageQueue) enter(connection string) *firstMessage {
	q.mu.Lock()
	defer q.mu.Unlock()
	entry := &firstMessage{connection: connection, address: withoutPort(connection), evicted: make(chan struct{})}
	q.waiting = append(q.waiting, entry)
	if len(q.waiting) <= maxFirstMessages {
		return entry
	}
	held, streams := make(map[string]int), make(map[string]int)
	for _, w := range q.waiting {
		held[w.address]++
		streams[w.connection]++
	}
	victim := 0
	for i, w := range q.waiting {
		v := q.waiting[victim]
		if more := streams[w.connection] - streams[v.connection]; more > 0 ||
			more == 0 && held[w.address] > held[v.address] {
			victim = i
		}
	}
	close(q.waiting[victim].evicted)
	q.waiting = append(q.waiting[:victim], q.waiting[victim+1:]...)
	return entry
}

func (q *firstMessageQueue) leave(entry *firstMessage) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, w := range q.waiting {
		if w == entry {
			q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
			return
		}
	}
}

func (q *firstMessageQueue) size() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.waiting)
}

// peerAddress names the TCP connection of a stream by its remote address.
func peerAddress(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return ""
	}
	return p.Addr.String()
}

func withoutPort(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return address
}
