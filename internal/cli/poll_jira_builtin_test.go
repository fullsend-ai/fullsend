package cli

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/fetch"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/harnessdispatch"
	"github.com/fullsend-ai/fullsend/internal/normevent"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// clearFullsendForgejoEnv blanks every FULLSEND_FORGEJO_* variable, so a
// test that expects the default GitHub resolver does not depend on whether
// the host or CI job configures a Forgejo agent-definition source or
// per-instance Forgejo tokens. t.Setenv restores each at test cleanup.
func clearFullsendForgejoEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "FULLSEND_FORGEJO_") {
			t.Setenv(k, "")
		}
	}
}

// jiraBuiltinTestRoles are the harness roles of the built-in agents.
var jiraBuiltinTestRoles = map[string]string{
	"triage": "triage", "code": "coder", "review": "review",
	"fix": "coder", "retro": "retro", "prioritize": "prioritize",
}

// jiraLabelTrigger matches label being added to a Jira work item, the
// shape of the label arm of the built-in triage and code triggers. On
// Jira a person asks for an agent only by adding a label (ADR 0096).
func jiraLabelTrigger(label string) string {
	return `trigger: >
  event.entity.kind == "work_item"
    && event.source.system == "jira"
    && event.transition.kind == "label_changed"
    && event.transition.label.name == "` + label + `"
    && event.transition.label.action == "added"
`
}

// jiraBuiltinTestHarness is a built-in agent harness with an optional
// trigger: block.
func jiraBuiltinTestHarness(name, trigger string) string {
	return "agent: agents/" + name + ".md\nrole: " + jiraBuiltinTestRoles[name] + "\nslug: fullsend-ai-" + name +
		"\nmodel: opus\nimage: ghcr.io/fullsend-ai/fullsend-sandbox:latest\n" + trigger
}

// defaultJiraBuiltinTriggers gives triage and code a trigger on the label
// that starts each of them in the agents release: ready-for-triage and
// ready-to-code.
func defaultJiraBuiltinTriggers() map[string]string {
	return map[string]string{
		"triage": jiraLabelTrigger("ready-for-triage"),
		"code":   jiraLabelTrigger("ready-to-code"),
	}
}

// stubJiraBuiltins makes newCELMatcher resolve built-in agents from local
// harness files instead of the agents repository. triggers maps a built-in
// name to its trigger: block (a nil map means defaultJiraBuiltinTriggers);
// a built-in it does not name gets a harness with no trigger, and one in
// unavailable fails to resolve. It returns the names the resolver was
// asked for.
func stubJiraBuiltins(t *testing.T, triggers map[string]string, unavailable ...string) *[]string {
	t.Helper()
	if triggers == nil {
		triggers = defaultJiraBuiltinTriggers()
	}
	dir := t.TempDir()
	requested := &[]string{}
	orig := newJiraBuiltinResolverFn
	newJiraBuiltinResolverFn = func() harnessdispatch.BuiltinResolver {
		return func(_ context.Context, name string, opts harness.ComposeOpts) (string, harness.ComposeOpts, bool, error) {
			*requested = append(*requested, name)
			if slices.Contains(unavailable, name) {
				return "", opts, false, nil
			}
			path := filepath.Join(dir, name+".yaml")
			if err := os.WriteFile(path, []byte(jiraBuiltinTestHarness(name, triggers[name])), 0o644); err != nil {
				t.Errorf("write %s: %v", path, err)
				return "", opts, false, nil
			}
			return path, opts, true, nil
		}
	}
	t.Cleanup(func() { newJiraBuiltinResolverFn = orig })
	return requested
}

// jiraLabelEvent returns a Jira event in which a person with write access
// adds label to a work item.
func jiraLabelEvent(t *testing.T, label string) *normevent.Event {
	t.Helper()
	return jiraLabelAddedEvent(t, label, normevent.RoleWrite)
}

// matchedAgents returns the agents m dispatches when a person with write
// access adds label to a Jira work item.
func matchedAgents(t *testing.T, m *celMatcher, label string) []string {
	t.Helper()
	records, err := m.Match(context.Background(), jiraLabelEvent(t, label))
	require.NoError(t, err)
	var agents []string
	for _, r := range records {
		agents = append(agents, r.Agent)
	}
	return agents
}

func writeMatcherConfig(t *testing.T, dir, yamlText string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yamlText), 0o644))
}

func jiraCandidateNames(m *celMatcher) []string {
	names, _ := m.DispatchCandidates()
	return names
}

// TestNewCELMatcher_FreshInstallDispatchesBuiltins is the #9503
// regression: a config written by setup (roles:, no agents:), or no config
// at all, dispatches the built-in triage and code agents from Jira.
func TestNewCELMatcher_FreshInstallDispatchesBuiltins(t *testing.T) {
	for name, configYAML := range map[string]string{
		"roles only":     "version: \"1\"\nroles: [triage, coder, review, fix, retro, prioritize]\n",
		"roles absent":   "version: \"1\"\n",
		"no config file": "",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if configYAML != "" {
				writeMatcherConfig(t, dir, configYAML)
			}
			requested := stubJiraBuiltins(t, nil)

			m, err := newCELMatcher(context.Background(), dir)
			require.NoError(t, err)
			assert.Equal(t, []string{"triage", "code"}, *requested, "only the Jira-capable built-ins are considered, once each")
			assert.Equal(t, []string{"triage", "code"}, jiraCandidateNames(m))
			assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "ready-for-triage"))
			assert.Equal(t, []string{"code"}, matchedAgents(t, m, "ready-to-code"))
		})
	}
}

// TestNewCELMatcher_HonorsConfiguredRoles covers the roles: subset: only
// the built-in agents the roles select are fetched and dispatched, so an
// unselected built-in that cannot load does not fail the poll.
func TestNewCELMatcher_HonorsConfiguredRoles(t *testing.T) {
	t.Run("roles triage dispatches triage but not code", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\nroles: [triage]\n")
		requested := stubJiraBuiltins(t, nil)

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.Equal(t, []string{"triage"}, *requested, "an unselected built-in is not fetched")
		assert.Equal(t, []string{"triage"}, jiraCandidateNames(m))
		assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "ready-for-triage"))
		assert.Empty(t, matchedAgents(t, m, "ready-to-code"))
	})

	t.Run("roles coder dispatches code", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\nroles: [coder]\n")
		stubJiraBuiltins(t, nil)

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.Equal(t, []string{"code"}, jiraCandidateNames(m))
		assert.Equal(t, []string{"code"}, matchedAgents(t, m, "ready-to-code"))
		assert.Empty(t, matchedAgents(t, m, "ready-for-triage"))
	})

	t.Run("an explicitly disabled agent stays disabled", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\nroles: [triage, coder]\nagents:\n  - name: code\n    enabled: false\n")
		requested := stubJiraBuiltins(t, nil)

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.NotContains(t, *requested, "code")
		assert.Equal(t, []string{"triage"}, jiraCandidateNames(m))
	})
}

// TestNewCELMatcher_ShorthandOverrideEntries covers agents: entries with
// no source (ADR 0091, ADR 0162): they tune the built-in agent and keep it
// dispatchable, with harness: blocks composed on the built-in harness.
func TestNewCELMatcher_ShorthandOverrideEntries(t *testing.T) {
	dir := t.TempDir()
	writeMatcherConfig(t, dir, `version: "1"
agents:
  - name: triage
    runtime: claude
  - name: code
    effort: low
    harness:
      model: sonnet
`)
	requested := stubJiraBuiltins(t, nil)

	m, err := newCELMatcher(context.Background(), dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"triage", "code"}, *requested)
	require.Equal(t, []string{"triage", "code"}, jiraCandidateNames(m))
	assert.Equal(t, "sonnet", m.Candidates[1].Harness.Model, "harness: block override applies")
	assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "ready-for-triage"))
	assert.Equal(t, []string{"code"}, matchedAgents(t, m, "ready-to-code"))
}

// TestNewCELMatcher_CustomSourcesTakePrecedence covers a source entry
// named after a built-in, which replaces it, and an additional custom
// agent, which is dispatchable beside the built-ins.
func TestNewCELMatcher_CustomSourcesTakePrecedence(t *testing.T) {
	dir := t.TempDir()
	harnessDir := filepath.Join(dir, "harness")
	require.NoError(t, os.MkdirAll(harnessDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(harnessDir, "code.yaml"),
		[]byte(strings.Replace(jiraBuiltinTestHarness("code", jiraLabelTrigger("ready-to-implement")), "model: opus", "model: haiku", 1)), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(harnessDir, "docs-bot.yaml"),
		[]byte("agent: agents/docs.md\nrole: triage\nslug: docs-bot\nmodel: opus\nimage: ghcr.io/fullsend-ai/fullsend-sandbox:latest\n"+jiraLabelTrigger("ready-for-docs")), 0o644))
	writeMatcherConfig(t, dir, `version: "1"
agents:
  - name: code
    source: harness/code.yaml
  - name: docs-bot
    source: harness/docs-bot.yaml
`)
	requested := stubJiraBuiltins(t, nil)

	m, err := newCELMatcher(context.Background(), dir)
	require.NoError(t, err)
	assert.NotContains(t, *requested, "code", "the built-in code harness is not resolved when a source entry replaces it")
	assert.Equal(t, []string{"code", "docs-bot", "triage"}, jiraCandidateNames(m))
	assert.Equal(t, "haiku", m.Candidates[0].Harness.Model, "the custom harness is used")

	assert.Empty(t, matchedAgents(t, m, "ready-to-code"), "the built-in code trigger is replaced")
	assert.Equal(t, []string{"code"}, matchedAgents(t, m, "ready-to-implement"))
	assert.Equal(t, []string{"docs-bot"}, matchedAgents(t, m, "ready-for-docs"))
	assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "ready-for-triage"))
}

func TestNewCELMatcher_DisabledAgentsStayDisabled(t *testing.T) {
	t.Run("disabled built-in", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\nagents:\n  - name: code\n    enabled: false\n")
		requested := stubJiraBuiltins(t, nil)

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.NotContains(t, *requested, "code")
		assert.Equal(t, []string{"triage"}, jiraCandidateNames(m))
		assert.Empty(t, matchedAgents(t, m, "ready-to-code"))
	})

	t.Run("every candidate disabled", func(t *testing.T) {
		dir := t.TempDir()
		yamlText := "version: \"1\"\nagents:\n"
		for _, name := range config.ValidAgentNames() {
			yamlText += "  - name: " + name + "\n    enabled: false\n"
		}
		writeMatcherConfig(t, dir, yamlText)
		requested := stubJiraBuiltins(t, nil)

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.Empty(t, *requested, "the fallback does not reintroduce disabled built-ins")
		assert.Empty(t, jiraCandidateNames(m))
		assert.Empty(t, matchedAgents(t, m, "ready-for-triage"))
		assert.Empty(t, matchedAgents(t, m, "ready-to-code"))
	})
}

func TestNewCELMatcher_BuiltinResolutionFailures(t *testing.T) {
	t.Run("one built-in unavailable", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\n")
		stubJiraBuiltins(t, nil, "code")

		// An incomplete matcher would advance the checkpoints past events
		// only the unavailable built-in could match, so the poll fails.
		_, err := newCELMatcher(context.Background(), dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "some agents could not be loaded")
		assert.Contains(t, err.Error(), "built-in agent code")

		// Once the built-in resolves again, the poll can dispatch it.
		stubJiraBuiltins(t, nil)
		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.Equal(t, []string{"triage", "code"}, jiraCandidateNames(m))
	})

	t.Run("every built-in unavailable", func(t *testing.T) {
		// Matching nothing would advance every checkpoint past the
		// cycle's events, so the poll fails and retries next cycle.
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\n")
		stubJiraBuiltins(t, nil, config.ValidAgentNames()...)

		_, err := newCELMatcher(context.Background(), dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no agents could be loaded")
	})

	t.Run("kill switch resolves nothing", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\nkill_switch: true\n")
		requested := stubJiraBuiltins(t, nil)

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.Empty(t, *requested)
		names, suppressed := m.DispatchCandidates()
		assert.Empty(t, names)
		assert.True(t, suppressed)
	})
}

// countingRefClient counts GetRef calls on a fake forge client.
type countingRefClient struct {
	*forge.FakeClient
	getRef atomic.Int32
}

func (c *countingRefClient) GetRef(ctx context.Context, owner, repo, refPath string) (string, error) {
	c.getRef.Add(1)
	return c.FakeClient.GetRef(ctx, owner, repo, refPath)
}

// TestAgentsRepoBuiltinResolver_VersionPinned resolves built-in agents
// through the agents-repo fallback fullsend run uses: a release build reads
// its own release tag, other builds main, and every built-in is read from
// the one commit the ref resolves to.
func TestAgentsRepoBuiltinResolver_VersionPinned(t *testing.T) {
	const sha = "abcdef1234567890abcdef1234567890abcdef12"
	clearFullsendForgejoEnv(t)
	var served atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		switch r.URL.Path {
		case "/" + sha + "/harness/triage.yaml":
			_, _ = w.Write([]byte(jiraBuiltinTestHarness("triage", jiraLabelTrigger("ready-for-triage"))))
		case "/" + sha + "/harness/code.yaml":
			_, _ = w.Write([]byte(jiraBuiltinTestHarness("code", jiraLabelTrigger("ready-to-code"))))
		case "/" + sha + "/agents/triage.md", "/" + sha + "/agents/code.md":
			_, _ = w.Write([]byte("# agent\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	hostname, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	require.NoError(t, err)
	tlsCfg := srv.TLS.Clone()
	tlsCfg.InsecureSkipVerify = true
	policy := fetch.NewTestPolicy(tlsCfg, []string{hostname}, []string{port})
	origPrefix := defaultAgentsRepoURLPrefix
	defaultAgentsRepoURLPrefix = srv.URL + "/"
	t.Cleanup(func() { defaultAgentsRepoURLPrefix = origPrefix })

	tests := map[string]struct {
		version, commit, ref string
	}{
		"release build reads its tag": {version: "0.85.0", commit: "abc123def456", ref: "fullsend-ai/agents/tags/v0.85.0"},
		"dev build reads main":        {version: "dev", commit: "", ref: "fullsend-ai/agents/heads/main"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			origVersion, origSHA := version, commitSHA
			version, commitSHA = tt.version, tt.commit
			t.Cleanup(func() { version, commitSHA = origVersion, origSHA })

			dir := filepath.Join(t.TempDir(), ".fullsend")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			// The server serves only the triage and code harnesses; the
			// other built-ins are not Jira dispatch targets, so they are never
			// requested and need no disabling.
			writeMatcherConfig(t, dir, "version: \"1\"\nallowed_remote_resources:\n  - "+srv.URL+"/\n")
			cfg, err := config.LoadConfig(dir, config.LoadOpts{MissingOK: true})
			require.NoError(t, err)

			client := &countingRefClient{FakeClient: forge.NewFakeClient()}
			client.Refs[tt.ref] = sha
			resolver := agentsRepoBuiltinResolver(client, ui.New(io.Discard))

			candidates, err := harnessdispatch.ListEffectiveTriggeredHarnesses(context.Background(), dir, cfg, &policy, resolver)
			require.NoError(t, err)
			var names []string
			for _, c := range candidates {
				names = append(names, c.Name)
			}
			assert.Equal(t, []string{"triage", "code"}, names)
			assert.Equal(t, int32(1), client.getRef.Load(), "the agents ref is resolved once per matcher")
		})
	}
}

func TestAgentsRepoBuiltinResolver_Unresolvable(t *testing.T) {
	clearFullsendForgejoEnv(t)
	opts := harness.ComposeOpts{WorkspaceRoot: t.TempDir()}

	t.Run("unknown agent or no client", func(t *testing.T) {
		client := &countingRefClient{FakeClient: forge.NewFakeClient()}
		_, _, ok, err := agentsRepoBuiltinResolver(client, ui.New(io.Discard))(context.Background(), "custom", opts)
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Zero(t, client.getRef.Load())
		_, _, ok, err = agentsRepoBuiltinResolver(nil, ui.New(io.Discard))(context.Background(), "triage", opts)
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("ref lookup fails once for every built-in", func(t *testing.T) {
		client := &countingRefClient{FakeClient: forge.NewFakeClient()}
		resolve := agentsRepoBuiltinResolver(client, ui.New(io.Discard))
		for _, name := range []string{"triage", "code"} {
			_, _, ok, err := resolve(context.Background(), name, opts)
			require.NoError(t, err)
			assert.False(t, ok)
		}
		assert.Equal(t, int32(1), client.getRef.Load())
	})
}

func TestNewJiraBuiltinResolver_Default(t *testing.T) {
	clearFullsendForgejoEnv(t)
	assert.NotNil(t, newJiraBuiltinResolverFn())
}

// allJiraBuiltinTriggers gives every built-in a Jira label trigger, each
// on its own ready-for-<name> label for the built-ins beyond triage and
// code, so a test shows which of them the matcher leaves out on purpose.
func allJiraBuiltinTriggers() map[string]string {
	triggers := defaultJiraBuiltinTriggers()
	for _, name := range []string{"review", "fix", "retro", "prioritize"} {
		triggers[name] = jiraLabelTrigger("ready-for-" + name)
	}
	return triggers
}

// TestNewCELMatcher_UnsupportedBuiltinsNotDispatched covers the built-ins
// the Jira matcher never dispatches: review, fix and retro only act on a
// proposed change and prioritize has no supported Jira path. Their
// harnesses are not fetched, even when they carry a Jira trigger.
func TestNewCELMatcher_UnsupportedBuiltinsNotDispatched(t *testing.T) {
	for name, configYAML := range map[string]string{
		"default roles":         "version: \"1\"\n",
		"every role":            "version: \"1\"\nroles: [triage, coder, review, fix, retro, prioritize]\n",
		"override-only entries": "version: \"1\"\nagents:\n  - name: prioritize\n    runtime: claude\n  - name: review\n    runtime: claude\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeMatcherConfig(t, dir, configYAML)
			requested := stubJiraBuiltins(t, allJiraBuiltinTriggers())

			m, err := newCELMatcher(context.Background(), dir)
			require.NoError(t, err)
			assert.Equal(t, []string{"triage", "code"}, *requested)
			assert.Equal(t, []string{"triage", "code"}, jiraCandidateNames(m))
			assert.Empty(t, matchedAgents(t, m, "ready-for-prioritize"), "prioritize has no Jira support yet")
			for _, label := range []string{"ready-for-review", "ready-for-fix", "ready-for-retro"} {
				assert.Empty(t, matchedAgents(t, m, label), label)
			}
			assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "ready-for-triage"))
			assert.Equal(t, []string{"code"}, matchedAgents(t, m, "ready-to-code"))
		})
	}

	t.Run("an explicitly registered custom agent is still dispatched", func(t *testing.T) {
		dir := t.TempDir()
		harnessDir := filepath.Join(dir, "harness")
		require.NoError(t, os.MkdirAll(harnessDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(harnessDir, "prioritize.yaml"),
			[]byte(jiraBuiltinTestHarness("prioritize", jiraLabelTrigger("ready-for-prioritize"))), 0o644))
		writeMatcherConfig(t, dir, "version: \"1\"\nagents:\n  - name: prioritize\n    source: harness/prioritize.yaml\n")
		stubJiraBuiltins(t, nil)

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.Equal(t, []string{"prioritize"}, matchedAgents(t, m, "ready-for-prioritize"))
		assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "ready-for-triage"))
	})
}

// TestNewCELMatcher_UnrelatedBuiltinsCannotBlockPoll shows an unavailable
// built-in that is not a Jira dispatch target does not fail the poll, while
// an unavailable Jira-capable built-in still does (and a custom source
// needs no fetch for the built-in it replaces).
func TestNewCELMatcher_UnrelatedBuiltinsCannotBlockPoll(t *testing.T) {
	t.Run("unsupported built-ins unavailable", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\n")
		stubJiraBuiltins(t, allJiraBuiltinTriggers(), "review", "fix", "retro", "prioritize")

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "ready-for-triage"))
		assert.Equal(t, []string{"code"}, matchedAgents(t, m, "ready-to-code"))
	})

	t.Run("a Jira-capable built-in unavailable still fails the poll", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\n")
		stubJiraBuiltins(t, allJiraBuiltinTriggers(), "triage")

		_, err := newCELMatcher(context.Background(), dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "built-in agent triage: harness could not be resolved")
		assert.Contains(t, err.Error(), "allowed_remote_resources", "the error says where to look")
	})

	t.Run("custom sources need no built-in fetch", func(t *testing.T) {
		dir := t.TempDir()
		harnessDir := filepath.Join(dir, "harness")
		require.NoError(t, os.MkdirAll(harnessDir, 0o755))
		for _, name := range []string{"triage", "code"} {
			require.NoError(t, os.WriteFile(filepath.Join(harnessDir, name+".yaml"),
				[]byte(jiraBuiltinTestHarness(name, defaultJiraBuiltinTriggers()[name])), 0o644))
		}
		writeMatcherConfig(t, dir, "version: \"1\"\nagents:\n  - name: triage\n    source: harness/triage.yaml\n  - name: code\n    source: harness/code.yaml\n")
		requested := stubJiraBuiltins(t, nil, config.ValidAgentNames()...)

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.Empty(t, *requested)
		assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "ready-for-triage"))
		assert.Equal(t, []string{"code"}, matchedAgents(t, m, "ready-to-code"))
	})
}

// TestNewCELMatcher_RestrictedAgentSourceAccess runs the production
// resolver against a forge client with no access to the agents repository,
// and with allowed_remote_resources: [], using a controlled fixture instead
// of the network.
func TestNewCELMatcher_RestrictedAgentSourceAccess(t *testing.T) {
	clearFullsendForgejoEnv(t)
	const sha = "abcdef1234567890abcdef1234567890abcdef12"
	useResolver := func(t *testing.T, client forge.Client) {
		t.Helper()
		orig := newJiraBuiltinResolverFn
		newJiraBuiltinResolverFn = func() harnessdispatch.BuiltinResolver {
			return agentsRepoBuiltinResolver(client, ui.New(io.Discard))
		}
		t.Cleanup(func() { newJiraBuiltinResolverFn = orig })
	}
	writeCustomHarnesses := func(t *testing.T, dir string) {
		t.Helper()
		harnessDir := filepath.Join(dir, "harness")
		require.NoError(t, os.MkdirAll(harnessDir, 0o755))
		for _, name := range []string{"triage", "code"} {
			require.NoError(t, os.WriteFile(filepath.Join(harnessDir, name+".yaml"),
				[]byte(jiraBuiltinTestHarness(name, defaultJiraBuiltinTriggers()[name])), 0o644))
		}
	}
	const customSources = "agents:\n  - name: triage\n    source: harness/triage.yaml\n  - name: code\n    source: harness/code.yaml\n"

	t.Run("custom sources poll with no agents repository access", func(t *testing.T) {
		dir := t.TempDir()
		writeCustomHarnesses(t, dir)
		writeMatcherConfig(t, dir, "version: \"1\"\nallowed_remote_resources: []\n"+customSources)
		client := &countingRefClient{FakeClient: forge.NewFakeClient()}
		useResolver(t, client)

		m, err := newCELMatcher(context.Background(), dir)
		require.NoError(t, err)
		assert.Zero(t, client.getRef.Load(), "no built-in is looked up")
		assert.Equal(t, []string{"triage"}, matchedAgents(t, m, "ready-for-triage"))
		assert.Equal(t, []string{"code"}, matchedAgents(t, m, "ready-to-code"))
	})

	t.Run("a built-in with the agents repository not allowed fails the poll", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\nallowed_remote_resources: []\n")
		client := &countingRefClient{FakeClient: forge.NewFakeClient()}
		client.Refs["fullsend-ai/agents/heads/main"] = sha
		client.Refs["fullsend-ai/agents/tags/v0.85.0"] = sha
		useResolver(t, client)

		_, err := newCELMatcher(context.Background(), dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "harness could not be resolved")
	})

	t.Run("an unreachable agents repository fails the poll", func(t *testing.T) {
		dir := t.TempDir()
		writeMatcherConfig(t, dir, "version: \"1\"\n")
		useResolver(t, forge.NewFakeClient())

		_, err := newCELMatcher(context.Background(), dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no agents could be loaded")
	})
}

// TestNewJiraBuiltinResolver_TokenAuth shows the default resolver sends the
// configured GitHub token on the agents-ref lookup, and falls back to an
// anonymous lookup only when no token is available.
func TestNewJiraBuiltinResolver_TokenAuth(t *testing.T) {
	clearFullsendForgejoEnv(t)
	var auth atomic.Value
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		// Only the REST lookup carries the token; the git-protocol
		// fallback that follows its failure is anonymous.
		if strings.HasPrefix(r.URL.Path, "/api/v3/") {
			auth.Store(r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	origServer := githubServerBaseURLFn
	githubServerBaseURLFn = func() string { return srv.URL }
	t.Cleanup(func() { githubServerBaseURLFn = origServer })
	t.Setenv("GITHUB_API_URL", srv.URL+"/api/v3")
	origAuth := ghAuthTokenFn
	ghAuthTokenFn = func() ([]byte, error) { return nil, errGitHubTokenMissing }
	t.Cleanup(func() { ghAuthTokenFn = origAuth })

	lookup := func(t *testing.T) string {
		t.Helper()
		auth.Store("")
		requests.Store(0)
		opts := harness.ComposeOpts{WorkspaceRoot: t.TempDir()}
		_, _, ok, err := newJiraBuiltinResolverFn()(context.Background(), "triage", opts)
		require.NoError(t, err)
		assert.False(t, ok, "the fixture server has no agents repository")
		assert.Positive(t, requests.Load(), "the resolver must attempt the ref lookup")
		got, _ := auth.Load().(string)
		return got
	}

	for _, tt := range []struct {
		name, ghToken, githubToken, want string
	}{
		{name: "GH_TOKEN", ghToken: "poll-token", want: "Bearer poll-token"},
		{name: "GITHUB_TOKEN", githubToken: "operator-token", want: "Bearer operator-token"},
		{name: "GH_TOKEN takes precedence", ghToken: "poll-token", githubToken: "operator-token", want: "Bearer poll-token"},
		{name: "no token"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GH_TOKEN", tt.ghToken)
			t.Setenv("GITHUB_TOKEN", tt.githubToken)
			assert.Equal(t, tt.want, lookup(t))
		})
	}
}
