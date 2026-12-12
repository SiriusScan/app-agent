package valkey

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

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

// ErrSyncAborted indicates a pre-publish check aborted publication (for example
// because the repository was disabled or deleted while a fetch was in flight).
var ErrSyncAborted = errors.New("repository sync aborted before publish")

var (
	validRepositoryIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	validSCPRemotePattern    = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9][A-Za-z0-9._-]*:.+$`)
)

// ValidateRepositoryID ensures a repository ID is a single safe path component
// matching ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$ and never "." or "..".
func ValidateRepositoryID(id string) error {
	if id == "" || id == "." || id == ".." {
		return fmt.Errorf("invalid repository id %q", id)
	}
	if strings.ContainsAny(id, `/\`) || !validRepositoryIDPattern.MatchString(id) {
		return fmt.Errorf("invalid repository id %q: must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$", id)
	}
	return nil
}

// ValidateRepositoryURL validates a git repository URL against the allowed
// transports (https, ssh including scp-like git@host:path, and file) and
// rejects option/remote-helper injection payloads.
func ValidateRepositoryURL(rawURL string) error {
	if rawURL == "" {
		return fmt.Errorf("repository URL is required")
	}
	if strings.HasPrefix(rawURL, "-") {
		return fmt.Errorf("invalid repository URL %q: must not start with '-'", rawURL)
	}
	if strings.Contains(rawURL, "::") {
		return fmt.Errorf("invalid repository URL %q: must not contain '::'", rawURL)
	}
	for _, r := range rawURL {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return fmt.Errorf("invalid repository URL %q: must not contain whitespace or control characters", rawURL)
		}
	}

	if strings.Contains(rawURL, "://") {
		parsed, err := url.Parse(rawURL)
		if err != nil {
			return fmt.Errorf("invalid repository URL %q: %w", rawURL, err)
		}
		switch parsed.Scheme {
		case "https", "ssh":
			if parsed.Host == "" {
				return fmt.Errorf("invalid repository URL %q: %s URL requires a host", rawURL, parsed.Scheme)
			}
			return nil
		case "file":
			if parsed.Path == "" {
				return fmt.Errorf("invalid repository URL %q: file URL requires a path", rawURL)
			}
			return nil
		default:
			return fmt.Errorf("unsupported repository URL scheme %q: allowed schemes are https, ssh, and file", parsed.Scheme)
		}
	}

	if validSCPRemotePattern.MatchString(rawURL) {
		return nil
	}

	return fmt.Errorf("invalid repository URL %q: must use https://, ssh://, scp-like user@host:path, or file://", rawURL)
}

// ValidateBranchName validates a git branch name using git check-ref-format
// --branch equivalent rules and rejects option injection payloads.
func ValidateBranchName(branch string) error {
	if branch == "" {
		return fmt.Errorf("branch name is required")
	}
	if len(branch) > 255 {
		return fmt.Errorf("invalid branch name: exceeds 255 bytes")
	}
	if strings.HasPrefix(branch, "-") {
		return fmt.Errorf("invalid branch name %q: must not start with '-'", branch)
	}
	if branch == "@" {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if strings.Contains(branch, "..") || strings.Contains(branch, "@{") || strings.Contains(branch, "//") || strings.Contains(branch, "::") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	for _, r := range branch {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return fmt.Errorf("invalid branch name %q: must not contain whitespace or control characters", branch)
		}
		switch r {
		case '~', '^', ':', '?', '*', '[', '\\':
			return fmt.Errorf("invalid branch name %q: contains forbidden character %q", branch, r)
		}
	}

	for _, part := range strings.Split(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return fmt.Errorf("invalid branch name %q: invalid ref component %q", branch, part)
		}
	}

	return nil
}

// ResolveSafeCheckoutPath validates repoID and resolves its checkout path
// directly under the symlink-resolved reposRoot. It refuses if the checkout
// path itself is a symlink or escapes reposRoot.
func ResolveSafeCheckoutPath(reposRoot, repoID string) (string, string, error) {
	if err := ValidateRepositoryID(repoID); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(reposRoot) == "" {
		return "", "", fmt.Errorf("repository base path is required")
	}
	if err := os.MkdirAll(reposRoot, 0o755); err != nil {
		return "", "", fmt.Errorf("create repositories root: %w", err)
	}
	absRoot, err := filepath.Abs(reposRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolve repositories root: %w", err)
	}
	root, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", fmt.Errorf("eval symlinks for repositories root: %w", err)
	}

	checkout := filepath.Join(root, repoID)
	if filepath.Dir(checkout) != root || filepath.Base(checkout) != repoID {
		return "", "", fmt.Errorf("checkout path %q escapes repositories root %q", checkout, root)
	}

	if fi, err := os.Lstat(checkout); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("refusing symlink checkout path %q", checkout)
		}
		if !fi.IsDir() {
			return "", "", fmt.Errorf("checkout path %q is not a directory", checkout)
		}
		resolved, err := filepath.EvalSymlinks(checkout)
		if err != nil {
			return "", "", fmt.Errorf("eval symlinks for checkout %q: %w", checkout, err)
		}
		if resolved != checkout {
			return "", "", fmt.Errorf("checkout path %q resolves outside root to %q", checkout, resolved)
		}
	} else if !os.IsNotExist(err) {
		return "", "", fmt.Errorf("stat checkout path %q: %w", checkout, err)
	}

	return root, checkout, nil
}

// safeRemoveDirectChildDir removes target only after verifying it is a real
// (non-symlink) directory directly inside resolvedRoot.
func safeRemoveDirectChildDir(resolvedRoot, target string) error {
	if resolvedRoot == "" || target == "" {
		return fmt.Errorf("refusing to remove empty path")
	}
	if filepath.Dir(target) != resolvedRoot {
		return fmt.Errorf("refusing to remove %q outside root %q", target, resolvedRoot)
	}
	fi, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("refusing to remove non-directory or symlink %q", target)
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	if resolved != target {
		return fmt.Errorf("refusing to remove redirected path %q -> %q", target, resolved)
	}
	return os.RemoveAll(target)
}

// SyncSummary reports the outcome of a single repository sync run.
type SyncSummary struct {
	RepoID            string
	OldCommit         string
	NewCommit         string
	TemplatesImported int
	TemplatesPruned   int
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

// repositoryPruner is an optional capability on repositoryStorage that safely
// prunes withdrawn templates owned by a repository using CAS metadata fencing.
type repositoryPruner interface {
	listOwnedRepositoryTemplates(ctx context.Context, repositoryID string) ([]OwnedTemplateSnapshot, error)
	deleteRepositoryTemplate(ctx context.Context, templateID, metadataSnapshot string) (bool, error)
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

// RepositoryCatalogPruner is an optional extension of RepositoryCatalog for
// pruning withdrawn repository-owned templates.
type RepositoryCatalogPruner interface {
	ListOwnedRepositoryTemplates(ctx context.Context, repositoryID string) ([]OwnedTemplateSnapshot, error)
	DeleteRepositoryTemplate(ctx context.Context, templateID, metadataSnapshot string) (bool, error)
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

func (a catalogStorageAdapter) listOwnedRepositoryTemplates(ctx context.Context, repositoryID string) ([]OwnedTemplateSnapshot, error) {
	pruner, ok := a.catalog.(RepositoryCatalogPruner)
	if !ok {
		return nil, nil
	}
	return pruner.ListOwnedRepositoryTemplates(ctx, repositoryID)
}

func (a catalogStorageAdapter) deleteRepositoryTemplate(ctx context.Context, templateID, metadataSnapshot string) (bool, error) {
	pruner, ok := a.catalog.(RepositoryCatalogPruner)
	if !ok {
		return false, nil
	}
	return pruner.DeleteRepositoryTemplate(ctx, templateID, metadataSnapshot)
}

type stagedTemplate struct {
	repository.Template
	metadataSnapshot string
}

// GitHubSyncManager manages synchronization with GitHub repositories
type GitHubSyncManager struct {
	storage    repositoryStorage
	logger     *zap.Logger
	reposRoot  string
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
		reposRoot:  filepath.Dir(repoPath),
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
		reposRoot:  filepath.Dir(repoPath),
		repoPath:   repoPath,
		repoURL:    repoURL,
		branch:     branch,
		gitTimeout: DefaultGitTimeout,
	}
}

// SetReposRoot sets the expected repositories root directory that repoPath must
// reside directly inside.
func (g *GitHubSyncManager) SetReposRoot(root string) {
	g.reposRoot = root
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
// summary describing commit movement, imported/pruned counts, whether this
// repository's imported template set changed, and elapsed duration.
func (g *GitHubSyncManager) Sync(ctx context.Context, repoID string) (*SyncSummary, error) {
	return g.SyncWithPrePublishCheck(ctx, repoID, nil)
}

// SyncWithPrePublishCheck behaves like Sync but invokes prePublishCheck after
// fetching and validating the checkout and immediately before writing templates
// to the catalog. If prePublishCheck returns an error, publication is aborted.
func (g *GitHubSyncManager) SyncWithPrePublishCheck(
	ctx context.Context,
	repoID string,
	prePublishCheck func(context.Context) error,
) (*SyncSummary, error) {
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

	imported, pruned, changed, err := g.syncCheckoutWithStats(ctx, repoID, prePublishCheck)
	summary.TemplatesImported = imported
	summary.TemplatesPruned = pruned
	summary.Changed = changed
	summary.Duration = time.Since(start)
	if err != nil {
		return summary, err
	}
	return summary, nil
}

// syncCheckout validates the complete checkout before reading or updating its catalog records.
func (g *GitHubSyncManager) syncCheckout(ctx context.Context, repoID string) error {
	_, _, _, err := g.syncCheckoutWithStats(ctx, repoID, nil)
	return err
}

func (g *GitHubSyncManager) syncCheckoutWithStats(
	ctx context.Context,
	repoID string,
	prePublishCheck func(context.Context) error,
) (int, int, bool, error) {
	candidate, err := repository.Load(g.repoPath)
	for _, warning := range candidate.Warnings {
		g.logger.Warn("Legacy repository template validation",
			zap.String("repo_id", repoID), zap.Error(warning))
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("validate repository %q: %w", repoID, err)
	}

	// The standard and custom records currently share their metadata and
	// version keys. Keep the active custom record when it shadows a standard ID.
	changed := false
	candidateIDs := make(map[string]struct{}, len(candidate.Templates))
	templates := make([]stagedTemplate, 0, len(candidate.Templates))
	for _, template := range candidate.Templates {
		id := template.Definition.ID
		candidateIDs[id] = struct{}{}
		metadata, snapshot, err := g.storage.getTemplateMetadata(ctx, id)
		if err != nil {
			return 0, 0, false, fmt.Errorf("repository %q %s: check catalog metadata: %w", repoID, template.Path, err)
		}
		if metadata != nil {
			if metadata.IsCustom {
				g.logger.Debug("Custom template takes precedence over repository template",
					zap.String("repo_id", repoID), zap.String("id", id), zap.String("path", template.Path))
				continue
			}
			if owner := metadata.Metadata["repository_id"]; owner != "" && owner != repoID {
				return 0, 0, false, fmt.Errorf("repository %q %s: template %q is owned by repository %q", repoID, template.Path, id, owner)
			}
		}
		if templateChanged(metadata, template.Definition, template.Content) {
			changed = true
		}
		templates = append(templates, stagedTemplate{Template: template, metadataSnapshot: snapshot})
	}

	// Snapshot currently owned templates for this repository so any withdrawn
	// templates can be pruned safely after the new set is committed.
	var staleOwned []OwnedTemplateSnapshot
	if pruner, ok := g.storage.(repositoryPruner); ok && repoID != "" {
		owned, err := pruner.listOwnedRepositoryTemplates(ctx, repoID)
		if err != nil {
			return 0, 0, false, fmt.Errorf("repository %q: list owned templates: %w", repoID, err)
		}
		for _, item := range owned {
			if _, present := candidateIDs[item.ID]; !present {
				staleOwned = append(staleOwned, item)
			}
		}
	}

	manifest, err := g.storage.GetTemplateManifest(ctx)
	if err != nil {
		return 0, 0, false, fmt.Errorf("repository %q: read catalog manifest: %w", repoID, err)
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, false, fmt.Errorf("repository %q: %w", repoID, err)
	}
	if prePublishCheck != nil {
		if err := prePublishCheck(ctx); err != nil {
			return 0, 0, false, err
		}
	}

	// Publish the exact buffers read and checked above.
	for _, template := range templates {
		if err := g.storage.storeRepositoryTemplate(ctx, template.Definition, template.Content, repoID, template.metadataSnapshot); err != nil {
			return 0, 0, false, fmt.Errorf("repository %q %s: store template: %w", repoID, template.Path, err)
		}
	}

	// Safely prune templates that were owned exclusively by this repository and
	// are no longer present in the validated checkout.
	pruned := 0
	if pruner, ok := g.storage.(repositoryPruner); ok && len(staleOwned) > 0 {
		for _, item := range staleOwned {
			deleted, err := pruner.deleteRepositoryTemplate(ctx, item.ID, item.MetadataSnapshot)
			if err != nil {
				return 0, pruned, changed, fmt.Errorf("repository %q: prune template %q: %w", repoID, item.ID, err)
			}
			if deleted {
				pruned++
				changed = true
			}
		}
	}

	now := time.Now()
	manifest.Version = candidate.RepositoryVersion
	manifest.LastSync = now
	manifest.Statistics = repositoryStatistics(templates, manifest.Statistics.CustomTemplates)
	if err := g.storage.UpdateTemplateManifest(ctx, manifest); err != nil {
		return 0, pruned, changed, fmt.Errorf("repository %q: update catalog manifest: %w", repoID, err)
	}

	g.lastSync = now
	g.logger.Debug("GitHub template sync completed",
		zap.String("repo_id", repoID),
		zap.Int("processed", len(templates)),
		zap.Int("pruned", pruned),
		zap.Bool("changed", changed),
		zap.Time("last_sync", g.lastSync))

	return len(templates), pruned, changed, nil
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

// ensureRepository validates URL/branch/checkout ownership and either clones a
// fresh checkout or fetches the exact branch ref and resets hard to FETCH_HEAD.
func (g *GitHubSyncManager) ensureRepository(ctx context.Context) (string, string, error) {
	if err := ValidateRepositoryURL(g.repoURL); err != nil {
		return "", "", err
	}

	branch := strings.TrimSpace(g.branch)
	if branch == "" {
		branch = "main"
	}
	if err := ValidateBranchName(branch); err != nil {
		return "", "", err
	}

	reposRoot := g.reposRoot
	if reposRoot == "" {
		reposRoot = filepath.Dir(g.repoPath)
	}
	repoDirName := filepath.Base(g.repoPath)
	root, checkoutPath, err := ResolveSafeCheckoutPath(reposRoot, repoDirName)
	if err != nil {
		return "", "", err
	}
	if absPath, absErr := filepath.Abs(g.repoPath); absErr == nil {
		// Ensure caller did not pass a path outside reposRoot.
		parentEval, pErr := filepath.EvalSymlinks(filepath.Dir(absPath))
		if pErr != nil || parentEval != root {
			return "", "", fmt.Errorf("checkout path %q is not directly inside repositories root %q", g.repoPath, root)
		}
	}
	g.repoPath = checkoutPath

	// Check if an existing directory is present and owned by this server/URL.
	_, statErr := os.Lstat(checkoutPath)
	if os.IsNotExist(statErr) {
		return g.cloneFreshCheckout(ctx, root, checkoutPath, branch)
	}
	if statErr != nil {
		return "", "", fmt.Errorf("stat checkout path %q: %w", checkoutPath, statErr)
	}

	if !g.isOwnedCheckout(ctx, checkoutPath) {
		g.logger.Warn("Existing checkout is not owned by this repository configuration; re-cloning into a fresh directory",
			zap.String("path", checkoutPath),
			zap.String("url", g.repoURL))
		return g.cloneFreshCheckout(ctx, root, checkoutPath, branch)
	}

	oldCommit := g.headCommit(ctx, checkoutPath)

	g.logger.Debug("Fetching repository updates",
		zap.String("path", checkoutPath),
		zap.String("branch", branch))
	if output, err := g.runGit(ctx, checkoutPath, checkoutPath, "fetch", "--no-tags", "--no-recurse-submodules", "--", "origin", "refs/heads/"+branch); err != nil {
		return oldCommit, oldCommit, fmt.Errorf("%w: fetch origin %s: %s: %w",
			ErrRepositoryFetch, branch, strings.TrimSpace(string(output)), err)
	}

	fetchHead, err := g.revParse(ctx, checkoutPath, "FETCH_HEAD")
	if err != nil {
		return oldCommit, oldCommit, fmt.Errorf("resolve FETCH_HEAD: %w", err)
	}

	// Always reset hard to FETCH_HEAD and clean untracked files so force-pushes
	// (including rewinding to an ancestor), detached HEADs, and local
	// modifications all converge deterministically to the fetched commit.
	if output, err := g.runGit(ctx, checkoutPath, checkoutPath, "reset", "--hard", "FETCH_HEAD", "--"); err != nil {
		return oldCommit, oldCommit, fmt.Errorf("reset repository to FETCH_HEAD: %s: %w", strings.TrimSpace(string(output)), err)
	}
	if output, err := g.runGit(ctx, checkoutPath, checkoutPath, "clean", "-fd"); err != nil {
		return oldCommit, oldCommit, fmt.Errorf("clean untracked files in repository: %s: %w", strings.TrimSpace(string(output)), err)
	}
	if output, err := g.runGit(ctx, checkoutPath, checkoutPath, "checkout", "-B", branch, "FETCH_HEAD", "--"); err != nil {
		return oldCommit, oldCommit, fmt.Errorf("align branch %s to FETCH_HEAD: %s: %w", branch, strings.TrimSpace(string(output)), err)
	}

	newCommit, err := g.revParse(ctx, checkoutPath, "HEAD")
	if err != nil {
		return oldCommit, oldCommit, fmt.Errorf("resolve HEAD after reset: %w", err)
	}
	if newCommit != fetchHead {
		return oldCommit, newCommit, fmt.Errorf("checkout HEAD %s does not match FETCH_HEAD %s", newCommit, fetchHead)
	}

	return oldCommit, newCommit, nil
}

// isOwnedCheckout returns true only when checkoutPath contains a real (non-symlink)
// .git directory directly inside checkoutPath whose remote.origin.url matches g.repoURL.
func (g *GitHubSyncManager) isOwnedCheckout(ctx context.Context, checkoutPath string) bool {
	gitDir := filepath.Join(checkoutPath, ".git")
	fi, err := os.Lstat(gitDir)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	bare, err := g.runGit(ctx, checkoutPath, checkoutPath, "rev-parse", "--is-bare-repository")
	if err != nil || strings.TrimSpace(string(bare)) != "false" {
		return false
	}
	for _, check := range []struct{ flag, path string }{
		{"--show-toplevel", checkoutPath},
		{"--absolute-git-dir", gitDir},
	} {
		out, err := g.runGit(ctx, checkoutPath, checkoutPath, "rev-parse", check.flag)
		if err != nil {
			return false
		}
		actual, actualErr := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
		expected, expectedErr := filepath.EvalSymlinks(check.path)
		if actualErr != nil || expectedErr != nil || actual != expected {
			return false
		}
	}
	out, err := g.runGit(ctx, checkoutPath, checkoutPath, "config", "--get", "remote.origin.url")
	return err == nil && normalizeOriginURL(string(out)) == normalizeOriginURL(g.repoURL)
}

func normalizeOriginURL(url string) string {
	return strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(url), "/"), ".git")
}

// cloneFreshCheckout clones into a temporary staging directory directly under
// resolvedRoot and atomically swaps it into checkoutPath once cloning succeeds.
func (g *GitHubSyncManager) cloneFreshCheckout(ctx context.Context, resolvedRoot, checkoutPath, branch string) (string, string, error) {
	stagingParent, err := os.MkdirTemp(resolvedRoot, ".clone-*")
	if err != nil {
		return "", "", fmt.Errorf("create clone staging directory: %w", err)
	}
	backupPath := filepath.Join(stagingParent, "previous")
	activated := false
	defer func() {
		// If restoration failed, retain the previous checkout for recovery.
		if _, err := os.Lstat(backupPath); activated || os.IsNotExist(err) {
			_ = safeRemoveDirectChildDir(resolvedRoot, stagingParent)
		}
	}()

	stagingCheckout := filepath.Join(stagingParent, "checkout")
	g.logger.Debug("Cloning repository",
		zap.String("url", g.repoURL),
		zap.String("branch", branch))
	if output, err := g.runGit(ctx, "", stagingCheckout, "clone", "--branch", branch, "--no-recurse-submodules", "--", g.repoURL, stagingCheckout); err != nil {
		return "", "", fmt.Errorf("%w: clone %s (branch %s): %s: %w",
			ErrRepositoryFetch, g.repoURL, branch, strings.TrimSpace(string(output)), err)
	}

	head, err := g.runGit(ctx, stagingCheckout, stagingCheckout, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || strings.TrimSpace(string(head)) != "refs/heads/"+branch {
		return "", "", fmt.Errorf("%w: clone %s did not check out branch refs/heads/%s", ErrRepositoryFetch, g.repoURL, branch)
	}
	newCommit, err := g.revParse(ctx, stagingCheckout, "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("resolve cloned HEAD: %w", err)
	}

	if err := swapStagedCheckout(resolvedRoot, checkoutPath, stagingCheckout, backupPath); err != nil {
		return "", "", err
	}
	activated = true
	return "", newCommit, nil
}

func swapStagedCheckout(resolvedRoot, checkoutPath, stagingCheckout, backupPath string) error {
	root, target, err := ResolveSafeCheckoutPath(resolvedRoot, filepath.Base(checkoutPath))
	if err != nil {
		return err
	}
	if root != resolvedRoot || target != checkoutPath {
		return fmt.Errorf("refusing to replace checkout %q outside root %q", checkoutPath, resolvedRoot)
	}
	hasBackup := false
	if err := os.Rename(checkoutPath, backupPath); err == nil {
		hasBackup = true
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("back up existing checkout %q: %w", checkoutPath, err)
	}

	if err := os.Rename(stagingCheckout, checkoutPath); err != nil {
		activateErr := fmt.Errorf("activate cloned checkout %q: %w", checkoutPath, err)
		if hasBackup {
			if restoreErr := os.Rename(backupPath, checkoutPath); restoreErr != nil {
				return errors.Join(activateErr, fmt.Errorf("restore checkout from %q: %w", backupPath, restoreErr))
			}
		}
		return activateErr
	}
	return nil
}

func (g *GitHubSyncManager) headCommit(ctx context.Context, checkoutPath string) string {
	commit, err := g.revParse(ctx, checkoutPath, "HEAD")
	if err != nil {
		return ""
	}
	return commit
}

func (g *GitHubSyncManager) revParse(ctx context.Context, checkoutPath, rev string) (string, error) {
	out, err := g.runGit(ctx, checkoutPath, checkoutPath, "rev-parse", "--verify", rev)
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.TrimSpace(string(out)), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (g *GitHubSyncManager) runGit(ctx context.Context, dir, safeDir string, args ...string) ([]byte, error) {
	gitCtx, cancel := context.WithTimeout(ctx, g.effectiveGitTimeout())
	defer cancel()

	gitArgs := make([]string, 0, len(args)+8)
	gitArgs = append(gitArgs,
		"-c", "protocol.ext.allow=never",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
	)
	if safeDir != "" {
		gitArgs = append(gitArgs, "-c", "safe.directory="+safeDir)
	}
	gitArgs = append(gitArgs, args...)

	cmd := exec.CommandContext(gitCtx, "git", gitArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES":
			return true
		}
		return false
	})
	env = withEnv(env, "GIT_TERMINAL_PROMPT", "0")
	env = withEnv(env, "GIT_ALLOW_PROTOCOL", "https:ssh:file")
	cmd.Env = env
	configureGitCommand(cmd)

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
