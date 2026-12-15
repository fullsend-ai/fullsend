package repos

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// recordProgress returns a ProgressFunc that records dry-run messages.
func recordProgress(msgs *[]string) ProgressFunc {
	return func(_, phase, message string) {
		if phase == "dry-run" {
			*msgs = append(*msgs, message)
		}
	}
}

func TestDryRunVariableMessage(t *testing.T) {
	tests := []struct {
		name          string
		present       bool
		current, next string
		want          string
	}{
		{"update", true, "a", "b", "Would update variable FULLSEND_APP_SET: a → b"},
		{"add", false, "", "b", "Would add variable FULLSEND_APP_SET: b"},
		{"update from empty", true, "", "b", "Would update variable FULLSEND_APP_SET:  → b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := dryRunVariableMessage(forge.VarAppSet, tt.present, tt.current, tt.next)
			if got != tt.want {
				t.Errorf("dryRunVariableMessage() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDryRunVariableMessageServiceAccountNameOnly(t *testing.T) {
	tests := []struct {
		name    string
		present bool
		want    string
	}{
		{"update", true, "Would update variable FULLSEND_GCP_SERVICE_ACCOUNT"},
		{"add", false, "Would add variable FULLSEND_GCP_SERVICE_ACCOUNT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := dryRunVariableMessage(forge.VarGCPServiceAccount, tt.present, "old-sa@example.iam", "new-sa@example.iam")
			if got != tt.want {
				t.Errorf("dryRunVariableMessage() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestConvergeVariablesDryRunShowsValues(t *testing.T) {
	for _, forgeName := range []string{ForgeGitHub, ForgeGitLab} {
		t.Run(forgeName, func(t *testing.T) {
			fc := forge.NewFakeClient()
			resolved := ResolvedConfig{Owner: "acme", Repo: "api", Forge: forgeName, ForgeConfig: ForgeConfig{Client: fc}}
			components := []ComponentStatus{
				{Name: "var:" + forge.VarAppSet, Present: true, Actual: "a", Expected: "b"},
				{Name: "var:" + forge.VarGCPRegion, Present: false, Expected: "us-east5"},
				{Name: "var:" + forge.VarGCPServiceAccount, Present: true, Actual: "old-sa@example.iam", Expected: "new-sa@example.iam"},
				{Name: "var:" + forge.VarMintURL, Present: true, Actual: "https://mint", Expected: "https://mint", Match: true},
				{Name: "secret:" + forge.SecretGCPProjectID, Present: true},
			}
			var msgs []string
			actions := convergeVariables(context.Background(), resolved, components, true, recordProgress(&msgs))

			want := []string{
				"Would update variable FULLSEND_APP_SET: a → b",
				"Would add variable FULLSEND_GCP_REGION: us-east5",
				"Would update variable FULLSEND_GCP_SERVICE_ACCOUNT",
			}
			if !slices.Equal(msgs, want) {
				t.Errorf("dry-run messages = %q, want %q", msgs, want)
			}
			if len(actions) != 4 {
				t.Errorf("got %d actions, want 4 (update, add, update, none): %+v", len(actions), actions)
			}
			for _, a := range actions {
				if strings.Contains(a.Detail, "sa@example.iam") {
					t.Errorf("action detail leaks the service account: %q", a.Detail)
				}
			}
			if len(fc.VariableValues) != 0 {
				t.Errorf("dry run wrote variables: %v", fc.VariableValues)
			}
		})
	}
}

func TestConvergeSecretsDryRunRegionValueAndSecretNamesOnly(t *testing.T) {
	fc := forge.NewFakeClient()
	d := convergeDiscovery{
		repo: ResolvedRepo{Owner: "acme", Repo: "api"},
		resolved: ResolvedConfig{
			Owner: "acme", Repo: "api", Forge: ForgeGitHub,
			InferenceAuth: InferenceAuthVertexWIF, InferenceRegion: "us-east5",
			ForgeConfig: ForgeConfig{Client: fc},
		},
		credsSupplied:  true,
		vertexSupplied: true,
	}
	cfg := ConvergeConfig{DryRun: true, InferenceProject: "proj-secret-value"}
	var msgs []string
	convergeSecrets(context.Background(), d, "wif-provider-secret-value", cfg, recordProgress(&msgs))

	if !slices.Contains(msgs, "Would add variable FULLSEND_GCP_REGION: us-east5") {
		t.Errorf("missing region dry-run line with value; got %q", msgs)
	}
	var secretLines int
	for _, m := range msgs {
		if strings.Contains(m, "secret-value") {
			t.Errorf("dry-run line leaks a secret value: %q", m)
		}
		if strings.HasPrefix(m, "Would add secret ") {
			secretLines++
			if strings.Contains(m, ":") {
				t.Errorf("secret dry-run line must name the secret only: %q", m)
			}
		}
	}
	if secretLines != 2 {
		t.Errorf("got %d secret dry-run lines, want 2; messages: %q", secretLines, msgs)
	}
}
