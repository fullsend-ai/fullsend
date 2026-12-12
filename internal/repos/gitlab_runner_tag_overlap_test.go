package repos

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestGitLabRunnerTagOverlapWarning(t *testing.T) {
	tests := []struct {
		name    string
		agent   []string
		control []string
		want    []string // substrings; nil means no warning
	}{
		{name: "no overlap", agent: []string{"a"}, control: []string{"b"}},
		{name: "partial overlap does not warn", agent: []string{"shared", "sandbox"}, control: []string{"shared", "general"}},
		{name: "partial overlap with a shared tag in each does not warn", agent: []string{"a", "b"}, control: []string{"b", "c"}},
		{name: "control subset of agent warns", agent: []string{"shared", "sandbox"}, control: []string{"shared"}, want: []string{`entry ("shared") is also in`}},
		{name: "identical sets", agent: []string{"a"}, control: []string{"a"}, want: []string{`entry ("a") is also in`}},
		{name: "multiple control tags listed once each", agent: []string{"a", "b", "c"}, control: []string{"b", "a", "b"}, want: []string{`entry ("b", "a") is also in`}},
		{name: "unset control tags render tags: [] and never warn", agent: []string{"a"}},
		{name: "unset agent tags", control: []string{"a"}},
		{name: "both unset"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Manifest{GitLab: &PlatformConfig{AgentRunnerTags: tt.agent, ControlRunnerTags: tt.control}}
			got := GitLabRunnerTagOverlapWarning(m)
			if tt.want == nil {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, "gitlab.control_runner_tags")
			assert.Contains(t, got, "agent jobs queue behind polls")
			for _, w := range tt.want {
				assert.Contains(t, got, w)
			}
		})
	}
}

func TestGitLabRunnerTagOverlapWarning_NoGitLabSection(t *testing.T) {
	assert.Empty(t, GitLabRunnerTagOverlapWarning(nil))
	assert.Empty(t, GitLabRunnerTagOverlapWarning(&Manifest{}))
	assert.Empty(t, GitLabRunnerTagOverlapWarning(&Manifest{GitHub: &PlatformConfig{}}))
}

func TestStatus_GitLabRunnerTagOverlapWarning(t *testing.T) {
	statusFor := func(t *testing.T, control []string) *StatusResult {
		t.Helper()
		m := &Manifest{
			Version:  1,
			Defaults: testInferenceDefaults(),
			GitLab: &PlatformConfig{
				AgentRunnerTags:   []string{"fullsend-gitlab-runner"},
				ControlRunnerTags: control,
			},
		}
		result, err := Status(context.Background(), m, newTestClientFactory(forge.NewFakeClient()), 4, nil)
		require.NoError(t, err)
		return result
	}

	t.Run("overlap is reported", func(t *testing.T) {
		result := statusFor(t, []string{"fullsend-gitlab-runner"})
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0], `entry ("fullsend-gitlab-runner") is also in gitlab.agent_runner_tags`)
	})

	t.Run("distinct control tags are not reported", func(t *testing.T) {
		result := statusFor(t, []string{"shared-runners"})
		assert.Empty(t, result.Warnings)
	})

	t.Run("partial overlap is not reported", func(t *testing.T) {
		result := statusFor(t, []string{"fullsend-gitlab-runner", "general"})
		assert.Empty(t, result.Warnings)
	})

	t.Run("unset control tags are not reported as overlap", func(t *testing.T) {
		result := statusFor(t, nil)
		for _, w := range result.Warnings {
			assert.NotContains(t, w, "is also in gitlab.agent_runner_tags")
		}
	})
}
