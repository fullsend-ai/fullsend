package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestNewIssuesLabelCmds_Flags(t *testing.T) {
	add := newIssuesAddLabelCmd()
	remove := newIssuesRemoveLabelCmd()
	assert.Equal(t, "add-label", add.Name())
	assert.Equal(t, "remove-label", remove.Name())
	for _, f := range []string{"tracker", "project", "number", "label", "token", "fullsend-dir", "connection"} {
		assert.NotNil(t, add.Flags().Lookup(f), "add-label --%s", f)
		assert.NotNil(t, remove.Flags().Lookup(f), "remove-label --%s", f)
	}

	found := map[string]bool{}
	for _, sub := range newIssuesCmd().Commands() {
		found[sub.Name()] = true
	}
	assert.True(t, found["add-label"])
	assert.True(t, found["remove-label"])
}

func TestIssuesLabelCmds_RequiredFlags(t *testing.T) {
	for _, cmd := range []func() error{
		func() error {
			c := newIssuesAddLabelCmd()
			c.SetArgs([]string{"--tracker", "github", "--project", "o/r"})
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			return c.Execute()
		},
		func() error {
			c := newIssuesRemoveLabelCmd()
			c.SetArgs([]string{"--tracker", "github", "--project", "o/r", "--number", "1"})
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			return c.Execute()
		},
	} {
		err := cmd()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "required flag")
	}
}

// newLabelFake returns a fake forge with issue 5 in project carrying labels.
// The issue reports the GitHub-style web URL of project.
func newLabelFake(project string, labels ...string) *forge.FakeClient {
	return newLabelFakeAt(project, "https://github.com/"+project+"/issues/5", labels...)
}

// newLabelFakeAt is newLabelFake with an explicit issue web URL, which
// names the repository the issue currently lives in.
func newLabelFakeAt(project, issueURL string, labels ...string) *forge.FakeClient {
	fc := forge.NewFakeClient()
	fc.OpenIssues = map[string][]forge.Issue{project: {{Number: 5, URL: issueURL, Labels: labels}}}
	return fc
}

func fakeIssueLabels(t *testing.T, fc *forge.FakeClient, project string) []string {
	t.Helper()
	i := strings.LastIndex(project, "/")
	issue, err := fc.GetIssue(context.Background(), project[:i], project[i+1:], 5)
	require.NoError(t, err)
	return issue.Labels
}

// runForgeLabel runs a label command once against a fake forge.
func runForgeLabel(t *testing.T, cfg issuesLabelConfig, op labelOp, fc *forge.FakeClient) error {
	t.Helper()
	cfg.testClient = tracker.NewForgeClient(fc)
	cfg.testPrinter = ui.New(&bytes.Buffer{})
	return runIssuesLabel(context.Background(), &cfg, op)
}

func TestRunIssuesLabel_GitHub(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	fc := newLabelFake("acme/widgets", "bug")
	cfg := issuesLabelConfig{
		trackerName:      trackerGitHub,
		project:          "acme/widgets",
		number:           5,
		label:            "triaged",
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	for range 2 {
		require.NoError(t, runForgeLabel(t, cfg, labelAdd, fc))
		assert.Equal(t, []string{"bug", "triaged"}, fakeIssueLabels(t, fc, "acme/widgets"))
	}
	for range 2 {
		require.NoError(t, runForgeLabel(t, cfg, labelRemove, fc))
		assert.Equal(t, []string{"bug"}, fakeIssueLabels(t, fc, "acme/widgets"))
	}
	assert.Equal(t, []string{"acme/widgets/5/triaged"}, fc.RemovedIssueLabels, "a repeated remove sends nothing")
}

func TestRunIssuesLabel_GitLabNested(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	for _, form := range []struct {
		name, config string
	}{
		{"connections", gitlabConnectionsConfig},
		{"legacy tracker", gitlabLegacyConfig},
	} {
		t.Run(form.name, func(t *testing.T) {
			fc := newLabelFakeAt("grp/sub/proj", "https://gitlab.com/grp/sub/proj/-/issues/5")
			cfg := issuesLabelConfig{
				trackerName:      trackerGitLab,
				project:          "grp/sub/proj",
				number:           5,
				label:            "needs-info",
				testConfigReader: parseTestConfig(t, form.config),
			}
			for range 2 {
				require.NoError(t, runForgeLabel(t, cfg, labelAdd, fc))
				assert.Equal(t, []string{"needs-info"}, fakeIssueLabels(t, fc, "grp/sub/proj"))
			}
			for range 2 {
				require.NoError(t, runForgeLabel(t, cfg, labelRemove, fc))
				assert.Empty(t, fakeIssueLabels(t, fc, "grp/sub/proj"))
			}
			assert.Equal(t, []string{"grp/sub/proj/5/needs-info"}, fc.RemovedIssueLabels)
		})
	}
}

func TestRunIssuesLabel_SourceRepoAllowed(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	fc := newLabelFake("src/repo")
	cfg := issuesLabelConfig{trackerName: trackerGitHub, project: "src/repo", number: 5, label: "x"}
	require.NoError(t, runForgeLabel(t, cfg, labelAdd, fc))
	assert.Equal(t, []string{"x"}, fakeIssueLabels(t, fc, "src/repo"))
}

func TestRunIssuesLabel_ForgeDenied(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "src/group/repo")
	tests := []struct {
		name    string
		tracker string
		project string
		config  string
	}{
		{"github repo outside allowed targets", trackerGitHub, "evil/widgets", githubConnectionsConfig},
		{"github without config", trackerGitHub, "acme/widgets", ""},
		{"gitlab sibling group sharing a prefix", trackerGitLab, "grp-other/proj", gitlabConnectionsConfig},
		{"gitlab nested project outside groups", trackerGitLab, "platform/other/proj", gitlabLegacyConfig},
	}
	for _, tt := range tests {
		for _, op := range []labelOp{labelAdd, labelRemove} {
			t.Run(tt.name+"/"+op.verb, func(t *testing.T) {
				cfg := issuesLabelConfig{
					trackerName: tt.tracker,
					project:     tt.project,
					number:      5,
					label:       "keep",
					testForgeClient: func(string, string, string) (tracker.Client, error) {
						t.Fatal("no client is built for a denied project")
						return nil, nil
					},
					testPrinter: ui.New(&bytes.Buffer{}),
				}
				if tt.config != "" {
					cfg.testConfigReader = parseTestConfig(t, tt.config)
				}
				assertIssueTargetDenied(t, runIssuesLabel(context.Background(), &cfg, op))
			})
		}
	}
}

// TestRunIssuesLabel_ForgeIssueMoved covers a repository that was renamed or
// transferred: its old name still reaches the issue, which reports the
// location it lives in now. That location must be authorized too.
func TestRunIssuesLabel_ForgeIssueMoved(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	tests := []struct {
		name     string
		tracker  string
		config   string
		project  string
		issueURL string
		base     string
	}{
		{"github moved to a denied owner", trackerGitHub, githubConnectionsConfig, "acme/widgets", "https://github.com/evil/widgets/issues/5", ""},
		{"gitlab moved to a denied group", trackerGitLab, gitlabConnectionsConfig, "grp/proj", "https://gitlab.com/evil/proj/-/issues/5", ""},
		{"github response without a URL", trackerGitHub, githubConnectionsConfig, "acme/widgets", "", ""},
		{"github unrecognized URL", trackerGitHub, githubConnectionsConfig, "acme/widgets", "https://github.com/acme/widgets/pull/5", ""},
	}
	for _, tt := range tests {
		for _, op := range []labelOp{labelAdd, labelRemove} {
			t.Run(tt.name+"/"+op.verb, func(t *testing.T) {
				fc := newLabelFakeAt(tt.project, tt.issueURL, "keep")
				cfg := issuesLabelConfig{
					trackerName:      tt.tracker,
					project:          tt.project,
					number:           5,
					label:            "keep",
					testConfigReader: parseTestConfig(t, tt.config),
				}
				if op.verb == labelAdd.verb {
					cfg.label = "new"
				}
				assertIssueTargetDenied(t, runForgeLabel(t, cfg, op, fc))
				assert.Equal(t, []string{"keep"}, fakeIssueLabels(t, fc, tt.project))
				assert.Empty(t, fc.RemovedIssueLabels)
			})
		}
	}
}

func TestForgeIssueURLProject(t *testing.T) {
	tests := []struct {
		name, tracker, base, url, want string
	}{
		{"github", trackerGitHub, "", "https://github.com/acme/widgets/issues/5", "acme/widgets"},
		{"github enterprise", trackerGitHub, "https://ghe.example.com", "https://ghe.example.com/acme/widgets/issues/5", "acme/widgets"},
		{"gitlab nested", trackerGitLab, "", "https://gitlab.com/grp/sub/proj/-/issues/5", "grp/sub/proj"},
		{"gitlab relative URL root", trackerGitLab, "https://example.com/gitlab", "https://example.com/gitlab/grp/proj/-/issues/5", "grp/proj"},
		{"gitlab without the marker", trackerGitLab, "", "https://gitlab.com/grp/proj/issues/5", ""},
		{"empty", trackerGitHub, "", "", ""},
		{"no project", trackerGitHub, "", "https://github.com/issues/5", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := forgeIssueURLProject(tt.tracker, tt.base, tt.url)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestForgeURLProjectMarkers(t *testing.T) {
	issuesAndPull := []string{"/issues/", "/pull/"}
	for _, tt := range []struct {
		name, tracker, url, want string
		markers                  []string
	}{
		{"github pull request", trackerGitHub, "https://github.com/acme/widgets/pull/5", "acme/widgets", issuesAndPull},
		{"github issue", trackerGitHub, "https://github.com/acme/widgets/issues/5", "acme/widgets", issuesAndPull},
		{"pull request refused by default markers", trackerGitHub, "https://github.com/acme/widgets/pull/5", "", []string{"/issues/"}},
		{"repository named like a marker", trackerGitHub, "https://github.com/acme/issues/pull/5", "acme/issues", issuesAndPull},
		{"pull request in a repository named issues", trackerGitHub, "https://github.com/acme/issues/pull/42", "acme/issues", issuesAndPull},
		{"pull request in an owner named issues", trackerGitHub, "https://github.com/issues/repo/pull/42", "issues/repo", issuesAndPull},
		{"issue in a repository named pull", trackerGitHub, "https://github.com/acme/pull/issues/42", "acme/pull", issuesAndPull},
		{"issue in a repository named issues", trackerGitHub, "https://github.com/acme/issues/issues/42", "acme/issues", issuesAndPull},
		{"gitlab ignores github markers", trackerGitLab, "https://gitlab.com/grp/proj/-/issues/5", "grp/proj", issuesAndPull},
		{"gitlab merge request is not an issue", trackerGitLab, "https://gitlab.com/grp/proj/-/pull/5", "", issuesAndPull},
		{"gitlab merge request by marker", trackerGitLab, "https://gitlab.com/grp/proj/-/merge_requests/5", "grp/proj", []string{"/-/merge_requests/"}},
		{"gitlab merge request refused by default markers", trackerGitLab, "https://gitlab.com/grp/proj/-/merge_requests/5", "", nil},
		{"gitlab work item", trackerGitLab, "https://gitlab.com/grp/proj/-/work_items/5", "grp/proj", []string{"/-/issues/"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := forgeURLProject(tt.tracker, "", tt.url, tt.markers...)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestRunIssuesLabel_GitHubRedirectOverHTTP drives the real GitHub client
// against a server that redirects the old repository name: a move to a
// denied owner must be refused before any mutation is sent, and a move to an
// allowed repository must be changed under its new name.
func TestRunIssuesLabel_GitHubRedirectOverHTTP(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	for _, op := range []labelOp{labelAdd, labelRemove} {
		for _, tt := range []struct {
			name, newRepo string
			denied        bool
		}{
			{"denied", "evil/widgets", true},
			{"allowed", "acme/renamed", false},
		} {
			t.Run(tt.name+"/"+op.verb, func(t *testing.T) {
				var requests []string
				var srv *httptest.Server
				srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests = append(requests, r.Method+" "+r.URL.Path)
					switch {
					case r.URL.Path == "/repos/acme/widgets/issues/5":
						http.Redirect(w, r, srv.URL+"/repos/"+tt.newRepo+"/issues/5", http.StatusMovedPermanently)
					case r.Method == http.MethodGet && r.URL.Path == "/repos/"+tt.newRepo+"/issues/5":
						_, _ = w.Write([]byte(`{"number":5,"html_url":"https://github.com/` + tt.newRepo + `/issues/5","labels":[{"name":"keep"}]}`))
					case r.URL.Path == "/repos/"+tt.newRepo+"/issues/5/labels" || r.URL.Path == "/repos/"+tt.newRepo+"/issues/5/labels/keep":
						_, _ = w.Write([]byte(`[]`))
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					}
				}))
				defer srv.Close()

				cfg := issuesLabelConfig{
					trackerName:      trackerGitHub,
					project:          "acme/widgets",
					number:           5,
					label:            "new",
					testConfigReader: parseTestConfig(t, githubConnectionsConfig),
					testPrinter:      ui.New(&bytes.Buffer{}),
					testClient:       tracker.NewForgeClient(gh.New("test-token").WithBaseURL(srv.URL)),
				}
				if op.verb == labelRemove.verb {
					cfg.label = "keep"
				}
				err := runIssuesLabel(context.Background(), &cfg, op)
				if tt.denied {
					assertIssueTargetDenied(t, err)
					for _, r := range requests {
						assert.True(t, strings.HasPrefix(r, "GET "), "only reads before the denial, got %s", r)
					}
					return
				}
				require.NoError(t, err)
				for _, r := range requests {
					assert.NotContains(t, r, "/repos/acme/widgets/issues/5/", "the mutation must not use the old name")
				}
				assert.Greater(t, len(requests), 2, "the label change is sent")
			})
		}
	}
}

func TestRunIssuesLabel_TrackerRefusal(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	refused := fmt.Errorf("gitlab api: 403: %w", forge.ErrForbidden)
	tests := []struct {
		name   string
		op     labelOp
		method string
		err    error
		denied bool
	}{
		{"add refused", labelAdd, "AddIssueLabels", refused, true},
		{"remove refused", labelRemove, "RemoveIssueLabel", refused, true},
		{"read refused", labelAdd, "GetIssue", refused, true},
		{"transport error", labelAdd, "AddIssueLabels", errors.New("connection reset"), false},
		{"issue not found", labelRemove, "GetIssue", forge.ErrNotFound, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := newLabelFake("src/repo", "x")
			fc.Errors = map[string]error{tt.method: tt.err}
			label := "y"
			if tt.op.verb == labelRemove.verb {
				label = "x"
			}
			cfg := issuesLabelConfig{trackerName: trackerGitHub, project: "src/repo", number: 5, label: label}
			err := runForgeLabel(t, cfg, tt.op, fc)
			if tt.denied {
				assertIssueTargetDenied(t, err)
				assert.ErrorIs(t, err, forge.ErrForbidden, "the tracker error stays in the chain")
				assert.Contains(t, err.Error(), "GitHub refused to "+tt.op.verb+" label")
			} else {
				assertNotIssueTargetDenied(t, err)
			}
		})
	}
}

// TestRunIssuesLabel_GitHubReadRefusedOverHTTP drives the real GitHub client:
// a 403 on the mandatory initial issue read must map to the denial exit code,
// not to a generic failure.
func TestRunIssuesLabel_GitHubReadRefusedOverHTTP(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	for _, op := range []labelOp{labelAdd, labelRemove} {
		t.Run(op.verb, func(t *testing.T) {
			var methods []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				methods = append(methods, r.Method)
				assert.Equal(t, "/repos/acme/widgets/issues/5", r.URL.Path)
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
			}))
			defer srv.Close()

			cfg := issuesLabelConfig{
				trackerName:      trackerGitHub,
				project:          "acme/widgets",
				number:           5,
				label:            "triaged",
				testConfigReader: parseTestConfig(t, githubConnectionsConfig),
				testPrinter:      ui.New(&bytes.Buffer{}),
				testClient:       tracker.NewForgeClient(gh.New("test-token").WithBaseURL(srv.URL)),
			}
			err := runIssuesLabel(context.Background(), &cfg, op)
			assertIssueTargetDenied(t, err)
			assert.ErrorIs(t, err, forge.ErrForbidden)
			assert.Equal(t, []string{http.MethodGet}, methods, "only the read is attempted")
		})
	}
}

func TestRunIssuesLabel_ConnectionBaseURL(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	conf := "connections:\n  upstream:\n    kind: github\n    base_url: https://github.example.com\n    allowed_targets:\n      orgs: [corp]\n"
	fc := newLabelFake("corp/app")
	var gotBaseURL string
	cfg := issuesLabelConfig{
		trackerName:      trackerGitHub,
		project:          "corp/app",
		number:           5,
		label:            "x",
		connection:       "upstream",
		testConfigReader: parseTestConfig(t, conf),
		testPrinter:      ui.New(&bytes.Buffer{}),
		testForgeClient: func(trackerName, token, baseURL string) (tracker.Client, error) {
			gotBaseURL = baseURL
			return tracker.NewForgeClient(fc), nil
		},
	}
	require.NoError(t, runIssuesLabel(context.Background(), &cfg, labelAdd))
	assert.Equal(t, "https://github.example.com", gotBaseURL)
	assert.Equal(t, []string{"x"}, fakeIssueLabels(t, fc, "corp/app"))

	t.Run("client construction error", func(t *testing.T) {
		cfg := cfg
		cfg.testForgeClient = func(string, string, string) (tracker.Client, error) {
			return nil, errors.New("no token")
		}
		err := runIssuesLabel(context.Background(), &cfg, labelAdd)
		assertNotIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "no token")
	})
}

func newLabelJiraFake(t *testing.T, labels ...string) (tracker.Client, *tracker.FakeJiraClient) {
	t.Helper()
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	fake.Issues = map[string]*jira.Issue{
		"PROJ-5": {Key: "PROJ-5", Fields: jira.IssueFields{Labels: slices.Clone(labels), Project: &jira.ProjectRef{Key: "PROJ"}}},
		"OPS-5":  {Key: "OPS-5", Fields: jira.IssueFields{Labels: slices.Clone(labels), Project: &jira.ProjectRef{Key: "OPS"}}},
		"SEC-5":  {Key: "SEC-5", Fields: jira.IssueFields{Labels: slices.Clone(labels), Project: &jira.ProjectRef{Key: "SEC"}}},
	}
	return tc, fake
}

func TestRunIssuesLabel_Jira(t *testing.T) {
	for _, project := range []string{"", "OPS", "ops"} {
		t.Run("project="+project, func(t *testing.T) {
			tc, fake := newLabelJiraFake(t, "keep")
			key := "PROJ-5"
			if project != "" {
				key = "OPS-5"
			}
			cfg := issuesLabelConfig{
				trackerName:      trackerJira,
				project:          project,
				number:           5,
				label:            "triaged",
				testClient:       tc,
				testPrinter:      ui.New(&bytes.Buffer{}),
				testConfigReader: jiraCreateConfig(t, "PROJ", "PROJ", "OPS"),
			}
			if project == "ops" {
				// Jira keys are case-insensitive for the allowlist; the
				// fake stores the key as given.
				fake.Issues["ops-5"] = fake.Issues["OPS-5"]
				key = "ops-5"
			}
			for range 2 {
				require.NoError(t, runIssuesLabel(context.Background(), &cfg, labelAdd))
				assert.Equal(t, []string{"keep", "triaged"}, fake.Issues[key].Fields.Labels)
			}
			for range 2 {
				require.NoError(t, runIssuesLabel(context.Background(), &cfg, labelRemove))
				assert.Equal(t, []string{"keep"}, fake.Issues[key].Fields.Labels)
			}
			assert.Equal(t, 2, fake.LabelWrites, "repeats send no update")
		})
	}
}

func TestRunIssuesLabel_JiraDenied(t *testing.T) {
	for _, op := range []labelOp{labelAdd, labelRemove} {
		t.Run(op.verb, func(t *testing.T) {
			tc, fake := newLabelJiraFake(t, "keep")
			cfg := issuesLabelConfig{
				trackerName:      trackerJira,
				project:          "SEC",
				number:           5,
				label:            "keep",
				testClient:       tc,
				testPrinter:      ui.New(&bytes.Buffer{}),
				testConfigReader: jiraCreateConfig(t, "PROJ", "OPS"),
			}
			err := runIssuesLabel(context.Background(), &cfg, op)
			assertIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), `Jira project "SEC" is not allowed`)
			assert.Zero(t, fake.LabelWrites)
			assert.Equal(t, []string{"keep"}, fake.Issues["SEC-5"].Fields.Labels)
		})
	}
}

// In a shared Jira project, scripts never change a coordination label;
// outside one, such a label is an ordinary label, and fs:*:needs-human is
// never reserved.
func TestRunIssuesLabel_JiraSharedReservedLabels(t *testing.T) {
	oldShared := sharedJiraEnabled
	t.Cleanup(func() { sharedJiraEnabled = oldShared })
	for _, op := range []labelOp{labelAdd, labelRemove} {
		for _, label := range []string{"lead:github.com/acme/app", "Target:github.com/acme/app", "force-target:x", " lead:github.com/acme/app"} {
			t.Run(op.verb+" "+label, func(t *testing.T) {
				sharedJiraEnabled = func(jiraConn) bool { return true }
				// The issue carries the label only for a removal, so
				// either operation reaches Jira when it is allowed.
				var seed []string
				if op.verb == labelRemove.verb {
					seed = []string{label}
				}
				tc, fake := newLabelJiraFake(t, seed...)
				cfg := issuesLabelConfig{
					trackerName:      trackerJira,
					project:          "PROJ",
					number:           5,
					label:            label,
					testClient:       tc,
					testPrinter:      ui.New(&bytes.Buffer{}),
					testConfigReader: jiraCreateConfig(t, "PROJ"),
				}
				err := runIssuesLabel(context.Background(), &cfg, op)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "is a shared Jira coordination label; only fullsend writes those, so this command does not "+op.verb+" it")
				assert.Zero(t, fake.LabelWrites)

				if strings.TrimSpace(label) != label {
					return // a padded label is checked only for the refusal
				}
				sharedJiraEnabled = func(jiraConn) bool { return false }
				require.NoError(t, runIssuesLabel(context.Background(), &cfg, op), "outside a shared project it is an ordinary label")
				assert.Equal(t, 1, fake.LabelWrites, "the label reached Jira")
			})
		}
	}
	sharedJiraEnabled = func(jiraConn) bool { return true }
	tc, _ := newLabelJiraFake(t)
	cfg := issuesLabelConfig{
		trackerName: trackerJira, project: "PROJ", number: 5, label: "fs:repo-finder:needs-human",
		testClient: tc, testPrinter: ui.New(&bytes.Buffer{}), testConfigReader: jiraCreateConfig(t, "PROJ"),
	}
	require.NoError(t, runIssuesLabel(context.Background(), &cfg, labelAdd))
}

func TestRunIssuesLabel_JiraRefusal(t *testing.T) {
	tc, fake := newLabelJiraFake(t)
	fake.LabelError = fmt.Errorf("jira api: 403: %w", forge.ErrForbidden)
	cfg := issuesLabelConfig{
		trackerName:      trackerJira,
		project:          "PROJ",
		number:           5,
		label:            "triaged",
		testClient:       tc,
		testPrinter:      ui.New(&bytes.Buffer{}),
		testConfigReader: jiraCreateConfig(t, "PROJ"),
	}
	err := runIssuesLabel(context.Background(), &cfg, labelAdd)
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), "Jira refused to add label \"triaged\" on PROJ-5")

	fake.LabelError = errors.New("boom")
	err = runIssuesLabel(context.Background(), &cfg, labelAdd)
	assertNotIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), `add label "triaged" on PROJ-5`)
}

func TestRunIssuesLabel_JiraMissingCredentials(t *testing.T) {
	t.Setenv(jira.TokenEnvVar, "")
	t.Setenv(jira.ClientIDEnvVar, "")
	t.Setenv(jira.ClientSecretEnvVar, "")
	cfg := issuesLabelConfig{
		trackerName:      trackerJira,
		project:          "PROJ",
		number:           5,
		label:            "x",
		testPrinter:      ui.New(&bytes.Buffer{}),
		testConfigReader: jiraCreateConfig(t, "PROJ"),
	}
	err := runIssuesLabel(context.Background(), &cfg, labelAdd)
	assertNotIssueTargetDenied(t, err)
}

// nonLabelerClient is a tracker.Client without the Labeler capability.
type nonLabelerClient struct{ tracker.Client }

func TestRunIssuesLabel_ValidationErrors(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "src/group/repo")
	tests := []struct {
		name string
		cfg  issuesLabelConfig
		want string
	}{
		{"zero number", issuesLabelConfig{trackerName: trackerGitHub, project: "src/repo", label: "x"}, "--number must be a positive integer"},
		{"blank label", issuesLabelConfig{trackerName: trackerGitHub, project: "src/repo", number: 1, label: "  "}, "--label must not be empty"},
		{"unknown tracker", issuesLabelConfig{trackerName: "bitbucket", project: "src/repo", number: 1, label: "x"}, "unsupported --tracker"},
		{"gitlab comma", issuesLabelConfig{trackerName: trackerGitLab, project: "src/group/repo", number: 1, label: "a,b"}, "must not contain a comma"},
		{"missing project", issuesLabelConfig{trackerName: trackerGitHub, number: 1, label: "x"}, "--project must not be empty"},
		{"malformed project", issuesLabelConfig{trackerName: trackerGitHub, project: "a/b/c", number: 1, label: "x"}, "must be owner/repo"},
		{"unknown connection", issuesLabelConfig{trackerName: trackerGitHub, project: "src/repo", number: 1, label: "x", connection: "nope"}, "--connection \"nope\""},
		{"no labeler", issuesLabelConfig{trackerName: trackerGitHub, project: "src/repo", number: 1, label: "x", testClient: nonLabelerClient{}}, "does not support issue labels"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			cfg.testPrinter = ui.New(&bytes.Buffer{})
			if cfg.testClient == nil {
				cfg.testForgeClient = func(string, string, string) (tracker.Client, error) {
					t.Fatal("no client is built for invalid input")
					return nil, nil
				}
			}
			err := runIssuesLabel(context.Background(), &cfg, labelAdd)
			assertNotIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// TestRunIssuesLabel_GitLabCaseSensitiveOverHTTP drives the real GitLab
// client: GitLab labels that differ only by case are distinct, so adding
// "bug" to an issue carrying "Bug" must send an update, and removing an
// absent "bug" must send nothing.
func TestRunIssuesLabel_GitLabCaseSensitiveOverHTTP(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	for _, op := range []labelOp{labelAdd, labelRemove} {
		t.Run(op.verb, func(t *testing.T) {
			var puts []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v4/projects/grp%2Fproj/issues/5", r.URL.EscapedPath())
				switch r.Method {
				case http.MethodGet:
					_, _ = w.Write([]byte(`{"id":1,"iid":5,"state":"opened","web_url":"https://gitlab.com/grp/proj/-/issues/5","labels":["Bug"]}`))
				case http.MethodPut:
					body := new(bytes.Buffer)
					_, _ = body.ReadFrom(r.Body)
					puts = append(puts, body.String())
					_, _ = w.Write([]byte(`{}`))
				default:
					t.Errorf("unexpected method %s", r.Method)
				}
			}))
			defer srv.Close()

			cfg := issuesLabelConfig{
				trackerName:      trackerGitLab,
				project:          "grp/proj",
				number:           5,
				label:            "bug",
				token:            "test-token",
				testConfigReader: parseTestConfig(t, gitlabConnectionsConfig),
				testPrinter:      ui.New(&bytes.Buffer{}),
				testForgeClient: func(name, token, _ string) (tracker.Client, error) {
					return newForgeTrackerClient(name, token, srv.URL)
				},
			}
			require.NoError(t, runIssuesLabel(context.Background(), &cfg, op))
			if op.verb == labelAdd.verb {
				require.Len(t, puts, 1, "the case variant is a different label")
				assert.Contains(t, puts[0], `"add_labels":"bug"`)
			} else {
				assert.Empty(t, puts, "removing an absent case variant sends nothing")
			}
		})
	}
}

// TestRunIssuesLabel_JiraMovedIssueOverHTTP drives the real Jira client: an
// allowed historical key that now resolves to an issue in a denied project
// must be refused before any label update is sent.
func TestRunIssuesLabel_JiraMovedIssueOverHTTP(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int // GET response status; 0 means 200
		body    string
		wantErr string
	}{
		{"moved to denied project", 0, `{"key":"SEC-9","fields":{"labels":["keep"],"project":{"id":"2","key":"SEC"}}}`, `Jira project "SEC" is not allowed`},
		{"project not reported", 0, `{"key":"SEC-9","fields":{"labels":["keep"]}}`, "did not report its project"},
		{"read forbidden", http.StatusForbidden, `{"errorMessages":["no permission"]}`, "Jira refused to"},
	} {
		for _, op := range []labelOp{labelAdd, labelRemove} {
			t.Run(tt.name+"/"+op.verb, func(t *testing.T) {
				var methods []string
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/site/_edge/tenant_info" {
						_, _ = w.Write([]byte(`{"cloudId":"` + testCloudID + `"}`))
						return
					}
					methods = append(methods, r.Method)
					assert.Equal(t, "/gw/ex/jira/"+testCloudID+"/rest/api/3/issue/PROJ-5", r.URL.Path)
					if tt.status != 0 {
						w.WriteHeader(tt.status)
					}
					_, _ = w.Write([]byte(tt.body))
				}))
				defer srv.Close()
				old := jiraScopedTestOptions
				jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(srv.Client())}
				defer func() { jiraScopedTestOptions = old }()
				for _, key := range []string{jira.TokenEnvVar, jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar, "JIRA_TOKEN"} {
					t.Setenv(key, "")
				}
				t.Setenv(jira.TokenEnvVar, "test-token")

				conf := "tracker:\n  jira:\n    base_url: " + srv.URL + "/site\n    api_url: " + srv.URL + "/gw\n    project: PROJ\n    allowed_targets:\n      projects: [PROJ]\n"
				label := "triaged"
				if op.verb == labelRemove.verb {
					label = "keep"
				}
				cfg := issuesLabelConfig{
					trackerName:      trackerJira,
					project:          "PROJ",
					number:           5,
					label:            label,
					testConfigReader: parseTestConfig(t, conf),
					testPrinter:      ui.New(&bytes.Buffer{}),
				}
				err := runIssuesLabel(context.Background(), &cfg, op)
				assertIssueTargetDenied(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.NotContains(t, methods, http.MethodPut, "no update is sent")
			})
		}
	}
}

func TestIssueRef(t *testing.T) {
	assert.Equal(t, "PROJ-7", issueRef(trackerJira, "PROJ", 7))
	assert.Equal(t, "grp/sub/proj#7", issueRef(trackerGitLab, "grp/sub/proj", 7))
}

// TestRunIssuesLabel_GitHubTransferRenumbersOverHTTP covers a transferred
// issue: acme/widgets#5 redirects to acme/renamed#42, while an unrelated
// issue exists at acme/renamed#5. The label change must go to #42 only.
func TestRunIssuesLabel_GitHubTransferRenumbersOverHTTP(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	for _, op := range []labelOp{labelAdd, labelRemove} {
		t.Run(op.verb, func(t *testing.T) {
			var requests []string
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.Method+" "+r.URL.Path)
				switch {
				case r.URL.Path == "/repos/acme/widgets/issues/5":
					http.Redirect(w, r, srv.URL+"/repos/acme/renamed/issues/42", http.StatusMovedPermanently)
				case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/renamed/issues/42":
					_, _ = w.Write([]byte(`{"number":42,"html_url":"https://github.com/acme/renamed/issues/42","labels":[{"name":"keep"}]}`))
				case r.URL.Path == "/repos/acme/renamed/issues/42/labels" || r.URL.Path == "/repos/acme/renamed/issues/42/labels/keep":
					_, _ = w.Write([]byte(`[]`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()

			var out bytes.Buffer
			cfg := issuesLabelConfig{
				trackerName:      trackerGitHub,
				project:          "acme/widgets",
				number:           5,
				label:            "new",
				testConfigReader: parseTestConfig(t, githubConnectionsConfig),
				testPrinter:      ui.New(&out),
				testClient:       tracker.NewForgeClient(gh.New("test-token").WithBaseURL(srv.URL)),
			}
			if op.verb == labelRemove.verb {
				cfg.label = "keep"
			}
			require.NoError(t, runIssuesLabel(context.Background(), &cfg, op))
			assert.Greater(t, len(requests), 2, "the label change is sent")
			for _, r := range requests {
				assert.NotContains(t, r, "/issues/5/", "the mutation must not use the old number")
				assert.NotContains(t, r, "/acme/renamed/issues/5", "the unrelated issue at the old number is untouched")
			}
			assert.Contains(t, out.String(), "acme/renamed#42")
		})
	}
}

// TestForgeIssueURLProject_GitLabEnvRoot covers a GitLab instance served
// under a relative URL root that is configured only by environment, as the
// client resolves it: FULLSEND_GITLAB_URL, GITLAB_API_URL, CI_SERVER_URL.
func TestForgeIssueURLProject_GitLabEnvRoot(t *testing.T) {
	const issueURL = "https://example.com/gitlab/grp/proj/-/issues/5"
	for _, env := range []string{"FULLSEND_GITLAB_URL", "GITLAB_API_URL", "CI_SERVER_URL"} {
		t.Run(env, func(t *testing.T) {
			for _, e := range []string{"FULLSEND_GITLAB_URL", "GITLAB_API_URL", "CI_SERVER_URL"} {
				t.Setenv(e, "")
			}
			t.Setenv(env, "https://example.com/gitlab")
			got, ok := forgeIssueURLProject(trackerGitLab, "", issueURL)
			assert.True(t, ok)
			assert.Equal(t, "grp/proj", got)
		})
	}
	t.Run("connection base_url wins", func(t *testing.T) {
		t.Setenv("CI_SERVER_URL", "https://other.example.com/elsewhere")
		got, ok := forgeIssueURLProject(trackerGitLab, "https://example.com/gitlab", issueURL)
		assert.True(t, ok)
		assert.Equal(t, "grp/proj", got)
	})
}
