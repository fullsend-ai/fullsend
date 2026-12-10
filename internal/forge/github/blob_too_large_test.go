package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateBlobFromFile_TooLargeIsActionable(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		message    string
		actionable bool
	}{
		{name: "422 too large", status: http.StatusUnprocessableEntity, message: "Sorry, your input was too large to process", actionable: true},
		{name: "413", status: http.StatusRequestEntityTooLarge, message: "Request Entity Too Large", actionable: true},
		{name: "other 422", status: http.StatusUnprocessableEntity, message: "Validation Failed", actionable: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := []byte{0x1f, 0x8b, 0x08, 0x00, 0xff}
			binPath := filepath.Join(t.TempDir(), "fullsend.gz")
			require.NoError(t, os.WriteFile(binPath, content, 0o644))

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/repos/org/repo/git/blobs" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.WriteHeader(tt.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": tt.message})
			}))
			defer srv.Close()

			client := newTestClient(t, srv)
			_, err := client.createBlobFromFile(context.Background(), "org", "repo", binPath)
			require.Error(t, err)

			var apiErr *APIError
			require.True(t, errors.As(err, &apiErr), "the API error must stay inspectable")
			assert.Equal(t, tt.status, apiErr.StatusCode)
			if tt.actionable {
				assert.Contains(t, err.Error(), "the file is 5 bytes")
				assert.Contains(t, err.Error(), "blob API request size limit")
				assert.Contains(t, err.Error(), "issues/10287")
			} else {
				assert.NotContains(t, err.Error(), "blob API request size limit")
			}
		})
	}
}

func TestIsBlobTooLargeError(t *testing.T) {
	assert.True(t, isBlobTooLargeError(&APIError{StatusCode: http.StatusUnprocessableEntity, Message: "Sorry, your input was too large to process"}))
	assert.True(t, isBlobTooLargeError(&APIError{StatusCode: http.StatusRequestEntityTooLarge}))
	assert.False(t, isBlobTooLargeError(&APIError{StatusCode: http.StatusUnprocessableEntity, Message: "Validation Failed"}))
	assert.False(t, isBlobTooLargeError(&APIError{StatusCode: http.StatusBadRequest, Message: "too large"}))
}
