package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/spf13/cobra"
)

type issuesTransitionConfig struct {
	trackerName string
	project     string
	token       string
	fullsendDir string
	number      int
	fromURL     string
	opts        tracker.TransitionOptions
	comment     string
	connection  string

	// Test overrides — when non-nil, bypass production dependencies.
	testClient       tracker.Client
	testConfigReader config.PerRepoConfigReader
	testWriter       io.Writer
	// testForgeClient, when non-nil, replaces newForgeTrackerClient for
	// GitHub and GitLab, so tests can observe the connection's base URL.
	testForgeClient func(trackerName, token, baseURL string) (tracker.Client, error)
}

// issueTransitionResult is the CLI JSON representation of a tracker result.
type issueTransitionResult struct {
	Changed        bool                       `json:"changed"`
	Transition     string                     `json:"transition,omitempty"`
	Status         string                     `json:"status,omitempty"`
	Skipped        bool                       `json:"skipped,omitempty"`
	Reason         string                     `json:"reason,omitempty"`
	Candidates     []issueTransitionCandidate `json:"candidates,omitempty"`
	IssueType      string                     `json:"issue_type,omitempty"`
	HierarchyLevel *int                       `json:"hierarchy_level,omitempty"`
}

// issueTransitionCandidate is one Jira transition listed in a skipped result.
type issueTransitionCandidate struct {
	Transition string `json:"transition"`
	Status     string `json:"status"`
}

func newIssuesTransitionCmd() *cobra.Command {
	return newIssuesTransitionCmdWithConfig(&issuesTransitionConfig{})
}

func newIssuesTransitionCmdWithConfig(cfg *issuesTransitionConfig) *cobra.Command {
	var issueTypes string
	cmd := &cobra.Command{
		Use:   "transition",
		Short: "Transition an issue through its tracker workflow",
		Long: `Close an issue with --state closed, start a Jira issue with --state started,
or select an exact Jira transition name with --transition or target status with
--status. Exactly one selector is required. Jira resolves a unique available
action and accepts --resolution when the workflow requires it.

On Jira, --state picks the available transition whose target status category is
"indeterminate" (started) or "done" (closed), so no status names are configured.
--state started leaves the status unchanged on an issue already in progress or
done, and still posts a requested comment. When several transitions fit, the
Jira default status name wins: In Progress for a start, then Done, Closed,
Resolved for a close. If that still leaves more than one, nothing is written,
the JSON result with "skipped": true lists the candidates on stdout, and the
command exits with code 11. Zero matching transitions is an ordinary error.

A required resolution is selected automatically only when Jira offers exactly
one valid allowed value and no default, or, for --state closed, when the site
default resolution is among the allowed values. No arbitrary workflow action or
resolution is chosen.

On GitHub, --reason sets the close reason for --state closed: completed,
not-planned or duplicate (GitHub's completed, not_planned and duplicate).
GitHub does not link a duplicate to its canonical issue, so name it in
--comment. --reason is rejected before any request when it is not one of these
values, when --state closed is not given, or on GitLab or Jira. An issue that is
already closed is not closed again, so its existing close reason is kept; the
result reports "changed": false and any --comment is still posted.

An optional --comment is sent in the same request as the Jira transition, or after closing
on GitHub/GitLab. A comment failure on a forge leaves the issue closed and
returns an error. Inspect the issue after an uncertain failure before retrying.

The issue's project must be allowed by the selected connection's
allowed_targets, checked before any request is sent, exactly as for
"fullsend issues create" (including --connection and the implicitly
allowed source repository). The issue's current location, which can differ
from --project when the issue or its repository was moved, must be allowed
too: the issue is read once, using the name built from --project, before
it is transitioned or commented on. For GitHub and GitLab an allowed new
location is transitioned under its new name. A denied project, whether
refused by allowed_targets or by the tracker with HTTP 403, exits with
status 12.` + fromURLHelp(false),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("if-issue-type") {
				cfg.opts.AllowedIssueTypes = nil
				for entry := range strings.SplitSeq(issueTypes, ",") {
					if entry = strings.TrimSpace(entry); entry != "" {
						cfg.opts.AllowedIssueTypes = append(cfg.opts.AllowedIssueTypes, entry)
					}
				}
				if len(cfg.opts.AllowedIssueTypes) == 0 {
					return fmt.Errorf("--if-issue-type requires at least one Jira issue type name or ID")
				}
			}
			return runIssuesTransition(cmd.Context(), cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: github, gitlab, or jira (required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", projectFlagUsage)
	cmd.Flags().IntVar(&cfg.number, "number", 0, "issue number (required unless --from-url is given)")
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.opts.State, "state", "", "semantic lifecycle state: started (Jira only) or closed")
	cmd.Flags().StringVar(&cfg.opts.Name, "transition", "", "exact Jira transition name")
	cmd.Flags().StringVar(&cfg.opts.Status, "status", "", "exact Jira target status name")
	cmd.Flags().StringVar(&cfg.opts.Resolution, "resolution", "", "Jira resolution ID or name allowed by the transition")
	cmd.Flags().StringVar(&cfg.opts.CloseReason, "reason", "", "GitHub close reason for --state closed: completed, not-planned, or duplicate")
	cmd.Flags().StringVar(&issueTypes, "if-issue-type", "", "comma-separated Jira issue type names or IDs")
	cmd.Flags().StringVar(&cfg.comment, "comment", "", "optional Markdown comment explaining the transition")
	cmd.Flags().StringVar(&cfg.connection, "connection", "", "named connection in config.yaml whose allowed_targets and base_url apply; its kind must match --tracker (default: the connection named after --tracker)")
	addFromURLFlag(cmd, &cfg.fromURL)
	return cmd
}

func runIssuesTransition(ctx context.Context, cfg *issuesTransitionConfig) error {
	if err := applyIssueFromURLFlags(issueURLOptions{
		command:       "transition",
		fullsendDir:   cfg.fullsendDir,
		reader:        cfg.testConfigReader,
		useConnection: true,
		connection:    cfg.connection,
	}, cfg.fromURL, &cfg.trackerName, &cfg.project, &cfg.number); err != nil {
		return err
	}
	if cfg.number <= 0 {
		return fmt.Errorf("--number must be a positive integer, got %d", cfg.number)
	}
	if err := cfg.opts.Validate(); err != nil {
		return err
	}
	name, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	ec, err := loadEntityConfig(cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	// The connection is selected first, as issues add-label does, so a
	// connection mismatch is reported before a missing default project.
	conn, err := selectIssueConnection(ec, name, cfg.connection)
	if err != nil {
		return err
	}
	project, err := resolveIssueProject(name, cfg.project, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}

	// The project is checked against the connection's allowed_targets
	// before any client is built, so a denied transition has no remote
	// side effect.
	if name == trackerJira {
		err = checkJiraIssueTarget(project, cfg.fullsendDir, cfg.testConfigReader)
	} else {
		err = checkForgeIssueTarget(name, conn, project)
	}
	if err != nil {
		return err
	}

	tc := cfg.testClient
	if tc == nil {
		if name == trackerJira {
			tc, err = newConfiguredTrackerClient(name, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
		} else {
			newClient := newForgeTrackerClient
			if cfg.testForgeClient != nil {
				newClient = cfg.testForgeClient
			}
			tc, err = newClient(name, cfg.token, conn.BaseURL)
		}
		if err != nil {
			return err
		}
	}
	transitioner, ok := tc.(tracker.Transitioner)
	if !ok {
		return fmt.Errorf("issue transitions: %w", tracker.ErrNotSupported)
	}
	opts := cfg.opts
	opts.Comment = tracker.Body(cfg.comment)
	// Options the tracker cannot apply are rejected before the issue is
	// read, so they fail without any request.
	if checker, ok := tc.(tracker.TransitionChecker); ok {
		if err := checker.CheckTransition(opts); err != nil {
			return err
		}
	}

	// The issue's current location is authorized before any write: a
	// moved Jira issue keeps answering to its earlier key, and a renamed
	// or transferred repository redirects from its old name.
	number := cfg.number
	ref := issueRef(name, project, number)
	if name == trackerJira {
		_, err = checkJiraIssueCurrentProject(ctx, tc, ref, project, number, cfg.fullsendDir, cfg.testConfigReader)
	} else {
		// GitHub answers a pull request number with a /pull/ URL. Accepting
		// it here authorizes the repository first; TransitionIssue then
		// refuses the pull request itself.
		project, number, _, err = resolveForgeTargetProject(ctx, tc, name, conn, ref, project, number, "/issues/", "/pull/")
	}
	if err != nil {
		if forge.IsForbidden(err) {
			return issueTransitionRefused(name, ref, err)
		}
		return err
	}
	ref = issueRef(name, project, number)

	result, err := transitioner.TransitionIssue(ctx, project, number, opts)
	if err != nil {
		if forge.IsForbidden(err) {
			return issueTransitionRefused(name, ref, err)
		}
		return fmt.Errorf("transitioning issue: %w", err)
	}
	out := cfg.testWriter
	if out == nil {
		out = os.Stdout
	}
	var candidates []issueTransitionCandidate
	for _, c := range result.Candidates {
		candidates = append(candidates, issueTransitionCandidate{Transition: c.Transition, Status: c.Status})
	}
	if err := json.NewEncoder(out).Encode(issueTransitionResult{
		Changed:        result.Changed,
		Transition:     result.Transition,
		Status:         result.Status,
		Skipped:        result.Skipped,
		Reason:         result.Reason,
		Candidates:     candidates,
		IssueType:      result.IssueType,
		HierarchyLevel: result.HierarchyLevel,
	}); err != nil {
		return err
	}
	// The skip JSON is printed first so a caller can read the candidates. An
	// ambiguous skip then fails with its own exit code, because the command could
	// not choose and the issue was not moved. Other skips stay successful.
	if result.Ambiguous {
		return &transitionAmbiguousError{reason: result.Reason}
	}
	return nil
}

// issueTransitionRefused reports a tracker HTTP 403 on the issue read, the
// transition, or its comment as an authorization denial (exit code 12),
// keeping the tracker's error, including any partial-result note, in the
// chain.
func issueTransitionRefused(trackerName, ref string, err error) error {
	return &issueTargetDeniedError{
		msg: fmt.Sprintf("%s refused to transition %s: %v", trackerDisplayName(trackerName), ref, err),
		err: err,
	}
}

// TransitionAmbiguousExitCode is the process exit code used when --state matches
// several Jira transitions and none is singled out by a default status name. The
// skip JSON is still printed on stdout. It differs from 1 (any other error) and
// StaleHeadExitCode so a script can handle the ambiguity on its own.
const TransitionAmbiguousExitCode = 11

// transitionAmbiguousError reports an ambiguous --state skip. It carries
// TransitionAmbiguousExitCode through the ExitCode() hook in main.go.
type transitionAmbiguousError struct{ reason string }

func (e *transitionAmbiguousError) Error() string {
	return "issue not transitioned: " + e.reason
}

// ExitCode returns TransitionAmbiguousExitCode.
func (e *transitionAmbiguousError) ExitCode() int { return TransitionAmbiguousExitCode }
