package repos

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

const (
	testJiraToken = "test-jira-token-value"
	testJiraEmail = "poller@example.com"

	jiraPollEnabledConfig = `tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
    poll:
      enabled: true
`
	jiraPollDisabledConfig = `tracker:
  jira:
    base_url: https://example.atlassian.net
    project: PROJ
    poll:
      enabled: false
`
)

// fakeJiraPollReconciler records the requests convergeJiraPoll hands to a
// forge's poll reconciler.
type fakeJiraPollReconciler struct {
	mu        sync.Mutex
	ensures   []jiraPollRequest
	removes   []jiraPollRequest
	ensureErr error
	removeErr error
}

func (f *fakeJiraPollReconciler) Ensure(_ context.Context, req jiraPollRequest) ([]ComponentAction, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensures = append(f.ensures, req)
	if f.ensureErr != nil {
		return nil, f.ensureErr
	}
	return []ComponentAction{{Component: jiraPollComponent, Action: "none", Detail: "poll resources current"}}, nil
}

func (f *fakeJiraPollReconciler) Remove(_ context.Context, req jiraPollRequest) ([]ComponentAction, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes = append(f.removes, req)
	if f.removeErr != nil {
		return nil, f.removeErr
	}
	return []ComponentAction{{Component: jiraPollComponent, Action: "none", Detail: "poll resources absent"}}, nil
}

// withJiraPollReconciler registers r for forgeName for the duration of the
// test. Tests using it must not run in parallel.
func withJiraPollReconciler(t *testing.T, forgeName string, r jiraPollReconciler) {
	t.Helper()
	prev, had := jiraPollReconcilers[forgeName]
	jiraPollReconcilers[forgeName] = r
	t.Cleanup(func() {
		if had {
			jiraPollReconcilers[forgeName] = prev
		} else {
			delete(jiraPollReconcilers, forgeName)
		}
	})
}

// jiraManifest returns a GitHub manifest for acme/api whose repository
// config is raw (empty for no config).
func jiraManifest(t *testing.T, raw string) *Manifest {
	t.Helper()
	m := newConvergeManifest("acme/api")
	if raw != "" {
		m.GitHub.Repos[0].Config = mustManagedConfig(t, raw)
	}
	return m
}

// jiraSecretWrites returns the Jira secrets written to fc, keyed by name.
func jiraSecretWrites(fc *forge.FakeClient) map[string]string {
	out := map[string]string{}
	for _, s := range fc.CreatedSecrets {
		if s.Name == forge.SecretJiraToken || s.Name == forge.SecretJiraEmail ||
			s.Name == forge.SecretJiraClientID || s.Name == forge.SecretJiraClientSecret {
			out[s.Name] = s.Value
		}
	}
	return out
}

func findAction(actions []ComponentAction, component string) (ComponentAction, bool) {
	for _, a := range actions {
		if a.Component == component {
			return a, true
		}
	}
	return ComponentAction{}, false
}

// installedJiraRepo returns a fake client with acme/api fully installed
// and the given Jira secrets present.
func installedJiraRepo(secrets ...string) *forge.FakeClient {
	fc := newFakeClientForBatch("acme/api")
	markFullyInstalled(fc, "acme", "api")
	for _, s := range secrets {
		fc.Secrets["acme/api/"+s] = true
	}
	return fc
}

func TestConverge_JiraPoll_FreshInstallWritesSecretsAndEnsures(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitHub, rec)
	fc := newFakeClientForBatch("acme/api")
	cfg := convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig))
	cfg.JiraToken = "  " + testJiraToken + "\n"
	cfg.JiraEmail = testJiraEmail

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Len(t, result.Installed(), 1, "results: %+v", result.Results)
	require.Empty(t, result.Failed())

	assert.Equal(t, map[string]string{
		forge.SecretJiraToken: testJiraToken,
		forge.SecretJiraEmail: testJiraEmail,
	}, jiraSecretWrites(fc), "supplied values are trimmed and written")
	require.Len(t, rec.ensures, 1)
	assert.Empty(t, rec.removes)
	req := rec.ensures[0]
	assert.True(t, req.EmailConfigured)
	assert.False(t, req.DryRun)
	require.NotNil(t, req.Jira)
	assert.Equal(t, []string{"PROJ"}, req.Jira.Projects)
	assert.Equal(t, "https://example.atlassian.net", req.Jira.Connection.BaseURL)

	a, ok := findAction(result.Results[0].Actions, "secret:"+forge.SecretJiraToken)
	require.True(t, ok)
	assert.Equal(t, "add", a.Action)
}

func TestConverge_JiraPoll_FirstInstallRequiresToken(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitHub, rec)
	fc := newFakeClientForBatch("acme/api")
	cfg := convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig))
	sc := &fakeScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	require.NoError(t, err)
	require.Len(t, result.Failed(), 1)
	assert.Contains(t, result.Results[0].Error.Error(), "--jira-token")
	assert.Contains(t, result.Results[0].Error.Error(), forge.SecretJiraToken)
	assert.Empty(t, fc.CreatedSecrets, "no write before the token requirement is met")
	assert.False(t, sc.called)
	assert.Empty(t, rec.ensures)
}

func TestConverge_JiraPoll_EmailOmittedIsNotWritten(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitHub, rec)
	fc := newFakeClientForBatch("acme/api")
	cfg := convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig))
	cfg.JiraToken = testJiraToken

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed())
	assert.Equal(t, map[string]string{forge.SecretJiraToken: testJiraToken}, jiraSecretWrites(fc))
	require.Len(t, rec.ensures, 1)
	assert.False(t, rec.ensures[0].EmailConfigured, "the email is passed only when it exists")
}

func TestConverge_JiraPoll_RepeatInstallPreservesSecrets(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitHub, rec)
	fc := installedJiraRepo(forge.SecretJiraToken, forge.SecretJiraEmail)
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig)))

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed(), "results: %+v", result.Results)
	assert.Empty(t, jiraSecretWrites(fc), "omitted flags keep the existing secrets")
	assert.Empty(t, fc.DeletedSecrets)
	for _, name := range []string{forge.SecretJiraToken, forge.SecretJiraEmail} {
		a, ok := findAction(result.Results[0].Actions, "secret:"+name)
		require.True(t, ok, name)
		assert.Equal(t, "none", a.Action, name)
	}
	require.Len(t, rec.ensures, 1)
	assert.True(t, rec.ensures[0].EmailConfigured)
}

func TestConverge_JiraPoll_SuppliedFlagUpdatesExistingSecret(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitHub, rec)
	fc := installedJiraRepo(forge.SecretJiraToken)
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig)))
	cfg.JiraToken = testJiraToken
	cfg.JiraEmail = testJiraEmail

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed(), "results: %+v", result.Results)
	assert.Equal(t, map[string]string{
		forge.SecretJiraToken: testJiraToken,
		forge.SecretJiraEmail: testJiraEmail,
	}, jiraSecretWrites(fc))
	token, _ := findAction(result.Results[0].Actions, "secret:"+forge.SecretJiraToken)
	assert.Equal(t, "update", token.Action)
	email, _ := findAction(result.Results[0].Actions, "secret:"+forge.SecretJiraEmail)
	assert.Equal(t, "add", email.Action)
}

func TestConverge_JiraPoll_DisabledOrOmittedRemovesResourcesKeepsSecrets(t *testing.T) {
	for name, raw := range map[string]string{
		"enabled false": jiraPollDisabledConfig,
		"poll omitted":  "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n",
		"no tracker":    "",
	} {
		t.Run(name, func(t *testing.T) {
			rec := &fakeJiraPollReconciler{}
			withJiraPollReconciler(t, ForgeGitHub, rec)
			fc := installedJiraRepo(forge.SecretJiraToken, forge.SecretJiraEmail)
			cfg := withoutInferenceInputs(convergeCfgWithDefaults(jiraManifest(t, raw)))

			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
			require.NoError(t, err)
			require.Empty(t, result.Failed(), "results: %+v", result.Results)
			assert.Empty(t, rec.ensures)
			require.Len(t, rec.removes, 1)
			assert.Empty(t, fc.DeletedSecrets, "disabling polling never deletes the credentials")
			assert.Empty(t, jiraSecretWrites(fc))
			assert.True(t, fc.Secrets["acme/api/"+forge.SecretJiraToken])
		})
	}
}

// explicitJiraConfig is the canonical equivalent of jiraPollEnabledConfig:
// connections.jira and entity_sources.jira, with discovery set by
// discovery ("" omits it, which defaults to true) and agent bindings by
// agents (none when empty).
func explicitJiraConfig(discovery, agents string) string {
	return "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n" +
		"entity_sources:\n  jira:\n    projects: [PROJ]\n    query: 'statusCategory != Done'\n" + discovery + agents
}

// TestConverge_JiraPoll_ExplicitConfigWithoutBindings checks installer
// convergence for the canonical form of a Jira poll configuration that no
// agent binds: discovery enabled (or omitted) provisions the credentials
// and ensures the poll resources exactly as the legacy tracker.jira block
// does, and discovery false removes them while keeping the credentials.
func TestConverge_JiraPoll_ExplicitConfigWithoutBindings(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		enabled   bool
	}{
		{name: "legacy enabled", raw: jiraPollEnabledConfig, enabled: true},
		{name: "explicit discovery true", raw: explicitJiraConfig("    discovery: true\n", ""), enabled: true},
		{name: "explicit discovery omitted", raw: explicitJiraConfig("", ""), enabled: true},
		{name: "explicit with unrelated agent", raw: explicitJiraConfig("", "agents:\n  - name: triage\n    runtime: claude\n"), enabled: true},
		{name: "explicit bound in another slot", raw: explicitJiraConfig("", "agents:\n  - name: code\n    entities:\n      related: [jira]\n"), enabled: true},
		{name: "legacy disabled", raw: jiraPollDisabledConfig},
		{name: "explicit discovery false", raw: explicitJiraConfig("    discovery: false\n", "")},
		{name: "explicit discovery false but bound", raw: explicitJiraConfig("    discovery: false\n", "agents:\n  - name: triage\n    entities:\n      source: [jira]\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &fakeJiraPollReconciler{}
			withJiraPollReconciler(t, ForgeGitHub, rec)
			var fc *forge.FakeClient
			cfg := convergeCfgWithDefaults(jiraManifest(t, tc.raw))
			if tc.enabled {
				fc = newFakeClientForBatch("acme/api")
				cfg.JiraToken = testJiraToken
			} else {
				fc = installedJiraRepo(forge.SecretJiraToken, forge.SecretJiraEmail)
				cfg = withoutInferenceInputs(cfg)
			}

			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
			require.NoError(t, err)
			require.Empty(t, result.Failed(), "results: %+v", result.Results)
			if !tc.enabled {
				assert.Empty(t, rec.ensures)
				require.Len(t, rec.removes, 1)
				assert.Empty(t, fc.DeletedSecrets, "disabling polling never deletes the credentials")
				assert.Empty(t, jiraSecretWrites(fc))
				assert.True(t, fc.Secrets["acme/api/"+forge.SecretJiraToken])
				return
			}
			assert.Equal(t, map[string]string{forge.SecretJiraToken: testJiraToken}, jiraSecretWrites(fc),
				"the default Jira credential secret names are unchanged")
			require.Len(t, rec.ensures, 1)
			assert.Empty(t, rec.removes)
			req := rec.ensures[0]
			require.NotNil(t, req.Jira)
			assert.True(t, req.Jira.Enabled)
			assert.Equal(t, []string{"jira"}, req.Jira.Sources)
			assert.Equal(t, []string{"PROJ"}, req.Jira.Projects)
			assert.Equal(t, "statusCategory != Done", req.Jira.Query)
			assert.Equal(t, "https://example.atlassian.net", req.Jira.Connection.BaseURL)
		})
	}
}

func TestConverge_JiraPoll_DryRunWritesNothing(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitHub, rec)
	for name, fc := range map[string]*forge.FakeClient{
		"fresh":       newFakeClientForBatch("acme/api"),
		"established": installedJiraRepo(forge.SecretJiraToken),
	} {
		t.Run(name, func(t *testing.T) {
			rec.ensures = nil
			cfg := convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig))
			cfg.DryRun = true
			cfg.JiraToken = testJiraToken

			result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
			require.NoError(t, err)
			require.Empty(t, result.Failed(), "results: %+v", result.Results)
			assert.Empty(t, jiraSecretWrites(fc))
			require.Len(t, rec.ensures, 1)
			assert.True(t, rec.ensures[0].DryRun)
			a, ok := findAction(result.Results[0].Actions, "secret:"+forge.SecretJiraToken)
			require.True(t, ok)
			assert.Contains(t, a.Detail, "would")
		})
	}
}

func TestConverge_JiraPoll_CredentialsNeverReported(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitHub, rec)
	fc := installedJiraRepo()
	fc.Errors["CreateRepoSecret"] = fmt.Errorf("rejected value %s for %s", testJiraToken, testJiraEmail)
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig)))
	cfg.JiraToken = testJiraToken
	cfg.JiraEmail = testJiraEmail

	var mu sync.Mutex
	var messages []string
	progress := func(repo, phase, msg string) {
		mu.Lock()
		messages = append(messages, repo+phase+msg)
		mu.Unlock()
	}
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), progress)
	require.NoError(t, err)
	require.Len(t, result.Failed(), 1)
	assert.Empty(t, rec.ensures, "poll resources are not ensured without their credentials")

	var reported []string
	reported = append(reported, result.Results[0].Error.Error())
	for _, a := range result.Results[0].Actions {
		reported = append(reported, a.Detail)
	}
	reported = append(reported, messages...)
	for _, s := range reported {
		assert.NotContains(t, s, testJiraToken)
		assert.NotContains(t, s, testJiraEmail)
	}
}

func TestConverge_JiraPoll_UnconsumedFlagsRejected(t *testing.T) {
	for name, set := range map[string]func(*ConvergeConfig){
		"token": func(c *ConvergeConfig) { c.JiraToken = testJiraToken },
		"email": func(c *ConvergeConfig) { c.JiraEmail = testJiraEmail },
	} {
		t.Run(name, func(t *testing.T) {
			fc := installedJiraRepo()
			cfg := withoutInferenceInputs(convergeCfgWithDefaults(jiraManifest(t, jiraPollDisabledConfig)))
			set(&cfg)
			_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--jira-"+name)
			assert.Empty(t, fc.CreatedSecrets)
		})
	}
}

func TestConverge_JiraPoll_ExcludedRepoCountsAsConsumer(t *testing.T) {
	fc := installedJiraRepo()
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig)))
	cfg.ExcludeRepos = []string{"acme/api"}
	cfg.JiraToken = testJiraToken
	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	assert.Empty(t, result.Results)
	assert.Empty(t, fc.CreatedSecrets)
}

// An excluded repo whose polling is enabled only by its declared preset still
// counts as a Jira consumer, so a supplied --jira-token is not rejected as
// unconsumed when the remaining selected repo does not enable polling.
func TestConverge_JiraPoll_ExcludedPresetEnabledRepoCountsAsConsumer(t *testing.T) {
	fc := newFakeClientForBatch("acme/api", "acme/web")
	markFullyInstalled(fc, "acme", "api")
	markFullyInstalled(fc, "acme", "web")
	m := newConvergeManifest("acme/api", "acme/web")
	m.GitHub.Repos[0].ConfigBase.Source = writePresetFile(t, jiraPollEnabledConfig)
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(m))
	cfg.ExcludeRepos = []string{"acme/api"}
	cfg.JiraToken = testJiraToken

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	assert.Equal(t, "web", result.Results[0].Repo)
	assert.Empty(t, jiraSecretWrites(fc), "neither the excluded repo nor the non-Jira repo receives the credentials")
}

func TestConverge_JiraPoll_PresetWithIncompleteConnectionFailsBeforeWrites(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitHub, rec)
	fc := newFakeClientForBatch("acme/api")
	m := jiraManifest(t, "")
	m.Defaults.ConfigBase.Source = writePresetFile(t, "tracker:\n  jira:\n    poll:\n      enabled: true\n")
	cfg := convergeCfgWithDefaults(m)
	cfg.JiraToken = testJiraToken
	sc := &fakeScaffoldCommit{}

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), sc.fn(), noopProgress)
	require.NoError(t, err, "a supplied --jira-token does not turn a repo's discovery failure into a run failure")
	require.Len(t, result.Failed(), 1)
	assert.Contains(t, result.Results[0].Error.Error(), "tracker.jira: base_url is required")
	assert.Empty(t, fc.CreatedSecrets)
	assert.False(t, sc.called)
	assert.Empty(t, rec.ensures)
}

func TestConverge_JiraPoll_NoReconcilerReportsUnmanaged(t *testing.T) {
	withJiraPollReconciler(t, ForgeGitHub, nil)
	delete(jiraPollReconcilers, ForgeGitHub)
	fc := installedJiraRepo(forge.SecretJiraToken)
	cfg := withoutInferenceInputs(convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig)))

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed(), "results: %+v", result.Results)
	a, ok := findAction(result.Results[0].Actions, jiraPollComponent)
	require.True(t, ok)
	assert.Equal(t, "none", a.Action)
	assert.Contains(t, a.Detail, "does not manage Jira poll resources on github")
}

func TestConvergeJiraPoll_ReconcilerErrors(t *testing.T) {
	d := convergeDiscovery{
		repo: ResolvedRepo{Owner: "acme", Repo: "api"},
		resolved: ResolvedConfig{
			Owner: "acme", Repo: "api", Forge: ForgeGitHub,
			ForgeConfig: ForgeConfig{Client: forge.NewFakeClient()},
		},
	}

	t.Run("ensure", func(t *testing.T) {
		rec := &fakeJiraPollReconciler{ensureErr: errors.New("boom " + testJiraToken)}
		withJiraPollReconciler(t, ForgeGitHub, rec)
		enabled := d
		enabled.jira = jiraPollState{enabled: true, tokenExists: true}
		actions := convergeJiraPoll(context.Background(), enabled, ConvergeConfig{JiraToken: testJiraToken}, jiraPollDelivery{}, noopProgress)
		a, ok := findAction(actions[len(actions)-1:], jiraPollComponent)
		require.True(t, ok)
		assert.Equal(t, "error", a.Action)
		assert.NotContains(t, a.Detail, testJiraToken)
	})

	t.Run("remove", func(t *testing.T) {
		rec := &fakeJiraPollReconciler{removeErr: errors.New("boom")}
		withJiraPollReconciler(t, ForgeGitHub, rec)
		actions := convergeJiraPoll(context.Background(), d, ConvergeConfig{}, jiraPollDelivery{}, noopProgress)
		require.Len(t, actions, 1)
		assert.Equal(t, "error", actions[0].Action)
		assert.Contains(t, actions[0].Detail, "failed to remove Jira poll resources")
	})

	t.Run("disabled without reconciler", func(t *testing.T) {
		withJiraPollReconciler(t, ForgeGitHub, nil)
		delete(jiraPollReconcilers, ForgeGitHub)
		assert.Empty(t, convergeJiraPoll(context.Background(), d, ConvergeConfig{}, jiraPollDelivery{}, noopProgress))
	})
}

func TestValidateJiraPollInputs(t *testing.T) {
	gitlab := func(st jiraPollState) convergeDiscovery {
		return convergeDiscovery{
			repo:     ResolvedRepo{Owner: "group", Repo: "project"},
			resolved: ResolvedConfig{Forge: ForgeGitLab},
			jira:     st,
		}
	}
	tests := []struct {
		name    string
		d       convergeDiscovery
		token   string
		wantErr string
	}{
		{name: "disabled", d: gitlab(jiraPollState{})},
		{name: "existing usable token", d: gitlab(jiraPollState{enabled: true, tokenExists: true})},
		{name: "missing token", d: gitlab(jiraPollState{enabled: true}), wantErr: "supply --jira-token or --jira-client-id and --jira-client-secret"},
		{name: "defective existing token", d: gitlab(jiraPollState{enabled: true, tokenExists: true, tokenDefect: "unmasked variable"}), wantErr: "cannot be reused (unmasked variable)"},
		{name: "defective token replaced", d: gitlab(jiraPollState{enabled: true, tokenExists: true, tokenDefect: "unmasked variable"}), token: testJiraToken},
		{name: "unmaskable token", d: gitlab(jiraPollState{enabled: true}), token: "short", wantErr: "cannot be stored as a masked GitLab CI/CD variable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateJiraPollInputs(tt.d, ConvergeConfig{JiraToken: tt.token})
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			if tt.token != "" {
				assert.NotContains(t, err.Error(), tt.token)
			}
		})
	}
}

func TestProbeJiraPollSecrets(t *testing.T) {
	t.Run("disabled reads nothing", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.Errors["GetRepoSecretProtection"] = errors.New("must not be called")
		st, err := probeJiraPollSecrets(context.Background(), fc, "acme", "api", ForgeGitHub, jiraPollState{})
		require.NoError(t, err)
		assert.False(t, st.tokenExists)
	})

	t.Run("gitlab defect", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.SecretProtections["group/project/"+forge.SecretJiraToken] = forge.SecretProtection{Exists: true, Masked: false, Protected: true}
		fc.Secrets["group/project/"+forge.SecretJiraEmail] = true
		st, err := probeJiraPollSecrets(context.Background(), fc, "group", "project", ForgeGitLab, jiraPollState{enabled: true})
		require.NoError(t, err)
		assert.True(t, st.tokenExists)
		assert.True(t, st.emailExists)
		assert.Equal(t, "unmasked variable", st.tokenDefect)
	})

	for _, method := range []string{"GetRepoSecretProtection", "RepoSecretExists"} {
		t.Run(method+" error", func(t *testing.T) {
			fc := forge.NewFakeClient()
			fc.Errors[method] = errors.New("api down")
			_, err := probeJiraPollSecrets(context.Background(), fc, "acme", "api", ForgeGitHub, jiraPollState{enabled: true})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "api down")
		})
	}
}

func TestEffectiveJiraPollState(t *testing.T) {
	resolve := func(t *testing.T, raw string) ResolvedConfig {
		t.Helper()
		m := jiraManifest(t, raw)
		resolved, ok := m.ResolveConfig("acme", "api")
		require.True(t, ok)
		return resolved
	}

	t.Run("managed config enables polling", func(t *testing.T) {
		st, err := effectiveJiraPollState(resolve(t, jiraPollEnabledConfig), nil)
		require.NoError(t, err)
		assert.True(t, st.enabled)
	})

	t.Run("preset enables polling", func(t *testing.T) {
		st, err := effectiveJiraPollState(resolve(t, ""), []byte(jiraPollEnabledConfig))
		require.NoError(t, err)
		assert.True(t, st.enabled)
	})

	t.Run("managed config overrides preset", func(t *testing.T) {
		st, err := effectiveJiraPollState(resolve(t, jiraPollDisabledConfig), []byte(jiraPollEnabledConfig))
		require.NoError(t, err)
		assert.False(t, st.enabled)
	})

	t.Run("other provider", func(t *testing.T) {
		st, err := effectiveJiraPollState(resolve(t, "tracker:\n  github: {}\n"), nil)
		require.NoError(t, err)
		assert.Nil(t, st.scope)
	})

	t.Run("disabled with incomplete connection", func(t *testing.T) {
		st, err := effectiveJiraPollState(resolve(t, "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n"), nil)
		require.NoError(t, err)
		assert.False(t, st.enabled)
	})

	// An explicit connections.jira is the default Jira connection, which
	// uses the default Jira credentials install provisions, so its entity
	// source enables discovery from the source's discovery setting. No
	// agent binding is needed: the jira-poll driver is an event poller.
	canonical := func(discovery string) string {
		return "connections:\n  jira:\n    kind: jira\n    base_url: https://example.atlassian.net\n" +
			"entity_sources:\n  jira:\n    projects: [PROJ]\n    query: ''\n" + discovery
	}
	for _, tc := range []struct {
		name, discovery string
		enabled         bool
	}{
		{name: "explicit connection discovery enabled", discovery: "    discovery: true\n", enabled: true},
		// An entity source's discovery defaults to true.
		{name: "explicit connection discovery omitted", discovery: "", enabled: true},
		{name: "explicit connection discovery disabled", discovery: "    discovery: false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := effectiveJiraPollState(resolve(t, canonical(tc.discovery)), nil)
			require.NoError(t, err)
			assert.Equal(t, tc.enabled, st.enabled)
			require.NotNil(t, st.scope)
			if tc.enabled {
				assert.Equal(t, "https://example.atlassian.net", st.scope.Connection.BaseURL)
				assert.Equal(t, []string{"PROJ"}, st.scope.Projects)
			}
		})
	}

	t.Run("mixed bound and unbound sources are both polled", func(t *testing.T) {
		cfg := canonical("") + "  extra:\n    connection: jira\n    projects: [EXTRA, MORE]\n    query: ''\n" +
			"agents:\n  - name: triage\n    entities:\n      source: [jira]\n  - name: code\n    entities:\n      source: []\n"
		st, err := effectiveJiraPollState(resolve(t, cfg), nil)
		require.NoError(t, err)
		assert.True(t, st.enabled)
		require.NotNil(t, st.scope)
		assert.Equal(t, []string{"extra", "jira"}, st.scope.Sources)
		assert.Equal(t, []string{"EXTRA", "MORE", "PROJ"}, st.scope.Projects)
	})

	t.Run("translated connection enables polling", func(t *testing.T) {
		cfg := "tracker:\n  jira:\n    base_url: https://example.atlassian.net\n    project: PROJ\n    poll:\n      enabled: true\n"
		st, err := effectiveJiraPollState(resolve(t, cfg), nil)
		require.NoError(t, err)
		assert.True(t, st.enabled)
		require.NotNil(t, st.scope)
		assert.Equal(t, "https://example.atlassian.net", st.scope.Connection.BaseURL)
		assert.Equal(t, []string{"PROJ"}, st.scope.Projects)
	})

	t.Run("discovery through a connection install does not provision", func(t *testing.T) {
		cfg := "connections:\n  jira-eu:\n    kind: jira\n    base_url: https://eu.atlassian.net\n" +
			"entity_sources:\n  eu:\n    connection: jira-eu\n    projects: [EU]\n    query: ''\n    discovery: true\n" +
			"agents:\n  - name: triage\n    entities:\n      source: [eu]\n"
		_, err := effectiveJiraPollState(resolve(t, cfg), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `connection "jira-eu"`)
		assert.Contains(t, err.Error(), "only for the connection named jira")
	})

	t.Run("invalid entity-source configuration", func(t *testing.T) {
		cfg := jiraPollEnabledConfig + "entity_sources:\n  jira:\n    projects: [PROJ]\n"
		_, err := effectiveJiraPollState(resolve(t, cfg), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid entity-source configuration")
	})

	t.Run("enabled with incomplete connection", func(t *testing.T) {
		_, err := effectiveJiraPollState(resolve(t, ""), []byte("tracker:\n  jira:\n    poll:\n      enabled: true\n"))
		require.Error(t, err)
		assert.True(t, strings.Contains(err.Error(), "tracker.jira.poll.enabled is true"), err.Error())
	})

	t.Run("invalid preset", func(t *testing.T) {
		_, err := effectiveJiraPollState(resolve(t, ""), []byte("tracker: [\n"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reading the effective configuration")
	})
}

const (
	testJiraClientID     = "jira-oauth-client-id"
	testJiraClientSecret = "jira-oauth-client-secret-value"
)

func TestValidateJiraPollInputs_OAuth(t *testing.T) {
	disc := func(forgeName string, st jiraPollState) convergeDiscovery {
		st.enabled = true
		return convergeDiscovery{
			repo:     ResolvedRepo{Owner: "group", Repo: "project"},
			resolved: ResolvedConfig{Forge: forgeName},
			jira:     st,
		}
	}
	gitlab := func(st jiraPollState) convergeDiscovery { return disc(ForgeGitLab, st) }
	github := func(st jiraPollState) convergeDiscovery { return disc(ForgeGitHub, st) }
	both := ConvergeConfig{JiraClientID: testJiraClientID, JiraClientSecret: testJiraClientSecret}
	tests := []struct {
		name    string
		d       convergeDiscovery
		cfg     ConvergeConfig
		wantErr string
	}{
		{name: "fresh client credentials", d: gitlab(jiraPollState{}), cfg: both},
		{name: "fresh client credentials on GitHub", d: github(jiraPollState{}), cfg: both},
		{name: "switch from token", d: gitlab(jiraPollState{tokenExists: true, emailExists: true}), cfg: both},
		{name: "existing client credentials", d: gitlab(jiraPollState{clientIDExists: true, clientSecretExists: true})},
		{name: "existing client credentials on GitHub", d: github(jiraPollState{clientIDExists: true, clientSecretExists: true})},
		{name: "rotate secret only", d: gitlab(jiraPollState{clientIDExists: true, clientSecretExists: true}), cfg: ConvergeConfig{JiraClientSecret: testJiraClientSecret}},
		{name: "token and client flags", d: gitlab(jiraPollState{}), cfg: ConvergeConfig{JiraToken: testJiraToken, JiraClientID: testJiraClientID, JiraClientSecret: testJiraClientSecret}, wantErr: "not both"},
		{name: "email and client flags", d: gitlab(jiraPollState{}), cfg: ConvergeConfig{JiraEmail: testJiraEmail, JiraClientID: testJiraClientID}, wantErr: "not both"},
		{name: "both credential sets exist", d: gitlab(jiraPollState{tokenExists: true, clientIDExists: true, clientSecretExists: true}), wantErr: "to select one"},
		{name: "client ID missing", d: gitlab(jiraPollState{}), cfg: ConvergeConfig{JiraClientSecret: testJiraClientSecret}, wantErr: forge.SecretJiraClientID + " is missing"},
		{name: "client secret missing", d: gitlab(jiraPollState{}), cfg: ConvergeConfig{JiraClientID: testJiraClientID}, wantErr: forge.SecretJiraClientSecret + " is missing"},
		{name: "defective existing secret", d: gitlab(jiraPollState{clientIDExists: true, clientSecretExists: true, clientSecretDefect: "unmasked variable"}), wantErr: "cannot be reused (unmasked variable)"},
		{name: "defective secret replaced", d: gitlab(jiraPollState{clientIDExists: true, clientSecretExists: true, clientSecretDefect: "unmasked variable"}), cfg: ConvergeConfig{JiraClientSecret: testJiraClientSecret}},
		{name: "file-type client ID rejected", d: gitlab(jiraPollState{clientIDExists: true, clientSecretExists: true, clientIDDefect: "file-type variable"}), cfg: ConvergeConfig{JiraClientSecret: testJiraClientSecret}, wantErr: forge.SecretJiraClientID + " CI/CD variable cannot be reused (file-type variable)"},
		{name: "file-type client ID replaced", d: gitlab(jiraPollState{clientIDExists: true, clientSecretExists: true, clientIDDefect: "file-type variable"}), cfg: both},
		{name: "unmaskable secret", d: gitlab(jiraPollState{}), cfg: ConvergeConfig{JiraClientID: testJiraClientID, JiraClientSecret: "short"}, wantErr: "cannot be stored as a masked GitLab CI/CD variable"},
		{name: "short secret accepted on GitHub", d: github(jiraPollState{}), cfg: ConvergeConfig{JiraClientID: testJiraClientID, JiraClientSecret: "short"}},
		{name: "token selected over existing client credentials", d: gitlab(jiraPollState{clientIDExists: true, clientSecretExists: true}), cfg: ConvergeConfig{JiraToken: testJiraToken}},
		{name: "missing token mentions client credentials", d: gitlab(jiraPollState{}), wantErr: "--jira-client-id and --jira-client-secret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateJiraPollInputs(tt.d, tt.cfg)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			for _, v := range []string{testJiraToken, testJiraClientID, testJiraClientSecret} {
				assert.NotContains(t, err.Error(), v)
			}
		})
	}
}

func TestJiraUsesOAuth(t *testing.T) {
	assert.False(t, jiraUsesOAuth(jiraPollState{}, ConvergeConfig{}))
	assert.True(t, jiraUsesOAuth(jiraPollState{}, ConvergeConfig{JiraClientSecret: "x"}))
	assert.False(t, jiraUsesOAuth(jiraPollState{clientIDExists: true}, ConvergeConfig{JiraEmail: "x"}))
	assert.True(t, jiraUsesOAuth(jiraPollState{clientIDExists: true, clientSecretExists: true}, ConvergeConfig{}))
	assert.False(t, jiraUsesOAuth(jiraPollState{tokenExists: true, clientIDExists: true}, ConvergeConfig{}))
}

// gitlabJiraDiscovery returns an enabled GitLab discovery for group/project
// backed by fc.
func gitlabJiraDiscovery(fc *forge.FakeClient, st jiraPollState) convergeDiscovery {
	st.enabled = true
	return convergeDiscovery{
		repo: ResolvedRepo{Owner: "group", Repo: "project"},
		resolved: ResolvedConfig{
			Owner: "group", Repo: "project", Forge: ForgeGitLab,
			ForgeConfig: ForgeConfig{Client: fc},
		},
		jira: st,
	}
}

func TestConvergeJiraPoll_OAuthReplacesToken(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitLab, rec)
	fc := forge.NewFakeClient()
	d := gitlabJiraDiscovery(fc, jiraPollState{tokenExists: true, emailExists: true})
	cfg := ConvergeConfig{JiraClientID: testJiraClientID, JiraClientSecret: testJiraClientSecret}

	actions := convergeJiraPoll(context.Background(), d, cfg, jiraPollDelivery{}, noopProgress)

	written := map[string]string{}
	for _, s := range fc.CreatedSecrets {
		written[s.Name] = s.Value
	}
	assert.Equal(t, map[string]string{
		forge.SecretJiraClientID:     testJiraClientID,
		forge.SecretJiraClientSecret: testJiraClientSecret,
	}, written)
	var deleted []string
	for _, s := range fc.DeletedSecrets {
		deleted = append(deleted, s.Name)
	}
	assert.ElementsMatch(t, []string{forge.SecretJiraToken, forge.SecretJiraEmail}, deleted)
	for _, name := range []string{forge.SecretJiraToken, forge.SecretJiraEmail} {
		a, ok := findAction(actions, "secret:"+name)
		require.True(t, ok, name)
		assert.Equal(t, "remove", a.Action)
	}
	require.Len(t, rec.ensures, 1)
	assert.False(t, rec.ensures[0].EmailConfigured, "the email is removed with OAuth client credentials")
	assert.True(t, rec.ensures[0].OAuthConfigured, "the caller forwards the OAuth client credentials")
	for _, a := range actions {
		assert.NotContains(t, a.Detail, testJiraClientSecret)
	}
}

func TestConvergeJiraPoll_TokenReplacesOAuth(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitLab, rec)
	fc := forge.NewFakeClient()
	d := gitlabJiraDiscovery(fc, jiraPollState{clientIDExists: true, clientSecretExists: true})

	convergeJiraPoll(context.Background(), d, ConvergeConfig{JiraToken: testJiraToken, JiraEmail: testJiraEmail}, jiraPollDelivery{}, noopProgress)

	var deleted []string
	for _, s := range fc.DeletedSecrets {
		deleted = append(deleted, s.Name)
	}
	assert.ElementsMatch(t, []string{forge.SecretJiraClientID, forge.SecretJiraClientSecret}, deleted)
	require.Len(t, rec.ensures, 1)
	assert.True(t, rec.ensures[0].EmailConfigured)
	assert.False(t, rec.ensures[0].OAuthConfigured, "a token install must not forward OAuth client credentials")
}

func TestConvergeJiraPoll_OAuthRepeatInstallPreservesSecrets(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitLab, rec)
	fc := forge.NewFakeClient()
	d := gitlabJiraDiscovery(fc, jiraPollState{clientIDExists: true, clientSecretExists: true})

	actions := convergeJiraPoll(context.Background(), d, ConvergeConfig{}, jiraPollDelivery{}, noopProgress)

	assert.Empty(t, fc.CreatedSecrets)
	assert.Empty(t, fc.DeletedSecrets)
	for _, name := range jiraOAuthSecrets {
		a, ok := findAction(actions, "secret:"+name)
		require.True(t, ok, name)
		assert.Equal(t, "none", a.Action)
	}
	require.Len(t, rec.ensures, 1)
}

func TestConvergeJiraPoll_OAuthDryRunWritesNothing(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitLab, rec)
	fc := forge.NewFakeClient()
	d := gitlabJiraDiscovery(fc, jiraPollState{tokenExists: true})
	cfg := ConvergeConfig{JiraClientID: testJiraClientID, JiraClientSecret: testJiraClientSecret, DryRun: true}

	actions := convergeJiraPoll(context.Background(), d, cfg, jiraPollDelivery{}, noopProgress)

	assert.Empty(t, fc.CreatedSecrets)
	assert.Empty(t, fc.DeletedSecrets)
	a, ok := findAction(actions, "secret:"+forge.SecretJiraToken)
	require.True(t, ok)
	assert.Equal(t, "remove", a.Action)
	assert.Contains(t, a.Detail, "would remove")
	_, ok = findAction(actions, "secret:"+forge.SecretJiraEmail)
	assert.False(t, ok, "an absent secret is not reported")
}

func TestConvergeJiraPoll_OAuthRemoveErrorStopsBeforeEnsure(t *testing.T) {
	rec := &fakeJiraPollReconciler{}
	withJiraPollReconciler(t, ForgeGitLab, rec)
	fc := forge.NewFakeClient()
	fc.Errors["DeleteRepoSecret"] = errors.New("api down " + testJiraClientSecret)
	d := gitlabJiraDiscovery(fc, jiraPollState{tokenExists: true})
	cfg := ConvergeConfig{JiraClientID: testJiraClientID, JiraClientSecret: testJiraClientSecret}

	actions := convergeJiraPoll(context.Background(), d, cfg, jiraPollDelivery{}, noopProgress)

	last := actions[len(actions)-1]
	assert.Equal(t, "secret:"+forge.SecretJiraToken, last.Component)
	assert.Equal(t, "error", last.Action)
	assert.NotContains(t, last.Detail, testJiraClientSecret)
	assert.Empty(t, rec.ensures, "poll resources are not ensured with conflicting credentials")
}

func TestProbeJiraPollSecrets_OAuth(t *testing.T) {
	fc := forge.NewFakeClient()
	fc.Secrets["group/project/"+forge.SecretJiraClientID] = true
	fc.SecretProtections["group/project/"+forge.SecretJiraClientSecret] = forge.SecretProtection{Exists: true, Masked: false, Protected: true}
	st, err := probeJiraPollSecrets(context.Background(), fc, "group", "project", ForgeGitLab, jiraPollState{enabled: true})
	require.NoError(t, err)
	assert.True(t, st.clientIDExists)
	assert.True(t, st.clientSecretExists)
	assert.Equal(t, "unmasked variable", st.clientSecretDefect)
	assert.Empty(t, st.clientIDDefect)
	assert.False(t, st.tokenExists)
}

func TestProbeJiraPollSecrets_ClientIDFileType(t *testing.T) {
	// An unmasked client ID is reusable; a file-type one is not on GitLab.
	fc := forge.NewFakeClient()
	fc.SecretProtections["group/project/"+forge.SecretJiraClientID] = forge.SecretProtection{Exists: true, FileType: true}
	st, err := probeJiraPollSecrets(context.Background(), fc, "group", "project", ForgeGitLab, jiraPollState{enabled: true})
	require.NoError(t, err)
	assert.True(t, st.clientIDExists)
	assert.Equal(t, "file-type variable", st.clientIDDefect)

	fc = forge.NewFakeClient()
	fc.SecretProtections["group/project/"+forge.SecretJiraClientID] = forge.SecretProtection{Exists: true}
	st, err = probeJiraPollSecrets(context.Background(), fc, "group", "project", ForgeGitLab, jiraPollState{enabled: true})
	require.NoError(t, err)
	assert.True(t, st.clientIDExists)
	assert.Empty(t, st.clientIDDefect)
}

func TestConverge_JiraPoll_UnconsumedOAuthFlagsRejected(t *testing.T) {
	for flag, set := range map[string]func(*ConvergeConfig){
		"--jira-client-id":     func(c *ConvergeConfig) { c.JiraClientID = testJiraClientID },
		"--jira-client-secret": func(c *ConvergeConfig) { c.JiraClientSecret = testJiraClientSecret },
	} {
		t.Run(flag, func(t *testing.T) {
			fc := newFakeClientForBatch("acme/api")
			cfg := convergeCfgWithDefaults(jiraManifest(t, ""))
			set(&cfg)
			_, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
			require.Error(t, err)
			assert.Contains(t, err.Error(), flag+" was supplied but no selected repository")
			assert.NotContains(t, err.Error(), testJiraClientSecret)
		})
	}
}

func TestConverge_JiraPoll_GitHubAcceptsOAuth(t *testing.T) {
	withJiraPollReconciler(t, ForgeGitHub, &fakeJiraPollReconciler{})
	fc := newFakeClientForBatch("acme/api")
	cfg := convergeCfgWithDefaults(jiraManifest(t, jiraPollEnabledConfig))
	cfg.JiraClientID = testJiraClientID
	cfg.JiraClientSecret = testJiraClientSecret

	result, err := Converge(context.Background(), cfg, newTestClientFactory(fc), (&fakeScaffoldCommit{}).fn(), noopProgress)
	require.NoError(t, err)
	require.Empty(t, result.Failed(), "results: %+v", result.Results)
	assert.Equal(t, map[string]string{
		forge.SecretJiraClientID:     testJiraClientID,
		forge.SecretJiraClientSecret: testJiraClientSecret,
	}, jiraSecretWrites(fc))
}

func TestCheckJiraAuthorizationEnvSupport(t *testing.T) {
	const pin = "v0.54.0"
	const upstreamPoll = shimOwner + "/" + shimRepo + "/" + reusableJiraPollWorkflowPath
	serve := func(content string) func(*forge.FakeClient) {
		return func(fc *forge.FakeClient) {
			fc.FileContentsRef[shimOwner+"/"+shimRepo+"/"+reusableJiraPollWorkflowPath+"@"+pin] = []byte(content)
		}
	}
	tests := []struct {
		name      string
		setup     func(*forge.FakeClient)
		authEnv   []string
		ref       string
		installed string // ref the installed scaffold is stamped with
		enabled   bool
		vendored  bool   // a vendored GitHub install
		managed   bool   // the managed GitHub poll caller is already committed
		uses      string // poll workflow a user-owned GitHub caller calls
		wantErr   string
	}{
		{name: "config reads no list from the environment", authEnv: nil, ref: pin, enabled: true},
		{name: "unpinned repository runs the current release", authEnv: []string{"WRITE_GROUPS"}, enabled: true},
		{name: "pin that supports the keys", setup: serve(jiraAuthListsWorkflowFixture), authEnv: []string{"WRITE_GROUPS"}, ref: pin, enabled: true},
		// Agent runs load the config too, so the check does not depend on polling.
		{name: "pin that predates the keys, polling disabled", setup: serve(jiraOAuthWorkflowFixture), authEnv: []string{"MY_GROUPS"}, ref: pin,
			wantErr: `config.yaml reads MY_GROUPS with groups_from/accounts_from, which pinned fullsend_ref "v0.54.0" does not support`},
		{name: "pin without the Jira poll workflow", authEnv: []string{"WRITE_GROUPS"}, ref: pin, enabled: true, wantErr: "does not support"},
		{name: "fetch error fails closed", setup: func(fc *forge.FakeClient) { fc.Errors["GetFileContentAtRef"] = errors.New("upstream unavailable") },
			authEnv: []string{"WRITE_GROUPS"}, ref: pin, enabled: true, wantErr: "upstream unavailable"},
		// With no fullsend_ref and no release ref, install leaves a stamped scaffold where it is.
		{name: "installed scaffold that predates the keys", setup: serve(jiraOAuthWorkflowFixture), authEnv: []string{"WRITE_GROUPS"}, installed: pin, enabled: true,
			wantErr: `which the installed scaffold's ref "v0.54.0" does not support`},
		{name: "installed scaffold that supports the keys", setup: serve(jiraAuthListsWorkflowFixture), authEnv: []string{"WRITE_GROUPS"}, installed: pin, enabled: true},
		// A vendored install runs its own binary, but its managed poll caller calls upstream at the pin.
		{name: "vendored, polling disabled", setup: serve(jiraOAuthWorkflowFixture), authEnv: []string{"FULLSEND_JIRA_WRITE_GROUPS"}, ref: pin, vendored: true},
		{name: "vendored, caller passes no list secret", setup: serve(jiraOAuthWorkflowFixture), authEnv: []string{"MY_GROUPS"}, ref: pin, enabled: true, vendored: true},
		{name: "vendored, caller passes a list secret", setup: serve(jiraOAuthWorkflowFixture), authEnv: []string{"FULLSEND_JIRA_WRITE_GROUPS"}, ref: pin, enabled: true, vendored: true,
			wantErr: "does not support"},
		{name: "vendored, committed managed caller passes a list secret", setup: serve(jiraOAuthWorkflowFixture), authEnv: []string{"FULLSEND_JIRA_WRITE_GROUPS"}, ref: pin, enabled: true, vendored: true, managed: true,
			wantErr: "does not support"},
		// The reusable poll workflow installs the CLI at the ref the caller pins, not at fullsend_ref.
		{name: "user-owned caller pins a poll workflow that predates the keys", setup: serve(jiraOAuthWorkflowFixture), authEnv: []string{"WRITE_GROUPS"}, enabled: true, uses: upstreamPoll + "@" + pin,
			wantErr: `which "fullsend-ai/fullsend/.github/workflows/reusable-poll-jira.yml@v0.54.0", called by .github/workflows/fullsend-poll-jira.yml, does not support`},
		{name: "user-owned caller pins a poll workflow that supports the keys", setup: serve(jiraAuthListsWorkflowFixture), authEnv: []string{"WRITE_GROUPS"}, enabled: true, uses: upstreamPoll + "@" + pin},
		{name: "user-owned caller calls its own copy that predates the keys", setup: func(fc *forge.FakeClient) {
			fc.FileContents["group/project/"+reusableJiraPollWorkflowPath] = []byte(jiraOAuthWorkflowFixture)
		}, authEnv: []string{"WRITE_GROUPS"}, enabled: true, uses: "./" + reusableJiraPollWorkflowPath, wantErr: "does not support"},
		{name: "user-owned caller whose reference has no ref is not checked", authEnv: []string{"WRITE_GROUPS"}, enabled: true, uses: upstreamPoll},
		// The old workflow then runs the vendored binary, which supports the keys.
		{name: "vendored, user-owned caller pins a poll workflow that predates the keys", setup: serve(jiraOAuthWorkflowFixture), authEnv: []string{"FULLSEND_JIRA_WRITE_GROUPS"}, enabled: true, vendored: true, uses: upstreamPoll + "@" + pin},
		{name: "vendored, caller read error fails closed", setup: func(fc *forge.FakeClient) {
			fc.GetFileContentErrors = map[string]error{"group/project/" + scaffold.JiraPollCallerPath: errors.New("api down")}
		}, authEnv: []string{"FULLSEND_JIRA_WRITE_GROUPS"}, ref: pin, enabled: true, vendored: true, wantErr: "api down"},
		{name: "vendored, user-owned caller, fullsend_ref predates the keys", setup: serve(jiraOAuthWorkflowFixture), authEnv: []string{"FULLSEND_JIRA_WRITE_GROUPS"}, ref: pin, enabled: true, vendored: true, uses: upstreamPoll + "@" + pin},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			if tt.setup != nil {
				tt.setup(fc)
			}
			d := gitlabJiraDiscovery(fc, jiraPollState{authEnv: tt.authEnv})
			d.jira.enabled = tt.enabled
			d.resolved.FullsendRef = tt.ref
			if tt.vendored {
				d.resolved.Vendor, d.resolved.Forge = true, ForgeGitHub
			}
			if tt.managed {
				fc.FileContents["group/project/"+scaffold.JiraPollCallerPath] = []byte(scaffold.JiraPollCallerMarker + "\n")
			}
			if tt.uses != "" {
				d.resolved.Forge = ForgeGitHub
				fc.FileContents["group/project/"+scaffold.JiraPollCallerPath] = []byte("jobs:\n  poll:\n    uses: " + tt.uses + "\n    secrets: inherit\n")
			}
			if tt.installed != "" {
				d.components = []ComponentStatus{{Name: "workflow", Present: true, Actual: tt.installed}}
			}
			err := checkJiraAuthorizationEnvSupport(context.Background(), d, ConvergeConfig{}, NewRefResolver(fc))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	// The check finds supporting refs by this marker, so the workflow must keep it.
	t.Run("the current workflow carries the marker", func(t *testing.T) {
		content, err := os.ReadFile("../../" + reusableJiraPollWorkflowPath)
		require.NoError(t, err)
		assert.Contains(t, string(content), jiraAuthorizationEnvMarker)
	})

	t.Run("pin without an upstream client", func(t *testing.T) {
		d := gitlabJiraDiscovery(forge.NewFakeClient(), jiraPollState{authEnv: []string{"WRITE_GROUPS"}})
		d.resolved.FullsendRef = pin
		require.ErrorContains(t, checkJiraAuthorizationEnvSupport(context.Background(), d, ConvergeConfig{}, nil), "cannot be checked")
	})

	t.Run("stamped scaffold without an upstream client", func(t *testing.T) {
		d := gitlabJiraDiscovery(forge.NewFakeClient(), jiraPollState{authEnv: []string{"WRITE_GROUPS"}})
		d.components = []ComponentStatus{{Name: "workflow", Present: true, Actual: pin}}
		require.NoError(t, checkJiraAuthorizationEnvSupport(context.Background(), d, ConvergeConfig{}, nil))
	})
}

func TestEffectiveJiraPollState_CollectsListVariablesForAnyTracker(t *testing.T) {
	managed, err := config.ParsePerRepoConfigWriter([]byte("authorization:\n  - provider: jira\n    write:\n      groups_from: WRITE_GROUPS\n"))
	require.NoError(t, err)
	st, err := effectiveJiraPollState(ResolvedConfig{Owner: "acme", Repo: "api", Managed: managed}, nil)
	require.NoError(t, err)
	assert.Nil(t, st.scope)
	assert.Equal(t, []string{"WRITE_GROUPS"}, st.authEnv)
}

func TestCheckJiraProjectMembersSupport(t *testing.T) {
	for _, tc := range []struct {
		name, ref, installed, content, want string
		key, vendor, noClient, fetchError   bool
	}{
		{name: "absent", ref: "old"},
		{name: "current", key: true},
		{name: "supported", key: true, ref: "new", content: "# capability: jira-check-project-members\n3\n"},
		{name: "tag alone is not support", key: true, ref: "tag", content: `// yaml:"check_project_members,omitempty"`, want: "does not support"},
		{name: "old", key: true, ref: "old", content: "old config", want: "does not support"},
		{name: "missing", key: true, ref: "old", want: "support could not be determined"},
		{name: "installed old", key: true, installed: "old", want: "support could not be determined"},
		{name: "vendored", key: true, vendor: true, ref: "old"},
		{name: "no client", key: true, ref: "old", noClient: true, want: "cannot be checked"},
		{name: "fetch error", key: true, ref: "old", fetchError: true, want: "upstream unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			delete(fc.FileContentsAnyRef, shimOwner+"/"+shimRepo+"/"+config.ManagedConfigSchemaDeclarationPath)
			ref := tc.ref
			if ref == "" {
				ref = tc.installed
			}
			if tc.content != "" {
				fc.FileContentsRef[shimOwner+"/"+shimRepo+"/internal/config/managed-config-schema@"+ref] = []byte(tc.content)
			}
			if tc.fetchError {
				fc.Errors["GetFileContentAtRef"] = errors.New("upstream unavailable")
			}
			d := gitlabJiraDiscovery(fc, jiraPollState{checkProjectMembersSet: tc.key})
			d.resolved.FullsendRef, d.resolved.Vendor = tc.ref, tc.vendor
			if tc.installed != "" {
				d.components = []ComponentStatus{{Name: "workflow", Present: true, Actual: tc.installed}}
			}
			resolver := NewRefResolver(fc)
			if tc.noClient {
				resolver = nil
			}
			err := checkJiraProjectMembersSupport(t.Context(), d, ConvergeConfig{}, resolver)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestEffectiveJiraPollState_ProjectMembersKey(t *testing.T) {
	for _, value := range []string{"true", "false"} {
		for _, tracking := range []string{"", jiraPollEnabledConfig} {
			managed, err := config.ParsePerRepoConfigWriter([]byte(tracking + "authorization:\n  - provider: jira\n    check_project_members: " + value + "\n"))
			require.NoError(t, err)
			st, err := effectiveJiraPollState(ResolvedConfig{Owner: "acme", Repo: "api", Managed: managed}, nil)
			require.NoError(t, err)
			assert.True(t, st.checkProjectMembersSet)
			assert.Equal(t, tracking != "", st.scope != nil)
		}
	}
}

func TestCheckJiraProjectMembersSupport_UserCaller(t *testing.T) {
	for _, tc := range []struct {
		name, uses, content, want string
		callerError, sourceError  bool
	}{
		{name: "supported", uses: "upstream/project/.github/workflows/reusable-poll-jira.yml@new", content: "# capability: jira-check-project-members\n3\n"},
		{name: "old fork", uses: "upstream/project/.github/workflows/reusable-poll-jira.yml@old", content: "3\n", want: "does not support"},
		{name: "custom wrapper without schema", uses: "acme/ci/.github/workflows/reusable-poll-jira.yml@v1"},
		{name: "upstream without schema", uses: "fullsend-ai/fullsend/.github/workflows/reusable-poll-jira.yml@old", want: "support could not be determined"},
		{name: "unlocated", uses: "upstream/project/.github/workflows/reusable-poll-jira.yml"},
		{name: "local", uses: "./.github/workflows/reusable-poll-jira.yml"},
		{name: "caller error", callerError: true, want: "caller unavailable"},
		{name: "source error", uses: "upstream/project/.github/workflows/reusable-poll-jira.yml@old", sourceError: true, want: "source unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			delete(fc.FileContentsAnyRef, shimOwner+"/"+shimRepo+"/"+config.ManagedConfigSchemaDeclarationPath)
			d := gitlabJiraDiscovery(fc, jiraPollState{checkProjectMembersSet: true, enabled: true})
			d.resolved.Forge = ForgeGitHub
			fc.FileContents["group/project/"+scaffold.JiraPollCallerPath] = []byte("jobs:\n  poll:\n    uses: " + tc.uses + "\n")
			if tc.callerError {
				fc.GetFileContentErrors = map[string]error{"group/project/" + scaffold.JiraPollCallerPath: errors.New("caller unavailable")}
			}
			if tc.content != "" {
				target, ref, _ := strings.Cut(tc.uses, "@")
				parts := strings.SplitN(target, "/", 3)
				fc.FileContentsRef[parts[0]+"/"+parts[1]+"/internal/config/managed-config-schema@"+ref] = []byte(tc.content)
			}
			if tc.sourceError {
				fc.Errors["GetFileContentAtRef"] = errors.New("source unavailable")
			}
			err := checkJiraProjectMembersSupport(t.Context(), d, ConvergeConfig{}, NewRefResolver(fc))
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
				if tc.uses != "" {
					assert.Contains(t, err.Error(), tc.uses)
				}
			}
		})
	}
}

func TestJiraProjectMembersCapabilityDeclaration(t *testing.T) {
	content, err := os.ReadFile("../config/managed-config-schema")
	require.NoError(t, err)
	assert.Contains(t, strings.Split(string(content), "\n"), jiraProjectMembersCapabilityMarker)
}
