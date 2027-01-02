// Package tracker defines a narrow, forge-agnostic interface for reading
// and writing issue content (title, body, comments), keyed by
// (project string, number int) rather than the (owner, repo string, number
// int) shape used by forge.Client.
//
// forge.Client already covers this surface for GitHub and GitLab, but it
// stays scoped to git-hosting operations — Jira is explicitly not a forge
// (it has no branches, pull requests, or CI). Keying by a single project
// string lets a future Jira implementation use its natural project key
// (e.g. "PROJECT") instead of forcing an owner/repo split that Jira
// doesn't have; the issue number is passed separately, as with GitHub and
// GitLab.
//
// This package only defines the interface and thin adapters over
// forge.Client (see ForgeClient). Consumers include statuscomment
// (run-status notifications) and reconcilestatus (orphan cleanup).
package tracker

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/fullsend-ai/fullsend/internal/ui"
)

// ErrNotFound indicates a requested issue or comment was not found.
// Implementations of Client must return an error satisfying errors.Is(err,
// ErrNotFound) — checkable via IsNotFound — for missing resources, rather
// than requiring callers to reach into a specific tracker backend (e.g.
// forge.ErrNotFound) to detect this case.
var ErrNotFound = errors.New("not found")

// IsNotFound reports whether err indicates a requested issue or comment
// was not found.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

// ErrNotSupported indicates the tracker backend does not support the
// requested operation (e.g. typed issue links on GitHub or GitLab).
var ErrNotSupported = errors.New("not supported by this tracker")

// IsNotSupported reports whether err indicates the tracker backend does
// not support the requested operation.
func IsNotSupported(err error) bool {
	return errors.Is(err, ErrNotSupported)
}

// Body is Markdown-formatted issue/comment text, as produced by GitHub and
// GitLab. Jira doesn't speak Markdown — its v3 API requires comment and
// description bodies in Atlassian Document Format (ADF) and rejects plain
// strings outright. A Jira Client implementation is responsible for
// converting Body to and from ADF; a naive pass-through (wrapping the raw
// Markdown string in a single ADF text node) doesn't just lose formatting,
// it actively corrupts content — Jira's plain-text rendering path
// interprets stray Markdown characters (e.g. braces in code samples) as
// wiki-markup and mangles the surrounding text.
type Body string

// Issue represents an issue's content, independent of the tracker backend.
type Issue struct {
	// Number is the display number addressing the issue as (project,
	// number): GitHub's per-repo issue number, GitLab's per-project IID,
	// or the numeric suffix of a Jira key. It is not a stable identity.
	Number int
	// ID is the immutable issue database ID: GitHub's REST issue id,
	// GitLab's database issue id (not the IID), or Jira's numeric issue
	// id string parsed to an integer. It is 0 when the backend did not
	// report one; trace admission treats that as unresolved identity
	// rather than guessing. For a GitHub PR number, a forge-backed GetIssue
	// returns the issue-space id; never use it as KindChangeProposal
	// identity (see forge.Issue.ID).
	ID int64
	// ContainerID is the immutable Jira project ID supplied by GetIssue.
	// Zero means unresolved: create responses and forge-backed reads need
	// a separate trusted project/repository lookup before trace admission.
	ContainerID int64
	Title       string
	Body        Body
	URL         string
	Labels      []string
	// Components holds the names of the issue's project components. Set
	// by the Jira client (empty when the issue has none); nil for GitHub
	// and GitLab, which have no components.
	Components []string
	// IssueType is the tracker's issue type name (e.g. "Bug", "Story").
	// Set by the Jira client; empty for trackers that don't report one.
	IssueType string
	// CustomFields maps tracker-specific custom field IDs (e.g. Jira's
	// "customfield_10875") to their raw JSON values. Set by the Jira
	// client; nil for GitHub and GitLab.
	CustomFields map[string]json.RawMessage

	// ProjectKey is the key of the project the issue currently belongs to
	// (e.g. "PROJ"), as the tracker reports it. It can differ from the
	// project the issue was requested under after a cross-project move. It
	// is set only by JiraClient.GetIssue and is empty when the tracker did
	// not report one, and for other trackers.
	ProjectKey string

	// Key is the tracker-assigned issue key (e.g. "PROJ-43"). It is
	// populated by JiraClient.GetIssue, JiraClient.CreateIssue (the
	// latter carries the key exactly as Jira returned it), and
	// JiraClient.SearchIssuesByTitle; it is empty for other trackers.
	Key string
	// IsPullRequest is true when GitHub's issues API returned a pull
	// request for this number. False for GitLab and Jira.
	IsPullRequest bool
	// Confidential is GitLab's per-issue restriction. False for GitHub
	// and Jira, which have no equivalent field.
	Confidential bool

	// State is IssueStateOpen or IssueStateClosed: GitHub and GitLab
	// report it directly, Jira derives it from the status category
	// (closed for "done"). Empty when the tracker did not report it. Set
	// by GetIssue and SearchIssuesByTitle.
	State string
	// Status is the tracker's workflow status name (e.g. "In Review").
	// Set by the Jira client; empty for GitHub and GitLab, which have no
	// workflow statuses.
	Status string
	// CreatedAt and UpdatedAt are the issue's creation and last update
	// times exactly as the tracker reports them (RFC 3339 for GitHub and
	// GitLab, Jira's own timestamp layout for Jira). Set by GetIssue.
	CreatedAt string
	UpdatedAt string
	// Reporter is the account that opened the issue; nil when the
	// tracker did not report one. Set by GetIssue.
	Reporter *Person
	// Assignees are the issue's assignees (at most one on Jira). Set by
	// GetIssue.
	Assignees []Person
	// Parent is the issue's parent (a Jira epic or sub-task parent); nil
	// when it has none. Only the Jira client reports parents.
	Parent *IssueRef
	// Links are the issue's typed links to other issues. Only the Jira
	// client reports links.
	Links []IssueLink
}

// Issue states reported in Issue.State and accepted by TitleQuery.State.
const (
	IssueStateOpen   = "open"
	IssueStateClosed = "closed"
	// IssueStateAll selects issues in any state (TitleQuery only).
	IssueStateAll = "all"
)

// Person identifies an account as the tracker reports it.
type Person struct {
	// Name is the login (GitHub), username (GitLab), or display name
	// (Jira). A Jira display name is not an identity.
	Name string
	// AccountID is the stable Jira account ID; empty for GitHub and
	// GitLab, whose login is already stable.
	AccountID string
}

// IssueRef identifies another issue, such as a parent or link target.
type IssueRef struct {
	Key   string
	Title string
	URL   string
}

// IssueLink is a typed link from the issue to another issue.
type IssueLink struct {
	// Type is the link type name (e.g. "Blocks").
	Type string
	// Direction is "outward" when the issue relates to Issue with the
	// type's outward description (it "blocks" Issue), or "inward" when
	// Issue relates to it that way (it "is blocked by" Issue).
	Direction string
	// Relation is the description of the link from this issue's side
	// (e.g. "blocks" or "is blocked by").
	Relation string
	// Issue is the other end of the link.
	Issue IssueRef
}

// Comment represents a comment on an issue.
//
// ID is a string for JSON round-tripping safety and to allow for
// non-numeric IDs from a possible future tracker, even though GitHub,
// GitLab, and Jira comment IDs are all numeric under the hood. Callers
// that need to update a comment pass the ID back verbatim via
// UpdateComment.
type Comment struct {
	ID        string
	HTMLURL   string
	Body      Body
	Author    string
	CreatedAt string
	// AuthorID is the stable account identifier of the comment's original
	// author, filled by trackers whose Author is a human display name
	// (Jira); it is empty for trackers whose Author is already a stable
	// identity (GitHub/GitLab logins) and for comments whose account ID is
	// unavailable. EditorID is the stable account identifier of the last
	// editor when the comment was edited, empty otherwise, or
	// EditorIdentityMissing when the tracker's evidence shows the comment
	// was edited but the editor resolved to no stable account ID. Callers
	// making authorization decisions must not fall back to comparing
	// display names when these are empty.
	AuthorID string
	EditorID string
	// StatusProp reports whether the tracker's own bookkeeping — not the
	// body — identifies this comment as a run-status comment: Jira fills
	// it from the fullsend agent-status comment entity property, or from
	// the legacy body layout for pre-property comments, exactly what
	// JiraClient.IsStatusComment reports for the comment. It is filled
	// where the comment is converted (fromJiraComment), so a scan that
	// already listed the comments reads it instead of one API call per
	// candidate (#9335). It is false for trackers whose status markers
	// live in the body (GitHub/GitLab); their callers scan the body.
	StatusProp bool
	// StoredMarker is the sticky marker a posting door stored on the
	// comment outside its body (a Jira comment entity property), exactly
	// as the door chose it — run scope included — or "" when the comment
	// carries none. It is filled where the comment is converted
	// (fromJiraComment) so timeline analysis reads it as part of the
	// run-affine claim text without a second listing per candidate
	// (#9335); a comment with no stored marker keeps the legacy
	// body-embedded marker, which the claim still reads from the body, so
	// "" never hides a legacy claim. It is always "" for trackers whose
	// markers live in the body.
	StoredMarker string
}

// EditorIdentityMissing is the EditorID value for a comment whose
// evidence shows it was edited but whose last editor resolved to no
// stable account ID (an anonymized or deleted editor). Callers
// authorizing on EditorID treat it like any foreign editor and skip the
// comment — "cannot confirm the edit" must never read as "unedited"
// (#9335). It contains a colon, which no forge's account IDs do, so it
// can never collide with a real one.
const EditorIdentityMissing = "edited:editor-identity-missing"

// CreateIssueOptions carries the tracker-specific fields of CreateIssue.
type CreateIssueOptions struct {
	// IssueType selects the issue type. Required for Jira, where an
	// all-digit value is an issue type ID (e.g. "10003") and anything
	// else an issue type name (e.g. "Sub-task"). GitHub and GitLab
	// reject a non-empty value with ErrNotSupported.
	IssueType string
	// Parent is the parent issue key (e.g. "PROJ-42") for Jira sub-task
	// creation. GitHub and GitLab reject a non-empty value with
	// ErrNotSupported.
	Parent string
}

// Client abstracts issue-content read/write operations across trackers
// (GitHub, GitLab, and eventually Jira). Project identifies the issue's
// container: "owner/repo" for GitHub/GitLab, a Jira project key for Jira.
//
// Implementations must return an error satisfying IsNotFound when the
// requested issue or comment doesn't exist.
type Client interface {
	// GetIssue returns the issue identified by project and number.
	GetIssue(ctx context.Context, project string, number int) (*Issue, error)
	// CreateIssue creates a new issue in project and returns it. For Jira,
	// the returned Issue.Number is the numeric part of the new issue key
	// (PROJ-<number>).
	CreateIssue(ctx context.Context, project, title string, body Body, opts CreateIssueOptions) (*Issue, error)
	// ListComments returns all comments on the issue identified by project and number.
	ListComments(ctx context.Context, project string, number int) ([]Comment, error)
	// CreateComment adds a new comment with the given body to the issue.
	CreateComment(ctx context.Context, project string, number int, body Body) (*Comment, error)
	// UpdateComment updates the body of commentID on the issue (project, number).
	// number is included because Jira requires the issue key to update a comment.
	UpdateComment(ctx context.Context, project string, number int, commentID string, body Body) error
	// DeleteComment removes the comment identified by commentID from the issue.
	// number is included because Jira requires the issue key to delete a comment.
	DeleteComment(ctx context.Context, project string, number int, commentID string) error
}

// CompletenessCommentLister is an optional capability for trackers whose
// comment listing can stop at a pagination cap without failing. JiraClient
// implements it. Trackers without it either list every comment or return
// an error, so a successful ListComments from them is complete.
type CompletenessCommentLister interface {
	// ListCommentsWithCompleteness returns the issue's comments, oldest
	// first, and whether the listing is complete. An incomplete listing
	// still returns the comments it read.
	ListCommentsWithCompleteness(ctx context.Context, project string, number int) (comments []Comment, complete bool, err error)
}

// NewestCommentLister is an optional capability for trackers that can read
// the newest comments directly. A CompletenessCommentLister's incomplete
// listing holds the oldest comments, so a caller that needs the most recent
// ones uses this instead.
type NewestCommentLister interface {
	// ListNewestComments returns the issue's newest n comments, oldest
	// first, and the issue's total comment count.
	ListNewestComments(ctx context.Context, project string, number int, n int) (comments []Comment, total int, err error)
}

// TitleQuery describes a bounded candidate search by title words. It
// carries plain words, never provider query syntax: implementations
// build, quote, and escape the provider query. Use FindIssuesByTitle
// rather than calling TitleSearcher directly; it chooses the terms and
// compares titles exactly.
type TitleQuery struct {
	// Terms are lowercase words of letters and digits that every
	// candidate's title must contain. Empty lists every issue in State.
	Terms []string
	// State is IssueStateOpen, IssueStateClosed, or IssueStateAll.
	State string
	// MaxResults bounds the candidates read. It must be positive.
	MaxResults int
}

// TitleSearchResult holds the candidates a TitleSearcher read.
type TitleSearchResult struct {
	// Issues are the candidates, with Number, Title, URL, State, and (on
	// Jira) Key populated. They are not yet compared with the title.
	Issues []Issue
	// Complete is true only when the tracker reported that no candidate
	// exists beyond Issues.
	Complete bool
}

// TitleSearcher is an optional capability for searching a project's
// issues by title words. ForgeClient (GitHub and GitLab) and JiraClient
// implement it. Search indexes lag writes, so a just-created issue can be
// missing from the results.
type TitleSearcher interface {
	SearchIssuesByTitle(ctx context.Context, project string, q TitleQuery) (*TitleSearchResult, error)
}

// StatusCommentClient is an optional capability for trackers that can store
// run-status identity and lifecycle state outside the visible comment body.
// Jira implements this with comment entity properties. Trackers without this
// capability keep using invisible HTML markers in comment bodies. A client
// with this capability also fills Comment.StatusProp for every comment it
// lists, which is what timeline analysis reads per candidate — the scan
// never re-queries the tracker one comment at a time (#9335).
type StatusCommentClient interface {
	CreateStatusComment(ctx context.Context, project string, number int, body Body, marker string, terminal bool) (*Comment, error)
	UpdateStatusComment(ctx context.Context, project string, number int, commentID string, body Body, marker string, terminal bool) error
	FindStatusComments(ctx context.Context, project string, number int, marker string) ([]StatusCommentMatch, error)
}

// StatusCommentMatch is one comment whose run-status bookkeeping carries
// the marker FindStatusComments asked for, with the terminal state that
// bookkeeping records. The reconciler resolves a run's state within the
// whole group rather than the first match: a terminal match means the run
// reached its end, and a non-terminal match beside it is a stale start to
// clean up, never an interruption to report (#9335).
type StatusCommentMatch struct {
	Comment  Comment
	Terminal bool
}

// SupersededMinimizer is an optional capability for trackers that can fold
// a poster's earlier result comments once a newer one is posted (#9957).
// ForgeClient implements it; Jira does not, so earlier Jira comments stay
// visible. Callers type-assert their Client and skip it when absent.
type SupersededMinimizer interface {
	// MinimizeSuperseded folds the comments on the issue that newest, just
	// created by this client, supersedes: same author, body starting with
	// marker, posted before newest. It is best effort and logs failures.
	MinimizeSuperseded(ctx context.Context, project string, number int, marker string, newest *Comment, printer *ui.Printer)
}

// CommentAuthorIdentity is an optional capability for trackers whose
// Comment.Author carries a display name rather than a stable account
// identifier (Jira). It returns the account ID the client is
// authenticated as. Callers deciding whether a comment is safe to
// rewrite compare Comment.AuthorID — and EditorID, when the comment was
// edited — against the returned ID; a comment whose AuthorID is empty
// must not be treated as the authenticated account's on the strength of
// a matching display name. ForgeClient does not implement this: its
// Comment.Author is the account's stable login, so display-name
// comparison is already an identity comparison there.
type CommentAuthorIdentity interface {
	AuthenticatedAccountID(ctx context.Context) (string, error)
}

// StatusMarkerPrefix is the marker name shared by every run-status comment
// marker ("<!-- fullsend:agent-status:<run-id> -->"). It lives here rather
// than in internal/statuscomment, which builds the markers, because that
// package imports tracker; defining it once lets both the marker builder
// and the Jira legacy body check derive from the same value.
const StatusMarkerPrefix = "fullsend:agent-status:"

// StatusMarkerOpener is the literal text that opens a live status marker.
const StatusMarkerOpener = "<!-- " + StatusMarkerPrefix

// Reactor is an optional capability for adding and removing emoji
// reactions on issues and comments. Tracker reaction support varies:
// GitHub and GitLab support reactions on both issues and comments;
// Jira Cloud supports reactions on comments but not on issues. Because
// the interface includes issue-level reactions, JiraClient does not
// implement Reactor currently — adding Jira comment-reaction support
// is straightforward once needed. Consumers should type-assert their
// tracker.Client to Reactor before calling reaction methods and
// silently skip reactions when the tracker does not implement it.
type Reactor interface {
	// AddIssueReaction adds an emoji reaction to an issue or pull request.
	// content is the reaction type (e.g. "eyes", "+1", "confused").
	AddIssueReaction(ctx context.Context, project string, number int, content string) (id int64, err error)
	// DeleteIssueReaction removes a previously added issue reaction by ID.
	DeleteIssueReaction(ctx context.Context, project string, number int, reactionID int64) error
	// AddCommentReaction adds an emoji reaction to a specific comment.
	AddCommentReaction(ctx context.Context, project string, number int, commentID string, content string) (id int64, err error)
	// DeleteCommentReaction removes a previously added comment reaction by ID.
	DeleteCommentReaction(ctx context.Context, project string, number int, commentID string, reactionID int64) error
}

// Linker is an optional capability for creating typed links between
// issues. Jira implements it with issue links; GitHub and GitLab have no
// first-class typed issue links and do not implement it. Consumers should
// type-assert their tracker.Client to Linker and report ErrNotSupported
// when the tracker does not implement it.
type Linker interface {
	// LinkIssues creates a link of type linkType from the issue
	// (fromProject, fromNumber) to the issue (toProject, toNumber).
	// linkType is passed through verbatim; its valid values and
	// direction semantics are tracker-specific (for Jira, link type
	// names such as "Blocks" are instance-specific).
	LinkIssues(ctx context.Context, fromProject string, fromNumber int, toProject string, toNumber int, linkType string) error
}

// Labeler is an optional capability for adding and removing a single label
// on an issue. ForgeClient (GitHub and GitLab) and JiraClient implement it.
// Consumers should type-assert their tracker.Client to Labeler and report
// ErrNotSupported when the tracker does not implement it.
//
// Both operations are idempotent: adding a label the issue already has and
// removing a label it does not have succeed without sending an update, so a
// repeated call leaves the same final state. Implementations make sure a
// missing label definition does not fail an add: GitHub and GitLab create
// the label when it is applied by name, and Jira labels need no definition.
//
// Authorizing the issue's project against the caller's allowlist is the
// caller's job, not the implementation's.
type Labeler interface {
	// AddIssueLabel adds label to the issue (project, number), keeping
	// its other labels.
	AddIssueLabel(ctx context.Context, project string, number int, label string) error
	// RemoveIssueLabel removes label from the issue (project, number),
	// keeping its other labels.
	RemoveIssueLabel(ctx context.Context, project string, number int, label string) error
}

// Component is a component defined in a tracker project (Jira project
// components).
type Component struct {
	ID          string
	Name        string
	Description string
}

// Componenter is an optional capability for reading a project's
// components and adding or removing a single component on an issue.
// JiraClient implements it; GitHub and GitLab have no components and do
// not implement it. Consumers should type-assert their tracker.Client to
// Componenter and report ErrNotSupported when the tracker does not
// implement it, never a successful no-op. The issue's current components
// are read through GetIssue (Issue.Components).
//
// Component names match exactly. Add and remove are idempotent: adding a
// component the issue already has and removing one it does not have
// succeed without sending an update. Both change only the named
// component, keeping every other component association, including ones
// made concurrently. Adding a component the issue's project does not
// define fails with an error satisfying IsNotFound.
//
// Authorizing the issue's project against the caller's allowlist is the
// caller's job, not the implementation's. Because the project an issue
// belongs to can change between two reads, add and remove take a
// ProjectAuthorizer that the implementation calls with the project
// reported by the same read it resolves the change from, before any
// update is sent.
type Componenter interface {
	// ListProjectComponents returns the components defined in project.
	ListProjectComponents(ctx context.Context, project string) ([]Component, error)
	// AddIssueComponent adds component to the issue (project, number),
	// keeping its other components. A non-nil authorize is called first
	// (see ProjectAuthorizer); its error is returned and nothing changes.
	AddIssueComponent(ctx context.Context, project string, number int, component string, authorize ProjectAuthorizer) error
	// RemoveIssueComponent removes component from the issue (project,
	// number), keeping its other components. authorize is applied as in
	// AddIssueComponent.
	RemoveIssueComponent(ctx context.Context, project string, number int, component string, authorize ProjectAuthorizer) error
}

// ProjectAuthorizer decides whether a change may be made to an issue in
// the project the tracker reports for it, which can differ from the
// project the caller addressed after a move. It receives "" when the
// tracker reports no project. A non-nil error refuses the change.
type ProjectAuthorizer func(issueProject string) error

// LabelSpec is the metadata a label definition is created with.
type LabelSpec struct {
	// Color is six hexadecimal digits without a leading "#" (e.g.
	// "0e8a16"). Empty uses the tracker's default.
	Color string
	// Description is the label's description. Empty sets none.
	Description string
}

// LabelCatalog is an optional capability for checking whether a tracker
// knows a label and for creating a label definition before it is applied.
// ForgeClient (GitHub and GitLab) and JiraClient implement it. Consumers
// should type-assert their tracker.Client to LabelCatalog and report
// ErrNotSupported when the tracker does not implement it.
//
// Authorizing the project against the caller's allowlist is the caller's
// job, not the implementation's.
type LabelCatalog interface {
	// LabelExists reports whether the tracker knows label for project:
	// a repository label on GitHub (matched without regard to case), a
	// project or inherited group label on GitLab (matched exactly), or,
	// on Jira, a label already used on the site (matched exactly).
	LabelExists(ctx context.Context, project, label string) (bool, error)
	// EnsureLabel creates label for project with spec's metadata when the
	// tracker does not know it yet. An existing label is left unchanged,
	// including its metadata. Jira labels have no definition or metadata,
	// so the Jira implementation does nothing.
	EnsureLabel(ctx context.Context, project, label string, spec LabelSpec) error
}

// MoveMethod names the mechanism an implementation used to relocate an
// issue. The two constants below are its only valid values.
type MoveMethod string

const (
	// MoveMethodNative means the tracker relocated the issue itself
	// (GitHub's transferIssue, GitLab's issue move, Jira's bulk move),
	// carrying its comment history to the destination. It says nothing
	// about what remains at the source: GitHub and Jira leave only a
	// redirect, while GitLab's move keeps the original as a closed issue
	// with system notes linking the two. Either way the old location
	// still leads a reader to the new one.
	MoveMethodNative MoveMethod = "native"
	// MoveMethodCloseAndRecreate means a copy was filed in the
	// destination and the original closed with a cross-link. The source
	// issue still exists, closed, and the destination issue is authored
	// by the bot rather than the original reporter.
	MoveMethodCloseAndRecreate MoveMethod = "close-and-recreate"
)

// MoveResult reports where an issue ended up after a move. It carries
// the source endpoint back alongside the destination so a caller
// describing what happened — posting provenance, reporting the move to
// whoever asked for it — has both sides to hand without threading the
// original location through itself.
type MoveResult struct {
	// SourceProject is the project the issue moved out of, in the form
	// Client methods take: "owner/repo" for GitHub and GitLab, a project
	// key for Jira.
	SourceProject string
	// SourceNumber is the number the issue had in SourceProject.
	SourceNumber int
	// DestProject is the project the issue moved into.
	DestProject string
	// DestNumber is the issue's number in DestProject. Trackers
	// renumber a moved issue to fit the destination's sequence, so it
	// generally differs from SourceNumber under either mechanism.
	DestNumber int
	// DestURL is the web URL of the issue at its new location.
	DestURL string
	// Method is the mechanism that performed the move, for audit and
	// reporting. It does not imply what became of the source issue —
	// see MoveMethodNative.
	Method MoveMethod
}

// Mover is an optional capability for relocating an issue from one
// project to another within the same tracker. Moves do not cross tracker
// boundaries: GitHub transfers issues between repositories under the same
// owner, GitLab moves them between projects, and Jira moves them between
// projects on the same site, but no backend can hand an issue to another
// backend. Consumers should type-assert their tracker.Client to Mover and
// report ErrNotSupported when the tracker does not implement it, the same
// way they handle Linker.
//
// Implementations relocate the issue natively where they can — GitHub's
// transferIssue, GitLab's issue move, Jira's bulk move — which carries
// its comment history to the destination. Where credentials or the
// backend rule that out, an implementation may instead file the issue in
// the destination and close the original with a cross-link; that costs
// the reporter's authorship and splits the history across two locations.
//
// Neither mechanism reliably removes the source issue — GitLab's native
// move keeps the original as a closed issue, the same as
// close-and-recreate does — so callers must not read MoveResult.Method
// as a statement about the source. Both mechanisms do leave the old
// location pointing at the new one, by redirect or by cross-link, so
// callers generally need not care which ran.
//
// ForgeClient implements close-and-recreate through forge.Client (create
// in the destination, provenance comments, close the source). JiraClient
// implements the same mechanism, storing provenance in entity properties
// instead of HTML comments. Native transfer is not wired yet.
type Mover interface {
	// MoveIssue relocates the issue (sourceProject, number) into
	// targetProject and reports where it landed.
	//
	// targetProject typically originates from an agent's output, which
	// is untrusted: implementations must resolve it as an exact
	// canonical identifier and must not prefix- or fuzzy-match it onto
	// some other project. Authorizing the destination against the
	// caller's allowlist is the caller's job, not the implementation's.
	//
	// A failed MoveIssue is not safely retryable — a move that errored
	// after the tracker had already relocated the issue would duplicate
	// it on a second attempt. Implementations must not retry internally
	// or fall back to another strategy; they return the error and leave
	// adjudication to a human.
	//
	// It returns an error satisfying IsNotSupported when the tracker
	// cannot move issues, and one satisfying IsNotFound when the source
	// issue or the target project does not exist.
	MoveIssue(ctx context.Context, sourceProject string, number int, targetProject string) (*MoveResult, error)
}
