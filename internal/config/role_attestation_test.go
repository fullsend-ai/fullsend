package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const testCTCURL = "https://config.example.com/client_trust_config.json#sha256=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func parseRA(t *testing.T, y string) *perRepoConfig {
	t.Helper()
	r, err := ParsePerRepoConfig([]byte(y))
	require.NoError(t, err)
	return r.(*perRepoConfig)
}

func TestResolveRoleAttestation_Defaults(t *testing.T) {
	for name, r := range map[string]PerRepoConfigReader{
		"nil reader": nil,
		"no block":   parseRA(t, "version: \"1\"\n"),
	} {
		t.Run(name, func(t *testing.T) {
			p, err := ResolveRoleAttestation(r)
			require.NoError(t, err)
			assert.True(t, p.Signing)
			assert.False(t, p.SigningSet)
			assert.Equal(t, []string{}, p.TrustedWorkflowRepositories)
			assert.Equal(t, DefaultAllowedWorkflowFiles(), p.AllowedWorkflowFiles)
			assert.Nil(t, p.Sigstore)
		})
	}
}

func TestResolveRoleAttestation_Block(t *testing.T) {
	c := parseRA(t, `version: "1"
role_attestation:
  signing: false
  trusted_workflow_repositories:
    - acme/fullsend-workflows
  allowed_workflow_files: "*"
  sigstore:
    oidc_issuer: https://ghes.example.com/_services/token
    server_url: https://ghes.example.com
    client_trust_config: `+testCTCURL+`
`)
	require.NoError(t, c.Validate())
	p, err := ResolveRoleAttestation(c)
	require.NoError(t, err)
	assert.False(t, p.Signing)
	assert.True(t, p.SigningSet)
	assert.Equal(t, []string{"acme/fullsend-workflows"}, p.TrustedWorkflowRepositories)
	assert.Equal(t, []string{"*"}, p.AllowedWorkflowFiles)
	require.NotNil(t, p.Sigstore)
	assert.Equal(t, DefaultSigstoreAudience, p.Sigstore.OIDCAudience)
	assert.Equal(t, "https://ghes.example.com", p.Sigstore.ServerURL)

	// The public GitHub issuer may omit server_url.
	c = parseRA(t, `role_attestation:
  sigstore:
    oidc_issuer: `+GitHubActionsOIDCIssuer+`
    oidc_audience: private-sigstore
    client_trust_config: `+testCTCURL+`
`)
	p, err = ResolveRoleAttestation(c)
	require.NoError(t, err)
	assert.Equal(t, GitHubServerURL, p.Sigstore.ServerURL)
	assert.Equal(t, "private-sigstore", p.Sigstore.OIDCAudience)
}

func TestValidateRoleAttestation_Rejects(t *testing.T) {
	tests := map[string]struct {
		yaml string
		want string
	}{
		"unknown block member":    {"role_attestation:\n  signin: true\n", "role_attestation.signin: unknown field"},
		"unknown sigstore member": {"role_attestation:\n  sigstore:\n    fulcio_url: https://x\n", "role_attestation.sigstore.fulcio_url"},
		"bad repository":          {"role_attestation:\n  trusted_workflow_repositories: [acme]\n", "must be owner/repo"},
		"dot repository":          {"role_attestation:\n  trusted_workflow_repositories: [acme/..]\n", "must be owner/repo"},
		"duplicate repository":    {"role_attestation:\n  trusted_workflow_repositories: [acme/wf, ACME/wf]\n", "duplicate"},
		"star in list":            {"role_attestation:\n  allowed_workflow_files: [\"*\"]\n", "not valid inside a list"},
		"other scalar":            {"role_attestation:\n  allowed_workflow_files: dispatch.yml\n", "scalar"},
		"mapping files":           {"role_attestation:\n  allowed_workflow_files: {a: b}\n", "mapping"},
		"path in file":            {"role_attestation:\n  allowed_workflow_files: [.github/workflows/x.yml]\n", "basename"},
		"empty file":              {"role_attestation:\n  allowed_workflow_files: [\"\"]\n", "basename"},
		"missing trust config":    {"role_attestation:\n  sigstore:\n    oidc_issuer: https://i.example.com\n    server_url: https://s.example.com\n", "client_trust_config is required"},
		"unpinned trust config":   {"role_attestation:\n  sigstore:\n    client_trust_config: https://c.example.com/x.json\n", "#sha256="},
		"uppercase pin":           {"role_attestation:\n  sigstore:\n    client_trust_config: " + strings.ToUpper(testCTCURL[:8]) + testCTCURL[8:len(testCTCURL)-64] + strings.Repeat("A", 64) + "\n", "client_trust_config"},
		"http trust config":       {"role_attestation:\n  sigstore:\n    client_trust_config: http" + testCTCURL[5:] + "\n", "https URL"},
		"missing issuer":          {"role_attestation:\n  sigstore:\n    client_trust_config: " + testCTCURL + "\n", "oidc_issuer is required"},
		"http issuer":             {"role_attestation:\n  sigstore:\n    client_trust_config: " + testCTCURL + "\n    oidc_issuer: http://i.example.com\n", "oidc_issuer must be an https URL"},
		"mint audience":           {"role_attestation:\n  sigstore:\n    client_trust_config: " + testCTCURL + "\n    oidc_issuer: " + GitHubActionsOIDCIssuer + "\n    oidc_audience: fullsend-mint\n", "token mint"},
		"spaced audience":         {"role_attestation:\n  sigstore:\n    client_trust_config: " + testCTCURL + "\n    oidc_issuer: " + GitHubActionsOIDCIssuer + "\n    oidc_audience: \" sigstore\"\n", "surrounding spaces"},
		"missing server url":      {"role_attestation:\n  sigstore:\n    client_trust_config: " + testCTCURL + "\n    oidc_issuer: https://i.example.com\n", "server_url is required"},
		"http server url":         {"role_attestation:\n  sigstore:\n    client_trust_config: " + testCTCURL + "\n    oidc_issuer: https://i.example.com\n    server_url: http://s.example.com\n", "server_url must be an https URL"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := parseRA(t, tt.yaml)
			err := c.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			_, err = ResolveRoleAttestation(c)
			require.Error(t, err, "the run path fails closed too")
		})
	}
}

func TestConfigRoleAttestation_LayersFieldByField(t *testing.T) {
	base := parseRA(t, `role_attestation:
  signing: false
  trusted_workflow_repositories: [acme/base-wf]
  allowed_workflow_files: [base.yml]
  sigstore:
    oidc_issuer: https://base.example.com
    server_url: https://base.example.com
    client_trust_config: `+testCTCURL+`
`)
	overlay := parseRA(t, `role_attestation:
  allowed_workflow_files: "*"
`)
	overlay.parent = base

	p, err := ResolveRoleAttestation(overlay)
	require.NoError(t, err)
	assert.False(t, p.Signing, "signing inherited from the base layer")
	assert.Equal(t, []string{"acme/base-wf"}, p.TrustedWorkflowRepositories)
	assert.Equal(t, []string{"*"}, p.AllowedWorkflowFiles)
	assert.Equal(t, "https://base.example.com", p.Sigstore.OIDCIssuer)

	// An explicit empty list replaces the parent's list.
	empty := parseRA(t, "role_attestation:\n  trusted_workflow_repositories: []\n")
	empty.parent = base
	p, err = ResolveRoleAttestation(empty)
	require.NoError(t, err)
	assert.Equal(t, []string{}, p.TrustedWorkflowRepositories)

	// An invalid member in any layer keeps the effective block invalid.
	bad := parseRA(t, "role_attestation:\n  bogus: 1\n")
	bad.parent = base
	_, err = ResolveRoleAttestation(bad)
	require.Error(t, err)

	// Layering returns copies.
	got := overlay.ConfigRoleAttestation()
	got.TrustedWorkflowRepositories[0] = "mutated/repo"
	assert.Equal(t, "acme/base-wf", base.RoleAttestationBlock.TrustedWorkflowRepositories[0])
}

func TestRoleAttestation_MarshalRoundTrip(t *testing.T) {
	c := parseRA(t, `version: "1"
role_attestation:
  signing: true
  trusted_workflow_repositories: []
  allowed_workflow_files: "*"
`)
	out, err := c.Marshal()
	require.NoError(t, err)
	assert.Contains(t, string(out), "trusted_workflow_repositories: []")
	assert.Contains(t, string(out), `allowed_workflow_files: '*'`)

	back := parseRA(t, string(out))
	p, err := ResolveRoleAttestation(back)
	require.NoError(t, err)
	assert.Equal(t, []string{}, p.TrustedWorkflowRepositories)
	assert.Equal(t, []string{"*"}, p.AllowedWorkflowFiles)
	assert.True(t, p.SigningSet)

	list := parseRA(t, "role_attestation:\n  allowed_workflow_files: [a.yml]\n")
	out, err = list.Marshal()
	require.NoError(t, err)
	assert.Contains(t, string(out), "- a.yml")

	none, err := yaml.Marshal(WorkflowFiles{})
	require.NoError(t, err)
	assert.Equal(t, "[]\n", string(none))

	assert.NotContains(t, mustMarshal(t, parseRA(t, "version: \"1\"\n")), "role_attestation")
}

func mustMarshal(t *testing.T, c *perRepoConfig) string {
	t.Helper()
	out, err := c.Marshal()
	require.NoError(t, err)
	return string(out)
}

func TestRoleAttestation_ExplicitPublicSigstoreResetsInherited(t *testing.T) {
	base := parseRA(t, "role_attestation:\n  sigstore:\n    oidc_issuer: https://base.example.com\n    server_url: https://base.example.com\n    client_trust_config: "+testCTCURL+"\n")

	// An empty mapping is valid and selects the public instance.
	reset := parseRA(t, "role_attestation:\n  sigstore: {}\n")
	require.NoError(t, reset.Validate())
	reset.parent = base
	p, err := ResolveRoleAttestation(reset)
	require.NoError(t, err)
	assert.Nil(t, p.Sigstore)

	// An explicit null still inherits the alternate instance.
	null := parseRA(t, "role_attestation:\n  sigstore: null\n")
	null.parent = base
	p, err = ResolveRoleAttestation(null)
	require.NoError(t, err)
	require.NotNil(t, p.Sigstore)

	// The reset survives marshaling.
	out := mustMarshal(t, parseRA(t, "role_attestation:\n  sigstore: {}\n"))
	assert.Contains(t, out, "sigstore: {}")
	back := parseRA(t, out)
	require.NotNil(t, back.RoleAttestationBlock.Sigstore)
	assert.True(t, back.RoleAttestationBlock.Sigstore.isPublicInstance())

	// A mapping with unknown members is not the reset.
	assert.Error(t, parseRA(t, "role_attestation:\n  sigstore:\n    bogus: 1\n").Validate())
}

func TestRoleAttestation_ManagedMergeAndEffective(t *testing.T) {
	parent := parseRA(t, "role_attestation:\n  trusted_workflow_repositories: [acme/wf]\n  signing: false\n")
	child := parseRA(t, "role_attestation:\n  allowed_workflow_files: [x.yml]\n")
	merged := mergeRoleAttestation(parent.RoleAttestationBlock, child.RoleAttestationBlock)
	require.NotNil(t, merged)
	assert.Equal(t, []string{"acme/wf"}, merged.TrustedWorkflowRepositories)
	assert.Equal(t, []string{"x.yml"}, merged.AllowedWorkflowFiles.Files)
	assert.False(t, *merged.Signing)
	assert.Nil(t, mergeRoleAttestation(nil, nil))
	assert.Equal(t, parent.RoleAttestationBlock.TrustedWorkflowRepositories, mergeRoleAttestation(parent.RoleAttestationBlock, nil).TrustedWorkflowRepositories)

	clone := clonePerRepo(child)
	require.NotNil(t, clone.RoleAttestationBlock)
	clone.RoleAttestationBlock.AllowedWorkflowFiles.Files[0] = "changed.yml"
	assert.Equal(t, "x.yml", child.RoleAttestationBlock.AllowedWorkflowFiles.Files[0])

	view, err := EffectiveYAML(child)
	require.NoError(t, err)
	assert.Contains(t, string(view), "role_attestation:")
	assert.Contains(t, string(view), "- x.yml")
	view, err = EffectiveYAML(parseRA(t, "version: \"1\"\n"))
	require.NoError(t, err)
	assert.NotContains(t, string(view), "role_attestation")
}

func TestParseClientTrustConfigURL(t *testing.T) {
	u, h, err := ParseClientTrustConfigURL(testCTCURL)
	require.NoError(t, err)
	assert.Equal(t, "https://config.example.com/client_trust_config.json", u)
	assert.Equal(t, testCTCURL[len(testCTCURL)-64:], h)

	for _, bad := range []string{
		"https://user@config.example.com/x.json#sha256=" + strings.Repeat("a", 64),
		"https://config.example.com/x.json#sha256=" + strings.Repeat("a", 63),
		"https://config.example.com/x.json#sha512=" + strings.Repeat("a", 64),
		"ftp://config.example.com/x.json#sha256=" + strings.Repeat("a", 64),
		"://bad",
	} {
		_, _, err := ParseClientTrustConfigURL(bad)
		assert.Error(t, err, bad)
	}
}

func TestCheckManagedSafetyGate_RoleAttestation(t *testing.T) {
	altSigstore := "role_attestation:\n  sigstore:\n    client_trust_config: " + testCTCURL + "\n    oidc_issuer: https://token.actions.githubusercontent.com\n"
	tests := []struct {
		name      string
		current   string
		candidate string
		base      string // under the candidate only
		wantKeys  []string
	}{
		{name: "unchanged defaults"},
		{
			name:      "signing off declared locally is allowed",
			candidate: "role_attestation:\n  signing: false\n",
		},
		{
			name:     "signing off through the base",
			base:     "role_attestation:\n  signing: false\n",
			wantKeys: []string{"role_attestation.signing"},
		},
		{
			name:      "signing on is not a relaxation",
			current:   "role_attestation:\n  signing: false\n",
			candidate: "role_attestation:\n  signing: true\n",
		},
		{
			name:      "workflow files widened to any declared locally is allowed",
			candidate: "role_attestation:\n  allowed_workflow_files: \"*\"\n",
		},
		{
			name:     "workflow files widened to any through the base",
			base:     "role_attestation:\n  allowed_workflow_files: \"*\"\n",
			wantKeys: []string{"role_attestation.allowed_workflow_files"},
		},
		{
			name:     "workflow files list gains a name through the base",
			base:     "role_attestation:\n  allowed_workflow_files: [reusable-dispatch.yml, extra.yml]\n",
			wantKeys: []string{"role_attestation.allowed_workflow_files"},
		},
		{
			name:      "workflow files narrowed is not a relaxation",
			current:   "role_attestation:\n  allowed_workflow_files: \"*\"\n",
			candidate: "role_attestation:\n  allowed_workflow_files: [reusable-dispatch.yml]\n",
		},
		{
			name:      "trusted repositories widened declared locally is allowed",
			candidate: "role_attestation:\n  trusted_workflow_repositories: [acme/flows]\n",
		},
		{
			name:     "trusted repositories widened through the base",
			base:     "role_attestation:\n  trusted_workflow_repositories: [Acme/Flows]\n",
			wantKeys: []string{"role_attestation.trusted_workflow_repositories"},
		},
		{
			name:      "trusted repositories differing only in case are not widened",
			current:   "role_attestation:\n  trusted_workflow_repositories: [acme/flows]\n",
			candidate: "role_attestation:\n  trusted_workflow_repositories: [Acme/Flows]\n",
		},
		{
			name:      "trusted repositories narrowed is not a relaxation",
			current:   "role_attestation:\n  trusted_workflow_repositories: [acme/flows]\n",
			candidate: "role_attestation:\n  trusted_workflow_repositories: []\n",
		},
		{
			name:      "sigstore replaced declared locally is allowed",
			candidate: altSigstore,
		},
		{
			name:     "sigstore replaced through the base",
			base:     altSigstore,
			wantKeys: []string{"role_attestation.sigstore"},
		},
		{
			name:      "sigstore reset to the public instance declared locally is allowed",
			current:   altSigstore,
			candidate: "role_attestation:\n  sigstore: {}\n",
		},
		{
			name:     "sigstore reset to the public instance through the base",
			current:  altSigstore,
			base:     "role_attestation:\n  sigstore: {}\n",
			wantKeys: []string{"role_attestation.sigstore"},
		},
		{
			name:      "explicit public instance over the public default is not a relaxation",
			candidate: "role_attestation:\n  sigstore: {}\n",
		},
		{
			name:      "sigstore null does not declare a reset",
			current:   altSigstore,
			candidate: "role_attestation:\n  sigstore: null\n",
			wantKeys:  []string{"role_attestation.sigstore"},
		},
		{
			name:      "sigstore removed through the parent chain",
			current:   altSigstore,
			candidate: "kill_switch: false\n",
			wantKeys:  []string{"role_attestation.sigstore"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			current := mustLayer(t, tc.current, "")
			candidate := mustLayer(t, tc.candidate, tc.base)
			got := SafetyRelaxationKeys(CheckManagedSafetyGate(current, candidate))
			if len(tc.wantKeys) == 0 {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, tc.wantKeys, got)
		})
	}
}
