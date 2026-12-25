package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// seedForgeIssue adds issue number to project on fc, reporting issueURL as
// its web URL (the location issues post-comment authorizes).
func seedForgeIssue(fc *forge.FakeClient, project string, number int, issueURL string) {
	if fc.OpenIssues == nil {
		fc.OpenIssues = map[string][]forge.Issue{}
	}
	fc.OpenIssues[project] = append(fc.OpenIssues[project], forge.Issue{Number: number, URL: issueURL})
}

// allowGitHubPostTarget makes project the runner's source repository,
// which issues post-comment always allows, and seeds fc with issue number
// at project's GitHub web URL, so the current-location read finds it there.
func allowGitHubPostTarget(t *testing.T, fc *forge.FakeClient, project string, number int) {
	t.Helper()
	setIssueSourceEnv(t, project, "")
	seedForgeIssue(fc, project, number, fmt.Sprintf("https://github.com/%s/issues/%d", project, number))
}

// seedJiraIssue adds issue key (PROJECT-N) to fake, reporting project as
// the project it lives in.
func seedJiraIssue(fake *tracker.FakeJiraClient, key, project string) {
	if fake.Issues == nil {
		fake.Issues = map[string]*jira.Issue{}
	}
	fake.Issues[key] = &jira.Issue{Key: key, Fields: jira.IssueFields{Project: &jira.ProjectRef{Key: project}}}
}

// allowJiraPostTarget seeds fake with issue PROJ-number and returns the
// testJiraConfig reader, whose legacy tracker.jira.project PROJ is in the
// Jira connection's allowed_targets.projects.
func allowJiraPostTarget(t *testing.T, fake *tracker.FakeJiraClient, number int) config.PerRepoConfigReader {
	t.Helper()
	seedJiraIssue(fake, fmt.Sprintf("PROJ-%d", number), "PROJ")
	return parseTestConfig(t, testJiraConfig)
}

// postCommentTargetsJiraConfig allows only Jira project PROJ.
const postCommentTargetsJiraConfig = `connections:
  jira:
    kind: jira
    base_url: https://acme.atlassian.net
    allowed_targets:
      projects: [PROJ]
`

func TestNewIssuesPostCommentCmd_ConnectionFlag(t *testing.T) {
	cmd := newIssuesPostCommentCmd()
	assert.NotNil(t, cmd.Flags().Lookup("connection"))
	assert.Contains(t, cmd.Long, "allowed_targets")
	assert.Contains(t, cmd.Long, "status 12")
}

// TestRunIssuesPostComment_ForgeTargetDenied pins the check before any
// request: a GitHub or GitLab project outside allowed_targets exits 12 and
// the tracker client is never used.
func TestRunIssuesPostComment_ForgeTargetDenied(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "src/proj")
	for _, tt := range []struct {
		name, tracker, project, config string
		mergeRequest                   bool
	}{
		{"github", trackerGitHub, "evil/repo", githubConnectionsConfig, false},
		{"github legacy", trackerGitHub, "evil/repo", githubLegacyConfig, false},
		{"github no config", trackerGitHub, "acme/widgets", "", false},
		{"gitlab", trackerGitLab, "other/proj", gitlabConnectionsConfig, false},
		{"gitlab merge request", trackerGitLab, "other/proj", gitlabConnectionsConfig, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			fc.AuthenticatedUser = "bot"
			cfg := &issuesPostCommentConfig{
				trackerName:  tt.tracker,
				project:      tt.project,
				number:       5,
				mergeRequest: tt.mergeRequest,
				marker:       "<!-- fullsend:review-agent -->",
				testClient:   tracker.NewForgeClient(fc),
				testPrinter:  ui.New(io.Discard),
				testBody:     "body",
			}
			if tt.config != "" {
				cfg.testConfigReader = parseTestConfig(t, tt.config)
			}
			err := runIssuesPostComment(context.Background(), cfg)
			assertIssueTargetDenied(t, err)
			assert.Empty(t, fc.IssueComments, "a denied target is never commented on")
			assert.Empty(t, fc.MinimizedComments, "a denied target is never minimized")
		})
	}
}

// TestRunIssuesPostComment_ForgeTargetAllowed covers a project listed in
// allowed_targets (by repo, org or group) and the runner's source
// repository, which is allowed without being listed.
func TestRunIssuesPostComment_ForgeTargetAllowed(t *testing.T) {
	for _, tt := range []struct {
		name, tracker, project, config, source, url string
	}{
		{"github org", trackerGitHub, "acme/widgets", githubConnectionsConfig, "", "https://github.com/acme/widgets/issues/5"},
		{"github repo", trackerGitHub, "other/tools", githubConnectionsConfig, "", "https://github.com/other/tools/issues/5"},
		{"github pull request", trackerGitHub, "acme/widgets", githubConnectionsConfig, "", "https://github.com/acme/widgets/pull/5"},
		{"github source repository", trackerGitHub, "src/repo", "", "src/repo", "https://github.com/src/repo/issues/5"},
		{"gitlab subgroup", trackerGitLab, "grp/sub/proj", gitlabConnectionsConfig, "", "https://gitlab.example.com/grp/sub/proj/-/issues/5"},
		{"gitlab source project", trackerGitLab, "src/proj", "", "src/proj", "https://gitlab.example.com/src/proj/-/issues/5"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.tracker == trackerGitHub {
				setIssueSourceEnv(t, tt.source, "")
			} else {
				setIssueSourceEnv(t, "", tt.source)
				t.Setenv("FULLSEND_GITLAB_URL", "https://gitlab.example.com")
			}
			fc := forge.NewFakeClient()
			fc.AuthenticatedUser = "bot"
			seedForgeIssue(fc, tt.project, 5, tt.url)
			cfg := &issuesPostCommentConfig{
				trackerName: tt.tracker,
				project:     tt.project,
				number:      5,
				marker:      "<!-- test:agent -->",
				testClient:  tracker.NewForgeClient(fc),
				testPrinter: ui.New(io.Discard),
				testBody:    "body",
			}
			if tt.config != "" {
				cfg.testConfigReader = parseTestConfig(t, tt.config)
			}
			require.NoError(t, runIssuesPostComment(context.Background(), cfg))
			assert.Len(t, fc.IssueComments[tt.project+"/5"], 1)
		})
	}
}

// TestRunIssuesPostComment_Connection covers --connection: it selects a
// named connection of the tracker's kind, and a kind mismatch or unknown
// name is an ordinary error, not a denial.
func TestRunIssuesPostComment_Connection(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	const cfgYAML = `connections:
  github:
    kind: github
    allowed_targets:
      repos: [acme/widgets]
  partner:
    kind: github
    allowed_targets:
      repos: [partner/repo]
  lab:
    kind: gitlab
    allowed_targets:
      groups: [grp]
`
	run := func(t *testing.T, connection, project string) (*forge.FakeClient, error) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "bot"
		seedForgeIssue(fc, project, 5, "https://github.com/"+project+"/issues/5")
		return fc, runIssuesPostComment(context.Background(), &issuesPostCommentConfig{
			trackerName:      trackerGitHub,
			project:          project,
			number:           5,
			connection:       connection,
			marker:           "<!-- test:agent -->",
			testClient:       tracker.NewForgeClient(fc),
			testPrinter:      ui.New(io.Discard),
			testBody:         "body",
			testConfigReader: parseTestConfig(t, cfgYAML),
		})
	}

	t.Run("named connection allows its targets", func(t *testing.T) {
		fc, err := run(t, "partner", "partner/repo")
		require.NoError(t, err)
		assert.Len(t, fc.IssueComments["partner/repo/5"], 1)
	})
	t.Run("named connection denies the default connection's targets", func(t *testing.T) {
		fc, err := run(t, "partner", "acme/widgets")
		assertIssueTargetDenied(t, err)
		assert.Empty(t, fc.IssueComments)
	})
	t.Run("kind mismatch", func(t *testing.T) {
		fc, err := run(t, "lab", "partner/repo")
		assertNotIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "does not match --tracker github")
		assert.Empty(t, fc.IssueComments)
	})
	t.Run("unknown connection", func(t *testing.T) {
		_, err := run(t, "missing", "partner/repo")
		assertNotIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "no connection with that name")
	})
}

// TestRunIssuesPostComment_ForgeCurrentLocation covers a renamed or
// transferred repository: the location the tracker reports is authorized
// before anything is posted or minimized, and an allowed new location is
// posted to under its new name and number.
func TestRunIssuesPostComment_ForgeCurrentLocation(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	const marker = "<!-- fullsend:review-agent -->"

	t.Run("moved outside allowed_targets", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "bot"
		seedForgeIssue(fc, "acme/widgets", 5, "https://github.com/evil/widgets/issues/9")
		err := runIssuesPostComment(context.Background(), &issuesPostCommentConfig{
			trackerName:      trackerGitHub,
			project:          "acme/widgets",
			number:           5,
			marker:           marker,
			testClient:       tracker.NewForgeClient(fc),
			testPrinter:      ui.New(io.Discard),
			testBody:         "body",
			testConfigReader: parseTestConfig(t, githubConnectionsConfig),
		})
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "evil/widgets")
		assert.Empty(t, fc.IssueComments)
		assert.Empty(t, fc.MinimizedComments)
	})

	t.Run("moved within allowed_targets", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "bot"
		// A renamed repository: the read through the old name lands on
		// the new one.
		seedForgeIssue(fc, "acme/widgets", 5, "https://github.com/other/tools/issues/5")
		require.NoError(t, runIssuesPostComment(context.Background(), &issuesPostCommentConfig{
			trackerName:      trackerGitHub,
			project:          "acme/widgets",
			number:           5,
			marker:           marker,
			testClient:       tracker.NewForgeClient(fc),
			testPrinter:      ui.New(io.Discard),
			testBody:         "body",
			testConfigReader: parseTestConfig(t, githubConnectionsConfig),
		}))
		assert.Len(t, fc.IssueComments["other/tools/5"], 1, "a moved issue is posted to under its new name")
		assert.Empty(t, fc.IssueComments["acme/widgets/5"])
	})

	t.Run("gitlab merge request moved outside allowed_targets", func(t *testing.T) {
		t.Setenv("FULLSEND_GITLAB_URL", "https://gitlab.example.com")
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "bot"
		seedForgeIssue(fc, "grp/proj", 5, "https://gitlab.example.com/stranger/proj/-/merge_requests/5")
		err := runIssuesPostComment(context.Background(), &issuesPostCommentConfig{
			trackerName:      trackerGitLab,
			project:          "grp/proj",
			number:           5,
			mergeRequest:     true,
			marker:           marker,
			testClient:       tracker.NewForgeClient(fc),
			testPrinter:      ui.New(io.Discard),
			testBody:         "body",
			testConfigReader: parseTestConfig(t, gitlabConnectionsConfig),
		})
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "stranger/proj")
		assert.Empty(t, fc.IssueComments)
	})

	t.Run("gitlab merge request URL read as an issue is refused", func(t *testing.T) {
		// Without --merge-request the target is an issue; a reported
		// merge request URL names no issue location.
		t.Setenv("FULLSEND_GITLAB_URL", "https://gitlab.example.com")
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "bot"
		seedForgeIssue(fc, "grp/proj", 5, "https://gitlab.example.com/grp/proj/-/merge_requests/5")
		err := runIssuesPostComment(context.Background(), &issuesPostCommentConfig{
			trackerName:      trackerGitLab,
			project:          "grp/proj",
			number:           5,
			marker:           marker,
			testClient:       tracker.NewForgeClient(fc),
			testPrinter:      ui.New(io.Discard),
			testBody:         "body",
			testConfigReader: parseTestConfig(t, gitlabConnectionsConfig),
		})
		assertIssueTargetDenied(t, err)
		assert.Empty(t, fc.IssueComments)
	})

	t.Run("no reported location", func(t *testing.T) {
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "bot"
		seedForgeIssue(fc, "acme/widgets", 5, "")
		err := runIssuesPostComment(context.Background(), &issuesPostCommentConfig{
			trackerName:      trackerGitHub,
			project:          "acme/widgets",
			number:           5,
			marker:           marker,
			testClient:       tracker.NewForgeClient(fc),
			testPrinter:      ui.New(io.Discard),
			testBody:         "body",
			testConfigReader: parseTestConfig(t, githubConnectionsConfig),
		})
		assertIssueTargetDenied(t, err)
		assert.Empty(t, fc.IssueComments)
	})
}

// TestRunIssuesPostComment_ForgeForbidden maps a tracker HTTP 403 on the
// location read or on the post to exit status 12; other failures stay
// ordinary errors.
func TestRunIssuesPostComment_ForgeForbidden(t *testing.T) {
	for _, tt := range []struct {
		name, method string
		err          error
		denied       bool
	}{
		{"read forbidden", "GetIssue", forge.ErrForbidden, true},
		{"post forbidden", "CreateIssueComment", forge.ErrForbidden, true},
		{"read not found", "GetIssue", forge.ErrNotFound, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fc := forge.NewFakeClient()
			fc.AuthenticatedUser = "bot"
			allowGitHubPostTarget(t, fc, "acme/widgets", 5)
			fc.Errors = map[string]error{tt.method: tt.err}
			err := runIssuesPostComment(context.Background(), &issuesPostCommentConfig{
				trackerName: trackerGitHub,
				project:     "acme/widgets",
				number:      5,
				marker:      "<!-- test:agent -->",
				testClient:  tracker.NewForgeClient(fc),
				testPrinter: ui.New(io.Discard),
				testBody:    "body",
			})
			if tt.denied {
				assertIssueTargetDenied(t, err)
				assert.ErrorIs(t, err, forge.ErrForbidden)
			} else {
				assertNotIssueTargetDenied(t, err)
			}
			assert.Empty(t, fc.IssueComments)
		})
	}
}

// TestRunIssuesPostComment_JiraTargets covers Jira: a project outside
// allowed_targets exits 12 before any request, an issue whose key now
// resolves to a project outside allowed_targets (a moved issue) exits 12
// before posting, and Jira's HTTP 403 exits 12.
func TestRunIssuesPostComment_JiraTargets(t *testing.T) {
	run := func(t *testing.T, project string, setup func(*tracker.FakeJiraClient)) (*tracker.FakeJiraClient, error) {
		tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
		require.NoError(t, err)
		setup(fake)
		return fake, runIssuesPostComment(context.Background(), &issuesPostCommentConfig{
			trackerName:      trackerJira,
			project:          project,
			number:           1,
			marker:           "<!-- fullsend:test -->",
			testClient:       tc,
			testPrinter:      ui.New(io.Discard),
			testBody:         "test",
			testConfigReader: parseTestConfig(t, postCommentTargetsJiraConfig),
		})
	}

	t.Run("project not allowed", func(t *testing.T) {
		fake, err := run(t, "OTHER", func(f *tracker.FakeJiraClient) { seedJiraIssue(f, "OTHER-1", "OTHER") })
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), `"OTHER"`)
		assert.Empty(t, fake.Comments)
	})
	t.Run("allowed", func(t *testing.T) {
		fake, err := run(t, "PROJ", func(f *tracker.FakeJiraClient) { seedJiraIssue(f, "PROJ-1", "PROJ") })
		require.NoError(t, err)
		assert.Len(t, fake.Comments["PROJ-1"], 1)
	})
	t.Run("key redirects to a project not allowed", func(t *testing.T) {
		fake, err := run(t, "PROJ", func(f *tracker.FakeJiraClient) { seedJiraIssue(f, "PROJ-1", "SEC") })
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), `"SEC"`)
		assert.Empty(t, fake.Comments)
	})
	t.Run("no reported project", func(t *testing.T) {
		fake, err := run(t, "PROJ", func(f *tracker.FakeJiraClient) { seedJiraIssue(f, "PROJ-1", "") })
		assertIssueTargetDenied(t, err)
		assert.Empty(t, fake.Comments)
	})
}

// TestRunIssuesPostComment_JiraForbidden drives the real Jira client
// against a server that refuses the issue read with HTTP 403.
func TestRunIssuesPostComment_JiraForbidden(t *testing.T) {
	var posted bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posted = true
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errorMessages":["forbidden"]}`))
	}))
	defer srv.Close()
	jc, err := jira.New("jira-token", jira.WithBaseURL(srv.URL), jira.WithHTTPClient(srv.Client()))
	require.NoError(t, err)
	tc, err := tracker.NewJiraClient(jc, srv.URL)
	require.NoError(t, err)

	err = runIssuesPostComment(context.Background(), &issuesPostCommentConfig{
		trackerName:      trackerJira,
		project:          "PROJ",
		number:           1,
		marker:           "<!-- fullsend:test -->",
		testClient:       tc,
		testPrinter:      ui.New(io.Discard),
		testBody:         "test",
		testConfigReader: parseTestConfig(t, postCommentTargetsJiraConfig),
	})
	assertIssueTargetDenied(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "Jira refused to comment on PROJ-1"), err.Error())
	assert.False(t, posted)
}

// TestRunIssuesPostComment_CommandDenied runs the cobra command end to
// end, as in the issue's reproduction: a Jira project outside
// allowed_targets is refused before any client is built (no Jira
// credentials are set here).
func TestRunIssuesPostComment_CommandDenied(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(postCommentTargetsJiraConfig), 0o644))
	t.Setenv(jira.TokenEnvVar, "")
	cmd := newIssuesPostCommentCmd()
	cmd.SetArgs([]string{"--tracker", "jira", "--project", "OTHER", "--number", "1",
		"--marker", "<!-- fullsend:test -->", "--result", "-", "--fullsend-dir", dir})
	cmd.SetIn(strings.NewReader("test"))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	assertIssueTargetDenied(t, err)
}
