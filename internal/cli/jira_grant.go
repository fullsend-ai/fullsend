package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// newJiraGrantCmd returns the "fullsend jira grant" command group.
func newJiraGrantCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "grant",
		Short: "Manage the fullsend.grants project entity property",
		Long: `Adds, shows, and removes grants in the "fullsend.grants" entity
property of a Jira project — the property the fullsend Jira gateway
harvests to decide which repositories the project grants access to,
and at what level.

The property is an object keyed by repository ("owner/name"); a
project can grant many repositories, each at its own level. Each entry
names one repository's full identity: the repository's numeric
database ID and the owner's numeric database ID. The gateway matches
the whole identity against the token a run presents, so a partial
identity is a grant that never applies.

Adding a repository the project already grants at other values
requires --force. The gateway service account's Developers role
membership is managed separately, with the service-account commands.`,
	}
	cmd.AddCommand(newJiraGrantAddCmd())
	cmd.AddCommand(newJiraGrantShowCmd())
	cmd.AddCommand(newJiraGrantRemoveCmd())
	return cmd
}

// newJiraGrantAddCmd returns the "fullsend jira grant add" command.
func newJiraGrantAddCmd() *cobra.Command {
	var cfg jiraProjectConfig
	var (
		repository        string
		repositoryID      string
		repositoryOwnerID string
		level             string
		force             bool
	)

	cmd := &cobra.Command{
		Use:   "add <project-key>",
		Short: "Grant a repository access to a Jira project",
		Long: `Adds a repository's grant to the "fullsend.grants" entity property
of a Jira project, merging with the repositories it already grants.
The Jira site is --jira-url; no config file is read.

The repository is named by its full identity: --repository is
"owner/name", and --repository-id and --repository-owner-id are the
numeric database IDs (find them in the repository's GitHub API JSON or
the run's event payload). The gateway matches all three against the
token a run presents.

A repository the project already grants at other values is a change,
and requires --force; adding an identical grant again is a no-op. A
property this command cannot read is overwritten only with --force,
which discards every grant it holds.

Setting the property requires the Administer Projects permission on
the target project. To let the gateway see the project, also add its
service account to the project's Developers role with "fullsend jira
service-account add".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			grant := jira.Grant{
				Repository:        repository,
				RepositoryID:      repositoryID,
				RepositoryOwnerID: repositoryOwnerID,
				Level:             level,
			}
			return runJiraGrantAdd(cmd.Context(), &cfg, grant, force)
		},
	}

	cfg.addConnectionFlag(cmd)
	cmd.Flags().StringVar(&repository, "repository", "", "granted repository as owner/name (e.g. acme/widget)")
	cmd.Flags().StringVar(&repositoryID, "repository-id", "", "granted repository's numeric database ID")
	cmd.Flags().StringVar(&repositoryOwnerID, "repository-owner-id", "", "granted repository owner's numeric database ID")
	cmd.Flags().StringVar(&level, "level", "", "access level through the gateway: read or write")
	cmd.Flags().BoolVar(&force, "force", false, "change a repository granted at other values, or overwrite a property this command cannot read")
	cmd.Flags().BoolVar(&cfg.dryRun, "dry-run", false, "print what would change without writing to Jira")
	_ = cmd.MarkFlagRequired("repository")
	_ = cmd.MarkFlagRequired("repository-id")
	_ = cmd.MarkFlagRequired("repository-owner-id")
	_ = cmd.MarkFlagRequired("level")

	return cmd
}

// runJiraGrantAdd implements "fullsend jira grant add".
func runJiraGrantAdd(ctx context.Context, cfg *jiraProjectConfig, grant jira.Grant, force bool) error {
	if !jira.ValidProjectKey(cfg.project) {
		return fmt.Errorf("%q is not a Jira project key", cfg.project)
	}
	if err := grant.Validate(); err != nil {
		return fmt.Errorf("invalid grant: %w", err)
	}

	client, err := cfg.client()
	if err != nil {
		return err
	}

	// The property maps every granted repository, so the existing value
	// is read to merge the new grant in. A repository already granted at
	// other values is a change that must be forced, and a value this
	// command cannot read — another schema's data — is protected the
	// same way: overwriting it discards every grant it holds.
	grants := jira.GrantMap{}
	write := true
	existing, err := client.GetProjectProperty(ctx, cfg.project, jira.GrantPropertyKey)
	switch {
	case err == nil:
		parsed, parseErr := jira.ParseGrantMap(existing)
		switch {
		case parseErr == nil:
			grants = parsed
			if prev, ok := parsed[grant.Repository]; ok {
				switch {
				case prev == grant.Entry():
					write = false
					fmt.Fprintf(cfg.writer(), "Project %s already grants %s at level %s; the grant is unchanged.\n", cfg.project, grant.Repository, grant.Level)
				case !force:
					return fmt.Errorf("project %s already grants %s at level %s; pass --force to change it", cfg.project, grant.Repository, prev.Level)
				default:
					fmt.Fprintf(cfg.writer(), "Changing the grant of %s on project %s from level %s to level %s.\n", grant.Repository, cfg.project, prev.Level, grant.Level)
				}
			}
		default:
			if !force {
				return fmt.Errorf("project %s has a %s property this command cannot read; pass --force to overwrite it", cfg.project, jira.GrantPropertyKey)
			}
			fmt.Fprintf(cfg.writer(), "Overwriting the unreadable %s property on project %s, discarding the grants it holds.\n", jira.GrantPropertyKey, cfg.project)
		}
	case errors.Is(err, forge.ErrNotFound):
		// No property yet: this grant starts the map.
	default:
		return err
	}

	if cfg.dryRun {
		fmt.Fprintf(cfg.writer(), "Dry run: would grant %s at level %s on project %s (which would grant %d repositories).\n", grant.Repository, grant.Level, cfg.project, len(grants)+1)
		return nil
	}
	if write {
		grants[grant.Repository] = grant.Entry()
		if err := client.SetProjectProperty(ctx, cfg.project, jira.GrantPropertyKey, grants); err != nil {
			return err
		}
	}
	fmt.Fprintf(cfg.writer(), "Granted %s at level %s on project %s (%d repositories).\n", grant.Repository, grant.Level, cfg.project, len(grants))
	return nil
}

// newJiraGrantShowCmd returns the "fullsend jira grant show" command.
func newJiraGrantShowCmd() *cobra.Command {
	var cfg jiraProjectConfig

	cmd := &cobra.Command{
		Use:   "show <project-key>",
		Short: "Show a Jira project's grants",
		Long: `Prints the "fullsend.grants" entity property of a Jira project as
JSON, and checks that it is a value the fullsend Jira gateway
harvests: the gateway skips a property that is not an object keyed by
repository, each entry exactly a level of read or write, a
repository_id, and a repository_owner_id, so a value that fails the
check exits nonzero with a warning. The Jira site is --jira-url; no
config file is read.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			return runJiraGrantShow(cmd.Context(), &cfg)
		},
	}

	cfg.addConnectionFlag(cmd)
	return cmd
}

// runJiraGrantShow implements "fullsend jira grant show".
func runJiraGrantShow(ctx context.Context, cfg *jiraProjectConfig) error {
	if !jira.ValidProjectKey(cfg.project) {
		return fmt.Errorf("%q is not a Jira project key", cfg.project)
	}

	client, err := cfg.client()
	if err != nil {
		return err
	}

	raw, err := client.GetProjectProperty(ctx, cfg.project, jira.GrantPropertyKey)
	if errors.Is(err, forge.ErrNotFound) {
		fmt.Fprintf(cfg.errWriter(), "Project %s has no %s property; it grants no repository.\n", cfg.project, jira.GrantPropertyKey)
		return nil
	}
	if err != nil {
		return err
	}

	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("decoding the %s property of project %s: %w", jira.GrantPropertyKey, cfg.project, err)
	}
	enc := json.NewEncoder(cfg.writer())
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		return err
	}

	if _, err := jira.ParseGrantMap(raw); err != nil {
		fmt.Fprintf(cfg.errWriter(), "Warning: the fullsend Jira gateway skips this property: %v\n", err)
		return fmt.Errorf("project %s carries grants the gateway will not harvest", cfg.project)
	}
	return nil
}

// newJiraGrantRemoveCmd returns the "fullsend jira grant remove"
// command.
func newJiraGrantRemoveCmd() *cobra.Command {
	var cfg jiraProjectConfig
	var repository string

	cmd := &cobra.Command{
		Use:   "remove <project-key>",
		Short: "Remove one repository's grant from a Jira project",
		Long: `Removes one repository's grant from the "fullsend.grants" entity
property of a Jira project; the other granted repositories are
untouched, and after the gateway's next table refresh the removed
repository no longer has access. Removing the last grant deletes the
property. The Jira site is --jira-url; no config file is read.

The gateway service account's Developers role membership is unaffected;
remove it separately with "fullsend jira service-account remove" if no
grant on the project needs it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			return runJiraGrantRemove(cmd.Context(), &cfg, repository)
		},
	}

	cfg.addConnectionFlag(cmd)
	cmd.Flags().StringVar(&repository, "repository", "", "granted repository to remove, as owner/name")
	cmd.Flags().BoolVar(&cfg.dryRun, "dry-run", false, "print what would change without writing to Jira")
	_ = cmd.MarkFlagRequired("repository")

	return cmd
}

// runJiraGrantRemove implements "fullsend jira grant remove".
func runJiraGrantRemove(ctx context.Context, cfg *jiraProjectConfig, repository string) error {
	if !jira.ValidProjectKey(cfg.project) {
		return fmt.Errorf("%q is not a Jira project key", cfg.project)
	}
	if !jira.ValidRepository(repository) {
		return fmt.Errorf("%q is not owner/name", repository)
	}

	client, err := cfg.client()
	if err != nil {
		return err
	}

	if cfg.dryRun {
		fmt.Fprintf(cfg.writer(), "Dry run: would remove %s from the grants of project %s.\n", repository, cfg.project)
		return nil
	}
	raw, err := client.GetProjectProperty(ctx, cfg.project, jira.GrantPropertyKey)
	if errors.Is(err, forge.ErrNotFound) {
		fmt.Fprintf(cfg.writer(), "Project %s has no %s property; there is no grant to remove.\n", cfg.project, jira.GrantPropertyKey)
		return nil
	}
	if err != nil {
		return err
	}
	grants, parseErr := jira.ParseGrantMap(raw)
	if parseErr != nil {
		// A value this command cannot read cannot be safely edited:
		// rewriting it could discard grants the map holds. Use grant
		// add --force to overwrite the whole property instead.
		return fmt.Errorf("project %s has a %s property this command cannot read: %w", cfg.project, jira.GrantPropertyKey, parseErr)
	}
	entry, ok := grants[repository]
	if !ok {
		fmt.Fprintf(cfg.writer(), "Project %s does not grant %s; there is no grant to remove.\n", cfg.project, repository)
		return nil
	}
	delete(grants, repository)
	if len(grants) == 0 {
		if err := client.DeleteProjectProperty(ctx, cfg.project, jira.GrantPropertyKey); err != nil {
			return err
		}
		fmt.Fprintf(cfg.writer(), "Removed the grant of %s (level %s) from project %s; it was the last one, so the property is deleted and the project grants no repository.\n", repository, entry.Level, cfg.project)
		return nil
	}
	if err := client.SetProjectProperty(ctx, cfg.project, jira.GrantPropertyKey, grants); err != nil {
		return err
	}
	fmt.Fprintf(cfg.writer(), "Removed the grant of %s (level %s) from project %s (%d repositories remain).\n", repository, entry.Level, cfg.project, len(grants))
	return nil
}
