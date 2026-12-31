package repos

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/appsetup"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// validManifest is shared across parse, validate, resolve, and
// round-trip tests that all need the same well-formed baseline.
const validManifest = `
version: 1
defaults:
  config:
    allowed_remote_resources:
      - https://resource-a.example.com/
      - https://resource-b.example.com/
github:
  mint_url: https://mint.example.com
  fullsend_ref: main
  repos:
    - name: acme/repo-one
    - name: acme/repo-two
`

func TestParseSimpleManifest(t *testing.T) {
	var m Manifest
	err := yaml.Unmarshal([]byte(validManifest), &m)
	require.NoError(t, err)

	assert.Equal(t, 1, m.Version)
	require.NotNil(t, m.GitHub)
	assert.Equal(t, "https://mint.example.com", m.GitHub.MintURL)
	assert.Equal(t, "main", m.GitHub.FullsendRef)
	require.True(t, m.Defaults.Config.IsSet())
	assert.Subset(t, m.Defaults.Config.Writer().AllowedResources(), []string{"https://resource-a.example.com/", "https://resource-b.example.com/"})
	require.Len(t, m.GitHub.Repos, 2)
	assert.Equal(t, "acme/repo-one", m.GitHub.Repos[0].Name)
	assert.Equal(t, "acme/repo-two", m.GitHub.Repos[1].Name)
}

func TestParseReposUnderPlatformSections(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/simple
    - name: acme/another-simple
gitlab:
  url: https://gitlab.example.com
  repos:
    - name: acme/custom
`
	var m Manifest
	err := yaml.Unmarshal([]byte(input), &m)
	require.NoError(t, err)

	require.NotNil(t, m.GitHub)
	require.Len(t, m.GitHub.Repos, 2)
	assert.Equal(t, "acme/simple", m.GitHub.Repos[0].Name)
	assert.Equal(t, "acme/another-simple", m.GitHub.Repos[1].Name)

	require.NotNil(t, m.GitLab)
	require.Len(t, m.GitLab.Repos, 1)
	assert.Equal(t, "acme/custom", m.GitLab.Repos[0].Name)
}

func TestParseManifestWithGlobPatterns(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/*
    - name: other-org/service-*
`
	var m Manifest
	err := yaml.Unmarshal([]byte(input), &m)
	require.NoError(t, err)

	require.NotNil(t, m.GitHub)
	require.Len(t, m.GitHub.Repos, 2)
	assert.Equal(t, "acme/*", m.GitHub.Repos[0].Name)
	assert.Equal(t, "other-org/service-*", m.GitHub.Repos[1].Name)
}

func TestRepoEntryObjectForm(t *testing.T) {
	input := `
name: acme/my-repo
fullsend_ref: v2.0.0
`
	var entry RepoEntry
	err := yaml.Unmarshal([]byte(input), &entry)
	require.NoError(t, err)
	assert.Equal(t, "acme/my-repo", entry.Name)
	assert.Equal(t, "v2.0.0", entry.FullsendRef)
}

func TestNoneSentinel_StopsCascade(t *testing.T) {
	// The "none" sentinel value should stop the fallback chain.
	got := resolveField(NoneSentinel, "platform-default", "builtin-default")
	assert.Equal(t, "", got, "none sentinel should stop cascade and return empty")
}

func TestNoneSentinel_AtPlatformLevel(t *testing.T) {
	got := resolveField("", NoneSentinel, "builtin-default")
	assert.Equal(t, "", got, "none sentinel at platform level should stop cascade")
}

func TestNoneSentinel_PerRepoValueOverrides(t *testing.T) {
	got := resolveField("override-value", "platform-default", "builtin-default")
	assert.Equal(t, "override-value", got)
}

func TestNoneSentinel_EmptyFallsThrough(t *testing.T) {
	got := resolveField("", "", "builtin-default")
	assert.Equal(t, "builtin-default", got)
}

func TestValidate_Valid(t *testing.T) {
	var m Manifest
	err := yaml.Unmarshal([]byte(validManifest), &m)
	require.NoError(t, err)
	assert.NoError(t, m.Validate())
}

func TestValidate_WrongVersion(t *testing.T) {
	input := `
version: 2
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/repo
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))
	err := m.Validate()
	assert.ErrorContains(t, err, "unsupported manifest version 2")
}

func TestValidate_MissingMintURL_PublicMode_DefaultsOK(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	assert.NoError(t, m.Validate())
}

func TestValidate_MissingMintURL_PrivateMode_Errors(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{MintMode: MintModePrivate, Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	err := m.Validate()
	assert.ErrorContains(t, err, "mint_url is required when mint_mode is \"private\"")
}

func TestValidate_InvalidMintURL_GitHubRepos(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{MintURL: "http://not-https.example.com", Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	err := m.Validate()
	assert.ErrorContains(t, err, "github.mint_url must be a valid HTTPS URL")
}

func TestValidate_LoopbackHTTPMintURL_GitHubRepos(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{MintURL: "http://127.0.0.1:18502", Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	require.NoError(t, m.Validate())

	m.GitHub.MintURL = "http://10.0.0.1:18502"
	assert.ErrorContains(t, m.Validate(), "github.mint_url must be a valid HTTPS URL, or http on localhost/127.0.0.1")
}

func TestValidate_PerRepoLoopbackHTTPMintURL(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/api", MintURL: "http://localhost:18502"}},
		},
	}
	require.NoError(t, m.Validate())

	m.GitHub.Repos[0].MintURL = "http://example.com:18502"
	assert.ErrorContains(t, m.Validate(), "per-repo mint_url must be a valid HTTPS URL, or http on localhost/127.0.0.1")
}

func TestValidate_GitLabOnly_NoMintRequired(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab:  &PlatformConfig{URL: "https://gitlab.example.com", Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	assert.NoError(t, m.Validate())
}

func TestValidate_MixedPlatforms_PublicMintDefaultsOK(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{Repos: []RepoEntry{{Name: "gh-org/repo"}}},
		GitLab:  &PlatformConfig{URL: "https://gitlab.example.com", Repos: []RepoEntry{{Name: "gitlab-group/repo"}}},
	}
	assert.NoError(t, m.Validate())
}

func TestValidate_MixedPlatforms_PrivateMintRequiresURL(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{MintMode: MintModePrivate, Repos: []RepoEntry{{Name: "gh-org/repo"}}},
		GitLab:  &PlatformConfig{URL: "https://gitlab.example.com", Repos: []RepoEntry{{Name: "gitlab-group/repo"}}},
	}
	err := m.Validate()
	assert.ErrorContains(t, err, "mint_url is required when mint_mode is \"private\"")
}

func TestValidate_InvalidRepoFormat(t *testing.T) {
	tests := []struct {
		name  string
		entry string
	}{
		{"no slash", "just-a-name"},
		{"empty owner", "/repo"},
		{"empty repo", "owner/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: ` + tt.entry + `
`
			var m Manifest
			require.NoError(t, yaml.Unmarshal([]byte(input), &m))
			err := m.Validate()
			assert.ErrorContains(t, err, "must be in owner/repo format")
		})
	}
}

func TestValidate_EmptyNameField(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: ""}},
		},
	}
	err := m.Validate()
	assert.ErrorContains(t, err, "name field is required")
}

func TestValidate_DuplicateRepos(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/repo
    - name: acme/repo
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))
	err := m.Validate()
	assert.ErrorContains(t, err, "duplicate repo")
}

func TestValidate_InvalidGlob(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/[invalid
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))
	err := m.Validate()
	assert.ErrorContains(t, err, "invalid glob pattern")
}

func TestValidate_ValidGlob(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/service-*
    - name: acme/lib-[abc]
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))
	assert.NoError(t, m.Validate())
}

func TestValidate_InferenceProjectNumberNoLongerRequired(t *testing.T) {
	// InferenceProjectNumber is now an install-time-only CLI flag,
	// not stored in the manifest. Validate should not reject it.
	m := Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{MintURL: "https://mint.example.com", Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	err := m.Validate()
	assert.NoError(t, err)
}

func TestValidate_DeprecatedFieldsNowError(t *testing.T) {
	// Removed fields (inference_project, base_harness) are rejected
	// as unknown by KnownFields(true).
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/repo
      inference_project: old-proj
`
	dir := t.TempDir()
	p := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(p, []byte(input), 0o644))
	_, err := LoadManifest(context.Background(), p)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found in type")
}

func TestValidate_InvalidFullsendRef(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v1.0.0; rm -rf /",
			Repos:       []RepoEntry{{Name: "acme/repo"}},
		},
	}
	err := m.Validate()
	assert.ErrorContains(t, err, "github.fullsend_ref")
	assert.ErrorContains(t, err, "invalid characters")
}

func TestValidate_OwnerWildcard(t *testing.T) {
	tests := []struct {
		name string
		repo string
	}{
		{"star in owner", "*/service-*"},
		{"question mark in owner", "acme?/repo"},
		{"bracket in owner", "[abc]/repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Manifest{
				Version: 1,
				GitHub: &PlatformConfig{
					MintURL: "https://mint.example.com",
					Repos:   []RepoEntry{{Name: tt.repo}},
				},
			}
			err := m.Validate()
			assert.ErrorContains(t, err, "glob characters are not allowed in owner segment")
		})
	}
}

func TestValidate_GitLabPlatform(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
		},
		GitLab: &PlatformConfig{
			URL:   "https://gitlab.example.com",
			Repos: []RepoEntry{{Name: "acme/repo"}},
		},
	}
	assert.NoError(t, m.Validate())
}

func TestRepoEntry_DeprecatedFieldsRejectedViaLoadManifest(t *testing.T) {
	// Deprecated fields on RepoEntry (inference_project, base_harness,
	// inference_region) are rejected by KnownFields(true) at the
	// manifest parse level. Direct yaml.Unmarshal on a single RepoEntry
	// does not enforce strict mode, so we test through LoadManifest.
	tests := []struct {
		name  string
		yaml  string
		field string
	}{
		{
			name:  "inference_project",
			yaml:  "version: 1\ngithub:\n  mint_url: https://mint.example.com\n  repos:\n    - name: acme/my-repo\n      inference_project: old-proj\n",
			field: "inference_project",
		},
		{
			name:  "base_harness",
			yaml:  "version: 1\ngithub:\n  mint_url: https://mint.example.com\n  repos:\n    - name: acme/my-repo\n      base_harness: https://example.com/harness.yaml\n",
			field: "base_harness",
		},
		{
			name:  "inference_region",
			yaml:  "version: 1\ngithub:\n  mint_url: https://mint.example.com\n  repos:\n    - name: acme/my-repo\n      inference_region: us-east1\n",
			field: "inference_region",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "repos.yaml")
			require.NoError(t, os.WriteFile(p, []byte(tt.yaml), 0o644))
			_, err := LoadManifest(context.Background(), p)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.field)
		})
	}
}

func TestRepoEntryUnmarshalYAML_UnknownFieldRejected(t *testing.T) {
	// KnownFields enforcement happens at LoadManifest level via the
	// yaml.Decoder. Direct unmarshal of a single RepoEntry does not
	// enforce unknown fields because yaml.Unmarshal doesn't call
	// KnownFields. We test via LoadManifest instead.
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/my-repo
      bogus: value
`
	dir := t.TempDir()
	p := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(p, []byte(input), 0o644))
	_, err := LoadManifest(context.Background(), p)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bogus")
}

func TestResolveConfig_IncludesForge(t *testing.T) {
	var m Manifest
	err := yaml.Unmarshal([]byte(validManifest), &m)
	require.NoError(t, err)

	cfg, ok := m.ResolveConfig("acme", "repo-one")
	require.True(t, ok)
	assert.Equal(t, "github", cfg.Forge)
}

func TestExpandGlobs(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/explicit-repo
    - name: acme/service-*
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "explicit-repo", FullName: "acme/explicit-repo"},
		{Name: "service-api", FullName: "acme/service-api"},
		{Name: "service-web", FullName: "acme/service-web"},
		{Name: "lib-utils", FullName: "acme/lib-utils"},
		// Archived and fork repos are always excluded.
		{Name: "service-old", FullName: "acme/service-old", Archived: true},
		{Name: "service-fork", FullName: "acme/service-fork", Fork: true},
		// Private repos are included because ExpandGlobs passes
		// includePrivate=true (repos.yaml is per-repo mode).
		{Name: "service-priv", FullName: "acme/service-priv", Private: true},
	}

	ctx := context.Background()
	resolved, err := m.ExpandGlobs(ctx, newTestClientFactory(fc))
	require.NoError(t, err)

	// Should have: explicit-repo, service-api, service-priv, service-web
	// (not lib-utils which doesn't match the glob, not archived/fork).
	require.Len(t, resolved, 4)

	// Sorted alphabetically.
	assert.Equal(t, "acme", resolved[0].Owner)
	assert.Equal(t, "explicit-repo", resolved[0].Repo)
	assert.Equal(t, "acme/explicit-repo", resolved[0].Entry.Name)

	assert.Equal(t, "acme", resolved[1].Owner)
	assert.Equal(t, "service-api", resolved[1].Repo)

	assert.Equal(t, "acme", resolved[2].Owner)
	assert.Equal(t, "service-priv", resolved[2].Repo)

	assert.Equal(t, "acme", resolved[3].Owner)
	assert.Equal(t, "service-web", resolved[3].Repo)
}

func TestExpandGlobs_IncludesPrivateRepos(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/*
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "public-repo", FullName: "acme/public-repo"},
		{Name: "private-repo", FullName: "acme/private-repo", Private: true},
		{Name: "archived-repo", FullName: "acme/archived-repo", Archived: true},
		{Name: "forked-repo", FullName: "acme/forked-repo", Fork: true},
	}

	ctx := context.Background()
	resolved, err := m.ExpandGlobs(ctx, newTestClientFactory(fc))
	require.NoError(t, err)

	// Private repos should be included (per-repo mode), but archived
	// and forked repos remain excluded.
	require.Len(t, resolved, 2)

	repoNames := make(map[string]bool)
	for _, rr := range resolved {
		repoNames[rr.Repo] = true
	}
	assert.True(t, repoNames["public-repo"], "public repo should be included")
	assert.True(t, repoNames["private-repo"], "private repo should be included in per-repo mode")
	assert.False(t, repoNames["archived-repo"], "archived repo should be excluded")
	assert.False(t, repoNames["forked-repo"], "forked repo should be excluded")
}

func TestExpandGlobs_ExplicitWinsOverGlob(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/service-api
      fullsend_ref: pinned
    - name: acme/service-*
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "service-api", FullName: "acme/service-api"},
		{Name: "service-web", FullName: "acme/service-web"},
	}

	ctx := context.Background()
	resolved, err := m.ExpandGlobs(ctx, newTestClientFactory(fc))
	require.NoError(t, err)

	require.Len(t, resolved, 2)

	// service-api should use the explicit entry (with fullsend_ref override).
	for _, rr := range resolved {
		if rr.Repo == "service-api" {
			assert.Equal(t, "pinned", rr.Entry.FullsendRef)
		}
	}
}

func TestExpandGlobsFor_SkipsUnselectedPlatform(t *testing.T) {
	// GitHub has only a glob entry; GitLab has the concrete repo actually
	// targeted by the filter. A GitLab-only install must not need to
	// expand (and therefore must not need credentials for) the GitHub
	// glob entry.
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/*
gitlab:
  url: https://gitlab.example.com
  repos:
    - name: group/project
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	gl := forge.NewFakeClient()
	gl.Repos = []forge.Repository{{Name: "project", FullName: "group/project"}}

	factory := &perForgeClientFactory{
		clients: map[string]forge.Client{ForgeGitLab: gl},
		errs:    map[string]error{ForgeGitHub: assert.AnError},
	}

	ctx := context.Background()
	resolved, err := m.ExpandGlobsFor(ctx, factory, []string{"group/project"})
	require.NoError(t, err, "expanding the GitHub glob entry must be skipped when the filter only selects GitLab repos")
	require.Len(t, resolved, 1)
	assert.Equal(t, "group", resolved[0].Owner)
	assert.Equal(t, "project", resolved[0].Repo)
	assert.Equal(t, ForgeGitLab, resolved[0].Forge)
}

func TestExpandGlobsFor_ExplicitEntryWinsCaseInsensitively(t *testing.T) {
	// A carved explicit entry keeps the spelling of the concrete filter
	// ("acme/API"), while the forge returns "api". The explicit entry must
	// suppress the glob-expanded row so the repository resolves exactly once
	// with the persisted override.
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/*
    - name: acme/API
      fullsend_ref: pinned
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "api", FullName: "acme/api"},
		{Name: "web", FullName: "acme/web"},
	}

	resolved, err := m.ExpandGlobsFor(context.Background(), newTestClientFactory(fc), nil)
	require.NoError(t, err)
	require.Len(t, resolved, 2)

	var apiRows int
	for _, rr := range resolved {
		if strings.EqualFold(rr.Repo, "api") {
			apiRows++
			assert.Equal(t, "pinned", rr.Entry.FullsendRef)
		} else {
			assert.Empty(t, rr.Entry.FullsendRef)
		}
	}
	assert.Equal(t, 1, apiRows)
}

func TestExpandGlobsFor_GlobMatchesCaseInsensitivelyLikeCarveOut(t *testing.T) {
	// The forge returns "Infra-Tools" while the first glob is lowercase.
	// Selection must pick the same glob entry that carveOutGlobEntry copies,
	// otherwise a carve-out silently changes the repository's settings.
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/infra-*
      fullsend_ref: infra
    - name: acme/*
      fullsend_ref: catch-all
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "Infra-Tools", FullName: "acme/Infra-Tools"},
		{Name: "infra-lower", FullName: "acme/infra-lower"},
		{Name: "web", FullName: "acme/web"},
	}

	resolved, err := m.ExpandGlobsFor(context.Background(), newTestClientFactory(fc), nil)
	require.NoError(t, err)
	require.Len(t, resolved, 3)

	refs := make(map[string]string)
	for _, rr := range resolved {
		refs[rr.Repo] = rr.Entry.FullsendRef
	}
	assert.Equal(t, "infra", refs["Infra-Tools"])
	assert.Equal(t, "infra", refs["infra-lower"])
	assert.Equal(t, "catch-all", refs["web"])

	carved, err := carveOutGlobEntry([]*PlatformConfig{m.GitHub}, "acme/Infra-Tools")
	require.NoError(t, err)
	require.NotNil(t, carved)
	assert.Equal(t, refs["Infra-Tools"], carved.FullsendRef)
}

func TestExpandGlobsFor_EmptyFilterExpandsEveryPlatform(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/*
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{{Name: "api", FullName: "acme/api"}}

	ctx := context.Background()
	resolved, err := m.ExpandGlobsFor(ctx, newTestClientFactory(fc), nil)
	require.NoError(t, err)
	require.Len(t, resolved, 1)
	assert.Equal(t, "api", resolved[0].Repo)
}

func TestExpandGlobs_ListOrgReposError(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/*
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	fc.Errors = map[string]error{
		"ListOrgRepos": assert.AnError,
	}

	ctx := context.Background()
	_, err := m.ExpandGlobs(ctx, newTestClientFactory(fc))
	assert.Error(t, err)
	assert.ErrorContains(t, err, "expanding glob")
	assert.ErrorContains(t, err, "listing repos for org")
}

func TestExpandGlobs_NoGlobs(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/repo-a
    - name: acme/repo-b
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	ctx := context.Background()
	resolved, err := m.ExpandGlobs(ctx, newTestClientFactory(fc))
	require.NoError(t, err)

	require.Len(t, resolved, 2)
	assert.Equal(t, "repo-a", resolved[0].Repo)
	assert.Equal(t, "repo-b", resolved[1].Repo)
}

func TestResolveConfig_DefaultsOnly(t *testing.T) {
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(validManifest), &m))

	cfg, found := m.ResolveConfig("acme", "repo-one")
	assert.True(t, found)
	assert.Equal(t, "acme", cfg.Owner)
	assert.Equal(t, "repo-one", cfg.Repo)
	assert.Equal(t, "https://mint.example.com", cfg.MintURL)
	assert.Equal(t, "main", cfg.FullsendRef)
	assert.Subset(t, cfg.Managed.AllowedResources(), []string{"https://resource-a.example.com/", "https://resource-b.example.com/"})
}

func TestResolveConfig_PlatformFields(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  fullsend_ref: main
  repos:
    - name: acme/special
    - name: acme/normal
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	// All repos get the same platform-level config.
	cfg, found := m.ResolveConfig("acme", "special")
	assert.True(t, found)
	assert.Equal(t, "main", cfg.FullsendRef)

	cfg2, found2 := m.ResolveConfig("acme", "normal")
	assert.True(t, found2)
	assert.Equal(t, "main", cfg2.FullsendRef)
}

func TestResolveConfig_NoneSentinelStopsCascade(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  fullsend_ref: main
  repos:
    - name: acme/no-ref
      fullsend_ref: none
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	// "none" sentinel stops the fallback chain -> empty string.
	cfg, found := m.ResolveConfig("acme", "no-ref")
	assert.True(t, found)
	assert.Equal(t, "", cfg.FullsendRef) // none stops fallback
}

func TestResolveConfig_AppSet(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  app_set: org-wide
  repos:
    - name: acme/inherits
    - name: acme/overrides
      app_set: repo-local
    - name: acme/resets
      app_set: none
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	// Inherits the manifest default; explicit because the platform set it.
	cfg, found := m.ResolveConfig("acme", "inherits")
	require.True(t, found)
	assert.Equal(t, "org-wide", cfg.AppSet)
	assert.True(t, cfg.AppSetExplicit)

	// Per-repo override wins over the manifest default.
	cfg, found = m.ResolveConfig("acme", "overrides")
	require.True(t, found)
	assert.Equal(t, "repo-local", cfg.AppSet)
	assert.True(t, cfg.AppSetExplicit)

	// "none" resets to the built-in default (reset, not disable).
	cfg, found = m.ResolveConfig("acme", "resets")
	require.True(t, found)
	assert.Equal(t, appsetup.DefaultAppSet, cfg.AppSet)
	assert.True(t, cfg.AppSetExplicit)
}

func TestResolveConfig_AppSet_BuiltinDefaultWhenUnset(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/plain
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	cfg, found := m.ResolveConfig("acme", "plain")
	require.True(t, found)
	assert.Equal(t, appsetup.DefaultAppSet, cfg.AppSet)
	assert.False(t, cfg.AppSetExplicit)
}

func TestResolveConfig_AppSet_EmptyForGitLab(t *testing.T) {
	input := `
version: 1
gitlab:
  url: https://gitlab.example.com
  repos:
    - name: acme/service
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	cfg, found := m.ResolveConfig("acme", "service")
	require.True(t, found)
	assert.Equal(t, "", cfg.AppSet)
	assert.False(t, cfg.AppSetExplicit)
}

func TestValidate_AppSet_GitHubValid(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			AppSet:  "org-wide",
			Repos:   []RepoEntry{{Name: "acme/repo", AppSet: "repo-local"}},
		},
	}
	assert.NoError(t, m.Validate())
}

func TestValidate_AppSet_GitHubInvalid(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			AppSet:  "Invalid_AppSet",
			Repos:   []RepoEntry{{Name: "acme/repo"}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "github.app_set")
}

func TestValidate_AppSet_PerRepoInvalid(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/repo", AppSet: "Bad Value"}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "app_set")
}

func TestValidate_AppSet_NoneSentinelSkipsFormatCheck(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			AppSet:  "none",
			Repos:   []RepoEntry{{Name: "acme/repo", AppSet: "none"}},
		},
	}
	assert.NoError(t, m.Validate())
}

func TestValidate_AppSet_RejectedOnGitLabPlatform(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL:    "https://gitlab.example.com",
			AppSet: "org-wide",
			Repos:  []RepoEntry{{Name: "acme/repo"}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gitlab.app_set is not supported")
}

func TestValidate_AppSet_RejectedOnGitLabRepo(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL:   "https://gitlab.example.com",
			Repos: []RepoEntry{{Name: "acme/repo", AppSet: "repo-local"}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "app_set is only supported for GitHub repos")
}

func TestResolveConfig_UnknownRepo(t *testing.T) {
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(validManifest), &m))

	// Repo not listed in manifest; should not be found.
	_, found := m.ResolveConfig("acme", "unknown")
	assert.False(t, found)
}

func TestResolveConfig_MultiOrg(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: org-a/repo
    - name: org-b/repo
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	_, foundA := m.ResolveConfig("org-a", "repo")
	assert.True(t, foundA)

	_, foundB := m.ResolveConfig("org-b", "repo")
	assert.True(t, foundB)
}

func TestResolveConfigForEntry_GlobExpanded(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  fullsend_ref: main
  repos:
    - name: acme/service-*
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	fc.Repos = []forge.Repository{
		{Name: "service-api", FullName: "acme/service-api"},
		{Name: "service-web", FullName: "acme/service-web"},
	}

	ctx := context.Background()
	resolved, err := m.ExpandGlobs(ctx, newTestClientFactory(fc))
	require.NoError(t, err)
	require.Len(t, resolved, 2)

	for _, rr := range resolved {
		cfg := m.ResolveConfigForEntry(rr.Owner, rr.Repo, rr.Forge, rr.Entry)
		assert.Equal(t, "main", cfg.FullsendRef, "platform-level config must apply for %s", rr.Repo)
		assert.Equal(t, "https://mint.example.com", cfg.MintURL)
	}
}

func TestLoadManifest_File(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "repos.yaml")
	err := os.WriteFile(path, []byte(validManifest), 0644)
	require.NoError(t, err)

	m, err := LoadManifest(context.Background(), path)
	require.NoError(t, err)
	assert.Equal(t, 1, m.Version)
	require.NotNil(t, m.GitHub)
	assert.Equal(t, "https://mint.example.com", m.GitHub.MintURL)
	require.Len(t, m.GitHub.Repos, 2)
}

func TestLoadManifest_FileNotFound(t *testing.T) {
	_, err := LoadManifest(context.Background(), "/nonexistent/path/repos.yaml")
	assert.Error(t, err)
	assert.ErrorContains(t, err, "reading manifest file")
}

func TestFetchManifestURL_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/yaml")
		_, _ = w.Write([]byte(validManifest))
	}))
	defer srv.Close()

	data, err := fetchManifestURL(context.Background(), srv.URL, true)
	require.NoError(t, err)

	var m Manifest
	require.NoError(t, yaml.Unmarshal(data, &m))
	assert.Equal(t, 1, m.Version)
	require.NotNil(t, m.GitHub)
	require.Len(t, m.GitHub.Repos, 2)
}

func TestFetchManifestURL_Non200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := fetchManifestURL(context.Background(), srv.URL, true)
	assert.Error(t, err)
	assert.ErrorContains(t, err, "HTTP 404")
}

func TestFetchManifestURL_SSRFBlocked(t *testing.T) {
	_, err := fetchManifestURL(context.Background(), "http://127.0.0.1:9999/steal", false)
	require.Error(t, err)
	assert.ErrorContains(t, err, "blocked")
}

func TestLoadManifest_InvalidYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.yaml")
	err := os.WriteFile(path, []byte("version: [bad: {yaml"), 0644)
	require.NoError(t, err)

	_, err = LoadManifest(context.Background(), path)
	assert.Error(t, err)
	assert.ErrorContains(t, err, "parsing manifest YAML")
}

func TestLoadManifest_LegacyMintKey_Rejected(t *testing.T) {
	// The legacy top-level 'mint:' key was never released externally.
	// Unknown top-level fields are now rejected by KnownFields(true).
	manifest := `
version: 1
mint:
  url: https://mint.example.com
  project: my-project
  region: us-central1
github:
  repos:
    - name: acme/foo
`
	dir := t.TempDir()
	path := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0644))

	_, err := LoadManifest(context.Background(), path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mint")
}

func TestLoadManifest_RejectsUnknownDefaultsField(t *testing.T) {
	manifest := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/repo
defaults:
  fullsend_ref: main
`
	dir := t.TempDir()
	path := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0644))

	_, err := LoadManifest(context.Background(), path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fullsend_ref")
}

func TestLoadManifest_RejectsUnknownGitHubField(t *testing.T) {
	manifest := `
version: 1
github:
  mint_url: https://mint.example.com
  bogus_field: val
  repos:
    - name: acme/repo
`
	dir := t.TempDir()
	path := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0644))

	_, err := LoadManifest(context.Background(), path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bogus_field")
}

func TestLoadManifest_RejectsUnknownGitLabField(t *testing.T) {
	manifest := `
version: 1
gitlab:
  url: https://gitlab.example.com
  bogus_field: val
  repos:
    - name: acme/repo
`
	dir := t.TempDir()
	path := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0644))

	_, err := LoadManifest(context.Background(), path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bogus_field")
}

func TestLoadManifest_RejectsUnknownTopLevelField(t *testing.T) {
	manifest := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/repo
unknown_section: true
`
	dir := t.TempDir()
	path := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0644))

	_, err := LoadManifest(context.Background(), path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown_section")
}

func TestParseManifestBytes_EmptyAndCommentOnlyInput(t *testing.T) {
	// yaml.Decoder.Decode returns io.EOF for empty or comment-only input.
	// parseManifestBytes must treat this as a no-op (matching the old
	// yaml.Unmarshal behavior) so callers can handle
	// empty manifest files as zero-value manifests.
	tests := []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"whitespace only", "   \n\n  "},
		{"comment only", "# this is a comment\n# another comment\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var m Manifest
			err := parseManifestBytes([]byte(tc.input), &m)
			require.NoError(t, err, "parseManifestBytes should treat %q as a no-op", tc.name)
			assert.Equal(t, Manifest{}, m, "manifest should remain zero-value")
		})
	}
}

func TestLoadManifest_HTTPRejected(t *testing.T) {
	_, err := LoadManifest(context.Background(), "http://example.com/repos.yaml")
	assert.Error(t, err)
	assert.ErrorContains(t, err, "insecure http:// not supported")
}

func TestLoadManifest_FTPSchemeNotSupported(t *testing.T) {
	_, err := LoadManifest(context.Background(), "ftp://example.com/repos.yaml")
	assert.Error(t, err)
	assert.ErrorContains(t, err, "reading manifest file")
}

func TestLoadManifest_OversizedResponse(t *testing.T) {
	// Create a server that returns a response larger than maxManifestBytes.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/yaml")
		_, _ = w.Write([]byte(strings.Repeat("x", maxManifestBytes+100)))
	}))
	defer srv.Close()

	ctx := context.Background()
	_, err := fetchManifestURL(ctx, srv.URL, true)
	require.Error(t, err)
	assert.ErrorContains(t, err, "exceeds maximum size")
}

func TestLoadManifest_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return once the client gives up, so srv.Close does not wait
		// out the full delay.
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		_, _ = w.Write([]byte(validManifest))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := fetchManifestURL(ctx, srv.URL, true)
	require.Error(t, err)
}

func TestMarshalRoundTrip(t *testing.T) {
	var original Manifest
	require.NoError(t, yaml.Unmarshal([]byte(validManifest), &original))

	data, err := original.Marshal()
	require.NoError(t, err)

	var roundTripped Manifest
	require.NoError(t, yaml.Unmarshal(data, &roundTripped))

	assert.Equal(t, original.Version, roundTripped.Version)
	assert.Equal(t, original.Defaults, roundTripped.Defaults)
	require.NotNil(t, roundTripped.GitHub)
	assert.Equal(t, original.GitHub.MintURL, roundTripped.GitHub.MintURL)
	assert.Equal(t, original.GitHub.FullsendRef, roundTripped.GitHub.FullsendRef)
	require.Len(t, roundTripped.GitHub.Repos, len(original.GitHub.Repos))
	for i := range original.GitHub.Repos {
		assert.Equal(t, original.GitHub.Repos[i].Name, roundTripped.GitHub.Repos[i].Name)
	}
}

func TestMarshalRoundTrip_WithPerRepoOverride(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/with-override
      fullsend_ref: v2.0.0
    - name: acme/simple
`
	var original Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &original))

	data, err := original.Marshal()
	require.NoError(t, err)

	var roundTripped Manifest
	require.NoError(t, yaml.Unmarshal(data, &roundTripped))

	require.NotNil(t, roundTripped.GitHub)
	require.Len(t, roundTripped.GitHub.Repos, 2)
	assert.Equal(t, "acme/with-override", roundTripped.GitHub.Repos[0].Name)
	assert.Equal(t, "v2.0.0", roundTripped.GitHub.Repos[0].FullsendRef)
	assert.Equal(t, "acme/simple", roundTripped.GitHub.Repos[1].Name)
}

func TestResolveField(t *testing.T) {
	tests := []struct {
		name            string
		perRepo         string
		platformDefault string
		builtin         string
		want            string
	}{
		{
			name:            "per-repo override set",
			perRepo:         "override",
			platformDefault: "fallback",
			builtin:         "builtin",
			want:            "override",
		},
		{
			name:            "none sentinel stops chain",
			perRepo:         NoneSentinel,
			platformDefault: "fallback",
			builtin:         "builtin",
			want:            "",
		},
		{
			name:            "empty per-repo falls to platform default",
			perRepo:         "",
			platformDefault: "fallback",
			builtin:         "builtin",
			want:            "fallback",
		},
		{
			name:            "no platform default falls to builtin",
			perRepo:         "",
			platformDefault: "",
			builtin:         "builtin",
			want:            "builtin",
		},
		{
			name:            "all empty",
			perRepo:         "",
			platformDefault: "",
			builtin:         "",
			want:            "",
		},
		{
			name:            "none sentinel at platform level stops chain",
			perRepo:         "",
			platformDefault: NoneSentinel,
			builtin:         "builtin",
			want:            "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveField(tt.perRepo, tt.platformDefault, tt.builtin)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFetchManifestURL_RedirectToHTTPRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://evil.example.com/steal", http.StatusFound)
	}))
	defer srv.Close()

	_, err := fetchManifestURL(context.Background(), srv.URL, true)
	require.Error(t, err)
	assert.ErrorContains(t, err, "redirect to non-HTTPS URL")
}

func TestLoadManifest_OversizedLocalFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "huge.yaml")
	err := os.WriteFile(path, []byte(strings.Repeat("x", maxManifestBytes+100)), 0644)
	require.NoError(t, err)

	_, err = LoadManifest(context.Background(), path)
	require.Error(t, err)
	assert.ErrorContains(t, err, "exceeds maximum size")
}

func TestExpandGlobs_MultiOrg(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: org-a/*
    - name: org-b/service-*
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	fc := forge.NewFakeClient()
	fc.OrgRepos = map[string][]forge.Repository{
		"org-a": {
			{Name: "app", FullName: "org-a/app"},
			{Name: "lib", FullName: "org-a/lib"},
		},
		"org-b": {
			{Name: "service-api", FullName: "org-b/service-api"},
			{Name: "other", FullName: "org-b/other"},
		},
	}

	ctx := context.Background()
	resolved, err := m.ExpandGlobs(ctx, newTestClientFactory(fc))
	require.NoError(t, err)

	// org-a/* matches app, lib (from org-a).
	// org-b/service-* matches only service-api (from org-b).
	require.Len(t, resolved, 3)

	repoNames := make(map[string]bool)
	for _, rr := range resolved {
		repoNames[rr.Owner+"/"+rr.Repo] = true
	}
	assert.True(t, repoNames["org-a/app"])
	assert.True(t, repoNames["org-a/lib"])
	assert.True(t, repoNames["org-b/service-api"])
	assert.False(t, repoNames["org-b/other"], "other should not match service-*")
}

func TestDistinctForges(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/api
    - name: acme/web
gitlab:
  url: https://gitlab.example.com
  repos:
    - name: gitlab-group/ml
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	forges := m.DistinctForges()
	assert.Equal(t, []string{"github", "gitlab"}, forges)
}

func TestDistinctForges_SingleForge(t *testing.T) {
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(validManifest), &m))

	forges := m.DistinctForges()
	assert.Equal(t, []string{"github"}, forges)
}

func TestUndeclaredSelectors(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			Repos: []RepoEntry{{Name: "acme/api"}, {Name: "widgets/*"}},
		},
		GitLab: &PlatformConfig{
			URL:   "https://gitlab.example.com",
			Repos: []RepoEntry{{Name: "group/sub/project"}},
		},
	}

	undeclared, err := m.UndeclaredSelectors(nil)
	require.NoError(t, err)
	assert.Empty(t, undeclared)

	undeclared, err = m.UndeclaredSelectors([]string{
		"acme/api",          // explicit entry
		"ACME/API",          // case-insensitive
		"widgets/gadget",    // covered by a glob entry
		"group/sub/project", // GitLab nested path
		"acme/*",            // glob: judged against resolved repositories
		"other/*",           // glob: not judged from the manifest alone
		"acme/web",          // not declared
		"nonsense",          // not an owner/repo name
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"acme/web", "nonsense"}, undeclared)

	// Glob selectors are only syntax-checked here.
	_, err = m.UndeclaredSelectors([]string{"acme/["})
	require.Error(t, err, "an invalid glob selector is an error")
}

func TestVendorSelected(t *testing.T) {
	yes, no := true, false
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			Repos: []RepoEntry{{Name: "acme/api"}, {Name: "acme/vendored", Vendor: &yes}},
		},
	}

	got, err := m.VendorSelected([]string{"acme/api"})
	require.NoError(t, err)
	assert.False(t, got)

	got, err = m.VendorSelected([]string{"acme/vendored"})
	require.NoError(t, err)
	assert.True(t, got)

	got, err = m.VendorSelected(nil)
	require.NoError(t, err)
	assert.True(t, got, "an empty filter selects every entry")

	m.Defaults.Vendor = &yes
	m.GitHub.Repos[1].Vendor = &no
	got, err = m.VendorSelected([]string{"acme/api"})
	require.NoError(t, err)
	assert.True(t, got, "defaults.vendor applies to entries without their own value")

	got, err = m.VendorSelected([]string{"acme/vendored"})
	require.NoError(t, err)
	assert.False(t, got, "an entry's vendor: false overrides defaults")

	_, err = m.VendorSelected([]string{"acme/["})
	require.Error(t, err)
}

// A concrete filter name resolves vendoring with explicit-entry and
// first-glob precedence, not through any entry that merely may match.
func TestVendorSelected_Precedence(t *testing.T) {
	yes, no := true, false

	t.Run("explicit entry overrides vendored glob", func(t *testing.T) {
		m := &Manifest{
			Version: 1,
			GitHub: &PlatformConfig{
				Repos: []RepoEntry{
					{Name: "acme/*", Vendor: &yes},
					{Name: "acme/api", Vendor: &no},
				},
			},
		}
		got, err := m.VendorSelected([]string{"acme/api"})
		require.NoError(t, err)
		assert.False(t, got, "explicit vendor: false wins over the vendored glob")

		got, err = m.VendorSelected([]string{"acme/web"})
		require.NoError(t, err)
		assert.True(t, got, "a repo covered only by the vendored glob is vendored")

		got, err = m.VendorSelected([]string{"acme/*"})
		require.NoError(t, err)
		assert.True(t, got, "glob filters stay conservative")
	})

	t.Run("earlier glob shadows later vendored glob", func(t *testing.T) {
		m := &Manifest{
			Version: 1,
			GitHub: &PlatformConfig{
				Repos: []RepoEntry{
					{Name: "acme/*", Vendor: &no},
					{Name: "acme/team-*", Vendor: &yes},
				},
			},
		}
		got, err := m.VendorSelected([]string{"acme/team-a"})
		require.NoError(t, err)
		assert.False(t, got, "the first matching glob decides")

		got, err = m.VendorSelected(nil)
		require.NoError(t, err)
		assert.False(t, got, "a shadowed vendored glob never wins resolution")
	})
}

func TestResolveConfig_MintURLExplicit(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			Repos: []RepoEntry{{Name: "acme/default"}, {Name: "acme/entry", MintURL: "https://entry.example.com"}, {Name: "acme/none", MintURL: NoneSentinel}},
		},
	}
	rc, _ := m.ResolveConfig("acme", "default")
	assert.False(t, rc.MintURLExplicit, "the public-mode default is not an explicit mint_url")
	rc, _ = m.ResolveConfig("acme", "entry")
	assert.True(t, rc.MintURLExplicit)
	rc, _ = m.ResolveConfig("acme", "none")
	assert.False(t, rc.MintURLExplicit, "none clears the value")

	m.GitHub.MintURL = "https://platform.example.com"
	rc, _ = m.ResolveConfig("acme", "default")
	assert.True(t, rc.MintURLExplicit)
}

func TestDistinctForgesFor(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/api"}, {Name: "acme/web"}},
		},
		GitLab: &PlatformConfig{
			URL:   "https://gitlab.example.com",
			Repos: []RepoEntry{{Name: "gallen/integration-service"}, {Name: "acme/ml"}},
		},
	}

	t.Run("empty filter returns both forges", func(t *testing.T) {
		forges, err := m.DistinctForgesFor(nil)
		require.NoError(t, err)
		assert.Equal(t, []string{ForgeGitHub, ForgeGitLab}, forges)

		forges, err = m.DistinctForgesFor([]string{})
		require.NoError(t, err)
		assert.Equal(t, []string{ForgeGitHub, ForgeGitLab}, forges)
	})

	t.Run("gitlab-only filter", func(t *testing.T) {
		forges, err := m.DistinctForgesFor([]string{"gallen/integration-service"})
		require.NoError(t, err)
		assert.Equal(t, []string{ForgeGitLab}, forges)
	})

	t.Run("github-only filter", func(t *testing.T) {
		forges, err := m.DistinctForgesFor([]string{"acme/api"})
		require.NoError(t, err)
		assert.Equal(t, []string{ForgeGitHub}, forges)
	})

	t.Run("filter spanning both forges", func(t *testing.T) {
		forges, err := m.DistinctForgesFor([]string{"acme/api", "gallen/integration-service"})
		require.NoError(t, err)
		assert.Equal(t, []string{ForgeGitHub, ForgeGitLab}, forges)
	})

	t.Run("glob filter matching only github", func(t *testing.T) {
		forges, err := m.DistinctForgesFor([]string{"acme/w*"})
		require.NoError(t, err)
		assert.Equal(t, []string{ForgeGitHub}, forges)
	})

	t.Run("unmatched filter returns empty", func(t *testing.T) {
		forges, err := m.DistinctForgesFor([]string{"missing/repo"})
		require.NoError(t, err)
		assert.Empty(t, forges)
	})

	t.Run("glob manifest entry selected by concrete filter", func(t *testing.T) {
		globManifest := &Manifest{
			Version: 1,
			GitHub: &PlatformConfig{
				MintURL: "https://mint.example.com",
				Repos:   []RepoEntry{{Name: "acme/*"}},
			},
			GitLab: &PlatformConfig{
				URL:   "https://gitlab.example.com",
				Repos: []RepoEntry{{Name: "gallen/integration-service"}},
			},
		}
		forges, err := globManifest.DistinctForgesFor([]string{"acme/api"})
		require.NoError(t, err)
		assert.Equal(t, []string{ForgeGitHub}, forges)
	})

	t.Run("glob manifest entry and glob filter that overlap after expansion", func(t *testing.T) {
		// entry "acme/*" and filter "*/api" don't match as literal
		// pattern strings in either direction, but both can resolve to
		// "acme/api" once expanded against the real repo list.
		// platformEntriesMatchFilter can't expand globs itself, so it
		// must conservatively treat this as a match rather than silently
		// dropping GitHub from the targeted forges.
		globManifest := &Manifest{
			Version: 1,
			GitHub: &PlatformConfig{
				MintURL: "https://mint.example.com",
				Repos:   []RepoEntry{{Name: "acme/*"}},
			},
			GitLab: &PlatformConfig{
				URL:   "https://gitlab.example.com",
				Repos: []RepoEntry{{Name: "gallen/integration-service"}},
			},
		}
		forges, err := globManifest.DistinctForgesFor([]string{"*/api"})
		require.NoError(t, err)
		assert.Equal(t, []string{ForgeGitHub}, forges)
	})
}

func TestValidate_GitHubURL_DefaultsToGitHubCom(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/repo"}},
		},
	}
	require.NoError(t, m.Validate())
	assert.Empty(t, m.GitHub.URL, "Validate must not mutate the receiver")
}

func TestValidate_GitHubURL_ExplicitValue(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			URL:     "https://ghes.example.com",
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/repo"}},
		},
	}
	require.NoError(t, m.Validate())
	assert.Equal(t, "https://ghes.example.com", m.GitHub.URL)
}

func TestValidate_GitHubURL_InvalidURL(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			URL:     "http://insecure.example.com",
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/repo"}},
		},
	}
	err := m.Validate()
	assert.ErrorContains(t, err, "github.url must be a valid HTTPS URL")
}

func TestValidate_GitLabURL_Required(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab:  &PlatformConfig{Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	err := m.Validate()
	assert.ErrorContains(t, err, "gitlab.url is required")
}

func TestValidate_GitLabURL_Valid(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab:  &PlatformConfig{URL: "https://gitlab.cee.redhat.com", Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	require.NoError(t, m.Validate())
}

func TestValidate_GitLabURL_InvalidURL(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab:  &PlatformConfig{URL: "http://insecure.example.com", Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	err := m.Validate()
	assert.ErrorContains(t, err, "gitlab.url must be a valid HTTPS URL")
}

func TestValidate_GitLabURL_NotRequiredWhenNotReferenced(t *testing.T) {
	// GitLab URL is only required when GitLab repos are present.
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/repo"}},
		},
	}
	require.NoError(t, m.Validate())
}

func TestParseManifest_URLFields(t *testing.T) {
	input := `
version: 1
github:
  url: https://ghes.example.com
  mint_url: https://mint.example.com
  repos:
    - name: acme/repo
gitlab:
  url: https://gitlab.cee.redhat.com
  repos:
    - name: acme/other
`
	var m Manifest
	err := yaml.Unmarshal([]byte(input), &m)
	require.NoError(t, err)
	require.NotNil(t, m.GitHub)
	assert.Equal(t, "https://ghes.example.com", m.GitHub.URL)
	require.NotNil(t, m.GitLab)
	assert.Equal(t, "https://gitlab.cee.redhat.com", m.GitLab.URL)
}

func TestMarshalRoundTrip_URLFields(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			URL:     "https://ghes.example.com",
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/repo"}},
		},
		GitLab: &PlatformConfig{
			URL:   "https://gitlab.example.com",
			Repos: []RepoEntry{{Name: "acme/other"}},
		},
	}
	data, err := m.Marshal()
	require.NoError(t, err)

	var roundTripped Manifest
	require.NoError(t, yaml.Unmarshal(data, &roundTripped))
	require.NotNil(t, roundTripped.GitHub)
	assert.Equal(t, "https://ghes.example.com", roundTripped.GitHub.URL)
	require.NotNil(t, roundTripped.GitLab)
	assert.Equal(t, "https://gitlab.example.com", roundTripped.GitLab.URL)
}

func TestValidate_GitHubURL_RejectsPathComponent(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			URL:     "https://ghes.example.com/prefix",
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/repo"}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain a path component")
}

func TestValidate_GitLabURL_RejectsPathComponent(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab:  &PlatformConfig{URL: "https://gitlab.example.com/api/v4", Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain a path component")
}

func TestValidate_GitHubURL_TrailingSlashAccepted(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			URL:     "https://ghes.example.com/",
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/repo"}},
		},
	}
	require.NoError(t, m.Validate())
}

func TestValidate_ForgeURL_RejectsUserinfo(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			URL:     "https://user@ghes.example.com",
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/repo"}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "userinfo")
}

func TestValidate_ForgeURL_RejectsQueryParams(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab:  &PlatformConfig{URL: "https://gitlab.example.com?token=abc", Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "query parameters")
}

func TestValidate_ForgeURL_RejectsFragment(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab:  &PlatformConfig{URL: "https://gitlab.example.com#section", Repos: []RepoEntry{{Name: "acme/repo"}}},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fragment")
}

func TestPlatformFor_GitHub(t *testing.T) {
	m := Manifest{
		GitHub: &PlatformConfig{URL: "https://ghes.example.com"},
	}
	p := m.PlatformFor(ForgeGitHub)
	require.NotNil(t, p)
	assert.Equal(t, "https://ghes.example.com", p.URL)
	assert.Nil(t, m.PlatformFor(ForgeGitLab))
}

func TestPlatformFor_GitLab(t *testing.T) {
	m := Manifest{
		GitLab: &PlatformConfig{URL: "https://gitlab.example.com"},
	}
	p := m.PlatformFor(ForgeGitLab)
	require.NotNil(t, p)
	assert.Equal(t, "https://gitlab.example.com", p.URL)
	assert.Nil(t, m.PlatformFor(ForgeGitHub))
}

func TestEnsurePlatform(t *testing.T) {
	m := Manifest{}
	assert.Nil(t, m.GitHub)

	p := m.EnsurePlatform(ForgeGitHub)
	require.NotNil(t, p)
	assert.NotNil(t, m.GitHub, "EnsurePlatform should create the platform section")

	// Second call returns the same instance.
	p2 := m.EnsurePlatform(ForgeGitHub)
	assert.Equal(t, p, p2)
}

func TestAllRepos(t *testing.T) {
	m := Manifest{
		GitHub: &PlatformConfig{Repos: []RepoEntry{{Name: "acme/gh-repo"}}},
		GitLab: &PlatformConfig{Repos: []RepoEntry{{Name: "acme/gl-repo"}}},
	}
	all := m.AllRepos()
	require.Len(t, all, 2)
	assert.Equal(t, "acme/gh-repo", all[0].Name)
	assert.Equal(t, "acme/gl-repo", all[1].Name)
}

func TestTotalRepoCount(t *testing.T) {
	m := Manifest{
		GitHub: &PlatformConfig{Repos: []RepoEntry{{Name: "a/b"}, {Name: "c/d"}}},
		GitLab: &PlatformConfig{Repos: []RepoEntry{{Name: "e/f"}}},
	}
	assert.Equal(t, 3, m.TotalRepoCount())
}

func TestResolveConfig_PerRepoOverrides(t *testing.T) {
	input := `
version: 1
defaults:
  config:
    allowed_remote_resources:
      - https://default.example.com/
github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: acme/inherits
    - name: acme/overrides
      fullsend_ref: v2.0.0
      mint_url: https://eu-mint.example.com
      config:
        allowed_remote_resources:
          - https://special.example.com/
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	t.Run("inherits_platform_defaults", func(t *testing.T) {
		cfg, found := m.ResolveConfig("acme", "inherits")
		require.True(t, found)
		assert.Equal(t, "https://mint.example.com", cfg.MintURL)
		assert.Equal(t, "v1.0.0", cfg.FullsendRef)
		assert.Contains(t, cfg.Managed.AllowedResources(), "https://default.example.com/")
		assert.NotContains(t, cfg.Managed.AllowedResources(), "https://special.example.com/")
	})

	t.Run("per_repo_override_takes_precedence", func(t *testing.T) {
		cfg, found := m.ResolveConfig("acme", "overrides")
		require.True(t, found)
		assert.Equal(t, "https://eu-mint.example.com", cfg.MintURL)
		assert.Equal(t, "v2.0.0", cfg.FullsendRef)
		// allowed_remote_resources keeps its layered merge rule: a
		// non-empty repository list is unioned with the inherited one.
		assert.Equal(t, "https://special.example.com/", cfg.Managed.AllowedResources()[0])
		assert.Contains(t, cfg.Managed.AllowedResources(), "https://default.example.com/")
	})
}

func TestRepoEntry_PerRepoOverrideFields(t *testing.T) {
	input := `
name: acme/my-repo
fullsend_ref: v2.0.0
mint_url: https://eu-mint.example.com
config:
  allowed_remote_resources:
    - https://special.example.com/
`
	var entry RepoEntry
	err := yaml.Unmarshal([]byte(input), &entry)
	require.NoError(t, err)
	assert.Equal(t, "acme/my-repo", entry.Name)
	assert.Equal(t, "v2.0.0", entry.FullsendRef)
	assert.Equal(t, "https://eu-mint.example.com", entry.MintURL)
	require.True(t, entry.Config.IsSet())
	assert.Equal(t, "https://special.example.com/", entry.Config.Writer().AllowedResources()[0])
}

func TestMarshalRoundTrip_PerRepoOverrides(t *testing.T) {
	m := Manifest{
		Version: 1,
		Defaults: DefaultsConfig{
			Config: mustManagedConfig(t, "allowed_remote_resources:\n  - https://default.example.com/\n"),
		},
		GitHub: &PlatformConfig{
			MintURL:     "https://mint.example.com",
			FullsendRef: "v1.0.0",
			Repos: []RepoEntry{
				{Name: "acme/inherits"},
				{
					Name:        "acme/overrides",
					FullsendRef: "v2.0.0",
					MintURL:     "https://eu-mint.example.com",
					Config:      mustManagedConfig(t, "allowed_remote_resources:\n  - https://special.example.com/\n"),
				},
			},
		},
	}
	data, err := m.Marshal()
	require.NoError(t, err)

	var roundTripped Manifest
	require.NoError(t, yaml.Unmarshal(data, &roundTripped))

	require.NotNil(t, roundTripped.GitHub)
	require.Len(t, roundTripped.GitHub.Repos, 2)
	assert.Equal(t, "acme/inherits", roundTripped.GitHub.Repos[0].Name)

	assert.Equal(t, "acme/overrides", roundTripped.GitHub.Repos[1].Name)
	assert.Equal(t, "v2.0.0", roundTripped.GitHub.Repos[1].FullsendRef)
	assert.Equal(t, "https://eu-mint.example.com", roundTripped.GitHub.Repos[1].MintURL)
	require.True(t, roundTripped.GitHub.Repos[1].Config.IsSet())
	assert.Equal(t, "https://special.example.com/", roundTripped.GitHub.Repos[1].Config.Writer().AllowedResources()[0])
	require.True(t, roundTripped.Defaults.Config.IsSet())
	assert.Equal(t, "https://default.example.com/", roundTripped.Defaults.Config.Writer().AllowedResources()[0])
}

func TestValidate_PerRepoMintURLMustBeHTTPS(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos: []RepoEntry{
				{
					Name:    "acme/api",
					MintURL: "http://insecure.example.com",
				},
			},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "per-repo mint_url must be a valid HTTPS URL")
}

func TestValidate_PerRepoFullsendRefInvalid(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos: []RepoEntry{
				{
					Name:        "acme/api",
					FullsendRef: "v1.0.0; rm -rf /",
				},
			},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "per-repo fullsend_ref")
	assert.Contains(t, err.Error(), "invalid characters")
}

func TestValidate_PerRepoFullsendRefValid(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos: []RepoEntry{
				{
					Name:        "acme/api",
					FullsendRef: "v2.1.0-beta.1",
				},
			},
		},
	}
	err := m.Validate()
	require.NoError(t, err)
}

func TestParseGitLabFullsendRef(t *testing.T) {
	input := `
version: 1
gitlab:
  url: https://gitlab.example.com
  fullsend_ref: v0.34.0
  repos:
    - name: acme/frontend
`
	var m Manifest
	err := yaml.Unmarshal([]byte(input), &m)
	require.NoError(t, err)
	require.NotNil(t, m.GitLab)
	assert.Equal(t, "v0.34.0", m.GitLab.FullsendRef)
}

func TestValidate_GitLabFullsendRefInvalid(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v1.0.0; rm -rf /",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gitlab.fullsend_ref")
	assert.Contains(t, err.Error(), "invalid characters")
}

func TestValidate_GitLabFullsendRefValid(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL:         "https://gitlab.example.com",
			FullsendRef: "v0.34.0",
			Repos:       []RepoEntry{{Name: "acme/api"}},
		},
	}
	err := m.Validate()
	require.NoError(t, err)
}

func TestResolveConfig_GitLabFullsendRef(t *testing.T) {
	input := `
version: 1
gitlab:
  url: https://gitlab.example.com
  fullsend_ref: v0.34.0
  repos:
    - name: acme/frontend
    - name: acme/pinned
      fullsend_ref: v0.33.0
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	t.Run("inherits platform-level ref", func(t *testing.T) {
		cfg, found := m.ResolveConfig("acme", "frontend")
		require.True(t, found)
		assert.Equal(t, "gitlab", cfg.Forge)
		assert.Equal(t, "v0.34.0", cfg.FullsendRef)
	})

	t.Run("per-repo override", func(t *testing.T) {
		cfg, found := m.ResolveConfig("acme", "pinned")
		require.True(t, found)
		assert.Equal(t, "gitlab", cfg.Forge)
		assert.Equal(t, "v0.33.0", cfg.FullsendRef)
	})
}

func TestResolveConfig_GitLabNoFullsendRef(t *testing.T) {
	input := `
version: 1
gitlab:
  url: https://gitlab.example.com
  repos:
    - name: acme/frontend
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	cfg, found := m.ResolveConfig("acme", "frontend")
	require.True(t, found)
	assert.Equal(t, "gitlab", cfg.Forge)
	assert.Equal(t, "", cfg.FullsendRef)
}

func TestResolveConfig_GitLabFullsendRefNoneSentinel(t *testing.T) {
	input := `
version: 1
gitlab:
  url: https://gitlab.example.com
  fullsend_ref: v0.34.0
  repos:
    - name: acme/unpinned
      fullsend_ref: none
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	cfg, found := m.ResolveConfig("acme", "unpinned")
	require.True(t, found)
	assert.Equal(t, "", cfg.FullsendRef, "none sentinel should stop fallback chain")
}

func TestResolveConfig_MintModeDefaults(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/api
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	cfg, found := m.ResolveConfig("acme", "api")
	require.True(t, found)
	assert.Equal(t, MintModePublic, cfg.MintMode)
}

func TestResolveConfig_MintModeForgeLevel(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://private-mint.example.com
  mint_mode: private
  repos:
    - name: acme/api
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	cfg, found := m.ResolveConfig("acme", "api")
	require.True(t, found)
	assert.Equal(t, MintModePrivate, cfg.MintMode)
	assert.Equal(t, "https://private-mint.example.com", cfg.MintURL)
}

func TestResolveConfig_MintModePerRepoOverride(t *testing.T) {
	input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/inherits
    - name: acme/private
      mint_mode: private
      mint_url: https://private-mint.example.com
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))

	t.Run("inherits public default", func(t *testing.T) {
		cfg, found := m.ResolveConfig("acme", "inherits")
		require.True(t, found)
		assert.Equal(t, MintModePublic, cfg.MintMode)
	})

	t.Run("per-repo private override", func(t *testing.T) {
		cfg, found := m.ResolveConfig("acme", "private")
		require.True(t, found)
		assert.Equal(t, MintModePrivate, cfg.MintMode)
		assert.Equal(t, "https://private-mint.example.com", cfg.MintURL)
	})
}

func TestResolveConfig_PublicModeAutoDefaultsURL(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{Repos: []RepoEntry{{Name: "acme/api"}}},
	}
	require.NoError(t, m.Validate())

	cfg, found := m.ResolveConfig("acme", "api")
	require.True(t, found)
	assert.Equal(t, MintModePublic, cfg.MintMode)
	assert.Equal(t, DefaultPublicMintURL, cfg.MintURL)
}

func TestResolveConfig_MintModeNoneSentinelDefaultsToPublic(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			Repos: []RepoEntry{{
				Name:     "acme/api",
				MintMode: NoneSentinel,
			}},
		},
	}
	require.NoError(t, m.Validate())

	cfg, found := m.ResolveConfig("acme", "api")
	require.True(t, found)
	assert.Equal(t, MintModePublic, cfg.MintMode)
	assert.Equal(t, DefaultPublicMintURL, cfg.MintURL)
}

func TestValidate_InvalidForgeLevelMintMode(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub:  &PlatformConfig{MintMode: "hybrid", Repos: []RepoEntry{{Name: "acme/api"}}},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mint_mode")
}

func TestValidate_PerRepoInvalidMintMode(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			Repos: []RepoEntry{{
				Name:     "acme/api",
				MintMode: "hybrid",
			}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "per-repo mint_mode must be")
}

func TestValidate_MintModeOnNonGitHubRepo(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL: "https://gitlab.example.com",
			Repos: []RepoEntry{
				{
					Name:     "acme/api",
					MintMode: "public",
				},
			},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mint_mode is only supported for GitHub repos")
}

func TestValidate_MintURLOnNonGitHubRepo(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL: "https://gitlab.example.com",
			Repos: []RepoEntry{
				{
					Name:    "acme/api",
					MintURL: "https://mint.example.com",
				},
			},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mint_url is only supported for GitHub repos")
}

func TestMarshalRoundTrip_MintMode(t *testing.T) {
	m := Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL:  "https://mint.example.com",
			MintMode: MintModePrivate,
			Repos: []RepoEntry{
				{Name: "acme/inherits"},
				{
					Name:     "acme/custom",
					MintMode: MintModePublic,
				},
			},
		},
	}
	data, err := m.Marshal()
	require.NoError(t, err)

	var roundTripped Manifest
	require.NoError(t, yaml.Unmarshal(data, &roundTripped))

	require.NotNil(t, roundTripped.GitHub)
	assert.Equal(t, MintModePrivate, roundTripped.GitHub.MintMode)
	require.Len(t, roundTripped.GitHub.Repos, 2)
	assert.Equal(t, "", roundTripped.GitHub.Repos[0].MintMode)
	assert.Equal(t, MintModePublic, roundTripped.GitHub.Repos[1].MintMode)
}

func TestIsNumeric(t *testing.T) {
	assert.True(t, IsNumeric("123456789"))
	assert.True(t, IsNumeric("0"))
	assert.False(t, IsNumeric(""))
	assert.False(t, IsNumeric("abc"))
	assert.False(t, IsNumeric("123abc"))
	assert.False(t, IsNumeric("12.34"))
}

func TestIsValidGCPRegion(t *testing.T) {
	assert.True(t, IsValidGCPRegion("us-central1"))
	assert.True(t, IsValidGCPRegion("europe-west4"))
	assert.True(t, IsValidGCPRegion("asia-southeast1"))
	assert.False(t, IsValidGCPRegion(""))
	assert.False(t, IsValidGCPRegion("ab"))
	assert.False(t, IsValidGCPRegion("1us-central"))
	assert.False(t, IsValidGCPRegion("US-CENTRAL1"))
	assert.False(t, IsValidGCPRegion("us central1"))
	assert.False(t, IsValidGCPRegion("us-central-"))
}

func TestIsValidGCPProjectID(t *testing.T) {
	assert.True(t, IsValidGCPProjectID("my-project-123"))
	assert.True(t, IsValidGCPProjectID("abcdef"))
	assert.True(t, IsValidGCPProjectID("a-long-project-name-with-30ch"))
	assert.False(t, IsValidGCPProjectID("short"))
	assert.False(t, IsValidGCPProjectID(""))
	assert.False(t, IsValidGCPProjectID("1starts-with-digit"))
	assert.False(t, IsValidGCPProjectID("HAS-UPPERCASE"))
	assert.False(t, IsValidGCPProjectID("has_underscore"))
	assert.False(t, IsValidGCPProjectID("has spaces"))
	assert.False(t, IsValidGCPProjectID("a-project-id-that-is-way-too-long-for-gcp"))
	assert.False(t, IsValidGCPProjectID("my-project-"))
}

func TestValidate_PerRepoInvalidConfigScheme(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos: []RepoEntry{{
				Name:       "acme/app",
				ConfigBase: ConfigBase{Source: "ftp://example.com/preset.yaml"},
			}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported URL scheme")
}

func TestValidate_InvalidHTTPSConfigURL(t *testing.T) {
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{ConfigBase: ConfigBase{Source: "https://"}},
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/app"}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a valid HTTPS URL")
}

func TestValidate_InvalidConfigHashHex(t *testing.T) {
	m := &Manifest{
		Version: 1,
		Defaults: DefaultsConfig{
			ConfigBase: ConfigBase{
				Source: "https://example.com/preset.yaml",
				SHA256: strings.Repeat("g", 64),
			},
		},
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos:   []RepoEntry{{Name: "acme/app"}},
		},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not valid hex")
}

func TestValidate_ConfigHashWithoutSource(t *testing.T) {
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{ConfigBase: ConfigBase{SHA256: strings.Repeat("a", 64)}},
		GitHub:   &PlatformConfig{Repos: []RepoEntry{{Name: "acme/app"}}},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "defaults.config_base.sha256 is set without defaults.config_base.source")
}

func TestValidate_PerRepoConfigHashWithoutSource(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{Repos: []RepoEntry{{
			Name:       "acme/app",
			ConfigBase: ConfigBase{SHA256: strings.Repeat("a", 64)},
		}}},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config_base.sha256 is set but no config_base.source is declared")
}

func TestValidate_ConfigHashWithDisabledSource(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{Repos: []RepoEntry{{
			Name:       "acme/app",
			ConfigBase: ConfigBase{Source: NoneSentinel, SHA256: strings.Repeat("a", 64)},
		}}},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config_base.sha256 is set but config_base.source is")
}

func TestValidate_InvalidConfigScheme(t *testing.T) {
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{ConfigBase: ConfigBase{Source: "http://example.com/preset.yaml"}},
		GitHub:   &PlatformConfig{Repos: []RepoEntry{{Name: "acme/app"}}},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported URL scheme")
}

func TestValidate_InvalidConfigHashLength(t *testing.T) {
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{ConfigBase: ConfigBase{Source: "https://example.com/preset.yaml", SHA256: "abc"}},
		GitHub:   &PlatformConfig{Repos: []RepoEntry{{Name: "acme/app"}}},
	}
	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "64-character")
}

func TestValidate_HTTPSConfigAccepted(t *testing.T) {
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{ConfigBase: ConfigBase{Source: "https://example.com/preset.yaml"}},
		GitHub:   &PlatformConfig{Repos: []RepoEntry{{Name: "acme/app"}}},
	}
	require.NoError(t, m.Validate())
}

func TestLoadManifest_LegacyConfigFieldsRejected(t *testing.T) {
	// The legacy string form of defaults.config (a preset URL before
	// config_base) is now a typed overlay mapping, so a URL scalar is
	// rejected as the wrong shape. The retired config_hash key is covered
	// by TestLoadManifest_LegacyConfigHashStillUnknown.
	input := `
version: 1
defaults:
  config: https://example.com/preset.yaml
github:
  repos:
    - name: acme/app
`
	dir := t.TempDir()
	p := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(p, []byte(input), 0o644))
	_, err := LoadManifest(context.Background(), p)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be a YAML mapping")
}

func TestParseManifest_ConfigFieldsRoundTrip(t *testing.T) {
	input := `
version: 1
defaults:
  config_base:
    source: https://example.com/preset.yaml
    sha256: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
github:
  repos:
    - name: acme/app
      config_base:
        source: /tmp/override.yaml
        sha256: none
`
	var m Manifest
	require.NoError(t, yaml.Unmarshal([]byte(input), &m))
	assert.Equal(t, "https://example.com/preset.yaml", m.Defaults.ConfigBase.Source)
	assert.Equal(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", m.Defaults.ConfigBase.SHA256)
	assert.Equal(t, "/tmp/override.yaml", m.GitHub.Repos[0].ConfigBase.Source)
	assert.Equal(t, NoneSentinel, m.GitHub.Repos[0].ConfigBase.SHA256)
}

func TestValidate_RemoteManifestRejectsLocalConfigSource(t *testing.T) {
	m := &Manifest{
		Version:      1,
		sourceRemote: true,
		Defaults:     DefaultsConfig{ConfigBase: ConfigBase{Source: "preset.yaml"}},
		GitHub:       &PlatformConfig{Repos: []RepoEntry{{Name: "acme/app"}}},
	}

	err := m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "remote manifests must use HTTPS config_base sources")
}

func TestValidate_LocalConfigSourceIsContainedAndResolvedRelativeToManifest(t *testing.T) {
	base := t.TempDir()
	m := &Manifest{
		Version:   1,
		sourceDir: base,
		Defaults:  DefaultsConfig{ConfigBase: ConfigBase{Source: "presets/base.yaml"}},
		GitHub:    &PlatformConfig{Repos: []RepoEntry{{Name: "acme/app"}}},
	}
	require.NoError(t, m.Validate())
	// The user-facing Source field must stay the relative path the
	// operator wrote so a subsequent marshal (e.g. RemoveFromManifest,
	// WriteManifest) round-trips it unchanged; only the internal
	// fetch-time source is resolved to an absolute, manifest-relative path.
	assert.Equal(t, "presets/base.yaml", m.Defaults.ConfigBase.Source)
	// Validate resolves against the symlink-canonicalized manifest directory
	// (on macOS t.TempDir() lives under /var -> /private/var), so compare
	// against the canonical form of base.
	canonicalBase, err := filepath.EvalSymlinks(base)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(canonicalBase, "presets/base.yaml"), m.Defaults.ConfigBase.configSource())

	escaping := &Manifest{
		Version:   1,
		sourceDir: base,
		Defaults:  DefaultsConfig{ConfigBase: ConfigBase{Source: "../outside.yaml"}},
		GitHub:    &PlatformConfig{Repos: []RepoEntry{{Name: "acme/app"}}},
	}
	err = escaping.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "escapes manifest directory")

	outside := filepath.Join(t.TempDir(), "outside.yaml")
	require.NoError(t, os.WriteFile(outside, []byte("version: \"1\"\n"), 0o644))
	link := filepath.Join(base, "linked.yaml")
	require.NoError(t, os.Symlink(outside, link))
	symlinked := &Manifest{
		Version:   1,
		sourceDir: base,
		Defaults:  DefaultsConfig{ConfigBase: ConfigBase{Source: "linked.yaml"}},
		GitHub:    &PlatformConfig{Repos: []RepoEntry{{Name: "acme/app"}}},
	}
	err = symlinked.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "escapes manifest directory")
}

func TestManifest_RuntimeResolvesAndValidates(t *testing.T) {
	t.Parallel()
	m := &Manifest{
		Version:  1,
		Defaults: DefaultsConfig{Config: mustManagedConfig(t, "runtime: pi\n")},
		GitHub: &PlatformConfig{Repos: []RepoEntry{
			{Name: "acme/a"},
			{Name: "acme/b", Config: mustManagedConfig(t, "runtime: claude\n")},
		}},
	}
	require.NoError(t, m.Validate())

	rc, ok := m.ResolveConfig("acme", "a")
	require.True(t, ok)
	assert.Equal(t, "pi", rc.Runtime, "entry inherits defaults.config.runtime")
	assert.Equal(t, "pi", rc.Managed.ConfigRuntime())
	rc, _ = m.ResolveConfig("acme", "b")
	assert.Equal(t, "claude", rc.Runtime, "entry config overrides the default")

	none := &Manifest{Version: 1, GitHub: &PlatformConfig{Repos: []RepoEntry{{Name: "acme/c"}}}}
	rc, _ = none.ResolveConfig("acme", "c")
	assert.Equal(t, "", rc.Runtime, "no layer declares runtime: preset or code default")

	opencode := &Manifest{Version: 1, Defaults: DefaultsConfig{Config: mustManagedConfig(t, "runtime: opencode\n")}}
	require.NoError(t, opencode.Validate())

	bad := &Manifest{Version: 1, GitHub: &PlatformConfig{Repos: []RepoEntry{{Name: "acme/x", Config: mustManagedConfig(t, "runtime: nope\n")}}}}
	err := bad.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "github.repos[acme/x].config")
	assert.Contains(t, err.Error(), `invalid runtime "nope"`)
}

func TestResolveBoolField(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }

	t.Run("per_repo_true_overrides_default_false", func(t *testing.T) {
		got := resolveBoolField(boolPtr(true), boolPtr(false), false)
		assert.True(t, got)
	})
	t.Run("per_repo_false_overrides_default_true", func(t *testing.T) {
		got := resolveBoolField(boolPtr(false), boolPtr(true), true)
		assert.False(t, got)
	})
	t.Run("nil_per_repo_inherits_default_true", func(t *testing.T) {
		got := resolveBoolField(nil, boolPtr(true), false)
		assert.True(t, got)
	})
	t.Run("nil_per_repo_inherits_default_false", func(t *testing.T) {
		got := resolveBoolField(nil, boolPtr(false), true)
		assert.False(t, got)
	})
	t.Run("all_nil_returns_builtin_default", func(t *testing.T) {
		got := resolveBoolField(nil, nil, true)
		assert.True(t, got)
		got = resolveBoolField(nil, nil, false)
		assert.False(t, got)
	})
}

func TestResolveConfig_VendorField(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }

	t.Run("defaults_vendor_true_inherited", func(t *testing.T) {
		input := `
version: 1
defaults:
  vendor: true
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/app
`
		var m Manifest
		require.NoError(t, yaml.Unmarshal([]byte(input), &m))

		cfg, found := m.ResolveConfig("acme", "app")
		require.True(t, found)
		assert.True(t, cfg.Vendor)
	})

	t.Run("per_repo_vendor_overrides_default", func(t *testing.T) {
		m := Manifest{
			Version:  1,
			Defaults: DefaultsConfig{Vendor: boolPtr(true)},
			GitHub: &PlatformConfig{
				MintURL: "https://mint.example.com",
				Repos: []RepoEntry{
					{Name: "acme/vendored"},
					{Name: "acme/not-vendored", Vendor: boolPtr(false)},
				},
			},
		}

		cfg, found := m.ResolveConfig("acme", "vendored")
		require.True(t, found)
		assert.True(t, cfg.Vendor, "inherits defaults.vendor=true")

		cfg, found = m.ResolveConfig("acme", "not-vendored")
		require.True(t, found)
		assert.False(t, cfg.Vendor, "per-repo vendor=false overrides default")
	})

	t.Run("no_vendor_defaults_to_false", func(t *testing.T) {
		input := `
version: 1
github:
  mint_url: https://mint.example.com
  repos:
    - name: acme/app
`
		var m Manifest
		require.NoError(t, yaml.Unmarshal([]byte(input), &m))

		cfg, found := m.ResolveConfig("acme", "app")
		require.True(t, found)
		assert.False(t, cfg.Vendor, "default vendor is false when unset")
	})

	t.Run("vendor_yaml_roundtrip", func(t *testing.T) {
		m := Manifest{
			Version:  1,
			Defaults: DefaultsConfig{Vendor: boolPtr(true)},
			GitHub: &PlatformConfig{
				MintURL: "https://mint.example.com",
				Repos: []RepoEntry{
					{Name: "acme/a"},
					{Name: "acme/b", Vendor: boolPtr(false)},
				},
			},
		}
		data, err := m.Marshal()
		require.NoError(t, err)

		var roundTripped Manifest
		require.NoError(t, yaml.Unmarshal(data, &roundTripped))
		require.NotNil(t, roundTripped.Defaults.Vendor)
		assert.True(t, *roundTripped.Defaults.Vendor)

		require.Nil(t, roundTripped.GitHub.Repos[0].Vendor, "omitempty omits nil vendor")
		require.NotNil(t, roundTripped.GitHub.Repos[1].Vendor)
		assert.False(t, *roundTripped.GitHub.Repos[1].Vendor)
	})
}

func TestParseManifest_DeprecatedRunnerTagsAlias(t *testing.T) {
	input := []byte(`version: 1
gitlab:
  url: https://gitlab.example.com
  runner_tags:
    - fullsend-agent
  repos: []
`)
	var m Manifest
	require.NoError(t, parseManifestBytes(input, &m))
	require.NotNil(t, m.GitLab)
	assert.Equal(t, []string{"fullsend-agent"}, m.GitLab.AgentRunnerTags,
		"runner_tags alias must populate agent_runner_tags")
	assert.Nil(t, m.GitLab.DeprecatedRunnerTags)
	assert.Equal(t, []string{"fullsend-agent"}, gitlabAgentRunnerTags(&m))
	assert.Empty(t, m.GitLab.ControlRunnerTags,
		"runner_tags alias must not populate the ControlRunnerTags field directly")
	assert.Empty(t, gitlabControlRunnerTags(&m),
		"unset control_runner_tags must not inherit the migrated agent_runner_tags")
}

func TestGitLabControlRunnerTags_UnsetDoesNotInheritAgentTags(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL:             "https://gitlab.example.com",
			AgentRunnerTags: []string{"fullsend-agent"},
			Repos:           []RepoEntry{{Name: "acme/repo"}},
		},
	}
	assert.Equal(t, []string{"fullsend-agent"}, gitlabAgentRunnerTags(m))
	assert.Empty(t, gitlabControlRunnerTags(m),
		"unset control_runner_tags must not inherit agent_runner_tags (independent fields, no cross-fallback)")
	assert.Equal(t, "[]", scaffold.FormatRunnerTags(gitlabControlRunnerTags(m)),
		"unset control_runner_tags renders tags: [], not the agent tags")
}

func TestGitLabAgentRunnerTags_UnsetRendersEmpty(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL:   "https://gitlab.example.com",
			Repos: []RepoEntry{{Name: "acme/repo"}},
		},
	}
	assert.Nil(t, gitlabAgentRunnerTags(m))
	assert.Equal(t, "[]", scaffold.FormatRunnerTags(gitlabAgentRunnerTags(m)),
		"unset agent_runner_tags renders tags: []")
}

func TestParseManifest_AgentRunnerTagsWinsOverDeprecated(t *testing.T) {
	input := []byte(`version: 1
gitlab:
  url: https://gitlab.example.com
  agent_runner_tags:
    - agent-fleet
  runner_tags:
    - old-fleet
  repos: []
`)
	var m Manifest
	require.NoError(t, parseManifestBytes(input, &m))
	require.NotNil(t, m.GitLab)
	assert.Equal(t, []string{"agent-fleet"}, m.GitLab.AgentRunnerTags)
	assert.Nil(t, m.GitLab.DeprecatedRunnerTags)
}

func TestParseManifest_ControlRunnerTagsIndependentOfAgentTags(t *testing.T) {
	input := []byte(`version: 1
gitlab:
  url: https://gitlab.example.com
  agent_runner_tags:
    - agent-fleet
  control_runner_tags:
    - api-fleet
  repos: []
`)
	var m Manifest
	require.NoError(t, parseManifestBytes(input, &m))
	require.NotNil(t, m.GitLab)
	assert.Equal(t, []string{"agent-fleet"}, gitlabAgentRunnerTags(&m))
	assert.Equal(t, []string{"api-fleet"}, gitlabControlRunnerTags(&m))
}

func TestParseManifest_ControlRunnerVariables(t *testing.T) {
	input := []byte(`version: 1
gitlab:
  url: https://gitlab.example.com
  control_runner_tags:
    - api-fleet
  control_runner_variables:
    KUBERNETES_CPU_REQUEST: 0.5
    KUBERNETES_CPU_LIMIT: 1
    KUBERNETES_MEMORY_REQUEST: "1Gi"
  repos: []
`)
	var m Manifest
	require.NoError(t, parseManifestBytes(input, &m))
	require.NoError(t, m.Validate())
	assert.Equal(t, map[string]string{
		"KUBERNETES_CPU_REQUEST":    "0.5",
		"KUBERNETES_CPU_LIMIT":      "1",
		"KUBERNETES_MEMORY_REQUEST": "1Gi",
	}, gitlabControlRunnerVariables(&m), "scalar values are read as strings")

	assert.Nil(t, gitlabControlRunnerVariables(nil))
	assert.Nil(t, gitlabControlRunnerVariables(&Manifest{}))
}

func TestParseManifest_ControlRunnerVariablesRejectsNonScalarValues(t *testing.T) {
	input := []byte(`version: 1
gitlab:
  url: https://gitlab.example.com
  control_runner_variables:
    KUBERNETES_CPU_REQUEST: [1, 2]
  repos: []
`)
	var m Manifest
	require.Error(t, parseManifestBytes(input, &m))
}

func TestValidate_ControlRunnerVariables(t *testing.T) {
	tests := []struct {
		name string
		vars map[string]string
		want string
	}{
		{"template variable", map[string]string{"FULLSEND_FORGE": "github"},
			"gitlab.control_runner_variables.FULLSEND_FORGE would override the FULLSEND_FORGE variable that .gitlab/ci/fullsend-poll.yml already sets"},
		{"invalid name", map[string]string{"NOT-VALID": "1"}, `"NOT-VALID" is not a valid GitLab CI/CD variable name`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := Manifest{Version: 1, GitLab: &PlatformConfig{
				URL:                    "https://gitlab.example.com",
				ControlRunnerVariables: tt.vars,
			}}
			err := m.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestMarshal_DropsDeprecatedRunnerTags(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL:                  "https://gitlab.example.com",
			DeprecatedRunnerTags: []string{"fullsend-agent"},
			Repos:                []RepoEntry{{Name: "acme/repo"}},
		},
	}
	data, err := m.Marshal()
	require.NoError(t, err)
	assert.Contains(t, string(data), "agent_runner_tags:")
	assert.NotRegexp(t, `(?m)^\s*runner_tags:`, string(data),
		"deprecated runner_tags key must not be marshaled")
	assert.Contains(t, string(data), "fullsend-agent")
}

func TestMarshal_DoesNotMutateReceiver(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitLab: &PlatformConfig{
			URL:                  "https://gitlab.example.com",
			DeprecatedRunnerTags: []string{"fullsend-agent"},
			Repos:                []RepoEntry{{Name: "acme/repo"}},
		},
	}

	_, err := m.Marshal()
	require.NoError(t, err)

	require.NotNil(t, m.GitLab)
	assert.Equal(t, []string{"fullsend-agent"}, m.GitLab.DeprecatedRunnerTags,
		"Marshal must not clear the caller's DeprecatedRunnerTags")
	assert.Empty(t, m.GitLab.AgentRunnerTags,
		"Marshal must not migrate the caller's AgentRunnerTags in place")

	_, err = MarshalWithHeader(m)
	require.NoError(t, err)
	assert.Equal(t, []string{"fullsend-agent"}, m.GitLab.DeprecatedRunnerTags,
		"MarshalWithHeader must not clear the caller's DeprecatedRunnerTags")
	assert.Empty(t, m.GitLab.AgentRunnerTags,
		"MarshalWithHeader must not migrate the caller's AgentRunnerTags in place")
}

func TestLoadManifest_GitHubRunnerTags_RejectedByOperatorKey(t *testing.T) {
	// github.runner_tags is never a legitimate key (runner_tags is a
	// GitLab-only alias), but parsing must not silently migrate it onto
	// agent_runner_tags before Validate runs — the error must name the
	// key the operator actually wrote.
	manifest := `
version: 1
github:
  runner_tags:
    - some-tag
  repos:
    - name: acme/repo
`
	dir := t.TempDir()
	path := filepath.Join(dir, "repos.yaml")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0644))

	m, err := LoadManifest(context.Background(), path)
	require.NoError(t, err)

	err = m.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "github.runner_tags is not supported")
	assert.NotContains(t, err.Error(), "agent_runner_tags")
}

func TestValidate_GitHubRejectsRunnerTagFields(t *testing.T) {
	tests := []struct {
		name string
		cfg  PlatformConfig
		want string
	}{
		{
			name: "agent_runner_tags",
			cfg:  PlatformConfig{AgentRunnerTags: []string{"x"}, Repos: []RepoEntry{{Name: "acme/repo"}}},
			want: "github.agent_runner_tags is not supported",
		},
		{
			name: "control_runner_tags",
			cfg:  PlatformConfig{ControlRunnerTags: []string{"x"}, Repos: []RepoEntry{{Name: "acme/repo"}}},
			want: "github.control_runner_tags is not supported",
		},
		{
			name: "control_runner_variables",
			cfg:  PlatformConfig{ControlRunnerVariables: map[string]string{"KUBERNETES_CPU_REQUEST": "1"}, Repos: []RepoEntry{{Name: "acme/repo"}}},
			want: "github.control_runner_variables is not supported",
		},
		{
			name: "runner_tags",
			cfg:  PlatformConfig{DeprecatedRunnerTags: []string{"x"}, Repos: []RepoEntry{{Name: "acme/repo"}}},
			want: "github.runner_tags is not supported",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			m := Manifest{Version: 1, GitHub: &cfg}
			err := m.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestGitLabControlRunnerTags_NilManifest(t *testing.T) {
	assert.Nil(t, gitlabAgentRunnerTags(nil))
	assert.Nil(t, gitlabControlRunnerTags(nil))
	assert.Nil(t, gitlabAgentRunnerTags(&Manifest{}))
	assert.Nil(t, gitlabControlRunnerTags(&Manifest{}))
	migrateDeprecatedRunnerTags(nil)
}

func TestMarshalWithHeader(t *testing.T) {
	m := &Manifest{
		Version: 1,
		GitHub: &PlatformConfig{
			MintURL: "https://mint.example.com",
			Repos: []RepoEntry{
				{Name: "acme/api"},
			},
		},
	}

	data, err := MarshalWithHeader(m)
	require.NoError(t, err)

	s := string(data)
	assert.Contains(t, s, "# Generated by fullsend on")
	assert.Contains(t, s, "# Review and adjust before running fullsend repos install.")
	assert.Contains(t, s, "version: 1")
	assert.Contains(t, s, "acme/api")
}

// LoadedBytes is the content LoadManifest parsed, which install compares
// with the file before it writes repos.yaml, and nil for a manifest built in
// memory.
func TestManifest_LoadedBytes(t *testing.T) {
	input := "version: 1\ngithub:\n  repos:\n    - name: acme/repo\n"
	p := filepath.Join(t.TempDir(), "repos.yaml")
	require.NoError(t, os.WriteFile(p, []byte(input), 0o644))
	m, err := LoadManifest(context.Background(), p)
	require.NoError(t, err)
	assert.Equal(t, input, string(m.LoadedBytes()))
	assert.Nil(t, (&Manifest{}).LoadedBytes())
}
