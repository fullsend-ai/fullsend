package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/security"
)

// hooksBootstrapInput is a BootstrapInput that also carries sandbox hook config.
type hooksBootstrapInput struct {
	bootstrapInput
	hooks security.SandboxHookConfig
}

func (h hooksBootstrapInput) SandboxHookConfig() security.SandboxHookConfig { return h.hooks }

var _ SandboxHooksBootstrap = hooksBootstrapInput{}

func TestClaudeRuntime_Bootstrap_InstallsSandboxHooks(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentPath := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentPath, []byte("---\nname: x\n---\n"), 0o644))

	failOn := "high"
	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{
		Tirith: &harness.TirithConfig{FailOn: failOn},
	}}}
	in := hooksBootstrapInput{
		bootstrapInput: bootstrapInput{sandboxName: "sb", agentPath: agentPath, agentName: "x"},
		hooks:          security.SandboxHookConfigFromHarness(h),
	}
	require.NoError(t, ClaudeRuntime{}.Bootstrap(in))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)

	// Hook scripts are moved into the Claude hooks dir from one archive,
	// which carries their executable mode (no chmod per script).
	assert.Contains(t, log, "'/sandbox/claude-config/hooks/tirith_check.py'")
	assert.NotContains(t, log, "chmod +x '/sandbox/claude-config/hooks/")
	// Claude-specific wiring (hooks.json, loaded via --settings) is installed.
	assert.Contains(t, log, "/sandbox/claude-config/hooks.json")
	// Hook env is appended to the workspace .env.
	assert.Contains(t, log, "export TIRITH_FAIL_ON=high")
	assert.Contains(t, log, "export TIRITH_REQUIRED=1")
}

func TestClaudeRuntime_Bootstrap_NoHooksWithoutExtension(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	agentPath := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentPath, []byte("---\nname: x\n---\n"), 0o644))

	in := bootstrapInput{sandboxName: "sb", agentPath: agentPath, agentName: "x"}
	require.NoError(t, ClaudeRuntime{}.Bootstrap(in))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.False(t, strings.Contains(string(logBytes), "claude-config/hooks"),
		"no hook scripts must be installed when the input lacks SandboxHooksBootstrap")
}

func TestInstallHookScripts_CustomDir(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	hooks := security.SandboxHookConfigFromHarness(&harness.Harness{})
	require.NoError(t, installHookScripts("sb", "/sandbox/other-runtime/hooks", hooks))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	for name := range security.HookFiles(hooks) {
		assert.Contains(t, log, "/sandbox/other-runtime/hooks/"+name)
	}
	assert.NotContains(t, log, ".claude/")
}

func TestAppendHookEnv_TirithDisabled(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	disabled := false
	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{
		Tirith: &harness.TirithConfig{Enabled: &disabled},
	}}}
	require.NoError(t, appendHookEnv("sb", security.SandboxHookConfigFromHarness(h)))

	// Nothing to export → no sandbox exec at all (the fake openshell log is never created).
	_, err := os.Stat(logPath)
	assert.True(t, os.IsNotExist(err), "expected no openshell invocation, log exists")
}

// fakeOpenshellFailing installs a fake "openshell" that fails every
// invocation whose subcommand matches failOn (e.g. "upload" or "exec").
// exec failures exit 124 because sandbox.Exec only surfaces start failures
// and timeouts (exit 124) as errors, not ordinary non-zero exits.
func fakeOpenshellFailing(t *testing.T, failOn string) {
	t.Helper()
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = \"" + failOn + "\" ]; then echo 'boom' >&2; exit 124; fi\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestInstallHookScripts_UploadFailure(t *testing.T) {
	fakeOpenshellFailing(t, "upload")
	hooks := security.SandboxHookConfigFromHarness(&harness.Harness{})
	err := installHookScripts("sb", "/sandbox/x/hooks", hooks)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "copying hook")
}

func TestInstallHookScripts_ExecFailure(t *testing.T) {
	fakeOpenshellFailing(t, "exec")
	hooks := security.SandboxHookConfigFromHarness(&harness.Harness{})
	err := installHookScripts("sb", "/sandbox/x/hooks", hooks)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "copying hook scripts")
}

// TestInstallHookScripts_OneUploadWithExecutableModes pins the batched
// install: every hook script lands at hooksDir/<name> with its content and
// an executable mode, and the openshell calls do not grow with the number
// of hooks.
func TestInstallHookScripts_OneUploadWithExecutableModes(t *testing.T) {
	work := t.TempDir()
	logPath := filepath.Join(work, "openshell.log")
	store := filepath.Join(work, "store")
	fakeOpenshellPi(t, logPath, store, "/dev/null")

	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{
		Tirith: &harness.TirithConfig{FailOn: "high"},
	}}}
	hooks := security.SandboxHookConfigFromHarness(h)
	files := security.HookFiles(hooks)
	require.Greater(t, len(files), 1, "the test needs several hooks to show batching")
	require.NoError(t, installHookScripts("sb", "/sandbox/x/hooks", hooks))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	var uploads, execs int
	for line := range strings.SplitSeq(strings.TrimSpace(string(logBytes)), "\n") {
		switch {
		case strings.HasPrefix(line, "sandbox upload "):
			uploads++
		case strings.HasPrefix(line, "sandbox exec "):
			execs++
		}
	}
	assert.Equal(t, 1, uploads, "one upload for every hook script")
	assert.Equal(t, 1, execs, "one extraction for every hook script, with no chmod per script")

	for name, content := range files {
		remote := "/sandbox/x/hooks/" + name
		assert.Equal(t, content, storedUpload(t, store, remote), name)
		fi, err := os.Stat(filepath.Join(store, strings.ReplaceAll(remote, "/", "_")))
		require.NoError(t, err)
		assert.Equal(t, hookScriptMode, fi.Mode().Perm(), "%s must be executable", name)
	}
}

func TestInstallHookScripts_NoHooksStillCreatesDir(t *testing.T) {
	off := false
	hooks := security.SandboxHookConfigFromHarness(&harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{
		Tirith:                  &harness.TirithConfig{Enabled: &off},
		SSRFPreTool:             &off,
		SecretRedactPostTool:    &off,
		UnicodePostTool:         &off,
		ContextSuppressPostTool: &off,
		CanaryPreTool:           &off,
		CanaryPostTool:          &off,
	}}})
	require.Empty(t, security.HookFiles(hooks), "the test needs every hook disabled")

	logPath := filepath.Join(t.TempDir(), "openshell.log")
	fakeOpenshellBootstrap(t, logPath, filepath.Join(t.TempDir(), "unused.tar.gz"))
	require.NoError(t, installHookScripts("sb", "/sandbox/x/hooks", hooks))
	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.Contains(t, string(logBytes), "mkdir -p '/sandbox/x/hooks'")
	assert.NotContains(t, string(logBytes), "sandbox upload")

	fakeOpenshellFailing(t, "exec")
	err = installHookScripts("sb", "/sandbox/x/hooks", hooks)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating hooks dir")
}

func TestAppendHookEnv_ExecFailure(t *testing.T) {
	fakeOpenshellFailing(t, "exec")
	hooks := security.SandboxHookConfigFromHarness(&harness.Harness{})
	err := appendHookEnv("sb", hooks)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "appending hook env")
}

func TestAppendHookEnv_EgressAllowlist(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{
		SSRFEgressAllowlist: "gitlab.internal:443,other.host:8443",
	}}}
	require.NoError(t, appendHookEnv("sb", security.SandboxHookConfigFromHarness(h)))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	assert.Contains(t, log, "FULLSEND_EGRESS_ALLOWLIST=gitlab.internal:443,other.host:8443")
}

func TestAppendHookEnv_EgressAllowlistEmpty(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{}}}
	require.NoError(t, appendHookEnv("sb", security.SandboxHookConfigFromHarness(h)))

	// No egress allowlist → only tirith env is written (TIRITH_REQUIRED).
	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	assert.NotContains(t, log, "FULLSEND_EGRESS_ALLOWLIST")
}

func TestAppendHookEnv_AutoAddsForgeEgressEntry(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{}}}
	hooks := security.SandboxHookConfigFromHarness(h).WithForgeEgressEntry("gitlab.cee.redhat.com:443")
	require.NoError(t, appendHookEnv("sb", hooks))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	assert.Contains(t, log, "FULLSEND_EGRESS_ALLOWLIST=gitlab.cee.redhat.com:443")
}

func TestAppendHookEnv_MergesForgeEgressEntryWithUserAllowlist(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{
		SSRFEgressAllowlist: "registry.internal:443",
	}}}
	hooks := security.SandboxHookConfigFromHarness(h).WithForgeEgressEntry("gitlab.cee.redhat.com:443")
	require.NoError(t, appendHookEnv("sb", hooks))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	assert.Contains(t, log, "FULLSEND_EGRESS_ALLOWLIST=registry.internal:443,gitlab.cee.redhat.com:443")
}

func TestAppendHookEnv_NoForgeEgressEntryByDefault(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	// No forge egress entry → no auto-append.
	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{}}}
	require.NoError(t, appendHookEnv("sb", security.SandboxHookConfigFromHarness(h)))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	// Without a forge egress entry, only tirith env should be set.
	assert.NotContains(t, log, "FULLSEND_EGRESS_ALLOWLIST")
}

func TestAppendHookEnv_ForgeEgressEntryNonStandardPort(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "openshell.log")
	sentinelPath := filepath.Join(t.TempDir(), "unused.tar.gz")
	fakeOpenshellBootstrap(t, logPath, sentinelPath)

	h := &harness.Harness{Security: &harness.SecurityConfig{SandboxHooks: &harness.SandboxHooks{}}}
	hooks := security.SandboxHookConfigFromHarness(h).WithForgeEgressEntry("gitlab.company.com:8443")
	require.NoError(t, appendHookEnv("sb", hooks))

	logBytes, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(logBytes)
	assert.Contains(t, log, "FULLSEND_EGRESS_ALLOWLIST=gitlab.company.com:8443")
}

func TestClaudeRuntime_Bootstrap_HooksExtractFailure(t *testing.T) {
	// Agent upload happens first, so make only later steps fail: time out
	// (exit 124, the only exec failure sandbox.Exec reports) on the
	// extraction of the hook scripts archive.
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \"$*\" in *'tar -xf'*'/claude-config/hooks/'*) echo 'boom' >&2; exit 124 ;; esac\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	agentPath := filepath.Join(t.TempDir(), "agent.md")
	require.NoError(t, os.WriteFile(agentPath, []byte("---\nname: x\n---\n"), 0o644))
	in := hooksBootstrapInput{
		bootstrapInput: bootstrapInput{sandboxName: "sb", agentPath: agentPath, agentName: "x"},
		hooks:          security.SandboxHookConfigFromHarness(&harness.Harness{}),
	}
	err := ClaudeRuntime{}.Bootstrap(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "copying hook scripts")
}
