package cli

import (
	"bytes"
	"context"
	"errors"
	"testing"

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
	for _, name := range []string{"tracker", "project", "number", "fullsend-dir", "token", "transition", "state", "status", "resolution", "reason", "if-issue-type", "comment"} {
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
	for _, name := range []string{"jira", "github", "gitlab"} {
		t.Run(name, func(t *testing.T) {
			f := &transitionTracker{}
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
