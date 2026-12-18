package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
)

var jiraRichTextFieldID = regexp.MustCompile(`^(description|customfield_[0-9]+)$`)

// SetIssueRichTextFields validates visible Jira rich-text fields by ID and
// replaces changed ADF documents in one request. It does not merge documents.
func (c *JiraClient) SetIssueRichTextFields(ctx context.Context, project string, number int, docs map[string]json.RawMessage, authorize ProjectAuthorizer) error {
	ids := make([]string, 0, len(docs))
	for id := range docs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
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
	}
	fc, err := c.fieldClient()
	if err != nil {
		return err
	}
	key := issueKey(project, number)
	issue, err := fc.GetIssueFieldValues(ctx, key, ids...)
	if err != nil {
		return wrapNotFound(err)
	}
	if authorize != nil {
		if err := authorize(issue.Project); err != nil {
			return err
		}
	}
	meta, err := fc.GetEditMeta(ctx, key)
	if err != nil {
		return wrapNotFound(err)
	}
	updates := make(map[string]any, len(docs))
	var changedIDs []string
	for _, id := range ids {
		field, ok := meta[id]
		if !ok {
			return fmt.Errorf("field %q is not on the edit screen of issue %s: %w", id, key, ErrFieldUndefined)
		}
		schema := field.Schema
		if schema.Type != "string" || (id != "description" && schema.Custom != "com.atlassian.jira.plugin.system.customfieldtypes:textarea") {
			return fmt.Errorf("field %q is not a Jira rich-text field: %w", id, ErrFieldInvalid)
		}
		if equalJiraADF(issue.Values[id], docs[id]) {
			continue
		}
		updates[id] = docs[id]
		changedIDs = append(changedIDs, fmt.Sprintf("%q", id))
	}
	if len(updates) == 0 {
		return nil
	}
	return jiraFieldUpdateError(fc.UpdateIssueFields(ctx, key, updates), changedIDs)
}

// Compare decoded documents so formatting and object key order do not cause
// a write. Keep numbers lossless so distinct large integers cannot compare equal.
func equalJiraADF(current, requested json.RawMessage) bool {
	decode := func(raw json.RawMessage, dst *any) error {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		return decoder.Decode(dst)
	}
	var a, b any
	return decode(current, &a) == nil && decode(requested, &b) == nil && reflect.DeepEqual(a, b)
}
