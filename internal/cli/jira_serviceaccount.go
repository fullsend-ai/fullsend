package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// newJiraServiceAccountCmd returns the "fullsend jira service-account"
// command group.
func newJiraServiceAccountCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service-account",
		Short: "Manage the gateway service account's project role membership",
		Long: `Adds and removes the fullsend Jira gateway's service account in a
Jira project's project role — the membership that lets the gateway see
and act on the project.

The service account is named by its email address, which is resolved
to a Jira account: exactly one active user must match, or the command
fails. It can be named by account ID instead, which skips the
resolution — the way out when the address is hidden from the caller
or shared by several accounts. Membership in the role is checked
before the change: an account that is already a member is reported
rather than re-added, and one that is not a member is reported rather
than removed — Jira answers 400 for the duplicate add, so the
commands never attempt it. The check sees direct user actors only:
a membership held through a group is not detected, so adding such an
account writes a direct actor, and removing from a role with group
actors says the account may still hold the role through one of them.

The role is --role, Developers by default, matched case-insensitively;
team-managed projects name their roles Administrator, Member, and
Viewer instead. A role is only a carrier: what authorizes the gateway
is the project's permission scheme, so the role must grant the service
account Browse Projects (without it the gateway cannot even harvest
the project's grants) and, for write grants, the write permissions the
gateway needs. The commands cannot check the permission scheme, so
verify the gateway reaches the project after adding.

Removal is project-scoped: the service account stays a member of every
other project's roles.`,
	}
	cmd.AddCommand(newJiraServiceAccountAddCmd())
	cmd.AddCommand(newJiraServiceAccountRemoveCmd())
	return cmd
}

// jiraServiceAccountConfig holds the flags and test overrides for the
// service-account subcommands.
type jiraServiceAccountConfig struct {
	jiraProjectConfig
	email     string
	accountID string
	role      string
}

// serviceAccountNamingNotes is how the service-account subcommands
// name the account they act on, shared by their help.
const serviceAccountNamingNotes = `The service account is named by its email address (--email), which is
resolved to a Jira account: exactly one active user must match, or the
command fails. Name it by account ID instead (--account-id) to skip the
resolution — the way out when the address is hidden from the caller, or
shared by several accounts the command must not guess between; the ID
is shown in the user's Jira profile URL, and printed by a --dry-run of
this command. The two flags are mutually exclusive, and one of them is
required.`

// serviceAccountLongNotes is the role documentation shared by the
// service-account subcommands' help.
const serviceAccountLongNotes = `The role is --role, Developers by default, matched case-insensitively;
team-managed projects name their roles Administrator, Member, and
Viewer instead. A role is only a carrier: what authorizes the gateway
is the project's permission scheme, so the role must grant the service
account Browse Projects (without it the gateway cannot even harvest
the project's grants) and, for write grants, the write permissions the
gateway needs. This command cannot check the permission scheme, so
verify the gateway reaches the project after adding.`

// newJiraServiceAccountAddCmd returns the "fullsend jira
// service-account add" command.
func newJiraServiceAccountAddCmd() *cobra.Command {
	var cfg jiraServiceAccountConfig

	cmd := &cobra.Command{
		Use:   "add <project-key>",
		Short: "Add the gateway service account to a Jira project",
		Long: `Adds the fullsend Jira gateway's service account to a Jira
project's project role, so the gateway can see and act on the project.
The Jira site is --jira-url; no config file is read.

` + serviceAccountNamingNotes + `

Membership in the role is checked first, so an account that is already
a member is reported rather than re-added — Jira answers 400 for the
duplicate add, and the command never attempts it.

` + serviceAccountLongNotes,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			cfg.jiraURL = getJiraURLFlag(cmd)
			return runJiraServiceAccountAdd(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.email, "email", "", "email address of the gateway's Jira service account")
	cmd.Flags().StringVar(&cfg.accountID, "account-id", "", "account ID of the gateway's Jira service account, as printed by a --dry-run of this command or shown in the user's Jira profile URL; skips the email lookup")
	cmd.Flags().StringVar(&cfg.role, "role", jira.DevelopersRoleName, "project role for the service account; it must grant Browse Projects, and the write permissions for write grants")
	cmd.Flags().BoolVar(&cfg.dryRun, "dry-run", false, "print what would change without writing to Jira")
	cmd.MarkFlagsOneRequired("email", "account-id")
	cmd.MarkFlagsMutuallyExclusive("email", "account-id")

	return cmd
}

// resolveServiceAccount resolves the service account the commands act
// on to its Jira account ID. The account is named by --email, resolved
// through user search, or by --account-id, taken as given; label is how
// the commands' messages name the account — the email address with the
// ID it resolved to, or the bare account ID when the account was named
// by ID. Taking --account-id as given is the point: it is the escape
// hatch for an address the caller cannot see, or that several accounts
// share, where email resolution must not guess.
func resolveServiceAccount(ctx context.Context, client *jira.LiveClient, cfg *jiraServiceAccountConfig) (accountID, label string, err error) {
	if cfg.accountID != "" {
		return cfg.accountID, cfg.accountID, nil
	}
	user, err := client.FindUserByEmail(ctx, cfg.email)
	if err != nil {
		return "", "", fmt.Errorf("resolving --email: %w", err)
	}
	return user.AccountID, fmt.Sprintf("%s (%s)", cfg.email, user.AccountID), nil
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

	accountID, label, err := resolveServiceAccount(ctx, client, cfg)
	if err != nil {
		return err
	}
	// The role and membership lookups are read-only, so a dry run
	// performs them too: the preview fails on a project without the
	// role, as the live command would, and reports an existing member.
	roleID, err := client.FindProjectRoleID(ctx, cfg.project, cfg.role)
	if err != nil {
		return err
	}
	membership, err := client.ProjectRoleMembership(ctx, cfg.project, roleID, accountID)
	if err != nil {
		return err
	}
	if membership.Direct {
		// Jira answers 400 when adding a user who is already a member,
		// so the add is skipped rather than retried.
		fmt.Fprintf(cfg.writer(), "%s is already a member of the %s role of project %s; there is nothing to add.\n", label, cfg.role, cfg.project)
		return nil
	}

	if cfg.dryRun {
		fmt.Fprintf(cfg.writer(), "Dry run: would add %s to the %s role of project %s.\n", label, cfg.role, cfg.project)
		return nil
	}
	if err := client.AddProjectRoleActors(ctx, cfg.project, roleID, []string{accountID}); err != nil {
		return err
	}
	fmt.Fprintf(cfg.writer(), "Added %s to the %s role of project %s.\n", label, cfg.role, cfg.project)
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
project's project role. The Jira site is --jira-url; no config file
is read.

` + serviceAccountNamingNotes + `

Membership in the role is checked first, so an account that is not a
member is reported rather than removed. The check sees direct user
actors only: when the role has group actors, the report names them
and says the account may still hold the role through one of them, and
that access must be removed in Jira.

` + serviceAccountLongNotes + `

Removal is project-scoped: the service account stays a member of every
other project's roles.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			cfg.jiraURL = getJiraURLFlag(cmd)
			return runJiraServiceAccountRemove(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.email, "email", "", "email address of the gateway's Jira service account")
	cmd.Flags().StringVar(&cfg.accountID, "account-id", "", "account ID of the gateway's Jira service account, as printed by a --dry-run of this command or shown in the user's Jira profile URL; skips the email lookup")
	cmd.Flags().StringVar(&cfg.role, "role", jira.DevelopersRoleName, "project role holding the service account's membership")
	cmd.Flags().BoolVar(&cfg.dryRun, "dry-run", false, "print what would change without writing to Jira")
	cmd.MarkFlagsOneRequired("email", "account-id")
	cmd.MarkFlagsMutuallyExclusive("email", "account-id")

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

	accountID, label, err := resolveServiceAccount(ctx, client, cfg)
	if err != nil {
		return err
	}
	// The role and membership lookups are read-only, so a dry run
	// performs them too: the preview fails on a project without the
	// role, as the live command would, and reports a non-member.
	roleID, err := client.FindProjectRoleID(ctx, cfg.project, cfg.role)
	if err != nil {
		return err
	}
	membership, err := client.ProjectRoleMembership(ctx, cfg.project, roleID, accountID)
	if err != nil {
		return err
	}
	if !membership.Direct {
		// Jira can answer 400 when removing a user who is not a
		// member, so the removal is skipped rather than attempted.
		// The check sees direct user actors only; when the role has
		// group actors, the account may still hold the role through
		// one of them, and "nothing to remove" would wrongly read as
		// access revoked — say what was checked and what it cannot
		// see, instead.
		if groups := membership.GroupNames(); len(groups) > 0 {
			fmt.Fprintf(cfg.writer(), "%s is not a direct member of the %s role of project %s; the role is granted to groups (%s), and only direct membership was checked, so the account may still hold the role through one of them. Group-granted membership must be removed in Jira.\n", label, cfg.role, cfg.project, strings.Join(groups, ", "))
			return nil
		}
		fmt.Fprintf(cfg.writer(), "%s is not a member of the %s role of project %s; there is nothing to remove.\n", label, cfg.role, cfg.project)
		return nil
	}

	// Removing the direct membership does not revoke a role the account
	// also holds through a group, and the command cannot see who is in a
	// group. Say so whenever the role has group actors, so "Removed" is
	// not read as "access revoked".
	groupNote := ""
	if groups := membership.GroupNames(); len(groups) > 0 {
		groupNote = fmt.Sprintf(" The role is also granted to groups (%s): if the account is in one of them it still holds the role, and that membership must be removed in Jira.", strings.Join(groups, ", "))
	}
	if cfg.dryRun {
		fmt.Fprintf(cfg.writer(), "Dry run: would remove %s from the %s role of project %s.%s\n", label, cfg.role, cfg.project, groupNote)
		return nil
	}
	if err := client.RemoveProjectRoleActor(ctx, cfg.project, roleID, accountID); err != nil {
		return err
	}
	fmt.Fprintf(cfg.writer(), "Removed %s from the %s role of project %s; its membership in other projects is unchanged.%s\n", label, cfg.role, cfg.project, groupNote)
	return nil
}
