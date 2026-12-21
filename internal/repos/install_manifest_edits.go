package repos

import (
	"fmt"
	"reflect"
	"sort"

	"gopkg.in/yaml.v3"
)

// ManifestEdit is one repos.yaml edit that repos install makes, or with
// --dry-run would make, to a repository's entry. Path uses the syntax of
// `fullsend repos set`. Value is the YAML value set at Path, decoded to
// maps, lists and scalars, so it encodes as JSON.
type ManifestEdit struct {
	Owner, Repo string
	Path        string
	Value       any
}

// ManifestEditFunc receives each repos.yaml edit an install step plans for
// a repository, after the step has applied it to the in-memory manifest.
type ManifestEditFunc func(ManifestEdit)

// recordEntryEdits reports to record the edits that took the explicit entry
// of owner/repo in the forgeName section from before to after. A new entry,
// copied from a glob entry, is one edit of the whole entry; an existing
// entry gets one edit per config key whose value changed, in key order.
// Keys the change removed are not reported: the install steps that call it
// only set values. record may be nil.
func recordEntryEdits(record ManifestEditFunc, forgeName, owner, repo string, newEntry bool, before, after RepoEntry) error {
	if record == nil {
		return nil
	}
	entryPath := fmt.Sprintf("%s.repos[%q]", forgeName, after.Name)
	if newEntry {
		value, err := plainYAMLValue(after)
		if err != nil {
			return fmt.Errorf("recording the new manifest entry of %s/%s: %w", owner, repo, err)
		}
		if m, ok := value.(map[string]any); ok {
			// The selector names the entry.
			delete(m, "name")
		}
		record(ManifestEdit{Owner: owner, Repo: repo, Path: entryPath, Value: value})
		return nil
	}
	oldConfig, err := plainYAMLMap(before.Config)
	if err != nil {
		return fmt.Errorf("recording the manifest edit of %s/%s: %w", owner, repo, err)
	}
	newConfig, err := plainYAMLMap(after.Config)
	if err != nil {
		return fmt.Errorf("recording the manifest edit of %s/%s: %w", owner, repo, err)
	}
	keys := make([]string, 0, len(newConfig))
	for k, v := range newConfig {
		if old, ok := oldConfig[k]; !ok || !reflect.DeepEqual(old, v) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		record(ManifestEdit{Owner: owner, Repo: repo, Path: entryPath + ".config." + k, Value: newConfig[k]})
	}
	return nil
}

// plainYAMLValue returns v as repos.yaml holds it: marshaled to YAML, which
// applies the yaml tags and custom marshalers, and decoded to maps, lists
// and scalars.
func plainYAMLValue(v any) (any, error) {
	data, err := yaml.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// plainYAMLMap is plainYAMLValue for a value that encodes as a mapping; an
// empty or null value yields an empty map.
func plainYAMLMap(v any) (map[string]any, error) {
	out, err := plainYAMLValue(v)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return map[string]any{}, nil
	}
	m, ok := out.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected a mapping, got %T", out)
	}
	return m, nil
}
