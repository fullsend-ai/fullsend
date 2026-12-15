package forge

import "context"

// GitHubIssueFieldClient reads and writes the typed fields of GitHub
// issues: the repository's native issue fields, the fields of a GitHub
// Project (v2), and the issue body that holds fullsend's hidden fields.
// It has no cross-forge analogue, so it is not part of Client. Callers
// type-assert to it; only the GitHub client implements it.
//
// The methods are thin transport: they resolve nothing by name and apply
// no policy. The tracker package resolves field names, checks values, and
// leaves authorization to its caller. Writes address the issue, project,
// and project item by the node IDs a read returned, so a write reaches the
// issue that read described even after a rename or transfer.
type GitHubIssueFieldClient interface {
	// GetGitHubIssueFields reads issue number in owner/repo with the
	// repository's issue field definitions and the issue's values of
	// them. Returns ErrNotFound when the issue does not exist.
	GetGitHubIssueFields(ctx context.Context, owner, repo string, number int) (*GitHubIssueFields, error)

	// GetGitHubProjectItemFields reads issue number in owner/repo with the
	// field definitions of project and the issue's values of them. ItemID
	// is empty when the issue is not an item of the project. Returns
	// ErrNotFound when the issue or the project does not exist.
	GetGitHubProjectItemFields(ctx context.Context, owner, repo string, number int, project GitHubProjectRef) (*GitHubIssueFields, error)

	// SetGitHubIssueFieldValues sets native issue field values of the
	// issue with node ID issueID, in one request. Fields not named keep
	// their values.
	SetGitHubIssueFieldValues(ctx context.Context, issueID string, values []GitHubFieldUpdate) error

	// SetGitHubProjectItemFieldValue sets one field of the project item
	// itemID in the project with node ID projectID.
	SetGitHubProjectItemFieldValue(ctx context.Context, projectID, itemID string, value GitHubFieldUpdate) error

	// GetGitHubIssueBody reads the body of issue number in owner/repo.
	// Returns ErrNotFound when the issue does not exist.
	GetGitHubIssueBody(ctx context.Context, owner, repo string, number int) (*GitHubIssueBody, error)

	// UpdateGitHubIssueBody replaces the body of the issue with node ID
	// issueID.
	UpdateGitHubIssueBody(ctx context.Context, issueID, body string) error
}

// GitHubProjectRef names a GitHub Project (v2) by its owner (an
// organization or user login) and number.
type GitHubProjectRef struct {
	Owner  string
	Number int
}

// GitHubIssue identifies the issue a read described, as GitHub reported
// it.
type GitHubIssue struct {
	// IssueID is the issue's node ID.
	IssueID string
	// Repository is the "owner/repo" the issue lives in now, which can
	// differ from the one requested after a rename or transfer.
	Repository string
	// Number is the issue's number in Repository.
	Number int
}

// GitHubIssueFields is an issue with a set of field definitions and the
// issue's values of them: the repository's issue fields, or the fields of
// a project.
type GitHubIssueFields struct {
	GitHubIssue
	// ProjectID and ItemID are the project's node ID and the node ID of
	// the issue's item in it; both are empty for native issue fields, and
	// ItemID is empty when the issue is not an item of the project.
	ProjectID string
	ItemID    string
	// Fields are the field definitions.
	Fields []GitHubFieldDefinition
	// Values are the issue's values, keyed by field ID. A field without a
	// value has no entry.
	Values map[string]GitHubFieldValue
}

// GitHubFieldDefinition is a native issue field or a project field.
type GitHubFieldDefinition struct {
	ID   string
	Name string
	// DataType is GitHub's data type of the field, e.g. "TEXT",
	// "NUMBER", "DATE", "SINGLE_SELECT", or, for a project, one of the
	// other ProjectV2FieldType values such as "ITERATION".
	DataType string
	// Options are the options of a single-select field.
	Options []GitHubFieldOption
}

// GitHub field data types that hold a single typed value.
const (
	GitHubFieldText         = "TEXT"
	GitHubFieldNumber       = "NUMBER"
	GitHubFieldDate         = "DATE"
	GitHubFieldSingleSelect = "SINGLE_SELECT"
)

// GitHubFieldOption is an option of a single-select field.
type GitHubFieldOption struct {
	ID   string
	Name string
}

// GitHubFieldValue is a stored field value. Exactly one of Text, Number,
// Date, or OptionID is set, according to the field's data type.
type GitHubFieldValue struct {
	Text   *string
	Number *float64
	// Date is a YYYY-MM-DD date.
	Date *string
	// OptionID and OptionName are the selected option of a single-select
	// field.
	OptionID   string
	OptionName string
}

// GitHubFieldUpdate is a value to write to a field. Exactly one of Text,
// Number, Date, or OptionID is set, according to the field's data type.
type GitHubFieldUpdate struct {
	FieldID string
	Text    *string
	Number  *float64
	// Date is a YYYY-MM-DD date.
	Date *string
	// OptionID selects an option of a single-select field.
	OptionID string
}

// GitHubIssueBody is an issue with its body.
type GitHubIssueBody struct {
	GitHubIssue
	Body string
}
