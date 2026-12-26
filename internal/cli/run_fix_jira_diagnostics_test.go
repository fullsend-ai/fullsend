package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
			if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(testJiraTrackerConfig), 0600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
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
			if err := cmd.Execute(); err != nil {
				t.Fatalf("Execute: %v: diagnostics must not turn the fallback into a fatal error", err)
			}
			if got, want := decodedJiraTestJSON(t, stdout.String()), decodedJiraTestJSON(t, `{"status":"unavailable"}`); !reflect.DeepEqual(got, want) {
				t.Errorf("JSON = %v, want %v: stdout must contain exactly one JSON result", got, want)
			}
			if tc.diagnostic == "" {
				if n := len(stderr.String()); n != 0 {
					t.Errorf("len(String) = %d, want 0: an expected missing PR/MR needs no failure warning", n)
				}
			} else {
				if got, part := stderr.String(), tc.diagnostic; !strings.Contains(got, part) {
					t.Errorf("missing %q in %q", part, got)
				}
				if got, part := stderr.String(), "Jira access is disabled"; !strings.Contains(got, part) {
					t.Errorf("missing %q in %q", part, got)
				}
			}
			for _, secret := range []string{"fixture-private-response", "private.example.invalid", "fixture-secret"} {
				if got, part := stdout.String()+stderr.String(), secret; strings.Contains(got, part) {
					t.Errorf("unexpected %q in %q", part, got)
				}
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
	if err != nil {
		t.Fatalf("%v", err)
	}
	if got := origin; got == nil {
		t.Fatalf("origin = %v, want non-nil", got)
	}
	if got, want := origin.Status, "unavailable"; got != want {
		t.Errorf("origin.Status = %v, want %v", got, want)
	}
	if n := len(h.Providers); n != 0 {
		t.Errorf("len(h.Providers) = %d, want 0", n)
	}
	if n := len(plan.all); n != 0 {
		t.Errorf("len(plan.all) = %d, want 0", n)
	}
	if got, part := diagnostics.String(), "client initialization: unexpected failure"; !strings.Contains(got, part) {
		t.Errorf("missing %q in %q", part, got)
	}
	if got, part := diagnostics.String(), "private client configuration"; strings.Contains(got, part) {
		t.Errorf("unexpected %q in %q", part, got)
	}
}

func TestClearFixJiraEnvironmentRemovesInheritedOrigin(t *testing.T) {
	t.Setenv(envJiraOrigin, `{"status":"available","key":"OTHER-1"}`)
	clearFixJiraEnvironment(t)
	_, inherited := os.LookupEnv(envJiraOrigin)
	if inherited {
		t.Errorf("expected inherited to be false")
	}
}
