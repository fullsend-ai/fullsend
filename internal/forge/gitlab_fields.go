package forge

import (
	"context"
	"strings"
)

// GitLab custom field types, as reported in GitLabCustomField.FieldType
// (the GraphQL CustomFieldType enum).
const (
	GitLabCustomFieldText         = "TEXT"
	GitLabCustomFieldNumber       = "NUMBER"
	GitLabCustomFieldSingleSelect = "SINGLE_SELECT"
	GitLabCustomFieldMultiSelect  = "MULTI_SELECT"
)

// GitLabWorkItemFieldClient reads and writes the fields of a GitLab work
// item (an issue) through the GitLab GraphQL API: its custom fields and
// its description. Callers type-assert to it; only the GitLab client
// implements it. Work item custom fields are a GitLab Premium and
// Ultimate feature with no REST API.
//
// The writes address the work item by the global ID that
// GetGitLabWorkItemFields returned, never by project path, so a change is
// sent to the work item that was read.
type GitLabWorkItemFieldClient interface {
	// GetGitLabWorkItemFields reads the work item with internal ID iid in
	// the project with full path projectPath. With customFields it reads
	// the custom fields widget, otherwise the description widget. It
	// returns ErrNotFound when the project or the work item does not
	// exist or the caller cannot read it (GitLab does not tell these
	// apart).
	GetGitLabWorkItemFields(ctx context.Context, projectPath string, iid int, customFields bool) (*GitLabWorkItem, error)

	// SetGitLabWorkItemCustomFields writes the custom field values in one
	// request, leaving every other field of the work item unchanged. A
	// value GitLab rejects yields a *GitLabMutationError; a refusal for
	// lack of permission yields ErrForbidden.
	SetGitLabWorkItemCustomFields(ctx context.Context, workItemID string, values []GitLabCustomFieldInput) error

	// SetGitLabWorkItemDescription replaces the description of the work
	// item. Errors are reported as for SetGitLabWorkItemCustomFields.
	SetGitLabWorkItemDescription(ctx context.Context, workItemID, description string) error
}

// GitLabWorkItem is a work item read by GetGitLabWorkItemFields.
type GitLabWorkItem struct {
	// ID is the work item's global ID (e.g. "gid://gitlab/WorkItem/42").
	ID string
	// IID is the work item's internal ID in its project.
	IID int
	// ProjectPath is the full path of the project the work item belongs
	// to, as reported by GitLab ("" when not reported).
	ProjectPath string
	// Description is the work item's description (Markdown). It is read
	// only when the custom fields are not.
	Description string
	// HasCustomFields reports whether GitLab returned the custom fields
	// widget. It is false when custom fields are not available for the
	// work item, e.g. on a GitLab tier without them. Only set when the
	// custom fields were read.
	HasCustomFields bool
	// CustomFields are the custom fields of the work item: one entry per
	// active custom field available for its type, with or without a value.
	CustomFields []GitLabCustomFieldValue
}

// GitLabCustomField is a custom field definition.
type GitLabCustomField struct {
	// ID is the field's global ID (e.g. "gid://gitlab/Issuables::CustomField/7").
	ID   string
	Name string
	// FieldType is one of the GitLabCustomField* constants, or another
	// value GitLab reports for a type this client does not know.
	FieldType string
	// SelectOptions are the options of a select field.
	SelectOptions []GitLabCustomFieldOption
}

// GitLabCustomFieldOption is an option of a select custom field.
type GitLabCustomFieldOption struct {
	// ID is the option's global ID.
	ID    string
	Value string
}

// GitLabCustomFieldValue is a custom field of a work item and its value.
// At most one of Number, Text, and SelectedOptions is set; none is set
// when the field has no value.
type GitLabCustomFieldValue struct {
	Field           GitLabCustomField
	Number          *float64
	Text            *string
	SelectedOptions []GitLabCustomFieldOption
}

// GitLabCustomFieldInput is a value to write to a custom field: exactly
// one of Number, Text, and SelectedOptionIDs is set.
type GitLabCustomFieldInput struct {
	// FieldID is the custom field's global ID.
	FieldID           string
	Number            *float64
	Text              *string
	SelectedOptionIDs []string
}

// GitLabMutationError reports the errors a GitLab GraphQL mutation
// returned in its payload: GitLab did not apply the change because the
// input was invalid.
type GitLabMutationError struct {
	Mutation string
	Messages []string
}

func (e *GitLabMutationError) Error() string {
	msg := "gitlab graphql: " + e.Mutation + " failed"
	if len(e.Messages) > 0 {
		msg += ": " + strings.Join(e.Messages, "; ")
	}
	return msg
}
