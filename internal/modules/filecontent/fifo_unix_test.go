//go:build unix

package filecontent

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/SiriusScan/app-agent/internal/modules"
)

func TestFileContentFIFODoesNotBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}

	done := make(chan *modules.Result, 1)
	go func() {
		result, _ := (&FileContentModule{}).Execute(context.Background(), modules.StepConfig{
			"path": path, "regex": unsafeLogin, "clean_regex": safeLogin,
		})
		done <- result
	}()
	select {
	case result := <-done:
		if result == nil || result.Clean || result.Error == "" {
			t.Errorf("want an error, got %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reading a FIFO blocked")
	}
}
