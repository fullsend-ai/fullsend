package jiramock

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

func TestSearchReturnsAddedIssues(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	state.AddIssue("PROJ-1", []string{"bug"})
	state.AddIssue("PROJ-2", []string{"feature"})

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)

	issues, err := client.SearchIssues(context.Background(), "project = PROJ", 0)
	require.NoError(t, err)
	assert.Len(t, issues, 2)
}

// Search returns each requested entity property an issue has, as Jira
// does, and no property it was not asked for.
func TestSearchReturnsRequestedProperties(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	state.AddIssue("PROJ-1", nil)
	state.AddIssue("PROJ-2", nil)

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, client.SetEntityProperty(ctx, "PROJ-1", "acme.lastCheck", "2026-11-25T10:00:00Z"))
	require.NoError(t, client.SetEntityProperty(ctx, "PROJ-1", "acme.other", "x"))

	issues, err := client.SearchIssues(ctx, "project = PROJ", 0, "acme.lastCheck")
	require.NoError(t, err)
	require.Len(t, issues, 2)
	for _, issue := range issues {
		switch issue.Key {
		case "PROJ-1":
			assert.Equal(t, map[string]json.RawMessage{"acme.lastCheck": json.RawMessage(`"2026-11-25T10:00:00Z"`)}, issue.Properties)
		case "PROJ-2":
			assert.Nil(t, issue.Properties)
		}
	}
}

// Search sorts the rows by updated when the first key of the query's ORDER BY
// is an unquoted updated: oldest change first for ASC, and newest first for
// DESC or no direction. A second sort key is ignored: rows with the same
// updated come in byte order of the key, the mock's own choice.
func TestSearchSortsByUpdated(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	for _, key := range []string{"PROJ-3", "PROJ-2", "PROJ-1", "PROJ-4"} {
		state.AddIssue(key, nil)
	}
	// PROJ-4 keeps its creation time, the oldest updated value. The other
	// three tie, and were added in reverse key order.
	at := time.Now().Add(-30 * time.Minute)
	for _, key := range []string{"PROJ-3", "PROJ-2", "PROJ-1"} {
		state.AddLabelChangeAt(key, "ready-to-code", at)
	}

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	oldestFirst := []string{"PROJ-4", "PROJ-1", "PROJ-2", "PROJ-3"}
	newestFirst := []string{"PROJ-1", "PROJ-2", "PROJ-3", "PROJ-4"}
	for _, tc := range []struct {
		jql  string
		want []string
	}{
		{"project = PROJ ORDER BY updated ASC", oldestFirst},
		{"project = PROJ order by updated asc, key", oldestFirst},
		{"project = PROJ ORDER BY updated DESC", newestFirst},
		{"project = PROJ ORDER BY updated", newestFirst},
	} {
		issues, err := client.SearchIssues(context.Background(), tc.jql, 0)
		require.NoError(t, err)
		var keys []string
		for _, issue := range issues {
			keys = append(keys, issue.Key)
		}
		assert.Equal(t, tc.want, keys, tc.jql)
	}
}

func TestGetIssueReportsProjectFromKey(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	state.AddIssue("OPS-42", nil)
	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)

	issue, err := client.GetIssue(context.Background(), "OPS-42")
	require.NoError(t, err)
	require.NotNil(t, issue.Fields.Project)
	assert.Equal(t, "OPS", issue.Fields.Project.Key)
}

// An issue without labels is served with "labels": [], as Jira serves it,
// not null.
func TestIssueWithoutLabelsHasEmptyList(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	state.AddIssue("PROJ-1", nil)

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)

	issues, err := client.SearchIssues(context.Background(), "project = PROJ", 0)
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.NotNil(t, issues[0].Fields.Labels)
	assert.Empty(t, issues[0].Fields.Labels)
}

func TestCommentsReturned(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	state.AddIssue("PROJ-1", nil)
	state.AddComment("PROJ-1", "/fs-triage check criteria")

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)

	comments, err := client.ListComments(context.Background(), "PROJ-1")
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "/fs-triage check criteria", comments[0].Body)
	assert.Equal(t, "commenter-001", comments[0].Author.AccountID)
}

func TestChangelogReturned(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	state.AddIssue("PROJ-1", []string{"backlog"})
	state.AddLabelChange("PROJ-1", "ready-to-code")

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)

	entries, err := client.ListChangelog(context.Background(), "PROJ-1")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Items, 1)
	assert.Equal(t, "labels", entries[0].Items[0].Field)
	assert.Contains(t, entries[0].Items[0].ToString, "ready-to-code")
}

func TestTimestampedActivityHelpers(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	at := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	state.AddIssue("PROJ-1", nil)
	state.AddCommentFromActorAt("PROJ-1", "/fs-code", "dev-001", "Dev", at)
	state.AddLabelChangeAt("PROJ-1", "ready-to-code", at.Add(time.Minute))

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	ctx := context.Background()

	comments, err := client.ListComments(ctx, "PROJ-1")
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "dev-001", comments[0].Author.AccountID)
	created, err := time.Parse(jiraTimeLayout, comments[0].Created)
	require.NoError(t, err)
	assert.True(t, created.Equal(at), "comment created = %s, want %s", created, at)

	entries, err := client.ListChangelog(ctx, "PROJ-1")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	changed, err := time.Parse(jiraTimeLayout, entries[0].Created)
	require.NoError(t, err)
	assert.True(t, changed.Equal(at.Add(time.Minute)), "changelog created = %s", changed)
}

func TestEntityPropertyCRUD(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()
	_ = state

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	ctx := context.Background()

	// Set property.
	err = client.SetEntityProperty(ctx, "PROJ-1", "test.prop", map[string]string{"id": "abc"})
	require.NoError(t, err)

	// Get property.
	val, err := client.GetEntityProperty(ctx, "PROJ-1", "test.prop")
	require.NoError(t, err)

	var parsed map[string]string
	require.NoError(t, json.Unmarshal(val, &parsed))
	assert.Equal(t, "abc", parsed["id"])

	// Delete property.
	err = client.DeleteEntityProperty(ctx, "PROJ-1", "test.prop")
	require.NoError(t, err)

	// Get after delete should 404.
	_, err = client.GetEntityProperty(ctx, "PROJ-1", "test.prop")
	require.Error(t, err)
}

func TestProjectRoleActors(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()
	_ = state

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)

	actors, err := client.GetProjectRoleActors(context.Background(), "PROJ")
	require.NoError(t, err)
	require.Contains(t, actors, "Developers")
	assert.True(t, actors["Developers"].DirectUsers["commenter-001"])
	assert.True(t, actors["Developers"].DirectUsers["changer-001"])
}

// TestProjectRoleActorsGroupResolution verifies GetProjectRoleActors and
// GetUserGroups together resolve an actor's role via group membership,
// exercising the same client-call sequence internal/jirapoll's per-actor
// role resolution uses, end-to-end against the mock server.
func TestProjectRoleActorsGroupResolution(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	state.SetRoleGroup("Administrators", "admin-group-001")
	state.SetUserGroups("admin-001", "admin-group-001")

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)

	actors, err := client.GetProjectRoleActors(context.Background(), "PROJ")
	require.NoError(t, err)
	require.Contains(t, actors, "Administrators")
	assert.Contains(t, actors["Administrators"].GroupIDs, "admin-group-001")

	groups, err := client.GetUserGroups(context.Background(), "admin-001")
	require.NoError(t, err)
	require.Len(t, groups, 1)
	assert.Equal(t, "admin-group-001", groups[0].GroupID)

	// An actor with no registered groups gets an empty (not error) response.
	groups, err = client.GetUserGroups(context.Background(), "nobody")
	require.NoError(t, err)
	assert.Empty(t, groups)
}

func TestRejectsMissingOrMalformedAuthHeader(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	state.AddIssue("PROJ-1", nil)

	cases := []struct {
		name string
		auth string
	}{
		{name: "missing", auth: ""},
		{name: "malformed", auth: "Token abc123"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/rest/api/3/issue/PROJ-1", nil)
			require.NoError(t, err)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		})
	}
}

func TestConcurrentAccess(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	ctx := context.Background()

	// Run 12 goroutines manipulating state concurrently.
	const n = 12
	done := make(chan error, n)
	for i := range n {
		go func(i int) {
			key := "PROJ-" + json.Number(json.Number(string(rune('A'+i)))).String()
			state.AddIssue(key, []string{"label"})
			state.AddComment(key, "comment")
			state.AddLabelChange(key, "new-label")

			_, err := client.SearchIssues(ctx, "project = PROJ", 0)
			if err != nil {
				done <- err
				return
			}
			_, err = client.ListComments(ctx, key)
			if err != nil {
				done <- err
				return
			}
			done <- nil
		}(i)
	}
	for range n {
		require.NoError(t, <-done)
	}
}

// GETs and label edits of an issue run alongside the helpers that write its
// fields (here updated, via comments) without a data race under -race.
func TestGetIssueConcurrentWithActivity(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	ctx := context.Background()
	state.AddIssue("PROJ-1", nil)

	// The writer runs until every request has returned, so the two overlap.
	stop := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-stop:
				return
			default:
				state.AddComment("PROJ-1", "comment")
				time.Sleep(time.Millisecond)
			}
		}
	}()
	defer func() {
		close(stop)
		<-writerDone
	}()
	for range 50 {
		_, err := client.GetIssue(ctx, "PROJ-1")
		require.NoError(t, err)
		require.NoError(t, client.AddIssueLabel(ctx, "PROJ-1", "ready-to-code"))
		require.NoError(t, client.RemoveIssueLabel(ctx, "PROJ-1", "ready-to-code"))
	}
}

// SetIssueLabels replaces the issue's label list without a changelog
// entry, and Labels reads it back: the transport-bounds scenarios place a
// large label state at issue creation this way instead of one
// label-change event per label.
func TestSetIssueLabels(t *testing.T) {
	t.Parallel()

	srv, state := NewServer()
	t.Cleanup(srv.Close)

	state.AddIssue("PROJ-1", []string{"backlog"})
	require.Equal(t, []string{"backlog"}, state.Labels("PROJ-1"))

	pads := make([]string, 30)
	for i := range pads {
		pads[i] = strings.Repeat("p", 40)
	}
	state.SetIssueLabels("PROJ-1", pads)
	require.Equal(t, pads, state.Labels("PROJ-1"))

	// An unknown issue reads as no labels and sets nothing.
	state.SetIssueLabels("PROJ-404", pads)
	require.Empty(t, state.Labels("PROJ-404"))

	// A label change after the replacement still records a changelog
	// entry against the replaced list, the way the scenarios add the
	// trigger label on top of the pads.
	state.AddLabelChange("PROJ-1", "ready-to-code")
	labels := state.Labels("PROJ-1")
	require.Len(t, labels, 31)
	require.Equal(t, "ready-to-code", labels[len(labels)-1])
}

// RemoveLabelChange drops the label from the issue and records the removal
// as a changelog entry, so the poller sees a label_changed event with
// action removed. Removing a label the issue does not carry records nothing.
func TestRemoveLabelChange(t *testing.T) {
	t.Parallel()

	srv, state := NewServer()
	t.Cleanup(srv.Close)
	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)

	state.AddIssue("PROJ-1", []string{"bug"})
	state.AddLabelChange("PROJ-1", "ready-to-code")
	state.RemoveLabelChange("PROJ-1", "ready-to-code")
	state.RemoveLabelChange("PROJ-1", "absent")
	state.RemoveLabelChange("PROJ-404", "bug")
	require.Equal(t, []string{"bug"}, state.Labels("PROJ-1"))

	entries, err := client.ListChangelog(context.Background(), "PROJ-1")
	require.NoError(t, err)
	require.Len(t, entries, 2)
	removal := entries[1]
	require.Equal(t, "2", removal.ID)
	require.Equal(t, []jira.ChangeItem{{Field: "labels", FromString: "bug ready-to-code", ToString: "bug"}}, removal.Items)
}

// A label edit sent to the API changes the issue's labels and records one
// changelog entry by the /myself account, as Jira does for fullsend's edits.
func TestEditIssue_AppliesClientLabelEdits(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	t.Cleanup(srv.Close)
	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	ctx := context.Background()
	at := time.Now().Add(-10 * time.Minute).Truncate(time.Millisecond)
	state.SetEditClock(func() time.Time { return at })

	state.AddIssue("PROJ-1", []string{"bug"})
	require.NoError(t, client.AddIssueLabel(ctx, "PROJ-1", "ready-to-code"))
	require.Equal(t, []string{"bug", "ready-to-code"}, state.Labels("PROJ-1"))
	require.NoError(t, client.RemoveIssueLabel(ctx, "PROJ-1", "bug"))
	require.Equal(t, []string{"ready-to-code"}, state.Labels("PROJ-1"))

	me, err := client.GetMyself(ctx)
	require.NoError(t, err)
	entries, err := client.ListChangelog(ctx, "PROJ-1")
	require.NoError(t, err)
	created := at.Format(jiraTimeLayout)
	require.Equal(t, []jira.ChangelogEntry{
		{ID: "1", Author: *me, Created: created, Items: []jira.ChangeItem{{Field: "labels", FromString: "bug", ToString: "bug ready-to-code"}}},
		{ID: "2", Author: *me, Created: created, Items: []jira.ChangeItem{{Field: "labels", FromString: "bug ready-to-code", ToString: "ready-to-code"}}},
	}, entries)
	issue, err := client.GetIssue(ctx, "PROJ-1")
	require.NoError(t, err)
	require.Equal(t, created, issue.Fields.Updated)

	require.ErrorContains(t, client.AddIssueLabel(ctx, "PROJ-404", "bug"), "404")
}

// The client sends no edit that would change nothing, so these requests go
// to the server directly.
func TestEditIssue_LabelOperations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, method, key, body string
		status, entries         int
		labels                  []string
	}{
		{"several operations, one entry", http.MethodPut, "PROJ-1", `{"update":{"labels":[{"add":"a"},{"remove":"bug"},{"add":"b"}]}}`, 204, 1, []string{"a", "b"}},
		{"label already on", http.MethodPut, "PROJ-1", `{"update":{"labels":[{"add":"bug"}]}}`, 204, 0, []string{"bug"}},
		{"label already off", http.MethodPut, "PROJ-1", `{"update":{"labels":[{"remove":"a"}]}}`, 204, 0, []string{"bug"}},
		{"unknown issue", http.MethodPut, "PROJ-404", `{"update":{"labels":[{"add":"a"}]}}`, 404, 0, []string{"bug"}},
		{"unsupported operation", http.MethodPut, "PROJ-1", `{"update":{"labels":[{"set":["a"]}]}}`, 400, 0, []string{"bug"}},
		{"unsupported field", http.MethodPut, "PROJ-1", `{"fields":{"labels":["a"]}}`, 400, 0, []string{"bug"}},
		{"no operation", http.MethodPut, "PROJ-1", `{}`, 400, 0, []string{"bug"}},
		{"empty operation", http.MethodPut, "PROJ-1", `{"update":{"labels":[{"add":"a"},{}]}}`, 400, 0, []string{"bug"}},
		{"extra closing brace", http.MethodPut, "PROJ-1", `{"update":{"labels":[{"add":"a"}]}}}`, 400, 0, []string{"bug"}},
		{"second edit", http.MethodPut, "PROJ-1", `{"update":{"labels":[{"add":"a"}]}}{"update":{"labels":[{"add":"b"}]}}`, 400, 0, []string{"bug"}},
		{"text past the size limit", http.MethodPut, "PROJ-1", `{"update":{"labels":[{"add":"a"}]}}` + strings.Repeat(" ", 1<<20) + "x", 400, 0, []string{"bug"}},
		{"unsupported method", http.MethodDelete, "PROJ-1", "", 405, 0, []string{"bug"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, state := NewServer()
			t.Cleanup(srv.Close)
			state.AddIssue("PROJ-1", []string{"bug"})
			clockCalls := 0
			state.SetEditClock(func() time.Time { clockCalls++; return time.Now() })

			req, err := http.NewRequest(tc.method, srv.URL+"/rest/api/3/issue/"+tc.key, strings.NewReader(tc.body))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer test-token")
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, tc.status, resp.StatusCode)
			require.Equal(t, tc.labels, state.Labels("PROJ-1"))

			client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
			require.NoError(t, err)
			entries, err := client.ListChangelog(context.Background(), "PROJ-1")
			require.NoError(t, err)
			require.Len(t, entries, tc.entries)
			require.Equal(t, tc.entries, clockCalls, "SetEditClock promises one call per edit that changes the issue")
		})
	}
}

// The served updated value follows the issue's activity forward, as Jira's
// does, and entity property writes leave it alone (ADR 0160 relies on
// both).
func TestUpdatedFollowsActivity(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	defer srv.Close()

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	ctx := context.Background()

	served := func() (created, updated time.Time) {
		t.Helper()
		issues, err := client.SearchIssues(ctx, "project = PROJ", 0)
		require.NoError(t, err)
		require.Len(t, issues, 1)
		created, err = time.Parse(jiraTimeLayout, issues[0].Fields.Created)
		require.NoError(t, err)
		updated, err = time.Parse(jiraTimeLayout, issues[0].Fields.Updated)
		require.NoError(t, err)
		return created, updated
	}

	state.AddIssue("PROJ-1", nil)
	created, updated := served()
	assert.True(t, updated.Equal(created), "a new issue's updated = %s, want its created %s", updated, created)

	t1 := time.Now().Add(-30 * time.Minute).Truncate(time.Millisecond)
	t2 := t1.Add(5 * time.Minute)
	t0 := t1.Add(-time.Minute)

	state.AddCommentFromActorAt("PROJ-1", "first", "dev-001", "Dev", t1)
	_, updated = served()
	assert.True(t, updated.Equal(t1), "after a comment, updated = %s, want %s", updated, t1)

	state.AddLabelChangeAt("PROJ-1", "ready-to-code", t2)
	_, updated = served()
	assert.True(t, updated.Equal(t2), "after a label change, updated = %s, want %s", updated, t2)

	state.AddCommentFromActorAt("PROJ-1", "older", "dev-001", "Dev", t0)
	_, updated = served()
	assert.True(t, updated.Equal(t2), "an older comment moved updated back to %s", updated)

	// A comment for an issue the mock does not hold is still accepted.
	state.AddCommentFromActorAt("PROJ-404", "orphan", "dev-001", "Dev", time.Now())

	require.NoError(t, client.SetEntityProperty(ctx, "PROJ-1", "fullsend.poll.o.r.lastCheck", time.Now().UTC().Format(time.RFC3339Nano)))
	require.NoError(t, client.DeleteEntityProperty(ctx, "PROJ-1", "fullsend.poll.o.r.lastCheck"))
	_, updated = served()
	assert.True(t, updated.Equal(t2), "property calls moved updated to %s", updated)
}

// A search for a coordination label of a shared Jira project (ADR 0186)
// returns only the issues that carry it, compared without regard to case;
// other queries still return every issue.
func TestSearchFiltersCoordinationLabel(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	t.Cleanup(srv.Close)
	state.AddIssue("PROJ-1", []string{"candidate:github.com/acme/platform", "bug"})
	state.AddIssue("PROJ-2", []string{"candidate:github.com/acme/other"})
	state.AddIssue("PROJ-3", []string{"Candidate:GitHub.com/Acme/Platform"})
	state.AddIssue("PROJ-4", nil)

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	ctx := context.Background()

	issues, err := client.SearchIssues(ctx, `project = "PROJ" AND (labels = "candidate:github.com/acme/platform")`, 0)
	require.NoError(t, err)
	var keys []string
	for _, issue := range issues {
		keys = append(keys, issue.Key)
	}
	assert.ElementsMatch(t, []string{"PROJ-1", "PROJ-3"}, keys)

	all, err := client.SearchIssues(ctx, `project = "PROJ" AND (labels = "bug")`, 0)
	require.NoError(t, err)
	assert.Len(t, all, 4, "the mock applies only coordination label predicates")
}

// CreateCommentWithProperties posts a comment the mock stores with its
// properties and finds again through the newest-first listing, so the
// client's write confirmation succeeds.
func TestCreateCommentWithProperties(t *testing.T) {
	t.Parallel()
	srv, state := NewServer()
	t.Cleanup(srv.Close)
	at := time.Now().Add(-5 * time.Minute).Truncate(time.Millisecond)
	state.SetEditClock(func() time.Time { return at })
	state.AddIssue("PROJ-1", nil)
	state.AddCommentFromActorAt("PROJ-1", "first", "commenter-001", "Test Commenter", at.Add(-time.Minute))

	client, err := jira.New("test-token", jira.WithBaseURL(srv.URL))
	require.NoError(t, err)
	ctx := context.Background()
	marker := jira.CommentProperty{Key: "fullsend.test", Value: json.RawMessage(`{"v":1}`)}
	comment, err := client.CreateCommentWithProperties(ctx, "PROJ-1", "**needs** a person", []jira.CommentProperty{marker})
	require.NoError(t, err)
	require.NotNil(t, comment)

	stored := state.Comments("PROJ-1")
	require.Len(t, stored, 2)
	posted := stored[1]
	me, err := client.GetMyself(ctx)
	require.NoError(t, err)
	assert.Equal(t, me.AccountID, posted.Author.AccountID)
	assert.Equal(t, at.Format(jiraTimeLayout), posted.Created)
	var keys []string
	for _, p := range posted.Properties {
		keys = append(keys, p.Key)
	}
	assert.Contains(t, keys, "fullsend.test")

	newest, _, err := client.ListNewestComments(ctx, "PROJ-1", 1)
	require.NoError(t, err)
	require.Len(t, newest, 1)
	assert.Equal(t, posted.ID, newest[0].ID)

	issue, err := client.GetIssue(ctx, "PROJ-1")
	require.NoError(t, err)
	assert.Equal(t, at.Format(jiraTimeLayout), issue.Fields.Updated, "a comment moves the issue's updated forward")

	_, err = client.CreateCommentWithProperties(ctx, "PROJ-404", "x", nil)
	require.ErrorContains(t, err, "404")

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/rest/api/3/issue/PROJ-1/comment", strings.NewReader(`{}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "a comment without a body is refused")
}
