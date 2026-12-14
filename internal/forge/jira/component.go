package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// ListProjectComponents returns the components defined in a project
// (GET /rest/api/3/project/{projectIdOrKey}/components). The endpoint
// returns every component in one unpaginated response.
func (c *LiveClient) ListProjectComponents(ctx context.Context, projectIDOrKey string) ([]Component, error) {
	var components []Component
	path := "/project/" + url.PathEscape(projectIDOrKey) + "/components"
	if err := c.do(ctx, http.MethodGet, path, nil, &components); err != nil {
		return nil, fmt.Errorf("list components of project %s: %w", projectIDOrKey, err)
	}
	return components, nil
}

// AddIssueComponent adds the project component named name to an issue
// without replacing its other components. Names match exactly. If the
// issue already has the component, no update is sent (and no changelog
// entry is created). Otherwise the component is looked up among the
// components of the project the issue currently belongs to; a name that
// project does not define is an error satisfying forge.IsNotFound, and no
// update is sent.
//
// The update uses Jira's incremental "add" operation, so a component
// association made concurrently by someone else is kept.
//
// authorize, when non-nil, is called with the project key (or ID) the
// issue reports in the very read this operation acts on ("" when it
// reports none), before the component is looked up or any update is sent.
// Its error is returned unchanged and nothing is written. A move between
// that read and the update cannot be guarded.
func (c *LiveClient) AddIssueComponent(ctx context.Context, issueIDOrKey, name string, authorize func(project string) error) error {
	issue, err := c.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return err
	}
	if authorize != nil {
		if err := authorize(issueProject(issue)); err != nil {
			return err
		}
	}
	if _, ok := FindComponent(issue.Fields.Components, name); ok {
		return nil
	}
	project := issueProject(issue)
	if project == "" {
		return fmt.Errorf("add component %q to issue %s: the issue did not report its project", name, issueIDOrKey)
	}
	defined, err := c.ListProjectComponents(ctx, project)
	if err != nil {
		return fmt.Errorf("add component %q to issue %s: %w", name, issueIDOrKey, err)
	}
	component, ok := FindComponent(defined, name)
	if !ok {
		return fmt.Errorf("add component %q to issue %s: project %s defines no component named %q: %w",
			name, issueIDOrKey, project, name, forge.ErrNotFound)
	}
	if err := c.updateIssueComponents(ctx, issueIDOrKey, "add", component); err != nil {
		return fmt.Errorf("add component %q to issue %s: %w", name, issueIDOrKey, err)
	}
	return nil
}

// RemoveIssueComponent removes the component named name from an issue
// without replacing its other components. Names match exactly. If the
// issue does not have the component, no update is sent (and no changelog
// entry is created).
//
// The update uses Jira's incremental "remove" operation, so a component
// association made concurrently by someone else is kept.
//
// authorize is called as in AddIssueComponent, before any update is sent.
func (c *LiveClient) RemoveIssueComponent(ctx context.Context, issueIDOrKey, name string, authorize func(project string) error) error {
	issue, err := c.GetIssue(ctx, issueIDOrKey)
	if err != nil {
		return err
	}
	if authorize != nil {
		if err := authorize(issueProject(issue)); err != nil {
			return err
		}
	}
	component, ok := FindComponent(issue.Fields.Components, name)
	if !ok {
		return nil
	}
	if err := c.updateIssueComponents(ctx, issueIDOrKey, "remove", component); err != nil {
		return fmt.Errorf("remove component %q from issue %s: %w", name, issueIDOrKey, err)
	}
	return nil
}

// updateIssueComponents sends one incremental update operation ("add" or
// "remove") for component on the components field. The component is
// referenced by ID when known, which is unambiguous, and by name
// otherwise.
func (c *LiveClient) updateIssueComponents(ctx context.Context, issueIDOrKey, op string, component Component) error {
	ref := map[string]string{"name": component.Name}
	if component.ID != "" {
		ref = map[string]string{"id": component.ID}
	}
	body, err := json.Marshal(map[string]any{
		"update": map[string]any{"components": []map[string]any{{op: ref}}},
	})
	if err != nil {
		return fmt.Errorf("marshal component update: %w", err)
	}
	return c.do(ctx, http.MethodPut, "/issue/"+url.PathEscape(issueIDOrKey), bytes.NewReader(body), nil)
}

// FindComponent returns the component in components whose name is exactly
// name.
func FindComponent(components []Component, name string) (Component, bool) {
	for _, component := range components {
		if component.Name == name {
			return component, true
		}
	}
	return Component{}, false
}

// issueProject returns the key, or failing that the ID, of the project
// the issue reports it belongs to, or "" when it reports none.
func issueProject(issue *Issue) string {
	if issue.Fields.Project == nil {
		return ""
	}
	if issue.Fields.Project.Key != "" {
		return issue.Fields.Project.Key
	}
	return issue.Fields.Project.ID
}
