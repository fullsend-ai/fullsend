package repos

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/preset"
)

var gcpSecretNames = []string{forge.SecretGCPProjectID, forge.SecretGCPWIFProvider}

// shareGCPSecrets removes the repository GCP pair of acme/api and shares
// matching organization secrets with it instead.
func shareGCPSecrets(fc *forge.FakeClient) {
	fc.InheritedRepoSecrets = map[string]bool{}
	for _, name := range gcpSecretNames {
		delete(fc.Secrets, "acme/api/"+name)
		fc.InheritedRepoSecrets["acme/api/"+name] = true
	}
}

func componentByName(t *testing.T, components []ComponentStatus, name string) ComponentStatus {
	t.Helper()
	for _, c := range components {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("missing component %s in %+v", name, components)
	return ComponentStatus{}
}

func TestProbeComponents_SharedVertexSecrets(t *testing.T) {
	for _, tc := range []struct {
		name, forgeName, auth  string
		declaredProject        string
		local, shared, lookups bool
		inherited, match       bool
	}{
		{name: "shared", forgeName: ForgeGitHub, auth: InferenceAuthVertexWIF, shared: true, lookups: true, inherited: true, match: true},
		{name: "absent", forgeName: ForgeGitHub, auth: InferenceAuthVertexWIF, lookups: true},
		{name: "local takes precedence", forgeName: ForgeGitHub, auth: InferenceAuthVertexWIF, local: true, shared: true, match: true},
		{name: "mix with openai-wif", forgeName: ForgeGitHub, auth: InferenceAuthVertexWIF + "," + InferenceAuthOpenAIWIF, shared: true, lookups: true, inherited: true, match: true},
		{name: "declared project writes locally", forgeName: ForgeGitHub, auth: InferenceAuthVertexWIF, declaredProject: "inf-proj", shared: true},
		{name: "GitLab skips inheritance", forgeName: ForgeGitLab, auth: InferenceAuthVertexWIF, shared: true},
		// openai-wif alone keeps the pair optional and repository-local.
		{name: "optional pair stays local", forgeName: ForgeGitHub, auth: InferenceAuthOpenAIWIF, shared: true, match: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeClientForBatch("acme/api")
			shareGCPSecrets(fc)
			for _, name := range gcpSecretNames {
				fc.Secrets["acme/api/"+name] = tc.local
				fc.InheritedRepoSecrets["acme/api/"+name] = tc.shared
			}
			if !tc.lookups {
				fc.Errors["InheritedRepoSecretExists"] = forge.ErrNotSupported
			}
			cfg := ResolvedConfig{Owner: "acme", Repo: "api", Forge: tc.forgeName, InferenceAuth: tc.auth, DeclaredInferenceProject: tc.declaredProject}
			components, err := ProbeComponentsForConfig(context.Background(), fc, cfg, defaultForgeConfig, nil)
			require.NoError(t, err)
			for _, name := range gcpSecretNames {
				c := componentByName(t, components, "secret:"+name)
				assert.Equal(t, tc.inherited, c.Inherited, name)
				assert.Equal(t, tc.local || tc.inherited, c.Present, name)
				assert.Equal(t, tc.match, c.Match, name)
			}
			assert.Equal(t, tc.local, anyComponentPresent(components), "only repository secrets are installation evidence")
		})
	}
}

func TestProbeComponents_SharedSecretLookupError(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
	_, err := ProbeComponentsForAuth(context.Background(), fc, "acme", "api", ForgeGitHub, InferenceAuthVertexWIF, defaultForgeConfig, nil)
	require.ErrorIs(t, err, forge.ErrForbidden)
	assert.ErrorContains(t, err, forge.SecretGCPProjectID)

	cfg := ResolvedConfig{Owner: "acme", Repo: "api", Forge: ForgeGitHub, Managed: mustManagedConfig(t, gatewayAPIKeyYAML).Writer()}
	_, err = ProbeComponentsForConfig(context.Background(), fc, cfg, defaultForgeConfig, nil)
	require.ErrorIs(t, err, forge.ErrForbidden)
	assert.ErrorContains(t, err, forge.SecretInferenceGatewayAPIKey)
}

func TestProbeComponentsForConfig_SharedGatewayAPIKey(t *testing.T) {
	key := "acme/api/" + forge.SecretInferenceGatewayAPIKey
	for _, tc := range []struct {
		name, forgeName   string
		shared, inherited bool
	}{
		{"shared", ForgeGitHub, true, true},
		{"absent", ForgeGitHub, false, false},
		{"GitLab skips inheritance", ForgeGitLab, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeClientForBatch("acme/api")
			fc.InheritedRepoSecrets = map[string]bool{key: tc.shared}
			if tc.forgeName == ForgeGitLab {
				fc.Errors["InheritedRepoSecretExists"] = forge.ErrNotSupported
			}
			cfg := ResolvedConfig{Owner: "acme", Repo: "api", Forge: tc.forgeName, Managed: mustManagedConfig(t, gatewayAPIKeyYAML).Writer()}
			components, err := ProbeComponentsForConfig(context.Background(), fc, cfg, defaultForgeConfig, nil)
			require.NoError(t, err)
			c := componentByName(t, components, "secret:"+forge.SecretInferenceGatewayAPIKey)
			assert.Equal(t, tc.inherited, c.Inherited)
			assert.Equal(t, tc.inherited, c.Present)
			assert.Equal(t, tc.inherited, c.Match, "an inherited key is ready")
			assert.Empty(t, c.Actual)
		})
	}
}

func TestConvergeAndStatus_SharedVertexSecrets(t *testing.T) {
	ctx := context.Background()
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(newConvergeManifest("acme/api")))
	status := func(fc *forge.FakeClient) RepoStatus {
		t.Helper()
		result, err := Status(ctx, cfg.Manifest, newTestClientFactory(fc), 1, nil)
		require.NoError(t, err)
		require.Len(t, result.Repos, 1)
		return result.Repos[0]
	}

	for name, dryRun := range map[string]bool{"dry-run": true, "install": false} {
		t.Run("fresh "+name, func(t *testing.T) {
			fc := newFakeClientForBatch("acme/api")
			shareGCPSecrets(fc)
			fresh := status(fc)
			require.Empty(t, fresh.Error)
			assert.False(t, fresh.Installed, "shared secrets alone do not install Fullsend")

			runCfg := cfg
			runCfg.DryRun = dryRun
			result, err := Converge(ctx, runCfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
			require.NoError(t, err)
			require.Empty(t, result.Failed(), "%+v", result.Results)
			assert.Empty(t, fc.CreatedSecrets, "shared secrets are not copied")
		})
	}

	t.Run("installed", func(t *testing.T) {
		fc := newFakeClientForBatch("acme/api")
		markFullyInstalled(fc, "acme", "api")
		populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
		shareGCPSecrets(fc)
		installed := status(fc)
		require.Empty(t, installed.Error)
		assert.True(t, installed.Installed)
		drifts := driftsByField(installed)
		for _, name := range gcpSecretNames {
			assert.NotContains(t, drifts, name)
		}
		result, err := Converge(ctx, cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
		require.NoError(t, err)
		require.Empty(t, result.Failed())
		assert.Empty(t, fc.CreatedSecrets)
		assert.Empty(t, fc.DeletedSecrets)
		assert.Empty(t, fc.DeletedOrgSecrets)

		delete(fc.InheritedRepoSecrets, "acme/api/"+forge.SecretGCPWIFProvider)
		assert.Contains(t, driftsByField(status(fc)), forge.SecretGCPWIFProvider, "revoked access is missing")

		fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
		assert.Contains(t, status(fc).Error, forge.ErrForbidden.Error())
		result, err = Converge(ctx, cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
		require.NoError(t, err)
		require.Len(t, result.Failed(), 1)
		assert.ErrorIs(t, result.Failed()[0].Error, forge.ErrForbidden)
		assert.Empty(t, fc.CreatedSecrets)
	})

	t.Run("supplied project writes repository secrets", func(t *testing.T) {
		fc := newFakeClientForBatch("acme/api")
		shareGCPSecrets(fc)
		fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
		result, err := Converge(ctx, convergeCfgWithDefaults(cfg.Manifest), newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
		require.NoError(t, err)
		require.Empty(t, result.Failed(), "%+v", result.Results)
		for _, name := range gcpSecretNames {
			_, ok := secretValue(fc, "api", name)
			assert.True(t, ok, "%s is written to the repository", name)
		}
	})
}

func TestConvergeAndStatus_SharedGatewayAPIKey(t *testing.T) {
	ctx := context.Background()
	m := newConvergeManifest("acme/api")
	m.Defaults.Inference.Auth = ""
	m.Defaults.Config = mustManagedConfig(t, gatewayAPIKeyYAML)
	require.NoError(t, m.Validate())
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))

	fc := newFakeClientForBatch("acme/api")
	fc.InheritedRepoSecrets = map[string]bool{"acme/api/" + forge.SecretInferenceGatewayAPIKey: true}
	result, err := Status(ctx, m, newTestClientFactory(fc), 1, nil)
	require.NoError(t, err)
	require.Len(t, result.Repos, 1)
	require.Empty(t, result.Repos[0].Error)
	assert.False(t, result.Repos[0].Installed, "a shared key alone does not install Fullsend")

	converged, err := Converge(ctx, cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, converged.Failed(), "%+v", converged.Results)
	assert.Empty(t, fc.CreatedSecrets)

	result, err = Status(ctx, m, newTestClientFactory(fc), 1, nil)
	require.NoError(t, err)
	require.Len(t, result.Repos, 1)
	assert.NotContains(t, driftsByField(result.Repos[0]), forge.SecretInferenceGatewayAPIKey)

	fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
	converged, err = Converge(ctx, cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Len(t, converged.Failed(), 1)
	assert.ErrorIs(t, converged.Failed()[0].Error, forge.ErrForbidden)
}

func TestManagedConfig_SuppliedVertexProjectSkipsSharedLookup(t *testing.T) {
	ctx := context.Background()
	m := newConvergeManifest("acme/api")
	fc := newFakeClientForBatch("acme/api")
	fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
	factory := newTestClientFactory(fc)

	cfg := ManagedConfigWritebackConfig{Manifest: m}
	require.ErrorIs(t, PreflightProposedManagedSafety(ctx, cfg, factory), forge.ErrForbidden)

	cfg.VertexProjectSupplied = true
	require.NoError(t, PreflightProposedManagedSafety(ctx, cfg, factory))
}

// A reusable workflow that declares the GCP pair required is satisfied by
// shared organization secrets when vertex-wif is selected alongside
// openai-wif, in both the status probe and the converge contract check.
func TestOpenAIWIFWorkflowContract_SharedGCPSecrets(t *testing.T) {
	ctx := context.Background()
	newFixture := func(t *testing.T) *forge.FakeClient {
		fc := forge.NewFakeClient()
		populateInstalledRepo(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com", "us-central1")
		serveOpenAIWIFWorkflows(fc, "v1.0.0", true)
		for _, path := range openAIWIFReusableWorkflows {
			fc.FileContentsRef["fullsend-ai/fullsend/"+path+"@v1.0.0"] = reusableWorkflowFixture(true, true)
		}
		shareGCPSecrets(fc)
		return fc
	}

	t.Run("probe inherits shared secrets", func(t *testing.T) {
		fc := newFixture(t)
		cs, err := probeOpenAIWIFWorkflows(ctx, fc, "acme", "api", defaultForgeConfig, true)
		require.NoError(t, err)
		assert.True(t, cs.Match, cs.Actual)
	})
	t.Run("probe without inheritance stays repository-local", func(t *testing.T) {
		fc := newFixture(t)
		cs, err := probeOpenAIWIFWorkflows(ctx, fc, "acme", "api", defaultForgeConfig, false)
		require.NoError(t, err)
		assert.False(t, cs.Match)
	})
	t.Run("probe lookup error is returned", func(t *testing.T) {
		fc := newFixture(t)
		fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
		_, err := probeOpenAIWIFWorkflows(ctx, fc, "acme", "api", defaultForgeConfig, true)
		require.ErrorIs(t, err, forge.ErrForbidden)
	})
	t.Run("live check follows the selected routes", func(t *testing.T) {
		for _, tc := range []struct {
			auth string
			want bool
		}{
			{InferenceAuthVertexWIF + "," + InferenceAuthOpenAIWIF, true},
			{InferenceAuthOpenAIWIF, false},
		} {
			fc := newFixture(t)
			setOpenAIWIFVariables(fc, "acme/api", openAIWIFVariables...)
			fc.FileContents["acme/api/"+preset.OverlayPath] = openAIWIFConfigYAML(t, config.OpenAIWIFConfig{Audience: "aud", IdentityProviderID: "idp", ServiceAccountID: "sa"})
			live, err := selectedCredentialContractLive(ctx,
				ResolvedConfig{Owner: "acme", Repo: "api", Forge: ForgeGitHub, InferenceAuth: tc.auth, ForgeConfig: GitHubForgeConfig()}, fc, false)
			require.NoError(t, err)
			assert.Equal(t, tc.want, live, tc.auth)
		}
	})
}

// Shared organization GCP secrets supply no inputs, so nothing but the
// vertex-wif selection establishes FULLSEND_GCP_REGION: the effective
// default is written where the variable is missing, and an existing
// region is kept.
func TestConverge_SharedVertexSecretsEstablishRegion(t *testing.T) {
	ctx := context.Background()
	regionKey := "acme/api/" + forge.VarGCPRegion
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(newConvergeManifest("acme/api")))

	t.Run("fresh install writes the default region", func(t *testing.T) {
		fc := newFakeClientForBatch("acme/api")
		shareGCPSecrets(fc)
		result, err := Converge(ctx, cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
		require.NoError(t, err)
		require.Empty(t, result.Failed(), "%+v", result.Results)
		require.Len(t, result.Installed(), 1)
		assert.Equal(t, config.DefaultPerRepoInferenceRegion, fc.VariableValues[regionKey])
		assert.Empty(t, fc.CreatedSecrets, "shared secrets are not copied")
	})

	t.Run("switch from openai-api-key writes the default region", func(t *testing.T) {
		fc := newFakeClientForBatch("acme/api")
		markFullyInstalled(fc, "acme", "api")
		populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
		// The repository ran openai-api-key: no region, no GCP secrets.
		delete(fc.VariableValues, regionKey)
		fc.Secrets["acme/api/"+forge.SecretOpenAIAPIKey] = true
		shareGCPSecrets(fc)

		result, err := Converge(ctx, cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
		require.NoError(t, err)
		require.Empty(t, result.Failed(), "%+v", result.Results)
		assert.Equal(t, config.DefaultPerRepoInferenceRegion, fc.VariableValues[regionKey])
		assert.Empty(t, fc.CreatedSecrets, "shared secrets are not copied")
	})

	t.Run("existing region is preserved", func(t *testing.T) {
		fc := newFakeClientForBatch("acme/api")
		markFullyInstalled(fc, "acme", "api")
		populateScaffoldContent(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com")
		fc.VariableValues[regionKey] = "europe-west4"
		shareGCPSecrets(fc)

		result, err := Converge(ctx, cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
		require.NoError(t, err)
		require.Empty(t, result.Failed(), "%+v", result.Results)
		assert.Equal(t, "europe-west4", fc.VariableValues[regionKey])
	})
}

// A supplied or declared Vertex project writes the GCP pair as repository
// secrets, so obsolete-credential cleanup (including a dry run) must not
// look up shared organization secrets, which can be forbidden.
func TestRemoveObsoleteInferenceSecrets_SuppliedVertexProjectSkipsSharedLookup(t *testing.T) {
	ctx := context.Background()
	fc := forge.NewFakeClient()
	populateInstalledRepo(t, fc, "acme", "api", "v1.0.0", "https://mint.example.com", "us-central1")
	serveOpenAIWIFWorkflows(fc, "v1.0.0", true)
	for _, path := range openAIWIFReusableWorkflows {
		fc.FileContentsRef["fullsend-ai/fullsend/"+path+"@v1.0.0"] = reusableWorkflowFixture(true, true)
	}
	for _, name := range gcpSecretNames {
		delete(fc.Secrets, "acme/api/"+name)
	}
	setOpenAIWIFVariables(fc, "acme/api", openAIWIFVariables...)
	fc.FileContents["acme/api/"+preset.OverlayPath] = openAIWIFConfigYAML(t, config.OpenAIWIFConfig{Audience: "aud", IdentityProviderID: "idp", ServiceAccountID: "sa"})
	fc.Secrets["acme/api/"+forge.SecretOpenAIAPIKey] = true
	fc.Errors["InheritedRepoSecretExists"] = forge.ErrForbidden
	forgeConfig := GitHubForgeConfig()
	forgeConfig.Client = fc
	resolved := ResolvedConfig{Owner: "acme", Repo: "api", Forge: ForgeGitHub,
		InferenceAuth: InferenceAuthVertexWIF + "," + InferenceAuthOpenAIWIF, ForgeConfig: forgeConfig}

	errorActions := func(vertexSupplied bool) []ComponentAction {
		var failed []ComponentAction
		for _, a := range removeObsoleteInferenceSecrets(ctx, resolved, vertexSupplied, true, false, nil, noopProgress) {
			if a.Action == "error" {
				failed = append(failed, a)
			}
		}
		return failed
	}
	assert.NotEmpty(t, errorActions(false), "an unsupplied project consults shared secrets")
	assert.Empty(t, errorActions(true), "a supplied or declared project never does")

	_, err := selectedCredentialContractLive(ctx, resolved, fc, false)
	require.ErrorIs(t, err, forge.ErrForbidden)
	_, err = selectedCredentialContractLive(ctx, resolved, fc, true)
	require.NoError(t, err)
}
