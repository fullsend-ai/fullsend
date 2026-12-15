package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/sticky"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func newPostCommentCmd() *cobra.Command {
	var (
		repo   string
		number int
		marker string
		result string
		token  string
		dryRun bool
	)

	cmd := &cobra.Command{
		Use:        "post-comment",
		Short:      "Post a marked comment on an issue or PR (deprecated: use 'fullsend issues post-comment')",
		Deprecated: "use 'fullsend issues post-comment --tracker github' instead",
		Long: `Posts a comment with a hidden HTML marker on an issue or pull request.

DEPRECATED: This command targets GitHub only. Use
'fullsend issues post-comment --tracker github' for GitHub, GitLab,
or Jira support.

Every run adds a new comment at the end of the thread. The command
itself never edits a comment in place; when the run that posted it
completes, its status merges into that comment (one comment per run)
when the run's start comment was posted and this comment is an
eligible result; otherwise (suppressed start comment, later activity
pushing past the start with no result posted, or a review run whose review
comment never posted) completion appears as its own
comment.
There are no collapsed "Previous run" sections — the thread itself is
the history.

The --marker flag identifies this agent's comments. Each agent should
use a unique marker (e.g. "<!-- fullsend:triage-agent -->"). In CI the
posted comment carries the marker scoped with the run's CI run ID
("<!-- fullsend:triage-agent:<GITHUB_RUN_ID> -->"), so a later run of
the same bot can tell its own result from this one's; outside CI the
plain marker is posted. Lookups that match the marker (the GitHub
minimize of superseded results) accept the whole marker family: the
plain form and every run-scoped form of it. The status merge's claim
is narrower for a run whose result marker the runner names (review,
triage, prioritize): it merges into its own scoped form or the plain
legacy form, never another run's scoped form.

On GitHub, once the new comment is posted, this identity's earlier
comments with the same marker are minimized as outdated (collapsed,
still expandable) for these agent result markers:
  "<!-- fullsend:review-agent -->"
  "<!-- fullsend:review-skip -->"
  "<!-- fullsend:triage-agent -->"
  "<!-- fullsend:prioritize-agent -->"
  "<!-- fullsend:risk-assessment -->"
Other markers never minimize anything.

The --result flag accepts a file path or "-" for stdin.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			printer := ui.New(os.Stdout)

			client, err := newAuthenticatedGitHubClient(token, "")
			if err != nil {
				if errors.Is(err, errGitHubTokenMissing) {
					return githubTokenFlagError("--token")
				}
				return err
			}

			if number <= 0 {
				return fmt.Errorf("--number must be a positive integer, got %d", number)
			}

			parts := strings.SplitN(repo, "/", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return fmt.Errorf("--repo must be in owner/repo format, got %q", repo)
			}
			owner, repoName := parts[0], parts[1]

			body, err := readBody(result)
			if err != nil {
				return fmt.Errorf("reading comment body: %w", err)
			}

			printer.Header("Post Comment")

			cfg := sticky.Config{
				// The door scopes the marker with the CI run ID so the
				// run's completion can tell its own result from another
				// run's (#9335); outside CI the plain marker keeps the
				// legacy positional rules. MinimizeSuperseded keys on the
				// marker the caller passed: the fold matches the whole
				// marker family either way.
				Marker:             scopedDoorMarker(marker, os.Getenv),
				DryRun:             dryRun,
				MinimizeSuperseded: supersedingResultMarkers[marker],
			}
			_, err = sticky.Post(cmd.Context(), client, owner, repoName, number, body, cfg, printer)
			return err
		},
	}

	cmd.Flags().StringVar(&repo, "repo", "", "repository in owner/repo format (required)")
	cmd.Flags().IntVar(&number, "number", 0, "issue or pull request number (required)")
	cmd.Flags().StringVar(&marker, "marker", "", "hidden HTML marker to identify this agent's comments (required)")
	cmd.Flags().StringVar(&result, "result", "-", "path to comment body file, or '-' for stdin")
	cmd.Flags().StringVar(&token, "token", "", "GitHub token (default: GH_TOKEN, GITHUB_TOKEN, or gh auth token)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print what would be posted without making API calls")
	addLegacyHistoryFlag(cmd)
	addLegacyFullsendDirFlag(cmd)
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("number")
	_ = cmd.MarkFlagRequired("marker")

	return cmd
}
