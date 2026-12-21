package cli

import (
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/forge"
)

// This explicit operator command uses the caller's own credential. Automatic
// review updates always use the narrowly scoped installation token instead.
func newCommitStatusCmd() *cobra.Command {
	parent := &cobra.Command{Use: "commit-status", Short: "Manage GitHub commit statuses"}
	var slug, sha string
	var status forge.CommitStatus
	set := &cobra.Command{
		Use:   "set",
		Short: "Publish a named status on an exact GitHub commit",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			owner, repo, err := splitReviewRepo(slug)
			if err != nil || !githubOwnerPattern.MatchString(owner) || !githubRepoPattern.MatchString(repo) {
				return fmt.Errorf("invalid --repo %q", slug)
			}
			if !hexSHARe.MatchString(sha) {
				return fmt.Errorf("--sha must be a full commit hash")
			}
			if strings.TrimSpace(status.Context) == "" {
				return fmt.Errorf("--context must not be empty")
			}
			switch status.State {
			case forge.StatusPending, forge.StatusSuccess, forge.StatusFailure, forge.StatusError:
			default:
				return fmt.Errorf("invalid --state %q (allowed: pending, success, failure, error)", status.State)
			}
			if utf8.RuneCountInString(status.Description) > 140 {
				return fmt.Errorf("--description must be at most 140 characters")
			}
			if status.TargetURL != "" {
				u, err := url.Parse(status.TargetURL)
				if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
					return fmt.Errorf("--target-url must be an HTTPS URL without credentials")
				}
			}
			c, err := newAuthenticatedGitHubClient("", "")
			if err != nil {
				return err
			}
			return c.SetCommitStatus(cmd.Context(), owner, repo, sha, status)
		},
	}
	set.Flags().StringVar(&slug, "repo", "", "GitHub repository in owner/repo format")
	set.Flags().StringVar(&sha, "sha", "", "full commit SHA")
	set.Flags().StringVar(&status.Context, "context", "", "status name")
	set.Flags().StringVar(&status.State, "state", "", "pending, success, failure or error")
	set.Flags().StringVar(&status.Description, "description", "", "short status description")
	set.Flags().StringVar(&status.TargetURL, "target-url", "", "HTTPS URL for the run or report")
	for _, name := range []string{"repo", "sha", "context", "state"} {
		_ = set.MarkFlagRequired(name)
	}
	parent.AddCommand(set)
	return parent
}
