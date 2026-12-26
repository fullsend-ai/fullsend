package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Commits of the fake agents repositories used by the ref tests.
const (
	refTestTagSHA    = "a0a1a2a3a4a5a6a7a8a9b0b1b2b3b4b5b6b7b8b9" // tag v1
	refTestBranchSHA = "c0c1c2c3c4c5c6c7c8c9d0d1d2d3d4d5d6d7d8d9" // branch main
	refTestOldSHA    = "e0e1e2e3e4e5e6e7e8e9f0f1f2f3f4f5f6f7f8f9" // current pin
	refTestOldHash   = "1111111111111111111111111111111111111111111111111111111111111111"
)

// stubRepinFetch serves agent update's content fetches from contents,
// keyed by full URL, and fails any other URL.
func stubRepinFetch(t *testing.T, contents map[string][]byte) {
	t.Helper()
	orig := fetchRepinContentFn
	fetchRepinContentFn = func(_ context.Context, url string) ([]byte, error) {
		if data, ok := contents[url]; ok {
			return data, nil
		}
		return nil, fmt.Errorf("no content for %s", url)
	}
	t.Cleanup(func() { fetchRepinContentFn = orig })
}

// refTestRaw is the raw.githubusercontent.com URL of path in owner/repo
// at sha.
func refTestRaw(repo, sha, path string) string {
	return buildRawURL("org", repo, sha, path)
}

// refTestPinned is refTestRaw with an integrity hash fragment.
func refTestPinned(repo, sha, path, hash string) string {
	return refTestRaw(repo, sha, path) + "#sha256=" + hash
}

// refTestClient returns a fake forge client where org/<repo> has tag v1
// at refTestTagSHA and branch main at refTestBranchSHA, and main is the
// default branch.
func refTestClient(repos ...string) *forge.FakeClient {
	client := forge.NewFakeClient()
	for _, repo := range repos {
		client.Repos = append(client.Repos, forge.Repository{FullName: "org/" + repo, DefaultBranch: "main"})
		client.BranchRefs["org/"+repo+"/main"] = refTestBranchSHA
		client.Refs["org/"+repo+"/tags/v1"] = refTestTagSHA
	}
	return client
}

func refTestAgent(t *testing.T, dir, name string) config.AgentEntry {
	t.Helper()
	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	entry, found := config.AgentSettingsFor(cfg.AgentEntries(), name)
	require.True(t, found, "agent %q not found", name)
	return entry
}

func TestRunAgentUpdate_TagPinsCommitAndRecordsRef(t *testing.T) {
	content := []byte("role: triage\nrelease: v1\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)

	var buf strings.Builder
	err := runAgentUpdate(context.Background(), "triage", "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)

	entry := refTestAgent(t, dir, "triage")
	assert.Equal(t, refTestPinned("agents", refTestTagSHA, "harness/triage.yaml", fetch.ComputeSHA256(content)), entry.Source)
	assert.Equal(t, "tag:v1", entry.Ref, "a tag is recorded as tag:<name>")
	assert.Contains(t, buf.String(), "org/agents@v1")
	assert.Contains(t, buf.String(), refTestOldSHA[:12]+" -> "+refTestTagSHA[:12])
}

func TestRunAgentUpdate_BranchPinsCommitAndRecordsRef(t *testing.T) {
	content := []byte("role: triage\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestBranchSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - source: "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
    ref: tag:v0
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)

	err := runAgentUpdate(context.Background(), "triage", "main", dir, refTestClient("agents"), ui.New(&strings.Builder{}))
	require.NoError(t, err)

	entry := refTestAgent(t, dir, "triage")
	assert.Contains(t, entry.Source, refTestBranchSHA)
	assert.Equal(t, "main", entry.Ref, "a branch is recorded by name, replacing the stored ref")
}

func TestRunAgentUpdate_RefResolvesBranchBeforeTag(t *testing.T) {
	content := []byte("role: triage\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestBranchSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)

	client := refTestClient("agents")
	client.BranchRefs["org/agents/v1"] = refTestBranchSHA // branch and tag share the name

	err := runAgentUpdate(context.Background(), "triage", "v1", dir, client, ui.New(&strings.Builder{}))
	require.NoError(t, err)

	entry := refTestAgent(t, dir, "triage")
	assert.Contains(t, entry.Source, refTestBranchSHA)
	assert.Equal(t, "v1", entry.Ref)
}

func TestRunAgentUpdate_MissingRefFailsWithoutFallback(t *testing.T) {
	stubRepinFetch(t, nil)

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	before, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)

	var buf strings.Builder
	err = runAgentUpdate(context.Background(), "triage", "nosuchref", dir, refTestClient("agents"), ui.New(&buf))
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err), "expected not-found error, got %v", err)
	assert.Contains(t, err.Error(), `ref "nosuchref" not found as a branch or tag in org/agents`)
	assert.NotContains(t, buf.String(), "Resolved to", "must not fall back to the default branch")

	after, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "config must be unchanged")
}

func TestRunAgentUpdate_RefLookupErrorIsReported(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	client := refTestClient("agents")
	client.Errors["GetBranchRef"] = fmt.Errorf("rate limited")

	err := runAgentUpdate(context.Background(), "triage", "v1", dir, client, ui.New(&strings.Builder{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `resolving ref "v1"`)
	assert.Contains(t, err.Error(), "rate limited")
}

func TestRunAgentUpdate_InvalidResolvedRefSHA(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	client := refTestClient("agents")
	client.Refs["org/agents/tags/v1"] = "not-a-sha"

	err := runAgentUpdate(context.Background(), "triage", "v1", dir, client, ui.New(&strings.Builder{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolved ref is not a valid commit SHA")
}

func TestRunAgentUpdate_NonGitHubRejectsRef(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "https://example.com/org/agents/`+refTestOldSHA+`/harness/lint.yaml#sha256=`+refTestOldHash+`"
allowed_remote_resources:
  - "https://example.com/org/agents/"
`)

	err := runAgentUpdate(context.Background(), "lint", "v1", dir, refTestClient("agents"), ui.New(&strings.Builder{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-GitHub URL agents require an explicit SHA")
	assert.Contains(t, err.Error(), `"v1"`)
}

func TestRunAgentUpdate_UnchangedPinIsNotRewritten(t *testing.T) {
	content := []byte("role: triage\n")
	hash := fetch.ComputeSHA256(content)
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - source: "`+refTestPinned("agents", refTestTagSHA, "harness/triage.yaml", hash)+`"
    ref: tag:v1
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	// A write would produce the same bytes, so make the file read-only:
	// an attempted write fails the update (for a non-root test user).
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Chmod(path, 0o444))
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })

	var buf strings.Builder
	err := runAgentUpdate(context.Background(), "triage", "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err, "an unchanged pin must not write config.yaml")
	assert.Contains(t, buf.String(), `Agent "triage" unchanged at `+refTestTagSHA[:12])
}

func TestRunAgentUpdate_ExplicitSHAKeepsStoredRef(t *testing.T) {
	content := []byte("role: triage\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - source: "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
    ref: release-1.0
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)

	// No forge client: a SHA needs no resolution.
	err := runAgentUpdate(context.Background(), "triage", refTestTagSHA, dir, nil, ui.New(&strings.Builder{}))
	require.NoError(t, err)

	entry := refTestAgent(t, dir, "triage")
	assert.Contains(t, entry.Source, refTestTagSHA)
	assert.Equal(t, "release-1.0", entry.Ref, "an explicit SHA keeps the stored ref")
}

func TestRunAgentUpdate_BaseLayerRefNotCopiedIntoOverlay(t *testing.T) {
	content := []byte("role: triage\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`version: "1"
agents:
  - name: triage
    source: "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
    ref: main
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`), 0o644))
	writePerRepoConfig(t, dir, "")

	err := runAgentUpdate(context.Background(), "triage", refTestTagSHA, dir, nil, ui.New(&strings.Builder{}))
	require.NoError(t, err)
	overlay, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.NotContains(t, string(overlay), "ref:", "the base layer's ref must not be frozen into config.yaml")

	// A ref given on the command line is recorded on the overlay entry.
	err = runAgentUpdate(context.Background(), "triage", "v1", dir, refTestClient("agents"), ui.New(&strings.Builder{}))
	require.NoError(t, err)
	overlay, err = os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(overlay), "ref: tag:v1")
	base, err := os.ReadFile(filepath.Join(dir, "config.base.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(base), "ref: main", "config.base.yaml is not edited")
	assert.Equal(t, "tag:v1", refTestAgent(t, dir, "triage").Ref)
}

func TestRunAgentUpdate_LocalHarnessTagRecordsRef(t *testing.T) {
	content := []byte("role: coder\n")
	hash := fetch.ComputeSHA256(content)
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/code.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
`)
	oldBase := refTestPinned("agents", refTestOldSHA, "harness/code.yaml", refTestOldHash)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "code.yaml"),
		[]byte("# keep\nbase: "+oldBase+"\nrole: coder\n"), 0o644))

	var buf strings.Builder
	err := runAgentUpdate(context.Background(), "code", "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dir, "code.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "base: "+refTestPinned("agents", refTestTagSHA, "harness/code.yaml", hash))
	assert.Contains(t, string(got), "# keep")

	entry := refTestAgent(t, dir, "code")
	assert.Equal(t, "code.yaml", entry.Source)
	assert.Equal(t, "tag:v1", entry.Ref, "the ref is recorded so a bare update re-resolves it")
	assert.Contains(t, buf.String(), refTestOldSHA[:12]+" -> "+refTestTagSHA[:12])
}

func TestRunAgentUpdate_LocalHarnessUnchangedLeavesFiles(t *testing.T) {
	content := []byte("role: coder\n")
	hash := fetch.ComputeSHA256(content)
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/code.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
    ref: tag:v1
`)
	harnessYAML := "base: " + refTestPinned("agents", refTestTagSHA, "harness/code.yaml", hash) + "\nrole: coder\n"
	harnessPath := filepath.Join(dir, "code.yaml")
	require.NoError(t, os.WriteFile(harnessPath, []byte(harnessYAML), 0o644))
	configBefore, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)

	var buf strings.Builder
	err = runAgentUpdate(context.Background(), "code", "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "unchanged")

	got, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	assert.Equal(t, harnessYAML, string(got))
	configAfter, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.Equal(t, string(configBefore), string(configAfter))
}

func TestAgentUpdateResultString(t *testing.T) {
	assert.Equal(t, "unchanged ("+refTestTagSHA[:12]+")", agentUpdateResult{OldSHA: refTestTagSHA, NewSHA: refTestTagSHA}.String())
	assert.Equal(t, refTestOldSHA[:12]+" -> "+refTestTagSHA[:12], agentUpdateResult{OldSHA: refTestOldSHA, NewSHA: refTestTagSHA}.String())
	assert.Equal(t, "-> "+refTestTagSHA[:12], agentUpdateResult{NewSHA: refTestTagSHA}.String())
}

// --- agent update --all ---

func TestRunAgentUpdateAll_UpdatesPinnableAndSkipsOthers(t *testing.T) {
	triage := []byte("role: triage\n")
	code := []byte("role: coder\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): triage,
		refTestRaw("agents", refTestTagSHA, "harness/code.yaml"):   code,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
  - name: code
    source: code.yaml
  - name: lint
    source: lint.yaml
  - name: review
    model: opus
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "code.yaml"),
		[]byte("base: "+refTestPinned("agents", refTestOldSHA, "harness/code.yaml", refTestOldHash)+"\nrole: coder\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lint.yaml"), []byte("role: coder\n"), 0o644))

	var buf strings.Builder
	err := runAgentUpdateAll(context.Background(), "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err, "skipped agents do not affect the exit code")

	triageEntry := refTestAgent(t, dir, "triage")
	assert.Equal(t, refTestPinned("agents", refTestTagSHA, "harness/triage.yaml", fetch.ComputeSHA256(triage)), triageEntry.Source)
	assert.Equal(t, "tag:v1", triageEntry.Ref)
	assert.Equal(t, "tag:v1", refTestAgent(t, dir, "code").Ref)
	harnessYAML, err := os.ReadFile(filepath.Join(dir, "code.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(harnessYAML), refTestPinned("agents", refTestTagSHA, "harness/code.yaml", fetch.ComputeSHA256(code)))

	out := buf.String()
	assert.Contains(t, out, "triage  "+refTestOldSHA[:12]+" -> "+refTestTagSHA[:12])
	assert.Contains(t, out, "code    "+refTestOldSHA[:12]+" -> "+refTestTagSHA[:12])
	assert.Contains(t, out, "lint    skipped (nothing to pin)")
	assert.Contains(t, out, "review  skipped (nothing to pin)")
}

func TestRunAgentUpdateAll_DisableThenEnablePairUpdatesEnabledEntry(t *testing.T) {
	triage := []byte("role: triage\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): triage,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: triage
    enabled: false
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)

	var buf strings.Builder
	err := runAgentUpdateAll(context.Background(), "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 2, "the suppression entry is preserved")
	assert.False(t, agents[0].IsEnabled())
	assert.Empty(t, agents[0].Source)
	assert.Empty(t, agents[0].Ref)
	assert.Equal(t, refTestPinned("agents", refTestTagSHA, "harness/triage.yaml", fetch.ComputeSHA256(triage)), agents[1].Source)
	assert.Equal(t, "tag:v1", agents[1].Ref)
	assert.Contains(t, buf.String(), "triage  "+refTestOldSHA[:12]+" -> "+refTestTagSHA[:12])
	assert.NotContains(t, buf.String(), "skipped")
}

func TestRunAgentUpdateAll_PartialFailureUpdatesOthers(t *testing.T) {
	content := []byte("role: triage\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	otherSource := refTestPinned("other", refTestOldSHA, "harness/fix.yaml", refTestOldHash)
	nonGitHub := "https://example.com/org/agents/" + refTestOldSHA + "/harness/lint.yaml#sha256=" + refTestOldHash
	writePerRepoConfig(t, dir, `agents:
  - "`+otherSource+`"
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
  - "`+nonGitHub+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
  - "https://raw.githubusercontent.com/org/other/"
  - "https://example.com/org/agents/"
`)

	// org/other has no tag v1; org/agents has it.
	client := refTestClient("agents")
	client.Repos = append(client.Repos, forge.Repository{FullName: "org/other", DefaultBranch: "main"})
	client.BranchRefs["org/other/main"] = refTestBranchSHA

	var buf strings.Builder
	err := runAgentUpdateAll(context.Background(), "v1", dir, client, ui.New(&buf))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 of 3 agents failed to update")

	// The failed entries are unchanged; the other agent is updated.
	assert.Equal(t, otherSource, refTestAgent(t, dir, "fix").Source)
	assert.Empty(t, refTestAgent(t, dir, "fix").Ref)
	assert.Equal(t, nonGitHub, refTestAgent(t, dir, "lint").Source)
	triage := refTestAgent(t, dir, "triage")
	assert.Contains(t, triage.Source, refTestTagSHA)
	assert.Equal(t, "tag:v1", triage.Ref)

	out := buf.String()
	assert.Contains(t, out, `fix     failed: ref "v1" not found as a branch or tag in org/other`)
	assert.Contains(t, out, "triage  "+refTestOldSHA[:12]+" -> "+refTestTagSHA[:12])
	assert.Contains(t, out, "lint    failed: non-GitHub URL agents require an explicit SHA")
	assert.Contains(t, out, `Agent "fix": ref "v1" not found`, "the failure names the agent and the ref")
}

func TestRunAgentUpdateAll_UnchangedDoesNotFail(t *testing.T) {
	content := []byte("role: triage\n")
	hash := fetch.ComputeSHA256(content)
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestBranchSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - source: "`+refTestPinned("agents", refTestBranchSHA, "harness/triage.yaml", hash)+`"
    ref: main
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)

	var buf strings.Builder
	err := runAgentUpdateAll(context.Background(), "", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "triage  unchanged ("+refTestBranchSHA[:12]+")")
}

func TestRunAgentUpdateAll_NoAgents(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	var buf strings.Builder
	require.NoError(t, runAgentUpdateAll(context.Background(), "v1", dir, nil, ui.New(&buf)))
	assert.Contains(t, buf.String(), "No agents registered in config")
}

func TestRunAgentUpdateAll_MissingConfig(t *testing.T) {
	err := runAgentUpdateAll(context.Background(), "v1", t.TempDir(), nil, ui.New(&strings.Builder{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading config")
}

func TestAgentUpdateCmd_SHANeedsNoToken(t *testing.T) {
	stubMissingGitHubToken(t)
	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	content := []byte("role: triage\n")
	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/triage.yaml": content,
	})
	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	t.Cleanup(func() { fetch.DefaultPolicy = origPolicy })

	for _, args := range [][]string{{"triage", newSHA}, {"--all", newSHA}} {
		dir := t.TempDir()
		writePerRepoConfig(t, dir, `agents:
  - "`+srv.URL+`/org/repo/`+refTestOldSHA+`/harness/triage.yaml#sha256=`+refTestOldHash+`"
allowed_remote_resources:
  - "`+srv.URL+`/org/repo/"
`)
		cmd := newAgentUpdateCmd()
		cmd.SetArgs(append(args, "--fullsend-dir", dir))
		cmd.SetOut(&strings.Builder{})
		cmd.SetErr(&strings.Builder{})
		require.NoError(t, cmd.Execute(), "args %v", args)
		assert.Contains(t, refTestAgent(t, dir, "triage").Source, newSHA+"/harness/triage.yaml#sha256="+fetch.ComputeSHA256(content))
	}
}

func TestAgentUpdateCmd_RefRequiresToken(t *testing.T) {
	stubMissingGitHubToken(t)
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	cmd := newAgentUpdateCmd()
	cmd.SetArgs([]string{"triage", "v1", "--fullsend-dir", dir})
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GitHub token")
}

func TestAgentUpdateCmd_AllNothingToPinNeedsNoToken(t *testing.T) {
	stubMissingGitHubToken(t)
	for name, extra := range map[string]string{
		"no agents": "",
		"only non-pinnable agents": `agents:
  - harness/lint.yaml
  - name: review
    model: opus
`,
	} {
		for _, args := range [][]string{{"--all"}, {"--all", "v1"}} {
			t.Run(name+" "+strings.Join(args, " "), func(t *testing.T) {
				dir := t.TempDir()
				writePerRepoConfig(t, dir, extra)
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "lint.yaml"), []byte("role: coder\n"), 0o644))

				cmd := newAgentUpdateCmd()
				cmd.SetArgs(append(append([]string(nil), args...), "--fullsend-dir", dir))
				cmd.SetOut(&strings.Builder{})
				cmd.SetErr(&strings.Builder{})
				require.NoError(t, cmd.Execute())
			})
		}
	}
}

func TestAgentUpdateCmd_AllPinnableAgentNeedsToken(t *testing.T) {
	stubMissingGitHubToken(t)
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	cmd := newAgentUpdateCmd()
	cmd.SetArgs([]string{"--all", "v1", "--fullsend-dir", dir})
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 of 1 agents failed to update")
}

func TestRunAgentUpdate_AbbreviatedSHAHint(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	err := runAgentUpdate(context.Background(), "triage", "A0A1A2A", dir, refTestClient("agents"), ui.New(&strings.Builder{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did you mean a full 40-character lowercase commit SHA?")

	err = runAgentUpdate(context.Background(), "triage", "nosuchref", dir, refTestClient("agents"), ui.New(&strings.Builder{}))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "did you mean")
}

func TestRunAgentUpdate_LocalHarnessConfigWriteFailureRestoresHarness(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	content := []byte("role: coder\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/code.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
`)
	oldBase := refTestPinned("agents", refTestOldSHA, "harness/code.yaml", refTestOldHash)
	harnessYAML := "# keep\nbase: " + oldBase + "\nrole: coder\n"
	harnessPath := filepath.Join(dir, "code.yaml")
	require.NoError(t, os.WriteFile(harnessPath, []byte(harnessYAML), 0o600))
	require.NoError(t, os.Chmod(harnessPath, 0o600))
	// A read-only config.yaml next to a writable harness: the harness
	// rewrite succeeds and the config write then fails.
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Chmod(cfgPath, 0o444))
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })
	configBefore, err := os.ReadFile(cfgPath)
	require.NoError(t, err)

	err = runAgentUpdate(context.Background(), "code", "v1", dir, refTestClient("agents"), ui.New(&strings.Builder{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing config")

	got, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	assert.Equal(t, harnessYAML, string(got), "the harness is restored when the ref cannot be saved")
	info, err := os.Stat(harnessPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the restored harness keeps its original permissions")
	configAfter, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, configBefore, configAfter)
}

func TestAgentUpdateCmd_AllWithTokenSkipsLocalHarness(t *testing.T) {
	t.Setenv("GH_TOKEN", "ghs_test_token")
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/lint.yaml
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "lint.yaml"), []byte("role: coder\n"), 0o644))

	cmd := newAgentUpdateCmd()
	cmd.SetArgs([]string{"--all", "v1", "--fullsend-dir", dir})
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})
	require.NoError(t, cmd.Execute())
}

func TestAgentUpdateCmd_Args(t *testing.T) {
	tests := []struct {
		name    string
		all     bool
		args    []string
		wantErr string
	}{
		{name: "name only", args: []string{"triage"}},
		{name: "name and ref", args: []string{"triage", "v1"}},
		{name: "no name", wantErr: "accepts between 1 and 2 arg(s)"},
		{name: "too many", args: []string{"triage", "v1", "extra"}, wantErr: "accepts between 1 and 2 arg(s)"},
		{name: "all without ref", all: true},
		{name: "all with ref", all: true, args: []string{"v1"}},
		{name: "all with name and ref", all: true, args: []string{"triage", "v1"}, wantErr: "--all takes at most one argument"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newAgentUpdateCmd()
			if tt.all {
				require.NoError(t, cmd.Flags().Set("all", "true"))
			}
			err := cmd.Args(cmd, tt.args)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// --- shared harnesses, permissions and change reporting ---

func TestAgentUpdateResultString_RefAndIntegrityOnly(t *testing.T) {
	sha := refTestTagSHA
	assert.Equal(t, "ref (none) -> tag:v1 ("+sha[:12]+")",
		agentUpdateResult{OldSHA: sha, NewSHA: sha, NewRef: "tag:v1"}.String())
	assert.Equal(t, "integrity hash updated ("+sha[:12]+")",
		agentUpdateResult{OldSHA: sha, NewSHA: sha, OldIntegrity: "a", NewIntegrity: "b"}.String())
	assert.Equal(t, "ref main -> tag:v1, integrity hash updated ("+sha[:12]+")",
		agentUpdateResult{OldSHA: sha, NewSHA: sha, OldRef: "main", NewRef: "tag:v1", OldIntegrity: "a", NewIntegrity: "b"}.String())
	assert.Equal(t, refTestOldSHA[:12]+" -> "+sha[:12]+" (ref main -> tag:v1)",
		agentUpdateResult{OldSHA: refTestOldSHA, NewSHA: sha, OldRef: "main", NewRef: "tag:v1"}.String())
}

func TestRunAgentUpdate_ReportsRefOnlyChange(t *testing.T) {
	content := []byte("role: triage\n")
	hash := fetch.ComputeSHA256(content)
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	// Already at the tag's commit with the right hash, but no ref stored.
	writePerRepoConfig(t, dir, `agents:
  - source: "`+refTestPinned("agents", refTestTagSHA, "harness/triage.yaml", hash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)

	var buf strings.Builder
	err := runAgentUpdate(context.Background(), "triage", "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)
	assert.Equal(t, "tag:v1", refTestAgent(t, dir, "triage").Ref)
	assert.Contains(t, buf.String(), `Updated agent "triage": ref (none) -> tag:v1 (`+refTestTagSHA[:12]+")")
	assert.NotContains(t, buf.String(), "unchanged")
}

func TestRunAgentUpdate_ReportsIntegrityOnlyChange(t *testing.T) {
	content := []byte("role: triage\n")
	hash := fetch.ComputeSHA256(content)
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): content,
	})

	dir := t.TempDir()
	// Same commit and ref, stale integrity hash.
	writePerRepoConfig(t, dir, `agents:
  - source: "`+refTestPinned("agents", refTestTagSHA, "harness/triage.yaml", refTestOldHash)+`"
    ref: tag:v1
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)

	var buf strings.Builder
	err := runAgentUpdate(context.Background(), "triage", "", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)
	assert.Contains(t, refTestAgent(t, dir, "triage").Source, "#sha256="+hash)
	assert.Contains(t, buf.String(), `Updated agent "triage": integrity hash updated (`+refTestTagSHA[:12]+")")
	assert.NotContains(t, buf.String(), "unchanged")
}

func TestRunAgentUpdateAll_ReportsRefAndIntegrityChanges(t *testing.T) {
	content := []byte("role: triage\n")
	hash := fetch.ComputeSHA256(content)
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/triage.yaml"): content,
		refTestRaw("agents", refTestTagSHA, "harness/fix.yaml"):    content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - source: "`+refTestPinned("agents", refTestTagSHA, "harness/triage.yaml", hash)+`"
  - source: "`+refTestPinned("agents", refTestTagSHA, "harness/fix.yaml", refTestOldHash)+`"
    ref: tag:v1
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)

	var buf strings.Builder
	err := runAgentUpdateAll(context.Background(), "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "triage  ref (none) -> tag:v1 ("+refTestTagSHA[:12]+")")
	assert.Contains(t, buf.String(), "fix     integrity hash updated ("+refTestTagSHA[:12]+")")
	assert.NotContains(t, buf.String(), "unchanged")
}

// sharedHarnessConfig registers two agents on one local harness with
// different stored refs, plus an unrelated URL agent.
func sharedHarnessConfig(t *testing.T, dir string) (harnessPath, harnessYAML string) {
	t.Helper()
	writePerRepoConfig(t, dir, `agents:
  - name: code-main
    source: shared.yaml
    ref: main
  - name: code-tag
    source: shared.yaml
    ref: tag:v1
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	oldBase := refTestPinned("agents", refTestOldSHA, "harness/shared.yaml", refTestOldHash)
	harnessYAML = "# keep\nbase: " + oldBase + "\nrole: coder\n"
	harnessPath = filepath.Join(dir, "shared.yaml")
	require.NoError(t, os.WriteFile(harnessPath, []byte(harnessYAML), 0o644))
	return harnessPath, harnessYAML
}

func TestRunAgentUpdateAll_SharedHarnessConflictLeavesHarnessUnchanged(t *testing.T) {
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestBranchSHA, "harness/shared.yaml"): []byte("role: coder\n"),
		refTestRaw("agents", refTestTagSHA, "harness/shared.yaml"):    []byte("role: coder\n"),
		refTestRaw("agents", refTestBranchSHA, "harness/triage.yaml"): []byte("role: triage\n"),
	})

	dir := t.TempDir()
	harnessPath, harnessYAML := sharedHarnessConfig(t, dir)

	var buf strings.Builder
	err := runAgentUpdateAll(context.Background(), "", dir, refTestClient("agents"), ui.New(&buf))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 of 3 agents failed to update")

	got, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	assert.Equal(t, harnessYAML, string(got), "a harness with conflicting pins is left unchanged")
	assert.Equal(t, "main", refTestAgent(t, dir, "code-main").Ref)
	assert.Equal(t, "tag:v1", refTestAgent(t, dir, "code-tag").Ref)

	out := buf.String()
	assert.Contains(t, out, `code-main  failed: harness `)
	assert.Contains(t, out, `is shared with agent "code-tag"`)
	assert.Contains(t, out, `code-tag   failed: harness `)
	assert.Contains(t, out, `is shared with agent "code-main"`)
	assert.NotContains(t, out, "code-main  "+refTestOldSHA[:12], "a conflicting agent is not reported as updated")

	// Unrelated agents keep updating.
	assert.Contains(t, refTestAgent(t, dir, "triage").Source, refTestBranchSHA)
	assert.Contains(t, out, "triage     "+refTestOldSHA[:12]+" -> "+refTestBranchSHA[:12])
}

func TestRunAgentUpdateAll_SharedHarnessUnresolvedRefLeavesHarnessUnchanged(t *testing.T) {
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestBranchSHA, "harness/shared.yaml"): []byte("role: coder\n"),
		refTestRaw("agents", refTestBranchSHA, "harness/triage.yaml"): []byte("role: triage\n"),
	})
	// code-main (ref main) resolves; code-tag (ref tag:v1) has no such tag.
	client := refTestClient("agents")
	delete(client.Refs, "org/agents/tags/v1")

	dir := t.TempDir()
	harnessPath, harnessYAML := sharedHarnessConfig(t, dir)

	var buf strings.Builder
	err := runAgentUpdateAll(context.Background(), "", dir, client, ui.New(&buf))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "2 of 3 agents failed to update")

	got, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	assert.Equal(t, harnessYAML, string(got), "a harness with an unresolved registration is left unchanged")
	assert.Equal(t, "main", refTestAgent(t, dir, "code-main").Ref)
	assert.Equal(t, "tag:v1", refTestAgent(t, dir, "code-tag").Ref)

	out := buf.String()
	assert.Contains(t, out, `code-main  failed: harness `)
	assert.Contains(t, out, `is shared with agent "code-tag", which failed to resolve`)
	assert.Contains(t, out, `code-tag   failed: resolving ref "tag:v1"`)
	assert.NotContains(t, out, "code-main  "+refTestOldSHA[:12], "the affected agent is not reported as updated")

	// Unrelated agents keep updating.
	assert.Contains(t, refTestAgent(t, dir, "triage").Source, refTestBranchSHA)
	assert.Contains(t, out, "triage     "+refTestOldSHA[:12]+" -> "+refTestBranchSHA[:12])
}

func TestRunAgentUpdateAll_SharedHarnessSameTargetUpdatesBoth(t *testing.T) {
	content := []byte("role: coder\n")
	hash := fetch.ComputeSHA256(content)
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestBranchSHA, "harness/shared.yaml"): content,
		refTestRaw("agents", refTestBranchSHA, "harness/triage.yaml"): []byte("role: triage\n"),
	})
	// Both refs resolve to the same commit, so the shared file has one target.
	client := refTestClient("agents")
	client.Refs["org/agents/tags/v1"] = refTestBranchSHA

	dir := t.TempDir()
	harnessPath, _ := sharedHarnessConfig(t, dir)

	var buf strings.Builder
	err := runAgentUpdateAll(context.Background(), "", dir, client, ui.New(&buf))
	require.NoError(t, err)

	got, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	assert.Contains(t, string(got), "base: "+refTestPinned("agents", refTestBranchSHA, "harness/shared.yaml", hash))
	assert.Contains(t, buf.String(), "code-main  "+refTestOldSHA[:12]+" -> "+refTestBranchSHA[:12])
	assert.Contains(t, buf.String(), "code-tag   "+refTestOldSHA[:12]+" -> "+refTestBranchSHA[:12])
}

func TestRunAgentUpdateAll_SharedHarnessConfigWriteFailureRollsBackGroup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	content := []byte("role: coder\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestBranchSHA, "harness/shared.yaml"): content,
		refTestRaw("agents", refTestBranchSHA, "harness/triage.yaml"): []byte("role: triage\n"),
	})

	dir := t.TempDir()
	harnessPath, harnessYAML := sharedHarnessConfig(t, dir)
	// code-main already tracks main, so only code-tag needs a config
	// write; a read-only config.yaml makes that write fail.
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Chmod(cfgPath, 0o444))
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })
	configBefore, err := os.ReadFile(cfgPath)
	require.NoError(t, err)

	var buf strings.Builder
	err = runAgentUpdateAll(context.Background(), "main", dir, refTestClient("agents"), ui.New(&buf))
	require.Error(t, err)

	got, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	assert.Equal(t, harnessYAML, string(got), "the harness is restored when any agent on it fails")
	configAfter, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, configBefore, configAfter)

	out := buf.String()
	assert.Contains(t, out, "code-main  failed: harness ")
	assert.Contains(t, out, "code-tag   failed: harness ")
	assert.Contains(t, out, "writing config")
	assert.NotContains(t, out, "code-main  "+refTestOldSHA[:12], "a rolled-back agent is not reported as updated")
}

func TestRunAgentUpdate_LocalHarnessRewritePreservesPermissions(t *testing.T) {
	content := []byte("role: coder\n")
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/code.yaml"): content,
	})

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
`)
	oldBase := refTestPinned("agents", refTestOldSHA, "harness/code.yaml", refTestOldHash)
	harnessPath := filepath.Join(dir, "code.yaml")
	require.NoError(t, os.WriteFile(harnessPath, []byte("base: "+oldBase+"\nrole: coder\n"), 0o600))
	require.NoError(t, os.Chmod(harnessPath, 0o600))

	err := runAgentUpdate(context.Background(), "code", "v1", dir, refTestClient("agents"), ui.New(&strings.Builder{}))
	require.NoError(t, err)

	info, err := os.Stat(harnessPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the rewrite keeps the original permissions")
}
