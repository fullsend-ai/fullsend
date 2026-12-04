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

// maxPropertyBytes is Jira's entity property value limit: 32,768 bytes.
// A larger value is rejected by this client rather than sent, because
// the Jira gateway skips oversized properties silently when harvesting
// grants.
const maxPropertyBytes = 32768

// GetProjectProperty retrieves the value of an entity property on a
// project. Returns forge.ErrNotFound (wrapped) if the project or the
// property does not exist.
func (c *LiveClient) GetProjectProperty(ctx context.Context, projectIDOrKey, propertyKey string) (json.RawMessage, error) {
	path := fmt.Sprintf("/project/%s/properties/%s",
		url.PathEscape(projectIDOrKey), url.PathEscape(propertyKey))
	var prop EntityPropertyValue
	if err := c.do(ctx, http.MethodGet, path, nil, &prop); err != nil {
		return nil, fmt.Errorf("get project property %s on %s: %w", propertyKey, projectIDOrKey, err)
	}
	return prop.Value, nil
}

// SetProjectProperty sets (creates or updates) an entity property on a
// project. Values over Jira's 32,768-byte property limit are rejected
// before the request is sent.
func (c *LiveClient) SetProjectProperty(ctx context.Context, projectIDOrKey, propertyKey string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal project property value: %w", err)
	}
	if len(body) > maxPropertyBytes {
		return fmt.Errorf("the project property value is %d bytes long, but Jira's limit is %d bytes", len(body), maxPropertyBytes)
	}
	path := fmt.Sprintf("/project/%s/properties/%s",
		url.PathEscape(projectIDOrKey), url.PathEscape(propertyKey))
	if err := c.do(ctx, http.MethodPut, path, bytes.NewReader(body), nil); err != nil {
		return fmt.Errorf("set project property %s on %s: %w", propertyKey, projectIDOrKey, err)
	}
	return nil
}

// DeleteProjectProperty removes an entity property from a project.
// Returns forge.ErrNotFound (wrapped) if the project or the property
// does not exist.
func (c *LiveClient) DeleteProjectProperty(ctx context.Context, projectIDOrKey, propertyKey string) error {
	path := fmt.Sprintf("/project/%s/properties/%s",
		url.PathEscape(projectIDOrKey), url.PathEscape(propertyKey))
	if err := c.do(ctx, http.MethodDelete, path, nil, nil); err != nil {
		return fmt.Errorf("delete project property %s on %s: %w", propertyKey, projectIDOrKey, err)
	}
	return nil
}

// roleActorsBody is the request body of POST /project/{key}/role/{id}.
type roleActorsBody struct {
	User []string `json:"user"`
}

// AddProjectRoleActors adds users (by account ID) to a project role.
// Adding an actor who is already a member is a no-op server-side, so
// the call is idempotent at the Jira level. Requires the Administer
// Projects permission.
func (c *LiveClient) AddProjectRoleActors(ctx context.Context, projectIDOrKey, roleID string, accountIDs []string) error {
	if len(accountIDs) == 0 {
		return fmt.Errorf("add project role actors: no account IDs given")
	}
	path := fmt.Sprintf("/project/%s/role/%s",
		url.PathEscape(projectIDOrKey), url.PathEscape(roleID))
	body, err := json.Marshal(roleActorsBody{User: accountIDs})
	if err != nil {
		return fmt.Errorf("marshal role actors: %w", err)
	}
	if err := c.do(ctx, http.MethodPost, path, bytes.NewReader(body), nil); err != nil {
		return fmt.Errorf("add actors to project role %s on %s: %w", roleID, projectIDOrKey, err)
	}
	return nil
}

// RemoveProjectRoleActor removes a user (by account ID) from a project
// role. Removing an actor who is not a member is a no-op server-side.
// Requires the Administer Projects permission.
func (c *LiveClient) RemoveProjectRoleActor(ctx context.Context, projectIDOrKey, roleID, accountID string) error {
	if accountID == "" {
		return fmt.Errorf("remove project role actor: empty account ID")
	}
	path := fmt.Sprintf("/project/%s/role/%s?user=%s",
		url.PathEscape(projectIDOrKey), url.PathEscape(roleID), url.QueryEscape(accountID))
	if err := c.do(ctx, http.MethodDelete, path, nil, nil); err != nil {
		return fmt.Errorf("remove actor %s from project role %s on %s: %w", accountID, roleID, projectIDOrKey, err)
	}
	return nil
}

// userSearchRow is one result of GET /user/search: the User fields plus
// the email address, which Jira includes only when the caller may see
// it. FindUserByEmail matches on it, so an invisible address cannot be
// resolved.
type userSearchRow struct {
	User
	EmailAddress string `json:"emailAddress"`
}

// FindUserByEmail resolves an email address to the Jira user account.
// It queries the user search endpoint and requires exactly one active
// user whose email address equals the given one; zero matches, several
// matches, or an account whose address the caller may not see are all
// errors, because a service-account role membership must bind to one
// unambiguous account.
func (c *LiveClient) FindUserByEmail(ctx context.Context, email string) (*User, error) {
	if email == "" {
		return nil, fmt.Errorf("find user: empty email address")
	}
	path := fmt.Sprintf("/user/search?query=%s", url.QueryEscape(email))
	var rows []userSearchRow
	if err := c.do(ctx, http.MethodGet, path, nil, &rows); err != nil {
		return nil, fmt.Errorf("find user by email address: %w", err)
	}
	var matches []*User
	for _, row := range rows {
		if row.EmailAddress != email || !row.Active {
			continue
		}
		u := row.User
		matches = append(matches, &u)
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, fmt.Errorf("no active Jira user with email address %q was found: check the address, and that the authenticated account may browse users and see email addresses", email)
	default:
		return nil, fmt.Errorf("%d active Jira users match email address %q: resolve the service account's account ID instead", len(matches), email)
	}
}

// DevelopersRoleName is the project role the Jira gateway's service
// account is added to so it can see and act on the project.
const DevelopersRoleName = "Developers"

// FindDevelopersRoleID returns the ID of the project's Developers role,
// from the role list GET /project/{key}/role maps role names to their
// URLs. An absent role is an error: without it the service account
// cannot be granted project access.
func (c *LiveClient) FindDevelopersRoleID(ctx context.Context, projectIDOrKey string) (string, error) {
	path := fmt.Sprintf("/project/%s/role", url.PathEscape(projectIDOrKey))
	var roleList ProjectRoleList
	if err := c.do(ctx, http.MethodGet, path, nil, &roleList); err != nil {
		return "", fmt.Errorf("list project roles for %s: %w", projectIDOrKey, err)
	}
	for roleName, roleURL := range roleList {
		if roleName != DevelopersRoleName {
			continue
		}
		idx := strings.LastIndex(roleURL, "/")
		if idx < 0 || idx == len(roleURL)-1 {
			return "", fmt.Errorf("the Developers role of project %s has an unparseable URL %q", projectIDOrKey, roleURL)
		}
		return roleURL[idx+1:], nil
	}
	return "", fmt.Errorf("project %s has no %q role", projectIDOrKey, DevelopersRoleName)
}
