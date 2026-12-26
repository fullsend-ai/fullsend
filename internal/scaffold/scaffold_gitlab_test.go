package scaffold

import (
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

const (
	gitlabInstallCLIScriptPath       = ".gitlab/ci/scripts/install-fullsend-cli.sh"
	gitlabPinCIJobIdentityScriptPath = ".gitlab/ci/scripts/pin-ci-job-identity.sh"
	gitlabRunPollJobScriptPath       = ".gitlab/ci/scripts/run-poll-job.sh"
	gitlabRunAgentJobScriptPath      = ".gitlab/ci/scripts/run-agent-job.sh"
	gitlabCheckoutMRSourceScriptPath = ".gitlab/ci/scripts/checkout-mr-source.sh"
)

func gitlabPerRepoText(t *testing.T, path string) string {
	t.Helper()
	content, err := GitLabPerRepoFile(path)
	require.NoError(t, err, "reading %s", path)
	return string(content)
}

func gitlabJoinTexts(t *testing.T, paths ...string) string {
	t.Helper()
	parts := make([]string, len(paths))
	for i, p := range paths {
		parts[i] = gitlabPerRepoText(t, p)
	}
	return strings.Join(parts, "\n")
}

// gitlabAgentScaffold concatenates the agent job YAML with the scripts it
// invokes so tests can assert job structure and shell behavior together.
func gitlabAgentScaffold(t *testing.T) string {
	t.Helper()
	return gitlabJoinTexts(t,
		".gitlab/ci/fullsend-agent.yml",
		gitlabInstallCLIScriptPath,
		gitlabPinCIJobIdentityScriptPath,
		gitlabRunAgentJobScriptPath,
	)
}

// gitlabPollScaffold concatenates the poll job YAML with the scripts it
// invokes so tests can assert job structure and shell behavior together.
func gitlabPollScaffold(t *testing.T) string {
	t.Helper()
	return gitlabJoinTexts(t,
		".gitlab/ci/fullsend-poll.yml",
		gitlabInstallCLIScriptPath,
		gitlabPinCIJobIdentityScriptPath,
		gitlabRunPollJobScriptPath,
	)
}

func TestGitLabPerRepoFilesExist(t *testing.T) {
	expected := []string{
		".gitignore",
		".gitlab-ci.yml",
		".fullsend/config.yaml",
		".gitlab/ci/fullsend-pipeline.yml",
		".gitlab/ci/fullsend-poll.yml",
		".gitlab/ci/fullsend-agent.yml",
		gitlabDispatcherTemplatePath,
		".gitlab/ci/scripts/trust-ci-server-ca.sh",
		".gitlab/ci/scripts/select-gitlab-role-token.sh",
		gitlabPinCIJobIdentityScriptPath,
		gitlabInstallCLIScriptPath,
		gitlabRunPollJobScriptPath,
		gitlabRunDispatcherJobScriptPath,
		gitlabRunAgentJobScriptPath,
		gitlabCheckoutMRSourceScriptPath,
	}

	for _, path := range expected {
		content, err := GitLabPerRepoFile(path)
		require.NoError(t, err, "reading %s", path)
		assert.NotEmpty(t, content, "%s should not be empty", path)
	}
}

func TestGitLabConfigContent(t *testing.T) {
	content, err := GitLabPerRepoFile(".fullsend/config.yaml")
	require.NoError(t, err)
	s := string(content)
	assert.Contains(t, s, "forge: gitlab")
}

func TestGitLabGitignoreExcludesOutput(t *testing.T) {
	content, err := GitLabPerRepoFile(".gitignore")
	require.NoError(t, err)
	s := string(content)
	assert.Contains(t, s, "output/")
	assert.Contains(t, s, "fullsend-artifact/")
}

// The GitLab job uploads only the prepared copy (ADR 0161): the artifact
// path is fullsend-artifact/, never output/, and the job script builds it
// after eval-measure from the event file fullsend run received, before
// that file is removed.
func TestGitLabAgentArtifactIsPreparedCopy(t *testing.T) {
	tmpl := gitlabPerRepoText(t, ".gitlab/ci/fullsend-agent.yml")
	assert.Contains(t, tmpl, "    paths:\n      - fullsend-artifact/\n")
	assert.NotContains(t, tmpl, "      - output/\n")

	s := gitlabPerRepoText(t, gitlabRunAgentJobScriptPath)
	measureIdx := strings.Index(s, `fullsend eval-measure "${MEASURE_ARGS[@]}"`)
	prepareIdx := strings.Index(s, `_FS_ARTIFACT_LEVEL="skipped"`)
	exitIdx := strings.LastIndex(s, `exit "${RUN_STATUS}"`)
	require.Greater(t, measureIdx, 0)
	require.Greater(t, prepareIdx, measureIdx, "prepare runs after eval-measure")
	require.Greater(t, exitIdx, prepareIdx)
	prepare := s[prepareIdx:exitIdx]
	assert.Contains(t, prepare, `--output-dir "${CI_PROJECT_DIR}/output"`)
	assert.Contains(t, prepare, `--artifact-dir "${_FS_ARTIFACT_DIR}"`)
	assert.Contains(t, prepare, `--scan-snapshot-dir "${_FS_SCAN_SNAPSHOT_DIR}"`)
	tempFallback := strings.Index(s, `export RUNNER_TEMP="${RUNNER_TEMP:-/tmp}"`)
	snapshotCreate := strings.Index(s, `mktemp -d "${RUNNER_TEMP}/fullsend-snapshot.XXXXXX"`)
	if tempFallback < 0 || snapshotCreate <= tempFallback || snapshotCreate >= measureIdx {
		t.Error("the GitLab wrapper must set the RUNNER_TEMP fallback before allocating the scan snapshot")
	}
	assert.Contains(t, s[:measureIdx], `FULLSEND_ARTIFACT_SCAN_SNAPSHOT_DIR="${_FS_SCAN_SNAPSHOT_DIR}"`+" \\\n"+`fullsend run`)
	assert.Contains(t, s, `rm -rf -- "${_FS_SCAN_SNAPSHOT_DIR}"`)
	assert.Contains(t, prepare, "--fullsend-dir .fullsend")
	assert.NotContains(t, prepare, "--forge", "the source never falls back to the forge platform")
	assert.Contains(t, prepare, `${_FS_RUN_EVENT_ARGS[@]+"${_FS_RUN_EVENT_ARGS[@]}"}`)
	assert.Contains(t, prepare, `rm -rf -- "${_FS_ARTIFACT_DIR}"`, "a failed resolution leaves no artifact directory")
	// The EXIT trap removes the event file after prepare; no manual rm.
	assert.NotContains(t, prepare, `rm -f "${GITLAB_EVENT_FILE}"`)
	missingIdx := strings.Index(prepare, "if ! command -v fullsend >/dev/null 2>&1; then")
	probeIdx := strings.Index(prepare, `elif [[ "${_FS_PREPARE_HELP}" != *--scan-snapshot-dir* ]]; then`)
	require.Greater(t, missingIdx, 0)
	require.Greater(t, probeIdx, missingIdx, "a missing binary is told apart before the version probe")
	require.Greater(t, strings.Index(prepare, `--output-dir "${CI_PROJECT_DIR}/output"`), probeIdx)
	assert.Contains(t, prepare, "WARNING: the fullsend CLI is not installed")
	assert.Contains(t, prepare, "WARNING: the installed fullsend CLI predates prepare-artifacts, so no run artifact is uploaded")
	assert.Contains(t, prepare, "WARNING: the installed fullsend CLI lacks --scan-snapshot-dir")
	assert.Contains(t, prepare, "WARNING: run artifact preparation failed")
	assert.Contains(t, s, `_FS_ARTIFACT_DIR="${CI_PROJECT_DIR}/fullsend-artifact"`)

	// The stale artifact directory is cleared at the very top, before the
	// CI_DEBUG_TRACE guard and every other early exit, only for an
	// absolute CI_PROJECT_DIR, and again before the sandbox is built.
	guardIdx := strings.Index(s, `case "${CI_DEBUG_TRACE:-}" in`)
	firstExit := strings.Index(s, "exit 1")
	topClear := strings.Index(s, `rm -rf -- "${CI_PROJECT_DIR}/fullsend-artifact"`)
	require.Greater(t, guardIdx, 0)
	require.Greater(t, topClear, 0)
	assert.Less(t, topClear, guardIdx, "the clear runs before the CI_DEBUG_TRACE guard")
	assert.Less(t, topClear, firstExit, "the clear runs before any early exit")
	assert.Contains(t, s[:topClear], `case "${CI_PROJECT_DIR:-}" in`+"\n  /*)")
	// The directory is removed, not recreated: GitLab archives an empty
	// directory that matches artifacts: paths.
	assert.NotContains(t, s, `mkdir -p -- "${CI_PROJECT_DIR}/fullsend-artifact"`)
	assert.NotContains(t, s, `mkdir -p -- "${_FS_ARTIFACT_DIR}"`)
	assert.Contains(t, s, `if [[ "${_FS_ARTIFACT_LEVEL}" != "all" && "${_FS_ARTIFACT_LEVEL}" != "metadata" ]]; then`+"\n  rm -rf -- \"${_FS_ARTIFACT_DIR}\"")

	// The job template clears it too, before the installer can fail.
	tmpl = gitlabPerRepoText(t, ".gitlab/ci/fullsend-agent.yml")
	clearIdx := strings.Index(tmpl, `- rm -rf -- "${CI_PROJECT_DIR:-.}/fullsend-artifact"`)
	installIdx := strings.Index(tmpl, "install-fullsend-cli.sh\"")
	require.Greater(t, clearIdx, 0)
	assert.Less(t, clearIdx, installIdx, "before_script clears the artifact directory before the installer runs")

	runIdx := strings.Index(s, `fullsend run "${STAGE}"`)
	laterClear := strings.LastIndex(s[:runIdx], `rm -rf -- "${CI_PROJECT_DIR}/fullsend-artifact"`)
	assert.Greater(t, laterClear, topClear, "the artifact directory is cleared again before the sandbox is built")

	// Event files and credential temp files go through one EXIT trap.
	trapIdx := strings.Index(s, "trap '_fs_exit_cleanup' EXIT")
	assert.Less(t, trapIdx, firstExit, "the cleanup trap is installed before any early exit")
	assert.Equal(t, 1, strings.Count(s, "' EXIT"), "no second EXIT trap replaces the cleanup trap")
	for _, file := range []string{"JIRA_EVENT_FILE", "GITLAB_EVENT_FILE"} {
		assert.Contains(t, s, `_FS_EXIT_CLEANUP+=("${`+file+`}"`, file)
	}
}

// A job that exits early still runs the cleanup trap: the event file is
// removed and the previous job's artifact directory does not survive for upload.
func TestRunAgentJobScript_EarlyExitClearsArtifactDirAndEventFile(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "fullsend-artifact", "fs-cod-old", "iteration-1", "output.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o755))
	require.NoError(t, os.WriteFile(stale, []byte("previous job"), 0o644))
	runnerTemp := t.TempDir()
	eventFile := filepath.Join(runnerTemp, "fullsend-jira-event.test")
	require.NoError(t, os.WriteFile(eventFile, []byte("{}"), 0o600))

	// Run the top of the script (through the trap and the clear), register
	// a file the way the event-file code does, then fail under set -e.
	s := gitlabPerRepoText(t, gitlabRunAgentJobScriptPath)
	cut := strings.Index(s, "# Clear the webhook")
	require.Greater(t, cut, 0)
	script := filepath.Join(t.TempDir(), "top.sh")
	require.NoError(t, os.WriteFile(script, []byte(s[:cut]+"_FS_EXIT_CLEANUP+=(\"${EVENT}\")\nfalse\necho unreachable\n"), 0o644))

	cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$SCRIPT"`)
	cmd.Env = []string{
		"SCRIPT=" + script,
		"EVENT=" + eventFile,
		"PATH=" + os.Getenv("PATH"),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + runnerTemp,
	}
	out, err := cmd.CombinedOutput()
	assert.NotContains(t, string(out), "unreachable")
	require.Error(t, err, "the job fails under set -e: %s", out)

	_, err = os.Stat(filepath.Join(root, "fullsend-artifact"))
	assert.True(t, os.IsNotExist(err), "the previous job's artifact directory is gone")
	_, err = os.Stat(eventFile)
	assert.True(t, os.IsNotExist(err), "the EXIT trap removed the event file")
}

// The CI_DEBUG_TRACE abort is an early exit too: the previous job's
// artifact directory must already be gone when it fires.
func TestRunAgentJobScript_DebugTraceAbortClearsArtifactDir(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "fullsend-artifact", "old.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o755))
	require.NoError(t, os.WriteFile(stale, []byte("previous job"), 0o644))

	s := gitlabPerRepoText(t, gitlabRunAgentJobScriptPath)
	cut := strings.Index(s, "# Clear the webhook")
	require.Greater(t, cut, 0)
	script := filepath.Join(t.TempDir(), "top.sh")
	require.NoError(t, os.WriteFile(script, []byte(s[:cut]+"echo unreachable\n"), 0o644))

	cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$SCRIPT"`)
	cmd.Env = []string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"CI_PROJECT_DIR=" + root,
		"CI_DEBUG_TRACE=true",
	}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "%s", out)
	assert.Contains(t, string(out), "CI_DEBUG_TRACE enabled")
	assert.NotContains(t, string(out), "unreachable")
	_, err = os.Stat(filepath.Join(root, "fullsend-artifact"))
	assert.True(t, os.IsNotExist(err), "the previous job's artifact directory is gone")
}

func TestCollectGitLabPerRepoInstallFiles_SkipsGitignore(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "", "")
	require.NoError(t, err)
	for _, f := range files {
		assert.NotEqual(t, ".gitignore", f.Path,
			"install must not overwrite consumer .gitignore with the scaffold fragment")
	}
}

func TestCollectGitLabPerRepoInstallFiles_SkipsRootPipeline(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "", "")
	require.NoError(t, err)
	for _, f := range files {
		assert.NotEqual(t, ".gitlab-ci.yml", f.Path,
			"install must not overwrite consumer .gitlab-ci.yml — "+
				"root file is merged dynamically by the install flow")
	}
	// Pipeline wrapper must still be present.
	var hasPipeline bool
	for _, f := range files {
		if f.Path == ".gitlab/ci/fullsend-pipeline.yml" {
			hasPipeline = true
		}
	}
	assert.True(t, hasPipeline, "pipeline wrapper must be in install files")
}

func TestGitLabPerRepoFileNotFound(t *testing.T) {
	_, err := GitLabPerRepoFile("nonexistent-file.yml")
	assert.Error(t, err)
}

func TestWalkGitLabPerRepo(t *testing.T) {
	var paths []string
	err := WalkGitLabPerRepo(func(path string, content []byte) error {
		paths = append(paths, path)
		return nil
	})
	require.NoError(t, err)
	assert.True(t, len(paths) >= 4, "expected at least 4 files, got %d", len(paths))
}

func TestWalkGitLabPerRepoRelativePaths(t *testing.T) {
	err := WalkGitLabPerRepo(func(path string, _ []byte) error {
		assert.False(t, strings.HasPrefix(path, "fullsend-repo-gitlab/"),
			"path should be relative, got %s", path)
		return nil
	})
	require.NoError(t, err)
}

func TestAllGitLabYAMLDocumentStartMarker(t *testing.T) {
	var checked int
	err := WalkGitLabPerRepo(func(path string, content []byte) error {
		if !strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml") {
			return nil
		}
		assert.True(t, strings.HasPrefix(string(content), "---\n"),
			"%s must start with YAML document start marker (---)", path)
		checked++
		return nil
	})
	require.NoError(t, err)
	assert.True(t, checked >= 4, "expected at least 4 YAML files, got %d", checked)
}

func TestGitLabDispatchFileRemoved(t *testing.T) {
	_, err := GitLabPerRepoFile(".gitlab/ci/fullsend-dispatch.yml")
	assert.Error(t, err, "fullsend-dispatch.yml must not be in the GitLab scaffold after #7707")
}

func TestGitLabAgentTemplateContent(t *testing.T) {
	s := gitlabAgentScaffold(t)
	// Standalone pipeline config: must declare stages for poller path
	assert.Contains(t, s, "stages:")
	assert.Contains(t, s, "- agent")
	// Generic template parameterized by STAGE
	assert.Contains(t, s, `fullsend run "${STAGE}"`)
	assert.Contains(t, s, `fullsend eval-measure`)
	assert.Contains(t, s, "RUN_STATUS=$?")
	assert.Contains(t, s, `exit "${RUN_STATUS}"`)
	assert.Contains(t, s, "|| true")
	assert.Contains(t, s, "60 req/hr")
	assert.Contains(t, s, "artifacts:")
	assert.Contains(t, s, "when: always")
	assert.Contains(t, s, `${CI_PROJECT_DIR}/output`)
	assert.NotContains(t, s, "/tmp/fullsend-output")
	// Measurement override from default branch tip — never MR-tree --fullsend-dir.
	assert.Contains(t, s, "DEFAULT_BRANCH_SHA")
	assert.Contains(t, s, `git show "${DEFAULT_BRANCH_SHA}:.fullsend/eval/measurements/${STAGE}.yaml"`)
	assert.Contains(t, s, `MEASURE_ARGS+=(--registry "${MEASURE_FILE}")`)
	assert.Contains(t, s, `fullsend eval-measure "${MEASURE_ARGS[@]}"`)
	assert.NotContains(t, s, `eval-measure \
        --agent "${STAGE}" \
        --fullsend-dir .fullsend`)
	// work_item URL must not invent …/issues/0 when IID is missing, but
	// GITLAB_ISSUE_URL must still be exported (empty OK) so harness env
	// validation does not reject a truly unset variable.
	assert.NotContains(t, s, `/-/issues/${STATUS_IID:-0}`)
	assert.Contains(t, s, `"${STATUS_IID}" != "0"`)
	assert.Contains(t, s, `GITLAB_ISSUE_URL=""`)
	assert.Contains(t, s, "export GITLAB_ISSUE_URL")
	assert.Contains(t, s, "--fullsend-dir")
	assert.Contains(t, s, "--target-repo")
	assert.Contains(t, s, "--output-dir")
	assert.Contains(t, s, "--status-repo")
	assert.Contains(t, s, "--status-number")
	// Poll-triggered pipelines use STATUS_IID from child pipeline variables
	assert.Contains(t, s, "STATUS_IID")
	// MR events export FULLSEND_NOTE_TARGET so status comments target MRs
	assert.Contains(t, s, `FULLSEND_NOTE_TARGET="merge_requests"`)
	// Review stage fetches prior review from MR notes
	assert.Contains(t, s, "PRIOR_REVIEW_FILE")
	assert.Contains(t, s, "PRIOR_REVIEW_SHA")
	assert.Contains(t, s, "PRIOR_REVIEW_PROVENANCE")
	// Fix stage fetches review body from MR notes
	assert.Contains(t, s, "REVIEW_BODY_FILE")
	// Provenance values match the review agent prompt's expected labels
	assert.Contains(t, s, `bot-verified`)
	assert.Contains(t, s, `unverifiable-wrong-user`)
	assert.NotContains(t, s, `author-verified`)
	assert.NotContains(t, s, `unverifiable-wrong-author`)
	// Prior review fetching paginates (while loop, not single page)
	assert.Contains(t, s, `PAGE=1`)
	assert.Contains(t, s, `-le 20`)
	// Prior review uses CI_API_V4_URL consistently (not CI_SERVER_URL/api/v4)
	assert.NotRegexp(t, `CI_SERVER_URL.*/api/v4/projects.*/notes`, s)
	// Reuses BOT_USER_ID from bot identity verification when available
	assert.Contains(t, s, `BOT_USER_ID:-`)
	assert.Contains(t, s, "--run-url")
	assert.Contains(t, s, "--forge gitlab")
	// Should NOT use nonexistent flags
	assert.NotContains(t, s, "--stage")
	assert.NotContains(t, s, "--event-payload-file")
	assert.NotContains(t, s, "--event-type")
	assert.NotContains(t, s, "--source-project")
	assert.NotContains(t, s, "fullsend workspace prepare")
	// Credential selection uses the shared role-token helper.
	assert.Contains(t, s, "select-gitlab-role-token.sh")
	assert.Contains(t, s, "FULLSEND_JOB_KIND=agent")
	assert.Contains(t, s, `PRIVATE-TOKEN: ${FULLSEND_JOB_TOKEN}`)
	assert.NotContains(t, s, `PRIVATE-TOKEN: ${FULLSEND_FORGE_TOKEN}`)
	// Bot identity verification pins .source from the CI_JOB_TOKEN job
	// record (deny-by-default, not forgeable CI_PIPELINE_SOURCE env var)
	// and admits only api or pipeline (#8438) — parent_pipeline is no
	// longer an allowlist arm.
	assert.Contains(t, s, `jq -r '.source // empty'`)
	assert.Contains(t, s, `FULLSEND_ADMIT_SOURCE="api pipeline"`)
	assert.NotRegexp(t, `(?m)^\s+parent_pipeline\)\s*$`, s,
		"agent job must not admit parent_pipeline as an allowlist arm")
	assert.Contains(t, s, "disjoint allowlist deny")
	assert.Contains(t, s, "rejecting forged dispatch")
	// source=pipeline agent pipelines (#8438) must be created by the ready
	// trigger-only account from the protected ledger, never by the Poller,
	// and still carry a verified dispatch HMAC.
	assert.Contains(t, s, `EXPECTED_CREATOR_ID=$(fullsend_gitlab_trigger_account_id)`)
	assert.Contains(t, s, "no ready trigger-only account is recorded")
	assert.Contains(t, s, "the recorded trigger-only account is the Poller identity")
	assert.Contains(t, s, `if [ "${PIPELINE_SOURCE}" = "api" ] || [ "${PIPELINE_SOURCE}" = "pipeline" ]; then`)
	// Generic runner image, not agent-specific; its tag is rendered from
	// fullsend_ref instead of tracking main (#8865).
	assert.Contains(t, s, "fullsend-runner:__FULLSEND_RUNNER_IMAGE_TAG__")
	assert.NotContains(t, s, "fullsend-runner:dev")
	assert.NotContains(t, s, "fullsend-code:latest")
	// Resource group parameterized by STAGE
	assert.Contains(t, s, `fullsend-${STAGE}-${RESOURCE_KEY}`)
	// Rules gate on the stage pipeline input being set (#7850: STAGE is no
	// longer a pipeline variable set by the dispatcher, but the job
	// bridges the stage input into a same-named STAGE variable above, so
	// the admit rule references it like any other CI/CD variable rather
	// than comparing the raw interpolated input as a literal (which
	// GitLab rejects as an invalid literal-to-literal comparison).
	assert.Contains(t, s, "STAGE:\n      value: $[[ inputs.stage ]]\n      expand: false")
	assert.Contains(t, s, "if: $CI_DEBUG_TRACE !~ /^(1|t|true)$/i && $STAGE")
	// ENTRYPOINT override for runner image
	assert.Contains(t, s, `entrypoint: [""]`)
	// Uses python3 for YAML parsing (yq not in runner image)
	assert.Contains(t, s, "python3")
	assert.NotContains(t, s, "yq")
	// No fallback to working-tree config (untrusted in MR context)
	assert.NotContains(t, s, "cat .fullsend/config.yaml")
	// Back-link from dispatched pipelines to poll job
	assert.Contains(t, s, "FULLSEND_POLL_JOB_URL")
	assert.Contains(t, s, "Dispatched by:")
	// Harness passthrough variables must be declared so os.Expand doesn't
	// reject unset variables during harness env validation (#6273).
	assert.Contains(t, s, "CODE_ALLOWED_TARGET_BRANCHES")
	// RUNNER_TEMP must be exported with /tmp fallback so harness host_files
	// paths that reference ${RUNNER_TEMP} resolve on GitLab CI (#6460).
	assert.Contains(t, s, `export RUNNER_TEMP="${RUNNER_TEMP:-/tmp}"`)
	// Runtime CLI install via before_script (#6445)
	assert.Contains(t, s, "before_script:")
	// CI_DEBUG_TRACE guard must be in before_script, before token-bearing commands
	assert.Contains(t, s, "CI_DEBUG_TRACE")
	// Private-CA trust from CI_SERVER_TLS_CA_FILE before GitLab network ops.
	assert.Contains(t, s, "trust-ci-server-ca.sh")
	assert.Contains(t, s, "__FULLSEND_VERSION__")
	assert.Contains(t, s, "fullsend-ai/fullsend")
	assert.Contains(t, s, "fullsend --version")
	// Release path downloads pre-built binary with checksum verification
	assert.Contains(t, s, "github.com/${FULLSEND_REPO}/releases/download")
	assert.Contains(t, s, "checksums.txt")
	assert.Contains(t, s, "sha256sum -c")
	// Source-build path clones and builds from source (direct go build, no make)
	assert.Contains(t, s, "go build")
	assert.Contains(t, s, "./cmd/fullsend/")
	// Source-build path sets GOPATH and GOCACHE so go build works on
	// non-root runners where /root/go is not writable (#6477).
	assert.Contains(t, s, `export GOPATH="${RUNNER_TEMP:-/tmp}/go"`)
	assert.Contains(t, s, `export GOCACHE="${RUNNER_TEMP:-/tmp}/go-cache"`)
	// "latest" resolution via GitHub API
	assert.Contains(t, s, "releases/latest")
	// tar extraction uses --no-same-owner for non-root containers (#6720)
	assert.Contains(t, s, "tar --no-same-owner")
	assert.NotContains(t, s, "tar xzf /tmp/fullsend.tar.gz")
}

// TestGitLabAgentTemplateBotIdentityNotLeakedPastRoleReselection guards
// against the poller's bot identity (BOT_USER_ID/BOT_RESPONSE, populated
// by the /user call made with the FULLSEND_JOB_KIND=poller bootstrap
// token) leaking into downstream blocks after FULLSEND_JOB_KIND=agent
// re-selects FULLSEND_JOB_TOKEN for the stage's actual role. GitLab
// assigns a distinct bot user per project access token, so the poller's
// identity differs from the analyst/coder identity used for the rest of
// the job — reusing it would misattribute prior-review lookups and
// GIT_BOT_EMAIL to the wrong bot user.
func TestGitLabAgentTemplateBotIdentityNotLeakedPastRoleReselection(t *testing.T) {
	s := gitlabAgentScaffold(t)

	reselectIdx := strings.Index(s, "FULLSEND_JOB_KIND=agent")
	require.NotEqual(t, -1, reselectIdx, "agent role re-selection marker not found")

	unsetIdx := strings.Index(s, "unset BOT_USER_ID BOT_RESPONSE")
	require.NotEqual(t, -1, unsetIdx,
		"expected BOT_USER_ID/BOT_RESPONSE to be discarded after the stage-role re-selection")
	assert.Greater(t, unsetIdx, reselectIdx,
		"BOT_USER_ID/BOT_RESPONSE must be discarded after (not before) the agent role re-selection")

	// Downstream reuse points must come after the discard, so they always
	// re-fetch /user with the re-selected FULLSEND_JOB_TOKEN instead of
	// silently reusing the poller's stale identity.
	reviewReuseIdx := strings.Index(s, `BOT_ID="${BOT_USER_ID:-}"`)
	require.NotEqual(t, -1, reviewReuseIdx, "review/fix-stage BOT_ID reuse not found")
	assert.Greater(t, reviewReuseIdx, unsetIdx,
		"prior-review lookups must run after the poller identity is discarded")

	sharedBlockReuseIdx := strings.Index(s, `if [ -n "${BOT_RESPONSE:-}" ]; then`)
	require.NotEqual(t, -1, sharedBlockReuseIdx, "shared-block BOT_RESPONSE reuse not found")
	assert.Greater(t, sharedBlockReuseIdx, unsetIdx,
		"shared code|fix|review block must run after the poller identity is discarded")
}

// TestGitLabAgentTemplateStageReselectRequiresVerifiedDispatch guards
// against re-selecting the STAGE-derived role token (analyst/coder)
// before the dispatch has actually been authenticated. A forged
// dispatch that spoofs the pipeline source (via an overridden
// CI_API_V4_URL) must not walk away with a higher-privilege credential
// than the poller bootstrap token just because the HMAC check was
// skipped rather than passed.
func TestGitLabAgentTemplateStageReselectRequiresVerifiedDispatch(t *testing.T) {
	s := gitlabAgentScaffold(t)

	// An explicit flag, set only on a successful HMAC check, gates the
	// re-select — not merely "the HMAC block didn't error".
	assert.Contains(t, s, "DISPATCH_VERIFIED=false")
	assert.Contains(t, s, "DISPATCH_VERIFIED=true")

	verifiedIdx := strings.Index(s, "DISPATCH_VERIFIED=true")
	require.NotEqual(t, -1, verifiedIdx)
	reselectGateIdx := strings.Index(s, `if [ "${DISPATCH_VERIFIED}" = "true" ]`)
	require.NotEqual(t, -1, reselectGateIdx, "role reselect must be gated on DISPATCH_VERIFIED")
	assert.Greater(t, reselectGateIdx, verifiedIdx,
		"DISPATCH_VERIFIED must be computed before the reselect gate reads it")

	// The reselect (FULLSEND_JOB_KIND=agent / FULLSEND_JOB_AGENT=STAGE)
	// must be inside the DISPATCH_VERIFIED-gated branch, not unconditional.
	stageReselectIdx := strings.Index(s, `FULLSEND_JOB_AGENT="${STAGE:-}"`)
	require.NotEqual(t, -1, stageReselectIdx)
	assert.Greater(t, stageReselectIdx, reselectGateIdx,
		"STAGE-derived reselect must come after the DISPATCH_VERIFIED gate")

	// A missing FULLSEND_DISPATCH_SECRET must fail closed in every gate
	// mode, not silently skip verification (the pre-fix behavior).
	assert.Contains(t, s, "FULLSEND_DISPATCH_SECRET is not configured")
	assert.NotContains(t, s, "verification is skipped (backward compat during migration)")
	assert.NotContains(t, s, "ROLE_AWARE",
		"credential selection is role-aware in every gate mode now; there is no mode-dependent flag left")

	// An unverified STAGE must abort the job outright (fail closed) in
	// every gate mode, rather than merely continuing on the poller
	// bootstrap token — the CLI's own role selection
	// (gitlabroles.SelectAgent) reads STAGE straight from the process
	// environment and does not consult the shell-local DISPATCH_VERIFIED
	// flag, so continuing on the poller credential at the shell level
	// does not stop a later STAGE-derived re-select from happening
	// anyway.
	abortConditionIdx := strings.Index(s, `if [ "${DISPATCH_VERIFIED}" != "true" ]`)
	require.NotEqual(t, -1, abortConditionIdx, "fail-closed abort must check DISPATCH_VERIFIED unconditionally")
	assert.Greater(t, abortConditionIdx, verifiedIdx,
		"fail-closed abort must be checked after DISPATCH_VERIFIED has been computed")

	assert.Contains(t, s, "STAGE could not be cryptographically verified")
	abortErrIdx := strings.Index(s, "STAGE could not be cryptographically verified")
	assert.Greater(t, abortErrIdx, abortConditionIdx,
		"fail-closed error message must follow the fail-closed condition")

	// The abort must actually exit the job, and must do so before either
	// the STAGE-derived reselect gate or the reselect itself runs.
	require.Less(t, abortConditionIdx, reselectGateIdx,
		"fail-closed abort must precede the STAGE reselect gate")
	require.Less(t, abortConditionIdx, stageReselectIdx,
		"fail-closed abort must precede the STAGE-derived reselect")
	abortBlock := s[abortConditionIdx:reselectGateIdx]
	assert.Contains(t, abortBlock, "exit 1",
		"fail-closed condition must actually abort the job, not just log")
}

func TestGitLabAgentTemplateFixReviewBodyPreFetch(t *testing.T) {
	s := gitlabAgentScaffold(t)
	// Fix stage exports REVIEW_BODY_FILE for the fix harness
	assert.Contains(t, s, "REVIEW_BODY_FILE")
	assert.Contains(t, s, `"fix"`)
	// Uses the review-agent marker to find the review note
	assert.Contains(t, s, "fullsend:review-agent")
	// Validates size (1 MB limit, matching the GitHub fix job in reusable-dispatch.yml)
	assert.Contains(t, s, "1048576")
	// Bot-triggered runs require non-empty review body (checks is_bot, not PIPELINE_SOURCE)
	assert.Contains(t, s, "Bot-triggered run but review body is empty")
	assert.Contains(t, s, "_IS_BOT_TRIGGER")
	// Uses BOT_USER_ID (numeric ID) for author verification (#5550)
	assert.Contains(t, s, "BOT_USER_ID")
	assert.Contains(t, s, "BOT_ID")
	// Paginates through MR notes (same pattern as review pre-fetch)
	assert.Contains(t, s, "notes?sort=desc&per_page=100")

	// Defense-in-depth author mismatch logs a warning (not silent)
	assert.Contains(t, s, "does not match bot")
	// Fix-stage environment variables (parallel to the fix job in reusable-dispatch.yml)
	assert.Contains(t, s, "export TARGET_BRANCH")
	assert.Contains(t, s, "export TRIGGER_SOURCE")
	assert.Contains(t, s, "export HUMAN_INSTRUCTION")
	assert.Contains(t, s, "export FIX_ITERATION")
	assert.Contains(t, s, "export PRE_AGENT_HEAD")
	// Trigger source resolves from event payload (bot vs human)
	assert.Contains(t, s, "EVENT_PAYLOAD_B64")
	assert.Contains(t, s, "is_bot")
	assert.Contains(t, s, "note_author_id")
	// Numeric validation on note_author_id before curl URL interpolation
	assert.Contains(t, s, `*[!0-9]*`)
	// Human instruction extracted from the canonical normalized comment
	// body only — never the legacy note_body field (#8954).
	assert.Contains(t, s, "/fs-fix")
	assert.Contains(t, s, "._normalized_event.transition.comment.body")
	assert.NotContains(t, s, "'.note_body")
	// Fix iteration counts prior fix-agent commits
	assert.Contains(t, s, "fullsend-fix")
	assert.Contains(t, s, "author_name")
	// Pre-agent HEAD recorded from the MR source checkout, not the
	// dispatch-ref working tree. The checkout helper must run first.
	assert.Contains(t, s, gitlabCheckoutMRSourceScriptPath)
	assert.Contains(t, s, `git -C "${FIX_TARGET_REPO}" rev-parse HEAD`)
	assert.NotContains(t, s, "PRE_AGENT_HEAD=$(git rev-parse HEAD)")
	// Forge.gitlab env vars for fix post-script — REPO_FULL_NAME is now
	// set by run.go from --status-repo (#6865); PUSH_TOKEN, PUSH_TOKEN_SOURCE,
	// GIT_BOT_EMAIL, MR_NUMBER, and GITLAB_MR_URL are in the shared
	// code|fix|review block (#6865).
	assert.NotContains(t, s[strings.Index(s, `"fix"`):], "export REPO_FULL_NAME")
	// MR_NUMBER and GITLAB_MR_URL should NOT be in the fix-only block —
	// they moved to the shared block.
	fixOnlyMarker := `if [ "${STAGE}" = "fix" ]; then`
	fixOnlyIdx := strings.Index(s, fixOnlyMarker)
	require.NotEqual(t, -1, fixOnlyIdx, "fix-only block marker not found")
	fixBlock := s[fixOnlyIdx:]
	runIdx := strings.Index(fixBlock, "fullsend run")
	require.NotEqual(t, -1, runIdx, "fullsend run not found after fix block")
	fixBlock = fixBlock[:runIdx]
	assert.NotContains(t, fixBlock, "export MR_NUMBER")
	assert.NotContains(t, fixBlock, "export GITLAB_MR_URL")
}

// TestGitLabAgentTemplateFixStageReviewNoteUsesAnalystIdentity guards
// against the fix-stage review-note lookup resolving BOT_ID from this
// stage's own (coder) identity or from the discarded poller identity.
// Review notes are always authored by the analyst identity (STAGE=review
// maps to analyst), so the fix stage must temporarily re-select the
// analyst credential for this one lookup and restore its own
// FULLSEND_JOB_TOKEN before GITLAB_TOKEN/PUSH_TOKEN and the rest of the
// job run.
func TestGitLabAgentTemplateFixStageReviewNoteUsesAnalystIdentity(t *testing.T) {
	s := gitlabAgentScaffold(t)

	fixOnlyMarker := `if [ "${STAGE}" = "fix" ]; then`
	fixOnlyIdx := strings.Index(s, fixOnlyMarker)
	require.NotEqual(t, -1, fixOnlyIdx, "fix-only block marker not found")
	fixBlock := s[fixOnlyIdx:]
	runIdx := strings.Index(fixBlock, "fullsend run")
	require.NotEqual(t, -1, runIdx, "fullsend run not found after fix block")
	fixBlock = fixBlock[:runIdx]

	// The fix stage resolves the analyst identity (FULLSEND_JOB_AGENT=review)
	// specifically for the review-note author lookup, not its own STAGE.
	saveIdx := strings.Index(fixBlock, `_FIX_STAGE_JOB_TOKEN="${FULLSEND_JOB_TOKEN}"`)
	require.NotEqual(t, -1, saveIdx, "fix stage must save its own token before switching identity")
	agentReviewIdx := strings.Index(fixBlock, "FULLSEND_JOB_AGENT=review")
	require.NotEqual(t, -1, agentReviewIdx, "fix stage must select the analyst (review) identity for BOT_ID")
	assert.Greater(t, agentReviewIdx, saveIdx,
		"own token must be saved before switching to the analyst identity")

	restoreIdx := strings.Index(fixBlock, `export FULLSEND_JOB_TOKEN="${_FIX_STAGE_JOB_TOKEN}"`)
	require.NotEqual(t, -1, restoreIdx, "fix stage must restore its own token after the analyst lookup")
	assert.Greater(t, restoreIdx, agentReviewIdx,
		"own token must be restored after the analyst identity is used")

	// The restore must happen before the TARGET_BRANCH lookup (later in
	// the same fix-only block), which authenticates with FULLSEND_JOB_TOKEN
	// and must use the restored coder token, not the analyst token.
	targetBranchIdx := strings.Index(fixBlock, "TARGET_BRANCH=$(fullsend_gate_curl")
	require.NotEqual(t, -1, targetBranchIdx, "TARGET_BRANCH lookup not found in fix block")
	assert.Greater(t, targetBranchIdx, restoreIdx,
		"TARGET_BRANCH lookup must run after the coder token is restored")

	// MR source checkout uses FULLSEND_JOB_TOKEN and must run after the
	// coder token is restored, after TARGET_BRANCH is resolved, and
	// before PRE_AGENT_HEAD is recorded from that checkout.
	checkoutIdx := strings.Index(fixBlock, gitlabCheckoutMRSourceScriptPath)
	require.NotEqual(t, -1, checkoutIdx, "fix stage must source checkout-mr-source.sh")
	assert.Greater(t, checkoutIdx, restoreIdx,
		"MR source checkout must run after the coder token is restored")
	assert.Greater(t, checkoutIdx, targetBranchIdx,
		"MR source checkout must run after TARGET_BRANCH is resolved")
	preHeadIdx := strings.Index(fixBlock, `git -C "${FIX_TARGET_REPO}" rev-parse HEAD`)
	require.NotEqual(t, -1, preHeadIdx, "PRE_AGENT_HEAD must be recorded from the MR source checkout")
	assert.Greater(t, preHeadIdx, checkoutIdx,
		"PRE_AGENT_HEAD must be recorded after the MR source checkout")
}

// TestGitLabAgentTemplateFixChecksOutMRSourceBeforeSandbox guards the
// GitLab fix-agent handoff: dispatch pipelines run from the default
// branch, so the job must fetch and check out the MR source revision
// into target-repo before fullsend run, keep --fullsend-dir on the
// trusted default-branch tree, and preserve post-fix TARGET_BRANCH
// / allowed-target-branch safety.
func TestGitLabAgentTemplateFixChecksOutMRSourceBeforeSandbox(t *testing.T) {
	s := gitlabAgentScaffold(t)
	agentJob := gitlabPerRepoText(t, gitlabRunAgentJobScriptPath)

	assert.Contains(t, agentJob, gitlabCheckoutMRSourceScriptPath)
	assert.Contains(t, agentJob, `--target-repo "${_FS_TARGET_REPO}"`)
	assert.Contains(t, agentJob, `export TARGET_BRANCH`)
	assert.Contains(t, s, "CODE_ALLOWED_TARGET_BRANCHES")
	assert.Contains(t, agentJob, `export PRE_AGENT_HEAD`)
	assert.Contains(t, agentJob, `--fullsend-dir .fullsend`)
	assert.Contains(t, agentJob, `FIX_TARGET_REPO`)
	assert.Contains(t, agentJob, "refusing to run the fix agent against the dispatch ref")

	// Trusted config still comes from the default-branch SHA, not the
	// MR working tree, even after the source checkout.
	assert.Contains(t, s, "DEFAULT_BRANCH_SHA")
	assert.Contains(t, s, `git show "${DEFAULT_BRANCH_SHA}:.fullsend/config.yaml"`)
	assert.Contains(t, s, `git show "${DEFAULT_BRANCH_SHA}:.fullsend/eval/measurements/${STAGE}.yaml"`)

	// Fork jobs still die at the job-level IS_FORK gate before reaching
	// this checkout logic — that gate is unchanged by this PR. The
	// checkout helper itself, however, has a working cross-project fetch
	// path for when a future PR lifts that gate (see
	// TestCheckoutMRSource_CrossProjectSourceCheckedOut).
	assert.Contains(t, s, "Fork MR detected")
}

// TestGitLabAgentTemplateSharedCodeFixEnvVars verifies that PUSH_TOKEN,
// PUSH_TOKEN_SOURCE, GIT_BOT_EMAIL, MR_NUMBER, and GITLAB_MR_URL are
// exported in the shared code|fix|review block so all three stages
// receive them (#6865).
func TestGitLabAgentTemplateSharedCodeFixEnvVars(t *testing.T) {
	s := gitlabAgentScaffold(t)

	// Shared block guards on code, fix, or review
	assert.Contains(t, s, `"${STAGE}" = "code"`)
	assert.Contains(t, s, `"${STAGE}" = "fix"`)
	assert.Contains(t, s, `"${STAGE}" = "review"`)

	// PUSH_TOKEN, PUSH_TOKEN_SOURCE, GIT_BOT_EMAIL are in the shared block
	assert.Contains(t, s, `export PUSH_TOKEN="${FULLSEND_JOB_TOKEN}"`)
	assert.Contains(t, s, "export PUSH_TOKEN_SOURCE")
	assert.Contains(t, s, "export GIT_BOT_EMAIL")
	assert.Contains(t, s, `export GITLAB_TOKEN="${FULLSEND_JOB_TOKEN}"`)

	// MR_NUMBER and GITLAB_MR_URL are in the shared block
	assert.Contains(t, s, "export MR_NUMBER")
	assert.Contains(t, s, "export GITLAB_MR_URL")

	// Bot username resolution for GIT_BOT_EMAIL (reuses BOT_RESPONSE
	// from bot identity verification when available)
	assert.Contains(t, s, "_BOT_USERNAME")
	assert.Contains(t, s, "BOT_RESPONSE")

	// REPO_FULL_NAME is NOT exported in the scaffold — run.go sets it
	// from --status-repo (#6865). Verify it does not appear as an
	// export outside the fullsend run invocation line.
	lines := strings.Split(s, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "export REPO_FULL_NAME") {
			t.Error("REPO_FULL_NAME should not be exported in the scaffold — run.go sets it from --status-repo")
		}
	}
}

// TestGitLabAgentTemplateMRIIDPrefersSignedStatusIID guards the
// fix-agent identity-spoofing fix: MR_IID (which keys the
// checkout-mr-source.sh merge-request API call that selects which
// MR's source gets fetched into --target-repo) must prefer the
// HMAC-signed STATUS_IID over the unsigned CI_MERGE_REQUEST_IID, and
// fail closed rather than trust a CI_MERGE_REQUEST_IID that disagrees
// with a non-zero STATUS_IID.
func TestGitLabAgentTemplateMRIIDPrefersSignedStatusIID(t *testing.T) {
	s := gitlabAgentScaffold(t)

	sharedIdx := strings.Index(s, `"${STAGE}" = "code"`)
	require.NotEqual(t, -1, sharedIdx, "shared code|fix|review block marker not found")
	shared := s[sharedIdx:]
	mrNumberIdx := strings.Index(shared, "export MR_NUMBER")
	require.NotEqual(t, -1, mrNumberIdx, "export MR_NUMBER not found in shared block")
	shared = shared[:mrNumberIdx]

	// STATUS_IID is preferred when present and non-zero.
	assert.Contains(t, shared, `MR_IID="${STATUS_IID}"`)
	// A disagreeing CI_MERGE_REQUEST_IID fails closed instead of being trusted.
	assert.Contains(t, shared, "does not match the signed dispatch STATUS_IID")
	assert.Contains(t, shared, "exit 1")
	// CI_MERGE_REQUEST_IID is validated as numeric before use, like the
	// other untrusted CI identity variables in this file.
	assert.Contains(t, shared, `*[!0-9]*) _FS_CI_MR_IID=""`)
}

// TestGitLabAgentTemplateReviewPriorLookupPrefersSignedStatusIID guards
// against a regression of the STAGE=review prior-review-lookup block
// (which runs before the shared code|fix|review MR_IID resolution)
// trusting the unsigned CI_MERGE_REQUEST_IID over the HMAC-signed
// STATUS_IID when selecting which MR's notes to query with the role PAT.
func TestGitLabAgentTemplateReviewPriorLookupPrefersSignedStatusIID(t *testing.T) {
	s := gitlabAgentScaffold(t)

	reviewMarker := `if [ "${STAGE}" = "review" ]; then`
	reviewIdx := strings.Index(s, reviewMarker)
	require.NotEqual(t, -1, reviewIdx, "STAGE=review prior-review block marker not found")
	reviewBlock := s[reviewIdx:]
	mktempIdx := strings.Index(reviewBlock, "PRIOR_REVIEW_FILE=$(mktemp)")
	require.NotEqual(t, -1, mktempIdx, "PRIOR_REVIEW_FILE mktemp not found in review block")
	reviewBlock = reviewBlock[:mktempIdx]

	// STATUS_IID is preferred when present and non-zero, not the unsigned
	// CI_MERGE_REQUEST_IID fallback the fail-open finding flagged.
	assert.Contains(t, reviewBlock, `MR_IID="${STATUS_IID}"`)
	assert.NotContains(t, reviewBlock, `MR_IID="${CI_MERGE_REQUEST_IID:-${STATUS_IID:-0}}"`)
	// A disagreeing CI_MERGE_REQUEST_IID fails closed instead of being trusted.
	assert.Contains(t, reviewBlock, "does not match the signed dispatch STATUS_IID")
	assert.Contains(t, reviewBlock, "exit 1")
	// CI_MERGE_REQUEST_IID is validated as numeric before use, like the
	// other untrusted CI identity variables in this file.
	assert.Contains(t, reviewBlock, `*[!0-9]*) _FS_REVIEW_CI_MR_IID=""`)
}

func TestGitLabAgentTemplateKillSwitch(t *testing.T) {
	s := gitlabAgentScaffold(t)
	assert.Contains(t, s, "kill_switch")
	assert.Contains(t, s, "Kill switch is active")
	assert.Contains(t, s, "kill_switch: false")
	// Config read from default branch (trusted), not MR source
	assert.Contains(t, s, "CI_DEFAULT_BRANCH")
	assert.Contains(t, s, "DEFAULT_BRANCH_SHA")
	assert.Contains(t, s, "FETCH_HEAD")
	assert.Contains(t, s, "CONFIG_YAML")
	// Fetch failure fails the job (not silently permissive)
	assert.Contains(t, s, "cannot fetch default branch")
	// Kill switch uses python3 for YAML parsing
	assert.Contains(t, s, "python3")
	assert.Contains(t, s, "yaml.safe_load")
}

func TestGitLabAgentTemplateForkProtection(t *testing.T) {
	s := gitlabAgentScaffold(t)
	assert.Contains(t, s, "Fork MR detected")
	assert.Contains(t, s, "IS_FORK")
	// Fail-closed: default to true when IS_FORK is unset
	assert.Contains(t, s, `IS_FORK:-true`)
	assert.NotContains(t, s, `IS_FORK:-false`)
	// Fork check applies only to code/fix stages
	assert.Contains(t, s, `"code"`)
	assert.Contains(t, s, `"fix"`)
	// Fork check uses IS_FORK variable, not jq-parsing the event payload.
	// EVENT_PAYLOAD_B64 is referenced in the HMAC signed message (not for fork detection).
	assert.NotRegexp(t, `jq.*EVENT_PAYLOAD`, s)
	// Fork detection exits with error (visible failure), not silent skip
	assert.Contains(t, s, "exit 1")
}

func TestGitLabAgentTemplateAuthorizationGate(t *testing.T) {
	s := gitlabAgentScaffold(t)
	// Authorization uses bot PAT (PRIVATE-TOKEN), not job token
	assert.Contains(t, s, "PRIVATE-TOKEN")
	assert.Contains(t, s, "members/all")
	assert.Contains(t, s, "access_level")
	assert.Contains(t, s, "Developer access")
	// Fail-closed on API failure
	assert.Contains(t, s, "fail-closed")
	// MR_AUTHOR_ID fallback is limited to opened/synchronized MRs, where
	// the MR author is also the event actor.
	assert.Contains(t, s, "ACTOR_ID")
	assert.Contains(t, s, "MR_AUTHOR_ID")
	assert.Contains(t, s, "opened|synchronized)")
	// Distinct warning when no actor identity is available
	assert.Contains(t, s, "No actor identity available")
	// Prioritize is the only stage exempt from this gate; retro requires
	// Developer access like other mutation-capable stages.
	assert.Contains(t, s, `elif [ "${STAGE}" != "prioritize" ]; then`)
	assert.Contains(t, s, `"retro"`)
	assert.Contains(t, s, `"prioritize"`)
}

func TestGitLabAgentTemplateCredentialValidation(t *testing.T) {
	s := gitlabAgentScaffold(t)
	assert.Contains(t, s, "CI_DEBUG_TRACE")
	assert.Contains(t, s, "select-gitlab-role-token.sh")
	assert.Contains(t, s, "FULLSEND_JOB_KIND=agent")
	// Inference WIF setup is unconditional when FULLSEND_GCP_WIF_PROVIDER is set
	assert.Contains(t, s, "FULLSEND_GCP_WIF_PROVIDER")
}

func TestGitLabPollContent(t *testing.T) {
	s := gitlabPollScaffold(t)
	assert.Contains(t, s, "# fullsend-stage: poll")
	assert.Contains(t, s, "fullsend poll")
	assert.Contains(t, s, "schedule")
	assert.Contains(t, s, "CI_COMMIT_REF_PROTECTED")
	assert.Contains(t, s, "FULLSEND_ADMIT_SOURCE=schedule")
	assert.Contains(t, s, gitlabPinCIJobIdentityScriptPath)
	debugIdx := strings.Index(s, `$CI_DEBUG_TRACE =~ /^(1|t|true)$/i`)
	require.NotEqual(t, -1, debugIdx)
	admitIdx := strings.Index(s, `$CI_PIPELINE_SOURCE == "schedule" && $CI_COMMIT_REF_PROTECTED == "true"`)
	require.NotEqual(t, -1, admitIdx)
	assert.Less(t, debugIdx, admitIdx, "poll job rules must deny debug-trace before schedule admit")
	// Credential selection uses the shared role-token helper.
	assert.Contains(t, s, "select-gitlab-role-token.sh")
	assert.Contains(t, s, "FULLSEND_JOB_KIND=poller")
	assert.Contains(t, s, `PRIVATE-TOKEN: ${FULLSEND_JOB_TOKEN}`)
	assert.NotContains(t, s, `PRIVATE-TOKEN: ${FULLSEND_FORGE_TOKEN}`)
	// Defaults to CI_SERVER_URL, not hardcoded gitlab.com
	assert.Contains(t, s, "CI_SERVER_URL")
	assert.NotContains(t, s, "https://gitlab.com")
	// ENTRYPOINT override for runner image
	assert.Contains(t, s, `entrypoint: [""]`)
	// No bridge job — poller dispatches pipelines directly via API
	assert.NotContains(t, s, "dispatch-agents")
	assert.NotContains(t, s, "trigger:")
	assert.NotContains(t, s, "child-pipeline.yml")
	assert.NotContains(t, s, "generate-child-pipeline")
	assert.NotContains(t, s, "dispatches.json")
	// No dotenv gating
	assert.NotContains(t, s, "dispatch.env")
	assert.NotContains(t, s, "HAS_DISPATCHES")
	// Runtime CLI install via before_script (#6445)
	assert.Contains(t, s, "before_script:")
	assert.Contains(t, s, "__FULLSEND_VERSION__")
	assert.Contains(t, s, "fullsend-ai/fullsend")
	assert.Contains(t, s, "fullsend --version")
	assert.Contains(t, s, "checksums.txt")
	assert.Contains(t, s, "sha256sum -c")
	assert.Contains(t, s, "releases/latest")
	// Private-CA trust from CI_SERVER_TLS_CA_FILE before GitLab network ops.
	assert.Contains(t, s, "trust-ci-server-ca.sh")
	// Source-build path sets GOPATH and GOCACHE so go build works on
	// non-root runners where /root/go is not writable (#6477).
	assert.Contains(t, s, `export GOPATH="${RUNNER_TEMP:-/tmp}/go"`)
	assert.Contains(t, s, `export GOCACHE="${RUNNER_TEMP:-/tmp}/go-cache"`)
	// tar extraction uses --no-same-owner for non-root containers (#6720)
	assert.Contains(t, s, "tar --no-same-owner")
	assert.NotContains(t, s, "tar xzf /tmp/fullsend.tar.gz")
}

// TestGitLabPollBlanksSiblingRoleSecrets guards against the poller job
// leaving higher-privileged analyst/coder PATs (or a custom
// FULLSEND_GITLAB_ROLE_*_TOKEN, or FULLSEND_FORGE_TOKEN once unused) sitting
// in the process environment for its full lifetime after
// select-gitlab-role-token.sh selects the poller credential. Mirrors
// clearSiblingGitLabRoleSecrets in internal/cli/gitlab_role.go, applied
// directly in the template rather than in the shared helper script (the
// agent template still needs those siblings present until its own HMAC
// reselect and the STAGE=fix analyst-identity lookup).
func TestGitLabPollBlanksSiblingRoleSecrets(t *testing.T) {
	s := gitlabPollScaffold(t)

	selectIdx := strings.Index(s, "select-gitlab-role-token.sh")
	require.NotEqual(t, -1, selectIdx, "expected select-gitlab-role-token.sh to be sourced")
	unsetIdx := strings.Index(s, "unset \"${_fs_sibling}\"")
	require.NotEqual(t, -1, unsetIdx, "expected sibling-secret unset loop")
	pollIdx := strings.Index(s, "fullsend poll \\")
	require.NotEqual(t, -1, pollIdx, "expected fullsend poll invocation")

	assert.Less(t, selectIdx, unsetIdx, "sibling secrets must be blanked after role selection")
	assert.Less(t, unsetIdx, pollIdx, "sibling secrets must be blanked before running fullsend poll")

	// Unconditional in every gate mode now: select-gitlab-role-token.sh
	// no longer has a disabled/rollback shared-token path where every
	// role resolves to the same value, so a sibling secret is a real
	// higher-privileged credential in every mode.
	assert.NotContains(t, s, "migrating|enforced",
		"sibling-secret blanking must not be gated on gate mode")
	// Covers the builtin roles, any custom registered role, and the
	// shared fallback token — but never the credential this job selected.
	assert.Contains(t, s, "FULLSEND_(GITLAB_(ANALYST|CODER|POLLER|ROLE_[A-Z0-9_]+)_TOKEN|FORGE_TOKEN)")
	assert.Contains(t, s, `"${_fs_sibling}" != "${FULLSEND_JOB_TOKEN_NAME:-}"`)
}

func TestGitLabRootPipelineContent(t *testing.T) {
	content, err := GitLabPerRepoFile(".gitlab-ci.yml")
	require.NoError(t, err)
	s := string(content)
	// Root file now includes only the pipeline wrapper and workflow block.
	// Stage declarations and component includes are in fullsend-pipeline.yml.
	assert.Contains(t, s, "fullsend-pipeline.yml",
		"root must include the fullsend pipeline wrapper")
	assert.NotContains(t, s, "stages:",
		"stages moved to fullsend-pipeline.yml")
	assert.NotContains(t, s, "fullsend-dispatch.yml",
		"component includes moved to fullsend-pipeline.yml")
	assert.NotContains(t, s, "fullsend-poll.yml",
		"component includes moved to fullsend-pipeline.yml")
	assert.NotContains(t, s, "fullsend-agent.yml",
		"component includes moved to fullsend-pipeline.yml")
	// Auto-cancel disabled to prevent queued agent pipelines from being killed
	assert.Contains(t, s, "auto_cancel")
	assert.Contains(t, s, "on_new_commit: none")
	// Deny-before-admit debug-trace guard must precede admit rules.
	debugIdx := strings.Index(s, `$CI_DEBUG_TRACE =~ /^(1|t|true)$/i`)
	require.NotEqual(t, -1, debugIdx, "workflow:rules must deny CI_DEBUG_TRACE before admit")
	scheduleIdx := strings.Index(s, `$CI_PIPELINE_SOURCE == "schedule"`)
	require.NotEqual(t, -1, scheduleIdx)
	assert.Less(t, debugIdx, scheduleIdx, "debug-trace deny must precede schedule admit")
	assert.Contains(t, s, "when: never")
	// API-triggered pipeline rule for cron-poller dispatched pipelines
	// Requires API source + protected branch + STAGE variable
	assert.Contains(t, s, `$CI_PIPELINE_SOURCE == "api"`)
	assert.NotContains(t, s, `$CI_PIPELINE_SOURCE == "merge_request_event"`,
		"native MR dispatch was removed in #7322")
	assert.NotContains(t, s, `$STAGE != ""`)
	// push pipelines intentionally excluded — documented in workflow comment
	assert.Contains(t, s, "Push-triggered pipelines are intentionally excluded")
	// no catch-all rule — workflow:rules is open-ended so adopters
	// can add push rules without needing to remove a never gate
	assert.NotContains(t, s, "- when: never")
	// parent_pipeline rule removed (child pipelines don't inherit workflow:rules)
	assert.NotContains(t, s, `$CI_PIPELINE_SOURCE == "parent_pipeline"`)
}

func TestGitLabPipelineWrapperContent(t *testing.T) {
	content, err := GitLabPerRepoFile(".gitlab/ci/fullsend-pipeline.yml")
	require.NoError(t, err)
	s := string(content)
	// Pipeline wrapper contains includes and stages moved from root.
	// Native MR dispatch was removed in #7322; the leftover dispatch
	// stub was dropped in #7707. The version marker is injected here
	// at collect time, not baked into the raw template.
	assert.NotContains(t, s, "local: '.gitlab/ci/fullsend-dispatch.yml'")
	assert.NotContains(t, s, "fullsend-ref:")
	assert.Contains(t, s, "fullsend-poll.yml")
	assert.Contains(t, s, "fullsend-agent.yml")
	assert.Contains(t, s, `$CI_DEBUG_TRACE =~ /^(1|t|true)$/i`)
	assert.Contains(t, s, "when: never")
	assert.Contains(t, s, "stages:")
	// #7771 reintroduces the dispatch stage for the webhook dispatcher.
	assert.Contains(t, s, "- dispatch")
	assert.Contains(t, s, "- poll")
	assert.Contains(t, s, "- agent")
	assert.NotContains(t, s, "- generate")
	// Pipeline wrapper must NOT define a workflow: YAML key (stays in root).
	// The comment text mentions "workflow:" for documentation, so we check
	// for the YAML key pattern rather than the bare string.
	assert.NotContains(t, s, "\nworkflow:",
		"pipeline wrapper must not define workflow: key — it stays in root")
	// Must start with YAML document start marker.
	assert.True(t, strings.HasPrefix(s, "---\n"),
		"must start with YAML document start marker (---)")
}

func TestGitLabRunnerTagsPlaceholder(t *testing.T) {
	content, err := GitLabPerRepoFile(".gitlab/ci/fullsend-agent.yml")
	require.NoError(t, err)
	assert.Contains(t, string(content), "__AGENT_RUNNER_TAGS__",
		"agent job must contain __AGENT_RUNNER_TAGS__ placeholder")
	assert.NotContains(t, string(content), "__CONTROL_RUNNER_TAGS__")

	content, err = GitLabPerRepoFile(".gitlab/ci/fullsend-poll.yml")
	require.NoError(t, err)
	assert.Contains(t, string(content), "__CONTROL_RUNNER_TAGS__",
		"poll job must contain __CONTROL_RUNNER_TAGS__ placeholder")
	assert.NotContains(t, string(content), "__AGENT_RUNNER_TAGS__")
}

func TestCollectGitLabPerRepoInstallFiles_WithTags(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(
		[]string{"docker", "linux"}, []string{"api"}, nil, "", "",
	)
	require.NoError(t, err)

	var sawAgent, sawPoll bool
	for _, f := range files {
		s := string(f.Content)
		assert.NotContains(t, s, "__AGENT_RUNNER_TAGS__", "%s should have agent tags substituted", f.Path)
		assert.NotContains(t, s, "__CONTROL_RUNNER_TAGS__", "%s should have control tags substituted", f.Path)
		switch f.Path {
		case ".gitlab/ci/fullsend-agent.yml":
			sawAgent = true
			assert.Contains(t, s, `["docker", "linux"]`)
			assert.NotContains(t, s, `["api"]`)
		case ".gitlab/ci/fullsend-poll.yml":
			sawPoll = true
			assert.Contains(t, s, `["api"]`)
			assert.NotContains(t, s, `["docker", "linux"]`)
		}
	}
	assert.True(t, sawAgent, "agent job missing from install files")
	assert.True(t, sawPoll, "poll job missing from install files")
}

func TestCollectGitLabPerRepoInstallFiles_NoTags(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "", "")
	require.NoError(t, err)

	for _, f := range files {
		s := string(f.Content)
		assert.NotContains(t, s, "__AGENT_RUNNER_TAGS__", "%s should have agent tags substituted", f.Path)
		assert.NotContains(t, s, "__CONTROL_RUNNER_TAGS__", "%s should have control tags substituted", f.Path)
	}
}

func TestCollectGitLabPerRepoInstallFiles_VersionMarker(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "v0.34.0", "v0.34.0")
	require.NoError(t, err)

	var pipelineContent string
	for _, f := range files {
		if f.Path == ".gitlab/ci/fullsend-pipeline.yml" {
			pipelineContent = string(f.Content)
			break
		}
	}
	require.NotEmpty(t, pipelineContent, "pipeline wrapper should exist")
	assert.Contains(t, pipelineContent, "# fullsend-ref: v0.34.0",
		"pipeline wrapper should contain version marker")
	// Marker must appear after YAML document start marker
	assert.True(t, strings.HasPrefix(pipelineContent, "---\n"),
		"pipeline wrapper must start with YAML document start marker")
	idx := strings.Index(pipelineContent, "# fullsend-ref: v0.34.0")
	assert.Greater(t, idx, 0, "version marker should appear after ---")

	// Other files should NOT contain the version marker, and the
	// obsolete dispatch stub must not be installed at all.
	for _, f := range files {
		assert.NotEqual(t, ".gitlab/ci/fullsend-dispatch.yml", f.Path,
			"fresh install must not include obsolete fullsend-dispatch.yml")
		if f.Path != ".gitlab/ci/fullsend-pipeline.yml" {
			assert.NotContains(t, string(f.Content), "fullsend-ref:",
				"%s should not contain version marker", f.Path)
		}
	}
}

func TestCollectGitLabPerRepoInstallFiles_NoVersionMarkerWhenEmpty(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "", "")
	require.NoError(t, err)

	for _, f := range files {
		assert.NotContains(t, string(f.Content), "fullsend-ref:",
			"%s should not contain version marker when ref is empty", f.Path)
	}
}

func TestCollectGitLabPerRepoInstallFiles_SHAWithTagAnnotation(t *testing.T) {
	// When both ref (SHA) and tag differ, marker includes both
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "abc123def", "v0.35.0")
	require.NoError(t, err)

	for _, f := range files {
		if f.Path == ".gitlab/ci/fullsend-pipeline.yml" {
			s := string(f.Content)
			assert.Contains(t, s, "# fullsend-ref: abc123def (v0.35.0)",
				"version marker should include SHA with tag annotation")
			return
		}
	}
	t.Fatal("pipeline wrapper not found in collected files")
}

func TestCollectGitLabPerRepoInstallFiles_RefUsedWhenNoTag(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "v0.34.0", "")
	require.NoError(t, err)

	for _, f := range files {
		if f.Path == ".gitlab/ci/fullsend-pipeline.yml" {
			assert.Contains(t, string(f.Content), "# fullsend-ref: v0.34.0",
				"version marker should use ref when tag is empty")
			return
		}
	}
	t.Fatal("pipeline wrapper not found in collected files")
}

func TestFormatRunnerTags(t *testing.T) {
	assert.Equal(t, "[]", FormatRunnerTags(nil))
	assert.Equal(t, "[]", FormatRunnerTags([]string{}))
	assert.Equal(t, `["docker"]`, FormatRunnerTags([]string{"docker"}))
	assert.Equal(t, `["docker", "linux"]`, FormatRunnerTags([]string{"docker", "linux"}))
}

func TestFormatVersionMarker(t *testing.T) {
	assert.Equal(t, "", FormatVersionMarker("", ""))
	assert.Equal(t, "# fullsend-ref: v0.34.0", FormatVersionMarker("v0.34.0", ""))
	assert.Equal(t, "# fullsend-ref: v0.34.0", FormatVersionMarker("", "v0.34.0"))
	assert.Equal(t, "# fullsend-ref: abc123 (v0.35.0)", FormatVersionMarker("abc123", "v0.35.0"))
	assert.Equal(t, "# fullsend-ref: abc123", FormatVersionMarker("abc123", "abc123"))
}

func TestResolveFullsendVersion(t *testing.T) {
	assert.Equal(t, "latest", ResolveFullsendVersion("", ""))
	assert.Equal(t, "v0.42.0", ResolveFullsendVersion("abc123", "v0.42.0"))
	assert.Equal(t, "v0.42.0", ResolveFullsendVersion("", "v0.42.0"))
	assert.Equal(t, "abc123", ResolveFullsendVersion("abc123", ""))
}

func TestResolveRunnerImageTag(t *testing.T) {
	tests := []struct {
		name, ref, tag, want string
	}{
		{"release SHA with tag", "abc123def", "v0.42.0", "0.42.0"},
		{"release tag only", "", "v0.42.0", "0.42.0"},
		{"release tag as ref", "v0.42.0", "", "0.42.0"},
		{"prerelease", "abc123def", "v0.42.0-rc.1", "0.42.0-rc.1"},
		{"no ref tracks releases", "", "", RunnerImageLatestTag},
		{"untagged SHA", "abc123def", "", RunnerImageDevTag},
		{"main branch", "main", "", RunnerImageDevTag},
		{"incomplete version", "v0.42", "", RunnerImageDevTag},
		{"build metadata", "v0.42.0+meta", "", RunnerImageDevTag},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResolveRunnerImageTag(tt.ref, tt.tag))
		})
	}
}

func TestIsRunnerImageTag(t *testing.T) {
	for _, tag := range []string{"0.42.0", "1.2.3-rc.1", "latest", "dev"} {
		assert.True(t, IsRunnerImageTag(tag), tag)
	}
	for _, tag := range []string{"", "v0.42.0", "0.42", "abc1234", "dev-abc1234", "0.42.0+meta", "latest\n"} {
		assert.False(t, IsRunnerImageTag(tag), tag)
	}
}

func TestRenderRunnerImageTag_RewritesPlaceholderAndLegacyDev(t *testing.T) {
	in := "a: " + RunnerImageRepository + ":__FULLSEND_RUNNER_IMAGE_TAG__\nb: " + RunnerImageRepository + ":dev\nc: other/image:dev\n"
	for _, onAgentRunners := range []bool{false, true} {
		got := RenderRunnerImageTag(in, "0.42.0", onAgentRunners)
		assert.Equal(t, "a: "+RunnerImageRepository+":0.42.0\nb: "+RunnerImageRepository+":0.42.0\nc: other/image:dev\n", got)
	}
}

func TestRenderRunnerImageTag_ControlImage(t *testing.T) {
	in := "a: " + ControlImageRepository + ":__FULLSEND_RUNNER_IMAGE_TAG__\nb: " + RunnerImageRepository + ":__FULLSEND_RUNNER_IMAGE_TAG__\n"
	for tag, want := range map[string]string{
		"0.60.0":      "a: " + ControlImageRepository + ":0.60.0\nb: " + RunnerImageRepository + ":0.60.0\n",
		"0.60.0-rc.1": "a: " + ControlImageRepository + ":0.60.0-rc.1\nb: " + RunnerImageRepository + ":0.60.0-rc.1\n",
		"0.61.2":      "a: " + ControlImageRepository + ":0.61.2\nb: " + RunnerImageRepository + ":0.61.2\n",
		// Releases before the first control image release have no control
		// image, so their control jobs keep the runner image.
		"0.59.0": "a: " + RunnerImageRepository + ":0.59.0\nb: " + RunnerImageRepository + ":0.59.0\n",
		"0.42.0": "a: " + RunnerImageRepository + ":0.42.0\nb: " + RunnerImageRepository + ":0.42.0\n",
		// No release has published control:latest yet (#10503).
		"latest": "a: " + RunnerImageRepository + ":latest\nb: " + RunnerImageRepository + ":latest\n",
		"dev":    "a: " + RunnerImageRepository + ":dev\nb: " + RunnerImageRepository + ":dev\n",
	} {
		assert.Equal(t, want, RenderRunnerImageTag(in, tag, false), tag)
		// Control jobs that can land on the sandbox runners keep the
		// runner image, whatever the tag.
		assert.Equal(t, "a: "+RunnerImageRepository+":"+tag+"\nb: "+RunnerImageRepository+":"+tag+"\n",
			RenderRunnerImageTag(in, tag, true), tag)
	}
}

func TestControlImageRef(t *testing.T) {
	assert.Equal(t, ControlImageRepository+":"+ControlImageFirstRelease, ControlImageRef(ControlImageFirstRelease, false))
	assert.Equal(t, ControlImageRepository+":0.60.0-rc.1", ControlImageRef("0.60.0-rc.1", false))
	assert.Equal(t, ControlImageRepository+":1.0.0", ControlImageRef("1.0.0", false))
	// A release before the first control image release has no control
	// image: keep the runner image.
	assert.Equal(t, RunnerImageRepository+":0.59.0", ControlImageRef("0.59.0", false))
	assert.Equal(t, RunnerImageRepository+":0.9.9", ControlImageRef("0.9.9", false))
	// A dev (branch or SHA) pin builds the CLI from source, which needs the
	// Go toolchain in the full runner image.
	assert.Equal(t, RunnerImageRepository+":dev", ControlImageRef(RunnerImageDevTag, false))
	// The sandbox runners' executor accepts only runner images.
	assert.Equal(t, RunnerImageRepository+":0.42.0", ControlImageRef("0.42.0", true))
	assert.Equal(t, RunnerImageRepository+":latest", ControlImageRef(RunnerImageLatestTag, true))
}

func TestControlImageRef_Latest(t *testing.T) {
	orig := controlImageLatestPublished
	t.Cleanup(func() { controlImageLatestPublished = orig })

	// Until a release publishes control:latest, an unset pin keeps the
	// runner image in its control jobs (#10503).
	controlImageLatestPublished = false
	assert.Equal(t, RunnerImageRepository+":latest", ControlImageRef(RunnerImageLatestTag, false))
	assert.Equal(t, RunnerImageRepository+":latest", ControlImageRef(RunnerImageLatestTag, true))

	controlImageLatestPublished = true
	assert.Equal(t, ControlImageRepository+":latest", ControlImageRef(RunnerImageLatestTag, false))
	assert.Equal(t, RunnerImageRepository+":latest", ControlImageRef(RunnerImageLatestTag, true))

	// Release, dev, and agent-runner results do not depend on it.
	for _, published := range []bool{false, true} {
		controlImageLatestPublished = published
		assert.Equal(t, ControlImageRepository+":0.60.0", ControlImageRef("0.60.0", false))
		assert.Equal(t, RunnerImageRepository+":0.59.0", ControlImageRef("0.59.0", false))
		assert.Equal(t, RunnerImageRepository+":dev", ControlImageRef(RunnerImageDevTag, false))
		assert.Equal(t, RunnerImageRepository+":0.60.0", ControlImageRef("0.60.0", true))
	}
}

func TestControlJobsOnAgentRunners(t *testing.T) {
	for name, tc := range map[string]struct {
		agent, control []string
		want           bool
	}{
		"both unset":       {nil, nil, false},
		"control unset":    {[]string{"sandbox"}, nil, false},
		"agent unset":      {nil, []string{"shared"}, false},
		"same tags":        {[]string{"sandbox"}, []string{"sandbox"}, true},
		"control subset":   {[]string{"sandbox", "gpu"}, []string{"sandbox"}, true},
		"duplicate subset": {[]string{"sandbox"}, []string{"sandbox", "sandbox"}, true},
		"separate fleet":   {[]string{"sandbox"}, []string{"fullsend-api"}, false},
		"partial overlap":  {[]string{"shared", "sandbox"}, []string{"shared", "general"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, ControlJobsOnAgentRunners(tc.agent, tc.control))
		})
	}
}

// gitlabImageTemplates maps each GitLab CI template whose job runs a
// Fullsend image to whether it is a control job (poll, webhook
// dispatcher), which runs the slim control image (#9527), rather than an
// agent job, which runs the full runner image.
var gitlabImageTemplates = map[string]bool{
	".gitlab/ci/fullsend-agent.yml":      false,
	".gitlab/ci/fullsend-dispatcher.yml": true,
	".gitlab/ci/fullsend-poll.yml":       true,
}

func TestGitLabTemplates_ControlJobsUseControlImage(t *testing.T) {
	for path, control := range gitlabImageTemplates {
		s := gitlabPerRepoText(t, path)
		if control {
			assert.Contains(t, s, "name: "+ControlImageRepository+":__FULLSEND_RUNNER_IMAGE_TAG__\n", path)
			assert.NotContains(t, s, RunnerImageRepository, path)
		} else {
			assert.Contains(t, s, "name: "+RunnerImageRepository+":__FULLSEND_RUNNER_IMAGE_TAG__\n", path)
			assert.NotContains(t, s, ControlImageRepository, path)
		}
	}
}

func TestCollectGitLabPerRepoInstallFiles_RunnerImageFollowsRef(t *testing.T) {
	hub := []string{"fullsend-gitlab-runner"}
	tests := []struct {
		name, ref, tag, wantTag, wantControlImage string
		agentTags, controlTags                    []string
	}{
		{name: "release", ref: "abc123def", tag: "v0.60.0", wantTag: "0.60.0", wantControlImage: ControlImageRepository + ":0.60.0"},
		// A release that predates the control image has none to run.
		{name: "release before the control image", ref: "abc123def", tag: "v0.42.0", wantTag: "0.42.0", wantControlImage: RunnerImageRepository + ":0.42.0"},
		// No release has published control:latest yet (#10503).
		{name: "no ref", wantTag: "latest", wantControlImage: RunnerImageRepository + ":latest"},
		{name: "main opt-in", ref: "main", wantTag: "dev", wantControlImage: RunnerImageRepository + ":dev"},
		{name: "separate control fleet", ref: "abc123def", tag: "v0.60.0", wantTag: "0.60.0", wantControlImage: ControlImageRepository + ":0.60.0",
			agentTags: hub, controlTags: []string{"fullsend-api"}},
		// Control jobs that can land on the sandbox runners keep the runner
		// image: the sandbox executor accepts only runner images.
		{name: "control jobs on sandbox runners", ref: "abc123def", tag: "v0.42.0", wantTag: "0.42.0", wantControlImage: RunnerImageRepository + ":0.42.0",
			agentTags: hub, controlTags: hub},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, err := CollectGitLabPerRepoInstallFiles(tt.agentTags, tt.controlTags, nil, tt.ref, tt.tag)
			require.NoError(t, err)
			byPath := map[string]string{}
			for _, f := range files {
				s := string(f.Content)
				assert.NotContains(t, s, "__FULLSEND_RUNNER_IMAGE_TAG__",
					"%s should have the runner image tag rendered", f.Path)
				byPath[f.Path] = s
			}
			for path, control := range gitlabImageTemplates {
				s, ok := byPath[path]
				require.True(t, ok, "%s not collected", path)
				want := RunnerImageRepository + ":" + tt.wantTag
				if control {
					want = tt.wantControlImage
				}
				assert.Contains(t, s, "name: "+want+"\n", path)
				if tt.wantTag != "dev" {
					assert.NotContains(t, s, RunnerImageRepository+":dev", path)
				}
			}
		})
	}
}

func TestCollectGitLabPerRepoInstallFiles_VersionPlaceholderReplaced(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "abc123def", "v0.42.0")
	require.NoError(t, err)

	for _, f := range files {
		s := string(f.Content)
		assert.NotContains(t, s, "__FULLSEND_VERSION__",
			"%s should have __FULLSEND_VERSION__ replaced", f.Path)
	}

	// The shared CLI installer should contain the rendered version.
	for _, f := range files {
		if f.Path == gitlabInstallCLIScriptPath {
			s := string(f.Content)
			assert.Contains(t, s, `FULLSEND_VERSION="v0.42.0"`,
				"%s should contain the rendered version tag", f.Path)
		}
	}
}

func TestCollectGitLabPerRepoInstallFiles_SHAFallbackWhenNoTag(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "abc123def", "")
	require.NoError(t, err)

	for _, f := range files {
		if f.Path == gitlabInstallCLIScriptPath {
			s := string(f.Content)
			assert.Contains(t, s, `FULLSEND_VERSION="abc123def"`,
				"%s should contain the SHA when no tag is available", f.Path)
		}
	}
}

func TestCollectGitLabPerRepoInstallFiles_LatestWhenNoVersion(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "", "")
	require.NoError(t, err)

	for _, f := range files {
		if f.Path == gitlabInstallCLIScriptPath {
			s := string(f.Content)
			assert.Contains(t, s, `FULLSEND_VERSION="latest"`,
				"%s should fall back to latest when no ref/tag provided", f.Path)
		}
	}
}

func TestInsertAfterDocStart(t *testing.T) {
	t.Run("with document start", func(t *testing.T) {
		result := InsertAfterDocStart("---\ncontent", "# marker")
		assert.Equal(t, "---\n# marker\ncontent", result)
	})
	t.Run("without document start", func(t *testing.T) {
		result := InsertAfterDocStart("content", "# marker")
		assert.Equal(t, "# marker\ncontent", result)
	})
}

func TestGitLabAgentTemplateRunnerTempBeforeRun(t *testing.T) {
	s := gitlabAgentScaffold(t)

	exportIdx := strings.Index(s, "export RUNNER_TEMP=")
	require.Greater(t, exportIdx, 0, "RUNNER_TEMP export must exist")

	runIdx := strings.Index(s, "fullsend run")
	require.Greater(t, runIdx, 0, "fullsend run must exist")

	assert.Less(t, exportIdx, runIdx,
		"RUNNER_TEMP must be exported before fullsend run is invoked")
}

// TestGitLabAgentTemplateHarnessPassthroughVars validates that harness
// passthrough variables declared in the GitHub reusable workflows are also
// present in the GitLab agent template's variables: section. When a harness
// YAML uses ${VAR} passthrough syntax, the harness engine's os.Expand rejects
// unset variables. GitHub workflows set these to " in their env: blocks; the
// GitLab template must do the same or the agent aborts at env validation (#6273).
func TestGitLabAgentTemplateHarnessPassthroughVars(t *testing.T) {
	// Variables that GitHub reusable workflows set for harness passthrough.
	// When adding a new ${VAR} passthrough to a multi-forge harness, add it
	// here so the test catches a missing GitLab declaration.
	passthroughVars := []string{
		"CODE_ALLOWED_TARGET_BRANCHES",
	}

	content, err := GitLabPerRepoFile(".gitlab/ci/fullsend-agent.yml")
	require.NoError(t, err)
	s := string(content)

	for _, v := range passthroughVars {
		assert.Contains(t, s, v,
			"GitLab agent template must declare %s in variables: section — "+
				"harness env.runner uses ${%s} passthrough which fails on unset vars (#6273)", v, v)
	}
}

func TestGitLabTemplatesSourceRoleTokenHelper(t *testing.T) {
	for _, tc := range []struct {
		path string
		body func(*testing.T) string
	}{
		{".gitlab/ci/fullsend-poll.yml", gitlabPollScaffold},
		{".gitlab/ci/fullsend-agent.yml", gitlabAgentScaffold},
	} {
		s := tc.body(t)
		assert.Contains(t, s, "select-gitlab-role-token.sh", tc.path)
		assert.Contains(t, s, `PRIVATE-TOKEN: ${FULLSEND_JOB_TOKEN}`, tc.path)
		assert.NotContains(t, s, `PRIVATE-TOKEN: ${FULLSEND_FORGE_TOKEN}`, tc.path)
		assert.NotContains(t, s, `export GITLAB_TOKEN="${FULLSEND_FORGE_TOKEN}"`, tc.path)
		assert.NotContains(t, s, `export PUSH_TOKEN="${FULLSEND_FORGE_TOKEN}"`, tc.path)
	}
}

func TestCollectGitLabPerRepoInstallFiles_IncludesRoleTokenScript(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "", "")
	require.NoError(t, err)
	var found bool
	for _, f := range files {
		if f.Path == ".gitlab/ci/scripts/select-gitlab-role-token.sh" {
			found = true
			assert.Contains(t, string(f.Content), "FULLSEND_GITLAB_POLLER_TOKEN")
			assert.Contains(t, string(f.Content), "FULLSEND_GITLAB_ANALYST_TOKEN")
			assert.Contains(t, string(f.Content), "FULLSEND_GITLAB_CODER_TOKEN")
			break
		}
	}
	assert.True(t, found, "install files must include select-gitlab-role-token.sh")
}

func TestGitLabGeneratedCIYAMLRemainsValid(t *testing.T) {
	err := WalkGitLabPerRepo(func(path string, content []byte) error {
		if !strings.HasSuffix(path, ".yml") && !strings.HasSuffix(path, ".yaml") {
			return nil
		}
		var docs []any
		dec := yaml.NewDecoder(strings.NewReader(string(content)))
		for {
			var doc any
			decodeErr := dec.Decode(&doc)
			if decodeErr != nil {
				if decodeErr == io.EOF {
					break
				}
				require.NoError(t, decodeErr, "%s must be valid YAML", path)
				return decodeErr
			}
			docs = append(docs, doc)
		}
		assert.NotEmpty(t, docs, "%s must contain at least one YAML document", path)
		return nil
	})
	require.NoError(t, err)
}

// gitlabCINonJobKeys are the top-level keys of a GitLab CI file that do not
// define a job: the spec: header of a file with inputs, the global keywords
// and the deprecated top-level job defaults. internal/repos keeps the same
// keywords as nonJobTopLevelKeys. Any other key that does not start with "."
// (a hidden job) is a job.
var gitlabCINonJobKeys = map[string]bool{
	"spec": true, "default": true, "include": true, "stages": true,
	"variables": true, "workflow": true, "image": true, "services": true,
	"cache": true, "before_script": true, "after_script": true,
}

// TestGitLabJobsUnsetTraceSigningKeyFirst checks that every job in the GitLab
// CI templates clears FULLSEND_TRACE_SIGNING_KEY on the first line of its
// before_script. A protected, wildcard-scoped variable reaches every job on a
// protected ref, and before_script sources install-fullsend-cli.sh (curl, tar,
// possibly go build) before the job script starts, so an unset in a job
// script comes too late. An after_script runs in a new shell that receives the
// variable again, so it must clear it first too. The jobs are read from the
// YAML rather than a fixed list, so a new job fails here until it complies.
func TestGitLabJobsUnsetTraceSigningKeyFirst(t *testing.T) {
	const unset = "unset " + forge.SecretTraceSigningKey
	var jobs []string
	err := WalkGitLabPerRepo(func(p string, content []byte) error {
		if ciFile, _ := path.Match(".gitlab/ci/*.yml", p); !ciFile && p != ".gitlab-ci.yml" {
			return nil
		}
		dec := yaml.NewDecoder(strings.NewReader(string(content)))
		for {
			var doc map[string]any
			err := dec.Decode(&doc)
			if err == io.EOF {
				return nil
			}
			require.NoError(t, err, "%s must be valid YAML", p)
			for name, body := range doc {
				if gitlabCINonJobKeys[name] || strings.HasPrefix(name, ".") {
					continue
				}
				jobs = append(jobs, p+": "+name)
				job, _ := body.(map[string]any)
				for _, key := range []string{"before_script", "after_script"} {
					value, present := job[key]
					if !present && key == "after_script" {
						continue
					}
					lines, _ := value.([]any)
					if assert.NotEmpty(t, lines, "%s: job %q needs a %s list", p, name, key) {
						assert.Equal(t, unset, lines[0], "%s: job %q must clear %s on the first %s line", p, name, forge.SecretTraceSigningKey, key)
					}
				}
			}
		}
	})
	require.NoError(t, err)
	// The poll, dispatcher and agent jobs exist today; the floor keeps a
	// broken file filter from passing with nothing scanned.
	require.GreaterOrEqual(t, len(jobs), 3, "found only these GitLab jobs: %v", jobs)
}

func TestGitLabJobsSourceExtractedScripts(t *testing.T) {
	agentYAML := gitlabPerRepoText(t, ".gitlab/ci/fullsend-agent.yml")
	pollYAML := gitlabPerRepoText(t, ".gitlab/ci/fullsend-poll.yml")

	assert.Contains(t, agentYAML, gitlabInstallCLIScriptPath)
	assert.Contains(t, agentYAML, gitlabRunAgentJobScriptPath)
	assert.Contains(t, pollYAML, gitlabInstallCLIScriptPath)
	assert.Contains(t, pollYAML, gitlabRunPollJobScriptPath)
	assert.Contains(t, gitlabPerRepoText(t, gitlabRunAgentJobScriptPath), gitlabPinCIJobIdentityScriptPath)
	assert.Contains(t, gitlabPerRepoText(t, gitlabRunPollJobScriptPath), gitlabPinCIJobIdentityScriptPath)

	assert.NotContains(t, agentYAML, "set -euo pipefail")
	assert.NotContains(t, pollYAML, "set -euo pipefail")
	assert.NotContains(t, agentYAML, "HMAC_MESSAGE=$(printf")
	assert.NotContains(t, pollYAML, "FULLSEND_JOB_KIND=poller")

	assert.Contains(t, gitlabPerRepoText(t, gitlabInstallCLIScriptPath), "__FULLSEND_VERSION__")
	assert.Contains(t, gitlabPerRepoText(t, gitlabRunPollJobScriptPath), "fullsend poll")
	assert.Contains(t, gitlabPerRepoText(t, gitlabRunAgentJobScriptPath), `fullsend run "${STAGE}"`)
	assert.Contains(t, gitlabPerRepoText(t, gitlabRunAgentJobScriptPath), gitlabCheckoutMRSourceScriptPath)
	assert.Contains(t, gitlabPerRepoText(t, gitlabRunAgentJobScriptPath), `--target-repo "${_FS_TARGET_REPO}"`)
}

func TestCollectGitLabPerRepoInstallFiles_IncludesExtractedJobScripts(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, nil, nil, "", "")
	require.NoError(t, err)
	found := map[string]bool{}
	for _, f := range files {
		found[f.Path] = true
	}
	for _, path := range []string{
		gitlabInstallCLIScriptPath,
		gitlabPinCIJobIdentityScriptPath,
		gitlabRunPollJobScriptPath,
		gitlabRunAgentJobScriptPath,
		gitlabCheckoutMRSourceScriptPath,
	} {
		assert.True(t, found[path], "install files must include %s", path)
	}
}

func TestGitLabNoPerStageTemplates(t *testing.T) {
	perStageFiles := []string{
		".gitlab/ci/fullsend-review.yml",
		".gitlab/ci/fullsend-code.yml",
		".gitlab/ci/fullsend-fix.yml",
		".gitlab/ci/fullsend-retro.yml",
		".gitlab/ci/fullsend-triage.yml",
		".gitlab/ci/fullsend-prioritize.yml",
	}
	for _, path := range perStageFiles {
		_, err := GitLabPerRepoFile(path)
		assert.Error(t, err, "per-stage template %s should not exist — use fullsend-agent.yml", path)
	}
}

// TestGitLabAgentTemplateExportsGoogleCloudProject guards the Vertex ADC
// contract for Pi's google-vertex (Gemini) provider. GitHub Actions gets
// GOOGLE_CLOUD_PROJECT from google-github-actions/auth; the GitLab scaffold
// does a manual WIF exchange and must export it itself. Claude-on-Vertex
// still uses ANTHROPIC_VERTEX_PROJECT_ID; Pi only maps that onto
// GOOGLE_CLOUD_PROJECT on the anthropic-vertex path (#7577).
func TestGitLabAgentTemplateExportsGoogleCloudProject(t *testing.T) {
	s := gitlabAgentScaffold(t)

	assert.Contains(t, s, `export GOOGLE_CLOUD_PROJECT="${FULLSEND_GCP_PROJECT_ID}"`)
	assert.Contains(t, s, `export ANTHROPIC_VERTEX_PROJECT_ID="${FULLSEND_GCP_PROJECT_ID}"`)
	assert.Contains(t, s, `export GOOGLE_APPLICATION_CREDENTIALS="${GCP_CRED_CONFIG_FILE}"`)
	assert.Contains(t, s, `export CLOUD_ML_REGION="${FULLSEND_GCP_REGION}"`)

	projectIdx := strings.Index(s, `export GOOGLE_CLOUD_PROJECT="${FULLSEND_GCP_PROJECT_ID}"`)
	runIdx := strings.Index(s, `fullsend run "${STAGE}"`)
	require.Greater(t, projectIdx, 0, "GOOGLE_CLOUD_PROJECT export must exist")
	require.Greater(t, runIdx, 0, "fullsend run must exist")
	assert.Less(t, projectIdx, runIdx,
		"GOOGLE_CLOUD_PROJECT must be exported before fullsend run is invoked")
}
