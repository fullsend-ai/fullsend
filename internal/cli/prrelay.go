package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/spf13/cobra"
)

// The permissionless PR job supplies selectors only. Never take identity,
// authorization, head refs, labels or a review verdict from its artifact.
type prRelayHint struct {
	Number   int    `json:"number"`
	Action   string `json:"action"`
	Label    string `json:"label"`
	ReviewID int    `json:"review_id"`
}

type relayRepository struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
}

type relayPullRequest struct {
	Base struct {
		SHA string `json:"sha"`
	} `json:"base"`
	Number int `json:"number"`
}

type prRelayRun struct {
	CreatedAt  string          `json:"created_at"`
	Event      string          `json:"event"`
	Conclusion string          `json:"conclusion"`
	Path       string          `json:"path"`
	HeadRepo   relayRepository `json:"head_repository"`
	HeadSHA    string          `json:"head_sha"`
	HeadBranch string          `json:"head_branch"`
	Actor      struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"actor"`
	PullRequests []relayPullRequest `json:"pull_requests"`
}

func newResolvePRRelayCmd() *cobra.Command {
	return &cobra.Command{
		Use: "resolve-pr-relay", Short: "Validate a same-repository GitHub PR relay and restore its dispatch event",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newAuthenticatedGitHubClient("", "")
			if err != nil {
				return err
			}
			f, err := os.Open(os.Getenv("GITHUB_EVENT_PATH"))
			if err != nil {
				return err
			}
			defer f.Close()
			return resolvePRRelay(cmd.Context(), c, os.Getenv("GITHUB_REPOSITORY"), f, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
}

// A superseded run is normal. Empty output stops both dispatch paths before
// either can mint a token or take the new review's concurrency slot.
func resolvePRRelay(ctx context.Context, c forge.Client, repository string, event, input io.Reader, out io.Writer) error {
	var envelope struct {
		Repository relayRepository `json:"repository"`
		Run        prRelayRun      `json:"workflow_run"`
	}
	if err := json.NewDecoder(event).Decode(&envelope); err != nil {
		return fmt.Errorf("read workflow run: %w", err)
	}
	r := envelope.Run
	owner, repo, err := splitReviewRepo(repository)
	if err != nil || !githubOwnerPattern.MatchString(owner) || !githubRepoPattern.MatchString(repo) ||
		envelope.Repository.ID <= 0 || envelope.Repository.FullName != repository || r.HeadRepo != envelope.Repository ||
		r.Path != ".github/workflows/fullsend-fork-pr.yaml" || r.Conclusion != "success" ||
		(r.Event != "pull_request" && r.Event != "pull_request_review") ||
		!hexSHARe.MatchString(r.HeadSHA) || r.HeadBranch == "" || r.Actor.Login == "" {
		return fmt.Errorf("invalid same-repository PR relay")
	}
	if r.Actor.Login == "dependabot[bot]" || r.HeadBranch == "fullsend/scaffold-install" {
		return nil
	}
	const limit = 1024
	raw, err := io.ReadAll(io.LimitReader(input, limit+1))
	var hint prRelayHint
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &hint) != nil || hint.Number <= 0 {
		return fmt.Errorf("invalid PR relay selectors")
	}
	if len(r.PullRequests) > 0 && !slices.ContainsFunc(r.PullRequests, func(p relayPullRequest) bool { return p.Number == hint.Number }) {
		return fmt.Errorf("PR does not belong to the triggering run")
	}
	if r.Event == "pull_request_review" {
		if hint.Action != "submitted" || hint.ReviewID <= 0 {
			return fmt.Errorf("invalid review selector")
		}
	} else if !slices.Contains([]string{"opened", "synchronize", "ready_for_review", "closed", "labeled", "unlabeled"}, hint.Action) {
		return fmt.Errorf("invalid PR action")
	}
	p, err := c.GetPullRequestInfo(ctx, owner, repo, hint.Number)
	if err != nil {
		return err
	}
	if p.IsFork || p.HeadRepo != repository || p.BaseRepo != repository || p.Number != hint.Number || p.AuthorID == "" || p.HeadRef != r.HeadBranch || p.HeadSHA != r.HeadSHA {
		return nil
	}
	if (hint.Action == "closed" && p.State != "closed") || (hint.Action != "closed" && p.State != "open") ||
		(hint.Action == "ready_for_review" && p.Draft) {
		return nil
	}
	if p.BaseRef == "" || !hexSHARe.MatchString(p.BaseSHA) {
		return fmt.Errorf("missing verified PR base")
	}
	type fields = map[string]any
	labels := make([]fields, 0, len(p.Labels))
	for _, name := range p.Labels {
		labels = append(labels, fields{"name": name})
	}
	assignees := make([]fields, 0, len(p.Assignees))
	for _, login := range p.Assignees {
		assignees = append(assignees, fields{"login": login})
	}
	result := fields{
		"action": hint.Action, "sender": r.Actor, "repository": envelope.Repository,
		"pull_request": fields{
			"number": p.Number, "html_url": p.HTMLURL, "user": fields{"login": p.AuthorID},
			"labels": labels, "assignees": assignees, "merged": p.Merged, "state": p.State, "draft": p.Draft,
			"head": fields{"ref": p.HeadRef, "sha": p.HeadSHA, "repo": r.HeadRepo},
			"base": fields{"ref": p.BaseRef, "sha": p.BaseSHA, "repo": envelope.Repository},
		},
	}
	switch hint.Action {
	case "labeled", "unlabeled":
		if hint.Label == "" || strings.ContainsAny(hint.Label, "\r\n\x00") || slices.Contains(p.Labels, hint.Label) != (hint.Action == "labeled") {
			return nil
		}
		// Label additions bypass the usual role threshold. Membership
		// alone cannot show that the triggering actor applied this label.
		if hint.Action == "labeled" {
			events, err := c.ListIssueLabelEvents(ctx, owner, repo, p.Number)
			if err != nil {
				return err
			}
			if !relayLabelAdded(r, hint.Label, events) {
				return nil
			}
		}
		result["label"] = fields{"name": hint.Label}
	case "submitted":
		reviews, err := c.ListPullRequestReviews(ctx, owner, repo, p.Number)
		if err != nil {
			return err
		}
		for _, review := range reviews {
			if review.ID == hint.ReviewID && review.User == r.Actor.Login && review.CommitID == p.HeadSHA &&
				slices.Contains([]string{"APPROVED", "CHANGES_REQUESTED", "COMMENTED"}, review.State) {
				result["review"] = fields{"id": review.ID, "user": r.Actor, "state": strings.ToLower(review.State)}
				break
			}
		}
		if result["review"] == nil {
			return nil
		}
	}
	return json.NewEncoder(out).Encode(result)
}

// Use GitHub's creation time, not the runner clock or the time of a
// rerun. Only the most recent application can authorize a dispatch.
func relayLabelAdded(run prRelayRun, label string, events []forge.IssueLabelEvent) bool {
	created, err := time.Parse(time.RFC3339, run.CreatedAt)
	if err != nil {
		return false
	}
	var latest time.Time
	matched := false
	for _, event := range events {
		if event.LabelName != label {
			continue
		}
		at, err := time.Parse(time.RFC3339, event.CreatedAt)
		if err != nil {
			return false
		}
		if at.Equal(latest) {
			matched = false
		} else if at.After(latest) {
			latest = at
			matched = event.ActorLogin == run.Actor.Login
		}
	}
	return matched && !latest.After(created) && created.Sub(latest) <= time.Minute
}
