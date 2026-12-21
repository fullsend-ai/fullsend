package repos

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
)

// TestConvergeVariables_CurrentAndNewValues verifies that variable actions
// carry the value before and after the change, which repos install --json
// reports as current and new (#10529). Current is nil for a variable that
// did not exist; a matching variable carries neither.
func TestConvergeVariables_CurrentAndNewValues(t *testing.T) {
	components := []ComponentStatus{
		{Name: "var:FULLSEND_APP_SET", Present: true, Actual: "fullsend", Expected: "custom-set"},
		{Name: "var:FULLSEND_MINT_URL", Present: false, Expected: "https://mint.example.com"},
		{Name: "var:FULLSEND_GCP_REGION", Present: true, Match: true, Actual: "global", Expected: "global"},
	}
	for _, dryRun := range []bool{true, false} {
		fc := newFakeClientForBatch("acme/api")
		resolved := ResolvedConfig{Owner: "acme", Repo: "api", ForgeConfig: ForgeConfig{Client: fc}}
		actions := convergeVariables(context.Background(), resolved, components, dryRun, noopProgress)
		require.Len(t, actions, 3, "dryRun=%v", dryRun)

		byComponent := make(map[string]ComponentAction)
		for _, a := range actions {
			byComponent[a.Component] = a
		}

		upd := byComponent["var:FULLSEND_APP_SET"]
		assert.Equal(t, "update", upd.Action)
		require.NotNil(t, upd.Current)
		require.NotNil(t, upd.New)
		assert.Equal(t, "fullsend", *upd.Current)
		assert.Equal(t, "custom-set", *upd.New)

		add := byComponent["var:FULLSEND_MINT_URL"]
		assert.Equal(t, "add", add.Action)
		assert.Nil(t, add.Current)
		require.NotNil(t, add.New)
		assert.Equal(t, "https://mint.example.com", *add.New)

		none := byComponent["var:FULLSEND_GCP_REGION"]
		assert.Equal(t, "none", none.Action)
		assert.Nil(t, none.Current)
		assert.Nil(t, none.New)
	}
}

func TestConvergeVariables_OmitsSensitiveValuesFromReport(t *testing.T) {
	components := []ComponentStatus{
		{Name: "var:" + forge.VarReviewClientID, Present: true, ActualSensitive: true, Actual: "old-masked", Expected: "new-masked"},
		{Name: "var:" + forge.VarGCPServiceAccount, Present: true, Actual: "old-identity", Expected: "new-identity"},
	}
	for _, dryRun := range []bool{true, false} {
		fc := newFakeClientForBatch("acme/api")
		resolved := ResolvedConfig{Owner: "acme", Repo: "api", ForgeConfig: ForgeConfig{Client: fc}}
		actions := convergeVariables(context.Background(), resolved, components, dryRun, noopProgress)
		require.Len(t, actions, len(components))
		for i, a := range actions {
			assert.Equal(t, "update", a.Action)
			assert.Nil(t, a.Current, "dryRun=%v component=%s", dryRun, a.Component)
			assert.Nil(t, a.New, "dryRun=%v component=%s", dryRun, a.Component)
			assert.NotContains(t, a.Detail, components[i].Actual)
			assert.NotContains(t, a.Detail, components[i].Expected)
		}
	}
}

// TestConvergeSecrets_RegionActionCarriesNewWithoutCurrent verifies that the
// FULLSEND_GCP_REGION action planned or written next to the Vertex
// credentials carries the region as New and no Current, in dry-run and in
// live mode (#10529).
func TestConvergeSecrets_RegionActionCarriesNewWithoutCurrent(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		fc := newFakeClientForBatch("acme/api")
		markFullyInstalled(fc, "acme", "api")
		// The region variable is missing, and the run supplies Vertex
		// credentials, so convergeSecrets establishes it.
		delete(fc.VariableValues, "acme/api/"+forge.VarGCPRegion)
		m := newConvergeManifest("acme/api")
		cfg := convergeCfgWithDefaults(m)
		cfg.DryRun = dryRun

		result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
		require.NoError(t, err, "dryRun=%v", dryRun)
		require.Len(t, result.Results, 1)

		var region []ComponentAction
		for _, a := range result.Results[0].Actions {
			if a.Component == "var:"+forge.VarGCPRegion {
				region = append(region, a)
			}
		}
		require.Len(t, region, 1, "dryRun=%v actions: %+v", dryRun, result.Results[0].Actions)
		assert.Equal(t, "add", region[0].Action, "dryRun=%v", dryRun)
		assert.Nil(t, region[0].Current, "dryRun=%v", dryRun)
		require.NotNil(t, region[0].New, "dryRun=%v", dryRun)
		assert.Equal(t, config.DefaultPerRepoInferenceRegion, *region[0].New, "dryRun=%v", dryRun)
	}
}
