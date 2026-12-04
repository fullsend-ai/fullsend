package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// newJiraServiceAccountCmd returns the "fullsend jira service-account"
// command group.
func newJiraServiceAccountCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service-account",
		Short: "Manage the gateway service account's Developers role membership",
		Long: `Adds and removes the fullsend Jira gateway's service account in a
Jira project's Developers role — the membership that lets the gateway
see and act on the project.

The service account is named by its email address, which is resolved
to a Jira account: exactly one active user must match, or the command
fails. Adding an account that is already a member, or removing one
that is not, is a no-op.

Removal is project-scoped: the service account stays a member of every
other project's Developers role.`,
	}
	cmd.AddCommand(newJiraServiceAccountAddCmd())
	cmd.AddCommand(newJiraServiceAccountRemoveCmd())
	return cmd
}

// jiraServiceAccountConfig holds the flags and test overrides for the
// service-account subcommands.
type jiraServiceAccountConfig struct {
	jiraProjectConfig
	email string
}

// newJiraServiceAccountAddCmd returns the "fullsend jira
// service-account add" command.
func newJiraServiceAccountAddCmd() *cobra.Command {
	var cfg jiraServiceAccountConfig

	cmd := &cobra.Command{
		Use:   "add <project-key>",
		Short: "Add the gateway service account to a Jira project",
		Long: `Adds the fullsend Jira gateway's service account to a Jira
project's Developers role, so the gateway can see and act on the
project. The Jira site is --jira-url; no config file is read.

The service account is named by its email address (--email), which is
resolved to a Jira account: exactly one active user must match, or the
command fails. Adding an account that is already a member is a no-op.

Adding a role actor requires the Administer Projects permission on
the target project.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			return runJiraServiceAccountAdd(cmd.Context(), &cfg)
		},
	}

	cfg.addConnectionFlag(cmd)
	cmd.Flags().StringVar(&cfg.email, "email", "", "email address of the gateway's Jira service account")
	cmd.Flags().BoolVar(&cfg.dryRun, "dry-run", false, "print what would change without writing to Jira")
	_ = cmd.MarkFlagRequired("email")

	return cmd
}

// runJiraServiceAccountAdd implements "fullsend jira service-account
// add".
func runJiraServiceAccountAdd(ctx context.Context, cfg *jiraServiceAccountConfig) error {
	if !jira.ValidProjectKey(cfg.project) {
		return fmt.Errorf("%q is not a Jira project key", cfg.project)
	}

	client, err := cfg.client()
	if err != nil {
		return err
	}

	user, err := client.FindUserByEmail(ctx, cfg.email)
	if err != nil {
		return fmt.Errorf("resolving --email: %w", err)
	}

	if cfg.dryRun {
		fmt.Fprintf(cfg.writer(), "Dry run: would add %s (%s) to the Developers role of project %s.\n", cfg.email, user.AccountID, cfg.project)
		return nil
	}
	roleID, err := client.FindDevelopersRoleID(ctx, cfg.project)
	if err != nil {
		return err
	}
	// Adding an actor who is already a member is a no-op server-side.
	if err := client.AddProjectRoleActors(ctx, cfg.project, roleID, []string{user.AccountID}); err != nil {
		return err
	}
	fmt.Fprintf(cfg.writer(), "Added %s (%s) to the Developers role of project %s.\n", cfg.email, user.AccountID, cfg.project)
	return nil
}

// newJiraServiceAccountRemoveCmd returns the "fullsend jira
// service-account remove" command.
func newJiraServiceAccountRemoveCmd() *cobra.Command {
	var cfg jiraServiceAccountConfig

	cmd := &cobra.Command{
		Use:   "remove <project-key>",
		Short: "Remove the gateway service account from a Jira project",
		Long: `Removes the fullsend Jira gateway's service account from a Jira
project's Developers role. The Jira site is --jira-url; no config file
is read.

The service account is named by its email address (--email), which is
resolved to a Jira account: exactly one active user must match, or the
command fails. Removing an account that is not a member is a no-op.

Removal is project-scoped: the service account stays a member of every
other project's Developers role.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			return runJiraServiceAccountRemove(cmd.Context(), &cfg)
		},
	}

	cfg.addConnectionFlag(cmd)
	cmd.Flags().StringVar(&cfg.email, "email", "", "email address of the gateway's Jira service account")
	cmd.Flags().BoolVar(&cfg.dryRun, "dry-run", false, "print what would change without writing to Jira")
	_ = cmd.MarkFlagRequired("email")

	return cmd
}

// runJiraServiceAccountRemove implements "fullsend jira
// service-account remove".
func runJiraServiceAccountRemove(ctx context.Context, cfg *jiraServiceAccountConfig) error {
	if !jira.ValidProjectKey(cfg.project) {
		return fmt.Errorf("%q is not a Jira project key", cfg.project)
	}

	client, err := cfg.client()
	if err != nil {
		return err
	}

	user, err := client.FindUserByEmail(ctx, cfg.email)
	if err != nil {
		return fmt.Errorf("resolving --email: %w", err)
	}

	if cfg.dryRun {
		fmt.Fprintf(cfg.writer(), "Dry run: would remove %s (%s) from the Developers role of project %s.\n", cfg.email, user.AccountID, cfg.project)
		return nil
	}
	roleID, err := client.FindDevelopersRoleID(ctx, cfg.project)
	if err != nil {
		return err
	}
	// Removing an actor who is not a member is a no-op server-side.
	if err := client.RemoveProjectRoleActor(ctx, cfg.project, roleID, user.AccountID); err != nil {
		return err
	}
	fmt.Fprintf(cfg.writer(), "Removed %s (%s) from the Developers role of project %s; its membership in other projects is unchanged.\n", cfg.email, user.AccountID, cfg.project)
	return nil
}
