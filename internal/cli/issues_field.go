package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// FieldUndefinedExitCode is the process exit code of "fullsend issues
// get-fields" and "set-fields" when a field must be defined by a tracker
// administrator but is not (e.g. no Jira field has the name, or the field
// is not on the issue's edit screen).
const FieldUndefinedExitCode = 15

// FieldInvalidExitCode is the process exit code of "fullsend issues
// get-fields" and "set-fields" for a validation failure: a malformed
// --field, a malformed value, a value the field does not allow, a type the
// field cannot hold, or a field name matching several fields.
const FieldInvalidExitCode = 16

// issueFieldError carries a field operation failure with its exit code
// through the ExitCode() hook in main.go, keeping the cause in the chain.
type issueFieldError struct {
	msg  string
	code int
	err  error
}

func (e *issueFieldError) Error() string { return e.msg }

// Unwrap returns the underlying error.
func (e *issueFieldError) Unwrap() error { return e.err }

// ExitCode returns the error's exit code.
func (e *issueFieldError) ExitCode() int { return e.code }

// fieldsUnsupported reports that trackerName has no field support yet.
func fieldsUnsupported(trackerName string) error {
	return &issueOperationUnsupportedError{
		msg: fmt.Sprintf("issue fields are not supported by --tracker %s yet (only jira is implemented): %v", trackerName, tracker.ErrNotSupported),
	}
}

// issueFieldResult is one field of the JSON output of "fullsend issues
// get-fields" and "fullsend issues set-fields".
type issueFieldResult struct {
	Name    string            `json:"name"`
	Type    tracker.FieldType `json:"type,omitempty"`
	Hidden  bool              `json:"hidden"`
	Storage string            `json:"storage"`
	FieldID string            `json:"field_id"`
	Value   any               `json:"value"`
	Valid   bool              `json:"valid"`
	Reason  string            `json:"reason,omitempty"`
	// Changed is set by set-fields only: whether an update was sent for
	// the field.
	Changed *bool `json:"changed,omitempty"`
}

// issueFieldsOutput is the JSON output of "fullsend issues get-fields" and
// "fullsend issues set-fields": the fields in the order of the --field
// flags.
type issueFieldsOutput struct {
	Fields []issueFieldResult `json:"fields"`
}

// issuesFieldConfig holds the flags and test overrides for "fullsend
// issues get-fields" and "fullsend issues set-fields".
type issuesFieldConfig struct {
	trackerName string
	project     string
	number      int
	// fields are the raw --field values.
	fields      []string
	hidden      bool
	token       string
	fullsendDir string

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client or writing os.Stdout. Not set by CLI flag parsing.
	testClient       tracker.Client
	testWriter       io.Writer
	testConfigReader config.PerRepoConfigReader
}

const issuesFieldLongCommon = `
Fields are named and typed: a type is string, number, or date (date
values are YYYY-MM-DD). A tracker single-select field is read and written
as a string holding the option's value. Name each field with a repeated
--field flag. All the fields of one command are either visible or hidden
(--hidden), so one call handles one kind of storage. A field is named at
most once.

A visible field (the default) is a field shown in the tracker. On Jira it
is an issue field looked up by display name, or by field ID such as
"customfield_10875"; a native field wins over custom fields of the same
name. A hidden field (--hidden) is stored where the tracker UI does not
show it: on Jira, the issue entity property "fullsend.field.<name>".
Hidden fields need no administrator setup.

The output is a JSON object whose "fields" array has one entry per
--field, in order. Any failure fails the whole command and names the
field at fault.

Only Jira is implemented. GitHub (visible: project fields, falling back to
native issue fields; hidden: hidden text in the issue description) and
GitLab (visible: work item custom fields; hidden: hidden text in the
issue description) are planned; with --tracker github or gitlab the
command sends no request and exits with status 14.

Exit status: 15 when a field must be defined by a tracker administrator
but is not (no Jira field has the name, or the field is not on the
issue's edit screen); 16 for a validation failure (malformed --field,
malformed value, a value the field does not allow, a type the field cannot
hold, or a name matching several fields); 12 when the project is denied;
14 when the tracker does not support fields; 1 for any other failure.

--project is the Jira project key (e.g. "PROJ") and defaults to
tracker.jira.project; the issue is PROJ-<number>. Connection settings and
credentials are resolved as for the other issues commands.`

func newIssuesGetFieldsCmd() *cobra.Command {
	var cfg issuesFieldConfig
	cmd := &cobra.Command{
		Use:   "get-fields",
		Short: "Read typed fields of an issue",
		Long: `Reads the fields named by the --field flags from an issue, in one call, and
prints them as JSON. Each field has "name", "type", "hidden", "storage",
"field_id", "value" (null when unset), and "valid". "valid" is false, with
"value" null and a "reason", when the stored value cannot be represented
as the field's type, e.g. a select option that is no longer allowed or a
hidden value stored as another type. A Jira select option that cannot be
checked because the field is missing from the issue's edit metadata is
also reported as not valid.

Each --field is NAME or NAME:TYPE. Without a type the field's own type is
used. The text after the last colon is taken as the type only when it is
string, number, or date, so a name may itself contain colons.
` + issuesFieldLongCommon,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesGetFields(cmd.Context(), &cfg)
		},
	}
	addIssuesFieldFlags(cmd, &cfg, "field to read, as NAME or NAME:TYPE (repeatable, required)")
	return cmd
}

func newIssuesSetFieldsCmd() *cobra.Command {
	var cfg issuesFieldConfig
	cmd := &cobra.Command{
		Use:   "set-fields",
		Short: "Write typed fields of an issue",
		Long: `Sets the fields named by the --field flags on an issue, in one call, and
prints the result as JSON like get-fields, plus "changed" per field. Only
the named fields are written; every other field is kept. Setting the value
a field already has sends no update for it ("changed": false), so
repeating the command leaves the same final state. Every field is
resolved and every value validated before anything is written.

Each --field is NAME:TYPE=VALUE: the text before the first "=" is the name
and type, split at the last colon, so a name may contain colons but not
"=". The value is everything after the first "=", parsed according to the
type. Quote the flag so the shell keeps spaces, e.g.
--field "RICE Score:number=12.5".

Visible fields are written in one request, so the change is never
partially applied. Hidden fields are stored one by one, because Jira has no
batch call for entity properties; if a request fails midway, the fields
before it stay written, the error names them and the field that failed,
and repeating the command finishes the rest.

The project must be allowed by the Jira connection's allowed_targets,
checked before any request is sent. The issue's current project, which
can differ from --project after a move, is checked on the read the
change is resolved from, before any update is sent. A denied project,
whether refused by allowed_targets or by Jira with HTTP 403, exits with
status 12.
` + issuesFieldLongCommon,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesSetFields(cmd.Context(), &cfg)
		},
	}
	addIssuesFieldFlags(cmd, &cfg, "field to write, as NAME:TYPE=VALUE (repeatable, required)")
	return cmd
}

func addIssuesFieldFlags(cmd *cobra.Command, cfg *issuesFieldConfig, fieldUsage string) {
	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: jira (github and gitlab exit with status 14; required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", "Jira project key (default: tracker.jira.project, or the one project of the Jira sources on connections.jira)")
	cmd.Flags().IntVar(&cfg.number, "number", 0, "issue number (required)")
	// StringArray, not StringSlice: a value may contain commas.
	cmd.Flags().StringArrayVar(&cfg.fields, "field", nil, fieldUsage)
	cmd.Flags().BoolVar(&cfg.hidden, "hidden", false, "use fullsend's hidden field storage for every field instead of visible tracker fields")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	_ = cmd.MarkFlagRequired("number")
	_ = cmd.MarkFlagRequired("field")
}

// parseGetFieldFlag parses a get-fields --field value, NAME or NAME:TYPE.
func parseGetFieldFlag(s string, hidden bool) (tracker.FieldSpec, error) {
	name := s
	var typ tracker.FieldType
	if i := strings.LastIndex(s, ":"); i >= 0 {
		if t, err := tracker.ParseFieldType(s[i+1:]); err == nil && t != "" {
			name, typ = s[:i], t
		}
	}
	if err := tracker.ValidateFieldName(name); err != nil {
		return tracker.FieldSpec{}, err
	}
	return tracker.FieldSpec{Name: name, Type: typ, Hidden: hidden}, nil
}

// parseSetFieldFlag parses a set-fields --field value, NAME:TYPE=VALUE.
func parseSetFieldFlag(s string, hidden bool) (tracker.FieldAssignment, error) {
	head, value, ok := strings.Cut(s, "=")
	if !ok {
		return tracker.FieldAssignment{}, fmt.Errorf("--field %q must be NAME:TYPE=VALUE: %w", s, tracker.ErrFieldInvalid)
	}
	i := strings.LastIndex(head, ":")
	if i < 0 {
		return tracker.FieldAssignment{}, fmt.Errorf("--field %q must be NAME:TYPE=VALUE; the type is missing: %w", s, tracker.ErrFieldInvalid)
	}
	name := head[:i]
	typ, err := tracker.ParseFieldType(head[i+1:])
	if err != nil {
		return tracker.FieldAssignment{}, err
	}
	if typ == "" {
		return tracker.FieldAssignment{}, fmt.Errorf("--field %q must be NAME:TYPE=VALUE; the type is missing: %w", s, tracker.ErrFieldInvalid)
	}
	if err := tracker.ValidateFieldName(name); err != nil {
		return tracker.FieldAssignment{}, err
	}
	return tracker.FieldAssignment{Spec: tracker.FieldSpec{Name: name, Type: typ, Hidden: hidden}, Value: value}, nil
}

// prepareIssuesField validates the flags and resolves the tracker and
// project. authorizeTarget, when true, checks the project against
// allowed_targets before any client is built. parse validates the --field
// values; it runs before the tracker is resolved so a malformed flag never
// reaches the network.
func prepareIssuesField(cfg *issuesFieldConfig, authorizeTarget bool, parse func() error) (trackerName, project string, err error) {
	if cfg.number <= 0 {
		return "", "", fmt.Errorf("--number must be a positive integer, got %d", cfg.number)
	}
	if len(cfg.fields) == 0 {
		return "", "", fieldInvalid(fmt.Errorf("at least one --field is required: %w", tracker.ErrFieldInvalid))
	}
	if err := parse(); err != nil {
		return "", "", fieldInvalid(err)
	}
	trackerName, err = resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return "", "", err
	}
	if trackerName != trackerJira {
		return "", "", fieldsUnsupported(trackerName)
	}
	project, err = resolveIssueProject(trackerName, cfg.project, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return "", "", err
	}
	if authorizeTarget {
		if err := checkJiraIssueTarget(project, cfg.fullsendDir, cfg.testConfigReader); err != nil {
			return "", "", err
		}
	}
	return trackerName, project, nil
}

// issuesFielder returns the configured tracker client as a Fielder.
func issuesFielder(cfg *issuesFieldConfig, trackerName string) (tracker.Fielder, error) {
	tc := cfg.testClient
	if tc == nil {
		var err error
		tc, err = newConfiguredTrackerClient(trackerName, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
		if err != nil {
			return nil, err
		}
	}
	fielder, ok := tc.(tracker.Fielder)
	if !ok {
		return nil, fieldsUnsupported(trackerName)
	}
	return fielder, nil
}

func runIssuesGetFields(ctx context.Context, cfg *issuesFieldConfig) error {
	var specs []tracker.FieldSpec
	trackerName, project, err := prepareIssuesField(cfg, false, func() error {
		for _, f := range cfg.fields {
			spec, err := parseGetFieldFlag(f, cfg.hidden)
			if err != nil {
				return err
			}
			specs = append(specs, spec)
		}
		return nil
	})
	if err != nil {
		return err
	}
	fielder, err := issuesFielder(cfg, trackerName)
	if err != nil {
		return err
	}
	ref := issueRef(trackerName, project, cfg.number)
	values, err := fielder.GetIssueFields(ctx, project, cfg.number, specs)
	if err != nil {
		return issueFieldFailure("get", ref, trackerName, err)
	}
	return writeIssueFields(cfg.testWriter, values, false)
}

func runIssuesSetFields(ctx context.Context, cfg *issuesFieldConfig) error {
	var assignments []tracker.FieldAssignment
	trackerName, project, err := prepareIssuesField(cfg, true, func() error {
		for _, f := range cfg.fields {
			a, err := parseSetFieldFlag(f, cfg.hidden)
			if err != nil {
				return err
			}
			if _, err := tracker.ParseFieldValue(a.Spec.Type, a.Value); err != nil {
				return fmt.Errorf("--field %q: %w", f, err)
			}
			assignments = append(assignments, a)
		}
		return nil
	})
	if err != nil {
		return err
	}
	fielder, err := issuesFielder(cfg, trackerName)
	if err != nil {
		return err
	}
	ref := issueRef(trackerName, project, cfg.number)
	// The issue's current project is authorized from the read the change
	// is resolved from, so a move between two reads cannot bypass
	// allowed_targets.
	authorize := func(issueProject string) error {
		if issueProject == "" {
			return issueTargetDenied("Jira issue %s did not report its project, so it cannot be checked against allowed_targets", ref)
		}
		return checkJiraIssueTarget(issueProject, cfg.fullsendDir, cfg.testConfigReader)
	}
	values, err := fielder.SetIssueFields(ctx, project, cfg.number, assignments, authorize)
	if err != nil {
		return issueFieldFailure("set", ref, trackerName, err)
	}
	return writeIssueFields(cfg.testWriter, values, true)
}

// fieldInvalid wraps a validation error with FieldInvalidExitCode.
func fieldInvalid(err error) error {
	return &issueFieldError{msg: err.Error(), code: FieldInvalidExitCode, err: err}
}

// issueFieldFailure maps a Fielder error to the command's error and exit
// code: denial (12), unsupported (14), undefined field (15), validation
// failure (16), or any other failure (1). The tracker's error names the
// field at fault.
func issueFieldFailure(verb, ref, trackerName string, err error) error {
	var denied *issueTargetDeniedError
	switch {
	case errors.As(err, &denied):
		return err
	case tracker.IsNotSupported(err):
		return fieldsUnsupported(trackerName)
	case tracker.IsFieldUndefined(err):
		return &issueFieldError{msg: fmt.Sprintf("%s fields on %s: %v", verb, ref, err), code: FieldUndefinedExitCode, err: err}
	case tracker.IsFieldInvalid(err):
		return &issueFieldError{msg: fmt.Sprintf("%s fields on %s: %v", verb, ref, err), code: FieldInvalidExitCode, err: err}
	case forge.IsForbidden(err):
		return &issueTargetDeniedError{
			msg: fmt.Sprintf("Jira refused to %s fields on %s: %v", verb, ref, err),
			err: err,
		}
	default:
		return fmt.Errorf("%s fields on %s: %w", verb, ref, err)
	}
}

// writeIssueFields prints the fields as JSON. withChanged adds each
// field's "changed" (set-fields only).
func writeIssueFields(w io.Writer, values []*tracker.FieldValue, withChanged bool) error {
	if w == nil {
		w = os.Stdout
	}
	out := issueFieldsOutput{Fields: make([]issueFieldResult, len(values))}
	for i, fv := range values {
		r := issueFieldResult{
			Name:    fv.Name,
			Type:    fv.Type,
			Hidden:  fv.Hidden,
			Storage: fv.Storage,
			FieldID: fv.FieldID,
			Value:   fv.Value,
			Valid:   fv.Valid,
			Reason:  fv.Reason,
		}
		if withChanged {
			changed := fv.Changed
			r.Changed = &changed
		}
		out.Fields[i] = r
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
