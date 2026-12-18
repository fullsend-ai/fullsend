package scaffold

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/jiradispatch"
)

func TestRenderJiraPollCaller(t *testing.T) {
	t.Run("unknown mode", func(t *testing.T) {
		_, err := RenderJiraPollCaller(RenderOptions{}, false, false, nil, "unknown")
		require.ErrorContains(t, err, "unknown Jira poll caller mode")
	})
	pinned := RenderOptions{UpstreamRef: "0123456789abcdef0123456789abcdef01234567", UpstreamTag: "v1.2.3"}

	t.Run("configured upstream repository", func(t *testing.T) {
		fork := pinned
		fork.UpstreamRepo = "myorg/fullsend-fork"
		out, err := RenderJiraPollCaller(fork, true, true, nil, JiraPollMatrix)
		require.NoError(t, err)
		s := string(out)
		assert.Contains(t, s, "uses: myorg/fullsend-fork/.github/workflows/reusable-poll-jira.yml@"+pinned.UpstreamRef+"  # v1.2.3\n")
		assert.Contains(t, s, "uses: myorg/fullsend-fork/.github/workflows/reusable-dispatch.yml@"+pinned.UpstreamRef+"  # v1.2.3\n")
		assert.NotContains(t, s, "fullsend-ai/fullsend/.github/workflows/")
	})

	t.Run("with email", func(t *testing.T) {
		out, err := RenderJiraPollCaller(pinned, true, true, nil, JiraPollMatrix)
		require.NoError(t, err)
		s := string(out)

		assert.True(t, strings.HasPrefix(s, ManagedHeader(jiraPollCallerTemplate)), "managed header comes first")
		assert.True(t, IsManagedJiraPollCaller(out))
		assert.NotContains(t, s, "__", "every placeholder is rendered")
		assert.Contains(t, s, "uses: fullsend-ai/fullsend/.github/workflows/reusable-poll-jira.yml@"+pinned.UpstreamRef+"  # v1.2.3\n")
		assert.Contains(t, s, "uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@"+pinned.UpstreamRef+"  # v1.2.3\n")
		assert.Contains(t, s, "FULLSEND_JIRA_TOKEN: ${{ secrets.FULLSEND_JIRA_TOKEN }}")
		assert.Contains(t, s, "FULLSEND_JIRA_EMAIL: ${{ secrets.FULLSEND_JIRA_EMAIL }}")
		assert.NotContains(t, s, "FULLSEND_DISPATCH_SECRET", "the matrix caller has no direct path")
		assert.NotContains(t, s, "/reusable-poll-jira-direct.yml@")

		var wf struct {
			On          map[string]any    `yaml:"on"`
			Permissions map[string]string `yaml:"permissions"`
			Jobs        map[string]struct {
				callerJob   `yaml:",inline"`
				Permissions map[string]string `yaml:"permissions"`
			} `yaml:"jobs"`
		}
		require.NoError(t, yaml.Unmarshal(out, &wf))
		assert.Contains(t, wf.On, "schedule")
		assert.Contains(t, wf.On, "workflow_dispatch")
		assert.Empty(t, wf.Permissions)
		require.Contains(t, wf.Jobs, "poll")
		require.Contains(t, wf.Jobs, "dispatch")
		// A caller must grant the reusable workflow's read-only permission.
		assert.Equal(t, map[string]string{"contents": "read"}, wf.Jobs["poll"].Permissions)
		assert.Equal(t, map[string]string{
			"FULLSEND_JIRA_TOKEN":         "${{ secrets.FULLSEND_JIRA_TOKEN }}",
			"FULLSEND_JIRA_EMAIL":         "${{ secrets.FULLSEND_JIRA_EMAIL }}",
			"FULLSEND_JIRA_CLIENT_ID":     "${{ secrets.FULLSEND_JIRA_CLIENT_ID }}",
			"FULLSEND_JIRA_CLIENT_SECRET": "${{ secrets.FULLSEND_JIRA_CLIENT_SECRET }}",
		}, wf.Jobs["poll"].Secrets, "the poll job receives the Jira credential choices")
		assert.Equal(t, "15", wf.Jobs["poll"].With["timeout_minutes"], "the caller sets the reusable poll timeout")
		// The jira-poll driver keeps no per-issue lock (ADR 0085), so this
		// group is what keeps two poll cycles from overlapping.
		require.NotNil(t, wf.Jobs["poll"].Concurrency, "the poll job queues its runs")
		assert.Equal(t, "${{ github.workflow }}-poll", wf.Jobs["poll"].Concurrency.Group)
		assert.Equal(t, "!!bool", wf.Jobs["poll"].Concurrency.CancelInProgress.Tag)
		assert.Equal(t, "false", wf.Jobs["poll"].Concurrency.CancelInProgress.Value, "a queued cycle waits; it is not cancelled")
		assert.Equal(t, "${{ needs.poll.outputs.matrix }}", wf.Jobs["dispatch"].With["matrix"])
		for _, name := range []string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
			assert.Equal(t, "${{ secrets."+name+" }}", wf.Jobs["dispatch"].Secrets[name],
				"dispatch forwards %s so the Jira status writer can use it")
		}
	})

	t.Run("without email", func(t *testing.T) {
		out, err := RenderJiraPollCaller(pinned, false, true, nil, JiraPollMatrix)
		require.NoError(t, err)
		assert.Contains(t, string(out), "FULLSEND_JIRA_TOKEN: ${{ secrets.FULLSEND_JIRA_TOKEN }}")
		var wf callerWorkflow
		require.NoError(t, yaml.Unmarshal(out, &wf))
		assert.Equal(t, map[string]string{
			"FULLSEND_JIRA_TOKEN":         "${{ secrets.FULLSEND_JIRA_TOKEN }}",
			"FULLSEND_JIRA_CLIENT_ID":     "${{ secrets.FULLSEND_JIRA_CLIENT_ID }}",
			"FULLSEND_JIRA_CLIENT_SECRET": "${{ secrets.FULLSEND_JIRA_CLIENT_SECRET }}",
		}, wf.Jobs["poll"].Secrets)
		assert.Equal(t, "${{ secrets.FULLSEND_JIRA_EMAIL }}", wf.Jobs["dispatch"].Secrets["FULLSEND_JIRA_EMAIL"],
			"an absent poller email is still an optional status credential")
	})

	t.Run("token only omits the OAuth client credentials", func(t *testing.T) {
		out, err := RenderJiraPollCaller(pinned, true, false, nil, JiraPollMatrix)
		require.NoError(t, err)
		assert.NotContains(t, string(out), "FULLSEND_JIRA_CLIENT_ID")
		assert.NotContains(t, string(out), "FULLSEND_JIRA_CLIENT_SECRET")
		var wf callerWorkflow
		require.NoError(t, yaml.Unmarshal(out, &wf))
		assert.Equal(t, map[string]string{
			"FULLSEND_JIRA_TOKEN": "${{ secrets.FULLSEND_JIRA_TOKEN }}",
			"FULLSEND_JIRA_EMAIL": "${{ secrets.FULLSEND_JIRA_EMAIL }}",
		}, wf.Jobs["poll"].Secrets, "a caller pinned to a pre-OAuth ref must not pass undeclared secrets")
		for _, name := range []string{"FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"} {
			assert.NotContains(t, wf.Jobs["dispatch"].Secrets, name)
		}
		assert.Contains(t, wf.Jobs["dispatch"].Secrets, "FULLSEND_JIRA_TOKEN")
	})

	t.Run("authorization list secrets", func(t *testing.T) {
		out, err := RenderJiraPollCaller(pinned, true, false, []string{"FULLSEND_JIRA_WRITE_GROUPS", "FULLSEND_JIRA_TRIAGE_ACCOUNTS"}, JiraPollMatrix)
		require.NoError(t, err)
		var wf callerWorkflow
		require.NoError(t, yaml.Unmarshal(out, &wf))
		assert.Equal(t, map[string]string{
			"FULLSEND_JIRA_TOKEN":           "${{ secrets.FULLSEND_JIRA_TOKEN }}",
			"FULLSEND_JIRA_EMAIL":           "${{ secrets.FULLSEND_JIRA_EMAIL }}",
			"FULLSEND_JIRA_WRITE_GROUPS":    "${{ secrets.FULLSEND_JIRA_WRITE_GROUPS }}",
			"FULLSEND_JIRA_TRIAGE_ACCOUNTS": "${{ secrets.FULLSEND_JIRA_TRIAGE_ACCOUNTS }}",
		}, wf.Jobs["poll"].Secrets)
		for _, name := range JiraAuthorizationSecrets {
			assert.NotContains(t, wf.Jobs["dispatch"].Secrets, name, "agents never receive the lists")
		}
	})

	t.Run("default ref and vendored install", func(t *testing.T) {
		out, err := RenderJiraPollCaller(RenderOptions{Vendored: true}, true, true, nil, JiraPollMatrix)
		require.NoError(t, err)
		s := string(out)
		assert.Contains(t, s, "uses: fullsend-ai/fullsend/.github/workflows/reusable-poll-jira.yml@main\n",
			"the caller always references the upstream reusable workflows")
		assert.Contains(t, s, "uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@main\n")
		assert.NotContains(t, s, "./.github/workflows/")
		assert.Contains(t, s, "runner_image: ubuntu-24.04\n")
	})

	t.Run("direct path", func(t *testing.T) {
		out, err := RenderJiraPollCaller(pinned, true, true, JiraAuthorizationSecrets, JiraPollDirect)
		require.NoError(t, err)
		s := string(out)
		assert.True(t, strings.HasPrefix(s, ManagedHeader(jiraPollDirectCallerTemplate)), "managed header comes first")
		assert.True(t, IsManagedJiraPollCaller(out))
		assert.NotContains(t, s, "__", "every placeholder is rendered")

		var wf struct {
			On struct {
				WorkflowDispatch struct {
					Inputs map[string]workflowInput `yaml:"inputs"`
				} `yaml:"workflow_dispatch"`
			} `yaml:"on"`
			Permissions map[string]string `yaml:"permissions"`
			Concurrency *jobConcurrency   `yaml:"concurrency"`
			Jobs        map[string]struct {
				callerJob   `yaml:",inline"`
				Needs       string            `yaml:"needs"`
				Permissions map[string]string `yaml:"permissions"`
			} `yaml:"jobs"`
		}
		require.NoError(t, yaml.Unmarshal(out, &wf))
		assert.Empty(t, wf.Permissions)
		// In a record run, no job of the caller may wait on a group: GitHub
		// replaces a waiting run with a newer one, and a record can expire
		// while it waits for its check.
		assert.Nil(t, wf.Concurrency, "record runs join no workflow-level group")
		// The poll sends each record with these inputs (jiradispatch).
		assert.Equal(t, map[string]workflowInput{
			jiradispatch.RecordInput:    {Type: "string"},
			jiradispatch.SignatureInput: {Type: "string"},
		}, wf.On.WorkflowDispatch.Inputs)
		require.ElementsMatch(t, []string{"poll", "check", "dispatch"}, slices.Collect(maps.Keys(wf.Jobs)))

		poll := wf.Jobs["poll"]
		assert.Equal(t, "${{ inputs.record == '' }}", poll.If)
		assert.Equal(t, map[string]string{"actions": "write", "contents": "read"}, poll.Permissions,
			"the poll sends the records with the job token")
		assert.Equal(t, "fullsend-ai/fullsend/.github/workflows/reusable-poll-jira-direct.yml@"+pinned.UpstreamRef, poll.Uses)
		require.NotNil(t, poll.Concurrency)
		assert.Equal(t, "${{ github.workflow }}-${{ inputs.record == '' && 'poll' || github.run_id }}", poll.Concurrency.Group,
			"a record run stays out of the poll cycles' group")
		assert.Equal(t, "false", poll.Concurrency.CancelInProgress.Value)
		wantPollSecrets := map[string]string{forge.SecretDispatch: "${{ secrets." + forge.SecretDispatch + " }}"}
		for _, name := range append([]string{"FULLSEND_JIRA_TOKEN", "FULLSEND_JIRA_EMAIL", "FULLSEND_JIRA_CLIENT_ID", "FULLSEND_JIRA_CLIENT_SECRET"}, JiraAuthorizationSecrets...) {
			wantPollSecrets[name] = "${{ secrets." + name + " }}"
		}
		assert.Equal(t, wantPollSecrets, poll.Secrets)

		check := wf.Jobs["check"]
		assert.Equal(t, "${{ inputs.record != '' }}", check.If)
		assert.Nil(t, check.Concurrency, "the check job waits on no group")
		assert.Empty(t, check.Needs, "the check job waits on no other job")
		assert.Equal(t, map[string]string{"contents": "read"}, check.Permissions)
		assert.Equal(t, "fullsend-ai/fullsend/.github/workflows/reusable-poll-jira.yml@"+pinned.UpstreamRef, check.Uses)
		assert.Equal(t, "${{ inputs.record }}", check.With["record"])
		assert.Equal(t, "${{ inputs.signature }}", check.With["signature"])
		assert.Equal(t, map[string]string{forge.SecretDispatch: "${{ secrets." + forge.SecretDispatch + " }}"}, check.Secrets,
			"the record's run needs only the key")

		dispatch := wf.Jobs["dispatch"]
		assert.Equal(t, "check", dispatch.Needs)
		assert.Nil(t, dispatch.Concurrency, "the dispatch job waits on no group")
		assert.Equal(t, "${{ needs.check.outputs.matrix }}", dispatch.With["matrix"])
		assert.NotContains(t, dispatch.Secrets, forge.SecretDispatch, "agents never receive the key")
		for _, name := range JiraAuthorizationSecrets {
			assert.NotContains(t, dispatch.Secrets, name, "agents never receive the lists")
		}
		assert.Contains(t, dispatch.Secrets, "FULLSEND_JIRA_TOKEN", "status writes keep the Jira credentials")
	})

	t.Run("direct path trims credentials like the matrix caller", func(t *testing.T) {
		out, err := RenderJiraPollCaller(pinned, false, false, nil, JiraPollDirect)
		require.NoError(t, err)
		var wf callerWorkflow
		require.NoError(t, yaml.Unmarshal(out, &wf))
		assert.Equal(t, map[string]string{
			forge.SecretDispatch:  "${{ secrets." + forge.SecretDispatch + " }}",
			"FULLSEND_JIRA_TOKEN": "${{ secrets.FULLSEND_JIRA_TOKEN }}",
		}, wf.Jobs["poll"].Secrets)
		assert.NotContains(t, string(out), "FULLSEND_JIRA_CLIENT_ID")
		assert.Contains(t, wf.Jobs["dispatch"].Secrets, "FULLSEND_JIRA_EMAIL")
	})

	t.Run("idempotent", func(t *testing.T) {
		a, err := RenderJiraPollCaller(pinned, true, true, nil, JiraPollMatrix)
		require.NoError(t, err)
		b, err := RenderJiraPollCaller(pinned, true, true, nil, JiraPollMatrix)
		require.NoError(t, err)
		assert.Equal(t, a, b)
	})
}

// TestJiraPollCallerDispatchAlignment checks the dispatch job of both
// callers against the workflow_call interface of reusable-dispatch.yml: it
// passes every required input and secret, and nothing undeclared.
func TestJiraPollCallerDispatchAlignment(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-dispatch.yml"))
	require.NoError(t, err)
	var reusable reusableWorkflow
	require.NoError(t, yaml.Unmarshal(content, &reusable))

	for _, mode := range []JiraPollCallerMode{JiraPollMatrix, JiraPollDirect} {
		out, err := RenderJiraPollCaller(RenderOptions{}, true, true, JiraAuthorizationSecrets, mode)
		require.NoError(t, err)
		var caller callerWorkflow
		require.NoError(t, yaml.Unmarshal(out, &caller))
		assertCallerJobAlignment(t, caller.Jobs["dispatch"], reusable, "reusable-dispatch.yml")
	}
}

// assertCallerJobAlignment checks that job passes every input and secret the
// reusable workflow requires, and nothing it does not declare.
func assertCallerJobAlignment(t *testing.T, job callerJob, reusable reusableWorkflow, name string) {
	t.Helper()
	for name, input := range reusable.On.WorkflowCall.Inputs {
		if input.Required {
			assert.Contains(t, job.With, name, "missing required input %q", name)
		}
	}
	for input := range job.With {
		assert.Contains(t, reusable.On.WorkflowCall.Inputs, input, "input %q is not declared by %s", input, name)
	}
	for name, secret := range reusable.On.WorkflowCall.Secrets {
		if secret.Required {
			assert.Contains(t, job.Secrets, name, "missing required secret %q", name)
		}
	}
	for secret := range job.Secrets {
		assert.Contains(t, reusable.On.WorkflowCall.Secrets, secret, "secret %q is not declared by %s", secret, name)
	}
}

// TestJiraPollCallerPollAlignment checks both callers against their reusable
// Jira workflow_call contracts and the matrix output.
func TestJiraPollCallerPollAlignment(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "reusable-poll-jira.yml"))
	require.NoError(t, err)
	var reusable struct {
		On struct {
			WorkflowCall struct {
				Inputs  map[string]workflowInput  `yaml:"inputs"`
				Secrets map[string]workflowSecret `yaml:"secrets"`
				Outputs map[string]struct {
					Value string `yaml:"value"`
				} `yaml:"outputs"`
			} `yaml:"workflow_call"`
		} `yaml:"on"`
		Jobs map[string]struct {
			Outputs        map[string]string `yaml:"outputs"`
			TimeoutMinutes string            `yaml:"timeout-minutes"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &reusable))
	var matrixContract, directContract reusableWorkflow
	require.NoError(t, yaml.Unmarshal(content, &matrixContract))
	directWorkflow := loadRepoFile(".github/workflows/reusable-poll-jira-direct.yml")(t)
	require.NoError(t, yaml.Unmarshal(directWorkflow, &directContract))

	// The matrix caller's poll job returns the matrix; in the direct
	// caller, the poll job sends the records and the check job returns it.
	for _, tc := range []struct {
		mode       JiraPollCallerMode
		jobs       []string
		matrixFrom string
	}{
		{mode: JiraPollMatrix, jobs: []string{"poll"}, matrixFrom: "poll"},
		{mode: JiraPollDirect, jobs: []string{"poll", "check"}, matrixFrom: "check"},
	} {
		out, err := RenderJiraPollCaller(RenderOptions{}, true, true, JiraAuthorizationSecrets, tc.mode)
		require.NoError(t, err)
		var caller callerWorkflow
		require.NoError(t, yaml.Unmarshal(out, &caller))
		for _, job := range tc.jobs {
			name, contract := "reusable-poll-jira.yml", matrixContract
			if tc.mode == JiraPollDirect && job == "poll" {
				name, contract = "reusable-poll-jira-direct.yml", directContract
			}
			assert.Contains(t, caller.Jobs[job].Uses, "/"+name+"@", job)
			assertCallerJobAlignment(t, caller.Jobs[job], contract, name)
		}
		assert.Equal(t, "${{ needs."+tc.matrixFrom+".outputs.matrix }}", caller.Jobs["dispatch"].With["matrix"])
	}
	assert.False(t, reusable.On.WorkflowCall.Secrets[forge.SecretDispatch].Required, "an older caller passes no key")
	assert.True(t, directContract.On.WorkflowCall.Secrets[forge.SecretDispatch].Required, "the direct poll must sign its records")
	assert.Equal(t, `${{ jobs.matrix.outputs.matrix || '{"include":[]}' }}`, reusable.On.WorkflowCall.Outputs["matrix"].Value)
	assert.Equal(t, "${{ steps.matrix.outputs.matrix }}", reusable.Jobs["matrix"].Outputs["matrix"])
	for _, job := range []string{"poll", "matrix"} {
		assert.Equal(t, "${{ inputs.timeout_minutes }}", reusable.Jobs[job].TimeoutMinutes, job)
	}

	// GitHub drops a job output that contains a value of a secret the job
	// has, so the job that holds the secrets outputs only a count and a
	// random artifact suffix, and the job that sets the matrix holds none.
	assert.Equal(t, map[string]string{
		"dispatch_count":  "${{ steps.check.outputs.count }}",
		"artifact_suffix": "${{ steps.check.outputs.artifact_suffix }}",
	}, reusable.Jobs["poll"].Outputs)
	var raw struct {
		Jobs map[string]yaml.Node `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &raw))
	matrixNode := raw.Jobs["matrix"]
	matrixJob, err := yaml.Marshal(&matrixNode)
	require.NoError(t, err)
	require.Contains(t, string(matrixJob), "download-artifact", "the matrix job was parsed")
	assert.NotContains(t, string(matrixJob), "secrets.")
}

// Permissions must be declared by the reusable jobs themselves. Otherwise
// a custom caller can lend the poller permissions beyond its job's needs.
// These workflows use different grants but install the CLI at the same pin.
func TestJiraPollWorkflowCLISetupParity(t *testing.T) {
	setup := func(file string) []map[string]any {
		var workflow struct {
			Jobs map[string]struct {
				Steps []map[string]any `yaml:"steps"`
			} `yaml:"jobs"`
		}
		require.NoError(t, yaml.Unmarshal(loadRepoFile(".github/workflows/"+file)(t), &workflow))
		steps := workflow.Jobs["poll"].Steps
		names := []string{"Checkout caller repository", "Detect CLI install mode", "Checkout upstream install action", "Install fullsend CLI"}
		require.GreaterOrEqual(t, len(steps), len(names))
		for i, name := range names {
			assert.Equal(t, name, steps[i]["name"], file)
		}
		return steps[:len(names)]
	}
	assert.Equal(t, setup("reusable-poll-jira.yml"), setup("reusable-poll-jira-direct.yml"))
}

func TestJiraPollWorkflowPermissionCeilings(t *testing.T) {
	for _, tc := range []struct {
		workflow string
		jobs     map[string]map[string]string
	}{
		{"reusable-poll-jira.yml", map[string]map[string]string{
			"poll": {"contents": "read"}, "matrix": {},
		}},
		{"reusable-poll-jira-direct.yml", map[string]map[string]string{
			"poll": {"contents": "read", "actions": "write"},
		}},
	} {
		t.Run(tc.workflow, func(t *testing.T) {
			var workflow struct {
				Jobs map[string]struct {
					Permissions map[string]string `yaml:"permissions"`
				} `yaml:"jobs"`
			}
			raw := loadRepoFile(".github/workflows/" + tc.workflow)(t)
			require.NoError(t, yaml.Unmarshal(raw, &workflow))
			require.Len(t, workflow.Jobs, len(tc.jobs))
			for name, want := range tc.jobs {
				assert.Equal(t, want, workflow.Jobs[name].Permissions, name)
			}
		})
	}
}

// The install action's token does not persist into later steps. Exercise the
// actual poll step with its own token binding so missing wiring cannot be
// hidden by resolver tests that supply a token themselves. Exercise both
// the matrix workflow and the direct workflow (#9746).
func TestJiraPollWorkflowBuiltinToken(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a workflow step in Bash")
	}
	const ref = "acme/api/.github/workflows/fullsend-poll-jira.yml@refs/heads/main"
	for _, tc := range []struct {
		workflow, workflowRef, wantArgs string
	}{
		{workflow: "reusable-poll-jira.yml", wantArgs: "poll --input-driver jira-poll --target-repo example/repo --output dispatches.json --fullsend-dir .fullsend\n"},
		{workflow: "reusable-poll-jira-direct.yml", workflowRef: ref,
			wantArgs: "poll --input-driver jira-poll --target-repo example/repo --dispatch-workflow " + ref + " --fullsend-dir .fullsend\n"},
	} {
		t.Run(tc.workflow, func(t *testing.T) {
			step := extractWorkflowStep(t, tc.workflow, "poll", "Poll Jira")
			require.Equal(t, "${{ github.token }}", step.Env["GH_TOKEN"])
			if tc.workflowRef != "" {
				assert.Equal(t, "${{ github.workflow_ref }}", step.Env["DISPATCH_WORKFLOW"])
			}
			root := t.TempDir()
			const token = "test-job-token"
			stub := `#!/bin/sh
set -eu
test "${GH_TOKEN:-}" = "test-job-token"
echo "$@" > "$POLL_ARGS"
`
			require.NoError(t, os.WriteFile(filepath.Join(root, "fullsend"), []byte(stub), 0o755))
			args := filepath.Join(root, "poll-args")
			cmd := exec.Command("bash", "-c", step.Run)
			cmd.Dir = root
			cmd.Env = []string{
				"PATH=" + root + string(os.PathListSeparator) + os.Getenv("PATH"),
				"HOME=" + root,
				"TARGET_REPO=example/repo",
				"DISPATCH_WORKFLOW=" + tc.workflowRef,
				"POLL_ARGS=" + args,
			}
			for name, value := range step.Env {
				if value == "${{ github.token }}" {
					cmd.Env = append(cmd.Env, name+"="+token)
				}
			}
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "stdout/stderr: %s", out)
			assert.NotContains(t, string(out), token)
			got, err := os.ReadFile(args)
			require.NoError(t, err)
			assert.Equal(t, tc.wantArgs, string(got))
			_, err = os.Stat(filepath.Join(root, "dispatches.json"))
			assert.ErrorIs(t, err, os.ErrNotExist, "the stub poll writes no file")
		})
	}
}

// The record's run checks the record instead of polling. The record and its
// signature come from the inputs through env, never through the script.
func TestJiraPollWorkflowCheckRecord(t *testing.T) {
	poll := extractWorkflowStep(t, "reusable-poll-jira.yml", "poll", "Poll Jira")
	check := extractWorkflowStep(t, "reusable-poll-jira.yml", "poll", "Check record")
	assert.Equal(t, "${{ inputs.record == '' }}", poll.If)
	assert.Equal(t, "${{ inputs.record != '' }}", check.If)
	assert.Equal(t, map[string]string{
		"FULLSEND_JIRA_RECORD":           "${{ inputs.record }}",
		"FULLSEND_JIRA_RECORD_SIGNATURE": "${{ inputs.signature }}",
		"FULLSEND_DISPATCH_SECRET":       "${{ secrets.FULLSEND_DISPATCH_SECRET }}",
	}, check.Env, "the record's run gets no Jira credential")
	assert.NotContains(t, check.Run, "${{")
	assert.Contains(t, check.Run, "--input-driver jira-record")
	assert.Contains(t, check.Run, "--output dispatches.json")
}

// The check step must find a Jira credential that JSON escaped inside
// event_payload, an object as the poller writes it.
func TestJiraPollWorkflowCheckDispatches(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a workflow step in Bash")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not found in PATH")
	}
	script := extractWorkflowStepScript(t, "reusable-poll-jira.yml", "poll", "Check dispatches")

	// Only the secret under test is set. The others are empty, as the secrets
	// of the unused credential type are, and an empty one must match nothing.
	secrets := map[string]string{
		"FULLSEND_JIRA_TOKEN":         `to"k<1`,
		"FULLSEND_JIRA_EMAIL":         "poller@example.invalid",
		"FULLSEND_JIRA_CLIENT_ID":     "client-id-1",
		"FULLSEND_JIRA_CLIENT_SECRET": "client-secret-1",
	}
	tests := []struct {
		name, comment string
		want          string // the secret the step must name, or "" to pass
	}{
		{name: "no credential", comment: "/fs-triage"},
		{name: "token that JSON escapes", comment: "my token is " + secrets["FULLSEND_JIRA_TOKEN"], want: "FULLSEND_JIRA_TOKEN"},
		{name: "email", comment: "ask " + secrets["FULLSEND_JIRA_EMAIL"], want: "FULLSEND_JIRA_EMAIL"},
		{name: "client ID", comment: "id " + secrets["FULLSEND_JIRA_CLIENT_ID"], want: "FULLSEND_JIRA_CLIENT_ID"},
		{name: "client secret", comment: "secret " + secrets["FULLSEND_JIRA_CLIENT_SECRET"], want: "FULLSEND_JIRA_CLIENT_SECRET"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := map[string]any{"comment": map[string]any{"body": tt.comment}}
			dispatches, err := json.Marshal([]map[string]any{{"agent": "triage", "event_payload": payload}})
			require.NoError(t, err)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "dispatches.json"), dispatches, 0o600))
			output := filepath.Join(dir, "output")

			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
			for name, value := range secrets {
				if name != tt.want {
					value = ""
				}
				cmd.Env = append(cmd.Env, name+"="+value)
			}
			out, err := cmd.CombinedOutput()
			if tt.want != "" {
				require.Error(t, err)
				assert.Contains(t, string(out), "dispatches.json contains "+tt.want)
				assert.NotContains(t, string(out), secrets[tt.want])
				return
			}
			require.NoError(t, err, string(out))
			got, err := os.ReadFile(output)
			require.NoError(t, err)
			assert.Contains(t, string(got), "count=1\n")
		})
	}
}

// The batch check's verify step names the poll when it ended without a record
// count. A batch that GitHub rejects at "Build dispatch matrix" also fails the
// poll but keeps its count, so it still fails as one that did not arrive whole.
// A poll that succeeded without records still fails as an empty batch.
func TestJiraPollBatchCheckVerify_TellsFailedPollFromRejectedBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("runs a workflow step in Bash")
	}
	step := extractWorkflowStep(t, "jira-poll-batch-check.yml", "verify", "Count the records that reached their own job")
	assert.Equal(t, "${{ needs.poll.result }}", step.Env["POLL_RESULT"])

	// The verify job runs after a failed poll only under always(), and the
	// message names the poll stand-in's job.
	var batchCheck, pollStandIn struct {
		Jobs map[string]struct{ Name, If string } `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(loadRepoFile(".github/workflows/jira-poll-batch-check.yml")(t), &batchCheck))
	require.NoError(t, yaml.Unmarshal(loadRepoFile(".github/workflows/jira-poll-batch-check-poll.yml")(t), &pollStandIn))
	assert.Equal(t, "${{ always() }}", batchCheck.Jobs["verify"].If)
	assert.Contains(t, step.Run, "see the '"+pollStandIn.Jobs["poll"].Name+"' job")

	tests := []struct{ name, count, poll, want string }{
		{name: "poll ended without a count", poll: "failure", want: "::error::the poll ended as 'failure' without a record count: see the 'Poll a fake Jira' job"},
		{name: "batch rejected at the matrix", count: "30", poll: "failure", want: "::error::the dispatch job ended as 'skipped': the batch did not arrive whole"},
		{name: "poll succeeded without a count", poll: "success", want: "::error::the batch holds no records"},
		{name: "poll succeeded with no records", count: "0", poll: "success", want: "::error::the batch holds no records"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", step.Run)
			cmd.Env = append(os.Environ(), "CASE=wide", "EXPECTED="+tt.count, "BYTES=",
				"POLL_RESULT="+tt.poll, "DISPATCH_RESULT=skipped")
			out, err := cmd.CombinedOutput()
			require.Error(t, err)
			assert.Contains(t, string(out), tt.want)
			assert.Equal(t, 1, strings.Count(string(out), "::error::"), "one error only: %s", out)
		})
	}
}

func TestIsManagedJiraPollCaller(t *testing.T) {
	assert.True(t, IsManagedJiraPollCaller([]byte("---\n"+JiraPollCallerMarker+"\nname: x\n")))
	assert.True(t, IsManagedJiraPollCaller([]byte(JiraPollCallerMarker+"  \r\n")))
	assert.False(t, IsManagedJiraPollCaller([]byte("name: fullsend Jira poll\non:\n  schedule: []\n")),
		"a workflow copied from the guide has no marker")
	assert.False(t, IsManagedJiraPollCaller([]byte("run: echo '"+JiraPollCallerMarker+"'\n")),
		"the marker must be a line of its own")
	assert.False(t, IsManagedJiraPollCaller(nil))
}
