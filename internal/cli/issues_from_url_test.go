package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// clearForgeURLEnv unsets the variables that move the GitHub and GitLab
// clients off github.com and gitlab.com.
func clearForgeURLEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GITHUB_API_URL", "")
	t.Setenv("GITHUB_SERVER_URL", "")
	for _, env := range gl.URLEnvVars {
		t.Setenv(env, "")
	}
}

// assertIssueOperationUnsupported checks err is an
// *issueOperationUnsupportedError carrying exit status 14.
func assertIssueOperationUnsupported(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, tracker.ErrNotSupported)
	var ec interface{ ExitCode() int }
	require.ErrorAs(t, err, &ec)
	assert.Equal(t, IssueOperationUnsupportedExitCode, ec.ExitCode())
}

const jiraGatewayConfig = `connections:
  jira:
    kind: jira
    base_url: https://acme.atlassian.net
    api_url: https://api.atlassian.com
    allowed_targets:
      projects: [PROJ]
`

const jiraContextPathConfig = `connections:
  jira:
    kind: jira
    base_url: https://jira.example.com/jira
    allowed_targets:
      projects: [OPS]
`

func TestApplyIssueFromURL_Resolves(t *testing.T) {
	tests := []struct {
		name   string
		env    map[string]string
		config string
		opts   issueURLOptions
		url    string
		flags  issueTargetFlags
		want   issueTargetFlags
	}{
		{
			name:   "jira browse URL",
			config: jiraConnectionsConfig,
			url:    "https://acme.atlassian.net/browse/PROJ-5",
			want:   issueTargetFlags{tracker: trackerJira, project: "PROJ", number: 5},
		},
		{
			name:   "jira browse URL with query, fragment, host case and trailing slash",
			config: jiraConnectionsConfig,
			url:    "https://ACME.atlassian.net/browse/OPS-12/?focusedCommentId=3#comment-3",
			want:   issueTargetFlags{tracker: trackerJira, project: "OPS", number: 12},
		},
		{
			name:   "jira site validated while requests use the api_url gateway",
			config: jiraGatewayConfig,
			url:    "https://acme.atlassian.net/browse/PROJ-7",
			want:   issueTargetFlags{tracker: trackerJira, project: "PROJ", number: 7},
		},
		{
			name:   "jira site with a context path",
			config: jiraContextPathConfig,
			url:    "https://jira.example.com/jira/browse/OPS-2",
			want:   issueTargetFlags{tracker: trackerJira, project: "OPS", number: 2},
		},
		{
			name:   "jira legacy tracker block",
			config: testJiraConfig,
			url:    "https://example.atlassian.net/browse/PROJ-1",
			want:   issueTargetFlags{tracker: trackerJira, project: "PROJ", number: 1},
		},
		{
			name: "github.com issue",
			url:  "https://github.com/acme/widgets/issues/42",
			want: issueTargetFlags{tracker: trackerGitHub, project: "acme/widgets", number: 42},
		},
		{
			name: "github.com issue comment anchor",
			url:  "https://github.com/acme/widgets/issues/42#issuecomment-1",
			want: issueTargetFlags{tracker: trackerGitHub, project: "acme/widgets", number: 42},
		},
		{
			name: "github pull request where supported",
			opts: issueURLOptions{allowPullRequests: true},
			url:  "https://github.com/acme/widgets/pull/9",
			want: issueTargetFlags{tracker: trackerGitHub, project: "acme/widgets", number: 9},
		},
		{
			name: "github enterprise through GITHUB_API_URL",
			env:  map[string]string{"GITHUB_API_URL": "https://ghe.example.com/api/v3"},
			url:  "https://ghe.example.com/corp/app/issues/3",
			want: issueTargetFlags{tracker: trackerGitHub, project: "corp/app", number: 3},
		},
		{
			name:   "github enterprise through the connection base_url",
			config: namedConnectionsConfig,
			opts:   issueURLOptions{useConnection: true, connection: "upstream"},
			url:    "https://github.example.com/corp/app/issues/3",
			want:   issueTargetFlags{tracker: trackerGitHub, project: "corp/app", number: 3},
		},
		{
			name: "gitlab.com nested project",
			url:  "https://gitlab.com/grp/sub/team/proj/-/issues/4",
			want: issueTargetFlags{tracker: trackerGitLab, project: "grp/sub/team/proj", number: 4},
		},
		{
			name: "gitlab.com nested project work item",
			url:  "https://gitlab.com/grp/sub/team/proj/-/work_items/4",
			want: issueTargetFlags{tracker: trackerGitLab, project: "grp/sub/team/proj", number: 4},
		},
		{
			name: "self-hosted gitlab work item with a relative URL root",
			env:  map[string]string{"FULLSEND_GITLAB_URL": "https://git.example.com/gitlab"},
			url:  "https://git.example.com/gitlab/platform/team/svc/-/work_items/9?show=abc#note_1",
			want: issueTargetFlags{tracker: trackerGitLab, project: "platform/team/svc", number: 9},
		},
		{
			name: "self-hosted gitlab with a relative URL root",
			env:  map[string]string{"FULLSEND_GITLAB_URL": "https://git.example.com/gitlab"},
			url:  "https://git.example.com/gitlab/platform/team/svc/-/issues/9",
			want: issueTargetFlags{tracker: trackerGitLab, project: "platform/team/svc", number: 9},
		},
		{
			name:  "explicit flags that agree with the URL",
			url:   "https://github.com/acme/widgets/issues/42",
			flags: issueTargetFlags{tracker: "GitHub", project: "ACME/Widgets", number: 42},
			want:  issueTargetFlags{tracker: trackerGitHub, project: "acme/widgets", number: 42},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearForgeURLEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			opts := tt.opts
			if tt.config != "" {
				opts.reader = parseTestConfig(t, tt.config)
			}
			got, err := applyIssueFromURL(opts, tt.url, tt.flags)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestApplyIssueFromURL_EmptyKeepsFlags(t *testing.T) {
	flags := issueTargetFlags{tracker: "github", project: "acme/widgets", number: 3}
	got, err := applyIssueFromURL(issueURLOptions{}, "", flags)
	require.NoError(t, err)
	assert.Equal(t, flags, got)
}

func TestApplyIssueFromURL_InstanceMismatch(t *testing.T) {
	tests := []struct {
		name   string
		env    map[string]string
		config string
		opts   issueURLOptions
		url    string
	}{
		{
			name:   "same jira key on another site",
			config: jiraConnectionsConfig,
			url:    "https://evil.atlassian.net/browse/PROJ-5",
		},
		{
			name:   "jira URL on the api_url gateway",
			config: jiraGatewayConfig,
			url:    "https://api.atlassian.com/browse/PROJ-5",
		},
		{
			name:   "jira URL on another scheme",
			config: jiraConnectionsConfig,
			url:    "http://acme.atlassian.net/browse/PROJ-5",
		},
		{
			name:   "jira URL on another port",
			config: jiraConnectionsConfig,
			url:    "https://acme.atlassian.net:8443/browse/PROJ-5",
		},
		{
			name:   "jira URL outside the context path",
			config: jiraContextPathConfig,
			url:    "https://jira.example.com/browse/OPS-2",
		},
		{
			name:   "jira URL whose context path differs only in case",
			config: jiraContextPathConfig,
			url:    "https://jira.example.com/JIRA/browse/OPS-2",
		},
		{
			name: "gitlab URL whose relative URL root differs only in case",
			env:  map[string]string{"CI_SERVER_URL": "https://git.example.com/gitlab"},
			url:  "https://git.example.com/GitLab/grp/proj/-/issues/1",
		},
		{
			name: "github enterprise URL while the client uses github.com",
			url:  "https://ghe.example.com/corp/app/issues/3",
		},
		{
			name: "github.com URL while the client uses github enterprise",
			env:  map[string]string{"GITHUB_API_URL": "https://ghe.example.com/api/v3"},
			url:  "https://github.com/acme/widgets/issues/3",
		},
		{
			name:   "github.com URL while the connection names github enterprise",
			config: namedConnectionsConfig,
			opts:   issueURLOptions{useConnection: true, connection: "upstream"},
			url:    "https://github.com/corp/app/issues/3",
		},
		{
			name: "gitlab.com URL while the client uses a self-hosted gitlab",
			env:  map[string]string{"GITLAB_API_URL": "https://git.example.com"},
			url:  "https://gitlab.com/grp/proj/-/issues/1",
		},
		{
			name: "self-hosted gitlab URL while the client uses gitlab.com",
			url:  "https://git.example.com/grp/proj/-/issues/1",
		},
		{
			name: "gitlab URL outside the relative URL root",
			env:  map[string]string{"CI_SERVER_URL": "https://git.example.com/gitlab"},
			url:  "https://git.example.com/grp/proj/-/issues/1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearForgeURLEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			opts := tt.opts
			if tt.config != "" {
				opts.reader = parseTestConfig(t, tt.config)
			}
			_, err := applyIssueFromURL(opts, tt.url, issueTargetFlags{})
			assertIssueTargetDenied(t, err)
			assert.Contains(t, err.Error(), "is not on the configured")
		})
	}
}

func TestApplyIssueFromURL_Malformed(t *testing.T) {
	clearForgeURLEnv(t)
	reader := parseTestConfig(t, jiraConnectionsConfig)
	tests := []struct {
		name, url, tracker, want string
	}{
		{"not a URL", "://nope", "", "not a valid URL"},
		{"relative", "acme/widgets/issues/1", "", "absolute https URL"},
		{"other scheme", "ftp://github.com/acme/widgets/issues/1", "", "absolute https URL"},
		{"credentials", "https://user:secret@github.com/acme/widgets/issues/1", "", "must not contain credentials"},
		{"percent-encoded path", "https://github.com/acme/%77idgets/issues/1", "", "percent-encoded"},
		{"empty segment", "https://github.com/acme//widgets/issues/1", "", "malformed path"},
		{"dot segment", "https://github.com/acme/../issues/1", "", "malformed path"},
		{"no path", "https://github.com", "", "malformed path"},
		{"repository URL", "https://github.com/acme/widgets", "", "is not a GitHub issue"},
		{"extra segment", "https://github.com/acme/widgets/issues/1/files", "", "is not a GitHub issue"},
		{"zero number", "https://github.com/acme/widgets/issues/0", "", "positive issue number"},
		{"non-numeric number", "https://github.com/acme/widgets/issues/abc", "", "positive issue number"},
		{"signed number", "https://github.com/acme/widgets/issues/+1", "", "positive issue number"},
		{"gitlab tree URL with --tracker gitlab", "https://gitlab.com/acme/widgets/tree/main", trackerGitLab, "is not a GitLab issue or merge request URL"},
		{"github repository URL with --tracker github", "https://github.com/acme/widgets", trackerGitHub, "is not a GitHub issue or pull request URL"},
		{"gitlab epic", "https://gitlab.com/grp/proj/-/epics/3", "", "is not a GitLab issue or merge request URL"},
		{"gitlab without a project", "https://gitlab.com/grp/-/issues/3", "", "is not a GitLab issue or merge request URL"},
		{"gitlab work item without a project", "https://gitlab.com/grp/-/work_items/3", "", "is not a GitLab issue or merge request URL"},
		{"gitlab work item extra segment", "https://gitlab.com/grp/proj/-/work_items/3/designs", "", "is not a GitLab issue or merge request URL"},
		{"gitlab non-numeric", "https://gitlab.com/grp/proj/-/issues/x", "", "positive issue number"},
		{"gitlab work item non-numeric", "https://gitlab.com/grp/proj/-/work_items/abc", "", "positive issue number"},
		{"gitlab work item zero number", "https://gitlab.com/grp/proj/-/work_items/0", "", "positive issue number"},
		{"jira key without number", "https://acme.atlassian.net/browse/PROJ", "", "PROJECT-NUMBER"},
		{"jira non-browse path with --tracker jira", "https://acme.atlassian.net/projects/PROJ", trackerJira, "is not a Jira browse URL"},
		{"unknown --tracker", "https://github.com/acme/widgets/issues/1", "bitbucket", "unsupported --tracker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := applyIssueFromURL(issueURLOptions{reader: reader}, tt.url, issueTargetFlags{tracker: tt.tracker})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			assert.NotErrorIs(t, err, errIssueTargetDenied)
			assert.NotContains(t, err.Error(), "secret")
		})
	}
}

func TestApplyIssueFromURL_MessagesOmitQuery(t *testing.T) {
	clearForgeURLEnv(t)
	_, err := applyIssueFromURL(issueURLOptions{}, "https://ghe.example.com/acme/widgets/issues/1?sig=s3cr3t#frag", issueTargetFlags{})
	assertIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), "https://ghe.example.com/acme/widgets/issues/1")
	assert.NotContains(t, err.Error(), "s3cr3t")
	assert.NotContains(t, err.Error(), "frag")
}

func TestApplyIssueFromURL_JiraWithoutConnection(t *testing.T) {
	_, err := applyIssueFromURL(issueURLOptions{}, "https://acme.atlassian.net/browse/PROJ-5", issueTargetFlags{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--from-url names a Jira issue")
	assert.Contains(t, err.Error(), "--fullsend-dir")
}

func TestApplyIssueFromURL_Conflicts(t *testing.T) {
	clearForgeURLEnv(t)
	reader := parseTestConfig(t, jiraConnectionsConfig)
	tests := []struct {
		name  string
		url   string
		flags issueTargetFlags
		want  string
	}{
		{"tracker", "https://github.com/acme/widgets/issues/1", issueTargetFlags{tracker: trackerGitLab}, "--tracker gitlab contradicts --from-url, which is a GitHub URL"},
		{"jira tracker for a github URL", "https://github.com/acme/widgets/issues/1", issueTargetFlags{tracker: trackerJira}, "contradicts --from-url"},
		{"project", "https://github.com/acme/widgets/issues/1", issueTargetFlags{project: "acme/other"}, `--project "acme/other" contradicts --from-url, which names project "acme/widgets"`},
		{"jira project", "https://acme.atlassian.net/browse/PROJ-5", issueTargetFlags{project: "OPS"}, `which names project "PROJ"`},
		{"number", "https://github.com/acme/widgets/issues/1", issueTargetFlags{number: 2}, "--number 2 contradicts --from-url, which names number 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := applyIssueFromURL(issueURLOptions{reader: reader}, tt.url, tt.flags)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestApplyIssueFromURL_EntityKinds(t *testing.T) {
	clearForgeURLEnv(t)
	for _, tt := range []struct {
		name string
		opts issueURLOptions
		url  string
		want string
	}{
		{"github pull request on an issue-only command", issueURLOptions{command: "transition"}, "https://github.com/acme/widgets/pull/9", `GitHub pull request, which "fullsend issues transition" cannot act on`},
		{"gitlab merge request on an issue-only command", issueURLOptions{command: "add-label"}, "https://gitlab.com/grp/proj/-/merge_requests/9", "GitLab merge request"},
		{"gitlab merge request even where github pull requests work", issueURLOptions{command: "post-comment", allowPullRequests: true}, "https://gitlab.com/grp/proj/-/merge_requests/9", "GitLab merge request"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := applyIssueFromURL(tt.opts, tt.url, issueTargetFlags{})
			assertIssueOperationUnsupported(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestApplyIssueFromURL_MergeRequests(t *testing.T) {
	mrOpts := issueURLOptions{command: "post-comment", allowPullRequests: true, allowMergeRequests: true}
	tests := []struct {
		name  string
		env   map[string]string
		url   string
		flags issueTargetFlags
		want  issueTargetFlags
	}{
		{
			name: "gitlab.com merge request",
			url:  "https://gitlab.com/grp/proj/-/merge_requests/9",
			want: issueTargetFlags{tracker: trackerGitLab, project: "grp/proj", number: 9, mergeRequest: true},
		},
		{
			name: "self-managed gitlab with a port, relative URL root and nested groups",
			env:  map[string]string{"GITLAB_API_URL": "https://git.example.com:8443/gitlab"},
			url:  "https://git.example.com:8443/gitlab/platform/team/svc/-/merge_requests/12#note_1",
			want: issueTargetFlags{tracker: trackerGitLab, project: "platform/team/svc", number: 12, mergeRequest: true},
		},
		{
			name:  "explicit --merge-request agreeing with the URL",
			url:   "https://gitlab.com/grp/proj/-/merge_requests/9",
			flags: issueTargetFlags{tracker: trackerGitLab, project: "GRP/proj", number: 9, mergeRequest: true},
			want:  issueTargetFlags{tracker: trackerGitLab, project: "grp/proj", number: 9, mergeRequest: true},
		},
		{
			name: "gitlab issue stays an issue",
			url:  "https://gitlab.com/grp/proj/-/issues/9",
			want: issueTargetFlags{tracker: trackerGitLab, project: "grp/proj", number: 9},
		},
		{
			name: "github pull request is not a merge request",
			url:  "https://github.com/acme/widgets/pull/9",
			want: issueTargetFlags{tracker: trackerGitHub, project: "acme/widgets", number: 9},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearForgeURLEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			got, err := applyIssueFromURL(mrOpts, tt.url, tt.flags)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestApplyIssueFromURL_MergeRequestFlagConflicts(t *testing.T) {
	clearForgeURLEnv(t)
	mrOpts := issueURLOptions{command: "post-comment", allowPullRequests: true, allowMergeRequests: true}
	for url, want := range map[string]string{
		"https://gitlab.com/grp/proj/-/issues/9":    "--merge-request contradicts --from-url, which names a GitLab issue",
		"https://github.com/acme/widgets/pull/9":    "--merge-request contradicts --from-url, which names a GitHub pull request",
		"https://github.com/acme/widgets/issues/9":  "which names a GitHub issue",
		"https://gitlab.com/grp/proj/-/issues/9#n1": "which names a GitLab issue",
	} {
		_, err := applyIssueFromURL(mrOpts, url, issueTargetFlags{mergeRequest: true})
		require.Error(t, err, url)
		assert.Contains(t, err.Error(), want, url)
	}

	// The instance check still applies to merge request URLs, port included.
	t.Setenv("GITLAB_API_URL", "https://git.example.com:8443")
	_, err := applyIssueFromURL(mrOpts, "https://git.example.com/grp/proj/-/merge_requests/9", issueTargetFlags{})
	assertIssueTargetDenied(t, err)
}

func TestFromURLHelp(t *testing.T) {
	assert.Contains(t, fromURLHelp(true), "pull request URL (https://host/owner/repo/pull/N) is accepted")
	assert.Contains(t, fromURLHelp(false), "GitHub pull request or GitLab merge request URL sends no request")
	assert.Contains(t, fromURLHelpFor(true, true), "merge_requests/N) is\naccepted")
	assert.NotContains(t, fromURLHelpFor(true, true), "exits with status 14")
	for _, c := range []*cobra.Command{
		newIssuesGetCmd(), newIssuesPostCommentCmd(), newIssuesTransitionCmd(),
		newIssuesAddLabelCmd(), newIssuesRemoveLabelCmd(),
		newIssuesAddComponentCmd(), newIssuesRemoveComponentCmd(),
		newIssuesGetFieldsCmd(), newIssuesSetFieldsCmd(),
	} {
		assert.NotNil(t, c.Flags().Lookup("from-url"), c.Name())
		assert.Contains(t, c.Long, "--from-url addresses the issue", c.Name())
	}
	for _, c := range []*cobra.Command{newIssuesCreateCmd(), newIssuesFindDuplicatesCmd(), newIssuesListComponentsCmd(), newIssuesLinkCmd()} {
		assert.Nil(t, c.Flags().Lookup("from-url"), "%s addresses a project or two issues, not one issue", c.Name())
	}
}

func TestIssuesCmds_FromURLReplacesNumber(t *testing.T) {
	clearForgeURLEnv(t)
	for _, args := range [][]string{
		{"--from-url", "https://ghe.example.com/acme/widgets/issues/1"},
	} {
		c := newIssuesGetCmd()
		c.SetArgs(args)
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		err := c.Execute()
		// Flag validation passes without --number; the URL is then refused
		// as off-instance, before any client is built.
		assertIssueTargetDenied(t, err)
	}

	c := newIssuesGetCmd()
	c.SetArgs([]string{"--tracker", "github", "--project", "acme/widgets"})
	c.SetOut(&bytes.Buffer{})
	c.SetErr(&bytes.Buffer{})
	err := c.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `required flag(s) "number" not set`)
}

func TestIssuesCmds_FromURLRejectsExplicitNonPositiveNumber(t *testing.T) {
	clearForgeURLEnv(t)
	for _, number := range []string{"0", "-3"} {
		c := newIssuesGetCmd()
		c.SetArgs([]string{"--from-url", "https://github.com/acme/widgets/issues/42", "--number", number})
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		err := c.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--number must be a positive integer, got "+number)
	}
}

func TestRunIssuesGet_FromURL(t *testing.T) {
	clearForgeURLEnv(t)
	var buf bytes.Buffer
	cfg := &issuesGetConfig{
		fromURL:    "https://github.com/acme/widgets/issues/1",
		testClient: newFakeTrackerWithIssue(t, "acme/widgets", 1),
		testWriter: &buf,
	}
	require.NoError(t, runIssuesGet(context.Background(), cfg))
	var result issueGetResult
	require.NoError(t, json.Unmarshal(buf.Bytes(), &result))
	assert.Equal(t, 1, result.Number)
	assert.Equal(t, "acme/widgets", result.Project)
}

func TestRunIssuesGet_FromURLJira(t *testing.T) {
	var buf bytes.Buffer
	cfg := &issuesGetConfig{
		fromURL:          "https://acme.atlassian.net/browse/PROJ-5",
		testClient:       newJiraTrackerWithTypedIssue(t),
		testWriter:       &buf,
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	require.NoError(t, runIssuesGet(context.Background(), cfg))
	var result issueGetResult
	require.NoError(t, json.Unmarshal(buf.Bytes(), &result))
	assert.Equal(t, "Typed issue", result.Title)
}

func TestRunIssuesPostComment_FromURL(t *testing.T) {
	clearForgeURLEnv(t)
	setIssueSourceEnv(t, "", "")
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "bot"
	seedForgeIssue(fc, "acme/widgets", 42, "https://github.com/acme/widgets/pull/42")
	tc := tracker.NewForgeClient(fc)
	cfg := &issuesPostCommentConfig{
		fromURL:          "https://github.com/acme/widgets/pull/42",
		marker:           "<!-- fullsend-retro -->",
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
		testClient:       tc,
		testPrinter:      ui.New(io.Discard),
		testBody:         "summary",
	}
	require.NoError(t, runIssuesPostComment(context.Background(), cfg))
	comments, err := tc.ListComments(context.Background(), "acme/widgets", 42)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Contains(t, string(comments[0].Body), "summary")
}

func TestRunIssuesPostComment_FromURLOtherJiraSite(t *testing.T) {
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	cfg := &issuesPostCommentConfig{
		fromURL:          "https://other.atlassian.net/browse/PROJ-5",
		marker:           "fullsend-retro",
		testClient:       tc,
		testPrinter:      ui.New(io.Discard),
		testBody:         "summary",
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err = runIssuesPostComment(context.Background(), cfg)
	assertIssueTargetDenied(t, err)
	assert.Empty(t, fake.Comments, "nothing is sent for an off-instance URL")
}

func TestRunIssuesLabel_FromURL(t *testing.T) {
	clearForgeURLEnv(t)
	setIssueSourceEnv(t, "", "")
	fc := newLabelFake("acme/widgets", "bug")
	cfg := issuesLabelConfig{
		fromURL:          "https://github.com/acme/widgets/issues/5",
		label:            "triaged",
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	require.NoError(t, runForgeLabel(t, cfg, labelAdd, fc))
	assert.Equal(t, []string{"bug", "triaged"}, fakeIssueLabels(t, fc, "acme/widgets"))
}

func TestRunIssuesLabel_FromURLDenied(t *testing.T) {
	clearForgeURLEnv(t)
	setIssueSourceEnv(t, "", "")
	for name, cfg := range map[string]issuesLabelConfig{
		"off-instance URL": {
			fromURL:          "https://ghe.example.com/acme/widgets/issues/5",
			label:            "triaged",
			testConfigReader: parseTestConfig(t, githubConnectionsConfig),
		},
		"URL outside allowed_targets": {
			fromURL:          "https://github.com/stranger/widgets/issues/5",
			label:            "triaged",
			testConfigReader: parseTestConfig(t, githubConnectionsConfig),
		},
	} {
		t.Run(name, func(t *testing.T) {
			fc := newLabelFake("acme/widgets", "bug")
			assertIssueTargetDenied(t, runForgeLabel(t, cfg, labelAdd, fc))
			assert.Equal(t, []string{"bug"}, fakeIssueLabels(t, fc, "acme/widgets"))
		})
	}
}

func TestRunIssuesTransition_FromURLPullRequest(t *testing.T) {
	clearForgeURLEnv(t)
	fc := forge.NewFakeClient()
	// Any request reaching the fake would surface this error instead.
	fc.Errors = map[string]error{"GetIssue": assert.AnError, "CloseIssue": assert.AnError}
	cfg := &issuesTransitionConfig{
		fromURL:    "https://github.com/acme/widgets/pull/3",
		opts:       tracker.TransitionOptions{State: "closed"},
		testClient: tracker.NewForgeClient(fc),
		testWriter: &bytes.Buffer{},
	}
	err := runIssuesTransition(context.Background(), cfg)
	assertIssueOperationUnsupported(t, err)
	assert.NotErrorIs(t, err, assert.AnError)
}

func TestRunIssuesComponent_FromURLConflict(t *testing.T) {
	tc, _ := newComponentJiraFake(t)
	cfg := &issuesComponentConfig{
		fromURL:          "https://acme.atlassian.net/browse/PROJ-5",
		number:           6,
		component:        "Backend",
		testClient:       tc,
		testPrinter:      ui.New(io.Discard),
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesComponent(context.Background(), cfg, componentAdd)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--number 6 contradicts --from-url")
}

func TestRunIssuesSetFields_FromURLOtherSite(t *testing.T) {
	cfg := &issuesFieldConfig{
		fromURL:          "https://other.atlassian.net/browse/PROJ-5",
		fields:           []string{"Reach:number=1"},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
		testWriter:       &bytes.Buffer{},
	}
	assertIssueTargetDenied(t, runIssuesSetFields(context.Background(), cfg))

	cfg.fromURL = "https://github.com/acme/widgets/pull/1"
	clearForgeURLEnv(t)
	assertIssueOperationUnsupported(t, runIssuesGetFields(context.Background(), cfg))
}

func TestWebServerURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://GitHub.com/a":          "https://github.com",
		"https://ghe.example.com:443/a": "https://ghe.example.com",
		"https://ghe.example.com:8443":  "https://ghe.example.com:8443",
		"http://ghe.example.com:80/a":   "http://ghe.example.com",
	} {
		u, err := url.Parse(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, webServerURL(u), raw)
	}
}
