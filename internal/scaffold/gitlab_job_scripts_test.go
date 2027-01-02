package scaffold

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeGitLabScript(t *testing.T, dir, relPath string) string {
	t.Helper()
	content, err := GitLabPerRepoFile(relPath)
	require.NoError(t, err)
	require.NotEmpty(t, content)
	path := filepath.Join(dir, relPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, content, 0o644))
	return path
}

// setupPinnedConfigOrigin makes root a git checkout with an "origin"
// remote on branch "main", so run-agent-job.sh's trusted-config fetch
// (`git fetch origin "${FULLSEND_PINNED_REF}" --depth=1`) succeeds.
// That fetch is unconditional (fail-closed on FULLSEND_PINNED_REF, not
// gated on the overridable CI_DEFAULT_BRANCH), so any run-agent-job.sh
// test whose STAGE reaches past HMAC dispatch verification needs this,
// even when the test has nothing to do with the trusted-config content
// itself. Callers that do care about the config content should commit
// their own .fullsend/config.yaml into the upstream repo instead of
// calling this helper directly.
func setupPinnedConfigOrigin(t *testing.T, root string) {
	t.Helper()
	upstream := t.TempDir()
	initGitRepo(t, upstream)
	commitFile(t, upstream, ".fullsend/config.yaml", "kill_switch: false\n", "trusted config")
	initGitRepo(t, root)
	gitCmd(t, root, "remote", "add", "origin", upstream)
}

func TestRunPollJobScript_RejectsInvalidPollMode(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

	st := &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", "main"),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"schedule"}`,
	}
	srv := startPinAPI(t, st)
	t.Cleanup(srv.Close)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_FORGE_TOKEN=shared-pat",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_POLL_MODE=bogus",
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=group/project",
		"CI_SERVER_URL=https://gitlab.example",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "FULLSEND_POLL_MODE must be 'slash', 'events' or 'jira'")
}

func TestRunPollJobScript_DebugTraceAborts(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = []string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"CI_DEBUG_TRACE=true",
		"FULLSEND_FORGE_TOKEN=shared-pat",
	}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "CI_DEBUG_TRACE enabled")
}

// TestRunPollJobScript_DebugTraceAbortsOnTruthyVariants covers non-"true"
// values gitlab-runner also treats as enabling debug tracing (Go
// strconv.ParseBool accepts "1", "t"/"T", "true"/"TRUE"/"True"). An
// exact-match guard would miss these and let a debug-trace pipeline dump
// secrets at job init.
func TestRunPollJobScript_DebugTraceAbortsOnTruthyVariants(t *testing.T) {
	for _, v := range []string{"1", "TRUE", "T"} {
		t.Run(v, func(t *testing.T) {
			root := t.TempDir()
			writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
			script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

			cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
			cmd.Env = []string{
				"SCRIPT=" + script,
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"CI_PROJECT_DIR=" + root,
				"CI_DEBUG_TRACE=" + v,
				"FULLSEND_FORGE_TOKEN=shared-pat",
			}
			out, err := cmd.CombinedOutput()
			require.Error(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, string(out), "CI_DEBUG_TRACE enabled")
		})
	}
}

// TestRunAgentJobScript_DebugTraceAbortsOnTruthyVariants is the
// run-agent-job.sh counterpart of TestRunPollJobScript_DebugTraceAbortsOnTruthyVariants.
func TestRunAgentJobScript_DebugTraceAbortsOnTruthyVariants(t *testing.T) {
	for _, v := range []string{"1", "TRUE", "T"} {
		t.Run(v, func(t *testing.T) {
			root := t.TempDir()
			writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
			script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

			cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
			cmd.Env = []string{
				"SCRIPT=" + script,
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"CI_PROJECT_DIR=" + root,
				"CI_DEBUG_TRACE=" + v,
				"FULLSEND_FORGE_TOKEN=shared-pat",
			}
			out, err := cmd.CombinedOutput()
			require.Error(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, string(out), "CI_DEBUG_TRACE enabled")
		})
	}
}

func TestRunPollJobScript_BlanksSiblingSecretsBeforePoll(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

	st := &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", "main"),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"schedule"}`,
		userIDByPAT:  map[string]int{"poll-pat": 10, "analyst-pat": 55, "coder-pat": 66},
	}
	srv := startPinAPI(t, st)
	t.Cleanup(srv.Close)

	bin := t.TempDir()
	writeStub := func(name, body string) {
		path := filepath.Join(bin, name)
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755))
	}
	writeStub("fullsend", "echo POLL_RAN\necho POLL_ANALYST_USER_ID=\"${FULLSEND_GITLAB_ANALYST_USER_ID-unset}\"\necho POLL_CODER_USER_ID=\"${FULLSEND_GITLAB_CODER_USER_ID-unset}\"\nexit 0\n")

	cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$SCRIPT"; echo ANALYST="${FULLSEND_GITLAB_ANALYST_TOKEN-unset}"; echo CODER="${FULLSEND_GITLAB_CODER_TOKEN-unset}"; echo SHARED="${FULLSEND_FORGE_TOKEN-unset}"; echo JOB="${FULLSEND_JOB_TOKEN-unset}"; echo TRIGGER="${FULLSEND_TRIGGER_TOKEN-unset}"; echo ACCOUNT_TRIGGER="${FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN-unset}"; echo WEBHOOK_SECRET="${FULLSEND_WEBHOOK_SECRET-unset}"; echo JIRA_TOKEN="${FULLSEND_JIRA_TOKEN-unset}"; echo JIRA_EMAIL="${FULLSEND_JIRA_EMAIL-unset}"; echo JIRA_CLIENT_ID="${FULLSEND_JIRA_CLIENT_ID-unset}"; echo JIRA_CLIENT_SECRET="${FULLSEND_JIRA_CLIENT_SECRET-unset}"`)
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poll-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"FULLSEND_GITLAB_CODER_TOKEN=coder-pat",
		"FULLSEND_FORGE_TOKEN=shared-pat",
		"FULLSEND_TRIGGER_TOKEN=trigger-bearer",
		"FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN=account-bearer",
		"FULLSEND_WEBHOOK_SECRET=webhook-secret",
		"FULLSEND_JIRA_TOKEN=jira-api-token",
		"FULLSEND_JIRA_EMAIL=jira@example.com",
		"FULLSEND_JIRA_CLIENT_ID=jira-client-id",
		"FULLSEND_JIRA_CLIENT_SECRET=jira-client-secret",
		"FULLSEND_POLL_MODE=events",
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=group/project",
		"CI_SERVER_URL=https://gitlab.example",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)
	assert.Contains(t, got, "POLL_RAN")
	// The Analyst's numeric ID (never its token) reaches `fullsend poll`
	// so the poller can retain the Analyst's changes-requested markers
	// in distinct-role installations (#8807), and the Coder's numeric ID
	// so the poller can exempt the coder's own MRs from the
	// fullsend-fix opt-in gate (#7421).
	assert.Contains(t, got, "POLL_ANALYST_USER_ID=55")
	assert.Contains(t, got, "POLL_CODER_USER_ID=66")
	assert.NotContains(t, got, "coder-pat")
	assert.NotContains(t, got, "analyst-pat")
	assert.Contains(t, got, "ANALYST=unset")
	assert.Contains(t, got, "CODER=unset")
	assert.Contains(t, got, "SHARED=unset")
	assert.Contains(t, got, "JOB=poll-pat")
	assert.Contains(t, got, "TRIGGER=unset", "the webhook trigger bearer must not outlive the job preamble")
	assert.Contains(t, got, "ACCOUNT_TRIGGER=unset", "the account trigger bearer must not outlive the job preamble")
	assert.Contains(t, got, "WEBHOOK_SECRET=unset", "the webhook secret must not outlive the job preamble")
	assert.Contains(t, got, "JIRA_TOKEN=unset", "the Jira token must not reach the slash/events poller")
	assert.Contains(t, got, "JIRA_EMAIL=unset", "the Jira email must not reach the slash/events poller")
	assert.Contains(t, got, "JIRA_CLIENT_ID=unset", "the Jira OAuth client ID must not reach the slash/events poller")
	assert.Contains(t, got, "JIRA_CLIENT_SECRET=unset", "the Jira OAuth client secret must not reach the slash/events poller")
	assert.NotContains(t, got, "jira-api-token")
	assert.NotContains(t, got, "jira-client-secret")
}

// TestRunPollJobScript_JiraModeRunsJiraPoller covers the Jira poll mode the
// job rules select for the "fullsend jira poll" schedule (#9108): the Jira
// credentials reach `fullsend poll --input-driver jira-poll` alone, with no
// Jira site, project or query argument, while sibling role and webhook
// credentials are still blanked.
func TestRunPollJobScript_JiraModeRunsJiraPoller(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

	st := &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", "main"),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"schedule"}`,
		userIDByPAT:  map[string]int{"poll-pat": 10, "analyst-pat": 55},
	}
	srv := startPinAPI(t, st)
	t.Cleanup(srv.Close)

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte("#!/bin/sh\n"+
		"echo POLL_ARGS=\"$*\"\n"+
		"echo POLL_JIRA_TOKEN=\"${FULLSEND_JIRA_TOKEN-unset}\"\n"+
		"echo POLL_JIRA_EMAIL=\"${FULLSEND_JIRA_EMAIL-unset}\"\n"+
		"echo POLL_JIRA_CLIENT_ID=\"${FULLSEND_JIRA_CLIENT_ID-unset}\"\n"+
		"echo POLL_JIRA_CLIENT_SECRET=\"${FULLSEND_JIRA_CLIENT_SECRET-unset}\"\n"+
		"echo POLL_REF=\"${CI_COMMIT_REF_NAME-unset}\"\n"+
		"exit 0\n"), 0o755))

	cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$SCRIPT"; echo ANALYST="${FULLSEND_GITLAB_ANALYST_TOKEN-unset}"; echo TRIGGER="${FULLSEND_TRIGGER_TOKEN-unset}"; echo WEBHOOK_SECRET="${FULLSEND_WEBHOOK_SECRET-unset}"`)
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poll-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"FULLSEND_TRIGGER_TOKEN=trigger-bearer",
		"FULLSEND_WEBHOOK_SECRET=webhook-secret",
		"FULLSEND_JIRA_TOKEN=jira-api-token",
		"FULLSEND_JIRA_EMAIL=jira@example.com",
		"FULLSEND_JIRA_CLIENT_ID=jira-client-id",
		"FULLSEND_JIRA_CLIENT_SECRET=jira-client-secret",
		"FULLSEND_POLL_MODE=jira",
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=group/project",
		"CI_SERVER_URL=https://gitlab.example",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)
	assert.Contains(t, got, "POLL_ARGS=poll --input-driver jira-poll --target-forge gitlab --project group/project --gitlab-url "+srv.URL+" --fullsend-dir .fullsend\n")
	assert.NotContains(t, got, "--mode", "the slash/events poller does not run in Jira mode")
	assert.Contains(t, got, "POLL_JIRA_TOKEN=jira-api-token", "the Jira poller receives the Jira token")
	assert.Contains(t, got, "POLL_JIRA_EMAIL=jira@example.com", "the Jira poller receives the optional Jira email")
	assert.Contains(t, got, "POLL_JIRA_CLIENT_ID=jira-client-id", "the Jira poller receives the OAuth client ID")
	assert.Contains(t, got, "POLL_JIRA_CLIENT_SECRET=jira-client-secret", "the Jira poller receives the OAuth client secret")
	assert.Contains(t, got, "POLL_REF=main", "the Jira poller dispatches to the pinned ref")
	assert.Contains(t, got, "ANALYST=unset")
	assert.Contains(t, got, "TRIGGER=unset")
	assert.Contains(t, got, "WEBHOOK_SECRET=unset")
}

// The jira-poll driver keeps no per-issue lock (ADR 0085), so on GitLab this
// resource group is what keeps two poll cycles of one mode from overlapping.
func TestPollJobResourceGroup(t *testing.T) {
	var jobs map[string]struct {
		ResourceGroup string `yaml:"resource_group"`
	}
	gitlabLastYAMLDocument(t, ".gitlab/ci/fullsend-poll.yml", &jobs)
	job, ok := jobs["$[[ inputs.schedule_name | expand_vars ]]"]
	require.True(t, ok, "the scheduled poll job must exist")
	assert.Equal(t, "fullsend-poll-$FULLSEND_POLL_MODE", job.ResourceGroup)
}

// Control-plane jobs never read git history, so they fetch one commit
// instead of the project's shallow clone depth (#9726).
func TestControlJobsFetchSingleCommit(t *testing.T) {
	for _, tc := range []struct{ path, job string }{
		{".gitlab/ci/fullsend-poll.yml", "$[[ inputs.schedule_name | expand_vars ]]"},
		{".gitlab/ci/fullsend-dispatcher.yml", gitlabDispatcherJobName},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var jobs map[string]struct {
				Variables map[string]any `yaml:"variables"`
			}
			gitlabLastYAMLDocument(t, tc.path, &jobs)
			job, ok := jobs[tc.job]
			require.True(t, ok, "job %q must exist", tc.job)
			assert.Equal(t, "1", job.Variables["GIT_DEPTH"])
		})
	}
}

// The same operator-supplied GitHub token used by the installer must survive
// both shipped scripts and reach the Jira poll command. No GitLab credential
// may be substituted when the operator leaves the GitHub token unset.
func TestRunPollJobScript_JiraBuiltinToken(t *testing.T) {
	var jobs map[string]struct {
		BeforeScript []string `yaml:"before_script"`
		Script       []string `yaml:"script"`
	}
	gitlabLastYAMLDocument(t, ".gitlab/ci/fullsend-poll.yml", &jobs)
	require.Len(t, jobs, 1)
	job, ok := jobs["$[[ inputs.schedule_name | expand_vars ]]"]
	require.True(t, ok, "the scheduled poll job must exist")
	commands := append([]string{"set -euo pipefail"}, job.BeforeScript...)
	commands = append(commands, job.Script...)

	for _, tt := range []struct {
		name, ghToken, githubToken string
	}{
		{name: "GITHUB_TOKEN", githubToken: "test-operator-token"},
		{name: "GH_TOKEN", ghToken: "test-gh-token"},
		{name: "both tokens preserved", ghToken: "test-gh-token", githubToken: "test-operator-token"},
		{name: "no GitHub token"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
			writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
			writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
			writeGitLabScript(t, root, gitlabRunPollJobScriptPath)
			install := writeGitLabScript(t, root, gitlabInstallCLIScriptPath)
			content, err := os.ReadFile(install)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(install, []byte(strings.Replace(string(content), "__FULLSEND_VERSION__", "v0.55.0", 1)), 0o644))

			st := &pinAPIState{
				jobJSON:      pinJobJSON("42", "100", "main"),
				projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
				branchJSON:   `{"name":"main","protected":true}`,
				pipelineJSON: `{"id":100,"source":"schedule"}`,
			}
			srv := startPinAPI(t, st)
			t.Cleanup(srv.Close)

			bin := t.TempDir()
			stub := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then
  echo 'fullsend version 0.55.0'
  exit 0
fi
test "$1" = poll
test "$2" = --input-driver
test "$3" = jira-poll
test "${GH_TOKEN:-}" = "$EXPECTED_GH_TOKEN"
test "${GITHUB_TOKEN:-}" = "$EXPECTED_GITHUB_TOKEN"
printf 'poll received expected tokens\n' > "$POLL_CALLED"
`
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(stub), 0o755))
			called := filepath.Join(root, "poll-called")
			cmd := exec.Command("bash", "-c", strings.Join(commands, "\n"))
			cmd.Dir = root
			cmd.Env = append([]string{
				"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"CI_PROJECT_DIR=" + root,
				"RUNNER_TEMP=" + t.TempDir(),
				"CI_JOB_TOKEN=test-gitlab-job-token",
				"FULLSEND_GITLAB_POLLER_TOKEN=test-poller-pat",
				"FULLSEND_JIRA_TOKEN=test-jira-token",
				"FULLSEND_POLL_MODE=jira",
				"EXPECTED_GH_TOKEN=" + tt.ghToken,
				"EXPECTED_GITHUB_TOKEN=" + tt.githubToken,
				"POLL_CALLED=" + called,
			}, pinTLSEnv(t, srv)...)
			if tt.ghToken != "" {
				cmd.Env = append(cmd.Env, "GH_TOKEN="+tt.ghToken)
			}
			if tt.githubToken != "" {
				cmd.Env = append(cmd.Env, "GITHUB_TOKEN="+tt.githubToken)
			}
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, string(out), "skipping download", "the real installer ran")
			assert.NotContains(t, string(out), "test-operator-token")
			assert.NotContains(t, string(out), "test-gh-token")
			got, err := os.ReadFile(called)
			require.NoError(t, err)
			assert.Equal(t, "poll received expected tokens\n", string(got))
		})
	}
}

// TestRunPollJobScript_AnalystUserIDLookupFailureIsNonFatal covers the
// Analyst ID export when the Analyst identity cannot be resolved (#8807):
// an inherited FULLSEND_GITLAB_ANALYST_USER_ID is never passed through, and
// the poll still runs so unrelated events keep dispatching. The table's
// per-role token column drives the Coder resolver's failure modes too
// (#7421): a lookup that returns no valid user ID warns and skips the
// export instead of failing the job, mirroring the Analyst rows — so a
// drifted resolver cannot export an unvalidated value and fail the whole
// poll.
func TestRunPollJobScript_AnalystUserIDLookupFailureIsNonFatal(t *testing.T) {
	const inheritedAnalystID = "inherited-analyst-id-sentinel"
	for _, tc := range []struct {
		name       string
		analystPAT string
		coderPAT   string
		wantWarn   string
	}{
		{name: "analyst token missing", wantWarn: "could not resolve the Analyst identity"},
		{name: "analyst lookup fails", analystPAT: "unknown-pat", wantWarn: "could not resolve the Analyst identity"},
		{name: "analyst ID invalid", analystPAT: "zero-pat", wantWarn: "no valid user ID"},
		{name: "coder ID invalid", coderPAT: "zero-pat", wantWarn: "no valid user ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
			writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
			writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
			script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

			st := &pinAPIState{
				jobJSON:      pinJobJSON("42", "100", "main"),
				projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
				branchJSON:   `{"name":"main","protected":true}`,
				pipelineJSON: `{"id":100,"source":"schedule"}`,
				userIDByPAT:  map[string]int{"poll-pat": 10, "zero-pat": 0},
			}
			srv := startPinAPI(t, st)
			t.Cleanup(srv.Close)

			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(
				"#!/bin/sh\necho POLL_ANALYST_USER_ID=\"${FULLSEND_GITLAB_ANALYST_USER_ID-unset}\"\necho POLL_CODER_USER_ID=\"${FULLSEND_GITLAB_CODER_USER_ID-unset}\"\n",
			), 0o755))

			env := []string{
				"SCRIPT=" + script,
				"PATH=" + bin + ":" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"CI_PROJECT_DIR=" + root,
				"RUNNER_TEMP=" + t.TempDir(),
				"CI_JOB_TOKEN=job-token",
				"FULLSEND_GITLAB_POLLER_TOKEN=poll-pat",
				"FULLSEND_POLL_MODE=events",
				"CI_PROJECT_ID=1",
				"CI_PROJECT_PATH=group/project",
				// Inherited from the job environment; must not reach the CLI.
				// A non-numeric sentinel cannot collide with the random
				// numeric suffix of t.TempDir() paths echoed in the output.
				"FULLSEND_GITLAB_ANALYST_USER_ID=" + inheritedAnalystID,
				"FULLSEND_GITLAB_CODER_USER_ID=inherited-coder-id-sentinel",
			}
			if tc.analystPAT != "" {
				env = append(env, "FULLSEND_GITLAB_ANALYST_TOKEN="+tc.analystPAT)
			}
			if tc.coderPAT != "" {
				env = append(env, "FULLSEND_GITLAB_CODER_TOKEN="+tc.coderPAT)
			}
			cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
			cmd.Env = append(env, pinTLSEnv(t, srv)...)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "stdout/stderr: %s", out)
			got := string(out)
			assert.Contains(t, got, "POLL_ANALYST_USER_ID=unset")
			assert.NotContains(t, got, inheritedAnalystID)
			assert.Contains(t, got, tc.wantWarn)
			// The Coder ID export (#7421) fails the same way: the inherited
			// value is discarded, the poll still runs.
			assert.Contains(t, got, "POLL_CODER_USER_ID=unset")
			assert.NotContains(t, got, "inherited-coder-id-sentinel")
		})
	}
}

// TestGitLabJobScripts_UnsetWebhookCredentialsBeforePin guards the poller,
// dispatcher and agent job scripts clearing the webhook fast-path
// credentials before the identity pin or any credential selection runs, so
// no later step or host-side script can read the trigger bearer or webhook
// secret. The agent script is checked structurally: its full behavior needs
// a signed dispatch fixture that is irrelevant to this guard.
func TestGitLabJobScripts_UnsetWebhookCredentialsBeforePin(t *testing.T) {
	for _, path := range []string{gitlabRunPollJobScriptPath, gitlabRunDispatcherJobScriptPath, gitlabRunAgentJobScriptPath} {
		t.Run(path, func(t *testing.T) {
			s := gitlabPerRepoText(t, path)
			unsetIdx := strings.Index(s, "unset FULLSEND_TRIGGER_TOKEN FULLSEND_GITLAB_TRIGGER_ACCOUNT_TOKEN FULLSEND_WEBHOOK_SECRET\n")
			require.NotEqual(t, -1, unsetIdx, "expected the webhook credential unset")
			pinIdx := strings.Index(s, ". \"${CI_PROJECT_DIR:-.}/.gitlab/ci/scripts/pin-ci-job-identity.sh\"")
			require.NotEqual(t, -1, pinIdx, "expected the identity pin to be sourced")
			assert.Less(t, unsetIdx, pinIdx, "webhook credentials must be cleared before the identity pin")
		})
	}
}

func TestRunAgentJobScript_DebugTraceAborts(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = []string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"CI_DEBUG_TRACE=true",
		"FULLSEND_FORGE_TOKEN=shared-pat",
	}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "CI_DEBUG_TRACE enabled")
}

// TestRunAgentJobScript_RejectsUserinfoAPIURL proves that a userinfo-bearing
// CI_API_V4_URL is rejected before the identity pin trusts it. run-agent-job.sh
// sources pin-ci-job-identity.sh (gitlabPinCIJobIdentityScriptPath) first, and
// that helper — not run-agent-job.sh itself — is what validates CI_API_V4_URL,
// so the fixture must install it (plus trust-ci-server-ca.sh, which it
// sources) and supply CI_JOB_TOKEN so execution actually reaches that
// validation instead of failing earlier for unrelated reasons.
func TestRunAgentJobScript_RejectsUserinfoAPIURL(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = []string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_FORGE_TOKEN=shared-pat",
		"CI_SERVER_URL=https://gitlab.example",
		"CI_SERVER_HOST=gitlab.example",
		// "${host%:*}" alone strips everything up to the last colon, so
		// this would previously resolve to hostname "gitlab.example" (a
		// match against CI_SERVER_HOST) even though the request actually
		// goes to "attacker.example" — "gitlab.example:443" is HTTP
		// userinfo here, not the host.
		"CI_API_V4_URL=https://gitlab.example:443@attacker.example/api/v4",
	}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "CI_API_V4_URL contains characters not permitted in a GitLab API root")
}

func TestInstallFullsendCLIScript_DebugTraceAborts(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	script := writeGitLabScript(t, root, gitlabInstallCLIScriptPath)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = []string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"CI_DEBUG_TRACE=true",
	}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "CI_DEBUG_TRACE enabled")
}

// installSourceBuildEnvNames lists every setting the source build must hide
// from its git calls and go build: the FS_ENV entries in install-fullsend-cli.sh
// plus the Git helper, config and TLS names it unsets in the shell.
// GIT_TRACE_PACKET and GIT_TRACE_SETUP (#10545) are a packet trace and a
// setup trace, not token- or pack-printing settings: every git call the
// source build makes and its go build must see each name absent, the way
// they see GIT_TRACE and GIT_TRACE_PACKFILE absent.
var installSourceBuildEnvNames = []string{
	"GIT_EXEC_PATH", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS", "GIT_TEMPLATE_DIR",
	"GIT_SSL_NO_VERIFY", "GIT_SSL_CAPATH", "GIT_CURL_VERBOSE", "GIT_TRACE_CURL",
	"GIT_SSL_CAINFO", "SSL_CERT_FILE", "SSL_CERT_DIR", "SSLKEYLOGFILE",
	"GIT_ASKPASS", "SSH_ASKPASS",
	"GIT_TRACE", "GIT_TRACE_PACKET", "GIT_TRACE_PERFORMANCE", "GIT_TRACE_PACKFILE", "GIT_TRACE_SETUP",
	"GIT_TRACE2", "GIT_TRACE2_EVENT", "GIT_TRACE2_PERF", "GIT_TRACE2_ENV_VARS",
	"GIT_TRACE_REDACT", "GIT_TRACE2_REDACT",
}

// installEnvDump is the stub prologue that appends one line per call to
// $GIT_ENV_LOG with NAME=value (or NAME=unset) for each of those names.
var installEnvDump = `if [ -n "${GIT_ENV_LOG:-}" ]; then { for v in ` + strings.Join(installSourceBuildEnvNames, " ") +
	`; do eval "printf '%s=%s ' \"\$v\" \"\${$v-unset}\""; done; echo; } >> "$GIT_ENV_LOG"; fi
`

// runInstallFullsendCLIScript renders install-fullsend-cli.sh with version and
// sources it with stub git, go, curl, fullsend, and uname binaries first on
// PATH. The go stub records the GOTOOLCHAIN and GOFLAGS it sees and exits
// goExit. The fullsend stub reports FULLSEND_STUB_VERSION for --version when
// that is set, and fails when FULLSEND_STUB_FAIL is set. The curl stub answers
// the latest release lookup with CURL_STUB_LATEST_TAG when that is set; every
// other request fails as offline. The uname stub prints $UNAME_M_STUB (default
// x86_64) so the release path does not depend on the host architecture (macOS
// reports arm64, which the Linux-runner script rejects).
func runInstallFullsendCLIScript(t *testing.T, version string, goExit int, env ...string) (out, goEnv string, err error) {
	t.Helper()
	return sourceInstallFullsendCLIScript(t, version, goExit, `set -euo pipefail; . "$SCRIPT"`, env...)
}

// sourceInstallFullsendCLIScript is runInstallFullsendCLIScript with the bash
// command the rendered script is sourced under left to the caller: a test can
// probe the sourcing shell's own environment after a successful source build
// (runInstallFullsendCLIScript discards that shell when bash exits).
func sourceInstallFullsendCLIScript(t *testing.T, version string, goExit int, command string, env ...string) (out, goEnv string, err error) {
	t.Helper()
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	script := writeGitLabScript(t, root, gitlabInstallCLIScriptPath)
	content, readErr := os.ReadFile(script)
	require.NoError(t, readErr)
	require.NoError(t, os.WriteFile(script, []byte(strings.Replace(string(content), "__FULLSEND_VERSION__", version, 1)), 0o644))

	bin := t.TempDir()
	goEnvLog := filepath.Join(t.TempDir(), "go-env")
	stubs := map[string]string{
		"git": "#!/bin/sh\n" + installEnvDump + "exit 0\n",
		"curl": "#!/bin/sh\nfor a; do case \"$a\" in */releases/latest) if [ -n \"${CURL_STUB_LATEST_TAG:-}\" ]; then " +
			"printf '{\"tag_name\":\"%s\"}' \"$CURL_STUB_LATEST_TAG\"; exit 0; fi ;; esac; done\n" +
			"echo 'curl stub: offline' >&2\nexit 22\n",
		"fullsend": "#!/bin/sh\nif [ -n \"${FULLSEND_STUB_FAIL:-}\" ]; then exit 127; fi\n" +
			"if [ \"$1\" = \"--version\" ] && [ -n \"${FULLSEND_STUB_VERSION:-}\" ]; then echo \"fullsend version $FULLSEND_STUB_VERSION\"; exit 0; fi\n" +
			"echo 'fullsend stub'\n",
		"uname": "#!/bin/sh\necho \"${UNAME_M_STUB:-x86_64}\"\n",
		"go": "#!/bin/sh\n" + installEnvDump + "printf 'GOTOOLCHAIN=%s GOFLAGS=%s\\n' \"${GOTOOLCHAIN-unset}\" \"${GOFLAGS-unset}\" > \"$GO_ENV_LOG\"\n" +
			"exit " + strconv.Itoa(goExit) + "\n",
	}
	for name, body := range stubs {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755))
	}

	cmd := exec.Command("bash", "-c", command)
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"GO_ENV_LOG=" + goEnvLog,
	}, env...)
	combined, err := cmd.CombinedOutput()
	if logged, readErr := os.ReadFile(goEnvLog); readErr == nil {
		goEnv = string(logged)
	}
	return string(combined), goEnv, err
}

func TestInstallFullsendCLIScript_SourceBuildNamesClearedSettings(t *testing.T) {
	out, goEnv, err := runInstallFullsendCLIScript(t, "0123456789abcdef0123456789abcdef01234567", 0,
		"GOTOOLCHAIN=local-value-not-printed", "GOFLAGS=-mod=vendor-value-not-printed", "GOENV=")
	require.NoError(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "NOTICE: building the fullsend CLI from source for untagged fullsend_ref 0123456789abcdef0123456789abcdef01234567; cleared runner settings: GOFLAGS GOTOOLCHAIN")
	assert.Contains(t, out, "pin fullsend_ref to a release version tag")
	assert.NotContains(t, out, "value-not-printed")
	// An empty value changes nothing, so it is not reported.
	assert.NotContains(t, out, "GOENV")
	// The settings are still cleared before go build runs.
	assert.Equal(t, "GOTOOLCHAIN=unset GOFLAGS=unset\n", goEnv)
}

// TestInstallFullsendCLIScript_SourceBuildClearsGitTLSAndTraceSettings
// guards the source-build fetch from GitHub: GIT_SSL_NO_VERIFY (read by
// presence, so an empty value counts), GIT_SSL_CAPATH or an ambient CA
// bundle (GIT_SSL_CAINFO, SSL_CERT_FILE, SSL_CERT_DIR, which this script
// sees before the pin clears them) would let an on-path attacker serve the
// source this job builds and runs, and
// GIT_CURL_VERBOSE/GIT_TRACE_CURL would trace the fetch. Every git call
// and go build must see them unset, and the notice names them. The packet
// and setup traces GIT_TRACE_PACKET and GIT_TRACE_SETUP (#10545) are
// covered the same way: every git invocation the source build makes and
// its go build see each name absent.
func TestInstallFullsendCLIScript_SourceBuildClearsGitTLSAndTraceSettings(t *testing.T) {
	gitLog := filepath.Join(t.TempDir(), "git-env")
	// GIT_SSL_NO_VERIFY and GIT_CURL_VERBOSE are set but empty: git acts on
	// their presence, so the notice must still name them.
	env := []string{"GIT_ENV_LOG=" + gitLog, "GIT_SSL_NO_VERIFY=", "GIT_CURL_VERBOSE="}
	want := make([]string, 0, len(installSourceBuildEnvNames))
	for _, n := range installSourceBuildEnvNames {
		if n != "GIT_SSL_NO_VERIFY" && n != "GIT_CURL_VERBOSE" {
			env = append(env, n+"=/tmp/attacker-"+strings.ToLower(n))
		}
		want = append(want, n+"=unset")
	}
	out, _, err := runInstallFullsendCLIScript(t, "0123456789abcdef0123456789abcdef01234567", 0, env...)
	require.NoError(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "cleared runner settings: GIT_EXEC_PATH GIT_CONFIG_GLOBAL GIT_CONFIG_SYSTEM GIT_CONFIG_COUNT GIT_CONFIG_PARAMETERS GIT_TEMPLATE_DIR GIT_SSL_NO_VERIFY GIT_SSL_CAPATH GIT_CURL_VERBOSE GIT_TRACE_CURL")
	assert.NotContains(t, out, "GIT_TRACE_PACKET",
		"the source-build notice must not name GIT_TRACE_PACKET: the source build neutralises it per invocation (FS_ENV), it does not join the notice-covered cleared list")
	assert.NotContains(t, out, "GIT_TRACE_SETUP",
		"the source-build notice must not name GIT_TRACE_SETUP: the source build neutralises it per invocation (FS_ENV), it does not join the notice-covered cleared list")
	logged, readErr := os.ReadFile(gitLog)
	require.NoError(t, readErr, "the git stub never ran")
	lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
	require.Len(t, lines, 5, "four git calls and go build")
	for _, line := range lines {
		assert.Equal(t, strings.Join(want, " "), strings.TrimSpace(line))
	}
}

// TestInstallFullsendCLIScript_SourceBuildKeepsPacketTraceSettingsInParentShell
// pins where the source build neutralises GIT_TRACE_PACKET and GIT_TRACE_SETUP
// (#10545): FS_ENV must carry both names as per-invocation unsets, the way it
// already carries -u GIT_TRACE and -u GIT_TRACE_PACKFILE, so no git call the
// build makes and no go build it runs sees either name — which
// TestInstallFullsendCLIScript_SourceBuildClearsGitTLSAndTraceSettings asserts
// through the stub environment dump for every git invocation and the go build.
// They must not join the script's shell-level unset list instead: that list
// runs in every job before the identity pin, and a variable already unset
// there would keep the pin's job-log notice from naming the two names when the
// runner had set them (see TestPinCIJobIdentity_ClearsPacketTraceSettingsInParentShell).
// The job shell therefore still carries the runner's values after the script
// is sourced, which is what this test probes.
func TestInstallFullsendCLIScript_SourceBuildKeepsPacketTraceSettingsInParentShell(t *testing.T) {
	probe := `set -euo pipefail; . "$SCRIPT"` +
		`; echo PARENT_GIT_TRACE_PACKET="${GIT_TRACE_PACKET+SET}"` +
		`; echo PARENT_GIT_TRACE_SETUP="${GIT_TRACE_SETUP+SET}"`
	out, _, err := sourceInstallFullsendCLIScript(t, "0123456789abcdef0123456789abcdef01234567", 0, probe,
		"GIT_TRACE_PACKET=1", "GIT_TRACE_SETUP=1")
	require.NoError(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "PARENT_GIT_TRACE_PACKET=SET\n",
		"the source build must neutralise GIT_TRACE_PACKET per invocation (FS_ENV), not unset it in the job shell")
	assert.Contains(t, out, "PARENT_GIT_TRACE_SETUP=SET\n",
		"the source build must neutralise GIT_TRACE_SETUP per invocation (FS_ENV), not unset it in the job shell")
}

func TestInstallFullsendCLIScript_SourceBuildWithoutSettingsHasNoNotice(t *testing.T) {
	out, goEnv, err := runInstallFullsendCLIScript(t, "0123456789abcdef0123456789abcdef01234567", 0)
	require.NoError(t, err, "stdout/stderr: %s", out)
	assert.NotContains(t, out, "NOTICE")
	assert.NotContains(t, out, "cleared")
	assert.Equal(t, "GOTOOLCHAIN=unset GOFLAGS=unset\n", goEnv)
}

func TestInstallFullsendCLIScript_SourceBuildFailureGivesGuidance(t *testing.T) {
	out, _, err := runInstallFullsendCLIScript(t, "0123456789abcdef0123456789abcdef01234567", 1,
		"GOTOOLCHAIN=local", "GIT_CONFIG_GLOBAL=/etc/runner-gitconfig")
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "ERROR: source build of the fullsend CLI failed for untagged fullsend_ref 0123456789abcdef0123456789abcdef01234567")
	assert.Contains(t, out, "The build ran without these runner settings, which it clears before building: GIT_CONFIG_GLOBAL GOTOOLCHAIN")
	assert.Contains(t, out, "Pin fullsend_ref to a release version tag to download the release binary instead")
	assert.Contains(t, out, "The build also ignores any CA bundle in the job environment and uses the system CA store")
	assert.NotContains(t, out, "fullsend stub")

	// With nothing cleared, the failure still points at the release pin.
	out, _, err = runInstallFullsendCLIScript(t, "0123456789abcdef0123456789abcdef01234567", 1)
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "ERROR: source build of the fullsend CLI failed")
	assert.NotContains(t, out, "The build ran without these runner settings")
	assert.Contains(t, out, "Pin fullsend_ref to a release version tag")
}

func TestInstallFullsendCLIScript_ReleasePinDoesNotClearSettings(t *testing.T) {
	// The curl stub fails the download; the release path must neither report
	// nor clear the runner's Go settings.
	out, goEnv, err := runInstallFullsendCLIScript(t, "v0.48.1", 0, "GOTOOLCHAIN=local")
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "curl stub: offline")
	assert.NotContains(t, out, "NOTICE")
	assert.NotContains(t, out, "cleared")
	assert.Empty(t, goEnv)
}

func TestInstallFullsendCLIScript_ReleasePinMatchingImageSkipsDownload(t *testing.T) {
	// The curl stub fails every download, so success proves none was attempted.
	out, goEnv, err := runInstallFullsendCLIScript(t, "v0.55.0", 0, "FULLSEND_STUB_VERSION=0.55.0")
	require.NoError(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "fullsend CLI v0.55.0 is already installed in the runner image; skipping download")
	assert.NotContains(t, out, "curl stub: offline")
	assert.Empty(t, goEnv, "no source build")
	assert.Contains(t, out, "fullsend version 0.55.0")
}

func TestInstallFullsendCLIScript_ReleasePinMismatchDownloads(t *testing.T) {
	for name, env := range map[string][]string{
		"older release":         {"FULLSEND_STUB_VERSION=0.54.0"},
		"prerelease of the pin": {"FULLSEND_STUB_VERSION=0.55.0-rc1"},
		"dev build":             {"FULLSEND_STUB_VERSION=dev-abc1234"},
		"unparseable output":    nil,
		"broken binary":         {"FULLSEND_STUB_FAIL=1"},
	} {
		t.Run(name, func(t *testing.T) {
			out, goEnv, err := runInstallFullsendCLIScript(t, "v0.55.0", 0, env...)
			require.Error(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, out, "curl stub: offline")
			assert.NotContains(t, out, "skipping download")
			assert.Empty(t, goEnv)
		})
	}
}

func TestInstallFullsendCLIScript_LatestMatchingImageSkipsDownload(t *testing.T) {
	out, goEnv, err := runInstallFullsendCLIScript(t, "latest", 0,
		"CURL_STUB_LATEST_TAG=v0.55.0", "FULLSEND_STUB_VERSION=0.55.0")
	require.NoError(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "fullsend CLI v0.55.0 is already installed in the runner image; skipping download")
	assert.NotContains(t, out, "curl stub: offline")
	assert.Empty(t, goEnv)
}

func TestInstallFullsendCLIScript_LatestWithOutdatedImageDownloads(t *testing.T) {
	// A cached :latest image that predates the newest release still downloads.
	out, _, err := runInstallFullsendCLIScript(t, "latest", 0,
		"CURL_STUB_LATEST_TAG=v0.56.0", "FULLSEND_STUB_VERSION=0.55.0")
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "curl stub: offline")
	assert.NotContains(t, out, "skipping download")
}

func TestInstallFullsendCLIScript_SourcePinIgnoresImageVersion(t *testing.T) {
	// A SHA pin always builds from source, even when the image CLI reports
	// the same string.
	const sha = "0123456789abcdef0123456789abcdef01234567"
	out, goEnv, err := runInstallFullsendCLIScript(t, sha, 0, "FULLSEND_STUB_VERSION="+sha)
	require.NoError(t, err, "stdout/stderr: %s", out)
	assert.NotContains(t, out, "skipping download")
	assert.Equal(t, "GOTOOLCHAIN=unset GOFLAGS=unset\n", goEnv)
}

func TestInstallFullsendCLIScript_ReleasePinArchitecture(t *testing.T) {
	// aarch64 maps to a supported arch and proceeds to the (failing) download.
	out, _, err := runInstallFullsendCLIScript(t, "v0.48.1", 0, "UNAME_M_STUB=aarch64")
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "curl stub: offline")
	assert.NotContains(t, out, "unsupported architecture")

	// Anything else is rejected before any download is attempted.
	out, _, err = runInstallFullsendCLIScript(t, "v0.48.1", 0, "UNAME_M_STUB=arm64")
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "ERROR: unsupported architecture: arm64 (supported: x86_64, aarch64)")
	assert.NotContains(t, out, "curl stub")
}

func TestRunPollJobScript_DeniesNonSchedulePinnedSource(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

	st := &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", "main"),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"api"}`,
	}
	srv := startPinAPI(t, st)
	t.Cleanup(srv.Close)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_POLL_MODE=events",
		"CI_PIPELINE_SOURCE=schedule",
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=group/project",
		"CI_SERVER_URL=https://gitlab.example",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "disjoint allowlist deny")
	assert.NotContains(t, string(out), "fullsend poll")
}

func TestRunAgentJobScript_DeniesParentPipelinePinnedSource(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	st := &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", "main"),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"parent_pipeline"}`,
	}
	srv := startPinAPI(t, st)
	t.Cleanup(srv.Close)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"STAGE=triage",
		"CI_PIPELINE_SOURCE=api",
		"CI_PROJECT_ID=1",
		"CI_PIPELINE_ID=99",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "disjoint allowlist deny")
	assert.NotContains(t, string(out), "HMAC")
}

func TestRunAgentJobScript_DebugTraceAbortsBeforePin(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = []string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"CI_DEBUG_TRACE=true",
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_FORGE_TOKEN=shared-pat",
	}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "CI_DEBUG_TRACE enabled")
	assert.NotContains(t, string(out), "CI_JOB_TOKEN job lookup")
}

func TestRunPollJobScript_DebugTraceAbortsBeforePin(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = []string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"CI_DEBUG_TRACE=true",
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_FORGE_TOKEN=shared-pat",
	}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "CI_DEBUG_TRACE enabled")
	assert.NotContains(t, string(out), "CI_JOB_TOKEN job lookup")
}

// TestRunAgentJobScript_UserlessPipelineRefetchesWithPinnedIDs exercises
// the run-agent-job.sh bot-identity block's PAT re-fetch path (some
// GitLab versions omit .user on the job-token pipeline GET). It also
// exercises the pin-ci-job-identity.sh project/branch/pipeline GET
// routes with a fail-closed-relevant assertion: the re-fetch must key
// off the pinned project/pipeline IDs, never the overridable
// CI_PROJECT_ID / CI_PIPELINE_ID pipeline variables.
func TestRunAgentJobScript_UserlessPipelineRefetchesWithPinnedIDs(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	var sawPinnedRefetch atomic.Bool
	var sawUnpinnedRefetch atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
	})
	mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/repository/branches/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
		case strings.Contains(path, "/pipelines/"):
			if strings.Contains(path, "/projects/1/pipelines/99") {
				sawUnpinnedRefetch.Store(true)
			}
			if strings.Contains(path, "/projects/42/pipelines/100") && r.Header.Get("PRIVATE-TOKEN") != "" {
				sawPinnedRefetch.Store(true)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
				return
			}
			// The JOB-TOKEN pin call (and any other pipeline GET) gets the
			// user-less payload that forces the PAT re-fetch below.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":100,"source":"api"}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`))
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"STAGE=triage",
		"FULLSEND_POLL_JOB_URL=https://${PROTECTED_VARIABLE}/private",
		"RESOURCE_KEY=test-key",
		"CI_PIPELINE_SOURCE=api",
		// Deliberately different from the pinned project/pipeline (42/100)
		// so a passing assertion below proves the re-fetch used the pinned
		// IDs, not these overridable CI variables.
		"CI_PROJECT_ID=1",
		"CI_PIPELINE_ID=99",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "FULLSEND_DISPATCH_SECRET is not configured")
	assert.NotContains(t, string(out), "Dispatched by:")
	assert.NotContains(t, string(out), "PROTECTED_VARIABLE")
	assert.True(t, sawPinnedRefetch.Load(), "PAT re-fetch must use the pinned project/pipeline IDs")
	assert.False(t, sawUnpinnedRefetch.Load(), "PAT re-fetch must not use the overridable CI_PROJECT_ID/CI_PIPELINE_ID")
}

// computeDispatchHMAC builds the HMAC run-agent-job.sh's dispatch
// verification checks, matching the field order and printf format of
// HMAC_MESSAGE in run-agent-job.sh.
func computeDispatchHMAC(secret string, actorID, eventPayloadB64, eventType, pollJobURL, isFork, mrAuthorID, originatingURL, repoFullName, resourceKey, stage, statusIID string) string {
	message := strings.Join([]string{
		"ACTOR_ID=" + actorID,
		"EVENT_PAYLOAD_B64=" + eventPayloadB64,
		"EVENT_TYPE=" + eventType,
		"FULLSEND_POLL_JOB_URL=" + pollJobURL,
		"IS_FORK=" + isFork,
		"MR_AUTHOR_ID=" + mrAuthorID,
		"ORIGINATING_URL=" + originatingURL,
		"REPO_FULL_NAME=" + repoFullName,
		"RESOURCE_KEY=" + resourceKey,
		"STAGE=" + stage,
		"STATUS_IID=" + statusIID,
	}, "\n")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

// TestRunAgentJobScript_UsesPinnedProjectIDForPATCalls is a regression
// test for the secret-exposure finding: after a successful identity pin,
// project-scoped PAT-bearing calls must use FULLSEND_PINNED_PROJECT_ID
// (from the CI_JOB_TOKEN job record), never the overridable CI_PROJECT_ID
// pipeline variable. Exercises the resource-group self-heal PUT (runs
// pre-HMAC-verification, on the poller PAT) and the Developer-access
// members lookup (runs post-HMAC-verification, on the role PAT) — the
// two call sites reachable without also standing up the fix-stage MR
// checkout (checkout-mr-source.sh).
func TestRunAgentJobScript_UsesPinnedProjectIDForPATCalls(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	var sawPinnedResourceGroup, sawUnpinnedResourceGroup atomic.Bool
	var sawPinnedMembers, sawUnpinnedMembers atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
	})
	mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/repository/branches/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
		case strings.Contains(path, "/pipelines/"):
			// Includes .user so the bot-identity block does not need the
			// userless-pipeline PAT re-fetch (covered by a separate test).
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
		case strings.Contains(path, "/resource_groups/"):
			if strings.Contains(path, "/projects/1/resource_groups/") {
				sawUnpinnedResourceGroup.Store(true)
			}
			if strings.Contains(path, "/projects/42/resource_groups/") {
				sawPinnedResourceGroup.Store(true)
			}
			w.WriteHeader(http.StatusOK)
		case strings.Contains(path, "/members/all/"):
			if strings.Contains(path, "/projects/1/members/all/") {
				sawUnpinnedMembers.Store(true)
			}
			if strings.Contains(path, "/projects/42/members/all/") {
				sawPinnedMembers.Store(true)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_level":40}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`))
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	bin := t.TempDir()
	fullsendStub := filepath.Join(bin, "fullsend")
	require.NoError(t, os.WriteFile(fullsendStub, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	const secret = "test-hmac-secret"
	hmacHex := computeDispatchHMAC(secret, "5", "", "", "", "", "", "", "", "test-key", "triage", "")

	// The trusted-config fetch (CONFIG_YAML/kill-switch) now always runs
	// against FULLSEND_PINNED_REF, so `root` must be a real git checkout
	// with an "origin" remote for `git fetch origin main --depth=1` to
	// succeed.
	setupPinnedConfigOrigin(t, root)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Dir = root
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"STAGE=triage",
		"RESOURCE_KEY=test-key",
		"ACTOR_ID=5",
		"FULLSEND_DISPATCH_SECRET=" + secret,
		"FULLSEND_DISPATCH_HMAC=" + hmacHex,
		"CI_PROJECT_PATH=group/project",
		"CI_PIPELINE_URL=https://gitlab.example/group/project/-/pipelines/100",
		// Deliberately different from the pinned project (42) so a passing
		// assertion below proves these calls used the pinned project id,
		// not this overridable CI variable.
		"CI_PROJECT_ID=1",
	}, pinAgentJobEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)

	assert.True(t, sawPinnedResourceGroup.Load(), "resource-group PUT must use the pinned project id")
	assert.False(t, sawUnpinnedResourceGroup.Load(), "resource-group PUT must not use the overridable CI_PROJECT_ID")
	assert.True(t, sawPinnedMembers.Load(), "members lookup must use the pinned project id")
	assert.False(t, sawUnpinnedMembers.Load(), "members lookup must not use the overridable CI_PROJECT_ID")
}

// TestRunPollJobScript_UsesPinnedIdentityForCLIArgs is a regression test
// for the secret-exposure finding on the `fullsend poll` invocation: after
// a successful identity pin, --project and --gitlab-url must come from
// FULLSEND_PINNED_PROJECT_PATH / FULLSEND_PINNED_GITLAB_URL (the
// CI_JOB_TOKEN job record via pin-ci-job-identity.sh), never the
// overridable CI_PROJECT_PATH / CI_SERVER_URL / FULLSEND_GITLAB_URL
// pipeline variables.
func TestRunPollJobScript_UsesPinnedIdentityForCLIArgs(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

	st := &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", "main"),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"pinned/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"schedule"}`,
	}
	srv := startPinAPI(t, st)
	t.Cleanup(srv.Close)

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte("#!/bin/sh\necho FULLSEND_ARGS: \"$@\"\n"), 0o755))

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_POLL_MODE=events",
		// Deliberately distinct from the pinned project path/API root so a
		// passing assertion below proves the poll CLI args use the pinned
		// identity, not these overridable pipeline variables.
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=unpinned/project",
		"CI_SERVER_URL=https://unpinned.example",
		"FULLSEND_GITLAB_URL=https://also-unpinned.example",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)
	assert.Contains(t, got, "--project pinned/project")
	assert.Contains(t, got, "--gitlab-url "+srv.URL)
	assert.NotContains(t, got, "unpinned/project")
	assert.NotContains(t, got, "unpinned.example")
}

// TestRunPollJobScript_UsesPinnedRefForDispatch is a regression test for
// the runtime-mechanism finding on the `fullsend poll` invocation:
// internal/cli/poll.go's pipelineRef (the ref new dispatched pipelines
// target) comes from CI_COMMIT_REF_NAME, falling back to
// CI_DEFAULT_BRANCH — both overridable pipeline variables, unlike this
// poller job's own identity, which pin-ci-job-identity.sh already pins
// to FULLSEND_PINNED_REF. run-poll-job.sh must export CI_COMMIT_REF_NAME
// from FULLSEND_PINNED_REF before invoking `fullsend poll`, overriding
// whatever CI_COMMIT_REF_NAME/CI_DEFAULT_BRANCH a trigger-influenced
// pipeline/schedule variable set it to.
func TestRunPollJobScript_UsesPinnedRefForDispatch(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunPollJobScriptPath)

	st := &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", "main"),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"pinned/project"}`,
		branchJSON:   `{"name":"main","protected":true}`,
		pipelineJSON: `{"id":100,"source":"schedule"}`,
	}
	srv := startPinAPI(t, st)
	t.Cleanup(srv.Close)

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(
		"#!/bin/sh\necho CI_COMMIT_REF_NAME: \"$CI_COMMIT_REF_NAME\"\n",
	), 0o755))

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_POLL_MODE=events",
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=pinned/project",
		// Deliberately distinct from the pinned ref (main) so a passing
		// assertion below proves the dispatch ref `fullsend poll` sees
		// comes from FULLSEND_PINNED_REF, not these overridable pipeline
		// variables — including the poller job's own predefined
		// CI_COMMIT_REF_NAME, which normally matches the pinned ref but
		// is still an overridable variable an attacker-controlled
		// project/schedule variable of the same name could shadow.
		"CI_COMMIT_REF_NAME=attacker-ref",
		"CI_DEFAULT_BRANCH=attacker-ref",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)
	assert.Contains(t, got, "CI_COMMIT_REF_NAME: main")
	assert.NotContains(t, got, "CI_COMMIT_REF_NAME: attacker-ref")
}

// TestRunAgentJobScript_UsesPinnedIdentityForStatusRepo is a regression
// test for the secret-exposure finding on the `fullsend run` invocation:
// after a successful identity pin, --status-repo must come from
// FULLSEND_PINNED_PROJECT_PATH (the CI_JOB_TOKEN job record), never the
// overridable CI_PROJECT_PATH pipeline variable. CI_SERVER_URL and
// CI_SERVER_HOST match the pinned URL here, since a mismatch stops the job
// before `fullsend run` (see
// TestRunAgentJobScript_ChecksCIServerOriginAgainstPinnedURL); the pinned
// GitLab URL itself is covered by
// TestRunAgentJobScript_UsesPinnedGitLabURLForFullsendRun.
func TestRunAgentJobScript_UsesPinnedIdentityForStatusRepo(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
	})
	mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/repository/branches/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
		case strings.Contains(path, "/pipelines/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
		case strings.Contains(path, "/resource_groups/"):
			w.WriteHeader(http.StatusOK)
		case strings.Contains(path, "/members/all/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_level":40}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"pinned/project"}`))
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte("#!/bin/sh\necho FULLSEND_ARGS: \"$@\"\n"), 0o755))

	const secret = "test-hmac-secret"
	hmacHex := computeDispatchHMAC(secret, "5", "", "", "", "", "", "", "", "test-key", "triage", "")

	// The trusted-config fetch (CONFIG_YAML/kill-switch) now always runs
	// against FULLSEND_PINNED_REF, so `root` must be a real git checkout
	// with an "origin" remote for `git fetch origin main --depth=1` to
	// succeed.
	setupPinnedConfigOrigin(t, root)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Dir = root
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"STAGE=triage",
		"RESOURCE_KEY=test-key",
		"ACTOR_ID=5",
		"FULLSEND_DISPATCH_SECRET=" + secret,
		"FULLSEND_DISPATCH_HMAC=" + hmacHex,
		"CI_PIPELINE_URL=https://gitlab.example/pinned/project/-/pipelines/999",
		// Deliberately distinct from the pinned project path so a passing
		// assertion below proves --status-repo uses the pinned identity,
		// not the overridable CI_PROJECT_PATH pipeline variable.
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=unpinned/project",
	}, pinAgentJobEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)
	assert.Contains(t, got, "--status-repo pinned/project")
	assert.NotContains(t, got, "--status-repo unpinned/project")
}

// TestRunAgentJobScript_UsesPinnedGitLabURLForFullsendRun is a regression
// test for the secret-exposure finding on the `fullsend run` invocation:
// `fullsend run` has no --gitlab-url flag, so its GitLab client
// (newGitLabClientFromEnv in internal/cli/reconcilestatus.go) resolves
// the API host from FULLSEND_GITLAB_URL, then GITLAB_API_URL, then
// CI_SERVER_URL — all overridable pipeline variables in the same
// outrankable class as CI_PROJECT_ID (ADR 0125). run-agent-job.sh must
// export FULLSEND_GITLAB_URL from FULLSEND_PINNED_GITLAB_URL before
// invoking `fullsend run`, so that resolution never falls through to one
// of those instead.
func TestRunAgentJobScript_UsesPinnedGitLabURLForFullsendRun(t *testing.T) {
	got, srvURL := runAgentJobScriptForFullsendRun(t, []string{
		// Deliberately distinct from the pin-validated API root so a
		// passing assertion below proves the `fullsend run` child
		// environment's FULLSEND_GITLAB_URL comes from
		// FULLSEND_PINNED_GITLAB_URL, not these overridable variables.
		// (A disagreeing CI_SERVER_URL fails the job instead; see
		// TestRunAgentJobScript_ChecksCIServerOriginAgainstPinnedURL.)
		"GITLAB_API_URL=https://also-unpinned.example",
		"FULLSEND_GITLAB_URL=https://also-unpinned.example",
	})
	assert.Contains(t, got, "FULLSEND_GITLAB_URL: "+srvURL)
	assert.NotContains(t, got, "unpinned.example")
}

// TestRunAgentJobScript_ChecksCIServerOriginAgainstPinnedURL checks that
// run-agent-job.sh fails before `fullsend run` unless CI_SERVER_URL and
// CI_SERVER_HOST agree with FULLSEND_PINNED_GITLAB_URL (#9465). The agent
// post-scripts send the forge token to the host CI_SERVER_HOST names, so a
// partial override of CI_SERVER_* (CI_API_V4_URL unchanged) must not reach
// them. The fake API's URL is https://127.0.0.1:<port>, so every case
// also exercises a non-default port in both the pinned URL and
// CI_SERVER_URL.
func TestRunAgentJobScript_ChecksCIServerOriginAgainstPinnedURL(t *testing.T) {
	tests := []struct {
		name    string
		env     func(srvURL string) []string
		wantRun bool
	}{
		{
			name:    "matching values with a non-default port",
			env:     func(string) []string { return nil },
			wantRun: true,
		},
		{
			name: "CI_SERVER_URL with a trailing slash",
			env: func(srvURL string) []string {
				return []string{"CI_SERVER_URL=" + srvURL + "/"}
			},
			wantRun: true,
		},
		{
			name: "CI_SERVER_URL and CI_SERVER_HOST differ only in case",
			env: func(srvURL string) []string {
				return []string{
					"CI_SERVER_URL=" + strings.Replace(srvURL, "https://", "HTTPS://", 1),
					"CI_SERVER_HOST=127.0.0.1",
				}
			},
			wantRun: true,
		},
		{
			name: "CI_SERVER_URL on another host",
			env: func(string) []string {
				return []string{"CI_SERVER_URL=https://other.example"}
			},
		},
		{
			name: "CI_SERVER_URL on another port",
			env: func(srvURL string) []string {
				u, err := url.Parse(srvURL)
				require.NoError(t, err)
				return []string{"CI_SERVER_URL=https://" + u.Hostname()}
			},
		},
		{
			name: "CI_SERVER_HOST on another host while CI_SERVER_URL matches",
			env: func(string) []string {
				return []string{"CI_SERVER_HOST=other.example"}
			},
		},
		{
			name: "CI_SERVER_URL empty",
			env: func(string) []string {
				return []string{"CI_SERVER_URL="}
			},
		},
		{
			name: "CI_SERVER_HOST empty",
			env: func(string) []string {
				return []string{"CI_SERVER_HOST="}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, srvURL, err := execAgentJobScriptForFullsendRun(t, tt.env)
			if tt.wantRun {
				require.NoError(t, err, "stdout/stderr: %s", got)
				assert.Contains(t, got, "FULLSEND_GITLAB_URL: "+srvURL)
				assert.NotContains(t, got, "disagrees with the pinned GitLab URL")
				return
			}
			require.Error(t, err, "stdout/stderr: %s", got)
			assert.Contains(t, got, "ERROR: CI_SERVER_URL or CI_SERVER_HOST disagrees with the pinned GitLab URL")
			assert.NotContains(t, got, "FULLSEND_GITLAB_URL:", "fullsend run must not start")
			assert.NotContains(t, got, "other.example", "the values must not be printed")
		})
	}
}

// TestRunAgentJobScript_MapsOnlyPrefixedOpenAIKey verifies the GitLab job
// maps FULLSEND_OPENAI_API_KEY to the OPENAI_API_KEY name `fullsend run`
// reads, and never falls back to an unprefixed OPENAI_API_KEY CI/CD
// variable (#8011).
func TestRunAgentJobScript_MapsOnlyPrefixedOpenAIKey(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{
			name: "prefixed variable is mapped",
			env:  []string{"FULLSEND_OPENAI_API_KEY=prefixed-test-key"},
			want: "OPENAI_API_KEY=prefixed-test-key",
		},
		{
			name: "prefixed variable wins over legacy variable",
			env:  []string{"FULLSEND_OPENAI_API_KEY=prefixed-test-key", "OPENAI_API_KEY=legacy-test-key"},
			want: "OPENAI_API_KEY=prefixed-test-key",
		},
		{
			name: "legacy variable alone is not used",
			env:  []string{"OPENAI_API_KEY=legacy-test-key"},
			want: "OPENAI_API_KEY=<unset>",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := runAgentJobScriptForFullsendRun(t, tt.env)
			assert.Contains(t, got, tt.want)
			assert.NotContains(t, got, "legacy-test-key")
			// The prefixed name must not reach the `fullsend run` environment.
			assert.Contains(t, got, "FULLSEND_OPENAI_API_KEY=<unset>")
		})
	}
}

func TestRunAgentJobScript_MRLifecycleActorAuthorization(t *testing.T) {
	tests := []struct {
		name        string
		eventType   string
		payload     string
		payloadB64  string
		omitPayload bool
		stage       string
		actorID     string
		mrAuthorID  string
		wantRun     bool
	}{
		{
			name:      "closed MR without closed_by",
			eventType: "mr_event",
			payload:   `{"type":"mr_event","action":"closed"}`,
		},
		{
			// Poll-discovered merge payloads carry mr_author_id but no action.
			name:      "merged MR without merger identity",
			eventType: "mr_event",
			payload:   `{"type":"mr_event","iid":11,"mr_author_id":42}`,
		},
		{
			name:       "unreadable payload",
			eventType:  "mr_event",
			payloadB64: "%%%",
		},
		{
			name:        "missing payload",
			eventType:   "mr_event",
			omitPayload: true,
		},
		{
			name:        "MR note without commenter identity",
			eventType:   "mr_note",
			omitPayload: true,
		},
		{
			name:       "opened MR uses Developer author fallback for review",
			eventType:  "mr_event",
			payload:    `{"type":"mr_event","action":"opened"}`,
			stage:      "review",
			mrAuthorID: "5",
			wantRun:    true,
		},
		{
			name:      "Developer can start retro for a closed MR",
			eventType: "mr_event",
			payload:   `{"type":"mr_event","action":"closed"}`,
			stage:     "retro",
			actorID:   "5",
			wantRun:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := tt.payloadB64
			if payload == "" && !tt.omitPayload {
				payload = base64.StdEncoding.EncodeToString([]byte(tt.payload))
			}
			stage := tt.stage
			if stage == "" {
				stage = "retro"
			}
			mrAuthorID := tt.mrAuthorID
			if mrAuthorID == "" {
				mrAuthorID = "42"
			}
			got, srvURL := runAgentJobScriptForFullsendRun(t, []string{
				"STAGE=" + stage,
				"EVENT_TYPE=" + tt.eventType,
				"EVENT_PAYLOAD_B64=" + payload,
				"ACTOR_ID=" + tt.actorID,
				"MR_AUTHOR_ID=" + mrAuthorID,
			})
			if tt.wantRun {
				assert.Contains(t, got, "FULLSEND_GITLAB_URL: "+srvURL)
				assert.NotContains(t, got, "No actor identity available — skipping stage")
			} else {
				assert.Contains(t, got, "No actor identity available — skipping stage")
				assert.NotContains(t, got, "FULLSEND_GITLAB_URL:", "MR lifecycle authorization must not run as the MR author")
			}
		})
	}
}

// runAgentJobScriptForFullsendRun runs run-agent-job.sh against a fake
// GitLab API, with a stub `fullsend` binary that
// prints the FULLSEND_GITLAB_URL and OPENAI_API_KEY it receives. extraEnv
// is appended to the job environment. It returns the combined output and
// the fake API's URL.
func runAgentJobScriptForFullsendRun(t *testing.T, extraEnv []string) (string, string) {
	t.Helper()
	out, srvURL, err := execAgentJobScriptForFullsendRun(t, func(string) []string { return extraEnv })
	require.NoError(t, err, "stdout/stderr: %s", out)
	return out, srvURL
}

// pinAgentJobEnv returns pinTLSEnv plus CI_SERVER_URL and CI_SERVER_HOST
// matching srv, the pinned GitLab URL. run-agent-job.sh refuses to start
// `fullsend run` unless both agree with FULLSEND_PINNED_GITLAB_URL.
func pinAgentJobEnv(t *testing.T, srv *httptest.Server) []string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return append(pinTLSEnv(t, srv), "CI_SERVER_URL="+srv.URL, "CI_SERVER_HOST="+u.Hostname())
}

// execAgentJobScriptForFullsendRun is runAgentJobScriptForFullsendRun
// without the success requirement. extraEnv receives the fake API's URL
// and its result is appended after the default CI_SERVER_URL and
// CI_SERVER_HOST (from pinAgentJobEnv), so it can override them.
func execAgentJobScriptForFullsendRun(t *testing.T, extraEnv func(srvURL string) []string) (string, string, error) {
	t.Helper()
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
	})
	mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/repository/branches/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
		case strings.Contains(path, "/pipelines/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
		case strings.Contains(path, "/resource_groups/"):
			w.WriteHeader(http.StatusOK)
		case strings.Contains(path, "/members/all/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_level":40}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"pinned/project"}`))
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(
		`#!/bin/sh
if [ "$1" = "run" ]; then
  echo "FULLSEND_GITLAB_URL: $FULLSEND_GITLAB_URL"
  echo "OPENAI_API_KEY=${OPENAI_API_KEY-<unset>}"
  echo "FULLSEND_OPENAI_API_KEY=${FULLSEND_OPENAI_API_KEY-<unset>}"
fi
`), 0o755))

	const secret = "test-hmac-secret"
	dispatchEnv := map[string]string{
		"ACTOR_ID":              "5",
		"EVENT_PAYLOAD_B64":     "",
		"EVENT_TYPE":            "",
		"FULLSEND_POLL_JOB_URL": "",
		"IS_FORK":               "",
		"MR_AUTHOR_ID":          "",
		"ORIGINATING_URL":       "",
		"REPO_FULL_NAME":        "",
		"RESOURCE_KEY":          "test-key",
		"STAGE":                 "triage",
		"STATUS_IID":            "",
	}
	extra := extraEnv(srv.URL)
	for _, item := range extra {
		key, value, ok := strings.Cut(item, "=")
		if ok {
			if _, signed := dispatchEnv[key]; signed {
				dispatchEnv[key] = value
			}
		}
	}
	hmacHex := computeDispatchHMAC(secret,
		dispatchEnv["ACTOR_ID"], dispatchEnv["EVENT_PAYLOAD_B64"], dispatchEnv["EVENT_TYPE"],
		dispatchEnv["FULLSEND_POLL_JOB_URL"], dispatchEnv["IS_FORK"], dispatchEnv["MR_AUTHOR_ID"],
		dispatchEnv["ORIGINATING_URL"], dispatchEnv["REPO_FULL_NAME"], dispatchEnv["RESOURCE_KEY"],
		dispatchEnv["STAGE"], dispatchEnv["STATUS_IID"],
	)
	dispatchEnv["FULLSEND_DISPATCH_HMAC"] = hmacHex

	setupPinnedConfigOrigin(t, root)

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Dir = root
	env := []string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"FULLSEND_DISPATCH_SECRET=" + secret,
		"CI_PIPELINE_URL=https://gitlab.example/pinned/project/-/pipelines/999",
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=pinned/project",
	}
	for key, value := range dispatchEnv {
		env = append(env, key+"="+value)
	}
	env = append(env, pinAgentJobEnv(t, srv)...)
	for _, item := range extra {
		key, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		if _, signed := dispatchEnv[key]; !signed {
			env = append(env, item)
		}
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), srv.URL, err
}

// TestRunAgentJobScript_UsesPinnedRefForTrustedConfigAndTargetBranch is a
// regression test for the fail-open finding: run-agent-job.sh's
// trusted-config fetch (kill-switch/role-enablement) and its
// STAGE=fix TARGET_BRANCH fallback must both derive from
// FULLSEND_PINNED_REF (the CI_JOB_TOKEN job record's ref, already
// proven equal to the enrolled protected default branch), never the
// overridable CI_DEFAULT_BRANCH pipeline variable.
//
// The enrolled project has two branches: "main" (the pinned default
// branch, kill_switch: false) and "malicious" (kill_switch: true).
// CI_DEFAULT_BRANCH is set to "malicious". If run-agent-job.sh ever
// again reads CI_DEFAULT_BRANCH instead of FULLSEND_PINNED_REF for the
// trusted-config fetch, it fetches the malicious config, trips the
// kill switch, and the job aborts (require.NoError below fails). A
// third "feature" branch supplies the MR source revision checked out
// by checkout-mr-source.sh.
func TestRunAgentJobScript_UsesPinnedRefForTrustedConfigAndTargetBranch(t *testing.T) {
	// Seed the enrolled project's three branches and a bare "GitLab
	// server" repo, mirroring seedSameProjectOrigin in
	// checkout_mr_source_test.go.
	work := t.TempDir()
	initGitRepo(t, work)
	commitFile(t, work, ".fullsend/config.yaml", "kill_switch: false\n", "trusted config")
	gitCmd(t, work, "checkout", "-b", "malicious")
	commitFile(t, work, ".fullsend/config.yaml", "kill_switch: true\n", "malicious config")
	gitCmd(t, work, "checkout", "-b", "feature", "main")
	sourceSHA := commitFile(t, work, "fix.txt", "fix content\n", "feature commit")

	serverRoot := filepath.Join(t.TempDir(), "gitlab")
	bare := filepath.Join(serverRoot, "group/project.git")
	require.NoError(t, os.MkdirAll(filepath.Dir(bare), 0o755))
	gitCmd(t, work, "clone", "--bare", ".", bare)

	runner := filepath.Join(t.TempDir(), "runner")
	gitCmd(t, t.TempDir(), "clone", "--depth=1", "--branch", "main", bare, runner)

	writeGitLabScript(t, runner, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, runner, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, runner, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	writeGitLabScript(t, runner, gitlabCheckoutMRSourceScriptPath)
	script := writeGitLabScript(t, runner, gitlabRunAgentJobScriptPath)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
	})
	mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/repository/branches/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
		case strings.Contains(path, "/pipelines/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
		case strings.Contains(path, "/resource_groups/"):
			w.WriteHeader(http.StatusOK)
		case strings.Contains(path, "/members/all/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_level":40}`))
		case strings.Contains(path, "/merge_requests/") && strings.Contains(path, "/notes"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(path, "/merge_requests/") && strings.Contains(path, "/commits"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(path, "/merge_requests/"):
			// No target_branch — forces the fallback under test.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`))
		}
	})
	// checkout-mr-source.sh now fetches the MR source from
	// FULLSEND_PINNED_GITLAB_URL (derived from the pin-validated
	// CI_API_V4_URL, i.e. this same TLS server), not the overridable
	// CI_SERVER_URL — so the bare "group/project.git" repo must be
	// reachable over smart HTTP from this server too, alongside the
	// JSON API mocks above.
	mux.Handle("/group/", &cgi.Handler{
		Path: gitHTTPBackendPath(t),
		Env: []string{
			"GIT_PROJECT_ROOT=" + serverRoot,
			"GIT_HTTP_EXPORT_ALL=1",
			"PATH=" + os.Getenv("PATH"),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"HOME=" + t.TempDir(),
		},
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	resolvedJSON, err := json.Marshal(map[string]any{
		"source_branch":       "feature",
		"source_sha":          sourceSHA,
		"source_project_path": "group/project",
	})
	require.NoError(t, err)
	resolvedPath := filepath.Join(t.TempDir(), "resolve.json")
	require.NoError(t, os.WriteFile(resolvedPath, resolvedJSON, 0o644))

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(
		`#!/bin/sh
case "$1" in
  resolve-mr-source)
    cat "$RESOLVE_JSON_FILE"
    ;;
  check-protected-branch)
    exit 0
    ;;
  run)
    echo "TARGET_BRANCH: $TARGET_BRANCH"
    ;;
  eval-measure)
    exit 0
    ;;
  *)
    echo "unexpected fullsend subcommand: $1" >&2
    exit 1
    ;;
esac
`), 0o755))

	const secret = "test-hmac-secret"
	hmacHex := computeDispatchHMAC(secret, "5", "", "", "", "false", "", "", "", "test-key", "fix", "7")

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Dir = runner
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + runner,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"FULLSEND_GITLAB_CODER_TOKEN=coder-pat",
		"STAGE=fix",
		"RESOURCE_KEY=test-key",
		"ACTOR_ID=5",
		"STATUS_IID=7",
		"IS_FORK=false",
		"FULLSEND_DISPATCH_SECRET=" + secret,
		"FULLSEND_DISPATCH_HMAC=" + hmacHex,
		"CI_PROJECT_ID=42",
		"CI_PROJECT_PATH=group/project",
		"CI_PIPELINE_URL=" + serverRoot + "/group/project/-/pipelines/100",
		"RESOLVE_JSON_FILE=" + resolvedPath,
		// The attack this test defends against: an ordinary
		// project/schedule CI/CD variable overriding CI_DEFAULT_BRANCH
		// to a branch that exists (so the fetch itself doesn't just
		// fail) but carries a different trusted-config payload and a
		// different TARGET_BRANCH fallback value than the pinned ref.
		"CI_DEFAULT_BRANCH=malicious",
	}, pinAgentJobEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)
	assert.Contains(t, got, "TARGET_BRANCH: main")
	assert.NotContains(t, got, "malicious")
}

// TestRunAgentJobScript_RejectsDisagreeingMergeRequestTargetBranchName is a
// regression test for the logic-error finding: this job's admit source is
// api-only (parent_pipeline is not an admitted arm — see FULLSEND_ADMIT_SOURCE
// in run-agent-job.sh), so GitLab never natively populates
// CI_MERGE_REQUEST_TARGET_BRANCH_NAME here. A non-empty value is therefore an
// ordinary, overridable project/group/pipeline CI/CD variable — the same
// outrankable class ADR 0125 already establishes for
// CI_PROJECT_ID/CI_DEFAULT_BRANCH. run-agent-job.sh must resolve
// TARGET_BRANCH from the pinned-project MR API (falling back to
// FULLSEND_PINNED_REF) and fail closed when CI_MERGE_REQUEST_TARGET_BRANCH_NAME
// disagrees with that resolved value, instead of trusting it outright.
func TestRunAgentJobScript_RejectsDisagreeingMergeRequestTargetBranchName(t *testing.T) {
	// The failure under test happens before the fix-stage MR source
	// checkout, so only a "main" branch carrying trusted config is
	// needed — no feature branch, resolve-mr-source stub, or git-smart-
	// HTTP backend required.
	work := t.TempDir()
	initGitRepo(t, work)
	commitFile(t, work, ".fullsend/config.yaml", "kill_switch: false\n", "trusted config")

	serverRoot := filepath.Join(t.TempDir(), "gitlab")
	bare := filepath.Join(serverRoot, "group/project.git")
	require.NoError(t, os.MkdirAll(filepath.Dir(bare), 0o755))
	gitCmd(t, work, "clone", "--bare", ".", bare)

	runner := filepath.Join(t.TempDir(), "runner")
	gitCmd(t, t.TempDir(), "clone", "--depth=1", "--branch", "main", bare, runner)

	writeGitLabScript(t, runner, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, runner, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, runner, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	writeGitLabScript(t, runner, gitlabCheckoutMRSourceScriptPath)
	script := writeGitLabScript(t, runner, gitlabRunAgentJobScriptPath)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
	})
	mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/repository/branches/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
		case strings.Contains(path, "/pipelines/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
		case strings.Contains(path, "/members/all/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_level":40}`))
		case strings.Contains(path, "/merge_requests/") && strings.Contains(path, "/notes"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(path, "/merge_requests/"):
			// Pinned-project MR API's target branch: "main" — distinct
			// from the CI_MERGE_REQUEST_TARGET_BRANCH_NAME under test.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"target_branch":"main"}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"group/project"}`))
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	const secret = "test-hmac-secret"
	hmacHex := computeDispatchHMAC(secret, "5", "", "", "", "false", "", "", "", "test-key", "fix", "7")

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Dir = runner
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + runner,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"FULLSEND_GITLAB_CODER_TOKEN=coder-pat",
		"STAGE=fix",
		"RESOURCE_KEY=test-key",
		"ACTOR_ID=5",
		"STATUS_IID=7",
		"IS_FORK=false",
		"FULLSEND_DISPATCH_SECRET=" + secret,
		"FULLSEND_DISPATCH_HMAC=" + hmacHex,
		"CI_PROJECT_ID=42",
		"CI_PROJECT_PATH=group/project",
		"CI_SERVER_URL=" + serverRoot,
		"CI_PIPELINE_URL=" + serverRoot + "/group/project/-/pipelines/100",
		// source=api pipelines never natively populate this variable;
		// a non-empty value here can only come from an ordinary,
		// overridable CI/CD variable, and it disagrees with the
		// pinned-project MR API's target branch ("main") mocked above.
		"CI_MERGE_REQUEST_TARGET_BRANCH_NAME=malicious",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, string(out), "does not match the pinned/API target branch")
}

// TestRunAgentJobScript_IgnoresUnsignedMergeRequestIIDWhenStatusIIDMissing is
// a regression test for the fail-open finding: this job's admit source is
// api-only, so GitLab never natively populates CI_MERGE_REQUEST_IID here —
// any value comes solely from an ordinary, overridable project/group/
// pipeline CI/CD variable. The existing fail-closed check only catches a
// CI_MERGE_REQUEST_IID that *disagrees* with a non-zero, HMAC-signed
// STATUS_IID; when STATUS_IID is empty (the common case for this job, which
// never natively receives it either), the unsigned CI_MERGE_REQUEST_IID must
// not be trusted as a fallback identity source for the GITLAB_ISSUE_URL
// merge-request link, the STAGE=review prior-review Notes API lookup, or the
// shared code|fix|review MR_IID/MR_NUMBER/GITLAB_MR_URL resolution — all
// three must treat the merge request as unidentified (IID "0") instead of
// keying a same-project Notes read or status link on the spoofed value.
func TestRunAgentJobScript_IgnoresUnsignedMergeRequestIIDWhenStatusIIDMissing(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	var sawSpoofedNotesLookup atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
	})
	mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/repository/branches/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
		case strings.Contains(path, "/pipelines/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
		case strings.Contains(path, "/members/all/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_level":40}`))
		case strings.Contains(path, "/merge_requests/999/notes"):
			// The spoofed CI_MERGE_REQUEST_IID. Any hit here means the
			// fail-open bug has regressed: the unsigned, unverified
			// CI variable was used to key a role-PAT Notes API read.
			sawSpoofedNotesLookup.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"pinned/project"}`))
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	// run-agent-job.sh ends with `exit "${RUN_STATUS}"`, so a sourcing
	// shell never returns control to any commands appended after the
	// `. "$SCRIPT"` call. Observe the resolved identity by having the
	// stub `fullsend` binary — invoked as a child process that inherits
	// the exported environment — dump the variables under test before
	// the script exits.
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(
		"#!/bin/sh\n"+
			"echo FULLSEND_ARGS: \"$@\"\n"+
			"echo STUB_ENV GITLAB_ISSUE_URL=\"${GITLAB_ISSUE_URL:-EMPTY}\"\n"+
			"echo STUB_ENV GITLAB_MR_URL=\"${GITLAB_MR_URL:-EMPTY}\"\n"+
			"echo STUB_ENV MR_NUMBER=\"${MR_NUMBER:-EMPTY}\"\n"+
			"exit 0\n"), 0o755))

	const secret = "test-hmac-secret"
	// STATUS_IID is part of the HMAC-signed dispatch message and is
	// deliberately empty here — this job never natively receives an MR
	// IID either, so an empty signed value is the common case, not an
	// edge case.
	hmacHex := computeDispatchHMAC(secret, "5", "", "mr_note", "", "false", "", "", "", "test-key", "review", "")

	setupPinnedConfigOrigin(t, root)

	cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$SCRIPT"`)
	cmd.Dir = root
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"STAGE=review",
		"EVENT_TYPE=mr_note",
		"RESOURCE_KEY=test-key",
		"ACTOR_ID=5",
		"IS_FORK=false",
		"FULLSEND_DISPATCH_SECRET=" + secret,
		"FULLSEND_DISPATCH_HMAC=" + hmacHex,
		"CI_PIPELINE_URL=https://gitlab.example/pinned/project/-/pipelines/999",
		// STATUS_IID is deliberately left unset — the signed dispatch
		// carries no MR identity for this run.
		// CI_MERGE_REQUEST_IID is an ordinary, overridable pipeline
		// variable spoofing a merge request the dispatch never signed.
		"CI_MERGE_REQUEST_IID=999",
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=unpinned/project",
	}, pinAgentJobEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)

	assert.False(t, sawSpoofedNotesLookup.Load(), "must not query the Notes API for the unsigned, spoofed CI_MERGE_REQUEST_IID")
	assert.Contains(t, got, "No prior review found (no bot identity or no MR IID)")
	assert.NotContains(t, got, "/merge_requests/999")
	assert.Contains(t, got, "STUB_ENV GITLAB_ISSUE_URL=EMPTY")
	assert.Contains(t, got, "STUB_ENV GITLAB_MR_URL=EMPTY")
	assert.Contains(t, got, "STUB_ENV MR_NUMBER=0")
	assert.Contains(t, got, "--status-number 0")
	assert.NotContains(t, got, "--status-number 999")
}

// TestRunAgentJobScript_ExtractsWrappedPriorReviewSHA pins the format
// coupling from #1031 on the GitLab side: the review agent writes the head
// SHA wrapped in an HTML comment (`<!-- **Head SHA:** <sha> -->`, per
// fullsend-ai/agents agents/review.md and skills/pr-review/SKILL.md) below
// the sticky marker, and the STAGE=review prior-review lookup must still
// extract it into PRIOR_REVIEW_SHA. Drift on either side would silently
// empty the SHA and degrade every re-review to a full review.
func TestRunAgentJobScript_ExtractsWrappedPriorReviewSHA(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	const priorSHA = "5fcdfb95cc5d61819a8e1f5bf60db024cf88b5f0"
	notesJSON, err := json.Marshal([]map[string]any{{
		"id":     1,
		"author": map[string]any{"id": 7},
		"body":   "<!-- fullsend:review-agent -->\n<!-- **Head SHA:** " + priorSHA + " -->\n\n## Review\n\nNo further concerns.",
	}})
	require.NoError(t, err)

	var sawNotesLookup atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
	})
	mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/repository/branches/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
		case strings.Contains(path, "/pipelines/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
		case strings.Contains(path, "/members/all/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_level":40}`))
		case strings.Contains(path, "/merge_requests/5/notes"):
			sawNotesLookup.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(notesJSON)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"pinned/project"}`))
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	// run-agent-job.sh exits before control returns to the sourcing shell,
	// so the stub fullsend binary dumps the exported prior-review variables.
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(
		"#!/bin/sh\n"+
			"echo STUB_ENV PRIOR_REVIEW_SHA=\"${PRIOR_REVIEW_SHA:-EMPTY}\"\n"+
			"echo STUB_ENV PRIOR_REVIEW_PROVENANCE=\"${PRIOR_REVIEW_PROVENANCE:-EMPTY}\"\n"+
			"exit 0\n"), 0o755))

	const secret = "test-hmac-secret"
	hmacHex := computeDispatchHMAC(secret, "5", "", "mr_note", "", "false", "", "", "", "test-key", "review", "5")

	setupPinnedConfigOrigin(t, root)

	cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$SCRIPT"`)
	cmd.Dir = root
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"STAGE=review",
		"EVENT_TYPE=mr_note",
		"RESOURCE_KEY=test-key",
		"ACTOR_ID=5",
		"IS_FORK=false",
		"FULLSEND_DISPATCH_SECRET=" + secret,
		"FULLSEND_DISPATCH_HMAC=" + hmacHex,
		"CI_PIPELINE_URL=https://gitlab.example/pinned/project/-/pipelines/999",
		"STATUS_IID=5",
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=unpinned/project",
	}, pinAgentJobEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)

	assert.True(t, sawNotesLookup.Load(), "must query the Notes API for the signed STATUS_IID")
	assert.Contains(t, got, "STUB_ENV PRIOR_REVIEW_SHA="+priorSHA)
	assert.Contains(t, got, "STUB_ENV PRIOR_REVIEW_PROVENANCE=bot-verified")
}

// TestRunAgentJobScript_UnsetsMergeRequestIIDForIssueEvent is a regression
// test for the auth-bypass finding: in the issue_* EVENT_TYPE arm, this
// job's admit source is api-only, so GitLab never natively populates
// CI_MERGE_REQUEST_IID — any value present is an ordinary, outrankable
// project/group/pipeline CI/CD variable. newGitLabClientFromEnv
// (internal/cli/reconcilestatus.go) routes status-comment API calls to the
// merge_requests noteable type whenever CI_MERGE_REQUEST_IID is merely
// non-empty, regardless of FULLSEND_NOTE_TARGET — so a stray
// CI_MERGE_REQUEST_IID must not reach the fullsend CLI subprocess on an
// issue event, even when its value happens to equal the signed STATUS_IID
// (mere presence, not value mismatch, is what misdirects the note target).
func TestRunAgentJobScript_UnsetsMergeRequestIIDForIssueEvent(t *testing.T) {
	root := t.TempDir()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
	})
	mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
	})
	mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "/repository/branches/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
		case strings.Contains(path, "/pipelines/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
		case strings.Contains(path, "/members/all/"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"access_level":40}`))
		case strings.Contains(path, "/notes"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"pinned/project"}`))
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	// run-agent-job.sh ends with `exit "${RUN_STATUS}"`, so a sourcing
	// shell never returns control to any commands appended after the
	// `. "$SCRIPT"` call. Observe the resolved identity by having the
	// stub `fullsend` binary — invoked as a child process that inherits
	// the exported environment — dump the variable under test before the
	// script exits.
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(
		"#!/bin/sh\n"+
			"echo FULLSEND_ARGS: \"$@\"\n"+
			"echo STUB_ENV GITLAB_ISSUE_URL=\"${GITLAB_ISSUE_URL:-EMPTY}\"\n"+
			"echo STUB_ENV CI_MERGE_REQUEST_IID=\"${CI_MERGE_REQUEST_IID:-UNSET}\"\n"+
			"echo STUB_ENV FULLSEND_NOTE_TARGET=\"${FULLSEND_NOTE_TARGET:-UNSET}\"\n"+
			"exit 0\n"), 0o755))

	const secret = "test-hmac-secret"
	// STATUS_IID carries the signed issue IID for this issue_note dispatch.
	hmacHex := computeDispatchHMAC(secret, "5", "", "issue_note", "", "false", "", "", "", "test-key", "review", "7")

	setupPinnedConfigOrigin(t, root)

	cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$SCRIPT"`)
	cmd.Dir = root
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"STAGE=review",
		"EVENT_TYPE=issue_note",
		"RESOURCE_KEY=test-key",
		"ACTOR_ID=5",
		"IS_FORK=false",
		"FULLSEND_DISPATCH_SECRET=" + secret,
		"FULLSEND_DISPATCH_HMAC=" + hmacHex,
		"CI_PIPELINE_URL=https://gitlab.example/pinned/project/-/pipelines/999",
		"STATUS_IID=7",
		// An ordinary, overridable CI/CD variable that happens to equal
		// the signed STATUS_IID. Even though the value "agrees", its mere
		// presence must not reach the fullsend CLI subprocess for an
		// issue event, since newGitLabClientFromEnv treats any non-empty
		// CI_MERGE_REQUEST_IID as a merge_requests note target.
		"CI_MERGE_REQUEST_IID=7",
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=unpinned/project",
		// An ordinary, overridable CI/CD variable — the same class as
		// CI_MERGE_REQUEST_IID above — pre-set to the value
		// newGitLabClientFromEnv treats as selecting the merge_requests
		// note target. The issue_* arm must override it so the fullsend
		// CLI subprocess never inherits it.
		"FULLSEND_NOTE_TARGET=merge_requests",
	}, pinAgentJobEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)

	assert.Contains(t, got, "STUB_ENV GITLAB_ISSUE_URL=https://")
	assert.Contains(t, got, "/-/issues/7")
	assert.Contains(t, got, "STUB_ENV CI_MERGE_REQUEST_IID=UNSET")
	assert.Contains(t, got, "STUB_ENV FULLSEND_NOTE_TARGET=issues")
}

// TestRunAgentJobScript_IssueOpenTriageRequiresDeveloper pins the permission
// boundary for automatic GitLab issue-open triage (#8555): the agent job's
// ADR 0054 gate applies to the issue author, so an author below Developer
// (access_level < 30) gets a successful job that never runs triage, while a
// Developer-or-higher author reaches `fullsend run triage`. The user-facing
// triage and GitLab guides describe this same rule.
func TestRunAgentJobScript_IssueOpenTriageRequiresDeveloper(t *testing.T) {
	tests := []struct {
		accessLevel int
		wantRun     bool
	}{
		{accessLevel: 0},
		{accessLevel: 10},
		{accessLevel: 20},
		{accessLevel: 30, wantRun: true},
		{accessLevel: 40, wantRun: true},
	}
	for _, tt := range tests {
		t.Run("access_level_"+strconv.Itoa(tt.accessLevel), func(t *testing.T) {
			root := t.TempDir()
			writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
			writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
			writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
			script := writeGitLabScript(t, root, gitlabRunAgentJobScriptPath)

			mux := http.NewServeMux()
			mux.HandleFunc("/api/v4/job", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(pinJobJSON("42", "100", "main")))
			})
			mux.HandleFunc("/api/v4/user", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":7,"username":"fullsend-bot"}`))
			})
			mux.HandleFunc("/api/v4/projects/", func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.Path
				switch {
				case strings.Contains(path, "/repository/branches/"):
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"name":"main","protected":true}`))
				case strings.Contains(path, "/pipelines/"):
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"id":100,"source":"api","user":{"id":7}}`))
				case strings.Contains(path, "/members/all/"):
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"access_level":` + strconv.Itoa(tt.accessLevel) + `}`))
				case strings.Contains(path, "/notes"):
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`[]`))
				default:
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"id":42,"default_branch":"main","path_with_namespace":"pinned/project"}`))
				}
			})
			srv := httptest.NewTLSServer(mux)
			t.Cleanup(srv.Close)

			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(
				"#!/bin/sh\necho FULLSEND_ARGS: \"$@\"\nexit 0\n"), 0o755))

			const secret = "test-hmac-secret"
			// An issue-open webhook dispatch: issue_event with the issue
			// author as the signed actor.
			hmacHex := computeDispatchHMAC(secret, "5", "", "issue_event", "", "false", "", "", "", "test-key", "triage", "7")

			setupPinnedConfigOrigin(t, root)

			cmd := exec.Command("bash", "-c", `set -euo pipefail; . "$SCRIPT"`)
			cmd.Dir = root
			cmd.Env = append([]string{
				"SCRIPT=" + script,
				"PATH=" + bin + ":" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"CI_PROJECT_DIR=" + root,
				"RUNNER_TEMP=" + t.TempDir(),
				"CI_JOB_TOKEN=job-token",
				"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
				"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
				"STAGE=triage",
				"EVENT_TYPE=issue_event",
				"RESOURCE_KEY=test-key",
				"ACTOR_ID=5",
				"IS_FORK=false",
				"STATUS_IID=7",
				"FULLSEND_DISPATCH_SECRET=" + secret,
				"FULLSEND_DISPATCH_HMAC=" + hmacHex,
				"CI_PIPELINE_URL=https://gitlab.example/pinned/project/-/pipelines/999",
				"CI_PROJECT_ID=1",
				"CI_PROJECT_PATH=pinned/project",
			}, pinAgentJobEnv(t, srv)...)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "a skipped stage must still exit 0; stdout/stderr: %s", out)
			got := string(out)

			if tt.wantRun {
				assert.Contains(t, got, "FULLSEND_ARGS: run triage")
				assert.NotContains(t, got, "Actor does not have Developer access")
			} else {
				assert.Contains(t, got, "Actor does not have Developer access (access_level="+strconv.Itoa(tt.accessLevel)+")")
				assert.NotContains(t, got, "FULLSEND_ARGS: run")
			}
		})
	}
}
