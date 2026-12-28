package jira

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// GrantPropertyKey is the project entity property key that carries a
// project's fullsend grants: the value tells the Jira gateway
// (github.com/fullsend-ai/jira-gateway) which repositories the project
// grants access to, and at what level. It matches the gateway deploy's
// default grants_property_key; a deployment configured with a
// different key passes --property-key to these commands with the same
// value.
const GrantPropertyKey = "fullsend.grants"

// grantPropertyKeyRe matches the property keys the gateway's config
// accepts for grants_property_key (jira-gateway internal/config).
// ValidPropertyKey mirrors it so the CLI never writes a property the
// gateway cannot be configured to read.
var grantPropertyKeyRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)

// ValidPropertyKey reports whether s is a property key the gateway can
// be configured to read grants from.
func ValidPropertyKey(s string) bool { return grantPropertyKeyRe.MatchString(s) }

// Grant levels, matching the gateway's config package.
const (
	// GrantLevelRead grants read-only access through the gateway.
	GrantLevelRead = "read"
	// GrantLevelWrite grants read-write access through the gateway.
	GrantLevelWrite = "write"
)

// The validation regexes replicate the gateway's internal/config
// package (github.com/fullsend-ai/jira-gateway), which cannot be
// imported from here. A value this package accepts must be a value the
// gateway accepts, or the gateway silently skips the project's
// property; keep them in sync when either changes.
var (
	// grantRepoRe matches "owner/name" repository identities.
	grantRepoRe = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)
	// grantDigitsRe matches positive digit strings without a leading
	// zero, up to 20 digits (GitHub database IDs).
	grantDigitsRe = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	// grantProjectKeyRe matches Jira project keys.
	grantProjectKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)
)

// ValidProjectKey reports whether s has the shape of a Jira project
// key, by the same rule the gateway applies when harvesting grants.
func ValidProjectKey(s string) bool { return grantProjectKeyRe.MatchString(s) }

// ValidRepository reports whether s has the shape of a GitHub
// "owner/name" repository name, by the same rule the gateway applies
// to grant keys.
func ValidRepository(s string) bool { return grantRepoRe.MatchString(s) }

// Grant is one repository's grant: the full identity the Jira gateway
// matches a run's token against — owner/name, the repository's numeric
// database ID, and the owner's numeric database ID — plus the access
// level. Repository is the grant's key in the property value; Entry is
// the part stored under it.
type Grant struct {
	// Repository is the GitHub "owner/name" of the granted repository.
	Repository string
	// RepositoryID is the granted repository's numeric database ID.
	RepositoryID string
	// RepositoryOwnerID is the numeric database ID of the repository's
	// owner (user or organization).
	RepositoryOwnerID string
	// Level is GrantLevelRead or GrantLevelWrite.
	Level string
}

// Validate reports whether the grant's fields carry values the gateway
// accepts: a repository identity of three valid parts and a known level.
func (g Grant) Validate() error {
	if !grantRepoRe.MatchString(g.Repository) {
		return fmt.Errorf("%q is not owner/name", g.Repository)
	}
	if !grantDigitsRe.MatchString(g.RepositoryID) || !grantDigitsRe.MatchString(g.RepositoryOwnerID) {
		return fmt.Errorf("%s: repository_id and repository_owner_id must be positive digit strings without a leading zero", g.Repository)
	}
	if g.Level != GrantLevelRead && g.Level != GrantLevelWrite {
		return fmt.Errorf("%s: level must be %s or %s", g.Repository, GrantLevelRead, GrantLevelWrite)
	}
	return nil
}

// GrantEntry is one repository's entry in a GrantPropertyKey property
// value: the access level and the two numeric IDs that complete the
// repository identity. The repository name is the entry's key in the
// surrounding object, so it is not repeated here.
type GrantEntry struct {
	// Level is GrantLevelRead or GrantLevelWrite.
	Level string `json:"level"`
	// RepositoryID is the granted repository's numeric database ID.
	RepositoryID string `json:"repository_id"`
	// RepositoryOwnerID is the numeric database ID of the repository's
	// owner (user or organization).
	RepositoryOwnerID string `json:"repository_owner_id"`
}

// GrantMap is the value of the GrantPropertyKey property: the grants
// the gateway loads, and the entries it skips. The gateway's reader
// (github.com/fullsend-ai/jira-gateway internal/grants, PR #4) is
// lenient per entry — a malformed entry skips only itself, and the
// property's other entries still load — so a writer must preserve the
// skipped entries verbatim, or it would silently change what the
// gateway serves from the property.
type GrantMap struct {
	// Entries are the grants the gateway loads, keyed by repository.
	Entries map[string]GrantEntry
	// Skipped are the entries the gateway skips, keyed by their key in
	// the property, with their raw JSON preserved verbatim.
	Skipped map[string]json.RawMessage
}

// Entry returns g's entry in a GrantMap.
func (g Grant) Entry() GrantEntry {
	return GrantEntry{
		Level:             g.Level,
		RepositoryID:      g.RepositoryID,
		RepositoryOwnerID: g.RepositoryOwnerID,
	}
}

// Clone returns a copy the caller can mutate without changing m.
func (m GrantMap) Clone() GrantMap {
	entries := make(map[string]GrantEntry, len(m.Entries))
	maps.Copy(entries, m.Entries)
	skipped := make(map[string]json.RawMessage, len(m.Skipped))
	maps.Copy(skipped, m.Skipped)
	return GrantMap{Entries: entries, Skipped: skipped}
}

// SkippedKeys returns the skipped entries' keys in sorted order.
func (m GrantMap) SkippedKeys() []string {
	keys := make([]string, 0, len(m.Skipped))
	for k := range m.Skipped {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Equal reports whether two maps hold the same loaded entries and the
// same skipped values. Skipped values are compared compacted, so an
// encoding difference alone is not a change.
func (m GrantMap) Equal(other GrantMap) bool {
	if !maps.Equal(m.Entries, other.Entries) || len(m.Skipped) != len(other.Skipped) {
		return false
	}
	for key, raw := range m.Skipped {
		otherRaw, ok := other.Skipped[key]
		if !ok || !rawJSONEqual(raw, otherRaw) {
			return false
		}
	}
	return true
}

// MarshalJSON emits one object holding both the loaded entries and the
// skipped ones, so a write preserves what the gateway skips.
func (m GrantMap) MarshalJSON() ([]byte, error) {
	combined := make(map[string]json.RawMessage, len(m.Entries)+len(m.Skipped))
	for repo, entry := range m.Entries {
		data, err := json.Marshal(entry)
		if err != nil {
			return nil, fmt.Errorf("marshal grant entry for %s: %w", repo, err)
		}
		combined[repo] = data
	}
	for key, raw := range m.Skipped {
		if _, ok := combined[key]; ok {
			return nil, fmt.Errorf("grant map holds %q as both an entry and a skipped value", key)
		}
		combined[key] = raw
	}
	return json.Marshal(combined)
}

// ParseGrantMap decodes a GrantPropertyKey property value. It mirrors
// the gateway's reader (github.com/fullsend-ai/jira-gateway
// internal/grants, PR #4): an object keyed by repository, each entry
// strictly an object of exactly the keys level, repository_id, and
// repository_owner_id, each a valid string, with the key a valid
// "owner/name". A malformed entry is returned in Skipped with its raw
// value preserved — the gateway skips only that entry — so a value
// ParseGrantMap accepts is one the gateway harvests in full, and a
// whole-property error means the gateway skips the whole property:
// the value is not valid UTF-8, nests deeper than the gateway's
// 64-level limit (encoding/json alone would allow 10000, and replace
// invalid UTF-8 with U+FFFD), is not an object, is null, is over
// Jira's 32,768-byte property cap, or holds duplicate object keys,
// including keys that differ only in ASCII case (which the gateway's
// strict decoder refuses and encoding/json silently accepts).
func ParseGrantMap(raw json.RawMessage) (GrantMap, error) {
	if len(raw) > maxPropertyBytes {
		return GrantMap{}, fmt.Errorf("the property value is %d bytes, over Jira's %d-byte cap", len(raw), maxPropertyBytes)
	}
	if !utf8.Valid(raw) {
		// The gateway's strict reader refuses the whole value before
		// parsing it; encoding/json would instead replace the bad
		// bytes with U+FFFD — in a key, that would re-key the entry
		// on the next write.
		return GrantMap{}, fmt.Errorf("the property value is not valid UTF-8")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return GrantMap{}, fmt.Errorf("the property value is not an object of grants: %w", err)
	}
	if obj == nil {
		return GrantMap{}, fmt.Errorf("the property value is not an object of grants: it is null")
	}
	if err := checkNoDuplicateKeys(raw); err != nil {
		return GrantMap{}, fmt.Errorf("the property value is not a strict JSON map: %w", err)
	}
	m := GrantMap{Entries: make(map[string]GrantEntry, len(obj))}
	for repo, rawEntry := range obj {
		entry, err := parseGrantEntry(repo, rawEntry)
		if err != nil {
			// The gateway skips only this entry; keep it verbatim so
			// writers preserve it. Skipped stays nil until the first
			// one, so a fully valid map equals its round trip.
			if m.Skipped == nil {
				m.Skipped = make(map[string]json.RawMessage)
			}
			m.Skipped[repo] = rawEntry
			continue
		}
		m.Entries[repo] = entry
	}
	return m, nil
}

// parseGrantEntry decodes one grant entry strictly, by the gateway's
// rules: the key must be a repository name, and the value an object of
// exactly the keys level, repository_id, and repository_owner_id, each
// a valid string. A violation is an error; the caller keeps the entry
// as skipped, because the gateway skips only that entry.
func parseGrantEntry(repo string, rawEntry json.RawMessage) (GrantEntry, error) {
	if !grantRepoRe.MatchString(repo) {
		return GrantEntry{}, fmt.Errorf("%q is not owner/name", repo)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rawEntry, &fields); err != nil {
		return GrantEntry{}, fmt.Errorf("%s: the grant entry is not an object", repo)
	}
	if fields == nil {
		return GrantEntry{}, fmt.Errorf("%s: the grant entry is null", repo)
	}
	if len(fields) != 3 {
		return GrantEntry{}, fmt.Errorf("%s: the grant entry must have exactly the keys level, repository_id, and repository_owner_id", repo)
	}
	var g Grant
	g.Repository = repo
	for key, target := range map[string]*string{
		"level":               &g.Level,
		"repository_id":       &g.RepositoryID,
		"repository_owner_id": &g.RepositoryOwnerID,
	} {
		v, ok := fields[key]
		if !ok {
			return GrantEntry{}, fmt.Errorf("%s: the grant entry is missing the %q key", repo, key)
		}
		if err := json.Unmarshal(v, target); err != nil {
			return GrantEntry{}, fmt.Errorf("%s: the %q value is not a string", repo, key)
		}
	}
	if err := g.Validate(); err != nil {
		return GrantEntry{}, err
	}
	return g.Entry(), nil
}

// checkNoDuplicateKeys reports whether data holds no duplicate object
// keys, including keys that differ only in ASCII case, at any depth.
// The gateway's strict reader refuses such a property wholesale, while
// encoding/json silently accepts it (exact duplicates collapse, and
// case-differing keys stay distinct), so the CLI checks for itself or
// it would bless values the gateway skips entirely.
// maxGrantJSONDepth is the gateway's strictjson.MaxDepth: a property
// whose object and array nesting is deeper than 64 levels (counting
// the top-level object) is skipped whole by the gateway, so
// ParseGrantMap refuses it wholesale too — encoding/json alone would
// allow nesting to 10000 and skip only the offending entry here.
const maxGrantJSONDepth = 64

// checkNoDuplicateKeys walks the value with a stack of open objects
// and arrays, refusing duplicate object keys at any depth, including
// keys that differ only in ASCII case, and nesting deeper than
// maxGrantJSONDepth — both whole-value rules of the gateway's strict
// reader.
func checkNoDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	type frame struct {
		object    bool
		expectKey bool
		keys      map[string]bool
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(stack) == 0 {
			if d, ok := tok.(json.Delim); ok {
				stack = append(stack, frame{object: d == '{', expectKey: d == '{', keys: map[string]bool{}})
			}
			continue
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, frame{object: true, expectKey: true, keys: map[string]bool{}})
			case '[':
				stack = append(stack, frame{keys: map[string]bool{}})
			default: // '}' or ']'
				stack = stack[:len(stack)-1]
				if n := len(stack); n > 0 && stack[n-1].object && !stack[n-1].expectKey {
					stack[n-1].expectKey = true
				}
			}
			// After a push, the stack may have grown past the
			// gateway's limit; after a pop it only shrank. The
			// boundary matches strictjson exactly: 64 open
			// containers load, the 65th does not.
			if len(stack) > maxGrantJSONDepth {
				return fmt.Errorf("the property value nests deeper than %d levels", maxGrantJSONDepth)
			}
		case string:
			n := len(stack)
			if stack[n-1].object {
				if stack[n-1].expectKey {
					key := asciiLower(t)
					if stack[n-1].keys[key] {
						return fmt.Errorf("duplicate object key %q (keys that differ only in ASCII case count as duplicates)", t)
					}
					stack[n-1].keys[key] = true
					stack[n-1].expectKey = false
				} else {
					stack[n-1].expectKey = true
				}
			}
		default:
			// Number, bool, or null: a value. In an object's value
			// slot, the next token is a key again.
			if n := len(stack); n > 0 && stack[n-1].object && !stack[n-1].expectKey {
				stack[n-1].expectKey = true
			}
		}
	}
}

// asciiLower lowercases ASCII letters only, byte for byte, matching
// the gateway's strictjson asciiOnlyLower so the two parsers fold
// keys identically (strings.ToLower would additionally fold
// non-ASCII, rejecting values the gateway accepts).
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c - 'A' + 'a'
		}
	}
	return string(b)
}

// FindEntry returns the stored key and entry for repo, matched with
// strings.EqualFold: GitHub names are case-insensitive, so a key that
// differs only in case is the same repository, and treating it as one
// keeps a writer from storing both spellings — a value the gateway's
// strict reader refuses wholesale.
func (m GrantMap) FindEntry(repo string) (string, GrantEntry, bool) {
	for key, entry := range m.Entries {
		if strings.EqualFold(key, repo) {
			return key, entry, true
		}
	}
	return "", GrantEntry{}, false
}

// FindSkipped returns the stored key of the skipped entry for repo,
// matched with strings.EqualFold like FindEntry.
func (m GrantMap) FindSkipped(repo string) (string, bool) {
	for key := range m.Skipped {
		if strings.EqualFold(key, repo) {
			return key, true
		}
	}
	return "", false
}

// rawJSONEqual reports whether two raw JSON values are equal after
// compaction, so whitespace alone does not make them differ.
func rawJSONEqual(a, b json.RawMessage) bool {
	var ca, cb bytes.Buffer
	if json.Compact(&ca, a) != nil || json.Compact(&cb, b) != nil {
		return bytes.Equal(a, b)
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes())
}
