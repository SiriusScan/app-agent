package server

import (
	"context"
	"net"
	"sync"

	"google.golang.org/grpc/peer"
)

// firstMessageQueue holds the connections whose first message is being read. When
// it is full, a new connection takes the place of the oldest one from the address
// that holds most places. Senders that open connections and stay silent therefore
// push out their own and cannot keep agents away.
type firstMessageQueue struct {
	mu      sync.Mutex
	waiting []*firstMessage // oldest first
}

type firstMessage struct {
	address string
	evicted chan struct{} // closed when the place went to another connection
}

func (q *firstMessageQueue) enter(address string) *firstMessage {
	q.mu.Lock()
	defer q.mu.Unlock()
	entry := &firstMessage{address: address, evicted: make(chan struct{})}
	q.waiting = append(q.waiting, entry)
	if len(q.waiting) <= maxFirstMessages {
		return entry
	}
	held := make(map[string]int)
	for _, w := range q.waiting {
		held[w.address]++
	}
	victim := 0
	for i, w := range q.waiting {
		if held[w.address] > held[q.waiting[victim].address] {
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

// peerAddress returns the sender's address without the port.
func peerAddress(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return ""
	}
	if host, _, err := net.SplitHostPort(p.Addr.String()); err == nil {
		return host
	}
	return p.Addr.String()
}
