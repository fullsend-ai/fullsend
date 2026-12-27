package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Field is a field defined on the Jira site, as listed by GET
// /rest/api/3/field. Custom is false for Jira's native (system) fields.
type Field struct {
	ID     string      `json:"id"`
	Key    string      `json:"key,omitempty"`
	Name   string      `json:"name"`
	Custom bool        `json:"custom"`
	Schema FieldSchema `json:"schema"`
}

// FieldSchema describes the value shape of a field. Type is Jira's value
// type, e.g. "number", "string", "option" (single select), "date", or
// "array". Custom is the custom field type key for custom fields.
type FieldSchema struct {
	Type   string `json:"type"`
	Items  string `json:"items,omitempty"`
	System string `json:"system,omitempty"`
	Custom string `json:"custom,omitempty"`
}

// FieldOption is an allowed value of a select field, as reported by the
// issue edit metadata.
type FieldOption struct {
	ID       string `json:"id"`
	Value    string `json:"value"`
	Disabled bool   `json:"disabled,omitempty"`
}

// EditMetaField is a field the issue's edit screen offers, with its
// allowed values when the field is a select.
type EditMetaField struct {
	Key           string        `json:"key"`
	Name          string        `json:"name"`
	Schema        FieldSchema   `json:"schema"`
	AllowedValues []FieldOption `json:"allowedValues,omitempty"`
}

// IssueFieldValues holds the raw values of selected fields of an issue,
// together with the project the issue reports it belongs to.
type IssueFieldValues struct {
	// Project is the key, or failing that the ID, of the issue's project,
	// or "" when the issue reports none.
	Project string
	// Values maps each requested field ID the response carried to its raw
	// JSON value. A field the response omitted is absent.
	Values map[string]json.RawMessage
}

// ListFields returns every field defined on the site (GET
// /rest/api/3/field), native and custom. The endpoint is unpaginated.
func (c *LiveClient) ListFields(ctx context.Context) ([]Field, error) {
	var fields []Field
	if err := c.do(ctx, http.MethodGet, "/field", nil, &fields); err != nil {
		return nil, fmt.Errorf("list fields: %w", err)
	}
	return fields, nil
}

// GetEditMeta returns the fields the issue's edit screen offers, keyed by
// field ID (GET /rest/api/3/issue/{key}/editmeta). A field missing from
// the result cannot be set on the issue through the REST API.
func (c *LiveClient) GetEditMeta(ctx context.Context, issueIDOrKey string) (map[string]EditMetaField, error) {
	var meta struct {
		Fields map[string]EditMetaField `json:"fields"`
	}
	path := "/issue/" + url.PathEscape(issueIDOrKey) + "/editmeta"
	if err := c.do(ctx, http.MethodGet, path, nil, &meta); err != nil {
		return nil, fmt.Errorf("get edit metadata of issue %s: %w", issueIDOrKey, err)
	}
	if meta.Fields == nil {
		meta.Fields = map[string]EditMetaField{}
	}
	return meta.Fields, nil
}

// GetIssueFieldValues reads the raw values of fieldIDs, and the issue's
// project, in one request (GET /rest/api/3/issue/{key}?fields=...).
func (c *LiveClient) GetIssueFieldValues(ctx context.Context, issueIDOrKey string, fieldIDs ...string) (*IssueFieldValues, error) {
	requested := append([]string{"project"}, fieldIDs...)
	path := "/issue/" + url.PathEscape(issueIDOrKey) + "?fields=" + url.QueryEscape(strings.Join(requested, ","))
	var resp struct {
		Fields map[string]json.RawMessage `json:"fields"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, fmt.Errorf("get fields of issue %s: %w", issueIDOrKey, err)
	}
	result := &IssueFieldValues{Values: map[string]json.RawMessage{}}
	if raw, ok := resp.Fields["project"]; ok {
		var project ProjectRef
		if err := json.Unmarshal(raw, &project); err == nil {
			result.Project = project.Key
			if result.Project == "" {
				result.Project = project.ID
			}
		}
	}
	for _, id := range fieldIDs {
		if raw, ok := resp.Fields[id]; ok {
			result.Values[id] = raw
		}
	}
	return result, nil
}

// UpdateIssueFields sets the given fields of an issue (PUT
// /rest/api/3/issue/{key} with a "fields" object). Fields not named in
// values are left unchanged. Values must already be in Jira's encoding
// for each field (e.g. {"id": "10001"} for a single select option).
func (c *LiveClient) UpdateIssueFields(ctx context.Context, issueIDOrKey string, values map[string]any) error {
	body, err := json.Marshal(map[string]any{"fields": values})
	if err != nil {
		return fmt.Errorf("marshal field update: %w", err)
	}
	if err := c.do(ctx, http.MethodPut, "/issue/"+url.PathEscape(issueIDOrKey), bytes.NewReader(body), nil); err != nil {
		return fmt.Errorf("update fields of issue %s: %w", issueIDOrKey, err)
	}
	return nil
}
