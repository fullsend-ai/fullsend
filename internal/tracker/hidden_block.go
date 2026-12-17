package tracker

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// hiddenFieldsBlockPattern matches fullsend's hidden field block in an
// issue description: an HTML comment, which the rendered issue does not
// show, holding a JSON object of hidden fields keyed by name. Each value
// has the shared hidden field shape [hiddenFieldValue]. The JSON is
// written with HTML escaping, so it never contains the "-->" that would
// end the comment.
var hiddenFieldsBlockPattern = regexp.MustCompile(`(?s)<!-- fullsend:fields (.*?) -->`)

// hiddenFieldsBlock is the hidden field block of an issue description.
type hiddenFieldsBlock struct {
	// stored are the hidden fields, keyed by name.
	stored map[string]json.RawMessage
	// loc is the start and end of the block in the description, or nil
	// when the description has none.
	loc []int
}

// parseHiddenFieldsBlock returns the hidden field block of description.
// ref names the issue in errors. A description with several blocks, or
// one that is not a JSON object, is invalid: it was edited by hand, and
// writing over it could lose values.
func parseHiddenFieldsBlock(description, ref string) (*hiddenFieldsBlock, error) {
	locs := hiddenFieldsBlockPattern.FindAllStringSubmatchIndex(description, -1)
	switch len(locs) {
	case 0:
		return &hiddenFieldsBlock{stored: map[string]json.RawMessage{}}, nil
	case 1:
	default:
		return nil, fmt.Errorf("the description of issue %s has %d hidden field blocks; remove all but one: %w", ref, len(locs), ErrFieldInvalid)
	}
	loc := locs[0]
	stored := map[string]json.RawMessage{}
	// A JSON null decodes without error into a nil map, which is not an object.
	if err := json.Unmarshal([]byte(description[loc[2]:loc[3]]), &stored); err != nil || stored == nil {
		return nil, fmt.Errorf("the hidden field block in the description of issue %s is not a JSON object: %w", ref, ErrFieldInvalid)
	}
	return &hiddenFieldsBlock{stored: stored, loc: loc[:2]}, nil
}

// get returns the hidden field spec names, served from storage.
func (b *hiddenFieldsBlock) get(spec FieldSpec, storage string) *FieldValue {
	result := &FieldValue{Name: spec.Name, Type: spec.Type, Hidden: true, Storage: storage, FieldID: spec.Name, Valid: true}
	raw, ok := b.stored[spec.Name]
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

// set stores value as the hidden field spec names and reports whether
// that changed the block. A value equal to the stored one, with the same
// type, is not a change.
func (b *hiddenFieldsBlock) set(spec FieldSpec, value any) (bool, error) {
	if raw, ok := b.stored[spec.Name]; ok {
		if typ, current, err := decodeHiddenFieldValue(raw); err == nil && typ == spec.Type && current == value {
			return false, nil
		}
	}
	encodedValue, err := json.Marshal(value)
	if err != nil {
		return false, fmt.Errorf("marshal hidden field %q: %w", spec.Name, err)
	}
	raw, err := json.Marshal(hiddenFieldValue{Type: spec.Type, Value: encodedValue})
	if err != nil {
		return false, fmt.Errorf("marshal hidden field %q: %w", spec.Name, err)
	}
	b.stored[spec.Name] = raw
	return true, nil
}

// apply returns description with the block written into it: in place of
// the existing block, or appended when there is none. The rest of the
// description is kept.
func (b *hiddenFieldsBlock) apply(description string) (string, error) {
	// encoding/json escapes "<", ">", and "&", so the block cannot end the
	// HTML comment early.
	encoded, err := json.Marshal(b.stored)
	if err != nil {
		return "", fmt.Errorf("marshal hidden fields: %w", err)
	}
	block := "<!-- fullsend:fields " + string(encoded) + " -->"
	switch {
	case b.loc != nil:
		return description[:b.loc[0]] + block + description[b.loc[1]:], nil
	case description == "":
		return block, nil
	default:
		return description + "\n\n" + block, nil
	}
}
