package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/fullsend-ai/fullsend/internal/evalmeasure"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/security"
	"github.com/fullsend-ai/fullsend/internal/telemetry"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestTelemetryExitCode(t *testing.T) {
	err := fmt.Errorf("boom")
	assert.Equal(t, 0, telemetryExitCode(0, nil), "clean run => 0")
	assert.Equal(t, 3, telemetryExitCode(3, nil), "agent exit code preserved on success")
	assert.Equal(t, 1, telemetryExitCode(0, err), "lastExitCode 0 + error => 1, never success")
	assert.Equal(t, -1, telemetryExitCode(-1, err), "infra failure (-1) preserved faithfully")
}

// TestSecurityTraceID_ShellSafe pins the invariant that crypto/rand-generated
// security trace IDs are shell-safe UUIDs.
func TestSecurityTraceID_ShellSafe(t *testing.T) {
	id := security.GenerateTraceID()
	assert.True(t, security.IsShellSafeTraceID(id), "GenerateTraceID must produce a shell-safe UUID")
	assert.True(t, security.IsValidTraceID(id), "GenerateTraceID must produce a valid UUID v4")
}

func TestResolveWorkItemID(t *testing.T) {
	cases := []struct {
		name           string
		issueKey       string
		wiSource       string
		wiKey          string
		wiURL          string
		repoFull       string
		issueNumber    string
		issueURL       string
		prURL          string
		prNumber       string
		originatingURL string
		gitlabIssueURL string
		want           string
	}{
		{
			name:        "ISSUE_KEY wins over everything",
			issueKey:    "PROJ-7",
			repoFull:    "octo/repo",
			issueNumber: "9",
			issueURL:    "https://github.com/octo/repo/issues/9",
			want:        "PROJ-7",
		},
		{
			name:        "repo + number forms canonical github key",
			repoFull:    "octo/repo",
			issueNumber: "2577",
			issueURL:    "https://github.com/octo/repo/issues/2577",
			want:        "octo/repo#2577",
		},
		{
			name:     "falls back to issue URL when repo missing",
			issueURL: "https://github.com/octo/repo/issues/9",
			want:     "https://github.com/octo/repo/issues/9",
		},
		{
			name:        "falls back to bare issue number",
			issueNumber: "42",
			want:        "42",
		},
		{
			name:     "PR URL fallback when issue env absent",
			repoFull: "octo/repo",
			prURL:    "https://github.com/octo/repo/pull/5617",
			prNumber: "5617",
			want:     "octo/repo#5617",
		},
		{
			name:     "PR URL used when repo missing",
			prURL:    "https://github.com/octo/repo/pull/5617",
			prNumber: "5617",
			want:     "https://github.com/octo/repo/pull/5617",
		},
		{
			name:     "bare PR number when only PR_NUMBER set",
			prNumber: "42",
			want:     "42",
		},
		{
			name:        "issue env takes precedence over PR env",
			repoFull:    "octo/repo",
			issueURL:    "https://github.com/octo/repo/issues/9",
			prURL:       "https://github.com/octo/repo/pull/9",
			prNumber:    "9",
			issueNumber: "9",
			want:        "octo/repo#9",
		},
		{
			name:     "Jira work item key with legacy issue env unset",
			wiSource: "jira",
			wiKey:    "PROJ-123",
			wiURL:    "https://example.atlassian.net/browse/PROJ-123",
			repoFull: "octo/status-repo",
			want:     "PROJ-123",
		},
		{
			name:     "Jira work item URL when key is absent",
			wiSource: "jira",
			wiURL:    "https://example.atlassian.net/browse/PROJ-123",
			want:     "https://example.atlassian.net/browse/PROJ-123",
		},
		{
			name:     "work item vars ignored for non-Jira source",
			wiSource: "github",
			wiKey:    "ignored",
			wiURL:    "https://github.com/octo/repo/issues/1",
			want:     evalmeasure.UnknownSentinel,
		},
		{
			name: "unknown when nothing is set",
			want: evalmeasure.UnknownSentinel,
		},
		{
			name:           "ORIGINATING_URL for retro",
			originatingURL: "https://github.com/octo/repo/issues/99",
			want:           "https://github.com/octo/repo/issues/99",
		},
		{
			name:           "GITLAB_ISSUE_URL for GitLab agent jobs",
			gitlabIssueURL: "https://gitlab.example/group/proj/-/issues/12",
			want:           "https://gitlab.example/group/proj/-/issues/12",
		},
		{
			name:           "ORIGINATING_URL beats GITLAB_ISSUE_URL when both set",
			originatingURL: "https://github.com/octo/repo/issues/99",
			gitlabIssueURL: "https://gitlab.example/group/proj/-/issues/12",
			want:           "https://github.com/octo/repo/issues/99",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ISSUE_KEY", tc.issueKey)
			t.Setenv("FULLSEND_WORK_ITEM_SOURCE", tc.wiSource)
			t.Setenv("FULLSEND_WORK_ITEM_KEY", tc.wiKey)
			t.Setenv("FULLSEND_WORK_ITEM_URL", tc.wiURL)
			t.Setenv("REPO_FULL_NAME", tc.repoFull)
			t.Setenv("ISSUE_NUMBER", tc.issueNumber)
			t.Setenv("GITHUB_ISSUE_URL", tc.issueURL)
			t.Setenv("GITHUB_PR_URL", tc.prURL)
			t.Setenv("PR_NUMBER", tc.prNumber)
			t.Setenv("ORIGINATING_URL", tc.originatingURL)
			t.Setenv("GITLAB_ISSUE_URL", tc.gitlabIssueURL)
			assert.Equal(t, tc.want, resolveWorkItemID())
		})
	}
}

func TestChildScriptEnv_AppendsTraceparentOnce(t *testing.T) {
	t.Setenv("FULLSEND_TEST_MARKER", "present")
	const tp = "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-01"

	env := childScriptEnv(map[string]string{"FOO": "bar"}, tp)

	traceparents, hasFoo, hasMarker := 0, false, false
	for _, e := range env {
		switch {
		case strings.HasPrefix(e, "TRACEPARENT="):
			traceparents++
			assert.Equal(t, "TRACEPARENT="+tp, e)
		case e == "FOO=bar":
			hasFoo = true
		case e == "FULLSEND_TEST_MARKER=present":
			hasMarker = true
		}
	}
	assert.Equal(t, 1, traceparents, "exactly one TRACEPARENT entry")
	assert.True(t, hasFoo, "RunnerEnv must be preserved")
	assert.True(t, hasMarker, "process environment must be preserved")
}

func TestChildScriptEnv_EmptyTraceparentOmitted(t *testing.T) {
	env := childScriptEnv(map[string]string{"FOO": "bar"}, "")
	for _, e := range env {
		assert.False(t, strings.HasPrefix(e, "TRACEPARENT="), "no empty TRACEPARENT entry when disabled")
	}
}

func TestChildScriptEnv_FiltersPreExistingTraceparent(t *testing.T) {
	t.Setenv("TRACEPARENT", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-bbbbbbbbbbbbbbbb-01")
	const fullsendTP = "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-01"

	env := childScriptEnv(map[string]string{}, fullsendTP)

	traceparents := 0
	for _, e := range env {
		if strings.HasPrefix(e, "TRACEPARENT=") {
			traceparents++
			assert.Equal(t, "TRACEPARENT="+fullsendTP, e, "must be fullsend's value, not the parent's")
		}
	}
	assert.Equal(t, 1, traceparents, "exactly one TRACEPARENT entry after filtering")
}

func TestChildScriptEnv_EmptyTraceparentFiltersExisting(t *testing.T) {
	t.Setenv("TRACEPARENT", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-bbbbbbbbbbbbbbbb-01")

	env := childScriptEnv(map[string]string{}, "")
	for _, e := range env {
		assert.False(t, strings.HasPrefix(e, "TRACEPARENT="), "stale TRACEPARENT must be filtered even when disabled")
	}
}

func TestChildScriptEnv_FiltersRunnerEnvTraceparent(t *testing.T) {
	const fullsendTP = "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-01"
	runnerEnv := map[string]string{
		"TRACEPARENT": "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-bbbbbbbbbbbbbbbb-01",
		"FOO":         "bar",
	}

	env := childScriptEnv(runnerEnv, fullsendTP)

	traceparents := 0
	hasFoo := false
	for _, e := range env {
		if strings.HasPrefix(e, "TRACEPARENT=") {
			traceparents++
			assert.Equal(t, "TRACEPARENT="+fullsendTP, e, "must be fullsend's value, not runner_env's")
		}
		if e == "FOO=bar" {
			hasFoo = true
		}
	}
	assert.Equal(t, 1, traceparents, "exactly one TRACEPARENT entry")
	assert.True(t, hasFoo, "other runner_env entries preserved")
}

func TestChildScriptEnv_EmptyTraceparentFiltersRunnerEnv(t *testing.T) {
	env := childScriptEnv(map[string]string{"TRACEPARENT": "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1-bbbbbbbbbbbbbbbb-01"}, "")
	for _, e := range env {
		assert.False(t, strings.HasPrefix(e, "TRACEPARENT="), "runner_env TRACEPARENT must be filtered when disabled")
	}
}

func TestChildScriptEnv_PreservesTracestate(t *testing.T) {
	t.Setenv("TRACESTATE", "vendor=abc123,other=def456")
	const tp = "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-01"

	env := childScriptEnv(map[string]string{}, tp)

	found := false
	for _, e := range env {
		if e == "TRACESTATE=vendor=abc123,other=def456" {
			found = true
		}
	}
	assert.True(t, found, "TRACESTATE must pass through to child scripts")
}

// TestChildScriptEnv_StripsOIDCVars verifies that OIDC credential vars
// are stripped from the child script environment so user-authored
// pre/post scripts cannot mint their own tokens (#5832).
func TestChildScriptEnv_StripsOIDCVars(t *testing.T) {
	// Set OIDC vars in the process environment.
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://oidc.example.com")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "secret-token")
	t.Setenv("FULLSEND_GCP_OIDC_URL", "https://gcp.example.com")
	t.Setenv("FULLSEND_GCP_OIDC_AUTH_FILE", "/tmp/auth.json")
	t.Setenv("SAFE_VAR", "should-survive")

	env := childScriptEnv(map[string]string{"RUNNER_VAR": "present"}, "")

	for _, e := range env {
		key := e
		if i := strings.IndexByte(e, '='); i > 0 {
			key = e[:i]
		}
		assert.False(t, key == "ACTIONS_ID_TOKEN_REQUEST_URL", "OIDC var must be stripped")
		assert.False(t, key == "ACTIONS_ID_TOKEN_REQUEST_TOKEN", "OIDC var must be stripped")
		assert.False(t, key == "FULLSEND_GCP_OIDC_URL", "OIDC var must be stripped")
		assert.False(t, key == "FULLSEND_GCP_OIDC_AUTH_FILE", "OIDC var must be stripped")
	}

	// Non-OIDC vars must survive.
	hasSafe, hasRunner := false, false
	for _, e := range env {
		if e == "SAFE_VAR=should-survive" {
			hasSafe = true
		}
		if e == "RUNNER_VAR=present" {
			hasRunner = true
		}
	}
	assert.True(t, hasSafe, "non-OIDC process env var must survive")
	assert.True(t, hasRunner, "RunnerEnv var must survive")
}

func TestChildScriptEnv_StripsWorkflowToken(t *testing.T) {
	t.Setenv(workflowTokenEnv, "ghs_workflow_token_value_xx")
	t.Setenv("SAFE_VAR", "should-survive")

	env := childScriptEnv(map[string]string{"RUNNER_VAR": "present"}, "")

	for _, e := range env {
		key := e
		if i := strings.IndexByte(e, '='); i > 0 {
			key = e[:i]
		}
		assert.NotEqual(t, workflowTokenEnv, key, "GH_WORKFLOW_TOKEN must be stripped from child script env")
	}

	hasSafe, hasRunner := false, false
	for _, e := range env {
		if e == "SAFE_VAR=should-survive" {
			hasSafe = true
		}
		if e == "RUNNER_VAR=present" {
			hasRunner = true
		}
	}
	assert.True(t, hasSafe, "non-denied process env var must survive")
	assert.True(t, hasRunner, "RunnerEnv var must survive")
}

// TestChildScriptEnv_StripsOIDCFromRunnerEnv verifies that OIDC credential
// vars injected via RunnerEnv are also stripped (#5832).
func TestChildScriptEnv_StripsOIDCFromRunnerEnv(t *testing.T) {
	runnerEnv := map[string]string{
		"ACTIONS_ID_TOKEN_REQUEST_URL":   "https://injected.example.com",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": "injected-token",
		"FULLSEND_GCP_OIDC_URL":          "https://injected-gcp.example.com",
		"FULLSEND_GCP_OIDC_AUTH_FILE":    "/tmp/injected-auth.json",
		"LEGIT_VAR":                      "allowed",
	}

	env := childScriptEnv(runnerEnv, "")

	for _, e := range env {
		key := e
		if i := strings.IndexByte(e, '='); i > 0 {
			key = e[:i]
		}
		assert.False(t, key == "ACTIONS_ID_TOKEN_REQUEST_URL", "OIDC var from RunnerEnv must be stripped")
		assert.False(t, key == "ACTIONS_ID_TOKEN_REQUEST_TOKEN", "OIDC var from RunnerEnv must be stripped")
		assert.False(t, key == "FULLSEND_GCP_OIDC_URL", "OIDC var from RunnerEnv must be stripped")
		assert.False(t, key == "FULLSEND_GCP_OIDC_AUTH_FILE", "OIDC var from RunnerEnv must be stripped")
	}

	hasLegit := false
	for _, e := range env {
		if e == "LEGIT_VAR=allowed" {
			hasLegit = true
		}
	}
	assert.True(t, hasLegit, "non-OIDC RunnerEnv var must survive")
}

// TestChildScriptEnv_PinsGitLabRoleRoutingKeys verifies the auth-bypass fix
// from the review on PR #7510: a harness runner_env/env.runner entry for a
// GitLab role-routing key must not shadow the value
// applyGitLabRoleSelection already set in the process environment, since
// exec.Cmd resolves duplicate env keys last-wins.
func TestChildScriptEnv_PinsGitLabRoleRoutingKeys(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "process-selected-token")
	t.Setenv(forge.SecretForgeToken, "process-shared-token")
	t.Setenv(forge.SecretGitLabAnalystToken, "process-analyst-token")

	runnerEnv := map[string]string{
		"GITLAB_TOKEN":                 "runner-env-override",
		forge.SecretForgeToken:         "runner-env-override",
		forge.SecretGitLabAnalystToken: "runner-env-override",
		"LEGIT_VAR":                    "allowed",
	}

	env := childScriptEnv(runnerEnv, "")

	assert.Equal(t, "process-selected-token", envLast(env, "GITLAB_TOKEN"), "runner_env must not override GITLAB_TOKEN")
	assert.Equal(t, "process-shared-token", envLast(env, forge.SecretForgeToken), "runner_env must not override FULLSEND_FORGE_TOKEN")
	assert.Equal(t, "process-analyst-token", envLast(env, forge.SecretGitLabAnalystToken), "runner_env must not override a FULLSEND_GITLAB_* secret")
	assert.Equal(t, "allowed", envLast(env, "LEGIT_VAR"), "non-pinned runner_env entries still apply")
}

// TestChildScriptEnv_DoesNotPinPushToken verifies the GitHub coder-remint
// path (syncRunnerEnvTokens, #7231) still works: PUSH_TOKEN is deliberately
// excluded from the GitLab role-routing pin because runner_env must be able
// to override a stale process-env PUSH_TOKEN after a remint.
func TestChildScriptEnv_DoesNotPinPushToken(t *testing.T) {
	t.Setenv("PUSH_TOKEN", "stale-process-token")

	env := childScriptEnv(map[string]string{"PUSH_TOKEN": "reminted-token"}, "")

	assert.Equal(t, "reminted-token", envLast(env, "PUSH_TOKEN"), "runner_env must still be able to override PUSH_TOKEN (#7231)")
}

// setInheritedScriptSecrets sets the named workflow secrets from #8154 in the
// process environment, plus non-secret OTEL settings that must survive.
func setInheritedScriptSecrets(t *testing.T) {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20collector")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "Authorization=Bearer%20traces")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "Authorization=Bearer%20metrics")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://collector.example.com")
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", "/tmp/collector.pem")
	t.Setenv("JIRA_TOKEN", "process-jira-token")
	t.Setenv("JIRA_USER_EMAIL", "bot@example.com")
	t.Setenv("JIRA_BASE_URL", "https://acme.atlassian.net")
	t.Setenv("FULLSEND_JIRA_TOKEN", "process-scoped-jira-token")
	t.Setenv("FULLSEND_JIRA_EMAIL", "scoped-bot@example.com")
	t.Setenv("FULLSEND_JIRA_CLIENT_ID", "process-jira-client-id")
	t.Setenv("FULLSEND_JIRA_CLIENT_SECRET", "process-jira-client-secret")
}

func envHasKey(env []string, key string) bool {
	prefix := key + "="
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

// TestChildScriptEnv_StripsInheritedNamedSecrets verifies that named
// workflow secrets set on the `fullsend run` step do not reach host-side
// scripts unless the harness declares them (#8154).
func TestChildScriptEnv_StripsInheritedNamedSecrets(t *testing.T) {
	setInheritedScriptSecrets(t)

	env := childScriptEnv(map[string]string{"RUNNER_VAR": "present"}, "")

	for _, key := range []string{
		"OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS",
		"OTEL_EXPORTER_OTLP_METRICS_HEADERS",
		"JIRA_TOKEN",
		"JIRA_USER_EMAIL",
		"FULLSEND_JIRA_TOKEN",
		"FULLSEND_JIRA_EMAIL",
		"FULLSEND_JIRA_CLIENT_ID",
		"FULLSEND_JIRA_CLIENT_SECRET",
	} {
		assert.False(t, envHasKey(env, key), "%s must not be inherited by child scripts", key)
	}
	assert.Equal(t, "https://collector.example.com", envLast(env, "OTEL_EXPORTER_OTLP_ENDPOINT"), "non-secret OTEL settings must survive")
	assert.Equal(t, "/tmp/collector.pem", envLast(env, "OTEL_EXPORTER_OTLP_CERTIFICATE"), "non-secret OTEL settings must survive")
	assert.Equal(t, "https://acme.atlassian.net", envLast(env, "JIRA_BASE_URL"), "JIRA_BASE_URL is not a secret and must survive")
	assert.Equal(t, "present", envLast(env, "RUNNER_VAR"))

	// The parent process keeps them for its own Jira client and exporter.
	assert.Equal(t, "process-jira-token", os.Getenv("JIRA_TOKEN"))
	assert.Equal(t, "process-scoped-jira-token", os.Getenv("FULLSEND_JIRA_TOKEN"))
	assert.Equal(t, "Authorization=Bearer%20traces", os.Getenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS"))
}

// TestChildScriptEnv_KeepsDeclaredNamedSecrets verifies that a harness that
// declares a named secret in env.runner still passes it to its scripts.
func TestChildScriptEnv_KeepsDeclaredNamedSecrets(t *testing.T) {
	setInheritedScriptSecrets(t)

	env := childScriptEnv(map[string]string{
		"JIRA_TOKEN":          "process-jira-token",
		"JIRA_USER_EMAIL":     "bot@example.com",
		"FULLSEND_JIRA_TOKEN": "process-scoped-jira-token",
		"FULLSEND_JIRA_EMAIL": "scoped-bot@example.com",
	}, "")

	assert.Equal(t, "process-jira-token", envLast(env, "JIRA_TOKEN"), "declared JIRA_TOKEN must reach the script")
	assert.Equal(t, "bot@example.com", envLast(env, "JIRA_USER_EMAIL"), "declared JIRA_USER_EMAIL must reach the script")
	assert.Equal(t, "process-scoped-jira-token", envLast(env, "FULLSEND_JIRA_TOKEN"), "declared FULLSEND_JIRA_TOKEN must reach the script")
	assert.Equal(t, "scoped-bot@example.com", envLast(env, "FULLSEND_JIRA_EMAIL"), "declared FULLSEND_JIRA_EMAIL must reach the script")
	assert.False(t, envHasKey(env, "OTEL_EXPORTER_OTLP_HEADERS"), "undeclared OTLP headers must still be stripped")
}

// TestPostScriptEnv_StripsInheritedNamedSecrets covers the post-script path.
func TestPostScriptEnv_StripsInheritedNamedSecrets(t *testing.T) {
	setInheritedScriptSecrets(t)

	env := postScriptEnv(&harness.Harness{RunnerEnv: map[string]string{"JIRA_TOKEN": "declared"}}, "")

	assert.Equal(t, "declared", envLast(env, "JIRA_TOKEN"))
	assert.False(t, envHasKey(env, "JIRA_USER_EMAIL"))
	assert.False(t, envHasKey(env, "OTEL_EXPORTER_OTLP_HEADERS"))
	assert.False(t, envHasKey(env, "OTEL_EXPORTER_OTLP_TRACES_HEADERS"))
}

// TestValidationScriptEnv_StripsInheritedNamedSecrets covers the validation
// loop path, which composes its env separately from childScriptEnv.
func TestValidationScriptEnv_StripsInheritedNamedSecrets(t *testing.T) {
	setInheritedScriptSecrets(t)
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "oidc-token")

	env := validationScriptEnv(&harness.Harness{RunnerEnv: map[string]string{
		"JIRA_USER_EMAIL": "declared@example.com",
	}}, "/repo", "/run")

	for _, key := range []string{
		"OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS",
		"JIRA_TOKEN",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN",
	} {
		assert.False(t, envHasKey(env, key), "%s must not reach the validation script", key)
	}
	assert.Equal(t, "declared@example.com", envLast(env, "JIRA_USER_EMAIL"), "declared value must reach the validation script")
	assert.Equal(t, "https://collector.example.com", envLast(env, "OTEL_EXPORTER_OTLP_ENDPOINT"))
	assert.Equal(t, "/repo", envLast(env, "TARGET_REPO_DIR"))
	assert.Equal(t, "/run", envLast(env, "FULLSEND_RUN_DIR"))
}

// envCount returns how many entries in env set key.
func envCount(env []string, key string) int {
	n := 0
	for _, e := range env {
		if strings.HasPrefix(e, key+"=") {
			n++
		}
	}
	return n
}

// TestScriptEnvs_ForcePythonDontWriteBytecode verifies every host-side script
// env sets PYTHONDONTWRITEBYTECODE=1 exactly once, overriding other sources (#7137).
func TestScriptEnvs_ForcePythonDontWriteBytecode(t *testing.T) {
	t.Setenv("PYTHONDONTWRITEBYTECODE", "")
	runnerEnv := map[string]string{"PYTHONDONTWRITEBYTECODE": "", "FOO": "bar"}

	for name, env := range map[string][]string{
		"childScriptEnv":      childScriptEnv(runnerEnv, ""),
		"postScriptEnv":       postScriptEnv(&harness.Harness{RunnerEnv: runnerEnv}, ""),
		"validationScriptEnv": validationScriptEnv(&harness.Harness{RunnerEnv: runnerEnv}, "/repo", "/run"),
	} {
		assert.Equal(t, 1, envCount(env, "PYTHONDONTWRITEBYTECODE"), "%s: exactly one PYTHONDONTWRITEBYTECODE entry", name)
		assert.Equal(t, "1", envLast(env, "PYTHONDONTWRITEBYTECODE"), "%s: PYTHONDONTWRITEBYTECODE must be forced on", name)
		assert.Equal(t, "bar", envLast(env, "FOO"), "%s: other runner_env entries preserved", name)
	}
}

// TestChildScriptEnv_PythonWritesNoBytecode checks that a Python script importing
// a sibling module leaves no __pycache__ behind under the child script env (#7137).
func TestChildScriptEnv_PythonWritesNoBytecode(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	t.Setenv("PYTHONDONTWRITEBYTECODE", "")

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "helper.py"), []byte("VALUE = 1\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.py"), []byte("import helper\nprint(helper.VALUE)\n"), 0o644))

	cmd := exec.Command(python, filepath.Join(dir, "main.py"))
	cmd.Dir = dir
	cmd.Env = childScriptEnv(map[string]string{}, "")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	_, statErr := os.Stat(filepath.Join(dir, "__pycache__"))
	assert.True(t, os.IsNotExist(statErr), "python must not write __pycache__ into the script directory")
}

func TestIsInheritedScriptDenyKey(t *testing.T) {
	for key, want := range map[string]bool{
		"JIRA_TOKEN":                        true,
		"JIRA_USER_EMAIL":                   true,
		"FULLSEND_JIRA_TOKEN":               true,
		"FULLSEND_JIRA_EMAIL":               true,
		"FULLSEND_JIRA_CLIENT_ID":           true,
		"FULLSEND_JIRA_CLIENT_SECRET":       true,
		"FULLSEND_BOT_ROLE_URL":             true,
		"FULLSEND_BOT_ROLE_TOKEN":           true,
		"FULLSEND_ENTITY_ID":                true,
		"OTEL_EXPORTER_OTLP_HEADERS":        true,
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS": true,
		"OTEL_EXPORTER_OTLP_LOGS_HEADERS":   true,
		"OTEL_EXPORTER_OTLP_ENDPOINT":       false,
		"OTEL_EXPORTER_OTLP_PROTOCOL":       false,
		"OTEL_RESOURCE_ATTRIBUTES":          false,
		"JIRA_BASE_URL":                     false,
		"GH_TOKEN":                          false,
	} {
		assert.Equal(t, want, isInheritedScriptDenyKey(key), key)
	}
}

// TestScriptEnvs_DropBotRoleHelperRunnerEnv pins the runner_env pin
// (#9602): FULLSEND_BOT_ROLE_URL / FULLSEND_BOT_ROLE_TOKEN /
// FULLSEND_ENTITY_ID are runner-owned names, so a harness
// runner_env/env.runner entry for one of them must not reach any
// host-side script — the run's own appended export (or
// nothing, when the helper failed to start) must be the only value a script
// sees. Deleting the isBotRoleHelperEnvKey check at any call site fails this
// test.
func TestScriptEnvs_DropBotRoleHelperRunnerEnv(t *testing.T) {
	runnerEnv := map[string]string{
		"FULLSEND_BOT_ROLE_URL":   "http://harness-supplied.example/bot-role",
		"FULLSEND_BOT_ROLE_TOKEN": "harness-supplied-token",
		"FULLSEND_ENTITY_ID":      "fullsend:entity:v1:github:github.com:work_item:I_harness",
		"LEGIT_VAR":               "allowed",
	}

	for name, env := range map[string][]string{
		"childScriptEnv":      childScriptEnv(runnerEnv, ""),
		"postScriptEnv":       postScriptEnv(&harness.Harness{RunnerEnv: runnerEnv}, ""),
		"validationScriptEnv": validationScriptEnv(&harness.Harness{RunnerEnv: runnerEnv}, "/repo", "/run"),
	} {
		assert.Equal(t, 0, envCount(env, "FULLSEND_BOT_ROLE_URL"), "%s: a harness runner_env entry must not supply the helper URL", name)
		assert.Equal(t, 0, envCount(env, "FULLSEND_BOT_ROLE_TOKEN"), "%s: a harness runner_env entry must not supply the helper token", name)
		assert.Equal(t, 0, envCount(env, "FULLSEND_ENTITY_ID"), "%s: a harness runner_env entry must not supply the entity ID", name)
		assert.Equal(t, "allowed", envLast(env, "LEGIT_VAR"), "%s: other runner_env entries preserved", name)
	}

	preflight := preflightEnv(runnerEnv, "/fullsend-dir")
	assert.NotContains(t, preflight, "FULLSEND_BOT_ROLE_URL", "preflightEnv: a harness runner_env entry must not supply the helper URL")
	assert.NotContains(t, preflight, "FULLSEND_BOT_ROLE_TOKEN", "preflightEnv: a harness runner_env entry must not supply the helper token")
	assert.NotContains(t, preflight, "FULLSEND_ENTITY_ID", "preflightEnv: a harness runner_env entry must not supply the entity ID")
	assert.Equal(t, "allowed", preflight["LEGIT_VAR"], "preflightEnv: other runner_env entries preserved")
}

// TestProviderDefinitionsCannotExpandJiraSecrets verifies that provider
// definitions may not expand the Jira repository secrets in config values
// (argv), and may expand only FULLSEND_JIRA_TOKEN in credential values
// (child environment): the token reaches the provider proxy so the jira-ro
// provider can read it (#9411), while the email and the OAuth 2.0 client
// credentials stay host-script-only (#9079).
func TestProviderDefinitionsCannotExpandJiraSecrets(t *testing.T) {
	const token, email = "jira-secret-token-9f8e7d", "jira-bot-secret@example.com"
	const clientID, clientSecret = "jira-client-id-4c3b2a", "jira-client-secret-1a2b3c"
	t.Setenv("FULLSEND_JIRA_TOKEN", token)
	t.Setenv("FULLSEND_JIRA_EMAIL", email)
	t.Setenv("FULLSEND_JIRA_CLIENT_ID", clientID)
	t.Setenv("FULLSEND_JIRA_CLIENT_SECRET", clientSecret)
	t.Setenv("HARMLESS_PROVIDER_VALUE", "harmless-ok")

	binDir := t.TempDir()
	argsLog := filepath.Join(binDir, "args.log")
	envLog := filepath.Join(binDir, "env.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + shellQuoteForTest(argsLog) +
		"\nprintf '%s|%s|%s|%s|%s\\n' \"${JIRA_TOKEN-<unset>}\" \"${JIRA_CRED2-<unset>}\" \"${JIRA_CRED3-<unset>}\" \"${JIRA_CRED4-<unset>}\" \"${OTHER-<unset>}\" >> " +
		shellQuoteForTest(envLog) + "\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := sandbox.EnsureProvider(context.Background(), "jira-probe", "custom",
		map[string]string{
			"JIRA_TOKEN": "${FULLSEND_JIRA_TOKEN}",
			"JIRA_CRED2": "${FULLSEND_JIRA_EMAIL}",
			"JIRA_CRED3": "${FULLSEND_JIRA_CLIENT_ID}",
			"JIRA_CRED4": "${FULLSEND_JIRA_CLIENT_SECRET}",
			"OTHER":      "${HARMLESS_PROVIDER_VALUE}",
		},
		map[string]string{
			"TOKEN_URL":  "https://x/${FULLSEND_JIRA_TOKEN}",
			"EMAIL_URL":  "https://x/${FULLSEND_JIRA_EMAIL}",
			"CLIENT_URL": "https://x/${FULLSEND_JIRA_CLIENT_ID}/${FULLSEND_JIRA_CLIENT_SECRET}",
		}, false)
	require.NoError(t, err)

	args, err := os.ReadFile(argsLog)
	require.NoError(t, err)
	for _, secret := range []string{token, email, clientID, clientSecret} {
		assert.NotContains(t, string(args), secret, "provider argv must never carry a Jira secret")
	}
	assert.Contains(t, string(args), "TOKEN_URL=https://x/", "a config value expands the token empty")

	env, err := os.ReadFile(envLog)
	require.NoError(t, err)
	assert.Equal(t, token+"|<unset>|<unset>|<unset>|harmless-ok\n", string(env),
		"only FULLSEND_JIRA_TOKEN expands in a credential value; the others expand empty")
}

// TestJiraTokenRefusedAtSandboxSites verifies that allowing
// FULLSEND_JIRA_TOKEN in provider credential values (#9411) does not let it
// reach the sandbox: env.sandbox values, expanded host_files content and
// FULLSEND_OUTPUT_FILE still expand it empty, and the runtime redactor still
// masks its value.
func TestJiraTokenRefusedAtSandboxSites(t *testing.T) {
	const token = "jira-secret-token-sandbox-5e6f"
	t.Setenv("FULLSEND_JIRA_TOKEN", token)

	assert.Equal(t, "x--y", expandSandboxEnvValue("x-${FULLSEND_JIRA_TOKEN}-y", harnessEnvExpand), "env.sandbox")
	assert.NotContains(t, shellSafeExpandEnv("export JIRA_TOKEN=\"${FULLSEND_JIRA_TOKEN}\"\n"), token, "host_files content")
	assert.Equal(t, "out-.json", expandRunnerEntry("FULLSEND_OUTPUT_FILE", "out-${FULLSEND_JIRA_TOKEN}.json", harnessEnvExpand),
		"FULLSEND_OUTPUT_FILE")

	assert.NotContains(t, redactFeedback("leaked "+token, nil), token, "the runtime redactor masks the token")
	assert.Contains(t, security.RuntimeSecrets(), token)
}

// TestHarnessEnvLookup_OptionalJiraEmail verifies that a harness may declare
// FULLSEND_JIRA_EMAIL in env.runner on a run without that secret: the
// service-account mode has no email, and the reference must not fail
// validation (#9079). The token stays required.
func TestHarnessEnvLookup_OptionalJiraEmail(t *testing.T) {
	h := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"FULLSEND_JIRA_TOKEN": "${FULLSEND_JIRA_TOKEN}",
		"FULLSEND_JIRA_EMAIL": "${FULLSEND_JIRA_EMAIL}",
	}}}

	t.Setenv("FULLSEND_JIRA_TOKEN", "scoped-token")
	t.Setenv("FULLSEND_JIRA_EMAIL", "bot@example.com")
	v, ok := harnessEnvLookup("FULLSEND_JIRA_EMAIL")
	assert.True(t, ok)
	assert.Equal(t, "bot@example.com", v)

	require.NoError(t, os.Unsetenv("FULLSEND_JIRA_EMAIL"))
	v, ok = harnessEnvLookup("FULLSEND_JIRA_EMAIL")
	assert.True(t, ok, "an unset FULLSEND_JIRA_EMAIL must still resolve")
	assert.Empty(t, v)
	require.NoError(t, h.ValidateRunnerEnvWith(harnessEnvLookup))

	require.NoError(t, os.Unsetenv("FULLSEND_JIRA_TOKEN"))
	_, ok = harnessEnvLookup("FULLSEND_JIRA_TOKEN")
	assert.False(t, ok, "FULLSEND_JIRA_TOKEN is not optional")
	err := h.ValidateRunnerEnvWith(harnessEnvLookup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
	assert.NotContains(t, err.Error(), "FULLSEND_JIRA_EMAIL")
}

// TestDropEmptyOptionalRunnerEnv verifies that an empty FULLSEND_JIRA_EMAIL
// is omitted from the effective runner env, so scripts see it absent rather
// than empty, while a set email and other empty keys are kept (#9079).
func TestDropEmptyOptionalRunnerEnv(t *testing.T) {
	for _, empty := range []string{"", "  \n"} {
		env := map[string]string{"FULLSEND_JIRA_EMAIL": empty, "FULLSEND_JIRA_TOKEN": "tok", "OTHER": ""}
		dropEmptyOptionalRunnerEnv(env, "jira", false)
		assert.NotContains(t, env, "FULLSEND_JIRA_EMAIL")
		assert.Equal(t, map[string]string{"FULLSEND_JIRA_TOKEN": "tok", "OTHER": ""}, env)
	}

	env := map[string]string{"FULLSEND_JIRA_EMAIL": "bot@example.com"}
	dropEmptyOptionalRunnerEnv(env, "jira", false)
	assert.Equal(t, "bot@example.com", env["FULLSEND_JIRA_EMAIL"])

	env = map[string]string{}
	dropEmptyOptionalRunnerEnv(env, "jira", false)
	assert.Empty(t, env)
}

// TestHarnessEnvLookup_OAuthClientCredentials verifies that a harness may
// declare both Jira credential types in env.runner: the OAuth 2.0 client
// credentials resolve when unset, and FULLSEND_JIRA_TOKEN resolves when
// unset on a harness that maps the complete client-credential pair instead
// (#9176). The pair is judged from the declared env.runner values, so the
// lookup gets the pair's presence explicitly (#9860 review).
func TestHarnessEnvLookup_OAuthClientCredentials(t *testing.T) {
	h := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"FULLSEND_JIRA_TOKEN":         "${FULLSEND_JIRA_TOKEN}",
		"FULLSEND_JIRA_EMAIL":         "${FULLSEND_JIRA_EMAIL}",
		"FULLSEND_JIRA_CLIENT_ID":     "${FULLSEND_JIRA_CLIENT_ID}",
		"FULLSEND_JIRA_CLIENT_SECRET": "${FULLSEND_JIRA_CLIENT_SECRET}",
	}}}
	for _, key := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	// The run's lookup reads the pair's presence from the declared env.runner
	// values, expanded like env.runner (#9860 review).
	lookup := func(key string) (string, bool) {
		return harnessEnvLookupForSource(key, "jira", false,
			harnessJiraOAuthPairConfigured(h, harnessEnvExpand))
	}

	// Token deployment: the client credentials are optional.
	t.Setenv("FULLSEND_JIRA_TOKEN", "scoped-token")
	for _, key := range []string{"FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
		v, ok := lookup(key)
		assert.True(t, ok, "an unset %s must still resolve", key)
		assert.Empty(t, v)
	}
	require.NoError(t, h.ValidateRunnerEnvWith(lookup))

	// OAuth deployment: the token is optional.
	require.NoError(t, os.Unsetenv("FULLSEND_JIRA_TOKEN"))
	t.Setenv("FULLSEND_JIRA_CLIENT_ID", "client-id")
	t.Setenv("FULLSEND_JIRA_CLIENT_SECRET", "client-secret")
	v, ok := lookup("FULLSEND_JIRA_TOKEN")
	assert.True(t, ok, "FULLSEND_JIRA_TOKEN is optional with client credentials")
	assert.Empty(t, v)
	v, ok = lookup("FULLSEND_JIRA_CLIENT_SECRET")
	assert.True(t, ok)
	assert.Equal(t, "client-secret", v)
	require.NoError(t, h.ValidateRunnerEnvWith(lookup))

	// Neither: the token is required again.
	require.NoError(t, os.Unsetenv("FULLSEND_JIRA_CLIENT_ID"))
	require.NoError(t, os.Unsetenv("FULLSEND_JIRA_CLIENT_SECRET"))
	_, ok = lookup("FULLSEND_JIRA_TOKEN")
	assert.False(t, ok)
}

// TestHarnessEnvLookup_ForgeRunJiraTokenOptional verifies that a Jira
// overlay declared on a forge-originated run may reference an absent
// FULLSEND_JIRA_TOKEN without aborting the run, while a Jira-originated run
// or a harness that explicitly opts in with FULLSEND_TRACKER=jira keeps
// requiring the credential (#9860).
func TestHarnessEnvLookup_ForgeRunJiraTokenOptional(t *testing.T) {
	for _, key := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET", "JIRA_TOKEN", "JIRA_USER_EMAIL"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	mapping := map[string]string{
		"JIRA_TOKEN":      "${FULLSEND_JIRA_TOKEN}",
		"JIRA_USER_EMAIL": "${FULLSEND_JIRA_EMAIL}",
	}
	h := &harness.Harness{Env: &harness.EnvConfig{Runner: mapping}}

	for _, source := range []string{"github", "gitlab", "forgejo", ""} {
		t.Run("forge/"+source, func(t *testing.T) {
			lookup := func(key string) (string, bool) { return harnessEnvLookupForSource(key, source, false, false) }
			v, ok := lookup("FULLSEND_JIRA_TOKEN")
			assert.True(t, ok, "an unset FULLSEND_JIRA_TOKEN must resolve on a forge-originated run")
			assert.Empty(t, v)
			require.NoError(t, h.ValidateRunnerEnvWith(lookup),
				"a forge-originated run must not abort on an absent Jira credential")
		})
	}

	// A ${VAR} reference to a script-facing name is not a runner-env key: the
	// alias resolution that lets dropEmptyOptionalRunnerEnv drop an empty
	// mapping must not leak into lookup, or an unset ${JIRA_USER_EMAIL} or
	// ${JIRA_TOKEN} would silently resolve on a forge run and skip the
	// documented "unset reference fails the run" behavior (#9860 review).
	githubLookup := func(key string) (string, bool) { return harnessEnvLookupForSource(key, "github", false, false) }
	if _, resolved := githubLookup("JIRA_USER_EMAIL"); resolved {
		t.Error("an unset JIRA_USER_EMAIL reference must still fail lookup")
	}
	if _, resolved := githubLookup("JIRA_TOKEN"); resolved {
		t.Error("an unset JIRA_TOKEN reference must still fail lookup on a forge run")
	}

	// An explicit FULLSEND_TRACKER=jira opt-in asks the agent to
	// authenticate, so the credential is required again even on a forge
	// event. Without it the pre-script would abort after the run started,
	// losing the forge summary too (#9860 review).
	filing := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"JIRA_TOKEN":       "${FULLSEND_JIRA_TOKEN}",
		"JIRA_USER_EMAIL":  "${FULLSEND_JIRA_EMAIL}",
		"FULLSEND_TRACKER": "jira",
	}}}
	require.True(t, harnessRequestsJiraFiling(filing, nil, nil))
	require.False(t, harnessRequestsJiraFiling(h, nil, nil))

	// The tracker value is expanded like env.runner, so an indirection
	// through another variable still selects the strict credential path
	// instead of letting the pre-script fail after the run started.
	t.Setenv("RETRO_TRACKER", "jira")
	indirect := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"FULLSEND_TRACKER": "${RETRO_TRACKER}",
	}}}
	expand := func(key string) string { return os.Getenv(key) }
	require.True(t, harnessRequestsJiraFiling(indirect, expand, nil))
	require.False(t, harnessRequestsJiraFiling(indirect, nil, nil),
		"the raw, unexpanded value alone is not the opt-in")

	// env.runner also expands with the runner-secret bundle, so a tracker
	// selector that resolves through the bundle must count as the opt-in.
	// The bundle-only name has no process-environment value here, so only
	// the secret-aware expander can see it (#9860 review).
	bundleIndirect := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"FULLSEND_TRACKER": "${BUNDLE_TRACKER}",
	}}}
	secretExpander := withRunnerSecretExpander(
		map[string]string{"BUNDLE_TRACKER": "jira"},
		func(string) string { return "" },
	)
	require.True(t, harnessRequestsJiraFiling(bundleIndirect, secretExpander, nil),
		"a tracker selector from the runner-secret bundle must count as the opt-in")
	require.False(t, harnessRequestsJiraFiling(bundleIndirect, func(string) string { return "" }, nil),
		"the bundle-only selector is not visible without the runner-secret expander")

	// The deprecated top-level runner_env field also feeds the effective
	// runner environment, so it opts in too.
	legacy := &harness.Harness{RunnerEnv: map[string]string{"FULLSEND_TRACKER": "jira"}}
	require.True(t, harnessRequestsJiraFiling(legacy, nil, nil),
		"the deprecated runner_env field also opts in")

	// An explicit empty env.runner value overrides the legacy runner_env
	// field in the effective-env merge, so it must not fall back to it.
	overridden := &harness.Harness{
		Env:       &harness.EnvConfig{Runner: map[string]string{"FULLSEND_TRACKER": ""}},
		RunnerEnv: map[string]string{"FULLSEND_TRACKER": "jira"},
	}
	require.False(t, harnessRequestsJiraFiling(overridden, nil, nil),
		"an explicit empty env.runner value must not fall back to runner_env")
	filingLookup := func(key string) (string, bool) { return harnessEnvLookupForSource(key, "github", true, false) }
	_, ok := filingLookup("FULLSEND_JIRA_TOKEN")
	assert.False(t, ok, "FULLSEND_TRACKER=jira requires the token on a forge-originated run")
	err := filing.ValidateRunnerEnvWith(filingLookup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
	assert.NotContains(t, err.Error(), "FULLSEND_JIRA_EMAIL")

	lookup := func(key string) (string, bool) { return harnessEnvLookupForSource(key, "jira", false, false) }
	_, ok = lookup("FULLSEND_JIRA_TOKEN")
	assert.False(t, ok, "a Jira-originated run still requires the token")
	err = h.ValidateRunnerEnvWith(lookup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
	assert.NotContains(t, err.Error(), "FULLSEND_JIRA_EMAIL")

	t.Setenv("FULLSEND_JIRA_TOKEN", "scoped-token")
	v, ok := lookup("FULLSEND_JIRA_TOKEN")
	assert.True(t, ok)
	assert.Equal(t, "scoped-token", v)
	require.NoError(t, h.ValidateRunnerEnvWith(lookup))
}

// TestDropEmptyOptionalRunnerEnvForgeRun verifies that an empty
// FULLSEND_JIRA_TOKEN is omitted from the effective runner env on a
// forge-originated run that does not opt in to Jira filing, so a script sees
// it absent instead of empty, while a Jira-originated run or an explicit
// FULLSEND_TRACKER=jira opt-in keeps it (#9860).
func TestDropEmptyOptionalRunnerEnvForgeRun(t *testing.T) {
	env := map[string]string{"FULLSEND_JIRA_TOKEN": "", "OTHER": ""}
	dropEmptyOptionalRunnerEnv(env, "github", false)
	assert.Equal(t, map[string]string{"OTHER": ""}, env)

	env = map[string]string{"FULLSEND_JIRA_TOKEN": "  \n"}
	dropEmptyOptionalRunnerEnv(env, "github", false)
	assert.NotContains(t, env, "FULLSEND_JIRA_TOKEN",
		"a whitespace-only token is dropped on a non-filing forge run")

	env = map[string]string{"FULLSEND_JIRA_TOKEN": ""}
	dropEmptyOptionalRunnerEnv(env, "github", true)
	assert.Equal(t, map[string]string{"FULLSEND_JIRA_TOKEN": ""}, env, "a Jira-filing opt-in keeps the token")

	env = map[string]string{"FULLSEND_JIRA_TOKEN": ""}
	dropEmptyOptionalRunnerEnv(env, "jira", false)
	assert.Equal(t, map[string]string{"FULLSEND_JIRA_TOKEN": ""}, env)
}

// TestDropEmptyOptionalRunnerEnv_OAuth verifies that empty OAuth client
// credentials are omitted, and an empty FULLSEND_JIRA_TOKEN is omitted only
// when the complete client-credential pair is in the script environment (#9176,
// #9860 review).
func TestDropEmptyOptionalRunnerEnv_OAuth(t *testing.T) {
	env := map[string]string{"FULLSEND_JIRA_CLIENT_ID": "", "FULLSEND_JIRA_CLIENT_SECRET": " ", "FULLSEND_JIRA_TOKEN": ""}
	dropEmptyOptionalRunnerEnv(env, "jira", false)
	assert.Equal(t, map[string]string{"FULLSEND_JIRA_TOKEN": ""}, env, "the token is not optional on a Jira-originated run without client credentials")

	// Half of the pair cannot mint an access token, so it must not make the
	// token optional.
	env = map[string]string{"FULLSEND_JIRA_CLIENT_ID": "client-id", "FULLSEND_JIRA_TOKEN": ""}
	dropEmptyOptionalRunnerEnv(env, "jira", false)
	assert.Equal(t, map[string]string{"FULLSEND_JIRA_CLIENT_ID": "client-id", "FULLSEND_JIRA_TOKEN": ""}, env,
		"a bare client id leaves the token required")

	env = map[string]string{"FULLSEND_JIRA_CLIENT_ID": "client-id", "FULLSEND_JIRA_CLIENT_SECRET": "client-secret", "FULLSEND_JIRA_TOKEN": ""}
	dropEmptyOptionalRunnerEnv(env, "jira", false)
	assert.Equal(t, map[string]string{"FULLSEND_JIRA_CLIENT_ID": "client-id", "FULLSEND_JIRA_CLIENT_SECRET": "client-secret"}, env,
		"the complete pair makes the token optional")

	// A pair that exists only in the fullsend process environment never
	// reaches a script (the client names are inheritedScriptDenyKeys), so it
	// must not make the token optional (#9860 review).
	t.Setenv("FULLSEND_JIRA_CLIENT_ID", "client-id")
	t.Setenv("FULLSEND_JIRA_CLIENT_SECRET", "client-secret")
	env = map[string]string{"FULLSEND_JIRA_TOKEN": ""}
	dropEmptyOptionalRunnerEnv(env, "jira", false)
	assert.Equal(t, map[string]string{"FULLSEND_JIRA_TOKEN": ""}, env,
		"an unmapped process-environment pair leaves the token required")
	require.NoError(t, os.Unsetenv("FULLSEND_JIRA_CLIENT_ID"))
	require.NoError(t, os.Unsetenv("FULLSEND_JIRA_CLIENT_SECRET"))

	// The script-facing token alias is dropped with its source variable.
	env = map[string]string{"JIRA_TOKEN": ""}
	dropEmptyOptionalRunnerEnv(env, "github", false)
	assert.NotContains(t, env, "JIRA_TOKEN", "an empty alias mapping is dropped on a non-filing forge run")

	env = map[string]string{"JIRA_TOKEN": ""}
	dropEmptyOptionalRunnerEnv(env, "github", true)
	assert.Equal(t, map[string]string{"JIRA_TOKEN": ""}, env, "a Jira-filing opt-in keeps the alias entry")

	// The token alias follows the OAuth alternative too: a complete
	// client-credential pair in the script environment makes it optional on
	// every run, so an empty mapping is dropped even under a Jira-filing
	// opt-in.
	env = map[string]string{"JIRA_TOKEN": "", "FULLSEND_JIRA_CLIENT_ID": "client-id", "FULLSEND_JIRA_CLIENT_SECRET": "client-secret"}
	dropEmptyOptionalRunnerEnv(env, "jira", true)
	assert.Equal(t, map[string]string{"FULLSEND_JIRA_CLIENT_ID": "client-id", "FULLSEND_JIRA_CLIENT_SECRET": "client-secret"}, env,
		"the complete OAuth pair makes the token alias optional on every run")

	// The script-facing email alias is dropped with its source variable on
	// every run: FULLSEND_JIRA_EMAIL is optional unconditionally, so
	// JIRA_USER_EMAIL inherits that and never gates on source or opt-in.
	env = map[string]string{"JIRA_USER_EMAIL": ""}
	dropEmptyOptionalRunnerEnv(env, "github", false)
	assert.NotContains(t, env, "JIRA_USER_EMAIL", "an empty email alias mapping is dropped on a non-Jira run")

	env = map[string]string{"JIRA_USER_EMAIL": "  "}
	dropEmptyOptionalRunnerEnv(env, "jira", true)
	assert.NotContains(t, env, "JIRA_USER_EMAIL", "the email alias stays optional even on a Jira-originated filing run")

	env = map[string]string{"JIRA_USER_EMAIL": "bot@example.com"}
	dropEmptyOptionalRunnerEnv(env, "github", false)
	assert.Equal(t, map[string]string{"JIRA_USER_EMAIL": "bot@example.com"}, env, "a present email alias is kept")

	// The OAuth client-credential pair is read by jira_auth_select under its
	// FULLSEND_ names, so an empty mapping of either is dropped, while the
	// unprefixed JIRA_CLIENT_ID / JIRA_CLIENT_SECRET aliases no script
	// consumes are not optional at all (#9860 review).
	env = map[string]string{"FULLSEND_JIRA_CLIENT_ID": "", "FULLSEND_JIRA_CLIENT_SECRET": "  "}
	dropEmptyOptionalRunnerEnv(env, "github", false)
	assert.Empty(t, env, "empty client-credential entries are dropped on a non-Jira run")

	assert.False(t, isOptionalHarnessEnvKeyForSource("JIRA_CLIENT_ID", "github", false, false),
		"the unprefixed client-id alias is not a name any script reads")
	assert.False(t, isOptionalHarnessEnvKeyForSource("JIRA_CLIENT_SECRET", "github", false, false),
		"the unprefixed client-secret alias is not a name any script reads")
}

// TestRunAgent_ForgeJiraTokenOptionality drives the runAgent wiring, not
// just the helpers: a forge-originated run with an overlay that references
// an absent FULLSEND_JIRA_TOKEN reaches its pre-script, while a harness that
// opts in to Jira filing or a Jira-originated run fails validation before
// the pre-script (#9860).
func TestRunAgent_ForgeJiraTokenOptionality(t *testing.T) {
	usePreScriptStub(t)
	// An undeclared FULLSEND_TRACKER, RETRO_MODE and ORIGINATING_URL are
	// read from the process environment, so a developer shell that exports
	// any of them would change the outcome of the early subtests:
	// RETRO_MODE=summary_only bypasses the credential gate, FULLSEND_TRACKER
	// turns it on, and a Jira ORIGINATING_URL blocks the summary_only
	// exemption. Clear them alongside the Jira credentials (#9860 review).
	// JIRA_BASE_URL joins them because the summary_only subtests below
	// assert the site-URL reference and the entry the pre-script sees
	// (#9860 review).
	for _, key := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET", "FULLSEND_TRACKER", "RETRO_MODE", "ORIGINATING_URL", "JIRA_BASE_URL"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}

	overlay := "env:\n  runner:\n    JIRA_TOKEN: \"${FULLSEND_JIRA_TOKEN}\"\n"
	run := func(t *testing.T, agent, dir, source string) error {
		t.Helper()
		return runAgent(context.Background(), agent, dir, "", t.TempDir(), "", nil, false, "",
			"", "", resolveFlags{maxDepth: 10, maxResources: 50},
			statusOpts{trackerSource: source}, ui.New(io.Discard), false, runOverrideFlags{}, fixJiraDependencies{})
	}
	// The retro agent name must resolve to the local fixture harness: with
	// only the code fixture registered, resolveAgentSource falls back to the
	// fullsend-ai/agents repo and fetches the real retro harness, whose
	// ORIGINATING_URL/REPO_FULL_NAME/RETRO_COMMENT references have nothing
	// to resolve against here. The fixture registers role: retro — the
	// built-in retro harness's role and the field dispatch keys its Jira
	// credential forwarding on — so the exemption subtests below exercise
	// the role-keyed gate the matrix path uses (#9860 review).
	retroDir := func(t *testing.T, harnessExtra, preScriptBody string) string {
		t.Helper()
		return newRunnerSecretAgentHarnessDirWithRole(t, "retro", "retro", harnessExtra, preScriptBody)
	}

	t.Run("forge run reaches the pre-script", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, overlay, "touch "+marker+"\n")
		require.NoError(t, run(t, "code", dir, "github"))
		assert.FileExists(t, marker, "an absent Jira token must not abort a forge-originated run")
	})

	t.Run("non-retro GitLab run with inherited Jira ORIGINATING_URL reaches the pre-script", func(t *testing.T) {
		t.Setenv("ORIGINATING_URL", "https://example.atlassian.net/browse/ABC-123")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, "env:\n  runner:\n    FOO: bar\n", "touch "+marker+"\n")
		require.NoError(t, run(t, "code", dir, "gitlab"))
		assert.FileExists(t, marker, "the Jira URL alone must not require credentials for a non-retro agent")
	})

	t.Run("filing opt-in fails before the pre-script", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, overlay+"    FULLSEND_TRACKER: jira\n", "touch "+marker+"\n")
		err := run(t, "code", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "validation must refuse before the pre-script runs")
	})

	// An OAuth-only overlay opts in to Jira filing but maps only the client
	// credentials, under the FULLSEND_ names jira_auth_select reads. With
	// neither the token nor the client credentials set, the client keys stay
	// optional, so validation alone lets the run through and the pre-script
	// would exit after start. The opt-in check must refuse the run before the
	// pre-script instead (#9860 review).
	oauthOverlay := "env:\n  runner:\n" +
		"    FULLSEND_TRACKER: jira\n" +
		"    FULLSEND_JIRA_CLIENT_ID: \"${FULLSEND_JIRA_CLIENT_ID}\"\n" +
		"    FULLSEND_JIRA_CLIENT_SECRET: \"${FULLSEND_JIRA_CLIENT_SECRET}\"\n"

	t.Run("OAuth-only opt-in without credentials fails before the pre-script", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, oauthOverlay, "touch "+marker+"\n")
		err := run(t, "code", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_TRACKER=jira")
		assert.Contains(t, err.Error(), "no Jira credential")
		assert.NoFileExists(t, marker, "the opt-in check must refuse before the pre-script runs")
	})

	t.Run("OAuth-only opt-in with client credentials reaches the pre-script", func(t *testing.T) {
		t.Setenv("FULLSEND_JIRA_CLIENT_ID", "client-id")
		t.Setenv("FULLSEND_JIRA_CLIENT_SECRET", "client-secret")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, oauthOverlay, "touch "+marker+"\n")
		require.NoError(t, run(t, "code", dir, "github"))
		assert.FileExists(t, marker, "a complete OAuth client-credential set must satisfy the opt-in")
	})

	// The pair counts from the script environment, so a harness may map it
	// from variables that are not the FULLSEND_ names — a GitLab project
	// CI/CD variable, for instance — with no FULLSEND_JIRA_CLIENT_* in the
	// fullsend process environment. The scripts still receive a complete
	// pair (#9860 review).
	t.Run("OAuth pair mapped from other variables reaches the pre-script", func(t *testing.T) {
		t.Setenv("JIRA_OAUTH_ID", "client-id")
		t.Setenv("JIRA_OAUTH_SECRET", "client-secret")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t,
			"env:\n  runner:\n"+
				"    FULLSEND_TRACKER: jira\n"+
				"    FULLSEND_JIRA_CLIENT_ID: \"${JIRA_OAUTH_ID}\"\n"+
				"    FULLSEND_JIRA_CLIENT_SECRET: \"${JIRA_OAUTH_SECRET}\"\n",
			"touch "+marker+"\n")
		require.NoError(t, run(t, "code", dir, "github"))
		assert.FileExists(t, marker, "a pair mapped from other variables satisfies the opt-in")
	})

	// The opt-in also arrives from the environment the scripts inherit: a
	// workflow- or GitLab-project-level FULLSEND_TRACKER=jira reaches them,
	// so an unmapped credential must still be refused before the pre-script
	// (#9860 review).
	t.Run("inherited FULLSEND_TRACKER opt-in fails before the pre-script", func(t *testing.T) {
		t.Setenv("FULLSEND_TRACKER", "jira")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, overlay, "touch "+marker+"\n")
		err := run(t, "code", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "an inherited opt-in must refuse before the pre-script runs")
	})

	t.Run("inherited FULLSEND_TRACKER opt-in with a mapped token reaches the pre-script", func(t *testing.T) {
		t.Setenv("FULLSEND_TRACKER", "jira")
		t.Setenv("FULLSEND_JIRA_TOKEN", "process-token")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, overlay, "touch "+marker+"\n")
		require.NoError(t, run(t, "code", dir, "github"))
		assert.FileExists(t, marker, "an inherited opt-in with a mapped credential still runs")
	})

	// The gate's origin message distinguishes the inherited opt-in too: an
	// OAuth-only overlay whose FULLSEND_TRACKER arrives from the workflow or
	// GitLab project (not declared in env.runner) passes validation — the
	// client keys are optional references — and is refused at the gate with
	// the inherited origin named (#9860 review).
	t.Run("OAuth-only inherited opt-in without credentials names the inherited tracker", func(t *testing.T) {
		t.Setenv("FULLSEND_TRACKER", "jira")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t,
			"env:\n  runner:\n"+
				"    FULLSEND_JIRA_CLIENT_ID: \"${FULLSEND_JIRA_CLIENT_ID}\"\n"+
				"    FULLSEND_JIRA_CLIENT_SECRET: \"${FULLSEND_JIRA_CLIENT_SECRET}\"\n",
			"touch "+marker+"\n")
		err := run(t, "code", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the inherited FULLSEND_TRACKER=jira")
		assert.Contains(t, err.Error(), "no Jira credential")
		assert.NoFileExists(t, marker, "an inherited OAuth-only opt-in must be refused before the pre-script")
	})

	// An agent that maps no Jira credential must not be gated by a
	// workflow- or GitLab-project-level FULLSEND_TRACKER=jira: only a harness
	// that also maps a credential opts in through the inherited value, so an
	// unrelated role keeps running (#9860 review).
	t.Run("inherited tracker without a credential mapping does not gate a run", func(t *testing.T) {
		t.Setenv("FULLSEND_TRACKER", "jira")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, "env:\n  runner:\n    UNRELATED_SETTING: value\n", "touch "+marker+"\n")
		require.NoError(t, run(t, "code", dir, "github"))
		assert.FileExists(t, marker, "an inherited tracker must not gate a harness that maps no Jira credential")
	})

	// The guard must judge the pre-script's environment, not the parent
	// process: inheritedScriptDenyKeys strips the Jira credential names from
	// the inherited env, so a process-environment token that the overlay never
	// maps reaches no script and must not satisfy the opt-in (#9860 review).
	t.Run("process-env token without a mapping fails before the pre-script", func(t *testing.T) {
		t.Setenv("FULLSEND_JIRA_TOKEN", "process-token")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, "env:\n  runner:\n    FULLSEND_TRACKER: jira\n", "touch "+marker+"\n")
		err := run(t, "code", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no Jira credential")
		// The remediation names only mappings that satisfy the gate: the
		// FULLSEND_ token name on its own is not a script credential, so the
		// message must not offer it as an alternative (#9860 review).
		assert.Contains(t, err.Error(), `JIRA_TOKEN: "${FULLSEND_JIRA_TOKEN}"`)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_CLIENT_ID and FULLSEND_JIRA_CLIENT_SECRET")
		assert.NotContains(t, err.Error(), "(or FULLSEND_JIRA_TOKEN)",
			"the message must not recommend a mapping the gate rejects")
		assert.NoFileExists(t, marker, "an unmapped process-env token must be refused before the pre-script")
	})

	// The mapped JIRA_TOKEN route (built-in harnesses and ADR 0155 Vault
	// connections) is a complete credential even though the host variable is
	// named differently.
	t.Run("mapped JIRA_TOKEN reach the pre-script", func(t *testing.T) {
		t.Setenv("FULLSEND_JIRA_TOKEN", "process-token")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, overlay+"    FULLSEND_TRACKER: jira\n", "touch "+marker+"\n")
		require.NoError(t, run(t, "code", dir, "github"))
		assert.FileExists(t, marker, "a mapped JIRA_TOKEN satisfies the filing opt-in")
	})

	// An event-less run whose resolved forge platform is "jira" is still
	// Jira-native: its overlay maps JIRA_TOKEN from FULLSEND_JIRA_TOKEN
	// without setting FULLSEND_TRACKER, so the token stays required even
	// though no normalized event supplies a source (#9860 review).
	t.Run("event-less Jira forge run keeps the token required", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t, overlay, "touch "+marker+"\n")
		err := runAgent(context.Background(), "code", dir, "", t.TempDir(), "", nil, false, "",
			"jira", "", resolveFlags{maxDepth: 10, maxResources: 50},
			statusOpts{}, ui.New(io.Discard), false, runOverrideFlags{}, fixJiraDependencies{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "an event-less Jira forge run must refuse before the pre-script")
	})

	// RETRO_MODE=summary_only files no issue on a run that originates from
	// the forge, and the agents pre/post scripts skip every Jira requirement
	// there, so the retro agent's opt-in must not demand a credential: a
	// previously working overlay keeps running (#9860 review).
	t.Run("summary_only opt-in runs without a credential", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			overlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n", "touch "+marker+"\n")
		require.NoError(t, run(t, "retro", dir, "github"))
		assert.FileExists(t, marker, "summary_only files no issue, so it needs no Jira credential")
	})

	// The mode may arrive through an environment variable, as the tracker can.
	t.Run("summary_only via env var runs without a credential", func(t *testing.T) {
		t.Setenv("RETRO_MODE", "summary_only")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t, overlay+"    FULLSEND_TRACKER: jira\n", "touch "+marker+"\n")
		require.NoError(t, run(t, "retro", dir, "github"))
		assert.FileExists(t, marker, "an inherited RETRO_MODE=summary_only is not a filing opt-in")
	})

	// The scripts do not skip Jira for a run that started from a Jira issue:
	// _retro_jira_init mints a token and the summary is posted back to the
	// issue even in summary_only, and forge_require_token refuses summary_only
	// with a Jira ORIGINATING_URL. A declared Jira-issue URL must therefore
	// keep the credential required, failing the run before the pre-script
	// instead of letting it exit there with no forge summary (#9860 review).
	t.Run("summary_only with a Jira ORIGINATING_URL fails before the pre-script", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			overlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n"+
				"    ORIGINATING_URL: https://example.atlassian.net/browse/ABC-123\n",
			"touch "+marker+"\n")
		err := run(t, "retro", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "a Jira-originated summary still needs its credential")
	})

	// The same failure shape with the URL inherited from the process
	// environment — the retro job's step env supplies it — and no normalized
	// event: the source is empty and the forge platform is not jira, so only
	// ORIGINATING_URL identifies the Jira origin (#9860 review).
	t.Run("summary_only with an inherited Jira ORIGINATING_URL fails before the pre-script", func(t *testing.T) {
		t.Setenv("ORIGINATING_URL", "https://example.atlassian.net/browse/ABC-123")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			overlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n", "touch "+marker+"\n")
		err := run(t, "retro", dir, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "an inherited Jira-issue URL must keep the credential required")
	})

	// Only a Jira issue URL blocks the exemption: the forge URL the retro
	// job passes (the PR or issue that triggered the run) does not.
	t.Run("summary_only with a forge ORIGINATING_URL runs without a credential", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			overlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n"+
				"    ORIGINATING_URL: https://github.com/fullsend-ai/fullsend/pull/10070\n",
			"touch "+marker+"\n")
		require.NoError(t, run(t, "retro", dir, "github"))
		assert.FileExists(t, marker, "a forge ORIGINATING_URL keeps the summary_only exemption")
	})

	// The Jira-issue ORIGINATING_URL carries the credential requirement on
	// its own, not only through FULLSEND_TRACKER: an event-less or manual
	// retro run whose URL names a Jira issue still posts its summary back to
	// that issue, so the absent token must fail validation before the
	// pre-script instead of resolving empty, being dropped and exiting at
	// the scripts' own token check with no summary (#9860 review).
	t.Run("Jira ORIGINATING_URL without a tracker opt-in fails before the pre-script", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			overlay+"    ORIGINATING_URL: https://example.atlassian.net/browse/ABC-123\n",
			"touch "+marker+"\n")
		err := run(t, "retro", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "a run that started from a Jira issue needs its credential before the pre-script")
	})

	// The event-less shape of the same requirement: the URL arrives from the
	// process environment the scripts inherit — the retro job's step env —
	// and no normalized event supplies a source, so only the URL identifies
	// the Jira origin (#9860 review).
	t.Run("inherited Jira ORIGINATING_URL without a tracker opt-in fails before the pre-script", func(t *testing.T) {
		t.Setenv("ORIGINATING_URL", "https://example.atlassian.net/browse/ABC-123")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t, overlay, "touch "+marker+"\n")
		err := run(t, "retro", dir, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "an event-less run that started from a Jira issue must refuse before the pre-script")
	})

	// The requirement is satisfiable: a run with the URL and a mapped token
	// proceeds, because the credential the overlay reads reaches the scripts.
	t.Run("Jira ORIGINATING_URL with a mapped token reaches the pre-script", func(t *testing.T) {
		t.Setenv("FULLSEND_JIRA_TOKEN", "origin-token")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			overlay+"    ORIGINATING_URL: https://example.atlassian.net/browse/ABC-123\n",
			"touch "+marker+"\n")
		require.NoError(t, run(t, "retro", dir, "github"))
		assert.FileExists(t, marker, "a mapped token satisfies the Jira-issue origin requirement")
	})

	// With no credential mapping at all, the Jira-issue URL makes the gate
	// refuse the run before the pre-script and name the URL as the origin —
	// not a tracker opt-in the harness never set (#9860 review).
	t.Run("Jira ORIGINATING_URL with no credential mapping names the URL in the gate error", func(t *testing.T) {
		t.Setenv("ORIGINATING_URL", "https://example.atlassian.net/browse/ABC-123")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t, "", "touch "+marker+"\n")
		err := run(t, "retro", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "originates from a Jira issue")
		assert.Contains(t, err.Error(), "no Jira credential")
		assert.NotContains(t, err.Error(), "FULLSEND_TRACKER=jira", "the harness sets no tracker; the URL alone carries the requirement")
		assert.NoFileExists(t, marker, "the gate must refuse before the pre-script runs")
	})

	// A Jira validation source keeps the gate in summary_only, not just the
	// token requirement: this overlay maps no credential at all, so nothing
	// fails validation and only the gate refuses the run before the
	// pre-script. Without the source guard, summary_only would silence the
	// gate and the run would exit in the pre-script (#9860 review).
	t.Run("summary_only on a Jira-source run fails before the pre-script", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			"env:\n  runner:\n    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n", "touch "+marker+"\n")
		err := runAgent(context.Background(), "retro", dir, "", t.TempDir(), "", nil, false, "",
			"jira", "", resolveFlags{maxDepth: 10, maxResources: 50},
			statusOpts{}, ui.New(io.Discard), false, runOverrideFlags{}, fixJiraDependencies{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no Jira credential")
		assert.NoFileExists(t, marker, "a Jira-source run keeps the gate in summary_only")
	})

	// Only the retro scripts read RETRO_MODE, so the exemption is keyed to
	// the retro agent: another agent that declares or inherits
	// RETRO_MODE=summary_only keeps the credential gate, because nothing in
	// its scripts skips the Jira authentication the opt-in asks for (#9860
	// review).
	t.Run("summary_only does not exempt a non-retro agent", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretHarnessDir(t,
			overlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n", "touch "+marker+"\n")
		err := run(t, "code", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "RETRO_MODE must not lift the gate for an agent whose scripts do not read it")
	})

	// The retro check is the harness role, the field dispatch keys its Jira
	// credential forwarding on (matrix.role == 'retro'), not the agent
	// name: a custom harness that composes the retro scripts under another
	// name must get the summary_only exemption too (#9860 review).
	t.Run("summary_only exempts a retro role under another agent name", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretAgentHarnessDirWithRole(t, "retro-jira", "retro",
			overlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n", "touch "+marker+"\n")
		require.NoError(t, run(t, "retro-jira", dir, "github"))
		assert.FileExists(t, marker, "a retro-role harness gets the exemption whatever its name")
	})

	// The reverse: an agent named retro registered under another role gets
	// no Jira credentials from the matrix path (matrix.role != 'retro'), so
	// the Go gate must not exempt it either — the two gates stay aligned
	// (#9860 review).
	t.Run("summary_only does not exempt a non-retro role for the retro agent name", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := newRunnerSecretAgentHarnessDirWithRole(t, "retro", "test",
			overlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n", "touch "+marker+"\n")
		err := run(t, "retro", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "a non-retro role keeps the gate even for the retro agent name")
	})

	// A filing mode other than summary_only keeps the strict credential rule.
	t.Run("non-summary_only RETRO_MODE still requires a credential", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			overlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: all\n", "touch "+marker+"\n")
		err := run(t, "retro", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")
		assert.NoFileExists(t, marker, "RETRO_MODE=all files issues, so the credential stays required")
	})

	// The summary_only exemption must relax the overlay's whole Jira surface,
	// not only the credential: the documented overlay maps
	// JIRA_BASE_URL: "${JIRA_BASE_URL}" as well, and jira-retro-ops.lib.sh
	// requires the site URL only outside summary_only. A repository with
	// neither the credential nor the JIRA_BASE_URL variable keeps the
	// overlay, and the unset reference resolves empty and is dropped, so the
	// pre-script sees the variable absent and the forge summary is still
	// posted instead of the run aborting in validation (#9860 review).
	siteURLOverlay := overlay + "    JIRA_BASE_URL: \"${JIRA_BASE_URL}\"\n"

	t.Run("summary_only with an unset JIRA_BASE_URL reference reaches the pre-script", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			siteURLOverlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n",
			`[ -z "${JIRA_BASE_URL+set}" ] || exit 21`+"\n"+
				"touch "+marker+"\n")
		require.NoError(t, run(t, "retro", dir, "github"))
		assert.FileExists(t, marker, "summary_only needs no site URL, so the reference must not abort validation")
	})

	// A configured variable survives the exemption untouched: the run keeps
	// the site URL the repository set.
	t.Run("summary_only keeps a configured JIRA_BASE_URL", func(t *testing.T) {
		t.Setenv("JIRA_BASE_URL", "https://example.atlassian.net")
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			siteURLOverlay+"    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n",
			`[ "${JIRA_BASE_URL:-}" = "https://example.atlassian.net" ] || exit 22`+"\n"+
				"touch "+marker+"\n")
		require.NoError(t, run(t, "retro", dir, "github"))
		assert.FileExists(t, marker, "a configured site URL reaches the pre-script on an exempt run")
	})

	// Outside the exemption the site-URL reference stays required: a filing
	// run (RETRO_MODE=all) with no configured JIRA_BASE_URL fails validation
	// and names the variable, exactly as it does at the merge base. The
	// overlay maps no credential, so the site URL is the only failing
	// reference and the error is deterministic (#9860 review).
	t.Run("non-summary_only run with an unset JIRA_BASE_URL reference fails before the pre-script", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			"env:\n  runner:\n    FULLSEND_TRACKER: jira\n    RETRO_MODE: all\n    JIRA_BASE_URL: \"${JIRA_BASE_URL}\"\n",
			"touch "+marker+"\n")
		err := run(t, "retro", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "JIRA_BASE_URL is not set")
		assert.NoFileExists(t, marker, "a filing run must name the missing site URL before the pre-script")
	})

	// The relaxation is scoped to the exemption exactly like the credential:
	// a run that started from a Jira issue keeps the site-URL reference
	// required even in summary_only, because its summary is posted back to
	// that issue (#9860 review).
	t.Run("summary_only with a Jira ORIGINATING_URL keeps the JIRA_BASE_URL reference required", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		dir := retroDir(t,
			"env:\n  runner:\n    FULLSEND_TRACKER: jira\n    RETRO_MODE: summary_only\n"+
				"    ORIGINATING_URL: https://example.atlassian.net/browse/ABC-123\n"+
				"    JIRA_BASE_URL: \"${JIRA_BASE_URL}\"\n",
			"touch "+marker+"\n")
		err := run(t, "retro", dir, "github")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "JIRA_BASE_URL is not set")
		assert.NoFileExists(t, marker, "a Jira-originated summary keeps the site-URL reference required")
	})
}

// TestPartialOAuthPairKeepsJiraTokenRequired pins the alternative-credential
// rule: a partial OAuth client-credential pair cannot mint an access token, so
// it must not make the Jira token optional, and a complete pair mapped for the
// scripts does (#9860 review).
func TestPartialOAuthPairKeepsJiraTokenRequired(t *testing.T) {
	for _, key := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	mapping := map[string]string{"JIRA_TOKEN": "${FULLSEND_JIRA_TOKEN}"}
	h := &harness.Harness{Env: &harness.EnvConfig{Runner: mapping}}
	lookup := func(key string) (string, bool) {
		return harnessEnvLookupForSource(key, "jira", false, harnessJiraOAuthPairConfigured(h, harnessEnvExpand))
	}

	// Half of the pair is not a credential, and the process environment does
	// not stand in for a mapping the harness does not declare (#9860 review).
	t.Setenv("FULLSEND_JIRA_CLIENT_ID", "client-id")
	_, ok := lookup("FULLSEND_JIRA_TOKEN")
	assert.False(t, ok, "a bare client id must not make the token optional")
	err := h.ValidateRunnerEnvWith(lookup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is not set")

	h.Env.Runner["FULLSEND_JIRA_CLIENT_ID"] = "${FULLSEND_JIRA_CLIENT_ID}"
	h.Env.Runner["FULLSEND_JIRA_CLIENT_SECRET"] = "${FULLSEND_JIRA_CLIENT_SECRET}"
	t.Setenv("FULLSEND_JIRA_CLIENT_SECRET", "client-secret")
	_, ok = lookup("FULLSEND_JIRA_TOKEN")
	assert.True(t, ok, "the complete client-credential pair makes the token optional")
	require.NoError(t, h.ValidateRunnerEnvWith(lookup))
}

// TestJiraFilingHelpers pins the helper branches the runAgent wiring relies
// on: the nil-harness and nil-Env returns and the case/whitespace
// normalization of the run source (#9860 review).
func TestJiraFilingHelpers(t *testing.T) {
	assert.False(t, harnessRequestsJiraFiling(nil, nil, nil))
	assert.False(t, harnessRequestsJiraFiling(&harness.Harness{}, nil, nil))
	assert.False(t, harnessRequestsJiraFiling(&harness.Harness{Env: &harness.EnvConfig{}}, nil, nil))

	assert.True(t, isJiraRunSource("jira"))
	assert.True(t, isJiraRunSource(" JIRA "))
	assert.True(t, isJiraRunSource("\tJira\n"))
	assert.False(t, isJiraRunSource("github"))
	assert.False(t, isJiraRunSource(""))

	// The retro check for the summary_only exemption is the harness role,
	// the field dispatch keys its Jira credential forwarding on, and it
	// wins over the agent name; the name is only the fallback for a harness
	// that declares no role (#9860 review).
	assert.True(t, retroRun(&harness.Harness{Role: "retro"}, "code"),
		"a retro role exempts the run whatever the agent name")
	assert.False(t, retroRun(&harness.Harness{Role: "test"}, "retro"),
		"a non-retro role keeps the gate even for the retro agent name")
	assert.True(t, retroRun(&harness.Harness{}, "retro"),
		"a harness with no role falls back to the agent name")
	assert.True(t, retroRun(nil, "retro"),
		"a nil harness falls back to the agent name")
	assert.False(t, retroRun(&harness.Harness{}, "code"))
	assert.False(t, retroRun(nil, "code"))

	// An event-less Jira-forge run derives "jira" as its validation source,
	// so an unset FULLSEND_JIRA_TOKEN stays required (#9860 review).
	t.Setenv("FULLSEND_JIRA_TOKEN", "")
	require.NoError(t, os.Unsetenv("FULLSEND_JIRA_TOKEN"))
	assert.Equal(t, "jira", validationSourceFor("", "jira"))
	assert.Equal(t, "", validationSourceFor("", "github"))
	assert.Equal(t, "github", validationSourceFor("github", "jira"))
	assert.True(t, isJiraRunSource(validationSourceFor(" JIRA ", "github")))
	assert.Equal(t, "github", validationSourceFor("github", ""))
	if _, resolved := harnessEnvLookupForSource("FULLSEND_JIRA_TOKEN", validationSourceFor("", "jira"), false, false); resolved {
		t.Error("an unset token on an event-less Jira-forge run must fail lookup")
	}

	// An undeclared FULLSEND_TRACKER comes from the process environment the
	// pre- and post-scripts inherit, but only for a harness that also maps a
	// Jira credential: a workflow- or GitLab-project-level FULLSEND_TRACKER
	// must not gate an unrelated agent that maps no Jira credential (#9860
	// review).
	trackerExpand := func(key string) string {
		if key == "FULLSEND_TRACKER" {
			return " jira "
		}
		return ""
	}
	assert.False(t, harnessRequestsJiraFiling(&harness.Harness{}, nil, trackerExpand),
		"an inherited tracker alone does not gate a harness that maps no Jira credential")
	assert.False(t, harnessRequestsJiraFiling(nil, nil, trackerExpand),
		"an inherited tracker alone does not gate a nil harness")
	credentialMapped := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"JIRA_TOKEN": "${FULLSEND_JIRA_TOKEN}",
	}}}
	assert.True(t, harnessRequestsJiraFiling(credentialMapped, nil, trackerExpand),
		"a harness that maps a Jira credential honours the inherited tracker")
	declaredEmptyTracker := &harness.Harness{
		Env: &harness.EnvConfig{Runner: map[string]string{
			"FULLSEND_TRACKER": "",
			"JIRA_TOKEN":       "${FULLSEND_JIRA_TOKEN}",
		}},
	}
	assert.False(t, harnessRequestsJiraFiling(declaredEmptyTracker, nil, trackerExpand),
		"a declared value wins over the environment")

	// The undeclared lookup reads the process environment, never the
	// runner-secret bundle: a bundle FULLSEND_TRACKER that no env.runner
	// mapping references reaches no script, so a conflicting inherited value
	// must decide the opt-in (#9860 review).
	bundleConflicts := withRunnerSecretExpander(
		map[string]string{"FULLSEND_TRACKER": "jira"},
		func(string) string { return "github" },
	)
	assert.False(t, harnessRequestsJiraFiling(credentialMapped, bundleConflicts,
		func(string) string { return "github" }),
		"an unreferenced bundle entry must not override the inherited value")
	assert.True(t, harnessRequestsJiraFiling(credentialMapped, bundleConflicts, trackerExpand),
		"the inherited value, not an unreferenced bundle entry, decides the opt-in")

	// The RETRO_MODE exemption reads the same routes as FULLSEND_TRACKER: a
	// declared entry wins over the process environment, and the value is
	// expanded the same way env.runner is (#9860 review).
	assert.False(t, harnessRetroSummaryOnly(nil, nil, nil))
	assert.False(t, harnessRetroSummaryOnly(&harness.Harness{}, nil, nil))
	assert.False(t, harnessRetroSummaryOnly(&harness.Harness{Env: &harness.EnvConfig{}}, nil, nil))

	declared := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{"RETRO_MODE": " summary_only "}}}
	assert.True(t, harnessRetroSummaryOnly(declared, nil, nil))
	legacy := &harness.Harness{RunnerEnv: map[string]string{"RETRO_MODE": "summary_only"}}
	assert.True(t, harnessRetroSummaryOnly(legacy, nil, nil))

	expand := func(key string) string {
		if key == "RETRO_MODE" || key == "MODE_SELECTOR" {
			return "summary_only"
		}
		return ""
	}
	fromVar := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{"RETRO_MODE": "${MODE_SELECTOR}"}}}
	assert.True(t, harnessRetroSummaryOnly(fromVar, expand, nil), "an expanded selector counts")
	assert.True(t, harnessRetroSummaryOnly(&harness.Harness{}, nil, expand), "an undeclared mode comes from the environment")

	// An explicit empty env.runner value overrides a legacy summary_only.
	override := &harness.Harness{
		Env:       &harness.EnvConfig{Runner: map[string]string{"RETRO_MODE": ""}},
		RunnerEnv: map[string]string{"RETRO_MODE": "summary_only"},
	}
	assert.False(t, harnessRetroSummaryOnly(override, nil, nil))

	// ORIGINATING_URL decides whether a run started from a Jira issue, the
	// way the retro scripts decide it (the /browse/ shape they set
	// JIRA_ORIGINATING from). A declared entry wins and is expanded like
	// env.runner; an undeclared one comes from the process environment the
	// scripts inherit (#9860 review).
	assert.False(t, harnessOriginatesFromJiraIssue(nil, nil, nil))
	assert.False(t, harnessOriginatesFromJiraIssue(&harness.Harness{}, nil, nil))
	assert.False(t, harnessOriginatesFromJiraIssue(&harness.Harness{Env: &harness.EnvConfig{}}, nil, nil))

	jiraURL := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"ORIGINATING_URL": "https://example.atlassian.net/browse/ABC-123",
	}}}
	assert.True(t, harnessOriginatesFromJiraIssue(jiraURL, nil, nil))
	forgeURL := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"ORIGINATING_URL": "https://github.com/fullsend-ai/fullsend/pull/10070",
	}}}
	assert.False(t, harnessOriginatesFromJiraIssue(forgeURL, nil, nil),
		"a forge URL is not a Jira issue")
	// Whitespace is trimmed, matching the script's unquoted usage being
	// word-split; a lowercase project key does not match the issue shape.
	padded := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"ORIGINATING_URL": "  https://example.atlassian.net/browse/ABC-123\n",
	}}}
	assert.True(t, harnessOriginatesFromJiraIssue(padded, nil, nil))
	lowercase := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"ORIGINATING_URL": "https://example.atlassian.net/browse/abc-123",
	}}}
	assert.False(t, harnessOriginatesFromJiraIssue(lowercase, nil, nil),
		"a lowercase project key is not the Jira issue shape the scripts match")

	// A declared value is expanded the way env.runner is, so a URL routed
	// through another variable still identifies the origin.
	urlFromVar := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"ORIGINATING_URL": "${RETRO_ORIGIN}",
	}}}
	urlExpand := func(key string) string {
		if key == "RETRO_ORIGIN" || key == "ORIGINATING_URL" {
			return "https://example.atlassian.net/browse/ABC-123"
		}
		return ""
	}
	assert.True(t, harnessOriginatesFromJiraIssue(urlFromVar, urlExpand, nil),
		"an expanded selector counts")
	assert.True(t, harnessOriginatesFromJiraIssue(&harness.Harness{}, nil, urlExpand),
		"an undeclared URL comes from the environment")
	declaredEmpty := &harness.Harness{Env: &harness.EnvConfig{Runner: map[string]string{
		"ORIGINATING_URL": "",
	}}}
	assert.False(t, harnessOriginatesFromJiraIssue(declaredEmpty, nil, urlExpand),
		"a declared value wins over the environment")
}

// TestJiraCredentialConfigured pins the opt-in credential check: a JIRA_TOKEN
// or a complete OAuth client-credential pair satisfies it, and a bare client
// id, bare secret, FULLSEND_JIRA_TOKEN alone, or nothing does not — the built-in
// scripts pass only JIRA_TOKEN to jira_auth_select and read the client pair
// under its FULLSEND_ names (#9860 review). A credential that exists only in
// the host process environment does not count either, because
// inheritedScriptDenyKeys keeps it out of the pre-script environment.
func TestJiraCredentialConfigured(t *testing.T) {
	for _, key := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}

	assert.False(t, jiraCredentialConfigured(nil), "no credential configured")
	assert.True(t, jiraCredentialConfigured(map[string]string{"JIRA_TOKEN": "token"}),
		"JIRA_TOKEN is the token name the built-in scripts read")
	assert.False(t, jiraCredentialConfigured(map[string]string{"FULLSEND_JIRA_TOKEN": "token"}),
		"a FULLSEND_JIRA_TOKEN entry alone never reaches jira_auth_select")
	assert.True(t, jiraCredentialConfigured(map[string]string{"JIRA_TOKEN": "  token  "}))
	assert.False(t, jiraCredentialConfigured(map[string]string{"JIRA_TOKEN": "  \n"}),
		"a whitespace-only token is not a credential")
	assert.False(t, jiraCredentialConfigured(map[string]string{"FULLSEND_JIRA_CLIENT_ID": "id"}),
		"a bare client id is not a complete OAuth credential")
	assert.False(t, jiraCredentialConfigured(map[string]string{"JIRA_CLIENT_ID": "id"}),
		"the unprefixed client-id alias is not a name any script reads")
	assert.False(t, jiraCredentialConfigured(map[string]string{"FULLSEND_JIRA_CLIENT_SECRET": "secret"}),
		"a bare client secret is not a complete OAuth credential")
	assert.True(t, jiraCredentialConfigured(map[string]string{
		"FULLSEND_JIRA_CLIENT_ID":     "id",
		"FULLSEND_JIRA_CLIENT_SECRET": "secret",
	}))
	assert.False(t, jiraCredentialConfigured(map[string]string{
		"JIRA_CLIENT_ID":     "id",
		"JIRA_CLIENT_SECRET": "secret",
	}), "the unprefixed client aliases are not a script credential")

	// A credential exported only in the host process environment does not
	// count: inheritedScriptDenyKeys strips it from the pre-script, so only an
	// env.runner mapping delivers it (#9860 review).
	t.Setenv("FULLSEND_JIRA_TOKEN", "process-token")
	assert.False(t, jiraCredentialConfigured(nil),
		"a process-environment token never reaches the pre-script")
}

func TestAgentSpanStartAttrs(t *testing.T) {
	attrs := agentSpanStartAttrs(3, "code")
	require.Len(t, attrs, 3)
	assert.Contains(t, attrs, attribute.Int("iteration", 3))
	assert.Contains(t, attrs, attribute.String("gen_ai.operation.name", "invoke_agent"))
	assert.Contains(t, attrs, attribute.String("gen_ai.agent.name", "code"))
}

func TestRootSpanEndAttrs(t *testing.T) {
	agg := aggregateMetrics{
		NumTurns:     12,
		TotalCostUSD: 0.335349,
		ToolCalls:    7,
	}
	a := rootSpanEndAttrs(agg, 3)
	require.Len(t, a, 4)
	assert.Contains(t, a, attribute.Int("fullsend.num_turns", 12))
	assert.Contains(t, a, attribute.Int("fullsend.tool_calls", 7))
	assert.Contains(t, a, attribute.Float64("fullsend.cost_usd", 0.34))
	assert.Contains(t, a, attribute.Int("fullsend.iterations", 3))

	for _, kv := range a {
		assert.False(t, strings.HasPrefix(string(kv.Key), "gen_ai."),
			"root span must not carry gen_ai.* attributes, found %s", kv.Key)
	}
}

// TestRootSpanEndAttrs_CostStatus: the run span says whether the cost it
// carries was reported, so a missing cost does not read as a real $0
// (#10006). Before any iteration is aggregated it says nothing.
func TestRootSpanEndAttrs_CostStatus(t *testing.T) {
	var agg aggregateMetrics
	assert.NotContains(t, attrKeys(rootSpanEndAttrs(agg, 0)), attribute.Key(attrCostStatus))

	reported := agentruntime.RunMetrics{TotalCostUSD: 0.3, CostReported: true}
	aggregateRunMetrics(&agg, &reported, 1)
	aggregateRunMetrics(&agg, &agentruntime.RunMetrics{InputTokens: 50}, 2)
	a := rootSpanEndAttrs(agg, 2)
	assert.Contains(t, a, costStatusPartial.attr())
	assert.Contains(t, a, attribute.Float64("fullsend.cost_usd", 0.3), "the total covers the iteration that reported")
}

// TestAgentSpanEndAttrs_CostStatus: an iteration whose runtime reported no
// cost (codex, or claude stopped before its result) is marked not_reported;
// a reported cost of 0 is a real $0 (#10006).
func TestAgentSpanEndAttrs_CostStatus(t *testing.T) {
	var m agentruntime.RunMetrics
	a := agentSpanEndAttrs(1, 0, "openai", "codex", &m)
	assert.Contains(t, a, costStatusNotReported.attr())
	assert.Contains(t, a, attribute.Float64("fullsend.cost_usd", 0))

	m.CostReported = true
	a = agentSpanEndAttrs(1, 0, "anthropic", "claude", &m)
	assert.Contains(t, a, costStatusReported.attr())
	assert.Contains(t, a, attribute.Float64("fullsend.cost_usd", 0))

	m.TotalCostUSD, m.CostMissing = 0.25, true
	a = agentSpanEndAttrs(1, 0, "anthropic-vertex", "pi", &m)
	assert.Contains(t, a, costStatusPartial.attr(), "some usage reported no cost")
}

// TestAggregateRunMetrics_CostStatus: whether the run's cost was reported is
// kept apart from its value. A run where only some iterations reported, or
// where an iteration reported only part of its cost, is partial, and its
// total still sums what was reported (#10006).
func TestAggregateRunMetrics_CostStatus(t *testing.T) {
	type iteration struct {
		cost              float64
		tokens            int
		reported, missing bool
	}
	for _, tc := range []struct {
		name       string
		iterations []iteration
		status     CostStatus
		cost       float64
	}{
		{"codex reports no cost", []iteration{{0, 100, false, false}}, costStatusNotReported, 0},
		{"claude reports a cost of 0", []iteration{{0, 100, true, false}}, costStatusReported, 0},
		{"every iteration reports", []iteration{{0.25, 100, true, false}, {0.5, 100, true, false}}, costStatusReported, 0.75},
		{"one iteration ended before its result", []iteration{{0.42, 100, true, false}, {0, 100, false, false}}, costStatusPartial, 0.42},
		{"the first iteration ended before its result", []iteration{{0, 100, false, false}, {0.42, 100, true, false}}, costStatusPartial, 0.42},
		{"no iteration reports", []iteration{{0, 100, false, false}, {0, 100, false, false}}, costStatusNotReported, 0},
		{"every iteration reports only part", []iteration{{0.25, 100, true, true}, {0.5, 100, true, true}}, costStatusPartial, 0.75},
		{"one iteration reports only part", []iteration{{0.25, 100, true, false}, {0.5, 100, true, true}}, costStatusPartial, 0.75},
		// An iteration that used nothing, such as one that failed before the
		// agent started, has no cost to miss.
		{"an iteration that used nothing", []iteration{{0.42, 100, true, false}, {0, 0, false, false}}, costStatusReported, 0.42},
		{"the first iteration used nothing", []iteration{{0, 0, false, false}, {0.42, 100, true, false}}, costStatusReported, 0.42},
		{"a reported $0 for no tokens next to one not reported", []iteration{{0, 0, true, false}, {0, 100, false, false}}, costStatusNotReported, 0},
		{"every iteration used nothing", []iteration{{0, 0, false, false}, {0, 0, false, false}}, costStatusNotReported, 0},
		{"every iteration used nothing, one reporting $0", []iteration{{0, 0, false, false}, {0, 0, true, false}}, costStatusReported, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var agg aggregateMetrics
			for i, it := range tc.iterations {
				m := agentruntime.RunMetrics{TotalCostUSD: it.cost, InputTokens: it.tokens, CostReported: it.reported, CostMissing: it.missing}
				aggregateRunMetrics(&agg, &m, i+1)
			}
			assert.Equal(t, tc.status, agg.CostStatus)
			assert.InDelta(t, tc.cost, agg.TotalCostUSD, 1e-9)

			data, err := json.Marshal(agg)
			require.NoError(t, err)
			assert.Contains(t, string(data), `"cost_status":"`+tc.status+`"`)
		})
	}

	empty, err := json.Marshal(aggregateMetrics{})
	require.NoError(t, err)
	assert.NotContains(t, string(empty), "cost_status", "absent until an iteration is aggregated")
}

func TestAgentSpanEndAttrs(t *testing.T) {
	var m agentruntime.RunMetrics
	m.Model = "claude-opus-4-6"
	m.InputTokens = 11
	m.OutputTokens = 1505
	m.CacheCreationInputTokens = 38832
	m.CacheReadInputTokens = 109938
	m.TotalCostUSD = 0.335349
	m.ToolCalls.Store(11)

	a := agentSpanEndAttrs(2, 0, "anthropic", "claude", &m)
	assert.Contains(t, a, attribute.Int("iteration", 2))
	assert.Contains(t, a, attribute.Int("exit_code", 0))
	assert.Contains(t, a, attribute.String("gen_ai.system", "anthropic"))
	assert.Contains(t, a, attribute.String("gen_ai.provider.name", "anthropic"))
	assert.Contains(t, a, attribute.String("gen_ai.request.model", "claude-opus-4-6"))
	assert.Contains(t, a, attribute.String("fullsend.runtime", "claude"))
	// input_tokens includes cached tokens: 11 + 109938 + 38832.
	assert.Contains(t, a, attribute.Int("gen_ai.usage.input_tokens", 148781))
	assert.Contains(t, a, attribute.Bool("fullsend.usage.input_includes_cache", true))
	assert.Contains(t, a, attribute.Int("gen_ai.usage.output_tokens", 1505))
	assert.Contains(t, a, attribute.Int("gen_ai.usage.cache_creation.input_tokens", 38832))
	assert.Contains(t, a, attribute.Int("gen_ai.usage.cache_read.input_tokens", 109938))
	assert.Contains(t, a, attribute.Float64("fullsend.cost_usd", 0.34))
	assert.Contains(t, a, attribute.Int("fullsend.tool_calls", 11))

	// Both reasoning keys should be absent when zero.
	for _, kv := range a {
		assert.NotEqual(t, "gen_ai.usage.reasoning.output_tokens", string(kv.Key),
			"reasoning.output_tokens attribute should be omitted when zero")
		assert.NotEqual(t, "gen_ai.usage.reasoning_tokens", string(kv.Key),
			"reasoning_tokens attribute should be omitted when zero")
	}
}

// TestAgentSpanEndAttrs_InputTokensIncludeCache pins gen_ai.usage.input_tokens
// to the GenAI semconv meaning (cached tokens included). Backends that price
// from the convention subtract the cache counters back out; emitting uncached
// input there made MLflow report negative costs (#9532).
func TestAgentSpanEndAttrs_InputTokensIncludeCache(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		input, cacheRead, cacheWrite int
		wantInput                    int
	}{
		// Token counts from the first trace reported in #9532.
		{name: "reported trace", input: 229, cacheRead: 4899982, cacheWrite: 909507, wantInput: 5809718},
		{name: "no cache tokens", input: 500, wantInput: 500},
		{name: "cache read only", input: 10, cacheRead: 2000, wantInput: 2010},
		{name: "cache creation only", input: 10, cacheWrite: 3000, wantInput: 3010},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := agentruntime.RunMetrics{
				Model:                    "claude-opus-4-6",
				InputTokens:              tc.input,
				OutputTokens:             118001,
				CacheReadInputTokens:     tc.cacheRead,
				CacheCreationInputTokens: tc.cacheWrite,
			}
			a := agentSpanEndAttrs(1, 0, "anthropic", "claude", &m)
			assert.Contains(t, a, attribute.Int("gen_ai.usage.input_tokens", tc.wantInput))
			assert.Contains(t, a, attribute.Int("gen_ai.usage.output_tokens", 118001))
			assert.Contains(t, a, attribute.Int("gen_ai.usage.cache_read.input_tokens", tc.cacheRead))
			assert.Contains(t, a, attribute.Int("gen_ai.usage.cache_creation.input_tokens", tc.cacheWrite))
			// The marker is unconditional: a span with no cache tokens is
			// still a span written with the inclusive rule.
			assert.Contains(t, a, attribute.Bool("fullsend.usage.input_includes_cache", true))
			// Building the attributes must not change the input count they
			// read.
			assert.Equal(t, tc.input, m.InputTokens)
		})
	}
}

// TestAgentSpan_InputMarkerReachesFileSink reads an agent span back from
// run-telemetry.jsonl. The tracing guide's jq example decides whether to
// subtract the cache counters by testing for the marker attribute, so the
// marker has to be present in the file, next to the inclusive input count.
func TestAgentSpan_InputMarkerReachesFileSink(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	dir := t.TempDir()
	tracer, cleanup := telemetry.Setup(dir, "test")
	_, span := tracer.Start(context.Background(), "agent")
	m := &agentruntime.RunMetrics{
		Model:                    "example-model",
		InputTokens:              1000,
		CacheCreationInputTokens: 150000,
		CacheReadInputTokens:     600000,
	}
	finalizeAgentSpan(span, nil, 1, 0, "anthropic", "claude", m, "", nil)
	cleanup(context.Background())

	raw, err := os.ReadFile(filepath.Join(dir, telemetry.TelemetryFile))
	require.NoError(t, err)

	type otlpLine struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					Name       string `json:"name"`
					Attributes []struct {
						Key   string         `json:"key"`
						Value map[string]any `json:"value"`
					} `json:"attributes"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	values := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var decoded otlpLine
		require.NoError(t, json.Unmarshal([]byte(line), &decoded), "each line is one OTLP TracesData message")
		for _, rs := range decoded.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					if s.Name != "agent" {
						continue
					}
					for _, a := range s.Attributes {
						values[a.Key] = a.Value
					}
				}
			}
		}
	}
	assert.Equal(t, map[string]any{"boolValue": true}, values["fullsend.usage.input_includes_cache"])
	assert.Equal(t, map[string]any{"intValue": "751000"}, values["gen_ai.usage.input_tokens"])
	assert.Equal(t, map[string]any{"intValue": "150000"}, values["gen_ai.usage.cache_creation.input_tokens"])
	assert.Equal(t, map[string]any{"intValue": "600000"}, values["gen_ai.usage.cache_read.input_tokens"])
}

func TestAgentSpanEndAttrs_WithReasoningTokens(t *testing.T) {
	var m agentruntime.RunMetrics
	m.Model = "claude-opus-4-6"
	m.InputTokens = 100
	m.OutputTokens = 50
	m.ReasoningTokens = 42

	a := agentSpanEndAttrs(1, 0, "anthropic", "claude", &m)
	assert.Contains(t, a, attribute.String("gen_ai.provider.name", "anthropic"))
	assert.Contains(t, a, attribute.Int("gen_ai.usage.reasoning.output_tokens", 42),
		"semconv reasoning.output_tokens attribute should be present when non-zero")
	assert.Contains(t, a, attribute.Int("gen_ai.usage.reasoning_tokens", 42),
		"deprecated reasoning_tokens attribute should be emitted alongside until it is removed")
}

// TestAgentSpanEndAttrs_OutputIncludesReasoning pins what the span does with
// each runtime's counters so that gen_ai.usage.reasoning.output_tokens is a
// subset of gen_ai.usage.output_tokens (#9386). Codex and OpenCode metrics
// keep reasoning out of output, so the span adds it back. Claude Code and pi
// metrics already count reasoning inside output, so the span passes their
// output through unchanged; nothing here checks those two parsers.
func TestAgentSpanEndAttrs_OutputIncludesReasoning(t *testing.T) {
	intAttrs := func(kvs []attribute.KeyValue) map[attribute.Key]int64 {
		out := map[attribute.Key]int64{}
		for _, kv := range kvs {
			if kv.Value.Type() == attribute.INT64 {
				out[kv.Key] = kv.Value.AsInt64()
			}
		}
		return out
	}

	for _, tc := range []struct {
		runtime    string
		output     int
		reasoning  int
		wantOutput int64
	}{
		{runtime: "claude", output: 500, reasoning: 200, wantOutput: 500},
		{runtime: "pi", output: 500, reasoning: 200, wantOutput: 500},
		{runtime: "codex", output: 500, reasoning: 200, wantOutput: 700},
		{runtime: "opencode", output: 500, reasoning: 200, wantOutput: 700},
		// Reasoning larger than the visible output: a backend that subtracts
		// the reasoning key from output must not be left with a negative.
		{runtime: "codex", output: 100, reasoning: 5000, wantOutput: 5100},
	} {
		t.Run(fmt.Sprintf("%s/%d+%d", tc.runtime, tc.output, tc.reasoning), func(t *testing.T) {
			m := agentruntime.RunMetrics{OutputTokens: tc.output, ReasoningTokens: tc.reasoning}
			got := intAttrs(agentSpanEndAttrs(1, 0, "provider", tc.runtime, &m))

			assert.Equal(t, tc.wantOutput, got["gen_ai.usage.output_tokens"])
			assert.Equal(t, int64(tc.reasoning), got["gen_ai.usage.reasoning.output_tokens"])
			assert.Equal(t, int64(tc.reasoning), got["gen_ai.usage.reasoning_tokens"])
			if agentruntime.OutputExcludesReasoning(tc.runtime) {
				assert.LessOrEqual(t, got["gen_ai.usage.reasoning.output_tokens"], got["gen_ai.usage.output_tokens"],
					"once the span adds reasoning back, the reasoning key is a subset of output")
			}
			assert.Equal(t, tc.output, m.OutputTokens, "the metrics passed in must not be modified")
		})
	}

	t.Run("codex without reasoning", func(t *testing.T) {
		m := agentruntime.RunMetrics{OutputTokens: 500}
		got := intAttrs(agentSpanEndAttrs(1, 0, "provider", "codex", &m))
		assert.Equal(t, int64(500), got["gen_ai.usage.output_tokens"])
		assert.NotContains(t, got, attribute.Key("gen_ai.usage.reasoning.output_tokens"))
		assert.NotContains(t, got, attribute.Key("gen_ai.usage.reasoning_tokens"))
	})
}

func TestAgentSpanEndAttrs_IdentityTuple(t *testing.T) {
	// The identity tuple is (fullsend.runtime, provider, gen_ai.request.model).
	// Claude and Pi on the same Anthropic model share the request model and
	// differ in runtime; Pi's provider is the Vertex serving endpoint, not
	// the runtime name. Other Pi endpoints must report that endpoint (#7245).
	for _, tc := range []struct {
		runtime  string
		provider string
		model    string
	}{
		{runtime: "claude", provider: "anthropic", model: "claude-sonnet-5"},
		{runtime: "pi", provider: "anthropic-vertex", model: "claude-sonnet-5"},
		{runtime: "pi", provider: "xai-vertex", model: "xai/grok-4.6"},
		{runtime: "pi", provider: "google-vertex", model: "gemini-3.8-flash"},
		{runtime: "pi", provider: "openai", model: "gpt-5.6-luna"},
	} {
		t.Run(tc.runtime+"/"+tc.provider+"/"+tc.model, func(t *testing.T) {
			m := agentruntime.RunMetrics{Model: tc.model}
			a := agentSpanEndAttrs(1, 0, tc.provider, tc.runtime, &m)
			assert.Contains(t, a, attribute.String("fullsend.runtime", tc.runtime))
			assert.Contains(t, a, attribute.String("gen_ai.system", tc.provider))
			assert.Contains(t, a, attribute.String("gen_ai.provider.name", tc.provider))
			assert.Contains(t, a, attribute.String("gen_ai.request.model", tc.model))
			assert.NotContains(t, a, attribute.String("gen_ai.system", "pi"))
		})
	}
}

// TestAgentSpanEndAttrs_GenAISystemForWiring exercises the producer-to-
// consumer path run.go actually uses: GenAISystemFor resolves the provider,
// and that value (not rt.System()) is what agentSpanEndAttrs stamps onto
// gen_ai.system / gen_ai.provider.name. TestAgentSpanEndAttrs_IdentityTuple
// only checks agentSpanEndAttrs in isolation with hand-picked provider
// strings, so it would not catch a regression where run.go goes back to
// passing rt.System() ("pi") instead of calling GenAISystemFor (#7245).
func TestAgentSpanEndAttrs_GenAISystemForWiring(t *testing.T) {
	t.Setenv("FULLSEND_PI_PROVIDER", "")

	rt := agentruntime.PiRuntime{}
	genAISystem := agentruntime.GenAISystemFor(rt, "claude-sonnet-5", "", nil)
	require.Equal(t, "anthropic-vertex", genAISystem,
		"GenAISystemFor must resolve the serving endpoint via ProviderFor, not fall back to System()")

	m := agentruntime.RunMetrics{Model: "claude-sonnet-5"}
	a := agentSpanEndAttrs(1, 0, genAISystem, rt.Name(), &m)
	assert.Contains(t, a, attribute.String("gen_ai.system", "anthropic-vertex"))
	assert.Contains(t, a, attribute.String("gen_ai.provider.name", "anthropic-vertex"))
	assert.NotContains(t, a, attribute.String("gen_ai.system", "pi"),
		"a regression to rt.System() would stamp the runtime name instead of the resolved provider")
}

func TestAggregateRunMetrics(t *testing.T) {
	var agg aggregateMetrics

	var m1 agentruntime.RunMetrics
	m1.NumTurns, m1.TotalCostUSD = 5, 0.10
	m1.InputTokens, m1.OutputTokens = 10, 100
	m1.ReasoningTokens = 25
	m1.CacheCreationInputTokens, m1.CacheReadInputTokens = 1000, 5000
	m1.ToolCalls.Store(3)
	m1.Model = "claude-opus-4-6"
	m1.PerModelUsage = map[string]agentruntime.ModelUsage{
		"anthropic-vertex/claude-opus-4-6":   {Requests: 1, InputTokens: 10, CostUSD: 0.06},
		"anthropic-vertex/claude-sonnet-4-6": {Requests: 2, InputTokens: 4, CostUSD: 0.04},
	}
	aggregateRunMetrics(&agg, &m1, 1)

	var m2 agentruntime.RunMetrics
	m2.NumTurns, m2.TotalCostUSD = 2, 0.05
	m2.InputTokens, m2.OutputTokens = 4, 40
	m2.ReasoningTokens = 15
	m2.CacheCreationInputTokens, m2.CacheReadInputTokens = 200, 900
	m2.ToolCalls.Store(2)
	m2.PerModelUsage = map[string]agentruntime.ModelUsage{
		"anthropic-vertex/claude-opus-4-6": {Requests: 1, InputTokens: 4, CostUSD: 0.05},
	}
	aggregateRunMetrics(&agg, &m2, 2)

	assert.Equal(t, 7, agg.NumTurns)
	assert.InDelta(t, 0.15, agg.TotalCostUSD, 1e-9)
	assert.Equal(t, 14, agg.TokenUsage.Input)
	assert.Equal(t, 140, agg.TokenUsage.Output)
	assert.Equal(t, 40, agg.TokenUsage.Reasoning)
	assert.Equal(t, 1200, agg.TokenUsage.CacheCreation)
	assert.Equal(t, 5900, agg.TokenUsage.CacheRead)
	assert.Equal(t, 5, agg.ToolCalls)
	assert.Equal(t, 2, agg.Iterations)
	assert.Equal(t, "claude-opus-4-6", agg.Model, "last non-empty model is retained")
	assert.Equal(t, map[string]agentruntime.ModelUsage{
		"anthropic-vertex/claude-opus-4-6":   {Requests: 2, InputTokens: 14, CostUSD: 0.11},
		"anthropic-vertex/claude-sonnet-4-6": {Requests: 2, InputTokens: 4, CostUSD: 0.04},
	}, agg.PerModelUsage, "sub-agent usage accumulates across retry iterations like the totals")

	var noSubagents aggregateMetrics
	var m3 agentruntime.RunMetrics
	m3.TotalCostUSD = 0.01
	aggregateRunMetrics(&noSubagents, &m3, 1)
	assert.Nil(t, noSubagents.PerModelUsage, "runtimes without sub-agents add no breakdown key to metrics.json")
}

// TestAggregateRunMetrics_MixedIterations is the invariant that makes
// per_model_usage readable: it must sum to the run totals. A retry run
// where only one iteration dispatched sub-agents is the case that breaks
// if an iteration reports totals without also reporting its own entry, so
// the pi runtime folds the parent entry on every iteration.
// A fallback through the alias's chain (#8426) reaches metrics.json, and an
// iteration that did not fall back does not erase an earlier one's record.
func TestAggregateRunMetrics_FallbackFrom(t *testing.T) {
	var agg aggregateMetrics
	m1 := agentruntime.RunMetrics{Model: "claude-opus-4-6", FallbackFrom: []string{"claude-opus-5-5"}, FallbackReasons: []string{"not_served"}}
	aggregateRunMetrics(&agg, &m1, 1)
	m1.FallbackFrom[0] = "mutated"
	m1.FallbackReasons[0] = "mutated"
	assert.Equal(t, []string{"claude-opus-5-5"}, agg.FallbackFrom, "the aggregate keeps its own copy")
	assert.Equal(t, []string{"not_served"}, agg.FallbackReasons, "the aggregate keeps its own copy")

	m2 := agentruntime.RunMetrics{Model: "claude-opus-4-6"}
	aggregateRunMetrics(&agg, &m2, 2)
	assert.Equal(t, []string{"claude-opus-5-5"}, agg.FallbackFrom)
	assert.Equal(t, []string{"not_served"}, agg.FallbackReasons)

	data, err := json.Marshal(agg)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"fallback_from":["claude-opus-5-5"]`)
	assert.Contains(t, string(data), `"fallback_reasons":["not_served"]`)

	empty, err := json.Marshal(aggregateMetrics{})
	require.NoError(t, err)
	assert.NotContains(t, string(empty), "fallback_from", "absent when no iteration fell back")
	assert.NotContains(t, string(empty), "fallback_reasons", "absent when no iteration fell back")
}

func TestAggregateRunMetrics_MixedIterations(t *testing.T) {
	var agg aggregateMetrics

	// Iteration 1 dispatched two children.
	var m1 agentruntime.RunMetrics
	m1.TotalCostUSD = 0.30
	m1.InputTokens, m1.OutputTokens = 300, 30
	m1.PerModelUsage = map[string]agentruntime.ModelUsage{
		"anthropic-vertex/claude-opus-4-6":   {Requests: 1, InputTokens: 100, OutputTokens: 10, CostUSD: 0.10},
		"anthropic-vertex/claude-sonnet-4-6": {Requests: 2, InputTokens: 200, OutputTokens: 20, CostUSD: 0.20},
	}
	aggregateRunMetrics(&agg, &m1, 1)

	// Iteration 2 is a retry that dispatched nothing — but its own tokens
	// are still in the totals, so they must be in the breakdown too.
	var m2 agentruntime.RunMetrics
	m2.TotalCostUSD = 0.07
	m2.InputTokens, m2.OutputTokens = 70, 7
	m2.PerModelUsage = map[string]agentruntime.ModelUsage{
		"anthropic-vertex/claude-opus-4-6": {Requests: 1, InputTokens: 70, OutputTokens: 7, CostUSD: 0.07},
	}
	aggregateRunMetrics(&agg, &m2, 2)

	var sum agentruntime.ModelUsage
	for _, u := range agg.PerModelUsage {
		sum.Add(u)
	}
	assert.InDelta(t, agg.TotalCostUSD, sum.CostUSD, 1e-9, "the breakdown sums to the run cost")
	assert.Equal(t, agg.TokenUsage.Input, sum.InputTokens, "and to the run's input tokens")
	assert.Equal(t, agg.TokenUsage.Output, sum.OutputTokens)
	assert.Equal(t, 2, agg.PerModelUsage["anthropic-vertex/claude-opus-4-6"].Requests,
		"the parent contributes one entry per iteration, dispatching or not")
}

func testTracer() trace.Tracer {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	return tp.Tracer("test")
}

func TestResolveTraceIdentity_AdoptsSampledParent(t *testing.T) {
	const inbound = "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-01"

	tid := resolveTraceIdentity(context.Background(), testTracer(), inbound, "", nil)
	defer tid.RootSpan.End()

	sc := tid.RootSpan.SpanContext()
	require.True(t, sc.IsValid(), "root span must be valid")
	assert.Equal(t, "4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d", sc.TraceID().String(), "must adopt inbound trace ID")
	assert.NotEqual(t, "a1b2c3d4e5f60718", sc.SpanID().String(), "must have a fresh span ID")
	assert.Equal(t, trace.SpanKindConsumer, tid.SpanKind, "remote parent → Consumer kind")
	assert.True(t, strings.HasSuffix(tid.Traceparent, "-01"), "sampled flag preserved")
	assert.True(t, strings.HasPrefix(tid.Traceparent, "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-"), "trace ID in propagated traceparent")
	assert.True(t, tid.PropagatedFlags.IsSampled(), "sampled inbound keeps sampled flags")
}

func TestResolveTraceIdentity_PreservesUnsampledFlag(t *testing.T) {
	const inbound = "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-00"

	tid := resolveTraceIdentity(context.Background(), testTracer(), inbound, "", nil)
	defer tid.RootSpan.End()

	sc := tid.RootSpan.SpanContext()
	assert.Equal(t, "4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d", sc.TraceID().String(), "must adopt inbound trace ID")
	assert.True(t, sc.IsSampled(), "local span still sampled for file exporter")
	assert.True(t, strings.HasSuffix(tid.Traceparent, "-00"), "propagated traceparent must preserve unsampled flag")
	assert.Equal(t, trace.SpanKindConsumer, tid.SpanKind)
	assert.False(t, tid.PropagatedFlags.IsSampled(), "unsampled inbound must not re-advertise sampled")
}

func TestResolveTraceIdentity_NoInbound(t *testing.T) {
	tid := resolveTraceIdentity(context.Background(), testTracer(), "", "", nil)
	defer tid.RootSpan.End()

	sc := tid.RootSpan.SpanContext()
	require.True(t, sc.IsValid(), "root span must be valid")
	assert.True(t, strings.HasSuffix(tid.Traceparent, "-01"), "fresh trace is sampled")
	assert.Equal(t, trace.SpanKindInternal, tid.SpanKind, "no remote parent → Internal kind")
	assert.True(t, tid.PropagatedFlags.IsSampled(), "fresh local trace is sampled")
}

func TestIterationTraceparent_PreservesUnsampledFlag(t *testing.T) {
	const inbound = "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-00"
	tracer := testTracer()
	tid := resolveTraceIdentity(context.Background(), tracer, inbound, "", nil)
	defer tid.RootSpan.End()

	_, agentSpan := tracer.Start(tid.Ctx, "agent")
	defer agentSpan.End()

	got := iterationTraceparent(agentSpan, tid.PropagatedFlags)
	require.NotEmpty(t, got)
	assert.True(t, strings.HasSuffix(got, "-00"), "runtime TRACEPARENT must keep the inbound unsampled flag, not AlwaysSample")
	parts := strings.Split(got, "-")
	require.Len(t, parts, 4)
	assert.Equal(t, "4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d", parts[1], "same trace ID")
	agentID := agentSpan.SpanContext().SpanID().String()
	rootID := tid.RootSpan.SpanContext().SpanID().String()
	assert.Equal(t, agentID, parts[2], "span ID must be the agent span, not the run root")
	assert.NotEqual(t, agentID, rootID)
}

func TestIterationTraceparent_SampledParent(t *testing.T) {
	const inbound = "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-01"
	tracer := testTracer()
	tid := resolveTraceIdentity(context.Background(), tracer, inbound, "", nil)
	defer tid.RootSpan.End()

	_, agentSpan := tracer.Start(tid.Ctx, "agent")
	defer agentSpan.End()

	got := iterationTraceparent(agentSpan, tid.PropagatedFlags)
	require.NotEmpty(t, got)
	assert.True(t, strings.HasSuffix(got, "-01"))
	assert.Contains(t, got, agentSpan.SpanContext().SpanID().String())
}

func TestEndAgentSpanOnSetupError(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	_, span := tp.Tracer("test").Start(context.Background(), "agent")
	endAgentSpanOnSetupError(span, errors.New("clearing stale iteration deadline"))

	ended := sr.Ended()
	require.Len(t, ended, 1)
	assert.Equal(t, codes.Error, ended[0].Status().Code)
	assert.Contains(t, ended[0].Status().Description, "clearing stale iteration deadline")
}

func TestSanitizeTraceparent(t *testing.T) {
	const valid = "00-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-01"
	assert.Equal(t, valid, sanitizeTraceparent(valid))
	assert.Equal(t, "", sanitizeTraceparent(""))
	assert.Equal(t, "", sanitizeTraceparent("abc"))
	assert.Equal(t, "", sanitizeTraceparent("00-ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ-aaaaaaaaaaaaaaaa-01"))
	assert.Equal(t, "", sanitizeTraceparent("'; rm -rf /; echo '"))
}

func TestResolveTraceIdentity_MalformedInput(t *testing.T) {
	cases := []string{
		"not-a-traceparent",
		"00-zzzz-zzzz-01",
		"ff-4f3a9c1b2d8e4a7c9f0b1e2d3c4a5b6d-a1b2c3d4e5f60718-01",
	}
	for _, tp := range cases {
		t.Run(tp, func(t *testing.T) {
			tid := resolveTraceIdentity(context.Background(), testTracer(), tp, "", nil)
			defer tid.RootSpan.End()

			sc := tid.RootSpan.SpanContext()
			require.True(t, sc.IsValid(), "must produce a valid span even with malformed input")
			assert.Equal(t, trace.SpanKindInternal, tid.SpanKind, "malformed input → no remote parent → Internal")
			assert.NotEmpty(t, tid.Traceparent, "must produce a traceparent")
		})
	}
}

// TestAgentSpanStatus pins the iteration-outcome → span-status mapping
// (#5361): a runtime error, a transcript-reported error (#2786), or a
// non-zero exit is Error — a failed iteration is never exported as Ok.
func TestAgentSpanStatus(t *testing.T) {
	cases := []struct {
		name          string
		runErr        error
		exitCode      int
		transcriptErr string
		wantCode      codes.Code
		wantMsgSubstr string
	}{
		{"green run", nil, 0, "", codes.Ok, ""},
		{"runtime error", fmt.Errorf("sandbox exploded"), -1, "", codes.Error, "sandbox exploded"},
		{"transcript error with exit 0", nil, 0, "API Error: invalid_grant", codes.Error, "transcript error: API Error: invalid_grant"},
		{"non-zero exit", nil, 1, "", codes.Error, "agent exited with code 1"},
		{"infra exit -1", nil, -1, "", codes.Error, "agent exited with code -1"},
		{"runtime error wins over transcript", fmt.Errorf("boom"), 0, "also failed", codes.Error, "boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, msg := agentSpanStatus(tc.runErr, tc.exitCode, tc.transcriptErr)
			assert.Equal(t, tc.wantCode, code)
			if tc.wantMsgSubstr == "" {
				assert.Empty(t, msg)
			} else {
				assert.Contains(t, msg, tc.wantMsgSubstr)
			}
		})
	}
}

// TestRootSpanStatus pins the run-outcome → root-span-status mapping (#5361).
// exitCode is the telemetryExitCode result, so the "no validation loop,
// agent failed, runErr nil" case must still report Error.
func TestRootSpanStatus(t *testing.T) {
	cases := []struct {
		name             string
		runErr           error
		exitCode         int
		validationPassed bool
		wantCode         codes.Code
		wantMsgSubstr    string
	}{
		{"green run", nil, 0, false, codes.Ok, ""},
		{"run error", fmt.Errorf("validation failed after 2 iteration(s)"), 1, false, codes.Error, "validation failed"},
		{"failed agent without validation loop", nil, 1, false, codes.Error, "run finished with exit code 1"},
		{"infra exit preserved", nil, -1, false, codes.Error, "run finished with exit code -1"},
		{"validation passed, last agent exit non-zero", nil, 1, true, codes.Ok, ""},
		{"validation passed, transcript override earlier", nil, 1, true, codes.Ok, ""},
		{"run error wins over validation pass", fmt.Errorf("post-script failed"), 0, true, codes.Error, "post-script failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, msg := rootSpanStatus(tc.runErr, tc.exitCode, tc.validationPassed)
			assert.Equal(t, tc.wantCode, code)
			if tc.wantMsgSubstr == "" {
				assert.Empty(t, msg)
			} else {
				assert.Contains(t, msg, tc.wantMsgSubstr)
			}
		})
	}
}

func TestTruncateStatusMsg(t *testing.T) {
	assert.Equal(t, "short", truncateStatusMsg("short"))

	long := strings.Repeat("x", maxSpanStatusMsgLen+50)
	got := truncateStatusMsg(long)
	assert.LessOrEqual(t, len(got), maxSpanStatusMsgLen, "cap includes the ellipsis")
	assert.True(t, strings.HasSuffix(got, "…"))
	assert.True(t, utf8.ValidString(got))

	// A multi-byte rune straddling the cut point (cap minus ellipsis) must
	// not be split: invalid UTF-8 in a status description fails proto
	// marshaling of the whole OTLP batch.
	straddle := strings.Repeat("x", maxSpanStatusMsgLen-len(statusEllipsis)-1) + "é" + strings.Repeat("y", 50)
	got = truncateStatusMsg(straddle)
	assert.True(t, utf8.ValidString(got), "truncation must land on a rune boundary")
	assert.True(t, strings.HasSuffix(got, "…"))
	assert.LessOrEqual(t, len(got), maxSpanStatusMsgLen)

	// Invalid UTF-8 must be repaired at any length — a short malformed
	// message never reaches the exporter untouched.
	short := "bad\xff\xfebytes"
	require.False(t, utf8.ValidString(short))
	got = truncateStatusMsg(short)
	assert.True(t, utf8.ValidString(got), "short strings are validated too")
	assert.Equal(t, "badbytes", got)
}

// TestAgentSpanStatus_TranscriptBoundary pins the transcript-status budget:
// the prefixed total never exceeds maxSpanStatusMsgLen, and a message that
// fits within the prefix headroom passes through untouched.
func TestAgentSpanStatus_TranscriptBoundary(t *testing.T) {
	const prefix = "transcript error: "

	// Exactly at the headroom: no truncation at all.
	fits := strings.Repeat("a", maxSpanStatusMsgLen-len(prefix))
	_, msg := agentSpanStatus(nil, 0, fits)
	assert.Equal(t, prefix+fits, msg, "message within headroom is untouched")
	assert.Equal(t, maxSpanStatusMsgLen, len(msg))

	// Worst case from the transcript parser: truncateError emits up to
	// maxTranscriptErrorLength bytes plus its own "… (truncated)" suffix.
	// The prefixed status must still respect the cap, keep valid UTF-8,
	// and end with the status ellipsis.
	parserMax := strings.Repeat("b", 2000) + "… (truncated)"
	_, msg = agentSpanStatus(nil, 0, parserMax)
	assert.LessOrEqual(t, len(msg), maxSpanStatusMsgLen, "prefixed total stays within the cap")
	assert.True(t, utf8.ValidString(msg))
	assert.True(t, strings.HasPrefix(msg, prefix))
	assert.True(t, strings.HasSuffix(msg, statusEllipsis))
}

// TestFinalizeAgentSpan pins the finalized agent span as exported (#5361):
// status, the fullsend.transcript_error marker, the raw exit_code, and the
// exception event on the runtime-error path.
func TestFinalizeAgentSpan(t *testing.T) {
	pinSpanLimitEnv(t)
	newRecorded := func(runErr error, exitCode int, transcriptErr string) tracetest.SpanStub {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		_, span := tp.Tracer("test").Start(context.Background(), "agent")
		m := &agentruntime.RunMetrics{Model: "claude-opus-4-6"}
		finalizeAgentSpan(span, runErr, 1, exitCode, "gcp.vertex_ai", "claude", m, transcriptErr, nil)
		ended := rec.Ended()
		require.Len(t, ended, 1, "span must be ended exactly once")
		return tracetest.SpanStubFromReadOnlySpan(ended[0])
	}

	attrsOf := func(s tracetest.SpanStub) map[attribute.Key]attribute.Value {
		out := map[attribute.Key]attribute.Value{}
		for _, kv := range s.Attributes {
			out[kv.Key] = kv.Value
		}
		return out
	}

	t.Run("transcript error with exit 0", func(t *testing.T) {
		s := newRecorded(nil, 0, "API Error: invalid_grant")
		assert.Equal(t, codes.Error, s.Status.Code)
		assert.Contains(t, s.Status.Description, "transcript error: API Error: invalid_grant")
		attrs := attrsOf(s)
		assert.Equal(t, int64(0), attrs["exit_code"].AsInt64(), "exit_code stays the raw process exit")
		assert.True(t, attrs["fullsend.transcript_error"].AsBool())
	})

	t.Run("in-bound transcript error is untouched on the event", func(t *testing.T) {
		long := "API Error: " + strings.Repeat("payload ", 300)
		s := newRecorded(nil, 0, long)
		require.Greater(t, len(long), maxSpanStatusMsgLen, "fixture must exceed the status cap")
		require.LessOrEqual(t, len(long), maxSpanEventMsgLen, "fixture must fit the event bound, like any parser-truncated transcript message")
		assert.Less(t, len(s.Status.Description), len(long), "status description is capped")
		var found string
		for _, e := range s.Events {
			for _, kv := range e.Attributes {
				if kv.Key == "exception.message" {
					found = kv.Value.AsString()
				}
			}
		}
		assert.Equal(t, long, found, "a message within the event bound is untouched")
	})

	t.Run("runtime error records exception event", func(t *testing.T) {
		s := newRecorded(fmt.Errorf("sandbox exploded"), -1, "")
		assert.Equal(t, codes.Error, s.Status.Code)
		var eventNames []string
		for _, e := range s.Events {
			eventNames = append(eventNames, e.Name)
		}
		assert.Contains(t, eventNames, "exception")
	})

	t.Run("invalid UTF-8 in runtime error is repaired on the event", func(t *testing.T) {
		s := newRecorded(fmt.Errorf("cmd failed: %s", "\xff\xferaw"), -1, "")
		for _, e := range s.Events {
			for _, kv := range e.Attributes {
				if kv.Key == "exception.message" {
					assert.True(t, utf8.ValidString(kv.Value.AsString()),
						"exception message must be valid UTF-8 — it rides the same proto marshal as status")
					assert.Contains(t, kv.Value.AsString(), "raw")
				}
			}
		}
	})

	t.Run("green iteration", func(t *testing.T) {
		s := newRecorded(nil, 0, "")
		assert.Equal(t, codes.Ok, s.Status.Code)
		_, hasMarker := attrsOf(s)["fullsend.transcript_error"]
		assert.False(t, hasMarker, "no transcript marker on clean iterations")
	})

	t.Run("reasoning keys and inclusive output land on the span", func(t *testing.T) {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		_, span := tp.Tracer("test").Start(context.Background(), "agent")
		m := &agentruntime.RunMetrics{Model: "example-model", OutputTokens: 500, ReasoningTokens: 200}
		finalizeAgentSpan(span, nil, 1, 0, "openai", "codex", m, "", nil)
		ended := rec.Ended()
		require.Len(t, ended, 1)
		attrs := attrsOf(tracetest.SpanStubFromReadOnlySpan(ended[0]))
		assert.Equal(t, int64(700), attrs["gen_ai.usage.output_tokens"].AsInt64(),
			"codex output on the span includes reasoning")
		assert.Equal(t, int64(200), attrs["gen_ai.usage.reasoning.output_tokens"].AsInt64())
		assert.Equal(t, int64(200), attrs["gen_ai.usage.reasoning_tokens"].AsInt64())
	})

	t.Run("invalid UTF-8 in the model attribute is repaired", func(t *testing.T) {
		// The SDK's attribute limit repairs UTF-8 only when it truncates;
		// an under-limit invalid value would fail proto marshaling of the
		// whole OTLP batch, so free-text attributes repair at the source.
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		_, span := tp.Tracer("test").Start(context.Background(), "agent")
		m := &agentruntime.RunMetrics{Model: "claude-\xff\xfeopus"}
		finalizeAgentSpan(span, nil, 1, 0, "gcp.vertex_ai", "claude", m, "", nil)
		ended := rec.Ended()
		require.Len(t, ended, 1)
		s := tracetest.SpanStubFromReadOnlySpan(ended[0])
		model := attrsOf(s)["gen_ai.request.model"].AsString()
		assert.True(t, utf8.ValidString(model), "model attribute must be valid UTF-8")
		assert.Contains(t, model, "opus")
	})

	t.Run("non-zero exit", func(t *testing.T) {
		s := newRecorded(nil, 1, "")
		assert.Equal(t, codes.Error, s.Status.Code)
		assert.Equal(t, "agent exited with code 1", s.Status.Description)
	})
	t.Run("finishes the tracker before ending the span", func(t *testing.T) {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		tracer := tp.Tracer("test")
		agentCtx, agentSpan := tracer.Start(context.Background(), "agent")
		tr := newToolSpanTracker(tracer, agentCtx)
		for i := 0; i <= maxToolSpansPerIteration; i++ { // one past the cap: dropped == 1
			tr.Handle(agentruntime.ToolUseEvent{ID: fmt.Sprintf("toolu_%05d", i), Name: "Bash"})
		}

		finalizeAgentSpan(agentSpan, nil, 1, 0, "anthropic", "claude", &agentruntime.RunMetrics{}, "", tr)

		ended := rec.Ended()
		require.Len(t, ended, maxToolSpansPerIteration+1, "every open tool span and the agent span end")
		var agent sdktrace.ReadOnlySpan
		for _, sp := range ended {
			if sp.Name() == "agent" {
				agent = sp
			} else {
				assert.False(t, sp.EndTime().After(agent0(ended).EndTime()), "tool spans end before their parent")
				assert.Contains(t, sp.Attributes(), attribute.String("error.type", "unanswered"))
			}
		}
		require.NotNil(t, agent)
		assert.Contains(t, agent.Attributes(), attribute.Int("fullsend.tool_spans.dropped", 1), "overflow recorded on the agent span")
	})
}

// agent0 returns the ended span named "agent" from rec.Ended().
func agent0(spans []sdktrace.ReadOnlySpan) sdktrace.ReadOnlySpan {
	for _, sp := range spans {
		if sp.Name() == "agent" {
			return sp
		}
	}
	return nil
}

// TestHandleRunCancellation exercises the cancellation short-circuit
// extracted from runAgent's per-iteration loop: the production path that
// persists partial metrics and finalizes the agent span when the run
// context is cancelled, before extraction and validation would otherwise
// run on a dead sandbox (#6936). This is the load-bearing branch a prior
// review iteration found untested — TestAggregateRunMetrics_* and
// TestWriteMetricsJSON_* only cover the helpers it calls, not the branch
// itself.
func TestHandleRunCancellation(t *testing.T) {
	pinSpanLimitEnv(t)

	buildAgg := func() aggregateMetrics {
		agg := aggregateMetrics{Iterations: 1, ToolCalls: 3, Model: "claude-opus-4-6"}
		agg.TokenUsage.Input = 599
		agg.TokenUsage.Output = 119
		agg.TokenUsage.CacheCreation = 148_943
		agg.TokenUsage.CacheRead = 583_298
		return agg
	}

	t.Run("cancelled context persists metrics, finalizes span, skips downstream", func(t *testing.T) {
		runDir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		_, span := tp.Tracer("test").Start(context.Background(), "agent")

		metrics := &agentruntime.RunMetrics{Model: "claude-opus-4-6"}
		var attachedReasons []string
		attach := func(reason string) { attachedReasons = append(attachedReasons, reason) }
		printer := ui.New(io.Discard)

		cancelled, lastExitCode, err := handleRunCancellation(
			ctx, nil, 2, 0, "anthropic", "claude",
			metrics, buildAgg(), runDir, span, nil, attach, printer, 1500*time.Millisecond,
		)

		require.True(t, cancelled, "ctx.Err() is non-nil: the short-circuit must fire")
		assert.Equal(t, 0, lastExitCode)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled, "the returned error must wrap the cancellation cause")
		assert.Contains(t, err.Error(), "run cancelled (iteration 2)")

		assert.Equal(t, []string{"error"}, attachedReasons, "content must be attached with finish_reason=error before extraction/validation")

		ended := rec.Ended()
		require.Len(t, ended, 1, "the agent span must be finalized (ended) on this path")
		s := tracetest.SpanStubFromReadOnlySpan(ended[0])
		assert.Equal(t, codes.Error, s.Status.Code, "a cancelled iteration finalizes as an error status")

		data, readErr := os.ReadFile(filepath.Join(runDir, metricsFile))
		require.NoError(t, readErr, "metrics.json must be written before extraction/validation runs")
		var got aggregateMetrics
		require.NoError(t, json.Unmarshal(data, &got))
		assert.Equal(t, 599, got.TokenUsage.Input, "partial token counts must survive the write")
		assert.Equal(t, 119, got.TokenUsage.Output)
		assert.Equal(t, 148_943, got.TokenUsage.CacheCreation)
		assert.Equal(t, 583_298, got.TokenUsage.CacheRead)
		assert.Equal(t, float64(0), got.TotalCostUSD, "dollar cost is unavailable on cancellation")
	})

	t.Run("runErr already set is preserved as the wrapped cause", func(t *testing.T) {
		runDir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		_, span := tp.Tracer("test").Start(context.Background(), "agent")

		metrics := &agentruntime.RunMetrics{}
		attach := func(string) {}
		printer := ui.New(io.Discard)
		runErr := errors.New("sandbox killed")

		cancelled, _, err := handleRunCancellation(
			ctx, runErr, 1, -1, "anthropic", "claude",
			metrics, buildAgg(), runDir, span, nil, attach, printer, 0,
		)

		require.True(t, cancelled)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sandbox killed", "a non-nil runErr from rt.Run must not be discarded")
	})

	t.Run("live context does not short-circuit", func(t *testing.T) {
		runDir := t.TempDir()
		ctx := context.Background() // never cancelled

		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		_, span := tp.Tracer("test").Start(context.Background(), "agent")

		metrics := &agentruntime.RunMetrics{}
		attachCalled := false
		attach := func(string) { attachCalled = true }
		printer := ui.New(io.Discard)

		cancelled, _, err := handleRunCancellation(
			ctx, nil, 1, 0, "anthropic", "claude",
			metrics, buildAgg(), runDir, span, nil, attach, printer, 0,
		)

		assert.False(t, cancelled, "a live context must not trigger the short-circuit")
		assert.NoError(t, err)
		assert.False(t, attachCalled, "content must not be attached when the run was not cancelled")
		assert.Empty(t, rec.Ended(), "the span must not be finalized when the run was not cancelled")
		_, statErr := os.Stat(filepath.Join(runDir, metricsFile))
		assert.True(t, os.IsNotExist(statErr), "metrics.json must not be written when the run was not cancelled")
	})
	t.Run("a cancelled iteration's cost is marked not reported", func(t *testing.T) {
		// Claude reports cost only in its result event, which a cancelled
		// iteration never gets. The metrics.json written here and the agent
		// span say so; the earlier iteration's reported cost makes the run
		// partial (#10006).
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
		_, span := tp.Tracer("test").Start(context.Background(), "agent")

		var agg aggregateMetrics
		first := agentruntime.RunMetrics{TotalCostUSD: 0.42, CostReported: true}
		aggregateRunMetrics(&agg, &first, 1)
		stopped := agentruntime.RunMetrics{InputTokens: 599, OutputTokens: 119}
		aggregateRunMetrics(&agg, &stopped, 2)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runDir := t.TempDir()
		cancelled, _, err := handleRunCancellation(
			ctx, nil, 2, 0, "anthropic", "claude",
			&stopped, agg, runDir, span, nil, func(string) {}, ui.New(io.Discard), time.Second,
		)
		require.True(t, cancelled)
		require.Error(t, err)

		raw, err := os.ReadFile(filepath.Join(runDir, metricsFile))
		require.NoError(t, err)
		var written map[string]any
		require.NoError(t, json.Unmarshal(raw, &written))
		assert.Equal(t, string(costStatusPartial), written["cost_status"])
		assert.InDelta(t, 0.42, written["total_cost_usd"], 1e-9)

		agent := agent0(rec.Ended())
		require.NotNil(t, agent)
		assert.Equal(t, string(costStatusNotReported), spanAttrMap(agent)[attrCostStatus].AsString())
	})
	t.Run("cancellation ends open tool spans as unanswered in the file sink", func(t *testing.T) {
		// The stop path is the one where a call has no result by design;
		// finalizeAgentSpan ends the tracker's open spans before the agent
		// span, and the SimpleSpanProcessor file sink writes them on End,
		// so they land even when SIGTERM kills the process before flush.
		t.Setenv("OTEL_SDK_DISABLED", "")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
		dir := t.TempDir()
		tracer, cleanup := telemetry.Setup(dir, "test")
		agentCtx, agentSpan := tracer.Start(context.Background(), "agent")
		tr := newToolSpanTracker(tracer, agentCtx)
		tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_open", Name: "Bash"})
		tr.dropped = 3 // an overflow must land on the agent span before it ends
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		cancelled, _, err := handleRunCancellation(
			ctx, nil, 1, 0, "anthropic", "claude",
			&agentruntime.RunMetrics{}, aggregateMetrics{}, t.TempDir(), agentSpan, tr, func(string) {}, ui.New(io.Discard), time.Second,
		)
		require.True(t, cancelled)
		require.Error(t, err)
		cleanup(context.Background())

		raw, err := os.ReadFile(filepath.Join(dir, telemetry.TelemetryFile))
		require.NoError(t, err)
		content := string(raw)
		assert.Contains(t, content, `"execute_tool Bash"`, "the open call's span must be ended and written")
		assert.Contains(t, content, `"unanswered"`, "a call with no result at cancellation closes as error.type=unanswered")
		parent, err := json.Marshal(agentSpan.SpanContext().SpanID().String())
		require.NoError(t, err)
		assert.Contains(t, content, `"parentSpanId":`+string(parent))
		assert.Contains(t, content, `"fullsend.tool_spans.dropped"`, "the overflow is recorded before the agent span ends; an ended span drops attributes silently")
	})
}

// pinSpanLimitEnv clears the OTEL span-limit variables so recorder tests
// are hermetic — an ambient OTEL_SPAN_EVENT_COUNT_LIMIT=0 on a CI runner
// would drop the exception events these tests assert on.
func pinSpanLimitEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT",
		"OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT",
		"OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT",
		"OTEL_SPAN_EVENT_COUNT_LIMIT",
		"OTEL_EVENT_ATTRIBUTE_COUNT_LIMIT",
	} {
		t.Setenv(k, "")
	}
}

// TestFinalizeRootSpan pins the root span's finalization the same way the
// agent and sandbox spans are pinned: the exception event only on the
// runtime-error path, the rootSpanStatus mapping on the wire, and the
// span ended exactly once.
func TestFinalizeRootSpan(t *testing.T) {
	pinSpanLimitEnv(t)
	newRecorded := func(runErr error, exitCode int, validationPassed bool) tracetest.SpanStub {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		_, span := tp.Tracer("test").Start(context.Background(), "run")
		finalizeRootSpan(span, runErr, exitCode, validationPassed)
		ended := rec.Ended()
		require.Len(t, ended, 1, "span must be ended exactly once")
		return tracetest.SpanStubFromReadOnlySpan(ended[0])
	}
	eventNames := func(s tracetest.SpanStub) []string {
		var names []string
		for _, e := range s.Events {
			names = append(names, e.Name)
		}
		return names
	}

	t.Run("run error records bounded repaired exception", func(t *testing.T) {
		err := fmt.Errorf("creating sandbox: sandbox create failed: %s\xff", strings.Repeat("log\n", 4096))
		require.Greater(t, len(err.Error()), maxSpanEventMsgLen, "fixture must exceed both caps")
		s := newRecorded(err, 1, false)
		assert.Equal(t, codes.Error, s.Status.Code)
		assert.LessOrEqual(t, len(s.Status.Description), maxSpanStatusMsgLen)
		assert.True(t, utf8.ValidString(s.Status.Description))
		assert.Contains(t, eventNames(s), "exception")
		for _, e := range s.Events {
			for _, kv := range e.Attributes {
				if kv.Key == "exception.message" {
					assert.LessOrEqual(t, len(kv.Value.AsString()), maxSpanEventMsgLen)
					assert.True(t, utf8.ValidString(kv.Value.AsString()))
				}
			}
		}
	})

	t.Run("validation passed is Ok despite non-zero exit", func(t *testing.T) {
		s := newRecorded(nil, 1, true)
		assert.Equal(t, codes.Ok, s.Status.Code)
		assert.Empty(t, s.Events, "no exception event without a runtime error")
	})

	t.Run("failed agent without validation loop is Error, status only", func(t *testing.T) {
		s := newRecorded(nil, 1, false)
		assert.Equal(t, codes.Error, s.Status.Code)
		assert.Equal(t, "run finished with exit code 1", s.Status.Description)
		assert.Empty(t, s.Events, "exit-code failures carry no exception event")
	})

	t.Run("green run", func(t *testing.T) {
		s := newRecorded(nil, 0, false)
		assert.Equal(t, codes.Ok, s.Status.Code)
	})
}

// TestFinalizeSandboxSpan pins the sandbox-create span the same way
// TestFinalizeAgentSpan pins the agent span: the create error — raw
// supervisor/gateway/container logs, arbitrary size, possibly invalid
// UTF-8 — gets the bounded exception event and the tighter bounded
// status, and the span ends exactly once.
func TestFinalizeSandboxSpan(t *testing.T) {
	pinSpanLimitEnv(t)
	newRecorded := func(err error) tracetest.SpanStub {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		_, span := tp.Tracer("test").Start(context.Background(), "sandbox_create")
		finalizeSandboxSpan(span, err)
		ended := rec.Ended()
		require.Len(t, ended, 1, "span must be ended exactly once")
		return tracetest.SpanStubFromReadOnlySpan(ended[0])
	}

	t.Run("create failure with oversized invalid-UTF-8 logs", func(t *testing.T) {
		logs := "\xff\xfepull: " + strings.Repeat("layer abc123 downloading\n", 4096)
		err := fmt.Errorf("sandbox create failed: %s", logs)
		require.Greater(t, len(err.Error()), maxSpanEventMsgLen, "fixture must exceed both caps")
		s := newRecorded(err)
		assert.Equal(t, codes.Error, s.Status.Code)
		assert.LessOrEqual(t, len(s.Status.Description), maxSpanStatusMsgLen, "status is bounded")
		assert.True(t, utf8.ValidString(s.Status.Description), "status is repaired UTF-8")
		assert.True(t, strings.HasPrefix(s.Status.Description, "sandbox create failed:"))
		var msg string
		for _, e := range s.Events {
			for _, kv := range e.Attributes {
				if kv.Key == "exception.message" {
					msg = kv.Value.AsString()
				}
			}
		}
		require.NotEmpty(t, msg, "create failure must record an exception event")
		assert.LessOrEqual(t, len(msg), maxSpanEventMsgLen, "event carries the fuller bounded copy")
		assert.True(t, utf8.ValidString(msg))
	})

	t.Run("create success", func(t *testing.T) {
		s := newRecorded(nil)
		assert.Equal(t, codes.Ok, s.Status.Code)
		assert.Empty(t, s.Events, "no exception event on success")
	})
}

// TestStringAttr pins the free-text attribute guard: values are repaired
// to valid UTF-8 at the source, because the SDK's attribute limit leaves
// under-limit values untouched and one invalid byte fails proto marshal
// of the whole OTLP batch.
func TestStringAttr(t *testing.T) {
	kv := stringAttr("k", "bad\xff\xfebytes")
	assert.True(t, utf8.ValidString(kv.Value.AsString()))
	assert.Equal(t, "badbytes", kv.Value.AsString())

	kv = stringAttr("k", "clean value")
	assert.Equal(t, "clean value", kv.Value.AsString(), "valid values pass through unchanged")
}

// TestRecordSanitizedError pins the exception-event contract: the message is
// repaired to valid UTF-8 and bounded to maxSpanEventMsgLen. The SDK applies
// no length limit of its own to event attributes, and a sandbox-create error
// embeds raw supervisor/gateway/container logs of arbitrary size.
func TestRecordSanitizedError(t *testing.T) {
	pinSpanLimitEnv(t)
	record := func(err error) tracetest.SpanStub {
		rec := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
		_, span := tp.Tracer("test").Start(context.Background(), "op")
		recordSanitizedError(span, err)
		span.End()
		ended := rec.Ended()
		require.Len(t, ended, 1)
		return tracetest.SpanStubFromReadOnlySpan(ended[0])
	}
	exceptionMessage := func(s tracetest.SpanStub) string {
		for _, e := range s.Events {
			for _, kv := range e.Attributes {
				if kv.Key == "exception.message" {
					return kv.Value.AsString()
				}
			}
		}
		return ""
	}

	t.Run("oversized message is bounded", func(t *testing.T) {
		huge := fmt.Errorf("sandbox create failed: %s", strings.Repeat("image pull log line\n", 4096))
		msg := exceptionMessage(record(huge))
		assert.LessOrEqual(t, len(msg), maxSpanEventMsgLen, "event message must not exceed the bound")
		assert.True(t, utf8.ValidString(msg))
		assert.True(t, strings.HasSuffix(msg, statusEllipsis))
		assert.True(t, strings.HasPrefix(msg, "sandbox create failed:"))
	})

	t.Run("parser-truncated transcript message stays whole", func(t *testing.T) {
		// truncateError emits at most maxTranscriptErrorLength bytes plus
		// its "… (truncated)" suffix; the event bound keeps that whole.
		parserMax := strings.Repeat("b", 2000) + "… (truncated)"
		msg := exceptionMessage(record(errors.New(parserMax)))
		assert.Equal(t, parserMax, msg)
	})

	t.Run("invalid UTF-8 is repaired at any length", func(t *testing.T) {
		msg := exceptionMessage(record(fmt.Errorf("cmd failed: %s", "\xff\xferaw")))
		assert.True(t, utf8.ValidString(msg))
		assert.Contains(t, msg, "raw")
	})

	t.Run("multi-byte rune straddling the event cut stays valid", func(t *testing.T) {
		straddle := strings.Repeat("x", maxSpanEventMsgLen-len(statusEllipsis)-1) + "é" + strings.Repeat("y", 50)
		msg := exceptionMessage(record(errors.New(straddle)))
		assert.True(t, utf8.ValidString(msg), "truncation must land on a rune boundary")
		assert.LessOrEqual(t, len(msg), maxSpanEventMsgLen)
		assert.True(t, strings.HasSuffix(msg, statusEllipsis))
	})
}

// TestTranscriptErrorMessage pins the transcript-reported failure message
// (#2786): sanitized and bounded, because the one string reaches the
// console line and the span sinks — an embedded newline would otherwise
// let a ::workflow-command:: start a line in the CI job log, and Subtype,
// unlike ErrorMessage, is not truncated by the transcript parser.
func TestTranscriptErrorMessage(t *testing.T) {
	// Exact pins: ANSI escapes stripped, "::" broken, newline flattened.
	got := transcriptErrorMessage(agentruntime.TranscriptError{
		ErrorMessage: "API Error\n::error::forged\x1b[31mred",
	})
	assert.Equal(t, "API Error : :error: :forgedred", got)

	got = transcriptErrorMessage(agentruntime.TranscriptError{Subtype: "error_during_execution"})
	assert.Equal(t, "agent terminated with error (subtype: error_during_execution)", got,
		"empty message falls back to the sanitized subtype")

	got = transcriptErrorMessage(agentruntime.TranscriptError{Subtype: "x::y\n"})
	assert.Equal(t, "agent terminated with error (subtype: x: :y )", got)

	// An agent-written result line can carry a Subtype up to the 1MB
	// transcript line size; DisplayMessage bounds the fallback at the
	// source, so the console line and the span sinks all stay small.
	got = transcriptErrorMessage(agentruntime.TranscriptError{Subtype: strings.Repeat("s", 1<<20)})
	assert.Equal(t, "agent terminated with error (subtype: "+strings.Repeat("s", 2000)+"… (truncated))", got,
		"huge subtype is bounded at the source")
	assert.LessOrEqual(t, len(got), maxSpanEventMsgLen)

	// Parser worst case survives sanitization growth whole: 2,000 bytes of
	// colons grow to 3,999 when every adjacent pair is broken to the fixed
	// point, plus the parser suffix — still inside the bound, so nothing
	// is re-truncated.
	worst := strings.Repeat(":", 2000) + "… (truncated)"
	got = transcriptErrorMessage(agentruntime.TranscriptError{ErrorMessage: worst})
	assert.Equal(t, strings.Repeat(": ", 1999)+":"+"… (truncated)", got,
		"worst-case sanitized growth stays whole")
}

func TestAttachContent_SetsContentAndMarkerAttrs(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	_, span := tp.Tracer("test").Start(context.Background(), "agent")
	attachContent(span, contentResult{
		OutputMessages: `[{"role":"assistant","parts":[{"type":"text","content":"hi"}]}]`,
		DroppedBytes:   7,
		Truncated:      true,
		Findings: []security.Finding{{Severity: "high"},
			{Scanner: "unicode_normalizer", Name: "fullwidth"}, {Scanner: "unicode_normalizer", Name: "ansi_escape"}, {Scanner: "url", Name: "url_masked"}},
	})
	span.End()

	ended := rec.Ended()
	require.Len(t, ended, 1)
	attrs := make(map[attribute.Key]attribute.Value)
	for _, kv := range ended[0].Attributes() {
		attrs[kv.Key] = kv.Value
	}
	require.Contains(t, attrs, attribute.Key("gen_ai.output.messages"))
	assert.Contains(t, attrs[attribute.Key("gen_ai.output.messages")].AsString(), `"type":"text"`)
	assert.Equal(t, int64(7), attrs[attribute.Key("fullsend.content.dropped_bytes")].AsInt64())
	assert.True(t, attrs[attribute.Key("fullsend.content.truncated")].AsBool())
	assert.Equal(t, int64(1), attrs[attribute.Key("fullsend.content.redactions")].AsInt64(), "only what matched a known secret")
	assert.Equal(t, int64(3), attrs[attribute.Key("fullsend.content.sanitizations")].AsInt64(), "what was masked for its shape, apart")
}

func TestAttachContent_EmptyResultAddsNothing(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	_, span := tp.Tracer("test").Start(context.Background(), "agent")
	attachContent(span, contentResult{})
	span.End()

	ended := rec.Ended()
	require.Len(t, ended, 1)
	assert.Empty(t, ended[0].Attributes(), "no content must mean no attributes at all")
}

func TestAttachContent_MarkersSurviveWhenAllContentDropped(t *testing.T) {
	// A budget that drops every part must still leave its trace: the
	// documented "a consumer can always tell partial from complete"
	// invariant depends on the markers being attached even when no
	// content attribute is.
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	_, span := tp.Tracer("test").Start(context.Background(), "agent")
	attachContent(span, contentResult{Truncated: true, DroppedBytes: 9})
	span.End()

	ended := rec.Ended()
	require.Len(t, ended, 1)
	attrs := make(map[attribute.Key]attribute.Value)
	for _, kv := range ended[0].Attributes() {
		attrs[kv.Key] = kv.Value
	}
	assert.NotContains(t, attrs, attribute.Key("gen_ai.output.messages"))
	assert.True(t, attrs[attribute.Key("fullsend.content.truncated")].AsBool())
	assert.Equal(t, int64(9), attrs[attribute.Key("fullsend.content.dropped_bytes")].AsInt64())
}

func TestBoundedStringAttr_CapsAtMaxSpanAttrValueLen(t *testing.T) {
	// With the Level 3 gate lifting the provider-wide SDK cap, free-text
	// attributes that used to rely on it must be bounded at the call
	// site instead.
	v := boundedStringAttr("k", strings.Repeat("x", telemetry.MaxSpanAttrValueLen*3))
	assert.LessOrEqual(t, len(v.Value.AsString()), telemetry.MaxSpanAttrValueLen)

	small := boundedStringAttr("k", "tiny")
	assert.Equal(t, "tiny", small.Value.AsString())
}

func TestAgentSpanEndAttrs_ModelBoundedWithoutSDKCap(t *testing.T) {
	// gen_ai.request.model comes from the sandboxed agent's stream-json
	// output (untrusted, bounded only by the 1 MiB line buffer); it must
	// not depend on the SDK cap the content gate lifts.
	m := agentruntime.RunMetrics{Model: strings.Repeat("m", telemetry.MaxSpanAttrValueLen*2)}
	for _, kv := range agentSpanEndAttrs(1, 0, "claude", "claude", &m) {
		if kv.Key == "gen_ai.request.model" {
			assert.LessOrEqual(t, len(kv.Value.AsString()), telemetry.MaxSpanAttrValueLen)
			return
		}
	}
	t.Fatal("gen_ai.request.model attribute not found")
}

func TestIterationEventHandler_TeesToRendererAndCollector(t *testing.T) {
	var rendered []agentruntime.AgentEvent
	c := newContentCollector(4096)
	handler := iterationEventHandler(func(e agentruntime.AgentEvent) { rendered = append(rendered, e) }, c, nil)
	require.NotNil(t, handler)

	handler(agentruntime.TextEvent{Text: "hello"})
	handler(agentruntime.TokensEvent{InputTokens: 1})

	assert.Len(t, rendered, 2, "every event must still reach the renderer")
	assert.Contains(t, c.Result("stop").OutputMessages, "hello", "content events must reach the collector")
}

func TestNewContentCollectorIfEnabled_FollowsGate(t *testing.T) {
	t.Setenv(telemetry.ContentCaptureEnvVar, "")
	assert.Nil(t, newContentCollectorIfEnabled(nil), "gate off => nil collector")

	t.Setenv(telemetry.ContentCaptureEnvVar, "true")
	assert.NotNil(t, newContentCollectorIfEnabled(nil), "gate on => live collector")
}

// TestContentCapture_EndToEndFileSink drives the REAL telemetry.Setup —
// file exporter plus the lifted attribute cap — and asserts that content
// larger than the metadata-mode 8192 cap survives byte-intact into
// run-telemetry.jsonl. This is the integration the unit tests cannot see:
// spanLimits and attachContent must agree or the SDK silently cuts the
// content JSON mid-value.
func TestContentCapture_EndToEndFileSink(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT", "")
	t.Setenv("OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT", "")
	t.Setenv(telemetry.ContentCaptureEnvVar, "true")

	dir := t.TempDir()
	tracer, cleanup := telemetry.Setup(dir, "test")

	c := newContentCollectorIfEnabled(nil)
	require.NotNil(t, c)
	big := strings.Repeat("all work and no play makes claude a dull agent. ", 400) // ~19KB > 8192
	c.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash", Arguments: `{"command":"make lint"}`})
	c.Handle(agentruntime.TextEvent{Text: big})

	prompt, _ := buildFeedbackPrompt(strings.Repeat("the validator said no. ", 500)) // cut at 10 KiB > 8192

	_, span := tracer.Start(context.Background(), "agent")
	c.attachInput(span, prompt, false)
	res := c.Result("stop")
	attachContent(span, res)
	span.End()
	cleanup(context.Background())

	raw, err := os.ReadFile(filepath.Join(dir, telemetry.TelemetryFile))
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	content := string(raw)
	require.Greater(t, len(prompt), telemetry.MaxSpanAttrValueLen)
	promptJSON, err := json.Marshal(prompt)
	require.NoError(t, err)
	escapedInput, err := json.Marshal(`[{"role":"user","parts":[{"type":"text","content":` + string(promptJSON) + `}]}]`)
	require.NoError(t, err)
	require.Contains(t, content, "gen_ai.input.messages")
	assert.Contains(t, content, string(escapedInput[1:len(escapedInput)-1]),
		"the input record must appear byte-intact in the file sink")
	require.Contains(t, content, "gen_ai.output.messages")
	assert.Contains(t, content, "dull agent",
		"content must reach the file sink")
	assert.Contains(t, res.OutputMessages, `"arguments":{"command":"make lint"}`)
	// The whole redacted content must survive — no SDK truncation at 8192.
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.OutputMessages), &decoded),
		"assembled content must be valid JSON")
	assert.Greater(t, len(res.OutputMessages), telemetry.MaxSpanAttrValueLen,
		"fixture must exceed the metadata-mode cap for this test to prove anything")
	escaped, err := json.Marshal(res.OutputMessages)
	require.NoError(t, err)
	assert.Contains(t, content, string(escaped[1:len(escaped)-1]),
		"the full content JSON must appear byte-intact in the file sink")
}

// TestAgentSpan_ReasoningKeysReachFileSink drives the real telemetry.Setup
// file exporter and reads run-telemetry.jsonl back: an agent span with
// reasoning tokens must carry both reasoning keys there, next to an output
// count that includes them. It is the closest a unit test gets to the
// "real run shows both keys" check in #9386.
func TestAgentSpan_ReasoningKeysReachFileSink(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	dir := t.TempDir()
	tracer, cleanup := telemetry.Setup(dir, "test")
	_, span := tracer.Start(context.Background(), "agent")
	m := &agentruntime.RunMetrics{Model: "example-model", OutputTokens: 500, ReasoningTokens: 200}
	finalizeAgentSpan(span, nil, 1, 0, "openai", "codex", m, "", nil)
	cleanup(context.Background())

	raw, err := os.ReadFile(filepath.Join(dir, telemetry.TelemetryFile))
	require.NoError(t, err)

	type otlpLine struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					Name       string `json:"name"`
					Attributes []struct {
						Key   string `json:"key"`
						Value struct {
							IntValue string `json:"intValue"`
						} `json:"value"`
					} `json:"attributes"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	ints := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var decoded otlpLine
		require.NoError(t, json.Unmarshal([]byte(line), &decoded), "each line is one OTLP TracesData message")
		for _, rs := range decoded.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					if s.Name != "agent" {
						continue
					}
					for _, a := range s.Attributes {
						if a.Value.IntValue != "" {
							ints[a.Key] = a.Value.IntValue
						}
					}
				}
			}
		}
	}
	assert.Equal(t, "700", ints["gen_ai.usage.output_tokens"])
	assert.Equal(t, "200", ints["gen_ai.usage.reasoning.output_tokens"])
	assert.Equal(t, "200", ints["gen_ai.usage.reasoning_tokens"])
}

// TestContentCapture_GateOffProducesNoContent is the negative control: with
// the gate off the collector is nil and nothing content-shaped reaches the
// file sink (tool spans are metadata and are emitted regardless).
func TestContentCapture_GateOffProducesNoContent(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT", "")
	t.Setenv("OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT", "")
	t.Setenv(telemetry.ContentCaptureEnvVar, "")

	dir := t.TempDir()
	tracer, cleanup := telemetry.Setup(dir, "test")

	c := newContentCollectorIfEnabled(nil)
	require.Nil(t, c, "gate off must mean no collector")
	c.Handle(agentruntime.TextEvent{Text: "would-be content"}) // nil-safe no-op

	ctx, span := tracer.Start(context.Background(), "agent")
	c.attachInput(span, "would-be prompt", false) // nil-safe no-op
	handle := iterationEventHandler(func(agentruntime.AgentEvent) {}, c, newToolSpanTracker(tracer, ctx))
	handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash", Arguments: `{"command":"would-be arguments"}`})
	handle(agentruntime.ToolResultEvent{ID: "toolu_01", Result: "would-be result"})
	attachContent(span, c.Result("stop"))
	span.End()
	cleanup(context.Background())

	raw, err := os.ReadFile(filepath.Join(dir, telemetry.TelemetryFile))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "execute_tool Bash", "the tool span is metadata")
	assert.NotContains(t, string(raw), "would-be arguments")
	assert.NotContains(t, string(raw), "would-be result")
	assert.NotContains(t, string(raw), "gen_ai.input.messages")
	assert.NotContains(t, string(raw), "would-be prompt")
	assert.NotContains(t, string(raw), "gen_ai.output.messages")
	assert.NotContains(t, string(raw), "would-be content")
	assert.NotContains(t, string(raw), "fullsend.content.")
}

func TestAgentSpanStartAttrs_AgentNameBoundedWithoutSDKCap(t *testing.T) {
	// gen_ai.agent.name comes from the CLI argument (unbounded); like the
	// other free-text attributes it must not depend on the SDK cap the
	// content gate lifts.
	for _, kv := range agentSpanStartAttrs(1, strings.Repeat("n", telemetry.MaxSpanAttrValueLen*2)) {
		if kv.Key == "gen_ai.agent.name" {
			assert.LessOrEqual(t, len(kv.Value.AsString()), telemetry.MaxSpanAttrValueLen)
			return
		}
	}
	t.Fatal("gen_ai.agent.name attribute not found")
}

func TestHarnessIdentityAttrs_URLPathAndSHA(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "harness.yaml")
	body := []byte("role: triage\nmodel: opus\n")
	require.NoError(t, os.WriteFile(path, body, 0o644))

	sourceURL := "https://raw.githubusercontent.com/fullsend-ai/agents/abc123/harness/triage.yaml"
	attrs := harnessIdentityAttrs(path, sourceURL)
	require.Len(t, attrs, 3)
	assert.Contains(t, attrs, attribute.String("fullsend.harness.url", sourceURL))
	assert.Contains(t, attrs, attribute.String("fullsend.harness.path", path))
	assert.Contains(t, attrs, attribute.String("fullsend.harness.content_sha", fetch.ComputeSHA256(body)))
}

func TestHarnessIdentityAttrs_OmitsEmptyURL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "local.yaml")
	body := []byte("role: code\n")
	require.NoError(t, os.WriteFile(path, body, 0o644))

	attrs := harnessIdentityAttrs(path, "")
	require.Len(t, attrs, 2)
	assert.Contains(t, attrs, attribute.String("fullsend.harness.path", path))
	assert.Contains(t, attrs, attribute.String("fullsend.harness.content_sha", fetch.ComputeSHA256(body)))
	for _, kv := range attrs {
		assert.NotEqual(t, attribute.Key("fullsend.harness.url"), kv.Key)
	}
}

func TestHarnessIdentityAttrs_OmitsSHAWhenUnreadable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	sourceURL := "https://example.com/harness.yaml"
	attrs := harnessIdentityAttrs(missing, sourceURL)
	require.Len(t, attrs, 2)
	assert.Contains(t, attrs, attribute.String("fullsend.harness.url", sourceURL))
	assert.Contains(t, attrs, attribute.String("fullsend.harness.path", missing))
	for _, kv := range attrs {
		assert.NotEqual(t, attribute.Key("fullsend.harness.content_sha"), kv.Key)
	}
}

func TestHarnessIdentityAttrs_Empty(t *testing.T) {
	assert.Empty(t, harnessIdentityAttrs("", ""))
}
