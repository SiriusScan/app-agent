package server

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"go.uber.org/zap"
)

func closedLoopbackAMQPURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to allocate closed loopback port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("failed to close loopback listener: %v", err)
	}
	return fmt.Sprintf("amqp://guest:guest@%s/", addr)
}

func waitDone(t *testing.T, done <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not stop cleanly after context cancellation", label)
	}
}

func TestQueueConsumersReconnectWithoutPanicAndStopCleanly(t *testing.T) {
	t.Setenv("RABBITMQ_URL", closedLoopbackAMQPURL(t))

	t.Run("agent_commands", func(t *testing.T) {
		srv := &Server{logger: zap.NewNop()}
		srv.StartQueueProcessor(context.Background())

		// Give ListenWithRetry time to hit dial error and enter backoff without panicking.
		time.Sleep(50 * time.Millisecond)

		srv.Stop()
		srv.queueMutex.Lock()
		done := srv.queueDone
		srv.queueMutex.Unlock()
		waitDone(t, done, "agent_commands consumer")
	})

	t.Run("template_sync_jobs", func(t *testing.T) {
		tsp := NewTemplateSyncQueueProcessor(nil, zap.NewNop())
		if err := tsp.StartListening(); err != nil {
			t.Fatalf("StartListening returned error: %v", err)
		}

		time.Sleep(50 * time.Millisecond)

		tsp.Stop()
		waitDone(t, tsp.done, "agent.template.sync.jobs consumer")
	})

	t.Run("engine_commands", func(t *testing.T) {
		ecp := NewEngineCommandQueueProcessor(nil, zap.NewNop())
		if err := ecp.StartListening(); err != nil {
			t.Fatalf("StartListening returned error: %v", err)
		}

		time.Sleep(50 * time.Millisecond)

		ecp.Stop()
		waitDone(t, ecp.done, "engine.commands consumer")
	})
}
