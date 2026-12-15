package cli

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/scaffold"
)

func newGitLabCICmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "gitlab-ci",
		Hidden: true,
		Short:  "GitLab CI helper commands",
		Long: `Commands used by the fullsend GitLab CI jobs. These are not for
end-users.

fullsend gitlab-ci write-scripts writes the control job scripts embedded
in this binary to a new directory.`,
	}
	cmd.AddCommand(newGitLabCIWriteScriptsCmd())
	return cmd
}

func newGitLabCIWriteScriptsCmd() *cobra.Command {
	var version, out string
	cmd := &cobra.Command{
		Use:   "write-scripts",
		Short: "Write the GitLab control job scripts to a new directory",
		Long: `Writes the scripts the GitLab poll and webhook dispatcher jobs source,
as embedded in this binary, to a new directory, with --fullsend-version
filled in for the __FULLSEND_VERSION__ placeholder.

Without --out, the directory is a new temporary directory. With --out,
the directory is created and must not already exist; its parent must.
The directory has mode 0700 and each script mode 0500.

On success, prints only the absolute directory path on stdout. On
failure, removes what it created.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGitLabCIWriteScripts(cmd.OutOrStdout(), out, version)
		},
	}
	cmd.Flags().StringVar(&version, "fullsend-version", "", "fullsend CLI version to fill in, such as v0.60.0, latest, or a commit SHA (required)")
	cmd.Flags().StringVar(&out, "out", "", "directory to create; must not exist (default: a new temporary directory)")
	_ = cmd.MarkFlagRequired("fullsend-version")
	return cmd
}

func runGitLabCIWriteScripts(stdout io.Writer, out, version string) error {
	dir, err := scaffold.WriteGitLabControlScripts(out, version)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(stdout, dir); err != nil {
		return errors.Join(fmt.Errorf("print scripts directory: %w", err), scaffold.RemoveGitLabControlScripts(dir))
	}
	return nil
}
