package cli

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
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

const testCommitSHA = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"

func newAgentTestServer(t *testing.T, contents map[string][]byte) (*httptest.Server, fetch.FetchPolicy) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if data, ok := contents[r.URL.Path]; ok {
			w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)

	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true

	return srv, fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})
}

func writePerRepoConfig(t *testing.T, dir string, extraYAML string) {
	t.Helper()
	cfg := `version: "1"
roles:
  - triage
  - coder
`
	if extraYAML != "" {
		cfg += extraYAML
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o644))
}

// --- loadAgentConfig tests ---

func TestLoadAgentConfig_PerOrgConfigRejected(t *testing.T) {
	dir := t.TempDir()
	cfg := "version: \"1\"\ndispatch:\n  platform: github-actions\ndefaults:\n  roles:\n    - fullsend\nrepos: {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o644))

	_, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "per-org configuration format")
}

func TestLoadAgentConfig_PerRepoConfig(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	_, ok := cfg.(config.PerRepoConfigWriter)
	assert.True(t, ok)
}

func TestLoadAgentConfig_MissingFile(t *testing.T) {
	_, err := loadAgentConfig("/nonexistent/config.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading config")
}

// --- agent add tests ---

func TestRunAgentAdd_LocalPath(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "lint.yaml"),
		[]byte("role: coder\n"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), "harness/lint.yaml", "", dir, nil, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Equal(t, "harness/lint.yaml", agents[0].Source)
	assert.Equal(t, "", agents[0].Name)
	assert.Equal(t, "lint", agents[0].DerivedName())
}

func TestRunAgentAdd_LocalPathWithName(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "lint.yaml"),
		[]byte("role: coder\n"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), "harness/lint.yaml", "my-linter", dir, nil, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Equal(t, "my-linter", agents[0].Name)
	assert.Equal(t, "my-linter", agents[0].DerivedName())
}

func TestRunAgentAdd_DuplicateNameRejected(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/lint.yaml
`)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "lint.yaml"),
		[]byte("role: coder\n"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), "harness/lint.yaml", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
}

func TestRunAgentAdd_DuplicateNameCaseInsensitive(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: Lint
    source: harness/lint.yaml
`)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "lint.yaml"),
		[]byte("role: coder\n"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	// "lint" collides with "Lint" case-insensitively
	err := runAgentAdd(context.Background(), "harness/lint.yaml", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
}

func TestRunAgentAdd_PathTraversalRejected(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), "../../../etc/passwd", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path traversal")
}

func TestRunAgentAdd_AbsolutePathRejected(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), "/etc/passwd", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be relative")
}

func TestRunAgentAdd_NonGitHubURLRequiresSHA(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), "https://example.com/org/repo/main/harness/lint.yaml", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-GitHub URLs must use a pinned commit SHA")
}

func TestRunAgentAdd_LocalPathNotExist(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), "harness/nonexistent.yaml", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not exist")
}

func TestRunAgentAdd_URLWithPinnedSHA(t *testing.T) {
	harnessContent := []byte("role: triage\nslug: my-triage\n")
	harnessHash := fetch.ComputeSHA256(harnessContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/my-org/my-agents/" + testCommitSHA + "/harness/triage.yaml": harnessContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	source := srv.URL + "/my-org/my-agents/" + testCommitSHA + "/harness/triage.yaml#sha256=" + harnessHash

	client := forge.NewFakeClient()
	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), source, "", dir, client, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Equal(t, "triage", agents[0].DerivedName())
	assert.Contains(t, agents[0].Source, "#sha256="+harnessHash)
}

func TestRunAgentAdd_URLHashMismatch(t *testing.T) {
	harnessContent := []byte("role: triage\n")

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/my-org/my-agents/" + testCommitSHA + "/harness/triage.yaml": harnessContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	wrongHash := "0000000000000000000000000000000000000000000000000000000000000000"
	source := srv.URL + "/my-org/my-agents/" + testCommitSHA + "/harness/triage.yaml#sha256=" + wrongHash

	client := forge.NewFakeClient()
	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), source, "", dir, client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "integrity hash mismatch")
}

func TestRunAgentAdd_URLAddsAllowlistPrefix(t *testing.T) {
	harnessContent := []byte("role: triage\n")

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/my-org/my-agents/" + testCommitSHA + "/harness/triage.yaml": harnessContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	source := srv.URL + "/my-org/my-agents/" + testCommitSHA + "/harness/triage.yaml"

	client := forge.NewFakeClient()
	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), source, "", dir, client, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	resources := cfg.AllowedResources()
	found := false
	for _, r := range resources {
		if strings.Contains(r, "/my-org/my-agents/") {
			found = true
			break
		}
	}
	assert.True(t, found, "expected allowed_remote_resources to contain the agent's repo prefix")
}

func TestRunAgentAdd_PerRepoConfig(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "lint.yaml"),
		[]byte("role: coder\n"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), "harness/lint.yaml", "", dir, nil, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Equal(t, "lint", agents[0].DerivedName())
}

// --- agent list tests ---

func TestRunAgentList_Empty(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runAgentList(dir, printer)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "No agents registered")
}

func TestRunAgentList_WithAgents(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/lint.yaml
  - name: custom
    source: harness/custom.yaml
allowed_remote_resources:
  - "https://raw.githubusercontent.com/fullsend-ai/fullsend/"
`)

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runAgentList(dir, printer)
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "lint")
	assert.Contains(t, output, "custom")
	assert.Contains(t, output, "harness/lint.yaml")
	assert.Contains(t, output, "harness/custom.yaml")
}

func TestRunAgentList_StripsHashFromDisplay(t *testing.T) {
	dir := t.TempDir()
	hash := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	writePerRepoConfig(t, dir, `agents:
  - "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+hash+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runAgentList(dir, printer)
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "triage")
	assert.NotContains(t, output, "sha256=")
}

// --- agent update tests ---

func TestRunAgentUpdate_RepinsSHA(t *testing.T) {
	oldSHA := testCommitSHA
	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	oldHash := "1111111111111111111111111111111111111111111111111111111111111111"
	newContent := []byte("role: triage\nupdated: true\n")
	newHash := fetch.ComputeSHA256(newContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/triage.yaml": newContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+srv.URL+`/org/repo/`+oldSHA+`/harness/triage.yaml#sha256=`+oldHash+`"
allowed_remote_resources:
  - "`+srv.URL+`/org/repo/"
`)

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "triage", newSHA, dir, nil, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Contains(t, agents[0].Source, newSHA)
	assert.Contains(t, agents[0].Source, "#sha256="+newHash)
	assert.NotContains(t, agents[0].Source, oldSHA)
}

func TestRunAgentUpdate_ExplicitSHA(t *testing.T) {
	explicitSHA := "c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4"
	newContent := []byte("role: triage\n")
	newHash := fetch.ComputeSHA256(newContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + explicitSHA + "/harness/triage.yaml": newContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	oldHash := "2222222222222222222222222222222222222222222222222222222222222222"
	writePerRepoConfig(t, dir, `agents:
  - "`+srv.URL+`/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+oldHash+`"
allowed_remote_resources:
  - "`+srv.URL+`/org/repo/"
`)

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "triage", explicitSHA, dir, nil, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Contains(t, agents[0].Source, explicitSHA)
	assert.Contains(t, agents[0].Source, "#sha256="+newHash)
}

func TestRunAgentUpdate_LocalPathRejected(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/lint.yaml
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "lint.yaml"),
		[]byte("role: coder\n"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "lint", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "local path")
}

func TestRunAgentUpdate_LocalPathWithBaseURL(t *testing.T) {
	oldSHA := testCommitSHA
	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	oldHash := "1111111111111111111111111111111111111111111111111111111111111111"
	newContent := []byte("role: coder\nupdated: true\n")
	newHash := fetch.ComputeSHA256(newContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/code.yaml": newContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	oldBase := srv.URL + "/org/repo/" + oldSHA + "/harness/code.yaml#sha256=" + oldHash
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: harness/code.yaml
`)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	harnessYAML := "# keep this comment\nbase: " + oldBase + "\nimage: ghcr.io/example/fullsend-code:540b27f\nrole: coder\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "code.yaml"), []byte(harnessYAML), 0o644))

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "code", newSHA, dir, nil, printer)
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dir, "harness", "code.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(got), newSHA)
	assert.Contains(t, string(got), "#sha256="+newHash)
	assert.NotContains(t, string(got), oldSHA)
	assert.Contains(t, string(got), "# keep this comment")
	assert.Contains(t, string(got), "image: ghcr.io/example/fullsend-code:540b27f")
	assert.Contains(t, string(got), "role: coder")

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Equal(t, "harness/code.yaml", agents[0].Source)
}

func TestRunAgentUpdate_LocalPathQuotedBaseURL(t *testing.T) {
	oldSHA := testCommitSHA
	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	oldHash := "1111111111111111111111111111111111111111111111111111111111111111"
	newContent := []byte("role: coder\n")
	newHash := fetch.ComputeSHA256(newContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/code.yaml": newContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	oldBase := srv.URL + "/org/repo/" + oldSHA + "/harness/code.yaml#sha256=" + oldHash
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
`)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "code.yaml"),
		[]byte("base: \""+oldBase+"\"\nrole: coder\n"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "code", newSHA, dir, nil, printer)
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dir, "code.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(got), newSHA)
	assert.Contains(t, string(got), "#sha256="+newHash)
	assert.Contains(t, string(got), "base: \"")
}

func TestRunAgentUpdate_LocalPathUsesStoredRef(t *testing.T) {
	newSHA := "d1d2d3d4d5d6d7d8d9d0e1e2e3e4e5e6e7e8e9e0"
	dir := t.TempDir()
	oldHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
    ref: release-1.0
`)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "code.yaml"),
		[]byte("base: https://raw.githubusercontent.com/org/repo/"+testCommitSHA+"/harness/code.yaml#sha256="+oldHash+"\nrole: coder\n"),
		0o644,
	))

	client := forge.NewFakeClient()
	client.BranchRefs["org/repo/release-1.0"] = newSHA

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runAgentUpdate(context.Background(), "code", "", dir, client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching content")
	assert.Contains(t, buf.String(), "org/repo@release-1.0", "should resolve against stored ref")
}

func TestRunAgentUpdate_LocalPathNonURLBase(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
`)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "code.yaml"),
		[]byte("base: common.yaml\nrole: coder\n"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "code", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "local path")
}

func TestRunAgentUpdate_LocalPathMissingFile(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/lint.yaml
`)

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "lint", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "local path does not exist")
}

func TestRunAgentUpdate_LocalPathInvalidYAML(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
`)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "code.yaml"),
		[]byte("[[[not yaml"),
		0o644,
	))

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "code", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loading local harness")
}

func TestRunAgentUpdate_LocalPathEmptySource(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    model: opus
`)

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "code", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "local path")
}

func TestRunAgentUpdate_LocalPathBaseNoSHAInURL(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
`)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "code.yaml"),
		[]byte("base: https://example.com/org/repo/main/harness/code.yaml#sha256=abcd\nrole: coder\n"),
		0o644,
	))

	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "code", newSHA, dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not find a commit SHA in the existing URL")
}

func TestRunAgentUpdate_LocalPathSymlinkEscape(t *testing.T) {
	outerDir := t.TempDir()
	targetPath := filepath.Join(outerDir, "outside.yaml")
	require.NoError(t, os.WriteFile(targetPath, []byte("base: https://example.com/old.yaml\nrole: coder\n"), 0o644))

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: code.yaml
`)
	require.NoError(t, os.Symlink(targetPath, filepath.Join(dir, "code.yaml")))

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "code", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "escapes")

	got, err := os.ReadFile(targetPath)
	require.NoError(t, err)
	assert.Contains(t, string(got), "https://example.com/old.yaml", "file outside the fullsend directory must not be modified")
}

func TestRunAgentUpdate_BaseLayerURLAgentGetsOverlayEntry(t *testing.T) {
	oldSHA := testCommitSHA
	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	oldHash := "1111111111111111111111111111111111111111111111111111111111111111"
	newContent := []byte("role: triage\n")
	newHash := fetch.ComputeSHA256(newContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/triage.yaml": newContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	oldSource := srv.URL + "/org/repo/" + oldSHA + "/harness/triage.yaml#sha256=" + oldHash
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`# fullsend per-repo configuration
version: "1"
agents:
  - name: triage
    source: "`+oldSource+`"
  - name: lint
    source: harness/lint.yaml
allowed_remote_resources:
  - "`+srv.URL+`/org/repo/"
`), 0o644))
	writePerRepoConfig(t, dir, "")

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "triage", newSHA, dir, nil, printer)
	require.NoError(t, err)

	// The base file is untouched.
	base, err := os.ReadFile(filepath.Join(dir, "config.base.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(base), oldSource)

	// The overlay gains a name-only entry for the updated agent only; the
	// unrelated "lint" entry from the base layer is not materialized into
	// config.yaml (that would freeze the parent layer's entries in on
	// every update, per the runAgentSet pattern this mirrors).
	overlay, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(overlay), "triage")
	assert.NotContains(t, string(overlay), "lint")

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 2)
	triage, found := config.AgentSettingsFor(agents, "triage")
	require.True(t, found)
	assert.Contains(t, triage.Source, newSHA)
	assert.Contains(t, triage.Source, "#sha256="+newHash)
	assert.NotContains(t, triage.Source, oldSHA)
}

func TestRewriteHarnessBaseURL_NotFound(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "code.yaml")
	require.NoError(t, os.WriteFile(path, []byte("role: coder\n"), 0o644))

	err := rewriteHarnessBaseURL(path, "https://example.com/missing.yaml", "https://example.com/new.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "base URL not found")
}

func TestRewriteHarnessBaseURL_EmptyOldURL(t *testing.T) {
	err := rewriteHarnessBaseURL("code.yaml", "", "https://example.com/new.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty base URL")
}

func TestRewriteHarnessBaseURL_MissingFile(t *testing.T) {
	err := rewriteHarnessBaseURL("/nonexistent/code.yaml", "https://example.com/old.yaml", "https://example.com/new.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading harness file")
}

func TestRewriteHarnessBaseURL_WrongOccurrenceDetected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "code.yaml")
	oldURL := "https://example.com/old.yaml"
	newURL := "https://example.com/new.yaml"
	// oldURL appears first in a comment, before the actual base: field. A
	// naive first-match byte replace rewrites the comment instead of the
	// base: value.
	content := "# see " + oldURL + " for reference\nbase: " + oldURL + "\nrole: coder\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	err := rewriteHarnessBaseURL(path, oldURL, newURL)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "was not updated")

	// The file on disk must be completely untouched: verification happens
	// against a temp file before anything is written to path, so a failed
	// verification must not leave the comment occurrence rewritten either.
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, content, string(got))

	// No leftover temp file from the verification step.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "expected only code.yaml in dir, got %v", entries)
}

func TestRunAgentUpdate_NotFound(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "nonexistent", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestRunAgentUpdate_NonSHAArgIsResolvedAsRef(t *testing.T) {
	dir := t.TempDir()
	hash := "3333333333333333333333333333333333333333333333333333333333333333"
	writePerRepoConfig(t, dir, `agents:
  - "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+hash+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)

	// A non-SHA argument names a branch or tag, which needs the forge.
	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "triage", "not-a-sha", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge client for branch resolution")
}

// --- agent remove tests ---

func TestRunAgentRemove_Success(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/lint.yaml
  - harness/review.yaml
`)

	printer := ui.New(os.Stdout)
	err := runAgentRemove(dir, "lint", printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Equal(t, "review", agents[0].DerivedName())
}

func TestRunAgentRemove_CleansUpAllowlist(t *testing.T) {
	dir := t.TempDir()
	hash := "4444444444444444444444444444444444444444444444444444444444444444"
	writePerRepoConfig(t, dir, `agents:
  - "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+hash+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
  - "https://raw.githubusercontent.com/fullsend-ai/fullsend/"
`)

	printer := ui.New(os.Stdout)
	err := runAgentRemove(dir, "triage", printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	resources := cfg.AllowedResources()
	for _, r := range resources {
		assert.NotContains(t, r, "/org/repo/", "should have removed the unused prefix")
	}
	// The fullsend prefix should still be there
	assert.Contains(t, resources, "https://raw.githubusercontent.com/fullsend-ai/fullsend/")
}

func TestRunAgentRemove_KeepsAllowlistWhenOtherAgentsUseIt(t *testing.T) {
	dir := t.TempDir()
	hash1 := "5555555555555555555555555555555555555555555555555555555555555555"
	hash2 := "6666666666666666666666666666666666666666666666666666666666666666"
	writePerRepoConfig(t, dir, `agents:
  - "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+hash1+`"
  - "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/code.yaml#sha256=`+hash2+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)

	printer := ui.New(os.Stdout)
	err := runAgentRemove(dir, "triage", printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	resources := cfg.AllowedResources()
	assert.Contains(t, resources, "https://raw.githubusercontent.com/org/repo/")
}

func TestRunAgentRemove_NotFound(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	printer := ui.New(os.Stdout)
	err := runAgentRemove(dir, "nonexistent", printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// --- helper tests ---

func TestFindAgentByName(t *testing.T) {
	agents := []config.AgentEntry{
		{Source: "harness/triage.yaml"},
		{Name: "Custom", Source: "harness/custom.yaml"},
	}

	idx, found := findAgentByName(agents, "triage")
	assert.True(t, found)
	assert.Equal(t, 0, idx)

	idx, found = findAgentByName(agents, "custom")
	assert.True(t, found)
	assert.Equal(t, 1, idx)

	// Case-insensitive
	idx, found = findAgentByName(agents, "CUSTOM")
	assert.True(t, found)
	assert.Equal(t, 1, idx)

	_, found = findAgentByName(agents, "nonexistent")
	assert.False(t, found)
}

func TestAllowlistPrefixForURL(t *testing.T) {
	prefix := allowlistPrefixForURL("https://raw.githubusercontent.com/my-org/my-repo/abc123/path/to/file.yaml#sha256=deadbeef")
	assert.Equal(t, "https://raw.githubusercontent.com/my-org/my-repo/", prefix)

	prefix = allowlistPrefixForURL("harness/local.yaml")
	assert.Equal(t, "", prefix)
}

func TestBuildRawURL(t *testing.T) {
	url := buildRawURL("owner", "repo", testCommitSHA, "harness/triage.yaml")
	assert.Equal(t, "https://raw.githubusercontent.com/owner/repo/"+testCommitSHA+"/harness/triage.yaml", url)
}

func TestIsGitHubURL(t *testing.T) {
	assert.True(t, isGitHubURL("https://github.com/org/repo/blob/main/file.yaml"))
	assert.True(t, isGitHubURL("https://raw.githubusercontent.com/org/repo/sha/file.yaml"))
	assert.False(t, isGitHubURL("https://example.com/org/repo/sha/file.yaml"))
	assert.False(t, isGitHubURL("https://127.0.0.1:12345/org/repo/sha/file.yaml"))
}

func TestParseAgentSourceURL_GitHubBlobToRawConversion(t *testing.T) {
	blobURL := "https://github.com/my-org/agents/blob/" + testCommitSHA + "/harness/triage.yaml"
	info, err := parseAgentSourceURL(blobURL, "")
	require.NoError(t, err)
	assert.Equal(t, "my-org", info.Owner)
	assert.Equal(t, "agents", info.Repo)
	assert.Equal(t, testCommitSHA, info.Ref)
	assert.Equal(t, "harness/triage.yaml", info.Path)

	rawURL := buildRawURL(info.Owner, info.Repo, info.Ref, info.Path)
	assert.Equal(t, "https://raw.githubusercontent.com/my-org/agents/"+testCommitSHA+"/harness/triage.yaml", rawURL)
}

func TestParseAgentSourceURL_GitLabURLRejected(t *testing.T) {
	gitlabURL := "https://gitlab.com/my-org/agents/-/blob/" + testCommitSHA + "/harness/triage.yaml"
	_, err := parseAgentSourceURL(gitlabURL, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetch support has not landed yet")
}

func TestRunAgentAdd_NonGitHubUpdateRequiresExplicitSHA(t *testing.T) {
	dir := t.TempDir()
	hash := "7777777777777777777777777777777777777777777777777777777777777777"
	srv, _ := newAgentTestServer(t, nil)

	writePerRepoConfig(t, dir, `agents:
  - "`+srv.URL+`/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+hash+`"
allowed_remote_resources:
  - "`+srv.URL+`/org/repo/"
`)

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "triage", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-GitHub URL agents require an explicit SHA")
}

func TestPinAgentURL_ResolvesRef(t *testing.T) {
	resolvedSHA := "d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5"
	harnessContent := []byte("role: triage\n")
	harnessHash := fetch.ComputeSHA256(harnessContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/my-org/agents/" + resolvedSHA + "/harness/triage.yaml": harnessContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	client := forge.NewFakeClient()
	client.BranchRefs["my-org/agents/main"] = resolvedSHA

	// Non-GitHub URL with non-SHA ref — should fail
	printer := ui.New(os.Stdout)
	_, _, err := pinAgentURL(context.Background(), srv.URL+"/my-org/agents/main/harness/triage.yaml", client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-GitHub URLs must use a pinned commit SHA")

	// Non-GitHub URL with SHA ref — should succeed
	source := srv.URL + "/my-org/agents/" + resolvedSHA + "/harness/triage.yaml"
	result, ref, err := pinAgentURL(context.Background(), source, client, printer)
	require.NoError(t, err)
	assert.Contains(t, result, resolvedSHA)
	assert.Contains(t, result, "#sha256="+harnessHash)
	assert.Empty(t, ref, "SHA-pinned URL should not produce an original ref")
}

func TestPinAgentURL_NilForgeClient(t *testing.T) {
	printer := ui.New(os.Stdout)
	_, _, err := pinAgentURL(context.Background(), "https://github.com/org/repo/blob/main/harness/triage.yaml", nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge client for branch resolution")
}

func TestPinAgentURL_UnresolvableRefErrors(t *testing.T) {
	// A ref that exists as neither a branch nor a tag must fail rather
	// than silently pinning the default branch.
	client := forge.NewFakeClient()
	client.Repos = []forge.Repository{{
		FullName:      "org/repo",
		DefaultBranch: "main",
	}}
	client.BranchRefs["org/repo/main"] = "e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6"

	source := "https://raw.githubusercontent.com/org/repo/some-tag/harness/triage.yaml"

	var buf strings.Builder
	printer := ui.New(&buf)
	pinned, ref, err := pinAgentURL(context.Background(), source, client, printer)
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err), "expected not-found error, got %v", err)
	assert.Contains(t, err.Error(), `ref "some-tag" not found as a branch or tag in org/repo`)
	assert.NotContains(t, err.Error(), "fetching", "must not fetch content for an unresolved ref")
	assert.Empty(t, pinned)
	assert.Empty(t, ref)
	assert.NotContains(t, buf.String(), "falling back to default branch")
	assert.NotContains(t, buf.String(), "Resolved to")
}

func TestPinAgentURL_ResolvesTag(t *testing.T) {
	// A blob URL naming a tag pins the tag's commit, not the default branch.
	tagSHA := "87a43fcb849546b267a619434ca19dedde8df476"

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = fetch.FetchPolicy{Offline: true}
	defer func() { fetch.DefaultPolicy = origPolicy }()

	client := forge.NewFakeClient()
	client.Repos = []forge.Repository{{FullName: "org/repo", DefaultBranch: "main"}}
	client.BranchRefs["org/repo/main"] = "416a47dd08e9416a47dd08e9416a47dd08e9416a"
	client.Refs["org/repo/tags/v0.54.0"] = tagSHA

	var buf strings.Builder
	printer := ui.New(&buf)
	_, _, err := pinAgentURL(context.Background(),
		"https://github.com/org/repo/blob/v0.54.0/harness/fix.yaml",
		client, printer)
	// Fetch fails (offline policy) but the pinned URL is in the error.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "https://raw.githubusercontent.com/org/repo/"+tagSHA+"/harness/fix.yaml")

	output := buf.String()
	assert.Contains(t, output, "org/repo@v0.54.0")
	assert.Contains(t, output, "Resolved to "+tagSHA[:12])
	assert.NotContains(t, output, "Using ref")
	assert.NotContains(t, output, "falling back to default branch")
}

func TestPinAgentURL_TagWithSlash(t *testing.T) {
	tagSHA := "f1f2f3f4f5f6f7f8f9f0e1e2e3e4e5e6e7e8e9e0"

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = fetch.FetchPolicy{Offline: true}
	defer func() { fetch.DefaultPolicy = origPolicy }()

	client := forge.NewFakeClient()
	client.Refs["org/repo/tags/release/v1"] = tagSHA

	var buf strings.Builder
	printer := ui.New(&buf)
	_, _, err := pinAgentURL(context.Background(),
		"https://github.com/org/repo/blob/release/v1/dir/agent.yaml",
		client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "https://raw.githubusercontent.com/org/repo/"+tagSHA+"/dir/agent.yaml")
	assert.Contains(t, buf.String(), `Using ref "release/v1"`)
}

func TestPinAgentURL_TransientErrorDoesNotFallback(t *testing.T) {
	client := forge.NewFakeClient()
	client.Errors["GetBranchRef"] = fmt.Errorf("HTTP 500: internal server error")
	client.Repos = []forge.Repository{{
		FullName:      "org/repo",
		DefaultBranch: "main",
	}}

	printer := ui.New(os.Stdout)
	_, _, err := pinAgentURL(context.Background(), "https://raw.githubusercontent.com/org/repo/feature-branch/harness/triage.yaml", client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving ref")
	assert.Contains(t, err.Error(), "internal server error")
	assert.NotContains(t, err.Error(), "default branch")
}

func TestPinAgentURL_InvalidResolvedSHA(t *testing.T) {
	client := forge.NewFakeClient()
	client.BranchRefs["org/repo/main"] = "not-a-valid-sha"

	printer := ui.New(os.Stdout)
	_, _, err := pinAgentURL(context.Background(), "https://raw.githubusercontent.com/org/repo/main/harness/triage.yaml", client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid commit SHA")
}

func TestPinAgentURL_GitHubBranchRefCapture(t *testing.T) {
	// Verify that pinAgentURL correctly resolves a GitHub branch URL
	// and captures the branch name as originalRef. The fetch step
	// fails because buildRawURL constructs a raw.githubusercontent.com
	// URL that cannot be served by the test server, but the resolution
	// path — including originalRef capture — is fully exercised and
	// verified through printer output.
	resolvedSHA := "c1c2c3c4c5c6c7c8c9c0d1d2d3d4d5d6d7d8d9d0"

	client := forge.NewFakeClient()
	client.BranchRefs["org/repo/release-2.0"] = resolvedSHA

	var buf strings.Builder
	printer := ui.New(&buf)
	_, ref, err := pinAgentURL(context.Background(),
		"https://raw.githubusercontent.com/org/repo/release-2.0/harness/triage.yaml",
		client, printer)
	require.Error(t, err, "expected fetch error because raw.githubusercontent.com is unreachable in tests")
	assert.Contains(t, err.Error(), "fetching")
	assert.Empty(t, ref, "originalRef is cleared on error return")

	output := buf.String()
	assert.Contains(t, output, "org/repo@release-2.0", "should resolve against the branch ref")
	assert.Contains(t, output, "Resolved to "+resolvedSHA[:12], "should show resolved SHA")
}

func TestPinAgentURL_BranchWithSlash(t *testing.T) {
	// A branch name containing "/" makes the blob URL ambiguous. The
	// first segment ("user") is not a branch, so the next candidate
	// ("user/feature") must be probed and the remaining path used.
	resolvedSHA := "a9a8a7a6a5a4a3a2a1a0b9b8b7b6b5b4b3b2b1b0"

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = fetch.FetchPolicy{Offline: true}
	defer func() { fetch.DefaultPolicy = origPolicy }()

	client := forge.NewFakeClient()
	client.Repos = []forge.Repository{{FullName: "org/repo", DefaultBranch: "main"}}
	client.BranchRefs["org/repo/main"] = "0000000000000000000000000000000000000000"
	client.BranchRefs["org/repo/user/feature"] = resolvedSHA

	var buf strings.Builder
	printer := ui.New(&buf)
	_, _, err := pinAgentURL(context.Background(),
		"https://github.com/org/repo/blob/user/feature/dir/agent.yaml",
		client, printer)
	// Fetch fails (offline policy) but the pinned URL is in the error.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "https://raw.githubusercontent.com/org/repo/"+resolvedSHA+"/dir/agent.yaml")

	output := buf.String()
	assert.Contains(t, output, `Using ref "user/feature"`)
	assert.Contains(t, output, "Resolved to "+resolvedSHA[:12])
	assert.NotContains(t, output, "falling back to default branch")
}

func TestPinAgentURL_UnresolvedSlashRefErrors(t *testing.T) {
	client := forge.NewFakeClient()
	client.Repos = []forge.Repository{{FullName: "org/repo", DefaultBranch: "main"}}
	client.BranchRefs["org/repo/main"] = "b9b8b7b6b5b4b3b2b1b0a9a8a7a6a5a4a3a2a1a0"

	var buf strings.Builder
	printer := ui.New(&buf)
	_, _, err := pinAgentURL(context.Background(),
		"https://github.com/org/repo/blob/user/typo/dir/agent.yaml",
		client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `ref "user" not found as a branch or tag in org/repo`)
	assert.Contains(t, err.Error(), "pin it to a commit SHA")
	assert.NotContains(t, err.Error(), "default branch")
	assert.NotContains(t, buf.String(), "falling back to default branch")
}

func TestResolveBranchAndPath(t *testing.T) {
	tagSHA := "87a43fcb849546b267a619434ca19dedde8df476"
	sha := "c9c8c7c6c5c4c3c2c1c0b9b8b7b6b5b4b3b2b1b0"

	tests := []struct {
		name       string
		branches   []string
		tags       []string
		ref        string
		path       string
		wantBranch string
		wantPath   string
		wantErr    bool
	}{
		{
			name:       "single segment branch",
			branches:   []string{"main"},
			ref:        "main",
			path:       "harness/agent.yaml",
			wantBranch: "main",
			wantPath:   "harness/agent.yaml",
		},
		{
			name:       "branch with one slash",
			branches:   []string{"user/feature"},
			ref:        "user",
			path:       "feature/dir/agent.yaml",
			wantBranch: "user/feature",
			wantPath:   "dir/agent.yaml",
		},
		{
			name:       "branch with two slashes",
			branches:   []string{"a/b/c"},
			ref:        "a",
			path:       "b/c/agent.yaml",
			wantBranch: "a/b/c",
			wantPath:   "agent.yaml",
		},
		{
			name: "last segment is never treated as part of the branch",
			// The final path segment must remain the file path.
			branches:   []string{"user/feature/agent.yaml"},
			ref:        "user",
			path:       "feature/agent.yaml",
			wantBranch: "user/feature",
			wantErr:    true,
		},
		{
			name:       "tag",
			tags:       []string{"v1.0.0"},
			ref:        "v1.0.0",
			path:       "harness/agent.yaml",
			wantBranch: "tag:v1.0.0",
			wantPath:   "harness/agent.yaml",
		},
		{
			name:       "tag with slash",
			tags:       []string{"release/v1"},
			ref:        "release",
			path:       "v1/agent.yaml",
			wantBranch: "tag:release/v1",
			wantPath:   "agent.yaml",
		},
		{
			name:       "branch preferred over tag of the same name",
			branches:   []string{"v1"},
			tags:       []string{"v1"},
			ref:        "v1",
			path:       "agent.yaml",
			wantBranch: "v1",
			wantPath:   "agent.yaml",
		},
		{
			name: "slash branch preferred over shorter tag prefix",
			// Branch URLs must resolve as they did before tag support.
			branches:   []string{"user/feature"},
			tags:       []string{"user"},
			ref:        "user",
			path:       "feature/dir/agent.yaml",
			wantBranch: "user/feature",
			wantPath:   "dir/agent.yaml",
		},
		{
			name:       "no candidate resolves",
			ref:        "missing",
			path:       "agent.yaml",
			wantBranch: "missing",
			wantErr:    true,
		},
		{
			name:       "empty path",
			ref:        "missing",
			wantBranch: "missing",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := forge.NewFakeClient()
			for _, b := range tt.branches {
				client.BranchRefs["org/repo/"+b] = sha
			}
			for _, tag := range tt.tags {
				client.Refs["org/repo/tags/"+tag] = tagSHA
			}

			branch, path, gotSHA, err := resolveBranchAndPath(context.Background(), client, "org", "repo", tt.ref, tt.path)
			assert.Equal(t, tt.wantBranch, branch)
			if tt.wantErr {
				require.Error(t, err)
				assert.True(t, forge.IsNotFound(err), "expected not-found error, got %v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPath, path)
			if strings.HasPrefix(tt.wantBranch, "tag:") {
				assert.Equal(t, tagSHA, gotSHA)
			} else {
				assert.Equal(t, sha, gotSHA)
			}
		})
	}
}

func TestResolveBranchAndPath_TransientErrorStopsProbing(t *testing.T) {
	client := forge.NewFakeClient()
	client.Errors["GetBranchRef"] = fmt.Errorf("HTTP 500: internal server error")

	branch, _, _, err := resolveBranchAndPath(context.Background(), client, "org", "repo", "user", "feature/agent.yaml")
	require.Error(t, err)
	assert.False(t, forge.IsNotFound(err))
	assert.Equal(t, "user", branch, "should stop at the first candidate on a non-not-found error")
}

func TestResolveBranchAndPath_TransientTagErrorStopsProbing(t *testing.T) {
	client := forge.NewFakeClient()
	client.Errors["GetRef"] = fmt.Errorf("HTTP 500: internal server error")

	ref, _, _, err := resolveBranchAndPath(context.Background(), client, "org", "repo", "v1", "agent.yaml")
	require.Error(t, err)
	assert.False(t, forge.IsNotFound(err))
	assert.Contains(t, err.Error(), "internal server error")
	assert.Equal(t, "v1", ref)
}

func TestResolveNamedRef(t *testing.T) {
	branchSHA := "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	tagSHA := "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"

	client := forge.NewFakeClient()
	client.BranchRefs["org/repo/main"] = branchSHA
	client.Refs["org/repo/tags/main"] = tagSHA
	client.Refs["org/repo/tags/v1.0.0"] = tagSHA

	got, err := resolveNamedRef(context.Background(), client, "org", "repo", "main")
	require.NoError(t, err)
	assert.Equal(t, branchSHA, got, "branch takes precedence over a tag of the same name")

	got, err = resolveNamedRef(context.Background(), client, "org", "repo", "tag:main")
	require.NoError(t, err)
	assert.Equal(t, tagSHA, got)

	// A deleted tag must not fall back to the branch that now owns its name.
	delete(client.Refs, "org/repo/tags/main")
	_, err = resolveNamedRef(context.Background(), client, "org", "repo", "tag:main")
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))

	client.Errors["GetBranchRef"] = fmt.Errorf("rate limited")
	_, err = resolveNamedRef(context.Background(), client, "org", "repo", "v1.0.0")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rate limited", "non-not-found errors must not fall through to the tag lookup")
}

func TestRunAgentUpdate_GitHubURLUsesRawURL(t *testing.T) {
	newSHA := "f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1"
	newContent := []byte("role: triage\nupdated: true\n")
	newHash := fetch.ComputeSHA256(newContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/triage.yaml": newContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	oldHash := "8888888888888888888888888888888888888888888888888888888888888888"
	// Use a test-server URL (non-GitHub) with explicit SHA for the update
	writePerRepoConfig(t, dir, `agents:
  - "`+srv.URL+`/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+oldHash+`"
allowed_remote_resources:
  - "`+srv.URL+`/org/repo/"
`)

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "triage", newSHA, dir, nil, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Contains(t, agents[0].Source, newSHA)
	assert.Contains(t, agents[0].Source, "#sha256="+newHash)
}

func TestAgentEntryRefRoundtrip(t *testing.T) {
	// Verify the Ref field survives a YAML write-read roundtrip.
	dir := t.TempDir()
	hash := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	writePerRepoConfig(t, dir, `agents:
  - source: "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+hash+`"
    ref: release-1.0
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Equal(t, "release-1.0", agents[0].Ref, "Ref should survive YAML roundtrip")

	// Re-marshal and re-parse to verify the field persists.
	data, err := cfg.Marshal()
	require.NoError(t, err)
	assert.Contains(t, string(data), "ref: release-1.0")
}

func TestRunAgentUpdate_UsesStoredRef(t *testing.T) {
	newSHA := "d1d2d3d4d5d6d7d8d9d0e1e2e3e4e5e6e7e8e9e0"

	dir := t.TempDir()
	oldHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	writePerRepoConfig(t, dir, `agents:
  - source: "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+oldHash+`"
    ref: release-1.0
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)

	client := forge.NewFakeClient()
	// Only set the release-1.0 branch — do NOT set a default branch.
	// If the stored ref is ignored, GetRepo will be called and fail (no repo configured).
	client.BranchRefs["org/repo/release-1.0"] = newSHA

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runAgentUpdate(context.Background(), "triage", "", dir, client, printer)
	// Fetch fails (raw.githubusercontent.com != test server) but branch
	// resolution was exercised against the stored ref, not the default branch.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching content")
	assert.Contains(t, buf.String(), "org/repo@release-1.0", "should resolve against stored ref")
}

func TestRunAgentUpdate_UsesStoredTagRef(t *testing.T) {
	tagSHA := "d9d8d7d6d5d4d3d2d1d0c9c8c7c6c5c4c3c2c1c0"

	dir := t.TempDir()
	oldHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	writePerRepoConfig(t, dir, `agents:
  - source: "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+oldHash+`"
    ref: tag:v1.0.0
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)

	client := forge.NewFakeClient()
	// A branch created after adoption must not shadow the stored tag.
	client.BranchRefs["org/repo/v1.0.0"] = testCommitSHA
	client.Refs["org/repo/tags/v1.0.0"] = tagSHA

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runAgentUpdate(context.Background(), "triage", "", dir, client, printer)
	// Fetch fails (raw.githubusercontent.com != test server) but the tag
	// was resolved to its commit.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching content")
	assert.Contains(t, buf.String(), "org/repo@tag:v1.0.0")
	assert.Contains(t, buf.String(), "Resolved to "+tagSHA[:12])
}

func TestRunAgentUpdate_StoredRefNotFound(t *testing.T) {
	dir := t.TempDir()
	oldHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	writePerRepoConfig(t, dir, `agents:
  - source: "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+oldHash+`"
    ref: gone
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)

	client := forge.NewFakeClient()
	client.Refs["org/repo/tags/gone"] = testCommitSHA
	client.Repos = []forge.Repository{{FullName: "org/repo", DefaultBranch: "main"}}
	client.BranchRefs["org/repo/main"] = "e1e2e3e4e5e6e7e8e9e0f1f2f3f4f5f6f7f8f9f0"

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "triage", "", dir, client, printer)
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err), "expected not-found error, got %v", err)
	assert.Contains(t, err.Error(), "heads/gone")
}

func TestRunAgentUpdate_FallsBackToDefaultBranchWhenNoRef(t *testing.T) {
	newSHA := "e1e2e3e4e5e6e7e8e9e0f1f2f3f4f5f6f7f8f9f0"

	dir := t.TempDir()
	oldHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// No ref field — simulates a pre-existing config entry without Ref.
	writePerRepoConfig(t, dir, `agents:
  - source: "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+oldHash+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)

	client := forge.NewFakeClient()
	client.Repos = []forge.Repository{{
		FullName:      "org/repo",
		DefaultBranch: "main",
	}}
	client.BranchRefs["org/repo/main"] = newSHA

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runAgentUpdate(context.Background(), "triage", "", dir, client, printer)
	// Fetch fails (raw.githubusercontent.com != test server) but branch
	// resolution was exercised against the default branch.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching content")
	assert.Contains(t, buf.String(), "org/repo@main", "should fall back to default branch")
}

func TestRunAgentUpdate_ForgeResolvesDefaultBranch(t *testing.T) {
	newSHA := "a1a2a3a4a5a6a7a8a9a0b1b2b3b4b5b6b7b8b9b0"
	newContent := []byte("role: coder\n")

	_, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/triage.yaml": newContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	oldHash := "9999999999999999999999999999999999999999999999999999999999999999"
	writePerRepoConfig(t, dir, `agents:
  - "https://raw.githubusercontent.com/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=`+oldHash+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)

	client := forge.NewFakeClient()
	client.Repos = []forge.Repository{{
		FullName:      "org/repo",
		DefaultBranch: "main",
	}}
	client.BranchRefs["org/repo/main"] = newSHA

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "triage", "", dir, client, printer)
	// Fetch fails (raw.githubusercontent.com != test server) but resolution was exercised
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fetching content")
}

func TestRunAgentAdd_URLWithBranchRef(t *testing.T) {
	resolvedSHA := "b1b2b3b4b5b6b7b8b9b0c1c2c3c4c5c6c7c8c9c0"
	harnessContent := []byte("role: triage\n")
	harnessHash := fetch.ComputeSHA256(harnessContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/my-org/agents/" + resolvedSHA + "/harness/triage.yaml": harnessContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	client := forge.NewFakeClient()
	client.BranchRefs["my-org/agents/main"] = resolvedSHA

	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	// Non-GitHub URL with already-pinned SHA works
	source := srv.URL + "/my-org/agents/" + resolvedSHA + "/harness/triage.yaml"
	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), source, "", dir, client, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Contains(t, agents[0].Source, resolvedSHA)
	assert.Contains(t, agents[0].Source, "#sha256="+harnessHash)
}

func TestValidateLocalPath_AbsolutePath(t *testing.T) {
	err := validateLocalPath("/some/dir", "/etc/passwd")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be relative")
}

func TestHasAllowlistPrefix(t *testing.T) {
	resources := []string{"https://raw.githubusercontent.com/org/repo/", "https://example.com/"}
	assert.True(t, hasAllowlistPrefix(resources, "https://raw.githubusercontent.com/org/repo/"))
	assert.False(t, hasAllowlistPrefix(resources, "https://other.com/"))
}

func TestFindSHAInURL(t *testing.T) {
	sha := findSHAInURL("https://raw.githubusercontent.com/org/repo/" + testCommitSHA + "/file.yaml")
	assert.Equal(t, testCommitSHA, sha)

	sha = findSHAInURL("https://example.com/no-sha/here")
	assert.Equal(t, "", sha)
}

func TestRunAgentList_PerRepoConfig(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/lint.yaml
`)

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runAgentList(dir, printer)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "lint")
}

func TestRunAgentAdd_PerRepoURLAddsAllowlist(t *testing.T) {
	harnessContent := []byte("role: triage\n")

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/my-org/repo/" + testCommitSHA + "/harness/triage.yaml": harnessContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")

	source := srv.URL + "/my-org/repo/" + testCommitSHA + "/harness/triage.yaml"
	client := forge.NewFakeClient()
	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), source, "", dir, client, printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	resources := cfg.AllowedResources()
	found := false
	for _, r := range resources {
		if strings.Contains(r, "/my-org/repo/") {
			found = true
		}
	}
	assert.True(t, found, "expected per-repo config to have allowlist prefix")
}

func TestRunAgentRemove_PerRepoConfig(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/lint.yaml
  - harness/review.yaml
`)

	printer := ui.New(os.Stdout)
	err := runAgentRemove(dir, "lint", printer)
	require.NoError(t, err)

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Equal(t, "review", agents[0].DerivedName())
}

func TestRunAgentUpdate_NonGitHubURLNoExplicitSHA(t *testing.T) {
	dir := t.TempDir()
	oldSHA := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	writePerRepoConfig(t, dir, `agents:
  - source: "https://example.com/org/repo/`+oldSHA+`/harness/lint.yaml#sha256=abcd"
allowed_remote_resources:
  - "https://example.com/org/repo/"
`)
	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "lint", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-GitHub URL agents require an explicit SHA")
}

func TestRunAgentUpdate_NilForgeClientUpdate(t *testing.T) {
	dir := t.TempDir()
	oldSHA := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	writePerRepoConfig(t, dir, `agents:
  - source: "https://raw.githubusercontent.com/org/repo/`+oldSHA+`/harness/lint.yaml#sha256=abcd"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)
	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "lint", "", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forge client for branch resolution")
}

func TestRunAgentUpdate_ForgeGetRepoError(t *testing.T) {
	dir := t.TempDir()
	oldSHA := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	writePerRepoConfig(t, dir, `agents:
  - source: "https://raw.githubusercontent.com/org/repo/`+oldSHA+`/harness/lint.yaml#sha256=abcd"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)
	client := forge.NewFakeClient()
	client.Errors["GetRepo"] = fmt.Errorf("network timeout")

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "lint", "", dir, client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "looking up repo")
}

func TestRunAgentUpdate_ForgeGetBranchRefError(t *testing.T) {
	dir := t.TempDir()
	oldSHA := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	writePerRepoConfig(t, dir, `agents:
  - source: "https://raw.githubusercontent.com/org/repo/`+oldSHA+`/harness/lint.yaml#sha256=abcd"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)
	client := forge.NewFakeClient()
	client.Repos = []forge.Repository{{FullName: "org/repo", DefaultBranch: "main"}}
	client.Errors["GetBranchRef"] = fmt.Errorf("rate limited")

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "lint", "", dir, client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving ref")
}

func TestRunAgentUpdate_InvalidResolvedSHAUpdate(t *testing.T) {
	dir := t.TempDir()
	oldSHA := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	writePerRepoConfig(t, dir, `agents:
  - source: "https://raw.githubusercontent.com/org/repo/`+oldSHA+`/harness/lint.yaml#sha256=abcd"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/repo/"
`)
	client := forge.NewFakeClient()
	client.Repos = []forge.Repository{{FullName: "org/repo", DefaultBranch: "main"}}
	client.BranchRefs["org/repo/main"] = "too-short"

	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "lint", "", dir, client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid commit SHA")
}

func TestRunAgentUpdate_NoSHAInExistingURL(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - source: "https://example.com/org/repo/main/harness/lint.yaml#sha256=abcd"
allowed_remote_resources:
  - "https://example.com/org/repo/"
`)
	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "lint", newSHA, dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not find a commit SHA in the existing URL")
}

func TestLoadAgentConfig_InvalidYAML(t *testing.T) {
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("[[[not yaml at all"), 0o644)
	require.NoError(t, err)
	_, err = loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing config.yaml")
}

func TestLoadAgentConfig_AmbiguousConfig(t *testing.T) {
	dir := t.TempDir()
	// Valid YAML with no per-org keys parses as per-repo config.
	err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("unknown_field_only: true\n"), 0o644)
	require.NoError(t, err)
	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	_, ok := cfg.(config.PerRepoConfigWriter)
	assert.True(t, ok)
}

func TestParseGenericURL_NotURL(t *testing.T) {
	_, err := parseGenericURL("not-a-url")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid HTTPS URL")
}

func TestParseGenericURL_TooShort(t *testing.T) {
	_, err := parseGenericURL("https://example.com/short")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "URL path too short")
}

func TestAllowlistPrefixForURL_UnparseableURL(t *testing.T) {
	result := allowlistPrefixForURL("not-a-url-at-all")
	assert.Equal(t, "", result)
}

func TestRunAgentUpdate_ParseSourceURLError(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - source: "https://example.com/x"
`)
	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "x", "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", dir, nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing agent URL")
}

func TestPinAgentURL_ParseError(t *testing.T) {
	printer := ui.New(os.Stdout)
	_, _, err := pinAgentURL(context.Background(), "https://x.com/y", nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot parse URL")
}

func TestRunAgentList_LoadError(t *testing.T) {
	printer := ui.New(os.Stdout)
	err := runAgentList("/nonexistent/path", printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading config")
}

func TestRunAgentList_InvalidConfig(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: Ping
    source: harness/a.yaml
  - name: ping
    source: harness/b.yaml
`)

	var buf strings.Builder
	printer := ui.New(&buf)
	err := runAgentList(dir, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate agent name")
}

func TestRunAgentRemove_LoadError(t *testing.T) {
	printer := ui.New(os.Stdout)
	err := runAgentRemove("/nonexistent/path", "agent", printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading config")
}

func TestRunAgentAdd_LoadError(t *testing.T) {
	printer := ui.New(os.Stdout)
	err := runAgentAdd(context.Background(), "local.yaml", "", "/nonexistent/path", nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading config")
}

func TestRunAgentUpdate_LoadError(t *testing.T) {
	printer := ui.New(os.Stdout)
	err := runAgentUpdate(context.Background(), "agent", "", "/nonexistent/path", nil, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading config")
}

func TestPinAgentURL_UnresolvedRefDoesNotLookUpRepo(t *testing.T) {
	client := forge.NewFakeClient()
	// No refs for "feature" and GetRepo would fail: an unresolved ref must
	// error out without consulting the repo's default branch.
	client.Errors["GetRepo"] = fmt.Errorf("auth failure")

	printer := ui.New(os.Stdout)
	_, _, err := pinAgentURL(context.Background(), "https://raw.githubusercontent.com/org/repo/feature/harness/triage.yaml", client, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `ref "feature" not found`)
	assert.NotContains(t, err.Error(), "auth failure")
}

func TestNewAgentListCmd_Execute(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/triage.yaml
`)
	cmd := newAgentListCmd()
	cmd.SetArgs([]string{"--fullsend-dir", dir})
	err := cmd.Execute()
	require.NoError(t, err)
}

func TestNewAgentRemoveCmd_Execute(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - harness/triage.yaml
`)
	cmd := newAgentRemoveCmd()
	cmd.SetArgs([]string{"triage", "--fullsend-dir", dir})
	err := cmd.Execute()
	require.NoError(t, err)
}

func TestNewAgentAddCmd_LocalPath(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "agents: []\n")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "lint.yaml"), []byte("role: coder\n"), 0o644))

	cmd := newAgentAddCmd()
	cmd.SetArgs([]string{"harness/lint.yaml", "--fullsend-dir", dir})
	err := cmd.Execute()
	require.NoError(t, err)
}

func TestNewAgentUpdateCmd_ExplicitSHA(t *testing.T) {
	newSHA := "f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1"
	newContent := []byte("role: triage\n")
	newHash := fetch.ComputeSHA256(newContent)

	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/agents/" + newSHA + "/harness/triage.yaml": newContent,
	})

	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	oldSHA := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	_ = newHash
	writePerRepoConfig(t, dir, `agents:
  - source: "`+srv.URL+`/org/agents/`+oldSHA+`/harness/triage.yaml#sha256=0000000000000000000000000000000000000000000000000000000000000000"
allowed_remote_resources:
  - "`+srv.URL+`/org/agents/"
`)
	cmd := newAgentUpdateCmd()
	cmd.SetArgs([]string{"triage", newSHA, "--fullsend-dir", dir})
	err := cmd.Execute()
	require.NoError(t, err)
}

func TestNewAgentCmd_HasSubcommands(t *testing.T) {
	cmd := newAgentCmd()
	assert.Len(t, cmd.Commands(), 6)
	names := make([]string, len(cmd.Commands()))
	for i, c := range cmd.Commands() {
		names[i] = c.Name()
	}
	assert.Contains(t, names, "new")
	assert.Contains(t, names, "add")
	assert.Contains(t, names, "list")
	assert.Contains(t, names, "set")
	assert.Contains(t, names, "update")
	assert.Contains(t, names, "remove")
	assert.NotContains(t, names, "migrate-customizations", "should not exist — removed per ADR-0064")
}

func TestRunAgentRemove_DropsSettingsWithTheEntry(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - source: harness/lint.yaml
    model: sonnet
  - source: harness/review.yaml
    effort: high
`)
	require.NoError(t, runAgentRemove(dir, "lint", ui.New(os.Stdout)))
	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	require.Len(t, cfg.AgentEntries(), 1)
	_, found := config.AgentSettingsFor(cfg.AgentEntries(), "lint")
	assert.False(t, found)
	review, found := config.AgentSettingsFor(cfg.AgentEntries(), "review")
	require.True(t, found)
	assert.Equal(t, "high", review.Effort, "other entries keep their settings")
}

func TestRunAgentSet(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `runtime: pi
agents:
  - source: harness/lint.yaml
`)
	var out bytes.Buffer

	// A built-in agent gets a name-only entry.
	require.NoError(t, runAgentSet(dir, "code", agentSetFlags{runtime: "claude", runtimeSet: true, model: "sonnet", modelSet: true}, ui.New(&out)))
	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	code, found := config.AgentSettingsFor(cfg.AgentEntries(), "code")
	require.True(t, found)
	assert.Equal(t, config.AgentEntry{Name: "code", Runtime: "claude", Model: "sonnet"}, code)

	// A second call changes only the flags given; "" clears.
	require.NoError(t, runAgentSet(dir, "code", agentSetFlags{effort: "high", effortSet: true, model: "", modelSet: true}, ui.New(&out)))
	cfg, err = loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	code, _ = config.AgentSettingsFor(cfg.AgentEntries(), "code")
	assert.Equal(t, config.AgentEntry{Name: "code", Runtime: "claude", Effort: "high"}, code)

	// A custom agent's settings land on its sourced entry.
	require.NoError(t, runAgentSet(dir, "lint", agentSetFlags{model: "haiku", modelSet: true}, ui.New(&out)))
	cfg, err = loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	lint, _ := config.AgentSettingsFor(cfg.AgentEntries(), "lint")
	assert.Equal(t, "harness/lint.yaml", lint.Source)
	assert.Equal(t, "haiku", lint.Model)
	assert.Len(t, cfg.AgentEntries(), 2)

	// Validation guards the write: unknown built-in, bad values, no flags.
	err = runAgentSet(dir, "coder", agentSetFlags{model: "sonnet", modelSet: true}, ui.New(&out))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `did you mean "code"`)
	err = runAgentSet(dir, "triage", agentSetFlags{effort: "turbo", effortSet: true}, ui.New(&out))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid effort "turbo"`)
	require.Error(t, runAgentSet(dir, "triage", agentSetFlags{}, ui.New(&out)))
	cfg, err = loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	_, found = config.AgentSettingsFor(cfg.AgentEntries(), "triage")
	assert.False(t, found, "failed sets write nothing")
}

func TestRunAgentSet_BaseLayerAgentGetsOverlayEntry(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`# fullsend per-repo configuration
version: "1"
agents:
  - source: harness/lint.yaml
    model: opus
`), 0o644))
	writePerRepoConfig(t, dir, "")
	require.NoError(t, runAgentSet(dir, "lint", agentSetFlags{effort: "medium", effortSet: true}, ui.New(os.Stdout)))

	// The overlay gains a name-only entry that merges onto the base one;
	// the base file is untouched.
	overlay, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(overlay), "name: lint")
	assert.NotContains(t, string(overlay), "harness/lint.yaml")
	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	lint, found := config.AgentSettingsFor(cfg.AgentEntries(), "lint")
	require.True(t, found)
	assert.Equal(t, "harness/lint.yaml", lint.Source)
	assert.Equal(t, "opus", lint.Model, "base model kept (unset flag inherits)")
	assert.Equal(t, "medium", lint.Effort)

	// Only the effort was requested, so the overlay entry holds no model:
	// writing the inherited one would freeze it against base changes.
	local, found := config.AgentSettingsFor(localAgentEntries(cfg), "lint")
	require.True(t, found)
	assert.Equal(t, config.AgentEntry{Name: "lint", Effort: "medium"}, local, "only the flag given is written")

	// A later base model change reaches the agent; the local effort stays.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`# fullsend per-repo configuration
version: "1"
agents:
  - source: harness/lint.yaml
    model: sonnet
`), 0o644))
	cfg, err = loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	lint, found = config.AgentSettingsFor(cfg.AgentEntries(), "lint")
	require.True(t, found)
	assert.Equal(t, "sonnet", lint.Model, "base model change is inherited")
	assert.Equal(t, "medium", lint.Effort)
}

func TestRunAgentSet_BaseLayerAgentKeepsExplicitLocalModel(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`# fullsend per-repo configuration
version: "1"
agents:
  - source: harness/lint.yaml
    model: opus
`), 0o644))
	writePerRepoConfig(t, dir, `agents:
  - name: lint
    model: haiku
`)
	require.NoError(t, runAgentSet(dir, "lint", agentSetFlags{effort: "medium", effortSet: true}, ui.New(os.Stdout)))

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	local, found := config.AgentSettingsFor(localAgentEntries(cfg), "lint")
	require.True(t, found)
	assert.Equal(t, config.AgentEntry{Name: "lint", Model: "haiku", Effort: "medium"}, local, "explicit local model preserved")
	lint, found := config.AgentSettingsFor(cfg.AgentEntries(), "lint")
	require.True(t, found)
	assert.Equal(t, "haiku", lint.Model)
	assert.Equal(t, "medium", lint.Effort)
}

func TestRunAgentSet_BaseLayerRuntimeAndEffortNotFrozen(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`# fullsend per-repo configuration
version: "1"
agents:
  - source: harness/lint.yaml
    runtime: claude
    effort: high
`), 0o644))
	writePerRepoConfig(t, dir, "")
	require.NoError(t, runAgentSet(dir, "lint", agentSetFlags{model: "sonnet", modelSet: true}, ui.New(os.Stdout)))

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	local, found := config.AgentSettingsFor(localAgentEntries(cfg), "lint")
	require.True(t, found)
	assert.Equal(t, config.AgentEntry{Name: "lint", Model: "sonnet"}, local, "inherited runtime and effort not written")
	lint, found := config.AgentSettingsFor(cfg.AgentEntries(), "lint")
	require.True(t, found)
	assert.Equal(t, "claude", lint.Runtime)
	assert.Equal(t, "sonnet", lint.Model)
	assert.Equal(t, "high", lint.Effort)
}

// agent add and agent remove write only the overlay's own entries, not the base layer's.
func TestRunAgentAddRemove_BaseLayerEntriesStayInBase(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	for _, name := range []string{"lint", "other"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", name+".yaml"), []byte("agent: agents/"+name+".md\nrole: test\n"), 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`version: "1"
agents:
  - source: harness/lint.yaml
    harness:
      timeout_minutes: 30
`), 0o644))
	writePerRepoConfig(t, dir, "")
	overlay := func() string {
		data, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
		require.NoError(t, err)
		return string(data)
	}

	require.NoError(t, runAgentAdd(context.Background(), "harness/other.yaml", "", dir, nil, ui.New(os.Stdout)))
	assert.Contains(t, overlay(), "harness/other.yaml")
	assert.NotContains(t, overlay(), "lint")

	require.NoError(t, runAgentRemove(dir, "other", ui.New(os.Stdout)))
	assert.NotContains(t, overlay(), "other")
	assert.NotContains(t, overlay(), "lint")

	// With or without an entry of its own in config.yaml, a base-layer agent is not reported as removed.
	for _, own := range []string{"", "agents:\n  - name: lint\n    enabled: false\n"} {
		writePerRepoConfig(t, dir, own)
		before := overlay()
		err := runAgentRemove(dir, "lint", ui.New(os.Stdout))
		assert.ErrorContains(t, err, `agent "lint" is registered in config.base.yaml`)
		assert.Equal(t, before, overlay(), "nothing is written")
	}
}

func TestAgentSetCmd_ExecutesAndTracksChangedFlags(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	cmd := newAgentSetCmd()
	cmd.SetArgs([]string{"review", "--fullsend-dir", dir, "--effort", "low"})
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, cmd.Execute())
	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	review, found := config.AgentSettingsFor(cfg.AgentEntries(), "review")
	require.True(t, found)
	assert.Equal(t, config.AgentEntry{Name: "review", Effort: "low"}, review, "only the flag given is set")

	// No flags is an error before anything is written.
	cmd = newAgentSetCmd()
	cmd.SetArgs([]string{"review", "--fullsend-dir", dir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.Error(t, cmd.Execute())
}

func TestRunAgentSet_PreserveSubagentTombstones(t *testing.T) {
	dir := t.TempDir()
	// Create a config with a tombstone (nil) subagent entry.
	writePerRepoConfig(t, dir, `agents:
  - name: review
    subagents:
      default: haiku
      correctness:
`)
	// Setting the model (without --subagent) should copy the subagents map —
	// including the tombstone — without panicking.
	require.NoError(t, runAgentSet(dir, "review", agentSetFlags{model: "sonnet", modelSet: true}, ui.New(os.Stdout)))
	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	review, found := config.AgentSettingsFor(cfg.AgentEntries(), "review")
	require.True(t, found)
	assert.Equal(t, "sonnet", review.Model)
	require.NotNil(t, review.Subagents)
	assert.Equal(t, "haiku", *review.Subagents["default"])
	val, exists := review.Subagents["correctness"]
	assert.True(t, exists, "tombstone key should be preserved")
	assert.Nil(t, val, "tombstone value should remain nil")
}

func TestRunAgentSet_RejectsPerOrgConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := "version: \"1\"\ndispatch:\n  platform: github-actions\ndefaults:\n  roles:\n    - fullsend\nrepos: {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o644))
	err := runAgentSet(dir, "triage", agentSetFlags{model: "sonnet", modelSet: true}, ui.New(os.Stdout))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "per-org configuration format")
}

// agentEntriesOnlyReader is a ConfigReader without a LocalAgentEntries view.
type agentEntriesOnlyReader struct {
	config.ConfigReader
	entries []config.AgentEntry
}

func (r agentEntriesOnlyReader) AgentEntries() []config.AgentEntry { return r.entries }

func TestLocalAgentEntries_FallsBackToMergedForOtherReaders(t *testing.T) {
	t.Parallel()
	r := agentEntriesOnlyReader{entries: []config.AgentEntry{{Source: "harness/lint.yaml"}}}
	assert.Len(t, localAgentEntries(r), 1, "readers without a local view return their entries")
}

func stubMissingGitHubToken(t *testing.T) {
	t.Helper()
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	old := ghAuthTokenFn
	t.Cleanup(func() { ghAuthTokenFn = old })
	ghAuthTokenFn = func() ([]byte, error) {
		return nil, fmt.Errorf("gh unavailable")
	}
}

func TestDefaultForgeClient_RequiresToken(t *testing.T) {
	stubMissingGitHubToken(t)
	_, err := defaultForgeClient()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "URL agents require a GitHub token")
}

func TestDefaultForgeClient_UsesToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "ghs_test_token")
	client, err := defaultForgeClient()
	require.NoError(t, err)
	require.NotNil(t, client)
}

func TestNewAgentAddCmd_URLRequiresToken(t *testing.T) {
	stubMissingGitHubToken(t)
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	cmd := newAgentAddCmd()
	cmd.SetArgs([]string{"https://github.com/org/repo/blob/main/harness/lint.yaml", "--fullsend-dir", dir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GitHub token")
}

func TestNewAgentAddCmd_URLWithToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "ghs_test_token")
	harnessContent := []byte("role: triage\n")
	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/agents/" + testCommitSHA + "/harness/triage.yaml": harnessContent,
	})
	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	cmd := newAgentAddCmd()
	cmd.SetArgs([]string{srv.URL + "/org/agents/" + testCommitSHA + "/harness/triage.yaml", "--fullsend-dir", dir})
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, cmd.Execute())
}

func TestNewAgentUpdateCmd_EmptySHARequiresToken(t *testing.T) {
	stubMissingGitHubToken(t)
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	cmd := newAgentUpdateCmd()
	cmd.SetArgs([]string{"triage", "--fullsend-dir", dir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GitHub token")
}

func TestNewAgentUpdateCmd_EmptySHABuildsForgeClient(t *testing.T) {
	t.Setenv("GH_TOKEN", "ghs_test_token")
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	cmd := newAgentUpdateCmd()
	cmd.SetArgs([]string{"missing", "--fullsend-dir", dir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestRunAgentSet_Subagents(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	var out bytes.Buffer
	printer := ui.New(&out)

	require.NoError(t, runAgentSet(dir, "review", agentSetFlags{
		subagentSet:  true,
		subagentArgs: []string{"default=haiku", " correctness = opus "},
	}, printer))
	assert.Contains(t, out.String(), "subagents: correctness=opus default=haiku")

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	review, found := config.AgentSettingsFor(cfg.AgentEntries(), "review")
	require.True(t, found)
	require.NotNil(t, review.Subagents)
	assert.Equal(t, "haiku", *review.Subagents["default"])
	assert.Equal(t, "opus", *review.Subagents["correctness"])

	// Empty value tombstones; a second persona is added.
	require.NoError(t, runAgentSet(dir, "review", agentSetFlags{
		subagentSet:  true,
		subagentArgs: []string{"correctness=", "style-conventions=sonnet"},
	}, ui.New(&out)))
	cfg, err = loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	review, _ = config.AgentSettingsFor(cfg.AgentEntries(), "review")
	require.Contains(t, review.Subagents, "correctness")
	assert.Nil(t, review.Subagents["correctness"])
	assert.Equal(t, "sonnet", *review.Subagents["style-conventions"])
	assert.Equal(t, "haiku", *review.Subagents["default"], "unset personas stay")

	// --subagent with no mappings and no existing map drops the empty map
	// rather than serializing `subagents: {}`.
	require.NoError(t, runAgentSet(dir, "triage", agentSetFlags{
		modelSet: true, model: "sonnet", subagentSet: true,
	}, ui.New(&out)))
	cfg, err = loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	triage, found := config.AgentSettingsFor(cfg.AgentEntries(), "triage")
	require.True(t, found)
	assert.Equal(t, "sonnet", triage.Model)
	assert.Nil(t, triage.Subagents)
}

func TestRunAgentSet_SubagentFlagErrors(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	printer := ui.New(os.Stdout)

	tests := []struct {
		name string
		arg  string
		want string
	}{
		{"missing separator", "correctness", `must be key=value`},
		{"empty key", "=haiku", `empty key`},
		{"invalid key", "Correctness=opus", `invalid key`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runAgentSet(dir, "review", agentSetFlags{subagentSet: true, subagentArgs: []string{tt.arg}}, printer)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestRunAgentSet_LoadError(t *testing.T) {
	err := runAgentSet("/nonexistent/path", "triage", agentSetFlags{modelSet: true, model: "sonnet"}, ui.New(os.Stdout))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading config")
}

func TestRunAgentSet_WriteError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Chmod(cfgPath, 0o444))
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })
	err := runAgentSet(dir, "triage", agentSetFlags{modelSet: true, model: "sonnet"}, ui.New(os.Stdout))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing config")
}

func TestRunAgentSet_InvalidSubagentModelRejected(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	err := runAgentSet(dir, "review", agentSetFlags{
		subagentSet:  true,
		subagentArgs: []string{"default=!!!"},
	}, ui.New(os.Stdout))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config validation failed")
}

func TestRunAgentSetCmd_SubagentFlags(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	cmd := newAgentSetCmd()
	cmd.SetArgs([]string{
		"review", "--fullsend-dir", dir,
		"--subagent", "default=haiku",
		"--subagent", "correctness=",
	})
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, cmd.Execute())

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	review, found := config.AgentSettingsFor(cfg.AgentEntries(), "review")
	require.True(t, found)
	require.NotNil(t, review.Subagents)
	assert.Equal(t, "haiku", *review.Subagents["default"])
	assert.Nil(t, review.Subagents["correctness"])
}

func TestRunAgentList_TriggerOnlyEntry(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: review
    trigger: event.transition.kind == "comment_added"
`)
	var buf strings.Builder
	require.NoError(t, runAgentList(dir, ui.New(&buf)))
	assert.Contains(t, buf.String(), "(built-in)  [trigger]")
}

func TestRunAgentList_TriggerModesOnlyEntry(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    trigger_modes:
      bot: false
`)
	var buf strings.Builder
	require.NoError(t, runAgentList(dir, ui.New(&buf)))
	assert.Contains(t, buf.String(), "(built-in)  [trigger_modes]")
}

func TestRunAgentList_BuiltInAndSettings(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: triage
    runtime: claude
    model: sonnet
    effort: high
    subagents:
      default: haiku
    harness:
      timeout_minutes: 30
  - source: harness/lint.yaml
    model: opus
`)
	var buf strings.Builder
	err := runAgentList(dir, ui.New(&buf))
	require.NoError(t, err)
	out := buf.String()
	assert.Contains(t, out, "(built-in)")
	assert.Contains(t, out, "runtime=claude")
	assert.Contains(t, out, "model=sonnet")
	assert.Contains(t, out, "effort=high")
	assert.Contains(t, out, "subagents: default=haiku harness]")
	assert.Contains(t, out, "harness/lint.yaml")
	assert.Contains(t, out, "model=opus")
}

func TestUpsertAgentSource_UpdatesExistingAndAppends(t *testing.T) {
	updated := upsertAgentSource([]config.AgentEntry{
		{Name: "lint", Source: "old.yaml"},
	}, "LINT", "new.yaml")
	require.Len(t, updated, 1)
	assert.Equal(t, "new.yaml", updated[0].Source)

	appended := upsertAgentSource(nil, "triage", "https://example.com/a.yaml")
	require.Len(t, appended, 1)
	assert.Equal(t, "triage", appended[0].Name)
	assert.Equal(t, "https://example.com/a.yaml", appended[0].Source)
}

func TestRunAgentUpdate_PerRepoLocalEntryUpdatesSource(t *testing.T) {
	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	newContent := []byte("role: triage\n")
	newHash := fetch.ComputeSHA256(newContent)
	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/triage.yaml": newContent,
	})
	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	oldSource := srv.URL + "/org/repo/" + testCommitSHA + "/harness/triage.yaml#sha256=1111111111111111111111111111111111111111111111111111111111111111"
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: triage
    source: "`+oldSource+`"
allowed_remote_resources:
  - "`+srv.URL+`/org/repo/"
`)

	require.NoError(t, runAgentUpdate(context.Background(), "triage", newSHA, dir, nil, ui.New(os.Stdout)))
	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	triage, found := config.AgentSettingsFor(cfg.AgentEntries(), "triage")
	require.True(t, found)
	assert.Contains(t, triage.Source, newSHA)
	assert.Contains(t, triage.Source, "#sha256="+newHash)
}

func TestRunAgentUpdate_RewriteHarnessBaseFails(t *testing.T) {
	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	newContent := []byte("role: coder\n")
	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/code.yaml": newContent,
	})
	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	oldBase := srv.URL + "/org/repo/" + testCommitSHA + "/harness/code.yaml#sha256=1111111111111111111111111111111111111111111111111111111111111111"
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - name: code
    source: harness/code.yaml
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	// First occurrence is in a comment, so verification refuses to write.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("# see "+oldBase+"\nbase: "+oldBase+"\nrole: coder\n"),
		0o644,
	))

	err := runAgentUpdate(context.Background(), "code", newSHA, dir, nil, ui.New(os.Stdout))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "was not updated")
}

func TestRewriteHarnessBaseURL_InvalidYAMLAfterReplace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "code.yaml")
	oldURL := "https://example.com/old.yaml"
	require.NoError(t, os.WriteFile(path, []byte("base: "+oldURL+"\nrole: coder\n"), 0o644))

	err := rewriteHarnessBaseURL(path, oldURL, "https://example.com/new.yaml\n{")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "verifying rewritten harness file")
}

func TestAllowlistPrefixForURL_OwnerRepoNotInPath(t *testing.T) {
	// Percent-encoded owner is decoded by the URL parser, so the original
	// string no longer contains "/org/repo/".
	prefix := allowlistPrefixForURL("https://raw.githubusercontent.com/%6frg/repo/" + testCommitSHA + "/file.yaml")
	assert.Equal(t, "", prefix)
}

func TestValidateLocalPath_StatPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	require.NoError(t, os.Mkdir(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	err := validateLocalPath(dir, "locked/missing.yaml")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "checking local path")
}

func TestRunAgentAdd_InvalidNameRejected(t *testing.T) {
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lint.yaml"), []byte("role: coder\n"), 0o644))
	err := runAgentAdd(context.Background(), "lint.yaml", "bad name!", dir, nil, ui.New(os.Stdout))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config validation failed")
}

func TestRunAgentAdd_WriteError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	dir := t.TempDir()
	writePerRepoConfig(t, dir, "")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lint.yaml"), []byte("role: coder\n"), 0o644))
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Chmod(cfgPath, 0o444))
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })
	err := runAgentAdd(context.Background(), "lint.yaml", "", dir, nil, ui.New(os.Stdout))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing config")
}

func TestRunAgentRemove_WriteError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - source: harness/lint.yaml
`)
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Chmod(cfgPath, 0o444))
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })
	err := runAgentRemove(dir, "lint", ui.New(os.Stdout))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing config")
}

func TestRunAgentUpdate_WriteError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	newSHA := "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3"
	newContent := []byte("role: triage\n")
	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/org/repo/" + newSHA + "/harness/triage.yaml": newContent,
	})
	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+srv.URL+`/org/repo/`+testCommitSHA+`/harness/triage.yaml#sha256=1111111111111111111111111111111111111111111111111111111111111111"
allowed_remote_resources:
  - "`+srv.URL+`/org/repo/"
`)
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Chmod(cfgPath, 0o444))
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })
	err := runAgentUpdate(context.Background(), "triage", newSHA, dir, nil, ui.New(os.Stdout))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "writing config")
}

// TestRunAgentSet_OpenAISubagentWarningAbsolutePaths: the runner keeps an
// absolute agent: or provider path as written, so the configure-time check
// must too, or it reads the wrong file and warns falsely or not at all.
func TestRunAgentSet_OpenAISubagentWarningAbsolutePaths(t *testing.T) {
	const warnText = "declares no openai provider"
	for _, tc := range []struct {
		name      string
		absAgent  bool
		providers func(dir string) string
		block     string
		warn      bool
	}{
		{name: "absolute openai provider path counts", providers: func(dir string) string {
			return "  - " + filepath.Join(dir, "providers", "my-oai.yaml") + "\n"
		}},
		{name: "absolute agent path still finds the persona", absAgent: true,
			providers: func(string) string { return "  - vertex-ai\n" }, warn: true},
		{name: "a harness: block may add the provider",
			providers: func(string) string { return "  - vertex-ai\n" }, block: "    harness: { providers: [openai] }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, d := range []string{"harness", "agents", "providers", "skills/probe/sub-agents"} {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "agents", "mix.md"), []byte("You probe.\n"), 0o644))
			agentPath := "agents/mix.md"
			if tc.absAgent {
				agentPath = filepath.Join(dir, "agents", "mix.md")
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "skills", "probe", "SKILL.md"),
				[]byte("---\nname: probe\ndescription: probe\n---\nProbe.\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "skills", "probe", "sub-agents", "checker.md"),
				[]byte("---\nname: checker\nmodel: sonnet\n---\nCheck.\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "providers", "my-oai.yaml"),
				[]byte("name: my-oai\ntype: fullsend-openai\ncredentials:\n  OPENAI_API_KEY: \"\"\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "mix.yaml"),
				[]byte("agent: "+agentPath+"\nrole: test\nmodel: opus\nskills:\n  - skills/probe\nproviders:\n"+tc.providers(dir)), 0o644))
			writePerRepoConfig(t, dir, "agents:\n  - name: mix\n    source: harness/mix.yaml\n"+tc.block)

			var out bytes.Buffer
			require.NoError(t, runAgentSet(dir, "mix", agentSetFlags{
				runtime: "pi", runtimeSet: true,
				subagentSet: true, subagentArgs: []string{"checker=openai/gpt-5.6-luna"},
			}, ui.New(&out)))
			if tc.warn {
				assert.Contains(t, out.String(), warnText)
			} else {
				assert.NotContains(t, out.String(), warnText)
			}
			if tc.block != "" {
				written, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
				require.NoError(t, err)
				assert.Contains(t, string(written), "openai", "agent set keeps the entry's harness: block")
			}
		})
	}
}

// TestRunAgentSet_OpenAISubagentWarnsWithoutProvider covers #7981's
// configure-time check: routing a pi child to openai while the agent's
// local harness declares no openai provider warns in one line, and every
// case the command cannot judge stays silent.
func TestRunAgentSet_OpenAISubagentWarnsWithoutProvider(t *testing.T) {
	const warnText = "declares no openai provider"
	for _, tc := range []struct {
		name      string
		source    string
		providers string
		runtime   string
		subagent  string
		extra     string
		warn      bool
	}{
		{name: "no openai provider declared", source: "harness/mix.yaml", providers: "  - vertex-ai\n",
			runtime: "pi", subagent: "checker=openai/gpt-5.6-luna", warn: true},
		{name: "subagents.default is checked too", source: "harness/mix.yaml", providers: "  - vertex-ai\n",
			runtime: "pi", subagent: "default=openai/gpt-5.6-luna", warn: true},
		{name: "bare openai resolves to the shipped definition", source: "harness/mix.yaml", providers: "  - vertex-ai\n  - openai\n",
			runtime: "pi", subagent: "checker=openai/gpt-5.6-luna"},
		{name: "a path-form openai-typed definition counts", source: "harness/mix.yaml", providers: "  - providers/my-oai.yaml\n",
			runtime: "pi", subagent: "checker=openai/gpt-5.6-luna"},
		{name: "not pi", source: "harness/mix.yaml", providers: "  - vertex-ai\n",
			runtime: "claude", subagent: "checker=openai/gpt-5.6-luna"},
		{name: "child not on openai", source: "harness/mix.yaml", providers: "  - vertex-ai\n",
			runtime: "pi", subagent: "checker=sonnet"},
		{name: "a key naming no persona is left to the run", source: "harness/mix.yaml", providers: "  - vertex-ai\n",
			runtime: "pi", subagent: "typo=openai/gpt-5.6-luna"},
		{name: "an overlay may add providers", source: "harness/mix.yaml", providers: "  - vertex-ai\n",
			extra:   "overlays:\n  - when: 'true'\n    providers:\n      - openai\n",
			runtime: "pi", subagent: "checker=openai/gpt-5.6-luna"},
		{name: "a forge block may add providers", source: "harness/mix.yaml", providers: "  - vertex-ai\n",
			extra:   "forge:\n  github:\n    providers:\n      - openai\n",
			runtime: "pi", subagent: "checker=openai/gpt-5.6-luna"},
		{name: "a URL provider entry is not fetched", source: "harness/mix.yaml", providers: "  - https://example.com/providers/x.yaml\n",
			runtime: "pi", subagent: "checker=openai/gpt-5.6-luna"},
		{name: "a URL harness is not fetched",
			source:  "https://raw.githubusercontent.com/example/agents/0123456789abcdef0123456789abcdef01234567/harness/review.yaml#sha256=" + strings.Repeat("a", 64),
			runtime: "pi", subagent: "checker=openai/gpt-5.6-luna"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, d := range []string{"harness", "agents", "providers"} {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "agents", "mix.md"), []byte("You probe.\n"), 0o644))
			// The persona the --subagent key names, so the warning sees the
			// same discovered set a run does.
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "skills", "probe", "sub-agents"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "skills", "probe", "SKILL.md"),
				[]byte("---\nname: probe\ndescription: probe\n---\nProbe.\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "skills", "probe", "sub-agents", "checker.md"),
				[]byte("---\nname: checker\nmodel: sonnet\n---\nCheck.\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "mix.yaml"),
				[]byte("agent: agents/mix.md\nrole: test\nmodel: opus\nskills:\n  - skills/probe\nproviders:\n"+tc.providers+tc.extra), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "providers", "my-oai.yaml"),
				[]byte("name: my-oai\ntype: fullsend-openai\ncredentials:\n  OPENAI_API_KEY: \"\"\n"), 0o644))
			writePerRepoConfig(t, dir, "allowed_remote_resources:\n  - \"https://raw.githubusercontent.com/example/agents/\"\n"+
				"agents:\n  - name: mix\n    source: "+tc.source+"\n")

			var out bytes.Buffer
			require.NoError(t, runAgentSet(dir, "mix", agentSetFlags{
				runtime: tc.runtime, runtimeSet: true,
				subagentSet: true, subagentArgs: []string{tc.subagent},
			}, ui.New(&out)))
			if tc.warn {
				assert.Contains(t, out.String(), warnText)
				assert.Contains(t, out.String(), "openai/gpt-5.6-luna")
				assert.Contains(t, out.String(), `add "openai" to its providers list`)
				assert.Equal(t, 1, strings.Count(out.String(), warnText), "one line")
			} else {
				assert.NotContains(t, out.String(), warnText)
			}
		})
	}
}

// TestRunAgentSet_OpenAISubagentWarningInheritedRuntime: a --subagent-only
// set leaves the base layer's runtime out of the overlay, but the warning
// still judges the effective (inherited) runtime.
func TestRunAgentSet_OpenAISubagentWarningInheritedRuntime(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"harness", "agents", "skills/probe/sub-agents"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agents", "mix.md"), []byte("You probe.\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "skills", "probe", "SKILL.md"),
		[]byte("---\nname: probe\ndescription: probe\n---\nProbe.\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "skills", "probe", "sub-agents", "checker.md"),
		[]byte("---\nname: checker\nmodel: sonnet\n---\nCheck.\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "mix.yaml"),
		[]byte("agent: agents/mix.md\nrole: test\nmodel: opus\nskills:\n  - skills/probe\nproviders:\n  - vertex-ai\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`version: "1"
agents:
  - name: mix
    source: harness/mix.yaml
    runtime: pi
`), 0o644))
	writePerRepoConfig(t, dir, "")

	var out bytes.Buffer
	require.NoError(t, runAgentSet(dir, "mix", agentSetFlags{
		subagentSet: true, subagentArgs: []string{"checker=openai/gpt-5.6-luna"},
	}, ui.New(&out)))
	assert.Contains(t, out.String(), "declares no openai provider")

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	local, found := config.AgentSettingsFor(localAgentEntries(cfg), "mix")
	require.True(t, found)
	assert.Empty(t, local.Runtime, "inherited runtime not written")
}

// The agent-editing commands resolve the allowlist the way the commands
// that run agents do (config.EffectiveAllowedResources, via
// validateAgentConfig): a base allowed_remote_resources: [] with a
// non-empty overlay list admits an agent covered only by a default
// prefix — the shape run/lint/lock and the dispatch family admit
// (TestAllowlistExpectedOutcomes_LayeredShapes) — while an explicit []
// as the resolved effective value still denies it.
func TestRunAgentSet_AllowlistOverBaseEmptyList(t *testing.T) {
	defaultPrefix := config.DefaultAllowedRemoteResources()[0]
	integrity := "#sha256=" + strings.Repeat("a", 64)
	source := defaultPrefix + "harness/probe.yaml" + integrity

	writeShape := func(t *testing.T, base, overlayAllowlist string) string {
		t.Helper()
		dir := t.TempDir()
		overlay := overlayAllowlist + fmt.Sprintf("agents:\n  - name: probe\n    source: %q\n", source)
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.OverlayConfigFile), []byte(overlay), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.BaseConfigFile), []byte(base), 0o644))
		return dir
	}

	// A non-empty overlay list over a base [] resolves non-empty, so the
	// ensured default prefixes apply and the default-prefix agent passes.
	dir := writeShape(t, "allowed_remote_resources: []\n", "allowed_remote_resources:\n  - https://overlay.example.com/\n")
	var out bytes.Buffer
	require.NoError(t, runAgentSet(dir, "probe", agentSetFlags{model: "opus", modelSet: true}, ui.New(&out)))

	// An explicit [] as the resolved effective value stays deny-all.
	dir = writeShape(t, "", "allowed_remote_resources: []\n")
	err := runAgentSet(dir, "probe", agentSetFlags{model: "opus", modelSet: true}, ui.New(&out))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not covered by allowed_remote_resources")
}

// Removing the last locally-listed prefix must not write an explicit []
// (deny-all): over a base [] the default prefixes are kept, so the
// remaining default-prefix agent stays admitted and the config stays
// editable — the base-[] remove shape `agent add` now writes.
func TestRunAgentRemove_AllowlistOverBaseEmptyList(t *testing.T) {
	defaultPrefix := config.DefaultAllowedRemoteResources()[0]
	integrity := "#sha256=" + strings.Repeat("a", 64)
	probeSource := defaultPrefix + "harness/probe.yaml" + integrity
	otherPrefix := "https://raw.githubusercontent.com/other-org/repo/"
	otherSource := otherPrefix + testCommitSHA + "/harness/other.yaml" + integrity

	dir := t.TempDir()
	overlay := fmt.Sprintf("allowed_remote_resources:\n  - %q\nagents:\n  - name: probe\n    source: %q\n  - name: other\n    source: %q\n", otherPrefix, probeSource, otherSource)
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.OverlayConfigFile), []byte(overlay), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.BaseConfigFile), []byte("allowed_remote_resources: []\n"), 0o644))

	var out bytes.Buffer
	require.NoError(t, runAgentRemove(dir, "other", ui.New(&out)))

	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	agents := cfg.AgentEntries()
	require.Len(t, agents, 1)
	assert.Equal(t, "probe", agents[0].DerivedName())
	// The remaining default-prefix agent is still admitted.
	require.NoError(t, validateAgentConfig(cfg))
	// The removed agent's prefix is gone and the overlay no longer
	// resolves deny-all: it carries the default prefix the remaining
	// agent uses, not the whole default list.
	resources := cfg.AllowedResources()
	assert.NotContains(t, resources, otherPrefix)
	assert.Equal(t, []string{defaultPrefix}, resources)
}

// `agent remove` writes default prefixes over a deny-all chain only while
// a remaining agent still sits under one, and only the prefixes those
// agents use: with no remaining remote agent a base [] keeps deny-all,
// and the GITHUB_SERVER_URL-derived entries are baked into the committed
// config.yaml only when a remaining agent sits under one.
func TestRunAgentRemove_DefaultsOnlyWhenNeeded(t *testing.T) {
	defaultPrefix := config.DefaultAllowedRemoteResources()[0]
	integrity := "#sha256=" + strings.Repeat("a", 64)
	// Case-variant host: the validator admits it (MatchingAllowedPrefixInList
	// lowercases both sides), so the needed filter must match it the same
	// way or the removal would fail closed over a base [].
	probeSource := "https://RAW.githubusercontent.com/fullsend-ai/fullsend/harness/probe.yaml" + integrity
	otherPrefix := "https://raw.githubusercontent.com/other-org/repo/"
	otherSource := otherPrefix + testCommitSHA + "/harness/other.yaml" + integrity

	writeShape := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		overlay := fmt.Sprintf("allowed_remote_resources:\n  - %q\nagents:\n  - name: probe\n    source: %q\n  - name: other\n    source: %q\n", otherPrefix, probeSource, otherSource)
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.OverlayConfigFile), []byte(overlay), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.BaseConfigFile), []byte("allowed_remote_resources: []\n"), 0o644))
		return dir
	}

	t.Run("no remaining remote agent keeps deny-all", func(t *testing.T) {
		dir := t.TempDir()
		overlay := fmt.Sprintf("allowed_remote_resources:\n  - %q\nagents:\n  - name: other\n    source: %q\n", otherPrefix, otherSource)
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.OverlayConfigFile), []byte(overlay), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.BaseConfigFile), []byte("allowed_remote_resources: []\n"), 0o644))

		var out bytes.Buffer
		require.NoError(t, runAgentRemove(dir, "other", ui.New(&out)))

		cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
		require.NoError(t, err)
		assert.Empty(t, cfg.AgentEntries())
		// The local key stays dropped: the base [] keeps deny-all.
		assert.Empty(t, cfg.AllowedResources())
		require.NoError(t, validateAgentConfig(cfg))
	})

	t.Run("a remaining default-prefix agent writes only its prefix", func(t *testing.T) {
		// A GHES GITHUB_SERVER_URL adds host-specific default prefixes;
		// none is written while no remaining agent sits under one.
		t.Setenv("GITHUB_SERVER_URL", "https://ghes.example.com")
		dir := writeShape(t)

		var out bytes.Buffer
		require.NoError(t, runAgentRemove(dir, "other", ui.New(&out)))

		cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
		require.NoError(t, err)
		agents := cfg.AgentEntries()
		require.Len(t, agents, 1)
		assert.Equal(t, "probe", agents[0].DerivedName())
		resources := cfg.AllowedResources()
		assert.Equal(t, []string{defaultPrefix}, resources)
		for _, r := range resources {
			assert.NotContains(t, r, "ghes.example.com")
		}
		require.NoError(t, validateAgentConfig(cfg))
	})
}

// `agent remove` cleans only the overlay's own allowlist layer: with no
// base layer and a GHES GITHUB_SERVER_URL, removing one of two
// locally-listed prefixes leaves the other local entry alone in
// config.yaml — no default and no GHES-derived prefix is baked in.
func TestRunAgentRemove_NoDefaultsBakedWithoutBase(t *testing.T) {
	t.Setenv("GITHUB_SERVER_URL", "https://ghes.example.com")
	defaultPrefix := config.DefaultAllowedRemoteResources()[0]
	integrity := "#sha256=" + strings.Repeat("a", 64)
	otherPrefix := "https://raw.githubusercontent.com/other-org/repo/"
	otherSource := otherPrefix + testCommitSHA + "/harness/other.yaml" + integrity
	removedPrefix := "https://example.com/removed-org/repo/"
	removedSource := removedPrefix + testCommitSHA + "/harness/removed.yaml" + integrity

	t.Run("local-only write, no defaults or GHES entries", func(t *testing.T) {
		dir := t.TempDir()
		overlay := fmt.Sprintf("allowed_remote_resources:\n  - %q\n  - %q\nagents:\n  - name: other\n    source: %q\n  - name: removed\n    source: %q\n", otherPrefix, removedPrefix, otherSource, removedSource)
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.OverlayConfigFile), []byte(overlay), 0o644))

		var out bytes.Buffer
		require.NoError(t, runAgentRemove(dir, "removed", ui.New(&out)))

		written, err := os.ReadFile(filepath.Join(dir, config.OverlayConfigFile))
		require.NoError(t, err)
		// Only the overlay's own entries are in config.yaml: the other
		// local prefix stays, the removed one goes, and neither
		// fullsend's default prefixes nor the GITHUB_SERVER_URL-derived
		// GHES entries reach the committed file.
		assert.Contains(t, string(written), otherPrefix)
		assert.NotContains(t, string(written), removedPrefix)
		assert.NotContains(t, string(written), defaultPrefix)
		assert.NotContains(t, string(written), "ghes.example.com")

		cfg, err := loadAgentConfig(filepath.Join(dir, config.OverlayConfigFile))
		require.NoError(t, err)
		// The overlay's own list is exactly the remaining local entry
		// (the resolved read keeps unioning the parent chain's
		// defaults; that is the layering design, not a write).
		local, ok := cfg.(interface{ LocalAllowedRemoteResources() []string })
		require.True(t, ok)
		assert.Equal(t, []string{otherPrefix}, local.LocalAllowedRemoteResources())
		require.NoError(t, validateAgentConfig(cfg))
	})

	t.Run("a base-owned prefix is left to the base", func(t *testing.T) {
		dir := t.TempDir()
		overlay := fmt.Sprintf("agents:\n  - name: removed\n    source: %q\n", removedSource)
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.OverlayConfigFile), []byte(overlay), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.BaseConfigFile), []byte(fmt.Sprintf("allowed_remote_resources:\n  - %q\n", removedPrefix)), 0o644))

		var out bytes.Buffer
		require.NoError(t, runAgentRemove(dir, "removed", ui.New(&out)))
		// The base owns the prefix: nothing is announced, the overlay
		// key stays omitted, and the base still resolves it (its own
		// parent chain keeps unioning fullsend's defaults).
		assert.NotContains(t, out.String(), "Removed unused prefix")
		cfg, err := loadAgentConfig(filepath.Join(dir, config.OverlayConfigFile))
		require.NoError(t, err)
		local, ok := cfg.(interface{ LocalAllowedRemoteResources() []string })
		require.True(t, ok)
		assert.Nil(t, local.LocalAllowedRemoteResources())
		assert.Contains(t, cfg.AllowedResources(), removedPrefix)
	})
}

// `agent add` appends to the overlay's own allowlist layer only, so with
// no base layer and a GHES GITHUB_SERVER_URL the written config.yaml
// carries the local entries plus the new prefix and nothing else: no
// fullsend default prefix and no GHES-derived entry is baked in. Drives
// runAgentAdd end-to-end against the offline test server, like
// TestRunAgentAdd_URLAddsAllowlistPrefix, with a pre-existing local
// allowlist entry and GITHUB_SERVER_URL set.
func TestAgentAddWritesLocalOnly(t *testing.T) {
	t.Setenv("GITHUB_SERVER_URL", "https://ghes.example.com")
	defaultPrefix := config.DefaultAllowedRemoteResources()[0]
	localPrefix := "https://raw.githubusercontent.com/other-org/repo/"

	harnessContent := []byte("role: triage\n")
	harnessHash := fetch.ComputeSHA256(harnessContent)
	srv, policy := newAgentTestServer(t, map[string][]byte{
		"/my-org/my-agents/" + testCommitSHA + "/harness/triage.yaml": harnessContent,
	})
	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = origPolicy }()

	dir := t.TempDir()
	writePerRepoConfig(t, dir, "allowed_remote_resources:\n  - "+localPrefix+"\n")

	source := srv.URL + "/my-org/my-agents/" + testCommitSHA + "/harness/triage.yaml#sha256=" + harnessHash
	client := forge.NewFakeClient()
	printer := ui.New(os.Stdout)
	require.NoError(t, runAgentAdd(context.Background(), source, "", dir, client, printer))

	written, err := os.ReadFile(filepath.Join(dir, config.OverlayConfigFile))
	require.NoError(t, err)
	newPrefix := srv.URL + "/my-org/my-agents/"
	assert.Contains(t, string(written), localPrefix)
	assert.Contains(t, string(written), newPrefix)
	assert.NotContains(t, string(written), defaultPrefix)
	assert.NotContains(t, string(written), "ghes.example.com")

	cfg, err := loadAgentConfig(filepath.Join(dir, config.OverlayConfigFile))
	require.NoError(t, err)
	local, ok := cfg.(interface{ LocalAllowedRemoteResources() []string })
	require.True(t, ok)
	// Exactly the overlay's own entries, in write order: the local
	// prefix that was already there plus the new one.
	assert.Equal(t, []string{localPrefix, newPrefix}, local.LocalAllowedRemoteResources())
	require.NoError(t, validateAgentConfig(cfg))
}

// `agent add` checks the prefix against the effective allowlist, so a
// default prefix the running commands already admit leaves the overlay
// list unchanged. The gate needs a default-prefix source, which the
// offline test server cannot serve, so the decision is pinned directly;
// the write it gates is pinned end-to-end by TestAgentAddWritesLocalOnly.
func TestAgentAddWritesPrefix_AllowlistOverBaseEmptyList(t *testing.T) {
	defaultPrefix := config.DefaultAllowedRemoteResources()[0]

	writeShape := func(t *testing.T, base, overlayAllowlist string) config.ConfigWriter {
		t.Helper()
		dir := t.TempDir()
		overlay := overlayAllowlist + "agents: []\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.OverlayConfigFile), []byte(overlay), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, config.BaseConfigFile), []byte(base), 0o644))
		cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
		require.NoError(t, err)
		return cfg
	}

	// A non-empty overlay list over a base [] carries the default
	// prefixes, so a default-prefix source leaves the list unchanged.
	cfg := writeShape(t, "allowed_remote_resources: []\n", "allowed_remote_resources:\n  - https://overlay.example.com/\n")
	assert.False(t, agentAddWritesPrefix(cfg, defaultPrefix))
	// An unlisted prefix is still written.
	assert.True(t, agentAddWritesPrefix(cfg, "https://unlisted.example.com/foo/"))

	// An explicit [] as the resolved effective value stays deny-all, so
	// even a default prefix must be written to admit the agent.
	cfg = writeShape(t, "", "allowed_remote_resources: []\n")
	assert.True(t, agentAddWritesPrefix(cfg, defaultPrefix))
}

func TestParseAgentSourceURL_ConfiguredGitHubHost(t *testing.T) {
	rawURL := "https://ghe.example.com/my-org/agents/raw/" + testCommitSHA + "/harness/triage.yaml"

	// Without the configured host the URL is not recognized as raw content:
	// the generic fallback misreads the "raw" segment as the ref.
	generic, err := parseAgentSourceURL(rawURL, "")
	require.NoError(t, err)
	assert.Equal(t, "raw", generic.Ref)

	info, err := parseAgentSourceURL(rawURL, "https://ghe.example.com")
	require.NoError(t, err)
	assert.Equal(t, "my-org", info.Owner)
	assert.Equal(t, "agents", info.Repo)
	assert.Equal(t, testCommitSHA, info.Ref)
	assert.Equal(t, "harness/triage.yaml", info.Path)
	assert.Equal(t, "https://ghe.example.com/my-org/agents.git", info.CloneURL())
}

func TestParseAgentSourceURL_ConfiguredGitHubHostFromEnv(t *testing.T) {
	t.Setenv(forge.GitHubServerURLEnv, "https://ghe.example.com")
	// The prefix is scoped to the repo's raw/ path, the shape of the
	// configured-host default prefixes, not the whole repository.
	prefix := allowlistPrefixForURL("https://GHE.example.com/my-org/agents/raw/" + testCommitSHA + "/harness/triage.yaml")
	assert.Equal(t, "https://ghe.example.com/my-org/agents/raw/", prefix)

	// raw.githubusercontent.com sources keep the repo-wide prefix.
	prefix = allowlistPrefixForURL("https://raw.githubusercontent.com/my-org/agents/" + testCommitSHA + "/harness/triage.yaml")
	assert.Equal(t, "https://raw.githubusercontent.com/my-org/agents/", prefix)
}

// TestAgentAddWritesPrefix_ConfiguredHostDefaultRepo pins that `agent add`
// of a default repository's raw URL on the configured GitHub host writes
// nothing: its prefix equals the configured-host default prefix, so no
// broader entry lands in config.yaml. A non-default repo is still written.
func TestAgentAddWritesPrefix_ConfiguredHostDefaultRepo(t *testing.T) {
	t.Setenv(forge.GitHubServerURLEnv, "https://ghe.example.com")

	dir := t.TempDir()
	overlay := "allowed_remote_resources:\n  - https://overlay.example.com/\nagents: []\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.OverlayConfigFile), []byte(overlay), 0o644))
	cfg, err := loadAgentConfig(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)

	defaultRepoPrefix := allowlistPrefixForURL("https://ghe.example.com/fullsend-ai/agents/raw/" + testCommitSHA + "/harness/triage.yaml")
	require.Equal(t, "https://ghe.example.com/fullsend-ai/agents/raw/", defaultRepoPrefix)
	assert.Contains(t, config.DefaultAllowedRemoteResources(), defaultRepoPrefix)
	assert.False(t, agentAddWritesPrefix(cfg, defaultRepoPrefix))

	otherPrefix := allowlistPrefixForURL("https://ghe.example.com/my-org/agents/raw/" + testCommitSHA + "/harness/triage.yaml")
	assert.True(t, agentAddWritesPrefix(cfg, otherPrefix))
}

// --- agent update: effectively disabled agents ---

func TestRunAgentUpdateAll_SkipsSuppressionOverlayOverBase(t *testing.T) {
	// A suppression-only overlay {name: triage, enabled: false} over an
	// agent registered in config.base.yaml: --all skips it and leaves
	// config.yaml byte-for-byte unchanged (no source: or ref: is written
	// into the suppression entry).
	stubRepinFetch(t, map[string][]byte{})
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`version: "1"
agents:
  - name: triage
    source: "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`), 0o644))
	writePerRepoConfig(t, dir, `agents:
  - name: triage
    enabled: false
`)
	before, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)

	var buf strings.Builder
	err = runAgentUpdateAll(context.Background(), "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)

	after, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
	assert.Contains(t, buf.String(), "triage  skipped (disabled)")
}

func TestRunAgentUpdateAll_SkipsEnableThenDisablePair(t *testing.T) {
	stubRepinFetch(t, map[string][]byte{})
	dir := t.TempDir()
	writePerRepoConfig(t, dir, `agents:
  - "`+refTestPinned("agents", refTestOldSHA, "harness/triage.yaml", refTestOldHash)+`"
  - name: triage
    enabled: false
allowed_remote_resources:
  - "https://raw.githubusercontent.com/org/agents/"
`)
	before, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)

	var buf strings.Builder
	err = runAgentUpdateAll(context.Background(), "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)

	after, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "the later enabled: false wins, so the earlier entry is not updated")
	assert.Contains(t, buf.String(), "triage  skipped (disabled)")

	// Updating the agent by name reports that it is disabled.
	err = runAgentUpdate(context.Background(), "triage", "v1", dir, refTestClient("agents"), ui.New(&buf))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is disabled")
}

func TestFindRegisteredAgent_LastWriterWins(t *testing.T) {
	off := false
	pair := []config.AgentEntry{
		{Name: "triage", Source: "triage.yaml"},
		{Name: "triage", Enabled: &off},
	}
	_, found := findRegisteredAgent(pair, "triage")
	assert.False(t, found, "a later enabled: false supersedes the earlier entry")

	reenabled := []config.AgentEntry{
		{Name: "triage", Enabled: &off},
		{Name: "triage", Source: "triage.yaml"},
	}
	idx, found := findRegisteredAgent(reenabled, "TRIAGE")
	assert.True(t, found)
	assert.Equal(t, 1, idx)
}

func TestUpsertAgentPin_NeverMutatesSuppressionEntry(t *testing.T) {
	off := false
	agents := []config.AgentEntry{{Name: "triage", Enabled: &off}}
	got := upsertAgentPin(agents, "triage", "https://example.com/a.yaml", "main")
	require.Len(t, got, 1)
	assert.False(t, got[0].IsEnabled())
	assert.Empty(t, got[0].Source)
	assert.Empty(t, got[0].Ref)
}

func TestRunAgentUpdateAll_DisabledAgentDoesNotBlockSharedHarness(t *testing.T) {
	content := []byte("role: coder\n")
	hash := fetch.ComputeSHA256(content)
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestTagSHA, "harness/shared.yaml"): content,
	})
	dir := t.TempDir()
	// The disabled agent tracks a different ref; if it were counted it
	// would conflict with the active agent on the shared harness.
	writePerRepoConfig(t, dir, `agents:
  - name: code-off
    source: shared.yaml
    ref: main
    enabled: false
  - name: code-on
    source: shared.yaml
    ref: tag:v1
`)
	harnessPath := filepath.Join(dir, "shared.yaml")
	require.NoError(t, os.WriteFile(harnessPath,
		[]byte("base: "+refTestPinned("agents", refTestOldSHA, "harness/shared.yaml", refTestOldHash)+"\nrole: coder\n"), 0o644))

	var buf strings.Builder
	err := runAgentUpdateAll(context.Background(), "", dir, refTestClient("agents"), ui.New(&buf))
	require.NoError(t, err)

	got, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	assert.Contains(t, string(got), "base: "+refTestPinned("agents", refTestTagSHA, "harness/shared.yaml", hash))
	out := buf.String()
	assert.Contains(t, out, "code-off  skipped (disabled)")
	assert.Contains(t, out, "code-on   "+refTestOldSHA[:12]+" -> "+refTestTagSHA[:12])
}

func TestApplyHarnessGroup_RollbackLeavesUnmodifiedConfigUntouched(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	stubRepinFetch(t, map[string][]byte{
		refTestRaw("agents", refTestBranchSHA, "harness/shared.yaml"): []byte("role: coder\n"),
		refTestRaw("agents", refTestBranchSHA, "harness/triage.yaml"): []byte("role: triage\n"),
	})
	dir := t.TempDir()
	harnessPath, harnessYAML := sharedHarnessConfig(t, dir)
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Chmod(cfgPath, 0o444))
	t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })
	infoBefore, err := os.Stat(cfgPath)
	require.NoError(t, err)

	var buf strings.Builder
	err = runAgentUpdateAll(context.Background(), "main", dir, refTestClient("agents"), ui.New(&buf))
	require.Error(t, err)

	// The harness was rewritten and put back; config.yaml was never written,
	// so the rollback must not have replaced it.
	got, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	assert.Equal(t, harnessYAML, string(got))
	infoAfter, err := os.Stat(cfgPath)
	require.NoError(t, err)
	assert.True(t, os.SameFile(infoBefore, infoAfter), "config.yaml keeps its inode: the rollback did not rewrite it")
	assert.Equal(t, os.FileMode(0o444), infoAfter.Mode().Perm())

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".restore-"), "leftover temp file %s", e.Name())
	}
}
