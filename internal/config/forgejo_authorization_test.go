package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePerRepoConfig_ForgejoAuthorization(t *testing.T) {
	cfg, err := ParsePerRepoConfigWriter([]byte(`version: "1"
authorization:
  - provider: forgejo
    triage:
      users: [carol]
    write:
      users: [bob, Bob.Smith]
    admin:
      users: [alice]
`))
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	pr := asPerRepo(cfg)
	require.Len(t, pr.Authorization, 1)
	p := pr.Authorization[0]
	assert.Equal(t, AuthProviderForgejo, p.Provider)
	assert.Equal(t, []string{"carol"}, p.Triage.Users)
	assert.Equal(t, []string{"bob", "Bob.Smith"}, p.Write.Users)
	assert.Equal(t, []string{"alice"}, p.Admin.Users)
	assert.Contains(t, ValidAuthorizationProviders(), AuthProviderForgejo)

	// A present but null role key grants no one.
	null, err := ParsePerRepoConfigWriter([]byte("authorization:\n  - provider: forgejo\n    admin:\n"))
	require.NoError(t, err)
	admin := asPerRepo(null).Authorization[0].Admin
	require.NotNil(t, admin)
	assert.True(t, admin.IsEmpty())
}

func TestParsePerRepoConfig_ForgejoAuthorizationRejectsInvalid(t *testing.T) {
	tests := []struct {
		name, yaml, wantErr string
	}{
		{"unknown provider key", "authorization:\n  - provider: forgejo\n    owners:\n      users: [a]\n", `forgejo provider: unknown field "owners"`},
		{"jira groups", "authorization:\n  - provider: forgejo\n    write:\n      groups: [g]\n", `forgejo provider write: unknown field "groups"`},
		{"labels", "authorization:\n  - provider: forgejo\n    labels: allowlist\n", `unknown field "labels"`},
		{"at prefix", "authorization:\n  - provider: forgejo\n    admin:\n      users: [\"@alice\"]\n", `"@alice" is not a plain Forgejo username`},
		{"email", "authorization:\n  - provider: forgejo\n    admin:\n      users: [a@example.com]\n", "not a plain Forgejo username"},
		{"team path", "authorization:\n  - provider: forgejo\n    write:\n      users: [org/team]\n", "not a plain Forgejo username"},
		{"empty", "authorization:\n  - provider: forgejo\n    triage:\n      users: [\"\"]\n", "not a plain Forgejo username"},
		{"trailing dot", "authorization:\n  - provider: forgejo\n    triage:\n      users: [alice.]\n", "not a plain Forgejo username"},
		{"repeated special", "authorization:\n  - provider: forgejo\n    triage:\n      users: [a--b]\n", "not a plain Forgejo username"},
		{"duplicate user", "authorization:\n  - provider: forgejo\n    admin:\n      users: [alice, ALICE]\n", "listed more than once"},
		{"merge key", "x: &l {users: [a]}\nauthorization:\n  - provider: forgejo\n    admin:\n      <<: *l\n", "merge keys"},
		{"users on jira", "authorization:\n  - provider: jira\n    write:\n      users: [a]\n", `unknown field "users"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParsePerRepoConfig([]byte(tt.yaml))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestPerRepoConfigValidate_ForgejoAuthorization(t *testing.T) {
	tests := []struct {
		name    string
		p       AuthorizationProvider
		wantErr string
	}{
		{"admin on jira", AuthorizationProvider{Provider: AuthProviderJira, Admin: &JiraActorList{}}, "admin is only valid for provider \"forgejo\""},
		{"users on jira", AuthorizationProvider{Provider: AuthProviderJira, Write: &JiraActorList{Users: []string{"a"}}}, "users is only valid for provider \"forgejo\""},
		{"admin on owners_file", AuthorizationProvider{Provider: AuthProviderOwnersFile, Admin: &JiraActorList{}}, "admin only for provider \"forgejo\""},
		{"labels on forgejo", AuthorizationProvider{Provider: AuthProviderForgejo, Labels: JiraLabelsAllowlist}, "labels is only valid for provider \"jira\""},
		{"accounts on forgejo", AuthorizationProvider{Provider: AuthProviderForgejo, Triage: &JiraActorList{Accounts: []string{"x"}}}, "forgejo provider triage: only users is supported"},
		{"bad username", AuthorizationProvider{Provider: AuthProviderForgejo, Admin: &JiraActorList{Users: []string{"-x"}}}, "authorization[0]: forgejo provider admin.users"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &perRepoConfig{Version: "1", Authorization: []AuthorizationProvider{tt.p}}
			assert.ErrorContains(t, c.Validate(), tt.wantErr)
		})
	}
	ok := &perRepoConfig{Version: "1", Authorization: []AuthorizationProvider{{Provider: AuthProviderForgejo, Admin: &JiraActorList{Users: []string{"a_b.c-d"}}}}}
	assert.NoError(t, ok.Validate())
	dup := &perRepoConfig{Version: "1", Authorization: []AuthorizationProvider{{Provider: AuthProviderForgejo}, {Provider: AuthProviderForgejo}}}
	assert.ErrorContains(t, dup.Validate(), `duplicate provider "forgejo"`)
}

func TestValidForgejoUsername(t *testing.T) {
	for _, name := range []string{"a", "alice", "Bob.Smith", "x_1-y", "0day"} {
		assert.True(t, ValidForgejoUsername(name), name)
	}
	for _, name := range []string{"", "@a", "a@b", "a b", "_a", "a.", "a..b", "a/b", "abcdefghijabcdefghijabcdefghijabcdefghijX"} {
		assert.False(t, ValidForgejoUsername(name), name)
	}
}

func TestForgejoAuthorization_BaseConfigRejected(t *testing.T) {
	base := []byte("authorization:\n  - provider: forgejo\n    admin:\n      users: [alice]\n")
	_, err := ParsePerRepoConfigWriterLayered([]byte("version: \"1\"\n"), base)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config.base.yaml")
	assert.Contains(t, err.Error(), "cannot be inherited")

	_, err = LayerOnBase(NewEmptyPerRepoOverlay(), base)
	assert.ErrorContains(t, err, "cannot be inherited")

	// The overlay may declare it, and other providers in the base are kept.
	overlay := []byte("authorization:\n  - provider: forgejo\n    admin:\n      users: [alice]\n")
	_, err = ParsePerRepoConfigWriterLayered(overlay, []byte("authorization:\n  - provider: owners_file\n"))
	assert.NoError(t, err)
}

func TestManagedConfig_WithAuthorization(t *testing.T) {
	var unset ManagedConfig
	assert.False(t, unset.DeclaresAuthorizationProvider(AuthProviderForgejo))

	providers := []AuthorizationProvider{{Provider: AuthProviderForgejo, Admin: &JiraActorList{Users: []string{"alice"}}}}
	m := unset.WithAuthorization(providers)
	assert.False(t, unset.IsSet(), "the receiver is not modified")
	assert.True(t, m.DeclaresAuthorizationProvider(AuthProviderForgejo))
	assert.False(t, m.DeclaresAuthorizationProvider(AuthProviderJira))

	providers[0].Admin.Users[0] = "mallory"
	assert.Equal(t, []string{"alice"}, asPerRepo(m.Writer()).Authorization[0].Admin.Users, "the providers are deep-copied")

	empty := unset.WithAuthorization([]AuthorizationProvider{})
	assert.NotNil(t, asPerRepo(empty.Writer()).Authorization, "an explicit empty list is kept")
}
