package valkey

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	valkey "github.com/valkey-io/valkey-go"
	"go.uber.org/zap"

	"github.com/SiriusScan/app-agent/internal/modules"
	"github.com/SiriusScan/app-agent/internal/template/types"
	sharedtemplates "github.com/SiriusScan/go-api/sirius/store/templates"
)

// ValKeyTemplateStorage manages template storage in ValKey
type ValKeyTemplateStorage struct {
	client valkey.Client
	logger *zap.Logger
}

// NewValKeyTemplateStorage creates a new ValKey template storage instance
func NewValKeyTemplateStorage(client valkey.Client, logger *zap.Logger) *ValKeyTemplateStorage {
	return &ValKeyTemplateStorage{
		client: client,
		logger: logger,
	}
}

// Template storage key constants. Source of truth lives in the shared
// go-api/sirius/store/templates package; we re-export them here for
// backwards compatibility with existing call sites.
const (
	TemplateManifestKey     = sharedtemplates.KeyAgentTemplateManifest
	TemplateRepoManifestKey = sharedtemplates.KeyAgentTemplateRepoManifest
	TemplateStandardPrefix  = sharedtemplates.KeyAgentTemplateStandardPrefix
	TemplateCustomPrefix    = sharedtemplates.KeyAgentTemplateCustomPrefix
	TemplateMetaPrefix      = sharedtemplates.KeyAgentTemplateMetaPrefix
	TemplateVersionPrefix   = sharedtemplates.KeyAgentTemplateVersionPrefix
)

// TemplateManifest represents the global template manifest
type TemplateManifest struct {
	Version    string                   `json:"version"`
	Updated    time.Time                `json:"updated"`
	Statistics TemplateStatistics       `json:"statistics"`
	Templates  map[string]*TemplateInfo `json:"templates"`
	LastSync   time.Time                `json:"last_sync"`
}

// TemplateStatistics contains template statistics
type TemplateStatistics struct {
	TotalTemplates    int            `json:"total_templates"`
	StandardTemplates int            `json:"standard_templates"`
	CustomTemplates   int            `json:"custom_templates"`
	ByType            map[string]int `json:"by_type"`
	ByPlatform        map[string]int `json:"by_platform"`
	BySeverity        map[string]int `json:"by_severity"`
}

// TemplateInfo aliases the shared TemplateRecord so this package and
// every external producer (sirius-api uploads, future tooling) speak
// the same wire shape. Existing call sites keep using the local name;
// the shared definition lives in
// github.com/SiriusScan/go-api/sirius/store/templates.
type TemplateInfo = sharedtemplates.TemplateRecord

// StoreTemplate stores a template in ValKey with optional repository ID.
func (s *ValKeyTemplateStorage) StoreTemplate(ctx context.Context, template *types.Template, content []byte, isCustom bool, repositoryID ...string) error {
	if s.client == nil {
		s.logger.Warn("Cannot store template - ValKey client is nil")
		return nil
	}

	record := s.newTemplateRecord(template, content, isCustom, repositoryID...)
	templateData, metaData, err := encodeTemplateRecord(record)
	if err != nil {
		return err
	}

	keyPrefix := TemplateStandardPrefix
	if isCustom {
		keyPrefix = TemplateCustomPrefix
	}
	templateKey := keyPrefix + template.ID
	cmd := s.client.B().Set().Key(templateKey).Value(templateData).Build()
	if err := s.client.Do(ctx, cmd).Error(); err != nil {
		return fmt.Errorf("failed to store template: %w", err)
	}

	metaKey := TemplateMetaPrefix + template.ID
	cmd = s.client.B().Set().Key(metaKey).Value(metaData).Build()
	if err := s.client.Do(ctx, cmd).Error(); err != nil {
		return fmt.Errorf("failed to store template metadata: %w", err)
	}

	versionKey := TemplateVersionPrefix + template.ID
	cmd = s.client.B().Set().Key(versionKey).Value(record.Checksum).Build()
	if err := s.client.Do(ctx, cmd).Error(); err != nil {
		return fmt.Errorf("failed to store template version: %w", err)
	}

	s.logger.Info("Template stored successfully",
		zap.String("id", template.ID),
		zap.Bool("custom", isCustom),
		zap.String("checksum", record.Checksum))
	return nil
}

// The metadata comparison detects intervening ownership changes. The custom
// content key also fences a custom writer between its content and metadata writes.
var commitRepositoryTemplate = valkey.NewLuaScriptNoSha(`
local current = redis.call("GET", KEYS[2])
if current == false then
    current = ""
elseif current == "" then
    return 0
end
if current ~= ARGV[1] or redis.call("EXISTS", KEYS[4]) ~= 0 then
    return 0
end
redis.call("MSET", KEYS[1], ARGV[2], KEYS[2], ARGV[3], KEYS[3], ARGV[4])
return 1
`)

// deleteRepositoryTemplateScript atomically removes a standard template's keys
// only if its metadata snapshot still matches (guaranteeing ownership by this
// repository has not changed) and no custom template shadows it.
var deleteRepositoryTemplateScript = valkey.NewLuaScriptNoSha(`
local current = redis.call("GET", KEYS[2])
if current == false or current ~= ARGV[1] then
    return 0
end
if redis.call("EXISTS", KEYS[4]) ~= 0 then
    return 0
end
redis.call("DEL", KEYS[1], KEYS[2], KEYS[3])
return 1
`)

// OwnedTemplateSnapshot identifies a standard template currently attributed to
// a specific repository along with its exact serialized metadata snapshot for
// CAS-fenced deletion.
type OwnedTemplateSnapshot struct {
	ID               string
	MetadataSnapshot string
}

func (s *ValKeyTemplateStorage) listOwnedRepositoryTemplates(ctx context.Context, repositoryID string) ([]OwnedTemplateSnapshot, error) {
	if s.client == nil || repositoryID == "" {
		return nil, nil
	}

	cmd := s.client.B().Keys().Pattern(TemplateMetaPrefix + "*").Build()
	resp := s.client.Do(ctx, cmd)
	if err := resp.Error(); err != nil {
		return nil, fmt.Errorf("list template metadata keys: %w", err)
	}
	keys, err := resp.AsStrSlice()
	if err != nil {
		return nil, fmt.Errorf("decode template metadata keys: %w", err)
	}

	var owned []OwnedTemplateSnapshot
	for _, key := range keys {
		if len(key) <= len(TemplateMetaPrefix) {
			continue
		}
		templateID := key[len(TemplateMetaPrefix):]
		meta, snapshot, err := s.getTemplateMetadata(ctx, templateID)
		if err != nil {
			return nil, fmt.Errorf("read template metadata %q: %w", templateID, err)
		}
		if meta == nil || meta.IsCustom {
			continue
		}
		if meta.Metadata["repository_id"] != repositoryID {
			continue
		}
		owned = append(owned, OwnedTemplateSnapshot{
			ID:               templateID,
			MetadataSnapshot: snapshot,
		})
	}
	return owned, nil
}

func (s *ValKeyTemplateStorage) deleteRepositoryTemplate(ctx context.Context, templateID, metadataSnapshot string) (bool, error) {
	if s.client == nil {
		return false, fmt.Errorf("ValKey client is nil")
	}
	if s.client.Mode() == valkey.ClientModeCluster {
		return false, fmt.Errorf("repository template keys require a standalone ValKey database for atomic deletes")
	}
	keys := []string{
		TemplateStandardPrefix + templateID,
		TemplateMetaPrefix + templateID,
		TemplateVersionPrefix + templateID,
		TemplateCustomPrefix + templateID,
	}
	deleted, err := deleteRepositoryTemplateScript.Exec(ctx, s.client, keys, []string{metadataSnapshot}).AsInt64()
	if err != nil {
		return false, fmt.Errorf("delete repository template %q: %w", templateID, err)
	}
	return deleted == 1, nil
}

func (s *ValKeyTemplateStorage) storeRepositoryTemplate(ctx context.Context, template *types.Template, content []byte, repositoryID, metadataSnapshot string) error {
	if s.client == nil {
		return fmt.Errorf("ValKey client is nil")
	}
	if s.client.Mode() == valkey.ClientModeCluster {
		return fmt.Errorf("repository template keys require a standalone ValKey database for atomic writes")
	}
	record := s.newTemplateRecord(template, content, false, repositoryID)
	templateData, metaData, err := encodeTemplateRecord(record)
	if err != nil {
		return err
	}

	keys := []string{
		TemplateStandardPrefix + template.ID,
		TemplateMetaPrefix + template.ID,
		TemplateVersionPrefix + template.ID,
		TemplateCustomPrefix + template.ID,
	}
	args := []string{metadataSnapshot, templateData, metaData, record.Checksum}
	committed, err := commitRepositoryTemplate.Exec(ctx, s.client, keys, args).AsInt64()
	if err != nil {
		return fmt.Errorf("commit repository template: %w", err)
	}
	if committed != 1 {
		return fmt.Errorf("template catalog changed after preflight or a custom template exists")
	}

	s.logger.Info("Template stored successfully",
		zap.String("id", template.ID),
		zap.Bool("custom", false),
		zap.String("checksum", record.Checksum))
	return nil
}

func (s *ValKeyTemplateStorage) newTemplateRecord(template *types.Template, content []byte, isCustom bool, repositoryID ...string) *TemplateInfo {
	metadata := make(map[string]string)
	if len(repositoryID) > 0 && repositoryID[0] != "" {
		metadata["repository_id"] = repositoryID[0]
	}
	return &TemplateInfo{
		ID:               template.ID,
		Version:          template.Info.Version,
		Checksum:         s.calculateChecksum(content),
		Size:             int64(len(content)),
		Severity:         string(template.Info.Severity),
		Platforms:        getPlatformsFromDetection(template.Detection),
		DetectionType:    getDetectionType(template.Detection),
		Author:           template.Info.Author,
		Created:          time.Now(),        // Use current time as fallback
		Updated:          time.Now(),        // Use current time as fallback
		VulnerabilityIDs: template.Info.CVE, // Use CVE field instead
		IsCustom:         isCustom,
		Content:          content,
		Metadata:         metadata,
	}
}

func encodeTemplateRecord(record *TemplateInfo) (string, string, error) {
	templateData, err := json.Marshal(record)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal template: %w", err)
	}
	metaInfo := *record
	metaInfo.Content = nil
	metaData, err := json.Marshal(metaInfo)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal template metadata: %w", err)
	}
	return string(templateData), string(metaData), nil
}

// GetTemplate retrieves a template from ValKey
func (s *ValKeyTemplateStorage) GetTemplate(ctx context.Context, templateID string, isCustom bool) (*types.Template, []byte, error) {
	var keyPrefix string
	if isCustom {
		keyPrefix = TemplateCustomPrefix
	} else {
		keyPrefix = TemplateStandardPrefix
	}

	templateKey := keyPrefix + templateID
	cmd := s.client.B().Get().Key(templateKey).Build()
	resp := s.client.Do(ctx, cmd)
	if err := resp.Error(); err != nil {
		if valkey.IsValkeyNil(err) {
			return nil, nil, fmt.Errorf("template not found: %s", templateID)
		}
		return nil, nil, fmt.Errorf("failed to get template: %w", err)
	}

	templateData, err := resp.ToString()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to convert template data to string: %w", err)
	}

	var templateInfo TemplateInfo
	if err := json.Unmarshal([]byte(templateData), &templateInfo); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal template: %w", err)
	}

	// Convert to types.Template
	template := &types.Template{
		ID: templateInfo.ID,
		Info: types.TemplateInfo{
			Name:     templateInfo.ID, // Use ID as name if not stored separately
			Author:   templateInfo.Author,
			Severity: types.Severity(templateInfo.Severity),
			Version:  templateInfo.Version,
			CVE:      templateInfo.VulnerabilityIDs,
		},
		Detection: types.DetectionConfig{
			Steps: []types.DetectionStep{
				{
					Type: templateInfo.DetectionType,
				},
			},
		},
	}

	return template, templateInfo.Content, nil
}

// GetTemplateMetadata retrieves template metadata from ValKey
func (s *ValKeyTemplateStorage) GetTemplateMetadata(ctx context.Context, templateID string) (*TemplateInfo, error) {
	metadata, _, err := s.getTemplateMetadata(ctx, templateID)
	return metadata, err
}

func (s *ValKeyTemplateStorage) getTemplateMetadata(ctx context.Context, templateID string) (*TemplateInfo, string, error) {
	if s.client == nil {
		return nil, "", fmt.Errorf("ValKey client is nil")
	}

	metaKey := TemplateMetaPrefix + templateID
	cmd := s.client.B().Get().Key(metaKey).Build()
	resp := s.client.Do(ctx, cmd)
	if err := resp.Error(); err != nil {
		if valkey.IsValkeyNil(err) {
			return nil, "", nil // Template not found
		}
		return nil, "", fmt.Errorf("failed to get template metadata: %w", err)
	}

	metaData, err := resp.ToString()
	if err != nil {
		return nil, "", fmt.Errorf("failed to convert metadata to string: %w", err)
	}

	var templateInfo TemplateInfo
	if err := json.Unmarshal([]byte(metaData), &templateInfo); err != nil {
		return nil, "", fmt.Errorf("failed to unmarshal template metadata: %w", err)
	}

	return &templateInfo, metaData, nil
}

// GetTemplateManifest retrieves the global template manifest
func (s *ValKeyTemplateStorage) GetTemplateManifest(ctx context.Context) (*TemplateManifest, error) {
	// Return empty manifest if client is nil
	if s.client == nil {
		return &TemplateManifest{
			Version:    "1.0.0",
			Updated:    time.Now(),
			Statistics: TemplateStatistics{},
			Templates:  make(map[string]*TemplateInfo),
		}, nil
	}

	cmd := s.client.B().Get().Key(TemplateManifestKey).Build()
	resp := s.client.Do(ctx, cmd)
	if err := resp.Error(); err != nil {
		if valkey.IsValkeyNil(err) {
			return &TemplateManifest{
				Version:    "1.0.0",
				Updated:    time.Now(),
				Statistics: TemplateStatistics{},
				Templates:  make(map[string]*TemplateInfo),
			}, nil
		}
		return nil, fmt.Errorf("failed to get template manifest: %w", err)
	}

	manifestData, err := resp.ToString()
	if err != nil {
		return nil, fmt.Errorf("failed to convert manifest data to string: %w", err)
	}

	var manifest TemplateManifest
	if err := json.Unmarshal([]byte(manifestData), &manifest); err != nil {
		return nil, fmt.Errorf("failed to unmarshal template manifest: %w", err)
	}

	return &manifest, nil
}

// UpdateTemplateManifest updates the global template manifest
func (s *ValKeyTemplateStorage) UpdateTemplateManifest(ctx context.Context, manifest *TemplateManifest) error {
	// Skip if client is nil (graceful degradation)
	if s.client == nil {
		s.logger.Warn("Cannot update manifest - ValKey client is nil")
		return nil
	}

	manifest.Updated = time.Now()
	manifestData, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to marshal template manifest: %w", err)
	}

	cmd := s.client.B().Set().Key(TemplateManifestKey).Value(string(manifestData)).Build()
	if err := s.client.Do(ctx, cmd).Error(); err != nil {
		return fmt.Errorf("failed to store template manifest: %w", err)
	}

	s.logger.Info("Template manifest updated",
		zap.String("version", manifest.Version),
		zap.Int("total_templates", manifest.Statistics.TotalTemplates))

	return nil
}

// ListTemplates lists all templates with their metadata
func (s *ValKeyTemplateStorage) ListTemplates(ctx context.Context, isCustom bool) ([]*TemplateInfo, error) {
	var keyPrefix string
	if isCustom {
		keyPrefix = TemplateCustomPrefix
	} else {
		keyPrefix = TemplateStandardPrefix
	}

	// Get all template keys
	cmd := s.client.B().Keys().Pattern(keyPrefix + "*").Build()
	resp := s.client.Do(ctx, cmd)
	if err := resp.Error(); err != nil {
		return nil, fmt.Errorf("failed to list template keys: %w", err)
	}

	keyMessages, err := resp.ToArray()
	if err != nil {
		return nil, fmt.Errorf("failed to convert keys response to array: %w", err)
	}

	keys := make([]string, len(keyMessages))
	for i, keyMsg := range keyMessages {
		key, err := keyMsg.ToString()
		if err != nil {
			return nil, fmt.Errorf("failed to convert key message to string: %w", err)
		}
		keys[i] = key
	}

	var templates []*TemplateInfo
	for _, key := range keys {
		cmd := s.client.B().Get().Key(key).Build()
		resp := s.client.Do(ctx, cmd)
		if err := resp.Error(); err != nil {
			s.logger.Warn("Failed to get template data", zap.String("key", key), zap.Error(err))
			continue
		}

		templateData, err := resp.ToString()
		if err != nil {
			s.logger.Warn("Failed to convert template data to string", zap.String("key", key), zap.Error(err))
			continue
		}

		var templateInfo TemplateInfo
		if err := json.Unmarshal([]byte(templateData), &templateInfo); err != nil {
			s.logger.Warn("Failed to unmarshal template", zap.String("key", key), zap.Error(err))
			continue
		}

		// Remove content for list operation
		templateInfo.Content = nil
		templates = append(templates, &templateInfo)
	}

	return templates, nil
}

// DeleteTemplate deletes a template from ValKey
func (s *ValKeyTemplateStorage) DeleteTemplate(ctx context.Context, templateID string, isCustom bool) error {
	var keyPrefix string
	if isCustom {
		keyPrefix = TemplateCustomPrefix
	} else {
		keyPrefix = TemplateStandardPrefix
	}

	// Delete template content
	templateKey := keyPrefix + templateID
	cmd := s.client.B().Del().Key(templateKey).Build()
	if err := s.client.Do(ctx, cmd).Error(); err != nil {
		return fmt.Errorf("failed to delete template: %w", err)
	}

	// Delete template metadata
	metaKey := TemplateMetaPrefix + templateID
	cmd = s.client.B().Del().Key(metaKey).Build()
	if err := s.client.Do(ctx, cmd).Error(); err != nil {
		return fmt.Errorf("failed to delete template metadata: %w", err)
	}

	// Delete version/checksum
	versionKey := TemplateVersionPrefix + templateID
	cmd = s.client.B().Del().Key(versionKey).Build()
	if err := s.client.Do(ctx, cmd).Error(); err != nil {
		return fmt.Errorf("failed to delete template version: %w", err)
	}

	s.logger.Info("Template deleted successfully",
		zap.String("id", templateID),
		zap.Bool("custom", isCustom))

	return nil
}

// GetTemplateChecksum retrieves the checksum for a template
func (s *ValKeyTemplateStorage) GetTemplateChecksum(ctx context.Context, templateID string) (string, error) {
	versionKey := TemplateVersionPrefix + templateID
	cmd := s.client.B().Get().Key(versionKey).Build()
	resp := s.client.Do(ctx, cmd)
	if err := resp.Error(); err != nil {
		if valkey.IsValkeyNil(err) {
			return "", fmt.Errorf("template version not found: %s", templateID)
		}
		return "", fmt.Errorf("failed to get template checksum: %w", err)
	}

	checksum, err := resp.ToString()
	if err != nil {
		return "", fmt.Errorf("failed to convert checksum to string: %w", err)
	}

	return checksum, nil
}

// calculateChecksum calculates SHA256 checksum of template content
func (s *ValKeyTemplateStorage) calculateChecksum(content []byte) string {
	hash := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(hash[:])
}

// convertPlatformsToStrings converts Platform slice to string slice
func convertPlatformsToStrings(platforms []types.Platform) []string {
	result := make([]string, len(platforms))
	for i, platform := range platforms {
		result[i] = string(platform)
	}
	return result
}

// getDetectionType extracts detection type from DetectionConfig
func getDetectionType(detection types.DetectionConfig) string {
	if len(detection.Steps) > 0 {
		return detection.Steps[0].Type
	}
	return "unknown"
}

// getPlatformsFromDetection extracts platforms from DetectionConfig
func getPlatformsFromDetection(detection types.DetectionConfig) []string {
	var platforms []string
	platformSet := make(map[string]bool)

	for _, step := range detection.Steps {
		for _, platform := range step.Platforms {
			if !platformSet[string(platform)] {
				platforms = append(platforms, string(platform))
				platformSet[string(platform)] = true
			}
		}
	}

	// If no platforms specified, assume all platforms
	if len(platforms) == 0 {
		platforms = []string{"linux", "windows", "darwin"}
	}

	return platforms
}

// ValidateTemplate validates template content and structure
func (s *ValKeyTemplateStorage) ValidateTemplate(template *types.Template, content []byte) error {
	// Basic validation
	if template.ID == "" {
		return fmt.Errorf("template ID is required")
	}

	if len(content) == 0 {
		return fmt.Errorf("template content is required")
	}

	if len(content) > 1024*1024 { // 1MB limit
		return fmt.Errorf("template content exceeds 1MB limit")
	}

	if template.Info.Severity == "" {
		return fmt.Errorf("template severity is required")
	}

	// Validate severity
	validSeverities := map[string]bool{
		"critical": true,
		"high":     true,
		"medium":   true,
		"low":      true,
	}
	if !validSeverities[string(template.Info.Severity)] {
		return fmt.Errorf("invalid severity: %s", template.Info.Severity)
	}

	detectionType := getDetectionType(template.Detection)
	if !modules.IsKnownDetectionType(detectionType) {
		return fmt.Errorf(
			"invalid detection type: %s (known types: %v)",
			detectionType,
			modules.KnownDetectionTypeNames(),
		)
	}

	return nil
}
