//go:build !fullsend_runner

package cli

import "github.com/spf13/cobra"

// addInstallerCommands registers the installer and administration
// commands: admin, github, jira, mint, repos and self-update. Workflows and
// agents do not invoke them from the vendored .fullsend/bin/fullsend, so
// builds with the fullsend_runner tag leave them (and the code only
// they reach) out to keep the vendored binary under GitHub's blob API
// size limit (#10287). See root_runner.go.
func addInstallerCommands(cmd *cobra.Command) {
	cmd.AddCommand(newAdminCmd())
	cmd.AddCommand(newGitHubCmd())
	cmd.AddCommand(newJiraCmd())
	cmd.AddCommand(newMintCmd())
	cmd.AddCommand(newReposCmd())
	cmd.AddCommand(newSelfUpdateCmd())
}
