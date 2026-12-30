package cli

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

var fixRepoSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// validFixRepo checks the repository argument for the forge. GitHub names
// are exactly owner/repository; GitLab project paths may nest groups, so they
// need at least two segments. Every segment must be a plain path component.
func validFixRepo(platform, repo string) bool {
	parts := strings.Split(repo, "/")
	if len(parts) < 2 || (platform != repos.ForgeGitLab && len(parts) != 2) {
		return false
	}
	for _, part := range parts {
		if part == "." || part == ".." || !fixRepoSegment.MatchString(part) {
			return false
		}
	}
	return true
}

// newResolveFixJiraOriginCmd resolves eligibility without Jira credentials,
// after fix authorization and before forwarding Jira secrets into the run
// action. Run rechecks the live description before attaching the provider.
func newResolveFixJiraOriginCmd(factories ...func(string, string, string) (forge.Client, error)) *cobra.Command {
	newClient := resolvePostReviewClient
	if len(factories) > 0 {
		newClient = factories[0]
	}
	var repo, platform, directory, baseURL string
	var number int
	cmd := &cobra.Command{
		Use:   "resolve-fix-jira-origin",
		Short: "Resolve a fix PR/MR's Jira origin before enabling Jira access",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if number <= 0 {
				return fmt.Errorf("--pr must be a positive integer")
			}
			if platform != repos.ForgeGitHub && platform != repos.ForgeGitLab {
				return fmt.Errorf("--forge must be github or gitlab")
			}
			if !validFixRepo(platform, repo) {
				if platform == repos.ForgeGitLab {
					return fmt.Errorf("--repo must be a GitLab namespace/project path (nested namespaces are supported)")
				}
				return fmt.Errorf("--repo must be in GitHub owner/repository format")
			}
			origin := fixJiraOrigin{Status: "unavailable"}
			printer := ui.New(cmd.ErrOrStderr())
			cfg, err := config.LoadConfig(directory, config.LoadOpts{MissingOK: true})
			if err == nil {
				conn := lookupJiraConn(cfg)
				if _, err := conn.get(); err == nil {
					client, err := newClient(platform, "", baseURL)
					if err != nil {
						warnFixJiraFailure(printer, "client initialization", err)
					} else {
						origin = fetchFixJiraOriginForPlatform(cmd.Context(), client, platform, repo, number, conn, printer)
					}
				}
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(origin)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "GitHub owner/repository or GitLab namespace/project path (nested namespaces supported; required)")
	cmd.Flags().IntVar(&number, "pr", 0, "PR number or MR IID (required)")
	cmd.Flags().StringVar(&platform, "forge", repos.ForgeGitHub, "forge backend (github or gitlab)")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "trusted forge API base URL")
	cmd.Flags().StringVar(&directory, "fullsend-dir", ".fullsend", "trusted Fullsend configuration directory")
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("pr")
	return cmd
}
