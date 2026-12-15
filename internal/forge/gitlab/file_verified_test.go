package gitlab

import (
	"context"
	"crypto/sha1" //nolint:gosec // git blob IDs
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

const verifiedTestCommit = "0123456789abcdef0123456789abcdef01234567"

func gitBlobSHA1(data []byte) string {
	h := sha1.New() //nolint:gosec // git blob IDs
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func gitBlobSHA256(data []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// verifiedFileBody is a well-formed Repository Files API response for
// content at path.
func verifiedFileBody(path string, content []byte) map[string]any {
	sum := sha256.Sum256(content)
	return map[string]any{
		"file_name":      path[strings.LastIndex(path, "/")+1:],
		"file_path":      path,
		"size":           len(content),
		"encoding":       "base64",
		"content":        base64.StdEncoding.EncodeToString(content),
		"content_sha256": hex.EncodeToString(sum[:]),
		"ref":            verifiedTestCommit,
		"blob_id":        gitBlobSHA1(content),
		"commit_id":      verifiedTestCommit,
		"last_commit_id": verifiedTestCommit,
	}
}

func TestGetFileContentAtRefVerified_OK(t *testing.T) {
	client, mux := setupTest(t)
	content := []byte("agents: []\n")
	var escaped string
	mux.HandleFunc("/api/v4/projects/group%2Fproject/repository/files/.fullsend%2Fconfig.yaml", func(w http.ResponseWriter, r *http.Request) {
		escaped = r.URL.EscapedPath()
		assert.Equal(t, verifiedTestCommit, r.URL.Query().Get("ref"))
		_ = json.NewEncoder(w).Encode(verifiedFileBody(".fullsend/config.yaml", content))
	})

	f, err := client.GetFileContentAtRefVerified(context.Background(), "group", "project", ".fullsend/config.yaml", verifiedTestCommit, 1<<20)
	require.NoError(t, err)
	assert.Equal(t, content, f.Content)
	assert.Equal(t, verifiedTestCommit, f.CommitID)
	assert.Equal(t, gitBlobSHA1(content), f.BlobID)
	assert.Contains(t, escaped, ".fullsend%2Fconfig.yaml")
}

func TestGetFileContentAtRefVerified_SHA256BlobID(t *testing.T) {
	client, mux := setupTest(t)
	content := []byte("kill_switch: true\n")
	mux.HandleFunc("/api/v4/projects/group%2Fproject/repository/files/config.yaml", func(w http.ResponseWriter, _ *http.Request) {
		body := verifiedFileBody("config.yaml", content)
		body["blob_id"] = gitBlobSHA256(content)
		_ = json.NewEncoder(w).Encode(body)
	})
	f, err := client.GetFileContentAtRefVerified(context.Background(), "group", "project", "config.yaml", verifiedTestCommit, 1<<20)
	require.NoError(t, err)
	assert.Equal(t, content, f.Content)
}

func TestGetFileContentAtRefVerified_Rejects(t *testing.T) {
	content := []byte("agents: []\n")
	tests := []struct {
		name     string
		status   int
		raw      string
		mutate   func(map[string]any)
		maxBytes int64
		wantErr  string
		notFound bool
	}{
		{name: "not found", status: http.StatusNotFound, raw: `{"message":"404 File Not Found"}`, wantErr: "404", notFound: true},
		{name: "unauthorized", status: http.StatusUnauthorized, raw: `{"message":"401 Unauthorized"}`, wantErr: "401"},
		{name: "forbidden", status: http.StatusForbidden, raw: `{"message":"403 Forbidden"}`, wantErr: "403"},
		{name: "server error", status: http.StatusInternalServerError, raw: `oops`, wantErr: "500"},
		{name: "html 200", status: http.StatusOK, raw: `<html><body>sign in</body></html>`, wantErr: "not a Repository Files API JSON object"},
		{name: "text encoding", mutate: func(b map[string]any) { b["encoding"] = "text"; b["content"] = string(content) }, wantErr: "unsupported encoding"},
		{name: "missing encoding", mutate: func(b map[string]any) { delete(b, "encoding") }, wantErr: "unsupported encoding"},
		{name: "wrong file path", mutate: func(b map[string]any) { b["file_path"] = "other.yaml" }, wantErr: "file_path"},
		{name: "bad base64", mutate: func(b map[string]any) { b["content"] = "!!!" }, wantErr: "decode base64"},
		{name: "sha256 mismatch", mutate: func(b map[string]any) { b["content_sha256"] = strings.Repeat("0", 64) }, wantErr: "content_sha256"},
		{name: "sha256 missing", mutate: func(b map[string]any) { delete(b, "content_sha256") }, wantErr: "content_sha256"},
		{name: "blob mismatch", mutate: func(b map[string]any) { b["blob_id"] = strings.Repeat("0", 40) }, wantErr: "blob_id"},
		{name: "blob missing", mutate: func(b map[string]any) { delete(b, "blob_id") }, wantErr: "blob_id"},
		{name: "blob not hex", mutate: func(b map[string]any) { b["blob_id"] = strings.Repeat("z", 40) }, wantErr: "blob_id"},
		{name: "size mismatch", mutate: func(b map[string]any) { b["size"] = 3 }, wantErr: "response size"},
		{name: "declared size over cap", maxBytes: 4, wantErr: "exceeds the 4-byte limit"},
		{name: "response over cap", maxBytes: 4, mutate: func(b map[string]any) { b["pad"] = strings.Repeat("x", 32<<10) }, wantErr: "response exceeds"},
		{name: "content over cap", maxBytes: 4, mutate: func(b map[string]any) { b["size"] = 2 }, wantErr: "content exceeds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, mux := setupTest(t)
			mux.HandleFunc("/api/v4/projects/group%2Fproject/repository/files/config.yaml", func(w http.ResponseWriter, _ *http.Request) {
				if tt.raw != "" {
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.raw))
					return
				}
				body := verifiedFileBody("config.yaml", content)
				if tt.mutate != nil {
					tt.mutate(body)
				}
				_ = json.NewEncoder(w).Encode(body)
			})
			maxBytes := tt.maxBytes
			if maxBytes == 0 {
				maxBytes = 1 << 20
			}
			_, err := client.GetFileContentAtRefVerified(context.Background(), "group", "project", "config.yaml", verifiedTestCommit, maxBytes)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, tt.notFound, isNotFound(err))
		})
	}
}

func isNotFound(err error) bool { return err != nil && errors.Is(err, forge.ErrNotFound) }

func TestGetFileContentAtRefVerified_NonPositiveCap(t *testing.T) {
	client, _ := setupTest(t)
	_, err := client.GetFileContentAtRefVerified(context.Background(), "group", "project", "config.yaml", verifiedTestCommit, 0)
	require.ErrorContains(t, err, "maxBytes must be positive")
}
