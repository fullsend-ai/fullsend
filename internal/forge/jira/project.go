package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// maxPropertyBytes is Jira's entity property value limit: 32,768 bytes.
// A larger value is rejected by this client rather than sent, because
// the Jira gateway skips oversized properties silently when harvesting
// grants.
const maxPropertyBytes = 32768

// projectPropertyKeys is the response of GET /project/{key}/properties:
// the project's entity property keys.
type projectPropertyKeys struct {
	Keys []struct {
		Key string `json:"key"`
	} `json:"keys"`
}

// ProjectExists reports whether projectIDOrKey names a project the
// caller can see. Jira answers 404 both for a missing project and for
// a missing property on an existing one, so a caller that reads a
// project resource and gets a 404 follows it with this check to tell
// the two apart: false means the project is missing or invisible, not
// that the resource is absent. It reads the project's property-key
// list, the lightest project-scoped endpoint.
func (c *LiveClient) ProjectExists(ctx context.Context, projectIDOrKey string) (bool, error) {
	path := fmt.Sprintf("/project/%s/properties", url.PathEscape(projectIDOrKey))
	var keys projectPropertyKeys
	if err := c.do(ctx, http.MethodGet, path, nil, &keys); err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("check project %s: %w", projectIDOrKey, err)
	}
	return true, nil
}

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

// ProjectRoleMembership reports the role-detail lookup for accountID:
// whether it is a direct member of the project role — an actor listed
// as a user, not through a group — and the role's group actors, so a
// caller that finds no direct actor can tell a true non-member from
// one that may still hold the role through a group. Atlassian's v3
// spec documents only 400 and 404 for the role-actor add and remove
// calls, and Jira answers 400 when adding a user who is already a
// member, so callers check membership with this read first and skip
// the mutation when it would duplicate or remove nothing.
func (c *LiveClient) ProjectRoleMembership(ctx context.Context, projectIDOrKey, roleID, accountID string) (ProjectRoleMembership, error) {
	path := fmt.Sprintf("/project/%s/role/%s",
		url.PathEscape(projectIDOrKey), url.PathEscape(roleID))
	var detail ProjectRoleDetail
	if err := c.do(ctx, http.MethodGet, path, nil, &detail); err != nil {
		return ProjectRoleMembership{}, fmt.Errorf("get project role %s on %s: %w", roleID, projectIDOrKey, err)
	}
	var membership ProjectRoleMembership
	for _, actor := range detail.Actors {
		if actor.ActorUser != nil && actor.ActorUser.AccountID == accountID {
			membership.Direct = true
		}
		// The Type-and-ID guard mirrors GetProjectRoleActors, the same
		// parse in the tracker path.
		if actor.Type == "atlassian-group-role-actor" && actor.ActorGroup != nil && actor.ActorGroup.GroupID != "" {
			membership.Groups = append(membership.Groups, *actor.ActorGroup)
		}
	}
	return membership, nil
}

// AddProjectRoleActors adds users (by account ID) to a project role.
// Atlassian documents only 400 and 404 for this call, and Jira answers
// 400 when the user is already a member, so it is not idempotent:
// check membership with ProjectRoleMembership first and skip the add
// for members. Requires the Administer Projects permission.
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
// role. Atlassian documents only 400 and 404 for this call, and Jira
// can answer 400 when the user is not a member, so it is not
// idempotent: check membership with ProjectRoleMembership first and
// skip the removal for non-members. Requires the Administer Projects
// permission.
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
// user whose email address equals the given one, compared
// case-insensitively (email addresses are); zero matches, several
// matches, or an account whose address the caller may not see are all
// errors, because a service-account role membership must bind to one
// unambiguous account. An address the caller cannot see, or that
// several accounts share, is named by account ID instead, by the
// caller.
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
		if !strings.EqualFold(row.EmailAddress, email) || !row.Active {
			continue
		}
		u := row.User
		matches = append(matches, &u)
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, fmt.Errorf("no active Jira user with email address %q was found: check the address, and that the authenticated account may browse users and see email addresses, or name the account by its account ID instead", email)
	default:
		return nil, fmt.Errorf("%d active Jira users match email address %q: name the account by its account ID instead", len(matches), email)
	}
}

// DevelopersRoleName is the project role the jira service-account
// commands add the gateway's service account to by default. A role is
// only a carrier: what authorizes the gateway is the project's
// permission scheme, so the role must grant the service account Browse
// Projects, and the write permissions for write grants.
const DevelopersRoleName = "Developers"

// FindProjectRoleID returns the ID of the project's role named
// roleName, matched case-insensitively (like RolePriority), from the
// role list GET /project/{key}/role maps role names to their URLs. An
// absent role is an error listing the roles the project does have:
// team-managed projects ship Administrator, Member, and Viewer instead
// of Developers, and company-managed projects are not guaranteed a
// Developers role either. Whether the role grants the access the
// gateway needs — Browse Projects at least, plus write permissions for
// write grants — depends on the project's permission scheme, which
// this lookup cannot see.
func (c *LiveClient) FindProjectRoleID(ctx context.Context, projectIDOrKey, roleName string) (string, error) {
	path := fmt.Sprintf("/project/%s/role", url.PathEscape(projectIDOrKey))
	var roleList ProjectRoleList
	if err := c.do(ctx, http.MethodGet, path, nil, &roleList); err != nil {
		return "", fmt.Errorf("list project roles for %s: %w", projectIDOrKey, err)
	}
	for name, roleURL := range roleList {
		if !strings.EqualFold(name, roleName) {
			continue
		}
		idx := strings.LastIndex(roleURL, "/")
		if idx < 0 || idx == len(roleURL)-1 {
			return "", fmt.Errorf("the %q role of project %s has an unparseable URL %q", name, projectIDOrKey, roleURL)
		}
		return roleURL[idx+1:], nil
	}
	names := make([]string, 0, len(roleList))
	for name := range roleList {
		names = append(names, name)
	}
	if len(names) == 0 {
		return "", fmt.Errorf("project %s has no %q role and no roles at all", projectIDOrKey, roleName)
	}
	sort.Strings(names)
	return "", fmt.Errorf("project %s has no %q role; its roles are: %s", projectIDOrKey, roleName, strings.Join(names, ", "))
}
