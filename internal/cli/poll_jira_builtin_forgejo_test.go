package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// forgejoJiraBuiltinsFixture is an agent-definition repository whose triage
// harness matches a different Jira label than the GitHub one
// (forgejo-ready-for-triage, not ready-for-triage), so a test can tell which definition
// the matcher evaluated. Each harness's agent prompt is a relative
// companion file, so loading it shows companion files are read through the
// Forgejo source.
func forgejoJiraBuiltinsFixture() map[string][]byte {
	return map[string][]byte{
		"harness/triage.yaml": []byte(jiraBuiltinTestHarness("triage", jiraLabelTrigger("forgejo-ready-for-triage"))),
		"harness/code.yaml":   []byte(jiraBuiltinTestHarness("code", jiraLabelTrigger("ready-to-code"))),
		"agents/triage.md":    []byte("# triage agent"),
		"agents/code.md":      []byte("# code agent"),
	}
}

// useJiraBuiltinResolverWith makes newCELMatcher resolve built-in agents with
// the production resolver over client, so a GitHub trap shows whether the
// GitHub path was taken.
func useJiraBuiltinResolverWith(t *testing.T, client forge.Client) {
	t.Helper()
	orig := newJiraBuiltinResolverFn
	newJiraBuiltinResolverFn = func() harnessdispatch.BuiltinResolver {
		return agentsRepoBuiltinResolver(client, ui.New(io.Discard))
	}
	t.Cleanup(func() { newJiraBuiltinResolverFn = orig })
}

// setupForgejoJiraPoll serves the fixture as the configured Forgejo source
// and writes a config that allows its raw URLs. It returns the config
// directory.
func setupForgejoJiraPoll(t *testing.T, f *fakeForgejoGit) string {
	t.Helper()
	// newCELMatcher loads harnesses with fetch.DefaultPolicy, which other
	// tests in this package reset to the zero value (no size limit allowed);
	// give it the production size limit so the result does not depend on
	// test order.
	origPolicy := fetch.DefaultPolicy
	fetch.DefaultPolicy.MaxSizeBytes = 10 * 1024 * 1024
	t.Cleanup(func() { fetch.DefaultPolicy = origPolicy })
	base, _ := setupForgejoAgents(t, f)
	dir := filepath.Join(t.TempDir(), ".fullsend")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	writeMatcherConfig(t, dir, "version: \"1\"\nallowed_remote_resources:\n  - "+base+"/"+f.owner+"/"+f.repo+"/raw/\n")
	return dir
}

// TestNewCELMatcher_ForgejoAgentSource is the #9988 regression: with a
// Forgejo agent-definition source configured, the Jira matcher loads the
// built-in triage and code harnesses, and their companion files, from that
// source at its pinned commit, matches events against those definitions,
// and never contacts GitHub.
func TestNewCELMatcher_ForgejoAgentSource(t *testing.T) {
	f := &fakeForgejoGit{files: forgejoJiraBuiltinsFixture()}
	dir := setupForgejoJiraPoll(t, f)
	trap, ghClient := newGitHubTrap(t)
	useJiraBuiltinResolverWith(t, ghClient)

	m, err := newCELMatcher(context.Background(), dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"triage", "code"}, jiraCandidateNames(m))
	assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "forgejo-ready-for-triage"), "the Forgejo definition's trigger is the one matched")
	assert.Empty(t, matchedAgents(t, m, "ready-for-triage"), "the GitHub definition's trigger is not used")
	assert.Equal(t, []string{"code"}, matchedAgents(t, m, "ready-to-code"))

	trap.assertUntouched(t)
	paths, auth := f.seen()
	assert.Contains(t, paths, "/forgejo/api/v1/repos/fullsend-ai/agents/git/commits/"+forgejoTestSHA, "definitions are read at the pinned commit")
	for _, a := range auth {
		assert.Equal(t, "token forgejo-run-token", a)
	}
}

// TestNewCELMatcher_ForgejoAgentSourceFailsClosed checks that an invalid or
// unreadable Forgejo source fails the matcher build with the source's error
// and never falls back to GitHub.
func TestNewCELMatcher_ForgejoAgentSourceFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, f *fakeForgejoGit)
		wantErr string
	}{
		{
			name: "mutable ref",
			setup: func(t *testing.T, _ *fakeForgejoGit) {
				t.Setenv(forgejoAgentsRefEnv, "main")
			},
			wantErr: "Forgejo agent definitions: " + forgejoAgentsRefEnv + ` "main" is not a full lowercase commit SHA`,
		},
		{
			name: "pin without an instance",
			setup: func(t *testing.T, _ *fakeForgejoGit) {
				t.Setenv(forgejoURLEnv, "")
			},
			wantErr: "Forgejo agent definitions: " + forgejoURLEnv + " must name the Forgejo instance",
		},
		{
			name: "pinned commit does not exist",
			setup: func(t *testing.T, _ *fakeForgejoGit) {
				t.Setenv(forgejoAgentsRefEnv, strings.Repeat("f", 40))
			},
			wantErr: "resolving pinned commit ffffffff",
		},
		{
			name: "missing built-in harness",
			setup: func(_ *testing.T, f *fakeForgejoGit) {
				delete(f.files, "harness/code.yaml")
			},
			wantErr: `built-in agent code: resolve failed: fetching agent code: "harness/code.yaml" not found in fullsend-ai/agents@0123456789ab`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeForgejoGit{files: forgejoJiraBuiltinsFixture()}
			dir := setupForgejoJiraPoll(t, f)
			tt.setup(t, f)
			trap, ghClient := newGitHubTrap(t)
			useJiraBuiltinResolverWith(t, ghClient)

			m, err := newCELMatcher(context.Background(), dir)
			require.Error(t, err)
			assert.Nil(t, m)
			assert.Contains(t, err.Error(), tt.wantErr)
			trap.assertUntouched(t)
		})
	}
}

// TestNewCELMatcher_ForgejoAgentSourceOffPrefixURLFailsClosed pins the
// fetch-policy parity between fullsend poll and fullsend run for a
// Forgejo-sourced harness. Only files under the source's pinned raw URL
// prefix are read through the source. A base or companion URL outside it
// goes to the default fetch policy, which names only GitHub content hosts,
// and is refused even when allowed_remote_resources admits it. The Forgejo
// host is deliberately not added to that policy, so a Forgejo-sourced harness
// cannot reach beyond its pinned repository. The poll fails rather than
// skipping the agent, and fullsend run loading the same harness fails the
// same way.
func TestNewCELMatcher_ForgejoAgentSourceOffPrefixURLFailsClosed(t *testing.T) {
	trigger := jiraLabelTrigger("forgejo-ready-for-triage")
	const offHostPrefix = "https://git.other.example/acme/other/raw/"
	tests := []struct {
		name string
		// harness is the triage harness; it references a file outside the
		// source's pinned prefix.
		harness func() string
		// wantErr is the reason both commands refuse it.
		wantErr string
	}{
		{
			name: "base harness on another host",
			harness: func() string {
				return "base: " + offHostPrefix + "commit/" + forgejoTestSHA + "/harness/base.yaml#sha256=" + strings.Repeat("ab", 32) + "\n" + jiraBuiltinTestHarness("triage", trigger)
			},
			wantErr: "domain not in allowlist",
		},
		{
			name: "companion file outside the pinned prefix",
			harness: func() string {
				// A relative companion cannot climb out of the pinned prefix:
				// six ../ segments from <instance>/forgejo/fullsend-ai/agents/raw/commit/<sha>/harness/
				// reach <instance>/forgejo/, another repository's files.
				return strings.Replace(jiraBuiltinTestHarness("triage", trigger),
					"agent: agents/triage.md", "agent: ../../../../../../acme/other/raw/commit/"+forgejoTestSHA+"/agents/triage.md", 1)
			},
			wantErr: "path traversal",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeForgejoGit{files: forgejoJiraBuiltinsFixture()}
			dir := setupForgejoJiraPoll(t, f)
			instance := os.Getenv(forgejoURLEnv)
			otherInstancePrefix := instance + "/acme/other/raw/"
			f.files["harness/triage.yaml"] = []byte(tt.harness())
			allowed := []string{instance + "/" + f.owner + "/" + f.repo + "/raw/", otherInstancePrefix, offHostPrefix}
			writeMatcherConfig(t, dir, "version: \"1\"\nallowed_remote_resources:\n  - "+strings.Join(allowed, "\n  - ")+"\n")
			trap, ghClient := newGitHubTrap(t)
			useJiraBuiltinResolverWith(t, ghClient)

			m, err := newCELMatcher(context.Background(), dir)
			require.Error(t, err)
			assert.Nil(t, m)
			assert.Contains(t, err.Error(), "list triggered harnesses")
			if tt.wantErr != "" {
				assert.Contains(t, err.Error(), tt.wantErr)
			}
			trap.assertUntouched(t)

			// fullsend run composes the same harness with the same default
			// policy and refuses it too.
			runBase, opts := setupForgejoAgents(t, &fakeForgejoGit{files: f.files})
			opts.FetchPolicy = fetch.DefaultPolicy
			opts.FetchPolicy.MaxSizeBytes = 10 * 1024 * 1024
			opts.OrgAllowlist = []string{runBase + "/" + f.owner + "/" + f.repo + "/raw/", runBase + "/acme/other/raw/", offHostPrefix}
			ctx := context.Background()
			harnessPath, deps, err := resolveAgentSource(ctx, opts.WorkspaceRoot, "triage", ghClient, nil, opts, ui.New(io.Discard))
			require.NoError(t, err)
			opts.SourceURL = deps[0].URL
			useAgentsRepoHostFetch(&opts, ghClient)
			_, _, err = harness.LoadWithBase(ctx, harnessPath, opts)
			require.Error(t, err)
			if tt.wantErr != "" {
				assert.Contains(t, err.Error(), tt.wantErr)
			}
			trap.assertUntouched(t)
		})
	}
}

// TestNewJiraBuiltinResolver_ForgejoSourceNeedsNoGitHubToken checks that the
// default resolver does not look for a GitHub token, or warn that built-ins
// resolve anonymously against GitHub's rate limit, when a Forgejo
// agent-definition source is configured (or misconfigured): that path never
// reads from GitHub. Without a source and without a token the warning stays.
func TestNewJiraBuiltinResolver_ForgejoSourceNeedsNoGitHubToken(t *testing.T) {
	const warning = "Git token not available"
	var ghCalls int
	origAuth := ghAuthTokenFn
	ghAuthTokenFn = func() ([]byte, error) { ghCalls++; return nil, errGitHubTokenMissing }
	t.Cleanup(func() { ghAuthTokenFn = origAuth })
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")

	t.Run("configured source", func(t *testing.T) {
		clearFullsendForgejoEnv(t)
		ghCalls = 0
		f := &fakeForgejoGit{files: forgejoJiraBuiltinsFixture()}
		_, composeOpts := setupForgejoAgents(t, f)
		var resolve harnessdispatch.BuiltinResolver
		stderr := captureStderr(t, func() { resolve = newJiraBuiltinResolverFn() })
		assert.NotContains(t, stderr, warning)
		assert.Zero(t, ghCalls, "no GitHub token lookup")
		path, _, ok, err := resolve(context.Background(), "triage", composeOpts)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.FileExists(t, path)
	})

	t.Run("invalid source", func(t *testing.T) {
		clearFullsendForgejoEnv(t)
		ghCalls = 0
		t.Setenv(forgejoURLEnv, "https://git.example.com")
		t.Setenv(forgejoAgentsRefEnv, "main")
		var resolve harnessdispatch.BuiltinResolver
		stderr := captureStderr(t, func() { resolve = newJiraBuiltinResolverFn() })
		assert.NotContains(t, stderr, warning)
		assert.Zero(t, ghCalls, "no GitHub token lookup")
		_, _, ok, err := resolve(context.Background(), "triage", harness.ComposeOpts{WorkspaceRoot: t.TempDir()})
		require.ErrorContains(t, err, "not a full lowercase commit SHA")
		assert.False(t, ok)
	})

	t.Run("no source and no token still warns", func(t *testing.T) {
		clearFullsendForgejoEnv(t)
		ghCalls = 0
		stderr := captureStderr(t, func() { _ = newJiraBuiltinResolverFn() })
		assert.Contains(t, stderr, warning)
		assert.Positive(t, ghCalls)
	})
}
