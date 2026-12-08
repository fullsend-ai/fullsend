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

func TestLabelExists(t *testing.T) {
	for _, tc := range []struct {
		name  string
		label string
		want  bool
		pages int
	}{
		{"first page", "triaged", true, 1},
		{"later page", "needs-info", true, 2},
		{"exact match only", "Triaged", false, 2},
		{"absent", "missing", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var starts []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/rest/api/3/label", r.URL.Path)
				assert.Equal(t, "1000", r.URL.Query().Get("maxResults"))
				start := r.URL.Query().Get("startAt")
				starts = append(starts, start)
				if start == "0" {
					fmt.Fprint(w, `{"values":["bug","triaged"],"isLast":false}`)
					return
				}
				assert.Equal(t, "2", start)
				fmt.Fprint(w, `{"values":["needs-info"],"isLast":true}`)
			}))
			defer server.Close()
			client, err := New("token", WithBaseURL(server.URL))
			require.NoError(t, err)
			got, err := client.LabelExists(context.Background(), tc.label)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Len(t, starts, tc.pages)
		})
	}
}

func TestLabelExists_Errors(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"errorMessages":["denied"]}`)
		}))
		defer server.Close()
		client, err := New("token", WithBaseURL(server.URL))
		require.NoError(t, err)
		_, err = client.LabelExists(context.Background(), "triaged")
		require.Error(t, err)
		assert.True(t, forge.IsForbidden(err))
	})
	t.Run("empty page ends the listing", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"values":[],"isLast":false}`)
		}))
		defer server.Close()
		client, err := New("token", WithBaseURL(server.URL))
		require.NoError(t, err)
		got, err := client.LabelExists(context.Background(), "triaged")
		require.NoError(t, err)
		assert.False(t, got)
	})
	t.Run("pagination limit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"values":["bug"],"isLast":false}`)
		}))
		defer server.Close()
		client, err := New("token", WithBaseURL(server.URL))
		require.NoError(t, err)
		_, err = client.LabelExists(context.Background(), "triaged")
		require.ErrorIs(t, err, forge.ErrPaginationLimit)
	})
}
