package repos

import (
	"context"
	"errors"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/preset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rateLimitedError is a forge error that reports a rate limit, as
// github.APIError does for an exhausted quota.
type rateLimitedError struct{}

func (rateLimitedError) Error() string       { return "rate limit: remaining=0/60" }
func (rateLimitedError) IsRateLimited() bool { return true }

// upstreamRequestRecorder records the GetRepo calls made on an upstream
// client and whether every upstream read declined to wait out rate limits.
type upstreamRequestRecorder struct {
	forge.Client
	getRepo    int
	reads      int
	waitedRead bool
}

func (c *upstreamRequestRecorder) record(ctx context.Context) {
	c.reads++
	if !forge.RateLimitWaitDisabled(ctx) {
		c.waitedRead = true
	}
}

func (c *upstreamRequestRecorder) GetRef(ctx context.Context, owner, repo, ref string) (string, error) {
	c.record(ctx)
	return c.Client.GetRef(ctx, owner, repo, ref)
}

func (c *upstreamRequestRecorder) GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	c.record(ctx)
	return c.Client.GetFileContentAtRef(ctx, owner, repo, path, ref)
}

func (c *upstreamRequestRecorder) CompareCommits(ctx context.Context, owner, repo, base, head string) (string, error) {
	c.record(ctx)
	return c.Client.CompareCommits(ctx, owner, repo, base, head)
}

func (c *upstreamRequestRecorder) GetRepo(ctx context.Context, owner, repo string) (*forge.Repository, error) {
	c.getRepo++
	c.record(ctx)
	return c.Client.GetRepo(ctx, owner, repo)
}

// anonymousUpstreamFactory is a perForgeClientFactory that also builds an
// anonymous upstream client, counting how often it is asked for one.
type anonymousUpstreamFactory struct {
	perForgeClientFactory
	anonymous forge.Client
	built     int
}

func (f *anonymousUpstreamFactory) AnonymousUpstreamClient() forge.Client {
	f.built++
	return f.anonymous
}

// anonymousSchemaClient returns schemaTestClient with main declaring the
// current schema and fullsend-ai/fullsend readable.
func anonymousSchemaClient() *forge.FakeClient {
	fc := schemaTestClient()
	fc.Refs[shimOwner+"/"+shimRepo+"/heads/main"] = schemaTestCurrentSHA
	fc.FileContentsRef[schemaDeclKey(schemaTestCurrentSHA)] = []byte("4\n")
	fc.Repos = []forge.Repository{{FullName: shimOwner + "/" + shimRepo, Name: shimRepo}}
	return fc
}

func TestResolveManagedConfigSchema_Anonymous(t *testing.T) {
	ctx := context.Background()

	t.Run("canonical repository resolves", func(t *testing.T) {
		rec := &upstreamRequestRecorder{Client: anonymousSchemaClient()}
		s := resolveManagedConfigSchema(ctx, "main", "abc", "v1.0.0", NewAnonymousRefResolver(rec))
		assert.Equal(t, managedConfigSchema{Ref: "main", Version: config.ManagedConfigSchemaVersion}, s)
		assert.Zero(t, rec.getRepo, "a successful lookup makes no repository read")
		assert.Positive(t, rec.reads)
		assert.False(t, rec.waitedRead, "anonymous reads must not wait out a rate limit")
	})

	t.Run("public fork resolves", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContentsAnyRef = nil
		fc.Refs["someone/fullsend/heads/main"] = schemaTestCurrentSHA
		fc.FileContentsRef["someone/fullsend/"+config.ManagedConfigSchemaDeclarationPath+"@"+schemaTestCurrentSHA] = []byte("3\n")
		resolver := NewAnonymousRefResolver(fc).ForRepo("someone/fullsend")
		require.True(t, resolver.anonymous, "ForRepo keeps the resolver anonymous")
		s := resolveManagedConfigSchema(ctx, "main", "abc", "v1.0.0", resolver)
		assert.Equal(t, managedConfigSchema{Ref: "main", Version: config.ManagedConfigSchemaAgentHarness}, s)
	})

	t.Run("private fork is not readable without credentials", func(t *testing.T) {
		resolver := NewAnonymousRefResolver(anonymousSchemaClient()).ForRepo("someone/private")
		s := resolveManagedConfigSchema(ctx, "main", "abc", "v1.0.0", resolver)
		assert.Contains(t, s.Unknown, "someone/private is not readable without credentials")
		assert.Contains(t, s.Unknown, "GH_TOKEN")
		assert.Empty(t, s.Release, "a fork's release tag does not skip the lookup")
		err := s.unknownError()
		require.Error(t, err)
		assert.Contains(t, err.Error(), preset.OverlayPath+" was left unchanged")
		assert.NotContains(t, err.Error(), "set it to this fullsend's release")
	})

	t.Run("readable repository without the ref", func(t *testing.T) {
		rec := &upstreamRequestRecorder{Client: anonymousSchemaClient()}
		s := resolveManagedConfigSchema(ctx, "no-such-branch", "abc", "v1.0.0", NewAnonymousRefResolver(rec))
		assert.Contains(t, s.Unknown, "the ref cannot be resolved or compared on fullsend-ai/fullsend")
		assert.Equal(t, 1, rec.getRepo, "the failure is told apart with one repository read")
		assert.Equal(t, "v1.0.0", s.Release)
	})

	rateLimited := map[string]func(fc *forge.FakeClient){
		"declaration read": func(fc *forge.FakeClient) {
			fc.Errors = map[string]error{"GetRef": rateLimitedError{}, "GetFileContentAtRef": rateLimitedError{}}
		},
		"repository read": func(fc *forge.FakeClient) {
			fc.FileContentsRef = map[string][]byte{}
			fc.Errors = map[string]error{"GetRepo": rateLimitedError{}}
		},
	}
	for name, setup := range rateLimited {
		t.Run("rate limited on "+name, func(t *testing.T) {
			fc := anonymousSchemaClient()
			setup(fc)
			s := resolveManagedConfigSchema(ctx, "main", "abc", "v1.0.0", NewAnonymousRefResolver(fc))
			assert.Contains(t, s.Unknown, "GitHub rate-limited the unauthenticated lookup on fullsend-ai/fullsend")
			assert.Contains(t, s.Unknown, "remaining=0/60")
			assert.NotContains(t, s.Unknown, "cannot be resolved or compared")
		})
	}

	t.Run("other repository read errors keep the ref wording", func(t *testing.T) {
		fc := anonymousSchemaClient()
		fc.Errors = map[string]error{"GetRepo": errors.New("connection reset")}
		s := resolveManagedConfigSchema(ctx, "no-such-branch", "", "", NewAnonymousRefResolver(fc))
		assert.Contains(t, s.Unknown, "cannot be resolved or compared")
	})

	t.Run("authenticated resolver makes no repository read", func(t *testing.T) {
		fc := anonymousSchemaClient()
		rec := &upstreamRequestRecorder{Client: fc}
		s := resolveManagedConfigSchema(ctx, "no-such-branch", "", "", NewRefResolver(rec))
		assert.Contains(t, s.Unknown, "cannot be resolved or compared")
		assert.Zero(t, rec.getRepo)
		assert.True(t, rec.waitedRead, "authenticated reads keep waiting out rate limits")

		fc.Errors = map[string]error{"GetFileContentAtRef": rateLimitedError{}}
		s = resolveManagedConfigSchema(ctx, "main", "", "", NewRefResolver(rec))
		assert.Contains(t, s.Unknown, "reading "+config.ManagedConfigSchemaDeclarationPath)
	})
}

func TestManagedConfigSchemaUnknownError(t *testing.T) {
	err := managedConfigSchema{Ref: "main", Unknown: "why", Release: "v1.0.0"}.unknownError()
	require.Error(t, err)
	for _, want := range []string{
		`configuration schema of fullsend_ref "main" is unknown: why`,
		preset.OverlayPath + " was left unchanged",
		`unset fullsend_ref or set it to this fullsend's release "v1.0.0"`,
		"remove tracker, create_issues, agents harness: blocks and entity-source settings",
	} {
		assert.Contains(t, err.Error(), want)
	}

	// Without a release tag (a fork, or a development build), unsetting
	// the pin is the way to follow the running release.
	err = managedConfigSchema{Ref: "main", Unknown: "why"}.unknownError()
	assert.Contains(t, err.Error(), "unset fullsend_ref, or remove")

	// The no-client reason names the GitHub credential sources.
	s := resolveManagedConfigSchema(context.Background(), "main", "abc", "v1.0.0", nil)
	assert.Contains(t, s.Unknown, "requires an upstream GitHub client")
	assert.Contains(t, s.Unknown, "GH_TOKEN")
	assert.Equal(t, "v1.0.0", s.Release)

	// The release ref names the release when there is no tag.
	s = resolveManagedConfigSchema(context.Background(), "main", "abc", "", nil)
	assert.Equal(t, "abc", s.Release)
}

func TestUpstreamRefResolver(t *testing.T) {
	authenticated := NewRefResolver(forge.NewFakeClient())
	factory := &anonymousUpstreamFactory{anonymous: forge.NewFakeClient()}

	assert.Same(t, authenticated, upstreamRefResolver(factory, authenticated))
	assert.Zero(t, factory.built, "a GitHub client makes the anonymous client unnecessary")

	anon := upstreamRefResolver(factory, nil)
	require.NotNil(t, anon)
	assert.True(t, anon.anonymous)
	assert.Equal(t, shimOwner+"/"+shimRepo, anon.Repo())
	// Repositories sharing a workflow repository share the resolver and
	// its per-ref cache.
	assert.Same(t, anon.ForRepo("someone/fullsend"), anon.ForRepo("someone/fullsend"))

	assert.Nil(t, upstreamRefResolver(&anonymousUpstreamFactory{}, nil), "no anonymous client")
	assert.Nil(t, upstreamRefResolver(newTestClientFactory(forge.NewFakeClient()), nil), "factory without anonymous clients")
}

// A GitLab-only status (no GitHub client) on a pinned fullsend_ref with a
// schema-dependent managed configuration resolves the schema anonymously
// instead of reporting it unknown (#10512).
func TestStatus_GitLabOnlyPinResolvesSchemaAnonymously(t *testing.T) {
	const overlay = "agents:\n  - name: review\n    harness:\n      timeout_minutes: 30\n"
	run := func(t *testing.T, upstream *forge.FakeClient) RepoStatus {
		t.Helper()
		fc := newFakeClientWithRepo()
		fc.FileContents["acme/widgets/"+preset.OverlayPath] = []byte(overlay)
		m := &Manifest{Version: 1, Defaults: testInferenceDefaults(), GitLab: &PlatformConfig{FullsendRef: "main", Repos: []RepoEntry{{Name: "acme/widgets"}}}}
		m.Defaults.Config = mustManagedConfig(t, overlay)
		factory := &anonymousUpstreamFactory{
			perForgeClientFactory: perForgeClientFactory{
				clients: map[string]forge.Client{ForgeGitLab: fc},
				errs:    map[string]error{ForgeGitHub: errors.New("no GitHub token found")},
			},
			anonymous: upstream,
		}
		result, err := Status(context.Background(), m, factory, 1, nil, DriftConfig{UpstreamRef: "release-sha", UpstreamTag: "v1.0.0"})
		require.NoError(t, err)
		require.Len(t, result.Repos, 1)
		assert.Equal(t, 1, factory.built, "one anonymous client serves every repository")
		return result.Repos[0]
	}

	t.Run("public repository", func(t *testing.T) {
		status := run(t, anonymousSchemaClient())
		assert.Equal(t, "main", status.ConfigSchemaRef)
		assert.Equal(t, ConfigCompatible, status.ConfigCompatibility, status.ConfigCompatibilityReason)
	})

	t.Run("unreadable repository", func(t *testing.T) {
		upstream := anonymousSchemaClient()
		upstream.Repos = nil
		upstream.Refs = map[string]string{}
		status := run(t, upstream)
		assert.Equal(t, ConfigUnknown, status.ConfigCompatibility)
		assert.Contains(t, status.ConfigCompatibilityReason, "not readable without credentials")
	})
}

// A GitLab-only Converge (no GitHub client) on a pinned fullsend_ref resolves
// the ref anonymously rather than refusing the embedded-template fallback
// (#10512); with no resolver at all the refusal still fires.
func TestConverge_GitLabOnlyPinUsesAnonymousResolver(t *testing.T) {
	run := func(t *testing.T, anonymous forge.Client) (ConvergeBatchResult, *anonymousUpstreamFactory) {
		t.Helper()
		fc := newFakeClientForBatch("acme/api")
		factory := &anonymousUpstreamFactory{
			perForgeClientFactory: perForgeClientFactory{
				clients: map[string]forge.Client{ForgeGitLab: fc},
				errs:    map[string]error{ForgeGitHub: errors.New("no GitHub credentials configured")},
			},
			anonymous: anonymous,
		}
		cfg := ConvergeConfig{
			Manifest: &Manifest{
				Version:  1,
				Defaults: testInferenceDefaults(),
				GitLab: &PlatformConfig{
					URL:         "https://gitlab.example.com",
					FullsendRef: "main",
					Repos:       []RepoEntry{{Name: "acme/api"}},
				},
			},
			MaxConcurrency:         1,
			Direct:                 true,
			InferenceProject:       "test-inference",
			InferenceProjectNumber: "123456789",
			UpstreamRef:            "v9.9.9",
			UpstreamTag:            "v9.9.9",
		}
		sc := &fakeScaffoldCommit{}
		result, err := Converge(context.Background(), cfg, factory, sc.fn(), noopProgress)
		require.NoError(t, err)
		require.Len(t, result.Results, 1)
		return *result, factory
	}

	t.Run("anonymous client available", func(t *testing.T) {
		upstream := &upstreamRequestRecorder{Client: anonymousSchemaClient()}
		result, factory := run(t, upstream)
		assert.Positive(t, factory.built)
		assert.Positive(t, upstream.reads, "the pin is resolved through the anonymous client")
		if err := result.Results[0].Error; err != nil {
			assert.NotContains(t, err.Error(), "upstream GitHub client")
		}
	})

	t.Run("no resolver", func(t *testing.T) {
		result, _ := run(t, nil)
		require.ErrorContains(t, result.Results[0].Error, "refusing embedded-template fallback")
	})
}

// TestAnonymousResolver_UpstreamReadsDoNotWaitOutRateLimit covers the reads
// that go through an anonymous resolver outside Resolve: scaffold fetches and
// the direct file reads. They must fail fast on an exhausted anonymous quota.
func TestAnonymousResolver_UpstreamReadsDoNotWaitOutRateLimit(t *testing.T) {
	ctx := context.Background()
	ref := "v0.42.0"
	sha := "abcdef1234567890abcdef1234567890abcdef12"

	t.Run("GitHub scaffold fetch", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+scaffoldGitHubShimPath+"@"+ref] = []byte("---\nname: fullsend\n")
		rec := &upstreamRequestRecorder{Client: fc}
		_, err := NewAnonymousRefResolver(rec).fetchScaffold(ctx, ref, sha, ForgeGitHub, nil, nil, false)
		require.NoError(t, err)
		assert.Positive(t, rec.reads)
		assert.False(t, rec.waitedRead, "anonymous scaffold reads must not wait out a rate limit")
	})

	t.Run("GitLab scaffold fetch", func(t *testing.T) {
		fc := forge.NewFakeClient()
		for _, sp := range scaffoldGitLabPaths {
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+sp.repoPath+"@"+ref] = []byte("---\n")
		}
		rec := &upstreamRequestRecorder{Client: fc}
		_, err := NewAnonymousRefResolver(rec).fetchScaffold(ctx, ref, sha, ForgeGitLab, nil, nil, false)
		require.NoError(t, err)
		assert.Positive(t, rec.reads)
		assert.False(t, rec.waitedRead, "anonymous scaffold reads must not wait out a rate limit")
	})

	t.Run("user Jira caller workflow read", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContentsRef["org/repo/.github/workflows/poll.yml@v1"] = []byte("name: poll\n")
		rec := &upstreamRequestRecorder{Client: fc}
		_, located, err := readUserJiraCallerWorkflow(ctx, ResolvedConfig{}, NewAnonymousRefResolver(rec), "org/repo/.github/workflows/poll.yml@v1")
		require.NoError(t, err)
		require.True(t, located)
		assert.Positive(t, rec.reads)
		assert.False(t, rec.waitedRead, "anonymous workflow reads must not wait out a rate limit")
	})

	t.Run("authenticated resolver is unchanged", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+scaffoldGitHubShimPath+"@"+ref] = []byte("---\nname: fullsend\n")
		rec := &upstreamRequestRecorder{Client: fc}
		_, err := NewRefResolver(rec).fetchScaffold(ctx, ref, sha, ForgeGitHub, nil, nil, false)
		require.NoError(t, err)
		assert.True(t, rec.waitedRead, "an authenticated resolver still waits out rate limits")
	})
}
