package valkey

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/SiriusScan/app-agent/internal/template/repository"
	"github.com/SiriusScan/app-agent/internal/template/types"
)

// DefaultGitTimeout bounds each individual git subprocess executed during sync.
const DefaultGitTimeout = 2 * time.Minute

// ErrRepositoryFetch indicates that cloning or fetching from the upstream git
// remote failed (for example, offline/network error, timeout, or unreachable
// remote). Callers can distinguish fetch errors from checkout validation or
// catalog storage failures.
var ErrRepositoryFetch = errors.New("repository fetch failed")

// SyncSummary reports the outcome of a single repository sync run.
type SyncSummary struct {
	RepoID            string
	OldCommit         string
	NewCommit         string
	TemplatesImported int
	Changed           bool
	Duration          time.Duration
}

// repositoryStorage is the set of catalog operations used by GitHub sync.
type repositoryStorage interface {
	getTemplateMetadata(ctx context.Context, templateID string) (*TemplateInfo, string, error)
	GetTemplateManifest(ctx context.Context) (*TemplateManifest, error)
	storeRepositoryTemplate(ctx context.Context, template *types.Template, content []byte, repositoryID, metadataSnapshot string) error
	UpdateTemplateManifest(ctx context.Context, manifest *TemplateManifest) error
}

// RepositoryCatalog is the exported subset of template catalog operations
// needed by GitHubSyncManager, allowing callers and tests to supply a custom
// or in-memory catalog implementation.
type RepositoryCatalog interface {
	GetTemplateMetadataSnapshot(ctx context.Context, templateID string) (*TemplateInfo, string, error)
	GetTemplateManifest(ctx context.Context) (*TemplateManifest, error)
	StoreRepositoryTemplate(ctx context.Context, template *types.Template, content []byte, repositoryID, metadataSnapshot string) error
	UpdateTemplateManifest(ctx context.Context, manifest *TemplateManifest) error
}

type catalogStorageAdapter struct {
	catalog RepositoryCatalog
}

func (a catalogStorageAdapter) getTemplateMetadata(ctx context.Context, templateID string) (*TemplateInfo, string, error) {
	return a.catalog.GetTemplateMetadataSnapshot(ctx, templateID)
}

func (a catalogStorageAdapter) GetTemplateManifest(ctx context.Context) (*TemplateManifest, error) {
	return a.catalog.GetTemplateManifest(ctx)
}

func (a catalogStorageAdapter) storeRepositoryTemplate(ctx context.Context, template *types.Template, content []byte, repositoryID, metadataSnapshot string) error {
	return a.catalog.StoreRepositoryTemplate(ctx, template, content, repositoryID, metadataSnapshot)
}

func (a catalogStorageAdapter) UpdateTemplateManifest(ctx context.Context, manifest *TemplateManifest) error {
	return a.catalog.UpdateTemplateManifest(ctx, manifest)
}

type stagedTemplate struct {
	repository.Template
	metadataSnapshot string
}

// GitHubSyncManager manages synchronization with GitHub repositories
type GitHubSyncManager struct {
	storage    repositoryStorage
	logger     *zap.Logger
	repoPath   string
	repoURL    string
	branch     string
	gitTimeout time.Duration
	lastSync   time.Time
}

// NewGitHubSyncManager creates a new GitHub sync manager
func NewGitHubSyncManager(storage *ValKeyTemplateStorage, logger *zap.Logger, repoPath, repoURL, branch string) *GitHubSyncManager {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &GitHubSyncManager{
		storage:    storage,
		logger:     logger,
		repoPath:   repoPath,
		repoURL:    repoURL,
		branch:     branch,
		gitTimeout: DefaultGitTimeout,
	}
}

// NewGitHubSyncManagerWithCatalog creates a GitHubSyncManager backed by a
// custom RepositoryCatalog implementation.
func NewGitHubSyncManagerWithCatalog(catalog RepositoryCatalog, logger *zap.Logger, repoPath, repoURL, branch string) *GitHubSyncManager {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &GitHubSyncManager{
		storage:    catalogStorageAdapter{catalog: catalog},
		logger:     logger,
		repoPath:   repoPath,
		repoURL:    repoURL,
		branch:     branch,
		gitTimeout: DefaultGitTimeout,
	}
}

// SetGitTimeout overrides the per-command git timeout (primarily for tests).
func (g *GitHubSyncManager) SetGitTimeout(timeout time.Duration) {
	g.gitTimeout = timeout
}

func (g *GitHubSyncManager) effectiveGitTimeout() time.Duration {
	if g.gitTimeout > 0 {
		return g.gitTimeout
	}
	return DefaultGitTimeout
}

// SyncFromGitHub synchronizes templates from a GitHub repository.
func (g *GitHubSyncManager) SyncFromGitHub(ctx context.Context, repoID string) error {
	_, err := g.Sync(ctx, repoID)
	return err
}

// Sync synchronizes templates from the configured git repository and returns a
// summary describing commit movement, imported count, whether the imported
// template set changed, and elapsed duration.
func (g *GitHubSyncManager) Sync(ctx context.Context, repoID string) (*SyncSummary, error) {
	start := time.Now()
	g.logger.Debug("Starting GitHub template sync",
		zap.String("repo_id", repoID),
		zap.String("repo_url", g.repoURL),
		zap.String("repo_path", g.repoPath))

	oldCommit, newCommit, err := g.ensureRepository(ctx)
	summary := &SyncSummary{
		RepoID:    repoID,
		OldCommit: oldCommit,
		NewCommit: newCommit,
		Duration:  time.Since(start),
	}
	if err != nil {
		return summary, fmt.Errorf("prepare repository %q: %w", repoID, err)
	}

	imported, changed, err := g.syncCheckoutWithStats(ctx, repoID)
	summary.TemplatesImported = imported
	summary.Changed = changed
	summary.Duration = time.Since(start)
	if err != nil {
		return summary, err
	}
	return summary, nil
}

// syncCheckout validates the complete checkout before reading or updating its catalog records.
func (g *GitHubSyncManager) syncCheckout(ctx context.Context, repoID string) error {
	_, _, err := g.syncCheckoutWithStats(ctx, repoID)
	return err
}

func (g *GitHubSyncManager) syncCheckoutWithStats(ctx context.Context, repoID string) (int, bool, error) {
	candidate, err := repository.Load(g.repoPath)
	for _, warning := range candidate.Warnings {
		g.logger.Warn("Legacy repository template validation",
			zap.String("repo_id", repoID), zap.Error(warning))
	}
	if err != nil {
		return 0, false, fmt.Errorf("validate repository %q: %w", repoID, err)
	}

	// The standard and custom records currently share their metadata and
	// version keys. Keep the active custom record when it shadows a standard ID.
	changed := false
	templates := make([]stagedTemplate, 0, len(candidate.Templates))
	for _, template := range candidate.Templates {
		id := template.Definition.ID
		metadata, snapshot, err := g.storage.getTemplateMetadata(ctx, id)
		if err != nil {
			return 0, false, fmt.Errorf("repository %q %s: check catalog metadata: %w", repoID, template.Path, err)
		}
		if metadata != nil {
			if metadata.IsCustom {
				g.logger.Debug("Custom template takes precedence over repository template",
					zap.String("repo_id", repoID), zap.String("id", id), zap.String("path", template.Path))
				continue
			}
			if owner := metadata.Metadata["repository_id"]; owner != "" && owner != repoID {
				return 0, false, fmt.Errorf("repository %q %s: template %q is owned by repository %q", repoID, template.Path, id, owner)
			}
		}
		if templateChanged(metadata, template.Definition, template.Content) {
			changed = true
		}
		templates = append(templates, stagedTemplate{Template: template, metadataSnapshot: snapshot})
	}

	manifest, err := g.storage.GetTemplateManifest(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("repository %q: read catalog manifest: %w", repoID, err)
	}
	if err := ctx.Err(); err != nil {
		return 0, false, fmt.Errorf("repository %q: %w", repoID, err)
	}
	if manifest.Statistics.StandardTemplates != len(templates) {
		changed = true
	}

	// Publish the exact buffers read and checked above.
	for _, template := range templates {
		if err := g.storage.storeRepositoryTemplate(ctx, template.Definition, template.Content, repoID, template.metadataSnapshot); err != nil {
			return 0, false, fmt.Errorf("repository %q %s: store template: %w", repoID, template.Path, err)
		}
	}

	now := time.Now()
	manifest.Version = candidate.RepositoryVersion
	manifest.LastSync = now
	manifest.Statistics = repositoryStatistics(templates, manifest.Statistics.CustomTemplates)
	if err := g.storage.UpdateTemplateManifest(ctx, manifest); err != nil {
		return 0, false, fmt.Errorf("repository %q: update catalog manifest: %w", repoID, err)
	}

	g.lastSync = now
	g.logger.Debug("GitHub template sync completed",
		zap.String("repo_id", repoID),
		zap.Int("processed", len(templates)),
		zap.Bool("changed", changed),
		zap.Time("last_sync", g.lastSync))

	return len(templates), changed, nil
}

func templateChanged(existing *TemplateInfo, def *types.Template, content []byte) bool {
	if existing == nil {
		return true
	}
	sum := sha256.Sum256(content)
	checksum := fmt.Sprintf("sha256:%x", sum)
	if existing.Checksum != checksum {
		return true
	}
	if existing.Version != def.Info.Version ||
		existing.Severity != string(def.Info.Severity) ||
		existing.Author != def.Info.Author {
		return true
	}
	return false
}

func repositoryStatistics(templates []stagedTemplate, customCount int) TemplateStatistics {
	stats := TemplateStatistics{
		TotalTemplates:    len(templates) + customCount,
		StandardTemplates: len(templates),
		CustomTemplates:   customCount,
		ByType:            make(map[string]int),
		ByPlatform:        make(map[string]int),
		BySeverity:        make(map[string]int),
	}
	for _, template := range templates {
		stats.ByType[template.Manifest.DetectionType]++
		for _, platform := range template.Manifest.Platforms {
			stats.ByPlatform[platform]++
		}
		stats.BySeverity[template.Manifest.Severity]++
	}
	return stats
}

// ensureRepository clones or updates the repository checkout.
// On existing checkouts it fetches origin <branch> first so offline/network
// failures leave the local working tree untouched and are distinguishable via
// ErrRepositoryFetch. Checkouts that cannot fast-forward cleanly (force-push,
// detached HEAD, wrong branch, or local modifications) recover via
// git reset --hard FETCH_HEAD and git clean -fd.
func (g *GitHubSyncManager) ensureRepository(ctx context.Context) (string, string, error) {
	if err := os.MkdirAll(filepath.Dir(g.repoPath), 0755); err != nil {
		return "", "", fmt.Errorf("failed to create repository directory: %w", err)
	}

	branch := strings.TrimSpace(g.branch)
	if branch == "" {
		branch = "main"
	}

	if _, err := os.Stat(filepath.Join(g.repoPath, ".git")); os.IsNotExist(err) {
		if _, statErr := os.Stat(g.repoPath); statErr == nil {
			if rmErr := os.RemoveAll(g.repoPath); rmErr != nil {
				return "", "", fmt.Errorf("remove incomplete repository directory: %w", rmErr)
			}
		}

		g.logger.Debug("Cloning repository",
			zap.String("url", g.repoURL),
			zap.String("branch", branch))
		if output, err := g.runGit(ctx, "", "clone", "--branch", branch, g.repoURL, g.repoPath); err != nil {
			return "", "", fmt.Errorf("%w: clone %s (branch %s): %s: %w",
				ErrRepositoryFetch, g.repoURL, branch, strings.TrimSpace(string(output)), err)
		}
		return "", g.headCommit(ctx), nil
	}

	oldCommit := g.headCommit(ctx)

	// Keep origin remote URL aligned with configured repository URL.
	if g.repoURL != "" {
		if currentURL, err := g.runGit(ctx, g.repoPath, "remote", "get-url", "origin"); err == nil {
			if strings.TrimSpace(string(currentURL)) != g.repoURL {
				if output, setErr := g.runGit(ctx, g.repoPath, "remote", "set-url", "origin", g.repoURL); setErr != nil {
					return oldCommit, oldCommit, fmt.Errorf("update origin remote URL: %s: %w", strings.TrimSpace(string(output)), setErr)
				}
			}
		}
	}

	g.logger.Debug("Fetching repository updates",
		zap.String("path", g.repoPath),
		zap.String("branch", branch))
	if output, err := g.runGit(ctx, g.repoPath, "fetch", "origin", branch); err != nil {
		return oldCommit, oldCommit, fmt.Errorf("%w: fetch origin %s: %s: %w",
			ErrRepositoryFetch, branch, strings.TrimSpace(string(output)), err)
	}

	// Attempt a clean fast-forward only when attached to the target branch with
	// a clean working tree. Otherwise (or if fast-forward fails due to upstream
	// force-push / diverged history), recover via hard reset to FETCH_HEAD.
	resetReason := ""
	currentBranchOut, branchErr := g.runGit(ctx, g.repoPath, "symbolic-ref", "-q", "--short", "HEAD")
	if branchErr != nil || strings.TrimSpace(string(currentBranchOut)) != branch {
		resetReason = "detached HEAD or non-target branch"
	} else {
		statusOut, statusErr := g.runGit(ctx, g.repoPath, "status", "--porcelain")
		if statusErr != nil || strings.TrimSpace(string(statusOut)) != "" {
			resetReason = "local working tree modifications"
		}
	}

	if resetReason == "" {
		if _, ffErr := g.runGit(ctx, g.repoPath, "merge", "--ff-only", "FETCH_HEAD"); ffErr == nil {
			return oldCommit, g.headCommit(ctx), nil
		}
		resetReason = "non-fast-forward upstream history"
	}

	g.logger.Warn("Recovering local repository checkout with hard reset to FETCH_HEAD",
		zap.String("path", g.repoPath),
		zap.String("branch", branch),
		zap.String("reason", resetReason))

	if output, err := g.runGit(ctx, g.repoPath, "reset", "--hard", "FETCH_HEAD"); err != nil {
		return oldCommit, oldCommit, fmt.Errorf("reset repository to FETCH_HEAD: %s: %w", strings.TrimSpace(string(output)), err)
	}
	if output, err := g.runGit(ctx, g.repoPath, "clean", "-fd"); err != nil {
		return oldCommit, oldCommit, fmt.Errorf("clean untracked files in repository: %s: %w", strings.TrimSpace(string(output)), err)
	}
	if output, err := g.runGit(ctx, g.repoPath, "checkout", "-B", branch, "FETCH_HEAD"); err != nil {
		return oldCommit, oldCommit, fmt.Errorf("align branch %s to FETCH_HEAD: %s: %w", branch, strings.TrimSpace(string(output)), err)
	}

	return oldCommit, g.headCommit(ctx), nil
}

func (g *GitHubSyncManager) headCommit(ctx context.Context) string {
	out, err := g.runGit(ctx, g.repoPath, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (g *GitHubSyncManager) runGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	gitCtx, cancel := context.WithTimeout(ctx, g.effectiveGitTimeout())
	defer cancel()

	cmd := exec.CommandContext(gitCtx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = withEnv(os.Environ(), "GIT_TERMINAL_PROMPT", "0")
	return cmd.CombinedOutput()
}

func withEnv(env []string, key, value string) []string {
	prefix := key + "="
	filtered := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered, prefix+value)
}

// GetLastSyncTime returns the last sync time
func (g *GitHubSyncManager) GetLastSyncTime() time.Time {
	return g.lastSync
}

// IsSyncNeeded checks if a sync is needed based on time interval
func (g *GitHubSyncManager) IsSyncNeeded(interval time.Duration) bool {
	return time.Since(g.lastSync) > interval
}

// StartPeriodicSync starts a periodic sync goroutine
// Note: This method is deprecated in favor of RepositoryManager.StartPeriodicSync
// and queue-based sync triggered by the server.
func (g *GitHubSyncManager) StartPeriodicSync(ctx context.Context, interval time.Duration, repoID string) {
	g.logger.Info("Starting periodic GitHub sync",
		zap.Duration("interval", interval),
		zap.String("repo_id", repoID))

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Initial sync
	if err := g.SyncFromGitHub(ctx, repoID); err != nil {
		g.logger.Error("Initial GitHub sync failed", zap.Error(err))
	}

	// Periodic sync
	for {
		select {
		case <-ctx.Done():
			g.logger.Info("Periodic GitHub sync stopped")
			return
		case <-ticker.C:
			if err := g.SyncFromGitHub(ctx, repoID); err != nil {
				g.logger.Error("Periodic GitHub sync failed", zap.Error(err))
			}
		}
	}
}
