package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/fullsend-ai/fullsend/internal/config"
	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// This file is a host-to-host handoff, outside output/, the target repository,
// and sandbox mounts. CI creates a fresh path for each invocation. It records
// the actual runtime decision, never a later read of a mutable PR description.
type runArtifactPolicy struct {
	Version    int    `json:"version"`
	Content    string `json:"content"`
	JiraAccess bool   `json:"jira_access"`
}

// An invalid artifacts.content or artifacts.by_source setting does not stop
// the run: it warns and records content "none", so artifacts stay withheld and
// the real Jira-access decision is kept. Any other resolution failure, and a
// failed write, still returns an error.
func writeRunArtifactPolicy(path, directory, eventFile string, jiraAccess bool, printer *ui.Printer) error {
	level := ""
	res, err := resolveArtifactLevel(directory, eventFile, jiraAccess)
	var settingErr *artifactSettingError
	switch {
	case err == nil:
		level = res.level
	case errors.As(err, &settingErr):
		if printer != nil {
			printer.StepWarn("Artifact settings are invalid; recording artifact content \"none\" so run artifacts are withheld: " +
				agentruntime.SanitizeOutput(err.Error()))
		}
		level = config.ArtifactContentNone
	default:
		return fmt.Errorf("resolving run artifact policy: %w", err)
	}
	data, _ := json.Marshal(runArtifactPolicy{Version: 1, Content: level, JiraAccess: jiraAccess})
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
