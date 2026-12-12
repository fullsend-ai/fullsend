package repos

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestGitLabControlRunnerTagsUnsetWarning(t *testing.T) {
	tests := []struct {
		name    string
		agent   []string
		control []string
		warn    bool
	}{
		{name: "agent set, control unset warns", agent: []string{"a"}, warn: true},
		{name: "agent set, control empty warns", agent: []string{"a"}, control: []string{}, warn: true},
		{name: "both set", agent: []string{"a"}, control: []string{"b"}},
		{name: "control unset, agent unset", control: nil},
		{name: "control set, agent unset", control: []string{"b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manifest{GitLab: &PlatformConfig{AgentRunnerTags: tt.agent, ControlRunnerTags: tt.control}}
			got := GitLabControlRunnerTagsUnsetWarning(m)
			if !tt.warn {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, "gitlab.control_runner_tags is not")
			assert.Contains(t, got, "tags: []")
			assert.Contains(t, got, "fullsend repos set gitlab.control_runner_tags")
		})
	}
}

func TestGitLabControlRunnerTagsUnsetWarning_NoGitLabSection(t *testing.T) {
	assert.Empty(t, GitLabControlRunnerTagsUnsetWarning(nil))
	assert.Empty(t, GitLabControlRunnerTagsUnsetWarning(&Manifest{}))
	assert.Empty(t, GitLabControlRunnerTagsUnsetWarning(&Manifest{GitHub: &PlatformConfig{}}))
}

func TestStatus_GitLabControlRunnerTagsUnsetWarning(t *testing.T) {
	statusFor := func(t *testing.T, agent, control []string) *StatusResult {
		t.Helper()
		m := &Manifest{
			Version:  1,
			Defaults: testInferenceDefaults(),
			GitLab: &PlatformConfig{
				AgentRunnerTags:   agent,
				ControlRunnerTags: control,
			},
		}
		result, err := Status(context.Background(), m, newTestClientFactory(forge.NewFakeClient()), 4, nil)
		require.NoError(t, err)
		return result
	}

	t.Run("agent tags without control tags are reported", func(t *testing.T) {
		result := statusFor(t, []string{"fullsend-gitlab-runner"}, nil)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0], "gitlab.agent_runner_tags is set but gitlab.control_runner_tags is not")
	})

	t.Run("control tags set are not reported", func(t *testing.T) {
		result := statusFor(t, []string{"fullsend-gitlab-runner"}, []string{"shared-runners"})
		assert.Empty(t, result.Warnings)
	})

	t.Run("no tags are not reported", func(t *testing.T) {
		result := statusFor(t, nil, nil)
		assert.Empty(t, result.Warnings)
	})
}

func TestGitLabControlRunnerTagsUnsetWarnings_RunnerLookup(t *testing.T) {
	const fallback = "gitlab.agent_runner_tags is set but gitlab.control_runner_tags is not, so control-plane jobs"
	manifest := &Manifest{GitLab: &PlatformConfig{AgentRunnerTags: []string{"fullsend-gitlab-runner"}}}
	targets := []ResolvedRepo{
		{Owner: "grp", Repo: "has-untagged", Forge: ForgeGitLab},
		{Owner: "grp", Repo: "tagged-only", Forge: ForgeGitLab},
	}
	run := func(fc *forge.FakeClient, tgts []ResolvedRepo) []string {
		return GitLabControlRunnerTagsUnsetWarnings(context.Background(), manifest, newTestClientFactory(fc), tgts)
	}

	t.Run("an untagged runner present prints nothing", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.UntaggedRunnerProjects = map[string]bool{"grp/has-untagged": true}
		assert.Empty(t, run(fc, targets[:1]))
		assert.Equal(t, []string{"grp/has-untagged"}, fc.ProjectRunnerLookups)
	})

	t.Run("only tagged runners warn for that project", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.UntaggedRunnerProjects = map[string]bool{"grp/has-untagged": true}
		got := run(fc, targets)
		require.Len(t, got, 1)
		assert.Contains(t, got[0], "no runner available to grp/tagged-only accepts untagged jobs")
		assert.Contains(t, got[0], "will never start")
		assert.Contains(t, got[0], "fullsend repos set gitlab.control_runner_tags")
		assert.NotContains(t, got[0], "has-untagged")
	})

	t.Run("a lookup failure falls back to the conditional warning", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Errors = map[string]error{"ProjectHasUntaggedRunner": forge.ErrForbidden}
		got := run(fc, targets)
		require.Len(t, got, 1)
		assert.Contains(t, got[0], fallback)
	})

	t.Run("no target project falls back without a lookup", func(t *testing.T) {
		fc := forge.NewFakeClient()
		got := run(fc, nil)
		require.Len(t, got, 1)
		assert.Contains(t, got[0], fallback)
		assert.Empty(t, fc.ProjectRunnerLookups)
	})

	t.Run("GitHub targets are not looked up", func(t *testing.T) {
		fc := forge.NewFakeClient()
		got := run(fc, []ResolvedRepo{{Owner: "o", Repo: "r", Forge: ForgeGitHub}})
		require.Len(t, got, 1)
		assert.Contains(t, got[0], fallback)
		assert.Empty(t, fc.ProjectRunnerLookups)
	})

	t.Run("no warning condition means no lookup", func(t *testing.T) {
		fc := forge.NewFakeClient()
		m := &Manifest{GitLab: &PlatformConfig{AgentRunnerTags: []string{"a"}, ControlRunnerTags: []string{"b"}}}
		assert.Empty(t, GitLabControlRunnerTagsUnsetWarnings(context.Background(), m, newTestClientFactory(fc), targets))
		assert.Empty(t, fc.ProjectRunnerLookups)
	})
}

// perProjectRunnerClient answers the runner lookup per project, so one
// failing lookup can sit beside a definite answer.
type perProjectRunnerClient struct {
	*forge.FakeClient
	errFor string
}

func (c perProjectRunnerClient) ProjectHasUntaggedRunner(ctx context.Context, owner, repo string) (bool, error) {
	if owner+"/"+repo == c.errFor {
		return false, forge.ErrForbidden
	}
	return c.FakeClient.ProjectHasUntaggedRunner(ctx, owner, repo)
}

func TestGitLabControlRunnerTagsUnsetWarnings_PartialLookupFailure(t *testing.T) {
	manifest := &Manifest{GitLab: &PlatformConfig{AgentRunnerTags: []string{"fullsend-gitlab-runner"}}}
	targets := []ResolvedRepo{
		{Owner: "grp", Repo: "unreadable", Forge: ForgeGitLab},
		{Owner: "grp", Repo: "tagged-only", Forge: ForgeGitLab},
	}
	client := perProjectRunnerClient{FakeClient: forge.NewFakeClient(), errFor: "grp/unreadable"}
	got := GitLabControlRunnerTagsUnsetWarnings(context.Background(), manifest, newTestClientFactory(client), targets)
	require.Len(t, got, 2)
	assert.Contains(t, got[0], "no runner available to grp/tagged-only accepts untagged jobs")
	assert.Contains(t, got[1], "gitlab.agent_runner_tags is set but gitlab.control_runner_tags is not, so control-plane jobs")
}
