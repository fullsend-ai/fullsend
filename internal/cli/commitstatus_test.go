package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

func TestCommitStatusCommand(t *testing.T) {
	var got forge.CommitStatus
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "/repos/o/r/statuses/"+reviewTestHead, r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(201)
	}))
	defer srv.Close()
	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GH_TOKEN", "test-token")
	run := func(extra ...string) error {
		cmd := newCommitStatusCmd()
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.SetArgs(append([]string{"set", "--repo", "o/r", "--sha", reviewTestHead, "--context", "ci/report", "--state", "pending", "--description", "running", "--target-url", "https://example.test/job"}, extra...))
		return cmd.Execute()
	}
	for flag, value := range map[string]string{"--repo": "o/../r", "--sha": "main", "--context": " ", "--state": "skipped", "--description": strings.Repeat("y", 141), "--target-url": "https://foo:bar@example.test"} {
		require.ErrorContains(t, run(flag, value), flag)
	}
	require.Empty(t, got)
	require.NoError(t, run())
	assert.Equal(t, forge.CommitStatus{Context: "ci/report", State: "pending", Description: "running", TargetURL: "https://example.test/job"}, got)
}
