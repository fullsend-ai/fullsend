package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestFixJiraLookupOldCLIAndMalformedOutput(t *testing.T) {
	var workflow struct {
		Jobs map[string]struct {
			Steps []actionStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t), &workflow))
	var script string
	for _, step := range workflow.Jobs["fix"].Steps {
		if step.Name == "Resolve fix Jira origin" {
			script = step.Run
		}
	}
	require.NotEmpty(t, script)
	for _, tc := range []struct{ name, cli, want string }{
		{"old CLI", "exit 1", "unavailable"},
		{"bad JSON", "printf '%s' broken", "unavailable"},
		{"missing status", "printf '%s' '{}'", "unavailable"},
		{"multiple results", `printf '%s' '{"status":"available"}{"status":"available"}'`, "unavailable"},
		{"multiline status", `printf '%s' '{"status":"available\nother=value"}'`, "unavailable"},
		{"available", `printf '%s' '{"status":"available"}'`, "available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend"), []byte("#!/bin/sh\n"+tc.cli+"\n"), 0o700))
			output := filepath.Join(dir, "outputs")
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "GITHUB_OUTPUT="+output, "SOURCE_REPO=org/repo", "PR_NUMBER=42")
			logs, err := cmd.CombinedOutput()
			require.NoError(t, err, string(logs))
			data, err := os.ReadFile(output)
			require.NoError(t, err)
			assert.Equal(t, "status="+tc.want+"\n", string(data))
			if tc.want == "unavailable" {
				assert.Contains(t, string(logs), "::warning::")
			}
		})
	}
}

func TestRepeatedSourceInstallUsesIndependentCheckout(t *testing.T) {
	steps := loadRootActionSteps(t)
	dir := t.TempDir()
	// Emulate Git's remote-already-exists failure, without a network request.
	git := `#!/bin/sh
set -eu
if [ "$1" = init ]; then mkdir -p "$2/.git"; exit 0; fi
if [ "$1" = -C ]; then
  checkout=$2; shift 2
  if [ "$1" = remote ]; then
    test ! -e "$checkout/.git/origin"
    touch "$checkout/.git/origin"
  fi
fi
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(git), 0o700))
	var paths []string
	for range 2 {
		output := filepath.Join(t.TempDir(), "outputs")
		cmd := exec.Command("bash", "-c", steps["Clone fullsend at ref for source build"].Run)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output,
			"SOURCE_REF=0123456789012345678901234567890123456789", "GH_TOKEN=fixture-token", "DOWNLOAD_OUTCOME=skipped")
		logs, err := cmd.CombinedOutput()
		require.NoError(t, err, string(logs))
		data, err := os.ReadFile(output)
		require.NoError(t, err)
		paths = append(paths, strings.TrimSpace(strings.TrimPrefix(string(data), "source-dir=")))
	}
	assert.NotEqual(t, paths[0], paths[1])
	assert.Contains(t, steps["Build fullsend from source"].Run, `cd "${SOURCE_DIR}"`)
}

func TestJiraPrivacyPolicyHandoffOnBothForges(t *testing.T) {
	steps := loadRootActionSteps(t)
	assert.Contains(t, steps["Allocate run artifact policy"].Run, `${RUNNER_TEMP}/fullsend-artifact-policy.`)
	assert.Contains(t, steps["Run fullsend"].Run, `--artifact-policy-file "${ARTIFACT_POLICY_FILE}"`)
	assert.Contains(t, steps["Prepare fullsend artifacts"].Run, `--run-policy-file "${ARTIFACT_POLICY_FILE}"`)
	assert.Contains(t, steps["Remove run artifact policy"].If, "always()")
	raw, err := GitLabPerRepoFile(".gitlab/ci/scripts/run-agent-job.sh")
	require.NoError(t, err)
	script := string(raw)
	assert.Contains(t, script, `_FS_EXIT_CLEANUP+=("${_FS_ARTIFACT_POLICY_FILE}")`)
	assert.Contains(t, script, `--artifact-policy-file "${_FS_ARTIFACT_POLICY_FILE}"`)
	assert.Contains(t, script, `--run-policy-file "${_FS_ARTIFACT_POLICY_FILE}"`)
}
