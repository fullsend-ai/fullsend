package scaffold

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// Webhook dispatcher scaffold (ADR 0125, #7771): a GitLab native "use a
// webhook" pipeline trigger starts a source=trigger pipeline that runs only
// the dispatcher job, which hands the native TRIGGER_PAYLOAD file to the
// gitlab-webhook input driver.

const (
	gitlabDispatcherTemplatePath     = ".gitlab/ci/fullsend-dispatcher.yml"
	gitlabRunDispatcherJobScriptPath = ".gitlab/ci/scripts/run-dispatcher-job.sh"
	gitlabDispatcherJobName          = "fullsend webhook dispatcher"
	gitlabTriggerAdmitWorkflowRuleIf = `$CI_PIPELINE_SOURCE == "trigger" && $CI_COMMIT_REF_PROTECTED == "true" && $CI_COMMIT_REF_NAME == $CI_DEFAULT_BRANCH`
	gitlabDebugTraceDenyIf           = `$CI_DEBUG_TRACE =~ /^(1|t|true)$/i`
)

type gitlabCIRule struct {
	If   string `yaml:"if"`
	When string `yaml:"when"`
}

// gitlabLastYAMLDocument decodes the final YAML document of a scaffold file
// (the body after any spec:inputs header document) into out.
func gitlabLastYAMLDocument(t *testing.T, path string, out any) {
	t.Helper()
	dec := yaml.NewDecoder(strings.NewReader(gitlabPerRepoText(t, path)))
	var last yaml.Node
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); err != nil {
			break
		}
		last = doc
	}
	require.NotZero(t, last.Kind, "%s has no YAML document", path)
	require.NoError(t, last.Decode(out), "decoding %s", path)
}

func TestGitLabDispatcherJobContent(t *testing.T) {
	var doc map[string]struct {
		Stage        string         `yaml:"stage"`
		Tags         string         `yaml:"tags"`
		Rules        []gitlabCIRule `yaml:"rules"`
		BeforeScript []string       `yaml:"before_script"`
		Script       []string       `yaml:"script"`
		Trigger      any            `yaml:"trigger"`
	}
	gitlabLastYAMLDocument(t, gitlabDispatcherTemplatePath, &doc)
	require.Len(t, doc, 1, "the dispatcher template defines exactly one job")
	job, ok := doc[gitlabDispatcherJobName]
	require.True(t, ok, "missing %q job", gitlabDispatcherJobName)

	assert.Equal(t, "dispatch", job.Stage)
	assert.Equal(t, "__CONTROL_RUNNER_TAGS__", job.Tags,
		"the dispatcher holds the poller credential and must run on control-plane runners")
	assert.Nil(t, job.Trigger, "the dispatcher must not launch agents through a bridge job")

	require.Len(t, job.Rules, 2)
	assert.Equal(t, gitlabDebugTraceDenyIf, job.Rules[0].If, "debug-trace deny must come first")
	assert.Equal(t, "never", job.Rules[0].When)
	admit := job.Rules[1].If
	assert.Empty(t, job.Rules[1].When)
	assert.Contains(t, admit, `$CI_PIPELINE_SOURCE == "trigger"`)
	assert.Contains(t, admit, `$CI_COMMIT_REF_PROTECTED == "true"`)
	assert.Contains(t, admit, `$CI_COMMIT_REF_NAME == $CI_DEFAULT_BRANCH`)
	assert.Contains(t, admit, `$CI_DEBUG_TRACE !~ /^(1|t|true)$/i`)
	assert.NotContains(t, admit, `"schedule"`, "trigger-only allowlist")
	assert.NotContains(t, admit, `"api"`, "trigger-only allowlist")

	// The CLI install runs inside run-dispatcher-job.sh, after its
	// never-routed early exit (#10174), not in before_script.
	assert.Equal(t, []string{
		"unset " + forge.SecretTraceSigningKey,
	}, job.BeforeScript)
	assert.Equal(t, []string{`. "${CI_PROJECT_DIR:-.}/` + gitlabRunDispatcherJobScriptPath + `"`}, job.Script)
}

func TestGitLabDispatcherScriptContent(t *testing.T) {
	s := gitlabPerRepoText(t, gitlabRunDispatcherJobScriptPath)

	debugIdx := strings.Index(s, `case "${CI_DEBUG_TRACE:-}" in`)
	unsetTriggerIdx := strings.Index(s, "\nunset FULLSEND_TRIGGER_TOKEN ")
	noopIdx := strings.Index(s, `_fs_noop=$(jq -r -s --arg bot_ids "${FULLSEND_GITLAB_BOT_USER_IDS:-}" "${_fs_noop_filter}" "${TRIGGER_PAYLOAD}"`)
	installIdx := strings.Index(s, `. "${CI_PROJECT_DIR:-.}/`+gitlabInstallCLIScriptPath+`"`)
	pinIdx := strings.Index(s, gitlabPinCIJobIdentityScriptPath)
	tokenIdx := strings.Index(s, "select-gitlab-role-token.sh")
	pollIdx := strings.Index(s, "\nfullsend poll \\\n")
	require.NotEqual(t, -1, debugIdx)
	require.NotEqual(t, -1, unsetTriggerIdx)
	require.NotEqual(t, -1, noopIdx)
	require.NotEqual(t, -1, installIdx)
	require.NotEqual(t, -1, pinIdx)
	require.NotEqual(t, -1, tokenIdx)
	require.NotEqual(t, -1, pollIdx)
	assert.Less(t, debugIdx, noopIdx, "debug-trace guard must run before the never-routed early exit")
	assert.Less(t, unsetTriggerIdx, installIdx, "webhook credentials must be cleared before the CLI install")
	assert.Less(t, noopIdx, installIdx, "never-routed events must exit before the CLI install (#10174)")
	assert.Less(t, installIdx, pinIdx, "the CLI install (CA trust) must run before the identity pin")
	assert.Less(t, debugIdx, pinIdx, "debug-trace guard must run before the identity pin")
	assert.Less(t, pinIdx, tokenIdx, "identity must be pinned before any credential is selected")
	assert.Less(t, tokenIdx, pollIdx)

	assert.Contains(t, s, "FULLSEND_ADMIT_SOURCE=trigger")
	assert.Contains(t, s, "FULLSEND_JOB_KIND=poller")
	routeIdx := strings.Index(s, "\nfullsend_select_gitlab_dispatch_route\n")
	require.NotEqual(t, -1, routeIdx, "the dispatcher must select the agent dispatch route (#8438)")
	assert.Less(t, tokenIdx, routeIdx, "the route is selected after the Poller credential, which may re-read the creator")
	assert.Less(t, routeIdx, pollIdx)
	assert.Contains(t, s, "--input-driver gitlab-webhook")
	assert.Contains(t, s, `--project "${FULLSEND_PINNED_PROJECT_PATH}"`)
	assert.Contains(t, s, `--gitlab-url "${FULLSEND_PINNED_GITLAB_URL}"`)
	assert.Contains(t, s, "export TRIGGER_PAYLOAD")

	// The payload is untrusted: never read or evaluated by the shell.
	assert.NotContains(t, s, `cat "${TRIGGER_PAYLOAD}"`)
	assert.NotContains(t, s, `$(< "${TRIGGER_PAYLOAD}")`)
	// Agent launch goes through typed pipeline inputs, never pipeline
	// variables or the trigger-token API.
	assert.NotContains(t, s, "variables[")
	assert.NotContains(t, s, "/trigger/pipeline")
	assert.NotContains(t, s, "curl ")
}

func TestGitLabPipelineWrapperSourceSeparation(t *testing.T) {
	var wrapper struct {
		Include []struct {
			Local  string         `yaml:"local"`
			Inputs map[string]any `yaml:"inputs"`
			Rules  []gitlabCIRule `yaml:"rules"`
		} `yaml:"include"`
		Stages []string `yaml:"stages"`
	}
	gitlabLastYAMLDocument(t, ".gitlab/ci/fullsend-pipeline.yml", &wrapper)

	// Each include admits a disjoint set of sources, one admit rule per
	// source. The agent template admits api (Poller pipelines API) and
	// pipeline (CI_JOB_TOKEN child dispatch, #8438).
	want := map[string][]string{
		".gitlab/ci/fullsend-poll.yml":  {"schedule"},
		gitlabDispatcherTemplatePath:    {"trigger"},
		".gitlab/ci/fullsend-agent.yml": {"api", "pipeline"},
	}
	sources := []string{"schedule", "trigger", "api", "pipeline"}
	seen := map[string]bool{}
	for _, inc := range wrapper.Include {
		admitted, ok := want[inc.Local]
		require.True(t, ok, "unexpected include %s", inc.Local)
		seen[inc.Local] = true

		require.Len(t, inc.Rules, 1+len(admitted), inc.Local)
		assert.Equal(t, gitlabDebugTraceDenyIf, inc.Rules[0].If, "%s: debug-trace deny must come first", inc.Local)
		assert.Equal(t, "never", inc.Rules[0].When, inc.Local)
		for i, source := range admitted {
			admit := inc.Rules[1+i].If
			assert.Empty(t, inc.Rules[1+i].When, inc.Local)
			assert.Contains(t, admit, `$CI_PIPELINE_SOURCE == "`+source+`"`, inc.Local)
			for _, other := range sources {
				if other != source {
					assert.NotContains(t, admit, `"`+other+`"`, "%s rule %d must admit only %s pipelines", inc.Local, 1+i, source)
				}
			}
		}
	}
	assert.Len(t, seen, len(want), "wrapper must include poll, dispatcher, and agent templates")

	for _, inc := range wrapper.Include {
		if inc.Local == gitlabDispatcherTemplatePath {
			assert.Empty(t, inc.Inputs,
				"the dispatcher reads TRIGGER_PAYLOAD; no dispatch inputs are forwarded to it")
		}
	}
	assert.Equal(t, []string{"dispatch", "poll", "agent"}, wrapper.Stages)
}

func TestGitLabRootCIAdmitsTriggerWithoutWideningInputs(t *testing.T) {
	path := ".gitlab-ci.yml"
	dec := yaml.NewDecoder(strings.NewReader(gitlabPerRepoText(t, path)))
	var header struct {
		Spec struct {
			Inputs yaml.Node `yaml:"inputs"`
		} `yaml:"spec"`
	}
	require.NoError(t, dec.Decode(&header))
	// ADR 0131: 11 scalars + event_payload_chunk_00..08 — the webhook
	// payload rides TRIGGER_PAYLOAD, never extra pipeline inputs.
	assert.Equal(t, 20*2, len(header.Spec.Inputs.Content), "root must keep exactly 20 pipeline inputs")

	var root struct {
		Workflow struct {
			Rules []gitlabCIRule `yaml:"rules"`
		} `yaml:"workflow"`
	}
	require.NoError(t, dec.Decode(&root))
	rules := root.Workflow.Rules
	require.NotEmpty(t, rules)
	assert.Equal(t, gitlabDebugTraceDenyIf, rules[0].If, "debug-trace deny must be the first workflow rule")
	assert.Equal(t, "never", rules[0].When)

	var triggerRules int
	for _, r := range rules[1:] {
		if strings.Contains(r.If, `"trigger"`) {
			triggerRules++
			assert.Equal(t, gitlabTriggerAdmitWorkflowRuleIf, r.If)
			assert.Empty(t, r.When)
		}
	}
	assert.Equal(t, 1, triggerRules, "exactly one trigger admit rule")
}

func TestCollectGitLabPerRepoInstallFiles_IncludesDispatcher(t *testing.T) {
	files, err := CollectGitLabPerRepoInstallFiles(nil, []string{"control-a", "control-b"}, nil, "", "")
	require.NoError(t, err)
	var yml, script string
	for _, f := range files {
		switch f.Path {
		case gitlabDispatcherTemplatePath:
			yml = string(f.Content)
		case gitlabRunDispatcherJobScriptPath:
			script = string(f.Content)
		}
	}
	require.NotEmpty(t, yml, "install files must include %s", gitlabDispatcherTemplatePath)
	require.NotEmpty(t, script, "install files must include %s", gitlabRunDispatcherJobScriptPath)
	assert.NotContains(t, yml, "__CONTROL_RUNNER_TAGS__")
	assert.Contains(t, yml, "control-a")
	assert.Contains(t, yml, "control-b")
}

// --- run-dispatcher-job.sh behavior ---

func writeDispatcherScripts(t *testing.T, root string) string {
	t.Helper()
	writeGitLabScript(t, root, ".gitlab/ci/scripts/trust-ci-server-ca.sh")
	writeGitLabScript(t, root, gitlabPinCIJobIdentityScriptPath)
	writeGitLabScript(t, root, ".gitlab/ci/scripts/select-gitlab-role-token.sh")
	writeStubInstallScript(t, root, "")
	return writeGitLabScript(t, root, gitlabRunDispatcherJobScriptPath)
}

// writeStubInstallScript replaces install-fullsend-cli.sh, which downloads
// the CLI, with a stub that prints a marker and runs body.
func writeStubInstallScript(t *testing.T, root, body string) {
	t.Helper()
	path := filepath.Join(root, gitlabInstallCLIScriptPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("echo CLI_INSTALL_REACHED\n"+body), 0o644))
}

func writeTriggerPayload(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "TRIGGER_PAYLOAD")
	require.NoError(t, os.WriteFile(p, []byte(`{"object_kind":"note","$(touch /tmp/pwned)":"x"}`), 0o600))
	return p
}

func dispatcherPinState(source, ref string) *pinAPIState {
	return &pinAPIState{
		jobJSON:      pinJobJSON("42", "100", ref),
		projectJSON:  `{"id":42,"default_branch":"main","path_with_namespace":"pinned/project"}`,
		branchJSON:   `{"name":"` + ref + `","protected":true}`,
		pipelineJSON: `{"id":100,"source":"` + source + `"}`,
		userIDByPAT:  map[string]int{"poller-pat": 10, "analyst-pat": 55, "coder-pat": 66},
	}
}

func TestRunDispatcherJobScript_DebugTraceAbortsBeforePin(t *testing.T) {
	for _, v := range []string{"true", "1", "TRUE", "T"} {
		t.Run(v, func(t *testing.T) {
			root := t.TempDir()
			script := writeDispatcherScripts(t, root)

			cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
			cmd.Env = []string{
				"SCRIPT=" + script,
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"CI_PROJECT_DIR=" + root,
				"CI_DEBUG_TRACE=" + v,
				"CI_JOB_TOKEN=job-token",
				"CI_PIPELINE_SOURCE=trigger",
				"TRIGGER_PAYLOAD=" + writeTriggerPayload(t),
				"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
			}
			out, err := cmd.CombinedOutput()
			require.Error(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, string(out), "CI_DEBUG_TRACE enabled")
			assert.NotContains(t, string(out), "CI_JOB_TOKEN job lookup")
		})
	}
}

func TestRunDispatcherJobScript_DeniesNonTriggerPinnedSource(t *testing.T) {
	// A forged CI_PIPELINE_SOURCE=trigger on a schedule or api pipeline
	// must not reach the poller credential.
	for _, source := range []string{"schedule", "api", "push", "web"} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			script := writeDispatcherScripts(t, root)
			srv := startPinAPI(t, dispatcherPinState(source, "main"))
			t.Cleanup(srv.Close)

			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte("#!/bin/sh\necho FULLSEND_INVOKED\n"), 0o755))

			cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
			cmd.Env = append([]string{
				"SCRIPT=" + script,
				"PATH=" + bin + ":" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"CI_PROJECT_DIR=" + root,
				"RUNNER_TEMP=" + t.TempDir(),
				"CI_JOB_TOKEN=job-token",
				"CI_PIPELINE_SOURCE=trigger",
				"TRIGGER_PAYLOAD=" + writeTriggerPayload(t),
				"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
			}, pinTLSEnv(t, srv)...)
			out, err := cmd.CombinedOutput()
			require.Error(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, string(out), "disjoint allowlist deny")
			assert.NotContains(t, string(out), "FULLSEND_INVOKED")
		})
	}
}

func TestRunDispatcherJobScript_RequiresReadableTriggerPayload(t *testing.T) {
	for name, payload := range map[string]string{
		"unset":     "",
		"missing":   filepath.Join(t.TempDir(), "does-not-exist"),
		"directory": t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			script := writeDispatcherScripts(t, root)
			srv := startPinAPI(t, dispatcherPinState("trigger", "main"))
			t.Cleanup(srv.Close)

			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte("#!/bin/sh\necho FULLSEND_INVOKED\n"), 0o755))

			env := []string{
				"SCRIPT=" + script,
				"PATH=" + bin + ":" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
				"CI_PROJECT_DIR=" + root,
				"RUNNER_TEMP=" + t.TempDir(),
				"CI_JOB_TOKEN=job-token",
				"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
			}
			if payload != "" {
				env = append(env, "TRIGGER_PAYLOAD="+payload)
			}
			cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
			cmd.Env = append(env, pinTLSEnv(t, srv)...)
			out, err := cmd.CombinedOutput()
			require.Error(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, string(out), "TRIGGER_PAYLOAD")
			assert.Contains(t, string(out), "fail-closed")
			assert.NotContains(t, string(out), "FULLSEND_INVOKED")
		})
	}
}

func TestRunDispatcherJobScript_HandsNativePayloadToWebhookDriver(t *testing.T) {
	root := t.TempDir()
	script := writeDispatcherScripts(t, root)
	srv := startPinAPI(t, dispatcherPinState("trigger", "main"))
	t.Cleanup(srv.Close)
	payload := writeTriggerPayload(t)

	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(`#!/bin/sh
echo "FULLSEND_ARGS: $*"
echo "TRIGGER_PAYLOAD=${TRIGGER_PAYLOAD}"
echo "CI_COMMIT_REF_NAME=${CI_COMMIT_REF_NAME}"
echo "JOB_TOKEN=${FULLSEND_JOB_TOKEN:-}"
echo "CODER=${FULLSEND_GITLAB_CODER_TOKEN:-<unset>}"
echo "ANALYST=${FULLSEND_GITLAB_ANALYST_TOKEN:-<unset>}"
echo "ANALYST_USER_ID=${FULLSEND_GITLAB_ANALYST_USER_ID:-<unset>}"
echo "CODER_USER_ID=${FULLSEND_GITLAB_CODER_USER_ID:-<unset>}"
echo "FORGE=${FULLSEND_FORGE_TOKEN:-<unset>}"
echo "TRIGGER=${FULLSEND_TRIGGER_TOKEN:-<unset>}"
echo "WEBHOOK_SECRET=${FULLSEND_WEBHOOK_SECRET:-<unset>}"
echo "JIRA_TOKEN=${FULLSEND_JIRA_TOKEN:-<unset>}"
echo "JIRA_EMAIL=${FULLSEND_JIRA_EMAIL:-<unset>}"
echo "JIRA_CLIENT_ID=${FULLSEND_JIRA_CLIENT_ID:-<unset>}"
echo "JIRA_CLIENT_SECRET=${FULLSEND_JIRA_CLIENT_SECRET:-<unset>}"
`), 0o755))

	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = append([]string{
		"SCRIPT=" + script,
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"RUNNER_TEMP=" + t.TempDir(),
		"CI_JOB_TOKEN=job-token",
		"CI_PIPELINE_SOURCE=trigger",
		"TRIGGER_PAYLOAD=" + payload,
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
		"FULLSEND_GITLAB_CODER_TOKEN=coder-pat",
		"FULLSEND_GITLAB_ANALYST_TOKEN=analyst-pat",
		"FULLSEND_FORGE_TOKEN=shared-pat",
		"FULLSEND_TRIGGER_TOKEN=trigger-bearer",
		"FULLSEND_WEBHOOK_SECRET=webhook-secret",
		"FULLSEND_JIRA_TOKEN=jira-api-token",
		"FULLSEND_JIRA_EMAIL=jira@example.com",
		"FULLSEND_JIRA_CLIENT_ID=jira-client-id",
		"FULLSEND_JIRA_CLIENT_SECRET=jira-client-secret",
		// Deliberately distinct from the pinned identity so passing
		// assertions prove the driver gets the pinned values.
		"CI_PROJECT_ID=1",
		"CI_PROJECT_PATH=unpinned/project",
		"CI_SERVER_URL=https://unpinned.example",
		"FULLSEND_GITLAB_URL=https://also-unpinned.example",
		"CI_COMMIT_REF_NAME=attacker-ref",
		"CI_DEFAULT_BRANCH=attacker-ref",
	}, pinTLSEnv(t, srv)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "stdout/stderr: %s", out)
	got := string(out)

	assert.Contains(t, got, "JIRA_TOKEN=<unset>", "the Jira token must not reach the dispatcher driver")
	assert.Contains(t, got, "JIRA_EMAIL=<unset>", "the Jira email must not reach the dispatcher driver")
	assert.Contains(t, got, "JIRA_CLIENT_ID=<unset>", "the Jira OAuth client ID must not reach the dispatcher driver")
	assert.Contains(t, got, "JIRA_CLIENT_SECRET=<unset>", "the Jira OAuth client secret must not reach the dispatcher driver")
	assert.NotContains(t, got, "jira-client-secret")
	assert.NotContains(t, got, "jira-api-token")
	assert.Contains(t, got, "FULLSEND_ARGS: poll --input-driver gitlab-webhook --project pinned/project --gitlab-url "+srv.URL+" --fullsend-dir .fullsend")
	assert.Contains(t, got, "TRIGGER_PAYLOAD="+payload, "native TRIGGER_PAYLOAD path must be handed over unchanged")
	assert.Contains(t, got, "CI_COMMIT_REF_NAME=main")
	assert.Contains(t, got, "JOB_TOKEN=poller-pat")
	assert.Contains(t, got, "CODER=<unset>")
	assert.Contains(t, got, "ANALYST=<unset>")
	// Only the Analyst's and Coder's numeric IDs reach the driver
	// (#8807, #7421) — never their tokens.
	assert.Contains(t, got, "ANALYST_USER_ID=55")
	assert.Contains(t, got, "CODER_USER_ID=66")
	assert.NotContains(t, got, "analyst-pat")
	assert.Contains(t, got, "FORGE=<unset>")
	assert.Contains(t, got, "TRIGGER=<unset>", "the webhook trigger bearer must not reach the driver")
	assert.Contains(t, got, "WEBHOOK_SECRET=<unset>", "the webhook secret must not reach the driver")
	assert.NotContains(t, got, "trigger-bearer")
	assert.NotContains(t, got, "webhook-secret")
	assert.NotContains(t, got, "unpinned")
	assert.NotContains(t, got, "attacker-ref")
}

// The dispatcher hands `fullsend poll` the CI_JOB_TOKEN child-pipeline
// route only when the webhook pipeline was created by the ready
// trigger-only account recorded in the protected ledger (#8438); a
// pipeline created by any other identity keeps the Poller API route.
func TestRunDispatcherJobScript_SelectsDispatchRouteFromPipelineCreator(t *testing.T) {
	const ledger = triggerLedgerGeneration
	for _, tc := range []struct {
		name       string
		creator    string
		ledger     string
		activation string
		want       string
	}{
		{"trigger account webhook pipeline", "77", ledger, triggerActivationRecord, "child-pipeline"},
		{"ready ledger without dispatch activation", "77", ledger, "", "api"},
		{"activation bound to another generation", "77", ledger, `{"version":1,"nonce":"fedcba9876543210","account_id":77,"deploy_key_id":5,"grant_entry_id":6,"trigger_token_id":9}`, "api"},
		{"Poller-owned webhook pipeline", "5", ledger, triggerActivationRecord, "api"},
		{"no trigger account recorded", "77", "", "", "api"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			script := writeDispatcherScripts(t, root)
			st := dispatcherPinState("trigger", "main")
			st.pipelineJSON = `{"id":100,"source":"trigger","user":{"id":` + tc.creator + `}}`
			st.jobJSON = pinJobJSONWithUser("42", "100", "main", tc.creator)
			srv := startPinAPI(t, st)
			t.Cleanup(srv.Close)

			env := append([]string{
				"SCRIPT=" + script,
				withCLI(t, true),
				"HOME=" + t.TempDir(),
				"CI_PROJECT_DIR=" + root,
				"RUNNER_TEMP=" + t.TempDir(),
				"CI_JOB_TOKEN=job-token",
				"CI_PIPELINE_SOURCE=trigger",
				"TRIGGER_PAYLOAD=" + writeTriggerPayload(t),
				"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
			}, pinTLSEnv(t, srv)...)
			if tc.ledger != "" {
				env = append(env, "FULLSEND_GITLAB_TRIGGER_ACCOUNT="+tc.ledger)
			}
			if tc.activation != "" {
				env = append(env, "FULLSEND_GITLAB_DISPATCH_ACTIVATION="+tc.activation)
			}
			cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, string(out), "ROUTE="+tc.want)
		})
	}
}

// --- never-routed early exit (#10174) ---

// runDispatcherWithPayload runs run-dispatcher-job.sh against payload with a
// stub CLI install that exits 3, so reaching the install is distinguishable
// from the early exit (0). pathDir replaces PATH when non-empty.
func runDispatcherWithPayload(t *testing.T, payload, pathDir string) (string, error) {
	t.Helper()
	return runDispatcherWithEnv(t, payload, pathDir)
}

// runDispatcherWithEnv is runDispatcherWithPayload with extra KEY=VALUE
// environment entries, such as FULLSEND_GITLAB_BOT_USER_IDS.
func runDispatcherWithEnv(t *testing.T, payload, pathDir string, extraEnv ...string) (string, error) {
	t.Helper()
	root := t.TempDir()
	script := writeDispatcherScripts(t, root)
	writeStubInstallScript(t, root, "exit 3\n")
	p := filepath.Join(t.TempDir(), "TRIGGER_PAYLOAD")
	require.NoError(t, os.WriteFile(p, []byte(payload), 0o600))
	path := os.Getenv("PATH")
	if pathDir != "" {
		path = pathDir
	}
	cmd := exec.Command("bash", "-c", "set -euo pipefail; . \"$SCRIPT\"")
	cmd.Env = []string{
		"SCRIPT=" + script,
		"PATH=" + path,
		"HOME=" + t.TempDir(),
		"CI_PROJECT_DIR=" + root,
		"CI_JOB_TOKEN=job-token",
		"CI_PIPELINE_SOURCE=trigger",
		"TRIGGER_PAYLOAD=" + p,
		"FULLSEND_GITLAB_POLLER_TOKEN=poller-pat",
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestRunDispatcherJobScript_NeverRoutedEventsExitBeforeCLIInstall(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	for _, tc := range []struct {
		name, payload, want string
	}{
		{
			name:    "merge request note edit",
			payload: `{"object_kind":"note","user":{"id":5,"username":"project_1_bot_x"},"object_attributes":{"id":9,"action":"update","noteable_type":"MergeRequest","note":"$(touch /tmp/pwned)"},"merge_request":{"iid":2}}`,
			want:    "ignoring note edit before the CLI install",
		},
		{
			name:    "issue note edit",
			payload: `{"object_kind":"note","user":{"id":5},"object_attributes":{"id":9,"action":"update","noteable_type":"Issue"},"issue":{"iid":2}}`,
			want:    "ignoring note edit before the CLI install",
		},
		{
			name:    "merge request update without label change",
			payload: `{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":2,"action":"update"},"changes":{"title":{"previous":"a","current":"b"}}}`,
			want:    "ignoring merge request update without changes.labels before the CLI install",
		},
		{
			name:    "merge request update without changes",
			payload: `{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":2,"action":"update"}}`,
			want:    "ignoring merge request update without changes.labels before the CLI install",
		},
		{
			name:    "merge request update with null changes",
			payload: `{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":2,"action":"update"},"changes":null}`,
			want:    "ignoring merge request update without changes.labels before the CLI install",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runDispatcherWithPayload(t, tc.payload, "")
			require.NoError(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, out, tc.want)
			assert.Contains(t, out, "nothing dispatched")
			assert.NotContains(t, out, "CLI_INSTALL_REACHED", "a never-routed event must not install the CLI")
			assert.NotContains(t, out, "CI_JOB_TOKEN job lookup")
			assert.NotContains(t, out, "pwned", "payload values must not be logged")
			assert.NotContains(t, out, "project_1_bot_x", "payload values must not be logged")
		})
	}
}

func TestRunDispatcherJobScript_OtherEventsContinueToCLIInstall(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	for name, payload := range map[string]string{
		"human slash-command note":                 `{"object_kind":"note","user":{"id":5},"object_attributes":{"id":9,"action":"create","noteable_type":"MergeRequest","note":"/fs-review"},"merge_request":{"iid":2}}`,
		"bot note with changes-requested marker":   `{"object_kind":"note","user":{"id":55},"object_attributes":{"id":9,"action":"create","noteable_type":"MergeRequest","note":"<!-- fullsend:changes-requested -->"},"merge_request":{"iid":2}}`,
		"merge request label change":               `{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":2,"action":"update"},"changes":{"labels":{"previous":[],"current":[{"title":"x"}]}}}`,
		"merge request update with null labels":    `{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":2,"action":"update"},"changes":{"labels":null}}`,
		"merge request open":                       `{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":2,"action":"open"}}`,
		"issue update without label change":        `{"object_kind":"issue","user":{"id":5},"object_attributes":{"iid":2,"action":"update"}}`,
		"note edit without user id":                `{"object_kind":"note","object_attributes":{"id":9,"action":"update","noteable_type":"Issue"},"issue":{"iid":2}}`,
		"note edit with fractional note id":        `{"object_kind":"note","user":{"id":5},"object_attributes":{"id":9.5,"action":"update","noteable_type":"Issue"},"issue":{"iid":2}}`,
		"note edit with unsupported noteable type": `{"object_kind":"note","user":{"id":5},"object_attributes":{"id":9,"action":"update","noteable_type":"Snippet"}}`,
		"note edit without issue iid":              `{"object_kind":"note","user":{"id":5},"object_attributes":{"id":9,"action":"update","noteable_type":"Issue"}}`,
		"merge request update with string changes": `{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":2,"action":"update"},"changes":"x"}`,
		"merge request update with string iid":     `{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":"2","action":"update"}}`,
		"multiple JSON documents":                  `{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":2,"action":"update"}} {}`,
		"malformed JSON":                           `{"object_kind":`,
		"empty payload":                            ``,
		"JSON array":                               `[{"object_kind":"merge_request","user":{"id":5},"object_attributes":{"iid":2,"action":"update"}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runDispatcherWithPayload(t, payload, "")
			require.Error(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, out, "CLI_INSTALL_REACHED", "the event must continue to the full dispatcher")
			assert.NotContains(t, out, "nothing dispatched")
		})
	}
}

func TestRunDispatcherJobScript_EarlyExitFailsOpenWithoutJQ(t *testing.T) {
	// An empty PATH has no jq: a note edit must still reach the full
	// dispatcher rather than be dropped or fail the job early.
	out, err := runDispatcherWithPayload(t,
		`{"object_kind":"note","user":{"id":5},"object_attributes":{"id":9,"action":"update","noteable_type":"Issue"},"issue":{"iid":2}}`,
		t.TempDir())
	require.Error(t, err, "stdout/stderr: %s", out)
	assert.Contains(t, out, "CLI_INSTALL_REACHED")
	assert.NotContains(t, out, "nothing dispatched")
}

// --- bot-authored note early exit (#10174) ---

func botNotePayload(userID int, body string) string {
	return fmt.Sprintf(`{"object_kind":"note","user":{"id":%d,"username":"bot-name"},"object_attributes":{"id":9,"action":"create","noteable_type":"MergeRequest","note":%q},"merge_request":{"iid":2}}`, userID, body)
}

func TestRunDispatcherJobScript_BotNoteExitsBeforeCLIInstall(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	for _, tc := range []struct {
		name, payload string
	}{
		{"managed bot note", botNotePayload(55, "status update")},
		{"managed bot note on an issue", `{"object_kind":"note","user":{"id":66},"object_attributes":{"id":9,"action":"create","noteable_type":"Issue","note":"$(touch /tmp/pwned)"},"issue":{"iid":2}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runDispatcherWithEnv(t, tc.payload, "", "FULLSEND_GITLAB_BOT_USER_IDS=55,66")
			require.NoError(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, out, "ignoring a note by a managed bot account before the CLI install")
			assert.Contains(t, out, "nothing dispatched")
			assert.NotContains(t, out, "CLI_INSTALL_REACHED")
			assert.NotContains(t, out, "pwned", "payload values must not be logged")
			assert.NotContains(t, out, "bot-name", "payload values must not be logged")
			assert.NotContains(t, out, "55,66", "the user ID list is not logged")
		})
	}
}

func TestRunDispatcherJobScript_BotNoteContinuesToCLIInstall(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	for _, tc := range []struct {
		name, payload, ids string
	}{
		{"changes-requested marker", botNotePayload(55, "fix this\n<!-- fullsend:changes-requested -->"), "55,66"},
		{"author not in the list", botNotePayload(77, "status update"), "55,66"},
		{"variable unset", botNotePayload(55, "status update"), ""},
		{"variable with a non-integer entry", botNotePayload(55, "status update"), "55,x"},
		{"variable with an empty entry", botNotePayload(55, "status update"), "55,,66"},
		{"variable with a negative entry", botNotePayload(55, "status update"), "55,-66"},
		{"variable with whitespace", botNotePayload(55, "status update"), "55, 66"},
		{"note without a body", `{"object_kind":"note","user":{"id":55},"object_attributes":{"id":9,"action":"create","noteable_type":"MergeRequest"},"merge_request":{"iid":2}}`, "55"},
		{"note with a non-string body", `{"object_kind":"note","user":{"id":55},"object_attributes":{"id":9,"action":"create","noteable_type":"MergeRequest","note":7},"merge_request":{"iid":2}}`, "55"},
		{"note with an unsupported noteable type", `{"object_kind":"note","user":{"id":55},"object_attributes":{"id":9,"action":"create","noteable_type":"Snippet","note":"x"}}`, "55"},
		{"note without an MR iid", `{"object_kind":"note","user":{"id":55},"object_attributes":{"id":9,"action":"create","noteable_type":"MergeRequest","note":"x"}}`, "55"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runDispatcherWithEnv(t, tc.payload, "", "FULLSEND_GITLAB_BOT_USER_IDS="+tc.ids)
			require.Error(t, err, "stdout/stderr: %s", out)
			assert.Contains(t, out, "CLI_INSTALL_REACHED", "the note must continue to the full dispatcher")
			assert.NotContains(t, out, "nothing dispatched")
		})
	}
}
