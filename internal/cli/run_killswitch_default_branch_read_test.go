package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// TestRunAgent_DefaultBranchKillSwitchReadFailureRedacted: the failed-read
// detail is posted on the issue or PR, where Actions log masking does not
// apply, so it gets the redaction a config load failure gets. A runner
// secret quoted in the error does not reach the comment.
func TestRunAgent_DefaultBranchKillSwitchReadFailureRedacted(t *testing.T) {
	const secret = "jira-value-123456"
	useFakeOpenshell(t)
	fc, _ := stubConfigErrStatus(t, nil)
	f := newDefaultBranchFixture(t, &defaultBranchAPI{})
	t.Setenv("GITHUB_REPOSITORY", "org-"+secret) // not owner/repo, so the error quotes it
	t.Setenv(runnerSecretsFileEnv, "")
	t.Setenv(runnerSecretsEnv, `{"JIRA_API_TOKEN":"`+secret+`"}`)
	dir := writeKillSwitchFixture(t, "", "")

	var buf bytes.Buffer
	err := f.run(t, context.Background(), dir, repos.ForgeGitHub, true, configErrStatusOpts, &buf)
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	comments := fc.IssueComments["org/my-repo/42"]
	require.Len(t, comments, 1, "output: %s", buf.String())
	assert.Contains(t, comments[0].Body, "GITHUB_REPOSITORY")
	assert.NotContains(t, comments[0].Body, secret)
}

// TestReadDefaultBranchKillSwitch_NeedsWholeFileReads: a forge client that
// cannot read a file in full fails the read. Falling back to
// GetFileContentAtRef would read a config.yaml over 1 MiB on GitHub as
// empty, and so the switch as off.
func TestReadDefaultBranchKillSwitch_NeedsWholeFileReads(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", defaultBranchTestRepo)
	t.Setenv("GITHUB_SERVER_URL", "")
	t.Setenv("GITHUB_API_URL", "")

	active, err := readDefaultBranchKillSwitch(context.Background(), defaultBranchJobToken,
		func(string) forge.Client { return forge.NewFakeClient() })
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.Contains(t, err.Error(), "cannot read a file in full")
	assert.False(t, active)
}

// TestReadDefaultBranchKillSwitch_BranchNameNeedsEscaping: git allows "#"
// and "%" in a branch name, so the read looks up a default branch named
// that way by its own name and reads the switch on it. defaultBranchAPI
// always names the default branch main, so its main ref is not served here.
func TestReadDefaultBranchKillSwitch_BranchNameNeedsEscaping(t *testing.T) {
	for _, branch := range []string{"feature/#123", "fix/100%", "rel%41x"} {
		t.Run(branch, func(t *testing.T) {
			api := &defaultBranchAPI{files: map[string]string{defaultBranchOverlay: "kill_switch: true\n"}}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/" + defaultBranchTestRepo:
					_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": branch})
				case "/repos/" + defaultBranchTestRepo + "/git/ref/heads/" + branch:
					_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]string{"sha": defaultBranchTestSHA, "type": "commit"}})
				case "/repos/" + defaultBranchTestRepo + "/git/ref/heads/main":
					http.NotFound(w, r)
				default:
					api.ServeHTTP(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("GITHUB_REPOSITORY", defaultBranchTestRepo)
			t.Setenv("GITHUB_SERVER_URL", "")
			t.Setenv("GITHUB_API_URL", "")

			active, err := readDefaultBranchKillSwitch(context.Background(), defaultBranchJobToken,
				func(token string) forge.Client { return gh.New(token).WithBaseURL(srv.URL) })
			require.NoError(t, err)
			assert.True(t, active)
		})
	}
}

// TestRunAgent_DefaultBranchKillSwitchReadFailurePostsJiraStatus: a
// Jira-sourced run whose default-branch read fails posts the failure on the
// Jira work item, as the active-switch stop does
// (TestRunAgent_KillSwitchPostsJiraStatus), and nothing on GitHub.
func TestRunAgent_DefaultBranchKillSwitchReadFailurePostsJiraStatus(t *testing.T) {
	useFakeOpenshell(t)
	unsetWorkItemEnv(t)
	fc, mintCalls := stubConfigErrStatus(t, nil)
	for _, key := range []string{jira.TokenEnvVar, jira.EmailEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar, "JIRA_TOKEN"} {
		t.Setenv(key, "")
	}
	t.Setenv(jira.TokenEnvVar, "test-token")

	var (
		mu     sync.Mutex
		writes []string
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_edge/tenant_info":
			_, _ = io.WriteString(w, `{"cloudId":"`+testJiraCloudID+`"}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"comments":[],"total":0,"maxResults":100,"startAt":0}`)
		default:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			writes = append(writes, r.Method+" "+r.URL.Path+" "+string(body))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"10001"}`)
		}
	}))
	t.Cleanup(srv.Close)
	useJiraScopedTestClient(t, srv)

	api := &defaultBranchAPI{} // neither config file on the default branch
	f := newDefaultBranchFixture(t, api)
	dir := writeKillSwitchFixture(t, "tracker:\n  jira:\n    base_url: "+srv.URL+"\n    api_url: "+srv.URL+"\n    project: PROJ\n", "")
	writeDispatchPayload(t, dir, jiraCodeDispatchPayload)

	var buf bytes.Buffer
	err := f.run(t, context.Background(), dir, repos.ForgeGitHub, true, configErrStatusOpts, &buf)
	require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.NotZero(t, api.requestCount(), "the default branch is read")
	assert.Zero(t, *mintCalls, "a Jira-sourced run posts its status to Jira, not to GitHub")
	assert.Empty(t, fc.IssueComments)

	mu.Lock()
	got := append([]string(nil), writes...)
	mu.Unlock()
	var terminal []string
	for _, w := range got {
		if strings.Contains(w, `"terminal":true`) {
			terminal = append(terminal, w)
		}
	}
	require.Len(t, terminal, 1, "Jira writes: %v", got)
	assert.Contains(t, terminal[0], "/rest/api/3/issue/PROJ-1/comment")
	// The Jira body splits the text after the underscore, so the reason is
	// matched in two parts.
	assert.Contains(t, terminal[0], "Failure (could not read kill_")
	assert.Contains(t, terminal[0], "switch from the default branch: neither .fullsend/config.yaml")
}

// TestReadDefaultBranchKillSwitch_OneFileUnreadable: a config file whose read
// fails other than with 404 (a 403, or a 502 the client's retries do not
// clear) fails the whole read, even when the other file can be read. Taking
// the file as absent would read the switch as off here, though it is on in
// that file.
func TestReadDefaultBranchKillSwitch_OneFileUnreadable(t *testing.T) {
	const agents = "agents:\n  - harness/code.yaml\n"
	for _, tt := range []struct {
		name              string
		unreadable, other string
		status            int
	}{
		{name: "403 on config.yaml", unreadable: defaultBranchOverlay, other: defaultBranchBase, status: http.StatusForbidden},
		{name: "403 on config.base.yaml", unreadable: defaultBranchBase, other: defaultBranchOverlay, status: http.StatusForbidden},
		{name: "502 on config.yaml after retries", unreadable: defaultBranchOverlay, other: defaultBranchBase, status: http.StatusBadGateway},
		{name: "502 on config.base.yaml after retries", unreadable: defaultBranchBase, other: defaultBranchOverlay, status: http.StatusBadGateway},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := &defaultBranchAPI{files: map[string]string{
				tt.unreadable: "kill_switch: true\n",
				tt.other:      agents,
			}}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/repos/"+defaultBranchTestRepo+"/contents/"+tt.unreadable {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, `{"message":"`+http.StatusText(tt.status)+`"}`)
					return
				}
				api.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			t.Setenv("GITHUB_REPOSITORY", defaultBranchTestRepo)
			t.Setenv("GITHUB_SERVER_URL", "")
			t.Setenv("GITHUB_API_URL", "")

			// noWaitAfter skips the client's backoff between retries.
			active, err := readDefaultBranchKillSwitch(context.Background(), defaultBranchJobToken,
				func(token string) forge.Client { return gh.New(token).WithBaseURL(srv.URL).WithAfterFunc(noWaitAfter) })
			require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
			assert.Contains(t, err.Error(), "read "+tt.unreadable)
			assert.False(t, active)
		})
	}
}
