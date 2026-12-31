package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// JiraClient defines the Jira API surface the poller requires.
// Implemented by jira.LiveClient; mocked in tests.
type JiraClient interface {
	// SearchIssues executes a JQL search and returns up to limit matching
	// issues, stopping pagination once that many results are collected.
	// A limit <= 0 returns all matching issues (bounded by the
	// implementation's own pagination cap; a search cut short by that cap
	// returns the issues read so far with jira.ErrSearchTruncated). Each
	// issue carries the entity properties named in properties that it has,
	// in Issue.Properties.
	SearchIssues(ctx context.Context, jql string, limit int, properties ...string) ([]jira.Issue, error)
	GetIssue(ctx context.Context, issueIDOrKey string) (*jira.Issue, error)
	// GetStatus resolves a status name to its statusCategory, used to
	// classify status transitions (closed/reopened) without relying on
	// locale/workflow-specific status name substrings.
	GetStatus(ctx context.Context, idOrName string) (*jira.Status, error)
	ListComments(ctx context.Context, issueIDOrKey string) ([]jira.Comment, error)
	ListChangelog(ctx context.Context, issueIDOrKey string) ([]jira.ChangelogEntry, error)
	// ListChangelogWithCompleteness is ListChangelog that also reports
	// whether the listing reached the newest entry, so the poller can
	// check a refused label's last change before it removes the label.
	ListChangelogWithCompleteness(ctx context.Context, issueIDOrKey string) ([]jira.ChangelogEntry, bool, error)
	GetEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string) (json.RawMessage, error)
	SetEntityProperty(ctx context.Context, issueIDOrKey, propertyKey string, value any) error
	// RemoveIssueLabel removes a label from the issue, the answer to a
	// refused label request (ADR 0096). It sends no update when the issue
	// does not have the label.
	RemoveIssueLabel(ctx context.Context, issueIDOrKey, label string) error
	// AddIssueLabel adds a label to the issue, for the coordination
	// labels of shared Jira projects (ADR 0186). It sends no update when
	// the issue already has the label.
	AddIssueLabel(ctx context.Context, issueIDOrKey, label string) error
	// CreateCommentWithProperties posts a markdown comment with entity
	// properties, confirming the write so that a retry does not post it
	// twice. Shared Jira projects use it for the comment that goes with
	// fs:<agent>:needs-human (ADR 0186).
	CreateCommentWithProperties(ctx context.Context, issueIDOrKey, body string, properties []jira.CommentProperty) (*jira.Comment, error)
	GetMyself(ctx context.Context) (*jira.User, error)
	// GetIssueFieldValues reads the raw values of fieldIDs of an issue,
	// for the ADR 0176 repository field of shared Jira projects.
	GetIssueFieldValues(ctx context.Context, issueIDOrKey string, fieldIDs ...string) (*jira.IssueFieldValues, error)
	// GetProjectRoleActors returns direct users and group assignments per
	// role without enumerating group members (no pagination cap).
	GetProjectRoleActors(ctx context.Context, projectKey string) (map[string]jira.ProjectRoleActors, error)
	// GetUserGroups returns the groups a specific user belongs to, for
	// per-actor role resolution that avoids the group/member pagination cap.
	GetUserGroups(ctx context.Context, accountID string) ([]jira.UserGroupInfo, error)
}

// Compile-time interface check.
var _ JiraClient = (*jira.LiveClient)(nil)

// Target forges a Jira poller can dispatch agents to.
const (
	TargetForgeGitHub = "github"
	TargetForgeGitLab = "gitlab"
)

// RecordDispatcher schedules dispatch records directly on the target forge
// (an output driver). When Options.Dispatcher is set, Run hands each issue's
// records to it after the dispatch file is written, and commits an issue's
// lastCheck only when every one of its records was dispatched. GitLab's
// transport-budget refusals do not hold the checkpoint.
type RecordDispatcher interface {
	Dispatch(ctx context.Context, record DispatchRecord) error
}

// DeadlineDispatcher is an optional dispatcher capability. On the GitLab
// target Run hands such a dispatcher each record's dispatch deadline (see
// Options.DispatchTimeLimit) as an explicit argument, with ctx carrying only
// the caller's cancellation, so the dispatcher can stop starting work at the
// deadline while still letting a request it has already sent finish. Run
// gives any other dispatcher the deadline as ctx's deadline. A zero deadline
// means none.
type DeadlineDispatcher interface {
	DispatchBy(ctx context.Context, deadline time.Time, record DispatchRecord) error
}

// RecordBudgetChecker is an optional dispatcher capability. An issue is held
// before cycle accounting if any of its records fails this check.
type RecordBudgetChecker interface {
	CheckRecordBudget(record DispatchRecord) error
}

// ErrStopDispatch marks a dispatch failure that every later record would
// meet too, such as a rate limit or a passed deadline. Run then sends
// nothing more in the cycle, and every issue it did not finish keeps its
// lastCheck.
var ErrStopDispatch = errors.New("dispatching stopped for this cycle")

// ErrDiscardRecord marks a record the dispatcher has permanently refused.
// Siblings still dispatch and determine whether the checkpoint advances.
// ErrStopDispatch takes precedence if an error wraps both.
var ErrDiscardRecord = errors.New("dispatch record permanently refused")

// Options configures the Jira poller.
type Options struct {
	TargetRepo              string           // Repo where agents run: a GitHub owner/repo slug, or the full GitLab project path (nested groups allowed)
	TargetForge             string           // TargetForgeGitHub (default when empty) or TargetForgeGitLab
	GitLabURL               string           // GitLab instance URL when TargetForge is TargetForgeGitLab; part of the coordination namespace
	Dispatcher              RecordDispatcher // Optional output driver that schedules records directly (GitLab, or GitHub with a dispatch workflow)
	JiraBaseURL             string           // Jira instance base URL
	JiraProjects            []string         // Jira project keys every search is scoped to; required, non-empty, no duplicates
	JQL                     string           // JQL predicate (optionally with a trailing ORDER BY) scoped to JiraProjects; empty means config.DefaultJiraPollQuery
	OutputPath              string           // Path to write dispatch records JSON
	MaxDispatchesPerCycle   int              // Dispatch records at which a cycle stops reading issues (default: 100, ADR 0085)
	FirstPollBackfillWindow time.Duration    // Length of the backfill window: how far back the search reaches, a first poll reads and an old lastCheck is clamped to (default: 24h, ADR 0085)
	CycleTimeLimit          time.Duration    // Reading budget per cycle, from its start through the last issue read (default: 5m, ADR 0085)
	IssueTimeLimit          time.Duration    // Reading budget per issue (default: 2m, ADR 0085)
	RemoveLabelTimeout      time.Duration    // Budget for reading an issue and its changelog again and removing one refused label (default: 15s); a history too long to read in that time leaves the label on
	RemoveLabelsTimeout     time.Duration    // Budget for removing all of a cycle's refused labels, which also stop this long after CycleTimeLimit runs out (default: 1m)
	DispatchTimeLimit       time.Duration    // GitLab budget for starting creates (default 5m, twice that for an issue in progress), measured from the start of dispatching. In-flight POSTs can finish, so a cycle can run CycleTimeLimit + 2 × DispatchTimeLimit + one request's HTTP timeout (about 15.5m with the defaults) before committing; a shorter job timeout replays the cycle.

	// Authorization holds the jira authorization provider from
	// config.yaml. The zero value (no provider entry) resolves every event
	// but a comment through the Jira project role roster.
	Authorization Authorization

	// Credentials maps each Jira credential variable to its value. An
	// issue with a dispatch record that contains one of the values is
	// held: none of its records are sent, its lastCheck stays, and Run
	// fails naming the issue and the variable. Set it only with a
	// Dispatcher: without one, a later workflow step sends the dispatch
	// file, and the failed run would stop that step.
	Credentials map[string]string

	// SharedJira turns on the coordination of repositories that share a
	// Jira project (ADR 0186). With it, coordination labels (candidate:,
	// lead:, retry:, target:, force-target:) produce no event, are left out
	// of dispatched state.labels, and do not count toward the ADR 0172
	// limit on bot label additions. False keeps today's behaviour.
	SharedJira bool

	// RepositoryURLField is the ID of the Jira URL field that holds an
	// issue's repository under ADR 0176 (for example customfield_10933).
	// With SharedJira, a repository named there is the code target when no
	// person set force-target: (ADR 0186 item 4). Empty means no field.
	RepositoryURLField string

	// RepoVisibility reports the visibility of a repository by its
	// coordination identity. With SharedJira, a repository not known to be
	// private withholds the names of repositories not known to be public
	// from its logs and dispatches, and only a repository known to be
	// private may lead a step that reads private code (ADR 0186 item 7).
	// Nil means every visibility is unknown.
	RepoVisibility VisibilityFunc
}

// Values of Authorization.Labels. They match the config package's
// JiraLabels* constants, kept separate so jirapoll does not depend on
// config.
const (
	LabelsJiraEditors  = "jira_editors"
	LabelsAllowlist    = "allowlist"
	LabelsProjectRoles = "project_roles"
)

// ActorList is a set of Jira groups (names or IDs) and account IDs.
type ActorList struct {
	Groups   []string
	Accounts []string
}

// Authorization is the poller's view of the jira authorization provider:
// the write and triage lists and the label-added event rule.
type Authorization struct {
	// Configured records that a jira provider entry is present in
	// config.yaml; the zero value means no entry and selects the
	// project-role model for every event but a comment.
	Configured bool
	Write      ActorList
	Triage     ActorList
	// ListsConfigured records that the jira provider set a write: or
	// triage: list, even an empty one. It keeps the lists authoritative
	// (deny everyone not named) after the last entry is removed, instead of
	// silently re-enabling the project role fallback.
	ListsConfigured bool
	// Labels is LabelsJiraEditors (also the meaning of ""),
	// LabelsAllowlist, or LabelsProjectRoles.
	Labels string
}

// HasLists reports whether the jira lists are authoritative: the provider
// configured a write or triage list (ListsConfigured), or a list names at
// least one group or account. When it does, the lists decide every event
// that is not a comment and does not use the label rule, and an actor they
// do not name is denied.
func (a Authorization) HasLists() bool {
	return a.ListsConfigured ||
		len(a.Write.Groups)+len(a.Write.Accounts)+len(a.Triage.Groups)+len(a.Triage.Accounts) > 0
}

// labelMode returns Labels with the empty value resolved to
// LabelsJiraEditors.
func (a Authorization) labelMode() string {
	if a.Labels == "" {
		return LabelsJiraEditors
	}
	return a.Labels
}

// JiraEvent is the intermediate event representation, analogous to poll.RoutableEvent.
type JiraEvent struct {
	IssueType *jira.IssueType // Current issue type; nil when Jira omits it
	Type      string          // "comment_added", "label_changed", "opened", "reopened", "edited", "closed"
	IssueID   string          // Jira numeric issue ID
	IssueKey  string          // e.g., "PROJ-123"
	IssueURL  string          // Browse URL
	UpdatedAt time.Time       // When this event occurred
	Labels    []string        // Current labels at event time

	// Comment fields (when Type == "comment_added")
	CommentID     string
	CommentBody   string // Plain text extracted from ADF or raw string
	CommentAuthor jira.User
	CommentEdited bool // Detected via updated > created rather than a new comment

	// Changelog fields (when Type == "label_changed")
	ChangedLabel string
	LabelAction  string // "added" or "removed"

	// Changelog author (label changes, status changes, edits)
	ChangeAuthor jira.User
	// ID of the changelog entry the change was read from
	ChangelogID string

	// Issue reporter (for is_entity_author check)
	Reporter jira.User

	// Issue assignee (for is_entity_assignee check); zero value when
	// the issue is unassigned.
	Assignee jira.User
}

// Key returns a deduplication key for the event.
func (e JiraEvent) Key() string {
	if e.CommentID != "" {
		return fmt.Sprintf("comment-%s", e.CommentID)
	}
	if e.ChangedLabel != "" {
		// Adding a label again is a new request, even at the same timestamp.
		if e.ChangelogID != "" {
			return fmt.Sprintf("label-%s-%s-%s-entry-%s", e.IssueKey, e.ChangedLabel, e.LabelAction, e.ChangelogID)
		}
		return fmt.Sprintf("label-%s-%s-%s-%d", e.IssueKey, e.ChangedLabel, e.LabelAction, e.UpdatedAt.Unix())
	}
	return fmt.Sprintf("%s-%s-%d", e.Type, e.IssueKey, e.UpdatedAt.Unix())
}
