package cli

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/repos"
)

// The workflow calls this without Jira credentials, after fix authorization
// and before forwarding any Jira secrets into the run action. Run rechecks
// the live description before attaching the provider.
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
			parts := strings.SplitN(repo, "/", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return fmt.Errorf("--repo must be in owner/repo format")
			}
			if platform != repos.ForgeGitHub && platform != repos.ForgeGitLab {
				return fmt.Errorf("--forge must be github or gitlab")
			}
			origin := fixJiraOrigin{Status: "unavailable"}
			cfg, err := config.LoadConfig(directory, config.LoadOpts{MissingOK: true})
			if err == nil {
				conn := lookupJiraConn(cfg)
				if _, err := conn.get(); err == nil {
					client, err := newClient(platform, "", baseURL)
					if err == nil {
						origin = fetchFixJiraOrigin(cmd.Context(), client, repo, number, conn)
					}
				}
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(origin)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "repository in owner/repo format (required)")
	cmd.Flags().IntVar(&number, "pr", 0, "PR number or MR IID (required)")
	cmd.Flags().StringVar(&platform, "forge", repos.ForgeGitHub, "forge backend (github or gitlab)")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "trusted forge API base URL")
	cmd.Flags().StringVar(&directory, "fullsend-dir", ".fullsend", "trusted Fullsend configuration directory")
	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("pr")
	return cmd
}
