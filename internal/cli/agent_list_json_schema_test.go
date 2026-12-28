package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func agentListJSONSchemaPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(lintJSONRepoRoot(t), "docs", "cli", "agent-list.schema.json")
}

func validateAgentListJSONInstance(t *testing.T, instance []byte) error {
	t.Helper()
	instPath := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(instPath, instance, 0o644); err != nil {
		return err
	}
	cmd := exec.Command("python3", "-c", lintJSONSchemaValidatePy, agentListJSONSchemaPath(t), instPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("schema validation failed: %w\n%s", err, out)
	}
	return nil
}

func TestAgentListJSONSchema_VersionConstMatchesFile(t *testing.T) {
	raw, err := os.ReadFile(agentListJSONSchemaPath(t))
	require.NoError(t, err)
	var schema map[string]any
	require.NoError(t, json.Unmarshal(raw, &schema))
	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok, "schema properties")
	version, ok := props["schema_version"].(map[string]any)
	require.True(t, ok, "schema_version property")
	constVal, ok := version["const"].(float64)
	require.True(t, ok, "schema_version.const should be a number")
	assert.Equal(t, float64(agentListJSONSchemaVersion), constVal)
}

func TestAgentListJSONSchema_Fixtures(t *testing.T) {
	requirePythonJSONSchema(t)
	root := filepath.Join(lintJSONRepoRoot(t), "internal", "cli", "testdata", "agent-list-json")

	for _, sub := range []string{"valid", "invalid"} {
		dir := filepath.Join(root, sub)
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.NotEmpty(t, entries)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			t.Run(sub+"/"+e.Name(), func(t *testing.T) {
				raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
				require.NoError(t, err)
				err = validateAgentListJSONInstance(t, raw)
				if sub == "valid" {
					require.NoError(t, err)
				} else {
					require.Error(t, err, "fixture must fail schema validation")
				}
			})
		}
	}
}

func TestAgentListJSONSchema_DocsExample(t *testing.T) {
	requirePythonJSONSchema(t)
	md, err := os.ReadFile(filepath.Join(lintJSONRepoRoot(t), "docs", "cli", "agent.md"))
	require.NoError(t, err)
	const marker = "fullsend agent list --json\n```\n"
	i := bytes.Index(md, []byte(marker))
	require.GreaterOrEqual(t, i, 0, "docs/cli/agent.md must include an `agent list --json` example")
	const start = "```json\n"
	k := bytes.Index(md[i:], []byte(start))
	require.GreaterOrEqual(t, k, 0, "docs/cli/agent.md must include a json example after `agent list --json`")
	rest := md[i+k+len(start):]
	j := bytes.Index(rest, []byte("\n```"))
	require.GreaterOrEqual(t, j, 0)
	require.NoError(t, validateAgentListJSONInstance(t, rest[:j]))
}

func TestAgentListJSONSchema_LiveOutput(t *testing.T) {
	requirePythonJSONSchema(t)

	t.Run("agents", func(t *testing.T) {
		dir := t.TempDir()
		writeAgentListFixture(t, dir)
		stdout, _, err := executeLintStreams(newAgentListCmd(), []string{"--fullsend-dir", dir, "--json"})
		require.NoError(t, err)
		require.NoError(t, validateAgentListJSONInstance(t, []byte(stdout)))
	})

	t.Run("empty", func(t *testing.T) {
		dir := t.TempDir()
		writePerRepoConfig(t, dir, "")
		stdout, _, err := executeLintStreams(newAgentListCmd(), []string{"--fullsend-dir", dir, "--json"})
		require.NoError(t, err)
		require.NoError(t, validateAgentListJSONInstance(t, []byte(stdout)))
	})

	t.Run("cleared subagent", func(t *testing.T) {
		dir := t.TempDir()
		writePerRepoConfig(t, dir, `agents:
  - name: review
    subagents:
      correctness: null
`)
		stdout, _, err := executeLintStreams(newAgentListCmd(), []string{"--fullsend-dir", dir, "--json"})
		require.NoError(t, err)
		require.NoError(t, validateAgentListJSONInstance(t, []byte(stdout)))
	})
}
