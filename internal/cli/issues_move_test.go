package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

func TestNewIssuesMoveCmd_Flags(t *testing.T) {
	cmd := newIssuesMoveCmd()

	for _, name := range []string{"tracker", "source", "target", "method", "token", "fullsend-dir", "connection", "dry-run"} {
		require.NotNil(t, cmd.Flags().Lookup(name), "flag %q should exist", name)
	}
	for _, name := range []string{"source", "target"} {
		f := cmd.Flags().Lookup(name)
		assert.Equal(t, []string{"true"}, f.Annotations[cobra.BashCompOneRequiredFlag], "flag %q should be required", name)
	}
}

func TestIssuesMoveCmd_RequiredFlags(t *testing.T) {
	cmd := newIssuesMoveCmd()
	cmd.SetArgs([]string{"--tracker", "github"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "source")
	assert.Contains(t, err.Error(), "target")
}

func moveFixture(t *testing.T) (*forge.FakeClient, tracker.Client) {
	t.Helper()
	fc := forge.NewFakeClient()
	fc.AuthenticatedUser = "fullsend[bot]"
	fc.Repos = []forge.Repository{
		{FullName: "acme/widgets", Private: true},
		{FullName: "acme/gadgets", Private: true},
		{FullName: "grp/sub/project", Private: true},
		{FullName: "solo/src", Private: true},
	}
	fc.OpenIssues = map[string][]forge.Issue{
		"acme/widgets": {{
			Number: 42,
			Title:  "Widget is broken",
			Body:   "details",
			URL:    "https://github.com/acme/widgets/issues/42",
		}},
		"solo/src": {{
			Number: 3,
			Title:  "From gitlab",
			Body:   "nested",
			URL:    "https://gitlab.example.com/solo/src/-/issues/3",
		}},
	}
	return fc, tracker.NewForgeClient(fc)
}

func decodeMoveResult(t *testing.T, buf *bytes.Buffer) issueMoveResult {
	t.Helper()
	var result issueMoveResult
	require.NoError(t, json.Unmarshal(buf.Bytes(), &result))
	return result
}

func TestRunIssuesMove_GitHub(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)
	var buf bytes.Buffer

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		testClient:       tc,
		testWriter:       &buf,
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))

	require.Len(t, fc.CreatedIssues, 1)
	assert.Equal(t, "acme", fc.CreatedIssues[0].Owner)
	assert.Equal(t, "gadgets", fc.CreatedIssues[0].Repo)
	assert.Empty(t, fc.CreatedIssues[0].Labels)
	require.Len(t, fc.ClosedIssues, 1)
	assert.Equal(t, forge.ClosedIssueRecord{Owner: "acme", Repo: "widgets", Number: 42}, fc.ClosedIssues[0])

	result := decodeMoveResult(t, &buf)
	assert.Equal(t, "acme/widgets", result.SourceProject)
	assert.Equal(t, 42, result.SourceNumber)
	assert.Equal(t, "acme/gadgets", result.DestProject)
	assert.Equal(t, 1, result.DestNumber)
	assert.Equal(t, "https://github.com/acme/gadgets/issues/1", result.DestURL)
	assert.Equal(t, string(tracker.MoveMethodCloseAndRecreate), result.Method)
	assert.False(t, result.DryRun)
}

func TestRunIssuesMove_GitLabNestedAllowedByGroup(t *testing.T) {
	setIssueSourceEnv(t, "", "solo/src")
	fc, tc := moveFixture(t)
	var buf bytes.Buffer

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitLab,
		source:           "solo/src#3",
		target:           "grp/sub/project",
		testClient:       tc,
		testWriter:       &buf,
		testConfigReader: parseTestConfig(t, gitlabConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))

	require.Len(t, fc.CreatedIssues, 1)
	assert.Equal(t, "grp/sub", fc.CreatedIssues[0].Owner)
	assert.Equal(t, "project", fc.CreatedIssues[0].Repo)
	result := decodeMoveResult(t, &buf)
	assert.Equal(t, "grp/sub/project", result.DestProject)
}

// GitLab can return a work item URL on both the authorization read and
// the move's final source read, even when the resource is an ordinary issue.
func TestRunIssuesMove_GitLabWorkItem(t *testing.T) {
	setIssueSourceEnv(t, "", "solo/src")
	fc, tc := moveFixture(t)
	fc.OpenIssues["solo/src"][0].URL = "https://gitlab.example.com/solo/src/-/work_items/3"
	cfg := &issuesMoveConfig{
		trackerName:      trackerGitLab,
		source:           "solo/src#3",
		target:           "grp/sub/project",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, gitlabConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))
	require.Len(t, fc.CreatedIssues, 1)
	assert.Equal(t, []forge.ClosedIssueRecord{{Owner: "solo", Repo: "src", Number: 3}}, fc.ClosedIssues)
}

func TestRunIssuesMove_DryRun(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)
	var buf bytes.Buffer

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		dryRun:           true,
		testClient:       tc,
		testWriter:       &buf,
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))

	assert.Empty(t, fc.CreatedIssues)
	assert.Empty(t, fc.ClosedIssues)
	assert.Empty(t, fc.IssueComments)
	// Assert on the raw output so a renamed tag or a dropped omitempty
	// fails; decoding into issueMoveResult would round-trip either.
	var raw map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &raw))
	assert.Equal(t, true, raw["dry_run"])
	assert.Equal(t, "acme/widgets", raw["source_project"])
	assert.EqualValues(t, 42, raw["source_number"])
	assert.Equal(t, "acme/gadgets", raw["dest_project"])
	assert.Equal(t, string(tracker.MoveMethodCloseAndRecreate), raw["method"])
	assert.NotContains(t, raw, "dest_number")
	assert.NotContains(t, raw, "dest_url")
	assert.NotContains(t, buf.String(), `"dest_number"`)
	assert.NotContains(t, buf.String(), `"dest_url"`)
}

func TestRunIssuesMove_DeniedDestination(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "other/tools-extra",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertIssueTargetDenied(t, err)
	assert.Empty(t, fc.CreatedIssues)
	assert.Empty(t, fc.ClosedIssues)
}

func TestRunIssuesMove_RepoAllowList(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)
	fc.Repos = append(fc.Repos, forge.Repository{FullName: "other/tools", Private: true})

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "other/tools",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))
	require.Len(t, fc.CreatedIssues, 1)
	assert.Equal(t, "other", fc.CreatedIssues[0].Owner)
	assert.Equal(t, "tools", fc.CreatedIssues[0].Repo)
}

func TestRunIssuesMove_SameProject(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "Acme/Widgets",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "same project")
	assert.Empty(t, fc.CreatedIssues)
}

func TestRunIssuesMove_NativeNotImplemented(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		method:           string(tracker.MoveMethodNative),
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assert.ErrorIs(t, err, tracker.ErrNotSupported)
	assert.Contains(t, err.Error(), "native")
	assert.Empty(t, fc.CreatedIssues)
}

func TestRunIssuesMove_ValidationErrors(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	tests := []struct {
		name    string
		cfg     issuesMoveConfig
		wantErr string
	}{
		{
			name:    "empty source",
			cfg:     issuesMoveConfig{trackerName: trackerGitHub, source: " ", target: "acme/gadgets"},
			wantErr: "invalid --source",
		},
		{
			name:    "empty target",
			cfg:     issuesMoveConfig{trackerName: trackerGitHub, source: "acme/widgets#42", target: " "},
			wantErr: "--target must not be empty",
		},
		{
			name:    "bad source form",
			cfg:     issuesMoveConfig{trackerName: trackerGitHub, source: "acme/widgets", target: "acme/gadgets"},
			wantErr: "owner/repo#number",
		},
		{
			name:    "zero number",
			cfg:     issuesMoveConfig{trackerName: trackerGitHub, source: "acme/widgets#0", target: "acme/gadgets"},
			wantErr: "positive issue number",
		},
		{
			name:    "github dest nested",
			cfg:     issuesMoveConfig{trackerName: trackerGitHub, source: "acme/widgets#42", target: "acme/team/gadgets"},
			wantErr: "owner/repo",
		},
		{
			name:    "unknown method",
			cfg:     issuesMoveConfig{trackerName: trackerGitHub, source: "acme/widgets#42", target: "acme/gadgets", method: "teleport"},
			wantErr: "--method",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc, tc := moveFixture(t)
			cfg := tt.cfg
			cfg.testClient = tc
			cfg.testWriter = &bytes.Buffer{}
			cfg.testConfigReader = parseTestConfig(t, githubConnectionsConfig)
			err := runIssuesMove(context.Background(), &cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Empty(t, fc.CreatedIssues)
		})
	}
}

func TestRunIssuesMove_ForbiddenIsDenied(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)
	fc.Errors = map[string]error{"CreateIssue": forge.ErrForbidden}

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertIssueTargetDenied(t, err)
	assert.ErrorIs(t, err, forge.ErrForbidden)
	assert.Empty(t, fc.ClosedIssues)
}

func TestRunIssuesMove_ForbiddenCloseIsNotDenied(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)
	fc.Errors = map[string]error{"CloseIssue": forge.ErrForbidden}

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertNotIssueTargetDenied(t, err)
	assert.ErrorIs(t, err, forge.ErrForbidden)
	assert.Len(t, fc.CreatedIssues, 1)
}

func TestRunIssuesMove_TrackerError(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)
	fc.Errors = map[string]error{"CreateIssue": errors.New("boom")}

	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assertNotIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), "boom")
}

func TestParseForgeIssueRef(t *testing.T) {
	project, number, err := parseForgeIssueRef("group/sub/project#12")
	require.NoError(t, err)
	assert.Equal(t, "group/sub/project", project)
	assert.Equal(t, 12, number)

	_, _, err = parseForgeIssueRef("owner/repo#")
	require.Error(t, err)
}

func TestRunIssuesMove_DefaultMethodAndNoMover(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	_, tc := moveFixture(t)
	var buf bytes.Buffer
	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		method:           "  ",
		testClient:       tc,
		testWriter:       &buf,
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))
	assert.Equal(t, string(tracker.MoveMethodCloseAndRecreate), decodeMoveResult(t, &buf).Method)

	cfg2 := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		testClient:       struct{ tracker.Client }{tc},
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg2)
	require.Error(t, err)
	assert.ErrorIs(t, err, tracker.ErrNotSupported)
	assert.Contains(t, err.Error(), "does not support moving issues")
}

func TestRunIssuesMove_UnknownConnection(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	_, tc := moveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		connection:       "nope",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--connection")
}

func TestRunIssuesMove_InvalidSourceProject(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	_, tc := moveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/team/widgets#42",
		target:           "acme/gadgets",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --source")
}

func TestRunIssuesMove_GitLabSourceHint(t *testing.T) {
	setIssueSourceEnv(t, "", "solo/src")
	_, tc := moveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerGitLab,
		source:           "solo#3",
		target:           "grp/sub/project",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, gitlabConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "full project path")
}

func TestRunIssuesMove_TestForgeClient(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)
	called := false
	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
		testForgeClient: func(trackerName, token, baseURL string) (tracker.Client, error) {
			called = true
			assert.Equal(t, trackerGitHub, trackerName)
			return tc, nil
		},
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))
	assert.True(t, called)
	assert.Len(t, fc.CreatedIssues, 1)
}

func jiraMoveFixture(t *testing.T) (tracker.Client, *tracker.FakeJiraClient) {
	t.Helper()
	tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
	require.NoError(t, err)
	fake.Issues = map[string]*jira.Issue{
		"PROJ-42": {
			Key: "PROJ-42",
			Fields: jira.IssueFields{
				Summary:   "Widget is broken",
				IssueType: &jira.IssueType{Name: "Task"},
				Status:    jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}},
				Project:   &jira.ProjectRef{Key: "PROJ"},
			},
		},
	}
	return tc, fake
}

// assertJiraMoveNoWrites checks the contract of a Jira move that stops
// before any write: no destination is created, the source stays open, and
// no comments or comment or issue properties are written.
func assertJiraMoveNoWrites(t *testing.T, fake *tracker.FakeJiraClient, sourceKey string) {
	t.Helper()
	assert.Empty(t, fake.CreatedIssues)
	assert.Equal(t, "new", fake.Issues[sourceKey].Fields.Status.StatusCategory.Key)
	assert.Empty(t, fake.Comments)
	assert.Empty(t, fake.CommentProperties)
	assert.Zero(t, fake.PropertyWrites)
	if fake.FieldState != nil {
		assert.Empty(t, fake.FieldState.Properties)
		assert.Zero(t, fake.FieldState.PropertyWrites)
	}
}

func TestRunIssuesMove_Jira(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	var buf bytes.Buffer
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "OPS",
		testClient:       tc,
		testWriter:       &buf,
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))

	require.Len(t, fake.CreatedIssues, 1)
	assert.Equal(t, "OPS", fake.CreatedIssues[0].ProjectKey)
	assert.Equal(t, "Task", fake.CreatedIssues[0].IssueType)
	assert.Equal(t, "done", fake.Issues["PROJ-42"].Fields.Status.StatusCategory.Key)

	result := decodeMoveResult(t, &buf)
	assert.Equal(t, "PROJ", result.SourceProject)
	assert.Equal(t, 42, result.SourceNumber)
	assert.Equal(t, "OPS", result.DestProject)
	assert.Equal(t, 1, result.DestNumber)
	assert.Equal(t, "https://acme.atlassian.net/browse/OPS-1", result.DestURL)
	assert.Equal(t, string(tracker.MoveMethodCloseAndRecreate), result.Method)
}

func TestRunIssuesMove_JiraHashSource(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ#42",
		target:           "OPS",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))
	require.Len(t, fake.CreatedIssues, 1)
}

func TestRunIssuesMove_JiraDryRun(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	var buf bytes.Buffer
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "OPS",
		dryRun:           true,
		testClient:       tc,
		testWriter:       &buf,
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))
	assertJiraMoveNoWrites(t, fake, "PROJ-42")
	var raw map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &raw))
	assert.Equal(t, true, raw["dry_run"])
	assert.Equal(t, "PROJ", raw["source_project"])
	assert.EqualValues(t, 42, raw["source_number"])
	assert.Equal(t, "OPS", raw["dest_project"])
	assert.NotContains(t, raw, "dest_number")
}

func TestRunIssuesMove_JiraDeniedDestination(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "SEC",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertIssueTargetDenied(t, err)
	assertJiraMoveNoWrites(t, fake, "PROJ-42")
}

func TestRunIssuesMove_JiraSameProject(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "PROJ",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "same project")
	assert.Empty(t, fake.CreatedIssues)
}

func TestRunIssuesMove_JiraTokenRejected(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "OPS",
		token:            "secret",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--token is not supported with --tracker jira")
	for _, name := range []string{jira.TokenEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar} {
		assert.Contains(t, err.Error(), name)
	}
	assert.Empty(t, fake.CreatedIssues)
}

func TestRunIssuesMove_JiraForbiddenIsDenied(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	fake.CreateIssueError = forge.ErrForbidden
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "OPS",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertIssueTargetDenied(t, err)
	assert.ErrorIs(t, err, forge.ErrForbidden)
}

// The source GetIssue that checkJiraIssueCurrentProject runs before any
// write fails through FakeJiraClient.GetIssueError: a 403 maps to
// jiraReadRefused (exit 12), and a 404 stays an ordinary failure.
func TestRunIssuesMove_JiraReadForbiddenIsDenied(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	fake.GetIssueError = fmt.Errorf("get issue PROJ-42: jira api: 403: %w", forge.ErrForbidden)
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "OPS",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertJiraReadDenied(t, err, "Jira refused to read issue PROJ-42")
	assertJiraMoveNoWrites(t, fake, "PROJ-42")
}

func TestRunIssuesMove_JiraReadNotFoundIsOrdinary(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	fake.GetIssueError = fmt.Errorf("get issue PROJ-42: jira api: 404: %w", forge.ErrNotFound)
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "OPS",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertOrdinaryFailure(t, err)
	assert.ErrorIs(t, err, forge.ErrNotFound)
	assertJiraMoveNoWrites(t, fake, "PROJ-42")
}

func TestRunIssuesMove_JiraInvalidSourceProject(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "acme/widgets#42",
		target:           "OPS",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --source")
	assert.Empty(t, fake.CreatedIssues)
}

func TestRunIssuesMove_JiraInvalidTarget(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "acme/gadgets",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --target")
	assert.Empty(t, fake.CreatedIssues)
}

func TestParseJiraIssueRef(t *testing.T) {
	project, number, err := parseJiraIssueRef("AISDLC-351")
	require.NoError(t, err)
	assert.Equal(t, "AISDLC", project)
	assert.Equal(t, 351, number)

	project, number, err = parseJiraIssueRef("PROJ#12")
	require.NoError(t, err)
	assert.Equal(t, "PROJ", project)
	assert.Equal(t, 12, number)

	_, _, err = parseJiraIssueRef("PROJ")
	require.Error(t, err)
	_, _, err = parseJiraIssueRef("PROJ-0")
	require.Error(t, err)
	_, _, err = parseJiraIssueRef("PROJ#")
	require.Error(t, err)
	_, _, err = parseJiraIssueRef("PROJ#12#3")
	require.Error(t, err)
	_, _, err = parseJiraIssueRef("PROJ-abc")
	require.Error(t, err)
}

func TestValidJiraProjectKey(t *testing.T) {
	assert.True(t, validJiraProjectKey("OPS"))
	assert.True(t, validJiraProjectKey("AISDLC"))
	assert.True(t, validJiraProjectKey("FOO_BAR"))
	assert.False(t, validJiraProjectKey(""))
	assert.False(t, validJiraProjectKey(" OPS"))
	assert.False(t, validJiraProjectKey("O P"))
	assert.False(t, validJiraProjectKey("acme/gadgets"))
	assert.False(t, validJiraProjectKey("PROJ#1"))
	assert.False(t, validJiraProjectKey("proj"))
	assert.False(t, validJiraProjectKey("FOO-BAR"))
	assert.False(t, validJiraProjectKey("1ABC"))
	assert.False(t, validJiraProjectKey("FOO;rm"))
	assert.False(t, validJiraProjectKey(".."))
}

func TestRunIssuesMove_JiraDeniedSource(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	fake.Issues["SEC-7"] = &jira.Issue{
		Key: "SEC-7",
		Fields: jira.IssueFields{
			Summary:   "Restricted project issue",
			IssueType: &jira.IssueType{Name: "Task"},
			Status:    jira.Status{Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}},
			Project:   &jira.ProjectRef{Key: "SEC"},
		},
	}
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "SEC-7",
		target:           "OPS",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertIssueTargetDenied(t, err)
	assert.Empty(t, fake.CreatedIssues)
	assert.Equal(t, "new", fake.Issues["SEC-7"].Fields.Status.StatusCategory.Key)
	comments, cerr := fake.ListComments(context.Background(), "SEC-7")
	require.NoError(t, cerr)
	assert.Empty(t, comments)
}

func TestRunIssuesMove_JiraHistoricalKeyOutsideAllowlist(t *testing.T) {
	tc, fake := jiraMoveFixture(t)
	// PROJ-42 is an allowed key, but the issue it resolves to has since
	// moved into SEC, which is not allowed.
	fake.Issues["PROJ-42"].Key = "SEC-9"
	fake.Issues["PROJ-42"].Fields.Project = &jira.ProjectRef{Key: "SEC"}
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "OPS",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, jiraConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertIssueTargetDenied(t, err)
	assert.Empty(t, fake.CreatedIssues)
	assert.Equal(t, "new", fake.Issues["PROJ-42"].Fields.Status.StatusCategory.Key)
	comments, cerr := fake.ListComments(context.Background(), "PROJ-42")
	require.NoError(t, cerr)
	assert.Empty(t, comments)
}

// TestRunIssuesMove_ForgeDeniedSource covers a --source outside
// allowed_targets while --target is the implicitly allowed source
// repository: the move must be refused before any client is built, in both
// dry-run and live runs.
func TestRunIssuesMove_ForgeDeniedSource(t *testing.T) {
	tests := []struct {
		name, tracker, config, github, gitlab, source, target string
	}{
		{"github", trackerGitHub, githubConnectionsConfig, "acme/app", "", "evil/other#42", "acme/app"},
		{"github no allowed_targets", trackerGitHub, "", "acme/app", "", "acme/other#42", "acme/app"},
		{"gitlab", trackerGitLab, gitlabConnectionsConfig, "", "solo/src", "evil/other#3", "solo/src"},
	}
	for _, tt := range tests {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dry-run=%v", tt.name, dryRun), func(t *testing.T) {
				setIssueSourceEnv(t, tt.github, tt.gitlab)
				var buf bytes.Buffer
				cfg := &issuesMoveConfig{
					trackerName:      tt.tracker,
					source:           tt.source,
					target:           tt.target,
					dryRun:           dryRun,
					testWriter:       &buf,
					testConfigReader: parseTestConfig(t, tt.config),
					testForgeClient: func(string, string, string) (tracker.Client, error) {
						t.Fatal("tracker client built for a denied source")
						return nil, nil
					},
				}
				err := runIssuesMove(context.Background(), cfg)
				assertIssueTargetDenied(t, err)
				assert.Contains(t, err.Error(), "not allowed")
				assert.Empty(t, buf.String())
			})
		}
	}
}

// TestRunIssuesMove_ForgeSourceMovedOutsideAllowlist covers an allowed
// --source whose issue now lives elsewhere after a repository rename or an
// issue transfer: that location must be authorized before any write.
func TestRunIssuesMove_ForgeSourceMovedOutsideAllowlist(t *testing.T) {
	tests := []struct {
		name, tracker, config, github, gitlab, source, project, url, target string
		number                                                              int
	}{
		{"github moved to a denied owner", trackerGitHub, githubConnectionsConfig, "acme/widgets", "", "acme/old#42", "acme/old", "https://github.com/evil/widgets/issues/42", "acme/widgets", 42},
		{"gitlab moved to a denied group", trackerGitLab, gitlabConnectionsConfig, "", "solo/src", "grp/old#3", "grp/old", "https://gitlab.example.com/evil/proj/-/issues/3", "solo/src", 3},
		{"gitlab work item moved to a denied group", trackerGitLab, gitlabConnectionsConfig, "", "solo/src", "grp/old#3", "grp/old", "https://gitlab.example.com/evil/proj/-/work_items/3", "solo/src", 3},
		{"gitlab merge request", trackerGitLab, gitlabConnectionsConfig, "", "solo/src", "grp/old#3", "grp/old", "https://gitlab.example.com/grp/old/-/merge_requests/3", "solo/src", 3},
		{"github work item path", trackerGitHub, githubConnectionsConfig, "acme/widgets", "", "acme/old#42", "acme/old", "https://github.com/acme/old/-/work_items/42", "acme/widgets", 42},
		{"github response without a URL", trackerGitHub, githubConnectionsConfig, "acme/widgets", "", "acme/old#42", "acme/old", "", "acme/widgets", 42},
		{"github unrecognized URL", trackerGitHub, githubConnectionsConfig, "acme/widgets", "", "acme/old#42", "acme/old", "https://github.com/acme/old/pull/42", "acme/widgets", 42},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setIssueSourceEnv(t, tt.github, tt.gitlab)
			fc, tc := moveFixture(t)
			fc.OpenIssues[tt.project] = []forge.Issue{{Number: tt.number, Title: "Moved", URL: tt.url}}
			cfg := &issuesMoveConfig{
				trackerName:      tt.tracker,
				source:           tt.source,
				target:           tt.target,
				testClient:       tc,
				testWriter:       &bytes.Buffer{},
				testConfigReader: parseTestConfig(t, tt.config),
			}
			assertIssueTargetDenied(t, runIssuesMove(context.Background(), cfg))
			assert.Empty(t, fc.CreatedIssues)
			assert.Empty(t, fc.ClosedIssues)
			assert.Empty(t, fc.IssueComments)
			assert.Empty(t, fc.UpdatedIssueBodies)
		})
	}
}

// TestRunIssuesMove_ForgeSourceMovedToAllowedRepo covers a rename redirect
// that lands on an allowed repository: the issue is moved under the name it
// has now, not through the old one.
func TestRunIssuesMove_ForgeSourceMovedToAllowedRepo(t *testing.T) {
	setIssueSourceEnv(t, "acme/app", "")
	fc, tc := moveFixture(t)
	fc.OpenIssues["acme/old"] = []forge.Issue{{
		Number: 42,
		Title:  "Widget is broken",
		URL:    "https://github.com/acme/widgets/issues/42",
	}}
	var buf bytes.Buffer
	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/old#42",
		target:           "acme/gadgets",
		testClient:       tc,
		testWriter:       &buf,
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	require.NoError(t, runIssuesMove(context.Background(), cfg))
	require.Len(t, fc.ClosedIssues, 1)
	assert.Equal(t, forge.ClosedIssueRecord{Owner: "acme", Repo: "widgets", Number: 42}, fc.ClosedIssues[0])
	result := decodeMoveResult(t, &buf)
	assert.Equal(t, "acme/widgets", result.SourceProject)
	assert.Equal(t, 42, result.SourceNumber)
}

func TestRunIssuesMove_ForgeSourceReadForbiddenIsDenied(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)
	fc.Errors = map[string]error{"GetIssue": forge.ErrForbidden}
	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#42",
		target:           "acme/gadgets",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	assertIssueTargetDenied(t, err)
	assert.ErrorIs(t, err, forge.ErrForbidden)
	assert.Contains(t, err.Error(), "refused to read issue acme/widgets#42")
	assert.Empty(t, fc.CreatedIssues)
	assert.Empty(t, fc.ClosedIssues)
}

func TestRunIssuesMove_ForgeSourceReadErrorIsOrdinary(t *testing.T) {
	setIssueSourceEnv(t, "acme/widgets", "")
	fc, tc := moveFixture(t)
	cfg := &issuesMoveConfig{
		trackerName:      trackerGitHub,
		source:           "acme/widgets#99",
		target:           "acme/gadgets",
		testClient:       tc,
		testWriter:       &bytes.Buffer{},
		testConfigReader: parseTestConfig(t, githubConnectionsConfig),
	}
	err := runIssuesMove(context.Background(), cfg)
	require.Error(t, err)
	assertNotIssueTargetDenied(t, err)
	assert.Empty(t, fc.CreatedIssues)
}

// The authorization read succeeds, then MoveIssue has to read the source
// again to verify that it has not moved before writing.
type secondMoveReadForge struct {
	*forge.FakeClient
	reads int
	reply *forge.Issue
	err   error
}

func (f *secondMoveReadForge) GetIssue(ctx context.Context, owner, repo string, number int) (*forge.Issue, error) {
	f.reads++
	if f.reads == 2 {
		return f.reply, f.err
	}
	return f.FakeClient.GetIssue(ctx, owner, repo, number)
}

func TestRunIssuesMove_FinalSourceRead(t *testing.T) {
	for _, tt := range []struct {
		name   string
		gitlab bool
		reply  *forge.Issue
		err    error
	}{
		{name: "github denied", err: forge.ErrForbidden},
		{name: "gitlab denied", gitlab: true, err: forge.ErrForbidden},
		{name: "ordinary error", err: errors.New("read failed")},
		{name: "missing URL", reply: &forge.Issue{Number: 42}},
		{name: "missing host", gitlab: true, reply: &forge.Issue{Number: 3, URL: "/solo/src/-/work_items/3"}},
		{name: "changed namespace", gitlab: true, reply: &forge.Issue{Number: 3, URL: "https://gitlab.example.com/other/solo/src/-/work_items/3"}},
		{name: "changed issue", reply: &forge.Issue{Number: 7, URL: "https://github.com/acme/widgets/issues/7"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fc, _ := moveFixture(t)
			f := &secondMoveReadForge{FakeClient: fc, reply: tt.reply, err: tt.err}
			cfg := &issuesMoveConfig{testClient: tracker.NewForgeClient(f), testWriter: &bytes.Buffer{}}
			if tt.gitlab {
				setIssueSourceEnv(t, "", "solo/src")
				cfg.trackerName, cfg.source, cfg.target = trackerGitLab, "solo/src#3", "grp/sub/project"
				cfg.testConfigReader = parseTestConfig(t, gitlabConnectionsConfig)
			} else {
				setIssueSourceEnv(t, "acme/widgets", "")
				cfg.trackerName, cfg.source, cfg.target = trackerGitHub, "acme/widgets#42", "acme/gadgets"
				cfg.testConfigReader = parseTestConfig(t, githubConnectionsConfig)
			}
			err := runIssuesMove(context.Background(), cfg)
			require.Equal(t, 2, f.reads)
			switch {
			case tt.reply != nil:
				assertIssueTargetDenied(t, err)
				assert.ErrorIs(t, err, tracker.ErrMoveSourceLocation)
			case errors.Is(tt.err, forge.ErrForbidden):
				assertIssueTargetDenied(t, err)
				assert.ErrorIs(t, err, forge.ErrForbidden)
				assert.Contains(t, err.Error(), "refused to read issue "+cfg.source)
			default:
				assertNotIssueTargetDenied(t, err)
				assert.ErrorIs(t, err, tt.err)
			}
			assert.Empty(t, fc.CreatedIssues)
			assert.Empty(t, fc.ClosedIssues)
			assert.Empty(t, fc.IssueComments)
			assert.Empty(t, fc.UpdatedIssueBodies)
		})
	}
}
