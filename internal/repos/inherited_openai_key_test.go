package repos

import (
	"context"
	"maps"
	"os"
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

func TestProbeComponentsForAuth_SharedOpenAIKey(t *testing.T) {
	const key = "acme/api/" + forge.SecretOpenAIAPIKey
	for _, tc := range []struct {
		name, forgeName          string
		local, shared, inherited bool
	}{
		{"shared", ForgeGitHub, false, true, true},
		{"absent", ForgeGitHub, false, false, false},
		{"local takes precedence", ForgeGitHub, true, true, false},
		{"GitLab skips inheritance", ForgeGitLab, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeClientForBatch("acme/api")
			fc.Secrets[key] = tc.local
			fc.InheritedRepoSecrets = map[string]bool{key: tc.shared}
			if tc.forgeName == ForgeGitLab || tc.local {
				fc.Errors["InheritedRepoSecretExists"] = forge.ErrNotSupported
			}
			components, err := ProbeComponentsForAuth(context.Background(), fc, "acme", "api", tc.forgeName, InferenceAuthOpenAIAPIKey, defaultForgeConfig, nil)
			require.NoError(t, err)
			for _, c := range components {
				if c.Name == "secret:"+forge.SecretOpenAIAPIKey {
					assert.Equal(t, tc.inherited, c.Inherited)
					assert.Equal(t, tc.local || tc.inherited, c.Present)
					assert.Equal(t, tc.local || tc.inherited, c.Match)
					return
				}
			}
			t.Fatal("missing OpenAI key probe")
		})
	}
}

func TestUninstall_SharedOpenAIKey(t *testing.T) {
	fc := newInstalledFakeClient("acme/api")
	fc.OrgSecrets = map[string]bool{"acme/" + forge.SecretOpenAIAPIKey: true}
	fc.InheritedRepoSecrets = map[string]bool{
		"acme/api/" + forge.SecretOpenAIAPIKey: true,
		"acme/web/" + forge.SecretOpenAIAPIKey: true,
	}
	org, access := maps.Clone(fc.OrgSecrets), maps.Clone(fc.InheritedRepoSecrets)
	fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
	results, err := Uninstall(context.Background(), UninstallConfig{
		Manifest: openAIConvergeCfg("acme/api").Manifest,
		Repos:    []string{"acme/api"}, Direct: true, MaxConcurrency: 1,
	}, newTestClientFactory(fc), uninstallCommitFn(fc), nil)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.True(t, results[0].Success, "%v", results[0].Error)
	assert.NotEmpty(t, fc.DeletedSecrets, "the repository cleanup must run")
	assert.Empty(t, fc.DeletedOrgSecrets)
	assert.Equal(t, org, fc.OrgSecrets)
	assert.Equal(t, access, fc.InheritedRepoSecrets)
}

func TestManagedConfig_SharedOpenAIKey(t *testing.T) {
	for _, denied := range []bool{false, true} {
		name := "shared key keeps a fresh install pristine"
		if denied {
			name = "lookup failure stops writeback"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			m := openAIConvergeCfg("acme/api").Manifest
			path := writebackManifestFile(t, m)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			fc := newFakeClientForBatch("acme/api")
			fc.InheritedRepoSecrets = map[string]bool{"acme/api/" + forge.SecretOpenAIAPIKey: true}
			if denied {
				fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
			}
			factory := newTestClientFactory(fc)
			cfg := ManagedConfigWritebackConfig{Manifest: m, ManifestPath: path}
			preflight := PreflightProposedManagedSafety(ctx, cfg, factory)
			names, err := EnsureManagedConfigDefaults(ctx, cfg, factory, noopProgress)
			if denied {
				require.ErrorIs(t, preflight, forge.ErrForbidden)
				require.ErrorIs(t, err, forge.ErrForbidden)
				after, readErr := os.ReadFile(path)
				require.NoError(t, readErr)
				assert.Equal(t, before, after)
				return
			}
			require.NoError(t, preflight)
			require.NoError(t, err)
			assert.Equal(t, []string{"acme/api"}, names)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotEqual(t, before, after)
			reloaded, err := LoadManifest(ctx, path)
			require.NoError(t, err)
			resolved, ok := reloaded.ResolveConfig("acme", "api")
			require.True(t, ok)
			policy := resolved.Managed.IssueTracking()
			require.NotNil(t, policy)
			require.NotNil(t, policy.GitHub)
			assert.Equal(t, []string{"fullsend-ai/fullsend", "fullsend-ai/agents"}, policy.GitHub.AllowedTargets.Repos)
		})
	}
}
