package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// jiraHiddenFieldPrefix is the issue entity property key prefix under
// which hidden fields are stored: hidden field "x" is property
// "fullsend.field.x".
const jiraHiddenFieldPrefix = "fullsend.field."

// jiraFieldClient is the Jira API surface the Fielder implementation
// needs. Implemented by jira.LiveClient and FakeJiraClient. It is separate
// from jiraClient so fakes that predate field support still satisfy that.
type jiraFieldClient interface {
	ListFields(ctx context.Context) ([]jira.Field, error)
	GetEditMeta(ctx context.Context, issueIDOrKey string) (map[string]jira.EditMetaField, error)
	GetIssueFieldValues(ctx context.Context, issueIDOrKey string, fieldIDs ...string) (*jira.IssueFieldValues, error)
	UpdateIssueFields(ctx context.Context, issueIDOrKey string, values map[string]any) error
	GetEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string) (json.RawMessage, error)
	SetEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string, value any) error
}

var (
	_ jiraFieldClient = (*jira.LiveClient)(nil)
	_ Fielder         = (*JiraClient)(nil)
)

func (c *JiraClient) fieldClient() (jiraFieldClient, error) {
	fc, ok := c.jira.(jiraFieldClient)
	if !ok {
		return nil, fmt.Errorf("issue fields: %w", ErrNotSupported)
	}
	return fc, nil
}

// GetIssueFields implements Fielder. A visible field is a Jira issue field
// looked up by display name or ID, preferring a native field over custom
// fields of the same name. A hidden field is an issue entity property.
// The visible fields of one call are read with one request for the field
// list, one for the issue, and, when a select holds a value, one for the
// edit metadata.
func (c *JiraClient) GetIssueFields(ctx context.Context, project string, number int, specs []FieldSpec) ([]*FieldValue, error) {
	hidden, err := checkFieldSpecs(specs)
	if err != nil {
		return nil, err
	}
	fc, err := c.fieldClient()
	if err != nil {
		return nil, err
	}
	key := issueKey(project, number)
	if hidden {
		return getJiraHiddenFields(ctx, fc, key, specs)
	}

	resolved, err := resolveJiraFieldSpecs(ctx, fc, specs)
	if err != nil {
		return nil, err
	}
	vals, err := fc.GetIssueFieldValues(ctx, key, resolvedFieldIDs(resolved)...)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	results := make([]*FieldValue, len(resolved))
	var options []int // indexes of results holding a select option to validate
	for i, r := range resolved {
		result := &FieldValue{Name: r.spec.Name, Type: r.typ, Storage: StorageJiraField, FieldID: r.field.ID, Valid: true}
		results[i] = result
		value, err := decodeJiraFieldValue(r.field.Schema, vals.Values[r.field.ID])
		if err != nil {
			result.Valid, result.Reason = false, err.Error()
			continue
		}
		result.Value = value
		if r.field.Schema.Type == "option" && value != nil {
			options = append(options, i)
		}
	}
	if len(options) == 0 {
		return results, nil
	}
	// A select option can be disabled after it was chosen; the edit
	// metadata lists only the options still allowed. A field missing from
	// the metadata cannot be checked and is reported as invalid.
	meta, err := fc.GetEditMeta(ctx, key)
	if forge.IsForbidden(err) {
		// The caller may read the issue but not its edit metadata. Keep
		// the values already read; only the selects cannot be checked.
		for _, i := range options {
			result, name := results[i], resolved[i].spec.Name
			value := result.Value.(string)
			result.Value, result.Valid = nil, false
			result.Reason = fmt.Sprintf("option %q of field %q cannot be validated: the caller is not permitted to read the issue's edit metadata", value, name)
		}
		return results, nil
	}
	if err != nil {
		return nil, wrapNotFound(err)
	}
	for _, i := range options {
		result, name := results[i], resolved[i].spec.Name
		value := result.Value.(string)
		if m, ok := meta[result.FieldID]; !ok {
			// Edit metadata omits fields that are off the issue's edit
			// screen or that the caller cannot edit, so the stored option
			// cannot be checked. Do not report it as valid.
			result.Value, result.Valid = nil, false
			result.Reason = fmt.Sprintf("option %q of field %q cannot be validated: the field is not in the issue's edit metadata (it may be off the edit screen, or the caller may lack edit permission)", value, name)
		} else if !jiraOptionAllowed(m.AllowedValues, storedJiraOptionID(vals.Values[result.FieldID]), value) {
			result.Value, result.Valid = nil, false
			result.Reason = fmt.Sprintf("option %q is not an allowed value of field %q", value, name)
		}
	}
	return results, nil
}

// SetIssueFields implements Fielder. See GetIssueFields for how the
// fields are resolved. A visible field that exists on the site but is not
// on the issue's edit screen must be added there by a Jira administrator,
// and yields an error satisfying IsFieldUndefined. The visible fields
// whose value differs are written in one update request.
func (c *JiraClient) SetIssueFields(ctx context.Context, project string, number int, assignments []FieldAssignment, authorize ProjectAuthorizer) ([]*FieldValue, error) {
	specs := make([]FieldSpec, len(assignments))
	for i, a := range assignments {
		specs[i] = a.Spec
	}
	hidden, err := checkFieldSpecs(specs)
	if err != nil {
		return nil, err
	}
	parsed := make([]any, len(assignments))
	for i, a := range assignments {
		if a.Spec.Type == "" {
			return nil, fmt.Errorf("a field type is required to set field %q: %w", a.Spec.Name, ErrFieldInvalid)
		}
		if parsed[i], err = ParseFieldValue(a.Spec.Type, a.Value); err != nil {
			return nil, fmt.Errorf("field %q: %w", a.Spec.Name, err)
		}
		// Jira stores an empty text field as null, so an empty string would
		// never read back as the value that was set. Clearing a visible
		// field is not supported.
		if !hidden && parsed[i] == "" {
			return nil, fmt.Errorf("field %q: an empty value is not supported for a Jira field, because Jira stores it as unset and clearing a field is not supported: %w", a.Spec.Name, ErrFieldInvalid)
		}
	}
	fc, err := c.fieldClient()
	if err != nil {
		return nil, err
	}
	key := issueKey(project, number)
	if hidden {
		return setJiraHiddenFields(ctx, fc, key, specs, parsed, authorize)
	}

	resolved, err := resolveJiraFieldSpecs(ctx, fc, specs)
	if err != nil {
		return nil, err
	}
	vals, err := fc.GetIssueFieldValues(ctx, key, resolvedFieldIDs(resolved)...)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	if authorize != nil {
		if err := authorize(vals.Project); err != nil {
			return nil, err
		}
	}
	meta, err := fc.GetEditMeta(ctx, key)
	if err != nil {
		return nil, wrapNotFound(err)
	}

	results := make([]*FieldValue, len(resolved))
	updates := map[string]any{}
	var changed []int
	var changedNames []string
	for i, r := range resolved {
		field, name := r.field, r.spec.Name
		m, ok := meta[field.ID]
		if !ok {
			return nil, fmt.Errorf("field %q (%s) is not on the edit screen of issue %s; a Jira administrator must add it to the screen for the issue's project and type: %w",
				name, field.ID, key, ErrFieldUndefined)
		}
		encoded := parsed[i]
		// optionID is the resolved ID of a select option; a stored option
		// with the same label but another ID is not the assigned one.
		var optionID string
		if field.Schema.Type == "option" {
			option, ok := findJiraOption(m.AllowedValues, parsed[i].(string))
			if !ok {
				return nil, fmt.Errorf("%q is not an allowed value of field %q (allowed: %s): %w",
					parsed[i], name, jiraAllowedSelectLabels(m.AllowedValues), ErrFieldInvalid)
			}
			encoded = map[string]string{"id": option.ID}
			optionID = option.ID
		}
		results[i] = &FieldValue{Name: name, Type: r.spec.Type, Storage: StorageJiraField, FieldID: field.ID, Value: parsed[i], Valid: true}
		if current, err := decodeJiraFieldValue(field.Schema, vals.Values[field.ID]); err == nil && current == parsed[i] &&
			(optionID == "" || storedJiraOptionID(vals.Values[field.ID]) == optionID) {
			continue
		}
		updates[field.ID] = encoded
		changed = append(changed, i)
		changedNames = append(changedNames, fmt.Sprintf("%q", name))
	}
	if len(updates) == 0 {
		return results, nil
	}
	if err := jiraFieldUpdateError(fc.UpdateIssueFields(ctx, key, updates), changedNames); err != nil {
		return nil, err
	}
	for _, i := range changed {
		results[i].Changed = true
	}
	return results, nil
}

func jiraFieldUpdateError(err error, quotedFields []string) error {
	var apiErr *jira.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest {
		return fmt.Errorf("Jira rejected the value of field(s) %s: %w: %w", strings.Join(quotedFields, ", "), err, ErrFieldInvalid)
	}
	return wrapNotFound(err)
}

// resolvedJiraField is a FieldSpec resolved to the site field it names.
type resolvedJiraField struct {
	spec  FieldSpec
	field jira.Field
	// typ is the type the field is read and written as.
	typ FieldType
}

func resolvedFieldIDs(resolved []resolvedJiraField) []string {
	ids := make([]string, len(resolved))
	for i, r := range resolved {
		ids[i] = r.field.ID
	}
	return ids
}

// resolveJiraFieldSpecs finds the site field each spec names, with one
// field listing, and checks that each can hold its spec.Type and is of
// its spec.Kind. The spec.Type and spec.Kind also pick among custom fields
// sharing a name. Two specs naming the same field (e.g. by name and by
// ID) are invalid.
func resolveJiraFieldSpecs(ctx context.Context, fc jiraFieldClient, specs []FieldSpec) ([]resolvedJiraField, error) {
	fields, err := fc.ListFields(ctx)
	if err != nil {
		return nil, err
	}
	resolved := make([]resolvedJiraField, len(specs))
	byID := map[string]string{}
	for i, spec := range specs {
		field, err := resolveJiraField(fields, spec.Name, spec.Type, spec.Kind)
		if err != nil {
			return nil, err
		}
		typ, ok := jiraFieldType(field.Schema)
		if !ok {
			return nil, fmt.Errorf("field %q (%s) has Jira type %q, which is not readable or writable as string, number, or date: %w",
				spec.Name, field.ID, jiraSchemaLabel(field.Schema), ErrFieldInvalid)
		}
		if spec.Type != "" && spec.Type != typ {
			return nil, fmt.Errorf("field %q (%s) holds a %s, not a %s: %w", spec.Name, field.ID, typ, spec.Type, ErrFieldInvalid)
		}
		if !jiraFieldIsKind(field.Schema, spec.Kind) {
			return nil, fmt.Errorf("field %q (%s) is not a %s (Jira type %q): %w",
				spec.Name, field.ID, spec.Kind.label(), jiraSchemaLabel(field.Schema), ErrFieldInvalid)
		}
		if other, dup := byID[field.ID]; dup {
			return nil, fmt.Errorf("fields %q and %q are the same Jira field (%s): %w", other, spec.Name, field.ID, ErrFieldInvalid)
		}
		byID[field.ID] = spec.Name
		resolved[i] = resolvedJiraField{spec: spec, field: field, typ: typ}
	}
	return resolved, nil
}

// resolveJiraField finds the field whose ID is name or, failing that,
// whose display name is name. Exact name matches win over matches that
// differ only in case. Among name matches a single native field wins over
// custom fields; otherwise exactly one custom field must match. When
// several custom fields match and typ or kind is not empty, the one custom
// field that can be read and written as typ and is of kind wins. No match
// satisfies ErrFieldUndefined; several matches, or none that can hold typ
// and kind, satisfy ErrFieldInvalid. A field named by ID is returned
// whatever its type and kind.
func resolveJiraField(fields []jira.Field, name string, typ FieldType, kind FieldKind) (jira.Field, error) {
	for _, f := range fields {
		if f.ID == name {
			return f, nil
		}
	}
	var exact, folded []jira.Field
	for _, f := range fields {
		switch {
		case f.Name == name:
			exact = append(exact, f)
		case strings.EqualFold(f.Name, name):
			folded = append(folded, f)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = folded
	}
	if len(matches) == 0 {
		return jira.Field{}, fmt.Errorf("no Jira field is named %q; a Jira administrator must create it: %w", name, ErrFieldUndefined)
	}
	var native, custom []jira.Field
	for _, f := range matches {
		if f.Custom {
			custom = append(custom, f)
		} else {
			native = append(native, f)
		}
	}
	candidates := native
	if len(candidates) == 0 {
		candidates = custom
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	if len(native) == 0 && (typ != "" || kind != "") {
		// Several custom fields share the name: keep those that can be
		// read and written as the explicit type and are of the explicit
		// kind.
		var typed []jira.Field
		for _, f := range candidates {
			if t, ok := jiraFieldType(f.Schema); ok && (typ == "" || t == typ) && jiraFieldIsKind(f.Schema, kind) {
				typed = append(typed, f)
			}
		}
		if len(typed) == 1 {
			return typed[0], nil
		}
		if len(typed) == 0 {
			ids := make([]string, len(candidates))
			for i, f := range candidates {
				ids[i] = f.ID
			}
			return jira.Field{}, fmt.Errorf("no Jira field named %q %s (matches %s): %w",
				name, fieldConstraintLabel(typ, kind), strings.Join(ids, ", "), ErrFieldInvalid)
		}
		candidates = typed
	}
	ids := make([]string, len(candidates))
	for i, f := range candidates {
		ids[i] = f.ID
	}
	return jira.Field{}, fmt.Errorf("Jira field name %q is ambiguous (matches %s); pass one field ID instead: %w",
		name, strings.Join(ids, ", "), ErrFieldInvalid)
}

// jiraFieldType returns the FieldType a Jira field is read and written
// as. Rich-text fields (descriptions and multi-line text fields) take
// Atlassian Document Format, not a plain string, so they are not
// supported.
func jiraFieldType(s jira.FieldSchema) (FieldType, bool) {
	switch s.Type {
	case "number":
		return FieldNumber, true
	case "date":
		return FieldDate, true
	case "option":
		return FieldString, true
	case "string":
		if s.System == "description" || s.System == "environment" ||
			s.Custom == "com.atlassian.jira.plugin.system.customfieldtypes:textarea" {
			return "", false
		}
		return FieldString, true
	}
	return "", false
}

// jiraFieldIsKind reports whether a Jira field with schema s is of kind
// (any field is of the empty kind). A Jira single select has schema type
// "option".
func jiraFieldIsKind(s jira.FieldSchema, kind FieldKind) bool {
	switch kind {
	case "":
		return true
	case FieldKindSelect:
		return s.Type == "option"
	}
	return false
}

func jiraSchemaLabel(s jira.FieldSchema) string {
	if s.Type == "" {
		return "unknown"
	}
	if s.Items != "" {
		return s.Type + " of " + s.Items
	}
	return s.Type
}

// decodeJiraFieldValue decodes a raw Jira field value of a field with
// schema s into a string, a float64, or nil for an absent or null value.
func decodeJiraFieldValue(s jira.FieldSchema, raw json.RawMessage) (any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	switch s.Type {
	case "number":
		var n float64
		if err := json.Unmarshal(raw, &n); err != nil {
			return nil, fmt.Errorf("stored value %s is not a number", raw)
		}
		return n, nil
	case "option":
		var o jira.FieldOption
		if err := json.Unmarshal(raw, &o); err != nil || o.Value == "" {
			return nil, fmt.Errorf("stored value %s is not a select option", raw)
		}
		return o.Value, nil
	default:
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return nil, fmt.Errorf("stored value %s is not a string", raw)
		}
		return str, nil
	}
}

// storedJiraOptionID returns the ID of the select option held in raw, or
// "" when there is none.
func storedJiraOptionID(raw json.RawMessage) string {
	var o jira.FieldOption
	if err := json.Unmarshal(raw, &o); err != nil {
		return ""
	}
	return o.ID
}

// jiraOptionAllowed reports whether the stored select option is one of
// options. A stored option is identified by its ID, so a retired option
// that shares its label with an allowed one is not allowed; the label is
// compared only when the stored value carries no ID.
func jiraOptionAllowed(options []jira.FieldOption, storedID, value string) bool {
	for _, o := range options {
		if !o.Disabled && (storedID != "" && o.ID == storedID || storedID == "" && o.Value == value) {
			return true
		}
	}
	return false
}

// findJiraOption returns the unique enabled option whose value matches exactly.
func findJiraOption(options []jira.FieldOption, value string) (jira.FieldOption, bool) {
	var match jira.FieldOption
	for _, o := range options {
		if o.Disabled || o.Value != value {
			continue
		}
		if match.ID != "" || !usableJiraOptionID(o.ID) {
			return jira.FieldOption{}, false
		}
		match = o
	}
	return match, match.ID != ""
}

func usableJiraOptionID(id string) bool {
	return id != "" && strings.TrimSpace(id) == id
}

// List only labels the writer can resolve, in Jira's edit-screen order.
func jiraAllowedSelectLabels(options []jira.FieldOption) string {
	counts := make(map[string]int, len(options))
	for _, o := range options {
		if !o.Disabled {
			counts[o.Value]++
		}
	}
	var allowed []string
	for _, o := range options {
		if !o.Disabled && counts[o.Value] == 1 && usableJiraOptionID(o.ID) {
			allowed = append(allowed, fmt.Sprintf("%q", o.Value))
		}
	}
	return strings.Join(allowed, ", ")
}

// getJiraHiddenFields reads hidden fields from their issue entity
// properties. The issue is read first, once, because Jira answers 404
// both for a missing property and for a missing issue; only the former is
// an unset field.
func getJiraHiddenFields(ctx context.Context, fc jiraFieldClient, key string, specs []FieldSpec) ([]*FieldValue, error) {
	if _, err := fc.GetIssueFieldValues(ctx, key); err != nil {
		return nil, wrapNotFound(err)
	}
	results := make([]*FieldValue, len(specs))
	for i, spec := range specs {
		result, err := getJiraHiddenField(ctx, fc, key, spec)
		if err != nil {
			return nil, err
		}
		results[i] = result
	}
	return results, nil
}

// getJiraHiddenField reads one hidden field from its issue entity
// property.
func getJiraHiddenField(ctx context.Context, fc jiraFieldClient, key string, spec FieldSpec) (*FieldValue, error) {
	propKey := jiraHiddenFieldPrefix + spec.Name
	result := &FieldValue{Name: spec.Name, Type: spec.Type, Hidden: true, Storage: StorageJiraEntityProperty, FieldID: propKey, Valid: true}
	raw, err := fc.GetEntityProperty(ctx, key, propKey)
	if forge.IsNotFound(err) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	stored, value, err := decodeHiddenFieldValue(raw)
	if err == nil && spec.Type != "" && stored != spec.Type {
		err = fmt.Errorf("stored as a %s, not a %s", stored, spec.Type)
	}
	if err != nil {
		result.Valid, result.Reason = false, err.Error()
		return result, nil
	}
	result.Type, result.Value = stored, value
	return result, nil
}

// setJiraHiddenFields writes hidden fields to their issue entity
// properties, leaving every other property unchanged. Jira has no batch
// call for entity properties, so each changed field is its own request.
// The issue is read once, and authorized, before the first write. A
// failure after an earlier field was written returns a *PartialFieldsError.
func setJiraHiddenFields(ctx context.Context, fc jiraFieldClient, key string, specs []FieldSpec, parsed []any, authorize ProjectAuthorizer) ([]*FieldValue, error) {
	vals, err := fc.GetIssueFieldValues(ctx, key)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	if authorize != nil {
		if err := authorize(vals.Project); err != nil {
			return nil, err
		}
	}
	results := make([]*FieldValue, len(specs))
	var applied []string
	for i, spec := range specs {
		result, err := setJiraHiddenField(ctx, fc, key, spec, parsed[i])
		if err != nil {
			if len(applied) > 0 {
				return nil, &PartialFieldsError{Applied: applied, Failed: spec.Name, Err: err}
			}
			return nil, err
		}
		if result.Changed {
			applied = append(applied, spec.Name)
		}
		results[i] = result
	}
	return results, nil
}

// setJiraHiddenField writes one hidden field to its issue entity
// property.
func setJiraHiddenField(ctx context.Context, fc jiraFieldClient, key string, spec FieldSpec, parsed any) (*FieldValue, error) {
	propKey := jiraHiddenFieldPrefix + spec.Name
	result := &FieldValue{Name: spec.Name, Type: spec.Type, Hidden: true, Storage: StorageJiraEntityProperty, FieldID: propKey, Value: parsed, Valid: true}
	raw, err := fc.GetEntityProperty(ctx, key, propKey)
	switch {
	case forge.IsNotFound(err):
	case err != nil:
		return nil, err
	default:
		if stored, current, err := decodeHiddenFieldValue(raw); err == nil && stored == spec.Type && current == parsed {
			return result, nil
		}
	}
	encodedValue, err := json.Marshal(parsed)
	if err != nil {
		return nil, fmt.Errorf("marshal hidden field %q: %w", spec.Name, err)
	}
	if err := fc.SetEntityProperty(ctx, key, propKey, hiddenFieldValue{Type: spec.Type, Value: encodedValue}); err != nil {
		var apiErr *jira.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest {
			return nil, fmt.Errorf("Jira rejected the value of hidden field %q: %w: %w", spec.Name, err, ErrFieldInvalid)
		}
		return nil, wrapNotFound(err)
	}
	result.Changed = true
	return result, nil
}
