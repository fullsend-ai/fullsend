package tracker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// GitLabFieldClient is the tracker client for GitLab with the Fielder
// capability: a ForgeClient (with exact label matching, as GitLab needs)
// whose visible fields are the work item custom fields of an issue and
// whose hidden fields are stored in fullsend's hidden block in the issue
// description. Fields need a forge client implementing
// forge.GitLabWorkItemFieldClient; with any other, the Fielder methods
// return ErrNotSupported.
type GitLabFieldClient struct {
	*ForgeClient
}

var (
	_ Client  = (*GitLabFieldClient)(nil)
	_ Fielder = (*GitLabFieldClient)(nil)
)

// NewGitLabFieldClient returns a GitLabFieldClient backed by fc.
func NewGitLabFieldClient(fc forge.Client) *GitLabFieldClient {
	return &GitLabFieldClient{ForgeClient: NewForgeClient(fc).WithExactLabels()}
}

func (c *GitLabFieldClient) workItemClient() (forge.GitLabWorkItemFieldClient, error) {
	wc, ok := c.forge.(forge.GitLabWorkItemFieldClient)
	if !ok {
		return nil, fmt.Errorf("issue fields: %w", ErrNotSupported)
	}
	return wc, nil
}

// checkGitLabProject checks that project is a full project path
// (namespace/project).
func checkGitLabProject(project string) error {
	if _, _, err := splitProject(project); err != nil {
		return err
	}
	return nil
}

// GetIssueFields implements Fielder. A visible field is a work item custom
// field of the issue, looked up by name or global ID. A hidden field is an
// entry of fullsend's hidden block in the issue description. Each call
// reads the issue with one GraphQL request.
func (c *GitLabFieldClient) GetIssueFields(ctx context.Context, project string, number int, specs []FieldSpec) ([]*FieldValue, error) {
	hidden, err := checkFieldSpecs(specs)
	if err != nil {
		return nil, err
	}
	wc, err := c.workItemClient()
	if err != nil {
		return nil, err
	}
	if err := checkGitLabProject(project); err != nil {
		return nil, err
	}
	item, err := wc.GetGitLabWorkItemFields(ctx, project, number, !hidden)
	if err != nil {
		return nil, wrapGitLabReadError(err)
	}
	ref := fmt.Sprintf("%s#%d", project, number)
	results := make([]*FieldValue, len(specs))
	if hidden {
		block, err := parseHiddenFieldsBlock(item.Description, ref)
		if err != nil {
			return nil, err
		}
		for i, spec := range specs {
			results[i] = block.get(spec, StorageGitLabIssueDescription)
		}
		return results, nil
	}

	resolved, err := resolveGitLabFieldSpecs(item, ref, specs)
	if err != nil {
		return nil, err
	}
	for i, r := range resolved {
		result := &FieldValue{Name: r.spec.Name, Type: r.typ, Storage: StorageGitLabCustomField, FieldID: r.field.Field.ID, Valid: true}
		value, err := decodeGitLabFieldValue(r.field)
		if err != nil {
			result.Valid, result.Reason = false, fmt.Sprintf("field %q: %v", r.spec.Name, err)
		} else {
			result.Value = value
		}
		results[i] = result
	}
	return results, nil
}

// SetIssueFields implements Fielder. See GetIssueFields for how the
// fields are resolved. The issue is read once, and authorized with the
// project GitLab reports for it, before any write. The custom fields
// whose value differs are written in one request. Hidden fields are
// written with one update of the description that replaces only the
// hidden block, or appends one when the description has none.
func (c *GitLabFieldClient) SetIssueFields(ctx context.Context, project string, number int, assignments []FieldAssignment, authorize ProjectAuthorizer) ([]*FieldValue, error) {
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
		// Writing an empty value would clear a custom field, and clearing
		// a field is not supported.
		if !hidden && parsed[i] == "" {
			return nil, fmt.Errorf("field %q: an empty value is not supported for a GitLab custom field, because clearing a field is not supported: %w", a.Spec.Name, ErrFieldInvalid)
		}
	}
	wc, err := c.workItemClient()
	if err != nil {
		return nil, err
	}
	if err := checkGitLabProject(project); err != nil {
		return nil, err
	}
	item, err := wc.GetGitLabWorkItemFields(ctx, project, number, !hidden)
	if err != nil {
		return nil, wrapGitLabReadError(err)
	}
	if authorize != nil {
		if err := authorize(item.ProjectPath); err != nil {
			return nil, err
		}
	}
	ref := fmt.Sprintf("%s#%d", project, number)
	if hidden {
		return setGitLabHiddenFields(ctx, wc, item, ref, specs, parsed)
	}

	resolved, err := resolveGitLabFieldSpecs(item, ref, specs)
	if err != nil {
		return nil, err
	}
	results := make([]*FieldValue, len(resolved))
	var inputs []forge.GitLabCustomFieldInput
	var changed []int
	var changedNames []string
	for i, r := range resolved {
		input, err := encodeGitLabFieldValue(r, parsed[i])
		if err != nil {
			return nil, err
		}
		results[i] = &FieldValue{Name: r.spec.Name, Type: r.spec.Type, Storage: StorageGitLabCustomField, FieldID: r.field.Field.ID, Value: parsed[i], Valid: true}
		if gitLabFieldHolds(r.field, input) {
			continue
		}
		inputs = append(inputs, input)
		changed = append(changed, i)
		changedNames = append(changedNames, fmt.Sprintf("%q", r.spec.Name))
	}
	if len(inputs) == 0 {
		return results, nil
	}
	if err := wc.SetGitLabWorkItemCustomFields(ctx, item.ID, inputs); err != nil {
		var mutErr *forge.GitLabMutationError
		if errors.As(err, &mutErr) {
			return nil, fmt.Errorf("GitLab rejected the value of field(s) %s: %w: %w", strings.Join(changedNames, ", "), err, ErrFieldInvalid)
		}
		return nil, wrapNotFound(err)
	}
	for _, i := range changed {
		results[i].Changed = true
	}
	return results, nil
}

// setGitLabHiddenFields writes hidden fields to the hidden block of the
// work item's description with one update, leaving the rest of the
// description and every other hidden field unchanged. GitLab has no
// conditional description update, so an edit made between the read and
// the write is overwritten.
func setGitLabHiddenFields(ctx context.Context, wc forge.GitLabWorkItemFieldClient, item *forge.GitLabWorkItem, ref string, specs []FieldSpec, parsed []any) ([]*FieldValue, error) {
	block, err := parseHiddenFieldsBlock(item.Description, ref)
	if err != nil {
		return nil, err
	}
	results := make([]*FieldValue, len(specs))
	var changed []int
	for i, spec := range specs {
		results[i] = &FieldValue{Name: spec.Name, Type: spec.Type, Hidden: true, Storage: StorageGitLabIssueDescription, FieldID: spec.Name, Value: parsed[i], Valid: true}
		ok, err := block.set(spec, parsed[i])
		if err != nil {
			return nil, err
		}
		if ok {
			changed = append(changed, i)
		}
	}
	if len(changed) == 0 {
		return results, nil
	}
	description, err := block.apply(item.Description)
	if err != nil {
		return nil, err
	}
	if err := wc.SetGitLabWorkItemDescription(ctx, item.ID, description); err != nil {
		var mutErr *forge.GitLabMutationError
		if errors.As(err, &mutErr) {
			return nil, fmt.Errorf("GitLab rejected the description of issue %s: %w: %w", ref, err, ErrFieldInvalid)
		}
		return nil, wrapNotFound(err)
	}
	for _, i := range changed {
		results[i].Changed = true
	}
	return results, nil
}

// wrapGitLabReadError maps an error from reading a work item: a GitLab
// instance without custom field support is reported as not supported, as
// a work item without the custom fields widget is, and a missing work item
// as not found.
func wrapGitLabReadError(err error) error {
	if forge.IsNotSupported(err) {
		return fmt.Errorf("GitLab does not offer custom fields (custom fields need GitLab Premium or Ultimate 17.11 or later): %w: %w", err, ErrNotSupported)
	}
	return wrapNotFound(err)
}

// resolvedGitLabField is a FieldSpec resolved to the custom field of the
// work item it names.
type resolvedGitLabField struct {
	spec  FieldSpec
	field forge.GitLabCustomFieldValue
	// typ is the type the field is read and written as.
	typ FieldType
}

// resolveGitLabFieldSpecs finds the custom field of item each spec names
// and checks that each can hold its spec.Type and is of its spec.Kind. Two
// specs naming the same field (e.g. by name and by ID) are invalid. A work item without the
// custom fields widget has no custom fields on this GitLab instance or
// tier, which is reported as not supported.
func resolveGitLabFieldSpecs(item *forge.GitLabWorkItem, ref string, specs []FieldSpec) ([]resolvedGitLabField, error) {
	if !item.HasCustomFields {
		return nil, fmt.Errorf("GitLab does not offer custom fields for issue %s (custom fields need GitLab Premium or Ultimate 17.11 or later): %w", ref, ErrNotSupported)
	}
	resolved := make([]resolvedGitLabField, len(specs))
	byID := map[string]string{}
	for i, spec := range specs {
		field, err := resolveGitLabField(item.CustomFields, ref, spec.Name)
		if err != nil {
			return nil, err
		}
		typ, ok := gitLabFieldType(field.Field.FieldType)
		if !ok {
			return nil, fmt.Errorf("field %q (%s) has GitLab type %s, which is not readable or writable as string, number, or date: %w",
				spec.Name, field.Field.ID, field.Field.FieldType, ErrFieldInvalid)
		}
		if spec.Type != "" && spec.Type != typ {
			return nil, fmt.Errorf("field %q (%s) holds a %s, not a %s: %w", spec.Name, field.Field.ID, typ, spec.Type, ErrFieldInvalid)
		}
		if spec.Kind == FieldKindSelect && field.Field.FieldType != forge.GitLabCustomFieldSingleSelect {
			return nil, fmt.Errorf("field %q (%s) is not a %s (GitLab type %s): %w", spec.Name, field.Field.ID, spec.Kind.label(), field.Field.FieldType, ErrFieldInvalid)
		}
		if other, dup := byID[field.Field.ID]; dup {
			return nil, fmt.Errorf("fields %q and %q are the same GitLab custom field (%s): %w", other, spec.Name, field.Field.ID, ErrFieldInvalid)
		}
		byID[field.Field.ID] = spec.Name
		resolved[i] = resolvedGitLabField{spec: spec, field: field, typ: typ}
	}
	return resolved, nil
}

// resolveGitLabField finds the custom field whose global ID is name or,
// failing that, whose name is name. Exact name matches win over matches
// that differ only in case. No match satisfies ErrFieldUndefined; several
// satisfy ErrFieldInvalid.
func resolveGitLabField(fields []forge.GitLabCustomFieldValue, ref, name string) (forge.GitLabCustomFieldValue, error) {
	for _, f := range fields {
		if f.Field.ID == name {
			return f, nil
		}
	}
	var exact, folded []forge.GitLabCustomFieldValue
	for _, f := range fields {
		switch {
		case f.Field.Name == name:
			exact = append(exact, f)
		case strings.EqualFold(f.Field.Name, name):
			folded = append(folded, f)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = folded
	}
	switch len(matches) {
	case 0:
		return forge.GitLabCustomFieldValue{}, fmt.Errorf("no GitLab custom field named %q is available for issue %s; an owner of the top-level group must create it, active and enabled for issues: %w",
			name, ref, ErrFieldUndefined)
	case 1:
		return matches[0], nil
	}
	ids := make([]string, len(matches))
	for i, f := range matches {
		ids[i] = f.Field.ID
	}
	return forge.GitLabCustomFieldValue{}, fmt.Errorf("GitLab custom field name %q is ambiguous (matches %s); pass one field ID instead: %w",
		name, strings.Join(ids, ", "), ErrFieldInvalid)
}

// gitLabFieldType returns the FieldType a GitLab custom field type is read
// and written as. Multi-select fields hold several values, so they are not
// supported.
func gitLabFieldType(fieldType string) (FieldType, bool) {
	switch fieldType {
	case forge.GitLabCustomFieldNumber:
		return FieldNumber, true
	case forge.GitLabCustomFieldText, forge.GitLabCustomFieldSingleSelect:
		return FieldString, true
	}
	return "", false
}

// decodeGitLabFieldValue returns the value of a custom field as a string,
// a float64, or nil when it has none. A selected option that the field no
// longer offers, or several selected options, are invalid.
func decodeGitLabFieldValue(v forge.GitLabCustomFieldValue) (any, error) {
	switch v.Field.FieldType {
	case forge.GitLabCustomFieldNumber:
		if v.Number == nil {
			return nil, nil
		}
		return *v.Number, nil
	case forge.GitLabCustomFieldText:
		if v.Text == nil {
			return nil, nil
		}
		return *v.Text, nil
	case forge.GitLabCustomFieldSingleSelect:
		switch len(v.SelectedOptions) {
		case 0:
			return nil, nil
		case 1:
		default:
			return nil, fmt.Errorf("%d options are selected in a single-select field", len(v.SelectedOptions))
		}
		selected := v.SelectedOptions[0]
		for _, o := range v.Field.SelectOptions {
			if o.ID == selected.ID {
				return o.Value, nil
			}
		}
		return nil, fmt.Errorf("option %q is not an allowed value of the field", selected.Value)
	}
	return nil, fmt.Errorf("GitLab type %s is not supported", v.Field.FieldType)
}

// encodeGitLabFieldValue returns the input that writes value to the
// resolved field. A select value must be the exact value of one of the
// field's options.
func encodeGitLabFieldValue(r resolvedGitLabField, value any) (forge.GitLabCustomFieldInput, error) {
	input := forge.GitLabCustomFieldInput{FieldID: r.field.Field.ID}
	switch r.field.Field.FieldType {
	case forge.GitLabCustomFieldNumber:
		n := value.(float64)
		input.Number = &n
	case forge.GitLabCustomFieldText:
		s := value.(string)
		input.Text = &s
	case forge.GitLabCustomFieldSingleSelect:
		s := value.(string)
		options := r.field.Field.SelectOptions
		for _, o := range options {
			if o.Value == s {
				input.SelectedOptionIDs = []string{o.ID}
				return input, nil
			}
		}
		allowed := make([]string, len(options))
		for i, o := range options {
			allowed[i] = fmt.Sprintf("%q", o.Value)
		}
		return input, fmt.Errorf("%q is not an allowed value of field %q (allowed: %s): %w",
			s, r.spec.Name, strings.Join(allowed, ", "), ErrFieldInvalid)
	}
	return input, nil
}

// gitLabFieldHolds reports whether the custom field already holds the
// value input would write.
func gitLabFieldHolds(v forge.GitLabCustomFieldValue, input forge.GitLabCustomFieldInput) bool {
	switch {
	case input.Number != nil:
		return v.Number != nil && *v.Number == *input.Number
	case input.Text != nil:
		return v.Text != nil && *v.Text == *input.Text
	case len(input.SelectedOptionIDs) == 1:
		return len(v.SelectedOptions) == 1 && v.SelectedOptions[0].ID == input.SelectedOptionIDs[0]
	}
	return false
}
