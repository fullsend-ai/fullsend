package repos

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/preset"
)

const (
	reviewFixOnlyConfig = "roles:\n  - review\n  - fix\n"
	triageEnabledConfig = "roles:\n  - triage\n  - review\n  - fix\n"
	disabledAgentConfig = "agents:\n  - name: triage\n    enabled: false\n  - name: code\n    enabled: false\n"
	// roles: [review, fix] with triage and code disabled: the only
	// configuration that turns issue events off.
	reviewFixDisabledConfig = reviewFixOnlyConfig + disabledAgentConfig
)

func setWebhookConfig(c webhookFake, overlay, base string) {
	prefix := webhookTestOwner + "/" + webhookTestRepo + "/"
	delete(c.FileContents, prefix+preset.OverlayPath)
	delete(c.FileContents, prefix+preset.BasePath)
	if overlay != "" {
		c.FileContents[prefix+preset.OverlayPath] = []byte(overlay)
	}
	if base != "" {
		c.FileContents[prefix+preset.BasePath] = []byte(base)
	}
}

func assertWebhookEvents(t *testing.T, c webhookFake, issues bool) {
	t.Helper()
	require.Len(t, c.hooks(), 1)
	hook := c.hooks()[0]
	assert.Equal(t, issues, hook.IssuesEvents, "issues_events")
	assert.False(t, hook.ConfidentialIssuesEvents, "confidential_issues_events is never subscribed")
	assert.True(t, hook.NoteEvents, "note_events stays on")
	assert.True(t, hook.MergeRequestsEvents, "merge_requests_events stays on")
}

func TestGitLabWebhookEvents_FollowEnabledAgents(t *testing.T) {
	tests := []struct {
		name    string
		overlay string
		base    string
		issues  bool
	}{
		{name: "no committed configuration subscribes to issues", issues: true},
		{name: "roles review and fix with nothing disabled stay on, the router ignores roles", overlay: reviewFixOnlyConfig, issues: true},
		{name: "triage in roles", overlay: triageEnabledConfig, issues: true},
		{name: "code in roles", overlay: "roles:\n  - coder\n  - review\n", issues: true},
		{name: "triage and code both disabled", overlay: disabledAgentConfig, issues: false},
		{name: "roles review and fix with triage and code both disabled", overlay: reviewFixDisabledConfig, issues: false},
		{name: "only triage disabled keeps code", overlay: "agents:\n  - name: triage\n    enabled: false\n", issues: true},
		{name: "only code disabled keeps triage", overlay: "agents:\n  - name: code\n    enabled: false\n", issues: true},
		{name: "an enabled triage entry", overlay: reviewFixDisabledConfig + "  - name: triage\n    enabled: true\n", issues: true},
		{name: "roles from the base layer stay on", base: reviewFixOnlyConfig, overlay: "{}\n", issues: true},
		{name: "disabled entries from the base layer", base: disabledAgentConfig, overlay: "{}\n", issues: false},
		{name: "overlay entry re-enables a base-disabled agent", base: disabledAgentConfig, overlay: "agents:\n  - name: code\n    enabled: true\n", issues: true},
		{name: "unparseable configuration fails open", overlay: "roles: [unterminated\n", issues: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newWebhookFake()
			setWebhookConfig(c, tt.overlay, tt.base)
			ensureWebhook(t, c, false, false)
			assertWebhookEvents(t, c, tt.issues)

			needs, err := GitLabWebhookNeedsProvisioning(context.Background(), c, webhookTestBase, webhookTestOwner, webhookTestRepo)
			require.NoError(t, err)
			assert.False(t, needs, "the probe reports no drift for the converged event flags")

			res := ensureWebhook(t, c, false, false)
			assert.Equal(t, "none", res.Action, "a second install is a no-op")
			assert.Empty(t, c.UpdatedProjectHooks)
		})
	}
}

// Enabling an agent after the hook was provisioned without issue events turns
// the events back on at the next install, and the probe reports the drift
// until then.
func TestGitLabWebhookEvents_EnableLaterTurnsIssueEventsBackOn(t *testing.T) {
	c := newWebhookFake()
	setWebhookConfig(c, reviewFixDisabledConfig, "")
	ensureWebhook(t, c, false, false)
	assertWebhookEvents(t, c, false)

	setWebhookConfig(c, reviewFixOnlyConfig, "")
	needs, err := GitLabWebhookNeedsProvisioning(context.Background(), c, webhookTestBase, webhookTestOwner, webhookTestRepo)
	require.NoError(t, err)
	assert.True(t, needs, "an enabled agent needs issue events the hook no longer subscribes to")

	res := ensureWebhook(t, c, false, false)
	assert.Equal(t, "update", res.Action)
	require.Len(t, c.UpdatedProjectHooks, 1)
	assertWebhookEvents(t, c, true)

	needs, err = GitLabWebhookNeedsProvisioning(context.Background(), c, webhookTestBase, webhookTestOwner, webhookTestRepo)
	require.NoError(t, err)
	assert.False(t, needs)
}

// Disabling the agents after install narrows an existing hook.
func TestGitLabWebhookEvents_DisableLaterTurnsIssueEventsOff(t *testing.T) {
	c := newWebhookFake()
	ensureWebhook(t, c, false, false)
	assertWebhookEvents(t, c, true)

	setWebhookConfig(c, disabledAgentConfig, "")
	res := ensureWebhook(t, c, false, false)
	assert.Equal(t, "update", res.Action)
	assertWebhookEvents(t, c, false)
}

func TestGitLabIssueEventsNeeded_ReadFailureFailsOpen(t *testing.T) {
	c := newWebhookFake()
	setWebhookConfig(c, reviewFixDisabledConfig, "")
	assert.False(t, gitlabIssueEventsNeeded(context.Background(), c, webhookTestOwner, webhookTestRepo))

	c.Errors["GetFileContent"] = assert.AnError
	assert.True(t, gitlabIssueEventsNeeded(context.Background(), c, webhookTestOwner, webhookTestRepo))
}
