package repos

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Project, group and instance CI/CD variables outrank job YAML, so a project
// or inherited override of a variable in gitlabPreauthProtectedVariables (for
// example GIT_STRATEGY=none, which leaves a stale workspace in place, or PATH)
// defers the webhook fast path just as a predefined-variable override does.
func TestEnsureGitLabWebhookFastPath_ProtectedVariableOverrideDefers(t *testing.T) {
	for _, key := range []string{"GIT_STRATEGY", "GIT_CHECKOUT", "GIT_CLEAN_FLAGS", "PATH", "LD_PRELOAD"} {
		t.Run("project "+key, func(t *testing.T) {
			c := newWebhookFake()
			forbidInheritedScopes(c)
			c.VariableValues[webhookTestOwner+"/"+webhookTestRepo+"/"+key] = "none"

			res := ensureWebhook(t, c, false, false)

			assert.Equal(t, "deferred", res.Action)
			assert.Empty(t, c.CreatedTriggerTokens)
			assert.Contains(t, strings.Join(res.Details, "\n"), "predefined project variable override: "+key)
		})
	}

	t.Run("group GIT_STRATEGY", func(t *testing.T) {
		c := newWebhookFake()
		c.OrgVariables = map[string]bool{webhookTestOwner + "/GIT_STRATEGY": true}

		res := ensureWebhook(t, c, false, false)

		assert.Equal(t, "deferred", res.Action)
		assert.Empty(t, c.CreatedTriggerTokens)
		assert.Contains(t, strings.Join(res.Details, "\n"), "group variable override: GIT_STRATEGY")
	})

	t.Run("instance GIT_STRATEGY", func(t *testing.T) {
		c := newWebhookFake()
		c.InstanceVariables = []string{"GIT_STRATEGY"}

		res := ensureWebhook(t, c, false, false)

		assert.Equal(t, "deferred", res.Action)
		assert.Empty(t, c.CreatedTriggerTokens)
		assert.Contains(t, strings.Join(res.Details, "\n"), "instance variable override: GIT_STRATEGY")
	})

	t.Run("unrelated project variable does not defer", func(t *testing.T) {
		c := newWebhookFake()
		forbidInheritedScopes(c)
		c.VariableValues[webhookTestOwner+"/"+webhookTestRepo+"/MY_SETTING"] = "x"

		res := ensureWebhook(t, c, false, false)

		assert.NotEqual(t, "deferred", res.Action)
	})
}
