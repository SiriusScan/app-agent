package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/SiriusScan/app-agent/internal/config"
	"github.com/SiriusScan/app-agent/internal/template/repository"
	"github.com/SiriusScan/app-agent/internal/template/types"
	templatevalkey "github.com/SiriusScan/app-agent/internal/template/valkey"
	pb "github.com/SiriusScan/app-agent/proto/hello"
)

type fakeRepoManifestStore struct {
	mu       sync.Mutex
	manifest string
	exists   bool
	catalog  *fakeServerTemplateCatalog
}

func newFakeRepoManifestStore(repos []Repository, catalog *fakeServerTemplateCatalog) *fakeRepoManifestStore {
	data, err := json.Marshal(RepositoryManifest{
		Repositories: repos,
		Version:      "1.0",
		UpdatedAt:    time.Now().Format(time.RFC3339),
	})
	if err != nil {
		panic(err)
	}
	return &fakeRepoManifestStore{
		manifest: string(data),
		exists:   true,
		catalog:  catalog,
	}
}

func (f *fakeRepoManifestStore) GetManifest(_ context.Context) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.manifest, f.exists, nil
}

func (f *fakeRepoManifestStore) SetManifest(_ context.Context, data string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.manifest = data
	f.exists = true
	return nil
}

func (f *fakeRepoManifestStore) CountStandardTemplates(_ context.Context) (int, error) {
	return f.catalog.count(), nil
}

type fakeServerTemplateCatalog struct {
	mu       sync.Mutex
	metadata map[string]*templatevalkey.TemplateInfo
	manifest templatevalkey.TemplateManifest
	contents map[string]string
}

func newFakeServerTemplateCatalog() *fakeServerTemplateCatalog {
	return &fakeServerTemplateCatalog{
		metadata: make(map[string]*templatevalkey.TemplateInfo),
		contents: make(map[string]string),
	}
}

func (c *fakeServerTemplateCatalog) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.contents)
}

func (c *fakeServerTemplateCatalog) hasTemplate(id string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.contents[id]
	return v, ok
}

func (c *fakeServerTemplateCatalog) GetTemplateMetadataSnapshot(_ context.Context, id string) (*templatevalkey.TemplateInfo, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	meta := c.metadata[id]
	if meta == nil {
		return nil, "", nil
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, "", err
	}
	cp := *meta
	return &cp, string(raw), nil
}

func (c *fakeServerTemplateCatalog) GetTemplateManifest(_ context.Context) (*templatevalkey.TemplateManifest, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := c.manifest
	return &cp, nil
}

func (c *fakeServerTemplateCatalog) StoreRepositoryTemplate(_ context.Context, def *types.Template, content []byte, repoID, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.contents[def.ID] = string(content)
	sum := sha256.Sum256(content)
	c.metadata[def.ID] = &templatevalkey.TemplateInfo{
		ID:       def.ID,
		Version:  def.Info.Version,
		Checksum: fmt.Sprintf("sha256:%x", sum),
		Severity: string(def.Info.Severity),
		Author:   def.Info.Author,
		Metadata: map[string]string{"repository_id": repoID},
	}
	return nil
}

func (c *fakeServerTemplateCatalog) UpdateTemplateManifest(_ context.Context, manifest *templatevalkey.TemplateManifest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.manifest = *manifest
	return nil
}

type recordingAgentStream struct {
	pb.HelloService_ConnectStreamServer
	mu       sync.Mutex
	commands []string
}

func (s *recordingAgentStream) Send(msg *pb.ServerMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req := msg.GetCommand(); req != nil {
		s.commands = append(s.commands, req.Command)
	}
	return nil
}

func (s *recordingAgentStream) commandCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.commands)
}

func newTestServerWithAgent(logger *zap.Logger) (*Server, *recordingAgentStream) {
	stream := &recordingAgentStream{}
	srv := &Server{
		logger:          logger,
		config:          &config.ServerConfig{},
		agents:          map[string]pb.HelloService_ConnectStreamServer{"agent-1": stream},
		commands:        make(map[string]*CommandStatus),
		pendingCommands: make(map[string]string),
	}
	return srv, stream
}

func neutralFixtureTemplate(id string) string {
	return fmt.Sprintf("id: %s\ninfo:\n  name: Synthetic fixture %s\n  severity: low\ndetection:\n  steps:\n    - type: file_content\n", id, id)
}

func initTempUpstreamGitRepo(t *testing.T, files map[string]string) (upstreamPath, workPath string) {
	t.Helper()
	root := t.TempDir()
	upstreamPath = filepath.Join(root, "upstream.git")
	workPath = filepath.Join(root, "work")

	runRepoTestGit(t, root, "init", "--bare", "--initial-branch=main", upstreamPath)
	runRepoTestGit(t, root, "clone", upstreamPath, workPath)
	runRepoTestGit(t, workPath, "checkout", "-B", "main")
	commitTempRepoFiles(t, workPath, files, "initial commit")
	runRepoTestGit(t, workPath, "push", "-u", "origin", "main")
	return upstreamPath, workPath
}

func writeTempRepoFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(dir, "templates")); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, dir, "repository-manifest.json", []byte(`{"version":"fixture-version"}`))

	entries := make(map[string]repository.ManifestEntry, len(files))
	for name, content := range files {
		data := []byte(content)
		size := int64(len(data))
		id, _, _ := strings.Cut(strings.TrimPrefix(content, "id: "), "\n")
		entries[name] = repository.ManifestEntry{
			ID: id, Checksum: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), Size: &size,
			DetectionType: "file-content", Severity: "low",
		}
		writeRepoFile(t, dir, "templates/"+name, data)
	}
	manifest, err := json.Marshal(map[string]any{"format_version": 2, "templates": entries})
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, dir, "templates/manifest.json", manifest)
}

func commitTempRepoFiles(t *testing.T, dir string, files map[string]string, message string) {
	t.Helper()
	writeTempRepoFiles(t, dir, files)
	runRepoTestGit(t, dir, "add", "-A")
	runRepoTestGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", message)
}

func writeRepoFile(t *testing.T, dir, rel string, data []byte) {
	t.Helper()
	fullPath := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func runRepoTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed in %s: %s (%v)", args, dir, string(out), err)
	}
	return string(out)
}

func newTestRepositoryManager(
	t *testing.T,
	repos []Repository,
	logger *zap.Logger,
	srv *Server,
) (*RepositoryManager, *fakeServerTemplateCatalog, *fakeRepoManifestStore) {
	t.Helper()
	catalog := newFakeServerTemplateCatalog()
	store := newFakeRepoManifestStore(repos, catalog)
	basePath := filepath.Join(t.TempDir(), "repos")
	rm := newRepositoryManagerWithStore(store, logger, basePath, srv, func(_, repoPath, repoURL, branch string) repoSyncer {
		return templatevalkey.NewGitHubSyncManagerWithCatalog(catalog, logger, repoPath, repoURL, branch)
	})
	return rm, catalog, store
}

func TestPeriodicSyncPicksUpNewTemplateCommitAndNotifiesOnlyOnChange(t *testing.T) {
	upstream, work := initTempUpstreamGitRepo(t, map[string]string{
		"a.yaml": neutralFixtureTemplate("ALPHA"),
	})

	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)
	srv, agentStream := newTestServerWithAgent(logger)

	rm, catalog, _ := newTestRepositoryManager(t, []Repository{{
		ID:      "default-sirius-official",
		Name:    "Sirius Official",
		URL:     upstream,
		Branch:  "main",
		Enabled: true,
		Status:  "never_synced",
	}}, logger, srv)

	// Initial sync imports ALPHA and notifies connected agent once.
	if err := rm.SyncAllRepositories(context.Background()); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	if _, ok := catalog.hasTemplate("ALPHA"); !ok {
		t.Fatal("expected ALPHA template after initial sync")
	}
	if got := agentStream.commandCount(); got != 1 {
		t.Fatalf("expected 1 agent notification after initial sync, got %d", got)
	}

	// Verify summary log fields are present.
	summaryLogs := logs.FilterMessage("Repository sync summary").All()
	if len(summaryLogs) != 1 {
		t.Fatalf("expected 1 summary log entry, got %d", len(summaryLogs))
	}
	fields := summaryLogs[0].ContextMap()
	for _, key := range []string{"repository", "old_commit", "new_commit", "templates_imported", "duration"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("summary log missing field %q: %+v", key, fields)
		}
	}

	// Start periodic sync at a fast test interval.
	srv.repositoryManager = rm
	srv.config = &config.ServerConfig{TemplateSyncInterval: "30ms", TemplateAutoSync: "true"}
	if !srv.startPeriodicRepositorySync() {
		t.Fatal("expected periodic sync to start")
	}

	// Let several unchanged ticks elapse; agent must not be re-notified.
	time.Sleep(120 * time.Millisecond)
	if got := agentStream.commandCount(); got != 1 {
		t.Fatalf("expected no extra notifications on unchanged ticks, got %d", got)
	}

	// Push a new template commit upstream and wait for periodic sync to pick it up.
	commitTempRepoFiles(t, work, map[string]string{
		"a.yaml": neutralFixtureTemplate("ALPHA"),
		"b.yaml": neutralFixtureTemplate("BETA"),
	}, "add beta template")
	runRepoTestGit(t, work, "push", "origin", "main")

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := catalog.hasTemplate("BETA"); ok && agentStream.commandCount() == 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, ok := catalog.hasTemplate("BETA"); !ok {
		t.Fatal("periodic sync did not pick up new BETA template commit")
	}
	if got := agentStream.commandCount(); got != 2 {
		t.Fatalf("expected exactly 2 agent notifications after new commit, got %d", got)
	}

	// Stop cancels the periodic loop cleanly.
	stopDone := make(chan struct{})
	go func() {
		srv.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Stop did not stop periodic sync loop promptly")
	}
}

func TestRepositoryManagerRecoversNonFastForwardForcePush(t *testing.T) {
	upstream, work := initTempUpstreamGitRepo(t, map[string]string{
		"a.yaml": neutralFixtureTemplate("INITIAL"),
	})

	srv, _ := newTestServerWithAgent(zap.NewNop())
	rm, catalog, _ := newTestRepositoryManager(t, []Repository{{
		ID:      "repo-ff",
		Name:    "FF Test",
		URL:     upstream,
		Branch:  "main",
		Enabled: true,
		Status:  "never_synced",
	}}, zap.NewNop(), srv)

	if err := rm.SyncRepository(context.Background(), "repo-ff"); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	// Amend and force-push upstream.
	writeTempRepoFiles(t, work, map[string]string{
		"a.yaml": neutralFixtureTemplate("INITIAL"),
		"b.yaml": neutralFixtureTemplate("FORCE_PUSHED"),
	})
	runRepoTestGit(t, work, "add", "-A")
	runRepoTestGit(t, work, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--amend", "-m", "rewrite history")
	runRepoTestGit(t, work, "push", "--force", "origin", "main")

	if err := rm.SyncRepository(context.Background(), "repo-ff"); err != nil {
		t.Fatalf("sync after force-push failed: %v", err)
	}
	if _, ok := catalog.hasTemplate("FORCE_PUSHED"); !ok {
		t.Fatal("expected FORCE_PUSHED template after recovery")
	}

	repos, err := rm.LoadRepositories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if repos[0].Status != "synced" || repos[0].ErrorMessage != nil {
		t.Fatalf("expected synced status without error, got status=%q err=%v", repos[0].Status, repos[0].ErrorMessage)
	}
}

type blockingSyncer struct {
	started    chan struct{}
	release    chan struct{}
	active     atomic.Int32
	maxActive  atomic.Int32
	totalCalls atomic.Int32
}

func (b *blockingSyncer) Sync(ctx context.Context, repoID string) (*templatevalkey.SyncSummary, error) {
	call := b.totalCalls.Add(1)
	cur := b.active.Add(1)
	for {
		prev := b.maxActive.Load()
		if cur <= prev || b.maxActive.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer b.active.Add(-1)

	if call == 1 {
		close(b.started)
		select {
		case <-b.release:
		case <-ctx.Done():
			return &templatevalkey.SyncSummary{RepoID: repoID}, ctx.Err()
		}
	}
	return &templatevalkey.SyncSummary{
		RepoID:            repoID,
		OldCommit:         "aaa",
		NewCommit:         "bbb",
		TemplatesImported: 1,
		Changed:           false,
	}, nil
}

func TestRepositoryManagerNoOverlapSkipsConcurrentTrigger(t *testing.T) {
	blocker := &blockingSyncer{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	catalog := newFakeServerTemplateCatalog()
	store := newFakeRepoManifestStore([]Repository{{
		ID:      "repo-lock",
		Name:    "Lock Test",
		URL:     "https://example.invalid/repo.git",
		Branch:  "main",
		Enabled: true,
		Status:  "never_synced",
	}}, catalog)

	rm := newRepositoryManagerWithStore(store, zap.NewNop(), t.TempDir(), nil, func(_, _, _, _ string) repoSyncer {
		return blocker
	})

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- rm.SyncRepository(context.Background(), "repo-lock")
	}()

	<-blocker.started

	// Overlapping trigger while the first sync is in progress must be skipped, not run in parallel.
	outcome, err := rm.syncRepository(context.Background(), "repo-lock")
	if err != nil {
		t.Fatalf("overlapping sync returned error: %v", err)
	}
	if !outcome.Skipped {
		t.Fatal("expected overlapping sync to be skipped")
	}

	close(blocker.release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first sync failed: %v", err)
	}

	if got := blocker.maxActive.Load(); got != 1 {
		t.Fatalf("expected max concurrent syncs == 1, got %d", got)
	}
	if got := blocker.totalCalls.Load(); got != 1 {
		t.Fatalf("expected 1 sync execution while locked, got %d", got)
	}

	// Once finished, a subsequent sync runs normally.
	if err := rm.SyncRepository(context.Background(), "repo-lock"); err != nil {
		t.Fatalf("subsequent sync failed: %v", err)
	}
	if got := blocker.totalCalls.Load(); got != 2 {
		t.Fatalf("expected 2 total sync executions after lock released, got %d", got)
	}
}

func TestServerPeriodicSyncDisabledByIntervalZeroAndAutoSyncFalse(t *testing.T) {
	cases := []struct {
		name     string
		interval string
		autoSync string
	}{
		{name: "interval zero", interval: "0", autoSync: "true"},
		{name: "interval 0s", interval: "0s", autoSync: ""},
		{name: "auto sync false", interval: "10ms", autoSync: "false"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENT_TEMPLATE_SYNC_INTERVAL", tc.interval)
			t.Setenv("AGENT_TEMPLATE_AUTO_SYNC", tc.autoSync)

			var calls atomic.Int32
			catalog := newFakeServerTemplateCatalog()
			store := newFakeRepoManifestStore([]Repository{{
				ID:      "repo-disabled",
				Name:    "Disabled Loop Test",
				URL:     "https://example.invalid/repo.git",
				Branch:  "main",
				Enabled: true,
			}}, catalog)
			rm := newRepositoryManagerWithStore(store, zap.NewNop(), t.TempDir(), nil, func(_, _, _, _ string) repoSyncer {
				return syncerFunc(func(_ context.Context, repoID string) (*templatevalkey.SyncSummary, error) {
					calls.Add(1)
					return &templatevalkey.SyncSummary{RepoID: repoID}, nil
				})
			})

			srv := &Server{
				logger:            zap.NewNop(),
				config:            config.LoadServerConfig(),
				repositoryManager: rm,
			}
			if started := srv.startPeriodicRepositorySync(); started {
				srv.Stop()
				t.Fatalf("expected periodic sync to be disabled for interval=%q autoSync=%q", tc.interval, tc.autoSync)
			}
			time.Sleep(50 * time.Millisecond)
			if got := calls.Load(); got != 0 {
				t.Fatalf("expected 0 periodic sync calls when disabled, got %d", got)
			}
		})
	}
}

func TestRepositoryManagerOfflineFetchKeepsExistingTemplatesAndMarksStale(t *testing.T) {
	upstream, _ := initTempUpstreamGitRepo(t, map[string]string{
		"a.yaml": neutralFixtureTemplate("KEPT"),
	})

	srv, agentStream := newTestServerWithAgent(zap.NewNop())
	rm, catalog, _ := newTestRepositoryManager(t, []Repository{{
		ID:      "repo-offline",
		Name:    "Offline Test",
		URL:     upstream,
		Branch:  "main",
		Enabled: true,
		Status:  "never_synced",
	}}, zap.NewNop(), srv)

	if err := rm.SyncRepository(context.Background(), "repo-offline"); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	reposBefore, err := rm.LoadRepositories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if reposBefore[0].LastSync == nil || reposBefore[0].TemplateCount != 1 {
		t.Fatalf("unexpected repo state after initial sync: %+v", reposBefore[0])
	}
	prevLastSync := *reposBefore[0].LastSync

	// Simulate offline upstream by removing the bare repo.
	if err := os.RemoveAll(upstream); err != nil {
		t.Fatal(err)
	}

	if err := rm.SyncRepository(context.Background(), "repo-offline"); err == nil {
		t.Fatal("expected offline sync to return error")
	}

	// Previously imported template must stay intact.
	if got, ok := catalog.hasTemplate("KEPT"); !ok || got != neutralFixtureTemplate("KEPT") {
		t.Fatalf("previously imported template was lost on offline fetch")
	}
	// Connected agents must not be notified on failed fetch.
	if got := agentStream.commandCount(); got != 1 {
		t.Fatalf("expected no agent notification on failed offline fetch, got %d", got)
	}

	reposAfter, err := rm.LoadRepositories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	repo := reposAfter[0]
	if repo.Status != "synced" {
		t.Fatalf("expected status to remain \"synced\" (stale, not broken), got %q", repo.Status)
	}
	if repo.LastSync == nil || *repo.LastSync != prevLastSync {
		t.Fatalf("expected LastSync preserved as %q, got %v", prevLastSync, repo.LastSync)
	}
	if repo.TemplateCount != 1 {
		t.Fatalf("expected TemplateCount preserved as 1, got %d", repo.TemplateCount)
	}
	if repo.ErrorMessage == nil || !strings.Contains(*repo.ErrorMessage, "stale:") {
		t.Fatalf("expected stale ErrorMessage, got %v", repo.ErrorMessage)
	}
}

func TestRepositoryManagerNeverSyncedOfflineFetchMarksError(t *testing.T) {
	missingRemote := filepath.Join(t.TempDir(), "does-not-exist.git")
	rm, _, _ := newTestRepositoryManager(t, []Repository{{
		ID:      "repo-never",
		Name:    "Never Synced",
		URL:     missingRemote,
		Branch:  "main",
		Enabled: true,
		Status:  "never_synced",
	}}, zap.NewNop(), nil)

	if err := rm.SyncRepository(context.Background(), "repo-never"); err == nil {
		t.Fatal("expected error for missing upstream on initial clone")
	}
	repos, err := rm.LoadRepositories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if repos[0].Status != "error" || repos[0].ErrorMessage == nil {
		t.Fatalf("expected status=\"error\" for never-synced failed fetch, got status=%q err=%v", repos[0].Status, repos[0].ErrorMessage)
	}
}

func TestRepositoryManagerValidationFailureMarksErrorAndKeepsPreviousTemplates(t *testing.T) {
	upstream, work := initTempUpstreamGitRepo(t, map[string]string{
		"a.yaml": neutralFixtureTemplate("GOOD"),
	})

	srv, agentStream := newTestServerWithAgent(zap.NewNop())
	rm, catalog, _ := newTestRepositoryManager(t, []Repository{{
		ID:      "repo-invalid",
		Name:    "Invalid Upstream Test",
		URL:     upstream,
		Branch:  "main",
		Enabled: true,
		Status:  "never_synced",
	}}, zap.NewNop(), srv)

	if err := rm.SyncRepository(context.Background(), "repo-invalid"); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}

	// Push a commit with an invalid template step to upstream.
	bad := neutralFixtureTemplate("BAD") + "    - type: nonexistent\n"
	commitTempRepoFiles(t, work, map[string]string{
		"a.yaml": neutralFixtureTemplate("GOOD"),
		"b.yaml": bad,
	}, "push invalid template")
	runRepoTestGit(t, work, "push", "origin", "main")

	if err := rm.SyncRepository(context.Background(), "repo-invalid"); err == nil {
		t.Fatal("expected validation failure on invalid upstream template")
	}

	// Previously imported GOOD template remains in catalog; BAD was never imported.
	if _, ok := catalog.hasTemplate("GOOD"); !ok {
		t.Fatal("expected GOOD template to remain in catalog")
	}
	if _, ok := catalog.hasTemplate("BAD"); ok {
		t.Fatal("invalid BAD template must not be imported")
	}
	if got := agentStream.commandCount(); got != 1 {
		t.Fatalf("expected no extra agent notification on validation error, got %d", got)
	}

	repos, err := rm.LoadRepositories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if repos[0].Status != "error" || repos[0].ErrorMessage == nil {
		t.Fatalf("expected status=\"error\" for validation failure, got status=%q err=%v", repos[0].Status, repos[0].ErrorMessage)
	}
}

type syncerFunc func(ctx context.Context, repoID string) (*templatevalkey.SyncSummary, error)

func (f syncerFunc) Sync(ctx context.Context, repoID string) (*templatevalkey.SyncSummary, error) {
	return f(ctx, repoID)
}
