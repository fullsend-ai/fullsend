package repos

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

const (
	jiraCallerKey  = "acme/api/" + scaffold.JiraPollCallerPath
	userJiraCaller = "name: fullsend Jira poll\non:\n  schedule:\n    - cron: \"*/5 * * * *\"\n"
	unrelatedKey   = "acme/api/.github/workflows/ci.yml"
	unrelatedFlow  = "name: ci\non: push\n"
)

type renderedJiraPollCaller struct {
	Jobs map[string]struct {
		Secrets map[string]string `yaml:"secrets"`
	} `yaml:"jobs"`
}

// stagedJiraCaller returns the Jira poll caller entry the spy received, if
// any.
func stagedJiraCaller(t *testing.T, spy *spyScaffoldCommit) (forge.TreeFile, bool) {
	t.Helper()
	spy.mu.Lock()
	defer spy.mu.Unlock()
	var found []forge.TreeFile
	for _, f := range spy.files {
		if f.Path == scaffold.JiraPollCallerPath {
			found = append(found, f)
		}
	}
	require.LessOrEqual(t, len(found), 1, "the caller is staged at most once")
	if len(found) == 0 {
		return forge.TreeFile{}, false
	}
	return found[0], true
}

// assertNoUnrelatedFiles checks that a run never stages unrelated workflow
// files.
func assertNoUnrelatedFiles(t *testing.T, spy *spyScaffoldCommit) {
	t.Helper()
	spy.mu.Lock()
	defer spy.mu.Unlock()
	for _, f := range spy.files {
		assert.NotEqual(t, ".github/workflows/ci.yml", f.Path)
	}
}

// runJiraConverge converges acme/api with raw as its repository config.
func runJiraConverge(t *testing.T, fc *forge.FakeClient, raw string, mutate func(*ConvergeConfig)) (*ConvergeResult, *spyScaffoldCommit) {
	t.Helper()
	cr, spy, _ := runJiraConvergeWarnings(t, fc, raw, mutate)
	return cr, spy
}

// runJiraConvergeWarnings is runJiraConverge that also returns the
// warnings the run reported, one per line.
func runJiraConvergeWarnings(t *testing.T, fc *forge.FakeClient, raw string, mutate func(*ConvergeConfig)) (*ConvergeResult, *spyScaffoldCommit, string) {
	t.Helper()
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(jiraManifest(t, raw)))
	if mutate != nil {
		mutate(&cfg)
	}
	spy := &spyScaffoldCommit{}
	var mu sync.Mutex
	var warnings []string
	progress := func(_, phase, message string) {
		if phase == "warning" {
			mu.Lock()
			defer mu.Unlock()
			warnings = append(warnings, message)
		}
	}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), spy.fn(), progress)
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	return &result.Results[0], spy, strings.Join(warnings, "\n")
}

func TestConverge_GitHubJiraPoll_FreshInstallCommitsCaller(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	fc.FileContents[unrelatedKey] = []byte(unrelatedFlow)
	cfg := convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig))
	cfg.JiraToken = testJiraToken
	spy := &spyScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), spy.fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed(), "results: %+v", result.Results)

	f, ok := stagedJiraCaller(t, spy)
	require.True(t, ok, "the caller joins the install commit")
	assert.False(t, f.Delete)
	assert.Equal(t, "100644", f.Mode)
	assert.True(t, scaffold.IsManagedJiraPollCaller(f.Content))
	assert.Contains(t, string(f.Content), "reusable-poll-jira.yml@v1.0.0")
	assert.Contains(t, string(f.Content), "reusable-dispatch.yml@v1.0.0")
	var caller renderedJiraPollCaller
	require.NoError(t, yaml.Unmarshal(f.Content, &caller))
	assert.NotContains(t, caller.Jobs["poll"].Secrets, "FULLSEND_JIRA_EMAIL", "the poll job omits an absent email")
	assert.Contains(t, caller.Jobs["dispatch"].Secrets, "FULLSEND_JIRA_EMAIL",
		"the dispatch job forwards the optional email so Jira status writes can authenticate")
	assert.Equal(t, map[string]string{forge.SecretJiraToken: testJiraToken}, jiraSecretWrites(fc))
	assertNoUnrelatedFiles(t, spy)

	a, ok := findAction(result.Results[0].Actions, jiraPollComponent)
	require.True(t, ok)
	assert.Equal(t, "add", a.Action)
}

func TestConverge_GitHubJiraPoll_FreshInstallDryRun(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	cfg := convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig))
	cfg.JiraToken = testJiraToken
	cfg.DryRun = true
	spy := &spyScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), spy.fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed(), "results: %+v", result.Results)
	assert.Empty(t, spy.files)
	a, ok := findAction(result.Results[0].Actions, jiraPollComponent)
	require.True(t, ok)
	assert.Equal(t, "add", a.Action)
	assert.Contains(t, a.Detail, "would add")
}

func TestConverge_GitHubJiraPoll_EstablishedInstallAddsThenIsIdempotent(t *testing.T) {
	fc := installedJiraRepo(forge.SecretJiraToken, forge.SecretJiraEmail)
	fc.FileContents[unrelatedKey] = []byte(unrelatedFlow)

	cr, spy := runJiraConverge(t, fc, jiraPollEnabledConfig, nil)
	require.NoError(t, cr.Error)
	f, ok := stagedJiraCaller(t, spy)
	require.True(t, ok)
	var caller renderedJiraPollCaller
	require.NoError(t, yaml.Unmarshal(f.Content, &caller))
	assert.Contains(t, caller.Jobs["poll"].Secrets, "FULLSEND_JIRA_EMAIL",
		"an existing email secret is passed to the poll workflow")
	assert.Contains(t, caller.Jobs["dispatch"].Secrets, "FULLSEND_JIRA_EMAIL",
		"the status writer also receives the optional email")
	a, _ := findAction(cr.Actions, jiraPollComponent)
	assert.Equal(t, "add", a.Action)
	assertNoUnrelatedFiles(t, spy)

	// The commit landed: a repeat run with the same state writes nothing.
	fc.FileContents[jiraCallerKey] = f.Content
	cr, spy = runJiraConverge(t, fc, jiraPollEnabledConfig, nil)
	require.NoError(t, cr.Error)
	_, ok = stagedJiraCaller(t, spy)
	assert.False(t, ok, "a current caller is not rewritten")
	a, _ = findAction(cr.Actions, jiraPollComponent)
	assert.Equal(t, "none", a.Action)
	assert.Empty(t, jiraSecretWrites(fc))
	assert.Equal(t, unrelatedFlow, string(fc.FileContents[unrelatedKey]))
}

func TestConverge_GitHubJiraPoll_StaleManagedCallerUpdated(t *testing.T) {
	fc := installedJiraRepo(forge.SecretJiraToken)
	stale, err := scaffold.RenderJiraPollCaller(scaffold.RenderOptions{UpstreamRef: "v0.9.0"}, true, false, nil, scaffold.JiraPollMatrix)
	require.NoError(t, err)
	fc.FileContents[jiraCallerKey] = stale

	cr, spy := runJiraConverge(t, fc, jiraPollEnabledConfig, nil)
	require.NoError(t, cr.Error)
	f, ok := stagedJiraCaller(t, spy)
	require.True(t, ok)
	assert.Contains(t, string(f.Content), "@v1.0.0")
	var caller renderedJiraPollCaller
	require.NoError(t, yaml.Unmarshal(f.Content, &caller))
	assert.NotContains(t, caller.Jobs["poll"].Secrets, "FULLSEND_JIRA_EMAIL",
		"the poll job omits a removed email secret")
	assert.Contains(t, caller.Jobs["dispatch"].Secrets, "FULLSEND_JIRA_EMAIL",
		"the dispatch caller can pass the optional email when it exists")
	a, _ := findAction(cr.Actions, jiraPollComponent)
	assert.Equal(t, "update", a.Action)
}

func TestConverge_GitHubJiraPoll_DisabledRemovesManagedCaller(t *testing.T) {
	for name, raw := range map[string]string{
		"enabled false": jiraPollDisabledConfig,
		"poll omitted":  "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n",
		"no tracker":    "",
	} {
		t.Run(name, func(t *testing.T) {
			fc := installedJiraRepo(forge.SecretJiraToken, forge.SecretJiraEmail)
			managed, err := scaffold.RenderJiraPollCaller(scaffold.RenderOptions{}, false, false, nil, scaffold.JiraPollMatrix)
			require.NoError(t, err)
			fc.FileContents[jiraCallerKey] = managed
			fc.FileContents[unrelatedKey] = []byte(unrelatedFlow)

			cr, spy := runJiraConverge(t, fc, raw, nil)
			require.NoError(t, cr.Error)
			f, ok := stagedJiraCaller(t, spy)
			require.True(t, ok)
			assert.True(t, f.Delete)
			a, _ := findAction(cr.Actions, jiraPollComponent)
			assert.Equal(t, "delete", a.Action)
			assert.Empty(t, fc.DeletedSecrets, "disabling polling never deletes the credentials")
			assertNoUnrelatedFiles(t, spy)
		})
	}
}

func TestConverge_GitHubJiraPoll_DisabledAndAbsentReportsNothing(t *testing.T) {
	fc := installedJiraRepo()
	cr, spy := runJiraConverge(t, fc, "", nil)
	require.NoError(t, cr.Error)
	_, ok := stagedJiraCaller(t, spy)
	assert.False(t, ok)
	_, ok = findAction(cr.Actions, jiraPollComponent)
	assert.False(t, ok, "repositories that never enabled polling see no Jira poll action")
}

func TestConverge_GitHubJiraPoll_UserOwnedCallerUntouched(t *testing.T) {
	for name, raw := range map[string]string{
		"enabled":  jiraPollEnabledConfig,
		"disabled": jiraPollDisabledConfig,
	} {
		t.Run(name, func(t *testing.T) {
			fc := installedJiraRepo(forge.SecretJiraToken)
			fc.FileContents[jiraCallerKey] = []byte(userJiraCaller)

			cr, spy := runJiraConverge(t, fc, raw, nil)
			require.NoError(t, cr.Error)
			_, ok := stagedJiraCaller(t, spy)
			assert.False(t, ok, "a user-owned workflow is never rewritten or deleted")
			assert.Equal(t, userJiraCaller, string(fc.FileContents[jiraCallerKey]))
			a, reported := findAction(cr.Actions, jiraPollComponent)
			if raw == jiraPollEnabledConfig {
				require.True(t, reported)
				assert.Equal(t, "none", a.Action)
				assert.Contains(t, a.Detail, "not managed by fullsend")
			} else {
				assert.False(t, reported)
			}
		})
	}
}

func TestConverge_GitHubJiraPoll_DryRunStagesNothing(t *testing.T) {
	t.Run("ensure", func(t *testing.T) {
		fc := installedJiraRepo(forge.SecretJiraToken)
		cr, spy := runJiraConverge(t, fc, jiraPollEnabledConfig, func(c *ConvergeConfig) { c.DryRun = true })
		require.NoError(t, cr.Error)
		assert.Empty(t, spy.files)
		a, _ := findAction(cr.Actions, jiraPollComponent)
		assert.Equal(t, "add", a.Action)
		assert.Contains(t, a.Detail, "would add")
	})

	t.Run("remove", func(t *testing.T) {
		fc := installedJiraRepo()
		managed, err := scaffold.RenderJiraPollCaller(scaffold.RenderOptions{}, false, false, nil, scaffold.JiraPollMatrix)
		require.NoError(t, err)
		fc.FileContents[jiraCallerKey] = managed
		cr, spy := runJiraConverge(t, fc, "", func(c *ConvergeConfig) { c.DryRun = true })
		require.NoError(t, cr.Error)
		assert.Empty(t, spy.files)
		a, _ := findAction(cr.Actions, jiraPollComponent)
		assert.Equal(t, "delete", a.Action)
		assert.Contains(t, a.Detail, "would delete")
	})
}

func TestConverge_GitHubJiraPoll_ReadErrorFailsRun(t *testing.T) {
	fc := installedJiraRepo(forge.SecretJiraToken)
	fc.GetFileContentErrors = map[string]error{jiraCallerKey: errors.New("api down")}

	cr, spy := runJiraConverge(t, fc, jiraPollEnabledConfig, nil)
	require.Error(t, cr.Error)
	assert.Contains(t, cr.Error.Error(), "api down")
	_, ok := stagedJiraCaller(t, spy)
	assert.False(t, ok)
}

func TestConverge_GitHubJiraPoll_RejectsOldPinnedRefBeforeWrites(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	m := jiraManifest(t, jiraPollEnabledConfig)
	m.GitHub.Repos[0].FullsendRef = "v0.9.0"
	cfg := convergeCfgWithDefaults(m)
	cfg.JiraToken = testJiraToken
	spy := &spyScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), spy.fn(), noopProgress)
	require.NoError(t, err)
	require.Len(t, result.Failed(), 1)
	assert.ErrorContains(t, result.Results[0].Error, reusableJiraPollWorkflowPath)
	assert.Empty(t, jiraSecretWrites(fc), "a ref without the reusable workflow must not receive credentials")
	assert.Empty(t, fc.CreatedSecrets)
	_, staged := stagedJiraCaller(t, spy)
	assert.False(t, staged, "install must fail before delivering caller files")
}

func TestConverge_GitHubJiraPoll_RejectsPreOAuthWorkflowsBeforeWrites(t *testing.T) {
	tests := []struct {
		name     string
		poll     string
		dispatch string
		wantErr  string
	}{
		{name: "poll workflow lacks OAuth secrets", poll: jiraPreOAuthWorkflowFixture, dispatch: jiraOAuthWorkflowFixture, wantErr: reusableJiraPollWorkflowPath},
		{name: "dispatch workflow lacks OAuth secrets", poll: jiraOAuthWorkflowFixture, dispatch: jiraPreOAuthWorkflowFixture, wantErr: reusableDispatchWorkflowPath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := installedJiraRepo(forge.SecretJiraToken)
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableJiraPollWorkflowPath+"@v1.0.0"] = []byte(tt.poll)
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableDispatchWorkflowPath+"@v1.0.0"] = []byte(tt.dispatch)
			cfg := convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig))
			cfg.JiraClientID = testJiraClientID
			cfg.JiraClientSecret = testJiraClientSecret
			spy := &spyScaffoldCommit{}

			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), spy.fn(), noopProgress)
			require.NoError(t, err)
			require.Len(t, result.Failed(), 1)
			assert.ErrorContains(t, result.Results[0].Error, tt.wantErr)
			assert.ErrorContains(t, result.Results[0].Error, "existing Jira credentials were left unchanged")
			assert.Empty(t, jiraSecretWrites(fc), "an incompatible ref must not receive OAuth credentials")
			assert.Empty(t, fc.DeletedSecrets, "existing credentials must stay in place")
			_, staged := stagedJiraCaller(t, spy)
			assert.False(t, staged, "install must fail before delivering caller files")
		})
	}
}

func TestCheckGitHubJiraPollWorkflowRefResolution(t *testing.T) {
	newDiscovery := func(client *forge.FakeClient, forgeName, fullsendRef string, enabled bool) convergeDiscovery {
		return convergeDiscovery{
			resolved: ResolvedConfig{
				Owner:       "acme",
				Repo:        "api",
				Forge:       forgeName,
				FullsendRef: fullsendRef,
				ForgeConfig: ForgeConfig{Client: client},
			},
			jira: jiraPollState{enabled: enabled},
		}
	}

	t.Run("default ref", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableJiraPollWorkflowPath+"@main"] = []byte("workflow")
		_, err := checkGitHubJiraPollWorkflow(context.Background(), newDiscovery(fc, ForgeGitHub, "", true), ConvergeConfig{}, NewRefResolver(fc))
		require.NoError(t, err)
	})

	t.Run("explicit pin needs upstream client", func(t *testing.T) {
		fc := forge.NewFakeClient()
		_, err := checkGitHubJiraPollWorkflow(context.Background(), newDiscovery(fc, ForgeGitHub, "v0.9.0", true), ConvergeConfig{}, nil)
		require.ErrorContains(t, err, "without an upstream GitHub client")
	})

	t.Run("default ref trusts running source when no upstream client exists", func(t *testing.T) {
		fc := forge.NewFakeClient()
		_, err := checkGitHubJiraPollWorkflow(context.Background(), newDiscovery(fc, ForgeGitHub, "", true), ConvergeConfig{}, nil)
		require.NoError(t, err)
	})

	t.Run("upstream read error", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Errors["GetFileContentAtRef"] = errors.New("upstream unavailable")
		_, err := checkGitHubJiraPollWorkflow(context.Background(), newDiscovery(fc, ForgeGitHub, "", true), ConvergeConfig{}, NewRefResolver(fc))
		require.ErrorContains(t, err, "upstream unavailable")
	})

	t.Run("direct sender lookup errors stop install", func(t *testing.T) {
		for _, status := range []int{403, 503} {
			fc := directJiraRepo(installedJiraRepo(forge.SecretJiraToken))
			upstreamErr := &github.APIError{StatusCode: status, Message: "sender unavailable"}
			client := directSenderReadFailure{FakeClient: fc, err: upstreamErr}
			direct, err := checkGitHubJiraPollWorkflow(context.Background(),
				newDiscovery(fc, ForgeGitHub, "v1.0.0", true), ConvergeConfig{}, NewRefResolver(client))
			require.ErrorIs(t, err, upstreamErr)
			assert.ErrorContains(t, err, reusableJiraDirectPollWorkflowPath)
			assert.ErrorContains(t, err, "v1.0.0")
			assert.False(t, direct)
		}
	})

	t.Run("disabled Jira polling skips the check", func(t *testing.T) {
		_, err := checkGitHubJiraPollWorkflow(context.Background(), newDiscovery(nil, ForgeGitHub, "v0.9.0", false), ConvergeConfig{}, nil)
		require.NoError(t, err)
	})

	t.Run("GitLab polling skips the GitHub workflow check", func(t *testing.T) {
		_, err := checkGitHubJiraPollWorkflow(context.Background(), newDiscovery(nil, ForgeGitLab, "v0.9.0", true), ConvergeConfig{}, nil)
		require.NoError(t, err)
	})

	// Direct dispatch needs both the sender and the record checker at the pin.
	const directPath = ".github/workflows/reusable-poll-jira-direct.yml"
	for _, tc := range []struct {
		name, workflow, directPoll string
		cfg                        ConvergeConfig
		want                       bool
		wantErr                    string
	}{
		{name: "workflow with the direct path", workflow: jiraRecordWorkflowFixture, directPoll: jiraDirectPollWorkflowFixture, want: true},
		{name: "OAuth install on a workflow with the direct path", workflow: jiraRecordWorkflowFixture, directPoll: jiraDirectPollWorkflowFixture,
			cfg: ConvergeConfig{JiraClientID: testJiraClientID, JiraClientSecret: testJiraClientSecret}, want: true},
		{name: "OAuth install rejects a direct poll without OAuth secrets", workflow: jiraRecordWorkflowFixture, directPoll: jiraPreOAuthWorkflowFixture,
			cfg: ConvergeConfig{JiraClientID: testJiraClientID, JiraClientSecret: testJiraClientSecret}, wantErr: directPath},
		{name: "old combined workflow keeps the matrix", workflow: jiraDirectDispatchWorkflowFixture},
		{name: "record checker without direct poll keeps the matrix", workflow: jiraRecordWorkflowFixture},
		{name: "direct poll without a record checker keeps the matrix", workflow: jiraAuthListsWorkflowFixture, directPoll: jiraDirectPollWorkflowFixture},
		{name: "workflow without it", workflow: jiraAuthListsWorkflowFixture},
		{name: "workflow without inputs", workflow: jiraPreOAuthWorkflowFixture},
		{name: "workflow that does not parse", workflow: "workflow"},
		{name: "workflow without a workflow_call mapping", workflow: "on: [workflow_call]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableJiraPollWorkflowPath+"@main"] = []byte(tc.workflow)
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableDispatchWorkflowPath+"@main"] = []byte(jiraOAuthWorkflowFixture)
			if tc.directPoll != "" {
				fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+directPath+"@main"] = []byte(tc.directPoll)
			}
			direct, err := checkGitHubJiraPollWorkflow(context.Background(), newDiscovery(fc, ForgeGitHub, "", true), tc.cfg, NewRefResolver(fc))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, direct)
		})
	}

	t.Run("no upstream client keeps the matrix", func(t *testing.T) {
		direct, err := checkGitHubJiraPollWorkflow(context.Background(), newDiscovery(forge.NewFakeClient(), ForgeGitHub, "", true), ConvergeConfig{}, nil)
		require.NoError(t, err)
		assert.False(t, direct)
	})
}

type directSenderReadFailure struct {
	*forge.FakeClient
	err error
}

func (c directSenderReadFailure) GetFileContentAtRef(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	if path == reusableJiraDirectPollWorkflowPath {
		return nil, c.err
	}
	return c.FakeClient.GetFileContentAtRef(ctx, owner, repo, path, ref)
}

func TestCheckGitHubJiraPollWorkflowUserOwnedCallerOAuth(t *testing.T) {
	oauth := ConvergeConfig{JiraClientID: testJiraClientID, JiraClientSecret: testJiraClientSecret}
	const pollUses = "    uses: fullsend-ai/fullsend/.github/workflows/reusable-poll-jira.yml@main\n"
	const dispatchUses = "    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@main\n"
	const oauthSecrets = "    secrets:\n      FULLSEND_JIRA_CLIENT_ID: ${{ secrets.FULLSEND_JIRA_CLIENT_ID }}\n      FULLSEND_JIRA_CLIENT_SECRET: ${{ secrets.FULLSEND_JIRA_CLIENT_SECRET }}\n"
	forwarding := userJiraCaller + "jobs:\n  poll:\n" + pollUses + oauthSecrets
	managed, err := scaffold.RenderJiraPollCaller(scaffold.RenderOptions{UpstreamRef: "main"}, false, true, nil, scaffold.JiraPollDirect)
	require.NoError(t, err)
	userDirect := strings.Replace(string(managed), scaffold.JiraPollCallerMarker+"\n", "", 1)
	const oauthSecretLine = "      FULLSEND_JIRA_CLIENT_SECRET: ${{ secrets.FULLSEND_JIRA_CLIENT_SECRET }}\n"
	require.Equal(t, 2, strings.Count(userDirect, oauthSecretLine))
	senderWithoutSecret := strings.Replace(userDirect, oauthSecretLine, "", 1)
	tests := []struct {
		name    string
		caller  string
		cfg     ConvergeConfig
		wantErr string
		// upstream overrides the content served for both Fullsend reusable
		// workflows at @main; local is served from the caller's own repo.
		upstream string
		dispatch string // overrides only the dispatch workflow at @main
		local    string
	}{
		{name: "token-only caller rejected for OAuth", caller: userJiraCaller + "jobs:\n  poll:\n" + pollUses + "    secrets:\n      FULLSEND_JIRA_TOKEN: ${{ secrets.FULLSEND_JIRA_TOKEN }}\n", cfg: oauth, wantErr: "does not forward"},
		{name: "only one OAuth secret rejected", caller: userJiraCaller + "jobs:\n  poll:\n" + pollUses + "    secrets:\n      FULLSEND_JIRA_CLIENT_ID: x\n", cfg: oauth, wantErr: "does not forward"},
		{name: "forwarding caller accepted", caller: forwarding, cfg: oauth},
		{name: "inherit accepted", caller: userJiraCaller + "jobs:\n  poll:\n" + pollUses + "    secrets: inherit\n", cfg: oauth},
		{name: "forwarding in both poll and dispatch accepted", caller: userJiraCaller + "jobs:\n  poll:\n" + pollUses + oauthSecrets + "  dispatch:\n" + dispatchUses + oauthSecrets, cfg: oauth},
		{name: "user-owned copy of the direct caller accepted", caller: userDirect, cfg: oauth},
		{name: "direct sender missing an OAuth secret is rejected", caller: senderWithoutSecret, cfg: oauth, wantErr: "does not forward"},
		{name: "direct caller with a pre-OAuth dispatch pin rejected", caller: userDirect, cfg: oauth, dispatch: jiraPreOAuthWorkflowFixture, wantErr: "does not declare"},
		{name: "unguarded record input can fall back to polling", caller: strings.Replace(userDirect, "    if: ${{ inputs.record != '' }}\n", "", 1), cfg: oauth, wantErr: "does not forward"},
		{name: "guarded check that passes an empty record can poll", caller: strings.Replace(userDirect, "      record: ${{ inputs.record }}\n", "      record: ''\n", 1), cfg: oauth, wantErr: "does not forward"},
		{name: "forwarding in only the poll job rejected", caller: userJiraCaller + "jobs:\n  poll:\n" + pollUses + oauthSecrets + "  dispatch:\n" + dispatchUses + "    secrets:\n      FULLSEND_JIRA_TOKEN: x\n", cfg: oauth, wantErr: "does not forward"},
		{name: "names only in comments rejected", caller: userJiraCaller + "# FULLSEND_JIRA_CLIENT_ID FULLSEND_JIRA_CLIENT_SECRET\njobs:\n  poll:\n" + pollUses + "    secrets:\n      FULLSEND_JIRA_TOKEN: x\n", cfg: oauth, wantErr: "does not forward"},
		{name: "inherit on an unrelated job rejected", caller: userJiraCaller + "jobs:\n  other:\n    uses: ./.github/workflows/other.yml\n    secrets: inherit\n  poll:\n" + pollUses + "    secrets:\n      FULLSEND_JIRA_TOKEN: x\n", cfg: oauth, wantErr: "does not forward"},
		{name: "caller without a Fullsend job rejected", caller: userJiraCaller, cfg: oauth, wantErr: "does not forward"},
		{name: "unparseable caller rejected", caller: "jobs: [\n", cfg: oauth, wantErr: "does not forward"},
		{name: "token install ignores caller", caller: userJiraCaller, cfg: ConvergeConfig{JiraToken: testJiraToken}},
		{name: "inheriting caller pinned to pre-OAuth poll workflow rejected", caller: userJiraCaller + "jobs:\n  poll:\n" + pollUses + "    secrets: inherit\n", cfg: oauth, upstream: jiraPreOAuthWorkflowFixture, wantErr: "does not declare"},
		{name: "forwarding caller pinned to pre-OAuth dispatch workflow rejected", caller: userJiraCaller + "jobs:\n  poll:\n" + pollUses + oauthSecrets + "  dispatch:\n" + dispatchUses + oauthSecrets, cfg: oauth, upstream: jiraPreOAuthWorkflowFixture, wantErr: "does not declare"},
		{name: "reference without a pinned ref rejected", caller: userJiraCaller + "jobs:\n  poll:\n    uses: fullsend-ai/fullsend/.github/workflows/reusable-poll-jira.yml\n    secrets: inherit\n", cfg: oauth, wantErr: "cannot be verified"},
		{name: "upstream workflow missing at pinned ref rejected", caller: userJiraCaller + "jobs:\n  poll:\n    uses: fullsend-ai/fullsend/.github/workflows/reusable-poll-jira.yml@v0.0.1\n    secrets: inherit\n", cfg: oauth, wantErr: "could not be verified"},
		{name: "local workflow declaring OAuth secrets accepted", caller: userJiraCaller + "jobs:\n  poll:\n    uses: ./.github/workflows/reusable-poll-jira.yml\n    secrets: inherit\n", cfg: oauth, local: jiraDirectDispatchWorkflowFixture},
		{name: "local pre-OAuth workflow rejected", caller: userJiraCaller + "jobs:\n  poll:\n    uses: ./.github/workflows/reusable-poll-jira.yml\n    secrets: inherit\n", cfg: oauth, local: jiraPreOAuthWorkflowFixture, wantErr: "does not declare"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			fc.FileContents[jiraCallerKey] = []byte(tt.caller)
			// By default the pinned workflows have the direct path, so
			// direct is false only because the caller is user-owned (the
			// two rows that set upstream override that).
			upstream := jiraDirectDispatchWorkflowFixture
			if tt.upstream != "" {
				upstream = tt.upstream
			}
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableJiraPollWorkflowPath+"@main"] = []byte(upstream)
			dispatch := upstream
			if tt.dispatch != "" {
				dispatch = tt.dispatch
			}
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableDispatchWorkflowPath+"@main"] = []byte(dispatch)
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableJiraDirectPollWorkflowPath+"@main"] = []byte(jiraDirectPollWorkflowFixture)
			if tt.local != "" {
				fc.FileContents["acme/api/.github/workflows/reusable-poll-jira.yml"] = []byte(tt.local)
			}
			d := convergeDiscovery{
				resolved: ResolvedConfig{Owner: "acme", Repo: "api", Forge: ForgeGitHub, ForgeConfig: ForgeConfig{Client: fc}},
				jira:     jiraPollState{enabled: true},
			}
			direct, err := checkGitHubJiraPollWorkflow(context.Background(), d, tt.cfg, NewRefResolver(fc))
			assert.False(t, direct, "a user-owned caller keeps its own path")
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			assert.Contains(t, err.Error(), "left unchanged")
		})
	}
}

func TestGitHubJiraPollReconciler_RequiresScaffoldCommit(t *testing.T) {
	fc := forge.NewFakeClient()
	managed, err := scaffold.RenderJiraPollCaller(scaffold.RenderOptions{}, false, false, nil, scaffold.JiraPollMatrix)
	require.NoError(t, err)
	req := jiraPollRequest{Client: fc, Owner: "acme", Repo: "api"}

	_, err = githubJiraPollReconciler{}.Ensure(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no scaffold commit")

	fc.FileContents[jiraCallerKey] = managed
	_, err = githubJiraPollReconciler{}.Remove(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no scaffold commit")
}

func TestUninstall_RemovesManagedJiraPollCaller(t *testing.T) {
	managed, err := scaffold.RenderJiraPollCaller(scaffold.RenderOptions{}, true, false, nil, scaffold.JiraPollMatrix)
	require.NoError(t, err)

	tests := []struct {
		name        string
		content     []byte
		readErr     error
		wantDeleted bool
	}{
		{name: "managed", content: managed, wantDeleted: true},
		{name: "user-owned", content: []byte(userJiraCaller)},
		{name: "absent"},
		{name: "read error", content: managed, readErr: errors.New("api down")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newInstalledFakeClient("acme/api")
			if tt.content != nil {
				client.FileContents[jiraCallerKey] = tt.content
			}
			if tt.readErr != nil {
				client.GetFileContentErrors = map[string]error{jiraCallerKey: tt.readErr}
			}
			var messages []string
			progress := func(_, _, msg string) { messages = append(messages, msg) }

			results, err := Uninstall(context.Background(), UninstallConfig{
				Manifest:       testManifest("acme/api"),
				Repos:          []string{"acme/api"},
				Direct:         true,
				MaxConcurrency: 1,
			}, newTestClientFactory(client), uninstallCommitFn(client), progress)
			require.NoError(t, err)
			require.Len(t, results, 1)
			if tt.readErr == nil {
				assert.True(t, results[0].Success, "uninstall error: %v", results[0].Error)
			} else {
				assert.False(t, results[0].Success, "a failed ownership check must stop uninstall")
				assert.ErrorContains(t, results[0].Error, "checking managed Jira poll workflow before uninstall")
				assert.Empty(t, client.DeletedVariables, "uninstall must stop before deleting variables")
				assert.Empty(t, client.DeletedSecrets, "uninstall must stop before deleting credentials")
			}

			deleted := collectDeletedPaths(client)
			assert.Equal(t, tt.wantDeleted, slices.Contains(deleted, scaffold.JiraPollCallerPath))
			if !tt.wantDeleted && tt.content != nil {
				assert.Equal(t, tt.content, client.FileContents[jiraCallerKey])
			}
			if tt.readErr != nil {
				assert.True(t, slices.ContainsFunc(messages, func(msg string) bool {
					return strings.Contains(msg, "checking managed Jira poll workflow before uninstall")
				}))
			}
		})
	}
}

func TestUninstall_PreservesPreExistingGitHubDispatchKey(t *testing.T) {
	managed, err := scaffold.RenderJiraPollCaller(scaffold.RenderOptions{}, false, false, nil, scaffold.JiraPollDirect)
	require.NoError(t, err)
	for name, caller := range map[string][]byte{
		"managed caller":    managed,
		"user-owned caller": []byte(strings.Replace(string(managed), scaffold.JiraPollCallerMarker+"\n", "", 1)),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fc := directJiraRepo(installedJiraRepo(forge.SecretJiraToken, forge.SecretDispatch))
			fc.FileContents[jiraCallerKey] = caller
			result, _ := runJiraConverge(t, fc, jiraPollEnabledConfig, nil)
			require.NoError(t, result.Error)
			assert.Empty(t, dispatchSecretWrites(fc))
			results, err := Uninstall(ctx, UninstallConfig{
				Manifest: testManifest("acme/api"), Repos: []string{"acme/api"}, Direct: true, MaxConcurrency: 1,
			}, newTestClientFactory(fc), uninstallCommitFn(fc), nil)
			require.NoError(t, err)
			require.True(t, results[0].Success, "uninstall error: %v", results[0].Error)
			assert.True(t, fc.Secrets["acme/api/"+forge.SecretDispatch])
		})
	}
}

// jiraAuthFromEnvConfig reads two lists from secrets the caller can forward.
const jiraAuthFromEnvConfig = jiraPollEnabledConfig + `authorization:
  - provider: jira
    write:
      groups_from: FULLSEND_JIRA_WRITE_GROUPS
    triage:
      accounts_from: FULLSEND_JIRA_TRIAGE_ACCOUNTS
`

func TestConverge_GitHubJiraPoll_ForwardsAuthorizationListSecrets(t *testing.T) {
	fc := installedJiraRepo(forge.SecretJiraToken)

	cr, spy, warnings := runJiraConvergeWarnings(t, fc, jiraAuthFromEnvConfig, nil)
	require.NoError(t, cr.Error)
	assert.Empty(t, warnings)
	f, ok := stagedJiraCaller(t, spy)
	require.True(t, ok)
	var caller renderedJiraPollCaller
	require.NoError(t, yaml.Unmarshal(f.Content, &caller))
	poll := caller.Jobs["poll"].Secrets
	assert.Contains(t, poll, "FULLSEND_JIRA_WRITE_GROUPS")
	assert.Contains(t, poll, "FULLSEND_JIRA_TRIAGE_ACCOUNTS")
	assert.NotContains(t, poll, "FULLSEND_JIRA_WRITE_ACCOUNTS")
	assert.NotContains(t, poll, "FULLSEND_JIRA_TRIAGE_GROUPS")

	// The poller reads the names from the committed config.
	spy.mu.Lock()
	defer spy.mu.Unlock()
	var configYAML string
	for _, file := range spy.files {
		if file.Path == ".fullsend/config.yaml" {
			configYAML = string(file.Content)
		}
	}
	assert.Contains(t, configYAML, "groups_from: FULLSEND_JIRA_WRITE_GROUPS")
	assert.Contains(t, configYAML, "accounts_from: FULLSEND_JIRA_TRIAGE_ACCOUNTS")
}

func TestConverge_JiraAuthorizationEnv_RejectsOldPinBeforeWrites(t *testing.T) {
	fc := newFakeClientForBatch("acme/api")
	fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableJiraPollWorkflowPath+"@v0.54.0"] = []byte(jiraOAuthWorkflowFixture)
	m := jiraManifest(t, jiraAuthFromEnvConfig)
	m.GitHub.Repos[0].FullsendRef = "v0.54.0"
	cfg := convergeCfgWithDefaults(m)
	cfg.JiraToken = testJiraToken
	spy := &spyScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), spy.fn(), noopProgress)
	require.NoError(t, err)
	require.Len(t, result.Failed(), 1)
	assert.ErrorContains(t, result.Results[0].Error, `pinned fullsend_ref "v0.54.0" does not support`)
	assert.Empty(t, jiraSecretWrites(fc))
	_, staged := stagedJiraCaller(t, spy)
	assert.False(t, staged)
}

func TestStatus_JiraAuthorizationEnv_ReportsOldPin(t *testing.T) {
	// Not installed: the schema check alone would call the config compatible.
	for name, fc := range map[string]*forge.FakeClient{
		"installed":     installedJiraRepo(forge.SecretJiraToken),
		"not installed": newFakeClientForBatch("acme/api"),
	} {
		t.Run(name, func(t *testing.T) {
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableJiraPollWorkflowPath+"@v0.54.0"] = []byte(jiraOAuthWorkflowFixture)
			m := jiraManifest(t, jiraAuthFromEnvConfig)
			m.GitHub.Repos[0].FullsendRef = "v0.54.0"

			status, err := Status(context.Background(), m, newTestClientFactory(fc), 4, nil)
			require.NoError(t, err)
			require.Len(t, status.Repos, 1)
			assert.Contains(t, status.Repos[0].Error, `pinned fullsend_ref "v0.54.0" does not support`)
			assert.Empty(t, status.Repos[0].ConfigCompatibility)
		})
	}
}

func TestConverge_GitHubJiraPoll_WarnsAboutListVariableItCannotForward(t *testing.T) {
	raw := jiraPollEnabledConfig + `authorization:
  - provider: jira
    write:
      groups_from: MY_WRITE_GROUPS
`
	t.Run("managed caller", func(t *testing.T) {
		cr, _, warnings := runJiraConvergeWarnings(t, installedJiraRepo(forge.SecretJiraToken), raw, nil)
		require.NoError(t, cr.Error, "the runner may still set the variable")
		assert.Contains(t, warnings, "reads MY_WRITE_GROUPS")
	})

	t.Run("user-owned caller", func(t *testing.T) {
		fc := installedJiraRepo(forge.SecretJiraToken)
		fc.FileContents[jiraCallerKey] = []byte(userJiraCaller)
		cr, _, warnings := runJiraConvergeWarnings(t, fc, raw, nil)
		require.NoError(t, cr.Error)
		assert.Empty(t, warnings, "a workflow that runs the poller itself can set any variable")
	})

	t.Run("user-owned caller of the reusable workflow", func(t *testing.T) {
		const job = "jobs:\n  poll:\n    uses: fullsend-ai/fullsend/.github/workflows/reusable-poll-jira.yml@v1.0.0\n"
		const mapping = "    secrets:\n      FULLSEND_JIRA_TOKEN: ${{ secrets.FULLSEND_JIRA_TOKEN }}\n"
		const rename = "reads MY_WRITE_GROUPS, which the reusable Jira poll workflow does not pass to the poller; rename it"
		const add = "reads FULLSEND_JIRA_WRITE_GROUPS, which " + scaffold.JiraPollCallerPath + " does not pass to the reusable Jira poll workflow; add it"
		for _, tc := range []struct{ name, variable, secrets, want string }{
			{"other name, mapping", "MY_WRITE_GROUPS", mapping, rename},
			{"other name, inherit", "MY_WRITE_GROUPS", "    secrets: inherit\n", rename},
			{"fixed name, mapping without it", "FULLSEND_JIRA_WRITE_GROUPS", mapping, add},
			{"fixed name, inherit", "FULLSEND_JIRA_WRITE_GROUPS", "    secrets: inherit\n", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fc := installedJiraRepo(forge.SecretJiraToken)
				fc.FileContents[jiraCallerKey] = []byte(userJiraCaller + job + tc.secrets)
				_, _, warnings := runJiraConvergeWarnings(t, fc, strings.Replace(raw, "MY_WRITE_GROUPS", tc.variable, 1), nil)
				if tc.want == "" {
					assert.Empty(t, warnings)
					return
				}
				assert.Contains(t, warnings, tc.want)
				if tc.want == rename {
					assert.NotContains(t, warnings, "add it", "the poll workflow rejects a secret it does not declare")
				}
			})
		}
	})

	t.Run("user-owned copy of the direct caller", func(t *testing.T) {
		managed, err := scaffold.RenderJiraPollCaller(scaffold.RenderOptions{UpstreamRef: "v1.0.0"}, false, false, scaffold.JiraAuthorizationSecrets, scaffold.JiraPollDirect)
		require.NoError(t, err)
		fc := directJiraRepo(installedJiraRepo(forge.SecretJiraToken))
		fc.FileContents[jiraCallerKey] = []byte(strings.Replace(string(managed), scaffold.JiraPollCallerMarker+"\n", "", 1))
		cr, _, warnings := runJiraConvergeWarnings(t, fc, jiraAuthFromEnvConfig, nil)
		require.NoError(t, cr.Error)
		assert.Empty(t, warnings, "the record check needs no Jira authorization lists")
	})
}

// directJiraRepo serves the current release's reusable poll workflow with
// the direct path (#9746) at the test pin.
func directJiraRepo(fc *forge.FakeClient) *forge.FakeClient {
	fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableJiraPollWorkflowPath+"@v1.0.0"] = []byte(jiraRecordWorkflowFixture)
	fc.FileContentsRef[shimOwner+"/"+shimRepo+"/.github/workflows/reusable-poll-jira-direct.yml@v1.0.0"] = []byte(jiraDirectPollWorkflowFixture)
	return fc
}

// dispatchSecretWrites returns the values written to FULLSEND_DISPATCH_SECRET.
func dispatchSecretWrites(fc *forge.FakeClient) []string {
	var out []string
	for _, s := range fc.CreatedSecrets {
		if s.Name == forge.SecretDispatch {
			out = append(out, s.Value)
		}
	}
	return out
}

func TestConverge_GitHubJiraPoll_DirectDispatch(t *testing.T) {
	const secretComponent = "secret:" + forge.SecretDispatch

	t.Run("fresh install writes the key and the direct caller", func(t *testing.T) {
		fc := directJiraRepo(newFakeClientForBatch("acme/api"))
		cfg := convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig))
		cfg.JiraToken = testJiraToken
		spy := &spyScaffoldCommit{}
		result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), spy.fn(), noopProgress)
		require.NoError(t, err)
		require.Empty(t, result.Failed(), "results: %+v", result.Results)
		cr := result.Results[0]
		keys := dispatchSecretWrites(fc)
		require.Len(t, keys, 1)
		assert.Regexp(t, `^[0-9a-f]{64}$`, keys[0], "32 random bytes as hex, like the GitLab key")
		a, ok := findAction(cr.Actions, secretComponent)
		require.True(t, ok)
		assert.Equal(t, "add", a.Action)
		assert.NotContains(t, a.Detail, keys[0])
		f, ok := stagedJiraCaller(t, spy)
		require.True(t, ok)
		var caller renderedJiraPollCaller
		require.NoError(t, yaml.Unmarshal(f.Content, &caller))
		assert.Contains(t, caller.Jobs, "check", "the direct caller checks each record's run")
		assert.Contains(t, caller.Jobs["poll"].Secrets, forge.SecretDispatch)
		assert.Contains(t, string(f.Content), "/reusable-poll-jira-direct.yml@v1.0.0")
	})

	t.Run("upgrading a managed matrix caller provisions a key and switches to direct", func(t *testing.T) {
		fc := directJiraRepo(installedJiraRepo(forge.SecretJiraToken))
		old, err := scaffold.RenderJiraPollCaller(scaffold.RenderOptions{UpstreamRef: "v0.9.0"}, false, false, nil, scaffold.JiraPollMatrix)
		require.NoError(t, err)
		fc.FileContents[jiraCallerKey] = old

		cr, spy := runJiraConverge(t, fc, jiraPollEnabledConfig, nil)
		require.NoError(t, cr.Error)
		require.Len(t, dispatchSecretWrites(fc), 1)
		action, found := findAction(cr.Actions, jiraPollComponent)
		require.True(t, found)
		assert.Equal(t, "update", action.Action)
		file, found := stagedJiraCaller(t, spy)
		require.True(t, found)
		assert.Contains(t, string(file.Content), "/reusable-poll-jira-direct.yml@v1.0.0")
		var caller renderedJiraPollCaller
		require.NoError(t, yaml.Unmarshal(file.Content, &caller))
		assert.Contains(t, caller.Jobs["poll"].Secrets, forge.SecretDispatch)
		assert.Contains(t, caller.Jobs["check"].Secrets, forge.SecretDispatch)
	})

	t.Run("an existing key is kept", func(t *testing.T) {
		fc := directJiraRepo(installedJiraRepo(forge.SecretJiraToken, forge.SecretDispatch))
		cr, spy := runJiraConverge(t, fc, jiraPollEnabledConfig, nil)
		require.NoError(t, cr.Error)
		assert.Empty(t, dispatchSecretWrites(fc), "a new key would fail the record runs already started")
		a, ok := findAction(cr.Actions, secretComponent)
		require.True(t, ok)
		assert.Equal(t, "none", a.Action)
		_, ok = stagedJiraCaller(t, spy)
		assert.True(t, ok)
	})

	t.Run("dry run writes nothing", func(t *testing.T) {
		fc := directJiraRepo(installedJiraRepo(forge.SecretJiraToken))
		cr, spy := runJiraConverge(t, fc, jiraPollEnabledConfig, func(c *ConvergeConfig) { c.DryRun = true })
		require.NoError(t, cr.Error)
		assert.Empty(t, fc.CreatedSecrets)
		assert.Empty(t, spy.files)
		a, ok := findAction(cr.Actions, secretComponent)
		require.True(t, ok)
		assert.Equal(t, "add", a.Action)
		assert.Contains(t, a.Detail, "would add")
	})

	t.Run("a key that cannot be written stops the caller", func(t *testing.T) {
		fc := directJiraRepo(installedJiraRepo(forge.SecretJiraToken))
		fc.Errors["CreateRepoSecret"] = errors.New("forbidden")
		cr, spy := runJiraConverge(t, fc, jiraPollEnabledConfig, nil)
		a, ok := findAction(cr.Actions, secretComponent)
		require.True(t, ok)
		assert.Equal(t, "error", a.Action)
		assert.Contains(t, a.Detail, "forbidden")
		_, ok = stagedJiraCaller(t, spy)
		assert.False(t, ok, "without its key, every run of the caller would fail")
	})

	t.Run("a key that cannot be written leaves the credentials as they were", func(t *testing.T) {
		fc := directJiraRepo(installedJiraRepo(forge.SecretJiraToken, forge.SecretJiraEmail))
		fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableDispatchWorkflowPath+"@v1.0.0"] = []byte(jiraOAuthWorkflowFixture)
		cfg := withoutInferenceInputs(convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig)))
		cfg.JiraClientID = testJiraClientID
		cfg.JiraClientSecret = testJiraClientSecret
		spy := &spyScaffoldCommit{}
		result, err := Converge(context.Background(), cfg, newTestClientFactory(dispatchKeyFailClient{fc}), spy.fn(), noopProgress)
		require.NoError(t, err)
		require.Len(t, result.Results, 1)
		a, ok := findAction(result.Results[0].Actions, secretComponent)
		require.True(t, ok)
		assert.Equal(t, "error", a.Action)
		assert.Empty(t, jiraSecretWrites(fc), "the OAuth secrets wait for the key")
		assert.Empty(t, fc.DeletedSecrets, "the caller still forwards the token secrets")
		_, ok = stagedJiraCaller(t, spy)
		assert.False(t, ok)
	})

	t.Run("the matrix caller gets no key", func(t *testing.T) {
		fc := installedJiraRepo(forge.SecretJiraToken)
		cr, _ := runJiraConverge(t, fc, jiraPollEnabledConfig, nil)
		require.NoError(t, cr.Error)
		assert.Empty(t, dispatchSecretWrites(fc))
		_, ok := findAction(cr.Actions, secretComponent)
		assert.False(t, ok)
	})
}

// dispatchKeyFailClient refuses only the FULLSEND_DISPATCH_SECRET write.
type dispatchKeyFailClient struct{ *forge.FakeClient }

func (c dispatchKeyFailClient) CreateRepoSecret(ctx context.Context, owner, repo, name, value string) error {
	if name == forge.SecretDispatch {
		return errors.New("forbidden")
	}
	return c.FakeClient.CreateRepoSecret(ctx, owner, repo, name, value)
}

// leakyCreateClient fails every secret write with an error that quotes the
// value, as a forge error might.
type leakyCreateClient struct {
	*forge.FakeClient
	value string
}

func (c *leakyCreateClient) CreateRepoSecret(_ context.Context, _, _, _, value string) error {
	c.value = value
	return errors.New("rejected " + value)
}

func TestEnsureGitHubDispatchSecret(t *testing.T) {
	ctx := context.Background()

	t.Run("check error", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Errors["RepoSecretExists"] = errors.New("unavailable")
		a := ensureGitHubDispatchSecret(ctx, fc, "acme", "api", false)
		assert.Equal(t, "error", a.Action)
		assert.Contains(t, a.Detail, "unavailable")
		assert.Empty(t, fc.CreatedSecrets)
	})

	t.Run("write error does not print the key", func(t *testing.T) {
		client := &leakyCreateClient{FakeClient: forge.NewFakeClient()}
		a := ensureGitHubDispatchSecret(ctx, client, "acme", "api", false)
		require.NotEmpty(t, client.value)
		assert.Equal(t, "error", a.Action)
		assert.Contains(t, a.Detail, "rejected")
		assert.NotContains(t, a.Detail, client.value)
	})

	t.Run("unrecorded key stays available and is preserved", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Errors["CreateOrUpdateRepoVariable"] = errors.New("ownership write failed")
		createdAt := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
		client := reportingDispatchKeyClient{FakeClient: fc,
			metadata: forge.SecretProtection{Exists: true, CreatedAt: createdAt, UpdatedAt: createdAt}}
		action := ensureGitHubDispatchSecret(ctx, client, "acme", "api", false)
		assert.Equal(t, "add", action.Action)
		assert.Contains(t, action.Detail, "could not record ownership")
		assert.Equal(t, "none", ensureGitHubDispatchSecret(ctx, client, "acme", "api", false).Action)
		keys, markers, err := removeOwnedGitHubDispatchSecret(ctx, client, "acme", "api")
		require.NoError(t, err)
		assert.Zero(t, keys)
		assert.Zero(t, markers)
		assert.True(t, fc.Secrets["acme/api/"+forge.SecretDispatch])
	})

	t.Run("stale ownership is cleared before a replacement write", func(t *testing.T) {
		fc := forge.NewFakeClient()
		require.NoError(t, fc.CreateOrUpdateRepoVariable(ctx, "acme", "api", forge.VarDispatchSecretCreatedAt, "2026-12-14T09:00:00Z"))
		fc.Errors["DeleteRepoVariable"] = errors.New("ownership clearing failed")
		assert.Equal(t, "error", ensureGitHubDispatchSecret(ctx, fc, "acme", "api", false).Action)
		assert.Empty(t, dispatchSecretWrites(fc))
		delete(fc.Errors, "DeleteRepoVariable")
		fc.Errors["CreateRepoSecret"] = errors.New("replacement write failed")
		assert.Equal(t, "error", ensureGitHubDispatchSecret(ctx, fc, "acme", "api", false).Action)
		assert.NotContains(t, fc.VariableValues, "acme/api/"+forge.VarDispatchSecretCreatedAt)
	})
}

type reportingDispatchKeyClient struct {
	*forge.FakeClient
	metadata forge.SecretProtection
	updated  bool
}

func (c reportingDispatchKeyClient) CreateOrUpdateRepoSecret(ctx context.Context, owner, repo, name, value string) (bool, error) {
	err := c.CreateRepoSecret(ctx, owner, repo, name, value)
	return !c.updated && err == nil, err
}

func (c reportingDispatchKeyClient) GetRepoSecretProtection(ctx context.Context, owner, repo, name string) (forge.SecretProtection, error) {
	info, err := c.FakeClient.GetRepoSecretProtection(ctx, owner, repo, name)
	if err == nil && info.Exists && name == forge.SecretDispatch {
		info = c.metadata
	}
	return info, err
}

func TestGitHubDispatchSecretOwnership(t *testing.T) {
	ctx := context.Background()
	created := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	const secretKey = "acme/api/" + forge.SecretDispatch
	const markerKey = "acme/api/" + forge.VarDispatchSecretCreatedAt
	for _, tc := range []struct {
		name        string
		updated     bool
		prepare     func(*reportingDispatchKeyClient)
		wantRemoved bool
		wantError   bool
		keyKept     bool
	}{
		{name: "generated key is removed once", wantRemoved: true},
		{name: "update confirmation is not ownership", updated: true},
		{name: "rotated key is kept", prepare: func(c *reportingDispatchKeyClient) {
			c.metadata.UpdatedAt = created.Add(time.Minute)
		}},
		{name: "invalid timestamp cannot authorize deletion", prepare: func(c *reportingDispatchKeyClient) {
			c.VariableValues[markerKey] = "invalid"
		}},
		{name: "unreadable ownership is kept for retry", wantError: true, keyKept: true, prepare: func(c *reportingDispatchKeyClient) {
			c.Errors["GetRepoVariable"] = errors.New("variables unavailable")
		}},
		{name: "key read failure is kept for retry", wantError: true, keyKept: true, prepare: func(c *reportingDispatchKeyClient) {
			c.Errors["GetRepoSecretProtection"] = errors.New("secrets unavailable")
		}},
		{name: "delete error keeps ownership for retry", wantError: true, keyKept: true, prepare: func(c *reportingDispatchKeyClient) {
			c.Errors["DeleteRepoSecret"] = errors.New("secret delete failed")
		}},
		{name: "marker deletion resumes after the key is gone", wantError: true, prepare: func(c *reportingDispatchKeyClient) {
			c.Errors["DeleteRepoVariable"] = errors.New("variable delete failed")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newInstalledFakeClient("acme/api")
			client := reportingDispatchKeyClient{FakeClient: fc, updated: tc.updated,
				metadata: forge.SecretProtection{Exists: true, CreatedAt: created, UpdatedAt: created}}
			assert.Equal(t, "add", ensureGitHubDispatchSecret(ctx, client, "acme", "api", true).Action)
			assert.NotContains(t, fc.VariableValues, markerKey)
			assert.Empty(t, dispatchSecretWrites(fc))
			assert.Equal(t, "add", ensureGitHubDispatchSecret(ctx, client, "acme", "api", false).Action)
			if tc.updated {
				assert.NotContains(t, fc.VariableValues, markerKey)
			} else {
				assert.Equal(t, created.Format(time.RFC3339Nano), fc.VariableValues[markerKey])
			}
			assert.Equal(t, "none", ensureGitHubDispatchSecret(ctx, client, "acme", "api", false).Action)
			assert.Len(t, dispatchSecretWrites(fc), 1)
			if tc.prepare != nil {
				tc.prepare(&client)
			}
			uninstall := func() UninstallResult {
				results, err := Uninstall(ctx, UninstallConfig{
					Manifest: testManifest("acme/api"), Repos: []string{"acme/api"}, Direct: true, MaxConcurrency: 1,
				}, newTestClientFactory(client), uninstallCommitFn(fc), nil)
				require.NoError(t, err)
				require.Len(t, results, 1)
				return results[0]
			}
			result := uninstall()
			if tc.wantError {
				require.Error(t, result.Error)
				assert.Equal(t, tc.keyKept, fc.Secrets[secretKey])
				assert.Contains(t, fc.VariableValues, markerKey)
				delete(fc.Errors, "GetRepoVariable")
				delete(fc.Errors, "GetRepoSecretProtection")
				delete(fc.Errors, "DeleteRepoSecret")
				delete(fc.Errors, "DeleteRepoVariable")
				require.NoError(t, uninstall().Error)
				assert.False(t, fc.Secrets[secretKey])
			} else {
				require.NoError(t, result.Error)
				assert.Equal(t, !tc.wantRemoved, fc.Secrets[secretKey])
			}
			assert.NotContains(t, fc.VariableValues, markerKey)
			count := len(fc.DeletedSecrets)
			require.NoError(t, uninstall().Error)
			for _, record := range fc.DeletedSecrets[count:] {
				assert.NotEqual(t, forge.SecretDispatch, record.Name)
			}
		})
	}
}
