package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// Semantic lifecycle states accepted by TransitionOptions.State.
const (
	// StateStarted moves a Jira issue to its in-progress status
	// (category "indeterminate"). Jira only.
	StateStarted = "started"
	// StateClosed closes an issue: a Jira transition to a status in category
	// "done", or a GitHub/GitLab close.
	StateClosed = "closed"
)

// stateCategories maps each semantic state to the Jira status category that
// satisfies it.
var stateCategories = map[string]string{
	StateStarted: "indeterminate",
	StateClosed:  "done",
}

// preferredStatuses ranks Jira's default status names for a semantic state.
// They break ties when more than one available transition reaches the
// state's category.
var preferredStatuses = map[string][]string{
	StateStarted: {"In Progress"},
	StateClosed:  {"Done", "Closed", "Resolved"},
}

// Close reasons accepted by TransitionOptions.CloseReason. They apply only
// to State "closed" on GitHub.
const (
	CloseReasonCompleted  = "completed"
	CloseReasonNotPlanned = "not-planned"
	CloseReasonDuplicate  = "duplicate"
)

// closeReasons maps each accepted close reason to GitHub's state_reason.
var closeReasons = map[string]string{
	CloseReasonCompleted:  forge.IssueCloseReasonCompleted,
	CloseReasonNotPlanned: forge.IssueCloseReasonNotPlanned,
	CloseReasonDuplicate:  forge.IssueCloseReasonDuplicate,
}

// TransitionOptions selects exactly one semantic State ("started" or
// "closed"), exact Jira transition Name, or exact Jira target Status.
// Resolution is an optional Jira resolution ID/name; Comment explains the
// action in Markdown. AllowedIssueTypes is a Jira-only allowlist
// of issue type names or IDs. CloseReason is an optional GitHub close
// reason (completed, not-planned or duplicate) for State "closed".
type TransitionOptions struct {
	State             string
	Name              string
	Status            string
	Resolution        string
	CloseReason       string
	AllowedIssueTypes []string
	Comment           Body
}

// Validate rejects conflicting or missing selectors before any write.
func (o TransitionOptions) Validate() error {
	selectors := 0
	for _, value := range []string{o.State, o.Name, o.Status} {
		if value != "" {
			selectors++
		}
	}
	if selectors != 1 {
		return fmt.Errorf("specify exactly one lifecycle state, transition name, or target status")
	}
	if o.State != "" && stateCategories[o.State] == "" {
		return fmt.Errorf("unsupported lifecycle state %q: use started or closed", o.State)
	}
	if o.State == StateStarted && o.Resolution != "" {
		return fmt.Errorf("a resolution cannot be applied with lifecycle state %q", o.State)
	}
	if o.CloseReason != "" {
		if o.State != StateClosed {
			return fmt.Errorf("a close reason requires lifecycle state %q", StateClosed)
		}
		if closeReasons[o.CloseReason] == "" {
			return fmt.Errorf("unsupported close reason %q: use %s, %s or %s", o.CloseReason, CloseReasonCompleted, CloseReasonNotPlanned, CloseReasonDuplicate)
		}
	}
	return nil
}

// TransitionResult describes a successful action. Changed=false means the
// semantic lifecycle state was already satisfied; any requested comment is
// still posted. Named transitions are explicit actions, including self-transitions.
//
// Skipped=true means nothing was written, not even the comment. Reason explains
// the skip. Ambiguous=true marks the skip where more than one available
// transition fits State and none is singled out by Jira's default status names;
// Candidates lists those transitions. The command reports an ambiguous skip as a
// failure, since it could not choose, while other skips stay successful.
//
// IssueType and HierarchyLevel report the kind of Jira issue the command acted
// on when a semantic State read it. A moving run builds them after the
// transition is applied, so they do not let a caller prevent a move.
type TransitionResult struct {
	Changed        bool
	Transition     string
	Status         string
	Skipped        bool
	Ambiguous      bool
	Reason         string
	Candidates     []TransitionCandidate
	IssueType      string
	HierarchyLevel *int
}

// TransitionCandidate is one available Jira transition that fit a semantic
// state in a skipped result.
type TransitionCandidate struct {
	Transition string
	Status     string
}

// Transitioner is the optional tracker capability for workflow changes. Callers
// authorize the target before invoking it. Implementations do not retry uncertain
// writes; an error can mean the action succeeded but its response was lost.
type Transitioner interface {
	TransitionIssue(ctx context.Context, project string, number int, opts TransitionOptions) (*TransitionResult, error)
}

var _ Transitioner = (*ForgeClient)(nil)
var _ Transitioner = (*JiraClient)(nil)

// TransitionChecker is the optional capability to reject transition options
// the tracker does not support without sending any request. TransitionIssue
// applies the same check, so callers that read the issue before
// transitioning it can use CheckTransition to fail before that read.
type TransitionChecker interface {
	CheckTransition(opts TransitionOptions) error
}

var _ TransitionChecker = (*ForgeClient)(nil)
var _ TransitionChecker = (*JiraClient)(nil)

// CheckTransition rejects options a forge cannot apply: only State "closed"
// is portable, and a CloseReason needs a forge with close reasons (GitHub).
// It sends no request.
func (c *ForgeClient) CheckTransition(opts TransitionOptions) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	if len(opts.AllowedIssueTypes) > 0 {
		return fmt.Errorf("--if-issue-type: %w (Jira only)", ErrNotSupported)
	}
	if opts.State == StateStarted {
		return fmt.Errorf("lifecycle state %q: %w (Jira only)", opts.State, ErrNotSupported)
	}
	if opts.State != StateClosed || opts.Resolution != "" {
		return fmt.Errorf("named transitions, target statuses and resolutions: %w (Jira only)", ErrNotSupported)
	}
	if opts.CloseReason != "" {
		if _, ok := c.forge.(forge.IssueCloseReasoner); !ok {
			return fmt.Errorf("close reasons: %w (GitHub only)", ErrNotSupported)
		}
	}
	return nil
}

// TransitionIssue delegates portable closure to the forge. The optional comment
// is a second request; its failure explicitly reports the completed transition.
// A CloseReason needs a forge with close reasons (GitHub); on any other forge
// it fails before any request. An issue that is already closed is not
// written, so its existing close reason is kept.
func (c *ForgeClient) TransitionIssue(ctx context.Context, project string, number int, opts TransitionOptions) (*TransitionResult, error) {
	if err := c.CheckTransition(opts); err != nil {
		return nil, err
	}
	var reasoner forge.IssueCloseReasoner
	if opts.CloseReason != "" {
		reasoner = c.forge.(forge.IssueCloseReasoner)
	}
	owner, repo, err := splitProject(project)
	if err != nil {
		return nil, err
	}
	issue, err := c.forge.GetIssue(ctx, owner, repo, number)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	if issue.IsPullRequest {
		return nil, fmt.Errorf("%s#%d is a pull request, not an issue; refusing to transition it", project, number)
	}
	changed := !strings.EqualFold(issue.State, "closed")
	if changed {
		if reasoner != nil {
			err = reasoner.CloseIssueWithReason(ctx, owner, repo, number, closeReasons[opts.CloseReason])
		} else {
			err = c.forge.CloseIssue(ctx, owner, repo, number)
		}
		if err != nil {
			return nil, wrapNotFound(err)
		}
	}
	if opts.Comment != "" {
		if _, err := c.CreateComment(ctx, project, number, opts.Comment); err != nil {
			return nil, fmt.Errorf("issue is closed, but posting the comment failed; do not blindly repeat the command: %w", err)
		}
	}
	return &TransitionResult{Changed: changed, Status: "closed"}, nil
}

type jiraTransitions interface {
	ListTransitions(ctx context.Context, issueIDOrKey string) ([]jira.Transition, error)
	ApplyTransition(ctx context.Context, issueIDOrKey string, tr jira.Transition, fields map[string]any, comment string) error
}

// jiraResolutions is the optional lookup of the site default resolution,
// used when a semantic close requires a resolution and none was passed.
type jiraResolutions interface {
	DefaultResolution(ctx context.Context) (*jira.Resolution, error)
}

var _ jiraTransitions = (*jira.LiveClient)(nil)
var _ jiraResolutions = (*jira.LiveClient)(nil)

// CheckTransition rejects options Jira cannot apply: close reasons are
// GitHub only. It sends no request.
func (c *JiraClient) CheckTransition(opts TransitionOptions) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	if opts.CloseReason != "" {
		return fmt.Errorf("close reasons: %w (GitHub only; use --resolution on Jira)", ErrNotSupported)
	}
	return nil
}

// TransitionIssue resolves a unique currently available Jira action. Workflow
// permissions and source-state restrictions stay in Jira, not in agent config.
// A semantic State selects by status category, so no status names are needed.
func (c *JiraClient) TransitionIssue(ctx context.Context, project string, number int, opts TransitionOptions) (*TransitionResult, error) {
	if err := c.CheckTransition(opts); err != nil {
		return nil, err
	}
	api, ok := c.jira.(jiraTransitions)
	if !ok {
		return nil, ErrNotSupported
	}
	key := issueKey(project, number)
	var issueType string
	var hierarchyLevel *int
	if opts.State != "" || len(opts.AllowedIssueTypes) > 0 {
		issue, err := c.jira.GetIssue(ctx, key)
		if err != nil {
			return nil, wrapNotFound(err)
		}
		if it := issue.Fields.IssueType; it != nil {
			issueType, hierarchyLevel = it.Name, it.HierarchyLevel
		}
		if len(opts.AllowedIssueTypes) > 0 && !matchesIssueType(issue.Fields.IssueType, opts.AllowedIssueTypes) {
			return &TransitionResult{
				Skipped: true, Reason: "Jira issue type does not match --if-issue-type",
				Status: issue.Fields.Status.Name, IssueType: issueType, HierarchyLevel: hierarchyLevel,
			}, nil
		}
		// A start is satisfied by an in-progress or done issue, so a re-run is
		// safe and a start never reopens a closed issue.
		category := issue.Fields.Status.StatusCategory.Key
		if (opts.State != "" && category == "done") || (opts.State == StateStarted && category == "indeterminate") {
			if opts.Resolution != "" {
				return nil, fmt.Errorf("issue %q is already closed; applying a resolution requires an explicit transition name or target status", key)
			}
			if opts.Comment != "" {
				if _, err := c.CreateComment(ctx, project, number, opts.Comment); err != nil {
					return nil, fmt.Errorf("issue already %s, but posting the comment failed: %w", opts.State, err)
				}
			}
			return &TransitionResult{Status: issue.Fields.Status.Name, IssueType: issueType, HierarchyLevel: hierarchyLevel}, nil
		}
	}
	transitions, err := api.ListTransitions(ctx, key)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	var matches []jira.Transition
	for _, tr := range transitions {
		if (opts.Name != "" && tr.Name == opts.Name) || (opts.Status != "" && tr.To.Name == opts.Status) || (opts.State != "" && tr.To.StatusCategory.Key == stateCategories[opts.State]) {
			matches = append(matches, tr)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no matching Jira transition available on %q; check workflow and Transition Issues permission", key)
	}
	if len(matches) != 1 {
		if opts.State == "" {
			return nil, fmt.Errorf("ambiguous Jira transition on %q (%d matches); choose a unique transition name", key, len(matches))
		}
		preferred, ok := preferDefaultStatus(matches, preferredStatuses[opts.State])
		if !ok {
			candidates := make([]TransitionCandidate, len(matches))
			for i, tr := range matches {
				candidates[i] = TransitionCandidate{Transition: tr.Name, Status: tr.To.Name}
			}
			return &TransitionResult{
				Skipped:        true,
				Ambiguous:      true,
				Reason:         fmt.Sprintf("%d Jira transitions on %q fit lifecycle state %q and none reaches a unique default status (%s); choose one with --transition or --status", len(matches), key, opts.State, strings.Join(preferredStatuses[opts.State], ", ")),
				Candidates:     candidates,
				IssueType:      issueType,
				HierarchyLevel: hierarchyLevel,
			}, nil
		}
		matches = []jira.Transition{preferred}
	}
	tr := matches[0]
	if tr.ID == "" {
		return nil, fmt.Errorf("Jira transition %q has no ID", tr.Name)
	}
	var siteDefault func() (string, error)
	if resolutions, ok := c.jira.(jiraResolutions); ok && opts.State == StateClosed {
		siteDefault = func() (string, error) {
			r, err := resolutions.DefaultResolution(ctx)
			if err != nil || r == nil {
				return "", err
			}
			return r.ID, nil
		}
	}
	fields, err := transitionFields(tr, opts.Resolution, opts.Comment, siteDefault)
	if err != nil {
		return nil, err
	}
	if err := api.ApplyTransition(ctx, key, tr, fields, string(opts.Comment)); err != nil {
		return nil, wrapNotFound(err)
	}
	return &TransitionResult{Changed: true, Transition: tr.Name, Status: tr.To.Name, IssueType: issueType, HierarchyLevel: hierarchyLevel}, nil
}

// preferDefaultStatus returns the one transition whose target status has the
// highest-ranked default name. A name that several transitions reach is still
// ambiguous, so it reports false rather than trying a lower-ranked name.
func preferDefaultStatus(matches []jira.Transition, ranked []string) (jira.Transition, bool) {
	for _, name := range ranked {
		var found []jira.Transition
		for _, tr := range matches {
			if strings.EqualFold(tr.To.Name, name) {
				found = append(found, tr)
			}
		}
		if len(found) == 1 {
			return found[0], true
		}
		if len(found) > 1 {
			return jira.Transition{}, false
		}
	}
	return jira.Transition{}, false
}

// transitionFields builds the transition request fields. siteDefault, when
// non-nil, returns the site default resolution ID (empty when none) and is
// consulted only when a required resolution has no single allowed value.
func transitionFields(tr jira.Transition, resolution string, comment Body, siteDefault func() (string, error)) (map[string]any, error) {
	fields := make(map[string]any)
	if resolution != "" {
		field, ok := tr.Fields["resolution"]
		if !ok {
			return nil, fmt.Errorf("transition %q does not accept a resolution", tr.Name)
		}
		var matches []map[string]string
		for _, raw := range field.AllowedValues {
			var value struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &value) == nil && (value.ID == resolution || value.Name == resolution) && value.ID != "" {
				matches = append(matches, map[string]string{"id": value.ID})
			}
		}
		if len(matches) != 1 {
			return nil, fmt.Errorf("resolution %q must match one allowed ID or name for transition %q", resolution, tr.Name)
		}
		fields["resolution"] = matches[0]
	}
	if field, ok := tr.Fields["resolution"]; ok && field.Required && !field.HasDefaultValue && resolution == "" {
		id, err := automaticResolution(tr.Name, field, siteDefault)
		if err != nil {
			return nil, err
		}
		fields["resolution"] = map[string]string{"id": id}
	}
	if field := tr.Fields["comment"]; field.Required && !field.HasDefaultValue && comment == "" {
		return nil, fmt.Errorf("transition %q requires a comment", tr.Name)
	}
	// Other required fields may already be populated on the issue. Leave
	// them unchanged and let Jira validate the transition against its current
	// values and workflow rules, rather than rejecting metadata alone.
	return fields, nil
}

// automaticResolution selects only an unambiguous value, never a guessed
// resolution or the first usable entry in a malformed list: the single
// allowed value, or else the site default when the transition allows it.
func automaticResolution(transition string, field jira.TransitionField, siteDefault func() (string, error)) (string, error) {
	var value struct {
		ID string `json:"id"`
	}
	if len(field.AllowedValues) == 1 && json.Unmarshal(field.AllowedValues[0], &value) == nil && strings.TrimSpace(value.ID) != "" {
		return value.ID, nil
	}
	if siteDefault != nil {
		id, err := siteDefault()
		if err != nil {
			return "", fmt.Errorf("transition %q requires a resolution and looking up the site default failed: %w", transition, err)
		}
		for _, raw := range field.AllowedValues {
			var allowed struct {
				ID string `json:"id"`
			}
			if id != "" && json.Unmarshal(raw, &allowed) == nil && allowed.ID == id {
				return id, nil
			}
		}
	}
	return "", fmt.Errorf("transition %q requires a resolution (an allowed resolution ID or name)", transition)
}

// matchesIssueType reports whether a known Jira issue type has a name or ID in the allowlist.
func matchesIssueType(issueType *jira.IssueType, allowlist []string) bool {
	if issueType == nil {
		return false
	}
	for _, entry := range allowlist {
		if entry == issueType.Name || entry == issueType.ID {
			return true
		}
	}
	return false
}
