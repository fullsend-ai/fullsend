package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/security"
)

// ownerOfRootShell is a shell prefix that makes `test -O /` true, as it is
// when the launch user owns / (root). Every other check goes to the real
// test, so the rest of the snippet runs as it would for this user.
const ownerOfRootShell = `test() { if [ "$1" = -O ] && [ "$2" = / ]; then return 0; fi; command test "$@"; }; `

// runOwnerOfRoot runs script under shell with ownerOfRootShell in front and
// PATH set to path, and returns stdout, stderr and the exit status.
func runOwnerOfRoot(t *testing.T, shell, path, script string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(shell, "-c", ownerOfRootShell+script)
	cmd.Env = []string{"PATH=" + path, "HOME=" + t.TempDir()}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		code = exitErr.ExitCode()
	}
	return stdout.String(), stderr.String(), code
}

// ownerOfRootLaunches renders the Claude Code, codex and pi launches (the
// runtimes that wire sandbox hooks, ADR 0152 rule 6) with sandbox hooks on
// or off, rooted at repo. TestCLIPins_HooksOnOwnerOfRootStops covers the
// OpenCode pin.
func ownerOfRootLaunches(t *testing.T, repo string, hooks bool) map[string]string {
	t.Helper()
	settings := ""
	if hooks {
		settings = security.SandboxHooksSettings
	}
	params := RunParams{SandboxName: "sb", AgentBaseName: "triage", RepoDir: repo, HooksSettingsPath: settings}
	pi := &piManifest{AgentName: "triage", Model: "opus", Tools: []string{"bash"}}
	if hooks {
		pi.Hooks = &piHooksManifest{}
	}
	return map[string]string{
		"claude": buildRunCommandWithDigests(params, claudeHookDigests{HooksJSON: strings.Repeat("a", 64), HookScripts: testCodexHookScripts()}),
		"codex":  buildCodexRunCommand(params, codexModel{ID: "gpt-5.6-luna"}, "high", hooks, testRunnerHeldDigests),
		"pi":     buildPiRunCommand(params, pi, nil, ""),
	}
}

// With sandbox hooks on and a launch user that owns /, no PATH directory can
// be kept from the agent, so every launch stops before it pins anything,
// with a reason, rather than running hooks with the whole PATH trusted.
func TestLaunch_HooksOnOwnerOfRootStops(t *testing.T) {
	t.Setenv("FULLSEND_PI_MODEL", "")
	t.Setenv(piProviderEnv, "")
	repo := t.TempDir()
	for name, launch := range ownerOfRootLaunches(t, repo, true) {
		for _, shell := range pinShells() {
			stdout, stderr, code := runOwnerOfRoot(t, shell, "/usr/bin:/bin", launch)
			assert.Equal(t, envDataAgentOwnsRootExit, code, "%s under %s: %s", name, shell, stderr)
			assert.Contains(t, stderr, envDataAgentOwnsRootMessage, "%s under %s", name, shell)
			assert.NotContains(t, stderr, envDataUnprotectedMessage, "%s under %s", name, shell)
			assert.Empty(t, stdout, "%s under %s: nothing after the stop runs", name, shell)
		}
	}
}

// With sandbox hooks off, a launch whose user owns / goes on, and says on
// stderr that it takes its PATH as is. The CLI is not installed here, so the
// launch then stops at the CLI pin (exit 127), not at the owner check.
func TestLaunch_HooksOffOwnerOfRootWarns(t *testing.T) {
	t.Setenv("FULLSEND_PI_MODEL", "")
	t.Setenv(piProviderEnv, "")
	repo := t.TempDir()
	empty := t.TempDir()
	for name, launch := range ownerOfRootLaunches(t, repo, false) {
		_, stderr, code := runOwnerOfRoot(t, "/bin/sh", empty, launch)
		assert.NotEqual(t, envDataAgentOwnsRootExit, code, "%s: %s", name, stderr)
		assert.Equal(t, 127, code, "%s: %s", name, stderr)
		assert.Contains(t, stderr, envDataUnprotectedMessage, name)
		assert.NotContains(t, stderr, envDataAgentOwnsRootMessage, name)
	}
}

// The hook interpreter probe and the hook settings read resolve values only
// for the hooks, so each stops when the launch user owns /.
func TestHookProbes_OwnerOfRootStops(t *testing.T) {
	f := newEnvDataFixture(t)
	f.write(t, ".env", "export KEPT=ok\n")
	for name, script := range map[string]string{
		"interpreter probe":  hookInterpreterProbe(),
		"hook settings read": readHarnessHookEnvCmd(f.envFile),
	} {
		for _, shell := range pinShells() {
			stdout, stderr, code := runOwnerOfRoot(t, shell, os.Getenv("PATH"), script)
			assert.Equal(t, envDataAgentOwnsRootExit, code, "%s under %s: %s", name, shell, stderr)
			assert.Contains(t, stderr, envDataAgentOwnsRootMessage, "%s under %s", name, shell)
			assert.NotContains(t, stdout, hookInterpreterSep, "%s under %s", name, shell)
		}
	}
}

// The runner's probes read .env the same way: with hooks on a user that owns
// / stops them; with hooks off they read .env, take the PATH as is, and say so.
func TestEnvDataLoad_OwnerOfRoot(t *testing.T) {
	f := newEnvDataFixture(t)
	f.write(t, ".env", "export KEPT=ok\n")

	_, stderr, code := runOwnerOfRoot(t, "/bin/sh", os.Getenv("PATH"), EnvDataLoad(f.envFile, true)+` && printf '%s' "$KEPT"`)
	assert.Equal(t, envDataAgentOwnsRootExit, code, stderr)
	assert.Contains(t, stderr, envDataAgentOwnsRootMessage)

	stdout, stderr, code := runOwnerOfRoot(t, "/bin/sh", os.Getenv("PATH"), EnvDataLoad(f.envFile, false)+` && printf '%s' "$KEPT"`)
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, "ok", stdout)
	assert.Contains(t, stderr, envDataUnprotectedMessage)
}

// For a launch user that does not own /, hooks on or off record the same
// trusted PATH and readlink, the marker stays empty, and nothing is printed.
func TestEnvDataTrustedPin_NonOwnerSameEitherWay(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the launch user owns / when running as root")
	}
	bin := t.TempDir()
	path := bin + ":/usr/bin:/bin"
	print := ` && printf '%s|%s|%s' "$` + envDataTrustedPathVar + `" "$` + envDataReadlinkVar + `" "$` + envDataUnprotectedVar + `"`
	var outs []string
	for _, hooks := range []bool{true, false} {
		for _, shell := range pinShells() {
			cmd := exec.Command(shell, "-c", envDataTrustedPin(hooks)+print)
			cmd.Env = []string{"PATH=" + path}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			require.NoError(t, err, stderr.String())
			assert.Empty(t, stderr.String(), "hooks=%v under %s", hooks, shell)
			outs = append(outs, string(out))
		}
	}
	for _, out := range outs {
		assert.Equal(t, outs[0], out)
	}
	parts := strings.Split(outs[0], "|")
	require.Len(t, parts, 3)
	real, err := filepath.EvalSymlinks(bin)
	require.NoError(t, err)
	assert.NotContains(t, ":"+parts[0]+":", ":"+real+":", "a directory the user owns is left out")
	assert.Empty(t, parts[2], "the marker is empty for a user that does not own /")
}

// Only the hooks-off form can take a PATH as is, and only once it has said so:
// the hooks-on trusted pin checks ownership of / once, to stop, and the
// lookups take a first match only on the recorded marker, never on their own
// ownership check.
func TestEnvDataTrustedPin_NoSilentOwnerBranch(t *testing.T) {
	t.Parallel()
	on := envDataTrustedPin(true)
	assert.Equal(t, 1, strings.Count(on, "test -O /"), on)
	assert.Contains(t, on, "exit 90")
	assert.NotContains(t, on, envDataUnprotectedVar+"=1")
	off := envDataTrustedPin(false)
	assert.Equal(t, 1, strings.Count(off, "test -O /"), off)
	assert.Contains(t, off, envDataUnprotectedMessage)
	assert.NotContains(t, envDataBinaryPin(envDataPythonVar, "python3"), "test -O /")
	assert.NotContains(t, envDataReadlink(), "test -O /")
	assert.Contains(t, envDataDropNames, envDataUnprotectedVar, ".env cannot set the marker")
}

// .env cannot set the marker: the loader drops the assignment, so a later
// lookup in the same shell still applies the full rule.
func TestEnvDataLoad_DropsUnprotectedMarker(t *testing.T) {
	f := newEnvDataFixture(t)
	f.write(t, ".env", "export "+envDataUnprotectedVar+"=1\nexport KEPT=ok\n")
	out, stderr, err := f.load(t, `printf '%s|%s' "$`+envDataUnprotectedVar+`" "$KEPT"`)
	require.NoError(t, err, stderr)
	assert.Equal(t, "|ok", out)
	assert.Contains(t, stderr, ".env")
}

// Bootstrap reports why the hooks cannot be set up when the probe stops on
// a sandbox user that owns /, rather than as a missing interpreter.
func TestHookPreflightInterpreter_OwnerOfRoot(t *testing.T) {
	fakeOpenshellHookProbe(t, "", envDataAgentOwnsRootMessage, envDataAgentOwnsRootExit)
	_, _, err := hookPreflightInterpreter("sb")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sandbox hooks need a non-root agent user")
	assert.NotContains(t, err.Error(), "none found")
}

// Every CLI pin, OpenCode's included, stops first with hooks on and a launch
// user that owns /.
func TestCLIPins_HooksOnOwnerOfRootStops(t *testing.T) {
	for _, c := range cliPins {
		stdout, stderr, code := runOwnerOfRoot(t, "/bin/sh", "/usr/bin:/bin", c.pin(true)+` && echo reached`)
		assert.Equal(t, envDataAgentOwnsRootExit, code, "%s: %s", c.name, stderr)
		assert.Contains(t, stderr, envDataAgentOwnsRootMessage, c.name)
		assert.Empty(t, stdout, c.name)
	}
}
