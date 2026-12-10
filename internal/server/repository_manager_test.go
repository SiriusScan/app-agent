package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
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
	mu          sync.Mutex
	manifest    string
	exists      bool
	catalog     *fakeServerTemplateCatalog
	beforeCAS   func(f *fakeRepoManifestStore)
	nextReadErr error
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

func (f *fakeRepoManifestStore) GetManifest(ctx context.Context) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.nextReadErr
	f.nextReadErr = nil
	return f.manifest, f.exists, err
}

func (f *fakeRepoManifestStore) SetManifestIfAbsent(_ context.Context, data string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.exists {
		return false, nil
	}
	f.manifest = data
	f.exists = true
	return true, nil
}

func (f *fakeRepoManifestStore) CompareAndSetManifest(_ context.Context, expected, next string) (bool, error) {
	f.mu.Lock()
	hook := f.beforeCAS
	f.beforeCAS = nil
	f.mu.Unlock()

	if hook != nil {
		hook(f)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.exists || f.manifest != expected {
		return false, nil
	}
	f.manifest = next
	return true, nil
}

func (f *fakeRepoManifestStore) mutateManifest(t *testing.T, fn func(*RepositoryManifest)) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var m RepositoryManifest
	if err := json.Unmarshal([]byte(f.manifest), &m); err != nil {
		t.Fatal(err)
	}
	fn(&m)
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	f.manifest = string(raw)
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

func (c *fakeServerTemplateCatalog) ListOwnedRepositoryTemplates(_ context.Context, repoID string) ([]templatevalkey.OwnedTemplateSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var owned []templatevalkey.OwnedTemplateSnapshot
	for id, meta := range c.metadata {
		if meta == nil || meta.IsCustom || meta.Metadata["repository_id"] != repoID {
			continue
		}
		raw, err := json.Marshal(meta)
		if err != nil {
			return nil, err
		}
		owned = append(owned, templatevalkey.OwnedTemplateSnapshot{ID: id, MetadataSnapshot: string(raw)})
	}
	return owned, nil
}

func (c *fakeServerTemplateCatalog) DeleteRepositoryTemplate(_ context.Context, id, snapshot string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	meta := c.metadata[id]
	if meta == nil || meta.IsCustom {
		return false, nil
	}
	raw, err := json.Marshal(meta)
	if err != nil || string(raw) != snapshot {
		return false, err
	}
	delete(c.contents, id)
	delete(c.metadata, id)
	return true, nil
}

type recordingAgentStream struct {
	pb.HelloService_ConnectStreamServer
	mu          sync.Mutex
	commands    []string
	failNext    bool
	sendErr     error
	onSend      func() error
	activeSends atomic.Int32
	maxActive   atomic.Int32
}

func (s *recordingAgentStream) Context() context.Context { return context.Background() }

func (s *recordingAgentStream) Send(msg *pb.ServerMessage) error {
	cur := s.activeSends.Add(1)
	for {
		prev := s.maxActive.Load()
		if cur <= prev || s.maxActive.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer s.activeSends.Add(-1)

	s.mu.Lock()
	hook := s.onSend
	fail := s.failNext
	err := s.sendErr
	s.mu.Unlock()

	if hook != nil {
		if hookErr := hook(); hookErr != nil {
			return hookErr
		}
	}
	if fail {
		if err != nil {
			return err
		}
		return errors.New("simulated stream send failure")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if req := msg.GetCommand(); req != nil {
		s.commands = append(s.commands, req.Command)
	}
	return nil
}

func (s *recordingAgentStream) setFail(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failNext = fail
}

func (s *recordingAgentStream) commandCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.commands)
}

func newTestServerWithAgent(logger *zap.Logger) (*Server, *recordingAgentStream) {
	stream := &recordingAgentStream{}
	syncCtx, syncCancel := context.WithCancel(context.Background())
	srv := &Server{
		logger:          logger,
		config:          &config.ServerConfig{},
		agents:          map[string]*agentConn{"agent-1": newAgentConn(stream)},
		commands:        make(map[string]*CommandStatus),
		pendingCommands: make(map[string]string),
		syncCtx:         syncCtx,
		syncCancel:      syncCancel,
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
	runRepoTestGit(t, root, "clone", "file://"+upstreamPath, workPath)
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
		mgr := templatevalkey.NewGitHubSyncManagerWithCatalog(catalog, logger, repoPath, repoURL, branch)
		mgr.SetReposRoot(basePath)
		return mgr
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
		URL:     "file://" + upstream,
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
		URL:     "file://" + upstream,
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

func (b *blockingSyncer) SyncWithPrePublishCheck(ctx context.Context, repoID string, _ func(context.Context) error) (*templatevalkey.SyncSummary, error) {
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
	outcome, err := rm.syncRepository(context.Background(), "repo-lock", false)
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
				return syncerFunc(func(_ context.Context, repoID string, _ func(context.Context) error) (*templatevalkey.SyncSummary, error) {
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
		URL:     "file://" + upstream,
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
		URL:     "file://" + missingRemote,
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
		URL:     "file://" + upstream,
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

func TestRepositoryManagerRejectsUnsafeIDsAndSymlinkCheckout(t *testing.T) {
	upstream, _ := initTempUpstreamGitRepo(t, map[string]string{
		"a.yaml": neutralFixtureTemplate("ALPHA"),
	})
	rm, _, _ := newTestRepositoryManager(t, []Repository{{
		ID:      "../escape",
		Name:    "Traversal",
		URL:     "file://" + upstream,
		Branch:  "main",
		Enabled: true,
	}}, zap.NewNop(), nil)

	if err := rm.SyncRepository(context.Background(), "../escape"); err == nil {
		t.Fatal("expected SyncRepository to reject path-traversal repo ID")
	}
	if err := rm.DeleteRepository(context.Background(), "../escape"); err == nil {
		t.Fatal("expected DeleteRepository to reject path-traversal repo ID")
	}

	// Create a symlink checkout directly under basePath and verify DeleteRepository refuses it.
	victim := t.TempDir()
	marker := filepath.Join(victim, "stay.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rm.basePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(rm.basePath, "sym-repo")); err != nil {
		t.Fatal(err)
	}
	if err := rm.DeleteRepository(context.Background(), "sym-repo"); err == nil {
		t.Fatal("expected DeleteRepository to refuse symlink checkout")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("victim directory altered: err=%v data=%q", err, string(data))
	}
}

func TestRepositoryManagerRetriesPendingNotificationAfterFailure(t *testing.T) {
	upstream, _ := initTempUpstreamGitRepo(t, map[string]string{
		"a.yaml": neutralFixtureTemplate("ALPHA"),
	})

	srv, agentStream := newTestServerWithAgent(zap.NewNop())
	agentStream.setFail(true)

	rm, _, _ := newTestRepositoryManager(t, []Repository{{
		ID:      "repo-retry",
		Name:    "Notify Retry",
		URL:     "file://" + upstream,
		Branch:  "main",
		Enabled: true,
		Status:  "never_synced",
	}}, zap.NewNop(), srv)

	// First sync imports ALPHA, but notification fails -> pending stays set.
	if err := rm.SyncRepository(context.Background(), "repo-retry"); err != nil {
		t.Fatalf("first sync failed: %v", err)
	}
	if got := agentStream.commandCount(); got != 0 {
		t.Fatalf("expected 0 delivered commands on failed send, got %d", got)
	}

	// Agent recovers. Second sync has NO upstream changes, yet retries pending notify.
	agentStream.setFail(false)
	if err := rm.SyncRepository(context.Background(), "repo-retry"); err != nil {
		t.Fatalf("second sync failed: %v", err)
	}
	if got := agentStream.commandCount(); got != 1 {
		t.Fatalf("expected pending notification retried and delivered once, got %d", got)
	}

	// Third unchanged sync must NOT re-notify now that pending was cleared.
	if err := rm.SyncRepository(context.Background(), "repo-retry"); err != nil {
		t.Fatalf("third sync failed: %v", err)
	}
	if got := agentStream.commandCount(); got != 1 {
		t.Fatalf("expected no duplicate notification after pending cleared, got %d", got)
	}
}

func TestBlockedAgentDoesNotHoldRepoLockOrHangStop(t *testing.T) {
	upstream, _ := initTempUpstreamGitRepo(t, map[string]string{
		"a.yaml": neutralFixtureTemplate("ALPHA"),
	})

	blockedRelease := make(chan struct{})
	defer close(blockedRelease)
	sendEntered := make(chan struct{})
	var lockAcquiredDuringNotify atomic.Bool

	stalledStream := &recordingAgentStream{}
	healthyStream := &recordingAgentStream{}

	syncCtx, syncCancel := context.WithCancel(context.Background())
	srv := &Server{
		logger:             zap.NewNop(),
		config:             &config.ServerConfig{TemplateSyncInterval: "1h", TemplateAutoSync: "true"},
		agents:             map[string]*agentConn{"stalled": newAgentConn(stalledStream), "healthy": newAgentConn(healthyStream)},
		commands:           make(map[string]*CommandStatus),
		pendingCommands:    make(map[string]string),
		syncCtx:            syncCtx,
		syncCancel:         syncCancel,
		agentNotifyTimeout: 80 * time.Millisecond,
	}

	rm, _, _ := newTestRepositoryManager(t, []Repository{{
		ID:      "repo-notify",
		Name:    "Blocked Agent Test",
		URL:     "file://" + upstream,
		Branch:  "main",
		Enabled: true,
		Status:  "never_synced",
	}}, zap.NewNop(), srv)

	var once sync.Once
	stalledStream.onSend = func() error {
		// Verify the per-repository lock is NOT held while notifying agents.
		rm.syncMutex.Lock()
		lockAcquiredDuringNotify.Store(rm.repoLocks["repo-notify"] == nil)
		rm.syncMutex.Unlock()
		once.Do(func() { close(sendEntered) })
		<-blockedRelease
		return nil
	}

	start := time.Now()
	if err := rm.SyncRepository(context.Background(), "repo-notify"); err != nil {
		t.Fatalf("sync failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("sync waited too long on stalled agent: %v", elapsed)
	}
	<-sendEntered
	if !lockAcquiredDuringNotify.Load() {
		t.Fatal("repository lock was still held while notifying agents")
	}
	if got := healthyStream.commandCount(); got != 1 {
		t.Fatalf("expected healthy agent to still be notified, got %d", got)
	}

	// Verify Server.Stop returns promptly even if a notification is blocked on a stalled stream.
	stalledStream2 := &recordingAgentStream{}
	stopEntered := make(chan struct{})
	stalledStream2.onSend = func() error {
		close(stopEntered)
		<-blockedRelease
		return nil
	}
	srv.agentsMutex.Lock()
	srv.agents = map[string]*agentConn{"stalled-2": newAgentConn(stalledStream2)}
	srv.agentNotifyTimeout = 10 * time.Second
	srv.agentsMutex.Unlock()

	srv.repositoryManager = rm
	srv.periodicSyncDone = rm.StartPeriodicSync(srv.syncCtx, time.Hour)

	notifyDone := make(chan bool, 1)
	go func() {
		notifyDone <- rm.notifyAgents(srv.syncCtx)
	}()
	<-stopEntered

	stopDone := make(chan struct{})
	go func() {
		srv.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Server.Stop hung on a blocked agent stream")
	}
	select {
	case delivered := <-notifyDone:
		if delivered {
			t.Fatal("expected notifyAgents to report incomplete delivery on shutdown")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("notifyAgents did not return on Server.Stop cancellation")
	}

	// Verify concurrent sends on the same stream are strictly serialized.
	serStream := &recordingAgentStream{
		onSend: func() error {
			time.Sleep(15 * time.Millisecond)
			return nil
		},
	}
	serSrv := &Server{
		logger:          zap.NewNop(),
		agents:          map[string]*agentConn{"a": newAgentConn(serStream)},
		commands:        make(map[string]*CommandStatus),
		pendingCommands: make(map[string]string),
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = serSrv.SendCommandToAgent("a", "internal:template sync")
		}()
	}
	wg.Wait()
	if got := serStream.maxActive.Load(); got != 1 {
		t.Fatalf("expected serialized stream.Send (maxActive==1), got %d", got)
	}
}

func TestMultiRepoUnchangedDoesNotTriggerFalseChangeEvents(t *testing.T) {
	upstreamA, _ := initTempUpstreamGitRepo(t, map[string]string{
		"a1.yaml": neutralFixtureTemplate("REPOA-1"),
	})
	upstreamB, _ := initTempUpstreamGitRepo(t, map[string]string{
		"b1.yaml": neutralFixtureTemplate("REPOB-1"),
		"b2.yaml": neutralFixtureTemplate("REPOB-2"),
		"b3.yaml": neutralFixtureTemplate("REPOB-3"),
	})

	srv, agentStream := newTestServerWithAgent(zap.NewNop())
	rm, _, _ := newTestRepositoryManager(t, []Repository{
		{ID: "repo-a", Name: "Repo A", URL: "file://" + upstreamA, Branch: "main", Enabled: true, Status: "never_synced"},
		{ID: "repo-b", Name: "Repo B", URL: "file://" + upstreamB, Branch: "main", Enabled: true, Status: "never_synced"},
	}, zap.NewNop(), srv)

	// Initial sync imports both repos -> 2 notifications.
	if err := rm.SyncAllRepositories(context.Background()); err != nil {
		t.Fatalf("initial multi-repo sync failed: %v", err)
	}
	if got := agentStream.commandCount(); got != 2 {
		t.Fatalf("expected 2 initial notifications (one per repo), got %d", got)
	}

	// Subsequent unchanged syncs with differing per-repo counts must NOT broadcast again.
	for i := 0; i < 3; i++ {
		if err := rm.SyncAllRepositories(context.Background()); err != nil {
			t.Fatalf("unchanged sync #%d failed: %v", i+1, err)
		}
	}
	if got := agentStream.commandCount(); got != 2 {
		t.Fatalf("expected 0 false change broadcasts across multiple repos, got %d total notifications", got)
	}
}

func TestRepositoryManagerStatusCASRespectsConcurrentAPIDisableAndDelete(t *testing.T) {
	t.Run("API disables repository during fetch", func(t *testing.T) {
		upstream, _ := initTempUpstreamGitRepo(t, map[string]string{
			"a.yaml": neutralFixtureTemplate("ALPHA"),
		})
		srv, agentStream := newTestServerWithAgent(zap.NewNop())
		catalog := newFakeServerTemplateCatalog()
		store := newFakeRepoManifestStore([]Repository{{
			ID:      "repo-race",
			Name:    "Race Repo",
			URL:     "file://" + upstream,
			Branch:  "main",
			Enabled: true,
			Status:  "never_synced",
		}}, catalog)
		basePath := filepath.Join(t.TempDir(), "repos")
		rm := newRepositoryManagerWithStore(store, zap.NewNop(), basePath, srv, func(_, repoPath, repoURL, branch string) repoSyncer {
			realMgr := templatevalkey.NewGitHubSyncManagerWithCatalog(catalog, zap.NewNop(), repoPath, repoURL, branch)
			realMgr.SetReposRoot(basePath)
			return syncerFunc(func(ctx context.Context, repoID string, prePublish func(context.Context) error) (*templatevalkey.SyncSummary, error) {
				// Simulate concurrent API disabling the repository mid-fetch.
				store.mutateManifest(t, func(m *RepositoryManifest) {
					m.Repositories[0].Enabled = false
				})
				return realMgr.SyncWithPrePublishCheck(ctx, repoID, prePublish)
			})
		})

		if err := rm.SyncRepository(context.Background(), "repo-race"); err != nil {
			t.Fatalf("expected disabled-mid-sync to abort cleanly, got %v", err)
		}
		if _, ok := catalog.hasTemplate("ALPHA"); ok {
			t.Fatal("disabled repository should not have published templates")
		}
		if got := agentStream.commandCount(); got != 0 {
			t.Fatalf("expected 0 notifications for disabled repository, got %d", got)
		}
		repos, err := rm.LoadRepositories(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repos[0].Enabled {
			t.Fatal("CAS status write flipped Enabled back to true")
		}
	})

	t.Run("API deletes repository during fetch", func(t *testing.T) {
		upstream, _ := initTempUpstreamGitRepo(t, map[string]string{
			"a.yaml": neutralFixtureTemplate("ALPHA"),
		})
		srv, agentStream := newTestServerWithAgent(zap.NewNop())
		catalog := newFakeServerTemplateCatalog()
		store := newFakeRepoManifestStore([]Repository{{
			ID:      "repo-del",
			Name:    "Delete Repo",
			URL:     "file://" + upstream,
			Branch:  "main",
			Enabled: true,
			Status:  "never_synced",
		}}, catalog)
		basePath := filepath.Join(t.TempDir(), "repos")
		rm := newRepositoryManagerWithStore(store, zap.NewNop(), basePath, srv, func(_, repoPath, repoURL, branch string) repoSyncer {
			realMgr := templatevalkey.NewGitHubSyncManagerWithCatalog(catalog, zap.NewNop(), repoPath, repoURL, branch)
			realMgr.SetReposRoot(basePath)
			return syncerFunc(func(ctx context.Context, repoID string, prePublish func(context.Context) error) (*templatevalkey.SyncSummary, error) {
				// Simulate concurrent API deleting the repository mid-fetch.
				store.mutateManifest(t, func(m *RepositoryManifest) {
					m.Repositories = nil
				})
				return realMgr.SyncWithPrePublishCheck(ctx, repoID, prePublish)
			})
		})

		if err := rm.SyncRepository(context.Background(), "repo-del"); err != nil {
			t.Fatalf("expected deleted-mid-sync to abort cleanly, got %v", err)
		}
		if _, ok := catalog.hasTemplate("ALPHA"); ok {
			t.Fatal("deleted repository should not have published templates")
		}
		if got := agentStream.commandCount(); got != 0 {
			t.Fatalf("expected 0 notifications for deleted repository, got %d", got)
		}
		repos, err := rm.LoadRepositories(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(repos) != 0 {
			t.Fatalf("deleted repository was re-added by status write: %+v", repos)
		}
	})

	t.Run("CAS retries and preserves concurrent sibling edit", func(t *testing.T) {
		upstream, _ := initTempUpstreamGitRepo(t, map[string]string{
			"a.yaml": neutralFixtureTemplate("ALPHA"),
		})
		rm, _, store := newTestRepositoryManager(t, []Repository{
			{ID: "repo-1", Name: "One", URL: "file://" + upstream, Branch: "main", Enabled: true, Status: "never_synced"},
			{ID: "repo-2", Name: "Two", URL: "https://example.com/two.git", Branch: "main", Enabled: true, Status: "never_synced"},
		}, zap.NewNop(), nil)

		// Inject a concurrent API edit to repo-2 right before the CAS write.
		store.beforeCAS = func(f *fakeRepoManifestStore) {
			f.mutateManifest(t, func(m *RepositoryManifest) {
				m.Repositories[1].Name = "Renamed By API"
				m.Repositories[1].Enabled = false
			})
		}

		if err := rm.SyncRepository(context.Background(), "repo-1"); err != nil {
			t.Fatalf("sync with CAS contention failed: %v", err)
		}
		repos, err := rm.LoadRepositories(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repos[0].Status != "synced" {
			t.Fatalf("expected repo-1 synced, got %q", repos[0].Status)
		}
		if repos[1].Name != "Renamed By API" || repos[1].Enabled {
			t.Fatalf("concurrent API edit to sibling repo was lost: %+v", repos[1])
		}
	})
}

type syncerFunc func(ctx context.Context, repoID string, prePublishCheck func(context.Context) error) (*templatevalkey.SyncSummary, error)

func (f syncerFunc) SyncWithPrePublishCheck(ctx context.Context, repoID string, prePublishCheck func(context.Context) error) (*templatevalkey.SyncSummary, error) {
	return f(ctx, repoID, prePublishCheck)
}

func TestRepositoryManagerFencesSourceEdits(t *testing.T) {
	for _, field := range []string{"URL", "branch"} {
		for _, timing := range []string{"prepublish", "final CAS"} {
			t.Run(field+"/"+timing, func(t *testing.T) {
				upstream, _ := initTempUpstreamGitRepo(t, map[string]string{"old.yaml": neutralFixtureTemplate("OLD")})
				srv, stream := newTestServerWithAgent(zap.NewNop())
				expected := Repository{ID: "source-edit", URL: "file://" + upstream, Branch: "main", Enabled: true}
				rm, catalog, store := newTestRepositoryManager(t, []Repository{expected}, zap.NewNop(), srv)
				editSource := func(store *fakeRepoManifestStore) {
					store.mutateManifest(t, func(m *RepositoryManifest) {
						repo := &m.Repositories[0]
						if field == "URL" {
							repo.URL = "file://" + filepath.Join(filepath.Dir(upstream), "replacement.git")
						} else {
							repo.Branch = "replacement"
						}
						repo.Status = "pending"
					})
				}

				makeSyncer := rm.syncFactory
				rm.syncFactory = func(id, path, url, branch string) repoSyncer {
					syncer := makeSyncer(id, path, url, branch)
					return syncerFunc(func(ctx context.Context, id string, check func(context.Context) error) (*templatevalkey.SyncSummary, error) {
						summary, err := syncer.SyncWithPrePublishCheck(ctx, id, func(ctx context.Context) error {
							if timing == "prepublish" {
								editSource(store)
							}
							return check(ctx)
						})
						if timing == "final CAS" {
							store.mu.Lock()
							store.beforeCAS = editSource
							store.mu.Unlock()
						}
						return summary, err
					})
				}

				if err := rm.SyncRepository(t.Context(), expected.ID); err != nil {
					t.Fatal(err)
				}
				_, published := catalog.hasTemplate("OLD")
				if published != (timing == "final CAS") {
					t.Fatalf("unexpected catalog publication at %s: %t", timing, published)
				}
				repos, err := rm.LoadRepositories(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if repo := repos[0]; repo.Status != "pending" || repo.LastSync != nil || repo.TemplateCount != 0 {
					t.Fatalf("old source overwrote edited repository status: %+v", repo)
				}
				if got := stream.commandCount(); got != 0 {
					t.Fatalf("old source notified %d times", got)
				}
			})
		}
	}
}

func TestExplicitRepositorySyncCoalescesWhilePeriodicSyncRuns(t *testing.T) {
	upstream, work := initTempUpstreamGitRepo(t, map[string]string{"old.yaml": neutralFixtureTemplate("OLD")})
	runRepoTestGit(t, work, "checkout", "-b", "replacement")
	commitTempRepoFiles(t, work, map[string]string{"new.yaml": neutralFixtureTemplate("NEW")}, "replacement templates")
	runRepoTestGit(t, work, "push", "origin", "replacement")
	repo := Repository{ID: "coalesce", URL: "file://" + upstream, Branch: "main", Enabled: true}
	rm, catalog, store := newTestRepositoryManager(t, []Repository{repo}, zap.NewNop(), nil)
	atPublish := make(chan struct{})
	release := make(chan struct{})
	var branches []string
	makeSyncer := rm.syncFactory
	rm.syncFactory = func(id, path, url, branch string) repoSyncer {
		syncer := makeSyncer(id, path, url, branch)
		return syncerFunc(func(ctx context.Context, id string, check func(context.Context) error) (*templatevalkey.SyncSummary, error) {
			branches = append(branches, branch)
			return syncer.SyncWithPrePublishCheck(ctx, id, func(ctx context.Context) error {
				if branch == "main" {
					close(atPublish)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return check(ctx)
			})
		})
	}

	done := make(chan error, 1)
	go func() { done <- rm.SyncAllRepositories(t.Context()) }()
	awaitTestValue(t, atPublish)
	store.mutateManifest(t, func(m *RepositoryManifest) {
		m.Repositories[0].Branch = "replacement"
		m.Repositories[0].Status = "pending"
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for i := 0; i < 4; i++ {
		if err := rm.SyncRepository(ctx, repo.ID); err != nil || ctx.Err() != nil {
			t.Fatalf("overlapping explicit request did not coalesce: %v", err)
		}
	}
	close(release)
	if err := awaitTestValue(t, done); err != nil {
		t.Fatal(err)
	}
	if len(branches) != 2 || branches[0] != "main" || branches[1] != "replacement" {
		t.Fatalf("wanted initial pass and one fresh-config follow-up, got %v", branches)
	}
	if _, old := catalog.hasTemplate("OLD"); old {
		t.Fatal("old branch published after source edit")
	}
	if _, updated := catalog.hasTemplate("NEW"); !updated {
		t.Fatal("follow-up did not publish the new branch")
	}
	repos, err := rm.LoadRepositories(t.Context())
	if err != nil || repos[0].Status != "synced" || repos[0].LastSync == nil {
		t.Fatalf("follow-up did not record successful sync: %+v, %v", repos, err)
	}
}

func TestTransientPrePublishReadPreservesPendingNotification(t *testing.T) {
	upstream, _ := initTempUpstreamGitRepo(t, map[string]string{"a.yaml": neutralFixtureTemplate("ALPHA")})
	repo := Repository{ID: "read-error", URL: "file://" + upstream, Branch: "main", Enabled: true}
	rm, catalog, store := newTestRepositoryManager(t, []Repository{repo}, zap.NewNop(), nil)
	rm.markNotifyPending(repo.ID)
	readErr := errors.New("temporary ValKey read failure")
	makeSyncer := rm.syncFactory
	rm.syncFactory = func(id, path, url, branch string) repoSyncer {
		syncer := makeSyncer(id, path, url, branch)
		return syncerFunc(func(ctx context.Context, id string, check func(context.Context) error) (*templatevalkey.SyncSummary, error) {
			return syncer.SyncWithPrePublishCheck(ctx, id, func(ctx context.Context) error {
				store.mu.Lock()
				store.nextReadErr = readErr
				store.mu.Unlock()
				return check(ctx)
			})
		})
	}
	err := rm.SyncRepository(t.Context(), repo.ID)
	if !errors.Is(err, readErr) || errors.Is(err, templatevalkey.ErrSyncAborted) {
		t.Fatalf("expected transient read error, got %v", err)
	}
	if _, pending := rm.pendingNotifyState(repo.ID); !pending {
		t.Fatal("transient read cleared pending agent notification")
	}
	if _, published := catalog.hasTemplate("ALPHA"); published {
		t.Fatal("catalog changed despite failed pre-publish check")
	}
}

func TestRepositoryManagerRetriesPendingNotificationWhileRemoteIsOffline(t *testing.T) {
	upstream, _ := initTempUpstreamGitRepo(t, map[string]string{"a.yaml": neutralFixtureTemplate("ALPHA")})
	repo := Repository{ID: "offline-notify", URL: "file://" + upstream, Branch: "main", Enabled: true}
	srv, stream := newTestServerWithAgent(zap.NewNop())
	stream.setFail(true)
	rm, catalog, _ := newTestRepositoryManager(t, []Repository{repo}, zap.NewNop(), srv)
	if err := rm.SyncRepository(t.Context(), repo.ID); err != nil {
		t.Fatal(err)
	}
	if _, pending := rm.pendingNotifyState(repo.ID); !pending || stream.commandCount() != 0 {
		t.Fatal("expected pending notification after failed delivery")
	}
	if err := os.Rename(upstream, upstream+".offline"); err != nil {
		t.Fatal(err)
	}
	stream.setFail(false)

	for i := 0; i < 2; i++ {
		outcome, err := rm.syncRepository(t.Context(), repo.ID, false)
		if !errors.Is(err, templatevalkey.ErrRepositoryFetch) || !strings.Contains(err.Error(), "stale") || outcome.Skipped {
			t.Fatalf("offline tick must report a stale fetch: %+v, %v", outcome, err)
		}
		if _, pending := rm.pendingNotifyState(repo.ID); pending || stream.commandCount() != 1 {
			t.Fatal("expected pending notification delivered exactly once across stale ticks")
		}
	}
	repos, err := rm.LoadRepositories(t.Context())
	if err != nil || repos[0].Status != "synced" || repos[0].ErrorMessage == nil || !strings.Contains(*repos[0].ErrorMessage, "stale") {
		t.Fatalf("expected stale status with prior sync retained: %+v, %v", repos, err)
	}
	if _, present := catalog.hasTemplate("ALPHA"); !present {
		t.Fatal("stale fetch removed existing template")
	}
}

func TestRepositoryManagerFinalizesStatusAfterCallerDeadline(t *testing.T) {
	for _, test := range []struct {
		name, status string
		syncErr      error
		previous     bool
	}{
		{name: "successful commit", status: "synced"},
		{name: "sync failure", status: "error", syncErr: context.DeadlineExceeded},
		{name: "stale fetch", status: "synced", syncErr: templatevalkey.ErrRepositoryFetch, previous: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := Repository{ID: "deadline", URL: "https://example.invalid/repo.git", Branch: "main", Enabled: true}
			if test.previous {
				previous := "2026-01-01T00:00:00Z"
				repo.LastSync = &previous
			}
			catalog := newFakeServerTemplateCatalog()
			store := newFakeRepoManifestStore([]Repository{repo}, catalog)
			rm := newRepositoryManagerWithStore(store, zap.NewNop(), t.TempDir(), nil, func(_, _, _, _ string) repoSyncer {
				return syncerFunc(func(ctx context.Context, id string, _ func(context.Context) error) (*templatevalkey.SyncSummary, error) {
					<-ctx.Done()
					return &templatevalkey.SyncSummary{RepoID: id}, test.syncErr
				})
			})
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if err := rm.SyncRepository(ctx, repo.ID); !errors.Is(err, test.syncErr) {
				t.Fatalf("wanted sync error %v, got %v", test.syncErr, err)
			}
			repos, err := rm.LoadRepositories(t.Context())
			if err != nil || repos[0].Status != test.status {
				t.Fatalf("wanted status %s after deadline: %+v, %v", test.status, repos, err)
			}
		})
	}
}
