package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

var _ Fielder = (*ForgeClient)(nil)

// githubHiddenFieldsPattern matches fullsend's hidden field block in a
// GitHub issue body: an HTML comment, which the rendered issue does not
// show, holding a JSON object of hidden fields keyed by name. The JSON is
// written with HTML escaping, so it never contains the "-->" that would
// end the comment.
var githubHiddenFieldsPattern = regexp.MustCompile(`(?s)<!-- fullsend:fields (.*?) -->`)

// WithGitHubProject returns a copy of c whose visible fields are the
// fields of the GitHub Project (v2) project, on the issue's item in it,
// instead of the repository's native issue fields. Hidden fields are not
// affected.
func (c *ForgeClient) WithGitHubProject(project forge.GitHubProjectRef) *ForgeClient {
	cp := *c
	cp.githubProject = &project
	return &cp
}

func (c *ForgeClient) githubFieldClient() (forge.GitHubIssueFieldClient, error) {
	fc, ok := c.forge.(forge.GitHubIssueFieldClient)
	if !ok {
		return nil, fmt.Errorf("issue fields: %w", ErrNotSupported)
	}
	return fc, nil
}

// GetIssueFields implements Fielder for GitHub. A visible field is a
// native issue field of the repository or, with WithGitHubProject, a field
// of the project, looked up by name or node ID. A hidden field is an entry
// of fullsend's hidden block in the issue body. Each call reads with one
// request (two for project fields).
func (c *ForgeClient) GetIssueFields(ctx context.Context, project string, number int, specs []FieldSpec) ([]*FieldValue, error) {
	hidden, err := checkFieldSpecs(specs)
	if err != nil {
		return nil, err
	}
	gh, err := c.githubFieldClient()
	if err != nil {
		return nil, err
	}
	owner, repo, err := splitProject(project)
	if err != nil {
		return nil, err
	}
	if hidden {
		issue, err := gh.GetGitHubIssueBody(ctx, owner, repo, number)
		if err != nil {
			return nil, wrapNotFound(err)
		}
		stored, _, err := parseGitHubHiddenFields(issue)
		if err != nil {
			return nil, err
		}
		results := make([]*FieldValue, len(specs))
		for i, spec := range specs {
			results[i] = githubHiddenFieldValue(spec, stored)
		}
		return results, nil
	}

	data, err := c.readGitHubFields(ctx, gh, owner, repo, number)
	if err != nil {
		return nil, err
	}
	resolved, err := c.resolveGitHubFieldSpecs(data, specs)
	if err != nil {
		return nil, err
	}
	results := make([]*FieldValue, len(resolved))
	for i, r := range resolved {
		result := &FieldValue{Name: r.spec.Name, Type: r.typ, Storage: c.githubVisibleStorage(), FieldID: r.def.ID, Valid: true}
		stored, ok := data.Values[r.def.ID]
		value, err := decodeGitHubFieldValue(r.def, stored, ok)
		if err != nil {
			result.Valid, result.Reason = false, fmt.Sprintf("field %q: %v", r.spec.Name, err)
		} else {
			result.Value = value
		}
		results[i] = result
	}
	return results, nil
}

// SetIssueFields implements Fielder for GitHub. See GetIssueFields for how
// the fields are resolved. Native issue fields whose value differs are
// written in one request; project fields are written one request each,
// because GitHub has no batch mutation for them. Hidden fields are written
// with one update of the issue body that replaces only the hidden block,
// or appends one when the body has none.
func (c *ForgeClient) SetIssueFields(ctx context.Context, project string, number int, assignments []FieldAssignment, authorize ProjectAuthorizer) ([]*FieldValue, error) {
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
		// Writing an empty value would clear a visible field, and clearing
		// a field is not supported.
		if !hidden && parsed[i] == "" {
			return nil, fmt.Errorf("field %q: an empty value is not supported for a GitHub field, because clearing a field is not supported: %w", a.Spec.Name, ErrFieldInvalid)
		}
	}
	gh, err := c.githubFieldClient()
	if err != nil {
		return nil, err
	}
	owner, repo, err := splitProject(project)
	if err != nil {
		return nil, err
	}
	if hidden {
		return setGitHubHiddenFields(ctx, gh, owner, repo, number, specs, parsed, authorize)
	}

	data, err := c.readGitHubFields(ctx, gh, owner, repo, number)
	if err != nil {
		return nil, err
	}
	if authorize != nil {
		if err := authorize(data.Repository); err != nil {
			return nil, err
		}
	}
	resolved, err := c.resolveGitHubFieldSpecs(data, specs)
	if err != nil {
		return nil, err
	}
	results := make([]*FieldValue, len(resolved))
	var updates []forge.GitHubFieldUpdate
	var changed []int
	for i, r := range resolved {
		update, err := encodeGitHubFieldUpdate(r.def, r.spec.Name, parsed[i])
		if err != nil {
			return nil, err
		}
		results[i] = &FieldValue{Name: r.spec.Name, Type: r.spec.Type, Storage: c.githubVisibleStorage(), FieldID: r.def.ID, Value: parsed[i], Valid: true}
		stored, ok := data.Values[r.def.ID]
		if current, err := decodeGitHubFieldValue(r.def, stored, ok); err == nil && current == parsed[i] &&
			(update.OptionID == "" || stored.OptionID == update.OptionID) {
			continue
		}
		updates = append(updates, update)
		changed = append(changed, i)
	}
	if len(updates) == 0 {
		return results, nil
	}
	if c.githubProject == nil {
		if err := gh.SetGitHubIssueFieldValues(ctx, data.IssueID, updates); err != nil {
			return nil, wrapNotFound(err)
		}
	} else {
		var applied []string
		for j, update := range updates {
			name := results[changed[j]].Name
			if err := gh.SetGitHubProjectItemFieldValue(ctx, data.ProjectID, data.ItemID, update); err != nil {
				err = wrapNotFound(err)
				if len(applied) > 0 {
					return nil, &PartialFieldsError{Applied: applied, Failed: name, Err: err}
				}
				return nil, err
			}
			applied = append(applied, name)
		}
	}
	for _, i := range changed {
		results[i].Changed = true
	}
	return results, nil
}

// githubVisibleStorage is the storage of c's visible fields.
func (c *ForgeClient) githubVisibleStorage() string {
	if c.githubProject != nil {
		return StorageGitHubProjectField
	}
	return StorageGitHubIssueField
}

// githubVisibleSource names where c's visible fields are defined, for
// messages.
func (c *ForgeClient) githubVisibleSource(repository string) string {
	if c.githubProject != nil {
		return fmt.Sprintf("GitHub project %s/%d", c.githubProject.Owner, c.githubProject.Number)
	}
	return fmt.Sprintf("the GitHub issue fields of repository %s", repository)
}

// readGitHubFields reads the issue with c's visible field definitions and
// its values of them. With a project, an issue that is not an item of the
// project is an error: the issue must be added to the project first.
func (c *ForgeClient) readGitHubFields(ctx context.Context, gh forge.GitHubIssueFieldClient, owner, repo string, number int) (*forge.GitHubIssueFields, error) {
	if c.githubProject == nil {
		data, err := gh.GetGitHubIssueFields(ctx, owner, repo, number)
		if err != nil {
			return nil, wrapNotFound(err)
		}
		return data, nil
	}
	data, err := gh.GetGitHubProjectItemFields(ctx, owner, repo, number, *c.githubProject)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	if data.ItemID == "" {
		return nil, fmt.Errorf("issue %s/%s#%d is not an item of %s; add it to the project first",
			owner, repo, number, c.githubVisibleSource(""))
	}
	return data, nil
}

// resolvedGitHubField is a FieldSpec resolved to the field definition it
// names.
type resolvedGitHubField struct {
	spec FieldSpec
	def  forge.GitHubFieldDefinition
	// typ is the type the field is read and written as.
	typ FieldType
}

// resolveGitHubFieldSpecs finds the field definition each spec names and
// checks that each can hold its spec.Type and is of its spec.Kind. Two
// specs naming the same field (e.g. by name and by node ID) are invalid.
func (c *ForgeClient) resolveGitHubFieldSpecs(data *forge.GitHubIssueFields, specs []FieldSpec) ([]resolvedGitHubField, error) {
	resolved := make([]resolvedGitHubField, len(specs))
	byID := map[string]string{}
	for i, spec := range specs {
		def, err := resolveGitHubField(data.Fields, spec.Name, c.githubVisibleSource(data.Repository), c.githubProject != nil)
		if err != nil {
			return nil, err
		}
		typ, ok := githubFieldType(def.DataType)
		if !ok {
			return nil, fmt.Errorf("field %q (%s) has GitHub type %q, which is not readable or writable as string, number, or date: %w",
				spec.Name, def.ID, def.DataType, ErrFieldInvalid)
		}
		if spec.Type != "" && spec.Type != typ {
			return nil, fmt.Errorf("field %q (%s) holds a %s, not a %s: %w", spec.Name, def.ID, typ, spec.Type, ErrFieldInvalid)
		}
		if spec.Kind == FieldKindSelect && def.DataType != forge.GitHubFieldSingleSelect {
			return nil, fmt.Errorf("field %q (%s) is not a %s (GitHub type %s): %w", spec.Name, def.ID, spec.Kind.label(), def.DataType, ErrFieldInvalid)
		}
		if other, dup := byID[def.ID]; dup {
			return nil, fmt.Errorf("fields %q and %q are the same GitHub field (%s): %w", other, spec.Name, def.ID, ErrFieldInvalid)
		}
		byID[def.ID] = spec.Name
		resolved[i] = resolvedGitHubField{spec: spec, def: def, typ: typ}
	}
	return resolved, nil
}

// resolveGitHubField finds the field whose node ID is name or, failing
// that, whose name is name. Exact name matches win over matches that
// differ only in case. No match satisfies ErrFieldUndefined; several
// satisfy ErrFieldInvalid. source names where the fields are defined.
func resolveGitHubField(defs []forge.GitHubFieldDefinition, name, source string, project bool) (forge.GitHubFieldDefinition, error) {
	for _, d := range defs {
		if d.ID == name {
			return d, nil
		}
	}
	var exact, folded []forge.GitHubFieldDefinition
	for _, d := range defs {
		switch {
		case d.Name == name:
			exact = append(exact, d)
		case strings.EqualFold(d.Name, name):
			folded = append(folded, d)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = folded
	}
	switch len(matches) {
	case 0:
		admin := "an organization administrator must create the issue field"
		if project {
			admin = "a project administrator must create the field"
		}
		return forge.GitHubFieldDefinition{}, fmt.Errorf("no field of %s is named %q; %s: %w", source, name, admin, ErrFieldUndefined)
	case 1:
		return matches[0], nil
	}
	ids := make([]string, len(matches))
	for i, d := range matches {
		ids[i] = d.ID
	}
	return forge.GitHubFieldDefinition{}, fmt.Errorf("GitHub field name %q is ambiguous (matches %s); pass one field ID instead: %w",
		name, strings.Join(ids, ", "), ErrFieldInvalid)
}

// githubFieldType returns the FieldType a GitHub field of the given data
// type is read and written as. Other data types (multi-select, iteration,
// and the project's built-in fields such as assignees or labels) are not
// supported.
func githubFieldType(dataType string) (FieldType, bool) {
	switch dataType {
	case forge.GitHubFieldText, forge.GitHubFieldSingleSelect:
		return FieldString, true
	case forge.GitHubFieldNumber:
		return FieldNumber, true
	case forge.GitHubFieldDate:
		return FieldDate, true
	}
	return "", false
}

// decodeGitHubFieldValue decodes the stored value of field def into a
// string, a float64, or nil when the field has no value (ok false). A
// selected option that is no longer one of the field's options is an
// error.
func decodeGitHubFieldValue(def forge.GitHubFieldDefinition, v forge.GitHubFieldValue, ok bool) (any, error) {
	if !ok {
		return nil, nil
	}
	switch def.DataType {
	case forge.GitHubFieldText:
		if v.Text == nil {
			return nil, fmt.Errorf("stored value is not text")
		}
		return *v.Text, nil
	case forge.GitHubFieldNumber:
		if v.Number == nil {
			return nil, fmt.Errorf("stored value is not a number")
		}
		return *v.Number, nil
	case forge.GitHubFieldDate:
		if v.Date == nil {
			return nil, fmt.Errorf("stored value is not a date")
		}
		d, err := ParseFieldValue(FieldDate, *v.Date)
		if err != nil {
			return nil, fmt.Errorf("stored value %q is not a date", *v.Date)
		}
		return d, nil
	case forge.GitHubFieldSingleSelect:
		if v.OptionID == "" {
			return nil, fmt.Errorf("stored value is not a select option")
		}
		for _, o := range def.Options {
			if o.ID == v.OptionID {
				return o.Name, nil
			}
		}
		return nil, fmt.Errorf("option %q is not an allowed value", v.OptionName)
	}
	return nil, fmt.Errorf("GitHub type %q is not supported", def.DataType)
}

// encodeGitHubFieldUpdate encodes a parsed value for field def. A
// single-select value must be exactly the name of one of its options.
func encodeGitHubFieldUpdate(def forge.GitHubFieldDefinition, name string, parsed any) (forge.GitHubFieldUpdate, error) {
	update := forge.GitHubFieldUpdate{FieldID: def.ID}
	switch def.DataType {
	case forge.GitHubFieldText:
		s := parsed.(string)
		update.Text = &s
	case forge.GitHubFieldNumber:
		n := parsed.(float64)
		update.Number = &n
	case forge.GitHubFieldDate:
		d := parsed.(string)
		update.Date = &d
	case forge.GitHubFieldSingleSelect:
		value := parsed.(string)
		for _, o := range def.Options {
			if o.Name == value {
				update.OptionID = o.ID
				return update, nil
			}
		}
		allowed := make([]string, len(def.Options))
		for i, o := range def.Options {
			allowed[i] = fmt.Sprintf("%q", o.Name)
		}
		return update, fmt.Errorf("%q is not an allowed value of field %q (allowed: %s): %w",
			value, name, strings.Join(allowed, ", "), ErrFieldInvalid)
	}
	return update, nil
}

// parseGitHubHiddenFields returns the hidden fields stored in the issue
// body, keyed by name, and the location of the hidden block (nil when the
// body has none). A body with several hidden blocks, or one that is not a
// JSON object, is invalid: it was edited by hand, and writing over it
// could lose values.
func parseGitHubHiddenFields(issue *forge.GitHubIssueBody) (map[string]json.RawMessage, []int, error) {
	locs := githubHiddenFieldsPattern.FindAllStringSubmatchIndex(issue.Body, -1)
	ref := fmt.Sprintf("%s#%d", issue.Repository, issue.Number)
	switch len(locs) {
	case 0:
		return map[string]json.RawMessage{}, nil, nil
	case 1:
	default:
		return nil, nil, fmt.Errorf("the body of issue %s has %d hidden field blocks; remove all but one: %w", ref, len(locs), ErrFieldInvalid)
	}
	loc := locs[0]
	stored := map[string]json.RawMessage{}
	// A JSON null decodes without error into a nil map, which is not an object.
	if err := json.Unmarshal([]byte(issue.Body[loc[2]:loc[3]]), &stored); err != nil || stored == nil {
		return nil, nil, fmt.Errorf("the hidden field block in the body of issue %s is not a JSON object: %w", ref, ErrFieldInvalid)
	}
	return stored, loc[:2], nil
}

// githubHiddenFieldValue returns the hidden field spec names from stored.
func githubHiddenFieldValue(spec FieldSpec, stored map[string]json.RawMessage) *FieldValue {
	result := &FieldValue{Name: spec.Name, Type: spec.Type, Hidden: true, Storage: StorageGitHubIssueBody, FieldID: spec.Name, Valid: true}
	raw, ok := stored[spec.Name]
	if !ok {
		return result
	}
	typ, value, err := decodeHiddenFieldValue(raw)
	if err == nil && spec.Type != "" && typ != spec.Type {
		err = fmt.Errorf("stored as a %s, not a %s", typ, spec.Type)
	}
	if err != nil {
		result.Valid, result.Reason = false, err.Error()
		return result
	}
	result.Type, result.Value = typ, value
	return result
}

// setGitHubHiddenFields writes hidden fields to the hidden block of the
// issue body with one update, leaving the rest of the body and every
// other hidden field unchanged. The issue is read and authorized before
// the write. GitHub has no conditional body update, so an edit made
// between the read and the write is overwritten.
func setGitHubHiddenFields(ctx context.Context, gh forge.GitHubIssueFieldClient, owner, repo string, number int, specs []FieldSpec, parsed []any, authorize ProjectAuthorizer) ([]*FieldValue, error) {
	issue, err := gh.GetGitHubIssueBody(ctx, owner, repo, number)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	if authorize != nil {
		if err := authorize(issue.Repository); err != nil {
			return nil, err
		}
	}
	stored, loc, err := parseGitHubHiddenFields(issue)
	if err != nil {
		return nil, err
	}
	results := make([]*FieldValue, len(specs))
	var changed []int
	for i, spec := range specs {
		results[i] = &FieldValue{Name: spec.Name, Type: spec.Type, Hidden: true, Storage: StorageGitHubIssueBody, FieldID: spec.Name, Value: parsed[i], Valid: true}
		if raw, ok := stored[spec.Name]; ok {
			if typ, current, err := decodeHiddenFieldValue(raw); err == nil && typ == spec.Type && current == parsed[i] {
				continue
			}
		}
		encodedValue, err := json.Marshal(parsed[i])
		if err != nil {
			return nil, fmt.Errorf("marshal hidden field %q: %w", spec.Name, err)
		}
		raw, err := json.Marshal(hiddenFieldValue{Type: spec.Type, Value: encodedValue})
		if err != nil {
			return nil, fmt.Errorf("marshal hidden field %q: %w", spec.Name, err)
		}
		stored[spec.Name] = raw
		changed = append(changed, i)
	}
	if len(changed) == 0 {
		return results, nil
	}
	// encoding/json escapes "<", ">", and "&", so the block cannot end the
	// HTML comment early.
	encoded, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("marshal hidden fields: %w", err)
	}
	block := "<!-- fullsend:fields " + string(encoded) + " -->"
	var body string
	switch {
	case loc != nil:
		body = issue.Body[:loc[0]] + block + issue.Body[loc[1]:]
	case issue.Body == "":
		body = block
	default:
		body = issue.Body + "\n\n" + block
	}
	if err := gh.UpdateGitHubIssueBody(ctx, issue.IssueID, body); err != nil {
		return nil, wrapNotFound(err)
	}
	for _, i := range changed {
		results[i].Changed = true
	}
	return results, nil
}
