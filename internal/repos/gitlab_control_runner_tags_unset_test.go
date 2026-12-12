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
