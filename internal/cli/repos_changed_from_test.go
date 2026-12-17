package cli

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
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// changedFromFactory counts forge client requests. With no client it fails
// every request, so a test can prove install made no forge call.
type changedFromFactory struct {
	client forge.Client

	mu    sync.Mutex
	calls int
}

func (f *changedFromFactory) ConfigFor(forgeName string) (repos.ForgeConfig, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.client == nil {
		return repos.ForgeConfig{}, errors.New("unexpected forge access")
	}
	return newSingleClientFactory(f.client).ConfigFor(forgeName)
}

func (f *changedFromFactory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

const changedFromManifestYAML = `version: 1
defaults:
  inference:
    auth: vertex-wif
github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: acme/api
    - name: acme/web
`

// changedFromAfterYAML changes only acme/web.
var changedFromAfterYAML = strings.Replace(changedFromManifestYAML, "    - name: acme/web\n",
	"    - name: acme/web\n      config:\n        kill_switch: true\n", 1)

func writeChangedFromManifests(t *testing.T, before, after string) (beforePath, afterPath string) {
	t.Helper()
	afterPath = writeTestManifest(t, after)
	beforePath = filepath.Join(t.TempDir(), "repos.before.yaml")
	require.NoError(t, os.WriteFile(beforePath, []byte(before), 0o644))
	return beforePath, afterPath
}

func TestReposInstallCmd_ChangedFromFlag(t *testing.T) {
	flag := newReposInstallCmd().Flags().Lookup("changed-from")
	require.NotNil(t, flag)
	assert.Equal(t, "", flag.DefValue)
}

func TestRunReposInstall_ChangedFromNoChangeMakesNoForgeCall(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		t.Run(map[bool]string{true: "dry-run", false: "live"}[dryRun], func(t *testing.T) {
			beforePath, afterPath := writeChangedFromManifests(t, changedFromManifestYAML, changedFromManifestYAML)
			clients := &changedFromFactory{}
			var err error
			out := captureStdout(t, func() {
				err = runReposInstall(context.Background(), &reposInstallConfig{
					manifest:    afterPath,
					changedFrom: beforePath,
					dryRun:      dryRun,
					concurrency: 4,
					testFactory: clients,
				})
			})
			require.NoError(t, err)
			assert.Contains(t, out, "No repository configuration changed since "+beforePath+"; nothing to install")
			assert.Zero(t, clients.count(), "an empty selection makes no forge call")
		})
	}
}

func TestRunReposInstall_ChangedFromSelectsOnlyChangedRepos(t *testing.T) {
	selections := make(map[bool]string)
	for _, dryRun := range []bool{true, false} {
		beforePath, afterPath := writeChangedFromManifests(t, changedFromManifestYAML, changedFromAfterYAML)
		fc := newInstallFakeClient("acme/api", "acme/web")
		var err error
		out := captureStdout(t, func() {
			err = runReposInstall(context.Background(), &reposInstallConfig{
				manifest:               afterPath,
				changedFrom:            beforePath,
				dryRun:                 dryRun,
				direct:                 true,
				concurrency:            4,
				inferenceProject:       "inf-proj",
				inferenceProjectNumber: "123456789",
				testClient:             fc,
			})
		})
		require.NoError(t, err, out)
		assert.Contains(t, out, "Selected 1 repositories whose configuration changed since "+beforePath+": acme/web")
		assert.Contains(t, out, "[acme/web]")
		assert.NotContains(t, out, "[acme/api]", "an unchanged repository is not converged")
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "Selected 1 repositories") {
				selections[dryRun] = strings.Replace(line, beforePath, "<before>", 1)
			}
		}
	}
	assert.Equal(t, selections[true], selections[false], "dry run and live install select the same repositories")
}

func TestRunReposInstall_ChangedFromIntersectsPositionalRepos(t *testing.T) {
	beforePath, afterPath := writeChangedFromManifests(t, changedFromManifestYAML, changedFromAfterYAML)
	clients := &changedFromFactory{}
	var err error
	out := captureStdout(t, func() {
		err = runReposInstall(context.Background(), &reposInstallConfig{
			manifest:    afterPath,
			changedFrom: beforePath,
			repoFilter:  []string{"acme/api"},
			dryRun:      true,
			concurrency: 4,
			testFactory: clients,
		})
	})
	require.NoError(t, err)
	assert.Contains(t, out, "nothing to install")
	assert.Zero(t, clients.count())
}

func TestRunReposInstall_ChangedFromErrorsBeforeForgeAccess(t *testing.T) {
	tests := []struct {
		name    string
		before  string
		missing bool
		filter  []string
		wantErr string
	}{
		{name: "missing file", missing: true, wantErr: "loading --changed-from manifest"},
		{name: "unparsable file", before: "version: [", wantErr: "loading --changed-from manifest"},
		{name: "invalid file", before: strings.Replace(changedFromManifestYAML, "version: 1", "version: 2", 1), wantErr: "--changed-from manifest validation failed"},
		{name: "undeclared positional repository", before: changedFromManifestYAML, filter: []string{"acme/missing"}, wantErr: "not declared in repos.yaml: acme/missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			beforePath, afterPath := writeChangedFromManifests(t, tt.before, changedFromAfterYAML)
			if tt.missing {
				require.NoError(t, os.Remove(beforePath))
			}
			clients := &changedFromFactory{}
			var err error
			captureStdout(t, func() {
				err = runReposInstall(context.Background(), &reposInstallConfig{
					manifest:    afterPath,
					changedFrom: beforePath,
					repoFilter:  tt.filter,
					dryRun:      true,
					concurrency: 4,
					testFactory: clients,
				})
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Zero(t, clients.count())
		})
	}
}

func TestRunReposInstall_ChangedFromGlobListingError(t *testing.T) {
	before := strings.Replace(changedFromManifestYAML, "    - name: acme/web\n", "    - name: tools/*\n", 1)
	after := strings.Replace(before, "    - name: tools/*\n", "    - name: tools/*\n      vendor: true\n", 1)
	beforePath, afterPath := writeChangedFromManifests(t, before, after)
	fc := forge.NewFakeClient()
	fc.Errors["ListOrgRepos"] = errors.New("listing unavailable")
	var err error
	captureStdout(t, func() {
		err = runReposInstall(context.Background(), &reposInstallConfig{
			manifest:    afterPath,
			changedFrom: beforePath,
			dryRun:      true,
			concurrency: 4,
			testClient:  fc,
		})
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "selecting the repositories changed since")
	assert.Contains(t, err.Error(), "listing unavailable")
}

// A glob listing failure during changed-repository selection must not skip
// containment-only recovery of a changed GitLab repository that did
// resolve: the selection error is returned only after containment ran, and
// no installation stage runs.
func TestRunReposInstall_ChangedFromListingErrorStillContainsResolvedGitLabRepos(t *testing.T) {
	tests := []struct {
		name       string
		repoFilter []string
	}{
		{name: "no positional selector"},
		{name: "positional glob and explicit repository", repoFilter: []string{"tools/*", "group/project"}},
		{name: "explicit repository and positional glob", repoFilter: []string{"group/project", "tools/*"}},
	}
	for _, tt := range tests {
		for _, dryRun := range []bool{false, true} {
			name := tt.name
			if dryRun {
				name += " dry run"
			}
			t.Run(name, func(t *testing.T) {
				testChangedFromListingErrorContainsResolvedGitLabRepos(t, tt.repoFilter, dryRun)
			})
		}
	}
}

func testChangedFromListingErrorContainsResolvedGitLabRepos(t *testing.T, repoFilter []string, dryRun bool) {
	t.Helper()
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
  fullsend_ref: v0.43.0
  repos:
    - name: group/project
%s`
	beforePath, afterPath := writeChangedFromManifests(t,
		fmt.Sprintf(manifestYAML, "", ""),
		fmt.Sprintf(manifestYAML, "      vendor: true", "      config:\n        kill_switch: true\n"))
	fc := newTriggerInstallFake(t)
	fc.Errors["ListOrgRepos"] = errors.New("listing unavailable")

	opts := gitlabInstallOpts(afterPath, fc)
	opts.changedFrom = beforePath
	opts.repoFilter = repoFilter
	opts.dryRun = dryRun
	var contained []string
	opts.testContainTriggerAccount = func(_ context.Context, _ forge.Client, owner, repo string) error {
		contained = append(contained, owner+"/"+repo)
		return nil
	}
	triggerCalls := 0
	opts.testConvergeTriggerAccount = func(context.Context, forge.Client, string, string, bool) error {
		triggerCalls++
		return nil
	}
	var runErr error
	captureStdout(t, func() { runErr = runReposInstall(context.Background(), opts) })

	require.Error(t, runErr, "the selection error still fails the install")
	assert.ErrorContains(t, runErr, "selecting the repositories changed since")
	assert.ErrorContains(t, runErr, "listing unavailable")
	assert.Equal(t, []string{"group/project"}, contained, "the changed GitLab repository is contained")
	assert.Zero(t, triggerCalls, "no installation stage runs")
	assert.Empty(t, fc.CommittedFilesToBranch, "no scaffold is committed")
	assert.Empty(t, fc.CreatedFiles, "no file is written")
}

// An unmatched glob selector is rejected as ordinary install rejects it,
// whether or not the changed set is empty and whether or not another
// selector matches a changed repository.
func TestRunReposInstall_ChangedFromRejectsUnmatchedGlobSelector(t *testing.T) {
	tests := []struct {
		name   string
		after  string
		filter []string
	}{
		{name: "alongside a changed repository", after: changedFromAfterYAML, filter: []string{"acme/*", "typo/*"}},
		{name: "unmatched glob first", after: changedFromAfterYAML, filter: []string{"typo/*", "acme/*"}},
		{name: "empty changed set", after: changedFromManifestYAML, filter: []string{"typo/*"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			beforePath, afterPath := writeChangedFromManifests(t, changedFromManifestYAML, tt.after)
			var err error
			out := captureStdout(t, func() {
				err = runReposInstall(context.Background(), &reposInstallConfig{
					manifest:    afterPath,
					changedFrom: beforePath,
					repoFilter:  tt.filter,
					dryRun:      true,
					concurrency: 4,
					testClient:  forge.NewFakeClient(),
				})
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "typo/*")
			assert.NotContains(t, out, "Selected")
		})
	}
}

func TestReposInstallCmd_ChangedFromRejectsEmptyValue(t *testing.T) {
	for _, args := range [][]string{{"--changed-from="}, {"--changed-from", ""}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := newReposInstallCmd()
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetContext(context.Background())
			cmd.SetArgs(append([]string{"--manifest", filepath.Join(t.TempDir(), "missing.yaml")}, args...))
			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--changed-from requires a path")
			assert.NotContains(t, err.Error(), "loading manifest", "rejected before the manifest is read")
		})
	}
}

// A repository path declared on github and on a Forgejo instance is valid
// for ordinary install. --changed-from must not turn the changed github
// repository into a bare selector that the Forgejo declaration makes
// ambiguous, and must not touch the unchanged Forgejo repository.
func TestRunReposInstall_ChangedFromSamePathOnGitHubAndForgejo(t *testing.T) {
	home := newForgejoServer(t, "")
	manifestYAML := func(githubConfig string) string {
		return `version: 1
defaults:
  vendor: true
  inference:
    auth: vertex-wif
github:
  mint_url: https://mint.example.com
  fullsend_ref: v1.0.0
  repos:
    - name: org/lib
` + githubConfig + `forgejo:
  instances:
    - alias: home
      url: ` + home.url() + `
      repos:
        - name: org/lib
`
	}
	beforePath, afterPath := writeChangedFromManifests(t, manifestYAML(""), manifestYAML("      config:\n        kill_switch: true\n"))
	fc := newInstallFakeClient("org/lib")
	var err error
	out := captureStdout(t, func() {
		err = runReposInstall(context.Background(), &reposInstallConfig{
			manifest:               afterPath,
			changedFrom:            beforePath,
			direct:                 true,
			concurrency:            4,
			inferenceProject:       "inf-proj",
			inferenceProjectNumber: "123456789",
			testClient:             fc,
			testForgejo:            forgejoEnv(map[string]string{}),
		})
	})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Selected 1 repositories whose configuration changed since "+beforePath+": org/lib")
	assert.Contains(t, out, "[org/lib]")
	assert.Zero(t, home.writes, "the unchanged Forgejo repository is not installed")
	assert.Empty(t, home.auth, "the unchanged Forgejo instance is not contacted")
}

type partialChangedClient struct{ forge.Client }

func (c partialChangedClient) ListOrgRepos(ctx context.Context, org string, private bool) ([]forge.Repository, error) {
	if org == "broken" {
		return nil, errors.New("listing unavailable")
	}
	return c.Client.ListOrgRepos(ctx, org, private)
}

func TestRunReposInstall_ChangedFromContainsPartialGitLabSelection(t *testing.T) {
	const manifestYAML = `version: 1
defaults:
  inference:
    auth: vertex-wif
gitlab:
  url: https://gitlab.example.com
  fullsend_ref: v0.43.0
  repos:
    - name: `
	for _, tt := range []struct {
		name, entries, wantErr string
		filter                 []string
	}{
		{"one organization fails", "broken/*\n    - name: group/*", "listing unavailable", nil},
		{"unmatched positional glob", "group/project", "typo/*", []string{"group/project", "typo/*"}},
	} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dry=%t", tt.name, dryRun), func(t *testing.T) {
				after := manifestYAML + tt.entries + "\n"
				beforePath, afterPath := writeChangedFromManifests(t, strings.Replace(after, "v0.43.0", "v0.42.0", 1), after)
				fc := newTriggerInstallFake(t)
				opts := gitlabInstallOpts(afterPath, fc)
				opts.testClient = partialChangedClient{fc}
				opts.changedFrom = beforePath
				opts.repoFilter = tt.filter
				opts.dryRun = dryRun
				var contained []string
				opts.testContainTriggerAccount = func(_ context.Context, _ forge.Client, owner, repo string) error {
					contained = append(contained, owner+"/"+repo)
					return nil
				}
				triggerCalls := 0
				opts.testConvergeTriggerAccount = func(context.Context, forge.Client, string, string, bool) error {
					triggerCalls++
					return nil
				}
				var runErr error
				captureStdout(t, func() { runErr = runReposInstall(context.Background(), opts) })

				require.Error(t, runErr, "the selection error still fails the install")
				assert.ErrorContains(t, runErr, tt.wantErr)
				assert.Equal(t, []string{"group/project"}, contained, "the changed GitLab repository is contained")
				assert.Zero(t, triggerCalls, "no installation stage runs")
				assert.Empty(t, fc.CommittedFilesToBranch, "no scaffold is committed")
				assert.Empty(t, fc.CreatedFiles, "no file is written")

			})
		}
	}
}
