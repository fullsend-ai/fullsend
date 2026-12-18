package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	forgegithub "github.com/fullsend-ai/fullsend/internal/forge/github"
	forgegitlab "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/harness"
	"github.com/fullsend-ai/fullsend/internal/resolve"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestResolveFixJiraFailureDiagnosticsPreserveJSON(t *testing.T) {
	const privateDetail = "fixture-private-response https://private.example.invalid/?token=fixture-secret"
	for _, tc := range []struct {
		name, diagnostic string
		clientError      bool
		err              error
	}{
		{"client initialization", "client initialization: unexpected failure", true, errors.New(privateDetail)},
		{"client not found is unexpected", "client initialization: unexpected failure", true, forge.ErrNotFound},
		{"GitHub missing PR", "", false, &forgegithub.APIError{StatusCode: http.StatusNotFound, Message: privateDetail}},
		{"GitLab missing MR", "", false, &forgegitlab.APIError{StatusCode: http.StatusNotFound, Message: privateDetail}},
		{"rate limited", "forge lookup: transient failure", false, &forgegithub.APIError{StatusCode: http.StatusTooManyRequests, Message: privateDetail}},
		{"server failure", "forge lookup: transient failure", false, &forgegitlab.APIError{StatusCode: http.StatusServiceUnavailable, Message: privateDetail}},
		{"forbidden", "forge lookup: unexpected failure", false, &forgegithub.APIError{StatusCode: http.StatusForbidden, Message: privateDetail}},
		{"unknown failure", "forge lookup: unexpected failure", false, errors.New(privateDetail)},
		{"canceled", "forge lookup: request canceled", false, fmt.Errorf("%s: %w", privateDetail, context.Canceled)},
		{"deadline", "forge lookup: request timed out", false, fmt.Errorf("%s: %w", privateDetail, context.DeadlineExceeded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(testJiraTrackerConfig), 0600))
			client := fixOriginClient(fixOriginBody)
			client.Errors = map[string]error{"GetPullRequestInfo": tc.err}
			cmd := newResolveFixJiraOriginCmd(func(string, string, string) (forge.Client, error) {
				if tc.clientError {
					return nil, tc.err
				}
				return client, nil
			})
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs([]string{"--repo", "org/repo", "--pr", "42", "--fullsend-dir", dir})
			require.NoError(t, cmd.Execute(), "diagnostics must not turn the fallback into a fatal error")
			assert.JSONEq(t, `{"status":"unavailable"}`, stdout.String(), "stdout must contain exactly one JSON result")
			if tc.diagnostic == "" {
				assert.Empty(t, stderr.String(), "an expected missing PR/MR needs no failure warning")
			} else {
				assert.Contains(t, stderr.String(), tc.diagnostic)
				assert.Contains(t, stderr.String(), "Jira access is disabled")
			}
			for _, secret := range []string{"fixture-private-response", "private.example.invalid", "fixture-secret"} {
				assert.NotContains(t, stdout.String()+stderr.String(), secret)
			}
		})
	}
}

func TestGateFixJiraClientFailureReportsAndRemovesProvider(t *testing.T) {
	var diagnostics bytes.Buffer
	h := &harness.Harness{Providers: []string{"jira"}}
	resolved := &resolve.ResolveResult{}
	origin, plan, err := gateFixJiraProvider(context.Background(), "fix", "github", t.TempDir(), 42, false, h, resolved,
		jiraTracking(testJiraSite, ""), jiraEnv(map[string]string{"REPO_FULL_NAME": "org/repo"}),
		func() (forge.Client, error) { return nil, errors.New("private client configuration") }, ui.New(&diagnostics))
	require.NoError(t, err)
	require.NotNil(t, origin)
	assert.Equal(t, "unavailable", origin.Status)
	assert.Empty(t, h.Providers)
	assert.Empty(t, plan.all)
	assert.Contains(t, diagnostics.String(), "client initialization: unexpected failure")
	assert.NotContains(t, diagnostics.String(), "private client configuration")
}

func TestClearFixJiraEnvironmentRemovesInheritedOrigin(t *testing.T) {
	t.Setenv(envJiraOrigin, `{"status":"available","key":"OTHER-1"}`)
	clearFixJiraEnvironment(t)
	_, inherited := os.LookupEnv(envJiraOrigin)
	assert.False(t, inherited)
}
