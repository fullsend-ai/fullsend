package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// FakeJiraFields is the field state of a FakeJiraClient: the site's
// field definitions, the edit screen, stored field values, and issue
// entity properties. FakeJiraClient.FieldState holds it; a nil
// FieldState is replaced by an empty one on first use.
type FakeJiraFields struct {
	// Defined lists the fields ListFields returns.
	Defined []jira.Field
	// EditMeta is the edit screen of every issue, keyed by field ID.
	EditMeta map[string]jira.EditMetaField
	// Values maps an issue key to its field values, keyed by field ID.
	Values map[string]map[string]json.RawMessage
	// Properties maps an issue key to its entity properties.
	Properties map[string]map[string]json.RawMessage

	// EditMetaError, when non-nil, is returned by GetEditMeta instead.
	EditMetaError error

	// FieldWrites counts UpdateIssueFields calls that were applied;
	// UpdateError, when non-nil, is returned by UpdateIssueFields instead.
	FieldWrites int
	UpdateError error
	// PropertyWrites counts SetEntityProperty calls that were applied;
	// PropertyError, when non-nil, is returned by SetEntityProperty instead
	// once PropertyErrorAfter writes have been applied (0 fails the first).
	PropertyWrites     int
	PropertyError      error
	PropertyErrorAfter int
	// Requests records every field API call, by method name, in order.
	Requests []string
}

var _ jiraFieldClient = (*FakeJiraClient)(nil)

func (f *FakeJiraClient) fields() *FakeJiraFields {
	if f.FieldState == nil {
		f.FieldState = &FakeJiraFields{}
	}
	return f.FieldState
}

// ListFields returns FieldState.Defined.
func (f *FakeJiraClient) ListFields(_ context.Context) ([]jira.Field, error) {
	s := f.fields()
	s.Requests = append(s.Requests, "ListFields")
	return slices.Clone(s.Defined), nil
}

// GetEditMeta returns FieldState.EditMeta for an existing issue.
func (f *FakeJiraClient) GetEditMeta(ctx context.Context, issueIDOrKey string) (map[string]jira.EditMetaField, error) {
	s := f.fields()
	s.Requests = append(s.Requests, "GetEditMeta")
	if s.EditMetaError != nil {
		return nil, s.EditMetaError
	}
	if _, err := f.GetIssue(ctx, issueIDOrKey); err != nil {
		return nil, err
	}
	meta := make(map[string]jira.EditMetaField, len(s.EditMeta))
	for k, v := range s.EditMeta {
		meta[k] = v
	}
	return meta, nil
}

// GetIssueFieldValues returns the stored values of fieldIDs and the
// issue's project key.
func (f *FakeJiraClient) GetIssueFieldValues(ctx context.Context, issueIDOrKey string, fieldIDs ...string) (*jira.IssueFieldValues, error) {
	s := f.fields()
	s.Requests = append(s.Requests, "GetIssueFieldValues")
	issue, err := f.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return nil, err
	}
	result := &jira.IssueFieldValues{Values: map[string]json.RawMessage{}}
	if issue.Fields.Project != nil {
		result.Project = issue.Fields.Project.Key
	}
	for _, id := range fieldIDs {
		if v, ok := s.Values[issueIDOrKey][id]; ok {
			result.Values[id] = v
		} else {
			result.Values[id] = json.RawMessage("null")
		}
	}
	return result, nil
}

// UpdateIssueFields stores values the way Jira echoes them back: a
// {"id": ...} option reference is stored with the option's value from
// the edit screen.
func (f *FakeJiraClient) UpdateIssueFields(ctx context.Context, issueIDOrKey string, values map[string]any) error {
	s := f.fields()
	s.Requests = append(s.Requests, "UpdateIssueFields")
	if _, err := f.GetIssue(ctx, issueIDOrKey); err != nil {
		return err
	}
	if s.UpdateError != nil {
		return s.UpdateError
	}
	if s.Values == nil {
		s.Values = map[string]map[string]json.RawMessage{}
	}
	if s.Values[issueIDOrKey] == nil {
		s.Values[issueIDOrKey] = map[string]json.RawMessage{}
	}
	for id, v := range values {
		if ref, ok := v.(map[string]string); ok {
			for _, o := range s.EditMeta[id].AllowedValues {
				if o.ID == ref["id"] {
					v = o
				}
			}
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		s.Values[issueIDOrKey][id] = raw
	}
	s.FieldWrites++
	return nil
}

// GetEntityProperty returns a stored issue entity property, or a
// not-found error.
func (f *FakeJiraClient) GetEntityProperty(_ context.Context, issueIDOrKey, propertyKey string) (json.RawMessage, error) {
	s := f.fields()
	s.Requests = append(s.Requests, "GetEntityProperty")
	v, ok := s.Properties[issueIDOrKey][propertyKey]
	if !ok {
		return nil, fmt.Errorf("get entity property %s on %s: %w", propertyKey, issueIDOrKey, forge.ErrNotFound)
	}
	return v, nil
}

// SetEntityProperty stores an issue entity property.
func (f *FakeJiraClient) SetEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string, value any) error {
	s := f.fields()
	s.Requests = append(s.Requests, "SetEntityProperty")
	if s.PropertyError != nil && s.PropertyWrites >= s.PropertyErrorAfter {
		return s.PropertyError
	}
	if _, err := f.GetIssue(ctx, issueIDOrKey); err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if s.Properties == nil {
		s.Properties = map[string]map[string]json.RawMessage{}
	}
	if s.Properties[issueIDOrKey] == nil {
		s.Properties[issueIDOrKey] = map[string]json.RawMessage{}
	}
	s.Properties[issueIDOrKey][propertyKey] = raw
	s.PropertyWrites++
	return nil
}
