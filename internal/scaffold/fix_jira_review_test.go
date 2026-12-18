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
	if testing.Short() {
		t.Skip("executes CLI fixtures")
	}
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
		{"space in status", `printf '%s' '{"status":"avail able"}'`, "unavailable"},
		{"trailing newline", `printf '%s' '{"status":"available\n"}'`, "unavailable"},
		{"multiline status", `printf '%s' '{"status":"available\nother=value"}'`, "unavailable"},
		{"not configured", `printf '%s' '{"status":"not_configured"}'`, "not_configured"},
		{"available", `printf '%s' '{"status":"available"}'`, "available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend"), []byte("#!/bin/sh\nif [ \"$2\" = --help ]; then exit 0; fi\n"+tc.cli+"\n"), 0o700))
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
	if testing.Short() {
		t.Skip("executes subprocess fixtures")
	}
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
			"SOURCE_REF=0123456789012345678901234567890123456789", "GH_TOKEN=fixture-token", "DOWNLOAD_OUTCOME=skipped", "SERVER_URL=https://github.example.com")
		logs, err := cmd.CombinedOutput()
		require.NoError(t, err, string(logs))
		data, err := os.ReadFile(output)
		require.NoError(t, err)
		paths = append(paths, strings.TrimSpace(strings.TrimPrefix(string(data), "source-dir=")))
	}
	assert.NotEqual(t, paths[0], paths[1])
	assert.Contains(t, steps["Build fullsend from source"].Run, `cd "${SOURCE_DIR}"`)
	assert.Contains(t, steps["Remove fullsend source checkout"].If, "always()")
	assert.Contains(t, steps["Remove fullsend source checkout"].Run, `rm -rf -- "${SOURCE_DIR}"`)
	assert.Equal(t, "clone-source", steps["Clone fullsend at ref for source build"].ID)
	assert.Equal(t, "${{ steps.clone-source.outputs.source-dir }}", steps["Build fullsend from source"].Env["SOURCE_DIR"])
}

func TestJiraPrivacyPolicyHandoffOnBothForges(t *testing.T) {
	steps := loadRootActionSteps(t)
	assert.Equal(t, "artifact-policy", steps["Allocate run artifact policy"].ID)
	for _, name := range []string{"Run fullsend", "Prepare fullsend artifacts", "Remove run artifact policy"} {
		assert.Equal(t, "${{ steps.artifact-policy.outputs.path }}", steps[name].Env["ARTIFACT_POLICY_FILE"], name)
	}
	assert.Contains(t, steps["Allocate run artifact policy"].Run, `${policy_root%/}/fullsend-artifact-policy.`)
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

func TestInstallOnlySkipsSandboxHostAndValidationSetup(t *testing.T) {
	steps := loadRootActionSteps(t)
	const guard = "inputs.agent != '__install_only__'"
	for _, name := range []string{
		"Detect sandbox host",
		"Install validation dependencies",
		"Set up Go for target repo pre-commit hooks",
	} {
		assert.Contains(t, steps[name].If, guard, "%s must not run for install-only calls", name)
	}
	// Every step that consumes the detection result is skipped with it: a
	// skipped step publishes no outputs, so these conditions are false.
	for _, name := range []string{"Install Podman", "Configure rootless Podman", "Configure OpenShell gateway", "Install OpenShell CLI"} {
		assert.Contains(t, steps[name].If, "steps.sandbox-host.outputs.", name)
	}
	// Install steps stay unconditional on the agent so install-only calls
	// still put the CLI on the PATH.
	for _, name := range []string{"Detect install method", "Print fullsend version"} {
		assert.NotContains(t, steps[name].If, "__install_only__", name)
	}
}

// preparePolicyCase runs the "Prepare fullsend artifacts" step against a fake
// fullsend CLI and returns the step's outputs, its log and the prepare-artifacts
// invocations the fake saw.
func runPrepareArtifactsStep(t *testing.T, help, policy string, prepareFails bool) (outputs, logs string, calls string) {
	t.Helper()
	steps := loadRootActionSteps(t)
	dir := t.TempDir()
	callLog := filepath.Join(dir, "calls")
	fake := `#!/bin/sh
if [ "$1" = prepare-artifacts ] && [ "$2" = --help ]; then
  case "$HELP" in
    new) echo "      --output-dir string"; echo "      --run-policy-file string"; exit 0 ;;
    old) echo "      --output-dir string"; exit 0 ;;
    *) exit 1 ;;
  esac
fi
if [ "$1" = prepare-artifacts ]; then
  echo "$*" >> "$CALL_LOG"
  [ "$PREPARE_FAILS" = 1 ] && exit 1
  echo all
  exit 0
fi
exit 1
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend"), []byte(fake), 0o700))
	policyFile := filepath.Join(dir, "policy")
	require.NoError(t, os.WriteFile(policyFile, []byte(policy), 0o600))
	outFile := filepath.Join(dir, "outputs")
	failFlag := "0"
	if prepareFails {
		failFlag = "1"
	}
	cmd := exec.Command("bash", "-c", steps["Prepare fullsend artifacts"].Run)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GITHUB_OUTPUT="+outFile, "GITHUB_WORKSPACE="+dir, "RUNNER_TEMP="+dir, "FULLSEND_DIR="+dir,
		"ARTIFACT_POLICY_FILE="+policyFile, "HELP="+help, "CALL_LOG="+callLog, "PREPARE_FAILS="+failFlag)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	data, err := os.ReadFile(outFile)
	require.NoError(t, err)
	called, _ := os.ReadFile(callLog)
	return string(data), string(out), string(called)
}

func TestPrepareArtifactsStepCLICompatibility(t *testing.T) {
	if testing.Short() {
		t.Skip("executes subprocess fixtures")
	}
	const policy = `{"version":1,"content":"metadata","jira_access":true}`
	for _, tc := range []struct {
		name, help, policy string
		prepareFails       bool
		level              string
		wantFlag           bool
		wantCalled         bool
		warning            string
	}{
		{"current CLI with recorded policy", "new", policy, false, "all", true, true, ""},
		{"older CLI records no policy", "old", "", false, "all", false, true, ""},
		{"policy recorded but CLI cannot read it", "old", policy, false, "unresolved", false, false, "fullsend version mismatch"},
		{"current CLI, startup failed before policy", "new", "", true, "unresolved", true, true, "stopped before it recorded its artifact policy"}, {"current CLI, invalid policy", "new", policy, true, "unresolved", true, true, "could not be resolved"},
		{"CLI predates prepare-artifacts", "", "", true, "unresolved", false, true, "predates prepare-artifacts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outputs, logs, calls := runPrepareArtifactsStep(t, tc.help, tc.policy, tc.prepareFails)
			assert.Contains(t, outputs, "level="+tc.level+"\n")
			assert.Equal(t, tc.wantFlag, strings.Contains(calls, "--run-policy-file"), calls)
			assert.Equal(t, tc.wantCalled, calls != "", "prepare-artifacts invocation: %q", calls)
			if tc.warning == "" {
				assert.NotContains(t, logs, "::warning::")
			} else {
				assert.Contains(t, logs, "::warning::")
				assert.Contains(t, logs, tc.warning)
			}
		})
	}
}

// runGitLabPrepareArtifactsBlock runs the job script's prepare-artifacts block
// against a fake fullsend CLI. It returns the block's stdout, stderr, the
// prepare-artifacts invocations the fake saw, and whether the artifact
// directory still exists afterwards.
func runGitLabPrepareArtifactsBlock(t *testing.T, help, policy string, prepareFails bool) (stdout, stderr, calls string, dirKept bool) {
	t.Helper()
	script := gitlabPerRepoText(t, gitlabRunAgentJobScriptPath)
	start := strings.Index(script, "_FS_PREPARE_POLICY_ARGS=()")
	end := strings.Index(script, "# The EXIT trap removes the event files")
	require.Greater(t, start, 0)
	require.Greater(t, end, start)
	block := script[start:end]

	dir := t.TempDir()
	callLog := filepath.Join(dir, "calls")
	fake := `#!/bin/sh
if [ "$1" = prepare-artifacts ] && [ "$2" = --help ]; then
  case "$HELP" in
    new) echo "      --output-dir string"; echo "      --run-policy-file string"; exit 0 ;;
    old) echo "      --output-dir string"; exit 0 ;;
    *) exit 1 ;;
  esac
fi
if [ "$1" = prepare-artifacts ]; then
  echo "$*" >> "$CALL_LOG"
  [ "$PREPARE_FAILS" = 1 ] && exit 1
  mkdir -p "$CI_PROJECT_DIR/fullsend-artifact"
  echo all
  exit 0
fi
exit 1
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend"), []byte(fake), 0o700))
	policyFile := filepath.Join(dir, "policy")
	require.NoError(t, os.WriteFile(policyFile, []byte(policy), 0o600))
	failFlag := "0"
	if prepareFails {
		failFlag = "1"
	}
	// The job script runs under set -euo pipefail with these variables set.
	prelude := "set -euo pipefail\n_FS_RUN_EVENT_ARGS=()\n_FS_ARTIFACT_DIR=\"${CI_PROJECT_DIR}/fullsend-artifact\"\n"
	cmd := exec.Command("bash", "-c", prelude+block)
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CI_PROJECT_DIR="+dir, "_FS_ARTIFACT_POLICY_FILE="+policyFile,
		"HELP="+help, "CALL_LOG="+callLog, "PREPARE_FAILS="+failFlag)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	require.NoError(t, cmd.Run(), errOut.String())
	called, _ := os.ReadFile(callLog)
	_, statErr := os.Stat(filepath.Join(dir, "fullsend-artifact"))
	return out.String(), errOut.String(), string(called), statErr == nil
}

func TestGitLabPrepareArtifactsCLICompatibility(t *testing.T) {
	if testing.Short() {
		t.Skip("executes CLI fixtures")
	}
	const policy = `{"version":1,"content":"metadata","jira_access":true}`
	for _, tc := range []struct {
		name, help, policy string
		prepareFails       bool
		wantFlag           bool
		wantCalled         bool
		wantArtifact       bool
		warning            string
	}{
		{"current CLI with recorded policy", "new", policy, false, true, true, true, ""},
		{"older CLI records no policy", "old", "", false, false, true, true, ""},
		{"policy recorded but CLI cannot read it", "old", policy, false, false, false, false, "fullsend version mismatch"},
		{"current CLI, startup failed before policy", "new", "", true, true, true, false, "stopped before it recorded its artifact policy"},
		{"current CLI, invalid policy", "new", policy, true, true, true, false, "could not be resolved"},
		{"CLI predates prepare-artifacts", "", "", true, false, true, false, "predates prepare-artifacts"},
		{"CLI predates prepare-artifacts with a recorded policy", "", policy, false, false, false, false, "fullsend version mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, calls, kept := runGitLabPrepareArtifactsBlock(t, tc.help, tc.policy, tc.prepareFails)
			assert.Equal(t, tc.wantFlag, strings.Contains(calls, "--run-policy-file"), calls)
			assert.Equal(t, tc.wantCalled, calls != "", "prepare-artifacts invocation: %q", calls)
			assert.Equal(t, tc.wantArtifact, kept, "artifact directory presence")
			if tc.warning == "" {
				assert.NotContains(t, stderr, "WARNING")
				assert.Contains(t, stdout, "Run artifact content level: all")
			} else {
				assert.Contains(t, stderr, "WARNING")
				assert.Contains(t, stderr, tc.warning)
			}
		})
	}
}

func TestFixJiraLookupOptionalSetupContract(t *testing.T) {
	var workflow struct {
		Jobs map[string]struct {
			Env   map[string]string `yaml:"env"`
			Steps []struct {
				Name     string            `yaml:"name"`
				ID       string            `yaml:"id"`
				If       string            `yaml:"if"`
				Continue bool              `yaml:"continue-on-error"`
				With     map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t), &workflow))
	job := workflow.Jobs["fix"]
	assert.Equal(t, "${{ secrets.FULLSEND_JIRA_TOKEN != '' || (secrets.FULLSEND_JIRA_CLIENT_ID != '' && secrets.FULLSEND_JIRA_CLIENT_SECRET != '') }}", job.Env["FIX_JIRA_CONFIGURED"])
	var installerVersion, runVersion string
	for _, step := range job.Steps {
		switch step.Name {
		case "Install Fullsend for Jira origin lookup":
			assert.Equal(t, "jira-install", step.ID)
			assert.Equal(t, "env.FIX_JIRA_CONFIGURED == 'true'", step.If)
			assert.True(t, step.Continue, "optional lookup setup must not abort the fix")
			installerVersion = step.With["version"]
		case "Resolve fix Jira origin":
			assert.Equal(t, "env.FIX_JIRA_CONFIGURED == 'true' && steps.jira-install.outcome == 'success'", step.If)
		case "Run fix agent":
			runVersion = step.With["version"]
		}
	}
	require.NotEmpty(t, installerVersion)
	assert.Equal(t, installerVersion, runVersion, "the real run must reuse the same pinned CLI")
}
