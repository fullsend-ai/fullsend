package cli

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// repos install warns when gitlab.agent_runner_tags is set but
// gitlab.control_runner_tags is not and no runner available to the project
// accepts untagged jobs (#9529). The warning prints right after the GitLab
// repos are selected, before any forge write, so the run's later outcome does
// not matter here.
func TestRunReposInstall_GitLabControlRunnerTagsUnsetWarning(t *testing.T) {
	const manifestFmt = `version: 1
defaults:
  inference:
    auth: vertex-wif
gitlab:
  url: https://gitlab.example.com
%s  repos:
    - name: group/project
`
	const warning = "gitlab.agent_runner_tags is set but gitlab.control_runner_tags is not"
	run := func(t *testing.T, tagLines string, fc *forge.FakeClient) string {
		t.Helper()
		opts := gitlabInstallOpts(writeTestManifest(t, fmt.Sprintf(manifestFmt, tagLines)), fc)
		opts.dryRun = true
		return captureStdout(t, func() {
			_ = runReposInstall(context.Background(), opts)
		})
	}
	const agentOnly = "  agent_runner_tags: [fullsend-gitlab-runner]\n"

	t.Run("agent tags without control tags and no untagged runner warn", func(t *testing.T) {
		fc := forge.NewFakeClient()
		out := run(t, agentOnly, fc)
		assert.Contains(t, out, warning)
		assert.Contains(t, out, "no runner available to group/project accepts untagged jobs")
		assert.Equal(t, []string{"group/project"}, fc.ProjectRunnerLookups)
	})

	t.Run("an untagged runner available to the project does not warn", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.UntaggedRunnerProjects = map[string]bool{"group/project": true}
		out := run(t, agentOnly, fc)
		assert.NotContains(t, out, warning)
	})

	t.Run("a failed runner lookup falls back to the conditional warning", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Errors = map[string]error{"ProjectHasUntaggedRunner": forge.ErrForbidden}
		out := run(t, agentOnly, fc)
		assert.Contains(t, out, warning)
		assert.Contains(t, out, "tags: []")
		assert.NotContains(t, out, "no runner available")
	})

	t.Run("control tags set do not warn", func(t *testing.T) {
		fc := forge.NewFakeClient()
		out := run(t, agentOnly+"  control_runner_tags: [shared-runners]\n", fc)
		assert.NotContains(t, out, warning)
		assert.Empty(t, fc.ProjectRunnerLookups)
	})

	t.Run("no runner tags do not warn", func(t *testing.T) {
		fc := forge.NewFakeClient()
		out := run(t, "", fc)
		assert.NotContains(t, out, warning)
		assert.Empty(t, fc.ProjectRunnerLookups)
	})
}
