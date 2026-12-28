package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// issueMoveResult is the JSON output of "fullsend issues move".
type issueMoveResult struct {
	SourceProject string `json:"source_project"`
	SourceNumber  int    `json:"source_number"`
	DestProject   string `json:"dest_project"`
	DestNumber    int    `json:"dest_number,omitempty"`
	DestURL       string `json:"dest_url,omitempty"`
	Method        string `json:"method"`
	DryRun        bool   `json:"dry_run,omitempty"`
}

// issuesMoveConfig holds the flags and test overrides for
// "fullsend issues move".
type issuesMoveConfig struct {
	trackerName string
	source      string
	target      string
	method      string
	token       string
	fullsendDir string
	connection  string
	dryRun      bool

	testClient       tracker.Client
	testWriter       io.Writer
	testConfigReader config.PerRepoConfigReader
	testForgeClient  func(trackerName, token, baseURL string) (tracker.Client, error)
}

func newIssuesMoveCmd() *cobra.Command {
	var cfg issuesMoveConfig

	cmd := &cobra.Command{
		Use:   "move",
		Short: "Move an issue to another GitHub or GitLab repository, or another Jira project",
		Long: `Moves an issue to another repository or Jira project on the same
tracker by creating a copy at the destination and closing the source
with a cross-link (close-and-recreate). Comments and labels are not
copied.

Supported with --tracker github, gitlab, or jira. Native tracker
transfers are not implemented; --method native is an error.

For GitHub and GitLab, --source is owner/repo#number (GitLab: the full
project path, including subgroups) and --target is the destination
owner/repo. For Jira, --source is PROJECT-123 or PROJECT#123 and
--target is the destination project key.

The source and the destination must both be allowed by the selected
connection's allowed_targets, read from the config.yaml under
--fullsend-dir (and the config.base.yaml it layers over). --connection
selects a named connection of the --tracker kind; without it, the
connection named after
the tracker is used. GitHub allows listed repos and every repo of a
listed org; GitLab allows listed projects and every project in a listed
group or its subgroups; Jira allows listed projects. For GitHub and
GitLab the source repository ($GITHUB_REPOSITORY or $CI_PROJECT_PATH)
is always allowed as a source or destination. Both are checked before
any request is sent, including with --dry-run. The source issue's current
location, which can differ from --source when the issue or its
repository was moved (or, for Jira, when the issue's key changed), must
be allowed too: the issue is read before any write, and for GitHub and
GitLab an allowed new location is moved under its new name and number.
A denied source or destination exits with status 12, whether refused by
allowed_targets or by the tracker with HTTP 403 while reading the source
or creating the destination.

A private issue is not moved into a public repository. A GitLab
confidential issue is refused: destination create cannot preserve
confidentiality. A GitHub pull request number is refused. A Jira
sub-task is refused: destination create requires a parent in the
destination project. A Jira issue with a security level is refused:
destination create cannot preserve it.

GitHub and GitLab record the move with a hidden <!-- fullsend:move:... -->
marker. Jira has no HTML comments, so the same payload is stored as the
fullsend.move comment and issue entity properties; visible comments
still name the other issue by key.

--token is not accepted with --tracker jira; Jira credentials come from
the FULLSEND_JIRA_TOKEN environment variable (and FULLSEND_JIRA_EMAIL
for a bot user) or from FULLSEND_JIRA_CLIENT_ID and
FULLSEND_JIRA_CLIENT_SECRET.

--dry-run prints the plan as JSON without creating, commenting, or
closing anything.`,
		Example: `  fullsend issues move --tracker github --source acme/widgets#42 --target acme/gadgets --fullsend-dir .fullsend
  fullsend issues move --tracker jira --source PROJ-42 --target OPS --fullsend-dir .fullsend`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesMove(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: github, gitlab, or jira (required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.source, "source", "", "source issue as owner/repo#number, or PROJECT-123 / PROJECT#123 for Jira (required)")
	cmd.Flags().StringVar(&cfg.target, "target", "", "destination repository as owner/repo, or Jira project key (required)")
	cmd.Flags().StringVar(&cfg.method, "method", string(tracker.MoveMethodCloseAndRecreate), "move mechanism: close-and-recreate (default); native is not implemented")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	cmd.Flags().StringVar(&cfg.connection, "connection", "", "named connection in config.yaml whose allowed_targets and base_url apply; its kind must match --tracker (default: the connection named after --tracker)")
	cmd.Flags().BoolVar(&cfg.dryRun, "dry-run", false, "print the plan as JSON without moving the issue")
	_ = cmd.MarkFlagRequired("source")
	_ = cmd.MarkFlagRequired("target")

	return cmd
}

func moveSourceReadRefused(trackerName, ref string, err error) error {
	return &issueTargetDeniedError{
		msg: fmt.Sprintf("%s refused to read issue %s: %v", trackerDisplayName(trackerName), ref, err),
		err: err,
	}
}

func runIssuesMove(ctx context.Context, cfg *issuesMoveConfig) error {
	method, err := normalizeMoveMethod(cfg.method)
	if err != nil {
		return err
	}

	trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}

	targetProject := strings.TrimSpace(cfg.target)
	if targetProject == "" {
		return fmt.Errorf("--target must not be empty")
	}

	var sourceProject string
	var number int
	if trackerName == trackerJira {
		if cfg.token != "" {
			return fmt.Errorf("--token is not supported with --tracker jira: set the %s environment variable, or %s and %s, instead",
				jira.TokenEnvVar, jira.ClientIDEnvVar, jira.ClientSecretEnvVar)
		}
		sourceProject, number, err = parseJiraIssueRef(cfg.source)
		if err != nil {
			return fmt.Errorf("invalid --source: %w", err)
		}
		if !validJiraProjectKey(sourceProject) {
			return fmt.Errorf("invalid --source project %q: must be a Jira project key", sourceProject)
		}
		if !validJiraProjectKey(targetProject) {
			return fmt.Errorf("invalid --target %q: must be a Jira project key", targetProject)
		}
	} else {
		if trackerName != trackerGitHub && trackerName != trackerGitLab {
			return fmt.Errorf("issues move is only supported with --tracker github, gitlab, or jira: %w", tracker.ErrNotSupported)
		}
		sourceProject, number, err = parseForgeIssueRef(cfg.source)
		if err != nil {
			return fmt.Errorf("invalid --source: %w", err)
		}
		if !validForgeProject(trackerName, sourceProject) {
			return fmt.Errorf("invalid --source project %q: %s", sourceProject, forgeProjectHint(trackerName))
		}
		if !validForgeProject(trackerName, targetProject) {
			return fmt.Errorf("invalid --target %q: %s", targetProject, forgeProjectHint(trackerName))
		}
	}
	if strings.EqualFold(sourceProject, targetProject) {
		return fmt.Errorf("source and destination are the same project %q", sourceProject)
	}

	ec, err := loadEntityConfig(cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	conn, err := selectIssueConnection(ec, trackerName, cfg.connection)
	if err != nil {
		return err
	}
	if trackerName == trackerJira {
		// The move mutates and closes the source, so the source project
		// needs the same authorization as the destination.
		if err := checkJiraIssueTarget(sourceProject, cfg.fullsendDir, cfg.testConfigReader); err != nil {
			return err
		}
		if err := checkJiraIssueTarget(targetProject, cfg.fullsendDir, cfg.testConfigReader); err != nil {
			return err
		}
	} else {
		// The move mutates and closes the source, so the source repository
		// needs the same authorization as the destination.
		if err := checkForgeIssueTarget(trackerName, conn, sourceProject); err != nil {
			return err
		}
		if err := checkForgeIssueTarget(trackerName, conn, targetProject); err != nil {
			return err
		}
	}

	if cfg.dryRun {
		return writeMoveResult(cfg, issueMoveResult{
			SourceProject: sourceProject,
			SourceNumber:  number,
			DestProject:   targetProject,
			Method:        string(method),
			DryRun:        true,
		})
	}

	tc := cfg.testClient
	if tc == nil {
		if trackerName == trackerJira {
			tc, err = newConfiguredTrackerClient(trackerName, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
		} else {
			newClient := newForgeTrackerClient
			if cfg.testForgeClient != nil {
				newClient = cfg.testForgeClient
			}
			tc, err = newClient(trackerName, cfg.token, conn.BaseURL)
		}
		if err != nil {
			return err
		}
	}

	mover, ok := tc.(tracker.Mover)
	if !ok {
		return fmt.Errorf("tracker %s client does not support moving issues: %w", trackerName, tracker.ErrNotSupported)
	}

	if trackerName == trackerJira {
		// Jira resolves an issue's earlier keys after it moves, so the typed
		// source project can address an issue that now lives in a project
		// that is not allowed. Authorize the canonical project before any write.
		ref := issueRef(trackerName, sourceProject, number)
		if _, err := checkJiraIssueCurrentProject(ctx, tc, ref, sourceProject, number, cfg.fullsendDir, cfg.testConfigReader); err != nil {
			if forge.IsForbidden(err) {
				return jiraReadRefused("read issue "+ref, err)
			}
			return err
		}
	} else {
		// A renamed or transferred repository, or a transferred issue, stays
		// reachable under its old name, so the typed source can address an
		// issue that now lives in a repository that is not allowed.
		// Authorize where the issue lives now before any write, and move it
		// under that name and number so the writes cannot be redirected.
		ref := issueRef(trackerName, sourceProject, number)
		resolvedProject, resolvedNumber, _, err := resolveForgeIssueProject(ctx, tc, trackerName, conn, ref, sourceProject, number)
		if err != nil {
			if forge.IsForbidden(err) {
				return moveSourceReadRefused(trackerName, ref, err)
			}
			return err
		}
		sourceProject, number = resolvedProject, resolvedNumber
	}

	moved, err := mover.MoveIssue(ctx, sourceProject, number, targetProject)
	if err != nil {
		if errors.Is(err, tracker.ErrMoveSourceLocation) {
			return &issueTargetDeniedError{msg: err.Error(), err: err}
		}
		if tracker.IsMoveSourceReadForbidden(err) {
			return moveSourceReadRefused(trackerName, issueRef(trackerName, sourceProject, number), err)
		}
		if tracker.IsDestCreateForbidden(err) {
			return issueCreateRefused(trackerName, targetProject, err)
		}
		return fmt.Errorf("moving issue: %w", err)
	}

	return writeMoveResult(cfg, issueMoveResult{
		SourceProject: moved.SourceProject,
		SourceNumber:  moved.SourceNumber,
		DestProject:   moved.DestProject,
		DestNumber:    moved.DestNumber,
		DestURL:       moved.DestURL,
		Method:        string(moved.Method),
	})
}

func writeMoveResult(cfg *issuesMoveConfig, result issueMoveResult) error {
	w := cfg.testWriter
	if w == nil {
		w = os.Stdout
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

func normalizeMoveMethod(method string) (tracker.MoveMethod, error) {
	m := strings.TrimSpace(method)
	if m == "" {
		return tracker.MoveMethodCloseAndRecreate, nil
	}
	switch tracker.MoveMethod(m) {
	case tracker.MoveMethodCloseAndRecreate:
		return tracker.MoveMethodCloseAndRecreate, nil
	case tracker.MoveMethodNative:
		return "", fmt.Errorf("native issue move is not implemented; use --method %s: %w",
			tracker.MoveMethodCloseAndRecreate, tracker.ErrNotSupported)
	default:
		return "", fmt.Errorf("--method %q must be %q or %q", method,
			tracker.MoveMethodCloseAndRecreate, tracker.MoveMethodNative)
	}
}

func forgeProjectHint(trackerName string) string {
	if trackerName == trackerGitHub {
		return "must be owner/repo for --tracker github"
	}
	return "must be a full project path (group/project) for --tracker gitlab"
}

// parseForgeIssueRef splits "owner/repo#number" (GitLab: the full project
// path, then #number) into its project and a positive issue number.
func parseForgeIssueRef(ref string) (string, int, error) {
	ref = strings.TrimSpace(ref)
	project, digits, ok := strings.Cut(ref, "#")
	if !ok || strings.TrimSpace(project) == "" || digits == "" || strings.Contains(digits, "#") {
		return "", 0, fmt.Errorf("issue ref %q must have the form owner/repo#number", ref)
	}
	number, err := strconv.Atoi(digits)
	if err != nil || number <= 0 {
		return "", 0, fmt.Errorf("issue ref %q must end in a positive issue number", ref)
	}
	return project, number, nil
}

// parseJiraIssueRef splits "PROJECT-123" or "PROJECT#123" into a project
// key and a positive issue number.
func parseJiraIssueRef(ref string) (string, int, error) {
	ref = strings.TrimSpace(ref)
	if strings.Contains(ref, "#") {
		project, digits, ok := strings.Cut(ref, "#")
		if !ok || strings.TrimSpace(project) == "" || digits == "" || strings.Contains(digits, "#") {
			return "", 0, fmt.Errorf("issue ref %q must have the form PROJECT-123 or PROJECT#123", ref)
		}
		number, err := strconv.Atoi(digits)
		if err != nil || number <= 0 {
			return "", 0, fmt.Errorf("issue ref %q must end in a positive issue number", ref)
		}
		return project, number, nil
	}
	idx := strings.LastIndex(ref, "-")
	if idx <= 0 || idx == len(ref)-1 {
		return "", 0, fmt.Errorf("issue ref %q must have the form PROJECT-123 or PROJECT#123", ref)
	}
	number, err := strconv.Atoi(ref[idx+1:])
	if err != nil || number <= 0 {
		return "", 0, fmt.Errorf("issue ref %q must end in a positive issue number", ref)
	}
	return ref[:idx], number, nil
}

func validJiraProjectKey(project string) bool {
	return config.ValidJiraProjectKey(project)
}
