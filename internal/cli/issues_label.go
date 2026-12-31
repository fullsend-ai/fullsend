package cli

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	gl "github.com/fullsend-ai/fullsend/internal/forge/gitlab"
	"github.com/fullsend-ai/fullsend/internal/jirapoll"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// labelOp is the label change made by "fullsend issues add-label" or
// "fullsend issues remove-label".
type labelOp struct {
	use    string // subcommand name
	verb   string // "add" or "remove", used in messages
	header string // printer header
	done   string // printer step text; %q is the label, %s the issue
	apply  func(ctx context.Context, l tracker.Labeler, project string, number int, label string) error
}

var (
	labelAdd = labelOp{
		use:    "add-label",
		verb:   "add",
		header: "Add Label",
		done:   "Label %q is on %s",
		apply: func(ctx context.Context, l tracker.Labeler, project string, number int, label string) error {
			return l.AddIssueLabel(ctx, project, number, label)
		},
	}
	labelRemove = labelOp{
		use:    "remove-label",
		verb:   "remove",
		header: "Remove Label",
		done:   "Label %q is not on %s",
		apply: func(ctx context.Context, l tracker.Labeler, project string, number int, label string) error {
			return l.RemoveIssueLabel(ctx, project, number, label)
		},
	}
)

// issuesLabelConfig holds the flags and test overrides for
// "fullsend issues add-label" and "fullsend issues remove-label".
type issuesLabelConfig struct {
	trackerName string
	project     string
	number      int
	fromURL     string
	label       string
	token       string
	fullsendDir string
	connection  string

	// add-label only. onlyIfExists adds the label only when the tracker
	// already knows it; color and description are the metadata a missing
	// label definition is created with.
	onlyIfExists bool
	color        string
	description  string

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client or writing os.Stdout. Not set by CLI flag parsing.
	testClient       tracker.Client
	testPrinter      *ui.Printer
	testConfigReader config.PerRepoConfigReader
	// testForgeClient, when non-nil, replaces newForgeTrackerClient for
	// GitHub and GitLab, so tests can observe the connection's base URL.
	testForgeClient func(trackerName, token, baseURL string) (tracker.Client, error)
}

func newIssuesAddLabelCmd() *cobra.Command { return newIssuesLabelCmd(labelAdd) }

func newIssuesRemoveLabelCmd() *cobra.Command { return newIssuesLabelCmd(labelRemove) }

func newIssuesLabelCmd(op labelOp) *cobra.Command {
	var cfg issuesLabelConfig

	short := "Add a label to an issue"
	effect := `Adds --label to the issue, keeping its other labels. Adding a label the
issue already has succeeds without sending an update.

By default a missing label is created: GitHub and GitLab create the label
definition, with --color and --description when given and the tracker's
defaults otherwise; Jira labels need no definition and have no color or
description, so --color and --description are accepted and ignored. They
only apply when the label is created: an existing label's metadata is
never changed. --color is six hexadecimal digits, with or without a
leading "#".

With --only-if-exists the label is added only when the tracker already
knows it: a GitHub repository label (matched without regard to case), a
GitLab project or inherited group label, or a label already used on the
Jira site. When it does not, the issue is left unchanged and the command
exits with status 13. --only-if-exists cannot be combined with --color or
--description.

A label the issue already has (matched exactly) needs no lookup: the
command succeeds without checking the tracker's labels or creating a
label definition.`
	if op.verb == labelRemove.verb {
		short = "Remove a label from an issue"
		effect = `Removes --label from the issue, keeping its other labels. Removing a
label the issue does not have succeeds without sending an update.
GitHub labels are matched without regard to letter case (an exact match
is preferred); GitLab and Jira labels are matched exactly.`
	}

	cmd := &cobra.Command{
		Use:   op.use,
		Short: short,
		Long: effect + `

Repeating the command leaves the same final state.

For GitHub/GitLab, --project is "owner/repo" (GitLab: the full project
path, including subgroups). For Jira, --project is the Jira project key
(e.g. "PROJ"), defaults to tracker.jira.project, and the issue is
PROJ-<number>.

The issue's project must be allowed by the selected connection's
allowed_targets, checked before any request is sent, exactly as for
"fullsend issues create" (including --connection and the implicitly
allowed source repository). A denied project, whether refused by
allowed_targets or by the tracker with HTTP 403, exits with status 12. The
issue's current location, which can differ from --project when the issue
or its repository was moved, must be allowed too: the issue is read once,
using the name built from --project, before any label change. For GitHub
and GitLab an allowed new location is changed under its new name.
Other failures exit with status 1.` + fromURLHelp(false),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesLabel(cmd.Context(), &cfg, op)
		},
	}

	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: github, gitlab, or jira (required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", projectFlagUsage)
	cmd.Flags().IntVar(&cfg.number, "number", 0, "issue number (required unless --from-url is given)")
	cmd.Flags().StringVar(&cfg.label, "label", "", "label name (required)")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	cmd.Flags().StringVar(&cfg.connection, "connection", "", "named connection in config.yaml whose allowed_targets and base_url apply; its kind must match --tracker (default: the connection named after --tracker)")
	addFromURLFlag(cmd, &cfg.fromURL)
	_ = cmd.MarkFlagRequired("label")
	if op.verb == labelAdd.verb {
		cmd.Flags().BoolVar(&cfg.onlyIfExists, "only-if-exists", false, "add the label only if the tracker already knows it; otherwise change nothing and exit with status 13")
		cmd.Flags().StringVar(&cfg.color, "color", "", `color for a label definition this command creates, as six hexadecimal digits with or without a leading "#" (GitHub and GitLab only)`)
		cmd.Flags().StringVar(&cfg.description, "description", "", "description for a label definition this command creates (GitHub and GitLab only)")
		cmd.MarkFlagsMutuallyExclusive("only-if-exists", "color")
		cmd.MarkFlagsMutuallyExclusive("only-if-exists", "description")
	}

	return cmd
}

func runIssuesLabel(ctx context.Context, cfg *issuesLabelConfig, op labelOp) error {
	printer := cfg.testPrinter
	if printer == nil {
		printer = ui.New(os.Stdout)
	}

	if err := applyIssueFromURLFlags(issueURLOptions{
		command:       op.use,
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
	label := cfg.label
	if strings.TrimSpace(label) == "" {
		return fmt.Errorf("--label must not be empty")
	}
	spec, err := labelSpecFromFlags(cfg)
	if err != nil {
		return err
	}

	trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	// GitLab takes label lists as comma-separated strings, so a comma
	// would turn one label into several.
	if trackerName == trackerGitLab && strings.Contains(label, ",") {
		return fmt.Errorf("--label %q must not contain a comma for --tracker gitlab", label)
	}

	ec, err := loadEntityConfig(cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	conn, err := selectIssueConnection(ec, trackerName, cfg.connection)
	if err != nil {
		return err
	}

	// The project is checked against the connection's allowed_targets
	// before any client is built, so a denied change has no remote side
	// effect.
	project := cfg.project
	if trackerName == trackerJira {
		project, err = resolveIssueProject(trackerName, project, cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			return err
		}
		if err := checkJiraIssueTarget(project, cfg.fullsendDir, cfg.testConfigReader); err != nil {
			return err
		}
		// In a shared Jira project the coordination labels are written
		// only by fullsend's host code or, for force-target:, by a
		// person; this command, which agents' scripts call, never
		// changes one (ADR 0186 item 1). Removing a lead: label would
		// end another run's lease.
		if jirapoll.IsReservedLabel(strings.TrimSpace(label)) && sharedJiraEnabled(lookupJiraConnFromModel(ec)) {
			return fmt.Errorf("--label %q is a shared Jira coordination label; only fullsend writes those, so this command does not %s it", label, op.verb)
		}
	} else {
		if strings.TrimSpace(project) == "" {
			return fmt.Errorf("--project must not be empty for --tracker %s", trackerName)
		}
		if err := checkForgeIssueTarget(trackerName, conn, project); err != nil {
			return err
		}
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

	labeler, ok := tc.(tracker.Labeler)
	if !ok {
		return fmt.Errorf("tracker %s client does not support issue labels: %w", trackerName, tracker.ErrNotSupported)
	}

	number := cfg.number
	ref := issueRef(trackerName, project, number)
	printer.Header(op.header)
	var issue *tracker.Issue
	if trackerName == trackerJira {
		issue, err = checkJiraIssueCurrentProject(ctx, tc, ref, project, cfg.number, cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			if forge.IsForbidden(err) {
				return issueLabelRefused(trackerName, op, label, ref, err)
			}
			return err
		}
	} else {
		resolvedProject, resolvedNumber, resolvedIssue, err := resolveForgeIssueProject(ctx, tc, trackerName, conn, ref, project, number)
		if err != nil {
			if forge.IsForbidden(err) {
				return issueLabelRefused(trackerName, op, label, ref, err)
			}
			return err
		}
		issue = resolvedIssue
		if resolvedProject != project || resolvedNumber != number {
			// Change the issue under the name and number it has now,
			// never through the old ones, so the request cannot be
			// redirected. A transferred issue is renumbered in its
			// destination.
			project = resolvedProject
			number = resolvedNumber
			ref = issueRef(trackerName, project, number)
		}
	}
	if op.verb == labelAdd.verb && slices.Contains(issue.Labels, label) {
		// The issue already carries the label, so the tracker knows it:
		// skip the label lookup or definition and send no update. Only an
		// exact match counts; a GitHub label differing in case is left to
		// the tracker's own matching below.
		printer.StepDone(fmt.Sprintf(op.done, label, ref))
		return nil
	}
	if cfg.onlyIfExists || spec != (tracker.LabelSpec{}) {
		catalog, ok := tc.(tracker.LabelCatalog)
		if !ok {
			return fmt.Errorf("tracker %s client does not support label definitions: %w", trackerName, tracker.ErrNotSupported)
		}
		if cfg.onlyIfExists {
			exists, err := catalog.LabelExists(ctx, project, label)
			if err != nil {
				if forge.IsForbidden(err) {
					return issueLabelRefused(trackerName, op, label, ref, err)
				}
				return fmt.Errorf("look up label %q for %s: %w", label, ref, err)
			}
			if !exists {
				printer.StepInfo(fmt.Sprintf("Label %q does not exist; %s left unchanged", label, ref))
				return &labelSkippedError{label: label, ref: ref}
			}
		} else if err := catalog.EnsureLabel(ctx, project, label, spec); err != nil {
			if forge.IsForbidden(err) {
				return issueLabelRefused(trackerName, op, label, ref, err)
			}
			return fmt.Errorf("create label %q for %s: %w", label, ref, err)
		}
	}
	if err := op.apply(ctx, labeler, project, number, label); err != nil {
		if forge.IsForbidden(err) {
			return issueLabelRefused(trackerName, op, label, ref, err)
		}
		return fmt.Errorf("%s label %q on %s: %w", op.verb, label, ref, err)
	}
	printer.StepDone(fmt.Sprintf(op.done, label, ref))
	return nil
}

// LabelSkippedExitCode is the process exit code used when "fullsend issues
// add-label --only-if-exists" leaves the issue unchanged because the
// tracker does not know the label. It differs from 0 (label on the issue),
// 1 (any other error), StaleHeadExitCode, TransitionAmbiguousExitCode, and
// IssueTargetDeniedExitCode so a script can tell a skipped add apart from
// success, denial, and failure without parsing the message. It is also
// distinct from IssueOperationUnsupportedExitCode (14).
const LabelSkippedExitCode = 13

// labelSkippedError reports an add skipped by --only-if-exists. It carries
// LabelSkippedExitCode through the ExitCode() hook in main.go.
type labelSkippedError struct{ label, ref string }

func (e *labelSkippedError) Error() string {
	return fmt.Sprintf("label %q not added to %s: the tracker does not know it (--only-if-exists)", e.label, e.ref)
}

// ExitCode returns LabelSkippedExitCode.
func (e *labelSkippedError) ExitCode() int { return LabelSkippedExitCode }

// labelColorPattern matches a --color value: six hexadecimal digits with
// an optional leading "#".
var labelColorPattern = regexp.MustCompile(`^#?[0-9A-Fa-f]{6}$`)

// labelSpecFromFlags validates --color and --description and returns the
// metadata for a label definition the command creates. The color is
// normalized to lowercase hex without "#"; each tracker adds its own
// prefix.
func labelSpecFromFlags(cfg *issuesLabelConfig) (tracker.LabelSpec, error) {
	if cfg.onlyIfExists && (cfg.color != "" || cfg.description != "") {
		return tracker.LabelSpec{}, fmt.Errorf("--color and --description apply only when a label is created and cannot be combined with --only-if-exists")
	}
	spec := tracker.LabelSpec{Description: cfg.description}
	if cfg.color != "" {
		if !labelColorPattern.MatchString(cfg.color) {
			return tracker.LabelSpec{}, fmt.Errorf("--color %q must be six hexadecimal digits, optionally prefixed with \"#\" (e.g. 0e8a16)", cfg.color)
		}
		spec.Color = strings.ToLower(strings.TrimPrefix(cfg.color, "#"))
	}
	return spec, nil
}

// issueLabelRefused reports a tracker HTTP 403 as an authorization denial
// (exit code 12), keeping the tracker's error in the chain.
func issueLabelRefused(trackerName string, op labelOp, label, ref string, err error) error {
	return &issueTargetDeniedError{
		msg: fmt.Sprintf("%s refused to %s label %q on %s: %v", trackerDisplayName(trackerName), op.verb, label, ref, err),
		err: err,
	}
}

// issueRef formats an issue for messages: PROJ-7 for Jira, owner/repo#7
// for GitHub and GitLab.
func issueRef(trackerName, project string, number int) string {
	if trackerName == trackerJira {
		return fmt.Sprintf("%s-%d", project, number)
	}
	return fmt.Sprintf("%s#%d", project, number)
}

// checkJiraIssueCurrentProject authorizes the project the Jira issue
// currently lives in against the connection's allowed_targets. Jira keeps an
// issue's earlier keys after a move to another project, so the key built from
// the already-checked --project can address an issue in a project that is not
// allowed. The issue is read before any label is changed, using the key built
// from --project, so that one read precedes this check; missing
// project information in the response is refused like a disallowed project.
// The issue read is returned when its project is allowed. The caller
// converts a tracker 403 from the read into a denial.
func checkJiraIssueCurrentProject(ctx context.Context, tc tracker.Client, ref, project string, number int, fullsendDir string, reader config.PerRepoConfigReader) (*tracker.Issue, error) {
	issue, err := tc.GetIssue(ctx, project, number)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", ref, err)
	}
	if issue.ProjectKey == "" {
		return nil, issueTargetDenied("Jira issue %s did not report its project, so it cannot be checked against allowed_targets", ref)
	}
	if err := checkJiraIssueTarget(issue.ProjectKey, fullsendDir, reader); err != nil {
		return nil, err
	}
	return issue, nil
}

// resolveForgeIssueProject returns the repository (GitHub) or project path
// (GitLab) the issue currently lives in, after authorizing it against the
// connection's allowed_targets. A renamed or transferred repository stays
// reachable under its old name through a redirect, so the name checked
// before any request is sent can differ from the one the request reaches.
// The issue is read once with the supplied name; the URL it reports names
// where the redirect landed. A different location is authorized like a
// supplied --project, and is returned with the issue number the response
// reports (a transferred issue is renumbered in its destination), so the
// label change is sent to it directly. A response without a usable URL, or
// without a number for a different location, is refused, like a disallowed
// project. The issue read is returned with its location. The caller
// converts a tracker 403 from the read into a denial.
func resolveForgeIssueProject(ctx context.Context, tc tracker.Client, trackerName string, conn config.ResolvedConnection, ref, project string, number int) (string, int, *tracker.Issue, error) {
	return resolveForgeTargetProject(ctx, tc, trackerName, conn, ref, project, number, forgeIssueURLMarker(trackerName))
}

// resolveForgeTargetProject is resolveForgeIssueProject for a caller that
// also accepts other URL path markers in the URL the issue read reports.
// GitHub's issues API answers a pull request number with a pull-request
// html_url (".../pull/7"), so a caller that refuses pull requests itself
// passes "/issues/" and "/pull/", letting the repository be authorized
// first. A GitLab merge request has the web URL ".../-/merge_requests/7", so
// a caller that addresses merge requests passes "/-/merge_requests/". GitLab
// markers start with "/-/"; GitHub markers passed for GitLab are ignored.
func resolveForgeTargetProject(ctx context.Context, tc tracker.Client, trackerName string, conn config.ResolvedConnection, ref, project string, number int, markers ...string) (string, int, *tracker.Issue, error) {
	issue, err := tc.GetIssue(ctx, project, number)
	if err != nil {
		return "", 0, nil, fmt.Errorf("read %s: %w", ref, err)
	}
	current, ok := forgeURLProject(trackerName, conn.BaseURL, issue.URL, markers...)
	if !ok {
		return "", 0, nil, issueTargetDenied("%s issue %s did not report its location, so it cannot be checked against allowed_targets",
			trackerDisplayName(trackerName), ref)
	}
	if strings.EqualFold(current, project) && (issue.Number <= 0 || issue.Number == number) {
		return project, number, issue, nil
	}
	if err := checkForgeIssueTarget(trackerName, conn, current); err != nil {
		return "", 0, nil, err
	}
	if issue.Number <= 0 {
		return "", 0, nil, issueTargetDenied("%s issue %s did not report its number, so it cannot be changed under its new location",
			trackerDisplayName(trackerName), ref)
	}
	return current, issue.Number, issue, nil
}

// forgeIssueURLMarker returns the path segment that precedes the number in
// an issue's web URL: "/issues/" for GitHub and "/-/issues/" for GitLab.
func forgeIssueURLMarker(trackerName string) string {
	if trackerName == trackerGitLab {
		return "/-/issues/"
	}
	return "/issues/"
}

// forgeIssueURLProject extracts the repository or project path from an
// issue's web URL: https://host/owner/repo/issues/7 for GitHub and
// https://host/group/sub/project/-/issues/7 for GitLab. The path of the
// instance's base URL (a GitLab relative URL root) is not part of the
// project and is removed first. For GitLab the instance URL is resolved the
// way the client resolves it: the connection's base URL, else
// FULLSEND_GITLAB_URL, GITLAB_API_URL or CI_SERVER_URL.
func forgeIssueURLProject(trackerName, baseURL, rawURL string) (string, bool) {
	return forgeURLProject(trackerName, baseURL, rawURL, forgeIssueURLMarker(trackerName))
}

// forgeURLProject is forgeIssueURLProject with the path markers supplied by
// the caller (such as "/pull/" for GitHub or "/-/merge_requests/" for
// GitLab). The marker that appears last in the path wins, so a repository
// named like a marker (such as acme/issues/pull/42) is not mistaken for it.
// For GitLab only the markers that start with "/-/" are used, and
// "/-/issues/" when none is given.
func forgeURLProject(trackerName, baseURL, rawURL string, markers ...string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err == nil && trackerName == trackerGitLab {
		// GitLab also returns work-item URLs for ordinary issues. Normalize
		// only the terminal route, leaving the complete project path intact.
		u.Path = gitLabWorkItemRoute.ReplaceAllString(u.Path, "/-/issues/$1")
	}
	if err != nil || u.Host == "" {
		return "", false
	}
	if trackerName == trackerGitLab {
		var gitLabMarkers []string
		for _, marker := range markers {
			if strings.HasPrefix(marker, "/-/") {
				gitLabMarkers = append(gitLabMarkers, marker)
			}
		}
		if len(gitLabMarkers) == 0 {
			gitLabMarkers = []string{"/-/issues/"}
		}
		markers = gitLabMarkers
	}
	i := -1
	for _, marker := range markers {
		i = max(i, strings.LastIndex(u.Path, marker))
	}
	if i < 0 {
		return "", false
	}
	path := u.Path[:i]
	if trackerName == trackerGitLab {
		baseURL, _ = gl.ResolveBaseURL(baseURL)
	}
	if b, err := url.Parse(strings.TrimSpace(baseURL)); err == nil {
		if root := strings.TrimRight(b.Path, "/"); root != "" && strings.HasPrefix(strings.ToLower(path), strings.ToLower(root)+"/") {
			path = path[len(root):]
		}
	}
	project := strings.Trim(path, "/")
	if project == "" {
		return "", false
	}
	return project, true
}

var gitLabWorkItemRoute = regexp.MustCompile(`/-/work_items/([1-9][0-9]*)/?$`)
