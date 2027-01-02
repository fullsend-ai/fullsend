package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// CreateIssue creates a new issue on a GitLab project.
// Labels are sent as a comma-separated string per the GitLab API convention.
func (c *LiveClient) CreateIssue(ctx context.Context, owner, repo, title, body string, labels ...string) (*forge.Issue, error) {
	path := fmt.Sprintf("/projects/%s/issues", projectPath(owner, repo))

	payload := map[string]any{
		"title":       title,
		"description": body,
	}
	if len(labels) > 0 {
		payload["labels"] = strings.Join(labels, ",")
	}

	resp, err := c.post(ctx, path, payload)
	if err != nil {
		return nil, fmt.Errorf("create issue: %w", err)
	}

	var result struct {
		ID     int64        `json:"id"`
		IID    int          `json:"iid"`
		Title  string       `json:"title"`
		Desc   string       `json:"description"`
		WebURL string       `json:"web_url"`
		Labels gitlabLabels `json:"labels"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode issue: %w", err)
	}

	return &forge.Issue{
		ID:     result.ID,
		Number: result.IID,
		Title:  result.Title,
		Body:   result.Desc,
		URL:    result.WebURL,
		Labels: result.Labels.strings(),
	}, nil
}

// GetIssue returns an issue by its project-scoped IID. A client built
// WithNoteTarget("merge_requests") reads the merge request with that IID
// instead, reported with IsPullRequest set.
func (c *LiveClient) GetIssue(ctx context.Context, owner, repo string, number int) (*forge.Issue, error) {
	path := fmt.Sprintf("/projects/%s/%s/%d", projectPath(owner, repo), c.noteTarget, number)

	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("get issue #%d: %w", number, err)
	}

	var result struct {
		ID           int64        `json:"id"`
		IID          int          `json:"iid"`
		Title        string       `json:"title"`
		Desc         string       `json:"description"`
		WebURL       string       `json:"web_url"`
		Labels       gitlabLabels `json:"labels"`
		State        string       `json:"state"`
		Confidential bool         `json:"confidential"`
		CreatedAt    string       `json:"created_at"`
		UpdatedAt    string       `json:"updated_at"`
		Author       *struct {
			Username string `json:"username"`
		} `json:"author"`
		Assignees []struct {
			Username string `json:"username"`
		} `json:"assignees"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode issue #%d: %w", number, err)
	}

	var author string
	if result.Author != nil {
		author = result.Author.Username
	}
	assignees := make([]string, 0, len(result.Assignees))
	for _, a := range result.Assignees {
		assignees = append(assignees, a.Username)
	}
	return &forge.Issue{
		ID:            result.ID,
		Number:        result.IID,
		Title:         result.Title,
		Body:          result.Desc,
		URL:           result.WebURL,
		Labels:        result.Labels.strings(),
		IsPullRequest: c.noteTarget == "merge_requests",
		State:         normalizeIssueState(result.State),
		Confidential:  result.Confidential,
		CreatedAt:     result.CreatedAt,
		UpdatedAt:     result.UpdatedAt,
		Author:        author,
		Assignees:     assignees,
	}, nil
}

// normalizeIssueState maps GitLab's "opened" to the forge-neutral "open"
// used by forge.Issue.State; other states pass through.
func normalizeIssueState(state string) string {
	if state == "opened" {
		return forge.IssueStateOpen
	}
	return state
}

// gitlabIssueSearchPageSize is the page size SearchIssuesByTitle requests.
const gitlabIssueSearchPageSize = 100

// gitlabIssueSearchMaxPages is a safety cap on the pages one
// SearchIssuesByTitle call reads, beyond the caller's MaxResults bound.
const gitlabIssueSearchMaxPages = 100

// SearchIssuesByTitle implements forge.Client with the project issues
// API, searching titles only (search with in=title) for issues in q.State.
// GitLab requires every search word to appear in the title, case
// insensitively, so a title containing the terms is never excluded. The
// result is complete only when the last page was read: a page shorter
// than the page size, or an empty X-Next-Page header. A listing stopped
// by q.MaxResults or the page cap is incomplete. Results are ordered by
// creation time so pages do not shift as issues are updated.
func (c *LiveClient) SearchIssuesByTitle(ctx context.Context, owner, repo string, q forge.IssueTitleQuery) (*forge.IssueSearchResult, error) {
	if q.MaxResults <= 0 {
		return nil, fmt.Errorf("search issues: MaxResults must be positive, got %d", q.MaxResults)
	}
	var state string
	switch q.State {
	case forge.IssueStateOpen:
		state = "opened"
	case forge.IssueStateClosed:
		state = "closed"
	case forge.IssueStateAll:
		state = "all"
	default:
		return nil, fmt.Errorf("search issues: unsupported state %q", q.State)
	}

	result := &forge.IssueSearchResult{Issues: []forge.Issue{}}
	proj := projectPath(owner, repo)
	for page := 1; page <= gitlabIssueSearchMaxPages; page++ {
		params := url.Values{}
		if len(q.Terms) > 0 {
			params.Set("search", strings.Join(q.Terms, " "))
			params.Set("in", "title")
		}
		params.Set("state", state)
		params.Set("order_by", "created_at")
		params.Set("sort", "asc")
		params.Set("per_page", strconv.Itoa(gitlabIssueSearchPageSize))
		params.Set("page", strconv.Itoa(page))
		resp, err := c.get(ctx, fmt.Sprintf("/projects/%s/issues?%s", proj, params.Encode()))
		if err != nil {
			return nil, fmt.Errorf("search issues page %d: %w", page, err)
		}
		var raw []struct {
			ID     int64  `json:"id"`
			IID    int    `json:"iid"`
			Title  string `json:"title"`
			WebURL string `json:"web_url"`
			State  string `json:"state"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode issue search page %d: %w", page, err)
		}
		for _, item := range raw {
			if len(result.Issues) >= q.MaxResults {
				return result, nil
			}
			result.Issues = append(result.Issues, forge.Issue{
				ID:     item.ID,
				Number: item.IID,
				Title:  item.Title,
				URL:    item.WebURL,
				State:  normalizeIssueState(item.State),
			})
		}
		nextPage, hasNextHeader := resp.Header["X-Next-Page"]
		if len(raw) < gitlabIssueSearchPageSize || (hasNextHeader && strings.Join(nextPage, "") == "") {
			result.Complete = true
			return result, nil
		}
	}
	return result, nil
}

// ListOpenIssues returns open issues for a project, optionally filtered by labels.
// Paginates automatically until all matching issues are retrieved.
func (c *LiveClient) ListOpenIssues(ctx context.Context, owner, repo string, labelFilter ...string) ([]forge.Issue, error) {
	var result []forge.Issue

	proj := projectPath(owner, repo)
	for page := 1; page <= 100; page++ {
		params := url.Values{}
		params.Set("state", "opened")
		params.Set("per_page", "100")
		params.Set("page", fmt.Sprintf("%d", page))
		if len(labelFilter) > 0 {
			params.Set("labels", strings.Join(labelFilter, ","))
		}
		path := fmt.Sprintf("/projects/%s/issues?%s", proj, params.Encode())

		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list open issues page %d: %w", page, err)
		}

		var raw []struct {
			ID     int64        `json:"id"`
			IID    int          `json:"iid"`
			Title  string       `json:"title"`
			Desc   string       `json:"description"`
			WebURL string       `json:"web_url"`
			Labels gitlabLabels `json:"labels"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode open issues page %d: %w", page, err)
		}

		for _, item := range raw {
			result = append(result, forge.Issue{
				ID:     item.ID,
				Number: item.IID,
				Title:  item.Title,
				Body:   item.Desc,
				URL:    item.WebURL,
				Labels: item.Labels.strings(),
			})
		}

		if len(raw) < 100 {
			break
		}
	}

	return result, nil
}

// CloseIssue closes an issue by setting its state_event to "close".
func (c *LiveClient) CloseIssue(ctx context.Context, owner, repo string, number int) error {
	path := fmt.Sprintf("/projects/%s/issues/%d", projectPath(owner, repo), number)
	resp, err := c.put(ctx, path, map[string]string{"state_event": "close"})
	if err != nil {
		return fmt.Errorf("close issue #%d: %w", number, err)
	}
	resp.Body.Close()
	return nil
}

// UpdateIssueBody replaces an issue's description.
func (c *LiveClient) UpdateIssueBody(ctx context.Context, owner, repo string, number int, body string) error {
	path := fmt.Sprintf("/projects/%s/issues/%d", projectPath(owner, repo), number)
	resp, err := c.put(ctx, path, map[string]string{"description": body})
	if err != nil {
		return fmt.Errorf("update issue #%d description: %w", number, err)
	}
	resp.Body.Close()
	return nil
}

// AddIssueLabels atomically appends labels to an existing issue using
// GitLab's add_labels parameter, avoiding the read-modify-write race of
// replacing the full label set. The response body is not inspected, so an
// unreadable 2xx body cannot turn an applied label into an error.
func (c *LiveClient) AddIssueLabels(ctx context.Context, owner, repo string, number int, newLabels ...string) error {
	path := fmt.Sprintf("/projects/%s/issues/%d", projectPath(owner, repo), number)
	_, err := c.addLabels(ctx, path, fmt.Sprintf("issue #%d", number), newLabels, false)
	return err
}

// addLabels sends GitLab's add_labels parameter to path and owns the
// response body. When verify is false the body is closed unread. When it
// is true, addLabels returns the object's labels from the response; a nil
// result means the response carried no labels to verify against (204,
// empty body, missing or null field). An empty non-nil result means the
// response reported that no labels are on the object. A label that does
// not already exist in the project is created automatically when the
// caller may create labels.
func (c *LiveClient) addLabels(ctx context.Context, path, object string, newLabels []string, verify bool) ([]string, error) {
	if len(newLabels) == 0 {
		return nil, nil
	}

	resp, err := c.put(ctx, path, map[string]string{
		"add_labels": strings.Join(newLabels, ","),
	})
	if err != nil {
		return nil, fmt.Errorf("add labels to %s: %w", object, err)
	}
	if !verify || resp.StatusCode == http.StatusNoContent {
		resp.Body.Close()
		return nil, nil
	}

	var result struct {
		Labels *gitlabLabels `json:"labels"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, fmt.Errorf("decode labels for %s: %w", object, err)
	}
	if result.Labels == nil {
		return nil, nil
	}
	return result.Labels.strings(), nil
}

// newLabelColor is the color EnsureLabel gives a label it creates. GitLab
// requires a color on label creation.
const newLabelColor = "#ededed"

// EnsureLabel creates a project label. GitLab answers 409 Conflict when
// the label exists; that is success.
func (c *LiveClient) EnsureLabel(ctx context.Context, owner, repo, name string) error {
	path := fmt.Sprintf("/projects/%s/labels", projectPath(owner, repo))
	resp, err := c.post(ctx, path, map[string]string{"name": name, "color": newLabelColor})
	if err != nil {
		if errors.Is(err, forge.ErrAlreadyExists) {
			return nil
		}
		return fmt.Errorf("create label %q: %w", name, err)
	}
	resp.Body.Close()
	return nil
}

// maxLabelSearchPages bounds the label search in LabelExists.
const maxLabelSearchPages = 20

// LabelExists reports whether the project, or one of its ancestor groups,
// has a label named exactly name. GitLab's search matches substrings, so
// the results are compared exactly; the label-by-title endpoint is not
// used because it reads an all-digit name as a label ID.
func (c *LiveClient) LabelExists(ctx context.Context, owner, repo, name string) (bool, error) {
	proj := projectPath(owner, repo)
	for page := 1; page <= maxLabelSearchPages; page++ {
		q := url.Values{}
		q.Set("search", name)
		q.Set("include_ancestor_groups", "true")
		q.Set("per_page", "100")
		q.Set("page", strconv.Itoa(page))
		resp, err := c.get(ctx, fmt.Sprintf("/projects/%s/labels?%s", proj, q.Encode()))
		if err != nil {
			return false, fmt.Errorf("search labels for %q: %w", name, err)
		}
		var labels []struct {
			Name string `json:"name"`
		}
		if err := decodeJSON(resp, &labels); err != nil {
			return false, fmt.Errorf("decode labels for %q: %w", name, err)
		}
		for _, l := range labels {
			if l.Name == name {
				return true, nil
			}
		}
		if len(labels) < 100 {
			return false, nil
		}
	}
	return false, fmt.Errorf("search labels for %q: %w", name, forge.ErrPaginationLimit)
}

// CreateLabel creates a project label with def's metadata. GitLab answers
// 409 Conflict when the label exists; the returned error then wraps
// forge.ErrAlreadyExists and the existing label is unchanged.
func (c *LiveClient) CreateLabel(ctx context.Context, owner, repo string, def forge.LabelDefinition) error {
	color := newLabelColor
	if def.Color != "" {
		color = "#" + def.Color
	}
	body := map[string]string{"name": def.Name, "color": color}
	if def.Description != "" {
		body["description"] = def.Description
	}
	resp, err := c.post(ctx, fmt.Sprintf("/projects/%s/labels", projectPath(owner, repo)), body)
	if err != nil {
		return fmt.Errorf("create label %q: %w", def.Name, err)
	}
	resp.Body.Close()
	return nil
}

// noteableMemoryLimit bounds how many note→parent associations the client
// remembers. Long-lived callers observe many notes (every ListIssueComments
// call remembers each listed note); the oldest associations are evicted
// first, and an evicted note falls back to the documented project scan.
const noteableMemoryLimit = 4096

// noteParent records which noteable (issue or merge request) a note lives
// on. parentType is the noteable-type segment of the Notes API URL
// ("issues" or "merge_requests") — the same vocabulary as
// WithNoteTarget and the GitLabExtensions methods.
type noteParent struct {
	parentType string
	parentIID  int
}

// rememberNoteable records that noteID lives on parentType/parentIID, so a
// later ID-only note operation (GetIssueComment, UpdateIssueComment,
// DeleteIssueComment) can address the Notes API directly instead of
// scanning the project for the note's parent (#10276: run completion
// performs the update and the delete under one finalizer deadline, and two
// project scans there can exhaust it). GitLab note IDs are unique across
// the instance, so no project is part of the key. Called on every
// successful note observation: list, create, direct fetch and direct
// update/delete.
func (c *LiveClient) rememberNoteable(parentType string, parentIID, noteID int) {
	c.noteMu.Lock()
	defer c.noteMu.Unlock()
	if c.noteParents == nil {
		c.noteParents = make(map[int]noteParent)
	}
	if _, exists := c.noteParents[noteID]; !exists {
		if len(c.noteOrder) >= noteableMemoryLimit {
			oldest := c.noteOrder[0]
			c.noteOrder = c.noteOrder[1:]
			delete(c.noteParents, oldest)
		}
		c.noteOrder = append(c.noteOrder, noteID)
	}
	c.noteParents[noteID] = noteParent{parentType: parentType, parentIID: parentIID}
}

// knownNoteable returns the IID of the noteable that noteID lives on when
// the client previously observed the note on this client's noteable type
// (c.noteTarget) — the only type the ID-only note operations address. It
// reports false when the note is unknown, or was only observed on the
// other noteable type (possible via the GitLabExtensions methods, whose
// callers pass an explicit parentType that may differ from noteTarget); in
// both cases the caller falls back to the documented project scan.
func (c *LiveClient) knownNoteable(noteID int) (int, bool) {
	c.noteMu.Lock()
	defer c.noteMu.Unlock()
	parent, ok := c.noteParents[noteID]
	if !ok || parent.parentType != c.noteTarget {
		return 0, false
	}
	return parent.parentIID, true
}

// ListIssueComments returns all notes on an issue or merge request, sorted
// ascending. GitLab calls comments "notes". The target type (issue vs MR) is
// controlled by WithNoteTarget. It returns an error wrapping
// forge.ErrPaginationLimit rather than a partial listing when the page cap
// is reached. System notes — GitLab's own bookkeeping
// entries ("mentioned in merge request !N", label changes, …) — are not
// user comments: GitLab refuses to update them, so they stay out of the
// listing and can never become a run's rewrite target or a fold candidate
// (mr.go skips them for the same reason).
func (c *LiveClient) ListIssueComments(ctx context.Context, owner, repo string, number int) ([]forge.IssueComment, error) {
	var result []forge.IssueComment

	proj := projectPath(owner, repo)
	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/%s/%d/notes?sort=asc&per_page=100&page=%d", proj, c.noteTarget, number, page)

		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list issue comments page %d: %w", page, err)
		}

		var raw []struct {
			ID        int    `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
			System    bool   `json:"system"`
			Author    struct {
				Username string `json:"username"`
			} `json:"author"`
		}
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode issue comments page %d: %w", page, err)
		}

		for _, r := range raw {
			if r.System {
				continue
			}
			// Remember the note's parent so the ID-only note operations
			// below address it directly instead of scanning.
			c.rememberNoteable(c.noteTarget, number, r.ID)
			htmlURL := fmt.Sprintf("%s/-/%s/%d#note_%d",
				c.projectWebURL(owner, repo), c.noteTarget, number, r.ID)
			result = append(result, forge.IssueComment{
				ID:        r.ID,
				HTMLURL:   htmlURL,
				Body:      r.Body,
				Author:    r.Author.Username,
				CreatedAt: r.CreatedAt,
			})
		}

		if len(raw) < 100 {
			return result, nil
		}
	}

	return nil, fmt.Errorf("list issue comments: %w", forge.ErrPaginationLimit)
}

// CreateIssueComment creates a new note on an issue or merge request. The
// created note's parent is remembered, so a later ID-only update or delete
// of it addresses the Notes API directly without a project scan.
func (c *LiveClient) CreateIssueComment(ctx context.Context, owner, repo string, number int, body string) (*forge.IssueComment, error) {
	comment, err := c.createNote(ctx, owner, repo, c.noteTarget, number, body)
	if err != nil {
		return nil, fmt.Errorf("create issue comment on #%d: %w", number, err)
	}
	return comment, nil
}

// createNote posts body as a note on the issue or merge request segment
// ("issues" or "merge_requests") and returns the created note.
func (c *LiveClient) createNote(ctx context.Context, owner, repo, segment string, number int, body string) (*forge.IssueComment, error) {
	path := fmt.Sprintf("/projects/%s/%s/%d/notes", projectPath(owner, repo), segment, number)

	resp, err := c.post(ctx, path, map[string]string{"body": body})
	if err != nil {
		return nil, err
	}

	var result struct {
		ID        int    `json:"id"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
		Author    struct {
			Username string `json:"username"`
		} `json:"author"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode issue comment: %w", err)
	}

	c.rememberNoteable(c.noteTarget, number, result.ID)

	htmlURL := fmt.Sprintf("%s/-/%s/%d#note_%d",
		c.projectWebURL(owner, repo), segment, number, result.ID)

	return &forge.IssueComment{
		ID:        result.ID,
		HTMLURL:   htmlURL,
		Body:      result.Body,
		Author:    result.Author.Username,
		CreatedAt: result.CreatedAt,
	}, nil
}

// fetchNoteDirect fetches a single note by its parent noteable's IID and
// the note's own ID, addressing the Notes API path directly rather than
// scanning for the parent. parentType must be "issues" or "merge_requests".
func (c *LiveClient) fetchNoteDirect(ctx context.Context, owner, repo, parentType string, parentIID, noteID int) (*forge.IssueComment, error) {
	proj := projectPath(owner, repo)
	notePath := fmt.Sprintf("/projects/%s/%s/%d/notes/%d", proj, parentType, parentIID, noteID)
	resp, err := c.get(ctx, notePath)
	if err != nil {
		return nil, err
	}
	var result struct {
		ID        int    `json:"id"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
		Author    struct {
			Username string `json:"username"`
		} `json:"author"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return nil, fmt.Errorf("decode note %d: %w", noteID, err)
	}
	c.rememberNoteable(parentType, parentIID, result.ID)
	htmlURL := fmt.Sprintf("%s/-/%s/%d#note_%d",
		c.projectWebURL(owner, repo), parentType, parentIID, result.ID)
	return &forge.IssueComment{
		ID:        result.ID,
		HTMLURL:   htmlURL,
		Body:      result.Body,
		Author:    result.Author.Username,
		CreatedAt: result.CreatedAt,
	}, nil
}

// GetNoteOnParent fetches a note directly by its parent noteable's IID
// and the note's own ID (forge.GitLabExtensions). Unlike GetIssueComment,
// this never scans: the caller already knows the parent, so GitLab's
// Notes API can be addressed directly. parentType must be "issues" or
// "merge_requests".
func (c *LiveClient) GetNoteOnParent(ctx context.Context, owner, repo, parentType string, parentIID, noteID int) (*forge.IssueComment, error) {
	if parentType != "issues" && parentType != "merge_requests" {
		return nil, fmt.Errorf("get note %d: invalid parent type %q", noteID, parentType)
	}
	return c.fetchNoteDirect(ctx, owner, repo, parentType, parentIID, noteID)
}

// GetIssueComment fetches a single note by its numeric ID. When the client
// has previously observed the note (a list, create, or explicit-parent call),
// the remembered parent addresses the note directly with no project scan.
// Otherwise — see UpdateIssueComment — GitLab's Notes API requires the
// noteable IID in the URL but forge.Client only provides a bare commentID,
// so recent noteables are scanned for the note. Returns forge.ErrNotFound
// (wrapped) if the note cannot be located within the same known-parent and
// open+500/closed(+merged) scan bound documented on updateOrDeleteNote.
func (c *LiveClient) GetIssueComment(ctx context.Context, owner, repo string, commentID int) (*forge.IssueComment, error) {
	proj := projectPath(owner, repo)

	if parentIID, ok := c.knownNoteable(commentID); ok {
		return c.fetchNoteDirect(ctx, owner, repo, c.noteTarget, parentIID, commentID)
	}

	nonOpenStates := []string{"closed"}
	if c.noteTarget == "merge_requests" {
		nonOpenStates = []string{"closed", "merged"}
	}

	tryFetchNote := func(noteableIID int) (*forge.IssueComment, error) {
		return c.fetchNoteDirect(ctx, owner, repo, c.noteTarget, noteableIID, commentID)
	}

	scanState := func(state string, maxPages int) (*forge.IssueComment, error) {
		for page := 1; page <= maxPages; page++ {
			path := fmt.Sprintf("/projects/%s/%s?state=%s&per_page=100&page=%d&order_by=updated_at&sort=desc", proj, c.noteTarget, state, page)
			resp, err := c.get(ctx, path)
			if err != nil {
				return nil, fmt.Errorf("list %s %s to find note %d: %w", state, c.noteTarget, commentID, err)
			}
			var noteables []struct {
				IID int `json:"iid"`
			}
			if err := decodeJSON(resp, &noteables); err != nil {
				return nil, fmt.Errorf("decode %s %s: %w", state, c.noteTarget, err)
			}
			for _, n := range noteables {
				comment, err := tryFetchNote(n.IID)
				if err == nil {
					return comment, nil
				}
				if !forge.IsNotFound(err) {
					return nil, err
				}
			}
			if len(noteables) < 100 {
				break
			}
		}
		return nil, nil
	}

	if comment, err := scanState("opened", 10); err != nil || comment != nil {
		return comment, err
	}
	for _, state := range nonOpenStates {
		if comment, err := scanState(state, 5); err != nil || comment != nil {
			return comment, err
		}
	}

	targetLabel := "issue"
	if c.noteTarget == "merge_requests" {
		targetLabel = "merge request"
	}
	return nil, fmt.Errorf("get note %d: could not find %s containing this note: %w", commentID, targetLabel, forge.ErrNotFound)
}

// UpdateIssueComment updates the body of an existing note on an issue.
// GitLab's note API requires the issue IID in the URL path, but the
// forge.Client interface only provides the note ID. When the client has
// previously observed the note — in practice the status-comment flow
// always calls this shortly after ListIssueComments or
// CreateIssueComment on the same note, whose parent was remembered —
// the note is addressed directly with no project scan. Only a note the
// client never observed falls back to scanning recent issues (open then
// closed) to locate it.
func (c *LiveClient) UpdateIssueComment(ctx context.Context, owner, repo string, commentID int, body string) error {
	return c.updateOrDeleteNote(ctx, owner, repo, commentID, &body)
}

// UpdateNoteOnParent updates a note's body directly by its parent
// noteable's IID and the note's own ID (forge.GitLabExtensions). Unlike
// UpdateIssueComment, this never scans: the caller already knows the
// parent, so GitLab's Notes API can be addressed directly. parentType
// must be "issues" or "merge_requests".
func (c *LiveClient) UpdateNoteOnParent(ctx context.Context, owner, repo, parentType string, parentIID, noteID int, body string) error {
	if parentType != "issues" && parentType != "merge_requests" {
		return fmt.Errorf("update note %d: invalid parent type %q", noteID, parentType)
	}
	return c.tryNoteOperation(ctx, projectPath(owner, repo), parentType, parentIID, noteID, &body)
}

// DeleteIssueComment deletes a note on an issue.
// See UpdateIssueComment for the note-lookup strategy.
func (c *LiveClient) DeleteIssueComment(ctx context.Context, owner, repo string, commentID int) error {
	return c.updateOrDeleteNote(ctx, owner, repo, commentID, nil)
}

// updateOrDeleteNote finds the issue or merge request containing the given
// note and either updates its body (when body is non-nil) or deletes it.
// When the client has previously observed the note, its remembered parent
// addresses the note directly — one API call, no scan (#10276: run
// completion performs both mutations under one finalizer deadline, and
// GitLab's ID-only update and delete used to each spend it scanning the
// project; the delete scan could exhaust what the update left, leaving the
// merged result alongside a start comment the fallback could not
// finalize). Otherwise it scans recent noteables ordered by update time to
// locate the note. The noteable type (issue vs MR) is determined by
// c.noteTarget.
//
// Known limitation: for a note the client never observed, GitLab's Notes
// API requires the noteable IID to address a note, but the forge.Client
// interface only passes a bare commentID. The fallback scan visits up to
// 1000 open + 500 closed noteables (issues), or 1000 open + 500 closed +
// 500 merged (MRs), to locate the parent. On projects with more items,
// such a note may not be found even though it exists.
func (c *LiveClient) updateOrDeleteNote(ctx context.Context, owner, repo string, noteID int, body *string) error {
	proj := projectPath(owner, repo)

	// A note observed earlier (created, listed, fetched or written by
	// this client) already knows its parent: address it directly.
	if parentIID, ok := c.knownNoteable(noteID); ok {
		return c.tryNoteOperation(ctx, proj, c.noteTarget, parentIID, noteID, body)
	}

	// For issues the non-open states are just "closed". For MRs, GitLab
	// distinguishes "closed" (rejected/abandoned) from "merged", so both
	// must be scanned.
	nonOpenStates := []string{"closed"}
	if c.noteTarget == "merge_requests" {
		nonOpenStates = []string{"closed", "merged"}
	}

	for page := 1; page <= 10; page++ {
		path := fmt.Sprintf("/projects/%s/%s?state=opened&per_page=100&page=%d&order_by=updated_at&sort=desc", proj, c.noteTarget, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return fmt.Errorf("list %s to find note %d: %w", c.noteTarget, noteID, err)
		}

		var noteables []struct {
			IID int `json:"iid"`
		}
		if err := decodeJSON(resp, &noteables); err != nil {
			return fmt.Errorf("decode %s: %w", c.noteTarget, err)
		}

		for _, n := range noteables {
			err := c.tryNoteOperation(ctx, proj, c.noteTarget, n.IID, noteID, body)
			if err == nil {
				return nil
			}
			if !forge.IsNotFound(err) {
				return err
			}
		}

		if len(noteables) < 100 {
			break
		}
	}

	for _, state := range nonOpenStates {
		for page := 1; page <= 5; page++ {
			path := fmt.Sprintf("/projects/%s/%s?state=%s&per_page=100&page=%d&order_by=updated_at&sort=desc", proj, c.noteTarget, state, page)
			resp, err := c.get(ctx, path)
			if err != nil {
				return fmt.Errorf("list %s %s to find note %d: %w", state, c.noteTarget, noteID, err)
			}

			var noteables []struct {
				IID int `json:"iid"`
			}
			if err := decodeJSON(resp, &noteables); err != nil {
				return fmt.Errorf("decode %s %s: %w", state, c.noteTarget, err)
			}

			for _, n := range noteables {
				err := c.tryNoteOperation(ctx, proj, c.noteTarget, n.IID, noteID, body)
				if err == nil {
					return nil
				}
				if !forge.IsNotFound(err) {
					return err
				}
			}

			if len(noteables) < 100 {
				break
			}
		}
	}

	op := "update"
	if body == nil {
		op = "delete"
	}
	targetLabel := "issue"
	if c.noteTarget == "merge_requests" {
		targetLabel = "merge request"
	}
	return fmt.Errorf("%s note %d: could not find %s containing this note", op, noteID, targetLabel)
}

// tryNoteOperation attempts to update or delete a note on the given noteable.
// Returns nil on success, or an error wrapping forge.ErrNotFound if the
// note doesn't exist on this noteable. parentType is the noteable type
// segment of the URL ("issues" or "merge_requests"); callers scanning
// under c.noteTarget pass that value, while UpdateNoteOnParent passes an
// explicit, caller-supplied type. A successful operation remembers the
// note's parent, so later ID-only operations on the same note go direct.
func (c *LiveClient) tryNoteOperation(ctx context.Context, proj, parentType string, noteableIID, noteID int, body *string) error {
	notePath := fmt.Sprintf("/projects/%s/%s/%d/notes/%d", proj, parentType, noteableIID, noteID)

	if body == nil {
		if err := c.delete_(ctx, notePath); err != nil {
			return err
		}
		c.rememberNoteable(parentType, noteableIID, noteID)
		return nil
	}

	resp, err := c.put(ctx, notePath, map[string]string{"body": *body})
	if err != nil {
		return err
	}
	resp.Body.Close()
	c.rememberNoteable(parentType, noteableIID, noteID)
	return nil
}

// MinimizeComment is not supported on GitLab -- there is no equivalent
// concept of hiding/minimizing individual comments.
func (c *LiveClient) MinimizeComment(_ context.Context, _, _ string) error {
	return forge.ErrNotSupported
}

// ListCommentMinimizedStates is not supported on GitLab, which cannot
// minimize comments (see MinimizeComment).
func (c *LiveClient) ListCommentMinimizedStates(_ context.Context, _, _ string, _ int) (map[string]bool, error) {
	return nil, forge.ErrNotSupported
}

// ListIssueReactions is not yet implemented for GitLab. See AddIssueReaction.
func (c *LiveClient) ListIssueReactions(_ context.Context, _, _ string, _ int) ([]forge.Reaction, error) {
	return nil, forge.ErrNotSupported
}

// ListIssueLabelEvents is not supported on GitLab (e2e gate is GitHub-only).
func (c *LiveClient) ListIssueLabelEvents(_ context.Context, _, _ string, _ int) ([]forge.IssueLabelEvent, error) {
	return nil, forge.ErrNotSupported
}

// RemoveIssueLabel removes a label from an issue using GitLab's
// remove_labels parameter, keeping the other labels. GitLab accepts the
// removal of an absent label silently, so the issue is read first and
// forge.ErrNotFound is returned when the label is already absent (or the
// issue does not exist), matching the forge.Client contract.
func (c *LiveClient) RemoveIssueLabel(ctx context.Context, owner, repo string, number int, label string) error {
	issue, err := c.GetIssue(ctx, owner, repo, number)
	if err != nil {
		return err
	}
	if !slices.Contains(issue.Labels, label) {
		return fmt.Errorf("remove label %q from issue #%d: %w", label, number, forge.ErrNotFound)
	}
	path := fmt.Sprintf("/projects/%s/issues/%d", projectPath(owner, repo), number)
	resp, err := c.put(ctx, path, map[string]string{"remove_labels": label})
	if err != nil {
		return fmt.Errorf("remove label from issue #%d: %w", number, err)
	}
	resp.Body.Close()
	return nil
}

// AddIssueReaction is not yet implemented for GitLab. GitLab has an
// equivalent "award emoji" API, but no caller currently exercises this
// path on GitLab, so it is left unimplemented rather than guessed at.
func (c *LiveClient) AddIssueReaction(_ context.Context, _, _ string, _ int, _ string) (int64, error) {
	return 0, forge.ErrNotSupported
}

// DeleteIssueReaction is not yet implemented for GitLab. See AddIssueReaction.
func (c *LiveClient) DeleteIssueReaction(_ context.Context, _, _ string, _ int, _ int64) error {
	return forge.ErrNotSupported
}

// AddIssueCommentReaction is not yet implemented for GitLab. See AddIssueReaction.
func (c *LiveClient) AddIssueCommentReaction(_ context.Context, _, _ string, _ int, _ string) (int64, error) {
	return 0, forge.ErrNotSupported
}

// DeleteIssueCommentReaction is not yet implemented for GitLab. See AddIssueReaction.
func (c *LiveClient) DeleteIssueCommentReaction(_ context.Context, _, _ string, _ int, _ int64) error {
	return forge.ErrNotSupported
}

// projectWebURL returns the web URL for a project (without trailing slash).
func (c *LiveClient) projectWebURL(owner, repo string) string {
	return c.baseURL + "/" + owner + "/" + repo
}

// gitlabLabels handles GitLab's inconsistent label format -- labels may be
// returned as a JSON array of strings (modern API) or as an array of
// objects with a "title" field (older API or some endpoints).
type gitlabLabels []string

func (l *gitlabLabels) UnmarshalJSON(data []byte) error {
	// Try array of strings first (modern format).
	var strLabels []string
	if err := json.Unmarshal(data, &strLabels); err == nil {
		*l = strLabels
		return nil
	}

	// Fall back to array of objects with "title" field.
	var objLabels []struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(data, &objLabels); err == nil {
		result := make([]string, 0, len(objLabels))
		for _, ol := range objLabels {
			result = append(result, ol.Title)
		}
		*l = result
		return nil
	}

	return fmt.Errorf("labels: unexpected JSON format: %s", string(data))
}

func (l gitlabLabels) strings() []string {
	if l == nil {
		return nil
	}
	return []string(l)
}
