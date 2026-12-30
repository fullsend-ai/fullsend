Warning: truncated output (original token count: 113663)
Total output lines: 11937

package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"debug/elf"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/binary"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/fetchsvc"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/gitlabroles"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/retry"
	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/statuscomment"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestRunCommand_RequiresAgentName(t *testing.T) {
	cmd := newRunCmd()
	cmd.SetArgs([]string{})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "accepts 1 arg(s)")
}

func TestRunCommand_HasFullsendDirFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("fullsend-dir")
	require.NotNil(t, flag)
	assert.Equal(t, defaultFullsendDir, flag.DefValue)
	assert.NotContains(t, flag.Annotations, "cobra_annotation_bash_completion_one_required_flag")
}

func TestRunCommand_RegisteredOnRoot(t *testing.T) {
	root := newRootCmd()
	found := false
	for _, sub := range root.Commands() {
		if sub.Name() == "run" {
			found = true
			break
		}
	}
	assert.True(t, found, "run command should be registered on root")
}

func TestRunCommand_HasNoPostScriptFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("no-post-script")
	require.NotNil(t, flag)
	assert.Equal(t, "false", flag.DefValue)
}

func TestRunCommand_HasNoResolveInferenceProviderFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("resolve-inference-provider")
	assert.Nil(t, flag)
}

func TestRunCommand_HasOutputDirFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("output-dir")
	require.NotNil(t, flag)
	assert.Equal(t, "", flag.DefValue)
}

func TestRunCommand_HasTargetRepoFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("target-repo")
	require.NotNil(t, flag)
	assert.Equal(t, "", flag.DefValue)

	annotations := flag.Annotations
	require.Contains(t, annotations, "cobra_annotation_bash_completion_one_required_flag")
}

func TestRunCommand_HasOfflineFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("offline")
	require.NotNil(t, flag)
	assert.Equal(t, "false", flag.DefValue)
}

func TestRunCommand_HasMaxDepthFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("max-depth")
	require.NotNil(t, flag)
	assert.Equal(t, "10", flag.DefValue)
}

func TestRunCommand_HasMaxResourcesFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("max-resources")
	require.NotNil(t, flag)
	assert.Equal(t, "50", flag.DefValue)
}

func TestRunCommand_AcceptsZeroMaxDepth(t *testing.T) {
	cmd := newRunCmd()
	cmd.SetArgs([]string{"test-agent", "--fullsend-dir", "/tmp", "--target-repo", "/tmp", "--max-depth", "0"})
	err := cmd.Execute()
	// --max-depth 0 is valid (disables transitive resolution); the error
	// should come from the run flow, not flag validation.
	if err != nil {
		assert.NotContains(t, err.Error(), "--max-depth must be >= 0")
	}
}

func TestRunCommand_RejectsNegativeMaxDepth(t *testing.T) {
	cmd := newRunCmd()
	cmd.SetArgs([]string{"test-agent", "--fullsend-dir", "/tmp", "--target-repo", "/tmp", "--max-depth", "-1"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--max-depth must be >= 0")
}

func TestRunCommand_RejectsZeroMaxResources(t *testing.T) {
	cmd := newRunCmd()
	cmd.SetArgs([]string{"test-agent", "--fullsend-dir", "/tmp", "--target-repo", "/tmp", "--max-resources", "0"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--max-resources must be >= 1")
}

func TestRunCommand_RejectsNegativeMaxResources(t *testing.T) {
	cmd := newRunCmd()
	cmd.SetArgs([]string{"test-agent", "--fullsend-dir", "/tmp", "--target-repo", "/tmp", "--max-resources", "-1"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--max-resources must be >= 1")
}

// neutralizeAgentsRepoFallback ensures fixture-based runAgent tests are
// hermetic with respect to ambient GitHub credentials. Without this,
// runAgent may resolve a token from $GH_TOKEN, $GITHUB_TOKEN, or
// `gh auth token` (keyring), construct a non-nil forge client, and
// silently fetch live harness content from fullsend-ai/agents instead
// of using the test's local fixture. Even without credentials, the
// unauthenticated forge client can reach the public agents repo.
//
// This helper neutralizes both credential sources and the network
// fallback path so tests exercise only their local fixtures
// regardless of the developer's environment. See #5569.
func neutralizeAgentsRepoFallback(t *testing.T) {
	t.Helper()
	// Blank credential env vars so resolveToken() does not pick up
	// ambient tokens.
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	// Point GH_CONFIG_DIR to an empty directory so the third
	// resolveToken() fallback (`gh auth token`) finds no keyring
	// state.
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	// Override the agents-repo URL prefix so that even if an
	// unauthenticated forge client is constructed (gh.New("")),
	// the fetch step in tryAgentsRepoFallback fails immediately
	// rather than hitting the real raw.githubusercontent.com.
	orig := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = "https://127.0.0.1:1/agents-repo-blocked-by-test/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = orig })
}

// writePolicyFixture commits a one-field OpenShell policy so ValidateFilesExist
// accepts a harness that names policy: policies/base.yaml.
func writePolicyFixture(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "policies", "base.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("version: 1\n"), 0o644))
}

// useFakeOpenshell prepends testdata/ to PATH so the stub openshell binary
// is found instead of a real installation, causing tests to fail fast at
// sandbox.CheckGateway instead of actually running agents. Also
// neutralizes ambient GitHub credentials to prevent the agents-repo
// fallback from bypassing local fixtures (#5569).
func useFakeOpenshell(t *testing.T) {
	t.Helper()
	t.Setenv("GITHUB_ACTIONS", "false")
	neutralizeAgentsRepoFallback(t)
	testdataDir, err := filepath.Abs("testdata")
	require.NoError(t, err)
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", testdataDir+string(filepath.ListSeparator)+origPath)
}

// useFakeOpenshellProviders uses a stub that passes CheckGateway and handles
// provider/profile/sandbox commands, allowing tests to exercise the full
// provider/profile orchestration block in runAgent. Also neutralizes
// ambient GitHub credentials (#5569).
func useFakeOpenshellProviders(t *testing.T) {
	t.Helper()
	t.Setenv("GITHUB_ACTIONS", "false")
	neutralizeAgentsRepoFallback(t)
	// ImportProfileVerified keeps a per-id content cache under os.TempDir()
	// and the providers-stub records imported ids there; isolate both.
	t.Setenv("TMPDIR", t.TempDir())
	stubDir, err := filepath.Abs(filepath.Join("testdata", "providers-stub"))
	require.NoError(t, err)
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", stubDir+string(filepath.ListSeparator)+origPath)
}

// fakeSandboxBinary writes a minimal ELF header for the sandbox arch and
// returns its path, to pass as runAgent's fullsendBinary in tests whose
// run reaches bootstrapCommon. With no binary given, bootstrapCommon
// archives and uploads the running executable — the whole test binary,
// tens of megabytes.
func fakeSandboxBinary(t *testing.T) string {
	t.Helper()
	machine := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[sandboxArch()]
	hdr := make([]byte, 64) // an ELF64 header with no program or section headers
	copy(hdr, elf.ELFMAG)
	hdr[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	hdr[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	hdr[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	hdr[16] = byte(elf.ET_EXEC) // e_type
	hdr[18], hdr[19] = byte(machine), byte(machine>>8)
	hdr[20] = byte(elf.EV_CURRENT) // e_version
	hdr[52] = 64                   // e_ehsize
	path := filepath.Join(t.TempDir(), "fullsend")
	require.NoError(t, os.WriteFile(path, hdr, 0o755))
	require.NoError(t, binary.ValidateLinuxBinary(path, sandboxArch()), "the fake binary must pass bootstrapCommon's check")
	return path
}

func TestRunAgent_HarnessLoadPipeline(t *testing.T) {
	// Exercises the early runAgent pipeline: absFullsendDir, policy,
	// org config loading, LoadWithBase, baseDeps, ResolveRelativeTo.
	// The function fails later at sandbox.CheckGateway (stub exits 1),
	// but by then all harness-loading code paths are covered.
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
}

func TestRunAgent_YMLFallback(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yml"),
		[]byte("agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yml\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
}

func TestRunAgent_HarnessNotFound(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "nonexistent", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config and agents-repo fallback unavailable")
}

func TestRunAgent_HarnessLoadWithOrgConfig(t *testing.T) {
	// Same as above but with a config.yaml present, covering the
	// orgCfg != nil → orgAllowlist path.
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\nallowed_remote_resources:\n  - \"https://example.com/\"\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
}

func TestRunAgent_FetchOnlyHarnessRemoteResourcesNotSubset(t *testing.T) {
	// A harness with no URL references that opts into runtime fetching
	// (allow_runtime_fetch + allowed_remote_resources) still starts the
	// fetch service, so its allowlist must be checked against
	// config.yaml's — the subset check must not be gated on
	// HasURLReferences (#9291).
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\nallow_runtime_fetch: true\nallowed_remote_resources:\n  - \"https://disallowed.example.com/\"\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\nallowed_remote_resources:\n  - \"https://allowed.example.com/\"\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "validating allowed remote resources")
	assert.Contains(t, err.Error(), `"https://disallowed.example.com/" is not covered by the org allowlist`)
}

func TestRunAgent_PerRepoConfig(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("version: \"1\"\nroles:\n  - triage\n  - coder\nagents:\n  - harness/code.yaml\nallowed_remote_resources:\n  - \"https://example.com/\"\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
}

func TestTryLoadFullsendConfig_PerRepoFallback(t *testing.T) {
	t.Setenv("GITHUB_SERVER_URL", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"version: \"1\"\nroles:\n  - triage\nallowed_remote_resources:\n  - \"https://example.com/\"\nagents:\n  - name: lint\n    source: harness/lint.yaml\n",
	), 0o644))

	printer := ui.New(io.Discard)
	cfg := tryLoadFullsendConfig(path, printer)
	require.NotNil(t, cfg)
	expected := []string{
		"https://example.com/",
		"https://raw.githubusercontent.com/fullsend-ai/fullsend/",
		"https://raw.githubusercontent.com/fullsend-ai/agents/",
	}
	assert.Equal(t, expected, cfg.AllowedResources())
	require.Len(t, cfg.AgentEntries(), 1)
	assert.Equal(t, "lint", cfg.AgentEntries()[0].Name)
	prc, ok := cfg.(config.PerRepoConfigReader)
	require.True(t, ok)
	assert.Equal(t, []string{"triage"}, prc.ConfigRoles())
}

func TestTryLoadFullsendConfig_MissingFile(t *testing.T) {
	printer := ui.New(io.Discard)
	cfg := tryLoadFullsendConfig("/nonexistent/config.yaml", printer)
	assert.Nil(t, cfg)
}

func TestTryLoadFullsendConfig_UnreadableFile(t *testing.T) {
	// A directory at the config path stats fine but fails to read with
	// EISDIR for any user, root included, so this needs no chmod and no
	// root skip.
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.Mkdir(path, 0o755))

	printer := ui.New(io.Discard)
	cfg := tryLoadFullsendConfig(path, printer)
	assert.Nil(t, cfg)
}

func TestTryLoadFullsendConfig_MalformedYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("[[[not yaml"), 0o644))

	printer := ui.New(io.Discard)
	cfg := tryLoadFullsendConfig(path, printer)
	assert.Nil(t, cfg)
}

func TestRequireFullsendConfig_MissingFile(t *testing.T) {
	printer := ui.New(io.Discard)
	cfg, err := requireFullsendConfig("/nonexistent/config.yaml", printer)
	assert.Nil(t, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "URL-referenced resources require a config.yaml")
}

func TestRequireFullsendConfig_UnreadableFile(t *testing.T) {
	// A config path under a regular file fails with ENOTDIR for any user,
	// root included, so this needs no chmod and no root skip.
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o644))
	path := filepath.Join(blocker, "config.yaml")

	printer := ui.New(io.Discard)
	cfg, err := requireFullsendConfig(path, printer)
	assert.Nil(t, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading fullsend config for remote resource validation")
}

func TestRequireFullsendConfig_MalformedYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("[[[not yaml"), 0o644))

	printer := ui.New(io.Discard)
	cfg, err := requireFullsendConfig(path, printer)
	assert.Nil(t, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing config.yaml")
}

func TestRequireFullsendConfig_PerRepoFallback(t *testing.T) {
	t.Setenv("GITHUB_SERVER_URL", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"version: \"1\"\nroles:\n  - triage\nallowed_remote_resources:\n  - \"https://example.com/\"\n",
	), 0o644))

	printer := ui.New(io.Discard)
	cfg, err := requireFullsendConfig(path, printer)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	expected := []string{
		"https://example.com/",
		"https://raw.githubusercontent.com/fullsend-ai/fullsend/",
		"https://raw.githubusercontent.com/fullsend-ai/agents/",
	}
	assert.Equal(t, expected, cfg.AllowedResources())
	prc, ok := cfg.(config.PerRepoConfigReader)
	require.True(t, ok)
	assert.Equal(t, []string{"triage"}, prc.ConfigRoles())
}

func TestIsPerRepoYAML(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want bool
	}{
		{"per-repo with roles", "version: '1'\nroles:\n  - triage\n", true},
		{"org with dispatch", "version: '1'\ndispatch:\n  platform: github\n", false},
		{"org with repos", "version: '1'\nrepos:\n  acme/widget:\n    enabled: true\n", false},
		{"org with dispatch and roles", "version: '1'\ndispatch:\n  platform: github\nroles:\n  - triage\n", false},
		{"per-repo with inference", "version: '1'\ninference:\n  provider: vertex\n", true},
		{"org with inference and dispatch", "version: '1'\ninference:\n  provider: vertex\ndispatch:\n  platform: github\n", false},
		{"org with defaults", "version: '1'\ndefaults:\n  roles:\n    - triage\n", false},
		{"per-repo without roles", "version: '1'\nkill_switch: false\n", true},
		{"minimal (no discriminator)", "version: '1'\n", true},
		{"invalid yaml", "[[[bad", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, config.IsPerRepoYAML([]byte(tt.yaml)))
		})
	}
}

func TestTryLoadFullsendConfig_PerRepoMalformed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("roles:\n  triage: true\n"), 0o644))

	printer := ui.New(io.Discard)
	cfg := tryLoadFullsendConfig(path, printer)
	assert.Nil(t, cfg)
}

func TestTryLoadFullsendConfig_PerOrgConfigRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"version: \"1\"\ndispatch:\n  platform: github\nallowed_remote_resources:\n  - \"https://example.com/\"\n",
	), 0o644))

	printer := ui.New(io.Discard)
	assert.Nil(t, tryLoadFullsendConfig(path, printer))

	_, err := requireFullsendConfig(path, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "per-org configuration format")
}

func TestTryLoadFullsendConfig_ExplicitEmptyAllowlist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"version: \"1\"\nallowed_remote_resources: []\n",
	), 0o644))

	printer := ui.New(io.Discard)
	cfg := tryLoadFullsendConfig(path, printer)
	require.NotNil(t, cfg)
	assert.Empty(t, cfg.AllowedResources(), "explicit empty [] must preserve deny-all")
}

func TestTryLoadFullsendConfig_OmittedAllowlist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"version: \"1\"\n",
	), 0o644))

	printer := ui.New(io.Discard)
	cfg := tryLoadFullsendConfig(path, printer)
	require.NotNil(t, cfg)
	assert.Equal(t, config.DefaultAllowedRemoteResources(), cfg.AllowedResources(),
		"omitted field must get defaults")
}

func TestTryLoadLayeredFullsendConfig_BaseOnly(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(
		"version: \"1\"\nmint_url: https://mint-from-base.example.com\n",
	), 0o644))

	printer := ui.New(io.Discard)
	cfg := tryLoadLayeredFullsendConfig(dir, printer)
	require.NotNil(t, cfg, "config.base.yaml alone (no config.yaml) must be honored")
	prc, ok := cfg.(config.PerRepoConfigReader)
	require.True(t, ok)
	assert.Equal(t, "https://mint-from-base.example.com", prc.ConfigMintURLFromFile())
}

func TestTryLoadLayeredFullsendConfig_NeitherFileExists(t *testing.T) {
	dir := t.TempDir()
	printer := ui.New(io.Discard)
	assert.Nil(t, tryLoadLayeredFullsendConfig(dir, printer))
}

func TestTryLoadLayeredFullsendConfig_OverlayWinsOverBase(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(
		"version: \"1\"\nmint_url: https://mint-from-base.example.com\n",
	), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(
		"version: \"1\"\nmint_url: https://mint-from-overlay.example.com\n",
	), 0o644))

	printer := ui.New(io.Discard)
	cfg := tryLoadLayeredFullsendConfig(dir, printer)
	require.NotNil(t, cfg)
	prc, ok := cfg.(config.PerRepoConfigReader)
	require.True(t, ok)
	assert.Equal(t, "https://mint-from-overlay.example.com", prc.ConfigMintURLFromFile())
}

func TestTryLoadLayeredFullsendConfig_MalformedBase(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte("[[[not yaml"), 0o644))

	printer := ui.New(io.Discard)
	assert.Nil(t, tryLoadLayeredFullsendConfig(dir, printer))
}

func TestRequireFullsendConfig_OrgGetsDefaultAllowlist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"version: \"1\"\norg: example\n",
	), 0o644))

	printer := ui.New(io.Discard)
	cfg, err := requireFullsendConfig(path, printer)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, config.DefaultAllowedRemoteResources(), cfg.AllowedResources())
}

func TestRequireFullsendConfig_ExplicitEmptyAllowlist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"version: \"1\"\nallowed_remote_resources: []\n",
	), 0o644))

	printer := ui.New(io.Discard)
	cfg, err := requireFullsendConfig(path, printer)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Empty(t, cfg.AllowedResources(), "explicit empty [] must preserve deny-all")
}

func TestRequireFullsendConfig_PerRepoMalformed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("roles:\n  triage: true\n"), 0o644))

	printer := ui.New(io.Discard)
	cfg, err := requireFullsendConfig(path, printer)
	assert.Nil(t, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing per-repo config")
}

func TestRunAgent_MalformedOrgConfig(t *testing.T) {
	// A malformed config.yaml fails the run with the config load error
	// before any agent source resolution.
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: test\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("{{invalid yaml"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loading fullsend config")
}

func TestRunAgent_MalformedOrgConfigWithURLRefs(t *testing.T) {
	useFakeOpenshell(t)
	// A malformed config.yaml fails the run with the config load error
	// before agent resolution and before URL refs are checked.
	agentHash := fetch.ComputeSHA256([]byte("agent content"))
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte(fmt.Sprintf("agent: \"https://example.com/agents/code.md#sha256=%s\"\nrole: test\n", agentHash)),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("{{invalid yaml"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loading fullsend config")
}

func TestRunAgent_URLRefsNoOrgConfig(t *testing.T) {
	useFakeOpenshell(t)
	// No config.yaml means no agents can be resolved from config.
	// Without disk fallback, agent resolution fails before URL refs are checked.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	agentHash := fetch.ComputeSHA256([]byte("agent content"))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte(fmt.Sprintf("agent: \"https://example.com/agents/code.md#sha256=%s\"\nrole: test\n", agentHash)),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config and agents-repo fallback unavailable")
}

func TestRunAgent_WithURLBase(t *testing.T) {
	// Harness with a URL base — exercises the baseDeps logging loop.
	useFakeOpenshell(t)
	baseContent := []byte("agent: agents/shared.md\nrole: test\npolicy: policies/base.yaml\n")
	baseHash := fetch.ComputeSHA256(baseContent)
	policyContent := []byte("version: 1\n")

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/base.yaml":          baseContent,
		"/agents/shared.md":   []byte("# shared agent"),
		"/policies/base.yaml": policyContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "shared.md"),
		[]byte("You are a shared agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte(fmt.Sprintf("base: \"%s/base.yaml#sha256=%s\"\nrole: test\n", srv.URL, baseHash)),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte(fmt.Sprintf("agents:\n  - harness/code.yaml\nallowed_remote_resources:\n  - \"%s/\"\n", srv.URL)),
		0o644,
	))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
}

func TestRunAgent_ProviderProfileOrchestration(t *testing.T) {
	// Exercises the provider/profile orchestration block in runAgent
	// (steps 2a-2c): CheckGateway, checkProviderProfileIntegrity,
	// EnableProvidersV2, ImportProfileVerified, EnsureProvider, CreateWithRetry.
	// Uses the providers-stub that passes all openshell commands.
	useFakeOpenshellProviders(t)

	profileContent := []byte("id: anthropic\nname: Anthropic\n")
	profileHash := fetch.ComputeSHA256(profileContent)

	providerContent := []byte("name: my-claude\ntype: anthropic\ncredentials:\n  API_KEY: ${MY_API_KEY}\n")
	providerHash := fetch.ComputeSHA256(providerContent)

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/profiles/anthropic.yaml":  profileContent,
		"/providers/my-claude.yaml": providerContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte(fmt.Sprintf(`agent: agents/code.md
role: test
policy: policies/base.yaml
providers:
  - "%s/providers/my-claude.yaml#sha256=%s"
openshell:
  profiles:
    - "%s/profiles/anthropic.yaml#sha256=%s"
`, srv.URL, providerHash, srv.URL, profileHash)),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte(fmt.Sprintf("agents:\n  - harness/code.yaml\nallowed_remote_resources:\n  - \"%s/\"\n", srv.URL)),
		0o644,
	))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	// The test will fail after the orchestration block (e.g. during
	// bootstrapCommon or pre-script setup), but it must NOT fail at
	// the gateway check or provider/profile steps.
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "gateway check failed")
	assert.NotContains(t, err.Error(), "enabling providers v2")
	assert.NotContains(t, err.Error(), "importing profile")
	assert.NotContains(t, err.Error(), "ensuring provider")
	assert.NotContains(t, err.Error(), "creating sandbox")
}

// TestRunAgent_BareBuiltinProviderResolvesEmbeddedDefinitionAndProfile
// exercises the #7268 path end to end: a harness declares the bare name
// "vertex-ai" with no local providers/vertex-ai.yaml and no
// openshell.profiles entry at all. appendEmbeddedProviderDefs must fill in
// the scaffold's embedded provider definition, and the orchestration loop in
// runAgent must import the embedded fullsend-vertex-ai profile
// (ensureEmbeddedProfile) and create the provider — the same way it always
// has for the bare "openai" name, now generalised to every builtin. Uses
// recordingProvidersStub (like TestRunAgent_UnlistedProfileDirectoryFileIsNotImported)
// so the run gets past sandbox creation — the stub fails the first
// in-sandbox exec on purpose, stopping the run right after.
func TestRunAgent_BareBuiltinProviderResolvesEmbeddedDefinitionAndProfile(t *testing.T) {
	logPath := recordingProvidersStub(t)

	dir := t.TempDir()
	writePolicyFixture(t, dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	// No providers/vertex-ai.yaml on disk and no openshell.profiles entry:
	// both the provider definition and its profile must come from the
	// binary's embedded scaffold.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\nproviders:\n  - vertex-ai\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	var buf bytes.Buffer
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, fakeSandboxBinary(t), nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	// The stub cannot bootstrap an agent past sandbox creation, but the run
	// must get past the provider/profile orchestration steps without error.
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "gateway check failed")
	assert.NotContains(t, err.Error(), "enabling providers v2")
	assert.NotContains(t, err.Error(), "importing provider profile")
	assert.NotContains(t, err.Error(), "ensuring provider")
	assert.Contains(t, buf.String(), `using the definition shipped with fullsend`, "appendEmbeddedProviderDefs should report the embedded fallback")

	data, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	log := string(data)
	assert.Regexp(t, `provider profile import --file \S*fullsend-vertex-ai-\S*\.yaml`, log, "the embedded fullsend-vertex-ai profile must be imported (ensureEmbeddedProfile)")
	assert.Contains(t, log, "provider create --name vertex-ai --type fullsend-vertex-ai", "the embedded vertex-ai provider definition must be used to create the provider")
}

// runAgentWithProviderFiles writes a minimal workspace whose harness
// declares providers and lists openshell.profiles, plus the given files
// (relative path -> content), runs it against recordingProvidersStub, and
// returns the stub's argument log and the printer output.
func runAgentWithProviderFiles(t *testing.T, harnessYAML string, files map[string]string) (dir, log, out string) {
	t.Helper()
	logPath := recordingProvidersStub(t)
	dir = t.TempDir()
	files["agents/code.md"] = "You are a coding agent."
	files["harness/code.yaml"] = harnessYAML + "policy: policies/base.yaml\n"
	files["config.yaml"] = "agents:\n  - harness/code.yaml\n"
	files["policies/base.yaml"] = "version: 1\n"
	for rel, content := range files {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	var buf bytes.Buffer
	err := runAgent(context.Background(), "code", dir, "", t.TempDir(), fakeSandboxBinary(t), nil, false, "", "", "", rFlags, statusOpts{}, ui.New(&buf), false, runOverrideFlags{}, fixJiraDependencies{})
	// The stub fails the first in-sandbox exec, after provider setup.
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "importing")
	assert.NotContains(t, err.Error(), "ensuring provider")
	data, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	return dir, string(data), buf.String()
}

// TestRunAgent_ReservedProfileCopyWarnsAndStaysLive: during the warning
// release, a harness that still lists its own copy of a reserved profile
// keeps it. The copy is imported, the run warns with the migration, and the
// embedded copy is not imported over it under the same id (#7268).
func TestRunAgent_ReservedProfileCopyWarnsAndStaysLive(t *testing.T) {
	dir, log, out := runAgentWithProviderFiles(t,
		"agent: agents/code.md\nrole: test\nproviders:\n  - github-ro\nopenshell:\n  profiles:\n    - profiles/fullsend-github-ro.yaml\n",
		map[string]string{"profiles/fullsend-github-ro.yaml": "id: fullsend-github-ro\ndisplay_name: Repo copy\n"})

	assert.Contains(t, out, `provider profile "fullsend-github-ro" will be rejected in a future release`)
	assert.Contains(t, out, `declare the bare provider name "github-ro"`)
	imports := regexp.MustCompile(`provider profile import --file (\S+)`).FindAllStringSubmatch(log, -1)
	require.Len(t, imports, 1, "only the repo copy is imported; the embedded copy must not replace it: %q", log)
	assert.Equal(t, filepath.Join(dir, "profiles", "fullsend-github-ro.yaml"), imports[0][1])
	assert.Contains(t, log, "provider create --name github-ro --type fullsend-github-ro")
}

// TestRunAgent_ReservedProfileCopyWithoutProviderWarns: a listed copy of a
// reserved profile that no provider in the run uses is still imported and
// still warned about (#7268).
func TestRunAgent_ReservedProfileCopyWithoutProviderWarns(t *testing.T) {
	dir, log, out := runAgentWithProviderFiles(t,
		"agent: agents/code.md\nrole: test\nproviders:\n  - vertex-ai\nopenshell:\n  profiles:\n    - profiles/fullsend-gitleaks.yaml\n",
		map[string]string{"profiles/fullsend-gitleaks.yaml": "id: fullsend-gitleaks\ndisplay_name: Repo copy\n"})

	assert.Contains(t, out, `provider profile "fullsend-gitleaks" will be rejected in a future release`)
	assert.Contains(t, log, "provider profile import --file "+filepath.Join(dir, "profiles", "fullsend-gitleaks.yaml"))
	assert.Regexp(t, `provider profile import --file \S*fullsend-vertex-ai-\S*\.yaml`, log, "the unlisted reserved profile still comes from the embed")
}

// TestRunAgent_CustomNamedProviderOverrideWins: a provider and profile under
// the operator's own name are used as written, with no reservation warning
// and no embedded profile import (#7268).
func TestRunAgent_CustomNamedProviderOverrideWins(t *testing.T) {
	dir, log, out := runAgentWithProviderFiles(t,
		"agent: agents/code.md\nrole: test\nproviders:\n  - myorg-github-ro\nopenshell:\n  profiles:\n    - profiles/myorg-github-ro.yaml\n",
		map[string]string{
			"providers/myorg-github-ro.yaml": "name: myorg-github-ro\ntype: myorg-github-ro\n",
			"profiles/myorg-github-ro.yaml":  "id: myorg-github-ro\ndisplay_name: My org GitHub RO\n",
		})

	assert.NotContains(t, out, "reserved")
	assert.NotContains(t, out, "future release")
	imports := regexp.MustCompile(`provider profile import --file (\S+)`).FindAllStringSubmatch(log, -1)
	require.Len(t, imports, 1, "%q", log)
	assert.Equal(t, filepath.Join(dir, "profiles", "myorg-github-ro.yaml"), imports[0][1])
	assert.Contains(t, log, "provider create --name myorg-github-ro --type myorg-github-ro")
}

// TestRunAgent_PrintsResolvedProviderProfiles: the run names the profile
// each provider uses, embedded or listed by the harness, and warns before
// the sandbox is created when a durable credential host file sits next to a
// write-capable provider (#9510).
func TestRunAgent_PrintsResolvedProviderProfiles(t *testing.T) {
	t.Setenv("GH_TOKEN", "dummy")
	sa := writeHostFileFixture(t, "service_account")
	_, _, out := runAgentWithProviderFiles(t,
		"agent: agents/code.md\nrole: test\nproviders:\n  - github\n  - github-ro\n"+
			"host_files:\n  - src: "+sa+"\n    dest: /tmp/sa.json\n    allow_durable: true\n"+
			"openshell:\n  profiles:\n    - profiles/fullsend-github-ro.yaml\n",
		map[string]string{"profiles/fullsend-github-ro.yaml": "id: fullsend-github-ro\nendpoints:\n  - host: api.github.com\n    protocol: rest\n    access: read-only\nbinaries: [\"**/gh\"]\n"})

	assert.Contains(t, out, "provider github: profile fullsend-github (embedded) -> api.github.com rest read-write, github.com rest read-write; binaries gh, git, node, pre-commit")
	assert.Contains(t, out, "provider github-ro: profile fullsend-github-ro (harness) -> api.github.com rest read-only; binaries gh")
	warn := "host file dest /tmp/sa.json is a durable credential, and provider github (profile fullsend-github) permits write methods. Prefer a short-lived credential"
	assert.Contains(t, out, warn)
	assert.NotContains(t, out, "provider github-ro (profile", "a read-only provider is not named in the warning")
	assert.Less(t, strings.Index(out, warn), strings.Index(out, "Creating sandbox"), "the warning comes before the sandbox is created")
}

// TestRunAgent_UnlistedProfileDirectoryFileIsNotImported guards the #7095
// fix: an unlisted file under the fullsend dir's profiles/ directory must
// never be scanned or imported, even when it shares an id with a profile
// the harness does resolve via openshell.profiles. Before #7095, the
// now-removed sandbox.ImportProfiles(profilesDir) call imported every file
// in profiles/ regardless of harness listing, so a stale unlisted copy
// could become the live gateway profile for a shared id. This test uses
// recordingProvidersStub to record every openshell invocation and asserts
// the unlisted file's path is never referenced.
func TestRunAgent_UnlistedProfileDirectoryFileIsNotImported(t *testing.T) {
	logPath := recordingProvidersStub(t)

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "profiles"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	// listed.yaml is the only profile the harness references; unlisted.yaml
	// shares its id but sits in profiles/ without being named anywhere on
	// the harness, so it must be inert.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "profiles", "listed.yaml"),
		[]byte("id: shared-profile\ndisplay_name: Listed\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "profiles", "unlisted.yaml"),
		[]byte("id: shared-profile\ndisplay_name: Unlisted-Poison\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\nopenshell:\n  profiles:\n    - profiles/listed.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("version: \"1\"\nagents:\n  - harness/code.yaml\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, fakeSandboxBinary(t), nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	// The stub cannot bootstrap an agent past sandbox creation, but the run
	// must get past the profile-import step without error.
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "importing profile")

	data, readErr := os.ReadFile(logPath)
	require.NoError(t, readErr)
	log := string(data)
	listedPath := filepath.Join(dir, "profiles", "listed.yaml")
	unlistedPath := filepath.Join(dir, "profiles", "unlisted.yaml")
	assert.Contains(t, log, "provider profile import --file "+listedPath, "the harness-listed profile must be imported")
	assert.NotContains(t, log, unlistedPath, "the unlisted directory file must never be referenced")
	assert.NotContains(t, log, "unlisted.yaml", "the unlisted directory file must never be referenced")
	assert.NotContains(t, log, "provider profile import --from", "the removed directory-wide import must never be invoked")
}

func TestRunAgent_URLBaseNoAllowlist(t *testing.T) {
	useFakeOpenshell(t)
	// Harness with a URL base but config.yaml has no allowed_remote_resources
	// — exercises the pre-check that loads config strictly when a URL base is detected.
	baseContent := []byte("agent: agents/shared.md\n")
	baseHash := fetch.ComputeSHA256(baseContent)

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte(fmt.Sprintf("base: \"https://example.com/base.yaml#sha256=%s\"\n", baseHash)),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in allowed_remote_resources")
}

func TestRunAgent_URLBaseMalformedOrgConfig(t *testing.T) {
	useFakeOpenshell(t)
	// Malformed config.yaml fails the run with the config load error
	// before agent resolution and before URL base is checked.
	baseContent := []byte("agent: agents/shared.md\n")
	baseHash := fetch.ComputeSHA256(baseContent)

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte(fmt.Sprintf("base: \"https://example.com/base.yaml#sha256=%s\"\n", baseHash)),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("{{invalid yaml"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "loading fullsend config")
}

// The pre-agent scan reads .env as data, as the launch does (#8574): no .env
// or .env.d line runs as shell in the probe.
func TestBuildScanContextCommand_ReadsEnvAsData(t *testing.T) {
	traceID := "aabbccdd-1122-4334-8556-aabbccddeeff"
	cmd := buildScanContextCommand("/sandbox/workspace/repo", traceID)
	assert.True(t, strings.HasPrefix(cmd, agentruntime.EnvDataLoad("/sandbox/workspace/.env", true)+" && "), cmd)
	assert.NotContains(t, cmd, ". /sandbox/workspace/.env")
	assert.Contains(t, cmd, "FULLSEND_TRACE_ID='"+traceID+"'")
	assert.Contains(t, cmd, "-exec /sandbox/workspace/bin/fullsend scan context")
	assert.Contains(t, cmd, `PATH="$FULLSEND_TRUSTED_PATH" find `, "find runs on the trusted PATH")
}

func TestBuildScanContextCommand_AcceptsAdoptedTraceID(t *testing.T) {
	// A trace id adopted from an inbound W3C traceparent (issue #2779) is
	// dashed hex but not UUID v4; it must survive validation, not be replaced
	// with the "invalid-trace-id" sentinel.
	traceID := "4f3a9c1b-2d8e-0a7c-1f0b-1e2d3c4a5b6d"
	cmd := buildScanContextCommand("/sandbox/workspace/repo", traceID)
	assert.Contains(t, cmd, "FULLSEND_TRACE_ID='"+traceID+"'")
	assert.NotContains(t, cmd, "invalid-trace-id")
}

func TestCopyFile(t *testing.T) {
	t.Run("copies content and preserves permissions", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "source")
		dst := filepath.Join(t.TempDir(), "dest")

		content := []byte("hello world")
		require.NoError(t, os.WriteFile(src, content, 0o755))

		require.NoError(t, copyFile(src, dst))

		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		assert.Equal(t, content, got)

		info, err := os.Stat(dst)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	})

	t.Run("fails on missing source", func(t *testing.T) {
		dst := filepath.Join(t.TempDir(), "dest")
		err := copyFile("/no/such/file", dst)
		assert.Error(t, err)
	})
}

func TestCollectOpenshellLogs_EmptyRunDir(t *testing.T) {
	// Should be a no-op when runDir is empty — no panic, no error.
	printer := ui.New(io.Discard)
	collectOpenshellLogs("test-sandbox", "", printer)
}

func TestCollectOpenshellLogs_CreatesLogsDir(t *testing.T) {
	// collectOpenshellLogs should create the logs/ directory and attempt
	// log collection. openshell is not available in test, so we expect
	// warnings but no panic.
	tmpDir := t.TempDir()
	runDir := filepath.Join(tmpDir, "run")
	require.NoError(t, os.MkdirAll(runDir, 0o755))

	printer := ui.New(io.Discard)
	collectOpenshellLogs("nonexistent-sandbox", runDir, printer)

	// The logs directory should be created even if collection fails.
	logsDir := filepath.Join(runDir, "logs")
	_, err := os.Stat(logsDir)
	assert.NoError(t, err, "logs directory should exist")
}

func TestRunCommand_HasEnvFileFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("env-file")
	require.NotNil(t, flag)
	assert.Equal(t, "[]", flag.DefValue)

	// Repeatable: set twice and verify both values are captured.
	require.NoError(t, cmd.Flags().Set("env-file", "/tmp/a.env"))
	require.NoError(t, cmd.Flags().Set("env-file", "/tmp/b.env"))

	val, err := cmd.Flags().GetStringArray("env-file")
	require.NoError(t, err)
	assert.Equal(t, []string{"/tmp/a.env", "/tmp/b.env"}, val)
}

func TestRunAgent_ConfigAgentLocalPath(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "custom.md"),
		[]byte("You are a custom agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "custom.yaml"),
		[]byte("agent: agents/custom.md\nrole: test\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/custom.yaml\nallowed_remote_resources:\n  - \"https://example.com/\"\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "custom", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
}

func TestRunAgent_ConfigAgentURL(t *testing.T) {
	useFakeOpenshell(t)
	harnessContent := []byte("agent: agents/remote.md\nrole: test\npolicy: policies/base.yaml\n")
	harnessHash := fetch.ComputeSHA256(harnessContent)
	policyContent := []byte("version: 1\n")

	srv, policy := newLockTestServer(t, map[string][]byte{
		"/harness/triage.yaml": harnessContent,
		"/agents/remote.md":    []byte("You are a remote agent."),
		"/policies/base.yaml":  policyContent,
	})

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "remote.md"),
		[]byte("You are a remote agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte(fmt.Sprintf("agents:\n  - \"%s/harness/triage.yaml#sha256=%s\"\nallowed_remote_resources:\n  - \"%s/\"\n", srv.URL, harnessHash, srv.URL)),
		0o644,
	))

	fetch.DefaultPolicy = policy
	defer func() { fetch.DefaultPolicy = fetch.FetchPolicy{} }()

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "triage", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
}

func TestRunAgent_ConfigAgentOverridesScaffold(t *testing.T) {
	useFakeOpenshell(t)
	// When config has an agent with the same name as a scaffold agent,
	// the config source is used instead of the scaffold wrapper.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a custom code agent."),
		0o644,
	))
	writePolicyFixture(t, dir)
	// Config-driven local path agent named "code" — should take precedence
	// over any scaffold "code" harness wrapper.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\nallowed_remote_resources:\n  - \"https://example.com/\"\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
}

func TestRunAgent_AgentNotInConfig(t *testing.T) {
	useFakeOpenshell(t)
	// When config has agents but the requested agent is not among them
	// and agents-repo fallback is unavailable, resolution fails.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	// Config has agents but "code" is not among them.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/other.yaml\nallowed_remote_resources:\n  - \"https://example.com/\"\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in config and agents-repo fallback unavailable")
}

func TestRunAgent_UnknownAgentName(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	// Config has agents but "nonexistent" is not among them.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/other.yaml\nallowed_remote_resources:\n  - \"https://example.com/\"\n"),
		0o644,
	))

	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(io.Discard)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "nonexistent", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in config and agents-repo fallback unavailable")
}

func TestResolveAgentSource_NoConfig(t *testing.T) {
	dir := t.TempDir()

	printer := ui.New(io.Discard)
	_, _, err := resolveAgentSource(context.Background(), dir, "code", nil, nil, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config and agents-repo fallback unavailable")
}

// canonTempDir returns t.TempDir() with symlinks resolved, so equality
// assertions against containedLocalPath's symlink-resolved output hold on
// hosts where the temp dir sits behind a symlink (e.g. macOS, where /var
// is a symlink to /private/var).
func canonTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func TestResolveAgentSource_ConfigLocalPath(t *testing.T) {
	dir := canonTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "custom.yaml"),
		[]byte("agent: agents/custom.md\nrole: test\n"),
		0o644,
	))

	cfg := config.NewPerRepoConfig(nil, "")
	cfg.SetAgents([]config.AgentEntry{
		{Source: "harness/custom.yaml"},
	})
	cfg.SetAllowedRemoteResources([]string{"https://example.com/"})

	printer := ui.New(io.Discard)
	path, deps, err := resolveAgentSource(context.Background(), dir, "custom", nil, cfg, harness.ComposeOpts{}, printer)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "harness", "custom.yaml"), path)
	assert.Empty(t, deps)
}

func TestResolveAgentSource_ConfigLocalPathNotFound(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))

	cfg := config.NewPerRepoConfig(nil, "")
	cfg.SetAgents([]config.AgentEntry{
		{Source: "harness/missing.yaml"},
	})
	cfg.SetAllowedRemoteResources([]string{"https://example.com/"})

	printer := ui.New(io.Discard)
	_, _, err := resolveAgentSource(context.Background(), dir, "missing", nil, cfg, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `config agent "missing"`)
}

func TestResolveAgentSource_ConfigLocalPathAbsoluteRejected(t *testing.T) {
	dir := t.TempDir()

	cfg := config.NewPerRepoConfig(nil, "")
	cfg.SetAgents([]config.AgentEntry{
		{Source: "/etc/evil.yaml"},
	})
	cfg.SetAllowedRemoteResources([]string{"https://example.com/"})

	printer := ui.New(io.Discard)
	_, _, err := resolveAgentSource(context.Background(), dir, "evil", nil, cfg, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "absolute paths")
}

func TestResolveAgentSource_ConfigLocalPathTraversalRejected(t *testing.T) {
	dir := t.TempDir()

	cfg := config.NewPerRepoConfig(nil, "")
	cfg.SetAgents([]config.AgentEntry{
		{Source: "harness/../../etc/passwd"},
	})
	cfg.SetAllowedRemoteResources([]string{"https://example.com/"})

	printer := ui.New(io.Discard)
	_, _, err := resolveAgentSource(context.Background(), dir, "passwd", nil, cfg, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "path traversal")
}

func TestResolveAgentSource_AgentsRepoFallback_UnknownAgent(t *testing.T) {
	dir := t.TempDir()

	fakeClient := forge.NewFakeClient()
	printer := ui.New(io.Discard)
	_, _, err := resolveAgentSource(context.Background(), dir, "nonexistent", fakeClient, nil, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config and agents-repo fallback unavailable")
}

func TestResolveAgentSource_AgentsRepoFallback_Offline(t *testing.T) {
	dir := t.TempDir()

	fakeClient := forge.NewFakeClient()
	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{
		FetchPolicy: fetch.FetchPolicy{Offline: true},
	}
	_, _, err := resolveAgentSource(context.Background(), dir, "triage", fakeClient, nil, opts, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config and agents-repo fallback unavailable")
}

func TestResolveAgentSource_AgentsRepoFallback_NoClient(t *testing.T) {
	dir := t.TempDir()

	printer := ui.New(io.Discard)
	_, _, err := resolveAgentSource(context.Background(), dir, "triage", nil, nil, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no config and agents-repo fallback unavailable")
}

func TestResolveAgentSource_DisabledAgentBlocksFallback(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	// Place a triage harness on disk to prove fallback is NOT used.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "triage.yaml"),
		[]byte("agent: agents/triage.md\nrole: test\n"),
		0o644,
	))

	f := false
	cfg := config.NewPerRepoConfig(nil, "")
	cfg.SetAgents([]config.AgentEntry{
		{Name: "triage", Enabled: &f},
	})

	printer := ui.New(io.Discard)
	_, _, err := resolveAgentSource(context.Background(), dir, "triage", nil, cfg, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "explicitly disabled")
}

func TestResolveAgentSource_DisabledFirstPartyAgentBlocksFallback(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	// Place a retro harness on disk so it would resolve if fallback were allowed.
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "retro.yaml"),
		[]byte("agent: agents/retro.md\nrole: test\n"),
		0o644,
	))

	f := false
	cfg := config.NewPerRepoConfig(nil, "")
	cfg.SetAgents([]config.AgentEntry{
		{Name: "retro", Enabled: &f},
	})

	fakeClient := forge.NewFakeClient()
	printer := ui.New(io.Discard)
	_, _, err := resolveAgentSource(context.Background(), dir, "retro", fakeClient, cfg, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "explicitly disabled")
}

func TestResolveAgentSource_SuppressionOnlyEntryBlocksFallback(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "retro.yaml"),
		[]byte("agent: agents/retro.md\nrole: test\n"),
		0o644,
	))

	// Suppression-only entry: enabled=false, no source.
	f := false
	cfg := config.NewPerRepoConfig(nil, "")
	cfg.SetAgents([]config.AgentEntry{
		{Name: "retro", Enabled: &f},
	})

	printer := ui.New(io.Discard)
	_, _, err := resolveAgentSource(context.Background(), dir, "retro", nil, cfg, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "explicitly disabled")
}

func TestResolveAgentSource_EnabledAgentStillResolves(t *testing.T) {
	dir := canonTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "custom.yaml"),
		[]byte("agent: agents/custom.md\nrole: test\n"),
		0o644,
	))

	tr := true
	cfg := config.NewPerRepoConfig(nil, "")
	cfg.SetAgents([]config.AgentEntry{
		{Name: "custom", Source: "harness/custom.yaml", Enabled: &tr},
	})

	printer := ui.New(io.Discard)
	path, _, err := resolveAgentSource(context.Background(), dir, "custom", nil, cfg, harness.ComposeOpts{}, printer)
	require.NoError(t, err)
	assert.Contains(t, path, "custom.yaml")
}

func TestTryAgentsRepoFallback_UnknownAgent(t *testing.T) {
	fakeClient := forge.NewFakeClient()
	printer := ui.New(io.Discard)
	_, _, ok := tryAgentsRepoFallback(context.Background(), "custom-agent", fakeClient, harness.ComposeOpts{}, printer)
	assert.False(t, ok)
}

func TestTryAgentsRepoFallback_Offline(t *testing.T) {
	fakeClient := forge.NewFakeClient()
	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{FetchPolicy: fetch.FetchPolicy{Offline: true}}
	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, opts, printer)
	assert.False(t, ok)
}

func TestTryAgentsRepoFallback_NilClient(t *testing.T) {
	printer := ui.New(io.Discard)
	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", nil, harness.ComposeOpts{}, printer)
	assert.False(t, ok)
}

func TestTryAgentsRepoFallback_GetRefError(t *testing.T) {
	fakeClient := forge.NewFakeClient()
	fakeClient.Errors["GetRef"] = fmt.Errorf("rate limited")
	printer := ui.New(io.Discard)
	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, harness.ComposeOpts{}, printer)
	assert.False(t, ok)
}

func TestTryAgentsRepoFallback_NotAllowlisted(t *testing.T) {
	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = "abc123def456789012345678901234567890abcd"
	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{
		OrgAllowlist: []string{"https://example.com/"},
	}
	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, opts, printer)
	assert.False(t, ok)
}

func TestTryAgentsRepoFallback_ExplicitlyEmptyAllowlist(t *testing.T) {
	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = "abc123def456789012345678901234567890abcd"
	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{
		OrgAllowlist: []string{},
	}
	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, opts, printer)
	assert.False(t, ok)
}

func TestTryAgentsRepoFallback_CaseNormalization(t *testing.T) {
	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = "abc123def456789012345678901234567890abcd"
	printer := ui.New(io.Discard)

	// "Triage" should pass the known-agent check but would have caused a 404
	// before the case-normalization fix. Now it uses "triage" in the URL.
	_, _, ok := tryAgentsRepoFallback(context.Background(), "Triage", fakeClient, harness.ComposeOpts{}, printer)
	// Fallback skips because fetch fails (no HTTP server), but it shouldn't
	// panic and should get past the known-agent gate.
	assert.False(t, ok)
}

func TestTryAgentsRepoFallback_ShortSHA(t *testing.T) {
	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = "abc"
	printer := ui.New(io.Discard)

	// Short SHA fails hex validation — exercises both validation and bounds guard.
	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, harness.ComposeOpts{}, printer)
	assert.False(t, ok)
}

func TestTryAgentsRepoFallback_InvalidSHA(t *testing.T) {
	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = "ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"
	printer := ui.New(io.Discard)

	// Non-hex characters should be rejected by SHA validation.
	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, harness.ComposeOpts{}, printer)
	assert.False(t, ok)
}

func TestTryAgentsRepoFallback_AllKnownAgents(t *testing.T) {
	for _, name := range []string{"triage", "code", "fix", "review", "retro", "prioritize"} {
		t.Run(name, func(t *testing.T) {
			fakeClient := forge.NewFakeClient()
			printer := ui.New(io.Discard)
			// Should pass the known-agent gate (not return false immediately).
			// GetBranchRef will fail since no ref is set, confirming we got past the gate.
			_, _, ok := tryAgentsRepoFallback(context.Background(), name, fakeClient, harness.ComposeOpts{}, printer)
			assert.False(t, ok)
		})
	}
}

func TestTryAgentsRepoFallback_SuccessPath(t *testing.T) {
	harnessContent := []byte("agent: agents/triage.md\nrole: test\n")
	fakeSHA := "abcdef1234567890abcdef1234567890abcdef12"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectedPath := "/" + fakeSHA + "/harness/triage.yaml"
		if r.URL.Path == expectedPath {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(harnessContent)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)

	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})

	orig := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = srv.URL + "/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = orig })

	workDir := t.TempDir()

	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = fakeSHA

	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{
		WorkspaceRoot: workDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{srv.URL + "/"},
	}

	path, deps, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, opts, printer)
	require.True(t, ok, "expected fallback to succeed")
	assert.NotEmpty(t, path)
	assert.Len(t, deps, 1)
	assert.Contains(t, deps[0].URL, fakeSHA)
	assert.Equal(t, "file", deps[0].Type)
	assert.NotEmpty(t, deps[0].SHA256)
}

func TestTryAgentsRepoFallback_SuccessPath_ReleaseBuild(t *testing.T) {
	origVersion := version
	origSHA := commitSHA
	version = "0.85.0"
	commitSHA = "abc123def456"
	t.Cleanup(func() { version = origVersion; commitSHA = origSHA })

	harnessContent := []byte("agent: agents/triage.md\nrole: test\n")
	fakeSHA := "abcdef1234567890abcdef1234567890abcdef12"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectedPath := "/" + fakeSHA + "/harness/triage.yaml"
		if r.URL.Path == expectedPath {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(harnessContent)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)

	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})

	orig := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = srv.URL + "/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = orig })

	workDir := t.TempDir()

	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/tags/v0.85.0"] = fakeSHA

	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{
		WorkspaceRoot: workDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{srv.URL + "/"},
	}

	path, deps, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, opts, printer)
	require.True(t, ok, "expected release-build fallback to succeed")
	assert.NotEmpty(t, path)
	assert.Len(t, deps, 1)
	assert.Contains(t, deps[0].URL, fakeSHA)
}

func TestTryAgentsRepoMeasurementManifest_Success(t *testing.T) {
	manifest := []byte("agent: triage\nmeasurements:\n  - id: em-001\n    scorer: trace_fitness\n    version: 1\n")
	fakeSHA := "abcdef1234567890abcdef1234567890abcdef12"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectedPath := "/" + fakeSHA + "/eval/measurements/triage.yaml"
		if r.URL.Path == expectedPath {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(manifest)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)

	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})

	orig := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = srv.URL + "/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = orig })

	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = fakeSHA

	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{
		WorkspaceRoot: t.TempDir(),
		FetchPolicy:   policy,
		OrgAllowlist:  []string{srv.URL + "/"},
	}

	path, ok := tryAgentsRepoMeasurementManifest(context.Background(), "triage", fakeClient, opts, printer)
	require.True(t, ok)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, manifest, got)
	assert.Contains(t, path, "content")
}

func TestTryAgentsRepoMeasurementManifest_HTTP404(t *testing.T) {
	fakeSHA := "abcdef1234567890abcdef1234567890abcdef12"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)
	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})

	orig := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = srv.URL + "/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = orig })

	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = fakeSHA

	var buf bytes.Buffer
	printer := ui.New(&buf)
	opts := harness.ComposeOpts{
		WorkspaceRoot: t.TempDir(),
		FetchPolicy:   policy,
		OrgAllowlist:  []string{srv.URL + "/"},
	}

	_, ok := tryAgentsRepoMeasurementManifest(context.Background(), "triage", fakeClient, opts, printer)
	assert.False(t, ok)
	assert.Contains(t, buf.String(), "HTTP 404")
	assert.NotContains(t, buf.String(), "Failed to fetch")
}

func TestTryAgentsRepoMeasurementManifest_NetworkFailure(t *testing.T) {
	fakeSHA := "abcdef1234567890abcdef1234567890abcdef12"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)
	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})
	// The 502 is retried; keep the backoff between attempts negligible.
	policy.RetryBackoff = time.Millisecond

	orig := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = srv.URL + "/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = orig })

	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = fakeSHA

	var buf bytes.Buffer
	printer := ui.New(&buf)
	opts := harness.ComposeOpts{
		WorkspaceRoot: t.TempDir(),
		FetchPolicy:   policy,
		OrgAllowlist:  []string{srv.URL + "/"},
	}

	_, ok := tryAgentsRepoMeasurementManifest(context.Background(), "triage", fakeClient, opts, printer)
	assert.False(t, ok)
	assert.Contains(t, buf.String(), "Failed to fetch")
	assert.NotContains(t, buf.String(), "HTTP 404")
}

func TestTryAgentsRepoMeasurementManifest_UnknownAgent(t *testing.T) {
	fakeClient := forge.NewFakeClient()
	printer := ui.New(io.Discard)
	_, ok := tryAgentsRepoMeasurementManifest(context.Background(), "custom-agent", fakeClient, harness.ComposeOpts{}, printer)
	assert.False(t, ok)
}

func TestIsFetchHTTPStatus(t *testing.T) {
	assert.True(t, isFetchHTTPStatus(fetch.HTTPStatusError{Status: 404}, 404))
	assert.True(t, isFetchHTTPStatus(fmt.Errorf("wrap: %w", fetch.HTTPStatusError{Status: 404}), 404))
	assert.False(t, isFetchHTTPStatus(fetch.HTTPStatusError{Status: 500}, 404))
	assert.False(t, isFetchHTTPStatus(fmt.Errorf("fetch: request failed: connection refused"), 404))
	assert.False(t, isFetchHTTPStatus(nil, 404))
}

func TestTryAgentsRepoFallback_AuditLog(t *testing.T) {
	harnessContent := []byte("agent: agents/triage.md\nrole: test\n")
	fakeSHA := "abcdef1234567890abcdef1234567890abcdef12"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectedPath := "/" + fakeSHA + "/harness/triage.yaml"
		if r.URL.Path == expectedPath {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(harnessContent)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)

	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})

	orig := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = srv.URL + "/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = orig })

	workDir := t.TempDir()
	auditLog := filepath.Join(workDir, "audit.jsonl")

	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = fakeSHA

	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{
		WorkspaceRoot: workDir,
		FetchPolicy:   policy,
		OrgAllowlist:  []string{srv.URL + "/"},
		AuditLogPath:  auditLog,
		TraceID:       "test-trace-123",
	}

	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, opts, printer)
	require.True(t, ok, "expected fallback to succeed")

	auditContent, err := os.ReadFile(auditLog)
	require.NoError(t, err)
	assert.Contains(t, string(auditContent), fakeSHA)
	assert.Contains(t, string(auditContent), "test-trace-123")
	assert.Contains(t, string(auditContent), `"fetch_type":"static"`)
}

func TestTryAgentsRepoFallback_CachePutFailure(t *testing.T) {
	harnessContent := []byte("agent: agents/triage.md\nrole: test\n")
	fakeSHA := "abcdef1234567890abcdef1234567890abcdef12"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectedPath := "/" + fakeSHA + "/harness/triage.yaml"
		if r.URL.Path == expectedPath {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(harnessContent)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)

	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})

	orig := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = srv.URL + "/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = orig })

	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = fakeSHA

	// A workspace under a regular file cannot be created by any user, root
	// included, so the cache write fails without touching a host path.
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o644))

	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{
		WorkspaceRoot: filepath.Join(blocker, "workspace"),
		FetchPolicy:   policy,
		OrgAllowlist:  []string{srv.URL + "/"},
	}

	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, opts, printer)
	assert.False(t, ok, "expected fallback to fail when cache write fails")
}

func TestTryAgentsRepoFallback_FetchURLError(t *testing.T) {
	fakeSHA := "abcdef1234567890abcdef1234567890abcdef12"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)

	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})

	orig := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = srv.URL + "/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = orig })

	fakeClient := forge.NewFakeClient()
	fakeClient.Refs["fullsend-ai/agents/heads/main"] = fakeSHA

	printer := ui.New(io.Discard)
	opts := harness.ComposeOpts{
		WorkspaceRoot: t.TempDir(),
		FetchPolicy:   policy,
		OrgAllowlist:  []string{srv.URL + "/"},
	}

	_, _, ok := tryAgentsRepoFallback(context.Background(), "triage", fakeClient, opts, printer)
	assert.False(t, ok)
}

func TestResolveAgentsRef_DevBuild(t *testing.T) {
	origVersion := version
	origSHA := commitSHA
	version = "dev"
	commitSHA = "dev"
	t.Cleanup(func() { version = origVersion; commit…73663 tokens truncated…t env vars never showed up.
	t.Setenv("FULLSEND_MINT_URL", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("REPO_FULL_NAME", "org/my-repo")
	t.Setenv("GH_TOKEN", "fake-gh-token")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent token minting failed", "a missing id-token: write permission inside Actions must fail loudly, not fall back to the ambient GH_TOKEN")
}

func TestRunAgent_MintURLFlagFailsClosedWithoutOIDC(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")
	t.Setenv("REPO_FULL_NAME", "org/my-repo")
	t.Setenv("GH_TOKEN", "fake-gh-token")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	sOpts := statusOpts{mintURL: "https://mint-from-flag.example.com"}
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, sOpts, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent token minting failed", "an explicit --mint-url must stay fail-closed even without OIDC")
}

func TestRunAgent_MintsRuntimePrivilegeLevel(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\npolicy: policies/base.yaml\nprivilege_levels:\n  runtime: read\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	origMint := statusMintToken
	defer func() { statusMintToken = origMint }()

	var gotLevel string
	statusMintToken = func(_ context.Context, req mintclient.MintRequest) (*mintclient.MintResult, error) {
		gotLevel = req.Level
		return &mintclient.MintResult{Token: "ghs_read_token", ExpiresAt: "2026-06-15T12:00:00Z"}, nil
	}

	t.Setenv("FULLSEND_MINT_URL", "https://mint.example.com")
	t.Setenv("REPO_FULL_NAME", "org/my-repo")
	t.Setenv("GH_TOKEN", "")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
	assert.Equal(t, "read", gotLevel, "initial mint must request the runtime privilege level")
}

func TestRunAgent_WarnsWhenNoMintURL(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	origMint := statusMintToken
	defer func() { statusMintToken = origMint }()

	statusMintToken = func(_ context.Context, _ mintclient.MintRequest) (*mintclient.MintResult, error) {
		t.Fatal("mint should not be called when no mint URL is available")
		return nil, nil
	}

	t.Setenv("FULLSEND_MINT_URL", "")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	require.Error(t, err)
	assert.Contains(t, buf.String(), "skipping token minting")
}

func TestRunAgent_MintTokenError(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	origMint := statusMintToken
	defer func() { statusMintToken = origMint }()

	statusMintToken = func(_ context.Context, _ mintclient.MintRequest) (*mintclient.MintResult, error) {
		return nil, fmt.Errorf("OIDC token exchange failed")
	}

	t.Setenv("FULLSEND_MINT_URL", "https://mint.example.com")
	t.Setenv("REPO_FULL_NAME", "org/my-repo")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "agent token minting failed")
}

// TestRunAgent_GitLabSkipsMint verifies that mintAgentToken is not called
// when --forge=gitlab. Minting is GitHub-only; on GitLab the registered
// role credential serves as the push/API token. #6865 #7499.
func TestRunAgent_GitLabSkipsMint(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	origMint := statusMintToken
	defer func() { statusMintToken = origMint }()

	statusMintToken = func(_ context.Context, _ mintclient.MintRequest) (*mintclient.MintResult, error) {
		t.Fatal("mint should not be called on GitLab")
		return nil, nil
	}

	t.Setenv("FULLSEND_MINT_URL", "https://mint.example.com")
	t.Setenv("REPO_FULL_NAME", "org/my-repo")
	t.Setenv(forge.SecretForgeToken, "glpat-test-shared")
	t.Setenv(forge.SecretGitLabPollerToken, "glpat-test-poller")
	t.Setenv(forge.SecretGitLabAnalystToken, "glpat-test-analyst")
	t.Setenv(forge.SecretGitLabCoderToken, "glpat-test-coder")
	t.Setenv(forge.VarGitLabRoleRegistry, "")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "gitlab", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	// Expect error from openshell, not from minting
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
	// No "skipping token minting" warning on GitLab
	assert.NotContains(t, buf.String(), "skipping token minting")
	assert.NotContains(t, buf.String(), "glpat-")
}

// TestRunAgent_GitLabMissingRoleFailsClosed verifies leftover disabled
// gates no longer fall back to a directly-set GITLAB_TOKEN. Runtime
// authentication requires the registered role secret.
func TestRunAgent_GitLabMissingRoleFailsClosed(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	t.Setenv("REPO_FULL_NAME", "org/my-repo")
	t.Setenv(forge.SecretForgeToken, "")
	t.Setenv(forge.VarGitLabRoleRegistry, "")
	t.Setenv("GITLAB_TOKEN", "glpat-preset-by-user")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "gitlab", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	require.Error(t, err)
	assert.ErrorIs(t, err, gitlabroles.ErrUnconfigured)
	assert.Contains(t, err.Error(), forge.SecretGitLabCoderToken)
	assert.NotContains(t, buf.String(), "FULLSEND_FORGE_TOKEN is not set")
	assert.NotContains(t, err.Error(), "openshell")
}

// TestRunAgent_FieldTypeViolationShownBeforeFileValidation pins #10184: a
// command inlined in pre_script has no matching file, so ValidateFilesExist
// fails before run's normal lint emission. The field-type diagnostic must
// still be printed, so the user sees the remedy (put the command in a
// script file) and not only the stat failure.
func TestRunAgent_FieldTypeViolationShownBeforeFileValidation(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agents", "code.md"), []byte("You are a coding agent."), 0o644))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\npolicy: policies/base.yaml\npre_script: \"npm ci && npm test\"\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("agents:\n  - harness/code.yaml\n"), 0o644))
	t.Setenv("FULLSEND_MINT_URL", "")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	err := runAgent(context.Background(), "code", dir, "", t.TempDir(), "", nil, false, "", "", "", rFlags, statusOpts{}, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "validating files")
	out := buf.String()
	assert.Contains(t, out, "pre_script")
	assert.Contains(t, out, "is not a path")
	assert.Less(t, strings.Index(out, "is not a path"), strings.Index(out, "File validation failed"),
		"the field-type diagnostic is printed before the file-validation failure")
}

// TestRunAgent_SetsEnvFromFlags verifies that run.go exports TARGET_REPO_DIR,
// REPO_FULL_NAME, and ISSUE_NUMBER from their CLI flag values before harness
// env validation runs. #6865.
func TestRunAgent_SetsEnvFromFlags(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\npolicy: policies/base.yaml\nrunner_env:\n  MY_REPO: ${REPO_FULL_NAME}\n  MY_TARGET: ${TARGET_REPO_DIR}\n  MY_ISSUE: ${ISSUE_NUMBER}\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	origMint := statusMintToken
	defer func() { statusMintToken = origMint }()
	statusMintToken = func(_ context.Context, _ mintclient.MintRequest) (*mintclient.MintResult, error) {
		return nil, nil
	}

	// Clear any existing values
	t.Setenv("REPO_FULL_NAME", "")
	t.Setenv("TARGET_REPO_DIR", "")
	t.Setenv("ISSUE_NUMBER", "")
	t.Setenv("FULLSEND_MINT_URL", "")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	sOpts := statusOpts{statusRepo: "myorg/myrepo", statusNum: 42}
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, sOpts, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	// Expect error from openshell (we get past env validation)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
	// Env validation should not have failed
	assert.NotContains(t, err.Error(), "validating env")
}

func TestRunAgent_StatusNotifierSetup(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "code.md"),
		[]byte("You are a coding agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/code.yaml\n"),
		0o644,
	))

	origMint := statusMintToken
	defer func() { statusMintToken = origMint }()

	statusMintToken = func(_ context.Context, _ mintclient.MintRequest) (*mintclient.MintResult, error) {
		return &mintclient.MintResult{Token: "ghs_test_token", ExpiresAt: "2026-06-15T12:00:00Z"}, nil
	}

	t.Setenv("FULLSEND_MINT_URL", "https://mint.example.com")
	t.Setenv("REPO_FULL_NAME", "org/my-repo")
	t.Setenv("GITHUB_RUN_ID", "run-42")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("PUSH_TOKEN", "")
	t.Setenv("PUSH_TOKEN_SOURCE", "")

	var buf bytes.Buffer
	rFlags := resolveFlags{maxDepth: 10, maxResources: 50}
	printer := ui.New(&buf)
	repoDir := t.TempDir()
	sOpts := statusOpts{
		statusRepo: "org/my-repo",
		statusNum:  42,
		mintURL:    "https://mint.example.com",
	}
	err := runAgent(context.Background(), "code", dir, "", repoDir, "", nil, false, "", "", "", rFlags, sOpts, printer, false, runOverrideFlags{}, fixJiraDependencies{})

	// Will error downstream (openshell not available), but status notifier setup should succeed
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openshell")
}

func TestRunAgent_CancelledReviewUsesCurrentHeadGuidance(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "review.md"),
		[]byte("You are a review agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "review.yaml"),
		[]byte("agent: agents/review.md\nrole: review\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/review.yaml\n"),
		0o644,
	))

	origMint := statusMintToken
	origNewClient := statusNewForgeClientFn
	t.Cleanup(func() {
		statusMintToken = origMint
		statusNewForgeClientFn = origNewClient
	})
	statusMintToken = func(_ context.Context, _ mintclient.MintRequest) (*mintclient.MintResult, error) {
		return &mintclient.MintResult{Token: "ghs_test_token", ExpiresAt: "2026-06-15T12:00:00Z"}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()
	fc := forge.NewFakeClient()
	fc.PullRequestHeadSHA = "new-head"
	statusNewForgeClientFn = func(token string) forge.Client {
		assert.Equal(t, "ghs_test_token", token)
		return fc
	}

	t.Setenv("GITHUB_RUN_ID", "run-42")
	t.Setenv("PR_HEAD_SHA", "cancelled-head")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("PUSH_TOKEN", "")
	t.Setenv("PUSH_TOKEN_SOURCE", "")

	var buf bytes.Buffer
	err := runAgent(ctx, "review", dir, "", t.TempDir(), "", nil, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{
		statusRepo:    "org/my-repo",
		statusNum:     42,
		mintURL:       "https://mint.example.com",
		trackerSource: "github",
	}, ui.New(&buf), false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	comments := fc.IssueComments["org/my-repo/42"]
	require.NotEmpty(t, comments, "output: %s; all comments: %#v", buf.String(), fc.IssueComments)
	body := comments[len(comments)-1].Body
	assert.Contains(t, body, "superseded by a newer commit")
	assert.NotContains(t, body, "/fs-review")
}

// TestRunAgent_CancelledReviewMintsFromFileOnlyMintURL guards against a
// regression where the cancellation finalizer's own mint call (distinct
// from the start-comment mint set up by setupStatusNotifierGitHub) passed
// the raw --mint-url flag value straight to newStatusGitHubForgeClient
// instead of resolving it through the same flag > layered config file >
// FULLSEND_MINT_URL precedence as everywhere else. With no flag and no env
// var, that bug minted against "" for the finalizer even though the start
// comment (and the agent-token mint) correctly used config.yaml's mint_url
// (#8400).
func TestRunAgent_CancelledReviewMintsFromFileOnlyMintURL(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "review.md"),
		[]byte("You are a review agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "review.yaml"),
		[]byte("agent: agents/review.md\nrole: review\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/review.yaml\nmint_url: https://mint-from-file.example.com\n"),
		0o644,
	))

	origMint := statusMintToken
	origNewClient := statusNewForgeClientFn
	t.Cleanup(func() {
		statusMintToken = origMint
		statusNewForgeClientFn = origNewClient
	})
	var mintCalls int
	statusMintToken = func(_ context.Context, req mintclient.MintRequest) (*mintclient.MintResult, error) {
		mintCalls++
		assert.Equal(t, "https://mint-from-file.example.com", req.MintURL,
			"call #%d (role=%s, level=%s) must use config.yaml's mint_url, not \"\"", mintCalls, req.Role, req.Level)
		return &mintclient.MintResult{Token: "ghs_test_token", ExpiresAt: "2026-06-15T12:00:00Z"}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()
	fc := forge.NewFakeClient()
	fc.PullRequestHeadSHA = "new-head"
	statusNewForgeClientFn = func(token string) forge.Client {
		assert.Equal(t, "ghs_test_token", token)
		return fc
	}

	t.Setenv("GITHUB_RUN_ID", "run-42")
	t.Setenv("PR_HEAD_SHA", "cancelled-head")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("PUSH_TOKEN", "")
	t.Setenv("PUSH_TOKEN_SOURCE", "")
	t.Setenv("FULLSEND_MINT_URL", "")

	var buf bytes.Buffer
	// No --mint-url flag: statusOpts.mintURL is left empty so the only
	// source of a mint URL is config.yaml's layered mint_url.
	err := runAgent(ctx, "review", dir, "", t.TempDir(), "", nil, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{
		statusRepo:    "org/my-repo",
		statusNum:     42,
		trackerSource: "github",
	}, ui.New(&buf), false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	comments := fc.IssueComments["org/my-repo/42"]
	require.NotEmpty(t, comments, "output: %s; all comments: %#v", buf.String(), fc.IssueComments)
	body := comments[len(comments)-1].Body
	assert.Contains(t, body, "superseded by a newer commit")
	// At least the start-comment mint and the finalizer mint must both
	// have happened for this regression to be meaningfully covered.
	assert.GreaterOrEqual(t, mintCalls, 2, "expected both the start-comment mint and the cancellation-finalizer mint to occur")
}

// TestRunAgent_CancelledReviewFileMintURLWinsOverEnv guards against the
// same cancellation-finalizer bug as above, but for the case where a
// competing FULLSEND_MINT_URL is also set: the finalizer must mint against
// config.yaml's mint_url (matching the start comment), not silently fall
// back to the env var (#8400).
func TestRunAgent_CancelledReviewFileMintURLWinsOverEnv(t *testing.T) {
	useFakeOpenshell(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)

	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "agents", "review.md"),
		[]byte("You are a review agent."),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "harness", "review.yaml"),
		[]byte("agent: agents/review.md\nrole: review\npolicy: policies/base.yaml\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "config.yaml"),
		[]byte("agents:\n  - harness/review.yaml\nmint_url: https://mint-from-file.example.com\n"),
		0o644,
	))

	origMint := statusMintToken
	origNewClient := statusNewForgeClientFn
	t.Cleanup(func() {
		statusMintToken = origMint
		statusNewForgeClientFn = origNewClient
	})
	var mintCalls int
	statusMintToken = func(_ context.Context, req mintclient.MintRequest) (*mintclient.MintResult, error) {
		mintCalls++
		assert.Equal(t, "https://mint-from-file.example.com", req.MintURL,
			"call #%d (role=%s, level=%s) must use config.yaml's mint_url, not the competing FULLSEND_MINT_URL", mintCalls, req.Role, req.Level)
		return &mintclient.MintResult{Token: "ghs_test_token", ExpiresAt: "2026-06-15T12:00:00Z"}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancel()
	fc := forge.NewFakeClient()
	fc.PullRequestHeadSHA = "new-head"
	statusNewForgeClientFn = func(token string) forge.Client {
		assert.Equal(t, "ghs_test_token", token)
		return fc
	}

	t.Setenv("GITHUB_RUN_ID", "run-42")
	t.Setenv("PR_HEAD_SHA", "cancelled-head")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("PUSH_TOKEN", "")
	t.Setenv("PUSH_TOKEN_SOURCE", "")
	// A stale/different value in the environment — simulating a
	// repository variable set at install time that the file has since
	// overridden without anyone updating the variable.
	t.Setenv("FULLSEND_MINT_URL", "https://mint-from-env.example.com")

	var buf bytes.Buffer
	err := runAgent(ctx, "review", dir, "", t.TempDir(), "", nil, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{
		statusRepo:    "org/my-repo",
		statusNum:     42,
		trackerSource: "github",
	}, ui.New(&buf), false, runOverrideFlags{}, fixJiraDependencies{})
	require.Error(t, err)
	comments := fc.IssueComments["org/my-repo/42"]
	require.NotEmpty(t, comments, "output: %s; all comments: %#v", buf.String(), fc.IssueComments)
	body := comments[len(comments)-1].Body
	assert.Contains(t, body, "superseded by a newer commit")
	assert.GreaterOrEqual(t, mintCalls, 2, "expected both the start-comment mint and the cancellation-finalizer mint to occur")
}

type runStatusEventWriter func(string)

func (w runStatusEventWriter) Write(p []byte) (int, error) {
	w(string(p))
	return len(p), nil
}

// agentStartDeadline bounds how long the cancelled-review tests wait for the
// dummy agent's first behavior operation. Reaching it includes bootstrapping
// the sandbox, which cross-compiles fullsend for linux: about 10 s of the ~13 s
// on an Apple silicon laptop under -race, so 15 s missed it there. The wait
// polls and returns as soon as the marker appears, so a fast host loses
// nothing to the wider bound.
const agentStartDeadline = 60 * time.Second

func TestRunAgent_CancelledReviewFinalizesBeforeSandboxTeardown(t *testing.T) {
	useFakeOpenshellProviders(t)
	dir := t.TempDir()
	for path, content := range map[string]string{
		"agents/review.md":                "You are a review agent.",
		"harness/review.yaml":             "agent: agents/review.md\nrole: review\npolicy: policies/base.yaml\n",
		"policies/base.yaml":              "version: 1\n",
		"config.yaml":                     "agents:\n  - harness/review.yaml\n",
		"behaviour/current-scenario.yaml": "ops:\n  - op: read_file\n    args: agent-run-marker\n  - op: wait\n    args: '1200'\n",
	} {
		file := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
	}

	origMint, origNewClient := statusMintToken, statusNewForgeClientFn
	t.Cleanup(func() {
		statusMintToken, statusNewForgeClientFn = origMint, origNewClient
	})
	var mintCalls atomic.Int32
	statusMintToken = func(ctx context.Context, _ mintclient.MintRequest) (*mintclient.MintResult, error) {
		if mintCalls.Add(1) == 3 {
			// The start-comment and agent-token mints are first; delay only
			// finalizer minting beyond the HEAD budget but within its deadline.
			select {
			case <-time.After(2100 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &mintclient.MintResult{Token: "ghs_test_token"}, nil
	}
	fc := forge.NewFakeClient()
	fc.PullRequestHeadSHA = "new-head"
	statusNewForgeClientFn = func(string) forge.Client { return fc }

	t.Setenv("FULLSEND_RUNTIME", "dummy")
	t.Setenv("GITHUB_RUN_ID", "run-42")
	t.Setenv("PR_HEAD_SHA", "cancelled-head")
	t.Setenv("PUSH_TOKEN", "")
	t.Setenv("PUSH_TOKEN_SOURCE", "")
	agentExecMarker := filepath.Join(t.TempDir(), "agent-exec")
	t.Setenv("FULLSEND_TEST_AGENT_EXEC_MARKER", agentExecMarker)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	completedBeforeTeardown := false
	printer := ui.New(runStatusEventWriter(func(line string) {
		if strings.Contains(line, "Cleaning up sandbox") {
			comments, _ := fc.ListIssueComments(context.Background(), "org", "my-repo", 42)
			for _, comment := range comments {
				completedBeforeTeardown = completedBeforeTeardown || strings.Contains(comment.Body, "fullsend:status:terminal")
			}
		}
	}))
	done := make(chan error, 1)
	repoDir := newShallowTestRepo(t)
	go func() {
		done <- runAgent(ctx, "review", dir, "", repoDir, "", nil, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{
			statusRepo:    "org/my-repo",
			statusNum:     42,
			mintURL:       "https://mint.example.com",
			trackerSource: "github",
		}, printer, false, runOverrideFlags{}, fixJiraDependencies{})
	}()
	deadline := time.After(agentStartDeadline)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(agentExecMarker); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("run stopped before agent execution: %v", err)
		case <-deadline:
			cancel()
			t.Fatal("agent did not reach its first behavior operation")
		case <-ticker.C:
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("cancelled agent did not exit")
	}
	assert.True(t, completedBeforeTeardown, "cancelled status must be terminal before sandbox cleanup starts")
	assert.Len(t, fc.UpdatedComments, 1, "cancelled status must be finalized exactly once")
	assert.Contains(t, fc.UpdatedComments[0].Body, "superseded by a newer commit")
	assert.NotContains(t, fc.UpdatedComments[0].Body, "/fs-review")
}

func TestRunAgent_CancelledReviewLeavesCommentPendingWhenHeadLookupFails(t *testing.T) {
	useFakeOpenshellProviders(t)
	dir := t.TempDir()
	for path, content := range map[string]string{
		"agents/review.md":                "You are a review agent.",
		"harness/review.yaml":             "agent: agents/review.md\nrole: review\npolicy: policies/base.yaml\n",
		"policies/base.yaml":              "version: 1\n",
		"config.yaml":                     "agents:\n  - harness/review.yaml\n",
		"behaviour/current-scenario.yaml": "ops:\n  - op: read_file\n    args: agent-run-marker\n  - op: wait\n    args: '1200'\n",
	} {
		file := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
	}

	origMint, origNewClient := statusMintToken, statusNewForgeClientFn
	t.Cleanup(func() {
		statusMintToken, statusNewForgeClientFn = origMint, origNewClient
	})
	statusMintToken = func(context.Context, mintclient.MintRequest) (*mintclient.MintResult, error) {
		return &mintclient.MintResult{Token: "ghs_test_token"}, nil
	}
	fc := forge.NewFakeClient()
	fc.Errors["GetPullRequestHeadSHA"] = fmt.Errorf("lookup failed")
	statusNewForgeClientFn = func(string) forge.Client { return fc }

	t.Setenv("FULLSEND_RUNTIME", "dummy")
	t.Setenv("GITHUB_RUN_ID", "run-42")
	t.Setenv("PR_HEAD_SHA", "cancelled-head")
	t.Setenv("PUSH_TOKEN", "")
	t.Setenv("PUSH_TOKEN_SOURCE", "")
	agentExecMarker := filepath.Join(t.TempDir(), "agent-exec")
	t.Setenv("FULLSEND_TEST_AGENT_EXEC_MARKER", agentExecMarker)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	repoDir := newShallowTestRepo(t)
	go func() {
		done <- runAgent(ctx, "review", dir, "", repoDir, "", nil, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{
			statusRepo:    "org/my-repo",
			statusNum:     42,
			mintURL:       "https://mint.example.com",
			trackerSource: "github",
		}, ui.New(io.Discard), false, runOverrideFlags{}, fixJiraDependencies{})
	}()
	deadline := time.After(agentStartDeadline)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(agentExecMarker); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("run stopped before agent execution: %v", err)
		case <-deadline:
			cancel()
			t.Fatal("agent did not reach its first behavior operation")
		case <-ticker.C:
		}
	}
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("cancelled agent did not exit")
	}

	comments := fc.IssueComments["org/my-repo/42"]
	require.Len(t, comments, 1, "failed head lookup should leave the existing status comment for always() reconciliation")
	assert.Contains(t, comments[0].Body, "fullsend:agent-status:run-42")
	assert.NotContains(t, comments[0].Body, "fullsend:status:terminal")
	assert.Empty(t, fc.UpdatedComments, "failed head lookup must not terminalize the comment without guidance")
}

// A child of a read-only base reaches the read-only step, and a child that
// says readonly_repo: false skips it (#7360).
func TestRunAgent_ReadonlyRepoFromBase(t *testing.T) {
	for _, tc := range []struct {
		name, child string
		want        bool
	}{
		{"child is silent", "base: review-base.yaml\n", true},
		{"child says false", "base: review-base.yaml\nreadonly_repo: false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useFakeOpenshellProviders(t)
			t.Setenv("FULLSEND_RUNTIME", "dummy")
			dir := t.TempDir()
			for path, content := range map[string]string{
				"agents/review.md":         "You are a review agent.",
				"harness/review-base.yaml": "agent: agents/review.md\nrole: review\npolicy: policies/base.yaml\nreadonly_repo: true\n",
				"harness/review.yaml":      tc.child,
				"policies/base.yaml":       "version: 1\n",
				"config.yaml":              "agents:\n  - harness/review.yaml\n",
			} {
				file := filepath.Join(dir, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
				require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
			}

			var buf bytes.Buffer
			// The run fails later, when the dummy runtime finds no scenario; only the steps before that matter.
			_ = runAgent(context.Background(), "review", dir, "", t.TempDir(), fakeSandboxBinary(t), nil, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50}, statusOpts{}, ui.New(&buf), false, runOverrideFlags{}, fixJiraDependencies{})

			out := buf.String()
			require.Contains(t, out, "Scanning target repo context files", "the run must get past the read-only step")
			assert.Equal(t, tc.want, strings.Contains(out, "Target repo set to read-only"))
		})
	}
}

func TestBackendFromConfigFile_MissingUsesDefault(t *testing.T) {
	t.Parallel()

	backend, source, err := backendFromConfigFile(filepath.Join(t.TempDir(), "missing.yaml"), "")
	require.NoError(t, err)
	assert.Equal(t, "default (config not found)", source)
	assert.Equal(t, "claude", backend.Runtime.Name())
}

func TestBackendFromConfigFile_PerRepoConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.NewPerRepoConfig(config.PerRepoDefaultRoles(), "acme/test-repo")
	cfg.SetRuntime("dummy")
	data, err := cfg.Marshal()
	require.NoError(t, err)
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, data, 0o644))

	backend, _, err := backendFromConfigFile(path, "")
	require.NoError(t, err)
	assert.Equal(t, "dummy", backend.Runtime.Name())
}

func TestBackendFromConfigFile_PerRepoNestedConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := config.NewPerRepoConfig(config.PerRepoDefaultRoles(), "acme/test-repo")
	cfg.SetRuntime("dummy")
	data, err := cfg.Marshal()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".fullsend"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".fullsend", "config.yaml"), data, 0o644))

	backend, source, err := backendFromConfigFile(filepath.Join(dir, "config.yaml"), "")
	require.NoError(t, err)
	assert.Contains(t, source, ".fullsend")
	assert.Equal(t, "dummy", backend.Runtime.Name())
}

func TestBackendFromConfigFile_ReadError(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("directory-as-file read error differs on Windows")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.Mkdir(path, 0o755))

	_, _, err := backendFromConfigFile(path, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading config.yaml for runtime selection")
}

func TestBackendFromConfigFile_ResolveError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	data := []byte("version: \"1\"\nroles: [triage]\nruntime: nonexistent\n")
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, data, 0o644))

	_, _, err := backendFromConfigFile(path, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resolving runtime")
}

func TestBackendFromConfigFile_InvalidYAML(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("not: [valid: yaml"), 0o644))

	_, _, err := backendFromConfigFile(path, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing config for runtime selection")
}

func TestBackendFromConfigFile_PerOrgConfigRejected(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	data := []byte(`version: "1"
dispatch:
  platform: github-actions
defaults:
  roles: [triage]
  runtime: dummy
repos:
  widget:
    enabled: true
`)
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, data, 0o644))

	_, _, err := backendFromConfigFile(path, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing config for runtime selection")
	assert.Contains(t, err.Error(), "per-org configuration format")
}

func TestDefaultAllowlistCoversAgentsRepoFallback(t *testing.T) {
	// Verify the default allowlist covers the agents repo fallback URL shape.
	// A future edit to DefaultAllowedRemoteResources() that drops the
	// agents repo prefix would regress #3396 silently without this.
	sampleURL := defaultAgentsRepoURLPrefix + strings.Repeat("a", 40) + "/scripts/pre-triage.sh"
	assert.NotEmpty(t, harness.MatchingAllowedPrefixInList(sampleURL, config.DefaultAllowedRemoteResources()),
		"DefaultAllowedRemoteResources must cover the agents repo fallback URL shape")
}

func TestAgentsRepoFallback_LoadWithBase_DefaultAllowlist(t *testing.T) {
	// Integration test for #3396: a URL-sourced harness (from agents-repo
	// fallback) with pre_script/post_script must succeed when OrgAllowlist
	// carries the default allowlist (now always set via config loading or
	// the nil-config fallback in runAgent).
	preScript := []byte("#!/bin/bash\necho pre")
	postScript := []byte("#!/bin/bash\necho post")
	fakeSHA := "abcdef1234567890abcdef1234567890abcdef12"

	harnessContent := []byte(`role: triage
slug: triage
agent: agents/triage.md
pre_script: scripts/pre-triage.sh
post_script: scripts/post-triage.sh
`)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/"+fakeSHA+"/harness/triage.yaml":
			_, _ = w.Write(harnessContent)
		case r.URL.Path == "/"+fakeSHA+"/scripts/pre-triage.sh":
			_, _ = w.Write(preScript)
		case r.URL.Path == "/"+fakeSHA+"/scripts/post-triage.sh":
			_, _ = w.Write(postScript)
		case r.URL.Path == "/"+fakeSHA+"/agents/triage.md":
			_, _ = w.Write([]byte("# triage agent"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	hostPort := strings.TrimPrefix(srv.URL, "https://")
	hostname, port, _ := net.SplitHostPort(hostPort)
	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})

	workDir := t.TempDir()
	sourceURL := srv.URL + "/" + fakeSHA + "/harness/triage.yaml"

	harnessDir := filepath.Join(workDir, "harness")
	require.NoError(t, os.MkdirAll(harnessDir, 0o755))
	harnessPath := filepath.Join(harnessDir, "triage.yaml")
	require.NoError(t, os.WriteFile(harnessPath, harnessContent, 0o644))

	// With the test server's URL in the allowlist, LoadWithBase succeeds.
	opts := harness.ComposeOpts{
		WorkspaceRoot: workDir,
		FetchPolicy:   policy,
		SourceURL:     sourceURL,
		OrgAllowlist:  []string{srv.URL + "/"},
	}

	h, _, err := harness.LoadWithBase(context.Background(), harnessPath, opts)
	require.NoError(t, err, "should succeed with allowlist set")
	assert.True(t, filepath.IsAbs(h.PreScript), "pre_script should be resolved to cache path")
	assert.True(t, filepath.IsAbs(h.PostScript), "post_script should be resolved to cache path")
}

func TestDedupResolvedProfiles(t *testing.T) {
	tests := []struct {
		name    string
		input   []resolve.ResolvedProfile
		wantIDs []string
	}{
		{
			name:    "empty",
			input:   nil,
			wantIDs: nil,
		},
		{
			name:    "single",
			input:   []resolve.ResolvedProfile{{ID: "a"}},
			wantIDs: []string{"a"},
		},
		{
			name:    "no duplicates",
			input:   []resolve.ResolvedProfile{{ID: "a"}, {ID: "b"}},
			wantIDs: []string{"a", "b"},
		},
		{
			name: "last wins",
			input: []resolve.ResolvedProfile{
				{ID: "a", LocalPath: "/base/a"},
				{ID: "b", LocalPath: "/base/b"},
				{ID: "a", LocalPath: "/child/a"},
			},
			wantIDs: []string{"b", "a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := dedupResolvedProfiles(tt.input)
			if tt.wantIDs == nil {
				assert.Len(t, got, len(tt.input))
				return
			}
			var ids []string
			for _, rp := range got {
				ids = append(ids, rp.ID)
			}
			assert.Equal(t, tt.wantIDs, ids)
			// Verify last-wins keeps child path
			if tt.name == "last wins" {
				for _, rp := range got {
					if rp.ID == "a" {
						assert.Equal(t, "/child/a", rp.LocalPath)
					}
				}
			}
		})
	}
}

func TestDedupResolvedProviders(t *testing.T) {
	tests := []struct {
		name      string
		input     []resolve.ResolvedProvider
		wantNames []string
	}{
		{
			name:      "empty",
			input:     nil,
			wantNames: nil,
		},
		{
			name:      "single",
			input:     []resolve.ResolvedProvider{{Def: harness.ProviderDef{Name: "a"}}},
			wantNames: []string{"a"},
		},
		{
			name: "no duplicates",
			input: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "a"}},
				{Def: harness.ProviderDef{Name: "b"}},
			},
			wantNames: []string{"a", "b"},
		},
		{
			name: "last wins",
			input: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "a"}, LocalPath: "/base/a"},
				{Def: harness.ProviderDef{Name: "b"}, LocalPath: "/base/b"},
				{Def: harness.ProviderDef{Name: "a"}, LocalPath: "/child/a"},
			},
			wantNames: []string{"b", "a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := dedupResolvedProviders(tt.input)
			if tt.wantNames == nil {
				assert.Len(t, got, len(tt.input))
				return
			}
			var names []string
			for _, rp := range got {
				names = append(names, rp.Def.Name)
			}
			assert.Equal(t, tt.wantNames, names)
			if tt.name == "last wins" {
				for _, rp := range got {
					if rp.Def.Name == "a" {
						assert.Equal(t, "/child/a", rp.LocalPath)
					}
				}
			}
		})
	}
}

func TestMergeProviderDefs(t *testing.T) {
	tests := []struct {
		name         string
		local        []harness.ProviderDef
		url          []resolve.ResolvedProvider
		wantNames    []string
		wantShadowed []string
	}{
		{
			name:      "local only",
			local:     []harness.ProviderDef{{Name: "local-a", Type: "t1"}, {Name: "local-b", Type: "t2"}},
			url:       nil,
			wantNames: []string{"local-a", "local-b"},
		},
		{
			name:  "URL only",
			local: nil,
			url: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "beta", Type: "t1"}},
				{Def: harness.ProviderDef{Name: "alpha", Type: "t2"}},
			},
			wantNames: []string{"alpha", "beta"},
		},
		{
			name:  "local shadows URL",
			local: []harness.ProviderDef{{Name: "shared", Type: "local-type"}},
			url: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "shared", Type: "url-type"}},
				{Def: harness.ProviderDef{Name: "url-only", Type: "t1"}},
			},
			wantNames:    []string{"shared", "url-only"},
			wantShadowed: []string{"shared"},
		},
		{
			name:  "duplicate URL names last wins",
			local: nil,
			url: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "p", Type: "base-type"}},
				{Def: harness.ProviderDef{Name: "p", Type: "child-type"}},
			},
			wantNames: []string{"p"},
		},
		{
			name:      "both empty",
			local:     nil,
			url:       nil,
			wantNames: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, shadowed := mergeProviderDefs(tt.local, dedupResolvedProviders(tt.url))
			var names []string
			for _, d := range got {
				names = append(names, d.Name)
			}
			if tt.wantNames == nil {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, tt.wantNames, names)
			}
			if tt.wantShadowed == nil {
				assert.Empty(t, shadowed)
			} else {
				assert.Equal(t, tt.wantShadowed, shadowed)
			}
			// Verify local shadows URL by checking type
			if tt.name == "local shadows URL" {
				assert.Equal(t, "local-type", got[0].Type)
			}
			// Verify last-wins dedup
			if tt.name == "duplicate URL names last wins" {
				assert.Equal(t, "child-type", got[0].Type)
			}
		})
	}
}

func TestSandboxProviderNames(t *testing.T) {
	tests := []struct {
		name             string
		harnessProviders []string
		resolved         []resolve.ResolvedProvider
		want             []string
	}{
		{
			name:             "harness-declared and URL-resolved names are both included",
			harnessProviders: []string{"local-prov"},
			resolved: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "url-prov", Type: "t2"}},
			},
			want: []string{"local-prov", "url-prov"},
		},
		{
			name:             "URL-only providers are included",
			harnessProviders: nil,
			resolved: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "remote-a", Type: "t1"}},
				{Def: harness.ProviderDef{Name: "remote-b", Type: "t2"}},
			},
			want: []string{"remote-a", "remote-b"},
		},
		{
			name:             "harness-only providers are included",
			harnessProviders: []string{"loc"},
			resolved:         nil,
			want:             []string{"loc"},
		},
		{
			name:             "empty when no providers",
			harnessProviders: nil,
			resolved:         nil,
			want:             []string{},
		},
		{
			name:             "directory providers not in harness are excluded",
			harnessProviders: []string{"declared-a"},
			resolved:         nil,
			want:             []string{"declared-a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sandboxProviderNames(tt.harnessProviders, tt.resolved)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSandboxProviderNames_ExcludesUndeclaredDirectoryProviders(t *testing.T) {
	// Regression test: the sandbox must only receive harness-declared +
	// URL-resolved provider names. Providers that exist in the providers/
	// directory but are not declared in the harness must NOT be attached
	// to the sandbox, even though they are created on the gateway.
	harnessProviders := []string{"declared-only"}
	urlResolved := []resolve.ResolvedProvider{
		{Def: harness.ProviderDef{Name: "url-resolved", Type: "t1"}},
	}

	got := sandboxProviderNames(harnessProviders, urlResolved)

	assert.Equal(t, []string{"declared-only", "url-resolved"}, got)
	assert.NotContains(t, got, "undeclared-directory-provider",
		"directory providers not in harness must not appear in sandbox provider names")
}

func TestCheckProviderProfileIntegrity(t *testing.T) {
	tests := []struct {
		name      string
		providers []resolve.ResolvedProvider
		profiles  []resolve.ResolvedProfile
		wantErr   bool
	}{
		{
			name:      "no providers",
			providers: nil,
			profiles:  nil,
		},
		{
			name: "providers without profiles errors",
			providers: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "p", Type: "anthropic"}, FromURL: true},
			},
			profiles: nil,
			wantErr:  true,
		},
		{
			name: "all providers match profiles",
			providers: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "p1", Type: "anthropic"}, FromURL: true},
				{Def: harness.ProviderDef{Name: "p2", Type: "openai"}, FromURL: true},
			},
			profiles: []resolve.ResolvedProfile{
				{ID: "anthropic", FromURL: true},
				{ID: "openai", FromURL: true},
			},
		},
		{
			name: "provider references unknown profile",
			providers: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "p", Type: "unknown-type"}, FromURL: true},
			},
			profiles: []resolve.ResolvedProfile{
				{ID: "anthropic", FromURL: true},
			},
			wantErr: true,
		},
		{
			name: "multiple mismatches reported together",
			providers: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "p1", Type: "missing-a"}, FromURL: true},
				{Def: harness.ProviderDef{Name: "p2", Type: "anthropic"}, FromURL: true},
				{Def: harness.ProviderDef{Name: "p3", Type: "missing-b"}, FromURL: true},
			},
			profiles: []resolve.ResolvedProfile{
				{ID: "anthropic", FromURL: true},
			},
			wantErr: true,
		},
		{
			name: "local provider unmatched without harness profile errors",
			providers: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "local-p", Type: "jira-oauth"}, FromURL: false},
			},
			profiles: nil,
			wantErr:  true,
		},
		{
			name: "local provider unmatched errors",
			providers: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "local-p", Type: "nonexistent"}, FromURL: false},
			},
			profiles: []resolve.ResolvedProfile{
				{ID: "anthropic", FromURL: true},
			},
			wantErr: true,
		},
		{
			name: "mixed URL and local providers all checked",
			providers: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "url-p", Type: "anthropic"}, FromURL: true},
				{Def: harness.ProviderDef{Name: "local-p", Type: "jira-oauth"}, FromURL: false},
			},
			profiles: []resolve.ResolvedProfile{
				{ID: "anthropic", FromURL: true},
				{ID: "jira-oauth", FromURL: false},
			},
		},
		{
			name: "directory-only profile not considered",
			providers: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "url-p", Type: "anthropic"}, FromURL: true},
				{Def: harness.ProviderDef{Name: "local-p", Type: "jira-oauth"}, FromURL: false},
			},
			profiles: []resolve.ResolvedProfile{
				{ID: "anthropic", FromURL: true},
			},
			wantErr: true,
		},
		{
			name: "local provider matched by harness profile",
			providers: []resolve.ResolvedProvider{
				{Def: harness.ProviderDef{Name: "local-p", Type: "anthropic"}, FromURL: false},
			},
			profiles: []resolve.ResolvedProfile{
				{ID: "anthropic", LocalPath: "/tmp/anthropic.yaml"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkProviderProfileIntegrity(tt.providers, tt.profiles)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "unknown profile types")
				if tt.name == "multiple mismatches reported together" {
					assert.Contains(t, err.Error(), "missing-a")
					assert.Contains(t, err.Error(), "missing-b")
					assert.NotContains(t, err.Error(), "anthropic")
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestDedupResolvedProfiles_ComposeScenario(t *testing.T) {
	// Simulates base+child compose: base declares profile "anthropic" at one
	// URL, child redeclares it at another. After concatenation (base first,
	// child second) and dedup, child's version should win.
	baseProfile := resolve.ResolvedProfile{
		ID:        "anthropic",
		LocalPath: "/cache/base/anthropic.yaml",
	}
	childProfile := resolve.ResolvedProfile{
		ID:        "anthropic",
		LocalPath: "/cache/child/anthropic.yaml",
	}
	got := dedupResolvedProfiles([]resolve.ResolvedProfile{baseProfile, childProfile})
	require.Len(t, got, 1)
	assert.Equal(t, "anthropic", got[0].ID)
	assert.Equal(t, "/cache/child/anthropic.yaml", got[0].LocalPath)
}

func TestDedupResolvedProviders_ComposeScenario(t *testing.T) {
	// Simulates base+child compose: both declare provider "my-claude",
	// child's version should win after dedup.
	baseProvider := resolve.ResolvedProvider{
		Def:       harness.ProviderDef{Name: "my-claude", Type: "claude-code"},
		LocalPath: "/cache/base/my-claude.yaml",
	}
	childProvider := resolve.ResolvedProvider{
		Def:       harness.ProviderDef{Name: "my-claude", Type: "claude-code-v2"},
		LocalPath: "/cache/child/my-claude.yaml",
	}
	got := dedupResolvedProviders([]resolve.ResolvedProvider{baseProvider, childProvider})
	require.Len(t, got, 1)
	assert.Equal(t, "my-claude", got[0].Def.Name)
	assert.Equal(t, "claude-code-v2", got[0].Def.Type)
	assert.Equal(t, "/cache/child/my-claude.yaml", got[0].LocalPath)
}

func TestForceRemoveAll_ReadOnlyTree(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses directory permission checks")
	}
	// Simulate the readonly_repo enforcement: create a directory tree
	// with files and directories that have had write permission removed.
	// forceRemoveAll must restore permissions and successfully delete.
	root := t.TempDir()
	nested := filepath.Join(root, "target", ".claude", "commands")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "enable-arm64-builds.md"), []byte("content"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "target", "README.md"), []byte("readme"), 0o644))

	target := filepath.Join(root, "target")

	// Remove write permissions recursively, mirroring the sandbox chmod.
	err := filepath.WalkDir(target, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(p, info.Mode()&^0o222) // a-w
	})
	require.NoError(t, err)

	// Verify that plain os.RemoveAll fails.
	err = os.RemoveAll(target)
	require.Error(t, err, "os.RemoveAll should fail on read-only tree")

	// forceRemoveAll must succeed.
	require.NoError(t, forceRemoveAll(target))

	// Verify complete removal.
	_, err = os.Stat(target)
	assert.True(t, os.IsNotExist(err), "directory should be fully removed")
}

func TestForceRemoveAll_AlreadyWritable(t *testing.T) {
	// Normal (writable) directories should be removed without issues.
	root := t.TempDir()
	target := filepath.Join(root, "writable")
	require.NoError(t, os.MkdirAll(filepath.Join(target, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(target, "sub", "file.txt"), []byte("data"), 0o644))

	require.NoError(t, forceRemoveAll(target))

	_, err := os.Stat(target)
	assert.True(t, os.IsNotExist(err))
}

func TestForceRemoveAll_NonExistent(t *testing.T) {
	// Removing a path that does not exist should succeed (same as os.RemoveAll).
	require.NoError(t, forceRemoveAll(filepath.Join(t.TempDir(), "does-not-exist")))
}

func TestGenerateSandboxName_Length(t *testing.T) {
	name := generateSandboxName("triage")
	assert.LessOrEqual(t, len(name), maxSandboxNameLen,
		"sandbox name %q (%d chars) exceeds %d-char OpenShell limit",
		name, len(name), maxSandboxNameLen)
}

func TestGenerateSandboxName_Prefix(t *testing.T) {
	name := generateSandboxName("triage")
	assert.True(t, strings.HasPrefix(name, "fs-tri-"),
		"sandbox name %q should start with fs-tri- prefix", name)
}

func TestGenerateSandboxName_Uniqueness(t *testing.T) {
	seen := make(map[string]struct{})
	for range 50 {
		name := generateSandboxName("code")
		assert.LessOrEqual(t, len(name), maxSandboxNameLen)
		_, dup := seen[name]
		assert.False(t, dup, "duplicate sandbox name: %q", name)
		seen[name] = struct{}{}
	}
}

func TestGenerateSandboxName_AgentSlug(t *testing.T) {
	tests := []struct {
		name   string
		agent  string
		prefix string
	}{
		{"triage", "triage", "fs-tri-"},
		{"code", "code", "fs-cod-"},
		{"review", "review", "fs-rev-"},
		{"empty", "", "fs-unk-"},
		{"short_name", "ab", "fs-abb-"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := generateSandboxName(tt.agent)
			assert.True(t, strings.HasPrefix(name, tt.prefix),
				"generateSandboxName(%q) = %q, want prefix %q", tt.agent, name, tt.prefix)
			assert.Equal(t, maxSandboxNameLen, len(name),
				"sandbox name %q should be exactly %d chars", name, maxSandboxNameLen)
		})
	}
}

func TestRunCommand_HasEventFileFlag(t *testing.T) {
	cmd := newRunCmd()
	flag := cmd.Flags().Lookup("event-file")
	require.NotNil(t, flag)
	assert.Equal(t, "", flag.DefValue)
}

func TestExtractNormalizedEventFromPayload_Valid(t *testing.T) {
	payload := []byte(`{
		"issue": {"number": 42, "html_url": "https://example.com/issues/42"},
		"_normalized_event": {
			"repo": "org/repo",
			"entity": {"kind": "work_item", "id": 42, "key": "PROJ-42", "url": "https://example.com/issues/42"},
			"transition": {"kind": "label_changed", "label": {"name": "ready-to-code", "action": "added"}},
			"actor": {"id": "user1", "kind": "human", "role": "write", "is_entity_author": false},
			"state": {"labels": ["ready-to-code"]},
			"source": {"system": "jira", "raw_type": "comment"}
		}
	}`)
	m := extractNormalizedEventFromPayload(payload)
	require.NotNil(t, m)
	src, ok := m["source"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "jira", src["system"])
}

func TestExtractNormalizedEventFromPayload_Missing(t *testing.T) {
	// Legacy payload without _normalized_event should return nil.
	payload := []byte(`{"issue": {"number": 42, "html_url": "https://example.com/issues/42"}}`)
	assert.Nil(t, extractNormalizedEventFromPayload(payload))
}

func TestExtractNormalizedEventFromPayload_Invalid(t *testing.T) {
	// Invalid _normalized_event (missing required fields) should return nil.
	payload := []byte(`{"_normalized_event": {"repo": ""}}`)
	assert.Nil(t, extractNormalizedEventFromPayload(payload))
}

func TestExtractNormalizedEventFromFile_Valid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "event-payload.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
		"issue": {"number": 42, "html_url": "https://example.com/issues/42"},
		"_normalized_event": {
			"repo": "org/repo",
			"entity": {"kind": "work_item", "id": 42, "key": "PROJ-42", "url": "https://example.com/issues/42"},
			"transition": {"kind": "label_changed", "label": {"name": "ready-to-code", "action": "added"}},
			"actor": {"id": "user1", "kind": "human", "role": "write", "is_entity_author": false},
			"state": {"labels": ["ready-to-code"]},
			"source": {"system": "jira", "raw_type": "comment"}
		}
	}`), 0o644))
	m := extractNormalizedEventFromFile(path)
	require.NotNil(t, m)
	src, ok := m["source"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "jira", src["system"])
}

func TestExtractNormalizedEventFromFile_NoFile(t *testing.T) {
	assert.Nil(t, extractNormalizedEventFromFile("/nonexistent/path"))
}

func TestExtractNormalizedEventFromDispatch_DispatchFile(t *testing.T) {
	dir := t.TempDir()
	dispatchDir := filepath.Join(dir, "dispatch")
	require.NoError(t, os.MkdirAll(dispatchDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dispatchDir, "event-payload.json"), []byte(`{
		"issue": {"number": 10, "html_url": "https://example.com/issues/10"},
		"_normalized_event": {
			"repo": "org/repo",
			"entity": {"kind": "work_item", "id": 10, "key": "PROJ-10", "url": "https://example.com/issues/10"},
			"transition": {"kind": "comment_added", "comment": {"body": "/fs-code", "command": "/fs-code"}},
			"actor": {"id": "user1", "kind": "human", "role": "write", "is_entity_author": false},
			"state": {"labels": ["ready-to-code"]},
			"source": {"system": "jira", "raw_type": "comment"}
		}
	}`), 0o644))
	m := extractNormalizedEventFromDispatch(dir)
	require.NotNil(t, m)
	src, ok := m["source"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "jira", src["system"])
}

func TestExtractNormalizedEventFromDispatch_GHEventPath(t *testing.T) {
	dir := t.TempDir()
	// No dispatch file — fall through to GITHUB_EVENT_PATH.
	ghEventFile := filepath.Join(dir, "gh-event.json")
	innerPayload := `{"issue":{"number":10},"_normalized_event":{"repo":"org/repo","entity":{"kind":"work_item","id":10,"key":"PROJ-10","url":"https://example.com/issues/10"},"transition":{"kind":"label_changed","label":{"name":"ready-to-code","action":"added"}},"actor":{"id":"u1","kind":"human","role":"write","is_entity_author":false},"state":{"labels":["ready-to-code"]},"source":{"system":"jira","raw_type":"comment"}}}`
	wrapper, err := json.Marshal(map[string]any{
		"inputs": map[string]any{
			"event_payload": innerPayload,
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(ghEventFile, wrapper, 0o644))
	t.Setenv("GITHUB_EVENT_PATH", ghEventFile)

	m := extractNormalizedEventFromDispatch(dir)
	require.NotNil(t, m)
	src, ok := m["source"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "jira", src["system"])
}

func TestExtractNormalizedEventFromDispatch_NeitherSource(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GITHUB_EVENT_PATH", "")
	assert.Nil(t, extractNormalizedEventFromDispatch(dir))
}

func TestResolveAgentSource_OverrideOnlyEntryUsesAgentsRepoFallback(t *testing.T) {
	// canonTempDir, not t.TempDir: the sourced-entry assertion below compares
	// against containedLocalPath's symlink-resolved output.
	dir := canonTempDir(t)
	printer := ui.New(io.Discard)
	cfg, err := config.ParsePerRepoConfig([]byte(`# fullsend per-repo configuration
version: "1"
agents:
  - name: triage
    runtime: pi
    model: sonnet
`))
	require.NoError(t, err)

	// A name-only entry registers no harness: the built-in resolves through
	// the agents-repo fallback, and without a client that is reported —
	// never "read .fullsend: is a directory" from an empty source path.
	_, _, err = resolveAgentSource(context.Background(), dir, "triage", nil, cfg, harness.ComposeOpts{}, printer)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config entry has no source")
	assert.Contains(t, err.Error(), "agents-repo fallback unavailable")
	assert.NotContains(t, err.Error(), "is a directory")

	// A sourced entry next to it resolves locally as before.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "lint.yaml"), []byte("agent: agents/lint.md\nrole: triage\nslug: x-lint\n"), 0o644))
	cfg, err = config.ParsePerRepoConfig([]byte(`# fullsend per-repo configuration
version: "1"
agents:
  - name: triage
    model: sonnet
  - source: harness/lint.yaml
    model: haiku
`))
	require.NoError(t, err)
	path, deps, err := resolveAgentSource(context.Background(), dir, "lint", nil, cfg, harness.ComposeOpts{}, printer)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "harness", "lint.yaml"), path)
	assert.Nil(t, deps)
}

// The token upload must wait for a between-iteration sweep in progress: the
// in-sandbox tar truncates .gcp-oidc-token on open, so a kill mid-write
// would leave an empty token until the next 4-minute tick. The iteration
// loop side has no seam short of running the whole command, so it is
// covered by the lock's documented contract rather than a test.
func TestRefreshOIDCToken_WaitsForSandboxLock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"value":"fresh-oidc-token-content"}`)
	}))
	defer srv.Close()
	stubOpenshell(t, "exit 0")

	sandboxMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- refreshOIDCToken(context.Background(), "sb", srv.URL, "bearer test-auth")
	}()
	select {
	case err := <-done:
		sandboxMu.Unlock()
		t.Fatalf("upload ran while the sweep held the lock (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	sandboxMu.Unlock()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not proceed once the lock was released")
	}
}

// The lock must be released even when the critical section panics: the run's
// deferred oidcWg/refreshWg waits would otherwise block on a refresher that
// can never acquire it, hanging the process instead of surfacing the panic.
func TestWithSandboxLock_ReleasesTheLockOnPanic(t *testing.T) {
	assert.Panics(t, func() {
		_ = withSandboxLock(context.Background(), nil, func() error { panic("boom") })
	})
	require.True(t, sandboxMu.TryLock(), "the sandbox lock is still held after a panic")
	sandboxMu.Unlock()
}

// A sweep waiting on a credential refresher must say so: nothing else prints
// between iterations, so an unreported wait looks like a stalled run.
func TestWithSandboxLock_ReportsALongWait(t *testing.T) {
	original := sandboxLockWarnAfter
	sandboxLockWarnAfter = 50 * time.Millisecond
	t.Cleanup(func() { sandboxLockWarnAfter = original })

	waited := make(chan time.Duration, 4)
	ran := make(chan struct{})
	done := make(chan error, 1)

	sandboxMu.Lock()
	go func() {
		done <- withSandboxLock(
			context.Background(),
			func(d time.Duration) { waited <- d },
			func() error { close(ran); return nil },
		)
	}()
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		sandboxMu.Unlock()
		t.Fatal("no report while the lock was held")
	}
	select {
	case <-ran:
		sandboxMu.Unlock()
		t.Fatal("the critical section ran while the lock was held")
	default:
	}

	sandboxMu.Unlock()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the critical section did not run once the lock was released")
	}
	<-ran
	assert.Empty(t, waited, "the wait is reported once, not once per poll")
}

// The common case says nothing: a refresher waiting on a sweep is routine,
// and every refresher passes a nil notify.
func TestWithSandboxLock_UncontendedRunsWithoutReporting(t *testing.T) {
	notified := 0
	require.NoError(t, withSandboxLock(context.Background(), func(time.Duration) { notified++ }, func() error { return nil }))
	assert.Equal(t, 0, notified)
	require.True(t, sandboxMu.TryLock(), "the sandbox lock is still held after the call returned")
	sandboxMu.Unlock()
}

// A waiter whose run is shutting down must not sit behind the holder's
// in-flight sandbox exec (up to the documented ~45s hold): a cancelled
// context abandons the wait, and the critical section never runs.
func TestWithSandboxLock_AbandonsTheWaitWhenCancelled(t *testing.T) {
	sandboxMu.Lock()
	defer sandboxMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	ran := false
	done := make(chan error, 1)
	go func() {
		done <- withSandboxLock(ctx, nil, func() error { ran = true; return nil })
	}()
	select {
	case err := <-done:
		t.Fatalf("returned while the lock was held (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("the wait did not stop on cancellation")
	}
	assert.False(t, ran, "the critical section ran without the lock")
}

// runBridgeInShell runs the bridge's command under /bin/sh against real
// directories, so the quoting, the symlink refusal and the size bound are
// what is tested rather than the command's spelling.
func runBridgeInShell(t *testing.T, repoDir, dest string) {
	t.Helper()
	execFn := func(_ string, cmd string, _ time.Duration) (string, string, int, error) {
		out, err := exec.Command("/bin/sh", "-c", cmd).CombinedOutput()
		if ee, ok := err.(*exec.ExitError); ok {
			return "", string(out), ee.ExitCode(), err
		}
		return string(out), "", 0, err
	}
	doBridgeAgentsMDToHome("sb", repoDir, dest, ui.New(io.Discard), execFn)
}

func TestDoBridgeAgentsMDToHome(t *testing.T) {
	t.Run("copies the repo's AGENTS.md", func(t *testing.T) {
		repo := filepath.Join(t.TempDir(), "re'po dir")
		require.NoError(t, os.MkdirAll(repo, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("rules\n"), 0o644))
		dest := filepath.Join(t.TempDir(), "AGENTS.md")
		runBridgeInShell(t, repo, dest)
		got, err := os.ReadFile(dest)
		require.NoError(t, err)
		assert.Equal(t, "rules\n", string(got))
	})
	t.Run("accepts the other casings", func(t *testing.T) {
		repo := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(repo, "agents.md"), []byte("lower\n"), 0o644))
		dest := filepath.Join(t.TempDir(), "AGENTS.md")
		runBridgeInShell(t, repo, dest)
		got, err := os.ReadFile(dest)
		require.NoError(t, err)
		assert.Equal(t, "lower\n", string(got))
	})
	t.Run("refuses a symlink", func(t *testing.T) {
		repo := t.TempDir()
		secret := filepath.Join(t.TempDir(), "secret")
		require.NoError(t, os.WriteFile(secret, []byte("do not copy"), 0o644))
		require.NoError(t, os.Symlink(secret, filepath.Join(repo, "AGENTS.md")))
		dest := filepath.Join(t.TempDir(), "AGENTS.md")
		runBridgeInShell(t, repo, dest)
		assert.NoFileExists(t, dest)
	})
	t.Run("bounds the size", func(t *testing.T) {
		repo := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(repo, "AGENTS.md"), bytes.Repeat([]byte("a"), agentsMDHomeMaxBytes+100), 0o644))
		dest := filepath.Join(t.TempDir(), "AGENTS.md")
		runBridgeInShell(t, repo, dest)
		info, err := os.Stat(dest)
		require.NoError(t, err)
		assert.Equal(t, int64(agentsMDHomeMaxBytes), info.Size())
	})
	t.Run("writes nothing without an AGENTS.md", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "AGENTS.md")
		runBridgeInShell(t, t.TempDir(), dest)
		assert.NoFileExists(t, dest)
	})
}

func TestDoBridgeAgentsMDToHome_ReportsExitAndStderr(t *testing.T) {
	var buf bytes.Buffer
	execFn := func(_ string, _ string, _ time.Duration) (string, string, int, error) {
		return "", "head: write error: No space left on device\n", 1, nil
	}
	doBridgeAgentsMDToHome("sb", "/sandbox/workspace/repo", "/sandbox/codex-config/AGENTS.md", ui.New(&buf), execFn)
	assert.Contains(t, buf.String(), "exit 1: head: write error: No space left on device")
	assert.NotContains(t, buf.String(), "<nil>")
}

func TestBuiltInGitHubReviewCancellationGuidance(t *testing.T) {
	const reviewedSHA = "abc1234567890abcdef1234567890abcdef123456"

	for _, tt := range []struct {
		name, agent, forgePlatform, source string
		reviewedSHA, currentSHA            string
		headErr                            error
		wantRetry, wantSuperseded, wantErr bool
	}{
		{name: "current GitHub review", agent: "review", forgePlatform: "github", source: "github", reviewedSHA: reviewedSHA, currentSHA: reviewedSHA, wantRetry: true},
		{name: "superseded GitHub review", agent: "review", forgePlatform: "github", source: "github", reviewedSHA: reviewedSHA, currentSHA: "def4567890abcdef1234567890abcdef12345678", wantSuperseded: true},
		{name: "head lookup failure", agent: "review", forgePlatform: "github", source: "github", reviewedSHA: reviewedSHA, headErr: fmt.Errorf("lookup failed"), wantErr: true},
		{name: "missing reviewed SHA", agent: "review", forgePlatform: "github", source: "github", currentSHA: reviewedSHA},
		{name: "Jira source with GitHub forge", agent: "review", forgePlatform: "github", source: "jira", reviewedSHA: reviewedSHA, headErr: fmt.Errorf("must not fetch")},
		{name: "custom review", agent: "custom-review", forgePlatform: "github", source: "github", reviewedSHA: reviewedSHA, headErr: fmt.Errorf("must not fetch")},
		{name: "GitLab review", agent: "review", forgePlatform: "gitlab", source: "gitlab", reviewedSHA: reviewedSHA, headErr: fmt.Errorf("must not fetch")},
		{name: "Forgejo review", agent: "review", forgePlatform: "forgejo", source: "forgejo", reviewedSHA: reviewedSHA, headErr: fmt.Errorf("must not fetch")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Exercise the cancellation comment consumer, so a routing mistake
			// is caught as unusable retry guidance in the posted body.
			fc := forge.NewFakeClient()
			fc.PullRequestHeadSHA = tt.currentSHA
			if tt.headErr != nil {
				fc.Errors["GetPullRequestHeadSHA"] = tt.headErr
			}
			guidance, err := resolveBuiltInGitHubReviewCancellationGuidance(
				context.Background(), fc, tt.agent, tt.forgePlatform, tt.source,
				"org/repo", 7, tt.reviewedSHA,
			)
			assert.Equal(t, tt.wantErr, err != nil)

			n := statuscomment.New(tracker.NewForgeClient(fc), config.StatusNotificationConfig{},
				"org/repo", 7, "", tt.reviewedSHA, "run-42")
			n.SetCancellationGuidance(guidance)
			require.NoError(t, n.PostStart(context.Background(), "Review"))
			require.NoError(t, n.PostCompletion(context.Background(), "Review", "cancelled"))
			require.Len(t, fc.UpdatedComments, 1)
			body := fc.UpdatedComments[0].Body
			assert.Contains(t, body, "Cancelled")
			assert.Equal(t, tt.wantRetry, strings.Contains(body, "If no review is queued or running, comment `/fs-review` to retry."), body)
			assert.Equal(t, tt.wantSuperseded, strings.Contains(body, "superseded by a newer commit"), body)
		})
	}
}

// captureGit runs git in dir with inherited GIT_* variables removed and
// ambient hooks and system config disabled. Inherited GIT_DIR, GIT_WORK_TREE,
// GIT_INDEX_FILE, or GIT_CONFIG_COUNT would otherwise redirect fixture writes.
func captureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env,
		"HOME="+t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// captureGitTry runs a fixture Git command and returns its error, for probing
// optional Git features without failing the test.
func captureGitTry(t *testing.T, dir string, args ...string) error {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	cmd.Env = append(env,
		"HOME="+t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
	return cmd.Run()
}

// hostGitAtLeast is a test gate on the host Git version, not production
// version policy.
func hostGitAtLeast(t *testing.T, major, minor int) bool {
	t.Helper()
	out, err := exec.Command("git", "--version").Output()
	require.NoError(t, err)
	fields := strings.Fields(string(out))
	require.GreaterOrEqual(t, len(fields), 3, "unexpected git version output: %s", out)
	var gotMajor, gotMinor int
	_, err = fmt.Sscanf(fields[2], "%d.%d", &gotMajor, &gotMinor)
	require.NoError(t, err, "unexpected git version output: %s", out)
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}

// useFakeGitVersion puts a Git wrapper first on PATH that reports version for
// --version and delegates every other command to the real Git.
func useFakeGitVersion(t *testing.T, version string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	realGit, err = filepath.Abs(realGit)
	require.NoError(t, err)

	binDir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "--version" ]; then
    echo "git version %s"
    exit 0
  fi
done
exec %q "$@"
`, version, realGit)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(filepath.ListSeparator)+os.Getenv("PATH"))
}

// newShallowTestRepo creates a three-commit repository for capture fixtures.
func newShallowTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	captureGit(t, dir, "init", "--quiet", "--initial-branch=main", ".")
	captureGit(t, dir, "config", "user.name", "Test")
	captureGit(t, dir, "config", "user.email", "test@example.invalid")
	captureGit(t, dir, "config", "commit.gpgsign", "false")
	for _, name := range []string{"one", "two", "three"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".txt"), []byte(name+"\n"), 0o644))
		captureGit(t, dir, "add", name+".txt")
		captureGit(t, dir, "commit", "--quiet", "-m", name)
	}
	return dir
}

func TestCaptureRepositorySnapshot_Reftable(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// Reftable storage is available from Git 2.45; older hosts skip.
	if err := captureGitTry(t, t.TempDir(), "init", "--quiet", "--ref-format=reftable", "--initial-branch=main", "."); err != nil {
		t.Skip("git does not support --ref-format=reftable")
	}

	// newReftableTestRepo creates a two-commit reftable repository with a
	// replacement ref, so a capture must leave both the ref backend config and
	// the ordinary ref untouched.
	newReftableTestRepo := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		captureGit(t, dir, "init", "--quiet", "--initial-branch=main", "--ref-format=reftable", ".")
		captureGit(t, dir, "config", "user.name", "Test")
		captureGit(t, dir, "config", "user.email", "test@example.invalid")
		captureGit(t, dir, "config", "commit.gpgsign", "false")
		for _, name := range []string{"one", "two"} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name+".txt"), []byte(name+"\n"), 0o644))
			captureGit(t, dir, "add", name+".txt")
			captureGit(t, dir, "commit", "--quiet", "-m", name)
		}
		captureGit(t, dir, "replace", "HEAD~1", "HEAD")
		return dir
	}

	t.Run("reftable checkout is captured read-only", func(t *testing.T) {
		if !hostGitAtLeast(t, 2, 53) {
			t.Skip("host git predates reftable capture support")
		}
		repo := newReftableTestRepo(t)
		assert.Equal(t, "reftable", captureGit(t, repo, "config", "--local", "--get", "extensions.refStorage"))
		configBefore, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
		require.NoError(t, err)
		refsBefore := captureGit(t, repo, "for-each-ref", "refs/replace")
		require.NotEmpty(t, refsBefore)

		snapshot, err := sandbox.CaptureRepositorySnapshot(repo)
		require.NoError(t, err)
		assert.NotEqual(t, sandbox.RepositorySnapshot{}, snapshot,
			"a real checkout must produce a non-zero snapshot")

		configAfter, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
		require.NoError(t, err)
		assert.Equal(t, configBefore, configAfter)
		assert.Equal(t, refsBefore, captureGit(t, repo, "for-each-ref", "refs/replace"))
	})

	t.Run("reftable input is rejected when host git reports 2.52", func(t *testing.T) {
		repo := newReftableTestRepo(t)
		useFakeGitVersion(t, "2.52.0")
		configBefore, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
		require.NoError(t, err)
		refsBefore := captureGit(t, repo, "for-each-ref", "refs/replace")

		snapshot, err := sandbox.CaptureRepositorySnapshot(repo)
		require.Error(t, err)
		assert.Equal(t, sandbox.RepositorySnapshot{}, snapshot)

		configAfter, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
		require.NoError(t, err)
		assert.Equal(t, configBefore, configAfter)
		assert.Equal(t, refsBefore, captureGit(t, repo, "for-each-ref", "refs/replace"))
	})

	t.Run("file-based checkout is accepted when host git reports 2.52", func(t *testing.T) {
		repo := newShallowTestRepo(t)
		useFakeGitVersion(t, "2.52.0")

		snapshot, err := sandbox.CaptureRepositorySnapshot(repo)
		require.NoError(t, err)
		assert.NotEqual(t, sandbox.RepositorySnapshot{}, snapshot,
			"a real checkout must produce a non-zero snapshot")
	})
}

func TestCaptureGitIgnoresInheritedGitEnv(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	decoy := newShallowTestRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(decoy, "decoy.txt"), []byte("decoy\n"), 0o644))
	captureGit(t, decoy, "add", "decoy.txt")
	captureGit(t, decoy, "commit", "--quiet", "-s", "-m", "decoy")

	decoyHead := captureGit(t, decoy, "rev-parse", "HEAD")
	decoyConfigPath := filepath.Join(decoy, ".git", "config")
	decoyConfig, err := os.ReadFile(decoyConfigPath)
	require.NoError(t, err)
	decoyIndexPath := filepath.Join(decoy, ".git", "index")
	decoyIndex, err := os.ReadFile(decoyIndexPath)
	require.NoError(t, err)

	decoyGlobal := filepath.Join(t.TempDir(), "global.gitconfig")
	require.NoError(t, os.WriteFile(decoyGlobal, []byte("[user]\n\tname = Decoy\n"), 0o644))

	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	t.Setenv("GIT_WORK_TREE", decoy)
	t.Setenv("GIT_INDEX_FILE", decoyIndexPath)
	t.Setenv("GIT_CONFIG_GLOBAL", decoyGlobal)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.name")
	t.Setenv("GIT_CONFIG_VALUE_0", "Injected")

	repo := newShallowTestRepo(t)
	_, err = os.Stat(filepath.Join(repo, ".git", "config"))
	require.NoError(t, err)
	assert.Equal(t, "3", captureGit(t, repo, "rev-list", "--count", "HEAD"))
	assert.Equal(t, "Test", captureGit(t, repo, "log", "-1", "--format=%an"))

	decoyConfigAfter, err := os.ReadFile(decoyConfigPath)
	require.NoError(t, err)
	assert.Equal(t, decoyConfig, decoyConfigAfter)
	decoyIndexAfter, err := os.ReadFile(decoyIndexPath)
	require.NoError(t, err)
	assert.Equal(t, decoyIndex, decoyIndexAfter)
	assert.Equal(t, "4", captureGit(t, decoy, "rev-list", "--count", "HEAD"))
	assert.Equal(t, decoyHead, captureGit(t, decoy, "rev-parse", "HEAD"))
}
