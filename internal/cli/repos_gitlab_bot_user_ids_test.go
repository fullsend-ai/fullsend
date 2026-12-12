package cli

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestConvergeGitLabBotUserIDs(t *testing.T) {
	const rotation = `{"version":2,"roles":{"poller":{"managed_user_id":11},"analyst":{"managed_user_id":12}}}`
	key := "g/p/" + forge.VarGitLabBotUserIDs

	t.Run("writes the hint and reports it", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = rotation
		var out bytes.Buffer
		convergeGitLabBotUserIDs(context.Background(), fc, ui.New(&out), "g", "p", false)
		assert.Equal(t, "11,12", fc.VariableValues[key])
		assert.Contains(t, out.String(), forge.VarGitLabBotUserIDs)
		assert.NotContains(t, out.String(), "11,12", "IDs are not printed")
	})

	t.Run("dry run writes nothing", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = rotation
		var out bytes.Buffer
		convergeGitLabBotUserIDs(context.Background(), fc, ui.New(&out), "g", "p", true)
		assert.NotContains(t, fc.VariableValues, key)
		assert.Contains(t, out.String(), "would write")
	})

	t.Run("an already current hint prints nothing", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = rotation
		fc.VariableValues[key] = "11,12"
		var out bytes.Buffer
		convergeGitLabBotUserIDs(context.Background(), fc, ui.New(&out), "g", "p", false)
		assert.Empty(t, out.String())
	})

	t.Run("a failure only warns", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = `{`
		var out bytes.Buffer
		convergeGitLabBotUserIDs(context.Background(), fc, ui.New(&out), "g", "p", false)
		assert.Contains(t, out.String(), "not converged")
		assert.NotContains(t, fc.VariableValues, key)
	})
}
