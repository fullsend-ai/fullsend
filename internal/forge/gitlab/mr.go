package gitlab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// requestChangesMarker is the hidden HTML comment posted on GitLab
// REQUEST_CHANGES notes. It must match the poller/router marker so a
// review-bot request-changes note can dispatch the fix agent.
const requestChangesMarker = forge.ChangesRequestedMarker

// CreateChangeProposal creates a merge request on GitLab.
func (c *LiveClient) CreateChangeProposal(ctx context.Context, owner, repo, title, body, head, base string) (*forge.ChangeProposal, error) {
	payload := map[string]any{
		"source_branch": head,
		"target_branch": base,
		"title":         title,
		"description":   body,
	}
	return c.createMergeRequest(ctx, projectPath(owner, repo), payload)
}

// CreateCrossRepoChangeProposal opens a merge request whose source branch
// lives in a fork (headOwner/headRepo) and whose target is
// baseOwner/baseRepo. GitLab's MR API does not accept GitHub's
// "owner:branch" head syntax: a fork MR is created on the source (fork)
// project with a bare source_branch and target_project_id set to the
// upstream project's numeric ID.
func (c *LiveClient) CreateCrossRepoChangeProposal(ctx context.Context, baseOwner, baseRepo, headOwner, headRepo, title, body, headBranch, baseBranch string) (*forge.ChangeProposal, error) {
	target, err := c.GetRepo(ctx, baseOwner, baseRepo)
	if err != nil {
		return nil, fmt.Errorf("create cross-repo merge request: resolve target project: %w", err)
	}
	if target.ID == 0 {
		return nil, fmt.Errorf("create cross-repo merge request: target project %s/%s has no ID", baseOwner, baseRepo)
	}

	payload := map[string]any{
		"source_branch":     headBranch,
		"target_branch":     baseBranch,
		"target_project_id": target.ID,
		"title":             title,
		"description":       body,
	}
	cp, err := c.createMergeRequest(ctx, projectPath(headOwner, headRepo), payload)
	if err != nil {
		return nil, err
	}
	cp.HeadRepo = headOwner + "/" + headRepo
	return cp, nil
}

// createMergeRequest POSTs payload to the merge_requests endpoint of the
// source project identified by projPath (an already-escaped project path).
func (c *LiveClient) createMergeRequest(ctx context.Context, projPath string, payload map[string]any) (*forge.ChangeProposal, error) {
	path := fmt.Sprintf("/projects/%s/merge_requests", projPath)
	resp, err := c.post(ctx, path, payload)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			msg := strings.ToLower(apiErr.Message)
			if strings.Contains(msg, "no commits") || strings.Contains(msg, "no changes") {
				return nil, fmt.Errorf("create merge request: %w: %w", forge.ErrNoChanges, err)
			}
		}
		return nil, fmt.Errorf("create merge request: %w", err)
	}

	var mr struct {
		ID           int64  `json:"id"`
		IID          int    `json:"iid"`
		Title        string `json:"title"`
		WebURL       string `json:"web_url"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
	}
	if err := decodeJSON(resp, &mr); err != nil {
		return nil, fmt.Errorf("decode merge request: %w", err)
	}

	return &forge.ChangeProposal{
		ID:     mr.ID,
		Number: mr.IID,
		URL:    mr.WebURL,
		Title:  mr.Title,
		Head:   mr.SourceBranch,
		Base:   mr.TargetBranch,
	}, nil
}

// ListRepoPullRequests lists open merge requests for a project with pagination.
func (c *LiveClient) ListRepoPullRequests(ctx context.Context, owner, repo string) ([]forge.ChangeProposal, error) {
	var result []forge.ChangeProposal
	// Cache source_project_id -> path_with_namespace within this call so
	// multiple MRs from the same fork only trigger one lookup.
	forkPaths := make(map[int]string)

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests?state=opened&per_page=100&page=%d",
			projectPath(owner, repo), page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list merge requests page %d: %w", page, err)
		}

		var mrs []struct {
			ID              int64  `json:"id"`
			IID             int    `json:"iid"`
			Title           string `json:"title"`
			WebURL          string `json:"web_url"`
			SourceBranch    string `json:"source_branch"`
			TargetBranch    string `json:"target_branch"`
			SourceProjectID int    `json:"source_project_id"`
			TargetProjectID int    `json:"target_project_id"`
			Author          struct {
				Username string `json:"username"`
			} `json:"author"`
		}
		if err := decodeJSON(resp, &mrs); err != nil {
			return nil, fmt.Errorf("decode merge requests page %d: %w", page, err)
		}

		for _, mr := range mrs {
			// This endpoint is scoped to owner/repo as the target project,
			// so target_project_id always identifies it. When
			// source_project_id matches, the head branch lives in the same
			// project. Otherwise it's a fork: the list endpoint only gives
			// us the source project's numeric ID, so resolve it to the
			// "owner/repo"-shaped path_with_namespace (the same shape
			// GitHub uses, and what callers compare HeadRepo against) via
			// an extra lookup — mirroring the pattern GetPullRequestInfo
			// already uses to resolve a fork's source project.
			//
			// A fork the caller cannot read (typically a contributor's
			// private fork) answers that lookup with 404 or 403. Such an
			// MR is still listed, with an empty HeadRepo: no caller can
			// match it against a project it can read, so it is never
			// mistaken for the target's own branch, and one unreadable
			// fork does not hide every other MR. Any other lookup error
			// still fails the listing.
			headRepo := owner + "/" + repo
			if mr.SourceProjectID != mr.TargetProjectID {
				resolved, ok := forkPaths[mr.SourceProjectID]
				if !ok {
					resolved, err = c.resolveProjectPath(ctx, mr.SourceProjectID)
					if err != nil {
						if !forge.IsNotFound(err) && !forge.IsForbidden(err) {
							return nil, fmt.Errorf("resolve source project %d for merge request !%d: %w",
								mr.SourceProjectID, mr.IID, err)
						}
						log.Printf("WARNING: source project %d of merge request !%d is not readable (%v); listing it with an unknown head repo",
							mr.SourceProjectID, mr.IID, err)
						resolved = ""
					}
					forkPaths[mr.SourceProjectID] = resolved
				}
				headRepo = resolved
			}
			result = append(result, forge.ChangeProposal{
				ID:       mr.ID,
				Number:   mr.IID,
				URL:      mr.WebURL,
				Title:    mr.Title,
				Head:     mr.SourceBranch,
				HeadRepo: headRepo,
				Base:     mr.TargetBranch,
				Author:   mr.Author.Username,
			})
		}

		if len(mrs) < 100 {
			break
		}
	}

	return result, nil
}

// resolveProjectPath resolves a GitLab numeric project ID to its
// "owner/repo"-shaped path_with_namespace.
func (c *LiveClient) resolveProjectPath(ctx context.Context, projectID int) (string, error) {
	resp, err := c.get(ctx, fmt.Sprintf("/projects/%d", projectID))
	if err != nil {
		return "", fmt.Errorf("get project %d: %w", projectID, err)
	}
	var proj struct {
		PathWithNamespace string `json:"path_with_namespace"`
	}
	if err := decodeJSON(resp, &proj); err != nil {
		return "", fmt.Errorf("decode project %d: %w", projectID, err)
	}
	if proj.PathWithNamespace == "" {
		return "", fmt.Errorf("get project %d: response missing path_with_namespace", projectID)
	}
	return proj.PathWithNamespace, nil
}

// GetPullRequestInfo returns branch and repo context for a merge request.
func (c *LiveClient) GetPullRequestInfo(ctx context.Context, owner, repo string, number int) (*forge.PullRequestInfo, error) {
	path := fmt.Sprintf("/projects/%s/merge_requests/%d", projectPath(owner, repo), number)
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("get merge request !%d: %w", number, err)
	}

	var mr struct {
		IID          int    `json:"iid"`
		WebURL       string `json:"web_url"`
		SHA          string `json:"sha"`
		SourceBranch string `json:"source_branch"`
		TargetBranch string `json:"target_branch"`
		Author       struct {
			ID       int    `json:"id"`
			Username string `json:"username"`
		} `json:"author"`
		SourceProjectID int `json:"source_project_id"`
		TargetProjectID int `json:"target_project_id"`
	}
	if err := decodeJSON(resp, &mr); err != nil {
		return nil, fmt.Errorf("decode merge request !%d: %w", number, err)
	}

	headRepo := owner + "/" + repo
	isFork := mr.SourceProjectID != mr.TargetProjectID
	if isFork {
		srcPath := fmt.Sprintf("/projects/%d", mr.SourceProjectID)
		srcResp, err := c.get(ctx, srcPath)
		if err != nil {
			return nil, fmt.Errorf("get source project for !%d: %w", number, err)
		}
		var srcProj struct {
			PathWithNamespace string `json:"path_with_namespace"`
		}
		if err := decodeJSON(srcResp, &srcProj); err != nil {
			return nil, fmt.Errorf("decode source project for !%d: %w", number, err)
		}
		headRepo = srcProj.PathWithNamespace
	}

	return &forge.PullRequestInfo{
		Number:   mr.IID,
		HTMLURL:  mr.WebURL,
		HeadRepo: headRepo,
		BaseRepo: owner + "/" + repo,
		HeadRef:  mr.SourceBranch,
		BaseRef:  mr.TargetBranch,
		HeadSHA:  mr.SHA,
		AuthorID: mr.Author.Username,
		IsFork:   isFork,
	}, nil
}

// GetPullRequestAuthorizationContext is not supported on GitLab (e2e gate is GitHub-only).
func (c *LiveClient) GetPullRequestAuthorizationContext(_ context.Context, _, _ string, _ int) (*forge.PullRequestAuthorizationContext, error) {
	return nil, forge.ErrNotSupported
}

// GetPullRequestHeadSHA returns the current HEAD commit SHA of a merge request.
func (c *LiveClient) GetPullRequestHeadSHA(ctx context.Context, owner, repo string, number int) (string, error) {
	path := fmt.Sprintf("/projects/%s/merge_requests/%d", projectPath(owner, repo), number)
	resp, err := c.get(ctx, path)
	if err != nil {
		return "", fmt.Errorf("get merge request !%d: %w", number, err)
	}

	var mr struct {
		SHA string `json:"sha"`
	}
	if err := decodeJSON(resp, &mr); err != nil {
		return "", fmt.Errorf("decode merge request !%d: %w", number, err)
	}
	return mr.SHA, nil
}

// ListPullRequestFiles returns the file paths changed by a merge request.
// GitLab returns diffs with old_path and new_path; we use new_path as the
// canonical path (matching rename destinations).
func (c *LiveClient) ListPullRequestFiles(ctx context.Context, owner, repo string, number int) ([]string, error) {
	var files []string

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests/%d/diffs?per_page=100&page=%d",
			projectPath(owner, repo), number, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list merge request diffs page %d: %w", page, err)
		}

		var diffs []struct {
			OldPath string `json:"old_path"`
			NewPath string `json:"new_path"`
		}
		if err := decodeJSON(resp, &diffs); err != nil {
			return nil, fmt.Errorf("decode merge request diffs page %d: %w", page, err)
		}

		for _, d := range diffs {
			files = append(files, d.NewPath)
		}

		if len(diffs) < 100 {
			break
		}
	}

	return files, nil
}

// ListPullRequestCommits returns the commit SHAs on a merge request,
// oldest first. GitLab's API reports them newest first, so the result is
// reversed.
func (c *LiveClient) ListPullRequestCommits(ctx context.Context, owner, repo string, number int) ([]string, error) {
	var newestFirst []string

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests/%d/commits?per_page=100&page=%d",
			projectPath(owner, repo), number, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list merge request commits page %d: %w", page, err)
		}

		var commits []struct {
			ID string `json:"id"`
		}
		if err := decodeJSON(resp, &commits); err != nil {
			return nil, fmt.Errorf("decode merge request commits page %d: %w", page, err)
		}

		for _, cm := range commits {
			newestFirst = append(newestFirst, cm.ID)
		}

		if len(commits) < 100 {
			break
		}
	}

	shas := make([]string, 0, len(newestFirst))
	for i := len(newestFirst) - 1; i >= 0; i-- {
		shas = append(shas, newestFirst[i])
	}
	return shas, nil
}

// ListPullRequestFileDiffs returns the files changed by a merge request
// along with their unified diff patches.
func (c *LiveClient) ListPullRequestFileDiffs(ctx context.Context, owner, repo string, number int) ([]forge.PullRequestFileDiff, error) {
	var files []forge.PullRequestFileDiff

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests/%d/diffs?per_page=100&page=%d",
			projectPath(owner, repo), number, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list merge request file diffs page %d: %w", page, err)
		}

		var diffs []struct {
			OldPath     string `json:"old_path"`
			NewPath     string `json:"new_path"`
			NewFile     bool   `json:"new_file"`
			RenamedFile bool   `json:"renamed_file"`
			DeletedFile bool   `json:"deleted_file"`
			OldMode     string `json:"a_mode"`
			NewMode     string `json:"b_mode"`
			Diff        string `json:"diff"`
		}
		if err := decodeJSON(resp, &diffs); err != nil {
			return nil, fmt.Errorf("decode merge request file diffs page %d: %w", page, err)
		}

		for _, d := range diffs {
			status := "modified"
			previousPath := ""
			switch {
			case d.NewFile:
				status = "added"
			case d.DeletedFile:
				status = "removed"
			case d.RenamedFile:
				status = "renamed"
				previousPath = d.OldPath
			}
			files = append(files, forge.PullRequestFileDiff{
				Path:         d.NewPath,
				PreviousPath: previousPath,
				Status:       status,
				OldMode:      d.OldMode,
				NewMode:      d.NewMode,
				ModesVerified: (status == "added" && d.NewMode != "") ||
					(status == "removed" && d.OldMode != "") ||
					(status != "added" && status != "removed" && d.OldMode != "" && d.NewMode != ""),
				Patch: d.Diff,
			})
		}

		if len(diffs) < 100 {
			break
		}
		if page == 100 {
			return files, fmt.Errorf("%w at page 100", forge.ErrDiffListingTruncated)
		}
	}

	return files, nil
}

// CloseChangeProposal closes an open merge request without merging it.
func (c *LiveClient) CloseChangeProposal(ctx context.Context, owner, repo string, number int) error {
	path := fmt.Sprintf("/projects/%s/merge_requests/%d", projectPath(owner, repo), number)
	resp, err := c.put(ctx, path, map[string]string{"state_event": "close"})
	if err != nil {
		return fmt.Errorf("close merge request !%d: %w", number, err)
	}
	resp.Body.Close()
	return nil
}

// AddMergeRequestLabels atomically appends labels to an existing merge
// request using GitLab's add_labels parameter, avoiding the
// read-modify-write race of replacing the full label set. Adding a label
// the MR already carries is a no-op. A label that does not already exist
// is created automatically when the caller may create labels; when the
// caller cannot create labels GitLab drops it and still answers 200, so
// the response is decoded and a missing label is an error rather than a
// success.
func (c *LiveClient) AddMergeRequestLabels(ctx context.Context, owner, repo string, number int, newLabels ...string) error {
	if len(newLabels) == 0 {
		return nil
	}
	object := fmt.Sprintf("merge request !%d", number)
	path := fmt.Sprintf("/projects/%s/merge_requests/%d", projectPath(owner, repo), number)

	applied, err := c.addLabels(ctx, path, object, newLabels, true)
	if err != nil {
		return err
	}
	if applied == nil {
		// Treat an unverifiable response as a failure: reporting success
		// without seeing the label is how a kill switch silently no-ops.
		return fmt.Errorf("cannot verify label application on %s: response carried no labels", object)
	}
	for _, want := range newLabels {
		if !slices.Contains(applied, want) {
			return fmt.Errorf("label %q was not applied to %s: GitLab drops labels the credential cannot create", want, object)
		}
	}
	return nil
}

// MergeChangeProposal merges a merge request by its IID.
func (c *LiveClient) MergeChangeProposal(ctx context.Context, owner, repo string, number int) error {
	path := fmt.Sprintf("/projects/%s/merge_requests/%d/merge", projectPath(owner, repo), number)
	resp, err := c.put(ctx, path, nil)
	if err != nil {
		return fmt.Errorf("merge merge request !%d: %w", number, err)
	}
	resp.Body.Close()
	return nil
}

// UpdatePullRequestBranch rebases a merge request's source branch onto
// the target branch. GitLab uses rebase rather than merge-base-into-head.
// The rebase may be asynchronous; we fire the request and return without
// waiting for completion.
func (c *LiveClient) UpdatePullRequestBranch(ctx context.Context, owner, repo string, number int) error {
	path := fmt.Sprintf("/projects/%s/merge_requests/%d/rebase", projectPath(owner, repo), number)
	resp, err := c.do(ctx, http.MethodPut, path, nil)
	if err != nil {
		return fmt.Errorf("rebase merge request !%d: %w", number, err)
	}
	defer resp.Body.Close()
	if err := checkStatus(resp, http.StatusOK, http.StatusAccepted); err != nil {
		return fmt.Errorf("rebase merge request !%d: %w", number, err)
	}
	return nil
}

// CreatePullRequestReview creates a review on a merge request.
//
// GitLab has no native review object. This method synthesizes reviews:
//   - APPROVE: POST /projects/:id/merge_requests/:iid/approve
//     When commitSHA is non-empty, it is passed as the "sha" parameter
//     so GitLab rejects the approval if HEAD has advanced (409 Conflict).
//     GitLab rejects the approval outright when the authenticated user is
//     the MR author (self-approval is blocked by default:
//     merge_requests_author_approval=false), and fullsend's code and
//     review agents share one bot PAT on GitLab, so that rejection is a
//     certainty on bot-authored MRs, not a possible-but-rare outcome.
//     The identity is checked before the call, and the call is skipped
//     entirely in favor of posting a note that records the approve
//     verdict. A post-hoc 401 handler remains as a safety net for edge
//     cases (e.g., a future per-role PAT where the pre-call identity
//     check doesn't apply but project settings still block approval).
//     The review comment remains the authoritative record either
//     way.
//   - REQUEST_CHANGES or COMMENT: POST a note with the review body,
//     plus inline comments (see below).
//     GitLab's Notes API has no commit-pinning parameter, so commitSHA
//     cannot be enforced for the review-body note.
//
// Inline comments with a line number are posted as positioned diff
// discussions (POST .../discussions) using the MR's current diff_refs.
// When commitSHA is non-empty, the discussion is only positioned if
// diff_refs.head_sha matches, so findings from an older revision are
// not attached to a newer diff. File-level comments (Line == 0),
// comments whose position cannot be resolved, and comments rejected
// by the Discussions API fall back to general MR notes with a
// `path:line` prefix — the same non-inline path used previously.
func (c *LiveClient) CreatePullRequestReview(ctx context.Context, owner, repo string, number int, event, body, commitSHA string, comments []forge.ReviewComment) error {
	proj := projectPath(owner, repo)

	switch event {
	case "APPROVE":
		// The bot PAT is always the MR author on bot-authored MRs, and
		// GitLab's default merge_requests_author_approval=false always
		// rejects self-approval. When the pre-call check confirms that,
		// skip the API call that is known to fail and record the verdict
		// as a note directly. If the check itself errors, or resolves to
		// a different identity, fall through to the normal approve call;
		// the 401 handling below still catches genuine self-approval as
		// a safety net.
		if isAuthor, err := c.isAuthenticatedUserMRAuthor(ctx, owner, repo, number); err == nil && isAuthor {
			if err := c.postApprovalFallbackNote(ctx, proj, number, body); err != nil {
				return err
			}
			// Inline comments still need posting; the body was already
			// folded into the fallback note.
			body = ""
			break
		}

		approvePath := fmt.Sprintf("/projects/%s/merge_requests/%d/approve", proj, number)
		approveBody := map[string]string{}
		if commitSHA != "" {
			approveBody["sha"] = commitSHA
		}
		resp, err := c.do(ctx, http.MethodPost, approvePath, approveBody)
		if err != nil {
			return fmt.Errorf("approve merge request !%d: %w", number, err)
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusCreated:
			resp.Body.Close()
		case http.StatusConflict:
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			msg := extractConflictMessage(data)
			if !strings.Contains(strings.ToLower(msg), "already approved") {
				return fmt.Errorf("approve merge request !%d: 409 Conflict: %s", number, msg)
			}
			// Idempotent: already approved (undocumented 409 variant).
		case http.StatusUnauthorized:
			// Safety net: the pre-call identity check above either
			// errored or found the bot isn't the author, so this 401 was
			// not predicted. GitLab returns the same generic 401 body
			// for self-approval and for other approval-ineligibility
			// reasons, so genuine credential failures are recognized by
			// known phrasing and always treated as a hard error, and
			// every other 401 is re-verified against the authenticated
			// identity before falling back to a note — a 401 for a
			// reason other than self-approval must still surface as an
			// error, not a false-positive "approved" note.
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			msg := extractConflictMessage(data)
			if isCredentialFailure(msg) {
				return fmt.Errorf("approve merge request !%d: %w", number, &APIError{
					StatusCode: http.StatusUnauthorized,
					Message:    msg,
				})
			}
			isAuthor, err := c.isAuthenticatedUserMRAuthor(ctx, owner, repo, number)
			if err != nil {
				return fmt.Errorf("approve merge request !%d: verify self-approval: %w", number, err)
			}
			if !isAuthor {
				return fmt.Errorf("approve merge request !%d: %w", number, &APIError{
					StatusCode: http.StatusUnauthorized,
					Message:    msg,
				})
			}
			if err := c.postApprovalFallbackNote(ctx, proj, number, body); err != nil {
				return err
			}
			// Inline comments still need posting; skip the success-path
			// body note because the fallback already included it.
			body = ""
		default:
			return fmt.Errorf("approve merge request !%d: %w", number, checkStatus(resp))
		}

		// If there is also a body, post it as a note.
		if body != "" {
			notePath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes", proj, number)
			noteResp, err := c.post(ctx, notePath, map[string]string{"body": body})
			if err != nil {
				return fmt.Errorf("post approval comment on !%d: %w", number, err)
			}
			noteResp.Body.Close()
		}

	case "REQUEST_CHANGES", "COMMENT":
		noteBody := body
		if event == "REQUEST_CHANGES" {
			if noteBody != "" {
				noteBody = requestChangesMarker + "\n\n" + noteBody
			} else {
				noteBody = requestChangesMarker
			}
		}
		if noteBody != "" {
			notePath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes", proj, number)
			resp, err := c.post(ctx, notePath, map[string]string{"body": noteBody})
			if err != nil {
				return fmt.Errorf("post review comment on !%d: %w", number, err)
			}
			resp.Body.Close()
		}

	default:
		return fmt.Errorf("create review on !%d: invalid event %q", number, event)
	}

	return c.postInlineComments(ctx, proj, number, commitSHA, comments)
}

// mrDiffRefs is the GitLab diff_refs object that identifies a specific
// merge-request diff version. The Discussions API requires all three
// SHAs to attach a comment to a diff line.
type mrDiffRefs struct {
	BaseSHA  string
	StartSHA string
	HeadSHA  string
}

// usable reports whether refs can be used to position a discussion on
// the reviewed revision. All three SHAs must be present. When
// commitSHA is non-empty it must match HeadSHA so a finding based on
// an older HEAD is not pinned to a newer diff.
func (r *mrDiffRefs) usable(commitSHA string) bool {
	if r == nil || r.BaseSHA == "" || r.StartSHA == "" || r.HeadSHA == "" {
		return false
	}
	if commitSHA != "" && !strings.EqualFold(r.HeadSHA, commitSHA) {
		return false
	}
	return true
}

// getMergeRequestDiffRefs fetches the current diff_refs for an MR.
func (c *LiveClient) getMergeRequestDiffRefs(ctx context.Context, proj string, number int) (*mrDiffRefs, error) {
	path := fmt.Sprintf("/projects/%s/merge_requests/%d", proj, number)
	resp, err := c.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("get merge request !%d diff refs: %w", number, err)
	}
	var mr struct {
		DiffRefs struct {
			BaseSHA  string `json:"base_sha"`
			StartSHA string `json:"start_sha"`
			HeadSHA  string `json:"head_sha"`
		} `json:"diff_refs"`
	}
	if err := decodeJSON(resp, &mr); err != nil {
		return nil, fmt.Errorf("decode merge request !%d diff refs: %w", number, err)
	}
	return &mrDiffRefs{
		BaseSHA:  mr.DiffRefs.BaseSHA,
		StartSHA: mr.DiffRefs.StartSHA,
		HeadSHA:  mr.DiffRefs.HeadSHA,
	}, nil
}

// postInlineComments publishes review comments. Line-level comments are
// posted as positioned discussions when the MR's current diff_refs
// match the reviewed commit; otherwise they fall back to general notes.
// File-level comments (Line == 0) always use notes.
func (c *LiveClient) postInlineComments(ctx context.Context, proj string, number int, commitSHA string, comments []forge.ReviewComment) error {
	var refs *mrDiffRefs
	for _, rc := range comments {
		if rc.Line > 0 {
			fetched, err := c.getMergeRequestDiffRefs(ctx, proj, number)
			if err == nil {
				refs = fetched
			} else {
				// No error here is an expected fallback trigger, and every one
				// downgrades the whole batch of inline discussions to notes, so
				// always leave a diagnostic trail.
				log.Printf("get merge request !%d diff refs failed, falling back to notes: %q", number, err)
			}
			break
		}
	}

	for _, rc := range comments {
		if rc.Line > 0 && refs.usable(commitSHA) {
			err := c.postDiffDiscussion(ctx, proj, number, refs, rc)
			if err == nil {
				continue
			}
			// Only a 400 (GitLab rejecting the diff position) is the
			// expected, silent fallback. Everything else — 401/403/429,
			// 5xx, transport failures, context cancellation — is logged
			// before the note path below. forge.IsTransient and
			// forge.IsDefinitiveRejection are both too coarse here.
			// %q keeps server-controlled text on one log line.
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
				log.Printf("post diff discussion on !%d (%q:%d) failed, falling back to note: %q", number, rc.Path, rc.Line, err)
			}
		}
		if err := c.postInlineNote(ctx, proj, number, rc); err != nil {
			return err
		}
	}
	return nil
}

// discussionPosition is the GitLab Discussions API position object for
// a single-line text comment on the new (right-hand) side of a diff.
type discussionPosition struct {
	BaseSHA      string `json:"base_sha"`
	StartSHA     string `json:"start_sha"`
	HeadSHA      string `json:"head_sha"`
	PositionType string `json:"position_type"`
	NewPath      string `json:"new_path"`
	OldPath      string `json:"old_path"`
	NewLine      int    `json:"new_line,omitempty"`
}

type discussionRequest struct {
	Body     string             `json:"body"`
	Position discussionPosition `json:"position"`
}

// postDiffDiscussion posts rc as a positioned Discussions API comment.
//
// forge.ReviewComment carries a single Path, so NewPath and OldPath are
// both set to rc.Path below. For a renamed file this sends
// old_path == new_path (the destination name), which GitLab's
// diff-position matching may reject; the caller falls back to a plain
// note in that case. This is a pre-existing ReviewComment limitation,
// not specific to positioned discussions — extend ReviewComment with
// separate old/new path fields if positioning comments on renamed
// files is needed.
func (c *LiveClient) postDiffDiscussion(ctx context.Context, proj string, number int, refs *mrDiffRefs, rc forge.ReviewComment) error {
	path := fmt.Sprintf("/projects/%s/merge_requests/%d/discussions", proj, number)
	payload := discussionRequest{
		Body: rc.Body,
		Position: discussionPosition{
			BaseSHA:      refs.BaseSHA,
			StartSHA:     refs.StartSHA,
			HeadSHA:      refs.HeadSHA,
			PositionType: "text",
			NewPath:      rc.Path,
			OldPath:      rc.Path,
			NewLine:      rc.Line,
		},
	}
	resp, err := c.post(ctx, path, payload)
	if err != nil {
		return fmt.Errorf("post diff discussion on !%d (%s:%d): %w", number, rc.Path, rc.Line, err)
	}
	resp.Body.Close()
	return nil
}

func (c *LiveClient) postInlineNote(ctx context.Context, proj string, number int, rc forge.ReviewComment) error {
	notePath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes", proj, number)
	noteBody := rc.Body
	if rc.Line > 0 {
		noteBody = fmt.Sprintf("`%s:%d`\n\n%s", rc.Path, rc.Line, rc.Body)
	} else {
		noteBody = fmt.Sprintf("`%s`\n\n%s", rc.Path, rc.Body)
	}
	resp, err := c.post(ctx, notePath, map[string]string{"body": noteBody})
	if err != nil {
		return fmt.Errorf("post inline comment on !%d (%s:%d): %w", number, rc.Path, rc.Line, err)
	}
	resp.Body.Close()
	return nil
}

// ListPullRequestReviews synthesizes reviews from GitLab's approval state
// and MR notes.
//
// GitLab has no native review object. Approvals are mapped to APPROVED
// reviews (ID = approver's user ID), and MR notes are mapped to COMMENTED
// reviews (ID = note ID). DismissPullRequestReview relies on this convention
// to distinguish approvals from comments.
func (c *LiveClient) ListPullRequestReviews(ctx context.Context, owner, repo string, number int) ([]forge.PullRequestReview, error) {
	proj := projectPath(owner, repo)
	var result []forge.PullRequestReview

	// 1. Get approvals via the approvals endpoint (works on all tiers,
	// unlike approval_state which requires Premium for rules).
	approvalPath := fmt.Sprintf("/projects/%s/merge_requests/%d/approvals", proj, number)
	approvalResp, err := c.get(ctx, approvalPath)
	if err != nil {
		return nil, fmt.Errorf("get approvals for !%d: %w", number, err)
	}

	var approvals struct {
		ApprovedBy []struct {
			User struct {
				ID       int    `json:"id"`
				Username string `json:"username"`
			} `json:"user"`
		} `json:"approved_by"`
	}
	if err := decodeJSON(approvalResp, &approvals); err != nil {
		return nil, fmt.Errorf("decode approvals for !%d: %w", number, err)
	}

	for _, entry := range approvals.ApprovedBy {
		result = append(result, forge.PullRequestReview{
			ID:    -entry.User.ID,
			User:  entry.User.Username,
			State: "APPROVED",
		})
	}

	// 2. Get notes (comments) on the MR.
	for page := 1; page <= 100; page++ {
		notesPath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes?per_page=100&page=%d&sort=asc",
			proj, number, page)
		notesResp, err := c.get(ctx, notesPath)
		if err != nil {
			return nil, fmt.Errorf("list notes for !%d page %d: %w", number, page, err)
		}

		var notes []struct {
			ID        int    `json:"id"`
			Body      string `json:"body"`
			System    bool   `json:"system"`
			CreatedAt string `json:"created_at"`
			Author    struct {
				ID       int    `json:"id"`
				Username string `json:"username"`
			} `json:"author"`
		}
		if err := decodeJSON(notesResp, &notes); err != nil {
			return nil, fmt.Errorf("decode notes for !%d page %d: %w", number, page, err)
		}

		for _, note := range notes {
			if note.System {
				continue
			}
			state := "COMMENTED"
			if strings.Contains(note.Body, requestChangesMarker) {
				state = "CHANGES_REQUESTED"
			}
			result = append(result, forge.PullRequestReview{
				ID:          note.ID,
				User:        note.Author.Username,
				State:       state,
				Body:        note.Body,
				SubmittedAt: note.CreatedAt,
			})
		}

		if len(notes) < 100 {
			break
		}
	}

	return result, nil
}

// gitlabLineRangePoint is one end of a GitLab multi-line position range.
type gitlabLineRangePoint struct {
	Type    string `json:"type"`
	OldLine *int   `json:"old_line"`
	NewLine *int   `json:"new_line"`
}

// gitlabSideLine maps a GitLab diff position to the normalized side and the
// line number on that side. lineType is a line_range point's "old" or "new"
// type; it is empty for unchanged context lines and for the top-level
// position, in which case the new side wins whenever a new line exists. A
// position with only old_line is a removed line on the left side.
func gitlabSideLine(lineType string, oldLine, newLine *int) (*forge.DiffSide, *int) {
	var side forge.DiffSide
	var line *int
	switch {
	case lineType == "old" && oldLine != nil:
		side, line = forge.DiffSideLeft, oldLine
	case lineType == "new" && newLine != nil:
		side, line = forge.DiffSideRight, newLine
	case newLine != nil:
		side, line = forge.DiffSideRight, newLine
	case oldLine != nil:
		side, line = forge.DiffSideLeft, oldLine
	default:
		return nil, nil
	}
	value := *line
	return &side, &value
}

type gitlabDiscussionActor struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
}

// ListPullRequestReviewThreads maps GitLab merge-request discussions to the
// common review-thread model. A discussion is resolved when all of its
// resolvable notes are marked resolved; the latest resolver and note authors
// are preserved so consumers can distinguish human and bot resolutions.
// Positions are compared with the MR's current diff_refs: only a position
// on the current diff reports current line numbers and IsOutdated false.
func (c *LiveClient) ListPullRequestReviewThreads(ctx context.Context, owner, repo string, number int) (forge.ReviewThreadPage, error) {
	proj := projectPath(owner, repo)
	result := forge.ReviewThreadPage{}
	actorTypes := make(map[int]string)
	actorRoles := make(map[int]struct {
		role     normevent.ActorRole
		verified bool
	})
	lookupActorType := func(actor *gitlabDiscussionActor) string {
		if actor == nil || actor.ID == 0 {
			return "Unknown"
		}
		if actorType, ok := actorTypes[actor.ID]; ok {
			return actorType
		}

		actorType := "Unknown"
		resp, err := c.get(ctx, fmt.Sprintf("/users/%d", actor.ID))
		if err == nil {
			var user struct {
				Bot *bool `json:"bot"`
			}
			if decodeErr := decodeJSON(resp, &user); decodeErr == nil {
				actorType = gitlabActorType(user.Bot)
			}
		}
		actorTypes[actor.ID] = actorType
		return actorType
	}
	lookupActorRole := func(actor *gitlabDiscussionActor, actorType string) (normevent.ActorRole, bool) {
		if actor == nil || actor.ID == 0 || actorType != "User" {
			return normevent.RoleNone, false
		}
		if cached, ok := actorRoles[actor.ID]; ok {
			return cached.role, cached.verified
		}

		level, err := c.GetProjectMemberAccessLevel(ctx, owner, repo, int64(actor.ID))
		if err != nil {
			verified := forge.IsNotFound(err)
			actorRoles[actor.ID] = struct {
				role     normevent.ActorRole
				verified bool
			}{normevent.RoleNone, verified}
			return normevent.RoleNone, verified
		}
		role := normevent.MapGitLabAccessLevel(level)
		actorRoles[actor.ID] = struct {
			role     normevent.ActorRole
			verified bool
		}{role, true}
		return role, true
	}
	// The MR's current diff_refs are fetched at most once, on the first
	// positioned note. A failed fetch leaves them nil, so every position's
	// outdated state stays unknown rather than failing the listing.
	var currentRefs *mrDiffRefs
	currentRefsFetched := false
	currentDiffRefs := func() *mrDiffRefs {
		if currentRefsFetched {
			return currentRefs
		}
		currentRefsFetched = true
		refs, err := c.getMergeRequestDiffRefs(ctx, proj, number)
		if err != nil {
			if forge.IsTransient(err) {
				log.Printf("get merge request !%d diff refs failed, discussion positions left unverified: %v", number, err)
			}
			return nil
		}
		currentRefs = refs
		return currentRefs
	}

	for page := 1; page <= 20; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests/%d/discussions?per_page=100&page=%d",
			proj, number, page)
		resp, err := c.get(ctx, path)
		if err != nil {
			return forge.ReviewThreadPage{}, fmt.Errorf("list discussions for !%d page %d: %w", number, page, err)
		}

		var discussions []struct {
			ID    string `json:"id"`
			Notes []struct {
				ID         int                    `json:"id"`
				Body       string                 `json:"body"`
				System     bool                   `json:"system"`
				CreatedAt  string                 `json:"created_at"`
				Resolvable bool                   `json:"resolvable"`
				Resolved   bool                   `json:"resolved"`
				ResolvedAt *string                `json:"resolved_at"`
				Author     gitlabDiscussionActor  `json:"author"`
				ResolvedBy *gitlabDiscussionActor `json:"resolved_by"`
				Position   *struct {
					BaseSHA   string `json:"base_sha"`
					StartSHA  string `json:"start_sha"`
					HeadSHA   string `json:"head_sha"`
					NewPath   string `json:"new_path"`
					OldPath   string `json:"old_path"`
					NewLine   *int   `json:"new_line"`
					OldLine   *int   `json:"old_line"`
					LineRange *struct {
						Start *gitlabLineRangePoint `json:"start"`
					} `json:"line_range"`
				} `json:"position"`
			} `json:"notes"`
		}
		if err := decodeJSON(resp, &discussions); err != nil {
			return forge.ReviewThreadPage{}, fmt.Errorf("decode discussions for !%d page %d: %w", number, page, err)
		}

		for _, discussion := range discussions {
			thread := forge.ReviewThread{ID: discussion.ID, ResolvedByRole: normevent.RoleNone}
			hasResolvableNote := false
			allResolvableNotesResolved := true
			var resolvedBy *gitlabDiscussionActor
			var resolvedAt time.Time
			resolvedNoteID := 0
			resolvedNoteSelected := false
			for _, note := range discussion.Notes {
				if note.System || !note.Resolvable {
					continue
				}
				hasResolvableNote = true
				if !note.Resolved {
					allResolvableNotesResolved = false
					continue
				}
				noteResolvedAt := time.Time{}
				if note.ResolvedAt != nil {
					noteResolvedAt, _ = time.Parse(time.RFC3339Nano, *note.ResolvedAt)
				}
				if !resolvedNoteSelected || noteResolvedAt.After(resolvedAt) ||
					(noteResolvedAt.Equal(resolvedAt) && note.ID > resolvedNoteID) {
					resolvedBy = note.ResolvedBy
					resolvedAt = noteResolvedAt
					resolvedNoteID = note.ID
					resolvedNoteSelected = true
				}
			}
			thread.IsResolved = hasResolvableNote && allResolvableNotesResolved
			if thread.IsResolved && resolvedBy != nil {
				thread.ResolvedBy = resolvedBy.Username
				thread.ResolvedByType = lookupActorType(resolvedBy)
				thread.ResolvedByRole, thread.ResolvedByRoleVerified = lookupActorRole(resolvedBy, thread.ResolvedByType)
			}

			for _, note := range discussion.Notes {
				if note.System {
					continue
				}

				authorType := lookupActorType(&note.Author)
				authorRole, authorRoleVerified := lookupActorRole(&note.Author, authorType)
				thread.Comments = append(thread.Comments, forge.ReviewThreadComment{
					Author:             note.Author.Username,
					AuthorType:         authorType,
					AuthorRole:         authorRole,
					AuthorRoleVerified: authorRoleVerified,
					Body:               note.Body,
					CreatedAt:          note.CreatedAt,
				})
				if note.Position != nil {
					thread.Path = note.Position.NewPath
					if note.Position.NewLine == nil && note.Position.OldLine != nil {
						thread.Path = note.Position.OldPath
					} else if thread.Path == "" {
						thread.Path = note.Position.OldPath
					}
					var line, startLine *int
					thread.Side, line = gitlabSideLine("", note.Position.OldLine, note.Position.NewLine)
					thread.StartSide = nil
					if lr := note.Position.LineRange; lr != nil && lr.Start != nil {
						rangeStartSide, rangeStartLine := gitlabSideLine(lr.Start.Type, lr.Start.OldLine, lr.Start.NewLine)
						if rangeStartLine != nil && (line == nil || *rangeStartLine != *line || *rangeStartSide != *thread.Side) {
							thread.StartSide, startLine = rangeStartSide, rangeStartLine
						}
					}

					// Only a position whose diff refs match the MR's current
					// diff_refs is a current position. Outdated and unknown
					// positions keep their path and sides but expose no
					// current line numbers.
					positionRefs := &mrDiffRefs{
						BaseSHA:  note.Position.BaseSHA,
						StartSHA: note.Position.StartSHA,
						HeadSHA:  note.Position.HeadSHA,
					}
					thread.IsOutdated = gitlabPositionOutdated(positionRefs, currentDiffRefs())
					if thread.IsOutdated != nil && !*thread.IsOutdated {
						thread.Line, thread.StartLine = line, startLine
						thread.OldLine, thread.NewLine = note.Position.OldLine, note.Position.NewLine
					} else {
						thread.Line, thread.StartLine = nil, nil
						thread.OldLine, thread.NewLine = nil, nil
					}
				}
			}
			result.Threads = append(result.Threads, thread)
		}

		if len(discussions) < 100 {
			break
		}
		if page == 20 {
			result.Truncated = true
		}
	}

	return result, nil
}

// gitlabPositionOutdated compares a discussion position's diff refs with
// the MR's current diff_refs, mirroring GitLab's own check for an active
// diff note. It returns nil when either set of refs is incomplete or
// unavailable, so an unverifiable position is never reported as current.
func gitlabPositionOutdated(position, current *mrDiffRefs) *bool {
	if !position.usable("") || !current.usable("") {
		return nil
	}
	outdated := !strings.EqualFold(position.BaseSHA, current.BaseSHA) ||
		!strings.EqualFold(position.StartSHA, current.StartSHA) ||
		!strings.EqualFold(position.HeadSHA, current.HeadSHA)
	return &outdated
}

// gitlabActorType fails closed when GitLab does not identify whether an actor
// is a bot. Callers use the User value to trust a human resolution.
func gitlabActorType(bot *bool) string {
	if bot == nil {
		return "Unknown"
	}
	if *bot {
		return "Bot"
	}
	return "User"
}

// DismissPullRequestReview dismisses a review on a merge request.
//
// On GitLab, if the review was an approval, this unapproves the MR.
// For non-approval reviews backed by a request-changes note, this edits
// the note to replace the request-changes marker with a dismissed marker
// so ListPullRequestReviews stops reporting it as CHANGES_REQUESTED.
func (c *LiveClient) DismissPullRequestReview(ctx context.Context, owner, repo string, number, reviewID int, message string) error {
	// Check if this reviewID corresponds to an approver by looking up
	// the approval state. The reviewID for approvals is the user ID.
	proj := projectPath(owner, repo)

	approvalPath := fmt.Sprintf("/projects/%s/merge_requests/%d/approvals", proj, number)
	approvalResp, err := c.get(ctx, approvalPath)
	if err != nil {
		return fmt.Errorf("get approvals for !%d: %w", number, err)
	}

	var approvals struct {
		ApprovedBy []struct {
			User struct {
				ID       int    `json:"id"`
				Username string `json:"username"`
			} `json:"user"`
		} `json:"approved_by"`
	}
	if err := decodeJSON(approvalResp, &approvals); err != nil {
		return fmt.Errorf("decode approvals for !%d: %w", number, err)
	}

	isApproval := false
	var approverUsername string
	if reviewID < 0 {
		userID := -reviewID
		for _, entry := range approvals.ApprovedBy {
			if entry.User.ID == userID {
				isApproval = true
				approverUsername = entry.User.Username
				break
			}
		}
	}

	if !isApproval {
		// The reviewID may be a note ID for a CHANGES_REQUESTED review.
		// Edit the note to remove the request-changes marker so
		// ListPullRequestReviews stops reporting it as CHANGES_REQUESTED.
		return c.dismissRequestChangesNote(ctx, proj, number, reviewID, message)
	}

	// GitLab's /unapprove always removes the authenticated user's approval,
	// not a specific reviewer's. Verify the reviewID matches our user.
	authUser, err := c.GetAuthenticatedUser(ctx)
	if err != nil {
		return fmt.Errorf("get authenticated user for dismiss: %w", err)
	}
	if approverUsername != authUser {
		return fmt.Errorf("dismiss approval on !%d: %w: can only unapprove the authenticated user's own approval", number, forge.ErrNotSupported)
	}

	unapprovePath := fmt.Sprintf("/projects/%s/merge_requests/%d/unapprove", proj, number)
	resp, err := c.post(ctx, unapprovePath, nil)
	if err != nil {
		return fmt.Errorf("unapprove merge request !%d: %w", number, err)
	}
	resp.Body.Close()

	// If a dismiss message was provided, post it as a note.
	if message != "" {
		notePath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes", proj, number)
		noteResp, err := c.post(ctx, notePath, map[string]string{
			"body": "Review dismissed: " + message,
		})
		if err != nil {
			return fmt.Errorf("post dismiss message on !%d: %w", number, err)
		}
		noteResp.Body.Close()
	}

	return nil
}

const dismissedMarker = "<!-- fullsend:dismissed -->"

// dismissRequestChangesNote edits a request-changes note to replace the
// marker with a dismissed marker so ListPullRequestReviews stops reporting
// it as CHANGES_REQUESTED.
func (c *LiveClient) dismissRequestChangesNote(ctx context.Context, proj string, mrIID, noteID int, message string) error {
	notePath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes/%d", proj, mrIID, noteID)
	resp, err := c.get(ctx, notePath)
	if err != nil {
		return fmt.Errorf("get note %d on !%d: %w", noteID, mrIID, err)
	}
	var note struct {
		Body string `json:"body"`
	}
	if err := decodeJSON(resp, &note); err != nil {
		return fmt.Errorf("decode note %d on !%d: %w", noteID, mrIID, err)
	}

	if !strings.Contains(note.Body, requestChangesMarker) {
		return nil
	}

	newBody := strings.Replace(note.Body, requestChangesMarker, dismissedMarker, 1)
	if message != "" {
		newBody += "\n\n_Dismissed: " + message + "_"
	}
	putResp, err := c.put(ctx, notePath, map[string]string{"body": newBody})
	if err != nil {
		return fmt.Errorf("dismiss note %d on !%d: %w", noteID, mrIID, err)
	}
	putResp.Body.Close()
	return nil
}

const approvalFallbackNote = "Formal API approval skipped (MR author matches the review bot identity); recording the verdict as a note instead."

// isCredentialFailure reports whether a GitLab 401 body from POST
// /approve indicates a genuine credential problem (invalid, expired, or
// revoked token) rather than an authorization refusal such as the
// self-approval block. It is only consulted by the post-hoc 401 safety
// net in CreatePullRequestReview — the primary path checks identity
// before making the call and never sees this 401 for the common
// same-identity case. GitLab returns the same generic "401
// Unauthorized" body (or an empty body) for both cases, so message text
// alone cannot distinguish "self-approval" from other approval
// ineligibility reasons — only known credential-failure phrasing is
// treated as a hard error here. Every other 401 is verified against the
// authenticated identity (isAuthenticatedUserMRAuthor) before the
// caller assumes self-approval and falls back to a note.
func isCredentialFailure(msg string) bool {
	lower := strings.ToLower(strings.TrimSpace(msg))
	switch {
	case strings.Contains(lower, "invalid token"),
		strings.Contains(lower, "bad credentials"),
		strings.Contains(lower, "access token"),
		strings.Contains(lower, "expired"),
		strings.Contains(lower, "revoked"),
		strings.Contains(lower, "insufficient_scope"),
		strings.Contains(lower, "token is invalid"),
		strings.Contains(lower, "not authenticated"):
		return true
	}
	return false
}

// isAuthenticatedUserMRAuthor reports whether the authenticated bot
// identity is the author of the given merge request. CreatePullRequestReview
// calls this before attempting POST /approve: on GitLab,
// merge_requests_author_approval is false by default, so an authenticated
// user who is also the MR author can never have their approval accepted.
// When this reports true, the approve call is skipped entirely in favor
// of posting a note. It is also consulted a second time, as a safety
// net, if a 401 arrives despite that pre-check (e.g., the check errored,
// or resolved to a different identity than the one project settings end
// up rejecting). An error here means the check could not be performed;
// callers must fail closed (return the error, or fall through to the
// normal approve call before the fact) rather than assume self-approval.
// An empty username from either lookup is treated the same way — GitLab
// always populates it on a 200 response, so an empty string signals a
// lookup that didn't actually resolve an identity, and comparing two
// empty strings as equal would otherwise be a false positive match.
func (c *LiveClient) isAuthenticatedUserMRAuthor(ctx context.Context, owner, repo string, number int) (bool, error) {
	authUser, err := c.GetAuthenticatedUser(ctx)
	if err != nil {
		return false, fmt.Errorf("check authenticated user: %w", err)
	}
	if authUser == "" {
		return false, fmt.Errorf("get authenticated user: empty username")
	}
	info, err := c.GetPullRequestInfo(ctx, owner, repo, number)
	if err != nil {
		return false, fmt.Errorf("get merge request !%d author: %w", number, err)
	}
	if info.AuthorID == "" {
		return false, fmt.Errorf("get merge request !%d author: empty author username", number)
	}
	return info.AuthorID == authUser, nil
}

// postApprovalFallbackNote records an approve verdict as an MR note in
// place of a formal /approve call — either because the call was skipped
// upfront (the authenticated user is known to be the MR author) or,
// as a safety net, because GitLab rejected the call for that reason.
func (c *LiveClient) postApprovalFallbackNote(ctx context.Context, proj string, number int, body string) error {
	fallbackBody := approvalFallbackNote
	if body != "" {
		fallbackBody = body + "\n\n" + approvalFallbackNote
	}
	notePath := fmt.Sprintf("/projects/%s/merge_requests/%d/notes", proj, number)
	noteResp, err := c.post(ctx, notePath, map[string]string{"body": fallbackBody})
	if err != nil {
		return fmt.Errorf("post approval fallback comment on !%d: %w", number, err)
	}
	noteResp.Body.Close()
	return nil
}
