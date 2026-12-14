package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// FieldType is the type a field's value is read and written as. The
// underlying tracker may store it differently (e.g. a Jira single select
// is read and written as a FieldString option value).
type FieldType string

// The field types of the shared field contract.
const (
	FieldString FieldType = "string"
	FieldNumber FieldType = "number"
	FieldDate   FieldType = "date"
)

// FieldTypes lists the valid FieldType values, in documentation order.
var FieldTypes = []FieldType{FieldString, FieldNumber, FieldDate}

// FieldDateLayout is the layout of a FieldDate value (an ISO 8601
// calendar date).
const FieldDateLayout = "2006-01-02"

// ParseFieldType parses a --type value. The empty string is returned as
// is, meaning "not specified".
func ParseFieldType(s string) (FieldType, error) {
	if s == "" {
		return "", nil
	}
	for _, t := range FieldTypes {
		if string(t) == s {
			return t, nil
		}
	}
	return "", fmt.Errorf("invalid field type %q: expected string, number, or date: %w", s, ErrFieldInvalid)
}

// FieldKind is an optional constraint on the kind of tracker field a
// FieldSpec names, beyond the type its value is read and written as. For
// example, a single select and a text field are both read and written as
// FieldString; FieldKindSelect requires the single select.
type FieldKind string

// The field kinds a FieldSpec can require.
const (
	// FieldKindSelect requires a single-select field (a Jira "option"
	// field, a GitHub single-select field, or a GitLab single-select
	// custom field). Its value is the option's value, a FieldString.
	FieldKindSelect FieldKind = "select"
)

// FieldKinds lists the valid FieldKind values.
var FieldKinds = []FieldKind{FieldKindSelect}

// label describes the kind in messages.
func (k FieldKind) label() string {
	if k == FieldKindSelect {
		return "single select"
	}
	return string(k)
}

// ParseFieldTypeKind parses a field type with an optional kind
// constraint, TYPE or TYPE/KIND (e.g. "string/select"). The type is parsed
// as by ParseFieldType; the kind must be one of FieldKinds and requires a
// type that can hold it.
func ParseFieldTypeKind(s string) (FieldType, FieldKind, error) {
	t, k, hasKind := strings.Cut(s, "/")
	typ, err := ParseFieldType(t)
	if err != nil {
		return "", "", err
	}
	if !hasKind {
		return typ, "", nil
	}
	var kind FieldKind
	for _, fk := range FieldKinds {
		if string(fk) == k {
			kind = fk
		}
	}
	if kind == "" {
		return "", "", fmt.Errorf("invalid field kind %q in %q: expected select: %w", k, s, ErrFieldInvalid)
	}
	if err := checkFieldKind(typ, kind); err != nil {
		return "", "", err
	}
	return typ, kind, nil
}

// checkFieldKind checks that a field of type typ can have kind: a single
// select holds a FieldString.
func checkFieldKind(typ FieldType, kind FieldKind) error {
	switch kind {
	case "":
		return nil
	case FieldKindSelect:
		if typ != FieldString {
			return fmt.Errorf("field kind %q requires type string, not %q: %w", kind, typ, ErrFieldInvalid)
		}
		return nil
	}
	return fmt.Errorf("invalid field kind %q: expected select: %w", kind, ErrFieldInvalid)
}

// fieldConstraintLabel describes, in messages, what a field must be to
// match type typ and kind (e.g. "holds a number", "is a single select").
func fieldConstraintLabel(typ FieldType, kind FieldKind) string {
	if kind != "" {
		return "is a " + kind.label()
	}
	return "holds a " + string(typ)
}

// Field storage kinds reported in FieldValue.Storage. They name where a
// field is stored, so a caller can tell which storage served it; one is
// never silently substituted for another.
const (
	// StorageJiraField is a Jira issue field: a native field or a custom
	// field defined by a Jira administrator.
	StorageJiraField = "jira-field"
	// StorageJiraEntityProperty is a Jira issue entity property, which is
	// not shown in the Jira UI.
	StorageJiraEntityProperty = "jira-entity-property"
	// StorageGitHubIssueField is a native GitHub issue field, defined for
	// the repository's organization by an organization administrator.
	StorageGitHubIssueField = "github-issue-field"
	// StorageGitHubProjectField is a field of a GitHub Project (v2),
	// defined by a project administrator, on the issue's project item.
	StorageGitHubProjectField = "github-project-field"
	// StorageGitHubIssueBody is fullsend's hidden block in a GitHub issue
	// body, an HTML comment the rendered issue does not show.
	StorageGitHubIssueBody = "github-issue-body"
	// StorageGitLabCustomField is a GitLab work item custom field, defined
	// for the top-level group by a group owner.
	StorageGitLabCustomField = "gitlab-custom-field"
	// StorageGitLabIssueDescription is fullsend's hidden block in a GitLab
	// issue description, an HTML comment the rendered issue does not show.
	StorageGitLabIssueDescription = "gitlab-issue-description"
)

// ErrFieldUndefined indicates the field must be defined by a tracker
// administrator before it can be read or written (e.g. a Jira custom
// field that does not exist, or is not on the issue's edit screen, or a
// GitHub issue field or project field, or a GitLab custom field that does
// not exist or is not enabled for issues).
var ErrFieldUndefined = errors.New("field is not defined")

// IsFieldUndefined reports whether err satisfies ErrFieldUndefined.
func IsFieldUndefined(err error) bool { return errors.Is(err, ErrFieldUndefined) }

// ErrFieldInvalid indicates a validation failure: a malformed value, a
// value the field does not allow (e.g. an unknown select option), a type
// the field cannot hold, or a name matching several fields.
var ErrFieldInvalid = errors.New("invalid field value")

// IsFieldInvalid reports whether err satisfies ErrFieldInvalid.
func IsFieldInvalid(err error) bool { return errors.Is(err, ErrFieldInvalid) }

// PartialFieldsError is returned by SetIssueFields when an update failed
// after at least one field was already written, so the change is partly
// applied. It names the fields written and the field that failed, and
// wraps the cause, so errors.Is and the Is* helpers see the cause (for
// example IsFieldInvalid). A call that fails before any write returns the
// plain cause instead.
type PartialFieldsError struct {
	// Applied names the fields written before the failure, in order.
	Applied []string
	// Failed names the field whose write failed.
	Failed string
	// Err is the underlying cause.
	Err error
}

func (e *PartialFieldsError) Error() string {
	quoted := make([]string, len(e.Applied))
	for i, name := range e.Applied {
		quoted[i] = fmt.Sprintf("%q", name)
	}
	return fmt.Sprintf("partially applied: field(s) %s written, then field %q failed: %v", strings.Join(quoted, ", "), e.Failed, e.Err)
}

func (e *PartialFieldsError) Unwrap() error { return e.Err }

// IsPartialFields reports whether err is a PartialFieldsError.
func IsPartialFields(err error) bool {
	var p *PartialFieldsError
	return errors.As(err, &p)
}

// FieldSpec identifies a field of an issue.
type FieldSpec struct {
	// Name is the field's name. For a visible field it is the tracker's
	// display name (a Jira field ID such as "customfield_10875" is also
	// accepted); for a hidden field it is the key fullsend stores it under.
	Name string
	// Type is the type the value is read or written as. It is required to
	// set a field. To get a field, an empty Type uses the type the tracker
	// defines for a visible field, or the type a hidden value was stored as.
	Type FieldType
	// Kind, when not empty, requires the visible field to be of that kind
	// (e.g. FieldKindSelect, a single select, which needs Type
	// FieldString). On Jira it also picks among custom fields sharing a
	// name. A field named by ID must still be of the kind. Hidden fields
	// have no kind.
	Kind FieldKind
	// Hidden selects fullsend-managed storage not shown in the tracker UI,
	// rather than the tracker's visible fields. Hidden fields need no
	// administrator definition.
	Hidden bool
}

// FieldValue is the result of reading or writing a field.
type FieldValue struct {
	Name   string
	Type   FieldType
	Hidden bool
	// Storage is where the field is stored (one of the Storage* constants).
	Storage string
	// FieldID is the tracker's identifier of the field (e.g. Jira's
	// "customfield_10875", or the entity property key of a hidden field).
	FieldID string
	// Value is the field's value: a string for FieldString and FieldDate,
	// a float64 for FieldNumber, or nil when the field has no value (or
	// the stored value is invalid, see Valid).
	Value any
	// Valid is false when the stored value cannot be represented as Type,
	// e.g. a select option that is no longer allowed or a hidden value
	// stored with another type. Value is then nil and Reason explains why.
	Valid  bool
	Reason string
	// Changed reports, for a set, whether an update was sent. A value
	// equal to the current one is not written again.
	Changed bool
}

// FieldAssignment is a value to write to a field: Value is text, parsed
// as Spec.Type (see ParseFieldValue).
type FieldAssignment struct {
	Spec  FieldSpec
	Value string
}

// Fielder is an optional capability for reading and writing typed fields
// of an issue, several fields per call. JiraClient implements it, and so
// does a ForgeClient over a GitHub forge client (see
// ForgeClient.WithGitHubProject), and GitLabFieldClient.
// Consumers should type-assert their tracker.Client to Fielder and report
// ErrNotSupported when the tracker does not implement it, never a
// successful no-op.
//
// All the fields of one call are either hidden or visible (FieldSpec.Hidden
// must agree), so one call uses one kind of storage. A call names at least
// one field and names no field twice. Results are returned in the order of
// the request.
//
// The implementation resolves each field (ID, name, type, and the
// tracker's value encoding) itself, inside the operation, so a caller
// needs no separate field listing. A field that must be defined by an
// administrator but is not yields an error satisfying IsFieldUndefined;
// a validation failure (including a field that is not of the
// FieldSpec.Kind required) yields one satisfying IsFieldInvalid. Either
// one fails the whole call and names the field.
//
// SetIssueFields changes only the named fields and is idempotent: a value
// equal to the current one is not written again. Every value is validated
// before the first update is sent. Jira visible fields, GitHub issue
// fields, GitHub hidden fields, GitLab visible fields, and GitLab hidden
// fields are written in one request, so they are never partially applied.
// Jira hidden fields and GitHub project fields are stored one by one, so
// an update that fails midway leaves the earlier ones written, and the
// error is a *PartialFieldsError naming the fields written and the one
// that failed.
//
// Authorizing the issue's project against the caller's allowlist is the
// caller's job. SetIssueFields calls a non-nil authorize with the project
// reported by the read the change is resolved from, before any update:
// the Jira project key, the GitHub "owner/repo" the issue lives in now, or
// the GitLab project path ("" when the tracker did not report it).
type Fielder interface {
	// GetIssueFields reads the fields specs name from the issue (project,
	// number).
	GetIssueFields(ctx context.Context, project string, number int, specs []FieldSpec) ([]*FieldValue, error)
	// SetIssueFields sets the fields on the issue (project, number).
	SetIssueFields(ctx context.Context, project string, number int, assignments []FieldAssignment, authorize ProjectAuthorizer) ([]*FieldValue, error)
}

// checkFieldSpecs validates the specs of one Fielder call: at least one,
// each with a valid name and kind, none repeated, and all hidden or all
// visible. It returns whether the fields are hidden.
func checkFieldSpecs(specs []FieldSpec) (hidden bool, err error) {
	if len(specs) == 0 {
		return false, fmt.Errorf("at least one field is required: %w", ErrFieldInvalid)
	}
	hidden = specs[0].Hidden
	seen := map[string]bool{}
	for _, spec := range specs {
		if err := ValidateFieldName(spec.Name); err != nil {
			return false, err
		}
		if spec.Hidden != hidden {
			return false, fmt.Errorf("fields of one call must be all hidden or all visible; field %q differs from field %q: %w", spec.Name, specs[0].Name, ErrFieldInvalid)
		}
		if spec.Kind != "" {
			if spec.Hidden {
				return false, fmt.Errorf("field %q: a hidden field cannot require a field kind (%s): %w", spec.Name, spec.Kind, ErrFieldInvalid)
			}
			if err := checkFieldKind(spec.Type, spec.Kind); err != nil {
				return false, fmt.Errorf("field %q: %w", spec.Name, err)
			}
		}
		if seen[spec.Name] {
			return false, fmt.Errorf("field %q is named more than once: %w", spec.Name, ErrFieldInvalid)
		}
		seen[spec.Name] = true
	}
	return hidden, nil
}

// ValidateFieldName checks a field name: it must be non-empty, at most
// 200 characters, and free of control characters.
func ValidateFieldName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("field name must not be empty: %w", ErrFieldInvalid)
	}
	if len(name) > 200 {
		return fmt.Errorf("field name is longer than 200 characters: %w", ErrFieldInvalid)
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("field name %q contains control characters: %w", name, ErrFieldInvalid)
	}
	return nil
}

// ParseFieldValue parses a value given as text into the Go value of
// type t: a finite float64 for FieldNumber, a YYYY-MM-DD string for
// FieldDate, and the text unchanged for FieldString.
func ParseFieldValue(t FieldType, value string) (any, error) {
	switch t {
	case FieldString:
		return value, nil
	case FieldNumber:
		n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
			return nil, fmt.Errorf("value %q is not a finite number: %w", value, ErrFieldInvalid)
		}
		return n, nil
	case FieldDate:
		d := strings.TrimSpace(value)
		if _, err := time.Parse(FieldDateLayout, d); err != nil {
			return nil, fmt.Errorf("value %q is not a date in YYYY-MM-DD form: %w", value, ErrFieldInvalid)
		}
		return d, nil
	default:
		return nil, fmt.Errorf("field type %q is not one of string, number, or date: %w", t, ErrFieldInvalid)
	}
}

// hiddenFieldValue is the JSON shape a hidden field is stored in, on Jira
// and in the hidden block of a GitHub issue body. Jira entity property
// values must be JSON objects for search indexing, and recording the type
// lets a read detect a value stored as another type.
type hiddenFieldValue struct {
	Type  FieldType       `json:"type"`
	Value json.RawMessage `json:"value"`
}

// decodeHiddenFieldValue decodes a stored hidden field into its type and
// value, checking the value matches the type.
func decodeHiddenFieldValue(raw json.RawMessage) (FieldType, any, error) {
	var stored hiddenFieldValue
	if err := json.Unmarshal(raw, &stored); err != nil {
		return "", nil, fmt.Errorf("stored value is not a fullsend field")
	}
	if _, err := ParseFieldType(string(stored.Type)); err != nil || stored.Type == "" {
		return "", nil, fmt.Errorf("stored value has unknown type %q", stored.Type)
	}
	if len(stored.Value) == 0 || string(stored.Value) == "null" {
		return stored.Type, nil, nil
	}
	if stored.Type == FieldNumber {
		var n float64
		if err := json.Unmarshal(stored.Value, &n); err != nil {
			return "", nil, fmt.Errorf("stored value %s is not a number", stored.Value)
		}
		return stored.Type, n, nil
	}
	var str string
	if err := json.Unmarshal(stored.Value, &str); err != nil {
		return "", nil, fmt.Errorf("stored value %s is not a string", stored.Value)
	}
	if stored.Type == FieldDate {
		if _, err := ParseFieldValue(FieldDate, str); err != nil {
			return "", nil, fmt.Errorf("stored value %q is not a date", str)
		}
	}
	return stored.Type, str, nil
}
