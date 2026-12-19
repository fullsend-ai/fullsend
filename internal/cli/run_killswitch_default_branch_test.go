package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge"
	gh "github.com/fullsend-ai/fullsend/internal/forge/github"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

const (
	defaultBranchTestRepo = "org/my-repo"
	defaultBranchTestSHA  = "0123456789abcdef0123456789abcdef01234567"
	defaultBranchJobToken = "ghs_job_token"
	killSwitchActiveText  = "kill switch active; set kill_switch: false in config.yaml to resume"
	defaultBranchOverlay  = ".fullsend/config.yaml"
	defaultBranchBase     = ".fullsend/config.base.yaml"
)

// defaultBranchAPI is a fake GitHub REST API for org/my-repo, whose default
// branch is main at defaultBranchTestSHA. files maps a repository path to
// its content on that branch; any other path answers 404. Contents are
// served only at defaultBranchTestSHA, so a read that is not pinned to the
// commit the branch ref resolved to finds nothing.
type defaultBranchAPI struct {
	files           map[string]string
	repoStatus      int  // when set, the repository lookup answers this status
	noDefaultBranch bool // the repository reports an empty default_branch
	refStatus       int  // when set, the branch ref lookup answers this status
	refRateLimited  bool // the branch ref lookup answers an exhausted primary rate limit that resets in an hour
	fileStatus      int  // when set, every contents read answers this status

	mu       sync.Mutex
	requests []string
	auth     []string
	accept   []string // Accept header of each contents read
}

func (a *defaultBranchAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.requests = append(a.requests, r.Method+" "+r.URL.RequestURI())
	a.auth = append(a.auth, r.Header.Get("Authorization"))
	a.mu.Unlock()

	reply := func(status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	const notFound = `{"message":"Not Found"}`
	prefix := "/repos/" + defaultBranchTestRepo
	switch {
	case r.Method != http.MethodGet:
		reply(http.StatusMethodNotAllowed, `{"message":"read only"}`)
	case r.URL.Path == prefix:
		if a.repoStatus != 0 {
			reply(a.repoStatus, notFound)
			return
		}
		branch := "main"
		if a.noDefaultBranch {
			branch = ""
		}
		reply(http.StatusOK, `{"name":"my-repo","full_name":"org/my-repo","default_branch":"`+branch+`","private":true}`)
	case r.URL.Path == prefix+"/git/ref/heads/main":
		switch {
		case a.refRateLimited:
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			reply(http.StatusForbidden, `{"message":"API rate limit exceeded for installation ID 1."}`)
		case a.refStatus != 0:
			reply(a.refStatus, notFound)
		default:
			reply(http.StatusOK, `{"ref":"refs/heads/main","object":{"sha":"`+defaultBranchTestSHA+`","type":"commit"}}`)
		}
	case strings.HasPrefix(r.URL.Path, prefix+"/contents/"):
		a.mu.Lock()
		a.accept = append(a.accept, r.Header.Get("Accept"))
		a.mu.Unlock()
		if a.fileStatus != 0 {
			reply(a.fileStatus, `{"message":"Resource not accessible by integration"}`)
			return
		}
		content, ok := a.files[strings.TrimPrefix(r.URL.Path, prefix+"/contents/")]
		if !ok || r.URL.Query().Get("ref") != defaultBranchTestSHA {
			reply(http.StatusNotFound, notFound)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.github.raw")
		_, _ = io.WriteString(w, content)
	default:
		reply(http.StatusNotFound, notFound)
	}
}

func (a *defaultBranchAPI) requestCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.requests)
}

// defaultBranchFixture serves api to the run through the resolveFlags
// client factory and sets the environment of a shipped GitHub agent job:
// the workflow's repository and its job token, on github.com.
type defaultBranchFixture struct {
	api *defaultBranchAPI
	url string

	mu     sync.Mutex
	tokens []string // the tokens the client factory was called with
}

func newDefaultBranchFixture(t *testing.T, api *defaultBranchAPI) *defaultBranchFixture {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	t.Setenv("GITHUB_REPOSITORY", defaultBranchTestRepo)
	t.Setenv("GH_TOKEN", defaultBranchJobToken)
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITHUB_SERVER_URL", "")
	t.Setenv("GITHUB_API_URL", "")
	return &defaultBranchFixture{api: api, url: srv.URL}
}

func (f *defaultBranchFixture) client(token string) forge.Client {
	f.mu.Lock()
	f.tokens = append(f.tokens, token)
	f.mu.Unlock()
	return gh.New(token).WithBaseURL(f.url)
}

func (f *defaultBranchFixture) clientCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tokens...)
}

// run runs the code agent with --check-default-branch-kill-switch set to
// check, the way a shipped GitHub agent job runs it when check is true.
func (f *defaultBranchFixture) run(t *testing.T, ctx context.Context, dir, forgeFlag string, check bool, sOpts statusOpts, out io.Writer) error {
	t.Helper()
	return runAgent(ctx, "code", dir, "", t.TempDir(), "", nil, false, "", forgeFlag, "",
		resolveFlags{maxDepth: 10, maxResources: 50, checkDefaultBranchKillSwitch: check, defaultBranchClient: f.client},
		sOpts, ui.New(out), false, runOverrideFlags{})
}

// TestRunAgent_DefaultBranchKillSwitch covers #10393: a run whose checkout
// has the switch off still stops when the switch is on on the default
// branch, which is read as config.yaml over config.base.yaml, either file
// alone included. Only kill_switch is read there: a key this CLI cannot
// parse elsewhere in the file does not stop the run. A switch that is off on
// the default branch lets the run go on to the sandbox (the fake openshell
// fails it there).
func TestRunAgent_DefaultBranchKillSwitch(t *testing.T) {
	const agents = "agents:\n  - harness/code.yaml\n"
	for _, tt := range []struct {
		name     string
		files    map[string]string
		wantStop bool
	}{
		{name: "on in config.yaml alone", files: map[string]string{
			defaultBranchOverlay: agents + "kill_switch: true\n",
		}, wantStop: true},
		{name: "unset in config.yaml alone", files: map[string]string{
			defaultBranchOverlay: agents,
		}},
		{name: "on in config.base.yaml alone", files: map[string]string{
			defaultBranchBase: agents + "kill_switch: true\n",
		}, wantStop: true},
		{name: "off in config.base.yaml alone", files: map[string]string{
			defaultBranchBase: agents + "kill_switch: false\n",
		}},
		{name: "on in config.base.yaml under a config.yaml that leaves it unset", files: map[string]string{
			defaultBranchOverlay: agents,
			defaultBranchBase:    "kill_switch: true\n",
		}, wantStop: true},
		{name: "off in config.yaml over on in config.base.yaml", files: map[string]string{
			defaultBranchOverlay: agents + "kill_switch: false\n",
			defaultBranchBase:    "kill_switch: true\n",
		}},
		{name: "on at the end of a config.yaml over 2 MiB", files: map[string]string{
			defaultBranchOverlay: agents + strings.Repeat("# padding\n", 250_000) + "kill_switch: true\n",
		}, wantStop: true},
		{name: "on next to a key this CLI rejects", files: map[string]string{
			defaultBranchOverlay: agents + "tracker: jira\nkill_switch: true\n",
		}, wantStop: true},
		{name: "off next to a key this CLI rejects", files: map[string]string{
			defaultBranchOverlay: agents + "tracker: jira\nkill_switch: false\n",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			useFakeOpenshell(t)
			fc, _ := stubConfigErrStatus(t, nil)
			api := &defaultBranchAPI{files: tt.files}
			f := newDefaultBranchFixture(t, api)
			dir := writeKillSwitchFixture(t, "", "")

			var buf bytes.Buffer
			err := f.run(t, context.Background(), dir, repos.ForgeGitHub, true, configErrStatusOpts, &buf)
			require.Error(t, err)
			assert.Equal(t, []string{defaultBranchJobToken}, f.clientCalls(), "the read uses the job's GitHub token")
			for _, auth := range api.auth {
				assert.Equal(t, "Bearer "+defaultBranchJobToken, auth)
			}
			for _, accept := range api.accept {
				assert.Equal(t, "application/vnd.github.raw", accept, "config files are read with the raw media type")
			}
			if !tt.wantStop {
				assert.Contains(t, err.Error(), "openshell")
				assert.Contains(t, buf.String(), "Loading harness")
				for _, comment := range fc.IssueComments["org/my-repo/42"] {
					assert.NotContains(t, comment.Body, "kill switch", "a switch that is off stops nothing")
				}
				return
			}
			assert.Equal(t, killSwitchActiveText, err.Error())
			assert.NotErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
			assert.Contains(t, buf.String(), "Kill switch is active")
			assert.NotContains(t, buf.String(), "Loading harness", "the run stops before harness resolution")
			comments := fc.IssueComments["org/my-repo/42"]
			require.Len(t, comments, 1, "output: %s", buf.String())
			assert.Contains(t, comments[0].Body, "Failure")
			assert.Contains(t, comments[0].Body, killSwitchActiveText)
		})
	}
}

// TestRunAgent_DefaultBranchKillSwitchUnreadable covers the failed-read
// policy recorded on #10393: when the switch cannot be read from the
// default branch, the run stops before harness resolution with an error
// that is not the active-switch error, and posts it as a failure status
// comment unless the run itself was cancelled. A read that cannot be sent
// to the right GitHub instance is not sent at all.
func TestRunAgent_DefaultBranchKillSwitchUnreadable(t *testing.T) {
	const agents = "agents:\n  - harness/code.yaml\n"
	present := map[string]string{defaultBranchOverlay: agents}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tt := range []struct {
		name          string
		api           *defaultBranchAPI
		env           map[string]string
		noGHAuth      bool // `gh auth token` has no token either
		ctx           context.Context
		wantInError   []string
		wantNoClient  bool // the run stops before it builds a client
		wantNoFileIO  bool // the run stops before it reads a config file
		wantNoComment bool // a cancelled run posts no failure comment
	}{
		{name: "GITHUB_REPOSITORY unset", env: map[string]string{"GITHUB_REPOSITORY": ""},
			wantInError: []string{"GITHUB_REPOSITORY"}, wantNoClient: true},
		{name: "GITHUB_REPOSITORY without an owner", env: map[string]string{"GITHUB_REPOSITORY": "my-repo"},
			wantInError: []string{"GITHUB_REPOSITORY"}, wantNoClient: true},
		{name: "GITHUB_REPOSITORY with an empty repository name", env: map[string]string{"GITHUB_REPOSITORY": "org/"},
			wantInError: []string{"GITHUB_REPOSITORY"}, wantNoClient: true},
		{name: "GITHUB_REPOSITORY with an empty owner", env: map[string]string{"GITHUB_REPOSITORY": "/my-repo"},
			wantInError: []string{"GITHUB_REPOSITORY"}, wantNoClient: true},
		{name: "no GitHub token", env: map[string]string{"GH_TOKEN": "", "GITHUB_TOKEN": ""}, noGHAuth: true,
			wantInError: []string{"token"}, wantNoClient: true},
		{name: "http GITHUB_SERVER_URL", env: map[string]string{"GITHUB_SERVER_URL": "http://ghes.example.com"},
			wantInError: []string{"GITHUB_SERVER_URL"}, wantNoClient: true},
		{name: "GITHUB_SERVER_URL with a path", env: map[string]string{"GITHUB_SERVER_URL": "https://ghes.example.com/x"},
			wantInError: []string{"GITHUB_SERVER_URL"}, wantNoClient: true},
		{name: "GHES without GITHUB_API_URL", env: map[string]string{"GITHUB_SERVER_URL": "https://ghes.example.com"},
			wantInError: []string{"GITHUB_SERVER_URL"}, wantNoClient: true},
		{name: "GHES with another instance's GITHUB_API_URL", env: map[string]string{
			"GITHUB_SERVER_URL": "https://ghes.example.com",
			"GITHUB_API_URL":    "https://api.github.com",
		}, wantInError: []string{"GITHUB_SERVER_URL"}, wantNoClient: true},
		{name: "repository lookup fails", api: &defaultBranchAPI{files: present, repoStatus: http.StatusNotFound},
			wantNoFileIO: true},
		{name: "no default branch", api: &defaultBranchAPI{files: present, noDefaultBranch: true},
			wantNoFileIO: true},
		{name: "branch ref not readable (token without contents read)", api: &defaultBranchAPI{files: present, refStatus: http.StatusNotFound},
			wantNoFileIO: true},
		{name: "config file read forbidden", api: &defaultBranchAPI{files: present, fileStatus: http.StatusForbidden}},
		{name: "malformed config.yaml", api: &defaultBranchAPI{files: map[string]string{defaultBranchOverlay: "kill_switch: [\n"}},
			wantInError: []string{"config.yaml"}},
		{name: "malformed config.base.yaml under a config.yaml that turns the switch off", api: &defaultBranchAPI{files: map[string]string{
			defaultBranchOverlay: agents + "kill_switch: false\n",
			defaultBranchBase:    "kill_switch: [\n",
		}}, wantInError: []string{"config.base.yaml"}},
		{name: "kill_switch is not a boolean", api: &defaultBranchAPI{files: map[string]string{defaultBranchOverlay: "kill_switch: maybe\n"}},
			wantInError: []string{"config.yaml"}},
		{name: "config.yaml is not a mapping (a symlink's link text)", api: &defaultBranchAPI{files: map[string]string{defaultBranchOverlay: "../cfg/config.yaml"}},
			wantInError: []string{"config.yaml"}},
		{name: "no fullsend config on the default branch", api: &defaultBranchAPI{},
			wantInError: []string{defaultBranchOverlay, defaultBranchBase, "main", defaultBranchTestSHA, "symlink"}},
		{name: "run context already cancelled", api: &defaultBranchAPI{files: present}, ctx: cancelled, wantNoComment: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			useFakeOpenshell(t)
			fc, _ := stubConfigErrStatus(t, nil)
			api := tt.api
			if api == nil {
				api = &defaultBranchAPI{files: present}
			}
			f := newDefaultBranchFixture(t, api)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if tt.noGHAuth {
				orig := ghAuthTokenFn
				t.Cleanup(func() { ghAuthTokenFn = orig })
				ghAuthTokenFn = func() ([]byte, error) { return nil, errors.New("gh: not logged in") }
			}
			ctx := tt.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			dir := writeKillSwitchFixture(t, "", "")

			var buf bytes.Buffer
			err := f.run(t, ctx, dir, repos.ForgeGitHub, true, configErrStatusOpts, &buf)
			require.Error(t, err)
			require.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
			assert.NotEqual(t, killSwitchActiveText, err.Error(), "a failed read is reported apart from an active switch")
			assert.Contains(t, err.Error(), "default branch")
			for _, want := range tt.wantInError {
				assert.Contains(t, err.Error(), want)
			}
			if tt.wantNoClient {
				assert.Empty(t, f.clientCalls(), "no client is built")
				assert.Zero(t, api.requestCount(), "no request is sent")
			}
			if tt.wantNoFileIO {
				assert.Empty(t, api.accept, "no config file is read")
			}
			assert.NotContains(t, buf.String(), "Loading harness", "the run stops before harness resolution")
			comments := fc.IssueComments["org/my-repo/42"]
			if tt.wantNoComment {
				assert.Empty(t, comments, "output: %s", buf.String())
				return
			}
			require.Len(t, comments, 1, "output: %s", buf.String())
			assert.Contains(t, comments[0].Body, "Failure")
			assert.Contains(t, comments[0].Body, "default branch")
		})
	}
}

// TestRunAgent_DefaultBranchKillSwitchRateLimited checks that an exhausted
// GitHub rate limit stops the run as a failed read at once, instead of
// holding the job until the limit resets an hour later.
func TestRunAgent_DefaultBranchKillSwitchRateLimited(t *testing.T) {
	useFakeOpenshell(t)
	api := &defaultBranchAPI{files: map[string]string{defaultBranchOverlay: "kill_switch: false\n"}, refRateLimited: true}
	f := newDefaultBranchFixture(t, api)
	dir := writeKillSwitchFixture(t, "", "")

	done := make(chan error, 1)
	go func() {
		done <- f.run(t, context.Background(), dir, repos.ForgeGitHub, true, statusOpts{}, io.Discard)
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.ErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	case <-time.After(30 * time.Second):
		t.Fatal("the run is still waiting for the rate limit to reset")
	}
}

// TestRunAgent_DefaultBranchKillSwitchNeedsTheFlag checks that only a run
// with --check-default-branch-kill-switch reads the default branch, even in
// GitHub Actions: custom workflows and local runs that do not pass it make
// no request and run as before.
func TestRunAgent_DefaultBranchKillSwitchNeedsTheFlag(t *testing.T) {
	useFakeOpenshell(t)
	api := &defaultBranchAPI{files: map[string]string{defaultBranchOverlay: "kill_switch: true\n"}}
	f := newDefaultBranchFixture(t, api)
	t.Setenv("GITHUB_ACTIONS", "true")
	dir := writeKillSwitchFixture(t, "", "")

	var buf bytes.Buffer
	err := f.run(t, context.Background(), dir, repos.ForgeGitHub, false, statusOpts{}, &buf)
	require.Error(t, err) // later, outside the kill switch check
	assert.NotErrorIs(t, err, errDefaultBranchKillSwitchUnreadable)
	assert.NotEqual(t, killSwitchActiveText, err.Error())
	assert.Contains(t, buf.String(), "Loading harness", "the run goes past the kill switch check")
	assert.Empty(t, f.clientCalls())
	assert.Zero(t, api.requestCount(), "no default-branch read without the flag")
}

// TestRunAgent_DefaultBranchKillSwitchCheckoutStopsFirst checks that a
// switch that is on in the run's checkout stops the run with no request to
// GitHub, and that the default branch cannot turn it off.
func TestRunAgent_DefaultBranchKillSwitchCheckoutStopsFirst(t *testing.T) {
	useFakeOpenshell(t)
	api := &defaultBranchAPI{files: map[string]string{defaultBranchOverlay: "kill_switch: false\n"}}
	f := newDefaultBranchFixture(t, api)
	dir := writeKillSwitchFixture(t, "kill_switch: true\n", "")

	err := f.run(t, context.Background(), dir, repos.ForgeGitHub, true, statusOpts{}, io.Discard)
	require.Error(t, err)
	assert.Equal(t, killSwitchActiveText, err.Error())
	assert.Empty(t, f.clientCalls())
	assert.Zero(t, api.requestCount())
}

// TestRunAgent_DefaultBranchKillSwitchGitHubInstances checks that the read
// goes ahead on github.com and on a GitHub Enterprise Server or GHE.com
// instance whose API URL belongs to it.
func TestRunAgent_DefaultBranchKillSwitchGitHubInstances(t *testing.T) {
	for _, tt := range []struct {
		name, serverURL, apiURL string
	}{
		{name: "GITHUB_SERVER_URL unset"},
		{name: "github.com", serverURL: "https://github.com", apiURL: "https://api.github.com"},
		{name: "GitHub Enterprise Server", serverURL: "https://ghes.example.com", apiURL: "https://ghes.example.com/api/v3"},
		{name: "GHE.com", serverURL: "https://octo.ghe.com", apiURL: "https://api.octo.ghe.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			useFakeOpenshell(t)
			api := &defaultBranchAPI{files: map[string]string{defaultBranchOverlay: "kill_switch: true\n"}}
			f := newDefaultBranchFixture(t, api)
			t.Setenv("GITHUB_SERVER_URL", tt.serverURL)
			t.Setenv("GITHUB_API_URL", tt.apiURL)
			dir := writeKillSwitchFixture(t, "", "")

			err := f.run(t, context.Background(), dir, repos.ForgeGitHub, true, statusOpts{}, io.Discard)
			require.Error(t, err)
			assert.Equal(t, killSwitchActiveText, err.Error())
			assert.Equal(t, []string{defaultBranchJobToken}, f.clientCalls())
		})
	}
}

// TestRunAgent_DefaultBranchKillSwitchNeedsGitHub checks that the flag is
// refused on a run whose forge is not GitHub, before any request.
func TestRunAgent_DefaultBranchKillSwitchNeedsGitHub(t *testing.T) {
	useFakeOpenshell(t)
	api := &defaultBranchAPI{files: map[string]string{defaultBranchOverlay: "kill_switch: false\n"}}
	f := newDefaultBranchFixture(t, api)
	dir := writeKillSwitchFixture(t, "", "")

	var buf bytes.Buffer
	err := f.run(t, context.Background(), dir, repos.ForgeGitLab, true, statusOpts{}, &buf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--check-default-branch-kill-switch")
	assert.NotContains(t, buf.String(), "Loading harness", "the run stops before harness resolution")
	assert.Empty(t, f.clientCalls())
	assert.Zero(t, api.requestCount())
}

// TestRunCommand_DefaultBranchKillSwitchRejectsOffline checks that the
// default-branch read, which needs the network, cannot be combined with
// --offline.
func TestRunCommand_DefaultBranchKillSwitchRejectsOffline(t *testing.T) {
	cmd := newRunCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"code", "--target-repo", t.TempDir(), "--offline", "--check-default-branch-kill-switch"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "offline")
	assert.Contains(t, err.Error(), "check-default-branch-kill-switch")
	assert.Contains(t, err.Error(), "none of the others can be")
}
