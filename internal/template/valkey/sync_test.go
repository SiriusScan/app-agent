package valkey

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
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/SiriusScan/app-agent/internal/template/repository"
	"github.com/SiriusScan/app-agent/internal/template/types"
)

func TestSyncCheckoutRejectsIncompleteOrInvalidCandidateBeforeStorage(t *testing.T) {
	for _, name := range []string{"missing file", "unknown second step"} {
		t.Run(name, func(t *testing.T) {
			second := fixtureTemplate("SECOND")
			if name == "unknown second step" {
				second += "    - type: nonexistent\n"
			}
			directory := writeSyncCheckout(t, map[string]string{
				"a.yaml":       fixtureTemplate("FIRST"),
				"nested/b.yml": second,
			})
			if name == "missing file" {
				if err := os.Remove(filepath.Join(directory, "templates", "nested", "b.yml")); err != nil {
					t.Fatal(err)
				}
			}
			_, offlineErr := repository.Load(directory)
			if offlineErr == nil {
				t.Fatal("expected offline validation to fail")
			}

			storage := &fixtureCatalog{}
			lastGood := time.Unix(10, 0)
			manager := &GitHubSyncManager{storage: storage, logger: zap.NewNop(), repoPath: directory, lastSync: lastGood}
			err := manager.syncCheckout(context.Background(), "fixture")
			if err == nil || !strings.Contains(err.Error(), `validate repository "fixture": `+offlineErr.Error()) {
				t.Fatalf("expected the offline diagnostics, got %v", err)
			}
			if len(storage.metadataReads) != 0 || storage.manifestReads != 0 || len(storage.contents) != 0 || storage.manifestWrites != 0 {
				t.Fatalf("invalid checkout accessed the catalog: %+v", storage)
			}
			if !manager.GetLastSyncTime().Equal(lastGood) {
				t.Fatalf("last successful sync changed: %v", manager.GetLastSyncTime())
			}
		})
	}
}

func TestSyncCheckoutUsesValidatedBytes(t *testing.T) {
	const name = "nested/check.yml"
	original := fixtureTemplate("CHECK")
	directory := writeSyncCheckout(t, map[string]string{name: original})
	storage := &fixtureCatalog{
		onManifestRead: func() {
			writeSyncFixture(t, directory, "templates/"+name, []byte("changed after validation"))
		},
	}
	manager := &GitHubSyncManager{storage: storage, logger: zap.NewNop(), repoPath: directory}

	if err := manager.syncCheckout(context.Background(), "fixture"); err != nil {
		t.Fatal(err)
	}
	if storage.contents["CHECK"] != original {
		t.Fatalf("wrong catalog bytes: %q", storage.contents["CHECK"])
	}
	if storage.manifestWrites != 1 || storage.manifest.Version != "fixture-version" ||
		storage.manifest.Statistics.StandardTemplates != 1 || storage.manifest.Statistics.ByType["file-content"] != 1 {
		t.Fatalf("unexpected manifest result: %+v", storage.manifest)
	}
	if manager.GetLastSyncTime().IsZero() {
		t.Fatal("last successful sync was not recorded")
	}
}

func TestSyncCheckoutPreservesCustomPrecedence(t *testing.T) {
	directory := writeSyncCheckout(t, map[string]string{
		"a.yaml": fixtureTemplate("CUSTOM"), "b.yaml": fixtureTemplate("STANDARD"),
	})
	storage := &fixtureCatalog{
		metadata: map[string]*TemplateInfo{"CUSTOM": {ID: "CUSTOM", IsCustom: true}},
		manifest: TemplateManifest{Statistics: TemplateStatistics{CustomTemplates: 1}},
	}
	manager := &GitHubSyncManager{storage: storage, logger: zap.NewNop(), repoPath: directory}

	if err := manager.syncCheckout(context.Background(), "fixture"); err != nil {
		t.Fatal(err)
	}
	if len(storage.contents) != 1 || storage.contents["STANDARD"] != fixtureTemplate("STANDARD") {
		t.Fatalf("unexpected writes: %v", storage.contents)
	}
	stats := storage.manifest.Statistics
	if stats.CustomTemplates != 1 || stats.StandardTemplates != 1 || stats.TotalTemplates != 2 {
		t.Fatalf("unexpected counts: %+v", stats)
	}
}

func TestSyncCheckoutPreflightsOwnership(t *testing.T) {
	directory := writeSyncCheckout(t, map[string]string{
		"a.yaml": fixtureTemplate("FIRST"), "b.yaml": fixtureTemplate("SECOND"),
	})
	storage := &fixtureCatalog{
		metadata: map[string]*TemplateInfo{
			"SECOND": {ID: "SECOND", Metadata: map[string]string{"repository_id": "another-repo"}},
		},
	}
	manager := &GitHubSyncManager{storage: storage, logger: zap.NewNop(), repoPath: directory}

	err := manager.syncCheckout(context.Background(), "fixture")
	if err == nil || !strings.Contains(err.Error(), `templates/b.yaml: template "SECOND" is owned by repository "another-repo"`) {
		t.Fatalf("expected ownership diagnostics, got %v", err)
	}
	if len(storage.contents) != 0 || storage.manifestWrites != 0 {
		t.Fatalf("ownership conflict reached publication: %+v", storage)
	}
}

func TestSyncCheckoutFencesConcurrentCustomWrite(t *testing.T) {
	for _, name := range []string{"content first", "metadata also published"} {
		t.Run(name, func(t *testing.T) {
			directory := writeSyncCheckout(t, map[string]string{"check.yaml": fixtureTemplate("CHECK")})
			storage := &fixtureCatalog{
				metadata: map[string]*TemplateInfo{
					"CHECK": {ID: "CHECK", Metadata: map[string]string{"repository_id": "fixture"}},
				},
				customContents: make(map[string]string),
			}
			storage.onManifestRead = func() {
				storage.customContents["CHECK"] = "operator content"
				if name == "metadata also published" {
					storage.metadata["CHECK"] = &TemplateInfo{ID: "CHECK", IsCustom: true, Checksum: "operator-checksum"}
				}
			}
			lastGood := time.Unix(10, 0)
			manager := &GitHubSyncManager{storage: storage, logger: zap.NewNop(), repoPath: directory, lastSync: lastGood}

			err := manager.syncCheckout(context.Background(), "fixture")
			if !errors.Is(err, errFixtureCatalogChanged) || !strings.Contains(err.Error(), "templates/check.yaml") {
				t.Fatalf("expected the concurrent write to prevent publication, got %v", err)
			}
			if len(storage.contents) != 0 || storage.manifestWrites != 0 || !manager.GetLastSyncTime().Equal(lastGood) {
				t.Fatalf("standard write succeeded after the override: %+v", storage)
			}
			if storage.customContents["CHECK"] != "operator content" {
				t.Fatal("operator content was lost")
			}
			if name == "metadata also published" && !storage.metadata["CHECK"].IsCustom {
				t.Fatal("operator metadata was overwritten")
			}
		})
	}
}

func TestSyncCheckoutReturnsStorageFailure(t *testing.T) {
	directory := writeSyncCheckout(t, map[string]string{"check.yaml": fixtureTemplate("CHECK")})
	storeErr := errors.New("catalog write failed")
	storage := &fixtureCatalog{storeErr: storeErr}
	lastGood := time.Unix(10, 0)
	manager := &GitHubSyncManager{storage: storage, logger: zap.NewNop(), repoPath: directory, lastSync: lastGood}

	err := manager.syncCheckout(context.Background(), "fixture")
	if !errors.Is(err, storeErr) || !strings.Contains(err.Error(), "templates/check.yaml") {
		t.Fatalf("expected a path and the storage error, got %v", err)
	}
	if storage.manifestWrites != 0 || !manager.GetLastSyncTime().Equal(lastGood) {
		t.Fatalf("failed write was marked successful: %+v", storage)
	}
}

var errFixtureCatalogChanged = errors.New("template catalog changed after preflight")

type fixtureCatalog struct {
	metadata       map[string]*TemplateInfo
	manifest       TemplateManifest
	contents       map[string]string
	customContents map[string]string
	metadataReads  []string
	manifestReads  int
	manifestWrites int
	onManifestRead func()
	storeErr       error
}

func (s *fixtureCatalog) getTemplateMetadata(_ context.Context, id string) (*TemplateInfo, string, error) {
	s.metadataReads = append(s.metadataReads, id)
	metadata := s.metadata[id]
	raw, err := s.metadataSnapshot(id)
	return metadata, raw, err
}

func (s *fixtureCatalog) metadataSnapshot(id string) (string, error) {
	if s.metadata[id] == nil {
		return "", nil
	}
	raw, err := json.Marshal(s.metadata[id])
	return string(raw), err
}

func (s *fixtureCatalog) GetTemplateManifest(_ context.Context) (*TemplateManifest, error) {
	s.manifestReads++
	if s.onManifestRead != nil {
		s.onManifestRead()
	}
	copy := s.manifest
	return &copy, nil
}

func (s *fixtureCatalog) storeRepositoryTemplate(_ context.Context, definition *types.Template, content []byte, repoID, snapshot string) error {
	if repoID != "fixture" {
		return fmt.Errorf("unexpected catalog destination: %s", repoID)
	}
	current, err := s.metadataSnapshot(definition.ID)
	if err != nil {
		return err
	}
	_, custom := s.customContents[definition.ID]
	if snapshot != current || custom {
		return errFixtureCatalogChanged
	}
	if s.storeErr != nil {
		return s.storeErr
	}
	if s.contents == nil {
		s.contents = make(map[string]string)
	}
	s.contents[definition.ID] = string(content)
	return nil
}

func (s *fixtureCatalog) UpdateTemplateManifest(_ context.Context, manifest *TemplateManifest) error {
	s.manifestWrites++
	s.manifest = *manifest
	return nil
}

func fixtureTemplate(id string) string {
	return fmt.Sprintf("id: %s\ninfo:\n  name: Synthetic fixture\n  severity: low\ndetection:\n  steps:\n    - type: file_content\n", id)
}

func writeSyncCheckout(t *testing.T, files map[string]string) string {
	t.Helper()
	directory := t.TempDir()
	writeSyncFixture(t, directory, "repository-manifest.json", []byte(`{"version":"fixture-version"}`))

	templates := make(map[string]repository.ManifestEntry, len(files))
	for name, content := range files {
		data := []byte(content)
		size := int64(len(data))
		id, _, _ := strings.Cut(strings.TrimPrefix(content, "id: "), "\n")
		templates[name] = repository.ManifestEntry{
			ID: id, Checksum: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), Size: &size,
			DetectionType: "file-content", Severity: "low",
		}
		writeSyncFixture(t, directory, "templates/"+name, data)
	}
	manifest, err := json.Marshal(map[string]any{"format_version": 2, "templates": templates})
	if err != nil {
		t.Fatal(err)
	}
	writeSyncFixture(t, directory, "templates/manifest.json", manifest)
	return directory
}

func writeSyncFixture(t *testing.T, directory, name string, data []byte) {
	t.Helper()
	fullPath := filepath.Join(directory, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubSyncManagerClonesAndPicksUpNewCommit(t *testing.T) {
	upstream, work := initUpstreamTemplateRepo(t, map[string]string{
		"a.yaml": fixtureTemplate("ALPHA"),
	})
	commit1 := gitRevParse(t, work, "HEAD")

	storage := newStatefulFixtureCatalog()
	checkoutDir := filepath.Join(t.TempDir(), "checkout")
	manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), checkoutDir, "file://"+upstream, "main")

	summary1, err := manager.Sync(context.Background(), "fixture")
	if err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	if summary1.OldCommit != "" || summary1.NewCommit != commit1 || summary1.TemplatesImported != 1 || !summary1.Changed {
		t.Fatalf("unexpected initial summary: %+v (want new=%s)", summary1, commit1)
	}
	if storage.contents["ALPHA"] != fixtureTemplate("ALPHA") {
		t.Fatalf("expected ALPHA stored in catalog, got %+v", storage.contents)
	}

	// Second sync with no upstream changes should report Changed == false.
	summary2, err := manager.Sync(context.Background(), "fixture")
	if err != nil {
		t.Fatalf("second sync failed: %v", err)
	}
	if summary2.OldCommit != commit1 || summary2.NewCommit != commit1 || summary2.TemplatesImported != 1 || summary2.Changed {
		t.Fatalf("expected unchanged summary, got %+v", summary2)
	}

	// Push a new template commit upstream and sync again.
	commitTemplateRepoFiles(t, work, map[string]string{
		"a.yaml": fixtureTemplate("ALPHA"),
		"b.yaml": fixtureTemplate("BETA"),
	}, "add beta template")
	runTestGit(t, work, "push", "origin", "main")
	commit2 := gitRevParse(t, work, "HEAD")

	summary3, err := manager.Sync(context.Background(), "fixture")
	if err != nil {
		t.Fatalf("third sync failed: %v", err)
	}
	if summary3.OldCommit != commit1 || summary3.NewCommit != commit2 || summary3.TemplatesImported != 2 || !summary3.Changed {
		t.Fatalf("unexpected updated summary: %+v (want %s -> %s)", summary3, commit1, commit2)
	}
	if storage.contents["BETA"] != fixtureTemplate("BETA") {
		t.Fatalf("expected BETA stored in catalog, got %+v", storage.contents)
	}
}

func TestGitHubSyncManagerRecoversFromNonFastForwardDetachedAndDirty(t *testing.T) {
	t.Run("force push upstream", func(t *testing.T) {
		upstream, work := initUpstreamTemplateRepo(t, map[string]string{
			"a.yaml": fixtureTemplate("FIRST"),
		})
		storage := newStatefulFixtureCatalog()
		checkoutDir := filepath.Join(t.TempDir(), "checkout")
		manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), checkoutDir, "file://"+upstream, "main")

		if _, err := manager.Sync(context.Background(), "fixture"); err != nil {
			t.Fatalf("initial sync failed: %v", err)
		}
		oldCommit := gitRevParse(t, checkoutDir, "HEAD")

		// Rewrite upstream history and force-push.
		writeTemplateRepoContents(t, work, map[string]string{
			"a.yaml": fixtureTemplate("FIRST"),
			"b.yaml": fixtureTemplate("REWRITTEN"),
		})
		runTestGit(t, work, "add", "-A")
		runTestGit(t, work, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--amend", "-m", "force-pushed history")
		runTestGit(t, work, "push", "--force", "origin", "main")
		forcedCommit := gitRevParse(t, work, "HEAD")

		summary, err := manager.Sync(context.Background(), "fixture")
		if err != nil {
			t.Fatalf("sync after force-push failed: %v", err)
		}
		if summary.OldCommit != oldCommit || summary.NewCommit != forcedCommit || !summary.Changed || summary.TemplatesImported != 2 {
			t.Fatalf("unexpected recovery summary: %+v (want %s -> %s)", summary, oldCommit, forcedCommit)
		}
		if storage.contents["REWRITTEN"] != fixtureTemplate("REWRITTEN") {
			t.Fatalf("expected REWRITTEN template after force-push recovery, got %+v", storage.contents)
		}
	})

	t.Run("detached HEAD", func(t *testing.T) {
		upstream, work := initUpstreamTemplateRepo(t, map[string]string{
			"a.yaml": fixtureTemplate("FIRST"),
		})
		storage := newStatefulFixtureCatalog()
		checkoutDir := filepath.Join(t.TempDir(), "checkout")
		manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), checkoutDir, "file://"+upstream, "main")

		if _, err := manager.Sync(context.Background(), "fixture"); err != nil {
			t.Fatalf("initial sync failed: %v", err)
		}
		// Detach HEAD in local checkout.
		runTestGit(t, checkoutDir, "checkout", "--detach", "HEAD")

		commitTemplateRepoFiles(t, work, map[string]string{
			"a.yaml": fixtureTemplate("FIRST"),
			"b.yaml": fixtureTemplate("DETACHED_RECOVERED"),
		}, "second commit")
		runTestGit(t, work, "push", "origin", "main")
		targetCommit := gitRevParse(t, work, "HEAD")

		summary, err := manager.Sync(context.Background(), "fixture")
		if err != nil {
			t.Fatalf("sync from detached HEAD failed: %v", err)
		}
		if summary.NewCommit != targetCommit || !summary.Changed {
			t.Fatalf("unexpected summary after detached recovery: %+v", summary)
		}
		branch := strings.TrimSpace(runTestGit(t, checkoutDir, "symbolic-ref", "--short", "HEAD"))
		if branch != "main" {
			t.Fatalf("expected HEAD re-attached to main, got %q", branch)
		}
	})

	t.Run("local tracked and untracked modifications", func(t *testing.T) {
		upstream, work := initUpstreamTemplateRepo(t, map[string]string{
			"a.yaml": fixtureTemplate("FIRST"),
		})
		storage := newStatefulFixtureCatalog()
		checkoutDir := filepath.Join(t.TempDir(), "checkout")
		manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), checkoutDir, "file://"+upstream, "main")

		if _, err := manager.Sync(context.Background(), "fixture"); err != nil {
			t.Fatalf("initial sync failed: %v", err)
		}

		// Corrupt tracked template and drop an unlisted untracked YAML file in templates/.
		writeSyncFixture(t, checkoutDir, "templates/a.yaml", []byte("corrupted: [invalid"))
		writeSyncFixture(t, checkoutDir, "templates/unlisted.yaml", []byte(fixtureTemplate("STRAY")))

		summary, err := manager.Sync(context.Background(), "fixture")
		if err != nil {
			t.Fatalf("sync with dirty local working tree failed: %v", err)
		}
		if summary.NewCommit != gitRevParse(t, work, "HEAD") {
			t.Fatalf("unexpected commit after dirty recovery: %+v", summary)
		}
		if _, err := os.Stat(filepath.Join(checkoutDir, "templates", "unlisted.yaml")); !os.IsNotExist(err) {
			t.Fatalf("expected untracked stray file to be cleaned, stat err=%v", err)
		}
	})
}

func TestGitHubSyncManagerForcePushToAncestor(t *testing.T) {
	upstream, work := initUpstreamTemplateRepo(t, map[string]string{
		"a.yaml": fixtureTemplate("ALPHA"),
	})
	commit1 := gitRevParse(t, work, "HEAD")

	storage := newStatefulFixtureCatalog()
	checkoutDir := filepath.Join(t.TempDir(), "checkout")
	manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), checkoutDir, "file://"+upstream, "main")

	if _, err := manager.Sync(context.Background(), "fixture"); err != nil {
		t.Fatalf("sync commit1 failed: %v", err)
	}

	// Advance upstream to commit2 and sync.
	commitTemplateRepoFiles(t, work, map[string]string{
		"a.yaml": fixtureTemplate("ALPHA"),
		"b.yaml": fixtureTemplate("BETA"),
	}, "add beta")
	runTestGit(t, work, "push", "origin", "main")
	commit2 := gitRevParse(t, work, "HEAD")

	if _, err := manager.Sync(context.Background(), "fixture"); err != nil {
		t.Fatalf("sync commit2 failed: %v", err)
	}
	if _, ok := storage.contents["BETA"]; !ok {
		t.Fatal("expected BETA after commit2 sync")
	}

	// Force-push upstream BACKWARDS to ancestor commit1.
	runTestGit(t, work, "push", "--force", "origin", commit1+":refs/heads/main")

	summary, err := manager.Sync(context.Background(), "fixture")
	if err != nil {
		t.Fatalf("sync after force-push to ancestor failed: %v", err)
	}
	if summary.OldCommit != commit2 || summary.NewCommit != commit1 {
		t.Fatalf("expected rewind %s -> %s, got %+v", commit2, commit1, summary)
	}
	if gotHead := gitRevParse(t, checkoutDir, "HEAD"); gotHead != commit1 {
		t.Fatalf("expected local HEAD %s after rewind, got %s", commit1, gotHead)
	}
	if summary.TemplatesPruned != 1 || !summary.Changed {
		t.Fatalf("expected BETA pruned and Changed=true, got %+v", summary)
	}
	if _, ok := storage.contents["BETA"]; ok {
		t.Fatal("expected BETA removed after upstream rewind")
	}
}

func TestCheckoutPathSafetyAndOwnership(t *testing.T) {
	t.Run("invalid repository IDs rejected", func(t *testing.T) {
		root := t.TempDir()
		badIDs := []string{"", ".", "..", "../escape", "a/b", `a\b`, "-leading-dash", ".hidden", strings.Repeat("a", 129)}
		for _, id := range badIDs {
			if err := ValidateRepositoryID(id); err == nil {
				t.Errorf("expected ValidateRepositoryID(%q) to fail", id)
			}
			if _, _, err := ResolveSafeCheckoutPath(root, id); err == nil {
				t.Errorf("expected ResolveSafeCheckoutPath(%q) to fail", id)
			}
		}
		for _, id := range []string{"default-sirius-official", "repo_1.2", "A"} {
			if err := ValidateRepositoryID(id); err != nil {
				t.Errorf("expected ValidateRepositoryID(%q) to pass, got %v", id, err)
			}
		}
	})

	t.Run("symlink checkout refused without touching target", func(t *testing.T) {
		upstream, _ := initUpstreamTemplateRepo(t, map[string]string{
			"a.yaml": fixtureTemplate("ALPHA"),
		})
		reposRoot := t.TempDir()
		victim := t.TempDir()
		marker := filepath.Join(victim, "keep.txt")
		if err := os.WriteFile(marker, []byte("precious"), 0o644); err != nil {
			t.Fatal(err)
		}

		symlinkPath := filepath.Join(reposRoot, "repo-sym")
		if err := os.Symlink(victim, symlinkPath); err != nil {
			t.Fatal(err)
		}

		storage := newStatefulFixtureCatalog()
		manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), symlinkPath, "file://"+upstream, "main")
		manager.SetReposRoot(reposRoot)

		if _, err := manager.Sync(context.Background(), "repo-sym"); err == nil {
			t.Fatal("expected symlink checkout path to be refused")
		}
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != "precious" {
			t.Fatalf("victim directory was modified: err=%v data=%q", err, string(data))
		}
	})

	t.Run("foreign checkout with symlinked .git re-clones without mutating foreign repo", func(t *testing.T) {
		upstream, _ := initUpstreamTemplateRepo(t, map[string]string{
			"a.yaml": fixtureTemplate("EXPECTED"),
		})
		foreignRepo := t.TempDir()
		runTestGit(t, foreignRepo, "init", "--initial-branch=main")
		foreignMarker := filepath.Join(foreignRepo, "foreign.txt")
		if err := os.WriteFile(foreignMarker, []byte("do-not-touch"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, foreignRepo, "add", "foreign.txt")
		runTestGit(t, foreignRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "foreign")
		foreignHeadBefore := gitRevParse(t, foreignRepo, "HEAD")

		reposRoot := t.TempDir()
		checkoutDir := filepath.Join(reposRoot, "repo-owned")
		if err := os.MkdirAll(checkoutDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// Point .git inside checkoutDir to the foreign repo's .git directory.
		if err := os.Symlink(filepath.Join(foreignRepo, ".git"), filepath.Join(checkoutDir, ".git")); err != nil {
			t.Fatal(err)
		}

		storage := newStatefulFixtureCatalog()
		manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), checkoutDir, "file://"+upstream, "main")
		manager.SetReposRoot(reposRoot)

		summary, err := manager.Sync(context.Background(), "repo-owned")
		if err != nil {
			t.Fatalf("expected re-clone recovery, got %v", err)
		}
		if summary.TemplatesImported != 1 || storage.contents["EXPECTED"] == "" {
			t.Fatalf("expected EXPECTED template after fresh re-clone, got %+v", summary)
		}
		// Foreign repo must be completely untouched.
		if gotHead := gitRevParse(t, foreignRepo, "HEAD"); gotHead != foreignHeadBefore {
			t.Fatalf("foreign repo HEAD mutated: %s != %s", gotHead, foreignHeadBefore)
		}
		if data, err := os.ReadFile(foreignMarker); err != nil || string(data) != "do-not-touch" {
			t.Fatalf("foreign repo file modified: err=%v data=%q", err, string(data))
		}
	})
}

func TestValidateRepositoryURLAndBranchInjection(t *testing.T) {
	validURLs := []string{
		"https://github.com/SiriusScan/sirius-agent-modules",
		"https://github.com/SiriusScan/sirius-agent-modules.git",
		"ssh://git@github.com/SiriusScan/sirius-agent-modules.git",
		"git@github.com:SiriusScan/sirius-agent-modules.git",
		"file:///tmp/repo.git",
	}
	for _, u := range validURLs {
		if err := ValidateRepositoryURL(u); err != nil {
			t.Errorf("expected valid URL %q, got %v", u, err)
		}
	}

	invalidURLs := []string{
		"",
		"--upload-pack=sh",
		"-oProxyCommand=id",
		"ext::sh -c id",
		"fd::17/foo",
		"http://example.com/repo.git",
		"git://example.com/repo.git",
		"https://example.com/repo.git --option",
		"https://example.com/repo\n.git",
		"https://example.com/a::b",
		"/tmp/bare-local-path",
	}
	for _, u := range invalidURLs {
		if err := ValidateRepositoryURL(u); err == nil {
			t.Errorf("expected invalid URL %q to be rejected", u)
		}
	}

	validBranches := []string{"main", "release/v1.2", "feat_1-2.3"}
	for _, b := range validBranches {
		if err := ValidateBranchName(b); err != nil {
			t.Errorf("expected valid branch %q, got %v", b, err)
		}
	}

	invalidBranches := []string{
		"",
		"-main",
		"--upload-pack=sh",
		"main..other",
		"main@{0}",
		"a//b",
		"/main",
		"main/",
		"main.",
		".hidden",
		"dir/.hidden",
		"main.lock",
		"dir/ref.lock",
		"@",
		"bad~1",
		"bad^1",
		"bad:ref",
		"bad?ref",
		"bad*ref",
		"bad[0]",
		`bad\ref`,
		"bad branch",
		"bad\nbranch",
		"a::b",
		strings.Repeat("a", 256),
	}
	for _, b := range invalidBranches {
		if err := ValidateBranchName(b); err == nil {
			t.Errorf("expected invalid branch %q to be rejected", b)
		}
	}

	// Ensure Sync rejects injection URLs before creating directories or invoking git.
	checkoutDir := filepath.Join(t.TempDir(), "inj-repo")
	manager := NewGitHubSyncManagerWithCatalog(newStatefulFixtureCatalog(), zap.NewNop(), checkoutDir, "--upload-pack=false", "main")
	if _, err := manager.Sync(context.Background(), "inj-repo"); err == nil {
		t.Fatal("expected Sync to reject option-injection URL")
	}
}

func TestRunGitKillsProcessGroupOnTimeout(t *testing.T) {
	manager := NewGitHubSyncManagerWithCatalog(newStatefulFixtureCatalog(), zap.NewNop(), filepath.Join(t.TempDir(), "r"), "file:///unused", "main")
	manager.SetGitTimeout(150 * time.Millisecond)

	start := time.Now()
	// Spawn a background grandchild holding stdout/stderr open via a shell command;
	// without process-group kill + WaitDelay, CombinedOutput would hang for 30s.
	_, err := manager.runGit(context.Background(), "", "", "-c", "alias.hang=!sh -c 'sleep 30 & wait'", "hang")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timed-out git command to return an error")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("git cancellation hung for %v waiting on grandchild pipe", elapsed)
	}
}

func TestGitHubSyncManagerPrunesOnlyOwnedWithdrawnTemplates(t *testing.T) {
	upstream, work := initUpstreamTemplateRepo(t, map[string]string{
		"keep.yaml":   fixtureTemplate("OWNED_KEEP"),
		"remove.yaml": fixtureTemplate("OWNED_REMOVE"),
	})

	storage := newStatefulFixtureCatalog()
	// Seed templates that must NEVER be pruned by repository "fixture".
	storage.contents["CUSTOM_KEEP"] = "custom-yaml"
	storage.metadata["CUSTOM_KEEP"] = &TemplateInfo{ID: "CUSTOM_KEEP", IsCustom: true}
	storage.contents["OTHER_REPO_KEEP"] = "other-yaml"
	storage.metadata["OTHER_REPO_KEEP"] = &TemplateInfo{ID: "OTHER_REPO_KEEP", Metadata: map[string]string{"repository_id": "other-repo"}}
	storage.contents["UNOWNED_KEEP"] = "unowned-yaml"
	storage.metadata["UNOWNED_KEEP"] = &TemplateInfo{ID: "UNOWNED_KEEP", Metadata: map[string]string{}}

	checkoutDir := filepath.Join(t.TempDir(), "checkout")
	manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), checkoutDir, "file://"+upstream, "main")

	if _, err := manager.Sync(context.Background(), "fixture"); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	if _, ok := storage.contents["OWNED_REMOVE"]; !ok {
		t.Fatal("expected OWNED_REMOVE after initial sync")
	}

	// Withdraw OWNED_REMOVE from upstream repository.
	commitTemplateRepoFiles(t, work, map[string]string{
		"keep.yaml": fixtureTemplate("OWNED_KEEP"),
	}, "withdraw OWNED_REMOVE")
	runTestGit(t, work, "push", "origin", "main")

	summary, err := manager.Sync(context.Background(), "fixture")
	if err != nil {
		t.Fatalf("sync after withdrawal failed: %v", err)
	}
	if summary.TemplatesPruned != 1 || !summary.Changed {
		t.Fatalf("expected 1 pruned template and Changed=true, got %+v", summary)
	}
	if _, ok := storage.contents["OWNED_REMOVE"]; ok {
		t.Fatal("expected OWNED_REMOVE to be deleted from catalog")
	}
	for _, preserved := range []string{"OWNED_KEEP", "CUSTOM_KEEP", "OTHER_REPO_KEEP", "UNOWNED_KEEP"} {
		if _, ok := storage.contents[preserved]; !ok {
			t.Fatalf("expected %s to remain untouched in catalog", preserved)
		}
	}
}

func TestGitHubSyncManagerOfflineFetchKeepsExistingTemplates(t *testing.T) {
	upstream, _ := initUpstreamTemplateRepo(t, map[string]string{
		"a.yaml": fixtureTemplate("EXISTING"),
	})
	storage := newStatefulFixtureCatalog()
	checkoutDir := filepath.Join(t.TempDir(), "checkout")
	manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), checkoutDir, "file://"+upstream, "main")

	if _, err := manager.Sync(context.Background(), "fixture"); err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	lastGood := manager.GetLastSyncTime()

	// Remove the upstream repository to simulate an offline/unreachable remote.
	if err := os.RemoveAll(upstream); err != nil {
		t.Fatal(err)
	}

	_, err := manager.Sync(context.Background(), "fixture")
	if !errors.Is(err, ErrRepositoryFetch) {
		t.Fatalf("expected ErrRepositoryFetch when offline, got %v", err)
	}
	if storage.contents["EXISTING"] != fixtureTemplate("EXISTING") {
		t.Fatalf("existing template was lost on offline fetch: %+v", storage.contents)
	}
	if !manager.GetLastSyncTime().Equal(lastGood) {
		t.Fatalf("lastSync changed after failed fetch: got %v, want %v", manager.GetLastSyncTime(), lastGood)
	}
}

func TestWithEnvOverridesExistingKey(t *testing.T) {
	env := withEnv([]string{"PATH=/usr/bin", "GIT_TERMINAL_PROMPT=1", "HOME=/tmp"}, "GIT_TERMINAL_PROMPT", "0")
	count := 0
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_TERMINAL_PROMPT=") {
			count++
			if entry != "GIT_TERMINAL_PROMPT=0" {
				t.Fatalf("unexpected entry %q", entry)
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one GIT_TERMINAL_PROMPT entry, got %d in %v", count, env)
	}
}

func TestGitHubSyncManagerHonorsCancelledContext(t *testing.T) {
	upstream, _ := initUpstreamTemplateRepo(t, map[string]string{
		"a.yaml": fixtureTemplate("ALPHA"),
	})
	storage := newStatefulFixtureCatalog()
	checkoutDir := filepath.Join(t.TempDir(), "checkout")
	manager := NewGitHubSyncManagerWithCatalog(storage, zap.NewNop(), checkoutDir, "file://"+upstream, "main")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := manager.Sync(ctx, "fixture")
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled error, got %v", err)
	}
}

type statefulFixtureCatalog struct {
	metadata map[string]*TemplateInfo
	manifest TemplateManifest
	contents map[string]string
}

func newStatefulFixtureCatalog() *statefulFixtureCatalog {
	return &statefulFixtureCatalog{
		metadata: make(map[string]*TemplateInfo),
		contents: make(map[string]string),
	}
}

func (s *statefulFixtureCatalog) GetTemplateMetadataSnapshot(_ context.Context, id string) (*TemplateInfo, string, error) {
	meta := s.metadata[id]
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

func (s *statefulFixtureCatalog) GetTemplateManifest(_ context.Context) (*TemplateManifest, error) {
	cp := s.manifest
	return &cp, nil
}

func (s *statefulFixtureCatalog) StoreRepositoryTemplate(_ context.Context, def *types.Template, content []byte, repoID, _ string) error {
	s.contents[def.ID] = string(content)
	sum := sha256.Sum256(content)
	s.metadata[def.ID] = &TemplateInfo{
		ID:       def.ID,
		Version:  def.Info.Version,
		Checksum: fmt.Sprintf("sha256:%x", sum),
		Severity: string(def.Info.Severity),
		Author:   def.Info.Author,
		Metadata: map[string]string{"repository_id": repoID},
	}
	return nil
}

func (s *statefulFixtureCatalog) UpdateTemplateManifest(_ context.Context, manifest *TemplateManifest) error {
	s.manifest = *manifest
	return nil
}

func (s *statefulFixtureCatalog) ListOwnedRepositoryTemplates(_ context.Context, repoID string) ([]OwnedTemplateSnapshot, error) {
	var owned []OwnedTemplateSnapshot
	for id, meta := range s.metadata {
		if meta == nil || meta.IsCustom || meta.Metadata["repository_id"] != repoID {
			continue
		}
		raw, err := json.Marshal(meta)
		if err != nil {
			return nil, err
		}
		owned = append(owned, OwnedTemplateSnapshot{ID: id, MetadataSnapshot: string(raw)})
	}
	return owned, nil
}

func (s *statefulFixtureCatalog) DeleteRepositoryTemplate(_ context.Context, id, snapshot string) (bool, error) {
	meta := s.metadata[id]
	if meta == nil || meta.IsCustom {
		return false, nil
	}
	raw, err := json.Marshal(meta)
	if err != nil || string(raw) != snapshot {
		return false, err
	}
	delete(s.contents, id)
	delete(s.metadata, id)
	return true, nil
}

func initUpstreamTemplateRepo(t *testing.T, files map[string]string) (upstreamPath, workPath string) {
	t.Helper()
	root := t.TempDir()
	upstreamPath = filepath.Join(root, "upstream.git")
	workPath = filepath.Join(root, "work")

	runTestGit(t, root, "init", "--bare", "--initial-branch=main", upstreamPath)
	runTestGit(t, root, "clone", upstreamPath, workPath)
	runTestGit(t, workPath, "checkout", "-B", "main")
	commitTemplateRepoFiles(t, workPath, files, "initial commit")
	runTestGit(t, workPath, "push", "-u", "origin", "main")
	return upstreamPath, workPath
}

func writeTemplateRepoContents(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	// Clear existing templates directory so removed files don't linger.
	if err := os.RemoveAll(filepath.Join(dir, "templates")); err != nil {
		t.Fatal(err)
	}
	writeSyncFixture(t, dir, "repository-manifest.json", []byte(`{"version":"fixture-version"}`))

	templates := make(map[string]repository.ManifestEntry, len(files))
	for name, content := range files {
		data := []byte(content)
		size := int64(len(data))
		id, _, _ := strings.Cut(strings.TrimPrefix(content, "id: "), "\n")
		templates[name] = repository.ManifestEntry{
			ID: id, Checksum: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), Size: &size,
			DetectionType: "file-content", Severity: "low",
		}
		writeSyncFixture(t, dir, "templates/"+name, data)
	}
	manifest, err := json.Marshal(map[string]any{"format_version": 2, "templates": templates})
	if err != nil {
		t.Fatal(err)
	}
	writeSyncFixture(t, dir, "templates/manifest.json", manifest)
}

func commitTemplateRepoFiles(t *testing.T, dir string, files map[string]string, msg string) {
	t.Helper()
	writeTemplateRepoContents(t, dir, files)
	runTestGit(t, dir, "add", "-A")
	runTestGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", msg)
}

func gitRevParse(t *testing.T, dir, ref string) string {
	t.Helper()
	return strings.TrimSpace(runTestGit(t, dir, "rev-parse", ref))
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = withEnv(os.Environ(), "GIT_TERMINAL_PROMPT", "0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed in %s: %s (%v)", args, dir, string(out), err)
	}
	return string(out)
}

func TestCheckoutWithExternalCoreWorktreeIsReplacedWithoutMutatingOutsideDirectory(t *testing.T) {
	upstream, _ := initUpstreamTemplateRepo(t, map[string]string{"a.yaml": fixtureTemplate("ALPHA")})
	root := t.TempDir()
	checkout := filepath.Join(root, "repo")
	outside := t.TempDir()
	marker := filepath.Join(outside, "keep.txt")
	writeSyncFixture(t, outside, "keep.txt", []byte("outside worktree"))
	catalog := newStatefulFixtureCatalog()
	manager := NewGitHubSyncManagerWithCatalog(catalog, zap.NewNop(), checkout, "file://"+upstream, "main")
	manager.SetReposRoot(root)
	if _, err := manager.Sync(t.Context(), "repo"); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, checkout, "config", "core.worktree", outside)
	if manager.isOwnedCheckout(t.Context(), checkout) {
		t.Fatal("checkout pointing at an outside worktree was accepted")
	}
	if _, err := manager.Sync(t.Context(), "repo"); err != nil {
		t.Fatalf("could not replace redirected checkout: %v", err)
	}
	if !manager.isOwnedCheckout(t.Context(), checkout) {
		t.Fatal("fresh checkout is not owned")
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 || entries[0].Name() != "keep.txt" {
		t.Fatalf("outside worktree changed: %v, %v", entries, err)
	}
	if contents, err := os.ReadFile(marker); err != nil || string(contents) != "outside worktree" {
		t.Fatalf("outside marker changed: %q, %v", contents, err)
	}
}

func TestRunGitIgnoresInheritedRepositoryPaths(t *testing.T) {
	upstream, work := initUpstreamTemplateRepo(t, map[string]string{"a.yaml": fixtureTemplate("ALPHA")})
	expected := gitRevParse(t, work, "HEAD")
	outside := t.TempDir()
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES"} {
		t.Setenv(key, filepath.Join(outside, key))
	}
	manager := NewGitHubSyncManagerWithCatalog(newStatefulFixtureCatalog(), zap.NewNop(), work, "file://"+upstream, "main")
	if got, err := manager.revParse(t.Context(), work, "HEAD"); err != nil || got != expected {
		t.Fatalf("inherited Git environment redirected HEAD: %q, %v", got, err)
	}
	if output, err := manager.runGit(t.Context(), work, work, "status", "--porcelain"); err != nil || len(output) != 0 {
		t.Fatalf("inherited Git environment redirected worktree or index: %s, %v", output, err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("Git touched inherited paths: %v, %v", entries, err)
	}
}

func TestDeletedBranchCannotBeShadowedByTag(t *testing.T) {
	upstream, work := initUpstreamTemplateRepo(t, map[string]string{"a.yaml": fixtureTemplate("ALPHA")})
	root := t.TempDir()
	catalog := newStatefulFixtureCatalog()
	existingPath := filepath.Join(root, "existing")
	origin := "file://" + upstream
	existing := NewGitHubSyncManagerWithCatalog(catalog, zap.NewNop(), existingPath, origin, "main")
	before, err := existing.Sync(t.Context(), "existing")
	if err != nil {
		t.Fatal(err)
	}

	runTestGit(t, work, "checkout", "-b", "tag-source")
	commitTemplateRepoFiles(t, work, map[string]string{"b.yaml": fixtureTemplate("TAG")}, "tag-only contents")
	runTestGit(t, work, "tag", "main")
	runTestGit(t, work, "push", "origin", "refs/tags/main")
	runTestGit(t, upstream, "update-ref", "-d", "refs/heads/main")

	if _, err := existing.Sync(t.Context(), "existing"); !errors.Is(err, ErrRepositoryFetch) {
		t.Fatalf("existing checkout accepted tag in place of deleted branch: %v", err)
	}
	if got := gitRevParse(t, existingPath, "HEAD"); got != before.NewCommit {
		t.Fatalf("fetch changed checkout from %s to %s", before.NewCommit, got)
	}

	freshPath := filepath.Join(root, "fresh")
	fresh := NewGitHubSyncManagerWithCatalog(catalog, zap.NewNop(), freshPath, origin, "main")
	if _, err := fresh.Sync(t.Context(), "fresh"); !errors.Is(err, ErrRepositoryFetch) {
		t.Fatalf("fresh checkout accepted tag in place of deleted branch: %v", err)
	}
	if _, err := os.Lstat(freshPath); !os.IsNotExist(err) {
		t.Fatalf("tag checkout was activated: %v", err)
	}
	if len(catalog.contents) != 1 || catalog.contents["ALPHA"] == "" {
		t.Fatalf("deleted branch changed catalog: %v", catalog.contents)
	}
}

func TestCheckoutOwnershipNormalizesOriginSuffix(t *testing.T) {
	checkout := t.TempDir()
	runTestGit(t, checkout, "init")
	runTestGit(t, checkout, "remote", "add", "origin", "https://example.invalid/templates.git/")
	manager := NewGitHubSyncManagerWithCatalog(newStatefulFixtureCatalog(), zap.NewNop(), checkout, "https://example.invalid/templates", "main")
	if !manager.isOwnedCheckout(t.Context(), checkout) {
		t.Fatal("equivalent origin ending in .git/ was rejected")
	}
	runTestGit(t, checkout, "remote", "set-url", "origin", "https://example.invalid/other.git/")
	if manager.isOwnedCheckout(t.Context(), checkout) {
		t.Fatal("different origin was accepted")
	}
}

func TestCheckoutSwapRestoresBackupOnActivationFailure(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkoutPath := filepath.Join(root, "repo")
	writeSyncFixture(t, checkoutPath, "existing.txt", []byte("old checkout"))
	stagingParent, err := os.MkdirTemp(root, ".clone-*")
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(stagingParent, "missing")
	backup := filepath.Join(stagingParent, "previous")
	if err := swapStagedCheckout(root, checkoutPath, stage, backup); err == nil || !strings.Contains(err.Error(), "activate cloned checkout") {
		t.Fatalf("expected activation to fail: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(checkoutPath, "existing.txt")); err != nil || string(data) != "old checkout" {
		t.Fatalf("backup was not restored: %q, %v", data, err)
	}
	if _, err := os.Lstat(backup); !os.IsNotExist(err) {
		t.Fatalf("restored checkout stayed in staging: %v", err)
	}
}
