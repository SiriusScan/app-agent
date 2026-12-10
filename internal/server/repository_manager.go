package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	valkey "github.com/valkey-io/valkey-go"
	"go.uber.org/zap"

	templatevalkey "github.com/SiriusScan/app-agent/internal/template/valkey"
)

const (
	repositoryManifestKey      = "sirius:agent-templates:repositories"
	defaultPeriodicSyncTimeout = 10 * time.Minute
	maxManifestCASAttempts     = 8
)

var repoManifestCompareAndSet = valkey.NewLuaScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
    return 0
end
redis.call('SET', KEYS[1], ARGV[2])
return 1
`)

// Repository represents a template repository
type Repository struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	URL           string  `json:"url"`
	Branch        string  `json:"branch"`
	Priority      int     `json:"priority"`
	Enabled       bool    `json:"enabled"`
	LastSync      *string `json:"last_sync"`
	TemplateCount int     `json:"template_count"`
	Status        string  `json:"status"`
	ErrorMessage  *string `json:"error_message"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

// RepositoryManifest represents the repository list structure
type RepositoryManifest struct {
	Repositories []Repository `json:"repositories"`
	Version      string       `json:"version"`
	UpdatedAt    string       `json:"updated_at"`
}

type repositoryManifestStore interface {
	GetManifest(ctx context.Context) (string, bool, error)
	SetManifestIfAbsent(ctx context.Context, data string) (bool, error)
	CompareAndSetManifest(ctx context.Context, expected, next string) (bool, error)
	CountStandardTemplates(ctx context.Context) (int, error)
}

type valkeyRepositoryManifestStore struct {
	client valkey.Client
}

func (s valkeyRepositoryManifestStore) GetManifest(ctx context.Context) (string, bool, error) {
	cmd := s.client.B().Get().Key(repositoryManifestKey).Build()
	resp := s.client.Do(ctx, cmd)
	if err := resp.Error(); err != nil {
		if valkey.IsValkeyNil(err) {
			return "", false, nil
		}
		return "", false, err
	}
	data, err := resp.ToString()
	if err != nil {
		return "", false, err
	}
	return data, true, nil
}

func (s valkeyRepositoryManifestStore) SetManifestIfAbsent(ctx context.Context, data string) (bool, error) {
	cmd := s.client.B().Set().Key(repositoryManifestKey).Value(data).Nx().Build()
	err := s.client.Do(ctx, cmd).Error()
	if valkey.IsValkeyNil(err) {
		return false, nil
	}
	return err == nil, err
}

func (s valkeyRepositoryManifestStore) CompareAndSetManifest(ctx context.Context, expected, next string) (bool, error) {
	result, err := repoManifestCompareAndSet.Exec(ctx, s.client, []string{repositoryManifestKey}, []string{expected, next}).ToInt64()
	return result == 1 && err == nil, err
}

func (s valkeyRepositoryManifestStore) CountStandardTemplates(ctx context.Context) (int, error) {
	cmd := s.client.B().Keys().Pattern("template:standard:*").Build()
	resp := s.client.Do(ctx, cmd)
	if err := resp.Error(); err != nil {
		return 0, err
	}
	keys, err := resp.AsStrSlice()
	if err != nil {
		return 0, err
	}
	return len(keys), nil
}

type repoSyncer interface {
	SyncWithPrePublishCheck(ctx context.Context, repoID string, prePublishCheck func(context.Context) error) (*templatevalkey.SyncSummary, error)
}

type cachedSyncer struct {
	url    string
	branch string
	syncer repoSyncer
}

type syncRunOutcome struct {
	Skipped bool
	Summary *templatevalkey.SyncSummary
	notify  bool
}

type repoLock struct {
	done            chan struct{}
	syncing         bool
	resyncRequested bool
}

// RepositoryManager manages multiple template repositories
type RepositoryManager struct {
	valkeyClient  valkey.Client
	manifestStore repositoryManifestStore
	logger        *zap.Logger
	basePath      string
	syncManagers  map[string]cachedSyncer
	repoLocks     map[string]*repoLock
	notifyPending map[string]bool
	notifyGen     map[string]uint64
	syncMutex     sync.Mutex
	storage       *templatevalkey.ValKeyTemplateStorage
	syncFactory   func(repoID, repoPath, repoURL, branch string) repoSyncer
	server        *Server
}

// NewRepositoryManager creates a new repository manager
func NewRepositoryManager(valkeyClient valkey.Client, logger *zap.Logger, basePath string, server *Server) *RepositoryManager {
	if logger == nil {
		logger = zap.NewNop()
	}
	storage := templatevalkey.NewValKeyTemplateStorage(valkeyClient, logger)

	rm := &RepositoryManager{
		valkeyClient:  valkeyClient,
		manifestStore: valkeyRepositoryManifestStore{client: valkeyClient},
		logger:        logger,
		basePath:      basePath,
		syncManagers:  make(map[string]cachedSyncer),
		repoLocks:     make(map[string]*repoLock),
		notifyPending: make(map[string]bool),
		notifyGen:     make(map[string]uint64),
		storage:       storage,
		server:        server,
	}
	rm.syncFactory = func(_, repoPath, repoURL, branch string) repoSyncer {
		mgr := templatevalkey.NewGitHubSyncManager(rm.storage, rm.logger, repoPath, repoURL, branch)
		mgr.SetReposRoot(rm.basePath)
		return mgr
	}
	return rm
}

func newRepositoryManagerWithStore(
	store repositoryManifestStore,
	logger *zap.Logger,
	basePath string,
	server *Server,
	syncFactory func(repoID, repoPath, repoURL, branch string) repoSyncer,
) *RepositoryManager {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &RepositoryManager{
		manifestStore: store,
		logger:        logger,
		basePath:      basePath,
		syncManagers:  make(map[string]cachedSyncer),
		repoLocks:     make(map[string]*repoLock),
		notifyPending: make(map[string]bool),
		notifyGen:     make(map[string]uint64),
		syncFactory:   syncFactory,
		server:        server,
	}
}

// InitializeDefaultRepository creates default repository if none exist
func (rm *RepositoryManager) InitializeDefaultRepository(ctx context.Context) error {
	rm.logger.Info("Checking for existing repositories")

	// Check if repository manifest exists
	_, exists, err := rm.manifestStore.GetManifest(ctx)
	if err == nil && exists {
		rm.logger.Info("Repository manifest already exists, skipping initialization")
		return nil
	}

	rm.logger.Info("No repositories found, initializing default repository")

	// Create default repository
	now := time.Now().Format(time.RFC3339)
	defaultRepo := Repository{
		ID:            "default-sirius-official",
		Name:          "Sirius Official",
		URL:           "https://github.com/SiriusScan/sirius-agent-modules",
		Branch:        "main",
		Priority:      1,
		Enabled:       true,
		LastSync:      nil,
		TemplateCount: 0,
		Status:        "never_synced",
		ErrorMessage:  nil,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	manifest := RepositoryManifest{
		Repositories: []Repository{defaultRepo},
		Version:      "1.0",
		UpdatedAt:    now,
	}

	// Save atomically only if absent so a concurrent API write is never clobbered.
	data, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}

	created, err := rm.manifestStore.SetManifestIfAbsent(ctx, string(data))
	if err != nil {
		return fmt.Errorf("failed to save manifest: %w", err)
	}
	if !created {
		rm.logger.Info("Repository manifest already created concurrently, skipping initialization")
		return nil
	}

	rm.logger.Info("Default repository initialized successfully",
		zap.String("id", defaultRepo.ID),
		zap.String("url", defaultRepo.URL))

	return nil
}

// LoadRepositories reads repository list from Valkey
func (rm *RepositoryManager) LoadRepositories(ctx context.Context) ([]Repository, error) {
	manifest, _, err := rm.loadRepositoryManifest(ctx)
	if err != nil {
		return nil, err
	}
	if manifest == nil {
		return nil, fmt.Errorf("repository manifest not found")
	}
	return manifest.Repositories, nil
}

func (rm *RepositoryManager) loadRepositoryManifest(ctx context.Context) (*RepositoryManifest, string, error) {
	data, exists, err := rm.manifestStore.GetManifest(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get repository manifest: %w", err)
	}
	if !exists {
		return nil, "", nil
	}
	var manifest RepositoryManifest
	if err := json.Unmarshal([]byte(data), &manifest); err != nil {
		return nil, "", fmt.Errorf("failed to unmarshal manifest: %w", err)
	}
	return &manifest, data, nil
}

// SyncRepository syncs a specific repository. Explicit requests that overlap
// an active sync coalesce into a follow-up pass with fresh repository config.
func (rm *RepositoryManager) SyncRepository(ctx context.Context, repoID string) error {
	_, err := rm.syncRepository(ctx, repoID, true)
	return err
}

func (rm *RepositoryManager) syncRepository(ctx context.Context, repoID string, explicit bool) (syncRunOutcome, error) {
	if err := templatevalkey.ValidateRepositoryID(repoID); err != nil {
		return syncRunOutcome{}, err
	}

	var lock *repoLock
	for {
		if err := ctx.Err(); err != nil {
			return syncRunOutcome{}, err
		}
		var acquired bool
		lock, acquired = rm.tryLockRepo(repoID, true, explicit)
		if acquired {
			break
		}
		if !explicit || lock.syncing {
			return syncRunOutcome{Skipped: true}, nil
		}
		// If deletion owns the lock, wait for it to finish before loading config.
		select {
		case <-lock.done:
		case <-ctx.Done():
			return syncRunOutcome{}, ctx.Err()
		}
	}

	var outcome syncRunOutcome
	var err error
	notify := false
	for {
		outcome, err = rm.syncRepositoryInternal(ctx, repoID)
		if errors.Is(err, templatevalkey.ErrSyncAborted) {
			rm.clearNotifyPending(repoID)
			rm.logger.Info("Repository configuration changed during sync, discarding result",
				zap.String("repository", repoID), zap.Error(err))
			outcome.Skipped = true
			err = nil
		}
		notify = notify || outcome.notify
		notifyGen, pending := rm.pendingNotifyState(repoID)
		if rm.finishRepoSync(ctx, repoID, lock) {
			// The repository lock has been released so a slow agent cannot block syncs.
			if notify && pending && rm.server != nil && rm.notifyAgents(ctx) {
				rm.clearNotifyPendingIfUnchanged(repoID, notifyGen)
			}
			return outcome, err
		}
	}
}

func (rm *RepositoryManager) syncRepositoryInternal(ctx context.Context, repoID string) (syncRunOutcome, error) {
	start := time.Now()

	// Load repositories
	repos, err := rm.LoadRepositories(ctx)
	if err != nil {
		return syncRunOutcome{}, fmt.Errorf("failed to load repositories: %w", err)
	}

	// Find target repository
	var targetRepo *Repository
	for i := range repos {
		if repos[i].ID == repoID {
			targetRepo = &repos[i]
			break
		}
	}

	if targetRepo == nil {
		return syncRunOutcome{}, fmt.Errorf("repository not found: %s", repoID)
	}

	if !targetRepo.Enabled {
		rm.logger.Debug("Repository is disabled, skipping sync", zap.String("repository", repoID))
		return syncRunOutcome{Skipped: true}, nil
	}

	hadPreviousSync := targetRepo.LastSync != nil && *targetRepo.LastSync != ""

	// Resolve and verify checkout path directly inside rm.basePath before touching disk.
	_, repoPath, err := templatevalkey.ResolveSafeCheckoutPath(rm.basePath, repoID)
	if err != nil {
		errorMsg := err.Error()
		if err := rm.finalizeRepositoryStatus(ctx, *targetRepo, "error", &errorMsg, 0, false); err != nil {
			return syncRunOutcome{}, err
		}
		return syncRunOutcome{}, fmt.Errorf("unsafe checkout path for repository %q: %w", repoID, err)
	}

	// Fence the sync against edits to the source captured in targetRepo.
	if err := rm.updateRepositoryStatus(ctx, *targetRepo, "syncing", nil, 0, false); err != nil {
		if errors.Is(err, templatevalkey.ErrSyncAborted) {
			return syncRunOutcome{}, err
		}
		rm.logger.Warn("Failed to update repository status", zap.Error(err))
	}

	syncManager := rm.getOrCreateSyncManager(repoID, repoPath, targetRepo.URL, targetRepo.Branch)
	summary, err := syncManager.SyncWithPrePublishCheck(ctx, repoID, func(checkCtx context.Context) error {
		return rm.ensureRepositoryStillActive(checkCtx, *targetRepo)
	})
	duration := time.Since(start)
	var oldCommit, newCommit string
	if summary != nil {
		oldCommit = summary.OldCommit
		newCommit = summary.NewCommit
		if summary.Duration > 0 {
			duration = summary.Duration
		}
	}

	if err != nil {
		if errors.Is(err, templatevalkey.ErrSyncAborted) {
			return syncRunOutcome{}, err
		}

		if errors.Is(err, templatevalkey.ErrRepositoryFetch) && hadPreviousSync {
			// Offline or unreachable remote after a prior successful sync: keep
			// previously imported templates active and record staleness on the
			// existing status model (status stays "synced" without advancing
			// LastSync, while ErrorMessage explains why it is stale).
			staleMsg := fmt.Sprintf("stale: fetch failed (keeping previously synced templates): %v", err)
			if statusErr := rm.finalizeRepositoryStatus(ctx, *targetRepo, "synced", &staleMsg, 0, false); statusErr != nil {
				return syncRunOutcome{}, statusErr
			}

			rm.logger.Warn("Repository sync completed (stale)",
				zap.String("repository", repoID),
				zap.String("old_commit", oldCommit),
				zap.String("new_commit", newCommit),
				zap.Int("templates_imported", 0),
				zap.Duration("duration", duration),
				zap.Error(err))

			return syncRunOutcome{Summary: summary, notify: true}, fmt.Errorf("sync failed (stale): %w", err)
		}

		errorMsg := err.Error()
		if statusErr := rm.finalizeRepositoryStatus(ctx, *targetRepo, "error", &errorMsg, 0, false); statusErr != nil {
			return syncRunOutcome{}, statusErr
		}

		// If a catalog write failed midway after validation, remember to notify
		// agents once a subsequent sync succeeds so partial writes are never silent.
		if !errors.Is(err, templatevalkey.ErrRepositoryFetch) {
			rm.markNotifyPending(repoID)
		}

		rm.logger.Error("Repository sync failed",
			zap.String("repository", repoID),
			zap.String("old_commit", oldCommit),
			zap.String("new_commit", newCommit),
			zap.Int("templates_imported", 0),
			zap.Duration("duration", duration),
			zap.Error(err))

		return syncRunOutcome{Summary: summary}, fmt.Errorf("sync failed: %w", err)
	}

	// Count templates from this repository
	templateCount, err := rm.countRepositoryTemplates(ctx, repoID)
	if err != nil {
		rm.logger.Warn("Failed to count templates", zap.Error(err))
		templateCount = summary.TemplatesImported
	}

	if err := rm.finalizeRepositoryStatus(ctx, *targetRepo, "synced", nil, templateCount, true); err != nil {
		return syncRunOutcome{Summary: summary}, err
	}

	rm.logger.Info("Repository sync summary",
		zap.String("repository", repoID),
		zap.String("old_commit", summary.OldCommit),
		zap.String("new_commit", summary.NewCommit),
		zap.Int("templates_imported", summary.TemplatesImported),
		zap.Int("templates_pruned", summary.TemplatesPruned),
		zap.Bool("changed", summary.Changed),
		zap.Duration("duration", duration))

	if summary.Changed {
		rm.markNotifyPending(repoID)
	}
	return syncRunOutcome{Summary: summary, notify: true}, nil
}

// SyncAllRepositories syncs all enabled repositories
func (rm *RepositoryManager) SyncAllRepositories(ctx context.Context) error {
	rm.logger.Debug("Syncing all enabled repositories")

	repos, err := rm.LoadRepositories(ctx)
	if err != nil {
		return fmt.Errorf("failed to load repositories: %w", err)
	}

	var syncErrors []error
	successCount := 0
	skipCount := 0

	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !repo.Enabled {
			rm.logger.Debug("Skipping disabled repository",
				zap.String("repository", repo.ID),
				zap.String("repo_name", repo.Name))
			skipCount++
			continue
		}

		outcome, err := rm.syncRepository(ctx, repo.ID, false)
		if err != nil {
			syncErrors = append(syncErrors, err)
		} else if outcome.Skipped {
			skipCount++
		} else {
			successCount++
		}
	}

	rm.logger.Debug("Repository sync batch completed",
		zap.Int("success", successCount),
		zap.Int("errors", len(syncErrors)),
		zap.Int("skipped", skipCount))

	if len(syncErrors) > 0 {
		return fmt.Errorf("sync completed with %d errors", len(syncErrors))
	}

	return nil
}

// StartPeriodicSync runs SyncAllRepositories on every interval tick until ctx
// is cancelled. It returns a channel that closes when the background loop exits.
// If interval <= 0, no loop is started and an already-closed channel is returned.
func (rm *RepositoryManager) StartPeriodicSync(ctx context.Context, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	if interval <= 0 {
		close(done)
		return done
	}

	rm.logger.Info("Starting periodic template repository sync",
		zap.Duration("interval", interval))

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				rm.logger.Info("Periodic template repository sync stopped")
				return
			case <-ticker.C:
				runCtx, cancel := context.WithTimeout(ctx, defaultPeriodicSyncTimeout)
				if err := rm.SyncAllRepositories(runCtx); err != nil && ctx.Err() == nil {
					rm.logger.Warn("Periodic template repository sync finished with errors", zap.Error(err))
				}
				cancel()
			}
		}
	}()

	return done
}

// DeleteRepository removes repository files and cached sync state safely.
func (rm *RepositoryManager) DeleteRepository(ctx context.Context, repoID string) error {
	if err := templatevalkey.ValidateRepositoryID(repoID); err != nil {
		return err
	}

	rm.logger.Info("Deleting repository", zap.String("repository", repoID))

	release, acquired := rm.acquireRepoLock(ctx, repoID)
	if !acquired {
		return ctx.Err()
	}
	defer release()

	// Remove sync manager and any pending notification flag.
	rm.syncMutex.Lock()
	delete(rm.syncManagers, repoID)
	delete(rm.notifyPending, repoID)
	rm.syncMutex.Unlock()

	// Resolve and verify the checkout directory is a direct child under basePath
	// and not a symlink before deleting anything.
	root, repoPath, err := templatevalkey.ResolveSafeCheckoutPath(rm.basePath, repoID)
	if err != nil {
		return fmt.Errorf("refusing to delete unsafe repository path for %q: %w", repoID, err)
	}
	if filepath.Dir(repoPath) == root {
		if fi, statErr := os.Lstat(repoPath); statErr == nil {
			if fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
				if err := os.RemoveAll(repoPath); err != nil {
					rm.logger.Warn("Failed to delete repository directory",
						zap.String("path", repoPath),
						zap.Error(err))
				}
			}
		}
	}

	rm.logger.Info("Repository deleted", zap.String("repository", repoID))
	return nil
}

// Helper methods

func (rm *RepositoryManager) ensureRepositoryStillActive(ctx context.Context, expected Repository) error {
	manifest, _, err := rm.loadRepositoryManifest(ctx)
	if err != nil {
		return err
	}
	_, err = activeRepository(manifest, expected)
	return err
}

func activeRepository(manifest *RepositoryManifest, expected Repository) (*Repository, error) {
	if manifest != nil {
		for i := range manifest.Repositories {
			repo := &manifest.Repositories[i]
			if repo.ID != expected.ID {
				continue
			}
			if !repo.Enabled {
				return nil, fmt.Errorf("%w: repository %q is disabled", templatevalkey.ErrSyncAborted, expected.ID)
			}
			if repo.URL != expected.URL || repo.Branch != expected.Branch {
				return nil, fmt.Errorf("%w: repository %q source changed", templatevalkey.ErrSyncAborted, expected.ID)
			}
			return repo, nil
		}
	}
	return nil, fmt.Errorf("%w: repository %q was deleted", templatevalkey.ErrSyncAborted, expected.ID)
}

func (rm *RepositoryManager) markNotifyPending(repoID string) uint64 {
	rm.syncMutex.Lock()
	defer rm.syncMutex.Unlock()
	if rm.notifyPending == nil {
		rm.notifyPending = make(map[string]bool)
	}
	if rm.notifyGen == nil {
		rm.notifyGen = make(map[string]uint64)
	}
	rm.notifyGen[repoID]++
	rm.notifyPending[repoID] = true
	return rm.notifyGen[repoID]
}

func (rm *RepositoryManager) pendingNotifyState(repoID string) (uint64, bool) {
	rm.syncMutex.Lock()
	defer rm.syncMutex.Unlock()
	return rm.notifyGen[repoID], rm.notifyPending[repoID]
}

func (rm *RepositoryManager) clearNotifyPending(repoID string) {
	rm.syncMutex.Lock()
	defer rm.syncMutex.Unlock()
	delete(rm.notifyPending, repoID)
}

func (rm *RepositoryManager) clearNotifyPendingIfUnchanged(repoID string, gen uint64) {
	rm.syncMutex.Lock()
	defer rm.syncMutex.Unlock()
	if rm.notifyGen[repoID] == gen {
		delete(rm.notifyPending, repoID)
	}
}

func (rm *RepositoryManager) tryLockRepo(repoID string, syncing, explicit bool) (*repoLock, bool) {
	rm.syncMutex.Lock()
	defer rm.syncMutex.Unlock()

	if lock := rm.repoLocks[repoID]; lock != nil {
		if lock.syncing && explicit {
			lock.resyncRequested = true
		}
		return lock, false
	}
	lock := &repoLock{done: make(chan struct{}), syncing: syncing}
	rm.repoLocks[repoID] = lock
	return lock, true
}

// Consume a pending request or release the lock atomically with respect to new requests.
func (rm *RepositoryManager) finishRepoSync(ctx context.Context, repoID string, lock *repoLock) bool {
	rm.syncMutex.Lock()
	defer rm.syncMutex.Unlock()
	if lock.resyncRequested && ctx.Err() == nil {
		lock.resyncRequested = false
		return false
	}
	delete(rm.repoLocks, repoID)
	close(lock.done)
	return true
}

func (rm *RepositoryManager) acquireRepoLock(ctx context.Context, repoID string) (func(), bool) {
	for ctx.Err() == nil {
		lock, acquired := rm.tryLockRepo(repoID, false, false)
		if acquired {
			return func() {
				rm.syncMutex.Lock()
				defer rm.syncMutex.Unlock()
				delete(rm.repoLocks, repoID)
				close(lock.done)
			}, true
		}
		select {
		case <-lock.done:
		case <-ctx.Done():
			return nil, false
		}
	}
	return nil, false
}

func (rm *RepositoryManager) getOrCreateSyncManager(repoID, repoPath, repoURL, branch string) repoSyncer {
	rm.syncMutex.Lock()
	defer rm.syncMutex.Unlock()

	if cached, exists := rm.syncManagers[repoID]; exists && cached.url == repoURL && cached.branch == branch {
		return cached.syncer
	}

	manager := rm.syncFactory(repoID, repoPath, repoURL, branch)
	rm.syncManagers[repoID] = cachedSyncer{
		url:    repoURL,
		branch: branch,
		syncer: manager,
	}
	return manager
}

// Final status writes get a short independent deadline so a timed-out sync
// can still move the repository out of "syncing".
func (rm *RepositoryManager) finalizeRepositoryStatus(ctx context.Context, expected Repository, status string, errorMsg *string, templateCount int, recordSyncSuccess bool) error {
	statusCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := rm.updateRepositoryStatus(statusCtx, expected, status, errorMsg, templateCount, recordSyncSuccess)
	if errors.Is(err, templatevalkey.ErrSyncAborted) {
		return err
	}
	if err != nil {
		rm.logger.Warn("Failed to update final repository status", zap.String("status", status), zap.Error(err))
	}
	return nil
}

// updateRepositoryStatus uses compare-and-set retries to preserve concurrent
// API edits, and only writes status for the source captured at sync start.
func (rm *RepositoryManager) updateRepositoryStatus(
	ctx context.Context,
	expected Repository,
	status string,
	errorMsg *string,
	templateCount int,
	recordSyncSuccess bool,
) error {
	for attempt := 0; attempt < maxManifestCASAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		manifest, previous, err := rm.loadRepositoryManifest(ctx)
		if err != nil {
			return err
		}
		repo, err := activeRepository(manifest, expected)
		if err != nil {
			return err
		}

		now := time.Now().Format(time.RFC3339)
		repo.Status = status
		repo.ErrorMessage = errorMsg
		repo.UpdatedAt = now
		if recordSyncSuccess {
			repo.LastSync = &now
			repo.TemplateCount = templateCount
		}
		manifest.UpdatedAt = now

		data, err := json.Marshal(manifest)
		if err != nil {
			return fmt.Errorf("failed to marshal manifest: %w", err)
		}
		swapped, err := rm.manifestStore.CompareAndSetManifest(ctx, previous, string(data))
		if err != nil {
			return fmt.Errorf("failed to save manifest: %w", err)
		}
		if swapped {
			return nil
		}
	}
	return fmt.Errorf("repository manifest changed too often during status update for %s", expected.ID)
}

func (rm *RepositoryManager) countRepositoryTemplates(ctx context.Context, repoID string) (int, error) {
	// Count templates by scanning template keys
	// This is a simple implementation that counts all standard templates
	// In a production system, you'd want to track which templates came from which repository
	return rm.manifestStore.CountStandardTemplates(ctx)
}

// NotifyAgents broadcasts an "internal:template sync" command to every
// connected agent. Exported so external producers (e.g. the
// agent.template.sync.jobs consumer) can trigger an agent-side template
// re-pull without having to call the unexported helper.
func (rm *RepositoryManager) NotifyAgents(ctx context.Context) {
	rm.notifyAgents(ctx)
}

// notifyAgents sends "internal:template sync" to all currently connected agents
// using bounded per-agent deadlines. Returns true only when every connected
// agent in the snapshot accepted the command (or when 0 agents are connected).
func (rm *RepositoryManager) notifyAgents(ctx context.Context) bool {
	if rm.server == nil {
		return true
	}

	rm.logger.Info("Notifying connected agents of template updates")

	// Snapshot connected agent IDs before sending so we never hold agentsMutex
	// across SendCommandToAgentContext.
	rm.server.agentsMutex.RLock()
	agentIDs := make([]string, 0, len(rm.server.agents))
	for agentID := range rm.server.agents {
		agentIDs = append(agentIDs, agentID)
	}
	rm.server.agentsMutex.RUnlock()

	notified := 0
	allDelivered := true
	for _, agentID := range agentIDs {
		if ctx != nil && ctx.Err() != nil {
			allDelivered = false
			break
		}
		if err := rm.server.SendCommandToAgentContext(ctx, agentID, "internal:template sync"); err != nil {
			allDelivered = false
			rm.logger.Warn("Skipping agent notification after send failure or timeout",
				zap.String("agent_id", agentID),
				zap.Error(err))
		} else {
			notified++
		}
	}

	rm.logger.Info("Agent notification completed",
		zap.Int("agents_notified", notified),
		zap.Int("agents_total", len(agentIDs)),
		zap.Bool("all_delivered", allDelivered))
	return allDelivered
}
