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

// supersedingResultMarkers are the agent result markers whose newest
// comment replaces the earlier ones on the thread. When a comment with one
// of them is posted, the poster's earlier comments with the same marker are
// minimized as outdated (#9957). The review result and review-skip note
// are posted by post-review and review-dedup; triage, prioritize and the
// risk assessment are posted through post-comment by the agents' post
// scripts. Other markers (notices, custom agents) are left visible.
var supersedingResultMarkers = map[string]bool{
	reviewMarker:                         true,
	reviewSkipMarker:                     true,
	"<!-- fullsend:risk-assessment -->":  true,
	"<!-- fullsend:triage-agent -->":     true,
	"<!-- fullsend:prioritize-agent -->": true,
}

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

Every run adds a new comment at the end of the thread: nothing is
edited in place and there are no collapsed "Previous run" sections —
the thread itself is the history.

The --marker flag identifies this agent's comments. Each agent should
use a unique marker (e.g. "<!-- fullsend:triage-agent -->").

For the triage, prioritize and risk-assessment result markers, the
poster's earlier comments with the same marker are minimized as
outdated once the new comment is posted, so only the newest result
stays expanded.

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
				Marker:             marker,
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
