package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// errInvalidRepoField marks a repository field (ADR 0176) whose value is
// set but is not a repository URL the poller accepts.
var errInvalidRepoField = errors.New("invalid repository URL")

// repoFieldError is a repository field value repoIDFromURL rejects, and
// why. It wraps errInvalidRepoField.
type repoFieldError struct {
	value  string
	reason string
}

func (e *repoFieldError) Error() string {
	return fmt.Sprintf("%s %q: %s", errInvalidRepoField, e.value, e.reason)
}

func (e *repoFieldError) Unwrap() error { return errInvalidRepoField }

// withheld is the error without the value, which may name a private
// repository (ADR 0186 item 7).
func (e *repoFieldError) withheld() string {
	return fmt.Sprintf("%s <withheld>: %s", errInvalidRepoField, e.reason)
}

// repoIDFromURL turns the repository URL of the ADR 0176 field into a
// repository identity for coordination labels: https://<host>/<path>
// becomes <host>/<path>, lowercase. It accepts the variations ADR 0176
// normalizes away (letter case, a .git suffix, a trailing slash, a default
// port) and rejects what it calls a hard error: another scheme, userinfo,
// a query, a fragment, or "." and ".." segments.
func repoIDFromURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", &repoFieldError{raw, "does not parse as a URL"}
	}
	switch {
	case !strings.EqualFold(u.Scheme, "https"):
		return "", &repoFieldError{raw, "not an https URL"}
	case u.User != nil, u.RawQuery != "", u.ForceQuery, u.Fragment != "", u.Opaque != "":
		return "", &repoFieldError{raw, "carries userinfo, a query or a fragment"}
	}
	path := strings.TrimSuffix(strings.ToLower(strings.Trim(u.EscapedPath(), "/")), ".git")
	id := strings.ToLower(withoutDefaultPort(u.Host, u.Scheme) + "/" + path)
	if !validRepoID(id) {
		return "", &repoFieldError{raw, "not a <host>/<path> repository URL"}
	}
	return id, nil
}

// repositoryFieldTarget reads the ADR 0176 repository field of the issue,
// Options.RepositoryURLField, and returns the repository identity it names.
// ok is false when no field is configured or the issue leaves it empty. A
// value that repoIDFromURL rejects returns an error wrapping
// errInvalidRepoField.
func (p *Poller) repositoryFieldTarget(ctx context.Context, issueKey string) (id string, ok bool, err error) {
	field := p.opts.RepositoryURLField
	if field == "" {
		return "", false, nil
	}
	values, err := p.client.GetIssueFieldValues(ctx, issueKey, field)
	if err != nil {
		return "", false, fmt.Errorf("read repository field %s of %s: %w", field, issueKey, err)
	}
	raw, present := values.Values[field]
	if !present || string(raw) == "null" {
		return "", false, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false, fmt.Errorf("repository field %s of %s: %w: the value is not a string", field, issueKey, errInvalidRepoField)
	}
	if strings.TrimSpace(value) == "" {
		return "", false, nil
	}
	id, err = repoIDFromURL(value)
	if err != nil {
		return "", false, fmt.Errorf("repository field %s of %s: %w", field, issueKey, err)
	}
	return id, true, nil
}
