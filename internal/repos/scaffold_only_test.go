package repos

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/appsetup"
	"github.com/fullsend-ai/fullsend/internal/forge"
)

const (
	legacyShim    = ".github/workflows/fullsend.yml"
	installedShim = "acme/api/" + legacyShim
	oldWorkflow   = "uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@v0.9.0"
)

func scaffoldPlanFixture() (ConvergeConfig, *forge.FakeClient) {
	client := newFakeClientForBatch("acme/api")
	client.FileContents[installedShim] = []byte(oldWorkflow)
	client.VariableValues["acme/api/FULLSEND_MINT_URL"] = "https://mint.example.com"
	return convergeCfgWithDefaults(newConvergeManifest("acme/api")), client
}

func TestPlanScaffoldUpgrades(t *testing.T) {
	cfg, client := scaffoldPlanFixture()
	cfg.RepoFilter = []string{"acme/api"}
	cfg.Manifest.GitHub.FullsendRef = ""
	cfg.UpstreamTag = "v1.0.0"
	client.Errors["RepoSecretExists"] = forge.ErrForbidden
	plan := func() ScaffoldUpgrade {
		plans, err := PlanScaffoldUpgrades(context.Background(), cfg, newTestClientFactory(client))
		require.NoError(t, err)
		require.Len(t, plans, 1)
		return plans[0]
	}
	first := plan()
	assert.True(t, first.Result.Converged)
	assert.False(t, first.Result.AlreadyCurrent)
	require.Len(t, first.Result.Actions, len(first.Files))
	actions := map[string]string{}
	for i, file := range first.Files {
		assert.True(t, strings.HasPrefix(file.Path, ".github/workflows/"), file.Path)
		assert.Equal(t, file.Path, first.Result.Actions[i].Component)
		actions[file.Path] = first.Result.Actions[i].Action
		client.FileContents["acme/api/"+file.Path] = file.Content
	}
	assert.Equal(t, "update", actions[legacyShim])
	assert.NotContains(t, actions, ".github/workflows/fullsend.yaml")
	assert.Contains(t, string(client.FileContents[installedShim]), "v1.0.0")
	delete(actions, legacyShim)
	require.NotEmpty(t, actions)
	for path, action := range actions {
		assert.Equal(t, "add", action, path)
	}
	again := plan()
	assert.True(t, again.Result.AlreadyCurrent)
	assert.False(t, again.Result.Converged)
	assert.Empty(t, again.Files)
	assert.Empty(t, client.CreatedBranches)
	assert.Empty(t, client.CreatedForks)
}

func TestPlanScaffoldUpgradesRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(*ConvergeConfig, *forge.FakeClient)
	}{
		{"unmatched", "matched no manifest entries", func(c *ConvergeConfig, _ *forge.FakeClient) { c.RepoFilter = []string{"acme/missing"} }},
		{"vendored", "non-vendored GitHub", func(c *ConvergeConfig, _ *forge.FakeClient) { vendor := true; c.Manifest.Defaults.Vendor = &vendor }},
		{"no workflow", "existing fullsend workflow", func(_ *ConvergeConfig, f *forge.FakeClient) { delete(f.FileContents, installedShim) }},
		{"read denied", "checking installed workflow", func(_ *ConvergeConfig, f *forge.FakeClient) { f.Errors["GetFileContent"] = forge.ErrForbidden }},
		{"branch", "release tag or commit SHA", func(c *ConvergeConfig, _ *forge.FakeClient) { c.Manifest.GitHub.FullsendRef = "main" }},
		{"downgrade", "downgrade", func(_ *ConvergeConfig, f *forge.FakeClient) {
			f.FileContents[installedShim] = []byte(strings.Replace(oldWorkflow, "v0.9.0", "v1.1.0", 1))
		}},
		{"missing templates", "fetching pinned", func(_ *ConvergeConfig, f *forge.FakeClient) { f.FileContentsRef = nil }},
		{"missing mint URL", "FULLSEND_MINT_URL is missing or inaccessible", func(_ *ConvergeConfig, f *forge.FakeClient) { delete(f.VariableValues, "acme/api/FULLSEND_MINT_URL") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, client := scaffoldPlanFixture()
			tc.setup(&cfg, client)
			plans, err := PlanScaffoldUpgrades(context.Background(), cfg, newTestClientFactory(client))
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, plans)
		})
	}
}

func TestPlanScaffoldUpgradesForceDowngrade(t *testing.T) {
	cfg, client := scaffoldPlanFixture()
	client.FileContents[installedShim] = []byte(strings.Replace(oldWorkflow, "v0.9.0", "v1.1.0", 1))
	cfg.Force = true
	plans, err := PlanScaffoldUpgrades(context.Background(), cfg, newTestClientFactory(client))
	require.NoError(t, err)
	require.Len(t, plans, 1)
	assert.NotEmpty(t, plans[0].Files)
}

func TestCheckUpgradeDirection(t *testing.T) {
	from, to := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct{ name, current, target, relation, want string }{
		{"upgrade", "v1.0.0-rc.1", "v1.0.0", "", ""},
		{"downgrade", "v1.0.0", "v1.0.0-rc.1", "", "downgrade"},
		{"same SHA", from, from, "", ""},
		{"unresolved tag", from, "v1.2.3", "", "cannot resolve"},
		{"comparison error", from, to, "", "ancestor check"},
		{"SHA to tag downgrade", from, "v1.0.0", "ahead", "downgrade"},
		{"tag to SHA upgrade", "v0.9.0", to, "behind", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := forge.NewFakeClient()
			client.Refs = map[string]string{"fullsend-ai/fullsend/tags/v0.9.0": from, "fullsend-ai/fullsend/tags/v1.0.0": to}
			if tc.relation != "" {
				client.CommitAncestry = map[string]string{"fullsend-ai/fullsend/" + to + "/" + from: tc.relation}
			}
			err := checkUpgradeDirection(context.Background(), NewRefResolver(client), tc.current, tc.target)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestCheckScaffoldVariables(t *testing.T) {
	for _, tc := range []struct {
		name, appSet, value, mint, want string
		readErr                         error
	}{
		{name: "default app set with absent variable", appSet: appsetup.DefaultAppSet, mint: "url"},
		{name: "custom app set present", appSet: "team", value: "team", mint: "url"},
		{name: "custom app set absent", appSet: "team", mint: "url", want: "FULLSEND_APP_SET is missing or inaccessible"},
		{name: "empty mint", appSet: appsetup.DefaultAppSet, mint: "  ", want: "FULLSEND_MINT_URL is empty"},
		{name: "permission denied", readErr: forge.ErrForbidden, want: "Variables read permission"},
		{name: "other failure", readErr: errors.New("offline"), want: "checking required variable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := forge.NewFakeClient()
			client.VariableValues["acme/api/FULLSEND_MINT_URL"] = tc.mint
			if tc.value != "" {
				client.VariableValues["acme/api/FULLSEND_APP_SET"] = tc.value
			}
			client.Errors["GetRepoVariable"] = tc.readErr
			rc := ResolvedConfig{Owner: "acme", Repo: "api", Forge: ForgeGitHub, AppSet: tc.appSet, ForgeConfig: ForgeConfig{Client: client}}
			err := checkScaffoldVariables(context.Background(), rc)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
				if tc.readErr != nil {
					assert.ErrorIs(t, err, tc.readErr)
				}
			}
		})
	}
}
