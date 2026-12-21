package cli

import (
	"context"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/buildinfo"
	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/telemetry"
)

// version and commitSHA retain the historical -ldflags -X targets for
// packagers that still stamp internal/cli. New build sites stamp
// internal/buildinfo; init copies those values here when the legacy targets
// were not set.
var version, commitSHA string

func init() {
	if version == "" {
		version = buildinfo.Version()
	}
	if commitSHA == "" {
		commitSHA = buildinfo.CommitSHA()
	}
}

// upstreamRefOverride pins scaffold workflow refs to one fullsend-ai/fullsend
// commit. It is set only through -ldflags: the e2e build stamps the commit
// under test so e2e runs that commit's scaffold scripts, not main's (#7622).
// Release and dev builds leave it empty.
var upstreamRefOverride = ""

// Version returns the CLI version string set at build time.
func Version() string {
	return version
}

// resolveBuildVersion returns the commit SHA and normalized version tag
// from build-time ldflags. Release builds (commitSHA is a real SHA)
// return ("abc123def", "v0.42.0"). Dev builds return ("", "").
// This is the single source of truth for CLI version resolution — both
// scaffold pinning (resolveUpstreamRef) and agents-repo pinning
// (resolveAgentsRef) derive their values from it.
func resolveBuildVersion() (sha, tag string) {
	if commitSHA != "" && commitSHA != "dev" {
		v := strings.TrimPrefix(version, "v")
		if v == "" || v == "dev" {
			return "", ""
		}
		return commitSHA, "v" + v
	}
	return "", ""
}

// resolveUpstreamRef returns the SHA and version tag for pinning scaffold
// workflow refs. A build-time upstreamRefOverride wins, with no tag;
// otherwise it delegates to resolveBuildVersion, and dev builds return empty
// strings, causing the render layer to fall back to config.DefaultUpstreamRef.
// The override does not affect resolveAgentsRef.
func resolveUpstreamRef() (ref, tag string) {
	if upstreamRefOverride != "" {
		return upstreamRefOverride, ""
	}
	return resolveBuildVersion()
}

func newRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "fullsend",
		Short:         "Autonomous agentic development for Git-hosted organizations",
		Long:          "fullsend automates the setup and management of agentic development pipelines for Git-hosted organizations.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version,
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			telemetry.InstallOTELRedactingLogger()
			// Legacy tracker deprecation warnings are diagnostics, so they
			// go to stderr and never mix into machine-readable stdout.
			config.SetLegacyTrackerWarningOutput(cmd.ErrOrStderr())
		},
	}
	cmd.AddCommand(newAgentCmd())
	cmd.AddCommand(newInferenceCmd())
	cmd.AddCommand(newLockCmd())
	cmd.AddCommand(newJournalCmd())
	cmd.AddCommand(newFetchSkillCmd())
	cmd.AddCommand(newBotRoleCmd())
	cmd.AddCommand(newDispatchCmd())
	cmd.AddCommand(newRunCmd())
	cmd.AddCommand(newPrepareCmd())
	cmd.AddCommand(newScanCmd())
	cmd.AddCommand(newPostReviewCmd())
	cmd.AddCommand(newCommitStatusCmd())
	cmd.AddCommand(newReviewDedupCmd())
	cmd.AddCommand(newResolvePRRelayCmd())
	cmd.AddCommand(newFetchReviewThreadsCmd())
	cmd.AddCommand(newIssuesCmd())
	cmd.AddCommand(newPostCommentCmd())
	cmd.AddCommand(newReconcileStatusCmd())
	cmd.AddCommand(newPollCmd())
	cmd.AddCommand(newEvalMeasureCmd())
	cmd.AddCommand(newPrepareArtifactsCmd())
	cmd.AddCommand(newResolveMRSourceCmd())
	cmd.AddCommand(newCheckProtectedBranchCmd())
	cmd.AddCommand(newCICmd())
	cmd.AddCommand(newLintCmd())
	addInstallerCommands(cmd)
	return cmd
}

// Execute runs the root command with the given context.
func Execute(ctx context.Context) error {
	return newRootCmd().ExecuteContext(ctx)
}
