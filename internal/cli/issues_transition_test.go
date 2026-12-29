package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type transitionTracker struct {
	tracker.Client
	project string
	number  int
	opts    tracker.TransitionOptions
	err     error
	result  *tracker.TransitionResult

	// issue, when non-nil, is what GetIssue returns. Otherwise GetIssue
	// reports the issue where it was asked for: a Jira issue in the
	// requested project, or a forge issue whose web URL names the
	// requested repository (GitLab-style when gitlab is set).
	issue  *tracker.Issue
	getErr error
	gitlab bool
	reads  int
}

func (f *transitionTracker) GetIssue(_ context.Context, project string, number int) (*tracker.Issue, error) {
	f.reads++
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.issue != nil {
		return f.issue, nil
	}
	if !strings.Contains(project, "/") {
		return &tracker.Issue{Number: number, ProjectKey: project}, nil
	}
	url := fmt.Sprintf("https://github.com/%s/issues/%d", project, number)
	if f.gitlab {
		url = fmt.Sprintf("https://gitlab.example.com/%s/-/issues/%d", project, number)
	}
	return &tracker.Issue{Number: number, URL: url}, nil
}

func (f *transitionTracker) TransitionIssue(_ context.Context, project string, number int, opts tracker.TransitionOptions) (*tracker.TransitionResult, error) {
	f.project, f.number, f.opts = project, number, opts
	if f.result != nil {
		return f.result, f.err
	}
	return &tracker.TransitionResult{Changed: true, Transition: opts.Name}, f.err
}

func TestIssuesTransitionCommand(t *testing.T) {
	cmd := newIssuesCmd()
	found, _, err := cmd.Find([]string{"transition"})
	require.NoError(t, err)
	assert.Equal(t, "transition", found.Name())
	for _, name := range []string{"tracker", "project", "number", "fullsend-dir", "token", "transition", "state", "status", "resolution", "reason", "if-issue-type", "comment", "connection"} {
		require.NotNil(t, found.Flags().Lookup(name))
	}
	for _, args := range [][]string{{"--number", "1"}, {"--state", "closed"}, {"--number", "1", "unexpected"}} {
		c := newIssuesTransitionCmd()
		c.SetArgs(args)
		require.Error(t, c.Execute())
	}
	for _, value := range []string{"", ",", " , "} {
		cmd = newIssuesTransitionCmd()
		cmd.SetArgs([]string{"--number", "1", "--state", "closed", "--if-issue-type", value})
		require.ErrorContains(t, cmd.Execute(), "--if-issue-type requires")
	}
}

func TestIssuesTransitionCommandForwardsIssueTypes(t *testing.T) {
	f := &transitionTracker{}
	var out bytes.Buffer
	cmd := newIssuesTransitionCmdWithConfig(&issuesTransitionConfig{
		testClient: f, testWriter: &out, testConfigReader: jiraCreateConfig(t, "PROJ"),
	})
	cmd.SetArgs([]string{"--tracker", "jira", "--number", "1", "--state", "closed", "--if-issue-type", "Story, Bug"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, []string{"Story", "Bug"}, f.opts.AllowedIssueTypes)
}

func TestIssuesTransitionCommandForwardsCloseReason(t *testing.T) {
	setIssueSourceEnv(t, "owner/repo", "")
	for _, reason := range []string{"completed", "not-planned", "duplicate"} {
		t.Run(reason, func(t *testing.T) {
			f := &transitionTracker{}
			var out bytes.Buffer
			cmd := newIssuesTransitionCmdWithConfig(&issuesTransitionConfig{testClient: f, testWriter: &out})
			cmd.SetArgs([]string{"--tracker", "github", "--project", "owner/repo", "--number", "7", "--state", "closed", "--reason", reason, "--comment", "Closing"})
			require.NoError(t, cmd.Execute())
			assert.Equal(t, reason, f.opts.CloseReason)
			assert.Equal(t, tracker.Body("Closing"), f.opts.Comment)
		})
	}
}

func TestIssuesTransitionCommandRejectsCloseReasonBeforeWrite(t *testing.T) {
	for _, args := range [][]string{
		{"--state", "closed", "--reason", "wontfix"},
		{"--state", "closed", "--reason", "not planned"},
		{"--state", "started", "--reason", "completed"},
		{"--transition", "Close", "--reason", "duplicate"},
	} {
		t.Run(args[1]+"/"+args[3], func(t *testing.T) {
			f := &transitionTracker{}
			var out bytes.Buffer
			cmd := newIssuesTransitionCmdWithConfig(&issuesTransitionConfig{testClient: f, testWriter: &out})
			cmd.SetArgs(append([]string{"--tracker", "github", "--project", "owner/repo", "--number", "7", "--comment", "Closing"}, args...))
			require.Error(t, cmd.Execute())
			assert.Zero(t, f.number, "the tracker must not be called")
			assert.Empty(t, out.String())
		})
	}
}

func TestRunIssuesTransition(t *testing.T) {
	setIssueSourceEnv(t, "owner/repo", "owner/repo")
	for _, name := range []string{"jira", "github", "gitlab"} {
		t.Run(name, func(t *testing.T) {
			f := &transitionTracker{gitlab: name == "gitlab"}
			var out bytes.Buffer
			cfg := &issuesTransitionConfig{trackerName: name, project: "owner/repo", number: 618, opts: tracker.TransitionOptions{State: "closed"}, comment: "Completed", testClient: f, testWriter: &out}
			if name == "jira" {
				cfg.project = "PROJ"
				cfg.testConfigReader = jiraCreateConfig(t, "PROJ")
			}
			require.NoError(t, runIssuesTransition(context.Background(), cfg))
			assert.Equal(t, cfg.project, f.project)
			assert.Equal(t, 618, f.number)
			assert.Equal(t, tracker.Body("Completed"), f.opts.Comment)
			assert.Contains(t, out.String(), `"changed":true`)
		})
	}
}

func TestRunIssuesTransitionErrors(t *testing.T) {
	setIssueSourceEnv(t, "o/r", "")
	for _, tt := range []struct {
		name   string
		change func(*issuesTransitionConfig)
		want   string
	}{
		{"number", func(c *issuesTransitionConfig) { c.number = 0 }, "positive"},
		{"selectors", func(c *issuesTransitionConfig) { c.opts.Name = "Review" }, "exactly one"},
		{"state", func(c *issuesTransitionConfig) { c.opts.State = "open" }, "unsupported lifecycle"},
		{"tracker", func(c *issuesTransitionConfig) { c.trackerName = "other" }, "unsupported --tracker"},
		{"missing tracker", func(c *issuesTransitionConfig) { c.trackerName = "" }, "--tracker is required"},
		{"project", func(c *issuesTransitionConfig) { c.project = "" }, "--project"},
		{"client config", func(c *issuesTransitionConfig) { c.trackerName = "jira"; c.testClient = nil }, "Jira requires"},
		{"unsupported", func(c *issuesTransitionConfig) { c.testClient = &noTransitionTracker{} }, "not supported"},
		{"backend", func(c *issuesTransitionConfig) { c.testClient = &transitionTracker{err: errors.New("workflow denied")} }, "workflow denied"},
		{"output", func(c *issuesTransitionConfig) { c.testWriter = failingTransitionWriter{} }, "write failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &issuesTransitionConfig{trackerName: "github", project: "o/r", number: 1, opts: tracker.TransitionOptions{State: "closed"}, testClient: &transitionTracker{}, testWriter: &bytes.Buffer{}}
			tt.change(c)
			require.ErrorContains(t, runIssuesTransition(context.Background(), c), tt.want)
		})
	}
}

type noTransitionTracker struct{ tracker.Client }
type failingTransitionWriter struct{}

func (failingTransitionWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestRunIssuesTransitionJSONContract(t *testing.T) {
	zeroLevel, epicLevel := 0, 1
	for _, tt := range []struct {
		name   string
		result tracker.TransitionResult
		want   string
	}{
		{"changed", tracker.TransitionResult{Changed: true, Transition: "Review", Status: "In Review"}, `{"changed":true,"transition":"Review","status":"In Review"}`},
		{"already closed", tracker.TransitionResult{Status: "Closed"}, `{"changed":false,"status":"Closed"}`},
		{"skipped", tracker.TransitionResult{Skipped: true, Reason: "ambiguous", Candidates: []tracker.TransitionCandidate{{Transition: "Review", Status: "Review"}, {Transition: "Code", Status: "Coding"}}, IssueType: "Bug", HierarchyLevel: &zeroLevel}, `{"changed":false,"skipped":true,"reason":"ambiguous","candidates":[{"transition":"Review","status":"Review"},{"transition":"Code","status":"Coding"}],"issue_type":"Bug","hierarchy_level":0}`},
		{"started", tracker.TransitionResult{Changed: true, Transition: "Start", Status: "In Progress", IssueType: "Epic", HierarchyLevel: &epicLevel}, `{"changed":true,"transition":"Start","status":"In Progress","issue_type":"Epic","hierarchy_level":1}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			cfg := &issuesTransitionConfig{trackerName: "jira", project: "PROJ", number: 1, opts: tracker.TransitionOptions{State: "closed"}, testClient: &transitionTracker{result: &tt.result}, testWriter: &out, testConfigReader: jiraCreateConfig(t, "PROJ")}
			require.NoError(t, runIssuesTransition(context.Background(), cfg))
			assert.JSONEq(t, tt.want, out.String())
		})
	}
}

// An ambiguous --state skip prints its JSON, then fails with its own exit code.
// Zero matches stays an ordinary error and a non-ambiguous skip stays a success.
func TestRunIssuesTransitionAmbiguousExitCode(t *testing.T) {
	zeroLevel := 0
	ambiguous := tracker.TransitionResult{
		Skipped:        true,
		Ambiguous:      true,
		Reason:         "2 Jira transitions fit",
		Candidates:     []tracker.TransitionCandidate{{Transition: "Review", Status: "Review"}, {Transition: "Code", Status: "Coding"}},
		IssueType:      "Bug",
		HierarchyLevel: &zeroLevel,
	}
	want := `{"changed":false,"skipped":true,"reason":"2 Jira transitions fit","candidates":[{"transition":"Review","status":"Review"},{"transition":"Code","status":"Coding"}],"issue_type":"Bug","hierarchy_level":0}`
	for _, state := range []string{"started", "closed"} {
		t.Run(state, func(t *testing.T) {
			var out bytes.Buffer
			cfg := &issuesTransitionConfig{trackerName: "jira", project: "PROJ", number: 1, opts: tracker.TransitionOptions{State: state}, testClient: &transitionTracker{result: &ambiguous}, testWriter: &out, testConfigReader: jiraCreateConfig(t, "PROJ")}
			err := runIssuesTransition(context.Background(), cfg)
			require.ErrorContains(t, err, "2 Jira transitions fit")
			var ec interface{ ExitCode() int }
			require.True(t, errors.As(err, &ec))
			assert.Equal(t, TransitionAmbiguousExitCode, ec.ExitCode())
			assert.NotEqual(t, StaleHeadExitCode, ec.ExitCode())
			assert.JSONEq(t, want, out.String(), "the skip JSON is printed before the failure")
		})
	}

	t.Run("output write error takes precedence", func(t *testing.T) {
		cfg := &issuesTransitionConfig{trackerName: "jira", project: "PROJ", number: 1, opts: tracker.TransitionOptions{State: "closed"}, testClient: &transitionTracker{result: &ambiguous}, testWriter: failingTransitionWriter{}, testConfigReader: jiraCreateConfig(t, "PROJ")}
		err := runIssuesTransition(context.Background(), cfg)
		require.ErrorContains(t, err, "write failed")
		var ec interface{ ExitCode() int }
		assert.False(t, errors.As(err, &ec), "a write error must not carry the ambiguity exit code")
	})

	t.Run("zero matching transitions is an ordinary error", func(t *testing.T) {
		var out bytes.Buffer
		cfg := &issuesTransitionConfig{trackerName: "jira", project: "PROJ", number: 1, opts: tracker.TransitionOptions{State: "started"}, testClient: &transitionTracker{err: errors.New("no matching Jira transition")}, testWriter: &out, testConfigReader: jiraCreateConfig(t, "PROJ")}
		err := runIssuesTransition(context.Background(), cfg)
		require.ErrorContains(t, err, "no matching Jira transition")
		var ec interface{ ExitCode() int }
		assert.False(t, errors.As(err, &ec))
		assert.Empty(t, out.String())
	})

	t.Run("a skip that is not ambiguous exits 0", func(t *testing.T) {
		var out bytes.Buffer
		res := tracker.TransitionResult{Skipped: true, Reason: "filtered by issue type"}
		cfg := &issuesTransitionConfig{trackerName: "jira", project: "PROJ", number: 1, opts: tracker.TransitionOptions{State: "closed"}, testClient: &transitionTracker{result: &res}, testWriter: &out, testConfigReader: jiraCreateConfig(t, "PROJ")}
		require.NoError(t, runIssuesTransition(context.Background(), cfg))
		assert.JSONEq(t, `{"changed":false,"skipped":true,"reason":"filtered by issue type"}`, out.String())
	})

	t.Run("already satisfied exits 0", func(t *testing.T) {
		var out bytes.Buffer
		res := tracker.TransitionResult{Status: "In Progress"}
		cfg := &issuesTransitionConfig{trackerName: "jira", project: "PROJ", number: 1, opts: tracker.TransitionOptions{State: "started"}, testClient: &transitionTracker{result: &res}, testWriter: &out, testConfigReader: jiraCreateConfig(t, "PROJ")}
		require.NoError(t, runIssuesTransition(context.Background(), cfg))
		assert.JSONEq(t, `{"changed":false,"status":"In Progress"}`, out.String())
	})
}

func TestRunIssuesTransitionJiraProjectAuthorization(t *testing.T) {
	for _, tt := range []struct {
		name, project string
		allowed       []string
		denied        bool
	}{
		{name: "default"},
		{name: "primary", project: "PROJ"},
		{name: "primary case insensitive", project: "proj"},
		{name: "allowed target", project: "OTHER", allowed: []string{"OTHER"}},
		{name: "allowed case insensitive", project: "other", allowed: []string{"OTHER"}},
		{name: "denied", project: "OTHER", denied: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &transitionTracker{}
			var out bytes.Buffer
			cfg := &issuesTransitionConfig{trackerName: "jira", project: tt.project, number: 1, opts: tracker.TransitionOptions{State: "closed"}, testClient: f, testWriter: &out, testConfigReader: jiraCreateConfig(t, "PROJ", tt.allowed...)}
			err := runIssuesTransition(context.Background(), cfg)
			if tt.denied {
				require.ErrorContains(t, err, "allowed_targets")
				assert.Empty(t, f.project)
				assert.Empty(t, out.String())
				// Authorization must also precede constructing the authenticated client.
				cfg.testClient = nil
				require.ErrorContains(t, runIssuesTransition(context.Background(), cfg), "allowed_targets")
			} else {
				require.NoError(t, err)
				want := tt.project
				if want == "" {
					want = "PROJ"
				}
				assert.Equal(t, want, f.project)
			}
		})
	}
}

// failForgeClient fails the test if a GitHub or GitLab client is built.
func failForgeClient(t *testing.T) func(string, string, string) (tracker.Client, error) {
	return func(string, string, string) (tracker.Client, error) {
		t.Fatal("no client is built for a denied project")
		return nil, nil
	}
}

func TestRunIssuesTransitionForgeAllowedTargets(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "src/group/repo")
	for _, tt := range []struct {
		name, tracker, project, config string
		denied                         bool
	}{
		{"github listed org", trackerGitHub, "acme/widgets", githubConnectionsConfig, false},
		{"github listed repo", trackerGitHub, "other/tools", githubLegacyConfig, false},
		{"github source repository", trackerGitHub, "src/repo", "", false},
		{"gitlab nested group", trackerGitLab, "grp/sub/proj", gitlabConnectionsConfig, false},
		{"gitlab source project", trackerGitLab, "src/group/repo", "", false},
		{"github repo outside allowed targets", trackerGitHub, "evil/widgets", githubConnectionsConfig, true},
		{"github without config", trackerGitHub, "acme/widgets", "", true},
		{"gitlab sibling group sharing a prefix", trackerGitLab, "grp-other/proj", gitlabConnectionsConfig, true},
		{"gitlab legacy project outside groups", trackerGitLab, "platform/other/proj", gitlabLegacyConfig, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &transitionTracker{gitlab: tt.tracker == trackerGitLab}
			var out bytes.Buffer
			cfg := &issuesTransitionConfig{
				trackerName: tt.tracker, project: tt.project, number: 7,
				opts: tracker.TransitionOptions{State: "closed"}, comment: "Done",
				testWriter: &out,
				testForgeClient: func(string, string, string) (tracker.Client, error) {
					return f, nil
				},
			}
			if tt.config != "" {
				cfg.testConfigReader = parseTestConfig(t, tt.config)
			}
			if tt.denied {
				cfg.testForgeClient = failForgeClient(t)
				assertIssueTargetDenied(t, runIssuesTransition(context.Background(), cfg))
				assert.Empty(t, out.String())
				return
			}
			require.NoError(t, runIssuesTransition(context.Background(), cfg))
			assert.Equal(t, tt.project, f.project)
			assert.Equal(t, 7, f.number)
			assert.Equal(t, 1, f.reads, "the issue is read once before the transition")
		})
	}

	t.Run("malformed project is an ordinary error", func(t *testing.T) {
		cfg := &issuesTransitionConfig{
			trackerName: trackerGitHub, project: "a/b/c", number: 7,
			opts: tracker.TransitionOptions{State: "closed"}, testWriter: &bytes.Buffer{},
			testForgeClient: failForgeClient(t),
		}
		err := runIssuesTransition(context.Background(), cfg)
		assertNotIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "must be owner/repo")
	})
}

func TestRunIssuesTransitionConnection(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	conf := "connections:\n  upstream:\n    kind: github\n    base_url: https://github.example.com\n    allowed_targets:\n      orgs: [corp]\n  lab:\n    kind: gitlab\n    allowed_targets:\n      groups: [corp]\n"
	newCfg := func(f *transitionTracker, gotBaseURL *string) *issuesTransitionConfig {
		return &issuesTransitionConfig{
			trackerName: trackerGitHub, project: "corp/app", number: 7, connection: "upstream",
			opts:             tracker.TransitionOptions{State: "closed"},
			testConfigReader: parseTestConfig(t, conf),
			testWriter:       &bytes.Buffer{},
			testForgeClient: func(_, _, baseURL string) (tracker.Client, error) {
				*gotBaseURL = baseURL
				f.issue = &tracker.Issue{Number: 7, URL: "https://github.example.com/corp/app/issues/7"}
				return f, nil
			},
		}
	}

	t.Run("allowed by the named connection", func(t *testing.T) {
		f := &transitionTracker{}
		var gotBaseURL string
		require.NoError(t, runIssuesTransition(context.Background(), newCfg(f, &gotBaseURL)))
		assert.Equal(t, "https://github.example.com", gotBaseURL)
		assert.Equal(t, "corp/app", f.project)
	})

	t.Run("denied by the named connection", func(t *testing.T) {
		var gotBaseURL string
		cfg := newCfg(&transitionTracker{}, &gotBaseURL)
		cfg.project = "acme/app"
		cfg.testForgeClient = failForgeClient(t)
		err := runIssuesTransition(context.Background(), cfg)
		assertIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "connections.upstream.allowed_targets")
	})

	t.Run("kind mismatch is an ordinary error", func(t *testing.T) {
		var gotBaseURL string
		cfg := newCfg(&transitionTracker{}, &gotBaseURL)
		cfg.connection = "lab"
		cfg.testForgeClient = failForgeClient(t)
		err := runIssuesTransition(context.Background(), cfg)
		assertNotIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "does not match --tracker github")
	})

	t.Run("client construction error", func(t *testing.T) {
		var gotBaseURL string
		cfg := newCfg(&transitionTracker{}, &gotBaseURL)
		cfg.testForgeClient = func(string, string, string) (tracker.Client, error) {
			return nil, errors.New("no token")
		}
		err := runIssuesTransition(context.Background(), cfg)
		assertNotIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "no token")
	})
}

// A renamed or transferred repository still answers to its old name. The
// issue's current location must be allowed, and an allowed new location is
// transitioned under its new name and number.
func TestRunIssuesTransitionForgeIssueMoved(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	for _, tt := range []struct {
		name, tracker, config, project, issueURL string
		issueNumber                              int
		wantProject                              string
		wantNumber                               int
	}{
		{name: "github moved to a denied owner", tracker: trackerGitHub, config: githubConnectionsConfig, project: "acme/widgets", issueURL: "https://github.com/evil/widgets/issues/7", issueNumber: 7},
		{name: "gitlab moved to a denied group", tracker: trackerGitLab, config: gitlabConnectionsConfig, project: "grp/proj", issueURL: "https://gitlab.example.com/evil/proj/-/issues/7", issueNumber: 7},
		{name: "response without a URL", tracker: trackerGitHub, config: githubConnectionsConfig, project: "acme/widgets", issueNumber: 7},
		{name: "moved without a number", tracker: trackerGitHub, config: githubConnectionsConfig, project: "acme/widgets", issueURL: "https://github.com/other/tools/issues/9"},
		{name: "github transferred to an allowed repo", tracker: trackerGitHub, config: githubConnectionsConfig, project: "acme/widgets", issueURL: "https://github.com/other/tools/issues/9", issueNumber: 9, wantProject: "other/tools", wantNumber: 9},
		{name: "gitlab renamed within an allowed group", tracker: trackerGitLab, config: gitlabConnectionsConfig, project: "grp/old", issueURL: "https://gitlab.example.com/grp/new/-/issues/7", issueNumber: 7, wantProject: "grp/new", wantNumber: 7},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &transitionTracker{issue: &tracker.Issue{Number: tt.issueNumber, URL: tt.issueURL}}
			var out bytes.Buffer
			cfg := &issuesTransitionConfig{
				trackerName: tt.tracker, project: tt.project, number: 7,
				opts: tracker.TransitionOptions{State: "closed"}, comment: "Done",
				testClient: f, testWriter: &out, testConfigReader: parseTestConfig(t, tt.config),
			}
			err := runIssuesTransition(context.Background(), cfg)
			if tt.wantProject == "" {
				assertIssueTargetDenied(t, err)
				assert.Zero(t, f.number, "the issue must not be transitioned or commented on")
				assert.Empty(t, out.String())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantProject, f.project)
			assert.Equal(t, tt.wantNumber, f.number)
		})
	}
}

// Jira keeps an issue's earlier keys after a move, so the typed project can
// address an issue now in a project that is not allowed.
func TestRunIssuesTransitionJiraCanonicalProject(t *testing.T) {
	for _, tt := range []struct {
		name, projectKey string
		denied           bool
	}{
		{"canonical project allowed", "OPS", false},
		{"canonical project case insensitive", "ops", false},
		{"moved to a denied project", "RESTRICTED", true},
		{"project not reported", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &transitionTracker{issue: &tracker.Issue{Number: 9, ProjectKey: tt.projectKey}}
			var out bytes.Buffer
			cfg := &issuesTransitionConfig{
				trackerName: trackerJira, project: "PROJ", number: 1,
				opts: tracker.TransitionOptions{State: "closed"}, comment: "Done",
				testClient: f, testWriter: &out, testConfigReader: jiraCreateConfig(t, "PROJ", "OPS"),
			}
			err := runIssuesTransition(context.Background(), cfg)
			if tt.denied {
				assertIssueTargetDenied(t, err)
				assert.Zero(t, f.number, "the issue must not be transitioned or commented on")
				assert.Empty(t, out.String())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "PROJ", f.project, "Jira resolves the typed key to the moved issue")
			assert.Equal(t, 1, f.number)
		})
	}
}

func TestRunIssuesTransitionTrackerRefusal(t *testing.T) {
	setIssueSourceEnv(t, "o/r", "")
	refused := fmt.Errorf("api: 403: %w", forge.ErrForbidden)
	for _, tt := range []struct {
		name, tracker string
		getErr, err   error
		denied        bool
		wantMsg       string
	}{
		{name: "github read refused", tracker: trackerGitHub, getErr: refused, denied: true, wantMsg: "GitHub refused to transition o/r#1"},
		{name: "github transition refused", tracker: trackerGitHub, err: refused, denied: true, wantMsg: "GitHub refused to transition o/r#1"},
		{name: "jira read refused", tracker: trackerJira, getErr: refused, denied: true, wantMsg: "Jira refused to transition PROJ-1"},
		{name: "jira transition refused", tracker: trackerJira, err: refused, denied: true, wantMsg: "Jira refused to transition PROJ-1"},
		{name: "not found", tracker: trackerGitHub, getErr: forge.ErrNotFound},
		{name: "unauthorized", tracker: trackerGitHub, err: errors.New("api: 401: bad credentials")},
		{name: "server error", tracker: trackerJira, err: errors.New("api: 502")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &transitionTracker{getErr: tt.getErr, err: tt.err}
			cfg := &issuesTransitionConfig{
				trackerName: tt.tracker, project: "o/r", number: 1,
				opts:       tracker.TransitionOptions{State: "closed"},
				testClient: f, testWriter: &bytes.Buffer{},
			}
			if tt.tracker == trackerJira {
				cfg.project = "PROJ"
				cfg.testConfigReader = jiraCreateConfig(t, "PROJ")
			}
			err := runIssuesTransition(context.Background(), cfg)
			if tt.denied {
				assertIssueTargetDenied(t, err)
				assert.ErrorIs(t, err, forge.ErrForbidden, "the tracker error stays in the chain")
				assert.Contains(t, err.Error(), tt.wantMsg)
				return
			}
			assertNotIssueTargetDenied(t, err)
		})
	}
}

// GitHub answers a pull request number with a /pull/ URL. The repository is
// authorized first; an allowed one then reaches the existing pull-request
// refusal (exit 1), and a denied one is a target denial (exit 12).
func TestRunIssuesTransitionGitHubPullRequestNumber(t *testing.T) {
	setIssueSourceEnv(t, "src/repo", "")
	newCfg := func(project string) (*issuesTransitionConfig, *forge.FakeClient) {
		fc := forge.NewFakeClient()
		fc.OpenIssues = map[string][]forge.Issue{
			project: {{Number: 7, URL: "https://github.com/" + project + "/pull/7", IsPullRequest: true, State: "open"}},
		}
		return &issuesTransitionConfig{
			trackerName: trackerGitHub, project: project, number: 7,
			opts:             tracker.TransitionOptions{State: "closed"},
			testClient:       tracker.NewForgeClient(fc),
			testWriter:       &bytes.Buffer{},
			testConfigReader: parseTestConfig(t, githubConnectionsConfig),
		}, fc
	}

	t.Run("allowed repository reaches the pull request refusal", func(t *testing.T) {
		cfg, fc := newCfg("acme/widgets")
		err := runIssuesTransition(context.Background(), cfg)
		require.Error(t, err)
		assertNotIssueTargetDenied(t, err)
		assert.Contains(t, err.Error(), "is a pull request, not an issue")
		assert.Empty(t, fc.ClosedIssues)
	})

	t.Run("denied repository is refused first", func(t *testing.T) {
		cfg, fc := newCfg("evil/widgets")
		assertIssueTargetDenied(t, runIssuesTransition(context.Background(), cfg))
		assert.Empty(t, fc.ClosedIssues)
	})
}

// The connection is selected before the default project is resolved, so a
// connection error is not masked by a missing project.
func TestRunIssuesTransitionConnectionBeforeProject(t *testing.T) {
	setIssueSourceEnv(t, "", "")
	conf := "connections:\n  upstream:\n    kind: github\n    allowed_targets:\n      orgs: [corp]\n"
	cfg := &issuesTransitionConfig{
		trackerName: trackerJira, number: 1, connection: "upstream",
		opts:             tracker.TransitionOptions{State: "closed"},
		testConfigReader: parseTestConfig(t, conf),
		testWriter:       &bytes.Buffer{},
		testClient:       &transitionTracker{},
	}
	err := runIssuesTransition(context.Background(), cfg)
	require.Error(t, err)
	assertNotIssueTargetDenied(t, err)
	assert.Contains(t, err.Error(), `--connection "upstream" has kind "github"`)
	assert.NotContains(t, err.Error(), "no default Jira project")
}

// Options the tracker cannot apply fail before the issue is read.
func TestRunIssuesTransitionUnsupportedOptionsBeforeRead(t *testing.T) {
	setIssueSourceEnv(t, "o/r", "o/r")
	fc := forge.NewFakeClient()
	fc.Errors = map[string]error{"GetIssue": assert.AnError}
	cfg := &issuesTransitionConfig{
		trackerName: trackerGitHub, project: "o/r", number: 1,
		opts:       tracker.TransitionOptions{State: "started"},
		testClient: tracker.NewForgeClient(fc), testWriter: &bytes.Buffer{},
	}
	err := runIssuesTransition(context.Background(), cfg)
	require.ErrorIs(t, err, tracker.ErrNotSupported)
	assert.NotErrorIs(t, err, assert.AnError, "the issue must not be read")
}
