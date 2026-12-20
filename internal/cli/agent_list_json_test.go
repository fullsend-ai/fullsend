package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/ui"
)

const (
	agentListTestHash     = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	agentListTestBaseHash = "1111111111111111111111111111111111111111111111111111111111111111"
	agentListTestBaseSHA  = "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	agentListTestTrigger  = `event.transition.kind == "comment_added"`
)

// writeAgentListFixture registers a built-in override, a pinned URL agent
// with a trigger, a local harness with a pinned base: URL and a local
// harness without base:.
func writeAgentListFixture(t *testing.T, dir string) {
	t.Helper()
	writePerRepoConfig(t, dir, `agents:
  - name: triage
    runtime: claude
    model: sonnet
    effort: high
    subagents:
      default: haiku
    harness:
      timeout_minutes: 30
  - name: docs
    source: "https://raw.githubusercontent.com/org/agents/`+testCommitSHA+`/harness/docs.yaml#sha256=`+agentListTestHash+`"
    ref: main
    model: opus
    trigger: '`+agentListTestTrigger+`'
  - harness/code.yaml
  - harness/plain.yaml
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	codeYAML := "base: https://raw.githubusercontent.com/org/agents/" + agentListTestBaseSHA +
		"/harness/code.yaml#sha256=" + agentListTestBaseHash + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "code.yaml"), []byte(codeYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "plain.yaml"), []byte("role: triage\n"), 0o644))
}

func decodeAgentListJSON(t *testing.T, stdout string) agentListJSON {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stdout))
	dec.DisallowUnknownFields()
	var doc agentListJSON
	require.NoError(t, dec.Decode(&doc), "stdout must be one JSON document, got %q", stdout)
	assert.False(t, dec.More(), "stdout must not contain a second JSON value")
	return doc
}

// TestRunAgentList_TableUnchanged pins the text table: --json must not
// change it.
func TestRunAgentList_TableUnchanged(t *testing.T) {
	dir := t.TempDir()
	writeAgentListFixture(t, dir)

	var buf strings.Builder
	require.NoError(t, runAgentList(dir, ui.New(&buf)))

	want := "NAME    SOURCE\n" +
		"triage  (built-in)  [runtime=claude model=sonnet effort=high subagents: default=haiku harness]\n" +
		"docs    https://raw.githubusercontent.com/org/agents/" + testCommitSHA + "/harness/docs.yaml  [model=opus trigger]\n" +
		"code    harness/code.yaml\n" +
		"plain   harness/plain.yaml\n"
	assert.Equal(t, want, buf.String())
}

func TestAgentListCmd_JSON(t *testing.T) {
	dir := t.TempDir()
	writeAgentListFixture(t, dir)

	stdout, stderr, err := executeLintStreams(newAgentListCmd(), []string{"--fullsend-dir", dir, "--json"})
	require.NoError(t, err)
	assert.Empty(t, stderr)

	doc := decodeAgentListJSON(t, stdout)
	assert.Equal(t, agentListJSONSchemaVersion, doc.SchemaVersion)
	require.Len(t, doc.Agents, 4)

	haiku := "haiku"
	assert.Equal(t, agentListEntry{
		Name:      "triage",
		Kind:      "built-in",
		Runtime:   "claude",
		Model:     "sonnet",
		Effort:    "high",
		Subagents: map[string]*string{"default": &haiku},
		Harness:   true,
	}, doc.Agents[0])

	assert.Equal(t, agentListEntry{
		Name:      "docs",
		Kind:      "url",
		Source:    "https://raw.githubusercontent.com/org/agents/" + testCommitSHA + "/harness/docs.yaml",
		SHA:       testCommitSHA,
		Ref:       "main",
		Integrity: agentListTestHash,
		Model:     "opus",
		Trigger:   agentListTestTrigger,
	}, doc.Agents[1])

	assert.Equal(t, agentListEntry{
		Name:   "code",
		Kind:   "local",
		Source: "harness/code.yaml",
		Base: &agentListBase{
			Source:    "https://raw.githubusercontent.com/org/agents/" + agentListTestBaseSHA + "/harness/code.yaml",
			SHA:       agentListTestBaseSHA,
			Integrity: agentListTestBaseHash,
		},
	}, doc.Agents[2])

	assert.Equal(t, agentListEntry{
		Name:   "plain",
		Kind:   "local",
		Source: "harness/plain.yaml",
	}, doc.Agents[3])
}

func TestAgentListCmd_JSONEmpty(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	stdout, stderr, err := executeLintStreams(newAgentListCmd(), []string{"--fullsend-dir", dir, "--json"})
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.JSONEq(t, `{"schema_version": 1, "agents": []}`, stdout)
}

func TestAgentListCmd_JSONClearedSubagent(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: review
    subagents:
      correctness: null
`)

	stdout, _, err := executeLintStreams(newAgentListCmd(), []string{"--fullsend-dir", dir, "--json"})
	require.NoError(t, err)
	assert.Contains(t, stdout, `"correctness": null`)
}

func TestAgentListCmd_JSONUnreadableLocalHarness(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/missing.yaml
`)

	stdout, stderr, err := executeLintStreams(newAgentListCmd(), []string{"--fullsend-dir", dir, "--json"})
	require.NoError(t, err)
	assert.Contains(t, stderr, `agent "missing": base not listed`)

	doc := decodeAgentListJSON(t, stdout)
	require.Len(t, doc.Agents, 1)
	assert.Equal(t, agentListEntry{Name: "missing", Kind: "local", Source: "harness/missing.yaml"}, doc.Agents[0])
}

func TestAgentListCmd_JSONConfigError(t *testing.T) {
	t.Run("missing config", func(t *testing.T) {
		stdout, _, err := executeLintStreams(newAgentListCmd(), []string{"--fullsend-dir", filepath.Join(t.TempDir(), "nope"), "--json"})
		require.Error(t, err)
		assert.Empty(t, stdout)
	})

	t.Run("invalid agents", func(t *testing.T) {
		dir := t.TempDir()
		writePerRepoConfig(t, dir, `agents:
  - name: Ping
    source: harness/a.yaml
  - name: ping
    source: harness/b.yaml
`)
		stdout, _, err := executeLintStreams(newAgentListCmd(), []string{"--fullsend-dir", dir, "--json"})
		require.Error(t, err)
		assert.Empty(t, stdout)
	})
}

func TestSplitAgentSource(t *testing.T) {
	tests := []struct {
		name, raw, source, sha, integrity string
	}{
		{name: "empty"},
		{name: "local", raw: "harness/lint.yaml", source: "harness/lint.yaml"},
		{
			name:   "url without hash",
			raw:    "https://example.com/org/repo/" + testCommitSHA + "/h.yaml",
			source: "https://example.com/org/repo/" + testCommitSHA + "/h.yaml",
			sha:    testCommitSHA,
		},
		{
			name:      "url with hash",
			raw:       "https://example.com/org/repo/" + testCommitSHA + "/h.yaml#sha256=" + agentListTestHash,
			source:    "https://example.com/org/repo/" + testCommitSHA + "/h.yaml",
			sha:       testCommitSHA,
			integrity: agentListTestHash,
		},
		{
			name:   "unpinned url",
			raw:    "https://example.com/org/repo/main/h.yaml",
			source: "https://example.com/org/repo/main/h.yaml",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, sha, integrity := splitAgentSource(tt.raw)
			assert.Equal(t, tt.source, source)
			assert.Equal(t, tt.sha, sha)
			assert.Equal(t, tt.integrity, integrity)
		})
	}
}
