package cli

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/fullsend-ai/fullsend/internal/repos"
)

func newReposMigrateTrackerCmd() *cobra.Command {
	var manifest string
	var write bool

	cmd := &cobra.Command{
		Use:   "migrate-tracker",
		Short: "Move legacy tracker settings in repos.yaml to connections and entity_sources",
		Long: `Move the legacy tracker settings of the managed config layers in repos.yaml
(defaults.config, github.config, gitlab.config, and every repository or glob
entry's config) to entity-source configuration v1. Each layer's
tracker.<provider> block becomes connections.<provider> with the same endpoint,
start label, and allowed_targets. A complete tracker.jira block also becomes
entity_sources.jira with the same project, query, and poll setting.

By default the command only previews the changes. Pass --write to apply them.
The file is replaced atomically, and unrelated values, comments, and ordering
are kept. A manifest without tracker settings is left unchanged, so running
the command again after a migration does nothing.

Before migrating, deploy compatible versions: Fullsend must include #10133
(issue-creation permissions read from connections), #10134 (Jira polling
without agent entity bindings), and #10135 (tracker-agnostic issue label
commands), and the agent definitions must include fullsend-ai/agents#2324,
#2426, and #2459 (the agents then delegate their Jira operations to the
CLI). An installation pinned to older agents is not upgraded by those
changes. Do this before using --write; the command does not check versions.

The migration is all or nothing. It is refused, with a non-zero exit status
and the manifest unchanged, when any affected repository would behave
differently afterwards. That includes the following cases:
  - An agent harness overlay condition references config.tracker (absent
    once tracker is migrated), reads a connection's origin, or reads config
    in a way that cannot be checked. To identify a Jira event, use
    event.source.system == "jira". Expressions are not rewritten.
  - A Forgejo repository's effective configuration cannot be verified, or
    the manifest file holds more than one YAML document.
  - A config_base preset declares tracker settings, which the command cannot
    rewrite.
  - Layers conflict, or values have no explicit equivalent.
  - The effective connections, entity sources, issues command defaults, or
    Jira polling of a repository would change.

Jira polling keeps its state: enabled polling stays enabled without adding
agent bindings, and omitted or false polling is written as discovery: false.
Creation allowed_targets, including the implicit Jira primary-project grant,
move to the connection unchanged.

Secret values are never read or written, and no agent entity bindings,
workflow files, or poll checkpoints are changed.`,
		Example: `  # Preview the migration
  fullsend repos migrate-tracker

  # Apply it to a manifest
  fullsend repos migrate-tracker -f path/to/repos.yaml --write`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := repos.MigrateManifestTracker(cmd.Context(), manifest, repos.TrackerMigrationOptions{Write: write})
			if err != nil {
				return err
			}
			return reportTrackerMigration(cmd.OutOrStdout(), manifest, res)
		},
	}

	cmd.Flags().StringVarP(&manifest, "manifest", "f", "repos.yaml", "path to repos.yaml")
	cmd.Flags().BoolVar(&write, "write", false, "apply the migration to the manifest instead of previewing it")
	return cmd
}

// reportTrackerMigration prints the planned layer changes and the outcome,
// and returns an error when the migration is refused.
func reportTrackerMigration(out io.Writer, manifest string, res *repos.TrackerMigration) error {
	if len(res.Layers) == 0 && len(res.Blockers) == 0 {
		fmt.Fprintf(out, "%s has no legacy tracker settings; nothing to migrate\n", manifest)
		return nil
	}
	if len(res.Layers) > 0 {
		fmt.Fprintf(out, "Tracker settings to migrate in %s:\n", manifest)
		for _, l := range res.Layers {
			fmt.Fprintf(out, "\n  %s\n", l.Path)
			if l.Replacement == nil {
				// The block has no explicit equivalent; its values are not
				// echoed, since an invalid endpoint may embed credentials.
				fmt.Fprintln(out, "    no explicit equivalent (see below)")
				continue
			}
			writeIndentedYAML(out, "    remove:", map[string]any{"tracker": l.Tracker})
			add := map[string]any{"connections": map[string]any{l.Replacement.Provider: l.Replacement.Connection}}
			if l.Replacement.Source != nil {
				add["entity_sources"] = map[string]any{l.Replacement.Provider: *l.Replacement.Source}
			}
			writeIndentedYAML(out, "    add:", add)
		}
		fmt.Fprintln(out)
	}
	if len(res.Blockers) > 0 {
		fmt.Fprintf(out, "Migration refused; %s was not changed:\n", manifest)
		for _, b := range res.Blockers {
			fmt.Fprintf(out, "  - %s\n", b)
		}
		return fmt.Errorf("tracker migration refused (%d problem(s) listed above); %s was not changed", len(res.Blockers), manifest)
	}
	if res.Written {
		fmt.Fprintf(out, "Migrated %d config layer(s) in %s\n", len(res.Layers), manifest)
	} else {
		fmt.Fprintf(out, "Preview only; %s was not changed. Re-run with --write to apply the migration.\n", manifest)
	}
	return nil
}

// writeIndentedYAML prints heading followed by v as YAML indented under it.
func writeIndentedYAML(out io.Writer, heading string, v any) {
	fmt.Fprintln(out, heading)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(out, "      (cannot render: %v)\n", err)
		return
	}
	_ = enc.Close()
	for line := range strings.SplitSeq(strings.TrimRight(buf.String(), "\n"), "\n") {
		fmt.Fprintf(out, "      %s\n", line)
	}
}
