package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

func reposInstallSchemaPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(lintJSONRepoRoot(t), "docs", "cli", "repos-install.schema.json")
}

// Keep the Go assertions active even when the external validator is absent.
func checkInstallDocumentSchema(t *testing.T, doc []byte) {
	t.Helper()
	t.Run("schema", func(t *testing.T) {
		requireReposInstallSchemaValidator(t)
		require.NoError(t, validateReposInstallJSONInstance(t, doc))
	})
}

func requireReposInstallSchemaValidator(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("schema validation shells out to python3; skipped in -short mode")
	}
	requirePythonJSONSchema(t)
}

func validateReposInstallJSONInstance(t *testing.T, instance []byte) error {
	t.Helper()
	instPath := filepath.Join(t.TempDir(), "instance.json")
	if err := os.WriteFile(instPath, instance, 0o644); err != nil {
		return err
	}
	cmd := exec.Command("python3", "-c", lintJSONSchemaValidatePy, reposInstallSchemaPath(t), instPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("schema validation failed: %w\n%s", err, out)
	}
	return nil
}

// runInstallJSONCaptured keeps the document and progress streams separate.
func runInstallJSONCaptured(t *testing.T, opts *reposInstallConfig, secrets ...string) (doc []byte, stderr string, err error) {
	t.Helper()
	var buf, progress bytes.Buffer
	err = runReposInstallJSON(context.Background(), opts, &buf, &progress, secrets...)
	return buf.Bytes(), progress.String(), err
}

func decodeInstallReport(t *testing.T, doc []byte) *installJSONReport {
	t.Helper()
	var rep installJSONReport
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(&rep))
	require.ErrorIs(t, dec.Decode(new(any)), io.EOF, "stdout must hold exactly one JSON document")
	return &rep
}

func TestReposInstallJSONSchema_VersionConstMatchesFile(t *testing.T) {
	raw, err := os.ReadFile(reposInstallSchemaPath(t))
	require.NoError(t, err)
	var schema struct {
		Properties struct {
			SchemaVersion struct {
				Const float64 `json:"const"`
			} `json:"schema_version"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))
	assert.Equal(t, float64(reposInstallJSONSchemaVersion), schema.Properties.SchemaVersion.Const)
}

func TestReposInstallJSONSchema_OutcomeEnumMatchesCode(t *testing.T) {
	raw, err := os.ReadFile(reposInstallSchemaPath(t))
	require.NoError(t, err)
	var schema struct {
		Defs struct {
			Repo struct {
				Properties struct {
					Outcome struct {
						Enum []string `json:"enum"`
					} `json:"outcome"`
				} `json:"properties"`
			} `json:"repo"`
		} `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))
	assert.ElementsMatch(t, []string{
		installOutcomeInstalled, installOutcomeUpdated, installOutcomeAlreadyCurrent,
		installOutcomeSkipped, installOutcomeFailed,
	}, schema.Defs.Repo.Properties.Outcome.Enum)
}

func installJSONDocsExample(t *testing.T) []byte {
	t.Helper()
	md, err := os.ReadFile(filepath.Join(lintJSONRepoRoot(t), "docs", "cli", "repos.md"))
	require.NoError(t, err)
	_, section, ok := bytes.Cut(md, []byte("\n### JSON output\n"))
	require.True(t, ok, "docs/cli/repos.md must have a JSON output section")
	const start = "```json\n"
	i := bytes.Index(section, []byte(start))
	require.GreaterOrEqual(t, i, 0, "the JSON output section must include a json example")
	rest := section[i+len(start):]
	j := bytes.Index(rest, []byte("\n```"))
	require.GreaterOrEqual(t, j, 0)
	return rest[:j]
}

func TestReposInstallJSONSchema_DocsExample(t *testing.T) {
	requireReposInstallSchemaValidator(t)
	require.NoError(t, validateReposInstallJSONInstance(t, installJSONDocsExample(t)))
}

func TestReposInstallJSONSchema_RejectsUnknownAction(t *testing.T) {
	requireReposInstallSchemaValidator(t)
	doc := `{"schema_version":1,"dry_run":false,"success":true,
"summary":{"installed":0,"updated":1,"already_current":0,"skipped":0,"failed":0},
"repos":[{"forge":"github","owner":"acme","name":"api","outcome":"updated",
"actions":[{"component":"workflow","action":"would-update"}]}]}`
	require.Error(t, validateReposInstallJSONInstance(t, []byte(doc)))
}

func TestReposInstallCmd_JSONFlag(t *testing.T) {
	cmd := newReposInstallCmd()
	f := cmd.Flags().Lookup("json")
	require.NotNil(t, f)
	assert.Equal(t, "false", f.DefValue)

	root := newRootCmd()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	const token = "test-gitlab-flag-token"
	root.SetArgs([]string{"repos", "install", "--json", "--gitlab-token", token, "--manifest", filepath.Join(t.TempDir(), token+".yaml")})
	require.Error(t, root.Execute())
	got := decodeInstallReport(t, stdout.Bytes())
	assert.False(t, got.Success)
	assert.Contains(t, got.Error, "loading manifest")
	assert.Contains(t, got.Error, "[REDACTED].yaml")
	assert.NotContains(t, stdout.String(), token)
	assert.Empty(t, got.Repos)
}

func TestInstallJSONReport_RejectsUnpublishedAction(t *testing.T) {
	rep := newInstallJSONReport(false)
	rep.addInstallResults(&repos.Manifest{}, []repos.ConvergeResult{{
		Owner: "acme", Repo: "api", Actions: []repos.ComponentAction{{Component: "hook", Action: "would-grant"}},
	}}, nil, nil)
	var buf bytes.Buffer
	require.ErrorContains(t, rep.write(&buf, nil), "outside the published JSON schema")
	got := decodeInstallReport(t, buf.Bytes())
	assert.False(t, got.Success)
	assert.Equal(t, 1, got.Summary.Failed)
	assert.NotContains(t, buf.String(), "would-grant")
	assert.Equal(t, "error", got.Repos[0].Actions[0].Action)
}

func TestInstallJSONReport_MasksGitLabEnvAndEscapedCredentials(t *testing.T) {
	const token = "test+token /with:escapes"
	t.Setenv("GITLAB_TOKEN", token)
	q, p := url.QueryEscape(token), url.PathEscape(token)
	rep := newInstallJSONReport(false)
	rep.addInstallResults(&repos.Manifest{}, []repos.ConvergeResult{{
		Owner: token, Repo: p, Actions: []repos.ComponentAction{{
			Component: "file/" + q, Action: "update", Detail: p, Current: &q, New: &p,
		}},
	}}, nil, []repos.ConvergeResult{{Owner: token, Repo: "skip", Error: errors.New(p)}})
	rep.addForgejo([]repos.ForgejoRepoResult{{Alias: q, Repo: "owner/" + q, State: repos.ForgejoStateError, Detail: p}})
	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, errors.New(q)))
	got := decodeInstallReport(t, buf.Bytes())
	assert.Equal(t, "[REDACTED]", got.Error)
	for _, value := range []string{token, q, p} {
		assert.NotContains(t, buf.String(), value)
	}
	assert.Contains(t, buf.String(), "file/[REDACTED]")
}

func TestRunReposInstallJSON_DryRun(t *testing.T) {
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

	assert.Contains(t, stderr, "Dry-run: previewing convergence")
	assert.Contains(t, stderr, "Install complete")

	rep := decodeInstallReport(t, doc)
	assert.Equal(t, reposInstallJSONSchemaVersion, rep.SchemaVersion)
	assert.True(t, rep.DryRun)
	assert.True(t, rep.Success)
	assert.Empty(t, rep.Error)
	require.Len(t, rep.Repos, 1)
	r := rep.Repos[0]
	assert.Equal(t, "github", r.Forge)
	assert.Equal(t, "acme", r.Owner)
	assert.Equal(t, "api", r.Name)
	assert.Equal(t, installOutcomeInstalled, r.Outcome)
	assert.NotEmpty(t, r.Actions)
	assert.Equal(t, installJSONSummary{Installed: 1}, rep.Summary)

	// The documented example abbreviates this run's action list.
	example := decodeInstallReport(t, installJSONDocsExample(t))
	require.Len(t, example.Repos, 1)
	assert.Equal(t, rep.Summary, example.Summary)
	assert.Equal(t, rep.DryRun, example.DryRun)
	assert.Equal(t, r.Forge, example.Repos[0].Forge)
	assert.Equal(t, r.Owner, example.Repos[0].Owner)
	assert.Equal(t, r.Name, example.Repos[0].Name)
	assert.Equal(t, r.Outcome, example.Repos[0].Outcome)
	assert.Subset(t, r.Actions, example.Repos[0].Actions)
	editPaths := func(r installJSONRepo) []string {
		var paths []string
		for _, e := range r.ManifestEdits {
			paths = append(paths, e.Path)
		}
		return paths
	}
	assert.Equal(t, editPaths(r), editPaths(example.Repos[0]))
	assert.Equal(t, r.ManifestEdits[1], example.Repos[0].ManifestEdits[1], "the tracker default is shown as install writes it")

	checkInstallDocumentSchema(t, doc)
}

func TestRunReposInstallJSON_FailedRepo(t *testing.T) {
	manifestPath := writeTestManifest(t, testManifestYAML)
	fc := newInstallFakeClient("acme/api")
	fc.Errors["CreateOrUpdateRepoVariable"] = errors.New("simulated variable write failure for sk-test-secret-value")

	doc, _, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest:    manifestPath,
		concurrency: 4,
		testClient:  fc,
	}, "sk-test-secret-value")
	require.Error(t, err)

	rep := decodeInstallReport(t, doc)
	assert.False(t, rep.DryRun)
	assert.False(t, rep.Success)
	assert.Contains(t, rep.Error, "repos failed")
	require.Len(t, rep.Repos, 1)
	assert.Equal(t, installOutcomeFailed, rep.Repos[0].Outcome)
	assert.NotEmpty(t, rep.Repos[0].Error)
	assert.Equal(t, 1, rep.Summary.Failed)
	assert.NotContains(t, string(doc), "sk-test-secret-value", "a command-line secret must never appear")

	checkInstallDocumentSchema(t, doc)
}

func TestRunReposInstallJSON_EarlyErrorStillWritesDocument(t *testing.T) {
	doc, _, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest:    "/nonexistent/repos.yaml",
		concurrency: 4,
		testClient:  newInstallFakeClient(),
	})
	require.Error(t, err)

	rep := decodeInstallReport(t, doc)
	assert.False(t, rep.Success)
	assert.Contains(t, rep.Error, "loading manifest")
	assert.NotNil(t, rep.Repos)
	assert.Empty(t, rep.Repos)
	assert.Contains(t, string(doc), `"repos": []`)
}

type installJSONFailingWriter struct{ err error }

func (w installJSONFailingWriter) Write([]byte) (int, error) { return 0, w.err }

// When the report write fails as well as the run, both errors are returned.
func TestRunReposInstallJSON_ReportWriteFailureKeepsRunError(t *testing.T) {
	writeErr := errors.New("stdout closed")
	err := runReposInstallJSON(context.Background(), &reposInstallConfig{
		manifest:    "/nonexistent/repos.yaml",
		concurrency: 4,
		testClient:  newInstallFakeClient(),
	}, installJSONFailingWriter{err: writeErr}, io.Discard)
	require.Error(t, err)
	assert.ErrorIs(t, err, writeErr)
	assert.Contains(t, err.Error(), "loading manifest")
}

// A repository whose trigger-account containment failed is reported even
// when a later preflight ends the run before convergence.
func TestRunReposInstallJSON_ContainmentFailureSurvivesLaterPreflightFailure(t *testing.T) {
	manifestPath := writeTestManifest(t, triggerInstallManifest)
	fc := newTriggerInstallFake(t)

	opts := gitlabInstallOpts(manifestPath, fc)
	// A WIF provider without a GCP project fails the effective
	// infrastructure preflight, after containment.
	opts.inferenceProject = ""
	opts.inferenceWIFProvider = "projects/123456789/locations/global/workloadIdentityPools/pool/providers/prov"
	opts.testContainTriggerAccount = func(context.Context, forge.Client, string, string) error {
		return errors.New("restoring Developer access")
	}

	doc, _, err := runInstallJSONCaptured(t, opts)
	require.ErrorContains(t, err, "effective infrastructure preflight")

	rep := decodeInstallReport(t, doc)
	assert.False(t, rep.Success)
	require.Len(t, rep.Repos, 1)
	assert.Equal(t, "gitlab", rep.Repos[0].Forge)
	assert.Equal(t, installOutcomeFailed, rep.Repos[0].Outcome)
	assert.Contains(t, rep.Repos[0].Error, "restoring Developer access")
	assert.Equal(t, 1, rep.Summary.Failed)
}

// A repository skipped for adoption is reported even when a later preflight
// ends the run before convergence.
func TestRunReposInstallJSON_AdoptionSkipSurvivesLaterPreflightFailure(t *testing.T) {
	manifestPath := writeTestManifest(t, githubUnmanagedManifestYAML)
	fc := newInstalledFakeClientCLI("acme/api")
	fc.FileContents[overlayPath("acme/api")] = []byte("kill_switch: false\n# hand-authored\n")

	opts := githubManagedInstallOpts(manifestPath, fc)
	// A vendoring flag with no vendored repository selected fails after the
	// adoption preflight.
	opts.fullsendBinary = "fullsend-binary"

	doc, _, err := runInstallJSONCaptured(t, opts)
	require.ErrorContains(t, err, "--fullsend-binary is only used")
	require.NotContains(t, err.Error(), "adoption required")

	rep := decodeInstallReport(t, doc)
	assert.False(t, rep.Success)
	require.Len(t, rep.Repos, 1)
	assert.Equal(t, "github", rep.Repos[0].Forge)
	assert.Equal(t, installOutcomeSkipped, rep.Repos[0].Outcome)
	assert.Contains(t, rep.Repos[0].Error, "adoption required")
	assert.Equal(t, 1, rep.Summary.Skipped)
}

func TestInstallJSONReport_Outcomes(t *testing.T) {
	m := &repos.Manifest{
		Version: 1,
		GitHub: &repos.PlatformConfig{Repos: []repos.RepoEntry{
			{Name: "acme/installed"}, {Name: "acme/updated"}, {Name: "acme/current"},
			{Name: "acme/converge-failed"}, {Name: "acme/role-failed"}, {Name: "acme/skipped"},
		}},
		GitLab: &repos.PlatformConfig{Repos: []repos.RepoEntry{{Name: "group/contained"}}},
	}
	val := "custom-set"
	results := []repos.ConvergeResult{
		{Owner: "acme", Repo: "installed", Installed: true},
		{Owner: "acme", Repo: "updated", Converged: true, Actions: []repos.ComponentAction{
			{Component: "var:FULLSEND_APP_SET", Action: "update", Detail: "set FULLSEND_APP_SET = custom-set", New: &val},
		}},
		{Owner: "acme", Repo: "current", AlreadyCurrent: true},
		{Owner: "acme", Repo: "converge-failed", Installed: true, Error: errors.New("boom with tok-123")},
		{Owner: "acme", Repo: "role-failed", Installed: true},
	}
	failures := [][]repos.ConvergeResult{
		{{Owner: "acme", Repo: "converge-failed", Error: errors.New("boom with tok-123; webhook safety")}},
		{{Owner: "acme", Repo: "role-failed", Installed: true, Error: errors.New("role provisioning")}},
		{{Owner: "group", Repo: "contained", Error: errors.New("GitLab trigger account recovery: x")}},
	}
	skipped := []repos.ConvergeResult{{Owner: "acme", Repo: "skipped", Error: errors.New("adoption required")}}

	rep := newInstallJSONReport(false, "tok-123")
	rep.addInstallResults(m, results, failures, skipped)
	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, errors.New("4 repos failed")))

	got := decodeInstallReport(t, buf.Bytes())
	byName := make(map[string]installJSONRepo)
	for _, r := range got.Repos {
		byName[r.Owner+"/"+r.Name] = r
	}
	assert.Equal(t, installOutcomeInstalled, byName["acme/installed"].Outcome)
	assert.Equal(t, installOutcomeUpdated, byName["acme/updated"].Outcome)
	assert.Equal(t, installOutcomeAlreadyCurrent, byName["acme/current"].Outcome)
	assert.Equal(t, installOutcomeFailed, byName["acme/converge-failed"].Outcome)
	assert.Equal(t, "boom with [REDACTED]; webhook safety", byName["acme/converge-failed"].Error)
	assert.Equal(t, installOutcomeFailed, byName["acme/role-failed"].Outcome)
	assert.Equal(t, "role provisioning", byName["acme/role-failed"].Error)
	assert.Equal(t, installOutcomeFailed, byName["group/contained"].Outcome)
	assert.Equal(t, "gitlab", byName["group/contained"].Forge)
	assert.Equal(t, installOutcomeSkipped, byName["acme/skipped"].Outcome)
	assert.Equal(t, "adoption required", byName["acme/skipped"].Error)
	assert.Equal(t, "github", byName["acme/skipped"].Forge)

	upd := byName["acme/updated"]
	require.Len(t, upd.Actions, 1)
	assert.Nil(t, upd.Actions[0].Current)
	require.NotNil(t, upd.Actions[0].New)
	assert.Equal(t, "custom-set", *upd.Actions[0].New)

	assert.Equal(t, installJSONSummary{Installed: 1, Updated: 1, AlreadyCurrent: 1, Skipped: 1, Failed: 3}, got.Summary)
	assert.False(t, got.Success)
	assert.NotContains(t, buf.String(), "tok-123")

	// Entries are sorted by owner and name.
	var names []string
	for _, r := range got.Repos {
		names = append(names, r.Owner+"/"+r.Name)
	}
	assert.True(t, sortedStrings(names), "repos must be sorted: %v", names)

	checkInstallDocumentSchema(t, buf.Bytes())
}

// A repository in both the failures and the skipped list is reported once,
// as failed: failed wins over skipped, and the summary counts one repository.
func TestInstallJSONReport_FailedWinsOverSkippedForTheSameRepo(t *testing.T) {
	m := &repos.Manifest{
		Version: 1,
		GitLab:  &repos.PlatformConfig{Repos: []repos.RepoEntry{{Name: "group/both"}}},
	}
	failures := [][]repos.ConvergeResult{
		{{Owner: "group", Repo: "both", Error: errors.New("GitLab trigger account recovery: x")}},
	}
	skipped := []repos.ConvergeResult{
		{Owner: "group", Repo: "both", Error: errors.New("trace keys refused")},
	}

	rep := newInstallJSONReport(false)
	rep.addInstallResults(m, nil, failures, skipped)
	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, errors.New("1 repos failed")))

	got := decodeInstallReport(t, buf.Bytes())
	require.Len(t, got.Repos, 1, "one entry per repository: %+v", got.Repos)
	assert.Equal(t, installOutcomeFailed, got.Repos[0].Outcome)
	assert.Equal(t, "GitLab trigger account recovery: x", got.Repos[0].Error)
	assert.Equal(t, installJSONSummary{Failed: 1}, got.Summary)
}

// Known secret values are masked in every string an action carries, and a
// trace key ID, which is not a secret, is left as it is.
func TestInstallJSONReport_RedactsKnownSecretsButNotKeyIDs(t *testing.T) {
	const secret = "tok-secret-123"
	const keyID = "e5aeb2c4d6f8a0b1c3d5e7f9a1b3c5d7"
	m := &repos.Manifest{
		Version: 1,
		GitHub:  &repos.PlatformConfig{Repos: []repos.RepoEntry{{Name: "acme/api"}}},
	}
	current := "old-" + secret
	next := "new-" + secret
	keyCurrent, keyNew := keyID, keyID+"00"
	results := []repos.ConvergeResult{{Owner: "acme", Repo: "api", Converged: true, Actions: []repos.ComponentAction{
		{Component: "var:FULLSEND_X", Action: "update", Detail: "set X from " + secret, Current: &current, New: &next},
		{Component: "var:FULLSEND_TRACE_SIGNING_KEY_ID", Action: "update", Detail: "key ID " + keyID, Current: &keyCurrent, New: &keyNew},
	}}}

	rep := newInstallJSONReport(false, secret)
	rep.addInstallResults(m, results, nil, nil)
	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, nil))
	assert.NotContains(t, buf.String(), secret)

	got := decodeInstallReport(t, buf.Bytes())
	require.Len(t, got.Repos, 1)
	require.Len(t, got.Repos[0].Actions, 2)
	secretAction, keyAction := got.Repos[0].Actions[0], got.Repos[0].Actions[1]
	assert.Equal(t, "set X from [REDACTED]", secretAction.Detail)
	require.NotNil(t, secretAction.Current)
	require.NotNil(t, secretAction.New)
	assert.Equal(t, "old-[REDACTED]", *secretAction.Current)
	assert.Equal(t, "new-[REDACTED]", *secretAction.New)
	assert.Equal(t, "key ID "+keyID, keyAction.Detail)
	require.NotNil(t, keyAction.Current)
	require.NotNil(t, keyAction.New)
	assert.Equal(t, keyID, *keyAction.Current)
	assert.Equal(t, keyID+"00", *keyAction.New)
}

// A known secret in a repository owner, name, instance or action
// component is redacted too, not only in free-form text.
func TestInstallJSONReport_RedactsKnownSecretsInIdentifiers(t *testing.T) {
	const secret = "tok-secret-123"
	m := &repos.Manifest{
		Version: 1,
		GitHub:  &repos.PlatformConfig{Repos: []repos.RepoEntry{{Name: "acme/api"}}},
	}
	results := []repos.ConvergeResult{{Owner: "own-" + secret, Repo: "repo-" + secret, Converged: true, Actions: []repos.ComponentAction{
		{Component: "file:" + secret, Action: "update"},
	}}}
	rep := newInstallJSONReport(false, secret)
	rep.addInstallResults(m, results, nil, nil)
	rep.addForgejo([]repos.ForgejoRepoResult{
		{Alias: "inst-" + secret, Repo: "o-" + secret + "/n-" + secret, State: repos.ForgejoStateUpToDate},
	})
	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, nil))
	assert.NotContains(t, buf.String(), secret)
	assert.Contains(t, buf.String(), "own-[REDACTED]")
	assert.Contains(t, buf.String(), "inst-[REDACTED]")
	assert.Contains(t, buf.String(), "file:[REDACTED]")
}

// The same owner and name on two Forgejo instances stay distinguishable by
// instance, each with its own outcome.
func TestInstallJSONReport_ForgejoInstancesWithSameRepo(t *testing.T) {
	rep := newInstallJSONReport(false)
	rep.addForgejo([]repos.ForgejoRepoResult{
		{Selector: "forgejo:home/org/app", Alias: "home", Repo: "org/app", State: repos.ForgejoStateInstalled},
		{Selector: "forgejo:code-berg/org/app", Alias: "code-berg", Repo: "org/app", State: repos.ForgejoStateError, Err: errors.New("boom")},
	})
	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, nil))
	got := decodeInstallReport(t, buf.Bytes())
	require.Len(t, got.Repos, 2)
	assert.Equal(t, "code-berg", got.Repos[0].Instance)
	assert.Equal(t, installOutcomeFailed, got.Repos[0].Outcome)
	assert.Equal(t, "home", got.Repos[1].Instance)
	assert.Equal(t, installOutcomeInstalled, got.Repos[1].Outcome)
	checkInstallDocumentSchema(t, buf.Bytes())
}

// Entries with the same owner and name on two forges stay separate and sort
// by forge.
func TestInstallJSONReport_SortsSameOwnerAndNameByForge(t *testing.T) {
	rep := newInstallJSONReport(false)
	rep.addForgejo([]repos.ForgejoRepoResult{
		{Selector: "code:acme/api", Repo: "acme/api", State: repos.ForgejoStateUpToDate},
	})
	// The same owner and name on a second forge, added after the Forgejo
	// entry so insertion order differs from the expected order.
	rep.Repos = append(rep.Repos,
		installJSONRepo{Forge: repos.ForgeGitLab, Owner: "acme", Name: "api", Outcome: installOutcomeInstalled},
		installJSONRepo{Forge: repos.ForgeGitHub, Owner: "acme", Name: "api", Outcome: installOutcomeUpdated},
	)
	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, nil))

	got := decodeInstallReport(t, buf.Bytes())
	var forges []string
	for _, r := range got.Repos {
		forges = append(forges, r.Forge)
	}
	assert.Equal(t, []string{repos.ForgeForgejo, repos.ForgeGitHub, repos.ForgeGitLab}, forges)
}

func sortedStrings(s []string) bool {
	for i := 1; i < len(s); i++ {
		if s[i-1] > s[i] {
			return false
		}
	}
	return true
}

func TestInstallJSONReport_Forgejo(t *testing.T) {
	rep := newInstallJSONReport(true)
	rep.addForgejo([]repos.ForgejoRepoResult{
		{Selector: "code:acme/new", Repo: "acme/new", State: repos.ForgejoStateInstalled},
		{Selector: "code:acme/up", Repo: "acme/up", State: repos.ForgejoStateUpgraded},
		{Selector: "code:acme/same", Repo: "acme/same", State: repos.ForgejoStateUpToDate},
		{Selector: "code:acme/bad", Repo: "acme/bad", State: repos.ForgejoStateError, Err: errors.New("conflict"), Detail: "conflict"},
		{Selector: "code:acme/detail", Repo: "acme/detail", State: repos.ForgejoStateError, Detail: "no host"},
	})
	var buf bytes.Buffer
	require.NoError(t, rep.write(&buf, nil))
	got := decodeInstallReport(t, buf.Bytes())
	outcomes := make(map[string]installJSONRepo)
	for _, r := range got.Repos {
		assert.Equal(t, "forgejo", r.Forge)
		assert.Empty(t, r.Actions)
		outcomes[r.Name] = r
	}
	assert.Equal(t, installOutcomeInstalled, outcomes["new"].Outcome)
	assert.Equal(t, installOutcomeUpdated, outcomes["up"].Outcome)
	assert.Equal(t, installOutcomeAlreadyCurrent, outcomes["same"].Outcome)
	assert.Equal(t, installOutcomeFailed, outcomes["bad"].Outcome)
	assert.Equal(t, "conflict", outcomes["bad"].Error)
	assert.Equal(t, "no host", outcomes["detail"].Error)
	assert.True(t, got.DryRun)
	assert.True(t, got.Success)
	assert.Equal(t, installJSONSummary{Installed: 1, Updated: 1, AlreadyCurrent: 1, Failed: 2}, got.Summary)
}

func TestRunReposInstall_TextOutputUnchanged(t *testing.T) {
	var progress bytes.Buffer
	err := runReposInstallWithReport(context.Background(), &reposInstallConfig{
		manifest: writeTestManifest(t, testManifestYAML), concurrency: 4, dryRun: true,
		inferenceProject: "inf-proj", inferenceProjectNumber: "123456789",
		testClient: newInstallFakeClient("acme/api"),
	}, nil, &progress)
	require.NoError(t, err)
	remaining := progress.String()
	for _, marker := range []string{"Loading manifest", "Dry-run: previewing convergence", "[acme/api] Would install", "Install complete: 1 installed"} {
		_, after, ok := strings.Cut(remaining, marker)
		require.True(t, ok, "missing progress marker %q in %s", marker, remaining)
		remaining = after
	}
	assert.NotContains(t, progress.String(), "schema_version")
}

func TestRunReposInstallJSON_ForgejoProgress(t *testing.T) {
	home := newForgejoServer(t, "/forgejo")
	other := newForgejoServer(t, "")
	doc, progress, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest: writeTestManifest(t, forgejoCLIManifest(home, other)), concurrency: 4,
		repoFilter:  []string{"forgejo:home/org/app", "org/lib"},
		testForgejo: forgejoEnv(map[string]string{"FULLSEND_FORGEJO_HOME_TOKEN": "home-tok"}),
	})
	require.NoError(t, err)
	got := decodeInstallReport(t, doc)
	assert.True(t, got.Success)
	require.Len(t, got.Repos, 2)
	assert.Contains(t, progress, "FORGEJO REPO")
	for i, name := range []string{"app", "lib"} {
		assert.Equal(t, "home", got.Repos[i].Instance)
		assert.Equal(t, name, got.Repos[i].Name)
		assert.Contains(t, progress, "forgejo:home/org/"+name)
	}
	checkInstallDocumentSchema(t, doc)
}

// Keep a complete wire-format check active under -short and without Python.
// Populate the output types directly so no producer can hide a scrubber gap.
func TestInstallJSONReport_WireFormatAndEnvironmentCredentials(t *testing.T) {
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "FORGEJO_TOKEN", "GITLAB_TOKEN", "OPENAI_API_KEY", "JIRA_TOKEN", "FULLSEND_JIRA_TOKEN", "JIRA_CLIENT_SECRET", "FULLSEND_JIRA_CLIENT_SECRET"} {
		t.Run(key, func(t *testing.T) {
			const secret = "test-private-value"
			t.Setenv(key, secret)
			current := secret
			rep := newInstallJSONReport(true)
			rep.Repos = []installJSONRepo{{
				Forge: "gitlab", Owner: "group", Name: "repo", Outcome: installOutcomeFailed, Error: secret,
				Actions: []installJSONAction{{Component: "variable/key", Action: "update", Detail: "trace id 1234567890abcdef " + secret, Current: &current, New: &current}},
			}}
			var buf bytes.Buffer
			require.NoError(t, rep.write(&buf, errors.New(secret)))
			assert.Equal(t, secret, current, "scrubbing must not mutate producer values")
			assert.JSONEq(t, `{
				"schema_version":1,"dry_run":true,"success":false,"error":"[REDACTED]",
				"summary":{"installed":0,"updated":0,"already_current":0,"skipped":0,"failed":1},
				"repos":[{"forge":"gitlab","owner":"group","name":"repo","outcome":"failed","error":"[REDACTED]",
					"actions":[{"component":"variable/key","action":"update","detail":"trace id 1234567890abcdef [REDACTED]","current":"[REDACTED]","new":"[REDACTED]"}]}]
			}`, buf.String())
		})
	}
}

func TestInstallJSONReport_GitHubCredentials(t *testing.T) {
	const primary = "synthetic-primary+/token"
	const secondary = "synthetic-secondary+/token"
	const fallback = "synthetic-fallback+/token"
	for _, tc := range []struct {
		name, gh, github string
		want             []string
		calls            int
	}{
		{"both environment tokens", primary, secondary, []string{primary, secondary}, 0},
		{"gh auth fallback", "", "", []string{fallback}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GH_TOKEN", tc.gh)
			t.Setenv("GITHUB_TOKEN", tc.github)
			old := ghAuthTokenFn
			t.Cleanup(func() { ghAuthTokenFn = old })
			calls := 0
			ghAuthTokenFn = func() ([]byte, error) {
				calls++
				return []byte(fallback + "\n"), nil
			}
			rep := newInstallJSONReport(false)
			clients := newForgeClientFactoryWithRedaction("synthetic-lab", nil, rep.noteCredential)
			_, err := clients.ConfigFor(repos.ForgeGitLab)
			require.NoError(t, err)
			require.Zero(t, calls, "a GitLab install must not query gh")
			for range 2 {
				_, err = clients.ConfigFor(repos.ForgeGitHub)
				require.NoError(t, err)
			}
			require.Equal(t, tc.calls, calls, "redaction must reuse the client credential")
			var parts []string
			for _, secret := range tc.want {
				parts = append(parts, secret, url.QueryEscape(secret), url.PathEscape(secret))
			}
			msg := "transport: " + strings.Join(parts, " ")
			rep.Repos = []installJSONRepo{{Forge: "github", Owner: "acme", Name: "api", Outcome: installOutcomeFailed, Error: msg}}
			var buf bytes.Buffer
			require.NoError(t, rep.write(&buf, errors.New(msg)))
			got := decodeInstallReport(t, buf.Bytes())
			require.Len(t, got.Repos, 1)
			want := "transport:" + strings.Repeat(" [REDACTED]", len(parts))
			assert.Equal(t, want, got.Error)
			assert.Equal(t, want, got.Repos[0].Error)
		})
	}
}

func TestRunReposInstallJSON_MasksSelectedForgejoToken(t *testing.T) {
	home := newForgejoServer(t, "/forgejo")
	other := newForgejoServer(t, "")
	const secret = "synthetic-forgejo+/token"
	hooks := forgejoEnv(map[string]string{"FULLSEND_FORGEJO_HOME_TOKEN": secret})
	hooks.newClient = func(_, token string) (repos.ForgejoFileClient, error) {
		return nil, fmt.Errorf("transport: %s %s", token, url.QueryEscape(token))
	}
	doc, _, err := runInstallJSONCaptured(t, &reposInstallConfig{
		manifest: writeTestManifest(t, forgejoCLIManifest(home, other)), concurrency: 4,
		repoFilter: []string{"forgejo:home/org/app"}, testForgejo: hooks,
	})
	require.Error(t, err)
	got := decodeInstallReport(t, doc)
	assert.Contains(t, got.Error, "transport: [REDACTED] [REDACTED]")
	assert.NotContains(t, string(doc), secret)
	assert.NotContains(t, string(doc), url.QueryEscape(secret))
}

func TestRunReposInstallJSON_PreviewCLIPrerequisite(t *testing.T) {
	// Keep this test sequential. It temporarily overrides the process-wide build metadata.
	originalSHA, originalVersion, override := commitSHA, version, upstreamRefOverride
	t.Cleanup(func() { commitSHA, version, upstreamRefOverride = originalSHA, originalVersion, override })
	commitSHA, version, upstreamRefOverride = strings.Repeat("a", 40), "v0.9.0", ""
	fc := newInstallFakeClient("acme/api", "acme/web")
	opts := &reposInstallConfig{
		manifest: writeTestManifest(t, deliveryTwoRepoManifestYAML), concurrency: 1, direct: true,
		inferenceProject: "inf-proj", inferenceProjectNumber: "123456789", testClient: fc,
	}
	_, _, err := runInstallJSONCaptured(t, opts)
	require.NoError(t, err)
	// Only web has a repository change. Both need a newer CLI.
	delete(fc.VariableValues, "acme/web/FULLSEND_MINT_URL")
	opts.inferenceProject, opts.inferenceProjectNumber, opts.dryRun = "", "", true
	doc, _, err := runInstallJSONCaptured(t, opts)
	require.NoError(t, err)
	report := decodeInstallReport(t, doc)
	require.True(t, report.Success)
	require.Len(t, report.Repos, 2)
	outcomes := map[string]string{}
	for _, row := range report.Repos {
		outcomes[row.Name] = row.Outcome
		var pending []string
		for _, a := range row.Actions {
			if a.Component == "prerequisite:cli-version" {
				pending = append(pending, a.Action)
			}
		}
		assert.Equal(t, []string{repos.ActionPending}, pending, row.Name)
	}
	assert.Equal(t, map[string]string{"api": installOutcomeAlreadyCurrent, "web": installOutcomeUpdated}, outcomes)
	checkInstallDocumentSchema(t, doc)

	// A version string alone does not identify a release build.
	commitSHA = "dev"
	doc, _, err = runInstallJSONCaptured(t, opts)
	require.NoError(t, err)
	report = decodeInstallReport(t, doc)
	require.Len(t, report.Repos, 2)
	for _, row := range report.Repos {
		assert.Equal(t, outcomes[row.Name], row.Outcome)
		var prerequisites []string
		for _, action := range row.Actions {
			if strings.HasPrefix(action.Component, "prerequisite:") {
				prerequisites = append(prerequisites, action.Component)
				assert.Equal(t, repos.ActionPending, action.Action)
			}
		}
		assert.Equal(t, []string{"prerequisite:cli-version-unknown"}, prerequisites, row.Name)
	}
}

func TestRunReposInstallJSON_PreviewMissingSecrets(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lookupErr error
		dryRun    bool
		want      []string
	}{
		{"confirmed", nil, true, []string{"missing-secret:FULLSEND_GCP_PROJECT_ID", "missing-secret:FULLSEND_GCP_WIF_PROVIDER"}},
		{"unreadable", forge.ErrForbidden, true, nil},
		{"live install", nil, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newInstallFakeClient("acme/api")
			if tc.lookupErr != nil {
				fc.Errors["RepoSecretExists"] = tc.lookupErr
			}
			doc, _, err := runInstallJSONCaptured(t, &reposInstallConfig{
				manifest: writeTestManifest(t, testManifestYAML), concurrency: 1, dryRun: tc.dryRun, testClient: fc,
			})
			require.Error(t, err)
			report := decodeInstallReport(t, doc)
			require.False(t, report.Success)
			assert.Empty(t, fc.CreatedSecrets)
			assert.Empty(t, fc.CommittedFiles)
			assert.Empty(t, fc.CommittedFilesToBranch)
			if tc.lookupErr != nil {
				// Secret inspection can fail during preflight, before a
				// repository result exists. Never label that as absence.
				assert.NotContains(t, string(doc), "missing-secret:")
				assert.NotEmpty(t, report.Error)
				checkInstallDocumentSchema(t, doc)
				return
			}
			require.Len(t, report.Repos, 1)
			require.Equal(t, installOutcomeFailed, report.Repos[0].Outcome)
			var got []string
			for _, action := range report.Repos[0].Actions {
				if strings.HasPrefix(action.Component, "missing-secret:") {
					assert.Equal(t, "error", action.Action)
					assert.Nil(t, action.Current)
					assert.Nil(t, action.New)
					got = append(got, action.Component)
				}
			}
			assert.ElementsMatch(t, tc.want, got)
			checkInstallDocumentSchema(t, doc)
		})
	}
}
