package scaffold

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

type routeStepRun struct {
	outputs map[string]string // GITHUB_OUTPUT key=value lines
	stdout  string
	summary string // GITHUB_STEP_SUMMARY contents
}

// runRouteStep executes a route-job step script under bash with env, in a
// directory holding files (paths relative to the repo root).
func runRouteStep(t *testing.T, stepName string, env, files map[string]string) routeStepRun {
	t.Helper()
	script := extractReusableDispatchStepScript(t, "route", stepName)
	dir := t.TempDir()
	for rel, content := range files {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		if rel == "bin/gh" {
			require.NoError(t, os.Chmod(path, 0o755))
		}
	}
	outPath := filepath.Join(t.TempDir(), "output")
	summaryPath := filepath.Join(t.TempDir(), "summary")
	require.NoError(t, os.WriteFile(outPath, nil, 0o644))
	require.NoError(t, os.WriteFile(summaryPath, nil, 0o644))

	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + filepath.Join(dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GITHUB_OUTPUT=" + outPath,
		"GITHUB_STEP_SUMMARY=" + summaryPath,
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s failed:\n%s", stepName, out)

	output, err := os.ReadFile(outPath)
	require.NoError(t, err)
	summary, err := os.ReadFile(summaryPath)
	require.NoError(t, err)
	outputs := map[string]string{}
	for _, line := range strings.Split(strings.TrimRight(string(output), "\n"), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			outputs[k] = v
		}
	}
	return routeStepRun{outputs: outputs, stdout: string(out), summary: string(summary)}
}

func requireBash4(t *testing.T) {
	t.Helper()
	// "Determine stage" uses the bash 4 case terminator ;;& (GitHub runners
	// ship bash 5; stock macOS bash is 3.2).
	out, err := exec.Command("bash", "-c", `echo "${BASH_VERSINFO[0]}"`).Output()
	require.NoError(t, err)
	if major, err := strconv.Atoi(strings.TrimSpace(string(out))); err != nil || major < 4 {
		t.Skip("Determine stage needs bash 4 or later")
	}
}

func requireYQ(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("yq"); err != nil {
		t.Skip("yq not found in PATH")
	}
}

func TestDetermineStageQueueAliasAuthorization(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	for stage, labels := range map[string][]string{
		"triage": {"ready-for-triage", "fs:triage:ready"},
		"code":   {"ready-to-code", "fs:code:ready"},
		"review": {"ready-for-review", "fs:review:ready"},
	} {
		for _, label := range labels {
			for _, tc := range []struct {
				name, sender, role, isPR string
			}{
				{"writer", "writer", "write", "false"},
				{"triager", "triager", "triage", "false"},
				{"reader", "reader", "read", "false"},
				{"bot", "handoff[bot]", "read", "false"},
				{"PR", "reader", "read", "true"},
			} {
				t.Run(label+"/"+tc.name, func(t *testing.T) {
					env := map[string]string{
						"EVENT_NAME": "issues", "EVENT_ACTION": "labeled",
						"TRIGGERING_LABEL": label, "EVENT_SENDER_LOGIN": tc.sender,
						"ISSUE_IS_PR": tc.isPR, "GITHUB_REPOSITORY": "acme/widgets",
					}
					want := ""
					if stage == "triage" || (stage == "code" && (tc.role == "write" || tc.name == "bot")) || (stage == "review" && tc.isPR == "true") {
						want = stage
					}
					stub := "#!/usr/bin/env bash\nprintf '%s\\n' " + tc.role + "\n"
					got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": stub})
					assert.Equal(t, want, got.outputs["stage"])
				})
			}
		}
	}
}

func TestDetermineStageFixControlAliasAuthorization(t *testing.T) {
	requireBash4(t)
	for _, optIn := range []string{"fullsend-fix", "fs:fix:opt-in"} {
		for _, stop := range []string{"", "fullsend-no-fix", "fs:fix:no-fix"} {
			for _, tc := range []struct {
				name, author, role, head string
				allowed                  bool
			}{
				{"human writer", "writer", "write", "acme/widgets", true},
				{"human triager", "triager", "triage", "acme/widgets", false},
				{"human reader", "reader", "read", "acme/widgets", false},
				{"bot", "coder[bot]", "read", "acme/widgets", true},
				{"fork", "writer", "write", "fork/widgets", false},
				{"unknown origin", "writer", "write", "", false},
			} {
				t.Run(optIn+"/"+stop+"/"+tc.name, func(t *testing.T) {
					env := map[string]string{
						"EVENT_NAME": "pull_request_review", "EVENT_ACTION": "submitted",
						"REVIEW_STATE": "changes_requested", "REVIEW_USER_LOGIN": "fullsend-ai-review[bot]",
						"ORG_NAME": "acme", "PR_USER_LOGIN": tc.author,
						"PR_HEAD_REPO": tc.head, "PR_BASE_REPO": "acme/widgets",
						"PR_LABELS": optIn + "," + stop, "GITHUB_REPOSITORY": "acme/widgets",
					}
					want := ""
					if tc.allowed && stop == "" {
						want = "fix"
					}
					stub := "#!/usr/bin/env bash\nprintf '%s\\n' " + tc.role + "\n"
					got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": stub})
					assert.Equal(t, want, got.outputs["stage"])
				})
			}
		}
	}
	for _, stop := range []string{"fullsend-no-fix", "fs:fix:no-fix"} {
		t.Run("human manual/"+stop, func(t *testing.T) {
			env := map[string]string{
				"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created",
				"COMMENT_BODY": "/fs-fix", "COMMENT_USER_TYPE": "User",
				"COMMENT_USER_LOGIN": "writer", "ISSUE_IS_PR": "true",
				"ISSUE_LABELS": stop, "GITHUB_REPOSITORY": "acme/widgets",
			}
			got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": "#!/usr/bin/env bash\nprintf '%s\\n' write\n"})
			assert.Equal(t, "fix", got.outputs["stage"])
		})
	}
}

// Events the bash router decides without calling the GitHub API.
var (
	celRouteReviewLabel = map[string]string{
		"EVENT_NAME": "pull_request_target", "EVENT_ACTION": "labeled",
		"TRIGGERING_LABEL": "ready-for-review", "PR_USER_LOGIN": "someone",
	}
	celRouteOtherLabel = map[string]string{
		"EVENT_NAME": "pull_request_target", "EVENT_ACTION": "labeled",
		"TRIGGERING_LABEL": "documentation", "PR_USER_LOGIN": "someone",
	}
	celRouteClosed = map[string]string{
		"EVENT_NAME": "pull_request_target", "EVENT_ACTION": "closed",
		"PR_USER_LOGIN": "someone", "EVENT_SENDER_LOGIN": "",
	}
	celRouteSameRepoClosed = map[string]string{
		"EVENT_NAME": "pull_request", "EVENT_ACTION": "closed",
		"PR_USER_LOGIN": "someone", "PR_HEAD_REPO": "acme/widgets", "PR_BASE_REPO": "acme/widgets",
		"EVENT_SENDER_LOGIN": "",
	}
	celRouteSameRepoLabel = map[string]string{
		"EVENT_NAME": "pull_request", "EVENT_ACTION": "labeled",
		"TRIGGERING_LABEL": "ready-for-review", "PR_USER_LOGIN": "someone",
		"PR_HEAD_REPO": "acme/widgets", "PR_BASE_REPO": "acme/widgets",
	}
	celRoutePRComment = map[string]string{
		"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created",
		"COMMENT_BODY": "looks good", "ISSUE_IS_PR": "true",
	}
	celRouteIssueComment = map[string]string{
		"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created",
		"COMMENT_BODY": "looks good", "ISSUE_IS_PR": "false",
	}
	celRouteTriageLabel = map[string]string{
		"EVENT_NAME": "issues", "EVENT_ACTION": "labeled",
		"TRIGGERING_LABEL": "ready-for-triage", "ISSUE_IS_PR": "false",
	}
	celRouteIssueOtherLabel = map[string]string{
		"EVENT_NAME": "issues", "EVENT_ACTION": "labeled",
		"TRIGGERING_LABEL": "documentation", "ISSUE_IS_PR": "false",
	}
)

// finalizeEnv is the "Finalize stage" env for a bash stage and the CEL
// route result for agent. configOutcome "" means the cel-* steps did not run.
func finalizeEnv(bashStage, configOutcome, routeOutcome, decision string) map[string]string {
	return map[string]string{
		"BASH_STAGE":          bashStage,
		"BASH_TRIGGER_SOURCE": "",
		"CLOSED_PULL_REQUEST": "false",
		"ROUTE_AGENT":         "review",
		"CEL_OPT_IN_OUTCOME":  "",
		"CEL_CONFIG_OUTCOME":  configOutcome,
		"CEL_ROUTE_OUTCOME":   routeOutcome,
		"CEL_ROUTE_DECISION":  decision,
		"CEL_ROUTE_REASON":    "test reason",
		"CEL_ROUTE_HARNESS":   "agents@abc",
		"MODE_GATE":           "false",
	}
}

// optInEnv is the opt-in step env for an event and bash stage.
func optInEnv(eventName, issueIsPR, bashStage string) map[string]string {
	return map[string]string{"EVENT_NAME": eventName, "ISSUE_IS_PR": issueIsPR, "BASH_STAGE": bashStage, "COMMENT_BODY": ""}
}

// TestRouteJob_NoReviewEntryIsByteIdentical runs the real bash "Determine
// stage" step, the opt-in step and "Finalize stage" for a repository without
// a review agent entry: the stage and trigger_source outputs must equal the
// bash step's, and the CEL steps must print nothing and write no summary.
func TestRouteJob_NoReviewEntryIsByteIdentical(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	configs := map[string]string{
		"no config":            "",
		"no agents":            "version: \"1\"\n",
		"other agents only":    "agents:\n  - name: code\n    model: opus\n",
		"review settings only": "agents:\n  - name: review\n    model: sonnet\n",
		"routable settings only": "agents:\n  - name: review\n    model: sonnet\n" +
			"  - name: retro\n    model: sonnet\n  - name: triage\n    model: sonnet\n" +
			"  - name: prioritize\n    model: sonnet\n",
	}
	for name, event := range map[string]map[string]string{
		"review label":        celRouteReviewLabel,
		"other label":         celRouteOtherLabel,
		"closed":              celRouteClosed,
		"pull_request closed": celRouteSameRepoClosed,
		"pull_request label":  celRouteSameRepoLabel,
		"PR comment":          celRoutePRComment,
		"issue comment":       celRouteIssueComment,
		"triage label":        celRouteTriageLabel,
		"other issue label":   celRouteIssueOtherLabel,
	} {
		for cfgName, cfg := range configs {
			t.Run(name+"/"+cfgName, func(t *testing.T) {
				files := map[string]string{}
				if cfg != "" {
					files[".fullsend/config.yaml"] = cfg
				}
				bash := runRouteStep(t, "Determine stage", event, files)

				isPR := event["ISSUE_IS_PR"]
				if isPR == "" {
					isPR = "false"
				}
				optIn := runRouteStep(t, "Detect CEL route opt-in", optInEnv(event["EVENT_NAME"], isPR, bash.outputs["stage"]), files)
				assert.Equal(t, "false", optIn.outputs["opt_in"])
				assert.Empty(t, optIn.stdout)

				env := finalizeEnv(bash.outputs["stage"], "", "", "")
				env["BASH_TRIGGER_SOURCE"] = bash.outputs["trigger_source"]
				got := runRouteStep(t, "Finalize stage", env, nil)
				assert.Equal(t, bash.outputs["stage"], got.outputs["stage"])
				assert.Equal(t, bash.outputs["trigger_source"], got.outputs["trigger_source"])
				assert.Empty(t, got.stdout)
				assert.Empty(t, got.summary)
			})
		}
	}
}

// TestDraftPRStillRoutesThroughCELTrigger pins the documented contract that
// a `trigger` on the review entry runs in place of the default rules and can
// still select a review for a draft PR (#1715). The draft gate and the CEL
// override each have their own tests; this composed case is where they meet:
// the real bash router routes no stage for a draft push by an authorized
// author, the real opt-in step opts the review entry in over that empty
// stage, and the real Finalize stage must not resurrect the draft gate.
func TestDraftPRStillRoutesThroughCELTrigger(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	files := map[string]string{".fullsend/config.yaml": "agents:\n  - name: review\n    trigger: \"true\"\n"}
	for _, tc := range []struct {
		name    string
		bashEnv map[string]string
	}{
		{
			name: "same-repo pull_request",
			bashEnv: map[string]string{
				"EVENT_NAME": "pull_request", "EVENT_ACTION": "synchronize",
				"TRIGGERING_LABEL": "", "PR_USER_LOGIN": "writer",
				"PR_HEAD_REPO": "acme/widgets", "PR_BASE_REPO": "acme/widgets",
				"EVENT_ACTOR": "writer", "EVENT_SENDER_LOGIN": "closer",
				"GITHUB_REPOSITORY": "acme/widgets", "REPO_VISIBILITY": "public",
				"ORG_NAME": "acme", "PR_DRAFT": "true",
			},
		},
		{
			name: "fork workflow_run",
			bashEnv: func() map[string]string {
				env := forkRouteEnv("open", "synchronize", "writer", "", "")
				env["FORK_PR_DRAFT"] = "true"
				return env
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The default bash rules route no stage for a draft push.
			bash := runRouteStep(t, "Determine stage", tc.bashEnv, map[string]string{"bin/gh": permissionGHStub})
			assert.Empty(t, bash.outputs["stage"])
			assert.Contains(t, bash.stdout, "::notice::Draft pull request: default routing does not start a review")
			eventName := tc.bashEnv["EVENT_NAME"]
			if eventName == "workflow_run" {
				// The real workflow only runs the opt-in step for a
				// workflow_run event whose action the bash router mapped
				// back to a pull_request action, so a draft branch that
				// stopped emitting event_action would fail here, not in
				// production.
				require.Equal(t, "synchronize", bash.outputs["event_action"])
			}

			// The review-entry trigger opts in over that empty stage. The
			// routed action and agent are forwarded from the real steps, and
			// a valid fixture must not print the yq-error fallback warning
			// that also sets opt_in=true. "Evaluate CEL route" is covered by
			// TestEvaluateCELRouteWorkflowRun; it is draft-blind, like
			// Finalize stage.
			env := optInEnv(eventName, "false", bash.outputs["stage"])
			env["EVENT_ACTION"] = tc.bashEnv["EVENT_ACTION"]
			env["ROUTED_ACTION"] = bash.outputs["event_action"]
			optIn := runRouteStep(t, "Detect CEL route opt-in", env, files)
			assert.Equal(t, "review", optIn.outputs["agent"])
			assert.Equal(t, "true", optIn.outputs["opt_in"])
			assert.Empty(t, optIn.stdout, "the valid fixture must not fall back to the yq-error opt-in")

			// Finalize stage must not resurrect the draft gate: the CEL
			// decision wins.
			finalize := finalizeEnv(bash.outputs["stage"], "success", "success", "run")
			finalize["ROUTE_AGENT"] = optIn.outputs["agent"]
			got := runRouteStep(t, "Finalize stage", finalize, nil)
			assert.Equal(t, "review", got.outputs["stage"])
		})
	}
}

func TestCELRouteOptIn(t *testing.T) {
	requireYQ(t)
	review := func(cfg string) map[string]string { return map[string]string{".fullsend/config.yaml": cfg} }
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"named entry with a trigger", review("agents:\n  - name: Review\n    trigger: \"true\"\n"), "true"},
		{"unquoted boolean trigger", review("agents:\n  - name: review\n    trigger: false\n"), "true"},
		{"unnamed source with a trigger", review("agents:\n  - source: https://example.com/harness/Review.yml#sha256=ab\n    trigger: x\n"), "true"},
		{"source with several # strips the last fragment", review("agents:\n  - source: a#b/review.yaml#sha256=ab\n    trigger: x\n"), "true"},
		{"empty name falls back to the source", review("agents:\n  - name: \"\"\n    source: harness/review.yaml\n    trigger: x\n"), "true"},
		{"entry in config.base.yaml", map[string]string{".fullsend/config.base.yaml": "agents:\n  - name: review\n    trigger: \"true\"\n"}, "true"},
		{"unreadable config lets the CLI decide", review("agents: [unterminated\n"), "true"},
		{"a source without a trigger does not opt in", review("agents:\n  - name: review\n    source: harness/r.yaml\n"), "false"},
		{"string shorthand does not opt in", review("agents:\n  - harness/review.yaml\n"), "false"},
		{"review settings without a trigger", review("agents:\n  - name: review\n    model: sonnet\n"), "false"},
		{"null trigger", review("agents:\n  - name: review\n    trigger: null\n"), "false"},
		{"another agent named like review", review("agents:\n  - source: harness/review.v2.yaml\n    trigger: x\n"), "false"},
		{"a name wins over the source file name", review("agents:\n  - name: lint\n    source: harness/review.yaml\n    trigger: x\n"), "false"},
		{"other agents", review("agents:\n  - name: triage\n    trigger: \"true\"\n"), "false"},
		{"no config", nil, "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runRouteStep(t, "Detect CEL route opt-in", optInEnv("pull_request_target", "false", ""), tc.files)
			assert.Equal(t, "review", got.outputs["agent"])
			assert.Equal(t, tc.want, got.outputs["opt_in"])
		})
	}
}

// An updater without a Fullsend role can still open a same-repo PR. An
// inherited mode must not send that Bash route through CEL's bot-role gate.
func TestTriggerModeNullOnlyKeepsUpdaterReview(t *testing.T) {
	requireBash4(t)
	requireYQ(t)
	event := map[string]string{
		"EVENT_NAME": "pull_request", "EVENT_ACTION": "opened",
		"PR_HEAD_REPO": "acme/widgets", "PR_BASE_REPO": "acme/widgets",
		"PR_USER_LOGIN": "updater[bot]", "EVENT_ACTOR": "updater[bot]", "ORG_NAME": "acme",
	}
	files := map[string]string{".fullsend/config.yaml": "agents:\n  - name: review\n    model: sonnet\n    trigger_modes: {human: null}\n"}
	bash := runRouteStep(t, "Determine stage", event, files)
	require.Equal(t, "review", bash.outputs["stage"])
	opt := runRouteStep(t, "Detect CEL route opt-in", optInEnv("pull_request", "false", bash.outputs["stage"]), files)
	require.Equal(t, "false", opt.outputs["opt_in"], opt.stdout)
	require.Equal(t, "false", opt.outputs["mode_gate"])
	env := finalizeEnv(bash.outputs["stage"], "skipped", "skipped", "")
	env["MODE_GATE"] = opt.outputs["mode_gate"]
	env["ROUTE_AGENT"] = opt.outputs["agent"]
	got := runRouteStep(t, "Finalize stage", env, nil)
	assert.Equal(t, "review", got.outputs["stage"], got.stdout)
}

func TestTriggerModeOptInAndFallback(t *testing.T) {
	requireYQ(t)
	const review = "agents:\n  - name: review\n    trigger_modes: {bot: false}\n"
	const modes = "agents:\n  - name: review\n    model: sonnet\n    trigger_modes: "
	const inherited = modes + "{human: null}\n"
	const cel = "agents:\n  - name: review\n    trigger: 'true'\n"
	const invalid = "agents: [unterminated\n"
	for _, tc := range []struct {
		name, event, agent, overlay, base, mode, optIn string
	}{
		{"explicit false", "pull_request", "review", review, "", "true", "true"},
		{"explicit true", "pull_request", "review", modes + "{human: true}", "", "true", "true"},
		{"only nulls", "pull_request", "review", modes + "{manual: null, human: ~, bot: }", "", "false", "false"},
		{"null alias", "pull_request", "review", "modes: &m {bot: null}\n" + modes + "*m", "", "false", "false"},
		{"null base", "pull_request", "review", "", inherited, "false", "false"},
		{"null over mode", "pull_request", "review", inherited, review, "true", "true"},
		{"null over CEL", "pull_request", "review", inherited, cel, "false", "true"},
		{"mixed null and false", "pull_request", "review", modes + "{human: null, bot: false}", "", "true", "true"},
		{"unknown null key", "pull_request", "review", modes + "{humans: null}", "", "true", "true"},
		{"duplicate null key", "pull_request", "review", modes + "{human: null, human: null}", "", "true", "true"},
		{"merge key", "pull_request", "review", modes + "{<<: {human: null}}", "", "true", "true"},
		{"quoted null", "pull_request", "review", modes + "{human: 'null'}", "", "true", "true"},
		{"scalar", "pull_request", "review", modes + "false", "", "true", "true"},
		{"base after overlay trigger", "pull_request", "review", cel, review, "true", "true"},
		{"base before read failure", "pull_request", "review", invalid, review, "unknown", "true"},
		{"unreadable base", "pull_request", "review", cel, invalid, "unknown", "true"},
		{"alias", "pull_request", "review", "modes: &m {bot: false}\nagents:\n  - name: review\n    trigger_modes: *m\n", "", "true", "true"},
		{"typed wrong", "pull_request", "review", "agents:\n  - name: review\n    trigger_modes: {bots: false}\n", "", "true", "true"},
		{"other agent", "issues", "code", review, "", "false", "false"},
		{"code label", "issues", "code", "agents:\n  - name: code\n    trigger_modes: {human: false}\n", "", "true", "true"},
		{"fix review", "pull_request_review", "fix", "", "agents:\n  - name: fix\n    trigger_modes: {bot: false}\n", "true", "true"},
		{"code CEL alone is inert", "issues", "code", "agents:\n  - name: code\n    trigger: 'false'\n", "", "false", "false"},
		{"empty block", "pull_request", "review", "agents:\n  - name: review\n    trigger_modes: {}\n", "", "false", "false"},
		{"ordinary CEL", "pull_request", "review", cel, "", "false", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{".fullsend/config.yaml": tc.overlay, ".fullsend/config.base.yaml": tc.base}
			opt := runRouteStep(t, "Detect CEL route opt-in", optInEnv(tc.event, "false", tc.agent), files)
			require.Equal(t, tc.mode, opt.outputs["mode_gate"], opt.stdout)
			require.Equal(t, tc.optIn, opt.outputs["opt_in"], opt.stdout)
			if tc.mode == "unknown" {
				assert.Contains(t, opt.stdout, "::warning::")
			}
			env := finalizeEnv(tc.agent, "success", "failure", "")
			env["ROUTE_AGENT"] = opt.outputs["agent"]
			env["MODE_GATE"] = opt.outputs["mode_gate"]
			env["BASH_TRIGGER_SOURCE"] = "review[bot]"
			result := runRouteStep(t, "Finalize stage", env, nil)
			if tc.mode == "false" {
				assert.Equal(t, tc.agent, result.outputs["stage"])
				return
			}
			assert.Empty(t, result.outputs["stage"])
			assert.Empty(t, result.outputs["trigger_source"])
			assert.Contains(t, result.stdout, "Trigger mode check failed")
		})
	}
}

// Keep the shell side of TestTriggerModeManualCommandCarriageReturn in
// internal/cli in sync with the workflow that chooses the candidate stage.
func TestTriggerModeCommandCarriageReturn(t *testing.T) {
	requireBash4(t)
	for _, agent := range []string{"review", "code", "fix"} {
		t.Run(agent, func(t *testing.T) {
			env := map[string]string{
				"EVENT_NAME": "issue_comment", "EVENT_ACTION": "created",
				"COMMENT_BODY":      "/fs-\r" + agent + "! please\r\nsecond line",
				"COMMENT_USER_TYPE": "User", "COMMENT_USER_LOGIN": "writer",
				"ISSUE_IS_PR": strconv.FormatBool(agent != "code"), "GITHUB_REPOSITORY": "acme/widgets",
			}
			got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": "#!/bin/sh\necho write\n"})
			require.Equal(t, agent, got.outputs["stage"])
		})
	}
}

func TestTriggerModeFinalize(t *testing.T) {
	for _, tc := range []struct {
		name, gate, config, route, decision, want string
	}{
		{"allowed by CLI", "true", "success", "success", "bash", "fix"},
		{"CLI resolves unreadable config", "unknown", "success", "success", "bash", "fix"},
		{"denied by CLI", "true", "success", "success", "skip", ""},
		{"no checkout", "true", "skipped", "skipped", "", ""},
		{"failed checkout", "unknown", "failure", "skipped", "", ""},
		{"missing decision", "true", "success", "success", "", ""},
		{"missing opt-in outputs", "", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := finalizeEnv("fix", tc.config, tc.route, tc.decision)
			env["BASH_TRIGGER_SOURCE"] = "review[bot]"
			env["ROUTE_AGENT"] = "fix"
			env["MODE_GATE"] = tc.gate
			if tc.gate == "" {
				env["CEL_OPT_IN_OUTCOME"] = "failure"
				env["ROUTE_AGENT"] = ""
			}
			result := runRouteStep(t, "Finalize stage", env, nil)
			assert.Equal(t, tc.want, result.outputs["stage"], result.stdout)
			if tc.want == "" {
				assert.Empty(t, result.outputs["trigger_source"])
			} else {
				assert.Equal(t, "review[bot]", result.outputs["trigger_source"])
			}
		})
	}
}

func TestCELRouteOptIn_EventGate(t *testing.T) {
	requireYQ(t)
	files := map[string]string{".fullsend/config.yaml": "agents:\n" +
		"  - name: review\n    trigger: \"true\"\n" +
		"  - name: retro\n    trigger: \"true\"\n" +
		"  - name: triage\n    trigger: \"true\"\n" +
		"  - name: prioritize\n    trigger: \"true\"\n"}
	cases := []struct {
		name, event, isPR, stage, action, comment, wantAgent string
	}{
		{"PR event with no bash stage", "pull_request_target", "false", "", "opened", "", "review"},
		{"PR event routed to review", "pull_request_target", "false", "review", "synchronize", "", "review"},
		{"PR comment", "issue_comment", "true", "", "created", "thanks", "review"},
		{"PR event routed to fix", "pull_request_target", "false", "fix", "opened", "", "fix"},
		{"PR closed routed to retro", "pull_request_target", "false", "retro", "closed", "", "retro"},
		{"PR closed with no bash stage", "pull_request_target", "false", "", "closed", "", "retro"},
		{"/fs-retro on a PR routed to retro", "issue_comment", "true", "retro", "created", "/fs-retro", "retro"},
		{"/fs-retro on a PR bash denied", "issue_comment", "true", "", "created", "/fs-retro look at the fix loop", "retro"},
		{"/fs-retro on an issue", "issue_comment", "false", "retro", "created", "/fs-retro.", "retro"},
		{"/fs-retro on a later line is a plain PR comment", "issue_comment", "true", "", "created", "see\n/fs-retro", "review"},
		{"/fs-review on a PR", "issue_comment", "true", "review", "created", "/fs-review", "review"},
		{"issue event with no bash stage", "issues", "false", "", "opened", "", "triage"},
		{"issue event routed to triage", "issues", "false", "triage", "labeled", "", "triage"},
		{"issue event routed to code", "issues", "false", "code", "labeled", "", "code"},
		{"issue comment", "issue_comment", "false", "", "created", "thanks", "triage"},
		{"/fs-triage on an issue routed to triage", "issue_comment", "false", "triage", "created", "/fs-triage", "triage"},
		{"/fs-triage on a PR with no bash stage", "issue_comment", "true", "", "created", "/fs-triage", "triage"},
		{"/fs-triage on a PR routed to triage", "issue_comment", "true", "triage", "created", "/fs-triage", "triage"},
		{"/fs-prioritize on an issue with no bash stage", "issue_comment", "false", "", "created", "/fs-prioritize now", "prioritize"},
		{"/fs-prioritize on a PR routed to prioritize", "issue_comment", "true", "prioritize", "created", "/fs-prioritize", "prioritize"},
		{"/fs-code on an issue routed to code", "issue_comment", "false", "code", "created", "/fs-code", "code"},
		{"/fs-fix on a PR routed to fix", "issue_comment", "true", "fix", "created", "/fs-fix", "fix"},
		{"review stage on an issue comment does not fit", "issue_comment", "false", "review", "created", "/fs-review", ""},
		{"retro stage on an open PR event does not fit", "pull_request_target", "false", "retro", "opened", "", ""},
		{"review stage on a closed PR does not fit", "pull_request_target", "false", "review", "closed", "", ""},
		// pull_request (the shim trigger since #9221) selects like pull_request_target.
		{"pull_request event with no bash stage", "pull_request", "false", "", "opened", "", "review"},
		{"pull_request event routed to review", "pull_request", "false", "review", "synchronize", "", "review"},
		{"pull_request event routed to fix", "pull_request", "false", "fix", "opened", "", "fix"},
		{"pull_request closed routed to retro", "pull_request", "false", "retro", "closed", "", "retro"},
		{"pull_request closed with no bash stage", "pull_request", "false", "", "closed", "", "retro"},
		{"retro stage on an open pull_request does not fit", "pull_request", "false", "retro", "opened", "", ""},
		{"review stage on a closed pull_request does not fit", "pull_request", "false", "review", "closed", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := optInEnv(tc.event, tc.isPR, tc.stage)
			env["EVENT_ACTION"] = tc.action
			env["COMMENT_BODY"] = tc.comment
			got := runRouteStep(t, "Detect CEL route opt-in", env, files)
			assert.Equal(t, tc.wantAgent, got.outputs["agent"])
			// Code and fix have no entry in files, so they do not opt in;
			// the agent output alone sends them to the mode gate.
			optsIn := tc.wantAgent != "" && tc.wantAgent != "code" && tc.wantAgent != "fix"
			assert.Equal(t, map[bool]string{true: "true", false: "false"}[optsIn], got.outputs["opt_in"])
		})
	}
}

// TestCELRouteOptIn_PerAgentEntry checks that the candidate entry must be
// the chosen agent's: a triage entry does not opt a prioritize comment in.
func TestCELRouteOptIn_PerAgentEntry(t *testing.T) {
	requireYQ(t)
	files := map[string]string{".fullsend/config.yaml": "agents:\n  - name: triage\n    trigger: \"true\"\n"}
	env := optInEnv("issue_comment", "false", "")
	env["COMMENT_BODY"] = "/fs-prioritize"
	got := runRouteStep(t, "Detect CEL route opt-in", env, files)
	assert.Equal(t, "prioritize", got.outputs["agent"])
	assert.Equal(t, "false", got.outputs["opt_in"])

	env["COMMENT_BODY"] = "/fs-triage"
	got = runRouteStep(t, "Detect CEL route opt-in", env, files)
	assert.Equal(t, "triage", got.outputs["agent"])
	assert.Equal(t, "true", got.outputs["opt_in"])

	// A review-only trigger (#8733 users) keeps bash retro and triage.
	reviewOnly := map[string]string{".fullsend/config.yaml": "agents:\n  - name: review\n    trigger: \"true\"\n"}
	for _, tc := range []struct {
		name, event, isPR, stage, action, comment, wantAgent string
	}{
		{"PR closed", "pull_request_target", "false", "retro", "closed", "", "retro"},
		{"/fs-retro on a PR", "issue_comment", "true", "retro", "created", "/fs-retro", "retro"},
		{"issue opened", "issues", "false", "triage", "opened", "", "triage"},
	} {
		t.Run("review only/"+tc.name, func(t *testing.T) {
			env := optInEnv(tc.event, tc.isPR, tc.stage)
			env["EVENT_ACTION"] = tc.action
			env["COMMENT_BODY"] = tc.comment
			got := runRouteStep(t, "Detect CEL route opt-in", env, reviewOnly)
			assert.Equal(t, tc.wantAgent, got.outputs["agent"])
			assert.Equal(t, "false", got.outputs["opt_in"])
		})
	}
}

func TestFinalizeStage_KeepsTriggerSource(t *testing.T) {
	env := finalizeEnv("fix", "", "", "")
	env["BASH_TRIGGER_SOURCE"] = "alice"
	got := runRouteStep(t, "Finalize stage", env, nil)
	assert.Equal(t, "fix", got.outputs["stage"])
	assert.Equal(t, "alice", got.outputs["trigger_source"])
}

func TestBashRouteClosedPRRequiresWrite(t *testing.T) {
	requireBash4(t)
	const ghStub = `#!/usr/bin/env bash
if [[ "${MOCK_PERMISSION_ERROR:-}" == "true" ]]; then
  echo "permission lookup unavailable" >&2
  exit 1
fi
printf '%s\n' "${MOCK_PERMISSION_ROLE:-none}"
`
	cases := []struct {
		name      string
		role      string
		lookupErr bool
		wantStage string
	}{
		{name: "write actor is authorized", role: "write", wantStage: "retro"},
		{name: "admin actor is authorized", role: "admin", wantStage: "retro"},
		{name: "triage actor is denied", role: "triage"},
		{name: "read actor is denied", role: "read"},
		{name: "actor with no permission is denied", role: "none"},
		{name: "permission lookup failure is denied", lookupErr: true},
	}
	// pull_request is the shim trigger since #9221; a same-repo close
	// follows the same write threshold as pull_request_target.
	for _, event := range []string{"pull_request_target", "pull_request"} {
		for _, tc := range cases {
			t.Run(event+"/"+tc.name, func(t *testing.T) {
				env := map[string]string{
					"EVENT_NAME":           event,
					"EVENT_ACTION":         "closed",
					"EVENT_SENDER_LOGIN":   "closer",
					"GITHUB_REPOSITORY":    "org/repo",
					"PR_HEAD_REPO":         "org/repo",
					"PR_BASE_REPO":         "org/repo",
					"MOCK_PERMISSION_ROLE": tc.role,
				}
				if tc.lookupErr {
					env["MOCK_PERMISSION_ERROR"] = "true"
				}
				got := runRouteStep(t, "Determine stage", env, map[string]string{"bin/gh": ghStub})
				assert.Equal(t, tc.wantStage, got.outputs["stage"])
			})
		}
	}
}

func TestFinalizeStage_CELRoute(t *testing.T) {
	withOptIn := func(outcome string) map[string]string {
		env := finalizeEnv("review", "", "", "")
		env["CEL_OPT_IN_OUTCOME"] = outcome
		return env
	}
	retro := func(bashStage, decision string) map[string]string {
		env := finalizeEnv(bashStage, "success", "success", decision)
		env["ROUTE_AGENT"] = "retro"
		env["CLOSED_PULL_REQUEST"] = "true"
		return env
	}
	retroCommand := func(bashStage string) map[string]string {
		env := finalizeEnv(bashStage, "success", "failure", "")
		env["ROUTE_AGENT"] = "retro"
		return env
	}
	retroSlashCommand := func(bashStage string) map[string]string {
		env := finalizeEnv(bashStage, "success", "success", "run")
		env["ROUTE_AGENT"] = "retro"
		env["EVENT_NAME"] = "issue_comment"
		env["COMMENT_BODY"] = "/fs-retro"
		return env
	}
	withAgent := func(env map[string]string, agent string) map[string]string {
		env["ROUTE_AGENT"] = agent
		return env
	}
	badAgent := finalizeEnv("", "success", "success", "run")
	badAgent["ROUTE_AGENT"] = "review; rm -rf /"
	hostile := finalizeEnv("review", "success", "success", "skip")
	hostile["CEL_ROUTE_REASON"] = "bad\r\n::error::pwned 100%"
	hostile["CEL_ROUTE_HARNESS"] = "x\x1b::warning::y"
	cases := []struct {
		name        string
		env         map[string]string
		wantStage   string
		wantLog     string
		wantSummary string
		wantNoLog   string
	}{
		{
			name: "run sets the agent's stage where bash chose nothing",
			env:  finalizeEnv("", "success", "success", "run"), wantStage: "review", wantSummary: "review_route=cel",
			wantLog: "::notice::CEL route (review): bash=none cel=run",
		},
		{
			name: "skip clears the agent's bash stage",
			env:  finalizeEnv("review", "success", "success", "skip"), wantStage: "", wantSummary: "review_route=cel",
		},
		{
			name: "skip with no bash stage keeps none",
			env:  finalizeEnv("", "success", "success", "skip"), wantStage: "",
		},
		{
			name: "bash decision keeps the bash stage",
			env:  finalizeEnv("review", "success", "success", "bash"), wantStage: "review", wantSummary: "review_route=bash",
		},
		{
			name: "CEL steps not run keeps another bash stage silently",
			env:  finalizeEnv("retro", "", "", ""), wantStage: "retro", wantNoLog: "::",
		},
		{
			name: "CEL steps skipped keeps the bash stage silently",
			env:  finalizeEnv("review", "skipped", "skipped", ""), wantStage: "review", wantNoLog: "::",
		},
		{
			name: "a failed review evaluation keeps the bash stage and reports an error",
			env:  finalizeEnv("review", "success", "failure", ""), wantStage: "review", wantLog: "::error::CEL route failed",
		},
		{
			name: "a failed review config checkout keeps the bash stage and reports an error",
			env:  finalizeEnv("review", "failure", "", ""), wantStage: "review", wantLog: "::error::CEL route failed",
		},
		{
			name: "a failed opt-in step cannot establish the modes",
			env:  withOptIn("failure"), wantStage: "", wantLog: "::error::Trigger mode check failed",
		},
		{
			name: "dynamic values cannot inject workflow commands",
			env:  hostile, wantStage: "",
			wantLog:   "reason=bad: :error: :pwned 100%25 harness=x: :warning: :y\n",
			wantNoLog: "\n::error::",
		},
		{
			name: "retro skip clears a closed PR's bash retro stage",
			env:  retro("retro", "skip"), wantStage: "", wantSummary: "retro_route=cel",
			wantLog: "::notice::CEL route (retro): bash=retro cel=skip",
		},
		{
			name: "authorized close keeps retro when CEL trigger matches",
			env:  retro("retro", "run"), wantStage: "retro", wantSummary: "retro_route=cel",
		},
		{
			name: "retro run cannot promote an empty bash stage for a closed PR",
			env:  retro("", "run"), wantStage: "", wantSummary: "retro_route=cel",
			wantLog: "CEL retro run denied because the Bash route did not authorize retro",
		},
		{
			name: "retro command run cannot promote a Bash-denied slash command",
			env:  retroSlashCommand(""), wantStage: "", wantSummary: "retro_route=cel",
			wantLog: "CEL retro run denied because the Bash route did not authorize retro",
		},
		{
			name: "retro bash decision keeps the bash stage",
			env:  retro("retro", "bash"), wantStage: "retro", wantSummary: "retro_route=bash",
		},
		{
			name: "closed PR with no CEL route candidate keeps the authorized bash stage",
			env: func() map[string]string {
				env := finalizeEnv("retro", "skipped", "skipped", "")
				env["CLOSED_PULL_REQUEST"] = "true"
				return env
			}(), wantStage: "retro",
		},
		{
			name: "closed PR with CEL evaluation failure drops the bash fallback",
			env: func() map[string]string {
				env := retro("retro", "")
				env["CEL_ROUTE_OUTCOME"] = "failure"
				return env
			}(), wantStage: "", wantLog: "CEL routing failed for a closed pull request; skipping retro",
		},
		{
			name: "closed PR with CEL config failure drops the bash fallback",
			env: func() map[string]string {
				env := retro("retro", "")
				env["CEL_CONFIG_OUTCOME"] = "failure"
				return env
			}(), wantStage: "", wantLog: "CEL routing failed for a closed pull request; skipping retro",
		},
		{
			name: "closed PR with CEL opt-in failure drops the bash fallback",
			env: func() map[string]string {
				env := withOptIn("failure")
				env["CLOSED_PULL_REQUEST"] = "true"
				return env
			}(), wantStage: "", wantLog: "CEL routing failed for a closed pull request; skipping retro",
		},
		{
			name: "failed on-demand retro CEL route keeps its authorized bash stage",
			env:  retroCommand("retro"), wantStage: "retro", wantLog: "CEL route failed; keeping the bash stage",
		},
		{
			name: "run sets triage where bash chose nothing",
			env:  withAgent(finalizeEnv("", "success", "success", "run"), "triage"), wantStage: "triage", wantSummary: "triage_route=cel",
			wantLog: "::notice::CEL route (triage): bash=none cel=run",
		},
		{
			name: "skip clears a bash triage stage",
			env:  withAgent(finalizeEnv("triage", "success", "success", "skip"), "triage"), wantStage: "", wantSummary: "triage_route=cel",
		},
		{
			name: "run sets prioritize where bash chose nothing",
			env:  withAgent(finalizeEnv("", "success", "success", "run"), "prioritize"), wantStage: "prioritize", wantSummary: "prioritize_route=cel",
		},
		{
			name: "skip clears a bash prioritize stage",
			env:  withAgent(finalizeEnv("prioritize", "success", "success", "skip"), "prioritize"), wantStage: "", wantSummary: "prioritize_route=cel",
		},
		{
			name: "an unexpected agent name keeps the bash stage",
			env:  badAgent, wantStage: "", wantLog: "::error::CEL route failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runRouteStep(t, "Finalize stage", tc.env, nil)
			assert.Equal(t, tc.wantStage, got.outputs["stage"])
			if tc.wantLog != "" {
				assert.Contains(t, got.stdout, tc.wantLog)
			}
			if tc.wantNoLog != "" {
				assert.NotContains(t, got.stdout, tc.wantNoLog)
			}
			if tc.wantSummary != "" {
				assert.Contains(t, got.summary, tc.wantSummary)
			}
		})
	}
}

// TestCELRouteStepsGatedAndIsolated checks the route job wiring: the bash
// step runs first under id bash-route; the opt-in step runs only for PR and
// comment events; every other CEL step continues on error behind it; and
// "Finalize stage" (id route) always runs, last before validation.
func TestCELRouteStepsGatedAndIsolated(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	assert.NotContains(t, string(content), "FULLSEND_CEL_ROUTING_REVIEW", "routing is opted into by trigger, not a variable")
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Name            string `yaml:"name"`
				ID              string `yaml:"id"`
				If              string `yaml:"if"`
				ContinueOnError bool   `yaml:"continue-on-error"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &wf))

	order := map[string]int{}
	seen := 0
	for i, step := range wf.Jobs["route"].Steps {
		if step.ID != "" {
			order[step.ID] = i
		}
		if step.Name == "Validate routed stage" {
			order["validate"] = i
		}
		if step.ID == "route" {
			assert.Empty(t, step.If, "Finalize stage must always run")
			assert.False(t, step.ContinueOnError, "Finalize stage writes the stage outputs; a failure must fail the job")
		}
		if !strings.Contains(step.Name, "CEL route") {
			continue
		}
		seen++
		assert.True(t, step.ContinueOnError, "step %q must continue on error", step.Name)
		switch step.ID {
		case "cel-opt-in":
			assert.Equal(t, "${{ github.event_name == 'pull_request_target' || (github.event_name == 'pull_request' && (github.event.pull_request.head.repo.full_name == github.event.pull_request.base.repo.full_name && github.actor != 'dependabot[bot]')) || github.event_name == 'pull_request_review' || github.event_name == 'issue_comment' || github.event_name == 'issues' || (github.event_name == 'workflow_run' && steps.bash-route.outputs.event_action != '') }}", step.If,
				"CEL routing covers same-repo pull_request events and never a fork or Dependabot PR on pull_request (#9221); a fork PR comes in as the shim's workflow_run once Determine stage rebuilt its event")
		case "cel-config":
			assert.Equal(t, "steps.cel-opt-in.outputs.opt_in == 'true'", step.If)
		default:
			assert.True(t, strings.HasPrefix(step.If, "steps.cel-config.outcome == 'success'"),
				"step %q must be gated on the cel-config step, got if: %q", step.Name, step.If)
		}
	}
	assert.GreaterOrEqual(t, seen, 4, "expected the CEL route steps in the route job")
	assert.Less(t, order["bash-route"], order["cel-opt-in"], "bash routing runs before the CEL steps")
	assert.Less(t, order["cel-opt-in"], order["cel-config"])
	assert.Less(t, order["cel-route"], order["route"], "Finalize stage runs after the CEL evaluation")
	assert.Less(t, order["route"], order["validate"], "Finalize stage runs before the stage is validated")
}

// TestEvaluateCELReviewRouteStep runs the "Evaluate CEL route" script
// against a stub fullsend binary and checks the step outputs it writes.
func TestEvaluateCELRouteStep(t *testing.T) {
	script := extractReusableDispatchStepScript(t, "route", "Evaluate CEL route")
	cases := []struct {
		name       string
		cliOutput  string
		cliExit    int
		modeGate   string
		wantErr    bool
		wantOutput string
		wantLog    string
	}{
		{
			name:       "decision is written to the step outputs",
			cliOutput:  `{"agent":"review","decision":"run","reason":"trigger matched","harness":"agents@abc"}`,
			wantOutput: "decision=run\nreason=trigger matched\nharness=agents@abc\n",
		},
		{
			name:       "missing harness is written empty",
			cliOutput:  `{"agent":"review","decision":"bash","reason":"resolved harness has no trigger"}`,
			wantOutput: "decision=bash\nreason=resolved harness has no trigger\nharness=\n",
		},
		{name: "unknown decision fails the step", cliOutput: `{"decision":"maybe"}`, wantErr: true},
		{
			name: "older CLI can silently ignore a mode on review", modeGate: "true",
			cliOutput: `{"agent":"review","decision":"bash"}`, wantErr: true,
			wantLog: "Trigger modes require a dispatch CLI with config schema 5",
		},
		{
			name: "unreadable config requires a compatible CLI", modeGate: "unknown",
			cliOutput: `{"agent":"review","decision":"run","config_schema":4}`, wantErr: true,
			wantLog: "Trigger modes require a dispatch CLI with config schema 5",
		},
		{
			name: "current CLI can keep the bash stage after checking modes", modeGate: "true",
			cliOutput:  `{"agent":"review","decision":"bash","config_schema":5}`,
			wantOutput: "decision=bash\nreason=\nharness=\n",
		},
		{
			name:      "an unknown decision is escaped in the error",
			cliOutput: `{"decision":"x\n::error::pwned %0A"}`, wantErr: true,
			wantLog: "::error::Unexpected CEL route decision: x: :error: :pwned %250A\n",
		},
		{name: "CLI failure fails the step", cliExit: 1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			runnerTemp := filepath.Join(dir, "runner-temp")
			bin := filepath.Join(runnerTemp, "fullsend")
			require.NoError(t, os.MkdirAll(bin, 0o755))
			stub := "#!/bin/sh\nprintf '%s\\n' '" + tc.cliOutput + "'\nexit " + map[bool]string{true: "1", false: "0"}[tc.cliExit != 0] + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(stub), 0o755))
			outPath := filepath.Join(dir, "output")
			require.NoError(t, os.WriteFile(outPath, nil, 0o644))

			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"RUNNER_TEMP=" + runnerTemp,
				"GITHUB_OUTPUT=" + outPath,
				"EVENT_ACTION=opened",
				"ROUTE_AGENT=review",
				"MODE_GATE=" + tc.modeGate,
			}
			out, err := cmd.CombinedOutput()
			if tc.wantErr {
				require.Error(t, err, "step should fail:\n%s", out)
				assert.Contains(t, string(out), tc.wantLog)
				assert.NotContains(t, string(out), "\n::error::pwned")
				return
			}
			require.NoError(t, err, "step failed:\n%s", out)
			got, err := os.ReadFile(outPath)
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutput, string(got))
		})
	}
}

func runReviewDedupWorkflowStep(t *testing.T, stepName, decision string, exitCode int, withBinary bool) routeStepRun {
	t.Helper()
	script := extractReusableDispatchStepScript(t, "route", stepName)
	dir := t.TempDir()
	runnerTemp := filepath.Join(dir, "runner-temp")
	outputPath := filepath.Join(dir, "output")
	summaryPath := filepath.Join(dir, "summary")
	require.NoError(t, os.WriteFile(outputPath, nil, 0o644))
	require.NoError(t, os.WriteFile(summaryPath, nil, 0o644))
	if withBinary {
		bin := filepath.Join(runnerTemp, "fullsend-review-dedup", "fullsend")
		require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o755))
		stub := "#!/bin/sh\nprintf '%s\\n' \"$DEDUP_DECISION\"\nexit \"${DEDUP_EXIT:-0}\"\n"
		require.NoError(t, os.WriteFile(bin, []byte(stub), 0o755))
	}
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"RUNNER_TEMP=" + runnerTemp,
		"GITHUB_OUTPUT=" + outputPath,
		"GITHUB_STEP_SUMMARY=" + summaryPath,
		"DEDUP_DECISION=" + decision,
		"DEDUP_EXIT=" + strconv.Itoa(exitCode),
		"GH_TOKEN=test-token",
		"REVIEW_TOKEN=test-token",
		"SOURCE_REPO=owner/repo",
		"PR_NUMBER=1",
		"FULLSEND_APP_SET=fullsend-ai",
		"REVIEW_APP_CLIENT_ID=client",
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s failed:\n%s", stepName, out)
	contents, err := os.ReadFile(outputPath)
	require.NoError(t, err)
	outputs := map[string]string{}
	for _, line := range strings.Split(strings.TrimRight(string(contents), "\n"), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			outputs[key] = value
		}
	}
	return routeStepRun{outputs: outputs, stdout: string(out)}
}

func TestHarnessDispatchTriggerModeSchema(t *testing.T) {
	requireYQ(t)
	script := extractReusableDispatchStepScript(t, "harness-dispatch", "Run fullsend dispatch")
	script = strings.ReplaceAll(script, "${{ steps.triggers.outputs.has_triggers }}", "true")
	const agent = "agents:\n  - name: Lint\n    source: harness/lint.yaml\n"
	const restricted = agent + "    trigger_modes: {manual: false}\n"
	const matrix = `{"include":[{"agent":"Lint"}]}`
	const upgrade = "config schema 5"
	const failedYQ = "#!/bin/sh\nprintf 'cannot parse\\n::warning::100%%\\r\\n' >&2\nexit 1\n"
	for _, tc := range []struct {
		name, overlay, base, schema, yqStub, wantErr string
	}{
		{"old CLI returns a matrix", restricted, "", matrix, "", upgrade},
		{"unknown flag", restricted, "", "", "", upgrade},
		{"old schema in base", agent, restricted, "4", "", upgrade},
		{"malformed response", restricted, "", "5x", "", upgrade},
		{"unreadable base", agent, "agents: [", "4", "", "could not read .fullsend/config.base.yaml with yq"},
		{"yq diagnostic", agent, "", "4", failedYQ, "could not read .fullsend/config.yaml with yq (cannot parse: :warning: :100%25)"},
		{"no count", agent, "", "4", "#!/bin/sh\nexit 0\n", "invalid yq result for .fullsend/config.yaml"},
		{"multiple counts", agent, "", "4", "#!/bin/sh\nprintf '0\\n1\\n'\n", "invalid yq result for .fullsend/config.yaml"},
		{"aliased suppression", "modes: &m {bot: false}\n" + agent + "    trigger_modes: *m\n", "", "4", "", upgrade},
		{"no modes", agent, "", "", "", ""},
		{"inherited defaults", agent + "    trigger_modes: {human: null}\n", "", "", "", ""},
		{"current CLI", restricted, "", "5", failedYQ, ""},
		{"newer CLI", agent, restricted, "10", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := filepath.Join(dir, ".fullsend")
			require.NoError(t, os.Mkdir(cfg, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(cfg, "config.yaml"), []byte(tc.overlay), 0o644))
			if tc.base != "" {
				require.NoError(t, os.WriteFile(filepath.Join(cfg, "config.base.yaml"), []byte(tc.base), 0o644))
			}
			const stub = `#!/bin/sh
if [ "$2" = "--print-config-schema" ]; then
  [ -n "$SCHEMA" ] || exit 1
  echo "$SCHEMA"
else
  echo '` + matrix + `'
fi
`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fullsend"), []byte(stub), 0o755))
			if tc.yqStub != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "yq"), []byte(tc.yqStub), 0o755))
			}
			outPath := filepath.Join(dir, "output")
			require.NoError(t, os.WriteFile(outPath, nil, 0o644))
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "EVENT_ACTION=created",
				"GITHUB_OUTPUT=" + outPath, "SCHEMA=" + tc.schema}
			log, err := cmd.CombinedOutput()
			out, readErr := os.ReadFile(outPath)
			require.NoError(t, readErr)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, string(log), tc.wantErr)
				if tc.wantErr != upgrade {
					assert.NotContains(t, string(log), upgrade)
					assert.NotContains(t, string(log), "::warning::")
				}
				assert.Empty(t, out, "never publish a matrix from an incompatible CLI")
				return
			}
			require.NoError(t, err, "%s", log)
			assert.Contains(t, string(out), matrix)
		})
	}
}

func TestReviewDedupWorkflowGlue(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "defaults_root: .fullsend/.defaults")
	assert.Contains(t, string(content), "run: ln -s .fullsend/.defaults .defaults")

	t.Run("check unchanged review diff", func(t *testing.T) {
		tests := []struct {
			name       string
			decision   string
			exitCode   int
			withBinary bool
			want       map[string]string
			wantLog    string
		}{
			{name: "skip", decision: "skip=true\nprior_url=https://example.test/review", withBinary: true, want: map[string]string{"skip": "true", "prior_url": "https://example.test/review"}},
			{name: "full review", decision: "skip=false", withBinary: true, want: map[string]string{"skip": "false"}},
			{name: "cli failure", decision: "skip=false", exitCode: 1, withBinary: true, want: map[string]string{"skip": "false"}, wantLog: "Review deduplication CLI failed"},
			{name: "missing binary", want: map[string]string{"skip": "false"}, wantLog: "Review deduplication CLI unavailable"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				got := runReviewDedupWorkflowStep(t, "Check unchanged review diff", tc.decision, tc.exitCode, tc.withBinary)
				assert.Equal(t, tc.want, got.outputs)
				if tc.wantLog != "" {
					assert.Contains(t, got.stdout, tc.wantLog)
				}
			})
		}
	})

	t.Run("publish gate", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			decision string
			want     string
		}{
			{name: "published", decision: "skipped=true", want: "true"},
			{name: "not published", decision: "skipped=false", want: "false"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := runReviewDedupWorkflowStep(t, "Publish review skip note", tc.decision, 0, true)
				assert.Equal(t, tc.want, got.outputs["skipped"])
			})
		}
	})
}

// TestValidateAgentsConfigStep_AcceptsOverrideOnlySettings runs the route
// job's yq "Validate agents config" step: an entry without a source is valid
// when it sets any setting config.AgentEntry.HasSettings counts, including
// trigger (the review routing opt-in), subagents, and entities bindings.
func TestValidateAgentsConfigStep_AcceptsOverrideOnlySettings(t *testing.T) {
	requireYQ(t)
	script := extractReusableDispatchStepScript(t, "route", "Validate agents config")
	cases := []struct {
		name    string
		config  string
		wantErr bool
	}{
		{"trigger only", "agents:\n  - name: review\n    trigger: >-\n      event.transition.kind == \"comment_added\"\n", false},
		{"modes only", "agents:\n  - name: review\n    trigger_modes: {bot: false}\n", false},
		{"empty modes", "agents:\n  - name: review\n    trigger_modes: {}\n", true},
		{"null modes", "agents:\n  - name: review\n    trigger_modes: {human: null}\n", true},
		{"subagents only", "agents:\n  - name: review\n    subagents:\n      default: sonnet\n", false},
		{"entities only", "agents:\n  - name: code\n    entities:\n      source: [jira]\n      target: [native]\n", false},
		{"model only", "agents:\n  - name: triage\n    model: opus\n", false},
		{"name only", "agents:\n  - name: review\n", true},
		{"unquoted boolean trigger", "agents:\n  - name: review\n    trigger: false\n", false},
		{"blank trigger", "agents:\n  - name: review\n    trigger: \"  \"\n", true},
		{"empty trigger", "agents:\n  - name: review\n    trigger: \"\"\n", true},
		{"harness block only", "agents:\n  - name: review\n    harness:\n      timeout_minutes: 30\n", false},
		{"harness block as an alias", "agents:\n  - name: code\n    harness: &blk\n      timeout_minutes: 90\n  - name: fix\n    harness: *blk\n", false},
		{"empty harness block", "agents:\n  - name: review\n    harness: {}\n", true},
		{"null harness block", "agents:\n  - name: review\n    harness: ~\n", true},
		{"empty entities block", "agents:\n  - name: code\n    entities: {}\n", true},
		{"null entities block", "agents:\n  - name: code\n    entities: ~\n", true},
		{"name only beside a bad merge key", "x: &s hello\nother:\n  <<: *s\nagents:\n  - name: review\n", true},
	}
	run := func(t *testing.T, base, config string) (string, error) {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".fullsend"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".fullsend", "config.yaml"), []byte(config), 0o644))
		if base != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".fullsend", "config.base.yaml"), []byte(base), 0o644))
		}
		cmd := exec.Command("bash", "-c", script)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run(t, "", tc.config)
			if tc.wantErr {
				require.Error(t, err, "%s", out)
				assert.Contains(t, out, "without a source field")
				assert.Contains(t, out, "trigger, trigger_modes, harness or entities")
				return
			}
			require.NoError(t, err, "%s", out)
		})
	}

	// The config.base.yaml entry of the same name completes a name-only entry, as the Go keyed merge does.
	nameOnly := "agents:\n  - name: lint\n"
	layered := []struct {
		name    string
		base    string
		config  string
		wantErr bool
	}{
		{"base block", "agents:\n  - name: lint\n    harness:\n      timeout_minutes: 30\n", nameOnly, false},
		{"base modes", "agents:\n  - name: lint\n    trigger_modes: {manual: false}\n", nameOnly, false},
		{"base empty modes", "agents:\n  - name: lint\n    trigger_modes: {}\n", nameOnly, true},
		{"base entities", "agents:\n  - name: lint\n    entities:\n      source: [jira]\n      target: [native]\n", nameOnly, false},
		{"base empty entities block", "agents:\n  - name: lint\n    entities: {}\n", nameOnly, true},
		{"base null entities block", "agents:\n  - name: lint\n    entities: ~\n", nameOnly, true},
		{"base source as a string", "agents:\n  - harness/lint.yaml\n", nameOnly, false},
		{"base source in a map", "agents:\n  - source: https://example.com/harness/Lint.yaml#sha256=abc\n", nameOnly, false},
		{"base turns the agent off", "agents:\n  - name: lint\n    enabled: false\n", nameOnly, false},
		{"base turns the agent off, entry turns it on", "agents:\n  - name: lint\n    enabled: false\n", "agents:\n  - name: lint\n    enabled: true\n", true},
		{"base has no such agent", "agents:\n  - name: other\n    model: opus\n", nameOnly, true},
	}
	for _, tc := range layered {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run(t, tc.base, tc.config)
			if tc.wantErr {
				require.Error(t, err, "%s", out)
				assert.Contains(t, out, "without a source field")
				assert.Contains(t, out, "trigger, trigger_modes, harness or entities")
				return
			}
			require.NoError(t, err, "%s", out)
		})
	}

	// A yq failure is reported; fullsend run validates the entries again.
	t.Run("a bad merge key in an entry is reported", func(t *testing.T) {
		out, err := run(t, "", "x: &s hello\nagents:\n  - name: review\n    model: opus\n    <<: *s\n")
		require.NoError(t, err, "%s", out)
		assert.Contains(t, out, "::warning::yq failed checking agent entries")
	})
	t.Run("an unreadable config.base.yaml is reported", func(t *testing.T) {
		out, err := run(t, "agents:\n  - name: lint\n    model: *nope\n", nameOnly)
		require.NoError(t, err, "%s", out)
		assert.Contains(t, out, "::warning::yq failed reading agent entries from config.base.yaml")
	})
}

// TestValidateAgentsConfigStepTracksHasSettingsFields prevents the Route
// workflow's yq precheck from drifting when AgentEntry.HasSettings gains a
// new setting. The workflow must stay lightweight because it runs before the
// dispatch CLI is installed, so parity is enforced by this repository test.
func TestValidateAgentsConfigStepTracksHasSettingsFields(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "internal", "config", "config.go"))
	require.NoError(t, err)
	file, err := parser.ParseFile(token.NewFileSet(), "config.go", content, 0)
	require.NoError(t, err)

	structFields := map[string]string{}
	var hasSettings *ast.FuncDecl
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.TypeSpec:
			if n.Name.Name != "AgentEntry" {
				return true
			}
			st, ok := n.Type.(*ast.StructType)
			if !ok {
				return true
			}
			for _, field := range st.Fields.List {
				if len(field.Names) == 0 || field.Tag == nil {
					continue
				}
				tag := reflect.StructTag(strings.Trim(field.Tag.Value, "`"))
				yamlName := strings.Split(tag.Get("yaml"), ",")[0]
				if yamlName != "" && yamlName != "-" {
					structFields[field.Names[0].Name] = yamlName
				}
			}
		case *ast.FuncDecl:
			if n.Name.Name == "HasSettings" {
				hasSettings = n
			}
		}
		return true
	})
	require.NotNil(t, hasSettings)
	require.Len(t, hasSettings.Recv.List, 1)
	require.Len(t, hasSettings.Recv.List[0].Names, 1)
	receiver := hasSettings.Recv.List[0].Names[0].Name

	settings := map[string]bool{}
	hasHarnessBlocks := false
	ast.Inspect(hasSettings.Body, func(node ast.Node) bool {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if selector.Sel.Name == "HarnessBlocks" {
			hasHarnessBlocks = true
		}
		base, ok := selector.X.(*ast.Ident)
		if !ok || base.Name != receiver {
			return true
		}
		if yamlName, ok := structFields[selector.Sel.Name]; ok {
			settings[yamlName] = true
		}
		return true
	})
	if hasHarnessBlocks {
		settings["harness"] = true
	}
	require.NotEmpty(t, settings)

	script := extractReusableDispatchStepScript(t, "route", "Validate agents config")
	checks := make(map[string]string, 2)
	for _, marker := range []string{"BAD_SOURCE=$(yq", "BASE_ENTRIES=$(yq"} {
		start := strings.Index(script, marker)
		require.GreaterOrEqual(t, start, 0, "Route precheck must define %s", marker)
		end := strings.IndexByte(script[start:], '\n')
		if end < 0 {
			end = len(script) - start
		}
		checks[marker] = script[start : start+end]
	}
	for yamlName := range settings {
		for marker, expression := range checks {
			assert.Contains(t, expression, "."+yamlName, "%s must account for AgentEntry.HasSettings field %q", marker, yamlName)
		}
	}
}

// Keep the gha_text copies in the route and harness steps identical.
func TestCELRouteSanitizerCopiesMatch(t *testing.T) {
	definition := func(job, step string) string {
		t.Helper()
		script := extractReusableDispatchStepScript(t, job, step)
		start := strings.Index(script, "gha_text() {")
		require.GreaterOrEqual(t, start, 0, "step %q must define gha_text", step)
		end := strings.Index(script[start:], "\n}\n")
		require.Greater(t, end, 0)
		return script[start : start+end]
	}
	want := definition("route", "Detect CEL route opt-in")
	assert.Equal(t, want, definition("route", "Evaluate CEL route"))
	assert.Equal(t, want, definition("route", "Finalize stage"))
	assert.Equal(t, want, definition("harness-dispatch", "Run fullsend dispatch"))
}
