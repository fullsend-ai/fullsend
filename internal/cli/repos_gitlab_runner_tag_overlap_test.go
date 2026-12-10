package cli

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// repos install warns when every gitlab.control_runner_tags entry is also in
// gitlab.agent_runner_tags (#10200). The run selects an undeclared repo so
// it stops right after the manifest loads, before any forge write.
func TestRunReposInstall_GitLabRunnerTagOverlapWarning(t *testing.T) {
	const manifestFmt = `version: 1
defaults:
  inference:
    auth: vertex-wif
gitlab:
  url: https://gitlab.example.com
  agent_runner_tags: [fullsend-gitlab-runner]
%s  repos:
    - name: group/project
`
	run := func(t *testing.T, controlLine string) string {
		t.Helper()
		opts := gitlabInstallOpts(writeTestManifest(t, fmt.Sprintf(manifestFmt, controlLine)), forge.NewFakeClient())
		opts.repoFilter = []string{"group/undeclared"}
		var installErr error
		out := captureStdout(t, func() {
			installErr = runReposInstall(context.Background(), opts)
		})
		require.Error(t, installErr, "the undeclared selection stops the run")
		return out
	}

	t.Run("control tags in the agent tags warn", func(t *testing.T) {
		out := run(t, "  control_runner_tags: [fullsend-gitlab-runner]\n")
		assert.Contains(t, out, `gitlab.control_runner_tags entry ("fullsend-gitlab-runner") is also in gitlab.agent_runner_tags`)
	})

	t.Run("partial overlap does not warn", func(t *testing.T) {
		out := run(t, "  control_runner_tags: [fullsend-gitlab-runner, general]\n")
		assert.NotContains(t, out, "is also in gitlab.agent_runner_tags")
	})

	t.Run("distinct control tags do not warn", func(t *testing.T) {
		out := run(t, "  control_runner_tags: [shared-runners]\n")
		assert.NotContains(t, out, "is also in gitlab.agent_runner_tags")
	})

	t.Run("unset control tags do not warn", func(t *testing.T) {
		out := run(t, "")
		assert.NotContains(t, out, "is also in gitlab.agent_runner_tags")
	})
}
