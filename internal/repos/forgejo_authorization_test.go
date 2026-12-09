package repos

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/config"
)

// grantsManifest declares org/app on two instances with different grants,
// org/lib with no grant, and a workflow host on the home instance.
const grantsManifest = `version: 1
defaults:
  config:
    kill_switch: false
forgejo:
  instances:
    - alias: home
      url: https://git.example.com/forgejo
      repos:
        - name: fullsend/workflows
          workflow_host: true
        - name: org/app
          config:
            authorization:
              - provider: forgejo
                triage:
                  users: [carol]
                write:
                  users: [bob]
                admin:
                  users: [alice]
        - name: org/lib
          vendor: true
    - alias: code-berg
      url: https://codeberg.org
      repos:
        - name: org/app
          vendor: true
          config:
            authorization:
              - provider: forgejo
                admin:
                  users: [dave]
`

func forgejoAuthProviders(t *testing.T, data string) []config.AuthorizationProvider {
	t.Helper()
	var doc struct {
		Authorization []config.AuthorizationProvider `yaml:"authorization"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(data), &doc))
	return doc.Authorization
}

func TestForgejoManifest_RepoConfigAuthorization(t *testing.T) {
	m := parseTestManifest(t, grantsManifest)
	app := m.Forgejo.Instances[0].Repos[1]
	require.NotNil(t, app.Config)
	assert.Equal(t, []string{"alice"}, app.Config.adminUsers())
	assert.Nil(t, m.Forgejo.Instances[0].Repos[2].Config.adminUsers())

	out, err := m.Marshal()
	require.NoError(t, err)
	assert.Contains(t, string(out), "provider: forgejo")
	var round Manifest
	require.NoError(t, parseManifestBytes(out, &round))
	require.NoError(t, round.Validate())
	assert.Equal(t, []string{"dave"}, round.Forgejo.Instances[1].Repos[0].Config.adminUsers())

	// An explicit empty list survives a manifest rewrite: it renders no
	// provider instead of inheriting defaults.config.
	empty := parseTestManifest(t, "version: 1\nforgejo:\n  instances:\n    - alias: a\n      url: https://a.example\n      repos:\n        - name: o/r\n          config:\n            authorization: []\n")
	out, err = empty.Marshal()
	require.NoError(t, err)
	assert.Contains(t, string(out), "authorization: []")
}

func TestForgejoManifest_RepoConfigValidation(t *testing.T) {
	const head = "version: 1\nforgejo:\n  instances:\n    - alias: a\n      url: https://a.example\n      repos:\n"
	tests := []struct {
		name, manifest, want string
	}{
		{"other provider", head + "        - name: o/r\n          config:\n            authorization:\n              - provider: owners_file\n",
			`forgejo.instances[0].repos[0].config.authorization[0]: provider "owners_file" is not supported on a Forgejo repository`},
		{"workflow host", head + "        - name: o/h\n          workflow_host: true\n          config:\n            authorization:\n              - provider: forgejo\n",
			"workflow host only publishes the workflow bundle"},
		{"duplicate provider", head + "        - name: o/r\n          config:\n            authorization:\n              - provider: forgejo\n              - provider: forgejo\n",
			`duplicate provider "forgejo"`},
		{"defaults", "version: 1\ndefaults:\n  config:\n    authorization:\n      - provider: forgejo\n        admin:\n          users: [alice]\n",
			"defaults.config: authorization provider \"forgejo\" grants Fullsend roles for one Forgejo repository and cannot be shared or inherited"},
		{"github section", "version: 1\ngithub:\n  config:\n    authorization:\n      - provider: forgejo\n  repos:\n    - name: o/r\n",
			"github.config: authorization provider \"forgejo\""},
		{"gitlab entry", "version: 1\ngitlab:\n  url: https://gitlab.example\n  repos:\n    - name: g/r\n      config:\n        authorization:\n          - provider: forgejo\n",
			"gitlab.repos[g/r].config: authorization provider \"forgejo\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m Manifest
			require.NoError(t, parseManifestBytes([]byte(tt.manifest), &m))
			assert.ErrorContains(t, m.Validate(), tt.want)
		})
	}

	var m Manifest
	err := parseManifestBytes([]byte(head+"        - name: o/r\n          config:\n            runtime: pi\n"), &m)
	assert.ErrorContains(t, err, "runtime", "only authorization is accepted in a Forgejo repository's config")
	err = parseManifestBytes([]byte(head+"        - name: o/r\n          config:\n            authorization:\n              - provider: forgejo\n                admin:\n                  users: [\"@alice\"]\n"), &m)
	assert.ErrorContains(t, err, "not a plain Forgejo username", "usernames are checked when repos.yaml is read")
}

func TestForgejoLifecycle_RendersGrantsPerInstanceAndRepo(t *testing.T) {
	ctx := context.Background()
	home := &memForgejo{files: map[string]string{}}
	cb := &memForgejo{files: map[string]string{}}
	clients := map[string]*memForgejo{"https://git.example.com/forgejo": home, "https://codeberg.org": cb}
	env := map[string]string{"FULLSEND_FORGEJO_HOME_TOKEN": "t1", "FULLSEND_FORGEJO_CODE_BERG_TOKEN": "t2"}
	lc, _ := newTestLifecycle(t, grantsManifest, clients, env)
	var warnings []string
	lc.Warn = func(s string) { warnings = append(warnings, s) }

	sel, err := lc.Manifest.SplitForgejoSelectors(nil)
	require.NoError(t, err)
	_, err = lc.Install(ctx, sel.Targets)
	require.NoError(t, err)

	homeApp := home.files["org/app/"+forgejoManagedConfigPath]
	require.True(t, hasManagedConfigMarker([]byte(homeApp)))
	p := forgejoAuthProviders(t, homeApp)
	require.Len(t, p, 1)
	assert.Equal(t, []string{"alice"}, p[0].Admin.Users)
	assert.Equal(t, []string{"bob"}, p[0].Write.Users)
	assert.Equal(t, []string{"carol"}, p[0].Triage.Users)
	assert.Contains(t, homeApp, "kill_switch: false", "defaults.config still renders under the grants")

	cbApp := cb.files["org/app/"+forgejoManagedConfigPath]
	p = forgejoAuthProviders(t, cbApp)
	require.Len(t, p, 1)
	assert.Equal(t, []string{"dave"}, p[0].Admin.Users, "the same path on another instance keeps its own policy")
	assert.Nil(t, p[0].Write)

	assert.Empty(t, forgejoAuthProviders(t, home.files["org/lib/"+forgejoManagedConfigPath]), "a repository without grants renders none")
	assert.NotContains(t, home.files, "fullsend/workflows/"+forgejoManagedConfigPath, "a workflow host receives no config")

	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "forgejo:home/org/lib")
	assert.NotContains(t, warnings[0], "forgejo:home/org/app")
	assert.NotContains(t, warnings[0], "fullsend/workflows", "a workflow host needs no grant")

	// Repeat install is idempotent.
	writes := home.writes + cb.writes
	res, err := lc.Install(ctx, sel.Targets)
	require.NoError(t, err)
	for _, r := range res {
		assert.Equal(t, ForgejoStateUpToDate, r.State, r.Selector)
	}
	assert.Equal(t, writes, home.writes+cb.writes)

	// A hand edit of the rendered grants is drift, and install restores them.
	home.files["org/app/"+forgejoManagedConfigPath] = strings.Replace(homeApp, "alice", "mallory", 1)
	st, err := lc.Status(ctx, sel.Targets)
	require.NoError(t, err)
	states := map[string]ForgejoState{}
	for _, r := range st {
		states[r.Selector] = r.State
	}
	assert.Equal(t, ForgejoStateDrift, states["forgejo:home/org/app"])
	assert.Equal(t, ForgejoStateUpToDate, states["forgejo:code-berg/org/app"])
	_, err = lc.Install(ctx, sel.Targets)
	require.NoError(t, err)
	assert.Equal(t, homeApp, home.files["org/app/"+forgejoManagedConfigPath])
}

func TestForgejoLifecycle_MissingAdminAdvisory(t *testing.T) {
	ctx := context.Background()
	home := &memForgejo{files: map[string]string{}}
	clients := map[string]*memForgejo{"https://git.example.com/forgejo": home}
	env := map[string]string{"FULLSEND_FORGEJO_HOME_TOKEN": "secret-token"}
	targets := []ForgejoTarget{{Alias: "home", BaseURL: "https://git.example.com/forgejo", Owner: "org", Repo: "lib"}}

	newLC := func(interactive, dryRun bool, answer bool, answerErr error) (*ForgejoLifecycle, *[]string, *int) {
		lc, _ := newTestLifecycle(t, grantsManifest, clients, env)
		var warnings []string
		asked := 0
		lc.ManifestPath = "config/repos.yaml"
		lc.Interactive, lc.DryRun = interactive, dryRun
		lc.Warn = func(s string) { warnings = append(warnings, s) }
		lc.Confirm = func(q string) (bool, error) {
			asked++
			assert.Contains(t, q, "[Y/n]")
			return answer, answerErr
		}
		return lc, &warnings, &asked
	}

	// Unattended: warn without asking, then install.
	lc, warnings, asked := newLC(false, false, false, nil)
	_, err := lc.Install(ctx, targets)
	require.NoError(t, err)
	assert.Zero(t, *asked)
	require.Len(t, *warnings, 1)
	w := (*warnings)[0]
	assert.Contains(t, w, "config/repos.yaml")
	assert.Contains(t, w, "forgejo:home/org/lib")
	assert.Contains(t, w, "- name: org/lib")
	assert.Contains(t, w, "provider: forgejo")
	assert.Contains(t, w, "users: [<forgejo-username>]")
	assert.Contains(t, w, "Forgejo username or a designated maintainer")
	assert.NotContains(t, w, "secret-token")
	assert.NotEmpty(t, home.files)

	// Interactive and declined: nothing is written.
	home.files, home.writes = map[string]string{}, 0
	lc, _, asked = newLC(true, false, false, nil)
	_, err = lc.Install(ctx, targets)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "install stopped before any Forgejo write")
	assert.Equal(t, 1, *asked)
	assert.Zero(t, home.writes)

	lc, _, _ = newLC(true, false, false, errors.New("closed"))
	_, err = lc.Install(ctx, targets)
	assert.ErrorContains(t, err, "reading confirmation: closed")
	assert.Zero(t, home.writes)

	// Interactive dry run: warn, never ask, never write.
	lc, warnings, asked = newLC(true, true, false, nil)
	_, err = lc.Install(ctx, targets)
	require.NoError(t, err)
	assert.Zero(t, *asked)
	assert.Len(t, *warnings, 1)
	assert.Zero(t, home.writes)

	// Interactive and accepted: installs, and grants no one.
	lc, _, asked = newLC(true, false, true, nil)
	_, err = lc.Install(ctx, targets)
	require.NoError(t, err)
	assert.Equal(t, 1, *asked)
	assert.Empty(t, forgejoAuthProviders(t, home.files["org/lib/"+forgejoManagedConfigPath]))
	lib, ok := lc.Manifest.forgejoEntry(targets[0])
	require.True(t, ok)
	assert.Nil(t, lib.Config, "the manifest is never changed")

	// A populated admin list gets no advisory or question.
	appTargets := []ForgejoTarget{{Alias: "home", BaseURL: "https://git.example.com/forgejo", Owner: "org", Repo: "app"},
		{Alias: "home", BaseURL: "https://git.example.com/forgejo", Owner: "fullsend", Repo: "workflows"}}
	lc, warnings, asked = newLC(true, false, false, nil)
	_, err = lc.Install(ctx, appTargets)
	require.NoError(t, err)
	assert.Empty(t, *warnings)
	assert.Zero(t, *asked)
}

func TestForgejoAdminAdvisory_DefaultPath(t *testing.T) {
	msg := ForgejoAdminAdvisory("", nil)
	assert.Contains(t, msg, "repos.yaml")
	assert.Contains(t, msg, "- name: owner/repo")
}
