package scaffold

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// TestDefaultBranchKillSwitchTokenCanReadContents checks the token behind the
// default-branch kill switch read (#10393). fullsend run reads the switch with
// the action's github_token, which defaults to the job's own token and reaches
// the CLI as GH_TOKEN, so each agent step that asks for the read must keep that
// token, and its job must grant contents: read or write. A reusable workflow's
// job gets no more than its caller grants, so every shipped caller job that
// calls one of these workflows must grant contents too.
func TestDefaultBranchKillSwitchTokenCanReadContents(t *testing.T) {
	type workflow struct {
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Uses        string            `yaml:"uses"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Name string            `yaml:"name"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	readsContents := func(grant map[string]string) bool {
		return grant["contents"] == "read" || grant["contents"] == "write"
	}

	var action struct {
		Inputs map[string]struct {
			Default string `yaml:"default"`
		} `yaml:"inputs"`
	}
	require.NoError(t, yaml.Unmarshal(loadRepoFile("action.yml")(t), &action))
	require.Equal(t, "${{ github.token }}", action.Inputs["github_token"].Default,
		"an agent step without github_token must read the switch with the job's own token")
	require.Equal(t, "${{ inputs.github_token }}", compositeActionStepNamed(t, "action.yml", "Run fullsend").Env["GH_TOKEN"],
		"fullsend run must read the switch with the action's github_token")

	for _, file := range []string{"reusable-dispatch.yml", "reusable-prioritize.yml"} {
		t.Run(file, func(t *testing.T) {
			var wf workflow
			require.NoError(t, yaml.Unmarshal(loadRepoFile(".github/workflows/"+file)(t), &wf))
			steps := 0
			for jobName, job := range wf.Jobs {
				for _, step := range job.Steps {
					if step.With[defaultBranchKillSwitchInput] != "true" {
						continue
					}
					steps++
					if token, set := step.With["github_token"]; set {
						assert.Equal(t, "${{ github.token }}", token,
							"%s job %q step %q must read the switch with the job's own token", file, jobName, step.Name)
					}
					assert.True(t, readsContents(job.Permissions),
						"%s job %q must grant contents: read or write, got %v", file, jobName, job.Permissions)
				}
			}
			assert.NotZero(t, steps, "%s has no step that reads the default-branch kill switch", file)
		})
	}

	for _, caller := range []struct {
		name string
		load func(t *testing.T) []byte
		uses string
	}{
		{"scaffold/templates/shim-per-repo.yaml", loadScaffoldFile("templates/shim-per-repo.yaml"), "__REUSABLE_DISPATCH__"},
		{"scaffold/templates/jira-poll-per-repo.yaml", loadScaffoldFile("templates/jira-poll-per-repo.yaml"), "__REUSABLE_DISPATCH__"},
		{"scaffold/templates/jira-poll-direct-per-repo.yaml", loadScaffoldFile("templates/jira-poll-direct-per-repo.yaml"), "__REUSABLE_DISPATCH__"},
		{"scaffold/prioritize.yml", loadScaffoldFile(".github/workflows/prioritize.yml"), "__REUSABLE_WORKFLOW__"},
		{".github/workflows/fullsend.yaml", loadRepoFile(".github/workflows/fullsend.yaml"), "/reusable-dispatch.yml@"},
		{".github/workflows/prioritize.yml", loadRepoFile(".github/workflows/prioritize.yml"), "/reusable-prioritize.yml@"},
	} {
		t.Run(caller.name, func(t *testing.T) {
			var wf workflow
			require.NoError(t, yaml.Unmarshal(caller.load(t), &wf))
			jobs := 0
			for jobName, job := range wf.Jobs {
				if !strings.Contains(job.Uses, caller.uses) {
					continue
				}
				jobs++
				grant := job.Permissions
				if grant == nil {
					grant = wf.Permissions
				}
				assert.True(t, readsContents(grant),
					"%s job %q must grant contents: read or write, got %v", caller.name, jobName, grant)
			}
			assert.NotZero(t, jobs, "%s has no job that uses %s", caller.name, caller.uses)
		})
	}
}
