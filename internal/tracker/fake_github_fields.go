package tracker

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// FakeGitHubFieldForge is a forge.Client with forge.GitHubIssueFieldClient
// support for tests: the issue field definitions of one repository, the
// fields of projects, and per-issue values and bodies. Wrap it with
// NewForgeClient. The embedded FakeClient serves every other forge call.
type FakeGitHubFieldForge struct {
	*forge.FakeClient

	mu sync.Mutex
	// IssueFields are the repository's native issue field definitions.
	IssueFields []forge.GitHubFieldDefinition
	// Issues maps "owner/repo#number" to the issue's state.
	Issues map[string]*FakeGitHubFieldIssue
	// Projects maps "owner/number" to a project.
	Projects map[string]*FakeGitHubProject

	// ReadError, when non-nil, is returned by every read.
	ReadError error
	// WriteError, when non-nil, is returned by a write once WriteErrorAfter
	// writes have been applied (0 fails the first).
	WriteError      error
	WriteErrorAfter int
	// Writes counts the writes applied.
	Writes int
	// Requests records every field API call, by method name, in order.
	Requests []string
}

// FakeGitHubFieldIssue is an issue of a FakeGitHubFieldForge.
type FakeGitHubFieldIssue struct {
	// ID is the issue's node ID.
	ID string
	// Repository is the "owner/repo" the issue reports it lives in;
	// empty means the key it is stored under.
	Repository string
	Body       string
	// Values are the native issue field values, keyed by field ID.
	Values map[string]forge.GitHubFieldValue
	// Items maps a project ID to the issue's project item in it.
	Items map[string]*FakeGitHubProjectItem
}

// FakeGitHubProject is a project of a FakeGitHubFieldForge.
type FakeGitHubProject struct {
	ID     string
	Fields []forge.GitHubFieldDefinition
}

// FakeGitHubProjectItem is an issue's item in a project.
type FakeGitHubProjectItem struct {
	ID     string
	Values map[string]forge.GitHubFieldValue
}

var _ forge.GitHubIssueFieldClient = (*FakeGitHubFieldForge)(nil)

// NewFakeGitHubFieldForge returns an empty FakeGitHubFieldForge.
func NewFakeGitHubFieldForge() *FakeGitHubFieldForge {
	return &FakeGitHubFieldForge{
		FakeClient: forge.NewFakeClient(),
		Issues:     map[string]*FakeGitHubFieldIssue{},
		Projects:   map[string]*FakeGitHubProject{},
	}
}

func (f *FakeGitHubFieldForge) issue(owner, repo string, number int) (*FakeGitHubFieldIssue, forge.GitHubIssue, error) {
	key := fmt.Sprintf("%s/%s#%d", owner, repo, number)
	issue, ok := f.Issues[key]
	if !ok {
		return nil, forge.GitHubIssue{}, fmt.Errorf("issue %s: %w", key, forge.ErrNotFound)
	}
	ref := forge.GitHubIssue{IssueID: issue.ID, Repository: issue.Repository, Number: number}
	if ref.Repository == "" {
		ref.Repository = owner + "/" + repo
	}
	return issue, ref, nil
}

func (f *FakeGitHubFieldForge) issueByID(id string) (*FakeGitHubFieldIssue, error) {
	for _, issue := range f.Issues {
		if issue.ID == id {
			return issue, nil
		}
	}
	return nil, fmt.Errorf("issue node %s: %w", id, forge.ErrNotFound)
}

// write reports whether the next write may be applied, counting it.
func (f *FakeGitHubFieldForge) write() error {
	if f.WriteError != nil && f.Writes >= f.WriteErrorAfter {
		return f.WriteError
	}
	f.Writes++
	return nil
}

// GetGitHubIssueFields implements forge.GitHubIssueFieldClient.
func (f *FakeGitHubFieldForge) GetGitHubIssueFields(_ context.Context, owner, repo string, number int) (*forge.GitHubIssueFields, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requests = append(f.Requests, "GetGitHubIssueFields")
	if f.ReadError != nil {
		return nil, f.ReadError
	}
	issue, ref, err := f.issue(owner, repo, number)
	if err != nil {
		return nil, err
	}
	return &forge.GitHubIssueFields{GitHubIssue: ref, Fields: slices.Clone(f.IssueFields), Values: maps.Clone(issue.Values)}, nil
}

// GetGitHubProjectItemFields implements forge.GitHubIssueFieldClient.
func (f *FakeGitHubFieldForge) GetGitHubProjectItemFields(_ context.Context, owner, repo string, number int, project forge.GitHubProjectRef) (*forge.GitHubIssueFields, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requests = append(f.Requests, "GetGitHubProjectItemFields")
	if f.ReadError != nil {
		return nil, f.ReadError
	}
	p, ok := f.Projects[fmt.Sprintf("%s/%d", project.Owner, project.Number)]
	if !ok {
		return nil, fmt.Errorf("project %s/%d: %w", project.Owner, project.Number, forge.ErrNotFound)
	}
	issue, ref, err := f.issue(owner, repo, number)
	if err != nil {
		return nil, err
	}
	result := &forge.GitHubIssueFields{GitHubIssue: ref, ProjectID: p.ID, Fields: slices.Clone(p.Fields), Values: map[string]forge.GitHubFieldValue{}}
	if item, ok := issue.Items[p.ID]; ok {
		result.ItemID, result.Values = item.ID, maps.Clone(item.Values)
	}
	return result, nil
}

// SetGitHubIssueFieldValues implements forge.GitHubIssueFieldClient.
func (f *FakeGitHubFieldForge) SetGitHubIssueFieldValues(_ context.Context, issueID string, values []forge.GitHubFieldUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requests = append(f.Requests, "SetGitHubIssueFieldValues")
	issue, err := f.issueByID(issueID)
	if err != nil {
		return err
	}
	if err := f.write(); err != nil {
		return err
	}
	if issue.Values == nil {
		issue.Values = map[string]forge.GitHubFieldValue{}
	}
	for _, v := range values {
		issue.Values[v.FieldID] = fakeGitHubStoredValue(v)
	}
	return nil
}

// SetGitHubProjectItemFieldValue implements forge.GitHubIssueFieldClient.
func (f *FakeGitHubFieldForge) SetGitHubProjectItemFieldValue(_ context.Context, projectID, itemID string, value forge.GitHubFieldUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requests = append(f.Requests, "SetGitHubProjectItemFieldValue")
	for _, issue := range f.Issues {
		item, ok := issue.Items[projectID]
		if !ok || item.ID != itemID {
			continue
		}
		if err := f.write(); err != nil {
			return err
		}
		if item.Values == nil {
			item.Values = map[string]forge.GitHubFieldValue{}
		}
		item.Values[value.FieldID] = fakeGitHubStoredValue(value)
		return nil
	}
	return fmt.Errorf("project item %s: %w", itemID, forge.ErrNotFound)
}

// GetGitHubIssueBody implements forge.GitHubIssueFieldClient.
func (f *FakeGitHubFieldForge) GetGitHubIssueBody(_ context.Context, owner, repo string, number int) (*forge.GitHubIssueBody, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requests = append(f.Requests, "GetGitHubIssueBody")
	if f.ReadError != nil {
		return nil, f.ReadError
	}
	issue, ref, err := f.issue(owner, repo, number)
	if err != nil {
		return nil, err
	}
	return &forge.GitHubIssueBody{GitHubIssue: ref, Body: issue.Body}, nil
}

// UpdateGitHubIssueBody implements forge.GitHubIssueFieldClient.
func (f *FakeGitHubFieldForge) UpdateGitHubIssueBody(_ context.Context, issueID, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Requests = append(f.Requests, "UpdateGitHubIssueBody")
	issue, err := f.issueByID(issueID)
	if err != nil {
		return err
	}
	if err := f.write(); err != nil {
		return err
	}
	issue.Body = body
	return nil
}

// fakeGitHubStoredValue is the value GitHub stores for an update. The
// option name is left empty; readers resolve it from the field's options.
func fakeGitHubStoredValue(u forge.GitHubFieldUpdate) forge.GitHubFieldValue {
	return forge.GitHubFieldValue{Text: u.Text, Number: u.Number, Date: u.Date, OptionID: u.OptionID}
}
