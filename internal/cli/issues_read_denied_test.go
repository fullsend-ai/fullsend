package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// jiraMalformed makes a jiraReadServer endpoint answer 200 with a body
// that is not JSON.
const jiraMalformed = -1

// jiraReadServer stands in for a Jira site serving the endpoints that
// "fullsend issues get" and "fullsend issues list-components" read for
// PROJ-5 and project PROJ. Each field is that endpoint's HTTP status: 0
// serves a valid response, jiraMalformed serves an undecodable one.
type jiraReadServer struct {
	issue, comments, components int
}

// client starts the server and returns a real Jira tracker client
// pointed at it.
func (s jiraReadServer) client(t *testing.T) tracker.Client {
	t.Helper()
	reply := func(w http.ResponseWriter, status int, body string) {
		switch status {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		case jiraMalformed:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{not json`))
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"errorMessages":["refused by test server"]}`))
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /rest/api/3/issue/PROJ-5", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, s.issue, `{"id":"10005","key":"PROJ-5","fields":{"summary":"Widget","project":{"id":"1","key":"PROJ"},"issuetype":{"name":"Bug"},"components":[{"id":"2","name":"Backend"}],"labels":["retro"]}}`)
	})
	mux.HandleFunc("GET /rest/api/3/issue/PROJ-5/comment", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, s.comments, `{"startAt":0,"maxResults":100,"total":1,"comments":[{"id":"7","body":"hello","author":{"displayName":"Rita"}}]}`)
	})
	mux.HandleFunc("GET /rest/api/3/project/PROJ/components", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, s.components, `[{"id":"2","name":"Backend","description":"Server side"},{"id":"3","name":"Frontend"}]`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	lc, err := jira.New("jira-token", jira.WithBaseURL(srv.URL), jira.WithHTTPClient(srv.Client()))
	require.NoError(t, err)
	tc, err := tracker.NewJiraClient(lc, srv.URL)
	require.NoError(t, err)
	return tc
}

// assertJiraReadDenied checks that err reports Jira's HTTP 403 as a
// permission denial with exit code 12, keeping the tracker error.
func assertJiraReadDenied(t *testing.T, err error, wantMsg string) {
	t.Helper()
	assertIssueTargetDenied(t, err)
	assert.ErrorIs(t, err, forge.ErrForbidden, "Jira's error stays in the chain")
	assert.Contains(t, err.Error(), wantMsg)
}

// assertOrdinaryFailure checks that err is a failure without exit code 12.
func assertOrdinaryFailure(t *testing.T, err error) {
	t.Helper()
	assertNotIssueTargetDenied(t, err)
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) {
		assert.NotEqual(t, IssueTargetDeniedExitCode, ec.ExitCode())
	}
}

func runJiraGet(t *testing.T, s jiraReadServer) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	cfg := issuesGetConfig{trackerName: trackerJira, project: "PROJ", number: 5, testClient: s.client(t), testWriter: &buf}
	err := runIssuesGet(context.Background(), &cfg)
	return buf.String(), err
}

func runJiraListComponents(t *testing.T, s jiraReadServer) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	cfg := issuesListComponentsConfig{trackerName: trackerJira, project: "PROJ", testClient: s.client(t), testWriter: &buf}
	err := runIssuesListComponents(context.Background(), &cfg)
	return buf.String(), err
}

func TestRunIssuesGet_JiraForbiddenIsDenied(t *testing.T) {
	tests := []struct {
		name    string
		server  jiraReadServer
		wantMsg string
	}{
		{"issue read", jiraReadServer{issue: http.StatusForbidden}, "Jira refused to read issue PROJ-5"},
		{"comment listing", jiraReadServer{comments: http.StatusForbidden}, "Jira refused to list comments of PROJ-5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runJiraGet(t, tt.server)
			assertJiraReadDenied(t, err, tt.wantMsg)
			assert.Empty(t, out, "nothing is printed on a denial")
		})
	}
}

func TestRunIssuesGet_JiraOtherFailuresAreNotDenied(t *testing.T) {
	tests := []struct {
		name   string
		server jiraReadServer
	}{
		{"issue 400", jiraReadServer{issue: http.StatusBadRequest}},
		{"issue 401", jiraReadServer{issue: http.StatusUnauthorized}},
		{"issue 404", jiraReadServer{issue: http.StatusNotFound}},
		{"issue malformed", jiraReadServer{issue: jiraMalformed}},
		{"comments 404", jiraReadServer{comments: http.StatusNotFound}},
		{"comments malformed", jiraReadServer{comments: jiraMalformed}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runJiraGet(t, tt.server)
			assertOrdinaryFailure(t, err)
			assert.NotErrorIs(t, err, forge.ErrForbidden)
			assert.Empty(t, out)
		})
	}

	_, err := runJiraGet(t, jiraReadServer{issue: http.StatusNotFound})
	assert.True(t, tracker.IsNotFound(err), "not found stays not found")
	assert.Contains(t, err.Error(), "getting issue:")
}

func TestRunIssuesGet_JiraSuccessOutputUnchanged(t *testing.T) {
	out, err := runJiraGet(t, jiraReadServer{})
	require.NoError(t, err)
	var result issueGetResult
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.Equal(t, 5, result.Number)
	assert.Equal(t, "Widget", result.Title)
	assert.Equal(t, "PROJ-5", result.Key)
	assert.Equal(t, "Bug", result.IssueType)
	require.NotNil(t, result.Components)
	assert.Equal(t, []string{"Backend"}, *result.Components)
	assert.Equal(t, []string{"retro"}, result.Labels)
	require.Len(t, result.Comments, 1)
	assert.Equal(t, "hello", result.Comments[0].Body)
}

// TestRunIssuesGet_ForgeForbiddenIsNotDenied checks that only a Jira 403
// is mapped: a GitHub 403 on a read stays an ordinary failure.
func TestRunIssuesGet_ForgeForbiddenIsNotDenied(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
	}))
	t.Cleanup(srv.Close)
	cfg := issuesGetConfig{
		trackerName: trackerGitHub, project: "acme/widgets", number: 5,
		testClient: tracker.NewForgeClient(gh.New("t").WithBaseURL(srv.URL)),
		testWriter: &bytes.Buffer{},
	}
	err := runIssuesGet(context.Background(), &cfg)
	assertOrdinaryFailure(t, err)
	assert.Contains(t, err.Error(), "getting issue:")
}

func TestRunIssuesListComponents_JiraForbiddenIsDenied(t *testing.T) {
	out, err := runJiraListComponents(t, jiraReadServer{components: http.StatusForbidden})
	assertJiraReadDenied(t, err, "Jira refused to list components of project PROJ")
	assert.Empty(t, out, "nothing is printed on a denial")
}

func TestRunIssuesListComponents_JiraOtherFailuresAreNotDenied(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{"400", http.StatusBadRequest},
		{"401", http.StatusUnauthorized},
		{"404", http.StatusNotFound},
		{"malformed", jiraMalformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runJiraListComponents(t, jiraReadServer{components: tt.status})
			assertOrdinaryFailure(t, err)
			assert.NotErrorIs(t, err, forge.ErrForbidden)
			assert.Contains(t, err.Error(), "listing components of project PROJ")
			assert.Empty(t, out)
		})
	}
}

func TestRunIssuesListComponents_JiraSuccessOutputUnchanged(t *testing.T) {
	out, err := runJiraListComponents(t, jiraReadServer{})
	require.NoError(t, err)
	var got []issueComponentResult
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, []issueComponentResult{
		{ID: "2", Name: "Backend", Description: "Server side"},
		{ID: "3", Name: "Frontend"},
	}, got)
}
