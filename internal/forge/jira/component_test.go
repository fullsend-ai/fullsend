package jira

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// componentServer is a fake Jira serving issue PROJ-7 and the components
// of project PROJ. It records the body of every PUT to the issue.
type componentServer struct {
	issue          string // GET /issue/PROJ-7 body
	issueStatus    int    // 0 means 200
	project        string // GET /project/PROJ/components body
	projectStatus  int    // 0 means 200
	putStatus      int    // 0 means 204
	puts           []map[string]any
	projectQueries int
}

func (s *componentServer) start(t *testing.T) *LiveClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/PROJ-7":
			if s.issueStatus != 0 {
				w.WriteHeader(s.issueStatus)
			}
			_, _ = w.Write([]byte(s.issue))
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/project/PROJ/components":
			s.projectQueries++
			if s.projectStatus != 0 {
				w.WriteHeader(s.projectStatus)
			}
			_, _ = w.Write([]byte(s.project))
		case r.Method == http.MethodPut && r.URL.Path == "/rest/api/3/issue/PROJ-7":
			var body map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			s.puts = append(s.puts, body)
			status := s.putStatus
			if status == 0 {
				status = http.StatusNoContent
			}
			w.WriteHeader(status)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client, err := New("token", WithBaseURL(server.URL))
	require.NoError(t, err)
	return client
}

const (
	issueWithBackend  = `{"key":"PROJ-7","fields":{"project":{"id":"1","key":"PROJ"},"components":[{"id":"10","name":"Backend"}]}}`
	projectComponents = `[{"id":"10","name":"Backend"},{"id":"11","name":"Frontend","description":"UI"}]`
)

func componentUpdate(op string, ref map[string]any) map[string]any {
	return map[string]any{"update": map[string]any{"components": []any{map[string]any{op: ref}}}}
}

func TestListProjectComponents(t *testing.T) {
	s := &componentServer{project: projectComponents}
	client := s.start(t)
	got, err := client.ListProjectComponents(context.Background(), "PROJ")
	require.NoError(t, err)
	assert.Equal(t, []Component{{ID: "10", Name: "Backend"}, {ID: "11", Name: "Frontend", Description: "UI"}}, got)

	s.projectStatus = http.StatusNotFound
	s.project = `{"errorMessages":["No project could be found with key 'PROJ'."]}`
	_, err = client.ListProjectComponents(context.Background(), "PROJ")
	require.Error(t, err)
	assert.True(t, forge.IsNotFound(err))
	assert.Contains(t, err.Error(), "list components of project PROJ")
}

func TestGetIssue_Components(t *testing.T) {
	s := &componentServer{issue: issueWithBackend}
	issue, err := s.start(t).GetIssue(context.Background(), "PROJ-7")
	require.NoError(t, err)
	assert.Equal(t, []Component{{ID: "10", Name: "Backend"}}, issue.Fields.Components)
}

func TestAddIssueComponent(t *testing.T) {
	for _, tc := range []struct {
		name           string
		srv            componentServer
		component      string
		wantPut        map[string]any // nil: no update is sent
		wantErr        string
		wantNotFound   bool
		wantForbidden  bool
		wantNoProjects bool // the project components are never read
	}{
		{
			name:      "add preserving existing",
			srv:       componentServer{issue: issueWithBackend, project: projectComponents},
			component: "Frontend",
			wantPut:   componentUpdate("add", map[string]any{"id": "11"}),
		},
		{
			name:           "already present",
			srv:            componentServer{issue: issueWithBackend, project: projectComponents},
			component:      "Backend",
			wantNoProjects: true,
		},
		{
			name:         "not defined in project",
			srv:          componentServer{issue: issueWithBackend, project: projectComponents},
			component:    "Mobile",
			wantErr:      `project PROJ defines no component named "Mobile"`,
			wantNotFound: true,
		},
		{
			name:         "names match exactly",
			srv:          componentServer{issue: issueWithBackend, project: projectComponents},
			component:    "frontend",
			wantErr:      `defines no component named "frontend"`,
			wantNotFound: true,
		},
		{
			name:           "project not reported",
			srv:            componentServer{issue: `{"key":"PROJ-7","fields":{}}`, project: projectComponents},
			component:      "Frontend",
			wantErr:        "did not report its project",
			wantNoProjects: true,
		},
		{
			name:      "project reported by id only",
			srv:       componentServer{issue: `{"key":"PROJ-7","fields":{"project":{"id":"PROJ"}}}`, project: projectComponents},
			component: "Frontend",
			wantPut:   componentUpdate("add", map[string]any{"id": "11"}),
		},
		{
			name:           "read denied",
			srv:            componentServer{issue: `{"errorMessages":["no"]}`, issueStatus: http.StatusForbidden},
			component:      "Frontend",
			wantErr:        "get issue PROJ-7",
			wantForbidden:  true,
			wantNoProjects: true,
		},
		{
			name:          "components read denied",
			srv:           componentServer{issue: issueWithBackend, project: `{"errorMessages":["no"]}`, projectStatus: http.StatusForbidden},
			component:     "Frontend",
			wantErr:       "list components of project PROJ",
			wantForbidden: true,
		},
		{
			name:          "write denied",
			srv:           componentServer{issue: issueWithBackend, project: projectComponents, putStatus: http.StatusForbidden},
			component:     "Frontend",
			wantPut:       componentUpdate("add", map[string]any{"id": "11"}),
			wantErr:       `add component "Frontend" to issue PROJ-7`,
			wantForbidden: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.srv
			err := s.start(t).AddIssueComponent(context.Background(), "PROJ-7", tc.component, nil)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Equal(t, tc.wantNotFound, forge.IsNotFound(err), "not found")
				assert.Equal(t, tc.wantForbidden, forge.IsForbidden(err), "forbidden")
			} else {
				require.NoError(t, err)
			}
			if tc.wantPut == nil {
				assert.Empty(t, s.puts, "no update is sent")
			} else {
				assert.Equal(t, []map[string]any{tc.wantPut}, s.puts)
			}
			if tc.wantNoProjects {
				assert.Zero(t, s.projectQueries)
			}
		})
	}
}

func TestRemoveIssueComponent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		srv           componentServer
		component     string
		wantPut       map[string]any // nil: no update is sent
		wantErr       string
		wantForbidden bool
	}{
		{
			name:      "remove preserving others",
			srv:       componentServer{issue: `{"key":"PROJ-7","fields":{"components":[{"id":"10","name":"Backend"},{"id":"11","name":"Frontend"}]}}`},
			component: "Backend",
			wantPut:   componentUpdate("remove", map[string]any{"id": "10"}),
		},
		{
			name:      "already absent",
			srv:       componentServer{issue: issueWithBackend},
			component: "Frontend",
		},
		{
			name:      "names match exactly",
			srv:       componentServer{issue: issueWithBackend},
			component: "backend",
		},
		{
			name:      "component without id is referenced by name",
			srv:       componentServer{issue: `{"key":"PROJ-7","fields":{"components":[{"name":"Backend"}]}}`},
			component: "Backend",
			wantPut:   componentUpdate("remove", map[string]any{"name": "Backend"}),
		},
		{
			name:          "read denied",
			srv:           componentServer{issue: `{"errorMessages":["no"]}`, issueStatus: http.StatusForbidden},
			component:     "Backend",
			wantErr:       "get issue PROJ-7",
			wantForbidden: true,
		},
		{
			name:          "write denied",
			srv:           componentServer{issue: issueWithBackend, putStatus: http.StatusForbidden},
			component:     "Backend",
			wantPut:       componentUpdate("remove", map[string]any{"id": "10"}),
			wantErr:       `remove component "Backend" from issue PROJ-7`,
			wantForbidden: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.srv
			err := s.start(t).RemoveIssueComponent(context.Background(), "PROJ-7", tc.component, nil)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Equal(t, tc.wantForbidden, forge.IsForbidden(err), "forbidden")
			} else {
				require.NoError(t, err)
			}
			if tc.wantPut == nil {
				assert.Empty(t, s.puts, "no update is sent")
			} else {
				assert.Equal(t, []map[string]any{tc.wantPut}, s.puts)
			}
			assert.Zero(t, s.projectQueries, "removing never reads the project components")
		})
	}
}

// TestComponentAuthorize checks that authorize sees the project reported by
// the read the change is resolved from, and that a refusal leaves the
// issue untouched, even when the change would be a no-op.
func TestComponentAuthorize(t *testing.T) {
	refused := errors.New("project not allowed")
	for _, tc := range []struct {
		name        string
		issue       string
		component   string
		wantProject string
	}{
		{"key", issueWithBackend, "Frontend", "PROJ"},
		{"id only", `{"key":"PROJ-7","fields":{"project":{"id":"10"},"components":[]}}`, "Frontend", "10"},
		{"not reported", `{"key":"PROJ-7","fields":{}}`, "Frontend", ""},
		{"no-op change", issueWithBackend, "Backend", "PROJ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, op := range []string{"add", "remove"} {
				s := &componentServer{issue: tc.issue, project: projectComponents}
				client := s.start(t)
				var seen []string
				authorize := func(project string) error {
					seen = append(seen, project)
					return refused
				}
				var err error
				if op == "add" {
					err = client.AddIssueComponent(context.Background(), "PROJ-7", tc.component, authorize)
				} else {
					err = client.RemoveIssueComponent(context.Background(), "PROJ-7", tc.component, authorize)
				}
				require.ErrorIs(t, err, refused, op)
				assert.Equal(t, []string{tc.wantProject}, seen, op)
				assert.Empty(t, s.puts, "%s sends no update", op)
				assert.Zero(t, s.projectQueries, "%s reads no project components", op)
			}
		})
	}

	t.Run("allowed", func(t *testing.T) {
		s := &componentServer{issue: issueWithBackend, project: projectComponents}
		err := s.start(t).AddIssueComponent(context.Background(), "PROJ-7", "Frontend", func(string) error { return nil })
		require.NoError(t, err)
		assert.Len(t, s.puts, 1)
	})
}

func TestFindComponent(t *testing.T) {
	components := []Component{{ID: "1", Name: "A"}, {ID: "2", Name: "B"}}
	got, ok := FindComponent(components, "B")
	assert.True(t, ok)
	assert.Equal(t, Component{ID: "2", Name: "B"}, got)
	_, ok = FindComponent(components, "b")
	assert.False(t, ok)
	_, ok = FindComponent(nil, "A")
	assert.False(t, ok)
}
