package repos

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// changedCountingFactory records every forge client request and every org
// listing, so tests can prove how many forge calls a selection made.
type changedCountingFactory struct {
	client forge.Client

	mu       sync.Mutex
	configs  int
	listings []string
}

func (f *changedCountingFactory) ConfigFor(forgeName string) (ForgeConfig, error) {
	f.mu.Lock()
	f.configs++
	f.mu.Unlock()
	if f.client == nil {
		return ForgeConfig{}, errors.New("no forge access expected")
	}
	cfg := ForgeConfigFor(forgeName)
	cfg.Client = &changedListingCounter{Client: f.client, f: f}
	return cfg, nil
}

type changedListingCounter struct {
	forge.Client
	f *changedCountingFactory
}

func (c *changedListingCounter) ListOrgRepos(ctx context.Context, org string, includePrivate bool) ([]forge.Repository, error) {
	c.f.mu.Lock()
	c.f.listings = append(c.f.listings, org)
	c.f.mu.Unlock()
	return c.Client.ListOrgRepos(ctx, org, includePrivate)
}

const changedBaseManifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config:
    kill_switch: false
github:
  fullsend_ref: v1.0.0
  repos:
    - name: acme/api
    - name: acme/web
      fullsend_ref: v2.0.0
      config_base:
        source: none
      config:
        kill_switch: true
gitlab:
  url: https://gitlab.example.com
  repos:
    - name: grp/proj
`

func TestChangedRepoSelectors_ExplicitEntries(t *testing.T) {
	tests := []struct {
		name   string
		after  func(string) string
		filter []string
		want   []string
	}{
		{
			name:  "identical manifests select nothing",
			after: func(s string) string { return s },
			want:  []string{},
		},
		{
			name: "entry setting selects only that repository",
			after: func(s string) string {
				return strings.Replace(s, "    - name: acme/api\n", "    - name: acme/api\n      config:\n        runtime: codex\n", 1)
			},
			want: []string{"acme/api"},
		},
		{
			name: "defaults change selects inheriting repositories, not overriding ones",
			after: func(s string) string {
				return strings.Replace(s, "    kill_switch: false\n", "    kill_switch: true\n", 1)
			},
			want: []string{"acme/api", "grp/proj"},
		},
		{
			name: "forge section fullsend_ref selects repositories that inherit it",
			after: func(s string) string {
				return strings.Replace(s, "  fullsend_ref: v1.0.0\n", "  fullsend_ref: v2.0.0\n", 1)
			},
			want: []string{"acme/api"},
		},
		{
			name: "default preset selects repositories that do not opt out",
			after: func(s string) string {
				return strings.Replace(s, "defaults:\n", "defaults:\n  config_base:\n    source: presets/base.yaml\n", 1)
			},
			want: []string{"acme/api", "grp/proj"},
		},
		{
			name: "gitlab runner tags select gitlab repositories only",
			after: func(s string) string {
				return strings.Replace(s, "  url: https://gitlab.example.com\n", "  url: https://gitlab.example.com\n  control_runner_tags: [control]\n", 1)
			},
			want: []string{"grp/proj"},
		},
		{
			name: "added repository is selected",
			after: func(s string) string {
				return strings.Replace(s, "    - name: acme/api\n", "    - name: acme/api\n    - name: acme/new\n", 1)
			},
			want: []string{"acme/new"},
		},
		{
			name: "removed repository is not selected",
			after: func(s string) string {
				return strings.Replace(s, "    - name: grp/proj\n", "    - name: grp/other\n", 1)
			},
			want: []string{"grp/other"},
		},
		{
			name: "reordered entries and name case select nothing",
			after: func(s string) string {
				s = strings.Replace(s, "    - name: acme/api\n", "", 1)
				return strings.Replace(s, "gitlab:\n", "    - name: Acme/API\ngitlab:\n", 1)
			},
			want: []string{},
		},
		{
			name: "repository moved to another forge is selected",
			after: func(s string) string {
				s = strings.Replace(s, "    - name: acme/api\n", "", 1)
				return s + "    - name: acme/api\n"
			},
			want: []string{"acme/api"},
		},
		{
			name: "positional repository intersects the changed set",
			after: func(s string) string {
				return strings.Replace(s, "    kill_switch: false\n", "    kill_switch: true\n", 1)
			},
			filter: []string{"grp/proj", "acme/web"},
			want:   []string{"grp/proj"},
		},
		{
			name: "positional glob intersects the changed set",
			after: func(s string) string {
				return strings.Replace(s, "    kill_switch: false\n", "    kill_switch: true\n", 1)
			},
			filter: []string{"acme/*"},
			want:   []string{"acme/api"},
		},
		{
			name: "positional repository outside the changed set selects nothing",
			after: func(s string) string {
				return strings.Replace(s, "    - name: acme/api\n", "    - name: acme/api\n      config:\n        runtime: codex\n", 1)
			},
			filter: []string{"acme/web"},
			want:   []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := parseTestManifest(t, changedBaseManifest)
			after := parseTestManifest(t, tt.after(changedBaseManifest))
			clients := &changedCountingFactory{}
			got, err := ChangedRepoSelectors(context.Background(), before, after, clients, tt.filter)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Zero(t, clients.configs, "explicit entries are compared without forge access")
		})
	}
}

func TestChangedRepoSelectors_UndeclaredPositionalRepository(t *testing.T) {
	m := parseTestManifest(t, changedBaseManifest)
	_, err := ChangedRepoSelectors(context.Background(), m, m, &changedCountingFactory{}, []string{"acme/missing"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "acme/missing is not declared")
}

func TestChangedRepoSelectors_LocalPresetPathComparedAsDeclared(t *testing.T) {
	const manifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
  config_base:
    source: presets/base.yaml
github:
  repos:
    - name: acme/api
`
	load := func(content string) *Manifest {
		p := filepath.Join(t.TempDir(), "repos.yaml")
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		m, err := LoadManifest(context.Background(), p)
		require.NoError(t, err)
		require.NoError(t, m.Validate())
		return m
	}
	before, after := load(manifest), load(manifest)
	got, err := ChangedRepoSelectors(context.Background(), before, after, &changedCountingFactory{}, nil)
	require.NoError(t, err)
	assert.Empty(t, got, "the same relative preset in another directory is not a change")

	hashed := load(strings.Replace(manifest, "    source: presets/base.yaml\n",
		"    source: presets/base.yaml\n    sha256: "+strings.Repeat("a", 64)+"\n", 1))
	got, err = ChangedRepoSelectors(context.Background(), before, hashed, &changedCountingFactory{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"acme/api"}, got)
}

const changedGlobManifest = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  fullsend_ref: v1.0.0
  repos:
    - name: tools/c
      config:
        kill_switch: true
    - name: tools/*
    - name: other/*
`

func newChangedGlobClient() *forge.FakeClient {
	fc := forge.NewFakeClient()
	fc.OrgRepos = map[string][]forge.Repository{
		"tools": {
			{FullName: "tools/a", Name: "a"},
			{FullName: "tools/b", Name: "b"},
			{FullName: "tools/c", Name: "c"},
			{FullName: "tools/old", Name: "old", Archived: true},
		},
		"other": {{FullName: "other/x", Name: "x"}},
	}
	return fc
}

func TestChangedRepoSelectors_GlobCase(t *testing.T) {
	withUpper := strings.Replace(changedGlobManifest, "    - name: tools/*", "    - name: tools/A*\n      vendor: true\n    - name: tools/*", 1)
	withLower := strings.Replace(withUpper, "tools/A*", "tools/a*", 1)
	upper, lower := parseTestManifest(t, withUpper), parseTestManifest(t, withLower)
	for _, tc := range []struct {
		name          string
		before, after *Manifest
		filter        []string
	}{
		{"starts matching", upper, lower, nil},
		{"stops matching", lower, upper, nil},
		{"concrete selector", lower, upper, []string{"tools/a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clients := &changedCountingFactory{client: newChangedGlobClient()}
			got, err := ChangedRepoSelectors(context.Background(), tc.before, tc.after, clients, tc.filter)
			require.NoError(t, err)
			assert.Equal(t, []string{"tools/a"}, got)
			// Even the concrete selector needs the canonical spelling here:
			// a* and A* compete with the catch-all in opposite manifests.
			assert.Equal(t, []string{"tools"}, clients.listings)
		})
	}
}

func TestChangedRepoSelectors_Globs(t *testing.T) {
	tests := []struct {
		name         string
		after        func(string) string
		filter       []string
		want         []string
		wantListings []string
	}{
		{
			name:  "identical globs select nothing without listing",
			after: func(s string) string { return s },
			want:  []string{},
		},
		{
			name: "changed glob lists its organization and selects its repositories",
			after: func(s string) string {
				return strings.Replace(s, "    - name: tools/*\n", "    - name: tools/*\n      config:\n        runtime: codex\n", 1)
			},
			want:         []string{"tools/a", "tools/b"},
			wantListings: []string{"tools"},
		},
		{
			name: "glob inserted before another selects only the repositories it wins",
			after: func(s string) string {
				return strings.Replace(s, "    - name: tools/*\n", "    - name: tools/a*\n      vendor: true\n    - name: tools/*\n", 1)
			},
			want:         []string{"tools/a"},
			wantListings: []string{"tools"},
		},
		{
			name: "defaults change lists every glob organization it affects",
			after: func(s string) string {
				return strings.Replace(s, "defaults:\n", "defaults:\n  vendor: true\n", 1)
			},
			want:         []string{"other/x", "tools/a", "tools/b", "tools/c"},
			wantListings: []string{"other", "tools"},
		},
		{
			name: "explicit entry removed under a glob is selected through the listing",
			after: func(s string) string {
				return strings.Replace(s, "    - name: tools/c\n      config:\n        kill_switch: true\n", "", 1)
			},
			want:         []string{"tools/c"},
			wantListings: []string{"tools"},
		},
		{
			name: "explicit entry matching its former glob settings selects nothing",
			after: func(s string) string {
				return strings.Replace(s, "    - name: tools/*\n", "    - name: tools/a\n    - name: tools/*\n", 1)
			},
			want: []string{},
		},
		{
			name: "concrete positional repository under a changed glob needs no listing",
			after: func(s string) string {
				return strings.Replace(s, "    - name: tools/*\n", "    - name: tools/*\n      vendor: true\n", 1)
			},
			filter: []string{"tools/b"},
			want:   []string{"tools/b"},
		},
		{
			name: "positional glob narrows the listed repositories",
			after: func(s string) string {
				return strings.Replace(s, "    - name: tools/*\n", "    - name: tools/*\n      vendor: true\n", 1)
			},
			filter:       []string{"tools/a*"},
			want:         []string{"tools/a"},
			wantListings: []string{"tools"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := parseTestManifest(t, changedGlobManifest)
			after := parseTestManifest(t, tt.after(changedGlobManifest))
			clients := &changedCountingFactory{client: newChangedGlobClient()}
			got, err := ChangedRepoSelectors(context.Background(), before, after, clients, tt.filter)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			listings := append([]string(nil), clients.listings...)
			if len(listings) == 0 {
				listings = nil
			}
			assert.ElementsMatch(t, tt.wantListings, listings)
		})
	}
}

// Install accepts a concrete selector in any casing and takes the canonical
// name from the forge. A declared tools/a* glob covers the actual tools/api
// repository, so the explicit tools/API selector must resolve to it. The glob
// still matches case-sensitively against the canonical name.
func TestChangedRepoSelectors_ConcreteSelectorCase(t *testing.T) {
	const manifestText = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  repos:
    - name: tools/a*
`
	newClient := func() *forge.FakeClient {
		fc := forge.NewFakeClient()
		fc.OrgRepos = map[string][]forge.Repository{
			"tools": {
				{FullName: "tools/api", Name: "api"},
				{FullName: "tools/Alpha", Name: "Alpha"},
			},
		}
		return fc
	}
	before := parseTestManifest(t, manifestText)
	after := parseTestManifest(t, strings.Replace(manifestText, "    - name: tools/a*\n", "    - name: tools/a*\n      vendor: true\n", 1))

	t.Run("mixed-case selector resolves the canonical repository", func(t *testing.T) {
		clients := &changedCountingFactory{client: newClient()}
		got, err := ChangedRepoSelectors(context.Background(), before, after, clients, []string{"tools/API"})
		require.NoError(t, err)
		assert.Equal(t, []string{"tools/api"}, got)
		assert.Equal(t, []string{"tools"}, clients.listings)
	})
	t.Run("canonical name decides between overlapping globs", func(t *testing.T) {
		const fallback = "    - name: tools/*\n"
		// Changing another organization must not trigger a listing there.
		old := parseTestManifest(t, manifestText+fallback+"    - name: other/*\n")
		changedFirst := parseTestManifest(t, manifestText+"      vendor: true\n"+fallback+"    - name: other/*\n")
		changedFallback := parseTestManifest(t, manifestText+fallback+"      vendor: true\n    - name: other/*\n      vendor: true\n")

		for _, tc := range []struct {
			selector string
			after    *Manifest
			want     []string
		}{
			{"tools/API", changedFirst, []string{"tools/api"}},
			{"tools/API", changedFallback, []string{}},
			{"tools/alpha", changedFirst, []string{}},
			{"tools/alpha", changedFallback, []string{"tools/Alpha"}},
		} {
			clients := &changedCountingFactory{client: newClient()}
			got, err := ChangedRepoSelectors(context.Background(), old, tc.after, clients, []string{tc.selector})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got, tc.selector)
			assert.Equal(t, []string{"tools"}, clients.listings)
		}
	})

	t.Run("overlapping globs retain only explicitly selected forks and archives", func(t *testing.T) {
		const fallback = "    - name: tools/*\n"
		old := parseTestManifest(t, manifestText+fallback)
		changed := parseTestManifest(t, manifestText+"      vendor: true\n"+fallback)
		fc := newClient()
		fc.OrgRepos["tools"] = append(fc.OrgRepos["tools"],
			forge.Repository{FullName: "tools/afork", Name: "afork", Fork: true},
			forge.Repository{FullName: "tools/archive", Name: "archive", Archived: true},
		)
		for _, tc := range []struct {
			filter []string
			want   []string
		}{
			{[]string{"tools/afork", "tools/archive", "tools/API"}, []string{"tools/afork", "tools/api", "tools/archive"}},
			{[]string{"tools/*"}, []string{"tools/api"}},
			{[]string{"tools/*", "tools/archive"}, []string{"tools/api", "tools/archive"}},
		} {
			clients := &changedCountingFactory{client: fc}
			got, err := ChangedRepoSelectors(context.Background(), old, changed, clients, tc.filter)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got, "filter %v", tc.filter)
			assert.Equal(t, []string{"tools"}, clients.listings)
		}
	})
	t.Run("unchanged overlapping globs need no listing", func(t *testing.T) {
		both := parseTestManifest(t, manifestText+"    - name: tools/*\n")
		clients := &changedCountingFactory{client: newClient()}
		got, err := ChangedRepoSelectors(context.Background(), both, both, clients, []string{"tools/API"})
		require.NoError(t, err)
		assert.Empty(t, got)
		assert.Zero(t, clients.configs)
	})
	t.Run("canonical spelling needs no listing", func(t *testing.T) {
		clients := &changedCountingFactory{client: newClient()}
		got, err := ChangedRepoSelectors(context.Background(), before, after, clients, []string{"tools/api"})
		require.NoError(t, err)
		assert.Equal(t, []string{"tools/api"}, got)
		assert.Empty(t, clients.listings)
	})
	t.Run("unchanged mixed-case selector selects nothing", func(t *testing.T) {
		clients := &changedCountingFactory{client: newClient()}
		got, err := ChangedRepoSelectors(context.Background(), before, before, clients, []string{"tools/API"})
		require.NoError(t, err)
		assert.Empty(t, got)
	})
	t.Run("glob still matches the canonical name case-sensitively", func(t *testing.T) {
		clients := &changedCountingFactory{client: newClient()}
		_, err := ChangedRepoSelectors(context.Background(), before, after, clients, []string{"tools/ALPHA"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tools/ALPHA is not declared in the manifest")
	})
	t.Run("selector no glob covers makes no forge call", func(t *testing.T) {
		clients := &changedCountingFactory{client: newClient()}
		_, err := ChangedRepoSelectors(context.Background(), before, after, clients, []string{"other/API"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "other/API is not declared in the manifest")
		assert.Zero(t, clients.configs)
	})
	t.Run("listing error surfaces", func(t *testing.T) {
		fc := newClient()
		fc.Errors["ListOrgRepos"] = errors.New("listing unavailable")
		_, err := ChangedRepoSelectors(context.Background(), before, after, &changedCountingFactory{client: fc}, []string{"tools/API"})
		var listErr *ChangedListingError
		require.ErrorAs(t, err, &listErr)
		assert.Contains(t, err.Error(), "listing unavailable")
	})
}

func TestChangedRepoSelectors_GlobListingErrorFails(t *testing.T) {
	before := parseTestManifest(t, changedGlobManifest)
	after := parseTestManifest(t, strings.Replace(changedGlobManifest, "    - name: tools/*\n", "    - name: tools/*\n      vendor: true\n", 1))
	fc := newChangedGlobClient()
	fc.Errors["ListOrgRepos"] = errors.New("listing unavailable")
	_, err := ChangedRepoSelectors(context.Background(), before, after, &changedCountingFactory{client: fc}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listing unavailable")
}

// A failed glob listing returns a *ChangedListingError together with the
// repositories that did resolve, here an explicit GitLab entry in another
// forge section, so install can still contain them before it stops.
func TestChangedRepoSelectors_GlobListingErrorKeepsResolved(t *testing.T) {
	const manifestYAML = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  fullsend_ref: v1.0.0
  repos:
    - name: tools/*
%s
gitlab:
  url: https://gitlab.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: group/project
%s`
	before := parseTestManifest(t, fmt.Sprintf(manifestYAML, "", ""))
	after := parseTestManifest(t, fmt.Sprintf(manifestYAML, "      vendor: true", "      config:\n        kill_switch: true\n"))
	fc := newChangedGlobClient()
	fc.Errors["ListOrgRepos"] = errors.New("listing unavailable")

	got, err := ChangedRepoSelectors(context.Background(), before, after, &changedCountingFactory{client: fc}, nil)

	var listErr *ChangedListingError
	require.ErrorAs(t, err, &listErr)
	assert.Contains(t, err.Error(), "listing unavailable")
	assert.Equal(t, []string{"group/project"}, got)
}

func TestChangedRepoSelectors_Forgejo(t *testing.T) {
	const hosted = `version: 1
forgejo:
  instances:
    - alias: home
      url: https://git.example.com/forgejo
      repos:
        - name: org/host
          workflow_host: true
        - name: org/app
        - name: org/lib
          vendor: true
    - alias: code-berg
      url: https://codeberg.org
      repos:
        - name: team/tool
          vendor: true
`
	tests := []struct {
		name   string
		after  func(string) string
		filter []string
		want   []string
	}{
		{
			name:  "identical",
			after: func(s string) string { return s },
			want:  []string{},
		},
		{
			name: "vendor change selects that repository",
			after: func(s string) string {
				return strings.Replace(s, "        - name: org/app\n", "        - name: org/app\n          vendor: true\n", 1)
			},
			want: []string{"forgejo:home/org/app"},
		},
		{
			name: "instance URL change selects its repositories",
			after: func(s string) string {
				return strings.Replace(s, "https://codeberg.org", "https://codeberg.example.org", 1)
			},
			want: []string{"forgejo:code-berg/team/tool"},
		},
		{
			name: "added repository is selected and removed one is not",
			after: func(s string) string {
				return strings.Replace(s, "        - name: team/tool\n", "        - name: team/new\n", 1)
			},
			want: []string{"forgejo:code-berg/team/new"},
		},
		{
			name: "defaults vendor selects consumers without an override",
			after: func(s string) string {
				return strings.Replace(s, "version: 1\n", "version: 1\ndefaults:\n  vendor: true\n", 1)
			},
			want: []string{"forgejo:home/org/app"},
		},
		{
			name: "qualified positional selector intersects",
			after: func(s string) string {
				return strings.Replace(s, "https://git.example.com/forgejo", "https://git2.example.com/forgejo", 1)
			},
			filter: []string{"forgejo:home/org/lib"},
			want:   []string{"forgejo:home/org/lib"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := parseTestManifest(t, hosted)
			after := parseTestManifest(t, tt.after(hosted))
			clients := &changedCountingFactory{}
			got, err := ChangedRepoSelectors(context.Background(), before, after, clients, tt.filter)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Zero(t, clients.configs)
		})
	}
}

func TestChangedRepoSelectors_InvalidSelector(t *testing.T) {
	m := parseTestManifest(t, twoInstanceManifest)
	_, err := ChangedRepoSelectors(context.Background(), m, m, &changedCountingFactory{}, []string{"forgejo:nope/org/app"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown Forgejo instance")
}
