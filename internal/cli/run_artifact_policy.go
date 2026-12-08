package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"github.com/fullsend-ai/fullsend/internal/config"
)

// This file is a host-to-host handoff, outside output/, the target repository,
// and sandbox mounts. CI creates a fresh path for each invocation. It records
// the actual runtime decision, never a later read of a mutable PR description.
type runArtifactPolicy struct {
	Version    int    `json:"version"`
	Content    string `json:"content"`
	JiraAccess bool   `json:"jira_access"`
}

func writeRunArtifactPolicy(path, directory, eventFile string, jiraAccess bool) error {
	res, err := resolveArtifactLevel(directory, eventFile, jiraAccess)
	if err != nil {
		return fmt.Errorf("resolving run artifact policy: %w", err)
	}
	data, _ := json.Marshal(runArtifactPolicy{Version: 1, Content: res.level, JiraAccess: jiraAccess})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("writing run artifact policy: %w", err)
	}
	return nil
}

func readRunArtifactPolicy(path string) (runArtifactPolicy, error) {
	var policy runArtifactPolicy
	data, err := os.ReadFile(path)
	if err != nil {
		return policy, fmt.Errorf("reading runner artifact policy: %w", err)
	}
	// CI allocates an empty file before the run. It stays empty when startup
	// fails before the policy is recorded, which says nothing about whether
	// Jira access was enabled, so the upload is withheld.
	if len(bytes.TrimSpace(data)) == 0 {
		return policy, fmt.Errorf("runner artifact policy is empty: the run stopped before recording it, so Jira access cannot be ruled out")
	}
	if err := json.Unmarshal(data, &policy); err != nil {
		return policy, fmt.Errorf("invalid runner artifact policy: %w", err)
	}
	if policy.Version != 1 || (policy.Content != config.ArtifactContentAll && policy.Content != config.ArtifactContentMetadata && policy.Content != config.ArtifactContentNone) {
		return policy, fmt.Errorf("invalid runner artifact policy version or content level")
	}
	return policy, nil
}
