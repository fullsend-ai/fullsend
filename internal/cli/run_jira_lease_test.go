package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	properties map[string]json.RawMessage
	issue      jira.Issue
	changelog  []jira.ChangelogEntry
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

// sharedLeaseSetup turns shared_jira on and answers the lease reads from
// client.
func sharedLeaseSetup(t *testing.T, client jirapoll.LeaseClient, clientErr error) {
	t.Helper()
	oldShared, oldClient := sharedJiraEnabled, newJiraLeaseClient
	sharedJiraEnabled = func(jiraConn) bool { return true }
	newJiraLeaseClient = func(config.ResolvedConnection) (jirapoll.LeaseClient, error) { return client, clientErr }
	t.Cleanup(func() { sharedJiraEnabled, newJiraLeaseClient = oldShared, oldClient })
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
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, now)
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
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", opts, repos.ForgeGitLab, now)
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

	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, now)
	assert.Nil(t, lease)
	assert.Empty(t, refusal, "shared_jira is off until it is wired")

	oldShared := sharedJiraEnabled
	sharedJiraEnabled = func(jiraConn) bool { return true }
	t.Cleanup(func() { sharedJiraEnabled = oldShared })
	github := leaseRunOpts
	github.trackerSource = "github"
	for name, run := range map[string]func() (*jiraRunLease, string){
		"other tracker": func() (*jiraRunLease, string) {
			return confirmJiraLease(context.Background(), leaseConn(), "triage", github, repos.ForgeGitHub, now)
		},
		"agent not led": func() (*jiraRunLease, string) {
			return confirmJiraLease(context.Background(), leaseConn(), "code", leaseRunOpts, repos.ForgeGitHub, now)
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
			lease, refusal := confirmJiraLease(context.Background(), conn, "triage", opts, forgeName, now)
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
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, now)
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
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", leaseRunOpts, repos.ForgeGitHub, now)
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
	lease, refusal := confirmJiraLease(context.Background(), leaseConn(), "triage", opts, repos.ForgeGitLab, now)
	require.Empty(t, refusal)
	require.NotNil(t, lease)

	t.Setenv("CI_SERVER_URL", "http://gitlab.internal")
	lease, refusal = confirmJiraLease(context.Background(), leaseConn(), "triage", opts, repos.ForgeGitLab, now)
	assert.Nil(t, lease)
	assert.Contains(t, refusal, "must be an https URL")
}
