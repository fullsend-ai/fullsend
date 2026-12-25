package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const mrTestMarker = "<!-- fullsend-retro -->"

// mrNoteServer is a GitLab API stand-in that records every request and
// serves the authenticated user and the notes of one project's issues and
// merge requests.
type mrNoteServer struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []string            // "METHOD escaped-path"
	notes    map[string][]string // "issues/N" or "merge_requests/N" -> JSON notes
	posted   map[string][]string // same keys -> posted bodies
}

// newMRNoteServer starts the server for project, sets the GitLab token
// and points FULLSEND_GITLAB_URL at it, so the instance is a self-managed
// host on a non-default port. project is the runner's source project on
// that instance (CI_PROJECT_PATH and CI_SERVER_URL), which post-comment's
// allowed_targets check always admits. Reading an issue or merge request
// reports its web URL in project.
func newMRNoteServer(t *testing.T, project string) *mrNoteServer {
	t.Helper()
	clearForgeURLEnv(t)
	t.Setenv("GITLAB_TOKEN", "glpat-test-token")
	s := &mrNoteServer{notes: map[string][]string{}, posted: map[string][]string{}}
	prefix := "/api/v4/projects/" + strings.ReplaceAll(project, "/", "%2F") + "/"
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests = append(s.requests, r.Method+" "+path)
		if path == "/api/v4/user" {
			fmt.Fprint(w, `{"username":"bot"}`)
			return
		}
		rest, ok := strings.CutPrefix(path, prefix)
		key, isNotes := strings.CutSuffix(rest, "/notes")
		if ok && !isNotes && r.Method == http.MethodGet && (strings.HasPrefix(rest, "issues/") || strings.HasPrefix(rest, "merge_requests/")) {
			kind, iid, _ := strings.Cut(rest, "/")
			fmt.Fprintf(w, `{"iid":%s,"web_url":%q}`, iid, s.srv.URL+"/"+project+"/-/"+kind+"/"+iid)
			return
		}
		if !ok || !isNotes {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, "["+strings.Join(s.notes[key], ",")+"]")
		case http.MethodPost:
			var req struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			s.posted[key] = append(s.posted[key], req.Body)
			w.WriteHeader(http.StatusCreated)
			out, _ := json.Marshal(map[string]any{"id": 100, "body": req.Body, "author": map[string]string{"username": "bot"}})
			_, _ = w.Write(out)
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(s.srv.Close)
	t.Setenv("FULLSEND_GITLAB_URL", s.srv.URL)
	t.Setenv("CI_PROJECT_PATH", project)
	t.Setenv("CI_SERVER_URL", s.srv.URL)
	return s
}

// addNote stores an existing note by author on key.
func (s *mrNoteServer) addNote(key, author, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, _ := json.Marshal(map[string]any{"id": len(s.notes[key]) + 1, "body": body, "author": map[string]string{"username": author}})
	s.notes[key] = append(s.notes[key], string(out))
}

func (s *mrNoteServer) postedTo(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.posted[key]...)
}

func (s *mrNoteServer) allPosted() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]string{}
	for k, v := range s.posted {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func (s *mrNoteServer) requestLog() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func mrPostCommentCfg() *issuesPostCommentConfig {
	return &issuesPostCommentConfig{
		marker:      mrTestMarker,
		testPrinter: ui.New(io.Discard),
		testBody:    "retro summary",
	}
}

func TestRunIssuesPostComment_MergeRequestTargets(t *testing.T) {
	const project = "grp/sub/team/proj"
	tests := []struct {
		name string
		cfg  func(srvURL string) *issuesPostCommentConfig
	}{
		{
			name: "self-managed merge request URL with a port and nested groups",
			cfg: func(srvURL string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.fromURL = srvURL + "/" + project + "/-/merge_requests/9"
				return c
			},
		},
		{
			name: "merge request URL with agreeing explicit flags",
			cfg: func(srvURL string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.fromURL = srvURL + "/" + project + "/-/merge_requests/9#note_3"
				c.trackerName, c.project, c.number, c.mergeRequest = trackerGitLab, project, 9, true
				return c
			},
		},
		{
			name: "explicit project and IID with --merge-request",
			cfg: func(string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.trackerName, c.project, c.number, c.mergeRequest = trackerGitLab, project, 9, true
				return c
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newMRNoteServer(t, project)
			require.NoError(t, runIssuesPostComment(context.Background(), tt.cfg(s.srv.URL)))
			assert.Equal(t, map[string][]string{"merge_requests/9": {mrTestMarker + "\nretro summary"}}, s.allPosted(),
				"one MR note, never an issue comment")
			for _, req := range s.requestLog() {
				assert.NotContains(t, req, "/issues/")
			}
		})
	}
}

func TestRunIssuesPostComment_ExplicitNumberStaysIssue(t *testing.T) {
	const project = "grp/proj"
	s := newMRNoteServer(t, project)
	cfg := mrPostCommentCfg()
	cfg.trackerName, cfg.project, cfg.number = trackerGitLab, project, 9
	require.NoError(t, runIssuesPostComment(context.Background(), cfg))
	assert.Equal(t, map[string][]string{"issues/9": {mrTestMarker + "\nretro summary"}}, s.allPosted(),
		"without --merge-request the same IID addresses the issue")
}

func TestRunIssuesPostComment_MergeRequestOnlyIfExists(t *testing.T) {
	const project = "grp/proj"
	tests := []struct {
		name     string
		notes    map[string]string // author -> body on merge_requests/9
		issue    bool              // also a matching bot note on issues/9
		wantPost bool
	}{
		{name: "no earlier note posts nothing"},
		{name: "earlier own marked note posts", notes: map[string]string{"bot": mrTestMarker + "\nfindings"}, wantPost: true},
		{name: "marked note by someone else is ignored", notes: map[string]string{"mallory": mrTestMarker + "\nplanted"}},
		{name: "marked note on the issue with the same IID is ignored", issue: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newMRNoteServer(t, project)
			for author, body := range tt.notes {
				s.addNote("merge_requests/9", author, body)
			}
			if tt.issue {
				s.addNote("issues/9", "bot", mrTestMarker+"\nissue findings")
			}
			cfg := mrPostCommentCfg()
			cfg.fromURL = s.srv.URL + "/" + project + "/-/merge_requests/9"
			cfg.onlyIfExists = true
			require.NoError(t, runIssuesPostComment(context.Background(), cfg))
			if tt.wantPost {
				assert.Len(t, s.postedTo("merge_requests/9"), 1)
			} else {
				assert.Empty(t, s.postedTo("merge_requests/9"))
			}
			assert.Empty(t, s.postedTo("issues/9"))
			assert.NotContains(t, s.requestLog(), "GET /api/v4/projects/grp%2Fproj/issues/9/notes")
		})
	}
}

func TestRunIssuesPostComment_MergeRequestDryRun(t *testing.T) {
	s := newMRNoteServer(t, "grp/proj")
	cfg := mrPostCommentCfg()
	cfg.fromURL = s.srv.URL + "/grp/proj/-/merge_requests/9"
	cfg.dryRun = true
	require.NoError(t, runIssuesPostComment(context.Background(), cfg))
	assert.Empty(t, s.requestLog(), "dry run sends nothing")
}

func TestRunIssuesPostComment_GitLabComMergeRequestURL(t *testing.T) {
	clearForgeURLEnv(t)
	t.Setenv("GITLAB_TOKEN", "glpat-test-token")
	t.Setenv("CI_PROJECT_PATH", "grp/sub/proj")
	t.Setenv("CI_SERVER_URL", "https://gitlab.com")
	cfg := mrPostCommentCfg()
	cfg.fromURL = "https://gitlab.com/grp/sub/proj/-/merge_requests/4"
	// A dry run without --only-if-exists builds the merge request client
	// and stops before any request.
	cfg.dryRun = true
	require.NoError(t, runIssuesPostComment(context.Background(), cfg))
}

func TestRunIssuesPostComment_MergeRequestInvalidTargets(t *testing.T) {
	tests := []struct {
		name   string
		cfg    func(srvURL string) *issuesPostCommentConfig
		want   string
		denied bool
	}{
		{
			name: "--merge-request with a GitLab issue URL",
			cfg: func(srvURL string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.fromURL, c.mergeRequest = srvURL+"/grp/proj/-/issues/9", true
				return c
			},
			want: "--merge-request contradicts --from-url, which names a GitLab issue",
		},
		{
			name: "--merge-request with a GitHub pull request URL",
			cfg: func(string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.fromURL, c.mergeRequest = "https://github.com/acme/widgets/pull/9", true
				return c
			},
			want: "which names a GitHub pull request",
		},
		{
			name: "merge request URL with a contradicting --number",
			cfg: func(srvURL string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.fromURL, c.number = srvURL+"/grp/proj/-/merge_requests/9", 8
				return c
			},
			want: "--number 8 contradicts --from-url",
		},
		{
			name: "merge request URL with a contradicting --project",
			cfg: func(srvURL string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.fromURL, c.project = srvURL+"/grp/proj/-/merge_requests/9", "grp/other"
				return c
			},
			want: `--project "grp/other" contradicts --from-url`,
		},
		{
			name: "merge request URL with --tracker github",
			cfg: func(srvURL string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.fromURL, c.trackerName = srvURL+"/grp/proj/-/merge_requests/9", trackerGitHub
				return c
			},
			want: "--tracker github contradicts --from-url",
		},
		{
			name: "merge request URL on another port of the configured host",
			cfg: func(srvURL string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.fromURL = strings.Replace(srvURL, "127.0.0.1:", "127.0.0.1:1", 1) + "/grp/proj/-/merge_requests/9"
				return c
			},
			want:   "is not on the configured GitLab instance",
			denied: true,
		},
		{
			name: "gitlab.com merge request URL while the client uses a self-managed host",
			cfg: func(string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.fromURL = "https://gitlab.com/grp/proj/-/merge_requests/9"
				return c
			},
			want:   "is not on the configured GitLab instance",
			denied: true,
		},
		{
			name: "--merge-request without a full project path",
			cfg: func(string) *issuesPostCommentConfig {
				c := mrPostCommentCfg()
				c.trackerName, c.project, c.number, c.mergeRequest = trackerGitLab, "proj", 9, true
				return c
			},
			want: "must be a full project path",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newMRNoteServer(t, "grp/proj")
			err := runIssuesPostComment(context.Background(), tt.cfg(s.srv.URL))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			if tt.denied {
				assertIssueTargetDenied(t, err)
			}
			assert.Empty(t, s.requestLog(), "nothing is sent for an invalid target")
		})
	}
}

func TestRunIssuesPostComment_MergeRequestWithoutToken(t *testing.T) {
	s := newMRNoteServer(t, "grp/proj")
	t.Setenv("GITLAB_TOKEN", "")
	cfg := mrPostCommentCfg()
	cfg.fromURL = s.srv.URL + "/grp/proj/-/merge_requests/9"
	err := runIssuesPostComment(context.Background(), cfg)
	require.ErrorIs(t, err, errGitLabTokenMissing)
	assert.Empty(t, s.requestLog())
}

func TestRunIssuesPostComment_MergeRequestOtherTrackers(t *testing.T) {
	t.Run("github", func(t *testing.T) {
		clearForgeURLEnv(t)
		fc := forge.NewFakeClient()
		fc.AuthenticatedUser = "bot"
		tc := tracker.NewForgeClient(fc)
		cfg := mrPostCommentCfg()
		cfg.trackerName, cfg.project, cfg.number, cfg.mergeRequest = trackerGitHub, "acme/widgets", 9, true
		cfg.testClient = tc
		err := runIssuesPostComment(context.Background(), cfg)
		assertIssueOperationUnsupported(t, err)
		assert.Contains(t, err.Error(), "--merge-request requires --tracker gitlab, got github")
		comments, listErr := tc.ListComments(context.Background(), "acme/widgets", 9)
		require.NoError(t, listErr)
		assert.Empty(t, comments)
	})
	t.Run("jira", func(t *testing.T) {
		tc, fake, err := tracker.NewFakeJiraClientWithFake("https://acme.atlassian.net")
		require.NoError(t, err)
		cfg := mrPostCommentCfg()
		cfg.trackerName, cfg.project, cfg.number, cfg.mergeRequest = trackerJira, "PROJ", 5, true
		cfg.testClient = tc
		cfg.testConfigReader = parseTestConfig(t, jiraConnectionsConfig)
		err = runIssuesPostComment(context.Background(), cfg)
		assertIssueOperationUnsupported(t, err)
		assert.Contains(t, err.Error(), "got jira")
		assert.Empty(t, fake.Comments)
	})
}

func TestIssuesCmds_MergeRequestFlagOnlyOnPostComment(t *testing.T) {
	pc := newIssuesPostCommentCmd()
	require.NotNil(t, pc.Flags().Lookup("merge-request"))
	assert.Contains(t, pc.Long, "--merge-request posts a note on the GitLab merge request")
	assert.Contains(t, pc.Long, "merge_requests/N) is\naccepted")
	for _, c := range newIssuesCmd().Commands() {
		if c.Name() == "post-comment" {
			continue
		}
		assert.Nil(t, c.Flags().Lookup("merge-request"), c.Name())
		assert.NotContains(t, c.Long, "merge_requests/N) is\naccepted", c.Name())
	}
}
