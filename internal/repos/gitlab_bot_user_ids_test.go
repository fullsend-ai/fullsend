package repos

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

const (
	botIDsRotation = `{"version":2,"roles":{"poller":{"managed_user_id":11},"analyst":{"managed_user_id":12},"coder":{"managed_user_id":13}}}`
	botIDsGens     = `{"version":1,"current_user_id":21,"retiring_user_id":22,"abandoned_user_ids":[23],"pending":{"phase":"account_recorded","user_id":24}}`
)

func TestGitLabBotUserIDs(t *testing.T) {
	for _, tc := range []struct {
		name, rotation, gens string
		want                 []int
		wantErr              bool
	}{
		{name: "nothing recorded"},
		{name: "rotation state only", rotation: botIDsRotation, want: []int{11, 12}},
		{name: "generation state only", gens: botIDsGens, want: []int{21}},
		{name: "both, sorted and deduplicated", rotation: `{"version":2,"roles":{"poller":{"managed_user_id":21},"analyst":{"managed_user_id":12}}}`, gens: botIDsGens, want: []int{12, 21}},
		{name: "a cutover records the replacement before the generation", rotation: botIDsRotation, gens: botIDsGens, want: []int{11, 12, 21}},
		{name: "supplied account without managed provenance is not listed", rotation: `{"version":2,"roles":{"poller":{"supplied_user_id":31}}}`},
		{name: "unreadable rotation state", rotation: `{`, wantErr: true},
		{name: "unreadable generation state", gens: `{not json`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			if tc.rotation != "" {
				fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = tc.rotation
			}
			if tc.gens != "" {
				fc.VariableValues["g/p/"+forge.VarGitLabPollerGenerations] = tc.gens
			}
			ids, err := GitLabBotUserIDs(context.Background(), fc, "g", "p")
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, ids)
		})
	}
}

func TestFormatGitLabBotUserIDs(t *testing.T) {
	assert.Equal(t, "", FormatGitLabBotUserIDs(nil))
	assert.Equal(t, "7", FormatGitLabBotUserIDs([]int{7}))
	assert.Equal(t, "7,12", FormatGitLabBotUserIDs([]int{7, 12}))
}

func TestEnsureGitLabBotUserIDs(t *testing.T) {
	ctx := context.Background()
	const key = "g/p/" + forge.VarGitLabBotUserIDs

	t.Run("writes the protected variable on first install", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = botIDsRotation
		res, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.NoError(t, err)
		assert.Equal(t, "update", res.Action)
		assert.Equal(t, "11,12", fc.VariableValues[key])
		require.Len(t, fc.UpdatedVariables, 1)
		assert.True(t, fc.UpdatedVariables[0].Protected)
		assert.NotContains(t, res.Detail, "11", "IDs are not echoed")
	})

	t.Run("a second install is a no-op", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = botIDsRotation
		_, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.NoError(t, err)
		fc.UpdatedVariables = nil
		res, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.NoError(t, err)
		assert.Equal(t, "none", res.Action)
		assert.Empty(t, fc.UpdatedVariables)
	})

	t.Run("a Poller generation change rewrites the value", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = botIDsRotation
		_, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.NoError(t, err)
		fc.VariableValues["g/p/"+forge.VarGitLabPollerGenerations] = `{"version":1,"current_user_id":21}`
		res, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.NoError(t, err)
		assert.Equal(t, "update", res.Action)
		assert.Equal(t, "11,12,21", fc.VariableValues[key])
	})

	t.Run("a drifted value is repaired", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = botIDsRotation
		fc.VariableValues[key] = "999"
		res, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.NoError(t, err)
		assert.Equal(t, "update", res.Action)
		assert.Equal(t, "11,12", fc.VariableValues[key])
	})

	t.Run("dry run changes nothing", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = botIDsRotation
		res, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", true)
		require.NoError(t, err)
		assert.Equal(t, "would-update", res.Action)
		assert.Empty(t, fc.UpdatedVariables)
		assert.NotContains(t, fc.VariableValues, key)
	})

	t.Run("no recorded account and no variable is a no-op", func(t *testing.T) {
		fc := forge.NewFakeClient()
		res, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.NoError(t, err)
		assert.Equal(t, "none", res.Action)
		assert.Empty(t, fc.UpdatedVariables)
		assert.Empty(t, fc.DeletedVariables)
	})

	t.Run("a stale variable is removed when no account is recorded", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues[key] = "11"
		res, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.NoError(t, err)
		assert.Equal(t, "remove", res.Action)
		assert.NotContains(t, fc.VariableValues, key)

		fc.VariableValues[key] = "11"
		res, err = EnsureGitLabBotUserIDs(ctx, fc, "g", "p", true)
		require.NoError(t, err)
		assert.Equal(t, "would-remove", res.Action)
		assert.Contains(t, fc.VariableValues, key)
	})

	t.Run("unreadable state keeps the published value", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = `{`
		fc.VariableValues[key] = "11,12"
		_, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.Error(t, err)
		assert.Equal(t, "11,12", fc.VariableValues[key])
	})

	t.Run("a write failure is reported", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = botIDsRotation
		fc.Errors["UpdateCIVariable"] = assert.AnError
		_, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.Error(t, err)
	})

	t.Run("an unreadable state variable is reported", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.VariableValues["g/p/"+forge.VarGitLabRoleRotation] = botIDsRotation
		fc.Errors["GetRepoVariable"] = assert.AnError
		_, err := EnsureGitLabBotUserIDs(ctx, fc, "g", "p", false)
		require.Error(t, err)
	})
}
