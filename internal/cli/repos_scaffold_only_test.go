package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

const oldScaffoldPath = "acme/api/.github/workflows/fullsend.yml"

func scaffoldOnlyFixture(t *testing.T) (*reposInstallConfig, *forge.FakeClient) {
	t.Helper()
	fc := newInstalledFakeClientCLI("acme/api")
	fc.AuthenticatedUser = "contributor"
	fc.AuthenticatedUserIdentity = &forge.UserIdentity{Name: "Install User", Email: "install@example.com"}
	fc.InstallationToken = false
	fc.ExistingForks = map[string]string{"acme/api": "contributor"}
	fc.BranchRefs["acme/api/main"] = strings.Repeat("a", 40)
	fc.FileContents[oldScaffoldPath] = []byte("uses: fullsend-ai/fullsend/.github/workflows/dispatch.yml@v0.9.0")
	fc.Errors["RepoSecretExists"] = forge.ErrForbidden
	fc.Errors["CreateOrUpdateRepoVariable"] = forge.ErrForbidden
	fc.Errors["CreateRepoSecret"] = forge.ErrForbidden
	return &reposInstallConfig{manifest: writeTestManifest(t, testManifestYAML), testClient: fc, concurrency: 1, scaffoldOnly: true}, fc
}

func TestScaffoldOnlyForkUpgrade(t *testing.T) {
	for _, fork := range []string{"", "teams/api-fork"} {
		t.Run("fork="+fork, func(t *testing.T) {
			opts, fc := scaffoldOnlyFixture(t)
			opts.scaffoldFork = fork
			opts.manifest = writeTestManifest(t, signoffManifest("true", "", ""))
			expected := "contributor/api"
			if fork != "" {
				expected = fork
				fc.Repos = append(fc.Repos, forge.Repository{FullName: fork, Fork: true, ParentFullName: "Acme/API"})
				fc.Errors["FindExistingFork"] = forge.ErrForbidden
			}
			before, err := os.ReadFile(opts.manifest)
			require.NoError(t, err)
			var out, progress bytes.Buffer
			require.NoError(t, runReposInstallJSON(context.Background(), opts, &out, &progress))
			assert.Contains(t, progress.String(), "fullsend repos status")
			require.Len(t, fc.CreatedProposals, 1)
			assert.Equal(t, expected, fc.CreatedProposals[0].HeadRepo)
			require.Len(t, fc.CommittedFilesToBranch, 1)
			commit := fc.CommittedFilesToBranch[0]
			assert.Equal(t, expected, commit.Owner+"/"+commit.Repo)
			requireAllSignedOff(t, fc)
			var shim string
			for _, f := range commit.Files {
				assert.True(t, strings.HasPrefix(f.Path, ".github/workflows/"), f.Path)
				if f.Path == ".github/workflows/fullsend.yml" {
					shim = string(f.Content)
				}
			}
			assert.Contains(t, shim, "v1.0.0")
			assert.Contains(t, shim, "workflow_run")
			assert.Empty(t, fc.CommittedFiles)
			assert.Empty(t, fc.Variables)
			assert.Empty(t, fc.DeletedVariables)
			assert.Empty(t, fc.CreatedSecrets)
			assert.Empty(t, fc.DeletedSecrets)
			assert.Empty(t, fc.CreatedForks)
			after, err := os.ReadFile(opts.manifest)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			var doc installJSONReport
			require.NoError(t, json.Unmarshal(out.Bytes(), &doc))
			require.Len(t, doc.Repos, 1)
			assert.Equal(t, "updated", doc.Repos[0].Outcome)
			assert.Equal(t, fc.CreatedProposals[0].URL, doc.Repos[0].PullRequestURL)
			// A rerun against the merged files must not open another PR.
			for _, f := range commit.Files {
				fc.FileContents["acme/api/"+f.Path] = f.Content
			}
			require.NoError(t, runReposInstallWithReport(context.Background(), opts, nil, io.Discard))
			assert.Len(t, fc.CreatedProposals, 1)
		})
	}
}

func TestScaffoldOnlyDryRun(t *testing.T) {
	opts, fc := scaffoldOnlyFixture(t)
	opts.dryRun = true
	var out, progress bytes.Buffer
	require.NoError(t, runReposInstallJSON(context.Background(), opts, &out, &progress))
	assert.Contains(t, out.String(), ".github/workflows/fullsend.yml")
	assert.Contains(t, progress.String(), "fullsend repos status")
	assert.Empty(t, fc.CreatedForks)
	assert.Empty(t, fc.CreatedBranches)
	assert.Empty(t, fc.CreatedProposals)
	assert.Empty(t, fc.Variables)
	assert.Empty(t, fc.CreatedSecrets)
}

func TestScaffoldOnlyRefusals(t *testing.T) {
	for _, tt := range []struct {
		name, want string
		setup      func(*reposInstallConfig, *forge.FakeClient)
	}{
		{"fresh", "existing fullsend workflow", func(_ *reposInstallConfig, fc *forge.FakeClient) { delete(fc.FileContents, oldScaffoldPath) }},
		{"unknown workflow", "existing fullsend workflow", func(_ *reposInstallConfig, fc *forge.FakeClient) {
			fc.FileContents[oldScaffoldPath] = []byte("name: unrelated")
		}},
		{"variable missing", "FULLSEND_MINT_URL", func(_ *reposInstallConfig, fc *forge.FakeClient) {
			delete(fc.VariableValues, "acme/api/FULLSEND_MINT_URL")
		}},
		{"variable access", "permission denied", func(_ *reposInstallConfig, fc *forge.FakeClient) {
			fc.Errors["GetRepoVariable"] = errors.New("permission denied")
		}},
		{"custom app set", "FULLSEND_APP_SET", func(o *reposInstallConfig, _ *forge.FakeClient) {
			o.manifest = writeTestManifest(t, strings.Replace(testManifestYAML, "github:", "github:\n  app_set: custom", 1))
		}},
		{"wrong parent", "must be a fork", func(o *reposInstallConfig, fc *forge.FakeClient) {
			o.scaffoldFork = "teams/api"
			fc.Repos = append(fc.Repos, forge.Repository{FullName: o.scaffoldFork, Fork: true, ParentFullName: "someone/api"})
		}},
		{"malformed fork", "owner/repo", func(o *reposInstallConfig, _ *forge.FakeClient) { o.scaffoldFork = "org/.." }},
		{"fork lookup", "finding scaffold fork", func(_ *reposInstallConfig, fc *forge.FakeClient) { fc.Errors["FindExistingFork"] = forge.ErrForbidden }},
		{"downgrade", "downgrade", func(_ *reposInstallConfig, fc *forge.FakeClient) {
			fc.FileContents[oldScaffoldPath] = []byte("uses: fullsend-ai/fullsend/.github/workflows/dispatch.yml@v2.0.0")
		}},
		{"unmatched selection", "matched no manifest entries", func(o *reposInstallConfig, _ *forge.FakeClient) { o.repoFilter = []string{"acme/api", "acme/other"} }},
		{"vendor", "non-vendored", func(o *reposInstallConfig, _ *forge.FakeClient) {
			o.manifest = writeTestManifest(t, strings.Replace(testManifestYAML, "defaults:", "defaults:\n  vendor: true", 1))
		}},
		{"templates unavailable", "fetching pinned", func(_ *reposInstallConfig, fc *forge.FakeClient) { fc.FileContentsRef = nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts, fc := scaffoldOnlyFixture(t)
			tt.setup(opts, fc)
			err := runReposInstallWithReport(context.Background(), opts, nil, io.Discard)
			require.ErrorContains(t, err, tt.want)
			assert.Empty(t, fc.CreatedForks)
			assert.Empty(t, fc.CreatedBranches)
			assert.Empty(t, fc.CreatedProposals)
			assert.Empty(t, fc.Variables)
			assert.Empty(t, fc.CreatedSecrets)
		})
	}
}

func TestScaffoldOnlyFlags(t *testing.T) {
	for _, args := range [][]string{{"--scaffold-only", "--direct"}, {"--scaffold-only", "--openai-api-key=example"}, {"--scaffold-only", "--rotate-trace-signing-key"}, {"--scaffold-fork=foo/bar"}} {
		cmd := newReposInstallCmd()
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		require.ErrorContains(t, cmd.Execute(), "scaffold-only")
	}
}

func TestScaffoldOnlyPreflightWholeSelection(t *testing.T) {
	opts, _ := scaffoldOnlyFixture(t)
	fc := newInstalledFakeClientCLI("acme/api", "acme/web")
	delete(fc.VariableValues, "acme/web/FULLSEND_MINT_URL")
	opts.testClient = fc
	opts.manifest = writeTestManifest(t, testManifestYAML+"    - name: acme/web\n")
	err := runReposInstallWithReport(context.Background(), opts, nil, io.Discard)
	require.ErrorContains(t, err, "acme/web")
	assert.Empty(t, fc.CreatedBranches)
	assert.Empty(t, fc.CreatedForks)
	assert.Empty(t, fc.CommittedFilesToBranch)
	assert.Empty(t, fc.CreatedProposals)
}

func TestScaffoldOnlyPinnedSHA(t *testing.T) {
	opts, fc := scaffoldOnlyFixture(t)
	source, target := strings.Repeat("a", 40), strings.Repeat("b", 40)
	fc.FileContents[oldScaffoldPath] = []byte("uses: fullsend-ai/fullsend/.github/workflows/dispatch.yml@" + source)
	opts.dryRun = true
	run := func() error { return runReposInstallWithReport(context.Background(), opts, nil, io.Discard) }
	require.ErrorContains(t, run(), "cannot resolve")
	fc.Refs = map[string]string{"fullsend-ai/fullsend/tags/v1.0.0": target}
	require.ErrorContains(t, run(), "ancestor check")
	relation := "fullsend-ai/fullsend/" + target + "/" + source
	fc.CommitAncestry = map[string]string{relation: "ahead"}
	require.ErrorContains(t, run(), "downgrade")
	fc.CommitAncestry[relation] = "behind"
	require.NoError(t, run())
	assert.Empty(t, fc.CreatedForks)
}
