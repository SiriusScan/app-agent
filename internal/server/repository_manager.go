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
)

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
	SetManifest(ctx context.Context, data string) error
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

func (s valkeyRepositoryManifestStore) SetManifest(ctx context.Context, data string) error {
	cmd := s.client.B().Set().Key(repositoryManifestKey).Value(data).Build()
	return s.client.Do(ctx, cmd).Error()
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
	Sync(ctx context.Context, repoID string) (*templatevalkey.SyncSummary, error)
}

type cachedSyncer struct {
	url    string
	branch string
	syncer repoSyncer
}

type syncRunOutcome struct {
	Skipped bool
	Summary *templatevalkey.SyncSummary
}

// RepositoryManager manages multiple template repositories
type RepositoryManager struct {
	valkeyClient  valkey.Client
	manifestStore repositoryManifestStore
	logger        *zap.Logger
	basePath      string
	syncManagers  map[string]cachedSyncer
	repoLocks     map[string]chan struct{}
	syncMutex     sync.Mutex
	manifestMutex sync.Mutex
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
		repoLocks:     make(map[string]chan struct{}),
		storage:       storage,
		server:        server,
	}
	rm.syncFactory = func(_, repoPath, repoURL, branch string) repoSyncer {
		return templatevalkey.NewGitHubSyncManager(rm.storage, rm.logger, repoPath, repoURL, branch)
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
		repoLocks:     make(map[string]chan struct{}),
		syncFactory:   syncFactory,
		server:        server,
	}
}

// InitializeDefaultRepository creates default repository if none exist
func (rm *RepositoryManager) InitializeDefaultRepository(ctx context.Context) error {
	rm.manifestMutex.Lock()
	defer rm.manifestMutex.Unlock()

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

	// Save to Valkey
	data, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}

	if err := rm.manifestStore.SetManifest(ctx, string(data)); err != nil {
		return fmt.Errorf("failed to save manifest: %w", err)
	}

	rm.logger.Info("Default repository initialized successfully",
		zap.String("id", defaultRepo.ID),
		zap.String("url", defaultRepo.URL))

	return nil
}

// LoadRepositories reads repository list from Valkey
func (rm *RepositoryManager) LoadRepositories(ctx context.Context) ([]Repository, error) {
	manifestData, exists, err := rm.manifestStore.GetManifest(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get repository manifest: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("repository manifest not found")
	}

	var manifest RepositoryManifest
	if err := json.Unmarshal([]byte(manifestData), &manifest); err != nil {
		return nil, fmt.Errorf("failed to unmarshal manifest: %w", err)
	}

	return manifest.Repositories, nil
}

// SyncRepository syncs a specific repository. Overlapping triggers for the same
// repository ID are skipped so two syncs never operate on the same checkout in
// parallel.
func (rm *RepositoryManager) SyncRepository(ctx context.Context, repoID string) error {
	_, err := rm.syncRepository(ctx, repoID)
	return err
}

func (rm *RepositoryManager) syncRepository(ctx context.Context, repoID string) (syncRunOutcome, error) {
	release, acquired := rm.tryAcquireRepoLock(repoID)
	if !acquired {
		rm.logger.Info("Repository sync already in progress, skipping overlapping trigger",
			zap.String("repository", repoID))
		return syncRunOutcome{Skipped: true}, nil
	}
	defer release()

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

	// Update status to syncing (preserving LastSync and TemplateCount)
	if err := rm.updateRepositoryStatus(ctx, repoID, "syncing", nil, 0, false); err != nil {
		rm.logger.Warn("Failed to update repository status", zap.Error(err))
	}

	// Get or create sync manager for this repository
	repoPath := filepath.Join(rm.basePath, repoID)
	syncManager := rm.getOrCreateSyncManager(repoID, repoPath, targetRepo.URL, targetRepo.Branch)

	// Perform sync
	summary, err := syncManager.Sync(ctx, repoID)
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
		if errors.Is(err, templatevalkey.ErrRepositoryFetch) && hadPreviousSync {
			// Offline or unreachable remote after a prior successful sync: keep
			// previously imported templates active and record staleness on the
			// existing status model (status stays "synced" without advancing
			// LastSync, while ErrorMessage explains why it is stale).
			staleMsg := fmt.Sprintf("stale: fetch failed (keeping previously synced templates): %v", err)
			if updateErr := rm.updateRepositoryStatus(ctx, repoID, "synced", &staleMsg, 0, false); updateErr != nil {
				rm.logger.Warn("Failed to update stale repository status", zap.Error(updateErr))
			}

			rm.logger.Warn("Repository sync completed (stale)",
				zap.String("repository", repoID),
				zap.String("old_commit", oldCommit),
				zap.String("new_commit", newCommit),
				zap.Int("templates_imported", 0),
				zap.Duration("duration", duration),
				zap.Error(err))

			return syncRunOutcome{Summary: summary}, fmt.Errorf("sync failed (stale): %w", err)
		}

		errorMsg := err.Error()
		if updateErr := rm.updateRepositoryStatus(ctx, repoID, "error", &errorMsg, 0, false); updateErr != nil {
			rm.logger.Warn("Failed to update error status", zap.Error(updateErr))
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

	// Update status to synced, advancing LastSync and clearing any stale/error message.
	if err := rm.updateRepositoryStatus(ctx, repoID, "synced", nil, templateCount, true); err != nil {
		rm.logger.Warn("Failed to update synced status", zap.Error(err))
	}

	rm.logger.Info("Repository sync summary",
		zap.String("repository", repoID),
		zap.String("old_commit", summary.OldCommit),
		zap.String("new_commit", summary.NewCommit),
		zap.Int("templates_imported", summary.TemplatesImported),
		zap.Bool("changed", summary.Changed),
		zap.Duration("duration", duration))

	// Notify connected agents only when the imported template set changed.
	if summary.Changed && rm.server != nil {
		rm.notifyAgents(ctx)
	}

	return syncRunOutcome{Summary: summary}, nil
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

		outcome, err := rm.syncRepository(ctx, repo.ID)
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

// DeleteRepository removes repository files and Valkey entries
func (rm *RepositoryManager) DeleteRepository(ctx context.Context, repoID string) error {
	rm.logger.Info("Deleting repository", zap.String("repository", repoID))

	release, acquired := rm.acquireRepoLock(ctx, repoID)
	if !acquired {
		return ctx.Err()
	}
	defer release()

	// Remove sync manager
	rm.syncMutex.Lock()
	delete(rm.syncManagers, repoID)
	rm.syncMutex.Unlock()

	// Delete repository directory
	repoPath := filepath.Join(rm.basePath, repoID)
	if err := os.RemoveAll(repoPath); err != nil {
		rm.logger.Warn("Failed to delete repository directory",
			zap.String("path", repoPath),
			zap.Error(err))
		// Don't fail, continue cleanup
	}

	// Note: Templates from this repository remain in Valkey
	// They will be removed during next priority resolution
	// or when another repository with same template IDs syncs

	rm.logger.Info("Repository deleted", zap.String("repository", repoID))
	return nil
}

// Helper methods

func (rm *RepositoryManager) repoLock(repoID string) chan struct{} {
	rm.syncMutex.Lock()
	defer rm.syncMutex.Unlock()

	if rm.repoLocks == nil {
		rm.repoLocks = make(map[string]chan struct{})
	}
	ch, exists := rm.repoLocks[repoID]
	if !exists {
		ch = make(chan struct{}, 1)
		rm.repoLocks[repoID] = ch
	}
	return ch
}

func (rm *RepositoryManager) tryAcquireRepoLock(repoID string) (func(), bool) {
	ch := rm.repoLock(repoID)
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, true
	default:
		return nil, false
	}
}

func (rm *RepositoryManager) acquireRepoLock(ctx context.Context, repoID string) (func(), bool) {
	ch := rm.repoLock(repoID)
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, true
	case <-ctx.Done():
		return nil, false
	}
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

func (rm *RepositoryManager) updateRepositoryStatus(
	ctx context.Context,
	repoID, status string,
	errorMsg *string,
	templateCount int,
	recordSyncSuccess bool,
) error {
	rm.manifestMutex.Lock()
	defer rm.manifestMutex.Unlock()

	manifestData, exists, err := rm.manifestStore.GetManifest(ctx)
	if err != nil {
		return fmt.Errorf("failed to get manifest: %w", err)
	}
	if !exists {
		return fmt.Errorf("repository manifest not found")
	}

	var manifest RepositoryManifest
	if err := json.Unmarshal([]byte(manifestData), &manifest); err != nil {
		return fmt.Errorf("failed to unmarshal manifest: %w", err)
	}

	// Update repository
	found := false
	now := time.Now().Format(time.RFC3339)

	for i := range manifest.Repositories {
		if manifest.Repositories[i].ID == repoID {
			manifest.Repositories[i].Status = status
			manifest.Repositories[i].ErrorMessage = errorMsg
			manifest.Repositories[i].UpdatedAt = now

			if recordSyncSuccess {
				manifest.Repositories[i].LastSync = &now
				manifest.Repositories[i].TemplateCount = templateCount
			}

			found = true
			break
		}
	}

	if !found {
		return fmt.Errorf("repository not found in manifest: %s", repoID)
	}

	manifest.UpdatedAt = now

	// Save manifest
	data, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}

	if err := rm.manifestStore.SetManifest(ctx, string(data)); err != nil {
		return fmt.Errorf("failed to save manifest: %w", err)
	}

	return nil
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

func (rm *RepositoryManager) notifyAgents(ctx context.Context) {
	if rm.server == nil {
		return
	}

	rm.logger.Info("Notifying connected agents of template updates")

	// Snapshot connected agent IDs before sending so we never hold agentsMutex
	// across SendCommandToAgent (which acquires agentsMutex.RLock internally).
	rm.server.agentsMutex.RLock()
	agentIDs := make([]string, 0, len(rm.server.agents))
	for agentID := range rm.server.agents {
		agentIDs = append(agentIDs, agentID)
	}
	rm.server.agentsMutex.RUnlock()

	notified := 0
	for _, agentID := range agentIDs {
		if err := rm.server.SendCommandToAgent(agentID, "internal:template sync"); err != nil {
			rm.logger.Error("Failed to send template sync command to agent",
				zap.String("agent_id", agentID),
				zap.Error(err))
		} else {
			notified++
		}
	}

	rm.logger.Info("Agent notification completed", zap.Int("agents_notified", notified))
}
