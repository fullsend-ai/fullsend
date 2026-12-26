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
	"time"

	"github.com/spf13/cobra"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// FieldUndefinedExitCode is the process exit code of "fullsend issues
// get-fields" and "set-fields" when a field must be defined by a tracker
// administrator but is not (e.g. no Jira field has the name, or the field
// is not on the issue's edit screen, or no GitHub issue field or project
// field has the name, or no GitLab custom field has the name).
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
		msg: fmt.Sprintf("issue fields are not supported by --tracker %s yet (only jira, github, and gitlab are implemented): %v", trackerName, tracker.ErrNotSupported),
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
	fromURL     string
	// fields are the raw --field values.
	fields      []string
	fieldFiles  []string
	hidden      bool
	token       string
	fullsendDir string
	// githubProject is the raw --github-project value, OWNER/NUMBER.
	githubProject string

	// Test overrides — when non-nil, used instead of creating a real
	// tracker client or writing os.Stdout. Not set by CLI flag parsing.
	testClient       tracker.Client
	testWriter       io.Writer
	testConfigReader config.PerRepoConfigReader
}

const issuesFieldLongCommon = `
Fields are named and typed: a type is string, number, or date (date
values are YYYY-MM-DD). A tracker single-select field is read and written
as a string holding the option's value. Write the type as string/select
(e.g. "Confidence:string/select=High") to require a single-select field:
a text or other field fails with a validation error, even when named by
ID, and on Jira the single select is picked among custom fields sharing
the name. Hidden fields cannot require a kind. Name each field with a
repeated --field flag. All the fields of one command are either visible
or hidden (--hidden), so one call handles one kind of storage. A field is
named at most once.

A visible field (the default) is a field shown in the tracker. On Jira it
is an issue field looked up by display name, or by field ID such as
"customfield_10875"; a native field wins over custom fields of the same
name. On GitHub it is a field of the GitHub Project named by
--github-project, on the issue's item in that project, or, without
--github-project, a native issue field of the repository's organization;
either is looked up by name or by node ID. On GitLab it is a work item
custom field looked up by name, or by global ID such as
"gid://gitlab/Issuables::CustomField/7"; text and single-select fields are
strings and number fields are numbers. A hidden field (--hidden) is stored
where the tracker UI does not show it: on Jira, the issue entity property
"fullsend.field.<name>"; on GitHub, a JSON block inside an HTML comment
("<!-- fullsend:fields ... -->") in the issue body; on GitLab, the same
block in the issue description. Anyone who can edit the body or
description can change it. Hidden fields need no administrator setup.

The output is a JSON object whose "fields" array has one entry per
--field, in order. Any failure fails the whole command and names the
field at fault.

Jira, GitHub, and GitLab are implemented.

Exit status: 15 when a field must be defined by a tracker administrator
but is not (no Jira field has the name, or the field is not on the
issue's edit screen; no GitHub issue field or project field has the
name; no GitLab custom field with the name is enabled for issues); 16 for a validation failure (malformed --field, malformed value, a
value the field does not allow, a type the field cannot hold, or a name
matching several fields); 12 when the project is denied; 14 when the
tracker does not support fields (including a GitLab instance or tier
without custom fields); 1 for any other failure, including a GitHub issue
that is not an item of the --github-project project.

For Jira, --project is the Jira project key (e.g. "PROJ") and defaults to
tracker.jira.project; the issue is PROJ-<number>. For GitHub, --project is
the repository, owner/repo, and is required. For GitLab, --project is the
full project path (e.g. "group/project") and is required; the issue is
group/project#<number>. Connection settings and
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

Each --field is NAME or NAME:TYPE (TYPE may be string/select). Without a
type the field's own type is used. The text after the last colon is taken
as the type only when it is string, number, date, or string/select, so a
name may itself contain colons.
` + issuesFieldLongCommon + fromURLHelp(false),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesGetFields(cmd.Context(), &cfg)
		},
	}
	addIssuesFieldFlags(cmd, &cfg, "field to read, as NAME or NAME:TYPE, where TYPE is string, number, date, or string/select (repeatable, required)")
	_ = cmd.MarkFlagRequired("field")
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
"=". TYPE may be string/select to require a single select. The value is
everything after the first "=", parsed according to the type. Quote the
flag so the shell keeps spaces, e.g. --field "RICE Score:number=12.5".
Jira single-select values must exactly match one enabled option with a
valid option ID; otherwise the command exits with status 16.

For Jira visible rich-text fields, use repeated --field-file FIELD_ID=PATH
instead of --field. Each file contains one Atlassian Document Format (ADF)
document. The native description and custom textarea fields can be
replaced together in one request. Matching documents are not written.
On success prints {"updated":true}, including when nothing changed.

Jira visible fields, GitHub issue fields, GitHub hidden fields, GitLab
visible fields, and GitLab hidden fields are written in one request, so
the change is never partially applied. Jira hidden fields and GitHub
project fields are stored one by one, because neither has a batch call; if
a request fails midway, the fields before it stay written, the error names
them and the field that failed, and repeating the command finishes the
rest. GitHub and GitLab hidden fields replace only the hidden block of the
issue body or description (or append one); neither has a conditional
update, so an edit made to it at the same moment can be lost.

The project must be allowed by the connection's allowed_targets, checked
before any request is sent. The issue's current project or repository,
which can differ from --project after a move, rename, or transfer, is
checked on the read the change is resolved from, before any update is
sent. On GitHub, the owner of the --github-project project must also own
the issue's repository or be listed in allowed_targets.orgs. A denied
project, whether refused by allowed_targets or by the tracker with HTTP
403, exits with status 12.
` + issuesFieldLongCommon + fromURLHelp(false),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIssuesSetFields(cmd.Context(), &cfg)
		},
	}
	addIssuesFieldFlags(cmd, &cfg, "field to write, as NAME:TYPE=VALUE, where TYPE is string, number, date, or string/select (repeatable)")
	cmd.Flags().StringArrayVar(&cfg.fieldFiles, "field-file", nil, "Jira only: replace a visible rich-text field from an ADF file, as FIELD_ID=PATH (repeatable)")
	cmd.MarkFlagsOneRequired("field", "field-file")
	return cmd
}

func addIssuesFieldFlags(cmd *cobra.Command, cfg *issuesFieldConfig, fieldUsage string) {
	cmd.Flags().StringVar(&cfg.trackerName, "tracker", "", "tracker backend: jira, github, or gitlab (required unless a default is set via config)")
	cmd.Flags().StringVar(&cfg.project, "project", "", "Jira project key (default: tracker.jira.project, or the one project of the Jira sources on connections.jira), GitHub owner/repo (required), or GitLab full project path (required)")
	cmd.Flags().StringVar(&cfg.githubProject, "github-project", "", "GitHub only: use the fields of this GitHub Project, as OWNER/NUMBER (e.g. acme/3), as visible fields instead of native issue fields")
	cmd.Flags().IntVar(&cfg.number, "number", 0, "issue number (required unless --from-url is given)")
	// StringArray, not StringSlice: a value may contain commas.
	cmd.Flags().StringArrayVar(&cfg.fields, "field", nil, fieldUsage)
	cmd.Flags().BoolVar(&cfg.hidden, "hidden", false, "use fullsend's hidden field storage for every field instead of visible tracker fields")
	cmd.Flags().StringVar(&cfg.token, "token", "", tokenFlagUsage)
	cmd.Flags().StringVar(&cfg.fullsendDir, "fullsend-dir", "", fullsendDirFlagUsage)
	addFromURLFlag(cmd, &cfg.fromURL)
}

// parseGetFieldFlag parses a get-fields --field value, NAME, NAME:TYPE, or
// NAME:TYPE/KIND.
func parseGetFieldFlag(s string, hidden bool) (tracker.FieldSpec, error) {
	name := s
	var typ tracker.FieldType
	var kind tracker.FieldKind
	if i := strings.LastIndex(s, ":"); i >= 0 {
		if t, k, err := tracker.ParseFieldTypeKind(s[i+1:]); err == nil && t != "" {
			name, typ, kind = s[:i], t, k
		}
	}
	if err := tracker.ValidateFieldName(name); err != nil {
		return tracker.FieldSpec{}, err
	}
	return tracker.FieldSpec{Name: name, Type: typ, Kind: kind, Hidden: hidden}, nil
}

// parseSetFieldFlag parses a set-fields --field value, NAME:TYPE=VALUE or
// NAME:TYPE/KIND=VALUE.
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
	typ, kind, err := tracker.ParseFieldTypeKind(head[i+1:])
	if err != nil {
		return tracker.FieldAssignment{}, err
	}
	if typ == "" {
		return tracker.FieldAssignment{}, fmt.Errorf("--field %q must be NAME:TYPE=VALUE; the type is missing: %w", s, tracker.ErrFieldInvalid)
	}
	if err := tracker.ValidateFieldName(name); err != nil {
		return tracker.FieldAssignment{}, err
	}
	return tracker.FieldAssignment{Spec: tracker.FieldSpec{Name: name, Type: typ, Kind: kind, Hidden: hidden}, Value: value}, nil
}

// issueFieldTarget is the resolved target of a field command.
type issueFieldTarget struct {
	trackerName string
	project     string
	// conn is the GitHub or GitLab connection (zero for Jira, which
	// resolves its own).
	conn config.ResolvedConnection
	// githubProject is the parsed --github-project, or nil.
	githubProject *forge.GitHubProjectRef
}

// prepareIssuesField validates the flags and resolves the tracker and
// project. authorizeTarget, when true, checks the project against
// allowed_targets before any client is built. parse validates the --field
// values; it runs before the tracker is resolved so a malformed flag never
// reaches the network.
func prepareIssuesField(cfg *issuesFieldConfig, authorizeTarget bool, parse func() error) (issueFieldTarget, error) {
	var t issueFieldTarget
	command := "get-fields"
	if authorizeTarget {
		command = "set-fields"
	}
	// The GitHub client is built from the connection named after the
	// tracker (see issuesFielder), so the URL is checked against its
	// base_url.
	if err := applyIssueFromURLFlags(issueURLOptions{
		command:       command,
		fullsendDir:   cfg.fullsendDir,
		reader:        cfg.testConfigReader,
		useConnection: true,
	}, cfg.fromURL, &cfg.trackerName, &cfg.project, &cfg.number); err != nil {
		return t, err
	}
	if cfg.number <= 0 {
		return t, fmt.Errorf("--number must be a positive integer, got %d", cfg.number)
	}
	if len(cfg.fields) == 0 && len(cfg.fieldFiles) == 0 {
		return t, fieldInvalid(fmt.Errorf("required flag missing: pass --field or, for Jira rich-text writes, --field-file: %w", tracker.ErrFieldInvalid))
	}
	if err := parse(); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return t, err
		}
		return t, fieldInvalid(err)
	}
	trackerName, err := resolveTracker(cfg.trackerName, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return t, err
	}
	if trackerName != trackerJira && trackerName != trackerGitHub && trackerName != trackerGitLab {
		return t, fieldsUnsupported(trackerName)
	}
	if cfg.githubProject != "" && trackerName != trackerGitHub {
		return t, fmt.Errorf("--github-project is only supported with --tracker github")
	}
	t.trackerName = trackerName
	t.project, err = resolveIssueProject(trackerName, cfg.project, cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return t, err
	}
	if trackerName == trackerJira {
		if authorizeTarget {
			if err := checkJiraIssueTarget(t.project, cfg.fullsendDir, cfg.testConfigReader); err != nil {
				return t, err
			}
		}
		return t, nil
	}

	if !validForgeProject(trackerName, t.project) {
		if trackerName == trackerGitLab {
			return t, fmt.Errorf("--project %q must be a full project path (group/project) for --tracker gitlab", t.project)
		}
		return t, fmt.Errorf("--project %q must be owner/repo for --tracker github", t.project)
	}
	if cfg.githubProject != "" {
		ref, err := parseGitHubProjectFlag(cfg.githubProject)
		if err != nil {
			return t, err
		}
		t.githubProject = &ref
	}
	ec, err := loadEntityConfig(cfg.fullsendDir, cfg.testConfigReader)
	if err != nil {
		return t, err
	}
	if t.conn, err = selectIssueConnection(ec, trackerName, ""); err != nil {
		return t, err
	}
	if authorizeTarget {
		if err := checkForgeFieldTarget(t, t.project); err != nil {
			return t, err
		}
	}
	return t, nil
}

// checkForgeFieldTarget authorizes a field change on an issue in project
// (a GitHub or GitLab project path) against the connection's
// allowed_targets.
func checkForgeFieldTarget(t issueFieldTarget, project string) error {
	if t.trackerName == trackerGitHub {
		return checkGitHubFieldTarget(t, project)
	}
	return checkForgeIssueTarget(t.trackerName, t.conn, project)
}

// parseGitHubProjectFlag parses a --github-project value, OWNER/NUMBER.
func parseGitHubProjectFlag(s string) (forge.GitHubProjectRef, error) {
	owner, num, ok := strings.Cut(s, "/")
	number, err := strconv.Atoi(num)
	if !ok || strings.TrimSpace(owner) != owner || owner == "" || strings.Contains(num, "/") || err != nil || number <= 0 {
		return forge.GitHubProjectRef{}, fmt.Errorf("--github-project %q must be OWNER/NUMBER, e.g. acme/3", s)
	}
	return forge.GitHubProjectRef{Owner: owner, Number: number}, nil
}

// checkGitHubFieldTarget authorizes a GitHub field change on an issue in
// repository repo: the repository must be allowed by the connection's
// allowed_targets, and the owner of the --github-project project, if any,
// must own repo or be listed in allowed_targets.orgs, because a project
// write changes the project's data.
func checkGitHubFieldTarget(t issueFieldTarget, repo string) error {
	if err := checkForgeIssueTarget(trackerGitHub, t.conn, repo); err != nil {
		return err
	}
	p := t.githubProject
	if p == nil {
		return nil
	}
	if owner, _, _ := strings.Cut(repo, "/"); strings.EqualFold(owner, p.Owner) {
		return nil
	}
	for _, org := range t.conn.AllowedTargets.Orgs {
		if strings.EqualFold(org, p.Owner) {
			return nil
		}
	}
	return issueTargetDenied("GitHub project %s/%d is not allowed for issues in %q: its owner must own the repository or be listed in %s.orgs",
		p.Owner, p.Number, repo, allowedTargetsSetting(trackerGitHub, t.conn))
}

// issuesFielder returns the configured tracker client as a Fielder.
func issuesFielder(cfg *issuesFieldConfig, t issueFieldTarget) (tracker.Fielder, error) {
	tc := cfg.testClient
	if tc == nil {
		var err error
		switch t.trackerName {
		case trackerGitHub:
			tc, err = newForgeTrackerClient(t.trackerName, cfg.token, t.conn.BaseURL)
		case trackerGitLab:
			tc, err = newGitLabFieldTrackerClient(cfg.token, t.conn.BaseURL)
		default:
			tc, err = newConfiguredTrackerClient(t.trackerName, cfg.token, cfg.fullsendDir, cfg.testConfigReader)
		}
		if err != nil {
			return nil, err
		}
	}
	if t.githubProject != nil {
		fc, ok := tc.(*tracker.ForgeClient)
		if !ok {
			return nil, fieldsUnsupported(t.trackerName)
		}
		tc = fc.WithGitHubProject(*t.githubProject)
	}
	fielder, ok := tc.(tracker.Fielder)
	if !ok {
		return nil, fieldsUnsupported(t.trackerName)
	}
	return fielder, nil
}

// newGitLabFieldTrackerClient builds the GitLab tracker client with field
// support. The token and instance URL are resolved as for the other GitLab
// issues commands.
func newGitLabFieldTrackerClient(token, baseURL string) (tracker.Client, error) {
	glToken, err := resolveGitLabTrackerToken(token)
	if err != nil {
		return nil, err
	}
	fc, err := newForgeClient(trackerGitLab, glToken, baseURL)
	if err != nil {
		return nil, err
	}
	return tracker.NewGitLabFieldClient(fc), nil
}

func runIssuesGetFields(ctx context.Context, cfg *issuesFieldConfig) error {
	var specs []tracker.FieldSpec
	t, err := prepareIssuesField(cfg, false, func() error {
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
	fielder, err := issuesFielder(cfg, t)
	if err != nil {
		return err
	}
	ref := issueRef(t.trackerName, t.project, cfg.number)
	values, err := fielder.GetIssueFields(ctx, t.project, cfg.number, specs)
	if err != nil {
		return issueFieldFailure("get", ref, t.trackerName, err)
	}
	return writeIssueFields(cfg.testWriter, values, false)
}

func runIssuesSetFields(ctx context.Context, cfg *issuesFieldConfig) error {
	var assignments []tracker.FieldAssignment
	var documents map[string]json.RawMessage
	t, err := prepareIssuesField(cfg, true, func() error {
		if len(cfg.fieldFiles) > 0 {
			if cfg.hidden || len(cfg.fields) > 0 {
				return fmt.Errorf("--field-file cannot be combined with --field or --hidden: %w", tracker.ErrFieldInvalid)
			}
			var err error
			documents, err = readIssueFieldFiles(ctx, cfg.fieldFiles)
			return err
		}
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
	if documents != nil && t.trackerName != trackerJira {
		return &issueOperationUnsupportedError{msg: "--field-file is only supported on Jira"}
	}
	fielder, err := issuesFielder(cfg, t)
	if err != nil {
		return err
	}
	ref := issueRef(t.trackerName, t.project, cfg.number)
	// The issue's current project (Jira, GitLab) or repository (GitHub) is
	// authorized from the read the change is resolved from, so a move,
	// rename, or transfer between two reads cannot bypass allowed_targets.
	authorize := func(issueProject string) error {
		if issueProject == "" {
			what := "project"
			if t.trackerName == trackerGitHub {
				what = "repository"
			}
			return issueTargetDenied("%s issue %s did not report its %s, so it cannot be checked against allowed_targets",
				trackerDisplayName(t.trackerName), ref, what)
		}
		if t.trackerName == trackerJira {
			return checkJiraIssueTarget(issueProject, cfg.fullsendDir, cfg.testConfigReader)
		}
		return checkForgeFieldTarget(t, issueProject)
	}
	if documents != nil {
		client, ok := fielder.(*tracker.JiraClient)
		if !ok {
			return &issueOperationUnsupportedError{msg: "--field-file requires a Jira client with rich-text field support"}
		}
		if err := client.SetIssueRichTextFields(ctx, t.project, cfg.number, documents, authorize); err != nil {
			return issueFieldFailure("set", ref, t.trackerName, err)
		}
		w := cfg.testWriter
		if w == nil {
			w = os.Stdout
		}
		_, err := fmt.Fprintln(w, `{"updated":true}`)
		return err
	}
	values, err := fielder.SetIssueFields(ctx, t.project, cfg.number, assignments, authorize)
	if err != nil {
		return issueFieldFailure("set", ref, t.trackerName, err)
	}
	return writeIssueFields(cfg.testWriter, values, true)
}

func readIssueFieldFiles(ctx context.Context, args []string) (map[string]json.RawMessage, error) {
	const maxADFBytes = 1 << 20
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	docs := make(map[string]json.RawMessage, len(args))
	for _, arg := range args {
		id, path, ok := strings.Cut(arg, "=")
		if !ok || id == "" || path == "" || docs[id] != nil {
			return nil, fmt.Errorf("each --field-file must supply a distinct FIELD_ID=PATH: %w", tracker.ErrFieldInvalid)
		}
		data, err := readIssueFieldInput(ctx, path, maxADFBytes+1)
		if stop := ctx.Err(); stop != nil {
			return nil, fmt.Errorf("reading --field-file input: %w", stop)
		}
		if err != nil {
			return nil, fmt.Errorf("cannot read --field-file input (expected a regular file or, on Unix, a pipe): %w", tracker.ErrFieldInvalid)
		}
		if len(data) > maxADFBytes {
			return nil, fmt.Errorf("--field-file input exceeds 1 MiB: %w", tracker.ErrFieldInvalid)
		}
		docs[id] = data
	}
	return docs, nil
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
		return &issueOperationUnsupportedError{msg: fmt.Sprintf("%s fields on %s: %v", verb, ref, err)}
	case tracker.IsFieldUndefined(err):
		return &issueFieldError{msg: fmt.Sprintf("%s fields on %s: %v", verb, ref, err), code: FieldUndefinedExitCode, err: err}
	case tracker.IsFieldInvalid(err):
		return &issueFieldError{msg: fmt.Sprintf("%s fields on %s: %v", verb, ref, err), code: FieldInvalidExitCode, err: err}
	case forge.IsForbidden(err):
		return &issueTargetDeniedError{
			msg: fmt.Sprintf("%s refused to %s fields on %s: %v", trackerDisplayName(trackerName), verb, ref, err),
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
