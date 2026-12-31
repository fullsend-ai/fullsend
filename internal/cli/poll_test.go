package cli

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/jiradispatch"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// clearPollEnv clears every environment variable that newPollCmd/runJiraPoll
// fall back on, so tests are deterministic regardless of the ambient
// environment (or leakage from other tests via t.Setenv).
func clearPollEnv(t *testing.T) {
	t.Helper()
	for _, v := range []string{
		forge.SecretForgeToken, "CI_PROJECT_PATH",
		"CI_COMMIT_REF_NAME", "CI_DEFAULT_BRANCH", "CI_JOB_URL",
		forge.VarPollMode,
		forge.VarGitLabRoleRegistry,
		forge.VarGitLabDispatchRoute, "CI_JOB_TOKEN",
		forge.VarGitLabAnalystUserID,
		forge.VarGitLabCoderUserID,
		forge.SecretGitLabPollerToken, forge.SecretGitLabAnalystToken,
		forge.SecretGitLabCoderToken,
		"JIRA_BASE_URL", "GITHUB_REPOSITORY",
		"JIRA_TOKEN", "JIRA_USER_EMAIL",
		"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL",
		"FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET",
		"TRIGGER_PAYLOAD", "FULLSEND_DISPATCH_SECRET",
		"GITHUB_SERVER_URL", "GITHUB_API_URL",
	} {
		t.Setenv(v, "")
	}
}

func TestBuildRouter_NoConfigFile(t *testing.T) {
	router, err := buildRouter(t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if router == nil {
		t.Fatal("expected non-nil router")
	}

	// Scaffold defaults should be routable.
	stages, err := router.Route(&dispatch.NormalizedEvent{
		Entity:     dispatch.Entity{Kind: "work_item", ID: 1},
		Transition: dispatch.Transition{Kind: "comment_added", Comment: &dispatch.TransitionComment{Command: "/fs-triage", Body: "/fs-triage"}},
		Actor:      dispatch.Actor{ID: "alice", Role: "write"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "triage" {
		t.Fatalf("expected [triage] from scaffold defaults, got %v", stages)
	}
}

func TestBuildRouter_WithConfigAgents(t *testing.T) {
	dir := t.TempDir()
	configYAML := `agents:
  - name: my-custom-agent
  - name: code
    enabled: false
`
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(configYAML), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	router, err := buildRouter(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if router == nil {
		t.Fatal("expected non-nil router")
	}

	// Custom agent should be routable via slash command.
	stages, err := router.Route(&dispatch.NormalizedEvent{
		Entity:     dispatch.Entity{Kind: "work_item", ID: 1},
		Transition: dispatch.Transition{Kind: "comment_added", Comment: &dispatch.TransitionComment{Command: "/fs-my-custom-agent", Body: "/fs-my-custom-agent"}},
		Actor:      dispatch.Actor{ID: "alice", Role: "write"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 1 || stages[0] != "my-custom-agent" {
		t.Fatalf("expected [my-custom-agent], got %v", stages)
	}

	// Disabled agent (code) should not be routable.
	stages, err = router.Route(&dispatch.NormalizedEvent{
		Entity:     dispatch.Entity{Kind: "work_item", ID: 1},
		Transition: dispatch.Transition{Kind: "label_changed", Label: &dispatch.TransitionLabel{Name: "ready-to-code", Action: "added"}},
		Actor:      dispatch.Actor{ID: "alice", Role: "write"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stages) != 0 {
		t.Fatalf("expected no stages for disabled code agent, got %v", stages)
	}
}

// TestBuildRouter_TriggerModes is the issue #10833 reproduction: review with
// every trigger mode off must not route an opened merge request or an
// authorized /fs-review, while other agents keep routing.
func TestBuildRouter_TriggerModes(t *testing.T) {
	dir := t.TempDir()
	configYAML := `agents:
  - name: review
    trigger_modes:
      manual: false
      human: false
      bot: false
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(configYAML), 0o644))

	router, err := buildRouter(dir)
	require.NoError(t, err)

	cp := dispatch.State{ChangeProposal: &dispatch.ChangeProposalState{ID: 3}}
	alice := dispatch.Actor{ID: "alice", Kind: "human", Role: "write"}
	for _, ev := range []*dispatch.NormalizedEvent{
		{Entity: dispatch.Entity{Kind: "change_proposal", ID: 3}, Transition: dispatch.Transition{Kind: "opened"}, Actor: alice, State: cp},
		{Entity: dispatch.Entity{Kind: "change_proposal", ID: 3}, Transition: dispatch.Transition{Kind: "comment_added", Comment: &dispatch.TransitionComment{Command: "/fs-review", Body: "/fs-review"}}, Actor: alice, State: cp},
	} {
		stages, err := router.Route(ev)
		require.NoError(t, err)
		assert.Empty(t, stages, "%s must not route review", ev.Transition.Kind)
	}

	stages, err := router.Route(&dispatch.NormalizedEvent{
		Entity:     dispatch.Entity{Kind: "work_item", ID: 1},
		Transition: dispatch.Transition{Kind: "comment_added", Comment: &dispatch.TransitionComment{Command: "/fs-triage", Body: "/fs-triage"}},
		Actor:      alice,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"triage"}, stages)
}

// TestCELMatcher_JiraBuiltinAgentDispatched verifies the poll path still
// dispatches agents registered under built-in names. Only GitHub events
// drop built-in names (their stage jobs route them); Jira has no such
// routing, so a "code" entry with a Jira trigger must keep dispatching.
func TestCELMatcher_JiraBuiltinAgentDispatched(t *testing.T) {
	dir := t.TempDir()
	harnessDir := filepath.Join(dir, "harness")
	require.NoError(t, os.MkdirAll(harnessDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(harnessDir, "code.yaml"), []byte(`agent: agents/code.md
role: coder
slug: fullsend-ai-coder
model: opus
image: ghcr.io/fullsend-ai/fullsend-sandbox:latest
trigger: |
  event.source.system == "jira"
  && event.transition.kind == "label_changed"
`), 0o644))
	cfg := config.NewPerRepoConfig(nil, "acme/platform")
	cfg.SetAgents([]config.AgentEntry{{Name: "code", Source: "harness/code.yaml"}})
	data, err := yaml.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), data, 0o644))

	// The other built-ins resolve with no trigger, so only code matches.
	stubJiraBuiltins(t, map[string]string{})
	m, err := newCELMatcher(context.Background(), dir)
	require.NoError(t, err)
	records, err := m.Match(context.Background(), jiraLabelAddedEvent(t, "ready-to-code", normevent.RoleWrite))
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.Equal(t, "code", records[0].Agent)
}

func TestValidateJiraPollArgs(t *testing.T) {
	fullsendDir := t.TempDir()

	settings := jiraPollSettings{baseURL: "https://acme.atlassian.net", projects: []string{"PROJ"}, query: config.DefaultJiraPollQuery, enabled: true}

	tests := []struct {
		name           string
		envVars        map[string]string
		targetRepo     string
		outputPath     string
		wantErrContain string
		wantRepo       string
		wantOK         bool
	}{
		{
			name:           "missing target-repo and GITHUB_REPOSITORY",
			envVars:        map[string]string{},
			targetRepo:     "",
			wantErrContain: "target-repo",
		},
		{
			name:           "target-repo without a slash is rejected",
			envVars:        map[string]string{},
			targetRepo:     "platform",
			wantErrContain: "owner/repo",
		},
		{
			name:           "target-repo containing .. is rejected",
			envVars:        map[string]string{},
			targetRepo:     "acme/..",
			outputPath:     "/tmp/dispatches.json",
			wantErrContain: "must not contain '..'",
		},
		{
			name:       "valid minimal config",
			envVars:    map[string]string{},
			targetRepo: "acme/platform",
			wantRepo:   "acme/platform",
			wantOK:     true,
		},
		{
			name:       "subgroup target-repo is valid",
			envVars:    map[string]string{},
			targetRepo: "org/sub/project",
			wantRepo:   "org/sub/project",
			wantOK:     true,
		},
		{
			name:       "env var fallback for target-repo",
			envVars:    map[string]string{"GITHUB_REPOSITORY": "acme/from-env"},
			targetRepo: "",
			wantRepo:   "acme/from-env",
			wantOK:     true,
		},
		{
			// Without --output, a full poll cycle runs and checkpoints
			// advance in Jira, but every dispatch is silently discarded
			// (Run only writes when OutputPath is non-empty).
			name:           "missing --output",
			envVars:        map[string]string{},
			targetRepo:     "acme/platform",
			outputPath:     "",
			wantErrContain: "--output is required",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Clear env vars that the function checks as fallbacks.
			t.Setenv("GITHUB_REPOSITORY", "")

			for k, v := range tc.envVars {
				t.Setenv(k, v)
			}

			outputPath := tc.outputPath
			if outputPath == "" && tc.wantOK {
				outputPath = "dispatches.json"
			}
			args, err := validateJiraPollArgs(settings, tc.targetRepo, outputPath, fullsendDir, "")

			if tc.wantOK {
				require.NoError(t, err)
				assert.Equal(t, jiraPollArgs{jira: settings, targetRepo: tc.wantRepo, outputPath: outputPath, fullsendDir: fullsendDir}, args)
				return
			}

			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrContain)
			}
			if !strings.Contains(err.Error(), tc.wantErrContain) {
				t.Errorf("expected error containing %q, got: %v", tc.wantErrContain, err)
			}
		})
	}
}

// --- newPollCmd RunE wiring ---

func TestPollCmd_NoForgeOrDriver(t *testing.T) {
	clearPollEnv(t)
	cmd := newPollCmd()
	cmd.SetArgs([]string{"--fullsend-dir", t.TempDir()})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "at least one of the flags in the group [forge input-driver] is required") {
		t.Fatalf("expected flag-group validation error, got: %v", err)
	}
}

// --print-dispatch-routes is the capability probe the GitLab job scripts run
// before selecting the child-pipeline route (#8438). It needs no credential
// and must list exactly the routes gitlabChildDispatchJobToken honors.
func TestPollCmd_PrintDispatchRoutes(t *testing.T) {
	clearPollEnv(t)
	var out strings.Builder
	cmd := newPollCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--forge", "gitlab", "--fullsend-dir", t.TempDir(), "--print-dispatch-routes"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, []string{forge.GitLabDispatchRouteAPI, forge.GitLabDispatchRouteChildPipeline}, strings.Fields(out.String()))
	for _, route := range strings.Fields(out.String()) {
		_, err := gitlabChildDispatchJobToken(func(k string) string {
			if k == forge.VarGitLabDispatchRoute {
				return route
			}
			return "job-token"
		})
		require.NoError(t, err, "every advertised route must be honored: %s", route)
	}
}

func TestPollCmd_GitLabMissingToken(t *testing.T) {
	clearPollEnv(t)
	cmd := newPollCmd()
	cmd.SetArgs([]string{"--forge", "gitlab", "--fullsend-dir", t.TempDir()})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), forge.SecretGitLabPollerToken) {
		t.Fatalf("expected %s error, got: %v", forge.SecretGitLabPollerToken, err)
	}
}

func TestPollCmd_GitLabMissingProject(t *testing.T) {
	clearPollEnv(t)
	t.Setenv(forge.SecretGitLabPollerToken, "tok")
	cmd := newPollCmd()
	cmd.SetArgs([]string{"--forge", "gitlab", "--fullsend-dir", t.TempDir()})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--project or CI_PROJECT_PATH") {
		t.Fatalf("expected project-path error, got: %v", err)
	}
}

func TestPollCmd_GitLabInvalidMode(t *testing.T) {
	clearPollEnv(t)
	t.Setenv(forge.SecretGitLabPollerToken, "tok")
	t.Setenv("CI_PROJECT_PATH", "group/project")
	t.Setenv("CI_COMMIT_REF_NAME", "main")
	cmd := newPollCmd()
	cmd.SetArgs([]string{"--forge", "gitlab", "--project", "group/project", "--mode", "bogus", "--fullsend-dir", t.TempDir()})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "invalid poll mode") {
		t.Fatalf("expected mode validation error, got: %v", err)
	}
}

func TestPollCmd_GitLabModeFromEnv(t *testing.T) {
	clearPollEnv(t)
	t.Setenv(forge.SecretGitLabPollerToken, "tok")
	t.Setenv("CI_PROJECT_PATH", "group/project")
	t.Setenv("CI_COMMIT_REF_NAME", "main")
	t.Setenv(forge.VarPollMode, "invalid")
	cmd := newPollCmd()
	cmd.SetArgs([]string{"--forge", "gitlab", "--project", "group/project", "--fullsend-dir", t.TempDir()})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "invalid poll mode") {
		t.Fatalf("expected mode validation error from env, got: %v", err)
	}
}

func TestPollCmd_JiraPollInvalidArgs(t *testing.T) {
	clearPollEnv(t)
	cmd := newPollCmd()
	cmd.SetArgs([]string{"--input-driver", "jira-poll", "--fullsend-dir", t.TempDir()})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "requires tracker.jira") {
		t.Fatalf("expected tracker.jira config error, got: %v", err)
	}
}

func TestPollCmd_JiraPollRemovedFlag(t *testing.T) {
	clearPollEnv(t)
	cmd := newPollCmd()
	cmd.SetArgs([]string{
		"--input-driver", "jira-poll",
		"--jira-url", "https://acme.atlassian.net",
		"--fullsend-dir", writeJiraPollConfig(t, enabledJiraPollConfig),
	})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--jira-url no longer supported")
}

func TestPollCmd_JiraPollMissingToken(t *testing.T) {
	clearPollEnv(t)
	// Legacy credential variables are not a fallback.
	t.Setenv("JIRA_TOKEN", "legacy-token")
	t.Setenv("JIRA_USER_EMAIL", "bot@example.com")
	cmd := newPollCmd()
	cmd.SetArgs([]string{
		"--input-driver", "jira-poll",
		"--target-repo", "acme/widget",
		"--output", filepath.Join(t.TempDir(), "dispatches.json"),
		"--fullsend-dir", writeJiraPollConfig(t, enabledJiraPollConfig),
	})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create Jira client")
	assert.Contains(t, err.Error(), "FULLSEND_JIRA_TOKEN is required")
}

// --- gitlab-webhook input driver ---

// webhookPayloadFile writes a webhook body to a temp file and points
// TRIGGER_PAYLOAD at it, as GitLab's file-type variable does.
func webhookPayloadFile(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "payload.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRIGGER_PAYLOAD", path)
}

func runWebhookCmd(t *testing.T, extraArgs ...string) error {
	t.Helper()
	cmd := newPollCmd()
	cmd.SetArgs(append([]string{"--input-driver", "gitlab-webhook", "--fullsend-dir", t.TempDir()}, extraArgs...))
	return cmd.Execute()
}

func TestPollCmd_GitLabWebhookPreflight(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T)
		args    []string
		wantErr string
	}{
		{
			name:    "missing poller token",
			args:    []string{"--project", "group/project"},
			wantErr: forge.SecretGitLabPollerToken,
		},
		{
			name: "missing project ignores CI_PROJECT_PATH",
			setup: func(t *testing.T) {
				t.Setenv(forge.SecretGitLabPollerToken, "tok")
				t.Setenv("CI_PROJECT_PATH", "overridden/project")
			},
			wantErr: "--project is required",
		},
		{
			name: "missing ref",
			setup: func(t *testing.T) {
				t.Setenv(forge.SecretGitLabPollerToken, "tok")
			},
			args:    []string{"--project", "group/project"},
			wantErr: "CI_COMMIT_REF_NAME or CI_DEFAULT_BRANCH",
		},
		{
			name: "missing TRIGGER_PAYLOAD",
			setup: func(t *testing.T) {
				t.Setenv(forge.SecretGitLabPollerToken, "tok")
				t.Setenv("CI_DEFAULT_BRANCH", "main")
			},
			args:    []string{"--project", "group/project"},
			wantErr: "TRIGGER_PAYLOAD is required",
		},
		{
			name: "symlinked TRIGGER_PAYLOAD",
			setup: func(t *testing.T) {
				t.Setenv(forge.SecretGitLabPollerToken, "tok")
				t.Setenv("CI_COMMIT_REF_NAME", "main")
				dir := t.TempDir()
				target := filepath.Join(dir, "real.json")
				if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(dir, "link.json")
				if err := os.Symlink(target, link); err != nil {
					t.Skipf("symlinks unsupported: %v", err)
				}
				t.Setenv("TRIGGER_PAYLOAD", link)
			},
			args:    []string{"--project", "group/project"},
			wantErr: "not a regular file",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearPollEnv(t)
			if tt.setup != nil {
				tt.setup(t)
			}
			err := runWebhookCmd(t, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestPollCmd_GitLabWebhookDispatchPath drives the driver through client
// construction, bot-user resolution and routing into RunWebhook, against
// a fake GitLab API that knows the bot user but none of the payload's
// resources, so the build fails closed before any dispatch.
func TestPollCmd_GitLabWebhookDispatchPath(t *testing.T) {
	var pipelineCalls, userCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v4/user":
			userCalls++
			if r.Header.Get("PRIVATE-TOKEN") != "poller-tok" && r.Header.Get("Authorization") != "Bearer poller-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":100,"username":"fullsend-bot"}`))
		case strings.HasSuffix(r.URL.Path, "/pipeline"):
			pipelineCalls++
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	clearPollEnv(t)
	t.Setenv(forge.SecretGitLabPollerToken, "poller-tok")
	t.Setenv("CI_COMMIT_REF_NAME", "main")
	t.Setenv("FULLSEND_DISPATCH_SECRET", "secret")
	webhookPayloadFile(t, `{"object_kind":"note","user":{"id":42},"object_attributes":{"id":12,"action":"create","noteable_type":"Issue"},"issue":{"iid":4}}`)

	err := runWebhookCmd(t, "--project", "group/project", "--gitlab-url", srv.URL)
	if err == nil || !strings.Contains(err.Error(), "build webhook events") {
		t.Fatalf("err = %v, want fail-closed build error", err)
	}
	if userCalls == 0 {
		t.Error("mock GitLab /api/v4/user handler was never invoked; bot-user resolution was not exercised")
	}
	if pipelineCalls != 0 {
		t.Errorf("pipeline calls = %d, want 0", pipelineCalls)
	}
}

func TestPollCmd_GitLabWebhookAuthFailure(t *testing.T) {
	var handlerCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		handlerCalls++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	clearPollEnv(t)
	t.Setenv(forge.SecretGitLabPollerToken, "bad-tok")
	t.Setenv("CI_COMMIT_REF_NAME", "main")
	webhookPayloadFile(t, `{}`)

	err := runWebhookCmd(t, "--project", "group/project", "--gitlab-url", srv.URL)
	if err == nil || !strings.Contains(err.Error(), "resolve bot user ID") {
		t.Fatalf("err = %v, want bot user resolution error", err)
	}
	if handlerCalls == 0 {
		t.Error("mock GitLab handler was never invoked; the 401 path was not exercised")
	}
}

func TestGitLabChildDispatchJobToken(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(key string) string { return vars[key] }
	}

	t.Run("unset keeps the Poller API route", func(t *testing.T) {
		token, err := gitlabChildDispatchJobToken(env(map[string]string{"CI_JOB_TOKEN": "job-token-value"}))
		require.NoError(t, err)
		assert.Empty(t, token)
	})

	t.Run("api keeps the Poller API route", func(t *testing.T) {
		token, err := gitlabChildDispatchJobToken(env(map[string]string{
			forge.VarGitLabDispatchRoute: forge.GitLabDispatchRouteAPI,
			"CI_JOB_TOKEN":               "job-token-value",
		}))
		require.NoError(t, err)
		assert.Empty(t, token)
	})

	t.Run("child-pipeline returns the job token", func(t *testing.T) {
		token, err := gitlabChildDispatchJobToken(env(map[string]string{
			forge.VarGitLabDispatchRoute: forge.GitLabDispatchRouteChildPipeline,
			"CI_JOB_TOKEN":               "job-token-value",
		}))
		require.NoError(t, err)
		assert.Equal(t, "job-token-value", token)
	})

	t.Run("child-pipeline without a job token fails closed", func(t *testing.T) {
		_, err := gitlabChildDispatchJobToken(env(map[string]string{
			forge.VarGitLabDispatchRoute: forge.GitLabDispatchRouteChildPipeline,
		}))
		require.ErrorContains(t, err, "requires CI_JOB_TOKEN")
	})

	t.Run("unrecognized route fails closed", func(t *testing.T) {
		_, err := gitlabChildDispatchJobToken(env(map[string]string{
			forge.VarGitLabDispatchRoute: "trigger",
			"CI_JOB_TOKEN":               "job-token-value",
		}))
		require.ErrorContains(t, err, "not a recognized dispatch route")
		assert.NotContains(t, err.Error(), "job-token-value")
	})
}

func TestGitLabAnalystUserID(t *testing.T) {
	env := func(v string) func(string) string {
		return func(key string) string {
			if key == forge.VarGitLabAnalystUserID {
				return v
			}
			return ""
		}
	}

	id, err := gitlabAnalystUserID(env(""))
	require.NoError(t, err)
	assert.Zero(t, id, "unset must match no author")

	id, err = gitlabAnalystUserID(env("55"))
	require.NoError(t, err)
	assert.Equal(t, 55, id)

	for _, bad := range []string{"0", "-3", "abc", "5 "} {
		_, err := gitlabAnalystUserID(env(bad))
		require.ErrorContains(t, err, forge.VarGitLabAnalystUserID, "value %q", bad)
	}
}

// TestGitLabCoderUserID pins the Coder-ID reader (#7421): unset matches no
// author, a valid ID parses, and a malformed value errors. The unset case
// must log the one-time rollout warning — the signal operators watch for a
// job script that predates the Coder ID export — and the set and malformed
// cases must not.
func TestGitLabCoderUserID(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	env := func(v string) func(string) string {
		return func(key string) string {
			if key == forge.VarGitLabCoderUserID {
				return v
			}
			return ""
		}
	}

	id, err := gitlabCoderUserID(env(""))
	require.NoError(t, err)
	assert.Zero(t, id, "unset must match no author")
	assert.Contains(t, buf.String(), forge.VarGitLabCoderUserID+" is unset",
		"an unset value must warn that no MR author classifies as the coder")

	buf.Reset()
	id, err = gitlabCoderUserID(env("66"))
	require.NoError(t, err)
	assert.Equal(t, 66, id)
	assert.NotContains(t, buf.String(), forge.VarGitLabCoderUserID+" is unset",
		"a set value must not warn")

	buf.Reset()
	for _, bad := range []string{"0", "-3", "abc", "6 "} {
		_, err := gitlabCoderUserID(env(bad))
		require.ErrorContains(t, err, forge.VarGitLabCoderUserID, "value %q", bad)
	}
	assert.NotContains(t, buf.String(), forge.VarGitLabCoderUserID+" is unset",
		"a malformed value must not warn")
}

// TestPollCmd_GitLabMalformedCoderUserID covers both GitLab entry paths
// wiring the Coder ID (#7421): a malformed value fails before any event
// is routed instead of silently disabling the coder's label-free
// exemption.
func TestPollCmd_GitLabMalformedCoderUserID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/user" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":100,"username":"fullsend-poller"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	t.Run("cron poll", func(t *testing.T) {
		clearPollEnv(t)
		t.Setenv(forge.SecretGitLabPollerToken, "poller-tok")
		t.Setenv("CI_COMMIT_REF_NAME", "main")
		t.Setenv(forge.VarGitLabCoderUserID, "not-a-number")
		cmd := newPollCmd()
		cmd.SetArgs([]string{"--forge", "gitlab", "--project", "group/project", "--gitlab-url", srv.URL, "--fullsend-dir", t.TempDir()})
		require.ErrorContains(t, cmd.Execute(), forge.VarGitLabCoderUserID)
	})

	t.Run("webhook", func(t *testing.T) {
		clearPollEnv(t)
		t.Setenv(forge.SecretGitLabPollerToken, "poller-tok")
		t.Setenv("CI_COMMIT_REF_NAME", "main")
		t.Setenv(forge.VarGitLabCoderUserID, "not-a-number")
		webhookPayloadFile(t, `{}`)
		require.ErrorContains(t, runWebhookCmd(t, "--project", "group/project", "--gitlab-url", srv.URL), forge.VarGitLabCoderUserID)
	})
}

// TestPollCmd_GitLabMalformedAnalystUserID covers both GitLab entry paths
// wiring the Analyst ID (#8807): a malformed value fails before any event
// is routed instead of silently disabling the Analyst marker.
func TestPollCmd_GitLabMalformedAnalystUserID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/user" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":100,"username":"fullsend-poller"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	t.Run("cron poll", func(t *testing.T) {
		clearPollEnv(t)
		t.Setenv(forge.SecretGitLabPollerToken, "poller-tok")
		t.Setenv("CI_COMMIT_REF_NAME", "main")
		t.Setenv(forge.VarGitLabAnalystUserID, "not-a-number")
		cmd := newPollCmd()
		cmd.SetArgs([]string{"--forge", "gitlab", "--project", "group/project", "--gitlab-url", srv.URL, "--fullsend-dir", t.TempDir()})
		require.ErrorContains(t, cmd.Execute(), forge.VarGitLabAnalystUserID)
	})

	t.Run("webhook", func(t *testing.T) {
		clearPollEnv(t)
		t.Setenv(forge.SecretGitLabPollerToken, "poller-tok")
		t.Setenv("CI_COMMIT_REF_NAME", "main")
		t.Setenv(forge.VarGitLabAnalystUserID, "not-a-number")
		webhookPayloadFile(t, `{}`)
		require.ErrorContains(t, runWebhookCmd(t, "--project", "group/project", "--gitlab-url", srv.URL), forge.VarGitLabAnalystUserID)
	})
}

func TestCELMatcher_PerHarnessRoleThreshold(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "normative", "normalized-event", "v1", "examples", "issue-opened.json"))
	require.NoError(t, err)

	trigger := `event.entity.kind == "work_item" && event.transition.kind == "opened"`
	m := &celMatcher{Matcher: &jiradispatch.Matcher{Candidates: []harnessdispatch.TriggeredHarness{
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: trigger}},
		{Name: "code", Harness: &harness.Harness{Role: "coder", Trigger: trigger}},
	}}}

	tests := []struct {
		name      string
		actorRole normevent.ActorRole
		want      []string
	}{
		{name: "triage actor gets observation only", actorRole: normevent.RoleTriage, want: []string{"triage"}},
		{name: "write actor gets both", actorRole: normevent.RoleWrite, want: []string{"triage", "code"}},
		{name: "read actor gets neither", actorRole: normevent.RoleRead},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev, err := normevent.ParseJSON(data)
			require.NoError(t, err)
			ev.Actor.Role = tc.actorRole

			records, err := m.Match(t.Context(), ev)
			require.NoError(t, err)
			var got []string
			for _, r := range records {
				got = append(got, r.Agent)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// jiraLabelAddedEvent returns the Jira poll adapter's label-added example
// (jira-label-added.json) with label as the added label, both in the
// transition and in the work item's labels, and role as the actor's role.
func jiraLabelAddedEvent(t *testing.T, label string, role normevent.ActorRole) *normevent.Event {
	t.Helper()
	ev := loadExampleEvent(t, "jira-label-added.json")
	i := slices.Index(ev.State.Labels, ev.Transition.Label.Name)
	require.GreaterOrEqual(t, i, 0, "the example's labels include the added label")
	ev.State.Labels[i] = label
	ev.Transition.Label.Name = label
	ev.Actor.Role = role
	return ev
}

func TestJiraLabelAddedEvent_IsValid(t *testing.T) {
	// The poller skips an event that fails validation before the matcher
	// sees it, so the label-added events these tests match must be valid.
	for _, role := range []normevent.ActorRole{normevent.RoleNone, normevent.RoleTriage, normevent.RoleWrite} {
		ev := jiraLabelAddedEvent(t, "ready-to-code", role)
		require.NoError(t, ev.Validate(), role)
		assert.Equal(t, role, ev.Actor.Role)
		assert.Equal(t, "ready-to-code", ev.Transition.Label.Name)
		assert.Contains(t, ev.State.Labels, "ready-to-code")
	}
}

func TestCELMatcher_JiraLabelRule(t *testing.T) {
	trigger := `event.source.system == "jira" && event.transition.kind == "label_changed"`
	candidates := []harnessdispatch.TriggeredHarness{
		{Name: "triage", Harness: &harness.Harness{Role: "triage", Trigger: trigger}},
		{Name: "code", Harness: &harness.Harness{Role: "coder", Trigger: trigger}},
	}
	agents := func(m *celMatcher, ev *normevent.Event) []string {
		records, err := m.Match(t.Context(), ev)
		require.NoError(t, err)
		var got []string
		for _, r := range records {
			got = append(got, r.Agent)
		}
		return got
	}

	noEntry := &celMatcher{Matcher: &jiradispatch.Matcher{Candidates: candidates}}
	assert.Empty(t, agents(noEntry, jiraLabelAddedEvent(t, "ready-to-code", normevent.RoleNone)),
		"no jira entry: the role threshold applies")
	assert.Equal(t, []string{"triage"}, agents(noEntry, jiraLabelAddedEvent(t, "ready-to-code", normevent.RoleTriage)))
	assert.Equal(t, []string{"triage", "code"}, agents(noEntry, jiraLabelAddedEvent(t, "ready-to-code", normevent.RoleWrite)))

	editors := &celMatcher{Matcher: &jiradispatch.Matcher{Candidates: candidates}, jiraAuth: &config.AuthorizationProvider{Provider: config.AuthProviderJira}}
	assert.Equal(t, []string{"triage", "code"}, agents(editors, jiraLabelAddedEvent(t, "ready-to-code", normevent.RoleNone)),
		"jira entry with labels: jira_editors (default): any label author dispatches")

	for _, labels := range []string{config.JiraLabelsAllowlist, config.JiraLabelsProjectRoles} {
		m := &celMatcher{Matcher: &jiradispatch.Matcher{Candidates: candidates}, jiraAuth: &config.AuthorizationProvider{Provider: config.AuthProviderJira, Labels: labels}}
		assert.Empty(t, agents(m, jiraLabelAddedEvent(t, "ready-to-code", normevent.RoleNone)), labels)
		assert.Equal(t, []string{"triage"}, agents(m, jiraLabelAddedEvent(t, "ready-to-code", normevent.RoleTriage)), labels)
	}
}

func TestNewCELMatcher_LoadsJiraAuthorization(t *testing.T) {
	stubJiraBuiltins(t, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`version: "1"
authorization:
  - provider: jira
    write:
      groups: [devs]
    triage:
      accounts: [acct]
    labels: allowlist
`), 0o644))

	m, err := newCELMatcher(context.Background(), dir)
	require.NoError(t, err)
	require.NotNil(t, m.jiraAuth)
	assert.False(t, m.Auth.JiraLabelsByEditPermission)
	assert.Equal(t, jirapoll.Authorization{
		Configured:      true,
		Write:           jirapoll.ActorList{Groups: []string{"devs"}},
		Triage:          jirapoll.ActorList{Accounts: []string{"acct"}},
		ListsConfigured: true,
		Labels:          config.JiraLabelsAllowlist,
	}, jiraPollAuthorization(m.jiraAuth, noJiraEnv))

	// Kill switch keeps the provider so the poller's role resolution is
	// configured consistently.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`version: "1"
kill_switch: true
authorization:
  - provider: jira
`), 0o644))
	m, err = newCELMatcher(context.Background(), dir)
	require.NoError(t, err)
	require.NotNil(t, m.jiraAuth)
	assert.True(t, m.Auth.JiraLabelsByEditPermission)
	assert.Equal(t, jirapoll.Authorization{Configured: true, Labels: config.JiraLabelsEditors}, jiraPollAuthorization(m.jiraAuth, noJiraEnv))

	// An invalid labels value fails config loading.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`version: "1"
authorization:
  - provider: jira
    labels: anyone
`), 0o644))
	_, err = newCELMatcher(context.Background(), dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid labels")
}

// noJiraEnv is a getenv that sets no variable.
func noJiraEnv(string) string { return "" }

func TestJiraPollOptions_ForwardsAuthorization(t *testing.T) {
	stubJiraBuiltins(t, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`version: "1"
authorization:
  - provider: jira
    write:
      groups: [devs]
    triage:
      accounts: [acct]
    labels: allowlist
`), 0o644))
	m, err := newCELMatcher(context.Background(), dir)
	require.NoError(t, err)

	args := jiraPollArgs{
		jira:       jiraPollSettings{baseURL: "https://jira.example.com", apiURL: config.DefaultJiraAPIURL, projects: []string{"PROJ"}, query: `labels = "fullsend"`, enabled: true},
		targetRepo: "group/sub/repo", outputPath: "out.json", fullsendDir: dir,
	}
	opts := jiraPollOptions(args, m, noJiraEnv)
	assert.Equal(t, jirapoll.Options{
		TargetRepo:   "group/sub/repo",
		JiraBaseURL:  "https://jira.example.com",
		JiraProjects: []string{"PROJ"},
		JQL:          `labels = "fullsend"`,
		OutputPath:   "out.json",
		Authorization: jirapoll.Authorization{
			Configured:      true,
			Write:           jirapoll.ActorList{Groups: []string{"devs"}},
			Triage:          jirapoll.ActorList{Accounts: []string{"acct"}},
			ListsConfigured: true,
			Labels:          config.JiraLabelsAllowlist,
		},
	}, opts)
	assert.True(t, opts.Authorization.HasLists(), "the lists must be authoritative on every target forge")

	// The GitLab entry point layers its target on the shared options, so
	// the authorization the matcher loaded is still there afterwards.
	opts.TargetForge = jirapoll.TargetForgeGitLab
	opts.GitLabURL = "https://gitlab.example.com"
	assert.True(t, opts.Authorization.Configured)
	assert.Equal(t, jirapoll.ActorList{Groups: []string{"devs"}}, opts.Authorization.Write)

	// Lists read from the environment convert to the same authorization.
	// An unset variable leaves its list empty, which denies everyone, and
	// logs a warning that names the variable.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`version: "1"
authorization:
  - provider: jira
    write:
      groups_from: WRITE_GROUPS
    triage:
      accounts_from: TRIAGE_ACCOUNTS
    labels: allowlist
`), 0o644))
	m, err = newCELMatcher(context.Background(), dir)
	require.NoError(t, err)
	var logs bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevOut) })
	env := map[string]string{"WRITE_GROUPS": "devs", "TRIAGE_ACCOUNTS": "acct"}
	assert.Equal(t, opts.Authorization, jiraPollOptions(args, m, func(k string) string { return env[k] }).Authorization)
	assert.Empty(t, logs.String())
	assert.Equal(t, jirapoll.Authorization{Configured: true, ListsConfigured: true, Labels: config.JiraLabelsAllowlist},
		jiraPollOptions(args, m, noJiraEnv).Authorization)
	assert.Contains(t, logs.String(), "write.groups_from: WRITE_GROUPS is unset or empty")
	assert.Contains(t, logs.String(), "triage.accounts_from: TRIAGE_ACCOUNTS is unset or empty")

	// With no jira entry both forges get the zero value: project roles for
	// every event but a comment.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`version: "1"
`), 0o644))
	m, err = newCELMatcher(context.Background(), dir)
	require.NoError(t, err)
	assert.Equal(t, jirapoll.Authorization{}, jiraPollOptions(args, m, noJiraEnv).Authorization)
}

func TestNewCELMatcher_RejectsInvalidAuthorization(t *testing.T) {
	stubJiraBuiltins(t, nil)
	tests := map[string]struct {
		yaml    string
		wantErr string
	}{
		"misspelled provider": {
			yaml:    "version: \"1\"\nauthorization:\n  - provider: jria\n    labels: allowlist\n",
			wantErr: "invalid provider",
		},
		"duplicate jira provider": {
			yaml:    "version: \"1\"\nauthorization:\n  - provider: jira\n  - provider: jira\n    labels: allowlist\n",
			wantErr: "duplicate provider",
		},
		"jira-only field on another provider": {
			yaml:    "version: \"1\"\nauthorization:\n  - provider: owners_file\n    labels: allowlist\n",
			wantErr: "only valid for provider",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(tt.yaml), 0o644))
			_, err := newCELMatcher(context.Background(), dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestJiraPollAuthorization_EmptyListsStayConfigured(t *testing.T) {
	// A write: or triage: key keeps the lists authoritative even with no
	// entries; omitting both leaves them unconfigured.
	got := jiraPollAuthorization(&config.AuthorizationProvider{
		Provider: config.AuthProviderJira,
		Write:    &config.JiraActorList{},
	}, noJiraEnv)
	assert.True(t, got.ListsConfigured)
	assert.True(t, got.HasLists())
	assert.False(t, jiraPollAuthorization(&config.AuthorizationProvider{Provider: config.AuthProviderJira}, noJiraEnv).HasLists())
}

func TestNewCELMatcher_NullListKeysStayConfigured(t *testing.T) {
	stubJiraBuiltins(t, nil)
	for name, key := range map[string]string{
		"bare write":   "write:",
		"null write":   "write: null",
		"null triage":  "triage: null",
		"tilde triage": "triage: ~",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			yamlText := "version: \"1\"\nauthorization:\n  - provider: jira\n    " + key + "\n    labels: allowlist\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlText), 0o644))
			m, err := newCELMatcher(context.Background(), dir)
			require.NoError(t, err)
			require.NotNil(t, m.jiraAuth)
			got := jiraPollAuthorization(m.jiraAuth, noJiraEnv)
			assert.True(t, got.ListsConfigured)
			assert.True(t, got.HasLists())
		})
	}
}

func TestNewCELMatcher_RejectsAliasedMisspelledJiraKey(t *testing.T) {
	stubJiraBuiltins(t, nil)
	dir := t.TempDir()
	yamlText := "version: \"1\"\njira_provider: &jp jira\nauthorization:\n  - provider: *jp\n    lables: allowlist\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlText), 0o644))
	_, err := newCELMatcher(context.Background(), dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown field "lables"`)
}

func TestJiraPollAuthorization_NilProvider(t *testing.T) {
	assert.Equal(t, jirapoll.Authorization{}, jiraPollAuthorization(nil, noJiraEnv))
	assert.False(t, jiraAuthOptions(nil).JiraLabelsByEditPermission)
}

func TestGitLabFixBotIterationCap(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		harness string // local harness file name under harness/, if any
		want    int
		wantWhy string
	}{
		{name: "no config uses the default cap", want: 0},
		{name: "model override keeps the default cap", config: "agents:\n  - name: fix\n    model: opus\n", want: 0},
		{name: "unrelated agent source keeps the default cap", config: "agents:\n  - source: harness/lint.yaml\n", want: 0},
		{name: "local fix.yaml disables", harness: "fix.yaml", want: -1, wantWhy: "harness/fix.yaml"},
		{name: "local fix.yml disables", harness: "fix.yml", want: -1, wantWhy: "harness/fix.yml"},
		{name: "fix source disables", config: "agents:\n  - name: fix\n    source: harness/my-fix.yaml\n", want: -1, wantWhy: "config.yaml"},
		{name: "fix harness block disables", config: "agents:\n  - name: fix\n    harness:\n      timeout_minutes: 30\n", want: -1, wantWhy: "config.yaml"},
		{name: "unreadable config disables", config: "agents: [\n", want: -1, wantWhy: "config could not be loaded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(tt.config), 0o644))
			}
			if tt.harness != "" {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", tt.harness), []byte("agent: agents/fix.md\n"), 0o644))
			}
			got, why := gitlabFixBotIterationCap(dir)
			assert.Equal(t, tt.want, got)
			if tt.wantWhy == "" {
				assert.Empty(t, why)
			} else {
				assert.Contains(t, why, tt.wantWhy)
			}
		})
	}
}

func TestLogGitLabFixBotIterationCap(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	assert.Equal(t, 0, logGitLabFixBotIterationCap(t.TempDir()))
	assert.Empty(t, buf.String())

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "fix.yaml"), []byte("agent: agents/fix.md\n"), 0o644))
	assert.Equal(t, -1, logGitLabFixBotIterationCap(dir))
	assert.Contains(t, buf.String(), "not checked before dispatch")
}
