package gitlab

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestLabelExists(t *testing.T) {
	tests := []struct {
		name   string
		labels []map[string]any
		want   bool
	}{
		{"exact match", []map[string]any{{"name": "bug-fix"}, {"name": "bug"}}, true},
		{"substring matches only", []map[string]any{{"name": "bug-fix"}, {"name": "Bug"}}, false},
		{"none", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, mux := setupTest(t)
			mux.HandleFunc("/api/v4/projects/grp%2Fsub%2Fproj/labels", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "bug", r.URL.Query().Get("search"))
				assert.Equal(t, "true", r.URL.Query().Get("include_ancestor_groups"))
				assert.Equal(t, "1", r.URL.Query().Get("page"))
				labels := tt.labels
				if labels == nil {
					labels = []map[string]any{}
				}
				writeJSON(t, w, http.StatusOK, labels)
			})
			got, err := client.LabelExists(context.Background(), "grp/sub", "proj", "bug")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestLabelExists_Paginates(t *testing.T) {
	client, mux := setupTest(t)
	var pages []string
	mux.HandleFunc("/api/v4/projects/o%2Fr/labels", func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		labels := make([]map[string]any, 0, 100)
		if page == "1" {
			for i := range 100 {
				labels = append(labels, map[string]any{"name": fmt.Sprintf("bug-%d", i)})
			}
		} else {
			labels = append(labels, map[string]any{"name": "bug"})
		}
		writeJSON(t, w, http.StatusOK, labels)
	})
	got, err := client.LabelExists(context.Background(), "o", "r", "bug")
	require.NoError(t, err)
	assert.True(t, got)
	assert.Equal(t, []string{"1", "2"}, pages)
}

func TestLabelExists_PaginationLimit(t *testing.T) {
	client, mux := setupTest(t)
	mux.HandleFunc("/api/v4/projects/o%2Fr/labels", func(w http.ResponseWriter, r *http.Request) {
		labels := make([]map[string]any, 0, 100)
		for i := range 100 {
			labels = append(labels, map[string]any{"name": fmt.Sprintf("bug-%d", i)})
		}
		writeJSON(t, w, http.StatusOK, labels)
	})
	_, err := client.LabelExists(context.Background(), "o", "r", "bug")
	require.ErrorIs(t, err, forge.ErrPaginationLimit)
}

func TestLabelExists_Errors(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/o%2Fr/labels", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, http.StatusForbidden, map[string]string{"message": "403 Forbidden"})
		})
		_, err := client.LabelExists(context.Background(), "o", "r", "bug")
		require.ErrorContains(t, err, `search labels for "bug"`)
		assert.True(t, forge.IsForbidden(err))
	})
	t.Run("bad json", func(t *testing.T) {
		client, mux := setupTest(t)
		mux.HandleFunc("/api/v4/projects/o%2Fr/labels", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"not":"a list"}`))
		})
		_, err := client.LabelExists(context.Background(), "o", "r", "bug")
		require.ErrorContains(t, err, `decode labels for "bug"`)
	})
}

func TestCreateLabel(t *testing.T) {
	tests := []struct {
		name string
		def  forge.LabelDefinition
		want map[string]string
	}{
		{"with metadata", forge.LabelDefinition{Name: "do-it", Color: "0e8a16", Description: "Triggers dispatch"},
			map[string]string{"name": "do-it", "color": "#0e8a16", "description": "Triggers dispatch"}},
		{"defaults", forge.LabelDefinition{Name: "do-it"},
			map[string]string{"name": "do-it", "color": "#ededed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, mux := setupTest(t)
			mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/labels", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				var body map[string]string
				readJSONBody(t, r, &body)
				assert.Equal(t, tt.want, body)
				writeJSON(t, w, http.StatusCreated, map[string]any{"id": 1, "name": "do-it"})
			})
			require.NoError(t, client.CreateLabel(context.Background(), "myorg", "myrepo", tt.def))
		})
	}
}

func TestCreateLabel_Errors(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		alreadyExists bool
		forbidden     bool
	}{
		{"already exists", http.StatusConflict, true, false},
		{"refused", http.StatusForbidden, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, mux := setupTest(t)
			mux.HandleFunc("/api/v4/projects/myorg%2Fmyrepo/labels", func(w http.ResponseWriter, r *http.Request) {
				writeJSON(t, w, tt.status, map[string]string{"message": "nope"})
			})
			err := client.CreateLabel(context.Background(), "myorg", "myrepo", forge.LabelDefinition{Name: "do-it"})
			require.ErrorContains(t, err, `create label "do-it"`)
			assert.Equal(t, tt.alreadyExists, forge.IsAlreadyExists(err))
			assert.Equal(t, tt.forbidden, forge.IsForbidden(err))
		})
	}
}
