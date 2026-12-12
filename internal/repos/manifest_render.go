package repos

import (
	"fmt"
	"reflect"
	"slices"

	"gopkg.in/yaml.v3"
)

// renderManifest returns the content writeManifest stores for m. A manifest
// that LoadManifest read is rendered by splicing only the values that differ
// from the loaded content into the loaded bytes, with the editor `repos set`
// uses, so the comments, key order and indentation of unrelated content are
// kept and no generated header is added (#10298). The result decodes to the
// same data as the full rendering. A manifest built in memory, or loaded from
// a file with no YAML document, gets the full rendering with the generated
// header.
func renderManifest(m *Manifest) ([]byte, error) {
	if m == nil || len(m.LoadedBytes()) == 0 {
		return MarshalWithHeader(m)
	}
	orig := m.LoadedBytes()
	var doc yaml.Node
	if err := yaml.Unmarshal(orig, &doc); err != nil || doc.Kind != yaml.DocumentNode ||
		len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return MarshalWithHeader(m)
	}
	full, err := yaml.Marshal(migratedManifestForMarshal(m))
	if err != nil {
		return nil, fmt.Errorf("marshalling manifest: %w", err)
	}
	var want yaml.Node
	if err := yaml.Unmarshal(full, &want); err != nil {
		return nil, fmt.Errorf("marshalling manifest: %w", err)
	}
	if out, ok := spliceManifestChanges(orig, doc.Content[0], want.Content[0], full); ok {
		return out, nil
	}
	// The changes cannot be spliced (for example through an anchor that an
	// alias elsewhere refers to): render the whole manifest, still without
	// the generated header and with the file's indentation.
	return encodeYAML(&want, detectIndent(doc.Content[0]))
}

// manifestValueEdit sets the value at steps to val, or removes the key or
// entry at steps when val is nil.
type manifestValueEdit struct {
	steps []pathStep
	val   *yaml.Node
}

// spliceManifestChanges applies to orig, whose root mapping is root, the
// edits that turn it into want, the root mapping of full. It reports false
// when an edit cannot be applied or the result does not decode to the same
// data as full.
func spliceManifestChanges(orig []byte, root, want *yaml.Node, full []byte) ([]byte, bool) {
	var edits []manifestValueEdit
	diffManifestMapping(root, want, nil, &edits)
	out := orig
	for _, ed := range edits {
		e, err := newManifestEditor(out)
		if err != nil || e.fresh {
			return nil, false
		}
		p, err := e.plan(describeSteps(ed.steps), ed.steps, ed.val)
		if err != nil || p == nil {
			return nil, false
		}
		if out, err = e.apply(p); err != nil {
			return nil, false
		}
	}
	if !sameYAMLData(out, full) {
		return nil, false
	}
	return out, true
}

// diffManifestMapping records the edits that turn the mapping old into nw.
// Changed and new keys come first, in nw's order, and removed keys last, so
// a mapping is never emptied while keys are still to be added to it.
func diffManifestMapping(old, nw *yaml.Node, steps []pathStep, edits *[]manifestValueEdit) {
	keep := make(map[string]bool, len(nw.Content)/2)
	for i := 0; i+1 < len(nw.Content); i += 2 {
		k := nw.Content[i].Value
		keep[k] = true
		path := appendPathStep(steps, pathStep{kind: stepField, key: k})
		ki := mappingKey(old, k)
		if ki < 0 {
			*edits = append(*edits, manifestValueEdit{steps: path, val: nw.Content[i+1]})
			continue
		}
		diffManifestValue(old.Content[ki+1], nw.Content[i+1], path, edits)
	}
	for i := 0; i+1 < len(old.Content); i += 2 {
		if k := old.Content[i].Value; !keep[k] {
			*edits = append(*edits, manifestValueEdit{steps: appendPathStep(steps, pathStep{kind: stepField, key: k})})
		}
	}
}

// diffManifestValue records the edits that turn old into nw: none when they
// hold the same data, edits inside them when both are block or flow
// mappings or lists of named entries, and otherwise a replacement of the
// whole value.
func diffManifestValue(old, nw *yaml.Node, steps []pathStep, edits *[]manifestValueEdit) {
	switch {
	case sameNodeData(old, nw):
	case old.Kind == yaml.MappingNode && nw.Kind == yaml.MappingNode && !hasMergeKey(old):
		diffManifestMapping(old, nw, steps, edits)
	case old.Kind == yaml.SequenceNode && nw.Kind == yaml.SequenceNode && namedEntries(old) && namedEntries(nw):
		diffManifestEntries(old, nw, steps, edits)
	default:
		*edits = append(*edits, manifestValueEdit{steps: steps, val: nw})
	}
}

// diffManifestEntries records the edits that turn the list of named entries
// old into nw: entries are matched by name, a new entry is appended and a
// dropped one removed after the others are edited.
func diffManifestEntries(old, nw *yaml.Node, steps []pathStep, edits *[]manifestValueEdit) {
	byName := make(map[string]*yaml.Node, len(old.Content))
	for _, item := range old.Content {
		byName[entryName(item)] = item
	}
	keep := make(map[string]bool, len(nw.Content))
	for _, item := range nw.Content {
		name := entryName(item)
		keep[name] = true
		path := appendPathStep(steps, pathStep{kind: stepEntry, key: name})
		prev, ok := byName[name]
		if !ok {
			*edits = append(*edits, manifestValueEdit{steps: path, val: item})
			continue
		}
		diffManifestValue(prev, item, path, edits)
	}
	for _, item := range old.Content {
		if name := entryName(item); !keep[name] {
			*edits = append(*edits, manifestValueEdit{steps: appendPathStep(steps, pathStep{kind: stepEntry, key: name})})
		}
	}
}

// namedEntries reports whether every item of the list seq is a mapping with
// a distinct, non-empty scalar name, as repository entries are.
func namedEntries(seq *yaml.Node) bool {
	seen := make(map[string]bool, len(seq.Content))
	for _, item := range seq.Content {
		name := entryName(item)
		if name == "" || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

// entryName returns the scalar name of the entry mapping item, or "".
func entryName(item *yaml.Node) string {
	if item.Kind != yaml.MappingNode {
		return ""
	}
	ki := mappingKey(item, "name")
	if ki < 0 || item.Content[ki+1].Kind != yaml.ScalarNode {
		return ""
	}
	return item.Content[ki+1].Value
}

func appendPathStep(steps []pathStep, st pathStep) []pathStep {
	return append(slices.Clip(steps), st)
}

// sameNodeData reports whether a and b decode to the same data. A node that
// does not decode is treated as changed; spliceManifestChanges checks the
// whole result.
func sameNodeData(a, b *yaml.Node) bool {
	var av, bv any
	return a.Decode(&av) == nil && b.Decode(&bv) == nil && reflect.DeepEqual(av, bv)
}

// sameYAMLData reports whether the YAML documents a and b decode to the same
// data.
func sameYAMLData(a, b []byte) bool {
	var av, bv any
	return yaml.Unmarshal(a, &av) == nil && yaml.Unmarshal(b, &bv) == nil && reflect.DeepEqual(av, bv)
}
