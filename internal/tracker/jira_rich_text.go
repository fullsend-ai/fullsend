package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
)

var jiraRichTextFieldID = regexp.MustCompile(`^(description|customfield_[0-9]+)$`)

// SetIssueRichTextFields validates visible Jira rich-text fields by ID and
// replaces their ADF documents in one request. It does not merge documents.
func (c *JiraClient) SetIssueRichTextFields(ctx context.Context, project string, number int, docs map[string]json.RawMessage, authorize ProjectAuthorizer) error {
	ids := make([]string, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	updates := make(map[string]any, len(docs))
	for _, id := range ids {
		if !jiraRichTextFieldID.MatchString(id) {
			return fmt.Errorf("%q is not a Jira rich-text field ID: %w", id, ErrFieldInvalid)
		}
		var doc struct {
			Type    string            `json:"type"`
			Version int               `json:"version"`
			Content []json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(docs[id], &doc); err != nil || doc.Type != "doc" || doc.Version != 1 || doc.Content == nil {
			return fmt.Errorf("field %q requires an ADF document (type doc, version 1, content array): %w", id, ErrFieldInvalid)
		}
		updates[id] = docs[id]
	}
	fc, err := c.fieldClient()
	if err != nil {
		return err
	}
	key := issueKey(project, number)
	issue, err := fc.GetIssueFieldValues(ctx, key)
	if err != nil {
		return wrapNotFound(err)
	}
	if err := authorize(issue.Project); err != nil {
		return err
	}
	meta, err := fc.GetEditMeta(ctx, key)
	if err != nil {
		return wrapNotFound(err)
	}
	for _, id := range ids {
		field, ok := meta[id]
		if !ok {
			return fmt.Errorf("field %q is not on the edit screen of issue %s: %w", id, key, ErrFieldUndefined)
		}
		schema := field.Schema
		if schema.Type != "string" || (id != "description" && schema.Custom != "com.atlassian.jira.plugin.system.customfieldtypes:textarea") {
			return fmt.Errorf("field %q is not a Jira rich-text field: %w", id, ErrFieldInvalid)
		}
	}
	return wrapNotFound(fc.UpdateIssueFields(ctx, key, updates))
}
