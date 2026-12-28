package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Transition is an action available to the caller in the issue's current workflow.
type Transition struct {
	ID     string                     `json:"id"`
	Name   string                     `json:"name"`
	To     Status                     `json:"to"`
	Fields map[string]TransitionField `json:"fields"`
}

// TransitionField describes a field on a transition screen.
type TransitionField struct {
	Required        bool              `json:"required"`
	HasDefaultValue bool              `json:"hasDefaultValue"`
	AllowedValues   []json.RawMessage `json:"allowedValues"`
}

// ListTransitions returns available actions and their screen field requirements.
func (c *LiveClient) ListTransitions(ctx context.Context, issueIDOrKey string) ([]Transition, error) {
	var result struct {
		Transitions []Transition `json:"transitions"`
	}
	err := c.do(ctx, http.MethodGet, "/issue/"+url.PathEscape(issueIDOrKey)+"/transitions?expand=transitions.fields", nil, &result)
	if err != nil {
		return nil, fmt.Errorf("list transitions for %q: %w", issueIDOrKey, err)
	}
	return result.Transitions, nil
}

// ApplyTransition submits the selected transition's ID, fields and optional
// Markdown comment in one request. Server errors are not retried by do.
// When the request fails after it may have been sent, the issue's status
// is re-read: if it now shows the transition's target status (tr.To) and
// did not before the write, the transition is treated as done; otherwise it
// is submitted once more (see confirmWrite). Statuses are compared by ID,
// which survives a rename, both before the write and in the check; the name
// is compared only when the target's ID or the issue status's ID is empty.
// The comment is part of the same request, so it is applied or not along
// with the transition. A transition without a target status ID or name is
// not checked, and neither is one whose target is the issue's status before
// the write (or when that status cannot be read), since the status cannot
// tell whether it was applied: the outcome-unknown error is returned.
func (c *LiveClient) ApplyTransition(ctx context.Context, issueIDOrKey string, tr Transition, fields map[string]any, comment string) error {
	id := tr.ID
	request := struct {
		Transition map[string]string `json:"transition"`
		Fields     map[string]any    `json:"fields,omitempty"`
		Update     map[string]any    `json:"update,omitempty"`
	}{Transition: map[string]string{"id": id}, Fields: fields}
	if comment != "" {
		adf, err := MarkdownToADF(comment)
		if err != nil {
			return fmt.Errorf("convert transition comment: %w", err)
		}
		request.Update = map[string]any{"comment": []any{map[string]any{"add": map[string]any{"body": adf}}}}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode transition: %w", err)
	}
	path := "/issue/" + url.PathEscape(issueIDOrKey) + "/transitions"
	write := func() (struct{}, error) {
		return struct{}{}, c.do(ctx, http.MethodPost, path, bytes.NewReader(body), nil)
	}
	var find func(context.Context) (struct{}, bool, error)
	if tr.To.ID != "" || tr.To.Name != "" {
		// The status before the write tells whether reaching the target
		// status proves the write applied. A failed read here only
		// disables the check, so the write itself is not blocked.
		if before, err := c.issueStatus(ctx, issueIDOrKey); err == nil && !sameStatus(tr.To, before) {
			find = func(ctx context.Context) (struct{}, bool, error) {
				status, err := c.issueStatus(ctx, issueIDOrKey)
				return struct{}{}, err == nil && sameStatus(tr.To, status), err
			}
		}
	}
	if _, err := confirmWrite(ctx, c, "POST "+path, "transition "+id+" to "+strconv.Quote(tr.To.Name), write, find); err != nil {
		return fmt.Errorf("apply transition %q to %q: %w", id, issueIDOrKey, err)
	}
	return nil
}

// issueStatus returns the issue's current status.
func (c *LiveClient) issueStatus(ctx context.Context, issueIDOrKey string) (Status, error) {
	var issue Issue
	if err := c.do(ctx, http.MethodGet, "/issue/"+url.PathEscape(issueIDOrKey)+"?fields=status", nil, &issue); err != nil {
		return Status{}, fmt.Errorf("get status of %q: %w", issueIDOrKey, err)
	}
	return issue.Fields.Status, nil
}

// sameStatus reports whether got is the status want. It compares IDs, and
// falls back to names only when either ID is empty, so a renamed status is
// still recognized and two statuses that share a name are not confused.
func sameStatus(want, got Status) bool {
	if want.ID != "" && got.ID != "" {
		return want.ID == got.ID
	}
	return want.Name != "" && want.Name == got.Name
}

// Resolution is a Jira issue resolution. The site-default flag is decoded
// from both "default" and "isDefault", so either spelling is honored.
type Resolution struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Default   bool   `json:"default"`
	IsDefault bool   `json:"isDefault"`
}

// DefaultResolution returns the site's default resolution, or nil when the
// site has none. Reading resolutions needs no Jira administrator rights.
func (c *LiveClient) DefaultResolution(ctx context.Context) (*Resolution, error) {
	var page struct {
		Values []Resolution `json:"values"`
	}
	if err := c.do(ctx, http.MethodGet, "/resolution/search?onlyDefault=true", nil, &page); err != nil {
		return nil, fmt.Errorf("get default resolution: %w", err)
	}
	for i := range page.Values {
		r := page.Values[i]
		if (r.Default || r.IsDefault) && strings.TrimSpace(r.ID) != "" {
			return &r, nil
		}
	}
	return nil, nil
}
