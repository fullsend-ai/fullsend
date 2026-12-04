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
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// forgejoJiraBuiltinsFixture is an agent-definition repository whose triage
// harness matches a different Jira command than the GitHub one
// (/fs-forgejo-triage, not /fs-triage), so a test can tell which definition
// the matcher evaluated. Each harness's agent prompt is a relative
// companion file, so loading it shows companion files are read through the
// Forgejo source.
func forgejoJiraBuiltinsFixture() map[string][]byte {
	return map[string][]byte{
		"harness/triage.yaml": []byte(jiraBuiltinTestHarness("triage", jiraCommandTrigger("/fs-forgejo-triage"))),
		"harness/code.yaml":   []byte(jiraBuiltinTestHarness("code", jiraCommandTrigger("/fs-code"))),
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
	assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "/fs-forgejo-triage"), "the Forgejo definition's trigger is the one matched")
	assert.Empty(t, matchedAgents(t, m, "/fs-triage"), "the GitHub definition's trigger is not used")
	assert.Equal(t, []string{"code"}, matchedAgents(t, m, "/fs-code"))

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
