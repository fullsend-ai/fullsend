package repos

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestConverge_SharedOpenAIKeySelectedRepositories(t *testing.T) {
	for name, dryRun := range map[string]bool{"dry-run": true, "install": false} {
		t.Run(name, func(t *testing.T) {
			fc := newFakeClientForBatch("acme/api", "acme/web")
			fc.InheritedRepoSecrets = map[string]bool{"acme/api/" + forge.SecretOpenAIAPIKey: true}
			cfg := withoutInferenceInputs(openAIConvergeCfg("acme/api", "acme/web"))
			cfg.DryRun = dryRun
			sc := &fakeScaffoldCommit{}
			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
			require.NoError(t, err)
			require.Len(t, result.Failed(), 1)
			assert.Equal(t, "web", result.Failed()[0].Repo)
			assert.ErrorContains(t, result.Failed()[0].Error, "missing "+forge.SecretOpenAIAPIKey)
			if dryRun {
				assert.False(t, sc.called)
				assert.Empty(t, fc.Variables)
			} else {
				require.Len(t, result.Installed(), 1)
				assert.Equal(t, "api", result.Installed()[0].Repo)
			}
			_, copied := secretValue(fc, "api", forge.SecretOpenAIAPIKey)
			assert.False(t, copied)
			assert.Empty(t, fc.DeletedOrgSecrets)
		})
	}
}

func TestStatusAndReconcile_SharedOpenAIKey(t *testing.T) {
	ctx := context.Background()
	fc := newFakeClientForBatch("acme/api")
	key := "acme/api/" + forge.SecretOpenAIAPIKey
	fc.InheritedRepoSecrets = map[string]bool{key: true}
	cfg := withoutInferenceInputs(openAIConvergeCfg("acme/api"))
	status := func() RepoStatus {
		t.Helper()
		result, err := Status(ctx, cfg.Manifest, newTestClientFactory(fc), 1, nil)
		require.NoError(t, err)
		require.Len(t, result.Repos, 1)
		return result.Repos[0]
	}
	fresh := status()
	require.Empty(t, fresh.Error)
	assert.False(t, fresh.Installed, "sharing a key alone does not install Fullsend")

	fc, _ = installedOpenAIKeyOnlyFixture(t, InferenceAuthOpenAIAPIKey)
	delete(fc.Secrets, key)
	fc.InheritedRepoSecrets = map[string]bool{key: true}
	installed := status()
	require.Empty(t, installed.Error)
	assert.True(t, installed.Installed)
	assert.NotContains(t, driftsByField(installed), forge.SecretOpenAIAPIKey)
	result, err := Converge(ctx, cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed())
	assert.Empty(t, fc.CreatedSecrets)
	assert.Empty(t, fc.DeletedSecrets)
	assert.Empty(t, fc.DeletedOrgSecrets)

	delete(fc.InheritedRepoSecrets, key)
	assert.Contains(t, driftsByField(status()), forge.SecretOpenAIAPIKey, "revoked access is missing")
	fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
	assert.Contains(t, status().Error, forge.ErrForbidden.Error())
	result, err = Converge(ctx, cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Len(t, result.Failed(), 1)
	assert.ErrorIs(t, result.Failed()[0].Error, forge.ErrForbidden)
	assert.Empty(t, fc.CreatedSecrets)

	fc.Secrets[key] = true
	assert.Empty(t, status().Error, "a repository key must skip the organization lookup")
}

func TestConverge_SharedOpenAIKeyExplicitOverride(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	fc.InheritedRepoSecrets = map[string]bool{"acme/api/" + forge.SecretOpenAIAPIKey: true}
	fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
	cfg := openAIConvergeCfg("acme/api")
	cfg.DryRun = true
	run := func() ConvergeResult {
		t.Helper()
		result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
		require.NoError(t, err)
		require.Empty(t, result.Failed())
		require.Len(t, result.Results, 1)
		return result.Results[0]
	}
	var action string
	for _, a := range run().Actions {
		if a.Component == "secret:"+forge.SecretOpenAIAPIKey {
			action = a.Action
		}
	}
	assert.Equal(t, "add", action)
	assert.Empty(t, fc.CreatedSecrets)
	cfg.DryRun = false
	run()
	value, ok := secretValue(fc, "api", forge.SecretOpenAIAPIKey)
	require.True(t, ok)
	assert.Equal(t, testOpenAIAPIKey, value)
	assert.Empty(t, fc.DeletedOrgSecrets)
}
