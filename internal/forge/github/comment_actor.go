package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// maxCommentActorResponseBytes bounds a GraphQL response the comment-actor
// queries read.
const maxCommentActorResponseBytes = 1 << 20

// GetIssueOrPullRequestNodeID returns the GraphQL type ("Issue" or
// "PullRequest") and node ID of issue or pull request number in owner/repo.
// The node ID is in GitHub's new global-ID format (nextGlobalIDHeader),
// which GitHub documents for github.com — on GitHub Enterprise Server the
// ID format follows the server — so on github.com long-lived issues and
// pull requests report the same ID from this lookup as newly created ones.
// REST honours the header too (observed on github.com, not documented), so
// a REST producer can request the new format by sending it; without the
// header a REST response on an older object still returns the legacy
// format, and webhook payloads, which cannot carry a request header, are
// fixed to whatever format GitHub sends. Which canonical format every
// producer can emit is not settled (see the normalized-entity spec,
// docs/normative/normalized-entity/v1/README.md).
func (c *LiveClient) GetIssueOrPullRequestNodeID(ctx context.Context, owner, repo string, number int) (string, string, error) {
	var data struct {
		Repository *struct {
			IssueOrPullRequest *struct {
				Typename string `json:"__typename"`
				ID       string `json:"id"`
			} `json:"issueOrPullRequest"`
		} `json:"repository"`
	}
	const q = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){issueOrPullRequest(number:$number){__typename ... on Issue{id} ... on PullRequest{id}}}}`
	if err := c.graphqlQuery(ctx, q, map[string]any{"owner": owner, "name": repo, "number": number}, &data, withHeader(nextGlobalIDHeader, "1")); err != nil {
		return "", "", err
	}
	if data.Repository == nil || data.Repository.IssueOrPullRequest == nil {
		return "", "", fmt.Errorf("%w: %s/%s#%d", forge.ErrNotFound, owner, repo, number)
	}
	n := data.Repository.IssueOrPullRequest
	if (n.Typename != "Issue" && n.Typename != "PullRequest") || n.ID == "" {
		return "", "", fmt.Errorf("%s/%s#%d: unexpected node %q", owner, repo, number, n.Typename)
	}
	return n.Typename, n.ID, nil
}

// graphqlActor is a GraphQL Actor: its type and login.
type graphqlActor struct {
	Typename string `json:"__typename"`
	Login    string `json:"login"`
}

// nextGlobalIDHeader asks GitHub's GraphQL API on github.com to return
// node IDs in the new global-ID format on every node, new or old, so the
// entity IDs this package produces are in that format for long-lived and
// newly created entities alike on github.com. GitHub documents the header
// for github.com only, and on GitHub Enterprise Server the ID format
// follows the server. REST honours the header too (observed on github.com,
// not documented), so a REST producer can request the new format by
// sending it; without the header a REST response on an older object still
// returns the legacy format, and webhook payloads, which cannot carry a
// request header, are fixed to whatever format GitHub sends. Which
// canonical format every producer can emit is not settled (see the
// normalized-entity spec, docs/normative/normalized-entity/v1/README.md).
// node() accepts either input format, so a caller holding a legacy-format
// comment node ID still resolves.
const nextGlobalIDHeader = "X-Github-Next-Global-ID"

// GetCommentActor reads a comment's current-revision actor and the issue
// or pull request it is on (ADR 0133, ADR 0141), matching the Get* naming
// of the other lookups so it does not share its identifier with its
// return type. For an edited comment the actor is the editor of the
// edit-history entry the lastEditedAt field names: GitHub does not
// document whether the top-level editor field is the first or the last
// editor, and it does not document the order of the userContentEdits
// connection either, so the edit history is read in ten-entry pages
// (the helper lookup is the hot path a pre-script waits on, so the pages
// are deliberately small) and the connection is followed with its cursor
// until it ends — Fullsend's own sticky review comments carry more than
// ten edits, so a truncated first page is not an answer. The entry whose
// editedAt equals lastEditedAt is the current revision, whichever end of
// whichever page it sits at. A history that does not contain it, whose
// entry has no editor, whose timestamp matches more than one entry
// anywhere in the history, whose page claims a next page without a
// cursor, whose later page lacks the edit connection, or whose later
// page reports a lastEditedAt that differs from the first page's (the
// comment was edited while its history was being read, so the pages no
// longer describe one revision), is an error: the lookup fails closed
// rather than guessing, so an edit omitted from the pages read can never
// leave an in-page match accepted as the current revision. An unedited
// comment's actor is its author.
// It accepts the comments the normalized entity lists: issue and
// pull-request conversation comments (IssueComment) and pull-request
// review-thread comments (PullRequestReviewComment). Any other node, and
// an edited comment whose current revision cannot be attributed, is an
// error.
func (c *LiveClient) GetCommentActor(ctx context.Context, commentID string) (forge.CommentActor, error) {
	var data struct {
		Node *struct {
			Typename         string        `json:"__typename"`
			Author           *graphqlActor `json:"author"`
			LastEditedAt     *string       `json:"lastEditedAt"`
			UserContentEdits *struct {
				Nodes []struct {
					Editor   *graphqlActor `json:"editor"`
					EditedAt string        `json:"editedAt"`
				} `json:"nodes"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"userContentEdits"`
			Issue *struct {
				ID string `json:"id"`
			} `json:"issue"`
			PullRequest *struct {
				ID string `json:"id"`
			} `json:"pullRequest"`
		} `json:"node"`
	}
	const q = `query($id:ID!,$after:String){node(id:$id){__typename ` +
		`... on IssueComment{author{__typename login} lastEditedAt userContentEdits(first:10,after:$after){nodes{editor{__typename login} editedAt} pageInfo{hasNextPage endCursor}} issue{id} pullRequest{id}} ` +
		`... on PullRequestReviewComment{author{__typename login} lastEditedAt userContentEdits(first:10,after:$after){nodes{editor{__typename login} editedAt} pageInfo{hasNextPage endCursor}} pullRequest{id}}}}`
	vars := map[string]any{"id": commentID, "after": nil}
	if err := c.graphqlQuery(ctx, q, vars, &data, withHeader(nextGlobalIDHeader, "1")); err != nil {
		return forge.CommentActor{}, err
	}
	n := data.Node
	if n == nil {
		return forge.CommentActor{}, fmt.Errorf("%w: comment %q", forge.ErrNotFound, commentID)
	}
	if n.Typename != "IssueComment" && n.Typename != "PullRequestReviewComment" {
		return forge.CommentActor{}, fmt.Errorf("node %q is a %s, not an issue, pull-request or review-thread comment", commentID, n.Typename)
	}
	var out forge.CommentActor
	switch {
	case n.PullRequest != nil && n.PullRequest.ID != "":
		out.OnPullRequest, out.EntityNodeID = true, n.PullRequest.ID
	case n.Issue != nil && n.Issue.ID != "":
		out.EntityNodeID = n.Issue.ID
	default:
		return forge.CommentActor{}, fmt.Errorf("comment %q has no issue or pull request", commentID)
	}
	actor := n.Author
	if n.LastEditedAt != nil {
		// The current-revision actor is the editor of the edit whose
		// editedAt equals lastEditedAt. GitHub does not document the
		// order of the userContentEdits connection, so the revision is
		// identified by its timestamp, not by its position in a page:
		// whichever end the matching entry sits at, it is the one
		// lastEditedAt names. The connection is followed with its
		// cursor until it ends, so the whole history is consulted
		// before a match is accepted: an entry with no editor, a
		// timestamp that matches more than one entry on any page
		// (DateTime values carry no sub-second precision, so two edits
		// in one second are ambiguous), a page that claims a next
		// page without a cursor, a later page without the connection,
		// or a later page whose lastEditedAt differs from the first
		// page's (the comment was edited while being read, so the
		// pages no longer describe one revision), fails closed.
		var editor *graphqlActor
		matches := 0
		lastEditedAt := *n.LastEditedAt
		for page := 1; ; page++ {
			if n.UserContentEdits == nil {
				if page > 1 {
					return forge.CommentActor{}, fmt.Errorf("comment %q's edit history page %d has no edit connection", commentID, page)
				}
				break
			}
			for _, e := range n.UserContentEdits.Nodes {
				if e.EditedAt == lastEditedAt {
					matches++
					// The editor is copied, not kept by pointer, so the
					// answer never aliases a page's decode buffer.
					if e.Editor == nil {
						editor = nil
					} else {
						copied := *e.Editor
						editor = &copied
					}
				}
			}
			if matches > 1 {
				return forge.CommentActor{}, fmt.Errorf("comment %q's current edit is not in its edit history", commentID)
			}
			if !n.UserContentEdits.PageInfo.HasNextPage {
				break
			}
			cursor := n.UserContentEdits.PageInfo.EndCursor
			if cursor == "" {
				return forge.CommentActor{}, fmt.Errorf("comment %q's edit history page has no pagination cursor", commentID)
			}
			vars["after"] = cursor
			// Each later page decodes into a fresh node: encoding/json
			// leaves a key the page omits at the previous page's value,
			// so a reused struct would hide a missing edit connection or
			// a vanished lastEditedAt behind the earlier page's.
			data.Node = nil
			if err := c.graphqlQuery(ctx, q, vars, &data, withHeader(nextGlobalIDHeader, "1")); err != nil {
				return forge.CommentActor{}, err
			}
			if data.Node == nil {
				return forge.CommentActor{}, fmt.Errorf("comment %q's edit history page %q did not resolve the comment", commentID, cursor)
			}
			n = data.Node
			// Every page must describe the same revision the first
			// page named: a lastEditedAt that changed (or vanished)
			// means the comment was edited while its history was
			// being read, and a match against the stale timestamp
			// would answer for an older revision's editor.
			if n.LastEditedAt == nil || *n.LastEditedAt != lastEditedAt {
				return forge.CommentActor{}, fmt.Errorf("comment %q was edited while its edit history was being read", commentID)
			}
		}
		if matches != 1 || editor == nil {
			return forge.CommentActor{}, fmt.Errorf("comment %q's current edit is not in its edit history", commentID)
		}
		actor = editor
	}
	if actor != nil {
		out.ActorType, out.ActorLogin = actor.Typename, actor.Login
	}
	return out, nil
}

// graphqlQuery runs one GraphQL query against the client's GraphQL endpoint
// and decodes its data into out. A transport error, a non-200 status or a
// GraphQL error fails; a NOT_FOUND GraphQL error in any position is
// returned wrapped in forge.ErrNotFound, the sentinel the
// forge.GitHubExtensions doc comments promise for a missing node. Extra
// headers (e.g. nextGlobalIDHeader) are set on the request.
func (c *LiveClient) graphqlQuery(ctx context.Context, query string, variables map[string]any, out any, headers ...requestHeader) error {
	resp, err := c.do(ctx, http.MethodPost, c.graphqlEndpoint(), map[string]any{"query": query, "variables": variables}, headers...)
	if err != nil {
		return fmt.Errorf("graphql query: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCommentActorResponseBytes))
	if err != nil {
		return fmt.Errorf("read graphql response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return &APIError{StatusCode: resp.StatusCode, Message: "graphql query failed"}
	}
	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("decode graphql response: %w", err)
	}
	if len(envelope.Errors) > 0 {
		// A NOT_FOUND in any position — not only the first error — maps
		// to the sentinel, so a response carrying additional errors, or
		// null data with NOT_FOUND in a secondary position, still reads
		// as "absent" rather than "failed" to callers that distinguish.
		for _, e := range envelope.Errors {
			if e.Type == "NOT_FOUND" {
				return fmt.Errorf("%w: %s", forge.ErrNotFound, e.Message)
			}
		}
		return fmt.Errorf("graphql query: %s", envelope.Errors[0].Message)
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return errors.New("graphql query: empty data")
	}
	return json.Unmarshal(envelope.Data, out)
}
