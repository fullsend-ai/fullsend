package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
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
