package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// IssueOperationUnsupportedExitCode is the process exit code used when the
// selected tracker has no support for the requested issue operation, such
// as project components on GitHub or GitLab. It differs from 1 (any other
// error) and IssueTargetDeniedExitCode so a tracker-agnostic script can
// tell "this tracker has no such concept" apart from a failure or a
// denial, without the command ever reporting a successful no-op.
const IssueOperationUnsupportedExitCode = 13

// issueOperationUnsupportedError reports an operation the tracker does
// not support. It matches tracker.ErrNotSupported and carries
// IssueOperationUnsupportedExitCode through the ExitCode() hook in main.go.
type issueOperationUnsupportedError struct{ msg string }

func (e *issueOperationUnsupportedError) Error() string { return e.msg }

// Unwrap returns tracker.ErrNotSupported.
func (e *issueOperationUnsupportedError) Unwrap() error { return tracker.ErrNotSupported }

// ExitCode returns IssueOperationUnsupportedExitCode.
func (e *issueOperationUnsupportedError) ExitCode() int { return IssueOperationUnsupportedExitCode }

// componentsUnsupported reports that trackerName has no project components.
func componentsUnsupported(trackerName string) error {
	return &issueOperationUnsupportedError{
		msg: fmt.Sprintf("issue components are not supported by --tracker %s (only jira has components): %v", trackerName, tracker.ErrNotSupported),
	}
}

// componentOp is the component change made by "fullsend issues
// add-component" or "fullsend issues remove-component".
type componentOp struct {
	use    string // subcommand name
	verb   string // "add" or "remove", used in messages
	header string // printer header
	done   string // printer step text; %q is the component, %s the issue
	apply  func(ctx context.Context, c tracker.Componenter, project string, number int, component string) error
}

var (
	componentAdd = componentOp{
		use:    "add-component",
		verb:   "add",
		header: "Add Component",
		done:   "Component %q is on %s",
		apply: func(ctx context.Context, c tracker.Componenter, project string, number int, component string) error {
			return c.AddIssueComponent(ctx, project, number, component)
		},
	}
	componentRemove = componentOp{
		use:    "remove-component",
		verb:   "remove",
		header: "Remove Component",
		done:   "Component %q is not on %s",
		apply: func(ctx context.Context, c tracker.Componenter, project string, number int, component string) error {
			return c.RemoveIssueComponent(ctx, project, number, component)
		},
	}
)

// issuesComponentConfig holds the flags and test overrides for
// "fullsend issues add-component" and "fullsend issues remove-component".
type issuesComponentConfig struct {
	trackerName string
	project     string
	number      int
	component   string
	token       string
	fullsendDir string

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client or writing os.Stdout. Not set by CLI flag parsing.
	testClient       tracker.Client
	testPrinter      *ui.Printer
	testConfigReader config.PerRepoConfigReader
}

func newIssuesAddComponentCmd() *cobra.Command { return newIssuesComponentCmd(componentAdd) }

func newIssuesRemoveComponentCmd() *cobra.Command { return newIssuesComponentCmd(componentRemove) }

func newIssuesComponentCmd(op componentOp) *cobra.Command {
	var cfg issuesComponentConfig

	short := "Add a project component to an issue (Jira)"
	effect := `Adds the project component named --component to the issue, keeping its
other components. Adding a component the issue already has succeeds
without sending an update. The component must already be defined in the
project the issue belongs to; an undefined name is an error and nothing
is changed.`
	if op.verb == componentRemove.verb {
		short = "Remove a project component from an issue (Jira)"
		effect = `Removes the component named --component from the issue, keeping its
other components. Removing a component the issue does not have succeeds
without sending an update.`
	}

	cmd := &cobra.Command{
		Use:   op.use,
		Short: short,
		Long: effect + `

Component names match exactly. Only the named component is changed, with
Jira's incremental update, so component associations made concurrently
by someone else are kept. Repeating the command leaves the same final
state.

Only Jira has project components. With --tracker github or gitlab the
command sends no request and exits with status 13.

--project is the Jira project key (e.g. "PROJ"), defaults to
tracker.jira.project, and the issue is PROJ-<number>. The project must be
allowed by the Jira connection's allowed_targets, checked before any
request is sent. The issue's current project, which can differ from
--project after a move, must be allowed too: the issue is read once,
using the key built from --project, before any component change. A
denied project, whether refused by allowed_targets or by Jira with HTTP
403, exits with status 12. Other failures exit with status 1.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesComponent(cmd.Context(), &cfg, op)
		},
	}

	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: jira (github and gitlab exit with status 13; required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", "Jira project key (default: tracker.jira.project, or the one project of the Jira sources on connections.jira)")
	cmd.Flags().IntVar(&cfg.number, "number", 0, "issue number (required)")
	cmd.Flags().StringVar(&cfg.component, "component", "", "component name, matched exactly (required)")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	_ = cmd.MarkFlagRequired("number")
	_ = cmd.MarkFlagRequired("component")

	return cmd
}

func runIssuesComponent(ctx context.Context, cfg *issuesComponentConfig, op componentOp) error {
	printer := cfg.testPrinter
	if printer == nil {
		printer = ui.New(os.Stdout)
	}

	if cfg.number <= 0 {
		return fmt.Errorf("--number must be a positive integer, got %d", cfg.number)
	}
	component := cfg.component
	if strings.TrimSpace(component) == "" {
		return fmt.Errorf("--component must not be empty")
	}

	trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	if trackerName != trackerJira {
		return componentsUnsupported(trackerName)
	}

	// The project is checked against allowed_targets before any client is
	// built, so a denied change has no remote side effect.
	project, err := resolveIssueProject(trackerName, cfg.project, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	if err := checkJiraIssueTarget(project, cfg.fullsendDir, cfg.testConfigReader); err != nil {
		return err
	}

	tc := cfg.testClient
	if tc == nil {
		tc, err = newConfiguredTrackerClient(trackerName, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			return err
		}
	}
	componenter, ok := tc.(tracker.Componenter)
	if !ok {
		return componentsUnsupported(trackerName)
	}

	ref := issueRef(trackerName, project, cfg.number)
	printer.Header(op.header)
	if err := checkJiraIssueCurrentProject(ctx, tc, ref, project, cfg.number, cfg.fullsendDir, cfg.testConfigReader); err != nil {
		if forge.IsForbidden(err) {
			return issueComponentRefused(op, component, ref, err)
		}
		return err
	}
	if err := op.apply(ctx, componenter, project, cfg.number, component); err != nil {
		if forge.IsForbidden(err) {
			return issueComponentRefused(op, component, ref, err)
		}
		return fmt.Errorf("%s component %q on %s: %w", op.verb, component, ref, err)
	}
	printer.StepDone(fmt.Sprintf(op.done, component, ref))
	return nil
}

// issueComponentRefused reports a Jira HTTP 403 as an authorization denial
// (exit code 12), keeping Jira's error in the chain.
func issueComponentRefused(op componentOp, component, ref string, err error) error {
	return &issueTargetDeniedError{
		msg: fmt.Sprintf("Jira refused to %s component %q on %s: %v", op.verb, component, ref, err),
		err: err,
	}
}

// issueComponentResult is one element of the JSON output of
// "fullsend issues list-components".
type issueComponentResult struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// issuesListComponentsConfig holds the flags and test overrides for
// "fullsend issues list-components".
type issuesListComponentsConfig struct {
	trackerName string
	project     string
	token       string
	fullsendDir string

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client or writing os.Stdout. Not set by CLI flag parsing.
	testClient       tracker.Client
	testWriter       io.Writer
	testConfigReader config.PerRepoConfigReader
}

func newIssuesListComponentsCmd() *cobra.Command {
	var cfg issuesListComponentsConfig

	cmd := &cobra.Command{
		Use:   "list-components",
		Short: "List the components defined in a project (Jira)",
		Long: `Prints the components defined in a Jira project as a JSON array of
objects with "id", "name", and, when set, "description". A project with
no components prints [].

--project is the Jira project key (e.g. "PROJ") and defaults to
tracker.jira.project. Read an issue's current components with
"fullsend issues get", whose Jira output includes "components".

Only Jira has project components. With --tracker github or gitlab the
command sends no request and exits with status 13.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesListComponents(cmd.Context(), &cfg)
		},
	}

	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: jira (github and gitlab exit with status 13; required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", "Jira project key (default: tracker.jira.project, or the one project of the Jira sources on connections.jira)")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)

	return cmd
}

func runIssuesListComponents(ctx context.Context, cfg *issuesListComponentsConfig) error {
	trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}
	if trackerName != trackerJira {
		return componentsUnsupported(trackerName)
	}
	project, err := resolveIssueProject(trackerName, cfg.project, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return err
	}

	tc := cfg.testClient
	if tc == nil {
		tc, err = newConfiguredTrackerClient(trackerName, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			return err
		}
	}
	componenter, ok := tc.(tracker.Componenter)
	if !ok {
		return componentsUnsupported(trackerName)
	}

	components, err := componenter.ListProjectComponents(ctx, project)
	if err != nil {
		return fmt.Errorf("listing components of project %s: %w", project, err)
	}
	result := make([]issueComponentResult, len(components))
	for i, c := range components {
		result[i] = issueComponentResult{ID: c.ID, Name: c.Name, Description: c.Description}
	}

	w := cfg.testWriter
	if w == nil {
		w = os.Stdout
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}
