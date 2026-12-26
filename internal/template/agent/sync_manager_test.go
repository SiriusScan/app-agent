package agent

import (
	"context"
	"sync"
	"testing"

	pb "github.com/SiriusScan/app-agent/proto/hello"
	"go.uber.org/zap"
)

// A sync command can run while a session begins or ends.
func TestSyncWhileSessionsChange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	manager, err := NewAgentSyncManager(zap.NewNop(), "server", "agent")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 50 {
			_ = manager.SyncFromServer(context.Background())
		}
	}()
	for range 50 {
		manager.SetStreamSendFunc(func(*pb.AgentMessage) error { return nil })
		manager.SetStreamSendFunc(nil)
	}
	wg.Wait()
	if err := manager.SyncFromServer(context.Background()); err == nil {
		t.Fatal("sync without a connection must fail")
	}
}
