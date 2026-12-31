package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeLeaseClient is a Jira issue whose triage step the repository behind
// its holds key leads: the poller recorded the run of a lead turn that is
// still live.
type fakeLeaseClient struct {
	holdsKey   string
	leadLabel  string
	holdsErr   error
	removeErr  error
	removed    []string
	addErr     error
	added      []string
	commentErr error
	comments   []string
	properties map[string]json.RawMessage
	issue      jira.Issue
	changelog  []jira.ChangelogEntry
	turn       jirapoll.RunTurn // the lead turn the fake's lease is for
}

const leaseJiraTime = "2006-01-02T15:04:05.000-0700"

func newFakeLeaseClient(now time.Time, holdsKey, repoID string) *fakeLeaseClient {
	self := jira.User{AccountID: "fullsend-bot", AccountType: "atlassian"}
	person := jira.User{AccountID: "person", AccountType: "atlassian"}
	request, leadAt := now.Add(-40*time.Minute), now.Add(-20*time.Minute)
	lead := "lead:" + repoID
	holds, _ := json.Marshal(map[string]string{
		"triage":     request.UTC().Format(time.RFC3339Nano),
		"triage:run": leadAt.UTC().Format(time.RFC3339Nano),
	})
	return &fakeLeaseClient{
		turn:       jirapoll.RunTurn{Request: request, LeadAt: leadAt},
		holdsKey:   holdsKey,
		leadLabel:  lead,
		properties: map[string]json.RawMessage{holdsKey: holds},
		issue: jira.Issue{Key: "PROJ-7", Fields: jira.IssueFields{
			Created: now.Add(-time.Hour).Format(leaseJiraTime),
			Labels:  []string{"ready-for-triage", lead},
		}},
		changelog: []jira.ChangelogEntry{
			{ID: "1", Created: request.Format(leaseJiraTime), Author: person, Items: []jira.ChangeItem{{Field: "labels", ToString: "ready-for-triage"}}},
			{ID: "2", Created: leadAt.Format(leaseJiraTime), Author: self, Items: []jira.ChangeItem{{Field: "labels", ToString: lead}}},
		},
	}
}

func (f *fakeLeaseClient) GetMyself(context.Context) (*jira.User, error) {
	return &jira.User{AccountID: "fullsend-bot", AccountType: "atlassian"}, nil
}

func (f *fakeLeaseClient) GetIssue(context.Context, string) (*jira.Issue, error) {
	return &f.issue, nil
}

func (f *fakeLeaseClient) ListChangelogWithCompleteness(context.Context, string) ([]jira.ChangelogEntry, bool, error) {
	return f.changelog, true, nil
}

func (f *fakeLeaseClient) GetEntityProperty(_ context.Context, _, key string) (json.RawMessage, error) {
	if f.holdsErr != nil {
		return nil, f.holdsErr
	}
	if v, ok := f.properties[key]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("property %s: %w", key, forge.ErrNotFound)
}

func (f *fakeLeaseClient) RemoveIssueLabel(_ context.Context, key, label string) error {
	f.removed = append(f.removed, key+" "+label)
	return f.removeErr
}

func (f *fakeLeaseClient) AddIssueLabel(_ context.Context, key, label string) error {
	f.added = append(f.added, key+" "+label)
	return f.addErr
}

func (f *fakeLeaseClient) CreateCommentWithProperties(_ context.Context, key, body string, props []jira.CommentProperty) (*jira.Comment, error) {
	f.comments = append(f.comments, key+" "+body)
	return &jira.Comment{ID: "1", Body: body, Properties: props}, f.commentErr
}

// sharedLeaseSetup turns shared_jira on and answers the lease reads from
// client.
func sharedLeaseSetup(t *testing.T, client jirapoll.LeaseClient, clientErr error) {
	t.Helper()
	oldShared, oldClient := sharedJiraEnabled, newJiraLeaseClient
	sharedJiraEnabled = func(jiraConn) bool { return true }
	newJiraLeaseClient = func(config.ResolvedConnection) (jirapoll.LeaseClient, error) { return client, clientErr }
	t.Cleanup(func() { sharedJiraEnabled, newJiraLeaseClient = oldShared, oldClient })
}

// leaseTurn is the turn of a run that knows it only by its dispatch time,
// which came just after the fake's lead turn began.
func leaseTurn(now time.Time) jirapoll.RunTurn {
	return jirapoll.RunTurn{DispatchedAt: now.Add(-19 * time.Minute)}
}

var leaseRunOpts = statusOpts{trackerSource: "jira", trackerProject: "PROJ", statusNum: 7, statusRepo: "acme/platform"}

func leaseConn() jiraConn {
	return jiraTracking("https://acme.atlassian.net", "https://api.atlassian.com")
}

// A shared project's triage run that still leads writes, then releases
// its lease.
func TestConfirmJiraLease_HeldThenReleased(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	client := newFakeLeaseClient(now, "fullsend.poll.acme.platform.holds", "github.com/acme/platform")
	sharedLeaseSetup(t, client, nil)
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, leaseTurn(now), now)
	require.Empty(t, refusal)
	require.NotNil(t, lease)
	var out bytes.Buffer
	lease.release(context.Background(), ui.New(&out))
	assert.Equal(t, []string{"PROJ-7 lead:github.com/acme/platform"}, client.removed)
	assert.Contains(t, out.String(), "Jira lead lease released")
}

// A GitLab run names its lease by the instance it runs on.
func TestConfirmJiraLease_GitLab(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, env := range gl.URLEnvVars {
		t.Setenv(env, "")
	}
	t.Setenv("CI_SERVER_URL", "https://gitlab.example.com/")
	client := newFakeLeaseClient(now, "fullsend.poll.gitlab.gitlab%2Eexample%2Ecom.group.proj.holds", "gitlab.example.com/group/proj")
	sharedLeaseSetup(t, client, nil)
	opts := leaseRunOpts
	opts.statusRepo = "group/proj"
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", opts, repos.ForgeGitLab, leaseTurn(now), now)
	require.Empty(t, refusal)
	require.NotNil(t, lease)
}

// Without shared_jira, outside Jira, or for an agent that does not lead,
// the post-script runs as before and nothing is read.
func TestConfirmJiraLease_NotShared(t *testing.T) {
	now := time.Now()
	calls := 0
	oldClient := newJiraLeaseClient
	newJiraLeaseClient = func(config.ResolvedConnection) (jirapoll.LeaseClient, error) {
		calls++
		return nil, errors.New("unexpected")
	}
	t.Cleanup(func() { newJiraLeaseClient = oldClient })

	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, leaseTurn(now), now)
	assert.Nil(t, lease)
	assert.Empty(t, refusal, "a connection without poll.shared_jira is not shared")

	oldShared := sharedJiraEnabled
	sharedJiraEnabled = func(jiraConn) bool { return true }
	t.Cleanup(func() { sharedJiraEnabled = oldShared })
	github := leaseRunOpts
	github.trackerSource = "github"
	for name, run := range map[string]func() (*jiraRunLease, string){
		"other tracker": func() (*jiraRunLease, string) {
			return confirmJiraLease(context.Background(), leaseConn(), "triage", github, repos.ForgeGitHub, leaseTurn(now), now)
		},
		"agent not led": func() (*jiraRunLease, string) {
			return confirmJiraLease(context.Background(), leaseConn(), "code", leaseRunOpts, repos.ForgeGitHub, leaseTurn(now), now)
		},
	} {
		lease, refusal := run()
		assert.Nil(t, lease, name)
		assert.Empty(t, refusal, name)
	}
	assert.Zero(t, calls)
}

// A shared project's lead run that cannot confirm its lease refuses the
// post-script, with the reason.
func TestConfirmJiraLease_Refused(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	tests := []struct {
		name      string
		conn      jiraConn
		opts      func(o *statusOpts)
		forge     string
		client    func(c *fakeLeaseClient)
		clientErr error
		want      string
	}{
		{name: "invalid connection", conn: jiraTracking("http://insecure", "http://insecure"), want: "https"},
		{name: "unresolved connection", conn: jiraConn{err: errors.New("entity config: bad"), conn: config.ResolvedConnection{BaseURL: "x"}}, want: "entity config: bad"},
		{name: "missing issue", opts: func(o *statusOpts) { o.statusNum = 0 }, want: "missing work-item identity"},
		{name: "missing repository", opts: func(o *statusOpts) { o.statusRepo = "" }, want: "missing repository identity"},
		{name: "unsupported forge", forge: repos.ForgeForgejo, want: `shared Jira projects do not support forge "forgejo"`},
		{name: "no client", clientErr: errors.New("no Jira credentials"), want: "no Jira credentials"},
		{name: "lease unreadable", client: func(c *fakeLeaseClient) { c.holdsErr = errors.New("jira api: 500") }, want: "cannot read the lead lease: get holds property: jira api: 500"},
		{name: "lease not held", client: func(c *fakeLeaseClient) { delete(c.properties, c.holdsKey) }, want: "the poller holds no step on PROJ-7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newFakeLeaseClient(now, "fullsend.poll.acme.platform.holds", "github.com/acme/platform")
			if tt.client != nil {
				tt.client(client)
			}
			sharedLeaseSetup(t, client, tt.clientErr)
			opts := leaseRunOpts
			if tt.opts != nil {
				tt.opts(&opts)
			}
			conn := leaseConn()
			if tt.conn.conn.BaseURL != "" {
				conn = tt.conn
			}
			forgeName := repos.ForgeGitHub
			if tt.forge != "" {
				forgeName = tt.forge
			}
			lease, refusal := confirmJiraLease(context.Background(), conn, "triage", opts, forgeName, leaseTurn(now), now)
			assert.Nil(t, lease)
			assert.Contains(t, refusal, tt.want)
			assert.Empty(t, client.removed)
		})
	}
}

// A release Jira refuses only warns.
func TestJiraRunLease_ReleaseFailureWarns(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	client := newFakeLeaseClient(now, "fullsend.poll.acme.platform.holds", "github.com/acme/platform")
	sharedLeaseSetup(t, client, nil)
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, leaseTurn(now), now)
	require.Empty(t, refusal)
	client.removeErr = errors.New("jira api: 500")
	var out bytes.Buffer
	lease.release(context.Background(), ui.New(&out))
	assert.Contains(t, out.String(), "Failed to release the Jira lead lease; it runs out on its own and counts as a failed turn: jira api: 500")

	var none *jiraRunLease
	none.release(context.Background(), ui.New(&out)) // no lease: nothing to release
}

// A run whose agent failed keeps its lease, so the step is retried; one
// that succeeded releases it.
func TestJiraRunLease_FinishReleasesOnlyAfterSuccess(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	client := newFakeLeaseClient(now, "fullsend.poll.acme.platform.holds", "github.com/acme/platform")
	sharedLeaseSetup(t, client, nil)
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, leaseTurn(now), now)
	require.Empty(t, refusal)

	var out bytes.Buffer
	lease.finish(context.Background(), false, ui.New(&out))
	assert.Empty(t, client.removed)
	assert.Contains(t, out.String(), "Jira lead lease kept: the agent failed")

	lease.finish(context.Background(), true, ui.New(&out))
	assert.Equal(t, []string{"PROJ-7 lead:github.com/acme/platform"}, client.removed)

	var none *jiraRunLease
	none.finish(context.Background(), true, ui.New(&out)) // no lease: nothing to do
}

// A GitLab run with no GitLab URL set names its lease on gitlab.com, as
// the poller's --gitlab-url default does, and refuses a URL the poller
// would reject.
func TestConfirmJiraLease_GitLabURL(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	opts := leaseRunOpts
	opts.statusRepo = "group/proj"
	for _, env := range gl.URLEnvVars {
		t.Setenv(env, "")
	}
	client := newFakeLeaseClient(now, "fullsend.poll.gitlab.gitlab%2Ecom.group.proj.holds", "gitlab.com/group/proj")
	sharedLeaseSetup(t, client, nil)
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", opts, repos.ForgeGitLab, leaseTurn(now), now)
	require.Empty(t, refusal)
	require.NotNil(t, lease)

	t.Setenv("CI_SERVER_URL", "http://gitlab.internal")
	lease, refusal = confirmJiraLease(context.Background(), leaseConn(), "triage", opts, repos.ForgeGitLab, leaseTurn(now), now)
	assert.Nil(t, lease)
	assert.Contains(t, refusal, "must be an https URL")
}

// A run whose dispatch names no turn does not write.
func TestConfirmJiraLease_NoTurn(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	sharedLeaseSetup(t, newFakeLeaseClient(now, "fullsend.poll.acme.platform.holds", "github.com/acme/platform"), nil)
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, jirapoll.RunTurn{}, now)
	assert.Nil(t, lease)
	assert.Contains(t, refusal, "names no lead turn")
}

// The run reads its turn from the dispatch payload; a GitLab pipeline,
// whose payload names none, gives its creation time; otherwise there is
// none.
func TestDispatchRunTurn(t *testing.T) {
	t.Setenv("GITHUB_EVENT_PATH", "")
	t.Setenv("CI_PIPELINE_CREATED_AT", "2026-12-01T10:30:00Z")
	dir := t.TempDir()
	assert.Equal(t, jirapoll.RunTurn{}, dispatchRunTurn(dir, "triage", repos.ForgeGitHub))
	assert.Equal(t, jirapoll.RunTurn{DispatchedAt: time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)}, dispatchRunTurn(dir, "triage", repos.ForgeGitLab))

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "dispatch"), 0o755))
	payload := `{"type":"jira","_coordination":{"agent":"triage","request":"2026-12-01T10:00:00Z","lead_at":"2026-12-01T10:20:00Z"}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dispatch", "event-payload.json"), []byte(payload), 0o600))
	want := jirapoll.RunTurn{Request: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), LeadAt: time.Date(2026, 12, 1, 10, 20, 0, 0, time.UTC)}
	got := dispatchRunTurn(dir, "triage", repos.ForgeGitLab)
	assert.True(t, got.Request.Equal(want.Request) && got.LeadAt.Equal(want.LeadAt) && got.DispatchedAt.IsZero(), "got %+v", got)

	t.Setenv("CI_PIPELINE_CREATED_AT", "not a time")
	assert.Equal(t, jirapoll.RunTurn{}, dispatchRunTurn(dir, "repo-finder", repos.ForgeGitLab))
}

// A fatal failure of a lead's run stops the step for a person: the comment
// names only the class of failure, then needs-human is added and the lead:
// label removed. Other failures, and runs that do not lead, change nothing.
func TestStopJiraStepOnFatal(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	t.Setenv("GITHUB_EVENT_PATH", "")
	t.Setenv("CI_PIPELINE_CREATED_AT", now.Add(-19*time.Minute).UTC().Format(time.RFC3339))
	opts := statusOpts{trackerSource: "jira", trackerProject: "PROJ", statusNum: 7, statusRepo: "group/proj"}
	newClient := func() *fakeLeaseClient {
		return newFakeLeaseClient(now, "fullsend.poll.gitlab.gitlab%2Ecom.group.proj.holds", "gitlab.com/group/proj")
	}
	t.Setenv("GITLAB_API_URL", "")
	run := func(t *testing.T, client *fakeLeaseClient, runErr error) string {
		t.Helper()
		sharedLeaseSetup(t, client, nil)
		var out bytes.Buffer
		stopJiraStepOnFatal(context.Background(), runErr, leaseConn(), "triage", opts, repos.ForgeGitLab, t.TempDir(), ui.New(&out))
		return out.String()
	}

	base := errors.New("base")
	marked := fatalStep("x", base)
	assert.ErrorIs(t, marked, base)
	assert.Equal(t, "base", marked.Error())

	client := newClient()
	out := run(t, client, fatalStep("the agent's harness or configuration could not be resolved", errors.New("secret detail")))
	assert.Contains(t, out, "Stopped the shared Jira step for a person")
	require.Len(t, client.comments, 1)
	assert.Contains(t, client.comments[0], "could not be resolved")
	assert.NotContains(t, client.comments[0], "secret detail")
	assert.Equal(t, []string{"PROJ-7 fs:triage:needs-human"}, client.added)
	assert.Equal(t, []string{"PROJ-7 fs:triage:needs-human", "PROJ-7 lead:gitlab.com/group/proj"}, client.removed)

	client = newClient()
	run(t, client, fmt.Errorf("get issue: %w", forge.ErrForbidden))
	assert.Equal(t, []string{"PROJ-7 fs:triage:needs-human"}, client.added, "a refused credential is fatal")

	for _, notFatal := range []error{nil, errors.New("agent failed"), fatalStep("x", context.DeadlineExceeded)} {
		client = newClient()
		run(t, client, notFatal)
		assert.Empty(t, client.comments, "%v is a failed turn", notFatal)
		assert.Empty(t, client.added)
	}

	client = newClient()
	client.commentErr = errors.New("jira api: 500")
	out = run(t, client, fatalStep("x", errors.New("y")))
	assert.Contains(t, out, "Failed to stop the shared Jira step")
	assert.Empty(t, client.added, "no label without its comment")

	client = newClient()
	delete(client.properties, client.holdsKey)
	out = run(t, client, fatalStep("x", errors.New("y")))
	assert.Contains(t, out, "not stopped for a person: the lead lease is not held")
	assert.Empty(t, client.comments)
}
