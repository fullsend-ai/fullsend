package jira

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// GrantPropertyKey is the project entity property key that carries a
// project's fullsend grants: the value tells the Jira gateway
// (github.com/fullsend-ai/jira-gateway) which repositories the project
// grants access to, and at what level. The key is fixed here so every
// writer produces what the gateway's configured grants_property_key
// expects; a gateway operator who chooses a different key must change
// it there and here together.
const GrantPropertyKey = "fullsend.grants"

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

// GrantMap is the value of the GrantPropertyKey property: every
// repository the project grants access to, keyed by "owner/name". A
// project can grant many repositories, each at its own level.
type GrantMap map[string]GrantEntry

// Entry returns g's entry in a GrantMap.
func (g Grant) Entry() GrantEntry {
	return GrantEntry{
		Level:             g.Level,
		RepositoryID:      g.RepositoryID,
		RepositoryOwnerID: g.RepositoryOwnerID,
	}
}

// Validate reports whether every entry carries values the gateway
// accepts.
func (m GrantMap) Validate() error {
	for repo, entry := range m {
		g := Grant{
			Repository:        repo,
			RepositoryID:      entry.RepositoryID,
			RepositoryOwnerID: entry.RepositoryOwnerID,
			Level:             entry.Level,
		}
		if err := g.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// ParseGrantMap decodes a GrantPropertyKey property value. It applies
// the gateway's strict shape — a JSON object keyed by "owner/name",
// each value an object of exactly the keys level, repository_id, and
// repository_owner_id, each a valid string — so a value ParseGrantMap
// accepts is one the gateway harvests, and one it rejects is a value
// the gateway would silently skip.
func ParseGrantMap(raw json.RawMessage) (GrantMap, error) {
	var obj map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("the property value is not an object of grants: %w", err)
	}
	m := make(GrantMap, len(obj))
	for repo, fields := range obj {
		if !grantRepoRe.MatchString(repo) {
			return nil, fmt.Errorf("%q is not owner/name", repo)
		}
		if len(fields) != 3 {
			return nil, fmt.Errorf("%s: the grant entry must have exactly the keys level, repository_id, and repository_owner_id", repo)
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
				return nil, fmt.Errorf("%s: the grant entry is missing the %q key", repo, key)
			}
			if err := json.Unmarshal(v, target); err != nil {
				return nil, fmt.Errorf("%s: the %q value is not a string", repo, key)
			}
		}
		if err := g.Validate(); err != nil {
			return nil, err
		}
		m[repo] = g.Entry()
	}
	return m, nil
}
