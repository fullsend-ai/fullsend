package tracker

import (
	"context"
	"fmt"
	"slices"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// FakeGitLabFieldForge is a forge.FakeClient with the
// forge.GitLabWorkItemFieldClient capability, for tests of
// GitLabFieldClient. Work items are keyed by "project#iid".
type FakeGitLabFieldForge struct {
	*forge.FakeClient

	// WorkItems maps "project#iid" to a work item. Reads return copies.
	WorkItems map[string]*forge.GitLabWorkItem

	// ReadError, when non-nil, is returned by GetGitLabWorkItemFields.
	ReadError error
	// UpdateError, when non-nil, is returned by the writes instead of
	// applying them.
	UpdateError error

	// CustomFieldWrites counts applied SetGitLabWorkItemCustomFields calls
	// and DescriptionWrites applied SetGitLabWorkItemDescription calls.
	CustomFieldWrites int
	DescriptionWrites int
	// Requests records every call, by method name, in order.
	Requests []string
}

var _ forge.GitLabWorkItemFieldClient = (*FakeGitLabFieldForge)(nil)

// NewFakeGitLabFieldForge returns an empty FakeGitLabFieldForge.
func NewFakeGitLabFieldForge() *FakeGitLabFieldForge {
	return &FakeGitLabFieldForge{FakeClient: forge.NewFakeClient(), WorkItems: map[string]*forge.GitLabWorkItem{}}
}

// AddWorkItem stores item under project#iid and returns it.
func (f *FakeGitLabFieldForge) AddWorkItem(project string, item *forge.GitLabWorkItem) *forge.GitLabWorkItem {
	f.WorkItems[fmt.Sprintf("%s#%d", project, item.IID)] = item
	return item
}

func (f *FakeGitLabFieldForge) byID(id string) *forge.GitLabWorkItem {
	for _, item := range f.WorkItems {
		if item.ID == id {
			return item
		}
	}
	return nil
}

// GetGitLabWorkItemFields returns a copy of the work item, with its custom
// fields or its description, as the GitLab client does.
func (f *FakeGitLabFieldForge) GetGitLabWorkItemFields(_ context.Context, project string, iid int, customFields bool) (*forge.GitLabWorkItem, error) {
	f.Requests = append(f.Requests, "GetGitLabWorkItemFields")
	if f.ReadError != nil {
		return nil, f.ReadError
	}
	item, ok := f.WorkItems[fmt.Sprintf("%s#%d", project, iid)]
	if !ok {
		return nil, fmt.Errorf("gitlab work item %s#%d: %w", project, iid, forge.ErrNotFound)
	}
	cp := &forge.GitLabWorkItem{ID: item.ID, IID: item.IID, ProjectPath: item.ProjectPath}
	if customFields {
		cp.HasCustomFields = item.HasCustomFields
		for _, v := range item.CustomFields {
			v.SelectedOptions = slices.Clone(v.SelectedOptions)
			cp.CustomFields = append(cp.CustomFields, v)
		}
	} else {
		cp.Description = item.Description
	}
	return cp, nil
}

// SetGitLabWorkItemCustomFields applies the values to the work item's
// custom fields. A select value must name one of the field's options.
func (f *FakeGitLabFieldForge) SetGitLabWorkItemCustomFields(_ context.Context, workItemID string, values []forge.GitLabCustomFieldInput) error {
	f.Requests = append(f.Requests, "SetGitLabWorkItemCustomFields")
	if f.UpdateError != nil {
		return f.UpdateError
	}
	item := f.byID(workItemID)
	if item == nil {
		return fmt.Errorf("work item %s: %w", workItemID, forge.ErrNotFound)
	}
	for _, in := range values {
		i := slices.IndexFunc(item.CustomFields, func(v forge.GitLabCustomFieldValue) bool { return v.Field.ID == in.FieldID })
		if i < 0 {
			return &forge.GitLabMutationError{Mutation: "workItemUpdate", Messages: []string{"unknown custom field " + in.FieldID}}
		}
		v := &item.CustomFields[i]
		switch {
		case in.Number != nil:
			n := *in.Number
			v.Number = &n
		case in.Text != nil:
			s := *in.Text
			v.Text = &s
		default:
			v.SelectedOptions = nil
			for _, id := range in.SelectedOptionIDs {
				j := slices.IndexFunc(v.Field.SelectOptions, func(o forge.GitLabCustomFieldOption) bool { return o.ID == id })
				if j < 0 {
					return &forge.GitLabMutationError{Mutation: "workItemUpdate", Messages: []string{"unknown option " + id}}
				}
				v.SelectedOptions = append(v.SelectedOptions, v.Field.SelectOptions[j])
			}
		}
	}
	f.CustomFieldWrites++
	return nil
}

// SetGitLabWorkItemDescription replaces the work item's description.
func (f *FakeGitLabFieldForge) SetGitLabWorkItemDescription(_ context.Context, workItemID, description string) error {
	f.Requests = append(f.Requests, "SetGitLabWorkItemDescription")
	if f.UpdateError != nil {
		return f.UpdateError
	}
	item := f.byID(workItemID)
	if item == nil {
		return fmt.Errorf("work item %s: %w", workItemID, forge.ErrNotFound)
	}
	item.Description = description
	f.DescriptionWrites++
	return nil
}

// Writes returns the number of applied writes of either kind.
func (f *FakeGitLabFieldForge) Writes() int {
	return f.CustomFieldWrites + f.DescriptionWrites
}
