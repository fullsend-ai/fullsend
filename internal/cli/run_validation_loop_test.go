package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/artifacts"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/telemetry"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// useFakeOpenshellRepoDownload installs the providers stub behind a wrapper
// that answers `openshell sandbox download`, so a runAgent test reaches the
// validation loop through the real SafeDownload. policy is the shell body run
// for each repository download with $dest set to the local destination and $n
// set to the 1-based repository download count; it exits non-zero to fail the
// download. When outputFile is set, the first output listing reports it and
// its download returns fixed content. The returned function reports how many
// repository downloads happened.
func useFakeOpenshellRepoDownload(t *testing.T, policy, outputFile string) func() int {
	t.Helper()
	return useFakeOpenshellRepoDownloadWithOutput(t, policy, outputFile, "iteration output\n")
}

func useFakeOpenshellRepoDownloadWithOutput(t *testing.T, policy, outputFile, outputBody string) func() int {
	t.Helper()
	t.Setenv("GITHUB_ACTIONS", "false")
	// Keep ambient run overrides from changing the fixture's runtime or
	// starting a mint or OIDC exchange.
	for _, k := range []string{"FULLSEND_RUNTIME", "FULLSEND_MINT_URL", "FULLSEND_GCP_OIDC_URL"} {
		t.Setenv(k, "")
	}
	neutralizeAgentsRepoFallback(t)
	// ImportProfileVerified keeps its per-id content cache under os.TempDir().
	t.Setenv("TMPDIR", t.TempDir())

	base, err := filepath.Abs(filepath.Join("testdata", "providers-stub", "openshell"))
	require.NoError(t, err)
	baseScript, err := os.ReadFile(base)
	require.NoError(t, err)

	stubDir := t.TempDir()
	basePath := filepath.Join(stubDir, "openshell-base")
	require.NoError(t, os.WriteFile(basePath, baseScript, 0o755))
	countPath := filepath.Join(stubDir, "downloads")

	var outputArm, execArm string
	if outputFile != "" {
		quotedOutput := shellQuoteForTest(outputFile)
		listCountPath := filepath.Join(stubDir, "output-listings")
		outputArm = "    case \"$4\" in\n" +
			"      " + quotedOutput + ") printf '%s' " + shellQuoteForTest(outputBody) + " > \"$dest/$(basename \"$4\")\"; exit 0 ;;\n" +
			"    esac\n"
		execArm = "  'sandbox exec')\n" +
			"    case \"$*\" in\n" +
			"      *\"/output -type f\"*)\n" +
			"        f=$(( $(cat " + shellQuoteForTest(listCountPath) + " 2>/dev/null || echo 0) + 1 ))\n" +
			"        echo \"$f\" > " + shellQuoteForTest(listCountPath) + "\n" +
			"        if [ \"$f\" -eq 1 ]; then printf '%s\\n' " + quotedOutput + "; fi\n" +
			"        exit 0 ;;\n" +
			"    esac\n" +
			"    exec " + shellQuoteForTest(basePath) + " \"$@\" ;;\n"
	}

	script := "#!/bin/sh\n" +
		"case \"$1 $2\" in\n" +
		"  'sandbox download')\n" +
		"    dest=\"$5\"\n" +
		"    mkdir -p \"$dest\"\n" +
		"    case \"$4\" in */.security/) exit 0 ;; esac\n" +
		outputArm +
		"    n=$(( $(cat " + shellQuoteForTest(countPath) + " 2>/dev/null || echo 0) + 1 ))\n" +
		"    echo \"$n\" > " + shellQuoteForTest(countPath) + "\n" +
		policy + "\n" +
		"    exit 0 ;;\n" +
		execArm +
		"esac\n" +
		"exec " + shellQuoteForTest(basePath) + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	return func() int {
		data, err := os.ReadFile(countPath)
		if err != nil {
			return 0
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			return 0
		}
		return n
	}
}

// writeValidationLoopFullsendDir writes a minimal runnable harness whose
// validation loop runs script and whose post_script runs postScript when set.
func writeValidationLoopFullsendDir(t *testing.T, script, postScript string, maxIterations int, feedbackMode string) string {
	t.Helper()
	dir := t.TempDir()
	writePolicyFixture(t, dir)

	validation := "validation_loop:\n  script: scripts/validate.sh\n  max_iterations: " +
		strconv.Itoa(maxIterations) + "\n"
	if feedbackMode != "" {
		validation += "  feedback_mode: " + feedbackMode + "\n"
	}
	harness := "agent: agents/code.md\nrole: test\npolicy: policies/base.yaml\n" +
		"security:\n  enabled: false\n"
	if postScript != "" {
		harness += "post_script: scripts/post.sh\n"
	}
	files := map[string]string{
		"agents/code.md":                  "You are a coding agent.",
		"behaviour/current-scenario.yaml": "ops:\n  - op: wait\n    args: '1'\n",
		"config.yaml":                     "runtime: dummy\nagents:\n  - harness/code.yaml\n",
		"harness/code.yaml":               harness + validation,
	}
	if postScript != "" {
		files["scripts/post.sh"] = postScript
	}
	for path, content := range files {
		file := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
	}
	scriptPath := filepath.Join(dir, "scripts", "validate.sh")
	require.NoError(t, os.MkdirAll(filepath.Dir(scriptPath), 0o755))
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o755))
	if postScript != "" {
		require.NoError(t, os.Chmod(filepath.Join(dir, "scripts", "post.sh"), 0o755))
	}
	return dir
}

// runValidationLoopAgent runs the agent in a fake OpenShell sandbox and returns
// its console output.
func runValidationLoopAgent(t *testing.T, dir, outputBase, repoDir string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := runAgent(context.Background(), "code", dir, outputBase, repoDir, fakeSandboxBinary(t),
		nil, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50},
		statusOpts{}, ui.New(&out), false, runOverrideFlags{})
	return out.String(), err
}

// onlyTelemetryFile returns the single run-telemetry.jsonl under outputBase.
func onlyTelemetryFile(t *testing.T, outputBase string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(outputBase, "*", telemetry.TelemetryFile))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	return matches[0]
}

const passingValidationScript = "#!/bin/sh\nexit 0\n"

// TestRunAgentValidationLoop_RejectedRepositoryFeedsNextIteration drives the
// real validation loop: SafeDownload rejects the first download, the next
// iteration gets fixed trusted feedback, returns a valid checkout, and
// validation passes.
func TestRunAgentValidationLoop_RejectedRepositoryFeedsNextIteration(t *testing.T) {
	for _, k := range []string{"OTEL_SDK_DISABLED", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		t.Setenv(k, "")
	}
	t.Setenv(telemetry.ContentCaptureEnvVar, "true")

	repoDir := newShallowTestRepo(t)
	downloads := useFakeOpenshellRepoDownload(t,
		"if [ \"$n\" -eq 1 ]; then : > \"$dest/.git\"; else cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/; fi", "")
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, "", 2, "append")
	outputBase := t.TempDir()

	out, err := runValidationLoopAgent(t, dir, outputBase, repoDir)
	require.NoError(t, err)
	assert.Equal(t, 2, downloads(), "one rejected download, then one valid checkout")
	assert.Contains(t, out, "Iteration 2 of 2")
	assert.Contains(t, out, "Repository validation failed; retrying with validation feedback")
	assert.Contains(t, out, "Injecting validation feedback into agent prompt")
	assert.Contains(t, out, "Validation passed")

	feedback, readErr := os.ReadFile(filepath.Join(outputBase, mustRunDir(t, outputBase), "iteration-1", validationFeedbackFile))
	require.NoError(t, readErr)
	assert.Contains(t, string(feedback), "real root .git directory",
		"the audit artifact carries the rejection feedback")
	assert.Contains(t, string(feedback), "preserving existing work")

	raw, readErr := os.ReadFile(onlyTelemetryFile(t, outputBase))
	require.NoError(t, readErr)
	assert.Contains(t, string(raw), "one or more repository requirements were not met",
		"the rejection feedback reaches the next agent prompt")
	assert.Contains(t, string(raw), "plain directory is supported")
	assert.Contains(t, string(raw), "commondir or alternate object stores")
	assert.Contains(t, string(raw), "preserving existing work")
	assert.NotContains(t, string(raw), "is not a real directory",
		"the sandbox-provided error must not be injected into the prompt")
}

// TestRunAgentValidationLoop_CheckoutValidationFailureFeedsGenericFeedback
// covers a validation failure that is not a classified rejection: the first
// download loses .git/HEAD, the next iteration gets the generic feedback and a
// valid checkout, and validation passes.
func TestRunAgentValidationLoop_CheckoutValidationFailureFeedsGenericFeedback(t *testing.T) {
	for _, k := range []string{"OTEL_SDK_DISABLED", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		t.Setenv(k, "")
	}
	t.Setenv(telemetry.ContentCaptureEnvVar, "true")

	repoDir := newShallowTestRepo(t)
	downloads := useFakeOpenshellRepoDownload(t,
		"if [ \"$n\" -eq 1 ]; then cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/ && /bin/rm \"$dest/.git/HEAD\"; else cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/; fi", "")
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, "", 2, "append")
	outputBase := t.TempDir()

	out, err := runValidationLoopAgent(t, dir, outputBase, repoDir)
	require.NoError(t, err)
	assert.Equal(t, 2, downloads(), "one invalid checkout, then one valid checkout")
	assert.Contains(t, out, "Iteration 2 of 2")
	assert.Contains(t, out, "Repository validation failed; retrying with validation feedback")
	assert.Contains(t, out, "Injecting validation feedback into agent prompt")
	assert.Contains(t, out, "Validation passed")

	raw, readErr := os.ReadFile(onlyTelemetryFile(t, outputBase))
	require.NoError(t, readErr)
	assert.Contains(t, string(raw), "The checkout may be invalid",
		"the ambiguous-failure feedback reaches the next agent prompt")
	assert.Contains(t, string(raw), "Git, the runner, or the filesystem may have failed")
	assert.NotContains(t, string(raw), "not a gitdir",
		"the sandbox-provided error must not be injected into the prompt")
}

// TestRunAgentValidationLoop_CheckoutValidationFailureRetriesWithoutFeedback
// proves an ambiguous Git validation failure keeps retrying without feedback.
func TestRunAgentValidationLoop_CheckoutValidationFailureRetriesWithoutFeedback(t *testing.T) {
	repoDir := newShallowTestRepo(t)
	downloads := useFakeOpenshellRepoDownload(t,
		"if [ \"$n\" -eq 1 ]; then cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/ && /bin/rm \"$dest/.git/HEAD\"; else cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/; fi", "")
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, "", 2, "")
	outputBase := t.TempDir()

	out, err := runValidationLoopAgent(t, dir, outputBase, repoDir)
	require.NoError(t, err)
	assert.Equal(t, 2, downloads(), "the ambiguous failure retries the next iteration")
	assert.Contains(t, out, "Iteration 2 of 2")
	assert.NotContains(t, out, "Injecting validation feedback into agent prompt")
	_, statErr := os.Stat(filepath.Join(outputBase, mustRunDir(t, outputBase), "iteration-1", validationFeedbackFile))
	assert.True(t, os.IsNotExist(statErr), "no feedback artifact is written without append")
	assert.Contains(t, out, "Validation passed")
}

// TestRunAgentValidationLoop_GitTimeoutRetriesWithoutFeedback covers a native
// Git query that exceeds its deadline: the first checkout is not validated, the
// next iteration retries and validates.
func TestRunAgentValidationLoop_GitTimeoutRetriesWithoutFeedback(t *testing.T) {
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	delayed := filepath.Join(t.TempDir(), "delayed")
	stubDir := t.TempDir()
	stub := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *rev-parse*--resolve-git-dir*.fullsend-safe-download-*)\n" +
		"    if [ ! -f " + shellQuoteForTest(delayed) + " ]; then\n" +
		"      : > " + shellQuoteForTest(delayed) + "\n" +
		"      exec /bin/sleep 10\n" +
		"    fi ;;\n" +
		"esac\n" +
		"exec " + shellQuoteForTest(realGit) + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(stubDir, "git"), []byte(stub), 0o755))

	repoDir := newShallowTestRepo(t)
	downloads := useFakeOpenshellRepoDownload(t,
		"cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/", "")
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, "", 2, "")

	out, err := runValidationLoopAgent(t, dir, t.TempDir(), repoDir)
	require.NoError(t, err)
	require.FileExists(t, delayed, "the first staging Git query must have been delayed")
	assert.Equal(t, 2, downloads(), "a published first checkout would have validated and ended the loop")
	assert.Contains(t, out, "context deadline exceeded")
	assert.Contains(t, out, "Iteration 2 of 2")
	assert.NotContains(t, out, "Injecting validation feedback into agent prompt")
	assert.Contains(t, out, "Validation passed")
}

// TestRunAgentValidationLoop_RejectedRepositoryWithoutFeedbackStops proves a
// directly detected malformed repository stops the retry loop without feedback,
// and the post-loop sweep still validates the output.
func TestRunAgentValidationLoop_RejectedRepositoryWithoutFeedbackStops(t *testing.T) {
	repoDir := newShallowTestRepo(t)
	downloads := useFakeOpenshellRepoDownload(t, ": > \"$dest/.git\"", "")
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, "", 2, "")

	out, err := runValidationLoopAgent(t, dir, t.TempDir(), repoDir)
	require.NoError(t, err, "the post-loop sweep still validates the iteration output")
	assert.Equal(t, 1, downloads(), "no second agent iteration runs")
	assert.NotContains(t, out, "Iteration 2 of 2")
	assert.Contains(t, out, "Repository output rejected; stopping agent retries")
	assert.Contains(t, out, "Post-loop validation (iteration 1)")
}

// TestRunAgentValidationLoop_ReftableHeadRejectionStopsWithoutFeedback: a
// directory .git/HEAD fails the sanitizer before Git runs.
func TestRunAgentValidationLoop_ReftableHeadRejectionStopsWithoutFeedback(t *testing.T) {
	repoDir := newShallowTestRepo(t)
	downloads := useFakeOpenshellRepoDownload(t,
		"mkdir -p \"$dest/.git/reftable\" \"$dest/.git/HEAD\"", "")
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, "", 2, "")

	out, err := runValidationLoopAgent(t, dir, t.TempDir(), repoDir)
	require.NoError(t, err, "the post-loop sweep still validates the iteration output")
	assert.Equal(t, 1, downloads(), "no second agent iteration runs")
	assert.NotContains(t, out, "Iteration 2 of 2")
	assert.Contains(t, out, "Repository output rejected; stopping agent retries")
	assert.Contains(t, out, "Post-loop validation (iteration 1)")
}

// TestRunAgentValidationLoop_RejectedRepositoryOnFinalIterationKeepsSweep
// proves the last configured iteration reports the stop truthfully instead of
// promising a feedback retry, and the post-loop sweep still runs.
func TestRunAgentValidationLoop_RejectedRepositoryOnFinalIterationKeepsSweep(t *testing.T) {
	repoDir := newShallowTestRepo(t)
	downloads := useFakeOpenshellRepoDownload(t, ": > \"$dest/.git\"", "")
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, "", 1, "append")

	out, err := runValidationLoopAgent(t, dir, t.TempDir(), repoDir)
	require.NoError(t, err, "the post-loop sweep still validates the iteration output")
	assert.Equal(t, 1, downloads())
	assert.NotContains(t, out, "retrying with validation feedback",
		"no iteration remains to receive the feedback")
	assert.Contains(t, out, "no iterations remain")
	assert.Contains(t, out, "Post-loop validation (iteration 1)")
}

// TestRunAgentValidationLoop_TransientExtractionFailureRetries proves an
// ordinary extraction failure keeps the existing retry behavior: the next
// iteration runs the agent again and can pass.
func TestRunAgentValidationLoop_TransientExtractionFailureRetries(t *testing.T) {
	repoDir := newShallowTestRepo(t)
	// SafeDownload attempts the download twice per iteration; both must fail
	// before the iteration is skipped.
	downloads := useFakeOpenshellRepoDownload(t,
		"if [ \"$n\" -le 2 ]; then exit 1; fi; cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/", "")
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, "", 2, "")

	out, err := runValidationLoopAgent(t, dir, t.TempDir(), repoDir)
	require.NoError(t, err)
	assert.Equal(t, 3, downloads(), "two failed attempts, then the retry succeeds")
	assert.Contains(t, out, "Failed to extract target repo (cleaning up)")
	assert.Contains(t, out, "Iteration 2 of 2")
	assert.Contains(t, out, "Validation passed")
}

// TestRunAgentValidationLoop_RejectedIterationKeepsEarlierOutputForSweep
// proves a classified rejection on a later iteration leaves an earlier
// iteration's extracted output intact: the output-only sweep validates it with
// an empty TARGET_REPO_DIR, and the post-script gets an empty REPO_DIR.
func TestRunAgentValidationLoop_RejectedIterationKeepsEarlierOutputForSweep(t *testing.T) {
	repoDir := newShallowTestRepo(t)
	remoteOutput := "/sandbox/workspace/output/marker.txt"
	// Iteration 1 returns a valid checkout; iteration 2 is rejected.
	downloads := useFakeOpenshellRepoDownload(t,
		"if [ \"$n\" -eq 2 ]; then : > \"$dest/.git\"; else cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/; fi",
		remoteOutput)

	outputBase := t.TempDir()
	records := filepath.Join(t.TempDir(), "validation-records")
	postRecords := filepath.Join(t.TempDir(), "post-records")
	validation := fmt.Sprintf(`#!/bin/sh
marker=no
[ -f output/marker.txt ] && marker=yes
printf '%%s|%%s|%%s\n' "$PWD" "$TARGET_REPO_DIR" "$marker" >> %s
if [ "$marker" = yes ] && [ -n "$TARGET_REPO_DIR" ]; then exit 1; fi
[ "$marker" = yes ]
`, shellQuoteForTest(records))
	postScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s|%%s\\n' \"$REPO_DIR\" \"$FULLSEND_VALIDATED_ITERATION_DIR\" >> %s\n",
		shellQuoteForTest(postRecords))
	dir := writeValidationLoopFullsendDir(t, validation, postScript, 2, "")

	out, err := runValidationLoopAgent(t, dir, outputBase, repoDir)
	require.NoError(t, err)
	assert.Equal(t, 2, downloads(), "one repository download per iteration")

	runDir := filepath.Join(outputBase, mustRunDir(t, outputBase))
	marker := filepath.Join(runDir, "iteration-1", "output", "marker.txt")
	data, readErr := os.ReadFile(marker)
	require.NoError(t, readErr, "the earlier iteration's extracted output must survive the rejected iteration")
	assert.Equal(t, "iteration output\n", string(data))

	inlineSawOutput, sweepSawOutput := false, false
	for _, line := range readLines(t, records) {
		parts := strings.Split(line, "|")
		require.Len(t, parts, 3)
		if parts[2] != "yes" {
			assert.Empty(t, parts[1], "an output-less sweep run gets an empty TARGET_REPO_DIR")
			continue
		}
		if parts[1] == "" {
			sweepSawOutput = true
		} else {
			inlineSawOutput = true
		}
	}
	assert.True(t, inlineSawOutput, "the inline run sees the extracted output")
	assert.True(t, sweepSawOutput, "the output-only sweep sees it with an empty TARGET_REPO_DIR")

	post := readLines(t, postRecords)
	require.Len(t, post, 1)
	fields := strings.Split(post[0], "|")
	require.Len(t, fields, 2)
	assert.Empty(t, fields[0], "the post-script gets an empty REPO_DIR for a non-final validated iteration")
	assert.Equal(t, filepath.Join(runDir, "iteration-1", "output"), fields[1])
	assert.Contains(t, out, "Validation passed (iteration 1)")
}

func TestRunAgent_OpenShellLogOrdering(t *testing.T) {
	repo := newShallowTestRepo(t)
	milestone := filepath.Join(t.TempDir(), "validated")
	calls := filepath.Join(t.TempDir(), "log-calls")
	useFakeOpenshellRepoDownload(t, "cp -R "+shellQuoteForTest(repo)+"/. \"$dest\"/", "")
	base, err := exec.LookPath("openshell")
	require.NoError(t, err)
	wrapDir := t.TempDir()
	const fixture = "ghp_FAKEtesttoken000000000000000000000000"
	wrapper := fmt.Sprintf(`#!/bin/sh
if [ "$1" = logs ]; then
  printf '%%s\n' "$4" >> %s
  if [ -f %s ]; then
    printf '%%s\n' %s
  else
    printf 'before validation\n'
  fi
  exit 0
fi
exec %s "$@"
`, shellQuoteForTest(calls), shellQuoteForTest(milestone), shellQuoteForTest("after validation: "+fixture), shellQuoteForTest(base))
	require.NoError(t, os.WriteFile(filepath.Join(wrapDir, "openshell"), []byte(wrapper), 0o755))
	t.Setenv("PATH", wrapDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	snapshot := newSnapshotTestDir(t)
	t.Setenv(artifacts.ScanSnapshotEnv, snapshot)
	validation := fmt.Sprintf("#!/bin/sh\nset -eu\ntest -z \"${FULLSEND_ARTIFACT_SCAN_SNAPSHOT_DIR+x}\"\n: > %s\nmkdir -p output\nprintf 'before' > output/note.txt\n", shellQuoteForTest(milestone))
	post := `#!/bin/sh
set -eu
test -z "${FULLSEND_ARTIFACT_SCAN_SNAPSHOT_DIR+x}"
printf 'after' > iteration-1/output/note.txt
printf 'new' > post-script.txt
`
	dir := writeValidationLoopFullsendDir(t, validation, post, 1, "")
	enableValidationLoopSecurity(t, dir)
	outputBase := t.TempDir()
	// An env file cannot change the wrapper's handoff or put it back into
	// the child environments checked by the validation and post-scripts.
	other := newSnapshotTestDir(t)
	envFile := filepath.Join(t.TempDir(), "fixture.env")
	require.NoError(t, os.WriteFile(envFile, []byte(artifacts.ScanSnapshotEnv+"="+other+"\n"), 0o600))
	err = runAgent(context.Background(), "code", dir, outputBase, repo, fakeSandboxBinary(t),
		[]string{envFile}, false, "", "github", "", resolveFlags{maxDepth: 10, maxResources: 50},
		statusOpts{}, ui.New(io.Discard), false, runOverrideFlags{})
	require.NoError(t, err)
	runDir := filepath.Join(outputBase, mustRunDir(t, outputBase))
	assert.Equal(t, []string{"sandbox", "gateway"}, readLines(t, calls))
	for _, name := range []string{"openshell-sandbox.log", "openshell-gateway.log"} {
		log, err := os.ReadFile(filepath.Join(runDir, "logs", name))
		require.NoError(t, err)
		assert.Contains(t, string(log), "after validation")
		assert.NotContains(t, string(log), fixture)
	}
	dest := t.TempDir()
	level, _, err := runPrepareCmdStderr(t, "--output-dir", outputBase, "--artifact-dir", dest, "--fullsend-dir", dir, "--scan-snapshot-dir", snapshot)
	require.NoError(t, err)
	assert.Equal(t, "all", level)
	entries, err := os.ReadDir(other)
	require.NoError(t, err)
	assert.Empty(t, entries)
	staged := filepath.Join(dest, filepath.Base(runDir))
	assert.NoFileExists(t, filepath.Join(staged, "post-script.txt"))
	assert.FileExists(t, filepath.Join(runDir, "post-script.txt"))
	for path, want := range map[string]string{runDir: "after", staged: "before"} {
		got, err := os.ReadFile(filepath.Join(path, "iteration-1", "output", "note.txt"))
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
}

func TestRunAgent_DeniedArtifactScanSnapshot(t *testing.T) {
	for _, name := range []string{"broken audit chain", "snapshot initialization fails"} {
		t.Run(name, func(t *testing.T) {
			repo := newShallowTestRepo(t)
			useFakeOpenshellRepoDownload(t, "cp -R "+shellQuoteForTest(repo)+"/. \"$dest\"/", "")
			snapshot := newSnapshotTestDir(t)
			validation := passingValidationScript
			if name == "broken audit chain" {
				fixture := t.TempDir()
				writeAuditChain(t, fixture, true)
				validation = fmt.Sprintf("#!/bin/sh\nset -eu\nmkdir -p ../security\ncp %s ../security/findings.jsonl\n", shellQuoteForTest(filepath.Join(fixture, "security", "findings.jsonl")))
			} else {
				snapshot = filepath.Join(snapshot, "missing")
			}
			t.Setenv(artifacts.ScanSnapshotEnv, snapshot)
			dir := writeValidationLoopFullsendDir(t, validation, "", 1, "")
			enableValidationLoopSecurity(t, dir)
			outputBase, dest := t.TempDir(), t.TempDir()
			out, err := runValidationLoopAgent(t, dir, outputBase, repo)
			if name == "broken audit chain" {
				if err == nil || !strings.Contains(err.Error(), "audit log collection or integrity check failed") {
					t.Fatalf("run error = %v, want failed audit verification", err)
				}
			} else if err != nil || !strings.Contains(out, "Could not initialize the artifact snapshot") {
				t.Fatalf("run error = %v, want successful run with snapshot warning; output: %s", err, out)
			}
			if err := os.WriteFile(filepath.Join(dest, "stale.txt"), []byte("previous job"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := artifacts.PrepareScanSnapshot(outputBase, dest, snapshot); !errors.Is(err, artifacts.ErrMissingScanSnapshot) {
				t.Errorf("PrepareScanSnapshot error = %v, want %v", err, artifacts.ErrMissingScanSnapshot)
			}
			staged, err := os.ReadDir(dest)
			if err != nil || len(staged) != 0 {
				t.Errorf("denied staging left %v, err = %v; want empty directory", staged, err)
			}
		})
	}
}

func TestRunAgent_OutputScanFailureLog(t *testing.T) {
	if testing.Short() {
		t.Skip("exercises the production size cap")
	}
	const filename = "private-fixture-filename.txt"
	for _, verbosity := range []string{"full", "quiet"} {
		t.Run(verbosity, func(t *testing.T) {
			repo := newShallowTestRepo(t)
			useFakeOpenshellRepoDownload(t, "cp -R "+shellQuoteForTest(repo)+"/. \"$dest\"/", "")
			validate := fmt.Sprintf("#!/bin/sh\nset -eu\nmkdir -p output\ndd if=/dev/zero of=output/%s bs=1 count=1 seek=%d 2>/dev/null\n", filename, artifacts.MaxOutputFileBytes)
			dir := writeValidationLoopFullsendDir(t, validate, "", 1, "")
			enableValidationLoopSecurity(t, dir)
			if verbosity == "quiet" {
				cfgPath := filepath.Join(dir, "config.yaml")
				cfg, err := os.ReadFile(cfgPath)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(cfgPath, append(cfg, []byte("progress:\n  verbosity: quiet\n")...), 0o600))
			}
			out, err := runValidationLoopAgent(t, dir, t.TempDir(), repo)
			require.ErrorIs(t, err, artifacts.ErrOutputFileTooLarge)
			assert.Contains(t, out, "Output scan failed")
			assert.NotContains(t, out, filename)
			assert.NotContains(t, err.Error(), filename)
			if verbosity == "full" {
				assert.Contains(t, err.Error(), "1 file(s) could not be scanned")
			}
			var scanErr *outputScanError
			require.ErrorAs(t, err, &scanErr)
			assert.Contains(t, scanErr.Error(), filename)
		})
	}
}

func TestRunAgent_MetadataWithoutScan(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failPreScript bool
	}{
		{name: "security disabled"},
		{name: "pre-script fails before scan", failPreScript: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{"OTEL_SDK_DISABLED", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
				t.Setenv(key, "")
			}
			repo := newShallowTestRepo(t)
			useFakeOpenshellRepoDownload(t, "cp -R "+shellQuoteForTest(repo)+"/. \"$dest\"/", "")
			dir := writeValidationLoopFullsendDir(t, passingValidationScript, "", 1, "")
			if tc.failPreScript {
				enableValidationLoopSecurity(t, dir)
				harnessPath := filepath.Join(dir, "harness", "code.yaml")
				harness, err := os.ReadFile(harnessPath)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(harnessPath, append(harness, []byte("pre_script: scripts/pre.sh\n")...), 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "scripts", "pre.sh"), []byte("#!/bin/sh\nexit 2\n"), 0o755))
			}
			snapshot := newSnapshotTestDir(t)
			t.Setenv(artifacts.ScanSnapshotEnv, snapshot)
			out, dest := t.TempDir(), t.TempDir()
			log, err := runValidationLoopAgent(t, dir, out, repo)
			if tc.failPreScript {
				require.ErrorContains(t, err, "pre-script")
			} else {
				require.NoError(t, err)
			}
			assert.NotContains(t, log, "Running post-agent output scan")
			level, log, err := runPrepareCmdStderr(t, "--output-dir", out, "--artifact-dir", dest, "--fullsend-dir", dir, "--scan-snapshot-dir", snapshot)
			require.NoError(t, err)
			assert.Equal(t, "metadata", level)
			assert.Contains(t, log, "staging metadata only")
			assert.FileExists(t, filepath.Join(dest, mustRunDir(t, out), telemetry.TelemetryFile))
		})
	}
}

func enableValidationLoopSecurity(t *testing.T, dir string) {
	t.Helper()
	harnessFile := filepath.Join(dir, "harness", "code.yaml")
	data, err := os.ReadFile(harnessFile)
	require.NoError(t, err)
	const disabled = "security:\n  enabled: false"
	require.Contains(t, string(data), disabled)
	require.NoError(t, os.WriteFile(harnessFile, []byte(strings.Replace(string(data), disabled, "security:\n  enabled: true", 1)), 0o644))
}

func TestRunAgentValidationLoop_SelectedResultGate(t *testing.T) {
	for _, key := range []string{"OTEL_SDK_DISABLED", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		t.Setenv(key, "")
	}
	marker, ok := security.OutputRemovalDocument(security.RemovalReasonUnwritable)
	require.True(t, ok)
	const result = `{"ok":true}`
	for _, tc := range []struct {
		name, selected, final string
		wantPost              bool
		oversizedIteration    int
	}{
		{"selected result removed", string(marker), result, false, 0},
		{"only final result removed", result, string(marker), true, 0},
		{"selected result fails scan", result, result, false, 1},
		{"only final result fails scan", result, result, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.oversizedIteration != 0 && testing.Short() {
				t.Skip("exercises the production size cap")
			}
			repo := newShallowTestRepo(t)
			downloads := useFakeOpenshellRepoDownload(t, "cp -R "+shellQuoteForTest(repo)+"/. \"$dest\"/", "")
			outputBase := t.TempDir()
			postRecords := filepath.Join(t.TempDir(), "posted")
			// Inline validation fails; only iteration 1 passes the output-only sweep.
			validation := fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p output
case "${PWD##*/}" in
  iteration-1) printf '%%s' %s > output/agent-result.json; n=1 ;;
  iteration-2) printf '%%s' %s > output/agent-result.json; n=2 ;;
  *) exit 2 ;;
esac
if [ "$n" -eq %d ]; then
  dd if=/dev/zero of=output/agent-result.json bs=1 count=1 seek=%d 2>/dev/null
fi
[ "$n" -eq 1 ] && [ -z "$TARGET_REPO_DIR" ]
`, shellQuoteForTest(tc.selected), shellQuoteForTest(tc.final), tc.oversizedIteration, artifacts.MaxOutputFileBytes)
			postScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$FULLSEND_VALIDATED_ITERATION_DIR\" >> %s\n", shellQuoteForTest(postRecords))
			dir := writeValidationLoopFullsendDir(t, validation, postScript, 2, "")
			enableValidationLoopSecurity(t, dir)
			out, err := runValidationLoopAgent(t, dir, outputBase, repo)
			if tc.oversizedIteration != 0 {
				require.ErrorIs(t, err, artifacts.ErrOutputFileTooLarge)
			} else if !tc.wantPost {
				require.ErrorIs(t, err, errOutputScanRemovedResult)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 2, downloads())
			require.Contains(t, out, "Validation passed (iteration 1)")
			runDir := filepath.Join(outputBase, mustRunDir(t, outputBase))
			final, err := os.ReadFile(filepath.Join(runDir, "iteration-2", "output", "agent-result.json"))
			require.NoError(t, err)
			if tc.oversizedIteration == 2 {
				require.JSONEq(t, string(marker), string(final))
			} else {
				require.Equal(t, tc.final, string(final))
			}
			if tc.wantPost {
				assert.Equal(t, []string{filepath.Join(runDir, "iteration-1", "output")}, readLines(t, postRecords))
			} else {
				assert.NoFileExists(t, postRecords)
				if tc.oversizedIteration == 1 {
					assert.Contains(t, out, "the output scan could not redact the result file")
				} else {
					assert.Contains(t, out, "the output scan removed the result file")
				}
			}
			trace, err := os.ReadFile(onlyTelemetryFile(t, outputBase))
			require.NoError(t, err)
			assert.Equal(t, tc.wantPost && tc.oversizedIteration != 0,
				bytes.Contains(trace, []byte("fullsend.post_script.completed_after_scan_failure")))
		})
	}
}

func TestRunAgent_RemovedResultWithoutValidation(t *testing.T) {
	repo := newShallowTestRepo(t)
	marker, ok := security.OutputRemovalDocument(security.RemovalReasonSplitPrivateKey)
	require.True(t, ok)
	useFakeOpenshellRepoDownloadWithOutput(t, "cp -R "+shellQuoteForTest(repo)+"/. \"$dest\"/",
		"/sandbox/workspace/output/result.json", string(marker))
	posted := filepath.Join(t.TempDir(), "posted")
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, "#!/bin/sh\n: > "+shellQuoteForTest(posted)+"\n", 1, "")
	enableValidationLoopSecurity(t, dir)
	harnessPath := filepath.Join(dir, "harness", "code.yaml")
	h, err := os.ReadFile(harnessPath)
	require.NoError(t, err)
	harness, _, found := strings.Cut(string(h), "validation_loop:\n")
	require.True(t, found)
	require.NoError(t, os.WriteFile(harnessPath, []byte(harness), 0o644))

	out, err := runValidationLoopAgent(t, dir, t.TempDir(), repo)
	require.ErrorIs(t, err, errOutputScanRemovedResult)
	assert.Contains(t, out, "Skipping post-script: the output scan removed the result file")
	assert.NoFileExists(t, posted)
}

// TestRunAgent_RelativeTargetRepoExportsAbsoluteDir proves a relative
// --target-repo reaches the post-script as an absolute TARGET_REPO_DIR. The
// post-script runs in the run directory, so a relative value would name a
// different directory there than in the pre-script (#9537).
func TestRunAgent_RelativeTargetRepoExportsAbsoluteDir(t *testing.T) {
	repoDir := newShallowTestRepo(t)
	useFakeOpenshellRepoDownload(t, "cp -R "+shellQuoteForTest(repoDir)+"/. \"$dest\"/", "")
	t.Setenv("TARGET_REPO_DIR", "original")

	postRecords := filepath.Join(t.TempDir(), "post-records")
	postScript := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$TARGET_REPO_DIR\" >> %s\n",
		shellQuoteForTest(postRecords))
	dir := writeValidationLoopFullsendDir(t, passingValidationScript, postScript, 1, "")

	t.Chdir(filepath.Dir(repoDir))
	wantDir, err := filepath.Abs(filepath.Base(repoDir))
	require.NoError(t, err)

	_, err = runValidationLoopAgent(t, dir, t.TempDir(), filepath.Base(repoDir))
	require.NoError(t, err)

	post := readLines(t, postRecords)
	require.Len(t, post, 1)
	assert.True(t, filepath.IsAbs(post[0]), "TARGET_REPO_DIR must be absolute, got %q", post[0])
	assert.Equal(t, wantDir, post[0])
	assert.Equal(t, "original", os.Getenv("TARGET_REPO_DIR"), "the original value is restored after the run")
}

// readLines returns the non-empty lines of a test record file.
func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// mustRunDir returns the single run directory under outputBase.
func mustRunDir(t *testing.T, outputBase string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(outputBase, "*"))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	return filepath.Base(matches[0])
}
