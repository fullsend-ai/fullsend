package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestJiraFixPrivacyPolicy(t *testing.T) {
	for _, source := range []string{"github", "gitlab"} {
		for _, levels := range []struct{ forge, jira, want string }{
			{"all", "metadata", "metadata"}, {"metadata", "all", "metadata"},
			{"all", "none", "none"}, {"none", "metadata", "none"},
		} {
			t.Run(source+"/"+levels.forge+"/"+levels.jira, func(t *testing.T) {
				cfg := "artifacts:\n  by_source:\n    " + source + ": " + levels.forge + "\n    jira: " + levels.jira + "\nprogress:\n  by_source:\n    " + source + ": tools\n    jira: quiet\n"
				dir, output, artifact := prepareFixture(t, cfg)
				event := filepath.Join(t.TempDir(), "event.json")
				require.NoError(t, os.WriteFile(event, []byte(strings.ReplaceAll(prepareGitHubEvent, "github", source)), 0o600))
				rc, err := loadRunConfig(filepath.Join(dir, "config.yaml"))
				require.NoError(t, err)
				level, rule := resolveRunProgressVerbosity(rc, dir, event, true)
				assert.Equal(t, "quiet", level)
				assert.Contains(t, rule, "Jira access")
				level, _ = resolveRunProgressVerbosity(rc, dir, event, false)
				assert.Equal(t, "tools", level, "ordinary fixes use only their forge policy")
				policyFile := newRunPolicyPath(t)
				require.NoError(t, writeRunArtifactPolicy(policyFile, dir, event, true, nil))
				info, err := os.Stat(policyFile)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
				// Even if later configuration or the PR description changes, the
				// recorded restriction cannot be lowered during artifact preparation.
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("artifacts:\n  content: all\n"), 0o600))
				got, err := runPrepareArtifacts(output, artifact, dir, event, &bytes.Buffer{}, policyFile)
				require.NoError(t, err)
				assert.Equal(t, levels.want, got)
				files := preparedFiles(t, artifact)
				for _, file := range files {
					assert.NotContains(t, file, "transcripts")
				}
				if levels.want == "none" {
					assert.Empty(t, files)
				} else {
					assert.Contains(t, files, prepareTestRunDir+"/metrics.json")
				}
			})
		}
	}
}

func TestRunArtifactPolicyFailsClosed(t *testing.T) {
	dir, output, artifact := prepareFixture(t, "")
	path := newRunPolicyPath(t)
	for _, data := range []string{"", "{", `{"version":2,"content":"all"}`, `{"version":1,"content":"unsafe"}`} {
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		_, err := runPrepareArtifacts(output, artifact, dir, "", &bytes.Buffer{}, path)
		require.Error(t, err)
		assert.Empty(t, preparedFiles(t, artifact))
	}
	require.NoError(t, os.Remove(path))
	_, err := runPrepareArtifacts(output, artifact, dir, "", &bytes.Buffer{}, path)
	require.Error(t, err)
	assert.Empty(t, preparedFiles(t, artifact))
	require.Error(t, writeRunArtifactPolicy(filepath.Join(t.TempDir(), "missing", "policy"), dir, "", true, nil))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("artifacts:\n  content: all\n  by_source:\n    github: all\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "event.json"), []byte("{"), 0o600))
	require.Error(t, writeRunArtifactPolicy(path, dir, filepath.Join(dir, "event.json"), true, nil), "an unreadable event is not an artifact setting")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("artifacts: ["), 0o600))
	require.Error(t, writeRunArtifactPolicy(path, dir, "", true, nil), "an unparsable config is not an artifact setting")
}

func TestWriteRunArtifactPolicyInvalidSettings(t *testing.T) {
	for _, cfg := range []string{
		"artifacts:\n  content: unsafe\n",
		"artifacts:\n  by_source:\n    jira: unsafe\n",
		"artifacts:\n  by_source:\n    Jira: all\n",
	} {
		for _, jira := range []bool{false, true} {
			dir, output, artifact := prepareFixture(t, cfg)
			path := newRunPolicyPath(t)
			var out bytes.Buffer
			require.NoError(t, writeRunArtifactPolicy(path, dir, "", jira, ui.New(&out)))
			assert.Contains(t, out.String(), "recording artifact content")
			policy, err := readRunArtifactPolicy(path)
			require.NoError(t, err)
			assert.Equal(t, "none", policy.Content)
			assert.Equal(t, jira, policy.JiraAccess, "the Jira-access decision is preserved")
			// The config is still invalid, so preparation also fails closed.
			_, err = runPrepareArtifacts(output, artifact, dir, "", &bytes.Buffer{}, path)
			require.Error(t, err)
			assert.Empty(t, preparedFiles(t, artifact))
		}
	}
	// A policy-file write failure stays fatal even for invalid settings.
	dir, _, _ := prepareFixture(t, "artifacts:\n  content: unsafe\n")
	require.Error(t, writeRunArtifactPolicy(filepath.Join(t.TempDir(), "missing", "policy"), dir, "", false, nil))
}

func TestPrepareArtifactsRunnerPolicyFlag(t *testing.T) {
	dir, output, artifact := prepareFixture(t, "artifacts:\n  by_source:\n    jira: metadata\n")
	path := newRunPolicyPath(t)
	require.NoError(t, writeRunArtifactPolicy(path, dir, "", true, nil))
	level, err := runPrepareCmd(t, "--output-dir", output, "--artifact-dir", artifact, "--fullsend-dir", dir, "--run-policy-file", path)
	require.NoError(t, err)
	assert.Equal(t, "metadata", level)
	_, err = runPrepareCmd(t, "--output-dir", output, "--artifact-dir", artifact, "--fullsend-dir", dir, "--run-policy-file", "")
	require.Error(t, err, "an explicitly supplied empty path must not bypass policy validation")
	assert.Empty(t, preparedFiles(t, artifact))
	assert.Contains(t, publicTranscriptWarning(artifactResolution{source: "github", level: "all", jiraAccess: true}), "Run can read jira")
}

// CI allocates an empty policy file before the run. When startup fails before
// the runner records the policy, that file stays empty; it must never be read
// as "no Jira access", whatever artifacts.content allows.
func TestRunArtifactPolicyEarlyStartupFailureWithholds(t *testing.T) {
	dir, output, artifact := prepareFixture(t, "artifacts:\n  content: all\n")
	path := newRunPolicyPath(t)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	var stderr bytes.Buffer
	level, err := runPrepareArtifacts(output, artifact, dir, "", &stderr, path)
	require.Error(t, err)
	assert.Empty(t, level)
	assert.Contains(t, err.Error(), "policy is empty")
	assert.Contains(t, stderr.String(), "run stopped before recording it")
	assert.Empty(t, preparedFiles(t, artifact), "the raw output must not be uploaded in its place")
	_, err = readRunArtifactPolicy(path)
	assert.ErrorContains(t, err, "policy is empty")
	require.NoError(t, os.WriteFile(path, []byte(" \n"), 0o600))
	_, err = readRunArtifactPolicy(path)
	assert.ErrorContains(t, err, "policy is empty")
}

func newRunPolicyPath(t *testing.T) string {
	t.Helper()
	root := os.Getenv("RUNNER_TEMP")
	if root == "" {
		root = os.TempDir()
	}
	dir, err := os.MkdirTemp(root, "fullsend-artifact-policy.")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "policy.json")
}
