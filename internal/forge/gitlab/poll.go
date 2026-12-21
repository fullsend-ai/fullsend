package gitlab

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/poll"
)

// PollClient wraps a LiveClient to satisfy poll.GitLabClient.
//
// A separate type is needed because poll.GitLabClient.GetIssue returns
// *poll.Issue while forge.Client.GetIssue returns *forge.Issue. Go does
// not allow two methods with the same name and different return types on
// a single struct, so PollClient shadows GetIssue with the poll-specific
// version and inherits the remaining methods (ForceCommitFileToBranch,
// CommitFileToBranch, GetBranchRef, GetFileContentAtRef, DeleteRef,
// GetAuthenticatedUser) from the embedded LiveClient.
type PollClient struct {
	*LiveClient
}

// Compile-time interface check.
var _ poll.GitLabClient = (*PollClient)(nil)

// NewPollClient wraps a LiveClient for use with the cron poller.
func NewPollClient(c *LiveClient) *PollClient {
	return &PollClient{LiveClient: c}
}

// GetUserBot reads the full user record because nested issue author objects
// omit bot on some GitLab versions. A missing field is not proof of a human.
func (pc *PollClient) GetUserBot(ctx context.Context, userID int) (bool, error) {
	if userID <= 0 {
		return false, fmt.Errorf("invalid user ID %d", userID)
	}
	resp, err := pc.get(ctx, fmt.Sprintf("/users/%d", userID))
	if err != nil {
		return false, fmt.Errorf("get user %d: %w", userID, err)
	}
	var user struct {
		ID  int   `json:"id"`
		Bot *bool `json:"bot"`
	}
	if err := decodeJSON(resp, &user); err != nil {
		return false, fmt.Errorf("decode user %d: %w", userID, err)
	}
	if user.ID != userID || user.Bot == nil {
		return false, fmt.Errorf("user %d response lacks matching ID or bot flag", userID)
	}
	return *user.Bot, nil
}

const pollPerPage = 100

// ListIssuesUpdatedSince returns all project issues updated after the
// given timestamp. Results are paginated; all pages are fetched.
func (pc *PollClient) ListIssuesUpdatedSince(ctx context.Context, owner, repo string, since time.Time) ([]poll.Issue, error) {
	proj := projectPath(owner, repo)
	var result []poll.Issue

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/issues?updated_after=%s&per_page=%d&page=%d",
			proj, url.QueryEscape(since.UTC().Format(time.RFC3339)), pollPerPage, page)

		resp, err := pc.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list issues updated since page %d: %w", page, err)
		}

		var raw []poll.Issue
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode issues page %d: %w", page, err)
		}

		result = append(result, raw...)

		if len(raw) < pollPerPage {
			break
		}
	}

	return result, nil
}

// ListMergeRequestsUpdatedSince returns all project merge requests
// updated after the given timestamp. Results are paginated.
func (pc *PollClient) ListMergeRequestsUpdatedSince(ctx context.Context, owner, repo string, since time.Time) ([]poll.MergeRequest, error) {
	proj := projectPath(owner, repo)
	var result []poll.MergeRequest

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests?updated_after=%s&per_page=%d&page=%d",
			proj, url.QueryEscape(since.UTC().Format(time.RFC3339)), pollPerPage, page)

		resp, err := pc.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list merge requests updated since page %d: %w", page, err)
		}

		var raw []poll.MergeRequest
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode merge requests page %d: %w", page, err)
		}

		result = append(result, raw...)

		if len(raw) < pollPerPage {
			break
		}
	}

	return result, nil
}

// ListProjectEvents returns project events matching the given target
// type (e.g. "note") created after the given timestamp. The GitLab
// Events API "after" parameter is date-only (ISO 8601, exclusive), so
// we widen the window by one day and filter client-side.
func (pc *PollClient) ListProjectEvents(ctx context.Context, owner, repo string, targetType string, after time.Time) ([]poll.ProjectEvent, error) {
	proj := projectPath(owner, repo)

	// Widen date window: subtract one day so we don't miss events
	// on the boundary (the API "after" parameter is exclusive and
	// date-only).
	apiDate := after.AddDate(0, 0, -1).UTC().Format("2006-01-02")

	var result []poll.ProjectEvent

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/events?target_type=%s&after=%s&per_page=%d&page=%d",
			proj, url.QueryEscape(targetType), apiDate, pollPerPage, page)

		resp, err := pc.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list project events page %d: %w", page, err)
		}

		var raw []poll.ProjectEvent
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode project events page %d: %w", page, err)
		}

		// Client-side timestamp filtering: only include events at or
		// after the requested time.
		for _, ev := range raw {
			if !ev.CreatedAt.Before(after) {
				result = append(result, ev)
			}
		}

		if len(raw) < pollPerPage {
			break
		}
	}

	return result, nil
}

// ListIssueNotes returns all notes on the given issue in ascending
// created_at order.
func (pc *PollClient) ListIssueNotes(ctx context.Context, owner, repo string, issueIID int) ([]poll.Note, error) {
	proj := projectPath(owner, repo)
	var result []poll.Note

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/issues/%d/notes?sort=asc&per_page=%d&page=%d",
			proj, issueIID, pollPerPage, page)

		resp, err := pc.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list issue notes page %d: %w", page, err)
		}

		var raw []poll.Note
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode issue notes page %d: %w", page, err)
		}

		result = append(result, raw...)

		if len(raw) < pollPerPage {
			break
		}
	}

	return result, nil
}

// ListMergeRequestNotes returns all notes on the given merge request
// in ascending created_at order.
func (pc *PollClient) ListMergeRequestNotes(ctx context.Context, owner, repo string, mrIID int) ([]poll.Note, error) {
	proj := projectPath(owner, repo)
	var result []poll.Note

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests/%d/notes?sort=asc&per_page=%d&page=%d",
			proj, mrIID, pollPerPage, page)

		resp, err := pc.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list merge request notes page %d: %w", page, err)
		}

		var raw []poll.Note
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode merge request notes page %d: %w", page, err)
		}

		result = append(result, raw...)

		if len(raw) < pollPerPage {
			break
		}
	}

	return result, nil
}

// ListMergeRequestDiffVersions returns every diff version of the given
// merge request. GitLab records a new version on each push to the source
// branch.
func (pc *PollClient) ListMergeRequestDiffVersions(ctx context.Context, owner, repo string, mrIID int) ([]poll.MergeRequestDiffVersion, error) {
	proj := projectPath(owner, repo)
	var result []poll.MergeRequestDiffVersion

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests/%d/versions?per_page=%d&page=%d",
			proj, mrIID, pollPerPage, page)

		resp, err := pc.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list merge request diff versions page %d: %w", page, err)
		}

		var raw []poll.MergeRequestDiffVersion
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode merge request diff versions page %d: %w", page, err)
		}

		result = append(result, raw...)

		if len(raw) < pollPerPage {
			break
		}
	}

	return result, nil
}

// ListMergeRequestCommits returns every commit of the given merge request
// in the order the merge request commits API returns them.
func (pc *PollClient) ListMergeRequestCommits(ctx context.Context, owner, repo string, mrIID int) ([]poll.Commit, error) {
	proj := projectPath(owner, repo)
	var result []poll.Commit

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/merge_requests/%d/commits?per_page=%d&page=%d",
			proj, mrIID, pollPerPage, page)

		resp, err := pc.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list merge request commits page %d: %w", page, err)
		}

		var raw []poll.Commit
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode merge request commits page %d: %w", page, err)
		}

		result = append(result, raw...)

		if len(raw) < pollPerPage {
			break
		}
	}

	return result, nil
}

// ListResourceLabelEvents returns all resource label events for the
// given issue in ascending ID order.
func (pc *PollClient) ListResourceLabelEvents(ctx context.Context, owner, repo string, issueIID int) ([]poll.ResourceLabelEvent, error) {
	proj := projectPath(owner, repo)
	var result []poll.ResourceLabelEvent

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/issues/%d/resource_label_events?per_page=%d&page=%d",
			proj, issueIID, pollPerPage, page)

		resp, err := pc.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list resource label events page %d: %w", page, err)
		}

		var raw []poll.ResourceLabelEvent
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode resource label events page %d: %w", page, err)
		}

		result = append(result, raw...)

		if len(raw) < pollPerPage {
			break
		}
	}

	return result, nil
}

// GetCIVariable returns the value of a CI/CD variable by key.
func (pc *PollClient) GetCIVariable(ctx context.Context, owner, repo, name string) (string, error) {
	path := fmt.Sprintf("/projects/%s/variables/%s",
		projectPath(owner, repo), url.PathEscape(name))

	resp, err := pc.get(ctx, path)
	if err != nil {
		return "", fmt.Errorf("get CI variable %s: %w", name, err)
	}

	var result struct {
		Value string `json:"value"`
	}
	if err := decodeJSON(resp, &result); err != nil {
		return "", fmt.Errorf("decode CI variable %s: %w", name, err)
	}
	return result.Value, nil
}

// CreateNoteAwardEmoji adds an emoji reaction to a note. noteableType
// must be "Issue" or "MergeRequest" to select the correct API path.
func (pc *PollClient) CreateNoteAwardEmoji(ctx context.Context, owner, repo string, noteableType string, noteableIID, noteID int, emoji string) error {
	proj := projectPath(owner, repo)

	var segment string
	switch noteableType {
	case "Issue":
		segment = "issues"
	case "MergeRequest":
		segment = "merge_requests"
	default:
		return fmt.Errorf("unsupported noteable type %q: must be Issue or MergeRequest", noteableType)
	}

	path := fmt.Sprintf("/projects/%s/%s/%d/notes/%d/award_emoji",
		proj, segment, noteableIID, noteID)

	body := map[string]string{"name": emoji}
	prefix := "!"
	if noteableType == "Issue" {
		prefix = "#"
	}

	resp, err := pc.post(ctx, path, body)
	if err != nil {
		return fmt.Errorf("create award emoji on %s %s%d note %d: %w", noteableType, prefix, noteableIID, noteID, err)
	}
	resp.Body.Close()
	return nil
}

// CreateMergeRequestNote posts a note on a merge request, independent of
// the client's WithNoteTarget configuration (the poller reads notes on
// both issues and merge requests).
func (pc *PollClient) CreateMergeRequestNote(ctx context.Context, owner, repo string, mrIID int, body string) error {
	if _, err := pc.createNote(ctx, owner, repo, "merge_requests", mrIID, body); err != nil {
		return fmt.Errorf("create note on merge request !%d: %w", mrIID, err)
	}
	return nil
}

// CreateIssueNote posts a note on an issue, independent of the client's
// WithNoteTarget configuration.
func (pc *PollClient) CreateIssueNote(ctx context.Context, owner, repo string, issueIID int, body string) error {
	if _, err := pc.createNote(ctx, owner, repo, "issues", issueIID, body); err != nil {
		return fmt.Errorf("create note on issue #%d: %w", issueIID, err)
	}
	return nil
}

// ListPipelineJobs returns every job of the given pipeline, with the raw
// GitLab status, failure_reason and started_at the poller's agent-run
// retry check reads. Results are paginated; all pages are fetched.
func (pc *PollClient) ListPipelineJobs(ctx context.Context, owner, repo string, pipelineID int64) ([]poll.PipelineJob, error) {
	proj := projectPath(owner, repo)
	var result []poll.PipelineJob

	for page := 1; page <= 100; page++ {
		path := fmt.Sprintf("/projects/%s/pipelines/%d/jobs?per_page=%d&page=%d",
			proj, pipelineID, pollPerPage, page)

		resp, err := pc.get(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list pipeline %d jobs page %d: %w", pipelineID, page, err)
		}

		var raw []poll.PipelineJob
		if err := decodeJSON(resp, &raw); err != nil {
			return nil, fmt.Errorf("decode pipeline %d jobs page %d: %w", pipelineID, page, err)
		}

		result = append(result, raw...)

		if len(raw) < pollPerPage {
			break
		}
	}

	return result, nil
}

// GetIssue returns a single issue by its project-scoped IID.
// This method shadows LiveClient.GetIssue to return *poll.Issue
// instead of *forge.Issue.
func (pc *PollClient) GetIssue(ctx context.Context, owner, repo string, issueIID int) (*poll.Issue, error) {
	path := fmt.Sprintf("/projects/%s/issues/%d",
		projectPath(owner, repo), issueIID)

	resp, err := pc.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("get issue #%d: %w", issueIID, err)
	}

	var issue poll.Issue
	if err := decodeJSON(resp, &issue); err != nil {
		return nil, fmt.Errorf("decode issue #%d: %w", issueIID, err)
	}
	return &issue, nil
}

// GetMemberAccessLevel returns the access level for a project member.
// Uses the /members/all/:user_id endpoint to include inherited
// group-level membership.
func (pc *PollClient) GetMemberAccessLevel(ctx context.Context, owner, repo string, userID int) (int, error) {
	path := fmt.Sprintf("/projects/%s/members/all/%d",
		projectPath(owner, repo), userID)

	resp, err := pc.get(ctx, path)
	if err != nil {
		return 0, fmt.Errorf("get member access level for user %d: %w", userID, err)
	}

	var member struct {
		AccessLevel int `json:"access_level"`
	}
	if err := decodeJSON(resp, &member); err != nil {
		return 0, fmt.Errorf("decode member access level for user %d: %w", userID, err)
	}
	return member.AccessLevel, nil
}

// GetProjectPath returns the path_with_namespace for a project by its
// numeric ID.
func (pc *PollClient) GetProjectPath(ctx context.Context, projectID int) (string, error) {
	path := fmt.Sprintf("/projects/%s", strconv.Itoa(projectID))

	resp, err := pc.get(ctx, path)
	if err != nil {
		return "", fmt.Errorf("get project path for ID %d: %w", projectID, err)
	}

	var project struct {
		PathWithNamespace string `json:"path_with_namespace"`
	}
	if err := decodeJSON(resp, &project); err != nil {
		return "", fmt.Errorf("decode project path for ID %d: %w", projectID, err)
	}
	return project.PathWithNamespace, nil
}

// GetMergeRequest returns a single merge request by its project-scoped IID.
func (pc *PollClient) GetMergeRequest(ctx context.Context, owner, repo string, mrIID int) (*poll.MergeRequest, error) {
	path := fmt.Sprintf("/projects/%s/merge_requests/%d",
		projectPath(owner, repo), mrIID)

	resp, err := pc.get(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("get merge request !%d: %w", mrIID, err)
	}

	var mr poll.MergeRequest
	if err := decodeJSON(resp, &mr); err != nil {
		return nil, fmt.Errorf("decode merge request !%d: %w", mrIID, err)
	}
	return &mr, nil
}

// CreatePipelineWithInputs creates a new pipeline on the given ref using
// typed GitLab CI/CD pipeline inputs instead of user-defined pipeline
// variables. Returns the pipeline ID and web URL.
func (pc *PollClient) CreatePipelineWithInputs(ctx context.Context, deadline time.Time, owner, repo, ref string, inputs map[string]forge.PipelineInputValue) (int64, string, error) {
	p, err := pc.LiveClient.createPipelineWithInputs(ctx, deadline, owner, repo, ref, inputs)
	if err != nil {
		return 0, "", err
	}
	return p.ID, p.WebURL, nil
}

// CreateChildPipelineWithInputs starts a source=pipeline downstream
// pipeline on ref, authenticated by jobToken (the running job's
// CI_JOB_TOKEN) and parameterized by typed pipeline inputs. Returns the
// pipeline ID and web URL.
func (pc *PollClient) CreateChildPipelineWithInputs(ctx context.Context, deadline time.Time, owner, repo, ref, jobToken string, inputs map[string]forge.PipelineInputValue) (int64, string, error) {
	p, err := pc.LiveClient.TriggerPipelineWithJobToken(ctx, deadline, owner, repo, ref, jobToken, inputs)
	if err != nil {
		return 0, "", err
	}
	return p.ID, p.WebURL, nil
}

// GetAuthenticatedUserID returns the numeric user ID of the
// authenticated GitLab user. Used by the CLI to set the bot user ID
// for event filtering.
func (pc *PollClient) GetAuthenticatedUserID(ctx context.Context) (int, error) {
	resp, err := pc.get(ctx, "/user")
	if err != nil {
		return 0, fmt.Errorf("get authenticated user ID: %w", err)
	}
	var user struct {
		ID int `json:"id"`
	}
	if err := decodeJSON(resp, &user); err != nil {
		return 0, fmt.Errorf("decode user ID: %w", err)
	}
	if user.ID == 0 {
		return 0, fmt.Errorf("get authenticated user ID: API returned zero ID")
	}
	return user.ID, nil
}
