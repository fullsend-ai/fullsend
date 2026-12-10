package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// otherJiraSite is a site no test connection is configured for.
const otherJiraSite = "https://expected.atlassian.net"

// newRecordingJiraServer starts a TLS server that counts every request and
// answers 404, and points real Jira clients at it with Jira credentials set.
// The site is srv.URL+"/site" and the custom API gateway srv.URL+"/gw".
func newRecordingJiraServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	orig := jiraScopedTestOptions
	jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(srv.Client())}
	t.Cleanup(func() { jiraScopedTestOptions = orig })
	for _, key := range []string{jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar, "JIRA_TOKEN"} {
		t.Setenv(key, "")
	}
	t.Setenv(jira.TokenEnvVar, "jira-secret-token")
	return srv, &requests
}

// expectSiteSource is one way of configuring the Jira connection.
type expectSiteSource struct {
	name        string
	trackerName string
	project     string
	fullsendDir string
	reader      config.PerRepoConfigReader
}

// expectSiteSources returns the configuration shapes whose effective Jira
// site is site and whose API gateway is gateway: legacy tracker.jira,
// canonical connections.jira, a tracker.jira inherited from
// config.base.yaml, and an overlay that replaces the inherited site with
// site.
func expectSiteSources(t *testing.T, site, gateway string) []expectSiteSource {
	t.Helper()
	legacy := func(base string) string {
		return "tracker:\n  jira:\n    base_url: " + base + "\n    api_url: " + gateway + "\n    project: PROJ\n"
	}
	canonical := "connections:\n  jira:\n    kind: jira\n    base_url: " + site + "\n    api_url: " + gateway + "\n    allowed_targets:\n      projects: [PROJ]\n"
	return []expectSiteSource{
		{name: "legacy tracker.jira", trackerName: trackerJira, reader: parseTestConfig(t, legacy(site))},
		{name: "canonical connections.jira", trackerName: trackerJira, project: "PROJ", reader: parseTestConfig(t, canonical)},
		{name: "inherited", fullsendDir: writeLayeredConfig(t, legacy(site), "")},
		{name: "overlay replaces inherited site", fullsendDir: writeLayeredConfig(t, legacy(otherJiraSite), legacy(site))},
	}
}

// expectSiteCommands runs each Jira operation used by retro with real
// clients. create and add-label run without a prior duplicate search.
var expectSiteCommands = []struct {
	name string
	run  func(s expectSiteSource, expected string) error
}{
	{"get", func(s expectSiteSource, expected string) error {
		return runIssuesGet(context.Background(), &issuesGetConfig{
			trackerName: s.trackerName, project: s.project, number: 7, fullsendDir: s.fullsendDir,
			expectJiraSite: expected, testConfigReader: s.reader, testWriter: io.Discard, testErrWriter: io.Discard,
		})
	}},
	{"find-duplicates", func(s expectSiteSource, expected string) error {
		return runIssuesFindDuplicates(context.Background(), &issuesFindDuplicatesConfig{
			trackerName: s.trackerName, project: s.project, title: "Retro: flaky checkout", state: tracker.IssueStateAll,
			maxCandidates: defaultDuplicateSearchCandidates, fullsendDir: s.fullsendDir,
			expectJiraSite: expected, testConfigReader: s.reader, testWriter: io.Discard,
		})
	}},
	{"create", func(s expectSiteSource, expected string) error {
		return runIssuesCreate(context.Background(), &issuesCreateConfig{
			trackerName: s.trackerName, project: s.project, title: "Retro: flaky checkout", issueType: "Task",
			fullsendDir: s.fullsendDir, expectJiraSite: expected, testConfigReader: s.reader, testWriter: io.Discard,
		})
	}},
	{"add-label", func(s expectSiteSource, expected string) error {
		return runIssuesLabel(context.Background(), &issuesLabelConfig{
			trackerName: s.trackerName, project: s.project, number: 7, label: "retro", fullsendDir: s.fullsendDir,
			expectJiraSite: expected, testConfigReader: s.reader, testPrinter: ui.New(io.Discard),
		}, labelAdd)
	}},
}

func TestExpectJiraSite_MismatchSendsNoRequest(t *testing.T) {
	srv, requests := newRecordingJiraServer(t)
	site := srv.URL + "/site"
	for _, s := range expectSiteSources(t, site, srv.URL+"/gw") {
		for _, c := range expectSiteCommands {
			t.Run(s.name+"/"+c.name, func(t *testing.T) {
				before := requests.Load()
				err := c.run(s, otherJiraSite)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "Jira site mismatch")
				assert.Contains(t, err.Error(), otherJiraSite, "the error names the expected site")
				assert.Contains(t, err.Error(), site, "the error names the resolved site")
				assert.NotContains(t, err.Error(), "jira-secret-token")
				assert.Equal(t, before, requests.Load(), "a mismatched site sends no request")
			})
		}
	}
}

func TestExpectJiraSite_MatchProceeds(t *testing.T) {
	srv, requests := newRecordingJiraServer(t)
	site := srv.URL + "/site"
	for _, s := range expectSiteSources(t, site, srv.URL+"/gw") {
		for _, c := range expectSiteCommands {
			t.Run(s.name+"/"+c.name, func(t *testing.T) {
				before := requests.Load()
				// An equivalent spelling of base_url: upper-case scheme,
				// explicit default port, and a trailing slash.
				u := strings.Replace(site, "https://", "HTTPS://", 1)
				err := c.run(s, u+"/")
				// The recording server answers 404, so the operation
				// itself fails, but only after reaching Jira.
				if err != nil {
					assert.NotContains(t, err.Error(), "mismatch")
				}
				assert.Greater(t, requests.Load(), before, "a matching site proceeds to Jira")
			})
		}
	}
}

func TestExpectJiraSite_OmittedKeepsBehavior(t *testing.T) {
	srv, requests := newRecordingJiraServer(t)
	for _, s := range expectSiteSources(t, srv.URL+"/site", srv.URL+"/gw") {
		for _, c := range expectSiteCommands {
			t.Run(s.name+"/"+c.name, func(t *testing.T) {
				before := requests.Load()
				_ = c.run(s, "")
				assert.Greater(t, requests.Load(), before, "without the assertion the configured site is used")
			})
		}
	}
}

func TestExpectJiraSite_ComparesBaseURLNotGateway(t *testing.T) {
	srv, requests := newRecordingJiraServer(t)
	gateway := srv.URL + "/gw"
	s := expectSiteSources(t, srv.URL+"/site", gateway)[0]
	for _, c := range expectSiteCommands {
		t.Run(c.name, func(t *testing.T) {
			before := requests.Load()
			err := c.run(s, gateway)
			require.ErrorContains(t, err, "Jira site mismatch")
			assert.Contains(t, err.Error(), "tracker.jira.base_url")
			assert.Equal(t, before, requests.Load())
		})
	}
}

func TestExpectJiraSite_SameProjectOtherSiteRefused(t *testing.T) {
	// Both sites allow PROJ; only the site decides.
	reader := parseTestConfig(t, "connections:\n  jira:\n    kind: jira\n    base_url: https://other.atlassian.net\n    allowed_targets:\n      projects: [PROJ]\n")
	err := checkExpectedJiraSite(trackerJira, otherJiraSite, "", reader)
	require.ErrorContains(t, err, "Jira site mismatch")
	assert.Contains(t, err.Error(), "connections.jira.base_url resolves to https://other.atlassian.net")
}

func TestExpectJiraSite_InvalidOrUnsupported(t *testing.T) {
	reader := parseTestConfig(t, testJiraConfig)

	t.Run("credentials in the expected URL are not echoed", func(t *testing.T) {
		err := checkExpectedJiraSite(trackerJira, "https://bot:hunter2@example.atlassian.net", "", reader)
		require.ErrorContains(t, err, "--expect-jira-site must be an https URL")
		assert.NotContains(t, err.Error(), "hunter2")
	})
	for _, bad := range []string{"example.atlassian.net", "http://example.atlassian.net", "https://example.atlassian.net?x=1", "https://example.atlassian.net#f", " "} {
		t.Run("invalid "+bad, func(t *testing.T) {
			require.ErrorContains(t, checkExpectedJiraSite(trackerJira, bad, "", reader), "--expect-jira-site must be an https URL")
		})
	}
	t.Run("no Jira connection", func(t *testing.T) {
		require.ErrorContains(t, checkExpectedJiraSite(trackerJira, otherJiraSite, "", nil), "tracker.jira.base_url")
	})
	t.Run("tracker cannot be resolved", func(t *testing.T) {
		require.ErrorContains(t, checkExpectedJiraSite("", otherJiraSite, "", nil), "--tracker is required")
	})
	t.Run("GitHub and GitLab refuse the flag before any request", func(t *testing.T) {
		for _, name := range []string{trackerGitHub, trackerGitLab} {
			fc := forge.NewFakeClient()
			err := runIssuesCreate(context.Background(), &issuesCreateConfig{
				trackerName: name, project: "acme/widgets", title: "t", expectJiraSite: otherJiraSite,
				testClient: tracker.NewForgeClient(fc), testWriter: io.Discard,
			})
			require.ErrorContains(t, err, "--expect-jira-site is only supported with --tracker jira")
			assert.Empty(t, fc.CreatedIssues)
		}
	})
}

func TestNormalizeJiraSiteURL(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"https://acme.atlassian.net", "https://acme.atlassian.net"},
		{"https://acme.atlassian.net/", "https://acme.atlassian.net"},
		{"HTTPS://ACME.Atlassian.NET//", "https://acme.atlassian.net"},
		{"https://acme.atlassian.net:443", "https://acme.atlassian.net"},
		{"  https://acme.atlassian.net  ", "https://acme.atlassian.net"},
		{"https://jira.example.com:8443/Jira/", "https://jira.example.com:8443/Jira"},
	} {
		got, ok := normalizeJiraSiteURL(tc.in)
		require.True(t, ok, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
	for _, bad := range []string{"", "acme.atlassian.net", "http://acme.atlassian.net", "https://u:p@acme.atlassian.net", "https://acme.atlassian.net?", "https:acme"} {
		_, ok := normalizeJiraSiteURL(bad)
		assert.False(t, ok, bad)
	}
	a, _ := normalizeJiraSiteURL("https://acme.atlassian.net")
	b, _ := normalizeJiraSiteURL("https://acme.atlassian.net/jira")
	assert.NotEqual(t, a, b, "a different context path is a different site")
}

func TestExpectJiraSite_FlagRegistered(t *testing.T) {
	for _, c := range []struct {
		name string
		long string
		flag bool
	}{
		{"get", newIssuesGetCmd().Long, newIssuesGetCmd().Flags().Lookup(expectJiraSiteFlag) != nil},
		{"find-duplicates", newIssuesFindDuplicatesCmd().Long, newIssuesFindDuplicatesCmd().Flags().Lookup(expectJiraSiteFlag) != nil},
		{"create", newIssuesCreateCmd().Long, newIssuesCreateCmd().Flags().Lookup(expectJiraSiteFlag) != nil},
		{"add-label", newIssuesAddLabelCmd().Long, newIssuesAddLabelCmd().Flags().Lookup(expectJiraSiteFlag) != nil},
		{"remove-label", newIssuesRemoveLabelCmd().Long, newIssuesRemoveLabelCmd().Flags().Lookup(expectJiraSiteFlag) != nil},
	} {
		assert.True(t, c.flag, c.name)
		assert.Contains(t, c.long, "--expect-jira-site asserts", c.name)
	}
	var buf bytes.Buffer
	cmd := newIssuesCreateCmd()
	cmd.SetOut(&buf)
	_ = cmd.Usage()
	assert.Contains(t, buf.String(), "--expect-jira-site")
}

// An explicitly empty --expect-jira-site (typically an unset variable passed
// as --expect-jira-site "$JIRA_BASE_URL") must fail instead of silently
// skipping the check, and must do so before any command runs.
func TestExpectJiraSite_ExplicitEmptyRejected(t *testing.T) {
	srv, requests := newRecordingJiraServer(t)
	_ = srv
	for _, c := range []struct {
		name string
		cmd  func() *cobra.Command
		args []string
	}{
		{"get", newIssuesGetCmd, []string{"--number", "7"}},
		{"find-duplicates", newIssuesFindDuplicatesCmd, []string{"--title", "t"}},
		{"create", newIssuesCreateCmd, []string{"--title", "t"}},
		{"add-label", newIssuesAddLabelCmd, []string{"--number", "7", "--label", "retro"}},
		{"remove-label", newIssuesRemoveLabelCmd, []string{"--number", "7", "--label", "retro"}},
	} {
		for _, form := range [][]string{{"--expect-jira-site="}, {"--expect-jira-site", ""}} {
			t.Run(c.name+"/"+strings.Join(form, " "), func(t *testing.T) {
				cmd := c.cmd()
				cmd.SetOut(io.Discard)
				cmd.SetErr(io.Discard)
				cmd.SetArgs(append(append([]string{"--tracker", "jira"}, c.args...), form...))
				err := cmd.Execute()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "--expect-jira-site")
				assert.Contains(t, err.Error(), "must not be empty")
				assert.Zero(t, requests.Load(), "an empty assertion sends no request")
			})
		}
	}
}

func TestExpectJiraSite_OmittedFlagParses(t *testing.T) {
	cmd := newIssuesGetCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--number", "7"}))
	require.NoError(t, cmd.ParseFlags([]string{"--expect-jira-site", otherJiraSite}))
	assert.Equal(t, otherJiraSite, cmd.Flags().Lookup(expectJiraSiteFlag).Value.String())
}
