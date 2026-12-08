package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestLabelExists(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		want      bool
		wantErr   bool
		forbidden bool
	}{
		{"exists", http.StatusOK, `{"name":"Ready For Triage"}`, true, false, false},
		{"missing", http.StatusNotFound, `{"message":"Not Found"}`, false, false, false},
		{"refused", http.StatusForbidden, `{"message":"Resource not accessible by integration"}`, false, true, true},
		{"other error", http.StatusUnprocessableEntity, `{"message":"Validation Failed"}`, false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/repos/org/repo/labels/ready%20for%2Ftriage", r.URL.EscapedPath())
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			got, err := client.LabelExists(context.Background(), "org", "repo", "ready for/triage")
			if tt.wantErr {
				require.ErrorContains(t, err, `get label "ready for/triage"`)
				assert.Equal(t, tt.forbidden, forge.IsForbidden(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCreateLabel(t *testing.T) {
	tests := []struct {
		name string
		def  forge.LabelDefinition
		want map[string]string
	}{
		{"with metadata", forge.LabelDefinition{Name: "do-it", Color: "0e8a16", Description: "Triggers dispatch"},
			map[string]string{"name": "do-it", "color": "0e8a16", "description": "Triggers dispatch"}},
		{"defaults", forge.LabelDefinition{Name: "do-it"},
			map[string]string{"name": "do-it", "color": "ededed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/repos/org/repo/labels", r.URL.Path)
				var body map[string]string
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, tt.want, body)
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"name":"do-it"}`))
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			require.NoError(t, client.CreateLabel(context.Background(), "org", "repo", tt.def))
		})
	}
}

func TestCreateLabel_Errors(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		body          string
		alreadyExists bool
		forbidden     bool
	}{
		{"already exists", http.StatusUnprocessableEntity, `{"message":"Validation Failed","errors":[{"resource":"Label","code":"already_exists","field":"name"}]}`, true, false},
		{"invalid color", http.StatusUnprocessableEntity, `{"message":"Validation Failed","errors":[{"resource":"Label","code":"invalid","field":"color"}]}`, false, false},
		{"refused", http.StatusForbidden, `{"message":"Resource not accessible by integration"}`, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			err := client.CreateLabel(context.Background(), "org", "repo", forge.LabelDefinition{Name: "do-it"})
			require.ErrorContains(t, err, `create label "do-it"`)
			assert.Equal(t, tt.alreadyExists, forge.IsAlreadyExists(err))
			assert.Equal(t, tt.forbidden, forge.IsForbidden(err))
		})
	}
}
