package cli

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// repos install warns when gitlab.agent_runner_tags is set but
// gitlab.control_runner_tags is not (#9529). The run selects an undeclared
// repo so it stops right after the manifest loads, before any forge write.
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
	run := func(t *testing.T, tagLines string) string {
		t.Helper()
		opts := gitlabInstallOpts(writeTestManifest(t, fmt.Sprintf(manifestFmt, tagLines)), forge.NewFakeClient())
		opts.repoFilter = []string{"group/undeclared"}
		var installErr error
		out := captureStdout(t, func() {
			installErr = runReposInstall(context.Background(), opts)
		})
		require.Error(t, installErr, "the undeclared selection stops the run")
		return out
	}

	t.Run("agent tags without control tags warn", func(t *testing.T) {
		out := run(t, "  agent_runner_tags: [fullsend-gitlab-runner]\n")
		assert.Contains(t, out, warning)
		assert.Contains(t, out, "tags: []")
	})

	t.Run("control tags set do not warn", func(t *testing.T) {
		out := run(t, "  agent_runner_tags: [fullsend-gitlab-runner]\n  control_runner_tags: [shared-runners]\n")
		assert.NotContains(t, out, warning)
	})

	t.Run("no runner tags do not warn", func(t *testing.T) {
		out := run(t, "")
		assert.NotContains(t, out, warning)
	})
}
