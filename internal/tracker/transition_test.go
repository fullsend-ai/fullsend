package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type transitionJira struct {
	*FakeJiraClient
	transitions       []jira.Transition
	listErr, applyErr error
	calls             int
	key, id, comment  string
	fields            map[string]any
	defaultRes        *jira.Resolution
	resErr            error
	resCalls          int
	commentErr        error
}

func (f *transitionJira) CreateComment(ctx context.Context, key, body string) (*jira.Comment, error) {
	if f.commentErr != nil {
		return nil, f.commentErr
	}
	return f.FakeJiraClient.CreateComment(ctx, key, body)
}

func (f *transitionJira) DefaultResolution(context.Context) (*jira.Resolution, error) {
	f.resCalls++
	return f.defaultRes, f.resErr
}

func (f *transitionJira) ListTransitions(context.Context, string) ([]jira.Transition, error) {
	return f.transitions, f.listErr
}
func (f *transitionJira) ApplyTransition(_ context.Context, key string, tr jira.Transition, fields map[string]any, comment string) error {
	f.calls++
	f.key, f.id, f.fields, f.comment = key, tr.ID, fields, comment
	return f.applyErr
}

func TestJiraTransition(t *testing.T) {
	review := jira.Transition{ID: "21", Name: "Review", To: jira.Status{Name: "In Review"}}
	close := jira.Transition{ID: "31", Name: "Close", To: jira.Status{Name: "Done", StatusCategory: jira.StatusCategory{Key: "done"}}}
	for _, tt := range []struct {
		name              string
		opts              TransitionOptions
		transitions       []jira.Transition
		listErr, applyErr error
		wantErr           string
	}{
		{name: "named", opts: TransitionOptions{Name: "Review", Comment: "**Ready**"}, transitions: []jira.Transition{review, close}},
		{name: "status", opts: TransitionOptions{Status: "In Review"}, transitions: []jira.Transition{review}},
		{name: "semantic close", opts: TransitionOptions{State: "closed"}, transitions: []jira.Transition{review, close}},
		{name: "missing", opts: TransitionOptions{Name: "Review"}, wantErr: "no matching"},
		{name: "case sensitive", opts: TransitionOptions{Name: "review"}, transitions: []jira.Transition{review}, wantErr: "no matching"},
		{name: "ambiguous", opts: TransitionOptions{Name: "Review"}, transitions: []jira.Transition{review, review}, wantErr: "ambiguous"},
		{name: "no id", opts: TransitionOptions{Name: "Review"}, transitions: []jira.Transition{{Name: "Review"}}, wantErr: "no ID"},
		{name: "list error", opts: TransitionOptions{Name: "Review"}, listErr: forge.ErrNotFound, wantErr: "not found"},
		{name: "apply error", opts: TransitionOptions{Name: "Review"}, transitions: []jira.Transition{review}, applyErr: errors.New("permission denied"), wantErr: "permission denied"},
		{name: "required field", opts: TransitionOptions{Name: "Review"}, transitions: []jira.Transition{{ID: "21", Name: "Review", Fields: map[string]jira.TransitionField{"customfield_123": {Required: true}}}}},
		{name: "invalid selectors", opts: TransitionOptions{Name: "Review", State: "closed"}, wantErr: "exactly one"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &transitionJira{FakeJiraClient: &FakeJiraClient{Issues: map[string]*jira.Issue{"PROJ-1": {}}}, transitions: tt.transitions, listErr: tt.listErr, applyErr: tt.applyErr}
			c, err := NewJiraClient(f, "https://example.atlassian.net")
			require.NoError(t, err)
			result, err := c.TransitionIssue(context.Background(), "PROJ", 1, tt.opts)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				if tt.applyErr == nil {
					assert.Zero(t, f.calls)
				}
				return
			}
			require.NoError(t, err)
			assert.True(t, result.Changed)
			assert.Equal(t, 1, f.calls)
			assert.Equal(t, "PROJ-1", f.key)
			assert.Equal(t, string(tt.opts.Comment), f.comment)
		})
	}
}

func TestTransitionFields(t *testing.T) {
	resolution := jira.TransitionField{Required: true, AllowedValues: []json.RawMessage{json.RawMessage(`{"id":"1","name":"Fixed"}`), json.RawMessage(`{"id":"2","name":"Duplicate"}`)}}
	for _, tt := range []struct {
		name, res string
		fields    map[string]jira.TransitionField
		wantErr   string
	}{
		{"name", "Fixed", map[string]jira.TransitionField{"resolution": resolution}, ""},
		{"id", "2", map[string]jira.TransitionField{"resolution": resolution}, ""},
		{"required", "", map[string]jira.TransitionField{"resolution": resolution}, "requires a resolution"},
		{"invalid", "unknown", map[string]jira.TransitionField{"resolution": resolution}, "must match one"},
		{"not on screen", "Fixed", nil, "does not accept"},
		{"default", "", map[string]jira.TransitionField{"resolution": {Required: true, HasDefaultValue: true}}, ""},
		{"optional", "", map[string]jira.TransitionField{"summary": {}}, ""},
		{"ambiguous", "Fixed", map[string]jira.TransitionField{"resolution": {AllowedValues: []json.RawMessage{resolution.AllowedValues[0], resolution.AllowedValues[0]}}}, "must match one"},
		{"bad data", "Fixed", map[string]jira.TransitionField{"resolution": {AllowedValues: []json.RawMessage{json.RawMessage(`"bad"`), json.RawMessage(`{"name":"Fixed"}`)}}}, "must match one"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fields, err := transitionFields(jira.Transition{Name: "Close", Fields: tt.fields}, tt.res, "", nil)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
				if tt.res != "" {
					assert.NotEmpty(t, fields["resolution"])
				}
			}
		})
	}
}

func TestJiraTransitionAlreadyClosed(t *testing.T) {
	f := &transitionJira{FakeJiraClient: &FakeJiraClient{Issues: map[string]*jira.Issue{"P-1": {Fields: jira.IssueFields{Status: jira.Status{Name: "Done", StatusCategory: jira.StatusCategory{Key: "done"}}}}}}, transitions: []jira.Transition{{ID: "1", Name: "Close"}}}
	c, err := NewJiraClient(f, "https://example.atlassian.net")
	require.NoError(t, err)
	result, err := c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{State: "closed"})
	require.NoError(t, err)
	assert.False(t, result.Changed)
	assert.Zero(t, f.calls)
	// Explicit named actions still execute even on a done issue (self-transitions).
	_, err = c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{Name: "Close"})
	require.NoError(t, err)
	assert.Equal(t, 1, f.calls)
	_, err = c.TransitionIssue(context.Background(), "P", 2, TransitionOptions{State: "closed"})
	require.Error(t, err)
	assert.True(t, IsNotFound(err))
	type noTransitions struct{ jiraClient }
	plain, err := NewJiraClient(noTransitions{&FakeJiraClient{}}, "https://example.atlassian.net")
	require.NoError(t, err)
	_, err = plain.TransitionIssue(context.Background(), "P", 1, TransitionOptions{Name: "Close"})
	assert.ErrorIs(t, err, ErrNotSupported)
}

type transitionForge struct {
	forge.Client
	state                        string
	isPullRequest                bool
	getErr, closeErr, commentErr error
	closes, comments             int
	project                      string
	number                       int
}

func (f *transitionForge) GetIssue(_ context.Context, owner, repo string, number int) (*forge.Issue, error) {
	f.project = owner + "/" + repo
	f.number = number
	return &forge.Issue{State: f.state, IsPullRequest: f.isPullRequest}, f.getErr
}
func (f *transitionForge) CloseIssue(context.Context, string, string, int) error {
	f.closes++
	return f.closeErr
}
func (f *transitionForge) CreateIssueComment(context.Context, string, string, int, string) (*forge.IssueComment, error) {
	f.comments++
	return &forge.IssueComment{}, f.commentErr
}
func TestForgeTransition(t *testing.T) {
	for _, tt := range []struct {
		name, state                  string
		opts                         TransitionOptions
		getErr, closeErr, commentErr error
		wantErr                      string
		closes, comments             int
	}{
		{name: "close with comment", opts: TransitionOptions{State: "closed", Comment: "done"}, closes: 1, comments: 1},
		{name: "already closed comment", state: "closed", opts: TransitionOptions{State: "closed", Comment: "done"}, comments: 1},
		{name: "already closed", state: "closed", opts: TransitionOptions{State: "closed"}},
		{name: "unsupported", opts: TransitionOptions{Name: "Review"}, wantErr: "not supported"},
		{name: "resolution", opts: TransitionOptions{State: "closed", Resolution: "Fixed"}, wantErr: "not supported"},
		{name: "issue type", opts: TransitionOptions{State: "closed", AllowedIssueTypes: []string{"Bug"}}, wantErr: "--if-issue-type"},
		{name: "invalid", opts: TransitionOptions{State: "open"}, wantErr: "unsupported lifecycle"},
		{name: "started", opts: TransitionOptions{State: "started"}, wantErr: "not supported"},
		{name: "get fails", opts: TransitionOptions{State: "closed"}, getErr: forge.ErrNotFound, wantErr: "not found"},
		{name: "close fails", opts: TransitionOptions{State: "closed", Comment: "done"}, closeErr: errors.New("close denied"), wantErr: "close denied", closes: 1},
		{name: "comment fails", opts: TransitionOptions{State: "closed", Comment: "done"}, commentErr: errors.New("comment denied"), wantErr: "issue is closed, but", closes: 1, comments: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &transitionForge{state: tt.state, getErr: tt.getErr, closeErr: tt.closeErr, commentErr: tt.commentErr}
			c := NewForgeClient(f)
			result, err := c.TransitionIssue(context.Background(), "group/sub/repo", 7, tt.opts)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.state != "closed", result.Changed)
				assert.Equal(t, "group/sub/repo", f.project)
				assert.Equal(t, 7, f.number)
			}
			assert.Equal(t, tt.closes, f.closes)
			assert.Equal(t, tt.comments, f.comments)
		})
	}
	_, err := NewForgeClient(&transitionForge{}).TransitionIssue(context.Background(), "invalid", 1, TransitionOptions{State: "closed"})
	require.Error(t, err)
}

func TestTransitionRequiredComment(t *testing.T) {
	tr := jira.Transition{ID: "21", Name: "Review", Fields: map[string]jira.TransitionField{"comment": {Required: true}}}
	f := &transitionJira{FakeJiraClient: &FakeJiraClient{}, transitions: []jira.Transition{tr}}
	c, err := NewJiraClient(f, "https://example.atlassian.net")
	require.NoError(t, err)
	_, err = c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{Name: "Review"})
	require.ErrorContains(t, err, "requires a comment")
	assert.Zero(t, f.calls)
	_, err = c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{Name: "Review", Comment: "Ready for review"})
	require.NoError(t, err)
	assert.Equal(t, "Ready for review", f.comment)
	assert.Equal(t, 1, f.calls)
}

func TestJiraAlreadyClosedResolutionDoesNotWrite(t *testing.T) {
	for _, comment := range []Body{"", "reason"} {
		f := &transitionJira{FakeJiraClient: &FakeJiraClient{Issues: map[string]*jira.Issue{"P-1": {Fields: jira.IssueFields{Status: jira.Status{StatusCategory: jira.StatusCategory{Key: "done"}}}}}}}
		c, err := NewJiraClient(f, "https://example.atlassian.net")
		require.NoError(t, err)
		_, err = c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{State: "closed", Resolution: "Fixed", Comment: comment})
		require.ErrorContains(t, err, "already closed")
		assert.Zero(t, f.calls)
		assert.Empty(t, f.Comments)
	}
}

func TestTransitionAutomaticResolution(t *testing.T) {
	for _, tt := range []struct {
		name                string
		values              []json.RawMessage
		optional, defaulted bool
		wantID              string
		wantErr             bool
	}{
		{name: "single", values: []json.RawMessage{json.RawMessage(`{"id":"1","name":"Fixed"}`)}, wantID: "1"},
		{name: "none", wantErr: true},
		{name: "multiple", values: []json.RawMessage{json.RawMessage(`{"id":"1"}`), json.RawMessage(`{"id":"2"}`)}, wantErr: true},
		{name: "malformed alternative", values: []json.RawMessage{json.RawMessage(`{"id":"1"}`), json.RawMessage(`null`)}, wantErr: true},
		{name: "malformed", values: []json.RawMessage{json.RawMessage(`"bad"`)}, wantErr: true},
		{name: "missing ID", values: []json.RawMessage{json.RawMessage(`{"name":"Fixed"}`)}, wantErr: true},
		{name: "empty ID", values: []json.RawMessage{json.RawMessage(`{"id":""}`)}, wantErr: true},
		{name: "whitespace ID", values: []json.RawMessage{json.RawMessage(`{"id":" "}`)}, wantErr: true},
		{name: "numeric ID", values: []json.RawMessage{json.RawMessage(`{"id":1}`)}, wantErr: true},
		{name: "optional", values: []json.RawMessage{json.RawMessage(`{"id":"1"}`)}, optional: true},
		{name: "default", values: []json.RawMessage{json.RawMessage(`{"id":"1"}`)}, defaulted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tr := jira.Transition{Name: "Close", Fields: map[string]jira.TransitionField{"resolution": {Required: !tt.optional, HasDefaultValue: tt.defaulted, AllowedValues: tt.values}}}
			fields, err := transitionFields(tr, "", "", nil)
			if tt.wantErr {
				require.ErrorContains(t, err, "requires a resolution")
				return
			}
			require.NoError(t, err)
			if tt.wantID != "" {
				assert.Equal(t, map[string]string{"id": tt.wantID}, fields["resolution"])
			} else {
				assert.Empty(t, fields)
			}
		})
	}
}

func TestJiraRequiredFieldsValidatedByServer(t *testing.T) {
	for _, field := range []string{"summary", "assignee", "customfield_123"} {
		for _, serverErr := range []error{nil, errors.New("Jira API: 400: required field is empty")} {
			t.Run(field+"/"+fmt.Sprint(serverErr), func(t *testing.T) {
				f := &transitionJira{FakeJiraClient: &FakeJiraClient{}, transitions: []jira.Transition{{ID: "21", Name: "Review", Fields: map[string]jira.TransitionField{field: {Required: true}}}}, applyErr: serverErr}
				c, err := NewJiraClient(f, "https://example.atlassian.net")
				require.NoError(t, err)
				_, err = c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{Name: "Review", Comment: "Ready"})
				if serverErr != nil {
					require.ErrorIs(t, err, serverErr)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, 1, f.calls)
				assert.Empty(t, f.fields)
				assert.Equal(t, "Ready", f.comment)
				assert.Empty(t, f.Comments)
			})
		}
	}
}

func TestForgeTransitionRejectsPullRequests(t *testing.T) {
	for _, state := range []string{"open", "closed"} {
		for _, comment := range []Body{"", "Completed"} {
			t.Run(state+"/"+string(comment), func(t *testing.T) {
				f := &transitionForge{state: state, isPullRequest: true}
				result, err := NewForgeClient(f).TransitionIssue(context.Background(), "owner/repo", 1, TransitionOptions{State: "closed", Comment: comment})
				require.ErrorContains(t, err, "pull request, not an issue")
				assert.Nil(t, result)
				assert.Zero(t, f.closes)
				assert.Zero(t, f.comments)
			})
		}
	}
}

func jiraStatus(name, category string) jira.Status {
	return jira.Status{Name: name, StatusCategory: jira.StatusCategory{Key: category}}
}

func intPtr(v int) *int { return &v }

func TestJiraTransitionSemanticState(t *testing.T) {
	newMove := jira.Transition{ID: "11", Name: "New", To: jiraStatus("New", "new")}
	refine := jira.Transition{ID: "12", Name: "Refinement", To: jiraStatus("Refinement", "new")}
	start := jira.Transition{ID: "21", Name: "Start", To: jiraStatus("In Progress", "indeterminate")}
	review := jira.Transition{ID: "22", Name: "Review", To: jiraStatus("Review", "indeterminate")}
	coding := jira.Transition{ID: "23", Name: "Code", To: jiraStatus("Coding", "indeterminate")}
	closed := jira.Transition{ID: "31", Name: "Close", To: jiraStatus("Closed", "done")}
	done := jira.Transition{ID: "32", Name: "Finish", To: jiraStatus("done", "done")}
	pending := jira.Transition{ID: "33", Name: "Release", To: jiraStatus("Release Pending", "done")}
	resolve := jira.Transition{ID: "34", Name: "Resolve", To: jiraStatus("Resolved", "done")}
	for _, tt := range []struct {
		name           string
		state          string
		current        string
		transitions    []jira.Transition
		wantTransition string
		wantCandidates []TransitionCandidate
	}{
		{name: "start from new", state: "started", current: "new", transitions: []jira.Transition{newMove, refine, start, closed}, wantTransition: "Start"},
		{name: "start prefers In Progress", state: "started", current: "new", transitions: []jira.Transition{review, start}, wantTransition: "Start"},
		{name: "start without category", state: "started", transitions: []jira.Transition{coding}, wantTransition: "Code"},
		{name: "start ambiguous", state: "started", current: "new", transitions: []jira.Transition{review, coding, closed}, wantCandidates: []TransitionCandidate{{"Review", "Review"}, {"Code", "Coding"}}},
		{name: "start duplicate default", state: "started", current: "new", transitions: []jira.Transition{start, start}, wantCandidates: []TransitionCandidate{{"Start", "In Progress"}, {"Start", "In Progress"}}},
		{name: "close prefers Done", state: "closed", current: "indeterminate", transitions: []jira.Transition{resolve, closed, done}, wantTransition: "Finish"},
		{name: "close prefers Closed", state: "closed", current: "indeterminate", transitions: []jira.Transition{pending, closed}, wantTransition: "Close"},
		{name: "close falls back to Resolved", state: "closed", current: "new", transitions: []jira.Transition{pending, resolve}, wantTransition: "Resolve"},
		{name: "close ambiguous", state: "closed", current: "new", transitions: []jira.Transition{pending, {ID: "35", Name: "Reject", To: jiraStatus("Rejected", "done")}}, wantCandidates: []TransitionCandidate{{"Release", "Release Pending"}, {"Reject", "Rejected"}}},
		{name: "close duplicate default", state: "closed", current: "new", transitions: []jira.Transition{closed, closed, done, done}, wantCandidates: []TransitionCandidate{{"Close", "Closed"}, {"Close", "Closed"}, {"Finish", "done"}, {"Finish", "done"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			issue := &jira.Issue{Fields: jira.IssueFields{Status: jiraStatus("Current", tt.current), IssueType: &jira.IssueType{Name: "Story", HierarchyLevel: intPtr(0)}}}
			f := &transitionJira{FakeJiraClient: &FakeJiraClient{Issues: map[string]*jira.Issue{"P-1": issue}}, transitions: tt.transitions}
			c, err := NewJiraClient(f, "https://example.atlassian.net")
			require.NoError(t, err)
			result, err := c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{State: tt.state, Comment: "Started"})
			require.NoError(t, err)
			assert.Equal(t, "Story", result.IssueType)
			assert.Equal(t, intPtr(0), result.HierarchyLevel)
			if tt.wantCandidates != nil {
				assert.True(t, result.Skipped)
				assert.True(t, result.Ambiguous)
				assert.False(t, result.Changed)
				assert.Contains(t, result.Reason, "--transition")
				assert.Equal(t, tt.wantCandidates, result.Candidates)
				assert.Zero(t, f.calls)
				assert.Empty(t, f.Comments, "a skip must not post the comment")
				return
			}
			assert.False(t, result.Skipped)
			assert.False(t, result.Ambiguous)
			assert.True(t, result.Changed)
			assert.Equal(t, tt.wantTransition, result.Transition)
			assert.Equal(t, 1, f.calls)
			assert.Equal(t, "Started", f.comment)
		})
	}
}

func TestJiraTransitionStartedAlreadySatisfied(t *testing.T) {
	start := jira.Transition{ID: "21", Name: "Start", To: jiraStatus("In Progress", "indeterminate")}
	for _, category := range []string{"indeterminate", "done"} {
		for _, comment := range []Body{"", "Picked up"} {
			t.Run(category+"/"+string(comment), func(t *testing.T) {
				issue := &jira.Issue{Fields: jira.IssueFields{Status: jiraStatus("Current", category), IssueType: &jira.IssueType{Name: "Epic", HierarchyLevel: intPtr(1)}}}
				f := &transitionJira{FakeJiraClient: &FakeJiraClient{Issues: map[string]*jira.Issue{"P-1": issue}}, transitions: []jira.Transition{start}}
				c, err := NewJiraClient(f, "https://example.atlassian.net")
				require.NoError(t, err)
				result, err := c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{State: "started", Comment: comment})
				require.NoError(t, err)
				assert.False(t, result.Changed)
				assert.Equal(t, "Current", result.Status)
				assert.Equal(t, intPtr(1), result.HierarchyLevel)
				assert.Zero(t, f.calls)
				if comment != "" {
					assert.Len(t, f.Comments["P-1"], 1)
				} else {
					assert.Empty(t, f.Comments)
				}
			})
		}
	}
}

func TestJiraTransitionStartedErrors(t *testing.T) {
	f := &transitionJira{FakeJiraClient: &FakeJiraClient{Issues: map[string]*jira.Issue{"P-1": {}}}}
	c, err := NewJiraClient(f, "https://example.atlassian.net")
	require.NoError(t, err)
	_, err = c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{State: "started", Resolution: "Fixed"})
	require.ErrorContains(t, err, "resolution cannot be applied")
	_, err = c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{State: "started"})
	require.ErrorContains(t, err, "no matching")
	_, err = c.TransitionIssue(context.Background(), "P", 2, TransitionOptions{State: "started"})
	assert.True(t, IsNotFound(err))
	f.Issues["P-1"].Fields.Status = jiraStatus("Doing", "indeterminate")
	f.commentErr = errors.New("comment denied")
	_, err = c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{State: "started", Comment: "x"})
	require.ErrorContains(t, err, "issue already started, but posting the comment failed")
	assert.Zero(t, f.calls)
}

func TestJiraTransitionSiteDefaultResolution(t *testing.T) {
	required := jira.TransitionField{Required: true, AllowedValues: []json.RawMessage{
		json.RawMessage(`{"id":"1","name":"Done"}`), json.RawMessage(`null`), json.RawMessage(`{"id":"2","name":"Won't Do"}`), json.RawMessage(`{"id":"3","name":"Duplicate"}`),
	}}
	closeTr := jira.Transition{ID: "31", Name: "Close", To: jiraStatus("Closed", "done"), Fields: map[string]jira.TransitionField{"resolution": required}}
	for _, tt := range []struct {
		name       string
		opts       TransitionOptions
		defaultRes *jira.Resolution
		resErr     error
		wantID     string
		wantErr    string
		wantLookup bool
	}{
		{name: "default allowed", opts: TransitionOptions{State: "closed"}, defaultRes: &jira.Resolution{ID: "2", Default: true}, wantID: "2", wantLookup: true},
		{name: "default not allowed", opts: TransitionOptions{State: "closed"}, defaultRes: &jira.Resolution{ID: "9", Default: true}, wantErr: "requires a resolution", wantLookup: true},
		{name: "no site default", opts: TransitionOptions{State: "closed"}, wantErr: "requires a resolution", wantLookup: true},
		{name: "lookup fails", opts: TransitionOptions{State: "closed"}, resErr: errors.New("rate limited"), wantErr: "rate limited", wantLookup: true},
		{name: "explicit resolution", opts: TransitionOptions{State: "closed", Resolution: "Duplicate"}, defaultRes: &jira.Resolution{ID: "2"}, wantID: "3"},
		{name: "named transition unchanged", opts: TransitionOptions{Name: "Close"}, defaultRes: &jira.Resolution{ID: "2"}, wantErr: "requires a resolution"},
		{name: "status unchanged", opts: TransitionOptions{Status: "Closed"}, defaultRes: &jira.Resolution{ID: "2"}, wantErr: "requires a resolution"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &transitionJira{FakeJiraClient: &FakeJiraClient{Issues: map[string]*jira.Issue{"P-1": {}}}, transitions: []jira.Transition{closeTr}, defaultRes: tt.defaultRes, resErr: tt.resErr}
			c, err := NewJiraClient(f, "https://example.atlassian.net")
			require.NoError(t, err)
			_, err = c.TransitionIssue(context.Background(), "P", 1, tt.opts)
			assert.Equal(t, tt.wantLookup, f.resCalls == 1)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Zero(t, f.calls)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"resolution": map[string]string{"id": tt.wantID}}, f.fields)
		})
	}
}

func TestJiraTransitionIssueType(t *testing.T) {
	for _, tt := range []struct {
		name     string
		opts     TransitionOptions
		read     bool
		mismatch bool
	}{
		{"name", TransitionOptions{Name: "Review", AllowedIssueTypes: []string{"Story", "Bug"}}, true, false},
		{"id", TransitionOptions{Status: "In Review", AllowedIssueTypes: []string{"10001"}}, true, false},
		{"named mismatch", TransitionOptions{Name: "Review", AllowedIssueTypes: []string{"Story"}}, true, true},
		{"status mismatch", TransitionOptions{Status: "In Review", AllowedIssueTypes: []string{"Story"}}, true, true},
		{"closed mismatch", TransitionOptions{State: StateClosed, AllowedIssueTypes: []string{"Story"}}, true, true},
		{"omitted", TransitionOptions{Name: "Review"}, false, false},
		{"missing issue type", TransitionOptions{Name: "Review", AllowedIssueTypes: []string{"Bug"}}, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &transitionJira{FakeJiraClient: &FakeJiraClient{}, transitions: []jira.Transition{
				{ID: "1", Name: "Review", To: jira.Status{Name: "In Review"}},
			}}
			if tt.read {
				f.Issues = map[string]*jira.Issue{"P-1": {Fields: jira.IssueFields{
					IssueType: &jira.IssueType{ID: "10001", Name: "Bug"},
					Status:    jira.Status{StatusCategory: jira.StatusCategory{Key: "done"}},
				}}}
			}
			if tt.name == "missing issue type" {
				f.Issues["P-1"].Fields.IssueType = nil
			}
			if tt.mismatch {
				f.listErr = errors.New("must skip before listing transitions")
				f.commentErr = errors.New("must skip before commenting")
			}
			c, err := NewJiraClient(f, "https://example.atlassian.net")
			require.NoError(t, err)
			tt.opts.Comment = "Ready"
			result, err := c.TransitionIssue(context.Background(), "P", 1, tt.opts)
			require.NoError(t, err)
			assert.Equal(t, tt.mismatch, result.Skipped)
			assert.Equal(t, !tt.mismatch, result.Changed)
			if tt.mismatch {
				assert.Contains(t, result.Reason, "issue type")
				assert.Zero(t, f.calls)
			} else {
				assert.Equal(t, 1, f.calls)
			}
		})
	}
}

// reasonTransitionForge is a transitionForge that, like the GitHub client,
// supports close reasons.
type reasonTransitionForge struct {
	*transitionForge
	reasons   []string
	reasonErr error
}

func (f *reasonTransitionForge) CloseIssueWithReason(_ context.Context, _, _ string, _ int, reason string) error {
	f.reasons = append(f.reasons, reason)
	return f.reasonErr
}

func TestTransitionOptionsValidateCloseReason(t *testing.T) {
	for _, tt := range []struct {
		name    string
		opts    TransitionOptions
		wantErr string
	}{
		{name: "completed", opts: TransitionOptions{State: StateClosed, CloseReason: CloseReasonCompleted}},
		{name: "not planned", opts: TransitionOptions{State: StateClosed, CloseReason: CloseReasonNotPlanned}},
		{name: "duplicate", opts: TransitionOptions{State: StateClosed, CloseReason: CloseReasonDuplicate}},
		{name: "no reason", opts: TransitionOptions{State: StateClosed}},
		{name: "API spelling", opts: TransitionOptions{State: StateClosed, CloseReason: "not_planned"}, wantErr: "unsupported close reason"},
		{name: "spaced spelling", opts: TransitionOptions{State: StateClosed, CloseReason: "not planned"}, wantErr: "unsupported close reason"},
		{name: "unknown", opts: TransitionOptions{State: StateClosed, CloseReason: "wontfix"}, wantErr: "unsupported close reason"},
		{name: "started", opts: TransitionOptions{State: StateStarted, CloseReason: CloseReasonCompleted}, wantErr: "requires lifecycle state"},
		{name: "transition name", opts: TransitionOptions{Name: "Close", CloseReason: CloseReasonCompleted}, wantErr: "requires lifecycle state"},
		{name: "target status", opts: TransitionOptions{Status: "Done", CloseReason: CloseReasonDuplicate}, wantErr: "requires lifecycle state"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.opts.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestForgeTransitionCloseReason(t *testing.T) {
	for reason, want := range map[string]string{
		CloseReasonCompleted:  forge.IssueCloseReasonCompleted,
		CloseReasonNotPlanned: forge.IssueCloseReasonNotPlanned,
		CloseReasonDuplicate:  forge.IssueCloseReasonDuplicate,
	} {
		t.Run(reason, func(t *testing.T) {
			f := &reasonTransitionForge{transitionForge: &transitionForge{}}
			result, err := NewForgeClient(f).TransitionIssue(context.Background(), "owner/repo", 7, TransitionOptions{State: StateClosed, CloseReason: reason, Comment: "Duplicate of #1"})
			require.NoError(t, err)
			assert.Equal(t, &TransitionResult{Changed: true, Status: "closed"}, result)
			assert.Equal(t, []string{want}, f.reasons)
			assert.Zero(t, f.closes, "a reason must not fall back to a plain close")
			assert.Equal(t, 1, f.comments)
		})
	}

	t.Run("no reason keeps plain close", func(t *testing.T) {
		f := &reasonTransitionForge{transitionForge: &transitionForge{}}
		result, err := NewForgeClient(f).TransitionIssue(context.Background(), "owner/repo", 7, TransitionOptions{State: StateClosed})
		require.NoError(t, err)
		assert.True(t, result.Changed)
		assert.Equal(t, 1, f.closes)
		assert.Empty(t, f.reasons)
	})

	t.Run("already closed keeps existing reason", func(t *testing.T) {
		f := &reasonTransitionForge{transitionForge: &transitionForge{state: "closed"}}
		result, err := NewForgeClient(f).TransitionIssue(context.Background(), "owner/repo", 7, TransitionOptions{State: StateClosed, CloseReason: CloseReasonDuplicate, Comment: "Duplicate of #1"})
		require.NoError(t, err)
		assert.Equal(t, &TransitionResult{Status: "closed"}, result)
		assert.Empty(t, f.reasons)
		assert.Zero(t, f.closes)
		assert.Equal(t, 1, f.comments)
	})

	t.Run("close fails", func(t *testing.T) {
		f := &reasonTransitionForge{transitionForge: &transitionForge{}, reasonErr: forge.ErrNotFound}
		_, err := NewForgeClient(f).TransitionIssue(context.Background(), "owner/repo", 7, TransitionOptions{State: StateClosed, CloseReason: CloseReasonNotPlanned, Comment: "Not planned"})
		require.Error(t, err)
		assert.True(t, IsNotFound(err))
		assert.Zero(t, f.comments)
	})
}

func TestForgeTransitionCloseReasonRejectedWithoutWrites(t *testing.T) {
	for _, state := range []string{"open", "closed"} {
		t.Run("forge without close reasons/"+state, func(t *testing.T) {
			f := &transitionForge{state: state}
			result, err := NewForgeClient(f).TransitionIssue(context.Background(), "group/repo", 7, TransitionOptions{State: StateClosed, CloseReason: CloseReasonDuplicate, Comment: "Duplicate of #1"})
			require.ErrorIs(t, err, ErrNotSupported)
			assert.Nil(t, result)
			assert.Empty(t, f.project, "the issue must not be read")
			assert.Zero(t, f.closes)
			assert.Zero(t, f.comments)
		})
	}
	for _, opts := range []TransitionOptions{
		{State: StateClosed, CloseReason: "wontfix", Comment: "c"},
		{State: StateStarted, CloseReason: CloseReasonCompleted, Comment: "c"},
		{Name: "Close", CloseReason: CloseReasonCompleted, Comment: "c"},
	} {
		t.Run("invalid/"+opts.State+opts.Name+"/"+opts.CloseReason, func(t *testing.T) {
			f := &reasonTransitionForge{transitionForge: &transitionForge{}}
			_, err := NewForgeClient(f).TransitionIssue(context.Background(), "owner/repo", 7, opts)
			require.Error(t, err)
			assert.Empty(t, f.project)
			assert.Empty(t, f.reasons)
			assert.Zero(t, f.closes)
			assert.Zero(t, f.comments)
		})
	}
}

func TestJiraTransitionCloseReasonNotSupported(t *testing.T) {
	for _, category := range []string{"new", "done"} {
		t.Run(category, func(t *testing.T) {
			f := &transitionJira{
				FakeJiraClient: &FakeJiraClient{Issues: map[string]*jira.Issue{"P-1": {Fields: jira.IssueFields{Status: jiraStatus("Status", category)}}}},
				transitions:    []jira.Transition{{ID: "31", Name: "Done", To: jiraStatus("Done", "done")}},
			}
			c, err := NewJiraClient(f, "https://example.atlassian.net")
			require.NoError(t, err)
			result, err := c.TransitionIssue(context.Background(), "P", 1, TransitionOptions{State: StateClosed, CloseReason: CloseReasonCompleted, Comment: "Done"})
			require.ErrorIs(t, err, ErrNotSupported)
			assert.Nil(t, result)
			assert.Zero(t, f.calls)
			assert.Empty(t, f.Comments)
		})
	}
}
