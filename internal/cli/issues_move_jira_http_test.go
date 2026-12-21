package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// jiraMoveSite is an in-memory Jira site serving the endpoints a
// close-and-recreate move uses, so "fullsend issues move" can run with the
// real Jira client that newConfiguredTrackerClient builds from config.
type jiraMoveSite struct {
	t *testing.T
	// sourceStatus, when non-zero, is the HTTP status of GET PROJ-42.
	sourceStatus int

	mu       sync.Mutex
	issues   map[string]*jira.Issue
	comments map[string][]jira.Comment
	props    map[string]map[string]json.RawMessage
	writes   []string
}

const jiraMoveBot = "fullsend-bot-account"

func newJiraMoveSite(t *testing.T, sourceStatus int) (*jiraMoveSite, *httptest.Server) {
	t.Helper()
	s := &jiraMoveSite{
		t:            t,
		sourceStatus: sourceStatus,
		issues: map[string]*jira.Issue{
			"PROJ-42": {
				ID:  "10042",
				Key: "PROJ-42",
				Fields: jira.IssueFields{
					Summary:   "Widget is broken",
					IssueType: &jira.IssueType{Name: "Task"},
					Status:    jira.Status{ID: "1", Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}},
					Project:   &jira.ProjectRef{ID: "1", Key: "PROJ"},
				},
			},
		},
		comments: map[string][]jira.Comment{},
		props:    map[string]map[string]json.RawMessage{},
	}
	api := "/gw/ex/jira/" + testCloudID + "/rest/api/3"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /site/_edge/tenant_info", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"cloudId":"` + testCloudID + `"}`))
	})
	mux.HandleFunc("GET "+api+"/myself", func(w http.ResponseWriter, _ *http.Request) {
		s.reply(w, jira.User{AccountID: jiraMoveBot, DisplayName: "fullsend-bot"})
	})
	mux.HandleFunc("GET "+api+"/issue/{key}", s.getIssue)
	mux.HandleFunc("POST "+api+"/issue", s.createIssue)
	mux.HandleFunc("GET "+api+"/issue/{key}/comment", s.listComments)
	mux.HandleFunc("POST "+api+"/issue/{key}/comment", s.createComment)
	mux.HandleFunc("GET "+api+"/issue/{key}/properties/{prop}", s.getProperty)
	mux.HandleFunc("PUT "+api+"/issue/{key}/properties/{prop}", s.setProperty)
	mux.HandleFunc("GET "+api+"/issue/{key}/transitions", s.listTransitions)
	mux.HandleFunc("POST "+api+"/issue/{key}/transitions", s.applyTransition)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *jiraMoveSite) reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.t.Errorf("encoding response: %v", err)
	}
}

func (s *jiraMoveSite) fail(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"errorMessages":["refused by test server"]}`))
}

func (s *jiraMoveSite) recordWrite(r *http.Request) {
	s.writes = append(s.writes, r.Method+" "+r.URL.Path)
}

func (s *jiraMoveSite) getIssue(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := r.PathValue("key")
	if key == "PROJ-42" && s.sourceStatus != 0 {
		s.fail(w, s.sourceStatus)
		return
	}
	issue, ok := s.issues[key]
	if !ok {
		s.fail(w, http.StatusNotFound)
		return
	}
	s.reply(w, issue)
}

func (s *jiraMoveSite) createIssue(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordWrite(r)
	var req struct {
		Fields struct {
			Project     jira.ProjectRef `json:"project"`
			IssueType   jira.IssueType  `json:"issuetype"`
			Summary     string          `json:"summary"`
			Description any             `json:"description"`
		} `json:"fields"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.t.Errorf("decoding create issue: %v", err)
		s.fail(w, http.StatusBadRequest)
		return
	}
	n := 1
	for s.issues[fmt.Sprintf("%s-%d", req.Fields.Project.Key, n)] != nil {
		n++
	}
	key := fmt.Sprintf("%s-%d", req.Fields.Project.Key, n)
	id := fmt.Sprintf("%d", 20000+n)
	issueType := req.Fields.IssueType
	s.issues[key] = &jira.Issue{
		ID:  id,
		Key: key,
		Fields: jira.IssueFields{
			Summary:     req.Fields.Summary,
			Description: req.Fields.Description,
			IssueType:   &issueType,
			Status:      jira.Status{ID: "1", Name: "To Do", StatusCategory: jira.StatusCategory{Key: "new"}},
			Project:     &jira.ProjectRef{ID: "2", Key: req.Fields.Project.Key},
		},
	}
	w.WriteHeader(http.StatusCreated)
	s.reply(w, jira.CreatedIssue{ID: id, Key: key})
}

func (s *jiraMoveSite) listComments(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	comments := s.comments[r.PathValue("key")]
	s.reply(w, jira.CommentPage{Comments: comments, Total: len(comments), MaxResults: 100})
}

func (s *jiraMoveSite) createComment(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordWrite(r)
	var req struct {
		Body       any                    `json:"body"`
		Properties []jira.CommentProperty `json:"properties"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.t.Errorf("decoding create comment: %v", err)
		s.fail(w, http.StatusBadRequest)
		return
	}
	key := r.PathValue("key")
	comment := jira.Comment{
		ID:         fmt.Sprintf("%d", len(s.comments[key])+1),
		Body:       req.Body,
		Author:     jira.User{AccountID: jiraMoveBot, DisplayName: "fullsend-bot"},
		Properties: req.Properties,
	}
	s.comments[key] = append(s.comments[key], comment)
	w.WriteHeader(http.StatusCreated)
	s.reply(w, comment)
}

func (s *jiraMoveSite) getProperty(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.props[r.PathValue("key")][r.PathValue("prop")]
	if !ok {
		s.fail(w, http.StatusNotFound)
		return
	}
	s.reply(w, jira.EntityPropertyValue{Key: r.PathValue("prop"), Value: value})
}

func (s *jiraMoveSite) setProperty(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordWrite(r)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		s.t.Errorf("reading property body: %v", err)
		s.fail(w, http.StatusBadRequest)
		return
	}
	key := r.PathValue("key")
	if s.props[key] == nil {
		s.props[key] = map[string]json.RawMessage{}
	}
	s.props[key][r.PathValue("prop")] = raw
	w.WriteHeader(http.StatusOK)
}

var jiraMoveDone = jira.Transition{
	ID:   "31",
	Name: "Done",
	To:   jira.Status{ID: "3", Name: "Done", StatusCategory: jira.StatusCategory{Key: "done"}},
}

func (s *jiraMoveSite) listTransitions(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	transitions := []jira.Transition{}
	if issue, ok := s.issues[r.PathValue("key")]; ok && issue.Fields.Status.StatusCategory.Key != "done" {
		transitions = append(transitions, jiraMoveDone)
	}
	s.reply(w, map[string]any{"transitions": transitions})
}

func (s *jiraMoveSite) applyTransition(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordWrite(r)
	issue, ok := s.issues[r.PathValue("key")]
	if !ok {
		s.fail(w, http.StatusNotFound)
		return
	}
	issue.Fields.Status = jiraMoveDone.To
	w.WriteHeader(http.StatusNoContent)
}

// runJiraMoveOverHTTP runs "fullsend issues move" with cfg.testClient
// unset, so the Jira client comes from newConfiguredTrackerClient pointed
// at srv through the config's base_url and api_url.
func runJiraMoveOverHTTP(t *testing.T, srv *httptest.Server) (*bytes.Buffer, error) {
	t.Helper()
	old := jiraScopedTestOptions
	jiraScopedTestOptions = []jira.Option{jira.WithHTTPClient(srv.Client())}
	t.Cleanup(func() { jiraScopedTestOptions = old })
	for _, key := range []string{jira.TokenEnvVar, jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar, "JIRA_TOKEN", envJiraAPIURL, envJiraBaseURL} {
		t.Setenv(key, "")
	}
	t.Setenv(jira.TokenEnvVar, "test-token")

	conf := "tracker:\n  jira:\n    base_url: " + srv.URL + "/site\n    api_url: " + srv.URL + "/gw\n    project: PROJ\n    allowed_targets:\n      projects: [PROJ, OPS]\n"
	var buf bytes.Buffer
	cfg := &issuesMoveConfig{
		trackerName:      trackerJira,
		source:           "PROJ-42",
		target:           "OPS",
		testWriter:       &buf,
		testConfigReader: parseTestConfig(t, conf),
	}
	return &buf, runIssuesMove(context.Background(), cfg)
}

// TestRunIssuesMove_JiraConfiguredClientOverHTTP covers the production
// client wiring: the destination URL comes from the configured site, not
// a fake's hard-coded one.
func TestRunIssuesMove_JiraConfiguredClientOverHTTP(t *testing.T) {
	site, srv := newJiraMoveSite(t, 0)
	buf, err := runJiraMoveOverHTTP(t, srv)
	require.NoError(t, err)

	result := decodeMoveResult(t, buf)
	assert.Equal(t, "PROJ", result.SourceProject)
	assert.Equal(t, 42, result.SourceNumber)
	assert.Equal(t, "OPS", result.DestProject)
	assert.Equal(t, 1, result.DestNumber)
	assert.Equal(t, srv.URL+"/site/browse/OPS-1", result.DestURL)
	assert.NotContains(t, result.DestURL, "atlassian.net")
	assert.Equal(t, string(tracker.MoveMethodCloseAndRecreate), result.Method)

	site.mu.Lock()
	defer site.mu.Unlock()
	require.Contains(t, site.issues, "OPS-1")
	assert.Equal(t, "Widget is broken", site.issues["OPS-1"].Fields.Summary)
	assert.Equal(t, "done", site.issues["PROJ-42"].Fields.Status.StatusCategory.Key)
	assert.Len(t, site.comments["PROJ-42"], 1, "source records the destination")
	assert.Len(t, site.comments["OPS-1"], 1, "destination records the source")
}

// TestRunIssuesMove_JiraConfiguredClientReadForbidden covers a Jira 403 on
// the source read through the real client: the move is refused with exit
// code 12 before anything is written.
func TestRunIssuesMove_JiraConfiguredClientReadForbidden(t *testing.T) {
	site, srv := newJiraMoveSite(t, http.StatusForbidden)
	buf, err := runJiraMoveOverHTTP(t, srv)
	assertJiraReadDenied(t, err, "Jira refused to read issue PROJ-42")
	assert.Empty(t, strings.TrimSpace(buf.String()))

	site.mu.Lock()
	defer site.mu.Unlock()
	assert.Empty(t, site.writes, "no write is sent after a refused read")
	assert.Equal(t, "new", site.issues["PROJ-42"].Fields.Status.StatusCategory.Key)
}
