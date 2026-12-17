package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/mintclient"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// writeKillSwitchFixture writes a local code harness and registers it in
// config.yaml after the overlay lines, or in config.base.yaml when overlay
// is "-" (no config.yaml at all). base, when set, is written as
// config.base.yaml.
func writeKillSwitchFixture(t *testing.T, overlay, base string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agents"), 0o755))
	writePolicyFixture(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agents", "code.md"), []byte("You are a coding agent."), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness", "code.yaml"),
		[]byte("agent: agents/code.md\nrole: coder\npolicy: policies/base.yaml\n"), 0o644))
	const agents = "agents:\n  - harness/code.yaml\n"
	if overlay == "-" {
		base = agents + base
	} else {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(agents+overlay), 0o644))
	}
	if base != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(base), 0o644))
	}
	return dir
}

func runKillSwitchAgent(t *testing.T, dir string, sOpts statusOpts, out io.Writer) error {
	t.Helper()
	return runDefaultBranchAgent(t, dir, resolveFlags{}, sOpts, out)
}

func runDefaultBranchAgent(t *testing.T, dir string, rFlags resolveFlags, sOpts statusOpts, out io.Writer) error {
	t.Helper()
	rFlags.maxDepth, rFlags.maxResources = 10, 50
	return runAgent(context.Background(), "code", dir, "", t.TempDir(), "", nil, false, "", "github", "",
		rFlags, sOpts, ui.New(out), false, runOverrideFlags{})
}

// TestRunAgent_KillSwitch checks that fullsend run reads kill_switch from the
// layered config and stops before it resolves the harness (#5416), and that
// a switch that is off, or turned off over the base, lets the run go on to
// the sandbox (the fake openshell fails it there).
func TestRunAgent_KillSwitch(t *testing.T) {
	tests := []struct {
		name     string
		overlay  string
		base     string
		wantStop bool
	}{
		{name: "on in config.yaml", overlay: "kill_switch: true\n", wantStop: true},
		{name: "on in config.base.yaml", base: "kill_switch: true\n", wantStop: true},
		{name: "on in a base-only config", overlay: "-", base: "kill_switch: true\n", wantStop: true},
		{name: "omitted", overlay: ""},
		{name: "off in config.yaml", overlay: "kill_switch: false\n"},
		{name: "off in config.yaml over on in config.base.yaml", overlay: "kill_switch: false\n", base: "kill_switch: true\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useFakeOpenshell(t)
			dir := writeKillSwitchFixture(t, tt.overlay, tt.base)

			var buf bytes.Buffer
			err := runKillSwitchAgent(t, dir, statusOpts{}, &buf)
			require.Error(t, err)
			if !tt.wantStop {
				assert.Contains(t, err.Error(), "openshell")
				assert.Contains(t, buf.String(), "Loading harness")
				return
			}
			assert.Equal(t, "kill switch active; set kill_switch: false in config.yaml to resume", err.Error())
			assert.Contains(t, buf.String(), "Kill switch is active")
			assert.NotContains(t, buf.String(), "Loading harness", "the run stops before harness resolution")
		})
	}
}

// TestRunAgent_KillSwitchInSiblingConfig covers the config that runtime
// selection reads (loadRunConfig), which can be the sibling .fullsend/
// config when --fullsend-dir has no config.yaml: its kill switch stops the
// run as well, and it cannot turn off a switch the root config turns on. A
// sibling next to a root config.yaml, or a base-only sibling next to a root
// config.base.yaml, is not read by the run, so its switch does not count.
func TestRunAgent_KillSwitchInSiblingConfig(t *testing.T) {
	for _, tt := range []struct {
		name     string
		overlay  string // writeKillSwitchFixture overlay; "-" registers the harness in a root config.base.yaml
		base     string // writeKillSwitchFixture base
		noRoot   bool   // remove the root config.yaml
		file     string // written under .fullsend/
		content  string
		wantStop bool
	}{
		{name: "config.yaml, no root config", noRoot: true, file: "config.yaml", content: "kill_switch: true\n", wantStop: true},
		{name: "base-only config.base.yaml, no root config", noRoot: true, file: "config.base.yaml", content: "kill_switch: true\n", wantStop: true},
		{name: "config.yaml next to a root config.base.yaml", overlay: "-", file: "config.yaml", content: "kill_switch: true\n", wantStop: true},
		{name: "off in config.yaml next to a root config.base.yaml", overlay: "-", file: "config.yaml", content: "kill_switch: false\n"},
		{name: "off in config.yaml next to a root config.base.yaml that turns it on", overlay: "-", base: "kill_switch: true\n", file: "config.yaml", content: "kill_switch: false\n", wantStop: true},
		{name: "config.yaml next to a root config.yaml", file: "config.yaml", content: "kill_switch: true\n"},
		{name: "base-only config.base.yaml next to a root config.base.yaml", overlay: "-", file: "config.base.yaml", content: "kill_switch: true\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			useFakeOpenshell(t)
			dir := writeKillSwitchFixture(t, tt.overlay, tt.base)
			if tt.noRoot {
				require.NoError(t, os.Remove(filepath.Join(dir, "config.yaml")))
			}
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".fullsend"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".fullsend", tt.file), []byte(tt.content), 0o644))

			var buf bytes.Buffer
			err := runKillSwitchAgent(t, dir, statusOpts{}, &buf)
			require.Error(t, err)
			if !tt.wantStop {
				assert.Contains(t, err.Error(), "openshell", "output: %s", buf.String())
				return
			}
			assert.Equal(t, "kill switch active; set kill_switch: false in config.yaml to resume", err.Error())
			assert.NotContains(t, buf.String(), "Loading harness", "the run stops before harness resolution")
		})
	}
}

// TestRunAgent_UnloadableRunConfigStopsBeforeHarness checks that a config
// runtime selection cannot load stops the run at the kill switch check,
// before harness resolution: it may be the one that turns the switch on.
func TestRunAgent_UnloadableRunConfigStopsBeforeHarness(t *testing.T) {
	useFakeOpenshell(t)
	dir := writeKillSwitchFixture(t, "-", "")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".fullsend"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".fullsend", "config.yaml"), []byte("kill_switch: [\n"), 0o644))

	var buf bytes.Buffer
	err := runKillSwitchAgent(t, dir, statusOpts{}, &buf)
	require.ErrorIs(t, err, errParsingConfigRuntime)
	assert.NotContains(t, buf.String(), "Loading harness", "the run stops before harness resolution")
}

// TestRunAgent_KillSwitchStopsBeforeVault checks that a stopped run makes no
// Vault request: with no job identity, Vault resolution would fail, yet the
// run stops on the kill switch and posts its comment.
func TestRunAgent_KillSwitchStopsBeforeVault(t *testing.T) {
	useFakeOpenshell(t)
	withVaultEnv(t, map[string]string{})
	fc, _ := stubConfigErrStatus(t, nil)
	dir := writeKillSwitchFixture(t, `kill_switch: true
connections:
  corp:
    kind: vault
    vault_address: https://vault.example.com
    vault_audience: https://vault.example.com/fullsend
secrets:
  JIRA_TOKEN:
    connection: corp
    vault_secrets: [kv/data/fullsend/repos/github.com/acme/repo/jira]
`, "")

	var buf bytes.Buffer
	err := runKillSwitchAgent(t, dir, configErrStatusOpts, &buf)
	require.Error(t, err)
	assert.Equal(t, "kill switch active; set kill_switch: false in config.yaml to resume", err.Error())
	assert.Len(t, fc.IssueComments["org/my-repo/42"], 1, "output: %s", buf.String())
}

// TestRunAgent_KillSwitchStopsBeforeBundleParse checks the same for the
// native runner secrets bundle: an invalid one would fail its parse, yet the
// run stops on the kill switch and posts its comment.
func TestRunAgent_KillSwitchStopsBeforeBundleParse(t *testing.T) {
	useFakeOpenshell(t)
	fc, _ := stubConfigErrStatus(t, nil)
	writeRunnerSecretsFile(t, `{"A": 42}`)
	dir := writeKillSwitchFixture(t, "kill_switch: true\n", "")

	var buf bytes.Buffer
	err := runKillSwitchAgent(t, dir, configErrStatusOpts, &buf)
	require.Error(t, err)
	assert.Equal(t, "kill switch active; set kill_switch: false in config.yaml to resume", err.Error())
	assert.Len(t, fc.IssueComments["org/my-repo/42"], 1, "output: %s", buf.String())
}

// TestRunAgent_KillSwitchCustomAgentPostsNoComment checks the documented
// limit: the stop comment's token is minted for the agent name, so a custom
// agent whose name is not a mint role gets no comment, and the run still
// stops with the reason in the job log.
func TestRunAgent_KillSwitchCustomAgentPostsNoComment(t *testing.T) {
	useFakeOpenshell(t)
	fc, _ := stubConfigErrStatus(t, nil)
	var roles []string
	statusMintToken = func(_ context.Context, req mintclient.MintRequest) (*mintclient.MintResult, error) {
		roles = append(roles, req.Role)
		return nil, errors.New("role not allowed")
	}
	dir := writeKillSwitchFixture(t, "kill_switch: true\n", "")

	var buf bytes.Buffer
	err := runAgent(context.Background(), "qualityflow", dir, "", t.TempDir(), "", nil, false, "", "github", "",
		resolveFlags{maxDepth: 10, maxResources: 50}, configErrStatusOpts, ui.New(&buf), false, runOverrideFlags{})
	require.Error(t, err)
	assert.Equal(t, "kill switch active; set kill_switch: false in config.yaml to resume", err.Error())
	require.NotEmpty(t, roles)
	for _, role := range roles {
		assert.Equal(t, "qualityflow", role, "the token is minted for the agent name")
	}
	assert.Empty(t, fc.IssueComments)
	assert.Contains(t, buf.String(), "Kill switch is active")
	assert.Contains(t, buf.String(), "Failed to post kill switch stop status")
}

// TestRunAgent_KillSwitchStatusUsesFullsendDirConfig checks that a stop
// caused by the sibling .fullsend/ config posts its comment with the
// settings of the config in --fullsend-dir, as the run's other status
// comments do: its mint URL, and its status_notifications.
func TestRunAgent_KillSwitchStatusUsesFullsendDirConfig(t *testing.T) {
	const commentsOff = "status_notifications:\n  comment:\n    start: disabled\n    completion: disabled\n"
	for _, tt := range []struct {
		name         string
		rootBase     string // extra lines for the root config.base.yaml
		wantComments int
	}{
		{name: "mint_url in the root config.base.yaml", rootBase: "mint_url: https://mint.example.com\n", wantComments: 1},
		{name: "root config.base.yaml turns comments off", rootBase: "mint_url: https://mint.example.com\n" + commentsOff},
	} {
		t.Run(tt.name, func(t *testing.T) {
			useFakeOpenshell(t)
			fc, mintCalls := stubConfigErrStatus(t, nil)
			dir := writeKillSwitchFixture(t, "-", tt.rootBase)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, ".fullsend"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".fullsend", "config.yaml"), []byte("kill_switch: true\n"), 0o644))

			var buf bytes.Buffer
			// No --mint-url: the mint URL can only come from the config.
			err := runKillSwitchAgent(t, dir, statusOpts{statusRepo: "org/my-repo", statusNum: 42}, &buf)
			require.Error(t, err)
			assert.Equal(t, "kill switch active; set kill_switch: false in config.yaml to resume", err.Error())
			assert.Len(t, fc.IssueComments["org/my-repo/42"], tt.wantComments, "output: %s", buf.String())
			assert.Equal(t, tt.wantComments > 0, *mintCalls > 0, "a token is minted only for a comment that is posted")
			if tt.wantComments == 0 {
				assert.NotContains(t, buf.String(), "Posted kill switch stop status comment", "no comment, so none is logged")
			}
		})
	}
}

func TestRunAgent_KillSwitchPostsFailureStatus(t *testing.T) {
	useFakeOpenshell(t)
	fc, _ := stubConfigErrStatus(t, nil)
	dir := writeKillSwitchFixture(t, "kill_switch: true\n", "")

	var buf bytes.Buffer
	err := runKillSwitchAgent(t, dir, configErrStatusOpts, &buf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kill switch active")

	comments := fc.IssueComments["org/my-repo/42"]
	require.Len(t, comments, 1, "output: %s", buf.String())
	body := comments[0].Body
	assert.Contains(t, body, "<!-- fullsend:agent-status:run-9098 -->")
	assert.Contains(t, body, "<!-- fullsend:status:terminal -->")
	assert.Contains(t, body, "Finished Code")
	assert.Contains(t, body, "Failure")
	assert.Contains(t, body, "kill switch active; set kill_switch: false in config.yaml to resume")
}

func TestRunAgent_KillSwitchWithoutStatusOptsPostsNothing(t *testing.T) {
	useFakeOpenshell(t)
	fc, mintCalls := stubConfigErrStatus(t, nil)
	dir := writeKillSwitchFixture(t, "kill_switch: true\n", "")

	err := runKillSwitchAgent(t, dir, statusOpts{}, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kill switch active")
	assert.Zero(t, *mintCalls)
	assert.Empty(t, fc.IssueComments)
}

// TestRunAgent_KillSwitchPostsJiraStatus covers the run a Jira poll hands to
// the dispatch workflow's matrix, which skips the route job's kill-switch
// step: the status goes to the Jira work item, not to GitHub.
func TestRunAgent_KillSwitchPostsJiraStatus(t *testing.T) {
	useFakeOpenshell(t)
	unsetWorkItemEnv(t)
	_, mintCalls := stubConfigErrStatus(t, nil)
	for _, key := range []string{jira.TokenEnvVar, jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar, "JIRA_TOKEN"} {
		t.Setenv(key, "")
	}
	t.Setenv(jira.TokenEnvVar, "test-token")

	var (
		mu     sync.Mutex
		writes []string
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_edge/tenant_info":
			_, _ = io.WriteString(w, `{"cloudId":"`+testJiraCloudID+`"}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"comments":[],"total":0,"maxResults":100,"startAt":0}`)
		default:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			writes = append(writes, r.Method+" "+r.URL.Path+" "+string(body))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"10001"}`)
		}
	}))
	t.Cleanup(srv.Close)
	useJiraScopedTestClient(t, srv)

	dir := writeKillSwitchFixture(t, "kill_switch: true\ntracker:\n  jira:\n    base_url: "+srv.URL+"\n    api_url: "+srv.URL+"\n    project: PROJ\n", "")
	writeDispatchPayload(t, dir, jiraCodeDispatchPayload)

	var buf bytes.Buffer
	err := runKillSwitchAgent(t, dir, configErrStatusOpts, &buf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kill switch active")
	assert.Zero(t, *mintCalls, "a Jira-sourced run posts its status to Jira, not to GitHub")

	mu.Lock()
	joined := strings.Join(writes, "\n")
	mu.Unlock()
	assert.Contains(t, joined, "/rest/api/3/issue/PROJ-1/comment")
	// The Jira body splits the text at the underscore, so only the start of
	// the reason is matched; the GitHub test pins the whole text.
	assert.Contains(t, joined, "Failure (kill switch active")
	assert.Contains(t, joined, `"terminal":true`)
}
