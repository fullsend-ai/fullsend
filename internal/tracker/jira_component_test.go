package tracker

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

var _ Componenter = (*JiraClient)(nil)

// newComponentFake returns a JiraClient over a fake whose issue PROJ-7
// has components A and B, in project PROJ defining A, B and C.
func newComponentFake(t *testing.T) (*JiraClient, *FakeJiraClient) {
	t.Helper()
	fake := &FakeJiraClient{
		Issues: map[string]*jira.Issue{"PROJ-7": {Key: "PROJ-7", Fields: jira.IssueFields{
			Project:    &jira.ProjectRef{ID: "1", Key: "PROJ"},
			Components: []jira.Component{{ID: "1", Name: "A"}, {ID: "2", Name: "B"}},
		}}},
		ProjectComponents: map[string][]jira.Component{"PROJ": {
			{ID: "1", Name: "A"}, {ID: "2", Name: "B"}, {ID: "3", Name: "C", Description: "the C"},
		}},
	}
	return newTestJiraClient(t, fake, "https://acme.atlassian.net"), fake
}

func TestJiraClient_GetIssue_Components(t *testing.T) {
	client, fake := newComponentFake(t)
	issue, err := client.GetIssue(context.Background(), "PROJ", 7)
	require.NoError(t, err)
	assert.Equal(t, []string{"A", "B"}, issue.Components)

	fake.Issues["PROJ-7"].Fields.Components = nil
	issue, err = client.GetIssue(context.Background(), "PROJ", 7)
	require.NoError(t, err)
	assert.NotNil(t, issue.Components, "a Jira issue reports its components even when it has none")
	assert.Empty(t, issue.Components)
}

func TestJiraClient_ListProjectComponents(t *testing.T) {
	client, _ := newComponentFake(t)
	got, err := client.ListProjectComponents(context.Background(), "PROJ")
	require.NoError(t, err)
	assert.Equal(t, []Component{{ID: "1", Name: "A"}, {ID: "2", Name: "B"}, {ID: "3", Name: "C", Description: "the C"}}, got)

	_, err = client.ListProjectComponents(context.Background(), "NOPE")
	require.Error(t, err)
	assert.True(t, IsNotFound(err))
}

func TestJiraClient_AddRemoveIssueComponent(t *testing.T) {
	client, fake := newComponentFake(t)
	ctx := context.Background()
	names := func() []string {
		issue, err := client.GetIssue(ctx, "PROJ", 7)
		require.NoError(t, err)
		return issue.Components
	}

	for range 2 {
		require.NoError(t, client.AddIssueComponent(ctx, "PROJ", 7, "C", nil))
		assert.Equal(t, []string{"A", "B", "C"}, names())
	}
	assert.Equal(t, 1, fake.ComponentWrites, "a repeated add sends no update")

	for range 2 {
		require.NoError(t, client.RemoveIssueComponent(ctx, "PROJ", 7, "B", nil))
		assert.Equal(t, []string{"A", "C"}, names())
	}
	assert.Equal(t, 2, fake.ComponentWrites, "a repeated remove sends no update")

	err := client.AddIssueComponent(ctx, "PROJ", 7, "D", nil)
	require.Error(t, err)
	assert.True(t, IsNotFound(err), "an undefined component is not found")
	assert.Contains(t, err.Error(), `project PROJ defines no component named "D"`)
	assert.Equal(t, 2, fake.ComponentWrites)

	err = client.AddIssueComponent(ctx, "PROJ", 99, "A", nil)
	require.Error(t, err)
	assert.True(t, IsNotFound(err), "a missing issue is not found")
	err = client.RemoveIssueComponent(ctx, "PROJ", 99, "A", nil)
	require.Error(t, err)
	assert.True(t, IsNotFound(err), "a missing issue is not found")
}

func TestFakeJiraClient_ComponentErrors(t *testing.T) {
	client, fake := newComponentFake(t)
	ctx := context.Background()
	fake.ComponentError = errors.New("boom")
	assert.EqualError(t, client.AddIssueComponent(ctx, "PROJ", 7, "C", nil), "boom")
	assert.EqualError(t, client.RemoveIssueComponent(ctx, "PROJ", 7, "A", nil), "boom")
	assert.Zero(t, fake.ComponentWrites)
	require.NoError(t, client.AddIssueComponent(ctx, "PROJ", 7, "A", nil), "an unchanged issue is not written")
	require.NoError(t, client.RemoveIssueComponent(ctx, "PROJ", 7, "C", nil), "an unchanged issue is not written")

	fake.Issues["PROJ-7"].Fields.Project = nil
	err := client.AddIssueComponent(ctx, "PROJ", 7, "C", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not report its project")
}

func TestJiraClient_ComponentAuthorize(t *testing.T) {
	client, fake := newComponentFake(t)
	ctx := context.Background()
	refused := errors.New("moved to a project that is not allowed")
	var seen []string
	authorize := func(project string) error {
		seen = append(seen, project)
		if project != "PROJ" {
			return refused
		}
		return nil
	}

	require.NoError(t, client.AddIssueComponent(ctx, "PROJ", 7, "C", authorize))
	assert.Equal(t, 1, fake.ComponentWrites)

	// The issue addressed as PROJ-7 now lives in another project: the
	// project from the read the change is resolved from is authorized.
	fake.Issues["PROJ-7"].Fields.Project = &jira.ProjectRef{Key: "SEC"}
	require.ErrorIs(t, client.AddIssueComponent(ctx, "PROJ", 7, "A", authorize), refused)
	require.ErrorIs(t, client.RemoveIssueComponent(ctx, "PROJ", 7, "B", authorize), refused)
	assert.Equal(t, []string{"PROJ", "SEC", "SEC"}, seen)
	assert.Equal(t, 1, fake.ComponentWrites, "a refused change writes nothing")

	fake.Issues["PROJ-7"].Fields.Project = nil
	seen = nil
	require.ErrorIs(t, client.RemoveIssueComponent(ctx, "PROJ", 7, "B", authorize), refused)
	assert.Equal(t, []string{""}, seen, "a missing project is reported as empty")
}
