package jira

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestAddIssueLabel(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		existing             bool
		getStatus, putStatus int
	}{
		{"add preserving existing", false, 200, 204},
		{"already present", true, 200, 204},
		{"read denied", false, 403, 204},
		{"write denied", false, 200, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/rest/api/3/issue/PROJ-7", r.URL.Path)
				if r.Method == http.MethodGet {
					w.WriteHeader(tc.getStatus)
					labels := []string{"existing"}
					if tc.existing {
						labels = append(labels, "ai-coding-agent")
					}
					body, _ := json.Marshal(labels)
					fmt.Fprintf(w, `{"fields":{"labels":%s}}`, body)
					return
				}
				assert.Equal(t, http.MethodPut, r.Method)
				writes++
				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, map[string]any{"update": map[string]any{"labels": []any{map[string]any{"add": "ai-coding-agent"}}}}, body)
				w.WriteHeader(tc.putStatus)
			}))
			defer server.Close()
			client, err := New("token", WithBaseURL(server.URL))
			require.NoError(t, err)
			err = client.AddIssueLabel(context.Background(), "PROJ-7", "ai-coding-agent")
			if tc.getStatus != 200 || tc.putStatus != 204 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			want := 1
			if tc.existing || tc.getStatus != 200 {
				want = 0
			}
			require.Equal(t, want, writes)
		})
	}
}

func TestRemoveIssueLabel(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		present              bool
		getStatus, putStatus int
	}{
		{"remove preserving others", true, 200, 204},
		{"already absent", false, 200, 204},
		{"read denied", true, 403, 204},
		{"write denied", true, 200, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/rest/api/3/issue/PROJ-7", r.URL.Path)
				if r.Method == http.MethodGet {
					w.WriteHeader(tc.getStatus)
					labels := []string{"existing"}
					if tc.present {
						labels = append(labels, "ai-coding-agent")
					}
					body, _ := json.Marshal(labels)
					fmt.Fprintf(w, `{"fields":{"labels":%s}}`, body)
					return
				}
				assert.Equal(t, http.MethodPut, r.Method)
				writes++
				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, map[string]any{"update": map[string]any{"labels": []any{map[string]any{"remove": "ai-coding-agent"}}}}, body)
				w.WriteHeader(tc.putStatus)
			}))
			defer server.Close()
			client, err := New("token", WithBaseURL(server.URL))
			require.NoError(t, err)
			err = client.RemoveIssueLabel(context.Background(), "PROJ-7", "ai-coding-agent")
			if tc.getStatus != 200 || tc.putStatus != 204 {
				require.Error(t, err)
				assert.True(t, forge.IsForbidden(err), "a 403 is a permission refusal")
			} else {
				require.NoError(t, err)
			}
			want := 1
			if !tc.present || tc.getStatus != 200 {
				want = 0
			}
			require.Equal(t, want, writes)
		})
	}
}

// labelLookupServer serves Jira's label suggestions and JQL search for
// LabelExists. It answers suggestions with suggested and the search with
// one issue per entry of searched, and records the requests it saw.
type labelLookupServer struct {
	suggested   []string
	searched    [][]string
	suggestCode int
	searchCode  int
	// searchMore makes the search report more results than it returned.
	searchMore bool

	suggestQueries []string
	searches       []searchRequest
}

func (s *labelLookupServer) serve(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/3/jql/autocompletedata/suggestions":
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "labels", r.URL.Query().Get("fieldName"))
			s.suggestQueries = append(s.suggestQueries, r.URL.Query().Get("fieldValue"))
			if s.suggestCode != 0 {
				w.WriteHeader(s.suggestCode)
				fmt.Fprint(w, `{"errorMessages":["denied"]}`)
				return
			}
			results := make([]map[string]string, 0, len(s.suggested))
			for _, v := range s.suggested {
				results = append(results, map[string]string{"value": v, "displayName": "<b>" + v + "</b>"})
			}
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"results": results}))
		case "/rest/api/3/search/jql":
			assert.Equal(t, http.MethodPost, r.Method)
			var req searchRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			s.searches = append(s.searches, req)
			if s.searchCode != 0 {
				w.WriteHeader(s.searchCode)
				fmt.Fprint(w, `{"errorMessages":["denied"]}`)
				return
			}
			issues := make([]map[string]any, 0, len(s.searched))
			for _, labels := range s.searched {
				issues = append(issues, map[string]any{"fields": map[string]any{"labels": labels}})
			}
			resp := map[string]any{"issues": issues, "isLast": !s.searchMore}
			if s.searchMore {
				resp["nextPageToken"] = "more"
			}
			assert.NoError(t, json.NewEncoder(w).Encode(resp))
		default:
			t.Errorf("unexpected request %s %s (the site label list must not be read)", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestLabelExists(t *testing.T) {
	for _, tc := range []struct {
		name      string
		label     string
		suggested []string
		searched  [][]string
		want      bool
		searches  int
	}{
		{"suggested exactly", "langfuse", []string{"langfuse", "langfuse-old"}, nil, true, 0},
		{"prefix is not a match", "lang", []string{"langfuse"}, nil, false, 1},
		{"case-sensitive", "triaged", []string{"Triaged"}, [][]string{{"Triaged"}}, false, 1},
		{"missing from capped suggestions, found by search", "bug", []string{"bug-1", "bug-2"}, [][]string{{"other", "bug"}}, true, 1},
		{"absent", "missing", nil, nil, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &labelLookupServer{suggested: tc.suggested, searched: tc.searched}
			server := s.serve(t)
			defer server.Close()
			client, err := New("token", WithBaseURL(server.URL))
			require.NoError(t, err)
			got, err := client.LabelExists(context.Background(), tc.label)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, []string{tc.label}, s.suggestQueries)
			require.Len(t, s.searches, tc.searches)
			for _, req := range s.searches {
				assert.Equal(t, `labels = "`+tc.label+`"`, req.JQL)
				assert.Equal(t, []string{"labels"}, req.Fields)
				assert.Equal(t, labelSearchLimit, req.MaxResults)
			}
		})
	}
}

func TestLabelExists_EscapesLabel(t *testing.T) {
	label := `a&b+c "d"\e`
	s := &labelLookupServer{}
	server := s.serve(t)
	defer server.Close()
	client, err := New("token", WithBaseURL(server.URL))
	require.NoError(t, err)
	got, err := client.LabelExists(context.Background(), label)
	require.NoError(t, err)
	assert.False(t, got)
	assert.Equal(t, []string{label}, s.suggestQueries, "the label reaches Jira intact as one query value")
	require.Len(t, s.searches, 1)
	assert.Equal(t, `labels = "a&b+c \"d\"\\e"`, s.searches[0].JQL)
}

func TestLabelExists_Errors(t *testing.T) {
	t.Run("suggestions refused", func(t *testing.T) {
		s := &labelLookupServer{suggestCode: http.StatusForbidden}
		server := s.serve(t)
		defer server.Close()
		client, err := New("token", WithBaseURL(server.URL))
		require.NoError(t, err)
		_, err = client.LabelExists(context.Background(), "triaged")
		require.Error(t, err)
		assert.True(t, forge.IsForbidden(err))
		assert.Empty(t, s.searches)
	})
	t.Run("search cut short without an exact match is inconclusive", func(t *testing.T) {
		// JQL matches labels without regard to case, so a full page of
		// other spellings says nothing about an exact match beyond it.
		searched := make([][]string, labelSearchLimit)
		for i := range searched {
			searched[i] = []string{"Triaged"}
		}
		s := &labelLookupServer{searched: searched, searchMore: true}
		server := s.serve(t)
		defer server.Close()
		client, err := New("token", WithBaseURL(server.URL))
		require.NoError(t, err)
		got, err := client.LabelExists(context.Background(), "triaged")
		require.ErrorIs(t, err, forge.ErrPaginationLimit)
		assert.False(t, got)
	})
	t.Run("search cut short with an exact match is found", func(t *testing.T) {
		searched := make([][]string, labelSearchLimit)
		for i := range searched {
			searched[i] = []string{"Triaged"}
		}
		searched[labelSearchLimit-1] = []string{"triaged"}
		s := &labelLookupServer{searched: searched, searchMore: true}
		server := s.serve(t)
		defer server.Close()
		client, err := New("token", WithBaseURL(server.URL))
		require.NoError(t, err)
		got, err := client.LabelExists(context.Background(), "triaged")
		require.NoError(t, err)
		assert.True(t, got)
	})
	t.Run("search refused", func(t *testing.T) {
		s := &labelLookupServer{searchCode: http.StatusForbidden}
		server := s.serve(t)
		defer server.Close()
		client, err := New("token", WithBaseURL(server.URL))
		require.NoError(t, err)
		_, err = client.LabelExists(context.Background(), "triaged")
		require.Error(t, err)
		assert.True(t, forge.IsForbidden(err))
	})
}
