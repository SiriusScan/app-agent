package agent

import (
	"context"
	"maps"
	"os"
	"testing"

	"go.uber.org/zap"

	pb "github.com/SiriusScan/app-agent/proto/hello"
)

func TestServerTemplateChecksums(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root uses the system folder")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ProgramData", t.TempDir())
	manager, err := NewAgentSyncManager(zap.NewNop(), "server", "agent")
	if err != nil {
		t.Fatal(err)
	}
	send := func(update *pb.TemplateUpdate) {
		t.Helper()
		if err := manager.HandleTemplateUpdate(context.Background(), update); err != nil {
			t.Fatal(err)
		}
	}
	manifest := func(total int32, ids ...string) *pb.TemplateUpdate {
		templates := make(map[string]*pb.TemplateMetadata)
		for _, id := range ids {
			templates[id] = &pb.TemplateMetadata{Id: id, Checksum: "sum of " + id}
		}
		return &pb.TemplateUpdate{Manifest: &pb.TemplateManifest{
			Templates: templates, Statistics: &pb.TemplateStatistics{TotalTemplates: total},
		}}
	}
	expect := func(when string, ids ...string) {
		t.Helper()
		want := make(map[string]string)
		for _, id := range ids {
			want[id] = "sum of " + id
		}
		if got := ServerTemplateChecksums(); !maps.Equal(got, want) {
			t.Errorf("%s: %v, want %v", when, got, want)
		}
	}

	expect("no manifest yet")
	send(&pb.TemplateUpdate{TemplateId: "A", Content: "id: A"})
	expect("only a template arrived")
	send(manifest(2, "B", "A"))
	expect("complete list", "A", "B")
	send(&pb.TemplateUpdate{TemplateId: "A", Content: "id: A"})
	expect("a template after the list", "A", "B")
	send(manifest(3, "A", "B"))
	expect("list shorter than its total")
	send(manifest(0))
	expect("empty list")
}
