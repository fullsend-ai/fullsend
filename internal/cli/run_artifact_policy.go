package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// runArtifactPolicy is a host-to-host handoff, outside output/, the target
// repository, and sandbox mounts. CI creates a fresh path for each invocation.
// It records the actual runtime decision, never a later read of a mutable PR description.
type runArtifactPolicy struct {
	Version    int    `json:"version"`
	Content    string `json:"content"`
	JiraAccess bool   `json:"jira_access"`
}

// writeRunArtifactPolicy records the run decision. Invalid artifacts.content
// or artifacts.by_source settings do not stop the run: it warns and records
// content "none", so artifacts stay withheld and the real Jira-access decision
// is kept. Any other resolution failure, and a failed write, still returns an error.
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
	data, err := json.Marshal(runArtifactPolicy{Version: 1, Content: level, JiraAccess: jiraAccess})
	if err != nil {
		return fmt.Errorf("encoding run artifact policy: %w", err)
	}
	if err := publishRunArtifactPolicy(path, data); err != nil {
		return fmt.Errorf("writing run artifact policy: %w", err)
	}
	return nil
}

func readRunArtifactPolicy(path string) (runArtifactPolicy, error) {
	var policy runArtifactPolicy
	data, err := loadRunArtifactPolicy(path)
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

// validateRunArtifactPolicyPath confines policy files to a private directory
// under the CI runner's temporary root (or the OS temporary root locally).
// This is containment, not authentication against another process running as
// the runner user.
func validateRunArtifactPolicyPath(name string) (string, error) {
	root := os.Getenv("RUNNER_TEMP")
	if root == "" {
		root = os.TempDir()
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolving policy root: %w", err)
	}
	if !filepath.IsAbs(name) || filepath.Clean(name) != name || filepath.Base(name) != "policy.json" {
		return "", fmt.Errorf("policy must be an absolute policy.json path in a private runner temporary directory")
	}
	parent := filepath.Dir(name)
	rel, err := filepath.Rel(root, parent)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("policy directory is outside the runner temporary root")
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolving policy root: %w", err)
	}
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", fmt.Errorf("resolving policy directory: %w", err)
	}
	if realParent != filepath.Join(realRoot, rel) || !strings.HasPrefix(filepath.Base(parent), "fullsend-artifact-policy.") {
		return "", fmt.Errorf("policy directory must not traverse symlinks and must be allocated for this run")
	}
	info, err := os.Stat(realParent)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("policy directory must have mode 0700")
	}
	return filepath.Join(realParent, "policy.json"), nil
}

func checkRunArtifactPolicyFile(name string) (os.FileInfo, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, fmt.Errorf("policy must be a regular file with mode 0600")
	}
	return info, nil
}

func publishRunArtifactPolicy(name string, data []byte) error {
	name, err := validateRunArtifactPolicyPath(name)
	if err != nil {
		return err
	}
	if _, err := checkRunArtifactPolicyFile(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(name), ".policy-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}

	return os.Rename(f.Name(), name)
}

func loadRunArtifactPolicy(name string) ([]byte, error) {
	name, err := validateRunArtifactPolicyPath(name)
	if err != nil {
		return nil, err
	}
	before, err := checkRunArtifactPolicyFile(name)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, after) {
		return nil, fmt.Errorf("policy file changed while opening")
	}
	return io.ReadAll(f)
}
