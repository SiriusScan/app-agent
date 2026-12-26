package executor

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/SiriusScan/app-agent/internal/template/types"
)

// engineVersion is part of every revision. Raise it when a change to the
// executor or to a detection module can make the same template match something
// else than before. An older finding is then not marked resolved by the new code.
const engineVersion = 1

// revision returns the fingerprint of what a template detects, or "" if its
// config cannot be written as JSON. The clean_ fields are left out: they say what
// is safe, not what is detected. The weight only affects the confidence.
func revision(findingID string, detection types.DetectionConfig) string {
	type step struct {
		Type      string           `json:"type"`
		Platforms []types.Platform `json:"platforms"`
		Config    map[string]any   `json:"config"`
	}
	steps := make([]step, 0, len(detection.Steps))
	for _, s := range detection.Steps {
		config := make(map[string]any, len(s.Config))
		for key, value := range s.Config {
			if key != "clean_regex" && key != "clean_before" && key != "clean_unless" {
				config[key] = value
			}
		}
		steps = append(steps, step{Type: s.Type, Platforms: s.Platforms, Config: config})
	}

	// encoding/json sorts map keys, so equal content gives equal bytes.
	data, err := json.Marshal(struct {
		Engine    int                  `json:"engine"`
		FindingID string               `json:"finding_id"`
		Logic     types.DetectionLogic `json:"logic"`
		Steps     []step               `json:"steps"`
	}{engineVersion, findingID, detection.Logic, steps})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}
