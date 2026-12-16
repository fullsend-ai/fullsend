package scaffold

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// reusableWorkflow represents the workflow_call interface of a reusable workflow.
type reusableWorkflow struct {
	On struct {
		WorkflowCall struct {
			Inputs  map[string]workflowInput  `yaml:"inputs"`
			Secrets map[string]workflowSecret `yaml:"secrets"`
		} `yaml:"workflow_call"`
	} `yaml:"on"`
}

// TestReviewWorkflowKeepsThreadFetchAgentOwned verifies that the supported
// per-repo review workflow passes app identity through while the agent owns
// thread-fetch output placement.
func TestReviewWorkflowKeepsThreadFetchAgentOwned(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	workflow := string(content)
	start := strings.Index(workflow, "\n  review:\n")
	require.NotEqual(t, -1, start, "review job must be present")
	section := workflow[start:]
	if end := strings.Index(section, "\n  fix:\n"); end != -1 {
		section = section[:end]
	}

	assert.Contains(t, section, "FULLSEND_APP_SET: ${{ vars.FULLSEND_APP_SET || 'fullsend-ai' }}")
	assert.NotContains(t, section, "HUMAN_RESOLVED_FILE:")
	assert.NotContains(t, section, "HUMAN_RESOLVED_FETCH_SCRIPT:")
}

// TestStartupFailureReportingGuards verifies the workflow conditions that keep
// policy skips and cancellations from being reported as setup failures.
func TestStartupFailureReportingGuards(t *testing.T) {
	dispatch, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	dispatchText := string(dispatch)

	for _, agent := range []string{"triage", "code", "review", "fix", "retro", "prioritize", "harness"} {
		assert.Contains(t, dispatchText, "Report "+agent+" launch failure")
	}
	assert.Contains(t, dispatchText, "Report harness dispatch failure")
	assert.Contains(t, dispatchText, "steps.dispatch.outcome != 'success'")
	for _, line := range strings.Split(dispatchText, "\n") {
		if strings.Contains(line, "if: ${{ failure()") && strings.Contains(line, "steps.run-agent.outcome") {
			assert.Contains(t, line, "!cancelled()", "startup failure reporters must not run after cancellation")
		}
	}
	assert.Contains(t, dispatchText, "id: fork_guard")
	assert.Contains(t, dispatchText, "id: eligibility")
	assert.Contains(t, dispatchText, "steps.fork_guard.outputs.policy_skip != 'true'")
	assert.Contains(t, dispatchText, "steps.eligibility.outputs.policy_skip != 'true'")
	assert.Contains(t, dispatchText, "steps.review-body.outputs.policy_skip != 'true'")
	assert.NotContains(t, dispatchText, "fromJSON(matrix.event_payload)",
		"matrix.event_payload is already a structured object")
	assert.Contains(t, dispatchText, "source-system: ${{ matrix.event_payload._normalized_event.source.system || 'github' }}")
	assert.Contains(t, dispatchText, "status-comment-id: ${{ matrix.event_payload.comment.id }}")
	harnessDispatchStart := strings.Index(dispatchText, "\n  harness-dispatch:\n")
	harnessRunStart := strings.Index(dispatchText, "\n  harness-run:\n")
	require.NotEqual(t, -1, harnessDispatchStart, "harness-dispatch job must be present")
	require.NotEqual(t, -1, harnessRunStart, "harness-run job must be present")
	harnessDispatchText := dispatchText[harnessDispatchStart:harnessRunStart]
	harnessCheckoutSection := extractStepSection(t, harnessDispatchText, "Checkout caller repository")
	assert.Contains(t, harnessCheckoutSection,
		".defaults/.github/scripts/report-agent-startup-failure.sh",
		"harness-dispatch sparse checkout must include the vendored reporter")
	assert.Contains(t, harnessCheckoutSection,
		".fullsend/.defaults/.github/scripts/report-agent-startup-failure.sh",
		"harness-dispatch sparse checkout must include the .fullsend vendored reporter")
	harnessFailureSection := extractStepSection(t, dispatchText, "Report harness dispatch failure")
	assert.Contains(t, harnessFailureSection, `FULLSEND_FAILURE_SUMMARY="Harness dispatch failed; agents may not have run"`)
	assert.Contains(t, harnessFailureSection, `FULLSEND_FAILURE_STABLE_MARKER="true"`)
	prioritizeFailureSection := extractStepSection(t, dispatchText, "Report prioritize launch failure")
	assert.NotContains(t, prioritizeFailureSection, "FULLSEND_FAILURE_SUMMARY=")
	assert.NotContains(t, prioritizeFailureSection, "FULLSEND_FAILURE_STABLE_MARKER=")
	assert.GreaterOrEqual(t, strings.Count(dispatchText, `export FULLSEND_FAILURE_ROLE="coder"`), 2,
		"code and fix reporters must use the shared coder bot role")

	prioritize, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-prioritize.yml"))
	require.NoError(t, err)
	prioritizeText := string(prioritize)
	assert.Contains(t, prioritizeText, "failure-repo: ${{ inputs.source_repo }}")
	assert.Contains(t, prioritizeText, "mint_url: ${{ steps.resolve-mint.outputs.mint_url }}",
		"prioritize status token must use the config-derived mint URL")
	assert.NotContains(t, prioritizeText, "status-repo: ${{ inputs.source_repo }}")
	section := extractStepSection(t, prioritizeText, "Run prioritize agent")
	assert.Contains(t, section, "failure-repo:")
	assert.Contains(t, section, "failure-number:")
	assert.Contains(t, section, "source-system:")
	assert.Contains(t, section, "github_token: ${{ github.token }}")
	assert.Contains(t, section, "failure-token: ${{ steps.app-token.outputs.token || github.token }}")

	for _, agent := range []string{"code", "fix"} {
		t.Run(agent+" uses coder role for startup reporting", func(t *testing.T) {
			section := extractStepSection(t, dispatchText, "Run "+agent+" agent")
			assert.Contains(t, section, "agent: "+agent)
			assert.Contains(t, section, "role: coder",
				"the %s composite path must use the coder identity for startup-failure deduplication", agent)
		})
	}
}

type workflowInput struct {
	Required bool   `yaml:"required"`
	Type     string `yaml:"type"`
	Default  string `yaml:"default"`
}

type workflowSecret struct {
	Required bool `yaml:"required"`
}

// callerWorkflow represents a workflow that calls reusable workflows via uses:.
type callerWorkflow struct {
	Jobs map[string]callerJob `yaml:"jobs"`
}

type callerJob struct {
	If          string            `yaml:"if"`
	Uses        string            `yaml:"uses"`
	With        map[string]string `yaml:"with"`
	Secrets     map[string]string `yaml:"secrets"`
	Concurrency *jobConcurrency   `yaml:"concurrency"`
}

// jobConcurrency decodes cancel-in-progress as a yaml.Node so tests can tell a
// literal YAML boolean (tag !!bool) from a quoted string such as "true" (tag
// !!str), which a Go bool field would decode identically.
type jobConcurrency struct {
	Group            string    `yaml:"group"`
	CancelInProgress yaml.Node `yaml:"cancel-in-progress"`
}

// assertLiteralTrue asserts that node is the unquoted YAML boolean true.
func assertLiteralTrue(t *testing.T, node yaml.Node, context string) {
	t.Helper()
	assert.Equal(t, yaml.ScalarNode, node.Kind,
		"%s: cancel-in-progress must be set to a scalar value", context)
	assert.Equal(t, "!!bool", node.Tag,
		"%s: cancel-in-progress must be a literal YAML boolean, not a quoted string (got %q)", context, node.Value)
	assert.Equal(t, "true", node.Value,
		"%s: cancel-in-progress must be true", context)
}

// reusableStageWorkflow includes workflow-level concurrency on reusable agent workflows.
type reusableStageWorkflow struct {
	Concurrency *jobConcurrency  `yaml:"concurrency"`
	On          reusableWorkflow `yaml:"on"`
}

type stageConcurrencyExpectation struct {
	groupPrefix string
	groupMust   []string
}

var thinCallerConcurrencyExpectations = map[string]stageConcurrencyExpectation{
	"prioritize": {
		groupPrefix: "fullsend-prioritize-",
		groupMust:   []string{"inputs.source_repo", "issue.number"},
	},
}

var reusableAgentConcurrencyExpectations = map[string]stageConcurrencyExpectation{
	"prioritize": {
		groupPrefix: "fullsend-prioritize-agent-",
		groupMust:   []string{"inputs.source_repo", "issue.number", "pull_request.number"},
	},
}

var dispatchStageConcurrencyExpectations = map[string]stageConcurrencyExpectation{
	"triage": {
		groupPrefix: "fullsend-triage-",
		groupMust:   []string{"github.repository", "github.event.issue.number", "github.event.pull_request.number"},
	},
	"code": {
		groupPrefix: "fullsend-code-",
		groupMust:   []string{"github.repository", "github.event.issue.number", "github.event.pull_request.number"},
	},
	"review": {
		groupPrefix: "fullsend-review-",
		groupMust:   []string{"github.repository", "github.event.pull_request.number", "github.event.issue.number"},
	},
	"fix": {
		groupPrefix: "fullsend-fix-",
		groupMust:   []string{"github.repository", "github.event.pull_request.number", "github.event.issue.number"},
	},
	"retro": {
		groupPrefix: "fullsend-retro-",
		groupMust:   []string{"github.repository", "github.event.pull_request.number", "github.event.issue.number"},
	},
	"prioritize": {
		groupPrefix: "fullsend-prioritize-",
		groupMust:   []string{"github.repository", "github.event.issue.number", "github.event.pull_request.number"},
	},
	// harness-run pins today's group key. When #7475 changes the key, update
	// these fragments in the same PR.
	"harness-run": {
		groupPrefix: "fullsend-harness-",
		groupMust:   []string{"matrix.agent", "github.repository", "matrix.status_repo", "matrix.status_number"},
	},
}

// dispatchNonAgentJobs lists reusable-dispatch.yml jobs that intentionally
// carry no concurrency expectation. Every other job in the workflow must have
// an entry in dispatchStageConcurrencyExpectations.
var dispatchNonAgentJobs = []string{"route", "harness-dispatch"}

// stepDeclRe matches a YAML step declaration line: "      - name: <marker>".
var stepDeclRe = regexp.MustCompile(`(?m)^      - name: (.+)$`)

// extractStepSection returns the YAML block for the step named marker in
// content. It fails the test if the marker doesn't match exactly one step
// declaration.
func extractStepSection(t *testing.T, content, marker string) string {
	t.Helper()

	var count int
	var matchStart int
	for _, loc := range stepDeclRe.FindAllStringSubmatchIndex(content, -1) {
		name := content[loc[2]:loc[3]]
		if name == marker {
			count++
			matchStart = loc[0]
		}
	}
	require.Equal(t, 1, count, "expected exactly one step named %q, found %d", marker, count)

	section := content[matchStart:]
	if rest := content[matchStart+1:]; stepDeclRe.FindStringIndex(rest) != nil {
		next := stepDeclRe.FindStringIndex(rest)
		section = content[matchStart : matchStart+1+next[0]]
	}
	return section
}

// reusableWorkflowRef extracts the reusable workflow filename from a uses: reference.
// Handles both "fullsend-ai/fullsend/.github/workflows/reusable-foo.yml@v0"
// and "./.github/workflows/reusable-foo.yml".
var reusableWorkflowRef = regexp.MustCompile(`reusable-[a-z]+\.yml`)

// callerPair defines a caller → reusable workflow relationship to validate.
type callerPair struct {
	callerName   string // human-readable name for test output
	callerSource func(t *testing.T) []byte
	jobName      string // job key in the caller workflow
}

var workflowCallPairs = []callerPair{
	{"scaffold/prioritize.yml", loadRenderedScaffoldCaller(".github/workflows/prioritize.yml"), "prioritize"},
}

func loadRenderedScaffoldCaller(path string) func(t *testing.T) []byte {
	return func(t *testing.T) []byte {
		t.Helper()
		raw, err := FullsendRepoFile(path)
		require.NoError(t, err)
		rendered, err := RenderTemplate(path, raw, RenderOptionsForInstall(false, "", ""))
		require.NoError(t, err)
		return rendered
	}
}

func loadScaffoldFile(path string) func(t *testing.T) []byte {
	return func(t *testing.T) []byte {
		t.Helper()
		content, err := FullsendRepoFile(path)
		require.NoError(t, err)
		return content
	}
}

func loadRepoFile(relPath string) func(t *testing.T) []byte {
	return func(t *testing.T) []byte {
		t.Helper()
		content, err := os.ReadFile(filepath.Join("..", "..", relPath))
		require.NoError(t, err)
		return content
	}
}

// TestWorkflowCallInputAlignment validates that every caller passes all required
// inputs and secrets declared by the reusable workflow it calls, and does not
// pass any inputs/secrets the reusable workflow doesn't declare.
func TestWorkflowCallInputAlignment(t *testing.T) {
	// Note: reusable-dispatch.yml stage jobs are no longer validated here
	// (ADR 62: stages inlined, no external uses:)

	for _, pair := range workflowCallPairs {
		t.Run(pair.callerName, func(t *testing.T) {
			callerContent := pair.callerSource(t)

			var caller callerWorkflow
			require.NoError(t, yaml.Unmarshal(callerContent, &caller))

			job, ok := caller.Jobs[pair.jobName]
			require.True(t, ok, "job %q not found in caller workflow", pair.jobName)
			require.NotEmpty(t, job.Uses, "job %q has no uses: field", pair.jobName)

			// Extract the reusable workflow filename from the uses: reference.
			match := reusableWorkflowRef.FindString(job.Uses)
			require.NotEmpty(t, match, "could not extract reusable workflow filename from uses: %q", job.Uses)

			// Load the reusable workflow.
			reusablePath := filepath.Join(".github/workflows", match)
			reusableContent, err := os.ReadFile(filepath.Join("..", "..", reusablePath))
			require.NoError(t, err, "could not read reusable workflow %s", reusablePath)

			var reusable reusableWorkflow
			require.NoError(t, yaml.Unmarshal(reusableContent, &reusable))

			// Check: every required input in the reusable workflow is passed by the caller.
			for name, input := range reusable.On.WorkflowCall.Inputs {
				if input.Required {
					assert.Contains(t, job.With, name,
						"caller is missing required input %q declared in %s", name, match)
				}
			}

			// Check: every input the caller passes actually exists in the reusable workflow.
			for name := range job.With {
				assert.Contains(t, reusable.On.WorkflowCall.Inputs, name,
					"caller passes input %q which is not declared in %s", name, match)
			}

			// Check: every required secret in the reusable workflow is passed by the caller.
			for name, secret := range reusable.On.WorkflowCall.Secrets {
				if secret.Required {
					assert.Contains(t, job.Secrets, name,
						"caller is missing required secret %q declared in %s", name, match)
				}
			}

			// Check: every secret the caller passes actually exists in the reusable workflow.
			for name := range job.Secrets {
				assert.Contains(t, reusable.On.WorkflowCall.Secrets, name,
					"caller passes secret %q which is not declared in %s", name, match)
			}
		})
	}
}

// TestReusableWorkflowInputContractAlignment validates required/default/type
// alignment for every input shared by reusable-dispatch.yml and each
// standalone reusable stage workflow. The project_number contract is covered
// by the same generic comparison as every other shared input.
func TestReusableWorkflowInputContractAlignment(t *testing.T) {
	dispatchContent, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)

	var dispatch reusableWorkflow
	require.NoError(t, yaml.Unmarshal(dispatchContent, &dispatch))

	for _, stageName := range []string{"prioritize"} {
		match := fmt.Sprintf("reusable-%s.yml", stageName)
		t.Run(match, func(t *testing.T) {
			stageContent, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", match))
			require.NoError(t, err, "could not read reusable workflow %s", match)

			var stage reusableWorkflow
			require.NoError(t, yaml.Unmarshal(stageContent, &stage))

			for name, dispatchInput := range dispatch.On.WorkflowCall.Inputs {
				stageInput, shared := stage.On.WorkflowCall.Inputs[name]
				if !shared {
					continue
				}
				if name == "install_mode" {
					continue
				}
				assert.Equal(t, dispatchInput.Required, stageInput.Required,
					"%s input %q required flag must match reusable-dispatch.yml", match, name)
				assert.Equal(t, dispatchInput.Default, stageInput.Default,
					"%s input %q default must match reusable-dispatch.yml", match, name)
				assert.Equal(t, dispatchInput.Type, stageInput.Type,
					"%s input %q type must match reusable-dispatch.yml", match, name)
			}
		})
	}
}

// TestReusableWorkflowsShareCommonInputs validates that all reusable stage
// workflows declare the same base set of inputs and secrets, catching drift
// when a new input is added to some workflows but not others.
func TestReusableWorkflowsShareCommonInputs(t *testing.T) {
	// Inputs that every reusable stage workflow should declare.
	commonInputs := []string{
		"event_type",
		"source_repo",
		"event_payload",
		"mint_url",
		"gcp_region",
		"fullsend_version",
		"fullsend_ai_ref",
		"runner_image",
	}

	commonSecrets := []string{
		"FULLSEND_GCP_WIF_PROVIDER",
		"FULLSEND_GCP_PROJECT_ID",
		"FULLSEND_OPENAI_API_KEY",
		"FULLSEND_INFERENCE_GATEWAY_API_KEY",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS",
		"OTEL_EXPORTER_OTLP_HEADERS",
	}

	stages := []string{"prioritize"}

	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join("..", "..", ".github", "workflows", fmt.Sprintf("reusable-%s.yml", stage))
			content, err := os.ReadFile(path)
			require.NoError(t, err)

			var wf reusableWorkflow
			require.NoError(t, yaml.Unmarshal(content, &wf))

			for _, input := range commonInputs {
				assert.Contains(t, wf.On.WorkflowCall.Inputs, input,
					"reusable-%s.yml is missing common input %q", stage, input)
			}

			for _, secret := range commonSecrets {
				assert.Contains(t, wf.On.WorkflowCall.Secrets, secret,
					"reusable-%s.yml is missing common secret %q", stage, secret)
			}
		})
	}
}

// TestProjectNumberInputsAreOptional validates that workflows accepting an
// optional project board consistently allow comment-only prioritization.
func TestProjectNumberInputsAreOptional(t *testing.T) {
	for _, name := range []string{"reusable-dispatch.yml", "reusable-prioritize.yml"} {
		t.Run(name, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
			require.NoError(t, err)

			var wf reusableWorkflow
			require.NoError(t, yaml.Unmarshal(content, &wf))

			input, ok := wf.On.WorkflowCall.Inputs["project_number"]
			require.True(t, ok, "%s should declare project_number input", name)
			assert.False(t, input.Required, "%s project_number should allow comment-only prioritization", name)
			assert.Empty(t, input.Default, "%s project_number should default to empty", name)
		})
	}

	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)

	// Verify the prioritize job uses it (ADR 62: env var, not with:).
	s := string(content)
	assert.Contains(t, s, "PRIORITIZE_PROJECT_NUMBER: ${{ inputs.project_number }}",
		"prioritize job should thread project_number to PRIORITIZE_PROJECT_NUMBER env var")
}

// TestReusableDispatchFixInstructionNormalizesCRLF validates that CRLF line endings
// in a comment body are stripped before the fix instruction is written to GITHUB_OUTPUT.
func TestReusableDispatchFixInstructionNormalizesCRLF(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)

	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &workflow))

	var script string
	for _, step := range workflow.Jobs["fix"].Steps {
		if step.Name == "Extract PR number and context" {
			script = step.Run
			break
		}
	}
	require.NotEmpty(t, script)

	dir := t.TempDir()
	for name, body := range map[string]string{
		"gh":      "#!/bin/sh\nprintf '[]\\n'\n",
		"openssl": "#!/bin/sh\nprintf 'fixed-delimiter\\n'\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755))
	}
	outputPath := filepath.Join(dir, "github-output")
	payload := `{"pull_request":{"number":42,"head":{"ref":"fix-branch"},"base":{"ref":"main"}},"comment":{"body":"/fs-fix\r\nChange A\r\nChange B"}}`

	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"EVENT_PAYLOAD="+payload,
		"INPUT_PR_NUMBER=",
		"INPUT_INSTRUCTION=",
		"TRIGGER_SOURCE=contributor",
		"SOURCE_REPO=fullsend-ai/fullsend",
		"GITHUB_OUTPUT="+outputPath,
	)
	result, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", result)

	output, err := os.ReadFile(outputPath)
	require.NoError(t, err)
	assert.Contains(t, string(output), "instruction<<INSTRUCTION_fixed-delimiter\nChange A\nChange B\nINSTRUCTION_fixed-delimiter\n")
	assert.NotContains(t, string(output), "\r")
}

// TestOpenAIAPIKeySecretThreading validates that the opt-in static OpenAI
// key (#7295) is forwarded by every scaffold shim that already forwards
// FULLSEND_GCP_PROJECT_ID, and that every reusable-*.yml callee it calls
// declares the secret and exports it as OPENAI_API_KEY (#7295, 333ad967e).
func TestOpenAIAPIKeySecretThreading(t *testing.T) {
	forward := "FULLSEND_OPENAI_API_KEY: ${{ secrets.FULLSEND_OPENAI_API_KEY }}"
	cases := []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"scaffold/templates/shim-per-repo.yaml", loadScaffoldFile("templates/shim-per-repo.yaml")},
		{"scaffold/prioritize.yml", loadScaffoldFile(".github/workflows/prioritize.yml")},
		// This repo's own installed shims (not just the scaffold templates
		// new installs get) must forward the secret too, or fullsend's own
		// runs could never use it.
		{"fullsend.yaml", loadRepoFile(".github/workflows/fullsend.yaml")},
		{"prioritize.yml", loadRepoFile(".github/workflows/prioritize.yml")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, string(tc.content(t)), forward,
				"%s must forward %s", tc.name, "FULLSEND_OPENAI_API_KEY")
		})
	}

	declaration := "FULLSEND_OPENAI_API_KEY:\n        required: false"
	export := "OPENAI_API_KEY: ${{ secrets.FULLSEND_OPENAI_API_KEY }}"

	// The standalone reusable-prioritize.yml has exactly one job/one agent
	// step, so a whole-file substring check is unambiguous.
	standaloneStages := []string{"prioritize"}
	for _, stage := range standaloneStages {
		t.Run("reusable-"+stage+".yml", func(t *testing.T) {
			content := string(loadRepoFile(fmt.Sprintf(".github/workflows/reusable-%s.yml", stage))(t))
			assert.Contains(t, content, declaration,
				"reusable-%s.yml must declare FULLSEND_OPENAI_API_KEY (required: false) under on.workflow_call.secrets", stage)
			assert.Contains(t, content, export,
				"reusable-%s.yml must export FULLSEND_OPENAI_API_KEY as OPENAI_API_KEY", stage)
		})
	}

	// reusable-dispatch.yml inlines seven jobs in one file (TestOpenAIVariableForwarding
	// above uses the same step markers): a whole-file substring check would still pass
	// if any single step's export were dropped or mistyped, since the other six would
	// remain. Scope the export check to each step's own section.
	t.Run("reusable-dispatch.yml", func(t *testing.T) {
		content := string(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t))
		assert.Contains(t, content, declaration,
			"reusable-dispatch.yml must declare FULLSEND_OPENAI_API_KEY (required: false) under on.workflow_call.secrets")

		stepMarkers := []string{
			"Run triage agent",
			"Run code agent",
			"Run review agent",
			"Run fix agent",
			"Run retro agent",
			"Run prioritize agent",
			"Run harness agent",
		}
		for _, marker := range stepMarkers {
			t.Run(marker, func(t *testing.T) {
				section := extractStepSection(t, content, marker)
				assert.Contains(t, section, export,
					"%q step must export FULLSEND_OPENAI_API_KEY as OPENAI_API_KEY", marker)
			})
		}
	})
}

// TestInferenceGatewayAPIKeySecretThreading validates that the inference
// gateway's api-key credential (ADR 0138) is forwarded by every scaffold
// shim and this repo's own shims, declared by every reusable callee, and
// exported under its own name on every agent step, which is where the
// runner reads it.
func TestInferenceGatewayAPIKeySecretThreading(t *testing.T) {
	const name = "FULLSEND_INFERENCE_GATEWAY_API_KEY"
	forward := name + ": ${{ secrets." + name + " }}"
	for _, tc := range []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"scaffold/templates/shim-per-repo.yaml", loadScaffoldFile("templates/shim-per-repo.yaml")},
		{"scaffold/prioritize.yml", loadScaffoldFile(".github/workflows/prioritize.yml")},
		{"fullsend.yaml", loadRepoFile(".github/workflows/fullsend.yaml")},
		{"prioritize.yml", loadRepoFile(".github/workflows/prioritize.yml")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, string(tc.content(t)), forward, "%s must forward %s", tc.name, name)
		})
	}

	declaration := name + ":\n        required: false"
	t.Run("reusable-prioritize.yml", func(t *testing.T) {
		content := string(loadRepoFile(".github/workflows/reusable-prioritize.yml")(t))
		assert.Contains(t, content, declaration, "reusable-prioritize.yml must declare %s", name)
		assert.Contains(t, content, forward, "reusable-prioritize.yml must export %s", name)
	})
	t.Run("reusable-dispatch.yml", func(t *testing.T) {
		content := string(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t))
		assert.Contains(t, content, declaration, "reusable-dispatch.yml must declare %s", name)
		for _, marker := range []string{
			"Run triage agent",
			"Run code agent",
			"Run review agent",
			"Run fix agent",
			"Run retro agent",
			"Run prioritize agent",
			"Run harness agent",
		} {
			t.Run(marker, func(t *testing.T) {
				assert.Contains(t, extractStepSection(t, content, marker), forward, "%q step must export %s", marker, name)
			})
		}
	})
}

// TestOTELHeadersSecretThreading validates that the optional OTLP headers
// secrets (#2862, #5886) are forwarded by the scaffold callers and injected
// by every reusable stage workflow. TestWorkflowCallInputAlignment only
// enforces required secrets; an omitted optional forward silently arrives
// empty, which turns into a 401 at authenticated backends instead of
// failing loudly.
func TestOTELHeadersSecretThreading(t *testing.T) {
	forwards := map[string]string{
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS": "OTEL_EXPORTER_OTLP_TRACES_HEADERS: ${{ secrets.OTEL_EXPORTER_OTLP_TRACES_HEADERS }}",
		"OTEL_EXPORTER_OTLP_HEADERS":        "OTEL_EXPORTER_OTLP_HEADERS: ${{ secrets.OTEL_EXPORTER_OTLP_HEADERS }}",
	}

	cases := []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		// per-repo chain: shim → reusable-dispatch
		{"scaffold/templates/shim-per-repo.yaml", loadScaffoldFile("templates/shim-per-repo.yaml")},
		// standalone reusable-{stage} workflows (prioritize thin caller chain)
		{"reusable-prioritize.yml", loadRepoFile(".github/workflows/reusable-prioritize.yml")},
		{"scaffold/prioritize.yml", loadScaffoldFile(".github/workflows/prioritize.yml")},
	}
	for _, tc := range cases {
		for secretName, forward := range forwards {
			t.Run(tc.name+"/"+secretName, func(t *testing.T) {
				assert.Contains(t, string(tc.content(t)), forward,
					"%s must forward/inject %s", tc.name, secretName)
			})
		}
	}

	// reusable-dispatch.yml: check each inline stage step individually so a
	// secret missing from one stage is not masked by its presence in others.
	t.Run("reusable-dispatch.yml", func(t *testing.T) {
		content := string(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t))
		stepMarkers := []string{
			"Run triage agent",
			"Run code agent",
			"Run review agent",
			"Run fix agent",
			"Run retro agent",
			"Run prioritize agent",
			"Run harness agent",
		}
		for _, marker := range stepMarkers {
			t.Run(marker, func(t *testing.T) {
				section := extractStepSection(t, content, marker)
				for secretName, forward := range forwards {
					assert.Contains(t, section, forward,
						"%q step must inject %s", marker, secretName)
				}
			})
		}
	})
}

// TestRetiredJiraSecretsNotForwarded pins the retirement of the JIRA_TOKEN
// and JIRA_USER_EMAIL secrets (#9413): no workflow or scaffold template
// forwards them, and reusable-dispatch.yml keeps both workflow_call
// declarations, optional and described as ignored, for one release so a
// caller that still passes them does not fail validation.
func TestRetiredJiraSecretsNotForwarded(t *testing.T) {
	retired := []string{"JIRA_TOKEN", "JIRA_USER_EMAIL"}
	for _, tc := range []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"scaffold/templates/shim-per-repo.yaml", loadScaffoldFile("templates/shim-per-repo.yaml")},
		{"scaffold/templates/jira-poll-per-repo.yaml", loadScaffoldFile("templates/jira-poll-per-repo.yaml")},
		{"scaffold/templates/jira-poll-direct-per-repo.yaml", loadScaffoldFile("templates/jira-poll-direct-per-repo.yaml")},
		{"scaffold/prioritize.yml", loadScaffoldFile(".github/workflows/prioritize.yml")},
		{"fullsend.yaml", loadRepoFile(".github/workflows/fullsend.yaml")},
		{"reusable-dispatch.yml", loadRepoFile(".github/workflows/reusable-dispatch.yml")},
		{"reusable-prioritize.yml", loadRepoFile(".github/workflows/reusable-prioritize.yml")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := string(tc.content(t))
			for _, name := range retired {
				assert.NotContains(t, body, "secrets."+name+" }}", "%s must not forward the retired %s secret", tc.name, name)
			}
		})
	}

	var parsed struct {
		On struct {
			WorkflowCall struct {
				Secrets map[string]struct {
					Description string `yaml:"description"`
					Required    bool   `yaml:"required"`
				} `yaml:"secrets"`
			} `yaml:"workflow_call"`
		} `yaml:"on"`
	}
	require.NoError(t, yaml.Unmarshal(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t), &parsed))
	for _, name := range retired {
		secret, ok := parsed.On.WorkflowCall.Secrets[name]
		require.True(t, ok, "reusable-dispatch.yml must keep declaring %s for one release", name)
		assert.False(t, secret.Required, "%s must stay optional", name)
		assert.True(t, strings.HasPrefix(secret.Description, "Ignored."), "%s must be described as ignored, got %q", name, secret.Description)
	}
}

// TestJiraCredentialSecretThreading validates that the scoped Jira credentials
// reach every fullsend run that may post status to a Jira-originated work item.
// Both secrets are optional because service-account tokens omit the email.
func TestJiraCredentialSecretThreading(t *testing.T) {
	const token = "FULLSEND_JIRA_TOKEN"
	const email = "FULLSEND_JIRA_EMAIL"
	forward := func(name string) string {
		return name + ": ${{ secrets." + name + " }}"
	}

	for _, tc := range []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"scaffold/templates/shim-per-repo.yaml", loadScaffoldFile("templates/shim-per-repo.yaml")},
		{"scaffold/templates/jira-poll-per-repo.yaml", loadScaffoldFile("templates/jira-poll-per-repo.yaml")},
		{"scaffold/templates/jira-poll-direct-per-repo.yaml", loadScaffoldFile("templates/jira-poll-direct-per-repo.yaml")},
		{"scaffold/prioritize.yml", loadScaffoldFile(".github/workflows/prioritize.yml")},
		{"fullsend.yaml", loadRepoFile(".github/workflows/fullsend.yaml")},
		{"prioritize.yml", loadRepoFile(".github/workflows/prioritize.yml")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := string(tc.content(t))
			for _, name := range []string{token, email, "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
				assert.Contains(t, body, forward(name), "%s must forward %s", tc.name, name)
			}
		})
	}

	for _, wf := range []string{".github/workflows/reusable-dispatch.yml", ".github/workflows/reusable-prioritize.yml"} {
		t.Run(wf, func(t *testing.T) {
			body := string(loadRepoFile(wf)(t))
			var parsed reusableWorkflow
			require.NoError(t, yaml.Unmarshal([]byte(body), &parsed), "%s must be valid YAML", wf)
			for _, name := range []string{token, email, "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
				secret, ok := parsed.On.WorkflowCall.Secrets[name]
				require.True(t, ok, "%s must declare %s as a workflow_call secret", wf, name)
				assert.False(t, secret.Required, "%s must keep %s optional", wf, name)
			}
			markers := []string{"Run prioritize agent"}
			if wf == ".github/workflows/reusable-dispatch.yml" {
				markers = []string{
					"Run triage agent", "Run code agent", "Run review agent",
					"Run fix agent", "Run retro agent", "Run prioritize agent",
					"Run harness agent",
				}
			}
			for _, marker := range markers {
				t.Run(marker, func(t *testing.T) {
					section := extractStepSection(t, body, marker)
					// The retro stage always receives the credential set:
					// it may file proposals in Jira from a forge event
					// (#9860). The harness matrix path forwards it for a
					// retro role or a Jira-originated run. Every other
					// stage forwards it only for Jira-originated runs.
					var expr func(name string) string
					switch marker {
					case "Run retro agent":
						expr = func(name string) string { return "secrets." + name }
					case "Run harness agent":
						expr = func(name string) string {
							return "(matrix.role == 'retro' || matrix.event_payload._normalized_event.source.system == 'jira') && secrets." + name + " || ''"
						}
					default:
						payloadExpr := "fromJSON(needs.route.outputs.event_payload)"
						if wf == ".github/workflows/reusable-prioritize.yml" {
							payloadExpr = "fromJSON(inputs.event_payload)"
						}
						expr = func(name string) string {
							return payloadExpr + "._normalized_event.source.system == 'jira' && secrets." + name + " || ''"
						}
					}
					assert.Contains(t, section, "jira-token: ${{ "+expr(token)+" }}", "%s must pass the Jira token for the runs it serves", marker)
					assert.Contains(t, section, "jira-email: ${{ "+expr(email)+" }}", "%s must pass the optional Jira email for the runs it serves", marker)
					assert.Contains(t, section, "jira-client-id: ${{ "+expr("FULLSEND_JIRA_CLIENT_ID")+" }}", "%s must pass the OAuth client ID for the runs it serves", marker)
					assert.Contains(t, section, "jira-client-secret: ${{ "+expr("FULLSEND_JIRA_CLIENT_SECRET")+" }}", "%s must pass the OAuth client secret for the runs it serves", marker)
					if marker == "Run retro agent" {
						// The site URL is exported through GITHUB_ENV only
						// when configured. An empty step env entry would
						// satisfy ${JIRA_BASE_URL} and let Jira-filing
						// scripts run with no site URL (#9860 review).
						assert.NotContains(t, section, "JIRA_BASE_URL:",
							"the retro step must not export an empty Jira site URL")
						resolve := extractStepSection(t, body, "Resolve Jira site URL")
						assert.Contains(t, resolve, "JIRA_BASE_URL_INPUT: ${{ inputs.jira_base_url || vars.JIRA_BASE_URL }}")
						assert.Contains(t, resolve, `if [[ "${JIRA_BASE_URL_INPUT}" == *$'\n'*`,
							"a newline in the site URL must be rejected")
						assert.Contains(t, resolve, `trimmed="${JIRA_BASE_URL_INPUT#"${JIRA_BASE_URL_INPUT%%[![:space:]]*}"}"`,
							"the site URL must be trimmed before the emptiness check")
						assert.Contains(t, resolve, `if [[ -z "${trimmed}" ]]; then`,
							"an absent or whitespace-only site URL must not reach the helper env")
						assert.Contains(t, resolve, `printf 'JIRA_BASE_URL=%s\n' "${trimmed}" >> "${GITHUB_ENV}"`)
						assert.Contains(t, resolve, "::notice::",
							"the skip path must announce an unset site URL")
						// GITHUB_ENV reaches only later steps in the same
						// job, so the resolve step must precede the retro
						// step for the export to take effect.
						assert.Less(t, strings.Index(body, "- name: Resolve Jira site URL"),
							strings.Index(body, "- name: Run retro agent"),
							"the site URL must be resolved before the retro step runs")
					}
				})
			}
			if wf == ".github/workflows/reusable-dispatch.yml" {
				// The matrix path can carry a retro role on a forge event,
				// so it gets the same conditional site URL export instead
				// of a set-but-empty entry (#9860 review).
				section := extractStepSection(t, body, "Run harness agent")
				assert.NotContains(t, section, "JIRA_BASE_URL:",
					"the matrix agent step must not export an empty Jira site URL")
				resolve := extractStepSection(t, body, "Resolve matrix Jira site URL")
				assert.Contains(t, resolve, "JIRA_BASE_URL_INPUT: ${{ inputs.jira_base_url || vars.JIRA_BASE_URL }}")
				assert.Contains(t, resolve, `if [[ -z "${trimmed}" ]]; then`,
					"an absent or whitespace-only site URL must not reach the helper env")
				assert.Contains(t, resolve, `printf 'JIRA_BASE_URL=%s\n' "${trimmed}" >> "${GITHUB_ENV}"`)
				assert.Contains(t, resolve, "::notice::",
					"the matrix skip path must announce an unset site URL")
				assert.Less(t, strings.Index(body, "- name: Resolve matrix Jira site URL"),
					strings.Index(body, "- name: Run harness agent"),
					"the matrix site URL must be resolved before the agent step runs")
			}
		})
	}

	action := string(loadRepoFile("action.yml")(t))
	assert.Contains(t, action, "  jira-token:\n", "action.yml must declare jira-token")
	assert.Contains(t, action, "  jira-email:\n", "action.yml must declare jira-email")
	assert.Contains(t, action, "FULLSEND_JIRA_TOKEN: ${{ inputs.jira-token }}")
	assert.Contains(t, action, "FULLSEND_JIRA_EMAIL_INPUT: ${{ inputs.jira-email }}")
	assert.Contains(t, action, "unset FULLSEND_JIRA_EMAIL\n", "an omitted email must select service-account Bearer auth")
	assert.Contains(t, action, "unset FULLSEND_JIRA_EMAIL_INPUT\n", "the temporary email input must not reach child processes")

	// Both the run step and the orphaned-status finalizer call Jira-backed
	// code paths, so each must receive and normalize the credentials.
	for _, name := range []string{"Run fullsend", "Finalize orphaned status comment"} {
		start := strings.Index(action, "\n    - name: "+name+"\n")
		require.GreaterOrEqual(t, start, 0, "action.yml must have a %s step", name)
		step := action[start+1:]
		if next := strings.Index(step[1:], "\n    - name: "); next >= 0 {
			step = step[:next+1]
		}
		assert.Contains(t, step, "FULLSEND_JIRA_TOKEN: ${{ inputs.jira-token }}", "%s must receive the Jira token", name)
		assert.Contains(t, step, "FULLSEND_JIRA_EMAIL_INPUT: ${{ inputs.jira-email }}", "%s must receive the optional Jira email", name)
		assert.Contains(t, step, "unset FULLSEND_JIRA_EMAIL\n", "%s: an omitted email must select service-account Bearer auth", name)
		assert.Contains(t, step, "unset FULLSEND_JIRA_EMAIL_INPUT\n", "%s: the temporary email input must not reach child processes", name)
		assert.Contains(t, step, "FULLSEND_JIRA_CLIENT_ID: ${{ inputs.jira-client-id }}", "%s must receive the optional Jira OAuth client ID", name)
		assert.Contains(t, step, "FULLSEND_JIRA_CLIENT_SECRET: ${{ inputs.jira-client-secret }}", "%s must receive the optional Jira OAuth client secret", name)
		assert.Contains(t, step, "unset FULLSEND_JIRA_CLIENT_ID\n", "%s: an omitted client ID must be absent, not empty", name)
		assert.Contains(t, step, "unset FULLSEND_JIRA_CLIENT_SECRET\n", "%s: an omitted client secret must be absent, not empty", name)
	}
	assert.Contains(t, action, "  jira-client-id:\n", "action.yml must declare jira-client-id")
	assert.Contains(t, action, "  jira-client-secret:\n", "action.yml must declare jira-client-secret")
}

// TestRunnerSecretsThreading validates the in-repo half of the
// FULLSEND_GITHUB_RUNNER_SECRETS channel (ADR 0136): the scaffold shim forwards
// the secret with its one fixed line, the composite action reads its
// runner_secrets input only in the staging step, and the Run fullsend
// step receives the staged file's path, never the value.
func TestRunnerSecretsThreading(t *testing.T) {
	shim := string(loadScaffoldFile("templates/shim-per-repo.yaml")(t))
	assert.Contains(t, shim, "FULLSEND_GITHUB_RUNNER_SECRETS: ${{ secrets.FULLSEND_GITHUB_RUNNER_SECRETS }}",
		"scaffold shim must forward FULLSEND_GITHUB_RUNNER_SECRETS")

	action := string(loadRepoFile("action.yml")(t))
	assert.Contains(t, action, "  runner_secrets:\n", "action.yml must declare the runner_secrets input")
	// action.yml steps sit at four-space indent, so extractStepSection's
	// workflow-job pattern does not apply; slice each step by hand.
	actionStep := func(name string) string {
		t.Helper()
		start := strings.Index(action, "\n    - name: "+name+"\n")
		require.GreaterOrEqual(t, start, 0, "action.yml must have a %s step", name)
		step := action[start+1:]
		if next := strings.Index(step[1:], "\n    - name: "); next >= 0 {
			step = step[:next+1]
		}
		return step
	}

	stage := actionStep("Stage runner secrets")
	assert.Contains(t, stage, "id: runner-secrets\n")
	assert.Contains(t, stage, "FULLSEND_GITHUB_RUNNER_SECRETS: ${{ inputs.runner_secrets }}",
		"the staging step must carry runner_secrets in its own env")
	assert.Contains(t, stage, "umask 077", "the staged file must be readable by the job user only")
	assert.Equal(t, strings.Count(action, "inputs.runner_secrets"), strings.Count(stage, "inputs.runner_secrets"),
		"runner_secrets must reach no composite step other than Stage runner secrets")

	run := actionStep("Run fullsend")
	assert.Contains(t, run, "FULLSEND_GITHUB_RUNNER_SECRETS_FILE: ${{ steps.runner-secrets.outputs.path }}",
		"Run fullsend step must receive the staged file path")
	assert.NotContains(t, run, "FULLSEND_GITHUB_RUNNER_SECRETS:", "Run fullsend step must not receive the bundle itself")

	cleanup := actionStep("Remove staged runner secrets")
	assert.Contains(t, cleanup, "if: always() && steps.runner-secrets.outputs.path != ''")
	assert.Less(t, strings.Index(action, stage), strings.Index(action, run), "staging must precede Run fullsend")
	assert.Less(t, strings.Index(action, run), strings.Index(action, cleanup), "cleanup must follow Run fullsend")

	prioritize := string(loadScaffoldFile(".github/workflows/prioritize.yml")(t))
	assert.Contains(t, prioritize, "FULLSEND_GITHUB_RUNNER_SECRETS: ${{ secrets.FULLSEND_GITHUB_RUNNER_SECRETS }}",
		"scaffold prioritize caller must forward FULLSEND_GITHUB_RUNNER_SECRETS")

	// Every fullsend run step in the reusable workflows passes the secret,
	// and each workflow declares it, so no stage silently drops it.
	for _, wf := range []string{".github/workflows/reusable-dispatch.yml", ".github/workflows/reusable-prioritize.yml"} {
		body := string(loadRepoFile(wf)(t))
		assert.Contains(t, body, "\n      FULLSEND_GITHUB_RUNNER_SECRETS:\n", "%s must declare FULLSEND_GITHUB_RUNNER_SECRETS", wf)
		runSteps := strings.Count(body, "\n          agent: ")
		require.Positive(t, runSteps, "%s must have fullsend run steps", wf)
		assert.Equal(t, runSteps, strings.Count(body, "runner_secrets: ${{ secrets.FULLSEND_GITHUB_RUNNER_SECRETS }}"),
			"%s: every fullsend run step must pass runner_secrets", wf)
	}
}

// TestJiraSecretsActionWiring validates the Jira repository-secret channel
// (#9079) from the scaffold shim through reusable-dispatch.yml to the composite
// action. The secrets stay separate from runner_secrets and are forwarded only
// for Jira-originated runs.
func TestJiraSecretsActionWiring(t *testing.T) {
	action := string(loadRepoFile("action.yml")(t))
	var doc struct {
		Inputs map[string]struct {
			Required bool   `yaml:"required"`
			Default  string `yaml:"default"`
		} `yaml:"inputs"`
		Runs struct {
			Steps []struct {
				Name string            `yaml:"name"`
				Env  map[string]string `yaml:"env"`
				Run  string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(action), &doc))

	wantEnv := map[string]string{
		"jira-token":         "FULLSEND_JIRA_TOKEN",
		"jira-email":         "FULLSEND_JIRA_EMAIL",
		"jira-client-id":     "FULLSEND_JIRA_CLIENT_ID",
		"jira-client-secret": "FULLSEND_JIRA_CLIENT_SECRET",
	}
	for input, envName := range wantEnv {
		in, ok := doc.Inputs[input]
		require.True(t, ok, "action.yml must declare the %s input", input)
		assert.False(t, in.Required, "%s must be optional: non-Jira runs have no Jira secrets", input)
		assert.Empty(t, in.Default, "%s must default to empty", input)

		ref := "${{ inputs." + input + " }}"
		stepEnvName := envName
		if input == "jira-email" {
			stepEnvName = "FULLSEND_JIRA_EMAIL_INPUT"
		}
		var readers []string
		for _, st := range doc.Runs.Steps {
			for k, v := range st.Env {
				if strings.Contains(v, "inputs."+input) {
					readers = append(readers, st.Name)
					assert.Equal(t, stepEnvName, k, "%s must reach %s as %s", input, st.Name, stepEnvName)
					assert.Equal(t, ref, v)
				}
			}
			assert.NotContains(t, st.Run, "inputs."+input, "%s must be consumed through env:, never interpolated into run:", input)
		}
		assert.Equal(t, []string{"Run fullsend", "Finalize orphaned status comment"}, readers,
			"%s must reach both Jira-consuming action steps", input)
	}

	for _, st := range doc.Runs.Steps {
		if st.Name != "Run fullsend" && st.Name != "Finalize orphaned status comment" {
			continue
		}
		emailNormalize := "if [[ -n \"${FULLSEND_JIRA_EMAIL_INPUT}\" ]]; then\n  export FULLSEND_JIRA_EMAIL=\"${FULLSEND_JIRA_EMAIL_INPUT}\"\nelse\n  unset FULLSEND_JIRA_EMAIL\nfi\nunset FULLSEND_JIRA_EMAIL_INPUT"
		assert.Contains(t, st.Run, emailNormalize, "%s must omit an empty email and remove its temporary input", st.Name)
		if st.Name == "Run fullsend" {
			tokenUnset := "if [[ -z \"${FULLSEND_JIRA_TOKEN}\" ]]; then\n  unset FULLSEND_JIRA_TOKEN\nfi"
			assert.Contains(t, st.Run, tokenUnset, "Run fullsend must unset an empty Jira token")
		}
		for _, name := range []string{"FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
			unset := "if [[ -z \"${" + name + ":-}\" ]]; then\n  unset " + name + "\nfi"
			assert.Contains(t, st.Run, unset, "%s must unset an empty %s", st.Name, name)
		}
	}

	dispatchContent := loadRepoFile(".github/workflows/reusable-dispatch.yml")(t)
	var dispatch reusableWorkflow
	require.NoError(t, yaml.Unmarshal(dispatchContent, &dispatch))
	for _, secretName := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
		secret, ok := dispatch.On.WorkflowCall.Secrets[secretName]
		require.True(t, ok, "reusable-dispatch.yml must declare %s", secretName)
		assert.False(t, secret.Required, "%s must be optional for non-Jira runs", secretName)
	}

	harnessRun := extractStepSection(t, string(dispatchContent), "Run harness agent")
	withIndex := strings.Index(harnessRun, "\n        with:\n")
	require.NotEqual(t, -1, withIndex, "Run harness agent must have a with: block")
	assert.NotContains(t, harnessRun[:withIndex], "FULLSEND_JIRA_",
		"Jira secrets must not be passed through env:")
	with := harnessRun[withIndex:]
	for input, secretName := range map[string]string{
		"jira-token":         "FULLSEND_JIRA_TOKEN",
		"jira-email":         "FULLSEND_JIRA_EMAIL",
		"jira-client-id":     "FULLSEND_JIRA_CLIENT_ID",
		"jira-client-secret": "FULLSEND_JIRA_CLIENT_SECRET",
	} {
		assert.Contains(t, with, fmt.Sprintf("          %s: ${{ (matrix.role == 'retro' || matrix.event_payload._normalized_event.source.system == 'jira') && secrets.%s || '' }}", input, secretName),
			"Run harness agent must pass %s as the %s action input for retro and Jira events", secretName, input)
	}

	shim := string(loadScaffoldFile("templates/shim-per-repo.yaml")(t))
	for _, secretName := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
		assert.Contains(t, shim, fmt.Sprintf("      %s: ${{ secrets.%s }}", secretName, secretName),
			"per-repo shim must forward %s to reusable-dispatch.yml", secretName)
	}
}

// TestJiraPollWorkflowSecretThreading validates the GitHub poller workflow
// contract and its scaffold caller. OAuth credentials must reach the poll
// step, while the caller also forwards them to reusable-dispatch for Jira
// run-status updates. The jira authorization list secrets (#9132) reach the
// poll step under their own names.
func TestJiraPollWorkflowSecretThreading(t *testing.T) {
	content := string(loadRepoFile(".github/workflows/reusable-poll-jira.yml")(t))
	direct := string(loadRepoFile(".github/workflows/reusable-poll-jira-direct.yml")(t))
	var parsed, parsedDirect reusableWorkflow
	require.NoError(t, yaml.Unmarshal([]byte(content), &parsed))
	require.NoError(t, yaml.Unmarshal([]byte(direct), &parsedDirect))
	credentials := []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"}
	names := append(append([]string{}, credentials...), JiraAuthorizationSecrets...)
	// Scoped to the step: the check step also reads the credentials.
	for _, wf := range []struct {
		content string
		parsed  reusableWorkflow
	}{{content, parsed}, {direct, parsedDirect}} {
		pollStep := extractStepSection(t, wf.content, "Poll Jira")
		for _, name := range names {
			secret, ok := wf.parsed.On.WorkflowCall.Secrets[name]
			require.True(t, ok, "Jira poll workflow must declare %s", name)
			assert.False(t, secret.Required, "%s must be optional: either credential type can be used, and the lists are opt-in", name)
			assert.Contains(t, pollStep, name+": ${{ secrets."+name+" }}", "poll step must receive %s", name)
		}
	}
	// The check step looks for every credential in the dispatches. It must
	// not get a list secret: a list holds the ID of the account that acted.
	checkStep := extractStepSection(t, content, "Check dispatches")
	for _, name := range credentials {
		assert.Contains(t, checkStep, name+": ${{ secrets."+name+" }}", "check step must receive %s", name)
	}
	for _, name := range JiraAuthorizationSecrets {
		assert.NotContains(t, checkStep, name, "check step must not look for %s", name)
	}

	for _, template := range []string{"templates/jira-poll-per-repo.yaml", "templates/jira-poll-direct-per-repo.yaml"} {
		caller := string(loadScaffoldFile(template)(t))
		for _, name := range names {
			assert.Contains(t, caller, name+": ${{ secrets."+name+" }}", "%s must forward %s", template, name)
		}
	}

	// The direct path (#9746): the poll step signs the records it sends and
	// the record's run checks them, both with FULLSEND_DISPATCH_SECRET.
	secret, ok := parsed.On.WorkflowCall.Secrets[forge.SecretDispatch]
	require.True(t, ok, "reusable-poll-jira.yml must declare %s", forge.SecretDispatch)
	assert.False(t, secret.Required, "%s must be optional: the matrix path has no key", forge.SecretDispatch)
	signingKeyEnv := forge.SecretDispatch + ": ${{ secrets." + forge.SecretDispatch + " }}"
	assert.Contains(t, extractStepSection(t, direct, "Poll Jira"), signingKeyEnv)
	assert.Contains(t, extractStepSection(t, content, "Check record"), signingKeyEnv)
}

// TestOTELVariableForwarding validates that OTEL variables (#5886) are
// injected into the env: block of every agent run step. Variables are
// auto-visible via vars. context so they don't need secrets: threading,
// but a missing env: line means the agent process never sees the value.
//
// For reusable-dispatch.yml each inline stage step is checked individually
// so a variable missing from one stage is not masked by its presence in
// another.
func TestOTELVariableForwarding(t *testing.T) {
	otelVars := []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_CERTIFICATE",
		"OTEL_RESOURCE_ATTRIBUTES",
		"OTEL_SDK_DISABLED",
		// Level 3 content-capture gate: a non-secret toggle, forwarded on
		// the vars channel exactly like OTEL_SDK_DISABLED so orgs on managed
		// workflows can enable it (ADR 0050 Level 3).
		"OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT",
	}

	forwardLine := func(v string) string {
		return v + ": ${{ vars." + v + " }}"
	}

	// Standalone reusable stage workflows (single agent step each).
	stages := []string{"prioritize"}
	for _, stage := range stages {
		t.Run("reusable-"+stage+".yml", func(t *testing.T) {
			content := string(loadRepoFile(fmt.Sprintf(".github/workflows/reusable-%s.yml", stage))(t))
			for _, v := range otelVars {
				assert.Contains(t, content, forwardLine(v),
					"reusable-%s.yml must inject %s into agent env", stage, v)
			}
		})
	}

	// reusable-dispatch.yml: check each inline stage step individually.
	t.Run("reusable-dispatch.yml", func(t *testing.T) {
		content := string(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t))
		stepMarkers := []string{
			"Run triage agent",
			"Run code agent",
			"Run review agent",
			"Run fix agent",
			"Run retro agent",
			"Run prioritize agent",
			"Run harness agent",
		}
		for _, marker := range stepMarkers {
			t.Run(marker, func(t *testing.T) {
				section := extractStepSection(t, content, marker)
				for _, v := range otelVars {
					assert.Contains(t, section, forwardLine(v),
						"%q step must inject %s", marker, v)
				}
			})
		}
	})
}

// TestReusableDispatchStageConcurrency validates per-role cancel-in-progress groups
// on all stage jobs in reusable-dispatch.yml (#981, #982, ADR 0033).
func TestReusableDispatchStageConcurrency(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)

	var caller callerWorkflow
	require.NoError(t, yaml.Unmarshal(content, &caller))

	for stage, expect := range dispatchStageConcurrencyExpectations {
		t.Run(stage, func(t *testing.T) {
			job, ok := caller.Jobs[stage]
			require.True(t, ok, "job %q should exist", stage)
			require.NotNil(t, job.Concurrency, "job %q should declare a concurrency group", stage)
			assert.Contains(t, job.Concurrency.Group, expect.groupPrefix)
			for _, fragment := range expect.groupMust {
				assert.Contains(t, job.Concurrency.Group, fragment,
					"job %q concurrency group should reference %q", stage, fragment)
			}
			assertLiteralTrue(t, job.Concurrency.CancelInProgress,
				fmt.Sprintf("job %q should cancel in-progress runs when a newer dispatch arrives", stage))
		})
	}

	nonAgent := make(map[string]bool, len(dispatchNonAgentJobs))
	for _, name := range dispatchNonAgentJobs {
		nonAgent[name] = true
		_, ok := caller.Jobs[name]
		assert.True(t, ok,
			"non-agent job %q is not in reusable-dispatch.yml; remove the stale entry from dispatchNonAgentJobs", name)
	}

	for name := range caller.Jobs {
		_, pinned := dispatchStageConcurrencyExpectations[name]
		assert.True(t, pinned || nonAgent[name],
			"job %q in reusable-dispatch.yml has no concurrency expectation; add it to dispatchStageConcurrencyExpectations or list it in dispatchNonAgentJobs", name)
	}
}

// TestReusableAgentWorkflowConcurrency validates agent-scoped cancel-in-progress
// groups on reusable stage workflows. Groups use a distinct -agent- prefix so
// they do not collide with dispatch/thin-caller groups on workflow_call parents.
func TestReusableAgentWorkflowConcurrency(t *testing.T) {
	for stage, expect := range reusableAgentConcurrencyExpectations {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join("..", "..", ".github", "workflows", fmt.Sprintf("reusable-%s.yml", stage))
			content, err := os.ReadFile(path)
			require.NoError(t, err)

			var wf reusableStageWorkflow
			require.NoError(t, yaml.Unmarshal(content, &wf))
			require.NotNil(t, wf.Concurrency, "reusable-%s.yml should declare workflow-level concurrency", stage)
			assert.Contains(t, wf.Concurrency.Group, expect.groupPrefix)
			for _, fragment := range expect.groupMust {
				assert.Contains(t, wf.Concurrency.Group, fragment,
					"reusable-%s.yml concurrency group should reference %q", stage, fragment)
			}
			assertLiteralTrue(t, wf.Concurrency.CancelInProgress,
				fmt.Sprintf("reusable-%s.yml should cancel in-progress runs", stage))

			callerExpect := dispatchStageConcurrencyExpectations[stage]
			require.NotEmpty(t, callerExpect.groupPrefix, "missing dispatch expectation for %s", stage)
			assert.NotEqual(t, callerExpect.groupPrefix, expect.groupPrefix,
				"reusable-%s.yml must use a distinct agent-scoped group prefix", stage)
			assert.Contains(t, wf.Concurrency.Group, "-agent-",
				"reusable-%s.yml group must be agent-scoped, not reuse dispatch/thin-caller prefix", stage)
		})
	}
}

// TestThinCallerStageConcurrency validates per-role cancel-in-progress groups on
// thin caller workflows in the scaffold (#981, ADR 0033).
func TestThinCallerStageConcurrency(t *testing.T) {
	for stage, expect := range thinCallerConcurrencyExpectations {
		t.Run(stage, func(t *testing.T) {
			path := fmt.Sprintf(".github/workflows/%s.yml", stage)
			content := loadRenderedScaffoldCaller(path)(t)

			var wf reusableStageWorkflow
			require.NoError(t, yaml.Unmarshal(content, &wf))
			require.NotNil(t, wf.Concurrency, "%s should declare workflow-level concurrency", path)
			assert.Contains(t, wf.Concurrency.Group, expect.groupPrefix)
			for _, fragment := range expect.groupMust {
				assert.Contains(t, wf.Concurrency.Group, fragment,
					"%s concurrency group should reference %q", path, fragment)
			}
			assertLiteralTrue(t, wf.Concurrency.CancelInProgress,
				fmt.Sprintf("%s should cancel in-progress runs when a newer dispatch arrives", path))
		})
	}
}

// TestReusableDispatchWorkflowContent validates PR-context gating in per-repo
// reusable-dispatch.yml routing.
func TestReusableDispatchWorkflowContent(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	s := string(content)
	assert.Regexp(t, `(?s)/fs-review\)\s*\n\s+if \[\[ "\$\{ISSUE_IS_PR\}"`, s)
	assert.Regexp(t, `(?s)ready-for-review"\s*\]\];\s*then\s*\n\s+if \[\[ "\$\{ISSUE_IS_PR\}"`, s)
}

// TestReusableDispatchJobsReceiveMintOIDC validates permissions and mint URL
// wiring for both gha-event dispatch steps (#8814). The OIDC token remains
// job-local and is not copied into outputs, logs, or matrix data.
func TestReusableDispatchJobsReceiveMintOIDC(t *testing.T) {
	type workflowStep struct {
		Name string            `yaml:"name"`
		Run  string            `yaml:"run"`
		Env  map[string]string `yaml:"env"`
	}
	type workflowJob struct {
		Permissions map[string]string `yaml:"permissions"`
		Outputs     map[string]string `yaml:"outputs"`
		Steps       []workflowStep    `yaml:"steps"`
	}
	var workflow struct {
		Jobs map[string]workflowJob `yaml:"jobs"`
	}

	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(content, &workflow))

	routeJob, ok := workflow.Jobs["route"]
	require.True(t, ok, "route job must exist")
	assert.Equal(t, "${{ steps.resolve-mint.outputs.mint_url }}", routeJob.Outputs["mint_url"],
		"route job must export the resolved mint URL for stage jobs")

	for _, tc := range []struct {
		jobName  string
		stepName string
		mintURL  string
	}{
		{
			jobName:  "route",
			stepName: "Evaluate CEL route",
			// CLI resolveMintURL layers config files over FULLSEND_MINT_URL.
			mintURL: "${{ inputs.mint_url }}",
		},
		{
			jobName:  "harness-dispatch",
			stepName: "Run fullsend dispatch",
			mintURL:  "${{ steps.resolve-mint.outputs.mint_url }}",
		},
	} {
		t.Run(tc.jobName, func(t *testing.T) {
			job, ok := workflow.Jobs[tc.jobName]
			require.True(t, ok, "job %q must exist", tc.jobName)
			assert.Equal(t, "write", job.Permissions["id-token"],
				"job %q must be able to request an OIDC token", tc.jobName)

			var dispatch workflowStep
			for _, step := range job.Steps {
				if step.Name == tc.stepName {
					dispatch = step
					break
				}
			}
			require.NotEmpty(t, dispatch.Name, "job %q must include step %q", tc.jobName, tc.stepName)
			assert.Contains(t, dispatch.Run, "--input-driver gha-event",
				"step %q must use the GitHub event driver", tc.stepName)
			assert.Equal(t, tc.mintURL, dispatch.Env["FULLSEND_MINT_URL"],
				"step %q must receive the expected mint URL", tc.stepName)
			for name, value := range job.Outputs {
				assert.NotContains(t, name, "ACTIONS_ID_TOKEN_REQUEST_TOKEN",
					"job %q output names must not expose the OIDC request token", tc.jobName)
				assert.NotContains(t, value, "ACTIONS_ID_TOKEN_REQUEST_TOKEN",
					"job %q outputs must not expose the OIDC request token", tc.jobName)
			}
		})
	}
	assert.NotContains(t, string(content), "ACTIONS_ID_TOKEN_REQUEST_TOKEN",
		"the workflow must not copy the OIDC request token into logs or matrix data")
}

// TestReusableDispatchStageJobsResolvedMintURL ensures inline stage jobs use
// resolved mint URLs. Review must resolve locally: its route skip-note token
// masks the URL, which GitHub then omits from route's job outputs (#8672).
func TestReusableDispatchStageJobsResolvedMintURL(t *testing.T) {
	type workflowStep struct {
		Name            string            `yaml:"name"`
		ID              string            `yaml:"id"`
		If              string            `yaml:"if"`
		Uses            string            `yaml:"uses"`
		With            map[string]string `yaml:"with"`
		Env             map[string]string `yaml:"env"`
		ContinueOnError bool              `yaml:"continue-on-error"`
	}
	type workflowJob struct {
		Outputs map[string]string `yaml:"outputs"`
		Steps   []workflowStep    `yaml:"steps"`
	}
	var workflow struct {
		Jobs map[string]workflowJob `yaml:"jobs"`
	}

	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(content, &workflow))

	wantLocal := "${{ steps.resolve-mint.outputs.mint_url }}"
	route, ok := workflow.Jobs["route"]
	require.True(t, ok, "route job must exist")
	resolverIndex := -1
	var routeMintTokens int
	var sawSkipPublish bool
	for i, step := range route.Steps {
		if step.Name == "Resolve effective mint URL" {
			resolverIndex = i
		}
		if step.Uses == "./.defaults/.github/actions/mint-token" ||
			step.Uses == "./.fullsend/.defaults/.github/actions/mint-token" {
			routeMintTokens++
			assert.True(t, step.ContinueOnError, "skip-note token failure must fall back to review")
			require.GreaterOrEqual(t, resolverIndex, 0, "route must resolve before minting %q", step.Name)
			assert.Less(t, resolverIndex, i, "route must resolve before minting %q", step.Name)
			assert.Equal(t, wantLocal, step.With["mint_url"], "route mint-token %q must use resolved URL", step.Name)
			assert.Contains(t, step.If, "steps.resolve-mint.outcome == 'success'",
				"route mint-token %q must not run when resolution fails", step.Name)
		}
		if step.ID == "review-skip-publish" {
			sawSkipPublish = true
			assert.True(t, step.ContinueOnError, "skip-note publication failure must fall back to review")
		}
	}
	assert.Equal(t, 2, routeMintTokens, "route must check both review skip-note mint paths")
	assert.True(t, sawSkipPublish, "route must attempt skip-note publication")
	assert.Contains(t, route.Outputs["stage"], "steps.review-skip-publish.outputs.skipped != 'true'",
		"review must run when skip-note minting or publication fails")

	wantRoute := "${{ needs.route.outputs.mint_url }}"
	for _, jobName := range []string{"triage", "code", "fix", "retro", "prioritize"} {
		t.Run(jobName, func(t *testing.T) {
			job, ok := workflow.Jobs[jobName]
			require.True(t, ok, "job %q must exist", jobName)
			var sawMintToken, sawAgent, sawFailureReporter bool
			for _, step := range job.Steps {
				if step.Uses == "./.defaults/.github/actions/mint-token" {
					sawMintToken = true
					assert.Equal(t, wantRoute, step.With["mint_url"],
						"job %q mint-token must use route output", jobName)
					assert.NotEqual(t, "${{ inputs.mint_url }}", step.With["mint_url"],
						"job %q mint-token must not use workflow input", jobName)
				}
				if step.Uses == "./.defaults/" {
					sawAgent = true
					assert.Equal(t, wantRoute, step.With["mint-url"],
						"job %q agent action must use route output", jobName)
				}
				if step.Name == "Report "+jobName+" launch failure" {
					sawFailureReporter = true
					assert.True(t, sawAgent, "job %q must report failures after its resolved-URL agent consumer", jobName)
					if jobName != "prioritize" {
						assert.True(t, sawMintToken, "job %q must report failures after its resolved-URL token consumer", jobName)
					}
				}
			}
			if jobName != "prioritize" {
				assert.True(t, sawMintToken, "job %q must mint an app token", jobName)
			}
			assert.True(t, sawAgent, "job %q must run the agent composite", jobName)
			assert.True(t, sawFailureReporter, "job %q must include its launch-failure reporter", jobName)
		})
	}

	review, ok := workflow.Jobs["review"]
	require.True(t, ok, "review job must exist")
	resolvedAt := -1
	var reviewMint, reviewAgent bool
	for i, step := range review.Steps {
		if step.ID == "resolve-mint" {
			resolvedAt = i
			assert.Equal(t, "${{ inputs.mint_url }}", step.Env["FALLBACK_MINT_URL"])
		}
		if step.Uses == "./.defaults/.github/actions/mint-token" {
			reviewMint = true
			assert.GreaterOrEqual(t, resolvedAt, 0, "review must resolve before mint-token")
			assert.Less(t, resolvedAt, i)
			assert.Equal(t, wantLocal, step.With["mint_url"],
				"review must not use a route output masked by skip-note minting")
		}
		if step.Uses == "./.defaults/" {
			reviewAgent = true
			assert.GreaterOrEqual(t, resolvedAt, 0, "review must resolve before agent")
			assert.Less(t, resolvedAt, i)
			assert.Equal(t, wantLocal, step.With["mint-url"])
		}
	}
	assert.True(t, reviewMint, "review must mint an app token")
	assert.True(t, reviewAgent, "review must run the agent composite")

	harnessRun, ok := workflow.Jobs["harness-run"]
	require.True(t, ok, "harness-run job must exist")
	var harnessMintToken, harnessAgent bool
	for _, step := range harnessRun.Steps {
		if step.Uses == "./.defaults/.github/actions/mint-token" {
			harnessMintToken = true
			assert.Equal(t, wantLocal, step.With["mint_url"],
				"harness-run mint-token must use job-local resolve output")
		}
		if step.Uses == "./.defaults/" {
			harnessAgent = true
			assert.Equal(t, wantLocal, step.With["mint-url"],
				"harness-run agent action must use job-local resolve output")
		}
	}
	assert.True(t, harnessMintToken, "harness-run must mint an app token")
	assert.True(t, harnessAgent, "harness-run must run the agent composite")

	harnessDispatch, ok := workflow.Jobs["harness-dispatch"]
	require.True(t, ok, "harness-dispatch job must exist")
	var sawDispatch bool
	for _, step := range harnessDispatch.Steps {
		if step.Name == "Run fullsend dispatch" {
			sawDispatch = true
			assert.Equal(t, wantLocal, step.Env["FULLSEND_MINT_URL"],
				"harness-dispatch CLI must receive job-local resolve output")
		}
	}
	assert.True(t, sawDispatch, "harness-dispatch must run the CLI")

	prioritizePath := filepath.Join("..", "..", ".github", "workflows", "reusable-prioritize.yml")
	prioritizeContent, err := os.ReadFile(prioritizePath)
	require.NoError(t, err)
	var prioritizeWF struct {
		Jobs map[string]struct {
			Steps []workflowStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(prioritizeContent, &prioritizeWF))
	var prioritizeAgents, prioritizeMintTokens int
	for jobName, job := range prioritizeWF.Jobs {
		for _, step := range job.Steps {
			if step.Uses == "./.defaults/" {
				prioritizeAgents++
				assert.Equal(t, wantLocal, step.With["mint-url"],
					"reusable-prioritize job %q must use resolve-mint output", jobName)
			}
			if step.Uses == "./.defaults/.github/actions/mint-token" {
				prioritizeMintTokens++
				assert.Equal(t, wantLocal, step.With["mint_url"],
					"reusable-prioritize job %q mint-token must use resolve-mint output", jobName)
			}
		}
	}
	assert.Positive(t, prioritizeAgents, "reusable-prioritize must run at least one agent composite")
	assert.Positive(t, prioritizeMintTokens, "reusable-prioritize must mint at least one app token")
}

// TestReusableDispatchMintResolverFetchesFromWorkflow ensures upstream-mode
// callers without a vendored resolver can sparse-checkout the script from
// job.workflow_repository (#9104).
func TestReusableDispatchMintResolverFetchesFromWorkflow(t *testing.T) {
	type workflowStep struct {
		Name string            `yaml:"name"`
		If   string            `yaml:"if"`
		Env  map[string]string `yaml:"env"`
		Uses string            `yaml:"uses"`
	}
	type workflowJob struct {
		Steps []workflowStep `yaml:"steps"`
	}
	var workflow struct {
		Jobs map[string]workflowJob `yaml:"jobs"`
	}

	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(content, &workflow))

	stepIndex := func(names []string, name string) int {
		t.Helper()
		for i, n := range names {
			if n == name {
				return i
			}
		}
		t.Fatalf("missing step %q", name)
		return -1
	}

	for _, jobName := range []string{"route", "review", "harness-dispatch", "harness-run"} {
		t.Run(jobName, func(t *testing.T) {
			job, ok := workflow.Jobs[jobName]
			require.True(t, ok, "job %q must exist", jobName)
			names := make([]string, 0, len(job.Steps))
			var checkoutStep, resolveStep workflowStep
			for _, step := range job.Steps {
				names = append(names, step.Name)
				if step.Name == "Checkout workflow mint URL resolver" {
					checkoutStep = step
				}
				if step.Name == "Resolve effective mint URL" {
					resolveStep = step
				}
			}
			assert.Contains(t, names, "Prepare mint URL resolver script")
			assert.Contains(t, names, "Checkout workflow mint URL resolver")
			assert.Contains(t, names, "Resolve effective mint URL")
			assert.Contains(t, checkoutStep.If, "mint-resolver-script.outputs.fetched")
			assert.Equal(t, "${{ inputs.mint_url }}", resolveStep.Env["FALLBACK_MINT_URL"],
				"job %q must pass the variable snapshot to the resolver", jobName)
			switch jobName {
			case "route":
				assert.Less(t, stepIndex(names, "Check kill switch"),
					stepIndex(names, "Prepare mint URL resolver script"),
					"route must resolve mint URL after the kill switch")
				assert.Contains(t, checkoutStep.If, "steps.route.outputs.stage")
				assert.Contains(t, resolveStep.If, "steps.route.outputs.stage",
					"route must not resolve mint URL when no stage is selected")
			case "harness-dispatch":
				assert.Less(t, stepIndex(names, "Detect registered harness triggers"),
					stepIndex(names, "Prepare mint URL resolver script"),
					"harness-dispatch must resolve mint URL after trigger detection")
				assert.Contains(t, checkoutStep.If, "has_triggers")
				assert.Contains(t, resolveStep.If, "has_triggers",
					"harness-dispatch must not resolve mint URL without registered triggers")
			case "harness-run":
				assert.Less(t, stepIndex(names, "Checkout upstream defaults"),
					stepIndex(names, "Resolve effective mint URL"),
					"harness-run must resolve mint URL only after upstream defaults are available")
			}
			if jobName == "review" || jobName == "harness-run" || jobName == "harness-dispatch" {
				resolveIndex := stepIndex(names, "Resolve effective mint URL")
				for i, step := range job.Steps {
					if step.Uses == "./.defaults/.github/actions/mint-token" ||
						step.Uses == "./.defaults/" ||
						step.Name == "Run fullsend dispatch" {
						assert.Less(t, resolveIndex, i, "job %q must resolve before %q", jobName, step.Name)
					}
				}
			}
		})
	}
	assert.Contains(t, string(content), "path: .workflow-mint-resolver",
		"upstream resolver checkout must use a workspace-relative path")
	assert.NotContains(t, string(content), "runner.temp }}/workflow-mint-resolver",
		"actions/checkout path must stay under GITHUB_WORKSPACE")
	assert.NotContains(t, string(content), "RUNNER_TEMP}/workflow-mint-resolver",
		"resolver script path must stay under GITHUB_WORKSPACE")

	prioritizeContent, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-prioritize.yml"))
	require.NoError(t, err)
	prioritize := string(prioritizeContent)
	assert.Contains(t, prioritize, "Checkout workflow mint URL resolver")
	assert.Contains(t, prioritize, "Prepare mint URL resolver script")
	assert.Contains(t, prioritize, "path: .workflow-mint-resolver")
	assert.NotContains(t, prioritize, "runner.temp }}/workflow-mint-resolver")
	var prioritizeWF struct {
		Jobs map[string]workflowJob `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(prioritizeContent, &prioritizeWF))
	for jobName, job := range prioritizeWF.Jobs {
		names := make([]string, 0, len(job.Steps))
		for _, step := range job.Steps {
			names = append(names, step.Name)
			if step.Name == "Resolve effective mint URL" {
				assert.Equal(t, "${{ inputs.mint_url }}", step.Env["FALLBACK_MINT_URL"],
					"reusable-prioritize job %q must pass the variable snapshot", jobName)
			}
		}
		assert.Less(t, stepIndex(names, "Checkout upstream defaults"),
			stepIndex(names, "Resolve effective mint URL"),
			"reusable-prioritize job %q must resolve mint URL after upstream defaults", jobName)
		assert.Less(t, stepIndex(names, "Resolve effective mint URL"),
			stepIndex(names, "Validate enrollment and extract repository metadata"),
			"reusable-prioritize job %q must resolve mint URL before composite actions", jobName)
		resolveIndex := stepIndex(names, "Resolve effective mint URL")
		for i, step := range job.Steps {
			if step.Uses == "./.defaults/.github/actions/mint-token" || step.Uses == "./.defaults/" {
				assert.Less(t, resolveIndex, i, "reusable-prioritize job %q must resolve before %q", jobName, step.Name)
			}
		}
	}

	w := string(content)
	assert.NotContains(t, w, "for candidate in .github/scripts/resolve-effective-mint-url.sh",
		"resolver must not prefer a caller-root script copy")
	assert.Contains(t, w, "if [[ -f .defaults/.github/scripts/resolve-effective-mint-url.sh ]]",
		"resolver must read vendored defaults before workflow fetch")
	assert.NotContains(t, w, ".fullsend/config.base.yaml\n            .github/scripts/resolve-effective-mint-url.sh\n",
		"route sparse checkout must not pull caller-root resolver")
}

// TestCustomAppSetReviewBotWiring ensures every GitHub review/fix dispatch
// path receives the configured app-set prefix and recognizes its exact review
// bot identity.
func TestCustomAppSetReviewBotWiring(t *testing.T) {
	cases := []struct {
		name         string
		content      func(*testing.T) []byte
		assertCustom bool
	}{
		{"reusable-dispatch", loadRepoFile(".github/workflows/reusable-dispatch.yml"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := string(tc.content(t))
			assert.Contains(t, s, "FULLSEND_APP_SET: ${{ vars.FULLSEND_APP_SET || 'fullsend-ai' }}")
			if tc.assertCustom {
				assert.Contains(t, s, `CUSTOM_REVIEW_BOT="${FULLSEND_APP_SET}-review[bot]"`)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		content func(*testing.T) []byte
	}{
		{"reusable-dispatch", loadRepoFile(".github/workflows/reusable-dispatch.yml")},
	} {
		t.Run(tc.name+"-route", func(t *testing.T) {
			s := string(tc.content(t))
			section := extractStepSection(t, s, "Determine stage")
			assert.Contains(t, section, "FULLSEND_APP_SET: ${{ vars.FULLSEND_APP_SET || 'fullsend-ai' }}")
			assert.Contains(t, section, `CUSTOM_REVIEW_BOT="${FULLSEND_APP_SET}-review[bot]"`)
			assert.Regexp(t,
				regexp.QuoteMeta(`"${REVIEW_USER_LOGIN}" == "${CUSTOM_REVIEW_BOT}"`),
				section,
				"custom review identity must be part of the stage-routing comparison")
		})
	}

	for _, tc := range []struct {
		name    string
		content func(*testing.T) []byte
		steps   []string
	}{
		{
			"reusable-dispatch",
			loadRepoFile(".github/workflows/reusable-dispatch.yml"),
			[]string{"Pre-fetch prior review context", "Check fix eligibility", "Pre-fetch review body", "Run harness agent"},
		},
	} {
		t.Run(tc.name+"-consumers", func(t *testing.T) {
			s := string(tc.content(t))
			for _, stepName := range tc.steps {
				section := extractStepSection(t, s, stepName)
				assert.Contains(t, section, "FULLSEND_APP_SET: ${{ vars.FULLSEND_APP_SET || 'fullsend-ai' }}",
					"%s must receive the configured app-set prefix", stepName)
			}
		})
	}

	// The "Pre-fetch review body" step delegates to the vendored script
	// (#8353); the custom review-bot filter now lives there, not inline.
	t.Run("pre-fetch-review-body-script", func(t *testing.T) {
		script := string(loadRepoFile(".github/scripts/pre-fetch-review-body.sh")(t))
		assert.Contains(t, script, `--arg custom_bot "${CUSTOM_REVIEW_BOT}"`)
		assert.Contains(t, script, `($custom_bot != "" and .user.login == $custom_bot)`)
	})
}

// TestDispatchPunctuationStrip ensures reusable-dispatch.yml strips trailing
// punctuation clusters (not just a single char) from COMMAND and SECOND_WORD.
// See #5582.
func TestDispatchPunctuationStrip(t *testing.T) {
	type workflowCase struct {
		name    string
		content func(t *testing.T) []byte
	}
	cases := []workflowCase{
		{"reusable-dispatch.yml", loadRepoFile(".github/workflows/reusable-dispatch.yml")},
	}
	for _, wc := range cases {
		t.Run(wc.name, func(t *testing.T) {
			s := string(wc.content(t))
			assert.Contains(t, s, `sed 's/[.,;:!?]*$//'`,
				"COMMAND/SECOND_WORD must strip punctuation clusters via sed with * quantifier")
			assert.NotContains(t, s, `sed 's/[.,;:!?]$//'`,
				"single-char strip (without *) should not appear — it misses clusters like ...")
		})
	}
}

// TestDispatchPerStageAuthorization ensures triage-role users can trigger
// observation stages (triage/review) but not mutation stages (code/fix).
// See #5223 and ADR 0054.
func TestDispatchPerStageAuthorization(t *testing.T) {
	type workflowCase struct {
		name    string
		content func(t *testing.T) []byte
	}

	cases := []workflowCase{
		{
			"reusable-dispatch.yml",
			loadRepoFile(".github/workflows/reusable-dispatch.yml"),
		},
	}

	for _, wc := range cases {
		t.Run(wc.name, func(t *testing.T) {
			s := string(wc.content(t))

			assert.Contains(t, s, "has_repo_permission",
				"permission helper should be parameterized by min role")
			assert.Contains(t, s, `[[ "${min}" == "triage" ]] && return 0 || return 1`,
				"triage arm must return explicitly (not rely on [[ ]] exit status)")

			// Observation slash commands (triage min level)
			assert.Regexp(t, `/fs-triage\)\s*\n\s+if \[\[ "\$\{COMMENT_USER_TYPE\}" != "Bot" \]\] && is_authorized triage;`, s)
			assert.Regexp(t, `is_authorized triage; then\s*\n\s+STAGE="review"`, s)

			// Mutation slash commands stay at write+ (default is_authorized)
			assert.Regexp(t, `is_authorized; then\s*\n\s+STAGE="code"`, s)
			assert.Regexp(t, `is_authorized; then\s*\n\s+STAGE="fix"`, s)

			// Auto-triage and auto-review event paths accept triage
			assert.Contains(t, s, `is_event_actor_authorized "${ISSUE_USER_LOGIN}" triage`)
			assert.Contains(t, s, `is_event_actor_authorized "${EVENT_SENDER_LOGIN}" triage`)
			assert.Contains(t, s, `is_event_actor_authorized "${PR_USER_LOGIN}" triage`)

			// Review-bot → fix must not escalate triage-authored human PRs (#5223 review)
			assert.Contains(t, s, `has_repo_permission "${PR_USER_LOGIN}" write`,
				"human PR auto-fix requires write+ on the PR author")
			assert.Regexp(t, `(?s)PR_USER_LOGIN.*\[bot\].*STAGE="fix".*fullsend-fix.*has_repo_permission "\$\{PR_USER_LOGIN\}" write`, s)

			// Fix iteration count comes from the tested filter in .github/scripts,
			// which trusts the Authored-by trailer only from the App bot.
			assert.Contains(t, s, `jq -s --arg bot_email "${GIT_BOT_EMAIL}" -f .defaults/.github/scripts/count-fix-commits.jq`)

			// ready-to-code is a mutation path: bot handoff OR write+ (default min)
			assert.Regexp(t, `(?s)ready-to-code".*\\\[bot\\\]\$.*is_event_actor_authorized "\$\{EVENT_SENDER_LOGIN\}"`, s,
				"ready-to-code must check bot bypass before write+ gate")
			assert.Contains(t, s, `is_event_actor_authorized "${EVENT_SENDER_LOGIN}";`,
				"ready-to-code write check must use default (write) min, not triage")
			assert.NotRegexp(t, `(?s)ready-to-code".*is_event_actor_authorized "\$\{EVENT_SENDER_LOGIN\}" triage`, s,
				"ready-to-code must not accept triage min on the mutation path")

			// Retro on PR close uses the standard write gate on the closing actor.
			assert.Regexp(t, `(?s)closed\)\s*\n\s+# Retro can write.*\n\s+if is_event_actor_authorized "\$\{EVENT_SENDER_LOGIN\}"; then\s*\n\s+STAGE="retro"`, s)

			// OWNERS role→permission mapping: approvers in write|triage arm,
			// reviewers in triage-only arm, connected by ;;&  (pattern-retest).
			// A ;& (unconditional fallthrough) would silently give reviewers
			// write-level access — this assertion catches that.
			assert.Regexp(t, `(?s)write\|triage\).*_owners_has_user approvers`, s,
				"OWNERS approvers must be checked in the write|triage case arm")
			assert.Regexp(t, `(?s);;&\s*\n\s+triage\).*_owners_has_user reviewers`, s,
				"OWNERS reviewers must be in the triage-only arm after ;;&  (not ;&)")
			assert.Contains(t, s, `[.authorization[]? | select(.provider == "owners_file")] | length`,
				"OWNERS auth must be gated on the owners_file provider in config.yaml")
			assert.Contains(t, s, `lc_user="${username,,}"`,
				"OWNERS username comparison must be case-insensitive")
			assert.Contains(t, s, `_owners_has_user approvers "${lc_user}"`,
				"OWNERS approver check must use lowercased lc_user, not original username")
			assert.Contains(t, s, `_owners_has_user reviewers "${lc_user}"`,
				"OWNERS reviewer check must use lowercased lc_user, not original username")
			assert.Regexp(t, `::notice::OWNERS file resolved user '\$\{username\}'`, s,
				"OWNERS audit log must use original username casing, not lc_user")
		})
	}
}

// TestOwnersCheckoutRefPin validates that every checkout step whose
// sparse-checkout includes OWNERS files pins to base branch SHA for
// pull_request_review events. Without this, a PR author can add
// themselves to OWNERS in their branch and self-authorize on the
// pull_request_review dispatch path.
func TestOwnersCheckoutRefPin(t *testing.T) {
	cases := []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"reusable-dispatch.yml", loadRepoFile(".github/workflows/reusable-dispatch.yml")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := string(tc.content(t))
			// Split into sections by checkout step boundary. Each section
			// starting with "uses: actions/checkout@" contains one step's
			// with: block up to the next step or job boundary.
			sections := regexp.MustCompile(`(?m)^[ \t]*- name:`).Split(s, -1)

			var ownersCheckouts int
			for _, section := range sections {
				if !strings.Contains(section, "actions/checkout@") {
					continue
				}
				if !strings.Contains(section, "OWNERS") {
					continue
				}
				ownersCheckouts++
				assert.Contains(t, section, "pull_request_review",
					"checkout that sparse-checks-out OWNERS must pin ref for pull_request_review events")
			}
			require.NotZero(t, ownersCheckouts,
				"should find at least one checkout step with OWNERS in sparse-checkout")
		})
	}
}

// TestShimScaffoldBranchFilter validates that the shim template skips dispatch
// for PRs from the fullsend/scaffold branch. Without this filter, the shim
// fires pull_request_target on the scaffold PR, causing dispatch noise (#5470).
func TestShimScaffoldBranchFilter(t *testing.T) {
	cases := []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"shim-per-repo", loadScaffoldFile("templates/shim-per-repo.yaml")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := string(tc.content(t))
			assert.Contains(t, s, "github.event.pull_request.head.ref != 'fullsend/scaffold-install'",
				"%s dispatch job must filter scaffold branch PRs to prevent self-dispatch noise", tc.name)
		})
	}
}

// TestShimPerRepoSlashCommandFilter validates that the per-repo shim template
// forwards /fs- issue comments regardless of actor type while keeping
// /fs-fix-stop human-only (#8894).
func TestShimPerRepoSlashCommandFilter(t *testing.T) {
	content := loadScaffoldFile("templates/shim-per-repo.yaml")(t)

	var wf callerWorkflow
	require.NoError(t, yaml.Unmarshal(content, &wf))
	job, ok := wf.Jobs["dispatch"]
	require.True(t, ok, "per-repo shim must have a dispatch job")

	assert.Contains(t, job.If, "startsWith(github.event.comment.body, '/fs-')",
		"per-repo shim dispatch job must filter issue_comment events to /fs-* slash commands")

	assert.NotContains(t, job.If, "github.event.comment.user.type",
		"per-repo shim dispatch job must forward /fs-* comments regardless of actor type")

	stopFix, ok := wf.Jobs["stop-fix"]
	require.True(t, ok, "per-repo shim must have a stop-fix job")
	assert.Contains(t, stopFix.If, "github.event.comment.user.type != 'Bot'",
		"/fs-fix-stop must remain human-only")
	assert.Contains(t, stopFix.If, "github.event.comment.body == '/fs-fix-stop'",
		"stop-fix must remain limited to the /fs-fix-stop command")
}

// TestShimPerRepoNoFullsendAlias validates that the per-repo dispatch
// workflow does not route on the removed /fullsend alias (#6738).
func TestShimPerRepoNoFullsendAlias(t *testing.T) {
	type workflowCase struct {
		name    string
		content func(t *testing.T) []byte
	}
	cases := []workflowCase{
		{"reusable-dispatch.yml", loadRepoFile(".github/workflows/reusable-dispatch.yml")},
	}
	for _, wc := range cases {
		t.Run(wc.name, func(t *testing.T) {
			s := string(wc.content(t))
			assert.NotContains(t, s, `/fullsend)`,
				"%s must not route on the /fullsend alias (removed in #6738)", wc.name)
			assert.NotContains(t, s, `SECOND_WORD`,
				"%s must not parse SECOND_WORD for the removed /fullsend alias", wc.name)
		})
	}
}

// TestLiveShimSlashCommandFilter validates that the live fullsend.yaml workflow
// forwards /fs- issue comments regardless of actor type and keeps /fs-fix-stop
// human-only (#8894).
func TestLiveShimSlashCommandFilter(t *testing.T) {
	content := loadRepoFile(".github/workflows/fullsend.yaml")(t)

	var wf callerWorkflow
	require.NoError(t, yaml.Unmarshal(content, &wf))
	job, ok := wf.Jobs["dispatch"]
	require.True(t, ok, "fullsend.yaml must have a dispatch job")

	assert.Contains(t, job.If, "startsWith(github.event.comment.body, '/fs-')",
		"fullsend.yaml dispatch job must filter issue_comment events to /fs-* slash commands")

	assert.NotContains(t, job.If, "github.event.comment.user.type",
		"fullsend.yaml dispatch job must forward /fs-* comments regardless of actor type")

	stopFix, ok := wf.Jobs["stop-fix"]
	require.True(t, ok, "fullsend.yaml must have a stop-fix job")
	assert.Contains(t, stopFix.If, "github.event.comment.user.type != 'Bot'",
		"/fs-fix-stop must remain human-only")
	assert.Contains(t, stopFix.If, "github.event.comment.body == '/fs-fix-stop'",
		"stop-fix must remain limited to the /fs-fix-stop command")
}

func TestShimDispatchConditionCopiesMatch(t *testing.T) {
	var template, live callerWorkflow
	require.NoError(t, yaml.Unmarshal(loadScaffoldFile("templates/shim-per-repo.yaml")(t), &template))
	require.NoError(t, yaml.Unmarshal(loadRepoFile(".github/workflows/fullsend.yaml")(t), &live))

	templateDispatch, ok := template.Jobs["dispatch"]
	require.True(t, ok, "per-repo shim template must have a dispatch job")
	liveDispatch, ok := live.Jobs["dispatch"]
	require.True(t, ok, "live fullsend.yaml must have a dispatch job")
	assert.Equal(t, templateDispatch.If, liveDispatch.If,
		"live and scaffold dispatch conditions must stay aligned")
}

func TestPerRepoShimAdmitsEmptyBodyReviewEvents(t *testing.T) {
	cases := []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{name: "live", content: loadRepoFile(".github/workflows/fullsend.yaml")},
		{name: "template", content: loadScaffoldFile("templates/shim-per-repo.yaml")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wf callerWorkflow
			require.NoError(t, yaml.Unmarshal(tc.content(t), &wf))
			job, ok := wf.Jobs["dispatch"]
			require.True(t, ok)
			assert.Contains(t, job.If, "github.event_name != 'pull_request_review'")
			assert.NotContains(t, job.If, "github.event.action == 'submitted'",
				"the workflow trigger already limits review events to submitted actions")
			assert.NotContains(t, job.If, "github.event.review.state != 'commented'",
				"empty-body commented reviews can carry substantive inline feedback")
			assert.NotContains(t, job.If, "github.event.review.body != ''",
				"empty-body commented reviews must reach custom review_submitted triggers")
			assert.NotContains(t, job.If, "github.event.review.user.login",
				"shim must preserve review events used by custom harness triggers")
		})
	}
}

// TestDispatchPRHeadResolution validates that reusable-dispatch.yml contains
// the "Resolve PR head for issue_comment events" step and the pull_request
// merge into event_payload, ensuring issue_comment-triggered agents receive
// the correct PR head SHA.
func TestDispatchPRHeadResolution(t *testing.T) {
	type workflowCase struct {
		name    string
		content func(t *testing.T) []byte
	}

	cases := []workflowCase{
		{
			"reusable-dispatch.yml",
			loadRepoFile(".github/workflows/reusable-dispatch.yml"),
		},
	}

	for _, wc := range cases {
		t.Run(wc.name, func(t *testing.T) {
			s := string(wc.content(t))

			assert.Contains(t, s, "Resolve PR head for issue_comment events",
				"must contain the PR head resolution step")

			assert.Contains(t, s, "id: pr-head",
				"resolve step must have id: pr-head")

			assert.Contains(t, s, `'.pull_request = $pr'`,
				"must merge PR JSON into event_payload via jq")

			assert.Contains(t, s, "PR_HEAD_JSON",
				"must reference PR_HEAD_JSON for the merge")

			assert.Regexp(t, `(?s)fix\|review\).*exit 1`, s,
				"API failure must exit 1 for fix and review stages")

			assert.Contains(t, s, "continuing without PR context",
				"API failure for non-fix/review stages must warn and continue")
		})
	}
}

// TestActionPRHeadSHAInput validates that action.yml declares the pr-head-sha
// input and uses it in both the fullsend run step and the reconcile step.
func TestActionPRHeadSHAInput(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "action.yml"))
	require.NoError(t, err)
	s := string(content)

	assert.Contains(t, s, "pr-head-sha:",
		"action.yml must declare pr-head-sha input")
	assert.Contains(t, s, "PR_HEAD_SHA: ${{ inputs.pr-head-sha }}",
		"fullsend run step must pass PR_HEAD_SHA env from input")
	assert.Contains(t, s, "PR_HEAD_SHA_INPUT: ${{ inputs.pr-head-sha }}",
		"reconcile step must pass PR_HEAD_SHA_INPUT env from input")
}

// TestActionArtifactNameInput validates that action.yml accepts an exact
// artifact name for collision-proof matrix uploads while retaining the
// legacy default for standalone callers (#8961).
func TestActionArtifactNameInput(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "action.yml"))
	require.NoError(t, err)
	var action struct {
		Inputs map[string]struct {
			Default *string `yaml:"default"`
		} `yaml:"inputs"`
		Runs struct {
			Steps []struct {
				Name string            `yaml:"name"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &action))

	nameInput, ok := action.Inputs["artifact-name"]
	require.True(t, ok, "action.yml must declare the artifact-name input")
	require.NotNil(t, nameInput.Default, "artifact-name must declare a default")
	assert.Empty(t, *nameInput.Default, "artifact-name must default to empty for existing callers")

	var name string
	found := false
	for _, step := range action.Runs.Steps {
		if step.Name == "Upload fullsend artifacts" {
			name = step.With["name"]
			found = true
			break
		}
	}
	require.True(t, found, "action.yml must have an Upload fullsend artifacts step")
	assert.Equal(t,
		"${{ inputs.artifact-name || format('fullsend-{0}', inputs.agent) }}",
		name, "upload must prefer the exact artifact-name and keep the legacy fallback")
}

func TestReusableDispatchArtifactNamesUseCompactAgentList(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	workflow := string(content)
	stepStart := strings.Index(workflow, "      - name: Export dispatch context env\n")
	require.NotEqual(t, -1, stepStart, "harness-run must compute its artifact name")
	stepEnd := strings.Index(workflow[stepStart:], "\n      - name: Run harness agent")
	require.NotEqual(t, -1, stepEnd, "artifact naming step must precede the agent action")
	step := workflow[stepStart : stepStart+stepEnd]
	assert.Contains(t, step, "MATRIX_AGENT_NAMES: ${{ toJSON(fromJSON(inputs.matrix != '' && inputs.matrix || needs.harness-dispatch.outputs.matrix).include.*.agent) }}")
	assert.NotContains(t, step, "MATRIX_JSON:", "the step must not receive event payloads for every matrix row")
	assert.Contains(t, workflow, "artifact-name: ${{ steps.dispatch-env.outputs.artifact_name }}",
		"the computed per-row name must be passed to the composite action")

	script := extractReusableDispatchStepScript(t, "harness-run", "Export dispatch context env")
	nameStart := strings.Index(script, `if [[ ! "${MATRIX_AGENT}" =~ ^[a-zA-Z0-9_-]+$`)
	require.NotEqual(t, -1, nameStart, "the step must validate the matrix agent and job index")
	nameEnd := strings.Index(script[nameStart:], "\nURL=$(printf")
	require.NotEqual(t, -1, nameEnd, "artifact naming must finish before event payload parsing")
	script = "set -euo pipefail\n" + script[nameStart:nameStart+nameEnd] + "\nprintf '%s\\n' \"$ARTIFACT_NAME\"\n"

	repeated := `["code","code","code-0"]`
	unique := `["ci-retry","ci-retry-1"]`
	rows := []struct {
		agent  string
		index  string
		names  string
		wanted string
	}{
		{agent: "code", index: "0", names: repeated, wanted: "fullsend-code"},
		{agent: "code", index: "1", names: repeated, wanted: "fullsend-code.matrix-1"},
		{agent: "code-0", index: "2", names: repeated, wanted: "fullsend-code-0"},
		{agent: "ci-retry", index: "0", names: unique, wanted: "fullsend-ci-retry"},
		{agent: "ci-retry-1", index: "1", names: unique, wanted: "fullsend-ci-retry-1"},
	}
	seen := make(map[string]bool)
	for _, row := range rows {
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "MATRIX_AGENT="+row.agent, "MATRIX_JOB_INDEX="+row.index,
			"MATRIX_AGENT_NAMES="+row.names)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		name := strings.TrimSpace(string(output))
		assert.Equal(t, row.wanted, name)
		assert.False(t, seen[name], "matrix artifact name %q collided", name)
		seen[name] = true
	}

	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "MATRIX_AGENT=ci.retry", "MATRIX_JOB_INDEX=0", `MATRIX_AGENT_NAMES=["ci.retry"]`)
	output, err := cmd.CombinedOutput()
	require.Error(t, err, "agent names containing the reserved dot separator must be rejected")
	assert.Contains(t, string(output), "matrix agent and job index must be valid")
}

func TestChainingGuideFindsArtifactOnLaterAPIPages(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "guides", "user", "chaining-follow-up-workflows.md"))
	require.NoError(t, err)
	const stepName = "Check this run is a ${{ env.AGENT }} run"
	marker := "      - name: " + stepName
	stepStart := strings.Index(string(doc), marker)
	require.NotEqual(t, -1, stepStart, "guide must include the documented artifact lookup step")
	runMarker := "        run: |\n"
	runStart := strings.Index(string(doc)[stepStart:], runMarker)
	require.NotEqual(t, -1, runStart, "artifact lookup step must include a shell script")
	runStart += stepStart + len(runMarker)
	var script strings.Builder
	for _, line := range strings.Split(string(doc)[runStart:], "\n") {
		if strings.TrimSpace(line) == "" {
			script.WriteByte('\n')
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if indent < 10 {
			break
		}
		script.WriteString(line[10:])
		script.WriteByte('\n')
	}
	require.Contains(t, script.String(), "gh api --paginate", "the artifact lookup must request every API page")

	binDir := t.TempDir()
	ghStub := `#!/usr/bin/env bash
set -euo pipefail
if [[ " $* " == *" --paginate "* ]]; then
  for i in {1..30}; do printf 'fullsend-unrelated-%s\n' "$i"; done
  printf 'fullsend-ci-retry.matrix-31\n'
else
  for i in {1..30}; do printf 'fullsend-unrelated-%s\n' "$i"; done
fi
`
	ghPath := filepath.Join(binDir, "gh")
	require.NoError(t, os.WriteFile(ghPath, []byte(ghStub), 0o755))
	outputPath := filepath.Join(t.TempDir(), "github-output")
	cmd := exec.Command("bash", "-c", script.String())
	cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"), "GITHUB_REPOSITORY=org/repo",
		"RUN_ID=123", "AGENT=ci-retry", "GITHUB_OUTPUT="+outputPath)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	result, err := os.ReadFile(outputPath)
	require.NoError(t, err)
	assert.Contains(t, string(result), "fullsend-ci-retry.matrix-31",
		"the workflow must match an artifact returned only by a later API page")
}

func TestActionReconcileStatusUsesSuppliedRoleFallback(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "action.yml"))
	require.NoError(t, err)
	s := string(content)

	assert.Contains(t, s, "  role:\n    description:",
		"action.yml must declare the optional role supplied by matrix dispatch")
	assert.Contains(t, s, "SUPPLIED_ROLE: ${{ inputs.role }}",
		"reconcile step must receive the supplied role")
	assert.Contains(t, s, "ROLE: ${{ inputs.role || inputs.agent }}",
		"startup failure reporter must receive a role even when the run step is skipped")
	assert.Contains(t, s, "FAILURE_REPO: ${{ inputs.failure-repo != '' && inputs.failure-number != '' && inputs.failure-repo || inputs.status-repo }}",
		"startup failure reporter must select the failure repository and number as a pair")
	assert.Contains(t, s, "FAILURE_NUMBER: ${{ inputs.failure-repo != '' && inputs.failure-number != '' && inputs.failure-number || inputs.status-number }}",
		"startup failure reporter must select the failure repository and number as a pair")
	assert.Contains(t, s, "RESOLVED_ROLE=\"${HARNESS_ROLE:-${SUPPLIED_ROLE:-${AGENT}}}\"",
		"reconciliation must use the supplied role when an early failure prevents the harness from reporting one")
	assert.NotContains(t, s, "        GH_TOKEN: ${{ inputs.github_token }}\n        MINT_URL:",
		"status reconciliation mints its own token and must not receive the workflow token")
}

func TestActionReconcileStatusSupportsOlderCLIs(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", "action.yml"))
	require.NoError(t, err)
	var action struct {
		Runs struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &action))

	var script string
	for _, step := range action.Runs.Steps {
		if step.Name == "Finalize orphaned status comment" {
			script = step.Run
			break
		}
	}
	require.NotEmpty(t, script)

	run := func(t *testing.T, supportsReviewRun bool, eventName, eventJSON, prHeadInput string) []string {
		t.Helper()
		dir := t.TempDir()
		bin := filepath.Join(dir, "bin")
		require.NoError(t, os.Mkdir(bin, 0o755))
		outputPath := filepath.Join(dir, "reconcile-args")
		eventPath := filepath.Join(dir, "event.json")
		if eventJSON != "" {
			require.NoError(t, os.WriteFile(eventPath, []byte(eventJSON), 0o644))
		}

		help := ":"
		if supportsReviewRun {
			// Keep writing after the matching flag: grep -q closes its input
			// early, which would make this producer fail with SIGPIPE.
			help = "printf '%s\\n' --review-run; for _ in $(seq 1 100000); do printf 'more help output\\n'; done"
		}
		fake := "#!/usr/bin/env bash\nset -euo pipefail\n" +
			"if [[ \"${1:-}\" == reconcile-status && \"${2:-}\" == --help ]]; then " + help + "; exit 0; fi\n" +
			"printf '%s\\n' \"$@\" > \"${RECONCILE_ARGS:?}\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(bin, "fullsend"), []byte(fake), 0o755))

		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"RECONCILE_ARGS="+outputPath,
			"MINT_URL=https://mint.example.com",
			"AGENT=review",
			"STATUS_REPO=org/repo",
			"STATUS_NUMBER=7",
			"RUN_ID=run-1",
			"RUN_URL=",
			"JOB_STATUS=cancelled",
			"HARNESS_ROLE=",
			"SUPPLIED_ROLE=",
			"WAS_SKIPPED=false",
			"PR_HEAD_SHA_INPUT="+prHeadInput,
			"FULLSEND_DIR="+dir,
			"FULLSEND_JIRA_TOKEN=",
			"FULLSEND_JIRA_EMAIL_INPUT=",
			"GITHUB_WORKSPACE="+dir,
			"GITHUB_SHA=merge-or-base",
			"GITHUB_EVENT_NAME="+eventName,
			"GITHUB_EVENT_PATH="+eventPath,
		)
		result, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", result)
		args, err := os.ReadFile(outputPath)
		require.NoError(t, err)
		return strings.Fields(string(args))
	}

	assert.Contains(t, run(t, true, "workflow_dispatch", "", "explicit-head"), "--review-run", "a supporting CLI must receive --review-run even when help continues after the flag")
	assert.NotContains(t, run(t, false, "workflow_dispatch", "", "explicit-head"), "--review-run", "older CLIs must still reconcile without the unknown flag")

	nativeEvent := `{"pull_request":{"number":7,"head":{"sha":"native-head"}}}`
	assert.Contains(t, run(t, true, "pull_request", nativeEvent, "explicit-head"), "explicit-head",
		"the workflow input takes precedence over the native event")
	for _, eventName := range []string{"pull_request", "pull_request_target"} {
		t.Run(eventName, func(t *testing.T) {
			args := run(t, true, eventName, nativeEvent, "")
			assert.Contains(t, args, "native-head")
			assert.NotContains(t, args, "merge-or-base")
		})
	}
	wrappedEvent := `{"inputs":{"event_payload":"{\"pull_request\":{\"head\":{\"sha\":\"wrapped-head\"}}}"}}`
	assert.Contains(t, run(t, true, "workflow_dispatch", wrappedEvent, ""), "wrapped-head",
		"workflow dispatch continues to extract the embedded PR head")
	assert.NotContains(t, run(t, true, "pull_request", `{"pull_request":{"number":7}}`, ""), "--sha",
		"an unknown PR head must not be compared with the live HEAD")
}

// TestReusableDispatchPRHeadSHAPassthrough validates that agent jobs in
// reusable-dispatch.yml pass pr-head-sha to the action.
func TestReusableDispatchPRHeadSHAPassthrough(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	s := string(content)

	stages := []string{"triage", "code", "review", "fix", "retro"}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			marker := fmt.Sprintf("Run %s agent", stage)
			section := extractStepSection(t, s, marker)
			assert.Contains(t, section, "pr-head-sha:",
				"%s agent step must pass pr-head-sha to action.yml", stage)
			assert.Contains(t, section, ".pull_request.head.sha",
				"%s agent pr-head-sha must be populated from event_payload", stage)
		})
	}

	t.Run("harness-run", func(t *testing.T) {
		marker := "Run harness agent"
		idx := strings.Index(s, marker)
		require.NotEqual(t, -1, idx,
			"workflow must contain %q step", marker)
		section := s[idx:]
		nextStep := strings.Index(section, "\n      - name:")
		if nextStep > 0 {
			section = section[:nextStep]
		}
		assert.Contains(t, section, "pr-head-sha:",
			"harness-run agent step must pass pr-head-sha to action.yml")
		assert.Contains(t, section, ".pull_request.head.sha",
			"harness-run pr-head-sha must be populated from event_payload")
		assert.Contains(t, section, "matrix.event_payload",
			"harness-run must use matrix.event_payload, not needs.route.outputs")
	})
}

// TestWorkItemKeyEnvCompatibility validates that legacy code dispatch and the
// common harness-dispatch path expose the forge-neutral key alongside the
// backwards-compatible GitHub issue number (#6760).
func TestWorkItemKeyEnvCompatibility(t *testing.T) {
	t.Run("route based code", func(t *testing.T) {
		content := string(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t))
		section := extractStepSection(t, content, "Run code agent")
		assert.Contains(t, section,
			"FULLSEND_WORK_ITEM_KEY: ${{ fromJSON(needs.route.outputs.event_payload).issue.number }}")
		assert.Contains(t, section,
			"ISSUE_NUMBER: ${{ fromJSON(needs.route.outputs.event_payload).issue.number }}")
	})

	t.Run("harness dispatch", func(t *testing.T) {
		content := string(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t))
		exportSection := extractStepSection(t, content, "Export dispatch context env")
		assert.Contains(t, exportSection,
			`._normalized_event.entity.key // .issue.number // .pull_request.number // empty`)
		assert.Contains(t, exportSection,
			`if ._normalized_event.source.system == "jira" then empty`)
		assert.Contains(t, exportSection, `echo "work_item_key<<${DELIM}"`)
		assert.Contains(t, exportSection, `printf '%s' "${WORK_ITEM_KEY}"`)
		assert.NotContains(t, exportSection, `echo "work_item_key=${WORK_ITEM_KEY}"`)

		runSection := extractStepSection(t, content, "Run harness agent")
		assert.Contains(t, runSection,
			"FULLSEND_WORK_ITEM_KEY: ${{ steps.dispatch-env.outputs.work_item_key }}")
		assert.Contains(t, runSection,
			"ISSUE_NUMBER: ${{ steps.dispatch-env.outputs.issue_number }}")
	})
}

// TestReusableDispatchStatusCommentPassthrough validates that all agent jobs in
// reusable-dispatch.yml pass run-url, status-repo, and status-number to the
// action, enabling status comments for every stage (#6397).
func TestReusableDispatchStatusCommentPassthrough(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	s := string(content)

	stages := []string{"triage", "code", "review", "fix", "retro", "prioritize"}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			marker := fmt.Sprintf("Run %s agent", stage)
			section := extractStepSection(t, s, marker)
			assert.Contains(t, section, "run-url:",
				"%s agent step must pass run-url to action.yml", stage)
			assert.Contains(t, section, "status-repo:",
				"%s agent step must pass status-repo to action.yml", stage)
			assert.Contains(t, section, "status-number:",
				"%s agent step must pass status-number to action.yml", stage)
			assert.Contains(t, section, "source-system:",
				"%s agent step must pass source-system to action.yml", stage)
		})
	}

	t.Run("harness-run", func(t *testing.T) {
		marker := "Run harness agent"
		section := extractStepSection(t, s, marker)
		assert.Contains(t, section, "run-url:",
			"harness-run agent step must pass run-url to action.yml")
		assert.Contains(t, section, "status-repo:",
			"harness-run agent step must pass status-repo to action.yml")
		assert.Contains(t, section, "status-number:",
			"harness-run agent step must pass status-number to action.yml")
		assert.Contains(t, section, "source-system:",
			"harness-run agent step must pass source-system to action.yml")
		assert.Contains(t, section, "github_token: ${{ github.token }}",
			"harness-run must keep the workflow token as github_token")
		assert.Contains(t, section, "failure-token: ${{ steps.app-token.outputs.token || github.token }}",
			"harness-run must pass the minted token only to failure reporting")
	})

}

// TestShimPerRepoProjectNumberPassthrough validates that the per-repo shim
// template passes project_number to reusable-dispatch.yml (#6397).
func TestShimPerRepoProjectNumberPassthrough(t *testing.T) {
	content := loadScaffoldFile("templates/shim-per-repo.yaml")(t)
	s := string(content)
	assert.Contains(t, s, "project_number:",
		"per-repo shim must pass project_number to reusable-dispatch.yml")
	assert.Contains(t, s, "vars.FULLSEND_PROJECT_NUMBER",
		"per-repo shim project_number must read from vars.FULLSEND_PROJECT_NUMBER")
}

// TestPrioritizeThinCallerThreadsProjectNumber validates that the prioritize
// thin caller template accepts project_number as a workflow_dispatch input
// and forwards it to the reusable workflow using an input-first fallback
// expression (#6490).
func TestPrioritizeThinCallerThreadsProjectNumber(t *testing.T) {
	content := loadScaffoldFile(".github/workflows/prioritize.yml")(t)
	s := string(content)
	assert.Contains(t, s, "project_number:",
		"prioritize thin caller must declare project_number input")
	assert.Contains(t, s, "inputs.project_number",
		"prioritize thin caller must forward inputs.project_number to the reusable workflow")
	assert.Contains(t, s, "inputs.project_number || vars.FULLSEND_PROJECT_NUMBER",
		"prioritize thin caller must fall back to vars.FULLSEND_PROJECT_NUMBER when input is empty")
}

// TestShimLabeledEventFiltering validates that per-repo shims do not filter
// labeled events on a routing-label prefix and carry no job-level
// concurrency group (#2452, ADR 0034). BYOA harness agents may trigger on
// arbitrary labels, and per-role groups live in reusable-dispatch.yml.
func TestShimLabeledEventFiltering(t *testing.T) {
	cases := []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"fullsend.yaml", loadRepoFile(".github/workflows/fullsend.yaml")},
		{"scaffold/shim-per-repo.yaml", loadScaffoldFile("templates/shim-per-repo.yaml")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wf callerWorkflow
			require.NoError(t, yaml.Unmarshal(tc.content(t), &wf))
			job, ok := wf.Jobs["dispatch"]
			require.True(t, ok, "%s must have a dispatch job", tc.name)

			assert.NotContains(t, job.If, "startsWith(github.event.label.name",
				"%s per-repo shim must not filter on label prefix — BYOA harness agents may use arbitrary labels", tc.name)
			assert.Nil(t, job.Concurrency,
				"%s per-repo shim must not have job-level concurrency (ADR 0034: per-role groups live in reusable-dispatch.yml)", tc.name)
		})
	}
}

// TestOpenAIVariableForwarding validates that the OpenAI WIF identifiers
// (#6689, ADR 0092) reach the agent step of every stage the way the OTEL
// variables do: repository/organization variables are visible inside a
// reusable workflow without forwarding, but only an explicit `env:` entry
// on the `fullsend run` step puts them in the runner's environment.
func TestOpenAIVariableForwarding(t *testing.T) {
	openAIVars := []string{
		"FULLSEND_OPENAI_AUDIENCE",
		"FULLSEND_OPENAI_IDENTITY_PROVIDER_ID",
		"FULLSEND_OPENAI_SERVICE_ACCOUNT_ID",
	}
	forwardLine := func(v string) string {
		return v + ": ${{ vars." + v + " }}"
	}

	stages := []string{"prioritize"}
	for _, stage := range stages {
		t.Run("reusable-"+stage+".yml", func(t *testing.T) {
			content := string(loadRepoFile(fmt.Sprintf(".github/workflows/reusable-%s.yml", stage))(t))
			for _, v := range openAIVars {
				assert.Contains(t, content, forwardLine(v),
					"reusable-%s.yml must inject %s into agent env", stage, v)
			}
		})
	}

	t.Run("reusable-dispatch.yml", func(t *testing.T) {
		content := string(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t))
		stepMarkers := []string{
			"Run triage agent",
			"Run code agent",
			"Run review agent",
			"Run fix agent",
			"Run retro agent",
			"Run prioritize agent",
			"Run harness agent",
		}
		for _, marker := range stepMarkers {
			t.Run(marker, func(t *testing.T) {
				section := extractStepSection(t, content, marker)
				for _, v := range openAIVars {
					assert.Contains(t, section, forwardLine(v),
						"%q step must inject %s", marker, v)
				}
			})
		}
	})
}

// TestHarnessRunResolvesBotIdentity validates that the common matrix path
// exports the app-derived commit identity before it configures and runs an
// agent (#6762). Harnesses intentionally require this identity so commits are
// associated with the GitHub App, including for DCO checks.
func TestHarnessRunResolvesBotIdentity(t *testing.T) {
	content := string(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t))
	harnessStart := strings.Index(content, "  harness-run:\n")
	require.NotEqual(t, -1, harnessStart, "reusable-dispatch.yml must define harness-run")
	harnessJob := content[harnessStart:]

	identity := extractStepSection(t, harnessJob, "Resolve bot identity")
	assert.Contains(t, identity, "GH_TOKEN: ${{ steps.app-token.outputs.token }}")
	assert.Contains(t, identity, "viewer { login databaseId }")
	assert.Contains(t, identity, `GIT_BOT_EMAIL="${BOT_USER_ID}+${BOT_LOGIN}@users.noreply.github.com"`)
	assert.Contains(t, identity, `echo "GIT_BOT_EMAIL=${GIT_BOT_EMAIL}" >> "${GITHUB_ENV}"`)
	assert.Contains(t, identity, `git config --global user.email "${GIT_BOT_EMAIL}"`)
	assert.Contains(t, identity, `git config --global user.name "${BOT_LOGIN}"`)

	identityIndex := strings.Index(harnessJob, "      - name: Resolve bot identity\n")
	setupIndex := strings.Index(harnessJob, "      - name: Setup agent environment\n")
	require.NotEqual(t, -1, setupIndex, "harness-run must set up the agent environment")
	assert.Less(t, identityIndex, setupIndex, "harness-run must resolve identity before agent environment setup")
}

// TestHarnessRunMapsHyphensInRoleIdentifiers pins the custom-harness env-prefix
// mapping so a hyphenated role (ci-check) becomes a valid bash identifier
// (CI_CHECK_), matching mintcore.RoleIdentifier (#7140).
func TestHarnessRunMapsHyphensInRoleIdentifiers(t *testing.T) {
	content := string(loadRepoFile(".github/workflows/reusable-dispatch.yml")(t))
	harnessStart := strings.Index(content, "  harness-run:\n")
	require.NotEqual(t, -1, harnessStart, "reusable-dispatch.yml must define harness-run")
	harnessJob := content[harnessStart:]

	setup := extractStepSection(t, harnessJob, "Setup agent environment")
	assert.Contains(t, setup, `ROLE_UPPER=$(echo "${MATRIX_ROLE}" | tr '[:lower:]' '[:upper:]' | tr '-' '_')`,
		"Setup agent environment must uppercase the role and map hyphens to underscores")
}

// TestLayeredDirsMatchWorkspacePreparation pins the LAYERED_DIRS list in
// every workspace-preparation step to scaffold.layeredDirs. The scaffold
// skips these directories at install time on the promise that workspace
// preparation materialises them from upstream at run time; providers/ was
// on the skip list without being on the copy list, which left per-repo
// installs with only a .gitkeep and no way to declare a provider by name
// (#6689). profiles/ stays off the copy list on purpose: the run imports
// every profile in .fullsend/profiles, and the scaffold's copies would
// replace the canonical profiles the fleet resolves from fullsend-ai/agents
// (fullsend-github-ro, fullsend-vertex-ai, ...). A profile a runner needs
// for its own provider type — fullsend-openai — is imported from the
// embedded scaffold by `fullsend run` instead. policies/ is on neither list:
// the scaffold ships no policy (#6834).
func TestLayeredDirsMatchWorkspacePreparation(t *testing.T) {
	// providers/ and profiles/ stay in layeredDirs so they are never
	// installed, but CI does not layer them: fullsend run resolves a bare
	// provider name and its profile from the binary (#7268).
	notLayered := map[string]bool{"profiles": true, "providers": true}
	want := make([]string, 0, len(layeredDirs))
	for _, d := range layeredDirs {
		if d := strings.TrimSuffix(d, "/"); !notLayered[d] {
			want = append(want, d)
		}
	}
	sort.Strings(want)

	files := []struct {
		name    string
		content func(t *testing.T) []byte
	}{
		{"actions/prepare-workspace/action.yml", loadRepoFile(".github/actions/prepare-workspace/action.yml")},
	}
	for _, stage := range []string{"prioritize", "dispatch"} {
		files = append(files, struct {
			name    string
			content func(t *testing.T) []byte
		}{"reusable-" + stage + ".yml", loadRepoFile(".github/workflows/reusable-" + stage + ".yml")})
	}
	re := regexp.MustCompile(`LAYERED_DIRS="([^"]*)"`)
	for _, f := range files {
		t.Run(f.name, func(t *testing.T) {
			m := re.FindStringSubmatch(string(f.content(t)))
			require.NotNil(t, m, "%s must define LAYERED_DIRS", f.name)
			got := strings.Fields(m[1])
			sort.Strings(got)
			assert.Equal(t, want, got, "%s LAYERED_DIRS must match scaffold.layeredDirs", f.name)
		})
	}
}

// TestGCPSetupOccursInsideSingleRun pins the per-agent route: dispatch passes
// optional GCP inputs to the action, which invokes fullsend run once and lets
// that process prepare credentials only when it resolves Vertex. Prioritize
// retains guarded preparation for explicit legacy CLI overrides with GCP inputs.
func TestGCPSetupOccursInsideSingleRun(t *testing.T) {
	stages := []string{"dispatch", "prioritize"}
	for _, stage := range stages {
		t.Run("reusable-"+stage, func(t *testing.T) {
			path := filepath.Join("..", "..", ".github", "workflows", fmt.Sprintf("reusable-%s.yml", stage))
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			var wf reusableWorkflow
			require.NoError(t, yaml.Unmarshal(content, &wf))
			var execution struct {
				Jobs map[string]struct {
					Env   map[string]any `yaml:"env"`
					Steps []struct {
						Uses string            `yaml:"uses"`
						If   any               `yaml:"if"`
						With map[string]string `yaml:"with"`
					} `yaml:"steps"`
				} `yaml:"jobs"`
			}
			require.NoError(t, yaml.Unmarshal(content, &execution))
			found := false
			for _, job := range execution.Jobs {
				for _, step := range job.Steps {
					if strings.Contains(step.Uses, "setup-gcp") {
						require.Equal(t, "prioritize", stage, "dispatch must use runtime-owned preparation")
						assert.Equal(t, "env.FULLSEND_LEGACY_GCP_SETUP == 'true'", step.If)
						assert.Equal(t, "${{ inputs.fullsend_version != '' && secrets.FULLSEND_GCP_WIF_PROVIDER != '' && secrets.FULLSEND_GCP_PROJECT_ID != '' }}", job.Env["FULLSEND_LEGACY_GCP_SETUP"])
					}
					if step.Uses == "./.defaults/" {
						found = true
						assert.Equal(t, "${{ secrets.FULLSEND_GCP_WIF_PROVIDER }}", step.With["gcp_wif_provider"])
						assert.Equal(t, "${{ secrets.FULLSEND_GCP_PROJECT_ID }}", step.With["gcp_project_id"])
					}
				}
			}
			require.True(t, found, "runtime action must receive optional GCP inputs")
			for _, name := range []string{"FULLSEND_GCP_WIF_PROVIDER", "FULLSEND_GCP_PROJECT_ID"} {
				decl, ok := wf.On.WorkflowCall.Secrets[name]
				require.True(t, ok, "%s must still declare secret %s", path, name)
				assert.False(t, decl.Required, "%s: secret %s must be optional", path, name)
			}
		})
	}

	t.Run("fullsend action", func(t *testing.T) {
		path := filepath.Join("..", "..", "action.yml")
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		var action struct {
			Inputs map[string]struct {
				Required bool `yaml:"required"`
			} `yaml:"inputs"`
			Runs struct {
				Steps []struct {
					Name string            `yaml:"name"`
					If   string            `yaml:"if"`
					Env  map[string]string `yaml:"env"`
					Run  string            `yaml:"run"`
				} `yaml:"steps"`
			} `yaml:"runs"`
		}
		require.NoError(t, yaml.Unmarshal(content, &action))
		assert.False(t, action.Inputs["gcp_wif_provider"].Required, "gcp_wif_provider must be optional")
		assert.False(t, action.Inputs["gcp_project_id"].Required, "gcp_project_id must be optional")

		steps := make(map[string]struct {
			If  string
			Env map[string]string
		}, len(action.Runs.Steps))
		runInvocations := 0
		for _, step := range action.Runs.Steps {
			steps[step.Name] = struct {
				If  string
				Env map[string]string
			}{If: step.If, Env: step.Env}
			runInvocations += strings.Count(step.Run, "fullsend run ")
		}
		for _, name := range []string{
			"Resolve inference provider",
			"Check Vertex credentials",
			"Pre-mask GCP credential file path",
			"Authenticate to Google Cloud (WIF)",
			"Mask GCP credential file paths",
			"Prepare sandbox credentials",
		} {
			assert.NotContains(t, steps, name)
		}
		require.Contains(t, steps, "Run fullsend")
		assert.Equal(t, "${{ inputs.gcp_wif_provider }}", steps["Run fullsend"].Env["FULLSEND_GCP_WIF_PROVIDER"])
		assert.Equal(t, "${{ inputs.gcp_project_id }}", steps["Run fullsend"].Env["FULLSEND_GCP_PROJECT_ID"])
		assert.Equal(t, 1, runInvocations)
	})
}

// TestWorkflowDispatchInputsHaveDescriptions guards #7903: SchemaStore's
// workflow schema (check-jsonschema before SchemaStore #5277) rejects a
// workflow_dispatch input without a description, failing adopters' lint.
func TestWorkflowDispatchInputsHaveDescriptions(t *testing.T) {
	check := func(t *testing.T, name string, raw []byte) {
		var wf struct {
			On yaml.Node `yaml:"on"`
		}
		require.NoError(t, yaml.Unmarshal(raw, &wf), "%s: invalid YAML", name)
		if wf.On.Kind != yaml.MappingNode { // on: push / [push, pull_request]
			return
		}
		var on struct {
			WorkflowDispatch struct {
				Inputs map[string]struct {
					Description string `yaml:"description"`
				} `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		}
		require.NoError(t, wf.On.Decode(&on), "%s: invalid on:", name)
		for input, def := range on.WorkflowDispatch.Inputs {
			assert.NotEmpty(t, strings.TrimSpace(def.Description),
				"%s: workflow_dispatch input %q needs a description", name, input)
		}
	}

	checked := 0
	require.NoError(t, fs.WalkDir(content, "fullsend-repo", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || (!strings.Contains(path, ".github/workflows/") && !strings.HasPrefix(path, "fullsend-repo/templates/")) {
			return err
		}
		raw, err := content.ReadFile(path)
		require.NoError(t, err)
		check(t, path, raw)
		checked++
		return nil
	}))

	repoWorkflows, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.y*ml"))
	require.NoError(t, err)
	for _, path := range repoWorkflows {
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		check(t, path, raw)
		checked++
	}
	require.Greater(t, checked, 1, "expected to scan scaffold and repo workflows")
}

// TestTriageAgentStepExportsAppSet verifies the triage job's "Run triage
// agent" step exports FULLSEND_APP_SET with the same expression as the
// review job's run step (#9568). agents/triage.md trusts an earlier triage
// comment only when its GitHub App is one of the install's triage App names
// (fullsend-ai/agents#2037), which includes ${FULLSEND_APP_SET}-triage when
// the variable is set; without the export, an install with a custom App set
// matches none of its own triage comments.
func TestTriageAgentStepExportsAppSet(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)

	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string            `yaml:"name"`
				Env  map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &workflow))

	agentStepEnv := func(job, stepName string) map[string]string {
		for _, step := range workflow.Jobs[job].Steps {
			if step.Name == stepName {
				return step.Env
			}
		}
		t.Fatalf("job %q must have a %q step", job, stepName)
		return nil
	}

	const wantExpr = "${{ vars.FULLSEND_APP_SET || 'fullsend-ai' }}"

	reviewEnv := agentStepEnv("review", "Run review agent")
	require.Contains(t, reviewEnv, "FULLSEND_APP_SET",
		"reference: the review job's run step exports FULLSEND_APP_SET")

	triageEnv := agentStepEnv("triage", "Run triage agent")
	require.Contains(t, triageEnv, "FULLSEND_APP_SET",
		`the triage job's "Run triage agent" step must export FULLSEND_APP_SET`)
	assert.Equal(t, wantExpr, triageEnv["FULLSEND_APP_SET"],
		"the triage step's FULLSEND_APP_SET must match the review step's entry")
}
