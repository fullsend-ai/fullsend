package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// requireInstallManifestEdits asserts that r reports the trace_context and
// tracking default a fresh GitHub install records in its repos.yaml entry.
func requireInstallManifestEdits(t *testing.T, r installJSONRepo) {
	t.Helper()
	paths := make([]string, 0, len(r.ManifestEdits))
	for _, e := range r.ManifestEdits {
		paths = append(paths, e.Path)
	}
	require.Equal(t, []string{
		`github.repos["acme/api"].config.trace_context`,
		`github.repos["acme/api"].config.tracker`,
	}, paths)
	trace, ok := r.ManifestEdits[0].Value.(map[string]any)
	require.True(t, ok, "the trace_context edit is a mapping")
	assert.Contains(t, trace, "installation_id")
	assert.Equal(t, map[string]any{"secret": forge.SecretTraceSigningKey}, trace["signing_key"], "the secret is named, never valued")
	assert.Equal(t, map[string]any{"github": map[string]any{"allowed_targets": map[string]any{
		"repos": []any{"fullsend-ai/fullsend", "fullsend-ai/agents"},
	}}}, r.ManifestEdits[1].Value)
}

// requireNoTraceSeed asserts that doc holds no secret value install wrote.
func requireNoTraceSeed(t *testing.T, fc *forge.FakeClient, doc []byte) {
	t.Helper()
	for _, s := range fc.CreatedSecrets {
		if s.Value != "" {
			assert.NotContains(t, string(doc), s.Value, "the value of secret %s must never appear", s.Name)
		}
	}
}

// A dry run reports the repos.yaml edits it would make, opens no pull
// request and leaves the manifest unchanged.
func TestRunReposInstallJSON_DryRunReportsPlannedManifestEdits(t *testing.T) {
	manifestPath := writeTestManifest(t, testManifestYAML)
	fc := newInstallFakeClient("acme/api")

	doc, stderr, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest:               manifestPath,
		concurrency:            4,
		dryRun:                 true,
		inferenceProject:       "inf-proj",
		inferenceProjectNumber: "123456789",
		testClient:             fc,
	})
	require.NoError(t, err)
	assert.Contains(t, stderr, "Would persist config.trace_context")

	rep := decodeInstallReport(t, doc)
	require.Len(t, rep.Repos, 1)
	requireInstallManifestEdits(t, rep.Repos[0])
	assert.Empty(t, rep.Repos[0].PullRequestURL, "a dry run opens no pull request")
	assert.NotContains(t, string(doc), `"pull_request_url"`)
	assert.Empty(t, fc.CreatedProposals)

	data, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	assert.Equal(t, testManifestYAML, string(data), "a dry run writes no manifest")

	checkInstallDocumentSchema(t, doc)
}

// A live install reports the pull request it opened and the repos.yaml
// edits it made, which the manifest now holds. No secret value appears.
func TestRunReposInstallJSON_NewPullRequestAndManifestEdits(t *testing.T) {
	manifestPath := writeTestManifest(t, testManifestYAML)
	fc := newInstallFakeClient("acme/api")

	doc, _, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest:               manifestPath,
		concurrency:            4,
		inferenceProject:       "inf-proj",
		inferenceProjectNumber: "123456789",
		testClient:             fc,
	})
	require.NoError(t, err)

	rep := decodeInstallReport(t, doc)
	require.Len(t, rep.Repos, 1)
	r := rep.Repos[0]
	assert.Equal(t, installOutcomeInstalled, r.Outcome)
	require.Len(t, fc.CreatedProposals, 1)
	assert.Equal(t, fc.CreatedProposals[0].URL, r.PullRequestURL)
	requireInstallManifestEdits(t, r)

	m, err := repos.LoadManifest(t.Context(), manifestPath)
	require.NoError(t, err)
	tc := m.GitHub.Repos[0].Config.Writer().TraceContext()
	require.NotNil(t, tc, "the reported trace_context edit is in repos.yaml")
	trace := r.ManifestEdits[0].Value.(map[string]any)
	assert.Equal(t, tc.InstallationID, trace["installation_id"])
	assert.Equal(t, map[string]any{"active": tc.VerificationKeys.Active}, trace["verification_keys"])

	requireNoTraceSeed(t, fc, doc)
	checkInstallDocumentSchema(t, doc)
}

// When the scaffold pull request already exists, install reports the open
// pull request it updated.
func TestRunReposInstallJSON_ExistingPullRequest(t *testing.T) {
	manifestPath := writeTestManifest(t, testManifestYAML)
	fc := newInstallFakeClient("acme/api")
	const existing = "https://forge.example.com/acme/api/pull/42"
	fc.PullRequests = map[string][]forge.ChangeProposal{"acme/api": {
		{Number: 42, URL: existing, Head: repos.DefaultScaffoldBranch, HeadRepo: "acme/api", Base: "main", Author: fc.AuthenticatedUser},
	}}
	fc.Errors["CreateChangeProposal"] = fmt.Errorf("pr exists: %w", forge.ErrAlreadyExists)

	doc, _, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest:               manifestPath,
		concurrency:            4,
		inferenceProject:       "inf-proj",
		inferenceProjectNumber: "123456789",
		testClient:             fc,
	})
	require.NoError(t, err)

	rep := decodeInstallReport(t, doc)
	require.Len(t, rep.Repos, 1)
	assert.Equal(t, existing, rep.Repos[0].PullRequestURL)
	assert.Empty(t, fc.CreatedProposals)
	checkInstallDocumentSchema(t, doc)
}

// An already-current repository gets no pull request and no repos.yaml
// edit, so neither field appears.
func TestRunReposInstallJSON_UnchangedRepositoryHasNoDeliveryData(t *testing.T) {
	manifestPath := writeTestManifest(t, testManifestYAML)
	fc := newInstallFakeClient("acme/api")
	opts := &reposInstallConfig{
		manifest:               manifestPath,
		concurrency:            4,
		direct:                 true,
		inferenceProject:       "inf-proj",
		inferenceProjectNumber: "123456789",
		testClient:             fc,
	}
	// A first install commits to the default branch, so the second run,
	// which passes no inference flags to rewrite, finds the repository
	// current.
	_, _, err := runInstallJSONCaptured(t, opts)
	require.NoError(t, err)
	opts.inferenceProject, opts.inferenceProjectNumber = "", ""

	doc, _, err := runInstallJSONCaptured(t, opts)
	require.NoError(t, err)

	rep := decodeInstallReport(t, doc)
	require.Len(t, rep.Repos, 1)
	assert.Equal(t, installOutcomeAlreadyCurrent, rep.Repos[0].Outcome)
	assert.NotContains(t, string(doc), `"pull_request_url"`)
	assert.NotContains(t, string(doc), `"manifest_edits"`)
	checkInstallDocumentSchema(t, doc)
}

const deliveryTwoRepoManifestYAML = `version: 1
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

// In a run where one repository is skipped, the other still reports its
// pull request and repos.yaml edits; the skipped one reports neither.
func TestRunReposInstallJSON_PartialFailureKeepsDeliveryData(t *testing.T) {
	manifestPath := writeTestManifest(t, deliveryTwoRepoManifestYAML)
	fc := newInstallFakeClient("acme/api", "acme/web")
	// A hand-authored overlay needs adoption, so acme/web is skipped.
	fc.FileContents[overlayPath("acme/web")] = []byte("kill_switch: false\n# hand-authored\n")

	doc, _, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest:               manifestPath,
		concurrency:            4,
		inferenceProject:       "inf-proj",
		inferenceProjectNumber: "123456789",
		testClient:             fc,
	})
	require.Error(t, err)

	rep := decodeInstallReport(t, doc)
	assert.False(t, rep.Success)
	require.Len(t, rep.Repos, 2)
	api, web := rep.Repos[0], rep.Repos[1]
	require.Equal(t, "api", api.Name)
	assert.Equal(t, installOutcomeInstalled, api.Outcome)
	require.Len(t, fc.CreatedProposals, 1)
	assert.Equal(t, fc.CreatedProposals[0].URL, api.PullRequestURL)
	requireInstallManifestEdits(t, api)

	require.Equal(t, "web", web.Name)
	assert.Equal(t, installOutcomeSkipped, web.Outcome)
	assert.Empty(t, web.PullRequestURL)
	assert.Empty(t, web.ManifestEdits)
	checkInstallDocumentSchema(t, doc)
}

// A repository whose convergence fails after the manifest was written still
// reports the repos.yaml edits install made for it, and no pull request.
func TestRunReposInstallJSON_FailedRepoKeepsManifestEdits(t *testing.T) {
	manifestPath := writeTestManifest(t, testManifestYAML)
	fc := newInstallFakeClient("acme/api")
	fc.Errors["CreateOrUpdateRepoVariable"] = errors.New("simulated variable write failure")

	doc, _, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest:               manifestPath,
		concurrency:            4,
		inferenceProject:       "inf-proj",
		inferenceProjectNumber: "123456789",
		testClient:             fc,
	})
	require.Error(t, err)

	rep := decodeInstallReport(t, doc)
	require.Len(t, rep.Repos, 1)
	assert.Equal(t, installOutcomeFailed, rep.Repos[0].Outcome)
	assert.Empty(t, rep.Repos[0].PullRequestURL)
	requireInstallManifestEdits(t, rep.Repos[0])
	checkInstallDocumentSchema(t, doc)
}

// A command-level convergence error after the manifest write returns no
// repository results, yet the report still carries the repos.yaml edits the
// run persisted, on a failed entry.
func TestRunReposInstallJSON_ConvergeErrorKeepsPersistedManifestEdits(t *testing.T) {
	manifestPath := writeTestManifest(t, testManifestYAML)
	fc := newInstallFakeClient("acme/api")

	doc, _, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest:               manifestPath,
		concurrency:            4,
		inferenceProject:       "inf-proj",
		inferenceProjectNumber: "123456789",
		// Converge rejects a credential that no selected repository uses,
		// before it returns any repository result.
		openAIAPIKey: "sk-unused",
		testClient:   fc,
	})
	require.ErrorContains(t, err, "--openai-api-key was supplied")

	data, readErr := os.ReadFile(manifestPath)
	require.NoError(t, readErr)
	assert.NotEqual(t, testManifestYAML, string(data), "the manifest write happened before the error")

	rep := decodeInstallReport(t, doc)
	assert.False(t, rep.Success)
	require.Len(t, rep.Repos, 1, "repos: %+v", rep.Repos)
	r := rep.Repos[0]
	assert.Equal(t, "acme", r.Owner)
	assert.Equal(t, "api", r.Name)
	assert.Equal(t, "github", r.Forge)
	assert.Equal(t, installOutcomeFailed, r.Outcome)
	assert.Contains(t, r.Error, "--openai-api-key was supplied")
	assert.Equal(t, installJSONSummary{Failed: 1}, rep.Summary)
	requireInstallManifestEdits(t, r)
	checkInstallDocumentSchema(t, doc)
}

// A Forgejo repository with the same owner and name as a GitHub repository is
// a distinct repository: its result does not cover the GitHub repository's
// persisted manifest edits after a command-level error.
func TestInstallJSONReport_ForgejoResultDoesNotHidePersistedEditsOfSameName(t *testing.T) {
	manifestPath := writeTestManifest(t, testManifestYAML)
	m, err := repos.LoadManifest(t.Context(), manifestPath)
	require.NoError(t, err)

	rep := newInstallJSONReport(false)
	rep.setManifest(m)
	rep.setManifestEdits([]repos.ManifestEdit{{Owner: "acme", Repo: "api", Path: `github.repos["acme/api"].config.tracker`, Value: "v"}})
	rep.addForgejo([]repos.ForgejoRepoResult{
		{Selector: "home:acme/api", Alias: "home", Repo: "acme/api", State: repos.ForgejoStateInstalled},
	})

	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, errors.New("converge failed")))

	got := decodeInstallReport(t, buf.Bytes())
	require.Len(t, got.Repos, 2, "repos: %+v", got.Repos)
	assert.Equal(t, repos.ForgeForgejo, got.Repos[0].Forge)
	assert.Equal(t, installOutcomeInstalled, got.Repos[0].Outcome)
	assert.Empty(t, got.Repos[0].ManifestEdits)
	assert.Equal(t, repos.ForgeGitHub, got.Repos[1].Forge)
	assert.Equal(t, installOutcomeFailed, got.Repos[1].Outcome)
	assert.Contains(t, got.Repos[1].Error, "converge failed")
	require.Len(t, got.Repos[1].ManifestEdits, 1)
	checkInstallDocumentSchema(t, buf.Bytes())
}

// A run that stops after planning its manifest edits but before writing
// repos.yaml reports no edit: the manifest does not hold them.
func TestRunReposInstallJSON_UnwrittenManifestEditsAreNotReported(t *testing.T) {
	manifestPath := writeTestManifest(t, testManifestYAML)
	fc := newInstallFakeClient("acme/api")

	opts := &reposInstallConfig{
		manifest:               manifestPath,
		concurrency:            4,
		inferenceProject:       "inf-proj",
		inferenceProjectNumber: "123456789",
		testClient:             fc,
		// No selected repository is vendored, which fails after the
		// edits are planned and before the manifest write.
		fullsendBinary: "fullsend-binary",
	}
	doc, _, err := runInstallJSONCaptured(t, opts)
	require.ErrorContains(t, err, "--fullsend-binary is only used")

	assert.NotContains(t, string(doc), `"manifest_edits"`)
	data, readErr := os.ReadFile(manifestPath)
	require.NoError(t, readErr)
	assert.Equal(t, testManifestYAML, string(data))
	checkInstallDocumentSchema(t, doc)
}

// Text mode records nothing: a nil report ignores pull requests and edits.
func TestInstallJSONReport_NilReportIgnoresDeliveryData(t *testing.T) {
	var rep *installJSONReport
	rep.notePullRequest("acme", "api", "https://forge.example.com/acme/api/pull/1")
	rep.setManifestEdits([]repos.ManifestEdit{{Owner: "acme", Repo: "api", Path: "p", Value: "v"}})
}

// Pull requests are noted concurrently by convergence; every repository
// keeps its own. Free-form strings in edits and URLs are scrubbed.
func TestInstallJSONReport_DeliveryData(t *testing.T) {
	const secret = "sk-delivery-secret"
	rep := newInstallJSONReport(false, secret)
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep.notePullRequest("acme", n, "https://forge.example.com/acme/"+n+"/pull/1")
		}()
	}
	wg.Wait()
	rep.notePullRequest("acme", "a", "")
	rep.setManifestEdits([]repos.ManifestEdit{
		{Owner: "acme", Repo: "a", Path: `github.repos["acme/a"].config.x`, Value: map[string]any{
			"list": []any{secret, 1, true}, secret: "key",
		}},
		{Owner: "acme", Repo: "skipped", Path: `github.repos["acme/skipped"]`, Value: map[string]any{}},
	})
	results := make([]repos.ConvergeResult, 0, len(names))
	for _, n := range names {
		results = append(results, repos.ConvergeResult{Owner: "acme", Repo: n, Converged: true})
	}
	rep.addInstallResults(&repos.Manifest{}, results, nil, []repos.ConvergeResult{
		{Owner: "acme", Repo: "skipped", Error: errors.New("adoption required")},
	})
	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, errors.New("1 repos failed")))
	got := decodeInstallReport(t, buf.Bytes())
	require.Len(t, got.Repos, len(names)+1)
	for _, r := range got.Repos[:len(names)] {
		assert.Equal(t, "https://forge.example.com/acme/"+r.Name+"/pull/1", r.PullRequestURL, "an empty URL keeps the noted one")
	}
	assert.NotContains(t, buf.String(), secret)
	assert.Equal(t, map[string]any{"list": []any{"[REDACTED]", float64(1), true}, "[REDACTED]": "key"}, got.Repos[0].ManifestEdits[0].Value)
	skipped := got.Repos[len(names)]
	assert.Equal(t, installOutcomeSkipped, skipped.Outcome)
	assert.Len(t, skipped.ManifestEdits, 1)
	checkInstallDocumentSchema(t, buf.Bytes())
}
