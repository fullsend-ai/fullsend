package repos

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
