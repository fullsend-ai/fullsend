package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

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

The property key is --property-key, fullsend.grants by default, and
must match the gateway deployment's grants_property_key: a different
key writes a property that gateway never reads.

The gateway's reader is lenient per entry: a malformed entry skips
only itself, and the property's other entries still load. The
commands parse the same way, preserving malformed entries untouched —
add merges around them, and remove can take one out by its key.

Adding a repository the project already grants at other values
requires --force. The gateway service account's project role
membership is managed separately, with the service-account commands.

Jira entity properties have no compare-and-swap, so the commands write
optimistically: immediately before writing, they re-read the property
and restart on the fresh value when another writer changed it, so
concurrent managers converge instead of overwriting each other.`,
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
and requires --force; adding an identical grant again is a no-op.
Malformed entries the gateway skips are preserved untouched, and a
malformed entry under the granted repository's own key is replaced
without --force, since the gateway never served it. A property this
command cannot read as a map — not an object, duplicate keys, or over
Jira's size cap — is overwritten only with --force, which discards
every grant it holds.

Setting the property requires the Administer Projects permission on
the target project. To let the gateway see the project, also add its
service account to a project role that grants it Browse Projects with
"fullsend jira service-account add".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			cfg.jiraURL = getJiraURLFlag(cmd)
			grant := jira.Grant{
				Repository:        repository,
				RepositoryID:      repositoryID,
				RepositoryOwnerID: repositoryOwnerID,
				Level:             level,
			}
			return runJiraGrantAdd(cmd.Context(), &cfg, grant, force)
		},
	}

	cmd.Flags().StringVar(&cfg.propertyKey, "property-key", jira.GrantPropertyKey, "project entity property holding the grants; must match the gateway's grants_property_key")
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

// maxGrantUpdateAttempts bounds the read-verify-write loop: a property
// that keeps changing under the command fails it rather than looping.
const maxGrantUpdateAttempts = 3

// jiraGrantSnapshot is one read of the project's grants property.
type jiraGrantSnapshot struct {
	// existed is false when the project has no grants property.
	existed bool
	// grants is the parsed map; its Entries hold the grants the
	// gateway loads and its Skipped the entries it skips, preserved
	// verbatim.
	grants jira.GrantMap
	// parseErr is the whole-property failure, nil when the value
	// parses: the gateway skips the whole property then, not just
	// entries.
	parseErr error
	// raw is the property value as read; nil when absent.
	raw json.RawMessage
}

// jiraGrantAction is what a grant command does with a snapshot.
type jiraGrantAction struct {
	// noop: nothing to write; the message reports why.
	noop bool
	// delete: remove the property entirely.
	delete bool
	// grants is the map to write (ignored when noop or delete).
	grants jira.GrantMap
	// message is printed once the action is applied (or, for noop,
	// instead of applying one).
	message string
}

// grantForceNotice words one of the --force notices naming what the
// write replaces: the doing form on a live run, the "would" form on a
// dry run. The notice joins the action's message, so it prints once,
// only after the write succeeds — never in the present tense on a dry
// run, never again on a retried attempt, never after a failed write.
func grantForceNotice(dryRun bool, doing, wouldDo string, format string, args ...any) string {
	verb := doing
	if dryRun {
		verb = "Would " + wouldDo
	}
	return verb + fmt.Sprintf(format, args...) + ".\n"
}

// describeGrantEntry words a grant entry for the change notice: the
// level and the numeric identity both, since a forced change may alter
// only one of them and the notice must say which.
func describeGrantEntry(e jira.GrantEntry) string {
	return fmt.Sprintf("level %s (repository %s, owner %s)", e.Level, e.RepositoryID, e.RepositoryOwnerID)
}

// updateJiraGrants reads the grants property, lets decide compute the
// action from that snapshot, and applies it. Jira entity properties
// have no compare-and-swap, so the update is optimistic: immediately
// before writing, the property is read again, and a value that no
// longer matches the snapshot means another writer got there first —
// the whole update then restarts on the fresh value, so concurrent
// managers converge instead of silently overwriting each other (an add
// can no longer restore a grant a concurrent removal took, and
// concurrent adds can no longer erase each other). The residual race —
// a write landing between the verification read and the write itself —
// is milliseconds wide; persisting contention fails the command with
// no change made. A dry run decides on one snapshot and prints the
// action without writing, so it needs no verification.
func updateJiraGrants(ctx context.Context, cfg *jiraProjectConfig, client *jira.LiveClient, decide func(jiraGrantSnapshot) (jiraGrantAction, error)) error {
	propertyKey, err := cfg.grantPropertyKey()
	if err != nil {
		return err
	}
	for attempt := 1; attempt <= maxGrantUpdateAttempts; attempt++ {
		if attempt > 1 {
			fmt.Fprintf(cfg.errWriter(), "The grants property of project %s changed while this command ran; retrying on the fresh value.\n", cfg.project)
		}
		snap, err := readJiraGrants(ctx, client, cfg.project, propertyKey)
		if err != nil {
			return err
		}
		if keys := snap.grants.SkippedKeys(); len(keys) > 0 {
			fmt.Fprintf(cfg.errWriter(), "Warning: the gateway skips these grant entries on project %s, which this command preserves untouched: %s\n", cfg.project, strings.Join(keys, ", "))
		}
		action, err := decide(snap)
		if err != nil {
			return err
		}
		if action.noop || cfg.dryRun {
			fmt.Fprint(cfg.writer(), action.message)
			return nil
		}
		changed, err := jiraGrantsChanged(ctx, client, cfg.project, propertyKey, snap)
		if err != nil {
			return err
		}
		if changed {
			continue
		}
		if action.delete {
			if err := client.DeleteProjectProperty(ctx, cfg.project, propertyKey); err != nil {
				return err
			}
		} else if err := client.SetProjectProperty(ctx, cfg.project, propertyKey, action.grants); err != nil {
			return err
		}
		fmt.Fprint(cfg.writer(), action.message)
		return nil
	}
	return fmt.Errorf("the grants property of project %s kept changing while this command ran (another writer is active); no change was made, run the command again", cfg.project)
}

// readJiraGrants reads one snapshot of the project's grants property.
func readJiraGrants(ctx context.Context, client *jira.LiveClient, project, propertyKey string) (jiraGrantSnapshot, error) {
	raw, err := client.GetProjectProperty(ctx, project, propertyKey)
	if errors.Is(err, forge.ErrNotFound) {
		// A 404 here means the property is absent or the project is
		// missing or invisible; only the first is an empty snapshot.
		if err := checkJiraProjectExists(ctx, client, project); err != nil {
			return jiraGrantSnapshot{}, err
		}
		return jiraGrantSnapshot{}, nil
	}
	if err != nil {
		return jiraGrantSnapshot{}, err
	}
	snap := jiraGrantSnapshot{existed: true, raw: raw}
	snap.grants, snap.parseErr = jira.ParseGrantMap(raw)
	return snap, nil
}

// jiraGrantsChanged reports whether the property no longer matches the
// snapshot: another writer changed it since it was read.
func jiraGrantsChanged(ctx context.Context, client *jira.LiveClient, project, propertyKey string, snap jiraGrantSnapshot) (bool, error) {
	raw, err := client.GetProjectProperty(ctx, project, propertyKey)
	if errors.Is(err, forge.ErrNotFound) {
		return snap.existed, nil
	}
	if err != nil {
		return false, err
	}
	if !snap.existed {
		return true, nil
	}
	if bytes.Equal(snap.raw, raw) {
		return false, nil
	}
	// The bytes differ, but Jira may only have normalized the encoding;
	// compare the parsed values before calling it a change.
	current, curErr := jira.ParseGrantMap(raw)
	if curErr == nil && snap.parseErr == nil && snap.grants.Equal(current) {
		return false, nil
	}
	return true, nil
}

// runJiraGrantAdd implements "fullsend jira grant add".
func runJiraGrantAdd(ctx context.Context, cfg *jiraProjectConfig, grant jira.Grant, force bool) error {
	if !jira.ValidProjectKey(cfg.project) {
		return fmt.Errorf("%q is not a Jira project key", cfg.project)
	}
	if err := grant.Validate(); err != nil {
		return fmt.Errorf("invalid grant: %w", err)
	}

	propertyKey, err := cfg.grantPropertyKey()
	if err != nil {
		return err
	}
	client, err := cfg.client()
	if err != nil {
		return err
	}

	// The property maps every granted repository, so the existing value
	// is read to merge the new grant in. A repository already granted at
	// other values is a change that must be forced, and a value this
	// command cannot read as a map — not an object, duplicate keys, or
	// over Jira's size cap — is protected the same way: overwriting it
	// discards every grant it holds. Malformed entries the gateway
	// skips are no obstacle: they are preserved untouched, and an entry
	// malformed under the granted repository's own key is simply
	// replaced, since the gateway never served it. What --force
	// replaces is named in the action's message, so the notice prints
	// only once the write has succeeded.
	decide := func(snap jiraGrantSnapshot) (jiraGrantAction, error) {
		merged := jira.GrantMap{Entries: map[string]jira.GrantEntry{grant.Repository: grant.Entry()}}
		var notices string
		switch {
		case !snap.existed:
			// No property yet: this grant starts the map.
		case snap.parseErr != nil:
			if !force {
				return jiraGrantAction{}, fmt.Errorf("project %s has a %s property this command cannot read (%v); pass --force to overwrite it", cfg.project, propertyKey, snap.parseErr)
			}
			notices = grantForceNotice(cfg.dryRun, "Overwriting", "overwrite",
				" the unreadable %s property on project %s, discarding the grants it holds", propertyKey, cfg.project)
		default:
			// GitHub names are case-insensitive, so the existing entry is
			// matched case-insensitively: a differently-cased key is the
			// same repository, and writing both spellings would produce
			// a value the gateway's strict reader refuses wholesale —
			// every grant on the project would stop loading.
			if key, prev, ok := snap.grants.FindEntry(grant.Repository); ok {
				switch {
				case prev == grant.Entry() && (key == grant.Repository || !force):
					return jiraGrantAction{noop: true, message: fmt.Sprintf("Project %s already grants %s at level %s; the grant is unchanged.\n", cfg.project, key, grant.Level)}, nil
				case prev == grant.Entry():
					// The same grant under a differently-cased key:
					// --force rewrites it under the requested spelling.
					notices = grantForceNotice(cfg.dryRun, "Rekeying", "rekey",
						" %s as %s on project %s", key, grant.Repository, cfg.project)
				case !force:
					return jiraGrantAction{}, fmt.Errorf("project %s already grants %s at level %s; pass --force to change it", cfg.project, key, prev.Level)
				default:
					notices = grantForceNotice(cfg.dryRun, "Changing", "change",
						" the grant of %s on project %s from %s to %s", key, cfg.project, describeGrantEntry(prev), describeGrantEntry(grant.Entry()))
				}
			}
			merged = snap.grants.Clone()
			// Every case-variant of the repository — in the entries or
			// the skipped ones — is removed, so the write holds a
			// single key for it.
			if key, _, ok := merged.FindEntry(grant.Repository); ok {
				delete(merged.Entries, key)
			}
			if key, ok := merged.FindSkipped(grant.Repository); ok {
				delete(merged.Skipped, key)
			}
			merged.Entries[grant.Repository] = grant.Entry()
		}
		if cfg.dryRun {
			return jiraGrantAction{message: notices + fmt.Sprintf("Dry run: would grant %s at level %s on project %s (which would grant %d repositories).\n", grant.Repository, grant.Level, cfg.project, len(merged.Entries))}, nil
		}
		return jiraGrantAction{grants: merged, message: notices + fmt.Sprintf("Granted %s at level %s on project %s (%d repositories).\n", grant.Repository, grant.Level, cfg.project, len(merged.Entries))}, nil
	}
	return updateJiraGrants(ctx, cfg, client, decide)
}

// newJiraGrantShowCmd returns the "fullsend jira grant show" command.
func newJiraGrantShowCmd() *cobra.Command {
	var cfg jiraProjectConfig

	cmd := &cobra.Command{
		Use:   "show <project-key>",
		Short: "Show a Jira project's grants",
		Long: `Prints the "fullsend.grants" entity property of a Jira project as
JSON, and checks it the way the fullsend Jira gateway reads it. The
gateway is lenient per entry: a property that is not an object keyed
by repository, that holds duplicate keys, or that is over Jira's size
cap is skipped whole, while a malformed entry skips only itself and
the property's other entries still load. A value that fails either
check exits nonzero with a warning naming what is skipped. The Jira
site is --jira-url; no config file is read.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			cfg.jiraURL = getJiraURLFlag(cmd)
			return runJiraGrantShow(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.propertyKey, "property-key", jira.GrantPropertyKey, "project entity property holding the grants; must match the gateway's grants_property_key")
	return cmd
}

// runJiraGrantShow implements "fullsend jira grant show".
func runJiraGrantShow(ctx context.Context, cfg *jiraProjectConfig) error {
	if !jira.ValidProjectKey(cfg.project) {
		return fmt.Errorf("%q is not a Jira project key", cfg.project)
	}

	propertyKey, err := cfg.grantPropertyKey()
	if err != nil {
		return err
	}
	client, err := cfg.client()
	if err != nil {
		return err
	}

	raw, err := client.GetProjectProperty(ctx, cfg.project, propertyKey)
	if errors.Is(err, forge.ErrNotFound) {
		// A 404 here means the property is absent or the project is
		// missing or invisible; only the first prints a notice.
		if err := checkJiraProjectExists(ctx, client, cfg.project); err != nil {
			return err
		}
		fmt.Fprintf(cfg.errWriter(), "Project %s has no %s property; it grants no repository.\n", cfg.project, propertyKey)
		return nil
	}
	if err != nil {
		return err
	}

	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("decoding the %s property of project %s: %w", propertyKey, cfg.project, err)
	}
	enc := json.NewEncoder(cfg.writer())
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		return err
	}

	grants, parseErr := jira.ParseGrantMap(raw)
	switch {
	case parseErr != nil:
		// The gateway skips the whole property.
		fmt.Fprintf(cfg.errWriter(), "Warning: the fullsend Jira gateway skips this property: %v\n", parseErr)
		return fmt.Errorf("project %s carries a grant property the gateway will not harvest", cfg.project)
	case len(grants.Skipped) > 0:
		// The gateway skips only these entries; the rest still load.
		fmt.Fprintf(cfg.errWriter(), "Warning: the fullsend Jira gateway skips these grant entries: %s; the other %d still load\n", strings.Join(grants.SkippedKeys(), ", "), len(grants.Entries))
		return fmt.Errorf("project %s carries %d grant entries the gateway will not load", cfg.project, len(grants.Skipped))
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
repository no longer has access. A malformed entry under the
repository's key is removable the same way. The property is deleted
only when nothing at all remains — malformed entries are preserved,
not discarded with the last grant. The Jira site is --jira-url; no
config file is read.

The gateway service account's role membership is unaffected;
remove it separately with "fullsend jira service-account remove" if no
grant on the project needs it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg.project = args[0]
			cfg.jiraURL = getJiraURLFlag(cmd)
			return runJiraGrantRemove(cmd.Context(), &cfg, repository)
		},
	}

	cmd.Flags().StringVar(&cfg.propertyKey, "property-key", jira.GrantPropertyKey, "project entity property holding the grants; must match the gateway's grants_property_key")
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

	propertyKey, err := cfg.grantPropertyKey()
	if err != nil {
		return err
	}
	client, err := cfg.client()
	if err != nil {
		return err
	}

	// Everything up to the write is read-only, so a dry run performs it
	// all: the preview reports the same absent property, missing
	// project, unreadable value, and absent repository the live command
	// would act on. A malformed entry under the repository's key is
	// removable too — the gateway skips it, so taking it out only
	// cleans the property.
	decide := func(snap jiraGrantSnapshot) (jiraGrantAction, error) {
		switch {
		case !snap.existed:
			return jiraGrantAction{noop: true, message: fmt.Sprintf("Project %s has no %s property; there is no grant to remove.\n", cfg.project, propertyKey)}, nil
		case snap.parseErr != nil:
			// A value this command cannot read cannot be safely edited:
			// rewriting it could discard grants the map holds. Use grant
			// add --force to overwrite the whole property instead.
			return jiraGrantAction{}, fmt.Errorf("project %s has a %s property this command cannot read: %w", cfg.project, propertyKey, snap.parseErr)
		}
		merged := snap.grants.Clone()
		var what string
		// The entry is matched case-insensitively: GitHub names are
		// case-insensitive, so a differently-cased key is the same
		// repository.
		if key, entry, ok := merged.FindEntry(repository); ok {
			delete(merged.Entries, key)
			what = fmt.Sprintf("the grant of %s (level %s)", key, entry.Level)
		} else if key, ok := merged.FindSkipped(repository); ok {
			delete(merged.Skipped, key)
			what = fmt.Sprintf("the malformed grant entry %s", key)
		} else {
			return jiraGrantAction{noop: true, message: fmt.Sprintf("Project %s does not grant %s; there is no grant to remove.\n", cfg.project, repository)}, nil
		}
		// The property is deleted only when nothing at all remains:
		// skipped entries are preserved, not discarded with the last
		// grant.
		last := len(merged.Entries) == 0 && len(merged.Skipped) == 0
		var message string
		switch {
		case last && cfg.dryRun:
			message = fmt.Sprintf("Dry run: would remove %s from project %s; it is the last one, so the property would be deleted and the project would grant no repository.\n", what, cfg.project)
		case last:
			message = fmt.Sprintf("Removed %s from project %s; it was the last one, so the property is deleted and the project grants no repository.\n", what, cfg.project)
		case cfg.dryRun:
			message = fmt.Sprintf("Dry run: would remove %s from project %s (%d repositories would remain).\n", what, cfg.project, len(merged.Entries))
		default:
			message = fmt.Sprintf("Removed %s from project %s (%d repositories remain).\n", what, cfg.project, len(merged.Entries))
		}
		if cfg.dryRun {
			return jiraGrantAction{message: message}, nil
		}
		if last {
			return jiraGrantAction{delete: true, message: message}, nil
		}
		return jiraGrantAction{grants: merged, message: message}, nil
	}
	return updateJiraGrants(ctx, cfg, client, decide)
}
