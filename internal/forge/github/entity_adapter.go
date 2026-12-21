package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/fullsend-ai/fullsend/internal/entityacquire"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/normentity"
	"github.com/fullsend-ai/fullsend/internal/security"
)

// entityPageSize is the GitHub GraphQL connection page size (its maximum).
const entityPageSize = 100

// entityLimitCursor is the synthetic continuation returned with a page whose
// collection hit a provider result cap. Reading it reports the limit. It is
// not a GitHub cursor (those are opaque base64 strings).
const entityLimitCursor = "fullsend:result-cap"

// EntityAdapter is the GitHub issue and pull request provider adapter for
// selective entity acquisition (ADR 0147). It implements
// [entityacquire.Adapter] for one candidate entity, translating the
// provider-neutral needs into GitHub GraphQL reads:
//
//   - [EntityAdapter.ReadBase] reads identity and the requested scalar fact
//     groups in one query. Groups that were not requested are excluded from
//     the query with @include directives, so they are never read.
//   - [EntityAdapter.ReadPage] reads one page of one collection connection.
//
// Every read also returns the entity's updatedAt (and, for a pull request,
// its head commit), which is the source revision. Acquire rejects evidence
// read at different revisions.
//
// A pull request's approval gate is read only for
// [entityacquire.NeedApprovalGate]: ReadBase then reads the base branch's
// classic protection and ruleset rules, and confirms GitHub's review decision
// at the base read's revision (see [EntityAdapter.approvalGate]).
//
// The adapter never applies a narrowing filter, so every page it returns is
// unfiltered. It reads labels, assignees, reactions, label applications,
// comments (with a pull request's review-thread comments), an issue's threads
// (always none), and a pull request's changed files, commits, reviews,
// reviewers, and current approvals. Other collections are reported
// unsupported, which can never read as empty.
//
// Text (the title, and the text and command of the body, comments, and
// reviews) is read only when requested: the title with [entityacquire.NeedTitle],
// and action text with [entityacquire.NeedText]. Read text becomes known only
// as the complete output of the versioned content-safety pipeline
// ([security.FilterEntityText], version [security.EntityTextFilterVersion])
// within its bound, and commands are derived from that filtered text. Text
// the filter rejects, that exceeds its bound, or that was not read stays
// unknown, never empty. Unrequested action text is unknown with reason
// not_loaded.
//
// Actor roles, and the admission of each text's current-revision actor
// (including the title editor), are left to the authorized entity view
// (#9584).
//
// An EntityAdapter is not safe for concurrent use.
type EntityAdapter struct {
	c      *LiveClient
	owner  string
	repo   string
	number int

	// sourceID and kind are established by ReadBase. Every page must read
	// the same entity.
	sourceID string
	kind     normentity.Kind
	// revision is the source revision of the base read.
	revision string
	// seen counts the members returned in each collection's current read
	// sequence, to detect a provider result cap on the last page.
	seen map[entityacquire.Need]int
	// capped holds the limit error to report when a collection's final page
	// exposed a provider result cap.
	capped map[entityacquire.Need]error
	// labelEvents records the labels whose most recent label event has been
	// read in the current label-application read sequence.
	labelEvents map[string]bool
	// text is set by ReadBase when action text was requested, so the body,
	// comment, and review reads select and filter it.
	text bool
}

var _ entityacquire.Adapter = (*EntityAdapter)(nil)

// NewEntityAdapter returns the provider adapter for issue or pull request
// number in owner/repo.
func NewEntityAdapter(c *LiveClient, owner, repo string, number int) (*EntityAdapter, error) {
	if c == nil {
		return nil, errors.New("github entity adapter: no client")
	}
	if owner == "" || repo == "" {
		return nil, errors.New("github entity adapter: owner and repository are required")
	}
	if number <= 0 {
		return nil, fmt.Errorf("github entity adapter: invalid entity number %d", number)
	}
	return &EntityAdapter{c: c, owner: owner, repo: repo, number: number, seen: map[entityacquire.Need]int{}, capped: map[entityacquire.Need]error{}, labelEvents: map[string]bool{}}, nil
}

// gqlEntityActor is an Actor selected with entityActorFragment.
type gqlEntityActor struct {
	Typename   string `json:"__typename"`
	Login      string `json:"login"`
	DatabaseID *int64 `json:"databaseId"`
}

const entityActorFragment = `fragment entityActor on Actor {
	__typename
	login
	... on User { databaseId }
	... on Bot { databaseId }
}`

const entityBaseQuery = `query($owner: String!, $name: String!, $number: Int!, $author: Boolean!, $lifecycle: Boolean!, $workItem: Boolean!, $changeProposal: Boolean!, $title: Boolean!, $body: Boolean!, $bodyText: Boolean!) {
	repository(owner: $owner, name: $name) {
		id
		nameWithOwner
		issueOrPullRequest(number: $number) {
			__typename
			... on Issue {
				id
				number
				url
				issueState: state
				createdAt
				updatedAt
				stateReason @include(if: $workItem)
				closedAt @include(if: $lifecycle)
				issueClosedEvents: timelineItems` + entityClosedEventSelection + `
				author @include(if: $author) { ...entityActor }` + entityTextBaseSelection + `
			}
			... on PullRequest {
				id
				number
				url
				pullRequestState: state
				createdAt
				updatedAt
				headRefOid
				closedAt @include(if: $lifecycle)
				pullRequestClosedEvents: timelineItems` + entityClosedEventSelection + `
				mergedAt @include(if: $lifecycle)
				mergedBy @include(if: $lifecycle) { ...entityActor }
				author @include(if: $author) { ...entityActor }` + entityTextBaseSelection + `
				baseRefName @include(if: $changeProposal)
				headRefName @include(if: $changeProposal)
				isCrossRepository @include(if: $changeProposal)
				isDraft @include(if: $changeProposal)
				baseRepository @include(if: $changeProposal) { nameWithOwner }
				headRepository @include(if: $changeProposal) { nameWithOwner }
			}
		}
	}
}
` + entityActorFragment

// entityTextBaseSelection selects the title and the body action. The body
// action's actor is its current editor when edited, otherwise its author,
// selected under an alias so it is independent of the author fact group. The
// body text itself is selected only when action text is requested.
const entityTextBaseSelection = `
				title @include(if: $title)
				body @include(if: $bodyText)
				lastEditedAt @include(if: $body)
				editor @include(if: $body) { ...entityActor }
				bodyAuthor: author @include(if: $body) { ...entityActor }`

// entityClosedEventSelection selects an entity's most recent ClosedEvent. The
// response names are aliased per fragment, as state is: the issue and pull
// request timeline connections are different GraphQL types.
const entityClosedEventSelection = `(itemTypes: [CLOSED_EVENT], last: 1) @include(if: $lifecycle) {
					nodes { __typename ... on ClosedEvent { createdAt actor { ...entityActor } } }
				}`

// gqlClosedEvents is the timeline connection selected with
// entityClosedEventSelection.
type gqlClosedEvents struct {
	Nodes []struct {
		Typename  string          `json:"__typename"`
		CreatedAt string          `json:"createdAt"`
		Actor     *gqlEntityActor `json:"actor"`
	} `json:"nodes"`
}

type gqlEntityBase struct {
	Typename string `json:"__typename"`
	ID       string `json:"id"`
	Number   int    `json:"number"`
	URL      string `json:"url"`
	// IssueState and PullRequestState are aliases of state: GitHub types
	// the two as different enums, so one response name cannot serve both.
	IssueState       string `json:"issueState"`
	PullRequestState string `json:"pullRequestState"`
	// State is the alias matching the entity's kind, set by ReadBase.
	State             string          `json:"-"`
	CreatedAt         string          `json:"createdAt"`
	UpdatedAt         string          `json:"updatedAt"`
	HeadRefOid        string          `json:"headRefOid"`
	StateReason       *string         `json:"stateReason"`
	ClosedAt          *string         `json:"closedAt"`
	MergedAt          *string         `json:"mergedAt"`
	MergedBy          *gqlEntityActor `json:"mergedBy"`
	Author            *gqlEntityActor `json:"author"`
	BaseRefName       string          `json:"baseRefName"`
	HeadRefName       string          `json:"headRefName"`
	IsCrossRepository bool            `json:"isCrossRepository"`
	IsDraft           bool            `json:"isDraft"`
	BaseRepository    *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"baseRepository"`
	HeadRepository *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"headRepository"`
	// IssueClosedEvents and PullRequestClosedEvents are the per-fragment
	// aliases of the most recent ClosedEvent. ClosedEvents is the one
	// matching the entity's kind, set by ReadBase.
	IssueClosedEvents       *gqlClosedEvents `json:"issueClosedEvents"`
	PullRequestClosedEvents *gqlClosedEvents `json:"pullRequestClosedEvents"`
	ClosedEvents            *gqlClosedEvents `json:"-"`
	// Title and Body are raw source text, which only the content-safety
	// filter may expose.
	Title        *string         `json:"title"`
	Body         *string         `json:"body"`
	LastEditedAt *string         `json:"lastEditedAt"`
	Editor       *gqlEntityActor `json:"editor"`
	BodyAuthor   *gqlEntityActor `json:"bodyAuthor"`
}

// ReadBase reads the entity's identity and the requested fact groups.
func (a *EntityAdapter) ReadBase(ctx context.Context, facts []entityacquire.Need) (*entityacquire.Base, error) {
	want := func(n entityacquire.Need) bool { return slices.Contains(facts, n) }
	var out struct {
		Data struct {
			Repository *struct {
				ID                 string         `json:"id"`
				NameWithOwner      string         `json:"nameWithOwner"`
				IssueOrPullRequest *gqlEntityBase `json:"issueOrPullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	err := a.query(ctx, entityBaseQuery, map[string]any{
		"owner":          a.owner,
		"name":           a.repo,
		"number":         a.number,
		"author":         want(entityacquire.NeedAuthor),
		"lifecycle":      want(entityacquire.NeedLifecycle),
		"workItem":       want(entityacquire.NeedWorkItem),
		"changeProposal": want(entityacquire.NeedChangeProposal),
		"title":          want(entityacquire.NeedTitle),
		"body":           want(entityacquire.NeedBody),
		"bodyText":       want(entityacquire.NeedBody) && want(entityacquire.NeedText),
	}, &out)
	if err != nil {
		return nil, fmt.Errorf("github entity base read: %w", err)
	}
	r := out.Data.Repository
	if r == nil || r.IssueOrPullRequest == nil {
		return nil, fmt.Errorf("github entity base read: %s/%s#%d: %w", a.owner, a.repo, a.number, forge.ErrNotFound)
	}
	g := r.IssueOrPullRequest
	kind, err := entityKind(g.Typename)
	if err != nil {
		return nil, fmt.Errorf("github entity base read: %w", err)
	}
	if g.ID == "" || r.ID == "" || r.NameWithOwner == "" || g.Number != a.number {
		return nil, fmt.Errorf("github entity base read: %s/%s#%d: incomplete identity", a.owner, a.repo, a.number)
	}
	u, err := url.Parse(g.URL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("github entity base read: invalid entity URL %q", g.URL)
	}
	host := strings.ToLower(u.Host)
	id, err := normentity.NewID(string(normentity.SystemGitHub), host, string(kind), g.ID)
	if err != nil {
		return nil, fmt.Errorf("github entity base read: %w", err)
	}

	e := &normentity.Entity{
		Kind: kind,
		Source: normentity.Source{
			System:       normentity.SystemGitHub,
			Host:         host,
			Repository:   strings.ToLower(r.NameWithOwner),
			RepositoryID: r.ID,
		},
		ID:       id,
		SourceID: g.ID,
		Key:      "#" + strconv.Itoa(g.Number),
		Number:   g.Number,
		URL:      g.URL,
	}
	rawState := g.IssueState
	g.ClosedEvents = g.IssueClosedEvents
	if kind == normentity.KindChangeProposal {
		rawState, g.ClosedEvents = g.PullRequestState, g.PullRequestClosedEvents
	}
	g.State = rawState
	state := entityState(kind, rawState)
	for _, n := range facts {
		if !n.AppliesTo(kind) {
			continue
		}
		switch n {
		case entityacquire.NeedState:
			e.State = state
		case entityacquire.NeedTitle:
			e.Title = entityTitle(g.Title)
		case entityacquire.NeedAuthor:
			e.Author = entityActor(g.Author)
		case entityacquire.NeedCreatedAt:
			e.CreatedAt = entityTimestamp(g.CreatedAt)
		case entityacquire.NeedUpdatedAt:
			e.UpdatedAt = entityTimestamp(g.UpdatedAt)
		case entityacquire.NeedLifecycle:
			e.Lifecycle = entityLifecycle(kind, state, g)
		case entityacquire.NeedBody:
			e.Body = entityBody(g, want(entityacquire.NeedText))
		case entityacquire.NeedWorkItem:
			e.WorkItem = entityWorkItem(g)
		case entityacquire.NeedChangeProposal:
			e.ChangeProposal = entityChangeProposal(g)
		case entityacquire.NeedExtensions:
			// No extension keys are selected, so the entity carries none.
		}
	}
	a.sourceID, a.kind = g.ID, kind
	a.text = want(entityacquire.NeedText)
	a.revision = entityRevision(kind, g.UpdatedAt, g.HeadRefOid)
	base := &entityacquire.Base{Entity: e, Revision: a.revision}
	if cp := e.ChangeProposal.Ptr(); cp != nil && want(entityacquire.NeedApprovalGate) {
		gate, inconsistent := a.approvalGate(ctx, g.BaseRefName)
		cp.Approval = normentity.Known(normentity.Approval{Gate: gate})
		base.Inconsistent = inconsistent
	}
	return base, nil
}

// entityApprovalQuery reads a pull request's review decision and the review
// settings of the classic branch protection rule that applies to its base
// branch. Ref.refUpdateRule is readable without administration access,
// unlike Ref.branchProtectionRule.
const entityApprovalQuery = `query($owner: String!, $name: String!, $number: Int!) {
	repository(owner: $owner, name: $name) {
		pullRequest(number: $number) {
			id
			updatedAt
			headRefOid
			reviewDecision
			baseRef { name refUpdateRule { requiredApprovingReviewCount requiresCodeOwnerReviews } }
		}
	}
}`

// gqlRefUpdateRule is the review part of the classic branch protection rule
// that applies to a ref.
type gqlRefUpdateRule struct {
	RequiredApprovingReviewCount *int `json:"requiredApprovingReviewCount"`
	RequiresCodeOwnerReviews     bool `json:"requiresCodeOwnerReviews"`
}

// branchRule is one active rule returned by GitHub's rules-for-a-branch
// endpoint, which merges every repository and organization ruleset that
// applies to the branch.
type branchRule struct {
	Type       string                     `json:"type"`
	Parameters map[string]json.RawMessage `json:"parameters"`
}

// entityBranchRulePages bounds the pages of branch rules read for one gate.
const entityBranchRulePages = 10

// approvalGate resolves the pull request's forge-native approval gate for
// base branch baseRef: whether GitHub's effective review requirements for
// this revision are not required, satisfied, or unsatisfied. GitHub applies
// its configured policy and decides which reviews count; the gate is not a
// fullsend trust verdict and does not mean overall mergeability.
//
// The branch rules are read first, then the review decision, which must be
// read at the base read's revision: the rules were read between two reads of
// the same revision. A changed revision makes the base read inconsistent,
// returned as the reason. Any other read failure, or a rule the adapter does
// not understand, leaves the gate unknown; not_required is never inferred
// from the review decision alone.
func (a *EntityAdapter) approvalGate(ctx context.Context, baseRef string) (normentity.Field[normentity.ApprovalGate], string) {
	failed := normentity.Unknown[normentity.ApprovalGate](normentity.ReasonFailed)
	if a.revision == "" || baseRef == "" {
		return failed, ""
	}
	classic, err := a.classicProtection(ctx, baseRef)
	if err != nil {
		return failed, ""
	}
	rules, err := a.branchRules(ctx, baseRef)
	if err != nil {
		return failed, ""
	}
	var out struct {
		Data struct {
			Repository *struct {
				PullRequest *struct {
					ID             string  `json:"id"`
					UpdatedAt      string  `json:"updatedAt"`
					HeadRefOid     string  `json:"headRefOid"`
					ReviewDecision *string `json:"reviewDecision"`
					BaseRef        *struct {
						Name          string            `json:"name"`
						RefUpdateRule *gqlRefUpdateRule `json:"refUpdateRule"`
					} `json:"baseRef"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	err = a.query(ctx, entityApprovalQuery, map[string]any{"owner": a.owner, "name": a.repo, "number": a.number}, &out)
	if err != nil || out.Data.Repository == nil || out.Data.Repository.PullRequest == nil {
		return failed, ""
	}
	pr := out.Data.Repository.PullRequest
	if pr.ID != a.sourceID || pr.BaseRef == nil {
		return failed, ""
	}
	if rev := entityRevision(normentity.KindChangeProposal, pr.UpdatedAt, pr.HeadRefOid); rev != a.revision {
		return normentity.Unknown[normentity.ApprovalGate](normentity.ReasonConsistencyUnknown),
			fmt.Sprintf("source revision changed from %q to %q while reading the approval gate", a.revision, rev)
	}
	if pr.BaseRef.Name != baseRef {
		return normentity.Unknown[normentity.ApprovalGate](normentity.ReasonConsistencyUnknown), ""
	}
	return resolveApprovalGate(classic, pr.BaseRef.RefUpdateRule, rules, pr.ReviewDecision), ""
}

// classicProtection reports whether classic branch protection is enabled on
// branch. The branch's protected flag is also set by rulesets, so the
// protection summary's enabled flag is used.
func (a *EntityAdapter) classicProtection(ctx context.Context, branch string) (bool, error) {
	resp, err := a.c.get(ctx, fmt.Sprintf("/repos/%s/%s/branches/%s", url.PathEscape(a.owner), url.PathEscape(a.repo), escapePathSegments(branch)))
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var b struct {
		Name       string `json:"name"`
		Protection *struct {
			Enabled *bool `json:"enabled"`
		} `json:"protection"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		return false, fmt.Errorf("decode branch: %w", err)
	}
	if b.Name != branch || b.Protection == nil || b.Protection.Enabled == nil {
		return false, fmt.Errorf("branch %q without a protection summary", branch)
	}
	return *b.Protection.Enabled, nil
}

// branchRules reads every active ruleset rule that applies to branch.
func (a *EntityAdapter) branchRules(ctx context.Context, branch string) ([]branchRule, error) {
	var rules []branchRule
	for page := 1; page <= entityBranchRulePages; page++ {
		resp, err := a.c.get(ctx, fmt.Sprintf("/repos/%s/%s/rules/branches/%s?per_page=%d&page=%d",
			url.PathEscape(a.owner), url.PathEscape(a.repo), escapePathSegments(branch), entityPageSize, page))
		if err != nil {
			return nil, err
		}
		var body *[]branchRule
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decode branch rules: %w", err)
		}
		if body == nil {
			// A JSON null is not an empty rule list.
			return nil, errors.New("decode branch rules: null response")
		}
		batch := *body
		rules = append(rules, batch...)
		if len(batch) < entityPageSize {
			return rules, nil
		}
	}
	return nil, fmt.Errorf("branch %q has more than %d pages of rules", branch, entityBranchRulePages)
}

// resolveApprovalGate maps the base branch's approval rules and GitHub's
// review decision to the gate. The rules establish whether any mandatory
// approval rule may apply; GitHub's review decision, which applies those
// rules to this proposal, then gives the result. Evidence that disagrees, or
// a rule whose effect on approvals is not understood, leaves the gate
// unknown.
func resolveApprovalGate(classic bool, rule *gqlRefUpdateRule, rules []branchRule, decision *string) normentity.Field[normentity.ApprovalGate] {
	unknown := normentity.Unknown[normentity.ApprovalGate]
	required := false
	switch {
	case classic && rule == nil:
		// Classic protection applies, but its review settings are unreadable.
		return unknown(normentity.ReasonFailed)
	case !classic && rule != nil:
		return unknown(normentity.ReasonConsistencyUnknown)
	case rule != nil:
		required = (rule.RequiredApprovingReviewCount != nil && *rule.RequiredApprovingReviewCount > 0) || rule.RequiresCodeOwnerReviews
	}
	for _, r := range rules {
		req, ok := ruleRequiresApproval(r)
		if !ok {
			return unknown(normentity.ReasonUnsupported)
		}
		required = required || req
	}
	d := ""
	if decision != nil {
		d = *decision
	}
	switch {
	case !required && d == "":
		return normentity.Known(normentity.GateNotRequired)
	case !required:
		// GitHub applies a review requirement the readable rules do not show.
		return unknown(normentity.ReasonConsistencyUnknown)
	case d == "APPROVED":
		return normentity.Known(normentity.GateSatisfied)
	case d == "REVIEW_REQUIRED", d == "CHANGES_REQUESTED":
		return normentity.Known(normentity.GateUnsatisfied)
	case d == "":
		// A rule may require approval (a code owner rule, say), but GitHub
		// applies no requirement to this proposal; that cannot be told from
		// a requirement the adapter does not see.
		return unknown(normentity.ReasonConsistencyUnknown)
	}
	return unknown(normentity.ReasonUnsupported)
}

// nonApprovalRuleTypes are ruleset rule types that never make an approval
// mandatory.
var nonApprovalRuleTypes = map[string]bool{
	"creation": true, "update": true, "deletion": true, "required_linear_history": true,
	"merge_queue": true, "required_deployments": true, "required_signatures": true,
	"required_status_checks": true, "non_fast_forward": true,
	"commit_message_pattern": true, "commit_author_email_pattern": true,
	"committer_email_pattern": true, "branch_name_pattern": true, "tag_name_pattern": true,
	"file_path_restriction": true, "max_file_path_length": true,
	"file_extension_restriction": true, "max_file_size": true, "workflows": true,
	"code_scanning": true, "copilot_code_review": true,
}

// ruleRequiresApproval reports whether a ruleset rule may make an approval
// mandatory. ok is false for a rule type or pull_request parameter the
// adapter does not understand, which may impose one.
func ruleRequiresApproval(r branchRule) (required, ok bool) {
	if nonApprovalRuleTypes[r.Type] {
		return false, true
	}
	if r.Type != "pull_request" || len(r.Parameters) == 0 {
		// A pull_request rule without parameters carries no evidence about
		// whether it requires an approval.
		return false, false
	}
	for k, v := range r.Parameters {
		switch k {
		case "dismiss_stale_reviews_on_push", "required_review_thread_resolution",
			"allowed_merge_methods", "dismissal_restriction", "automatic_copilot_code_review_enabled":
			// These settings do not make an approval mandatory.
		case "required_approving_review_count":
			var n int
			if isJSONNull(v) || json.Unmarshal(v, &n) != nil || n < 0 {
				return false, false
			}
			required = required || n > 0
		case "require_code_owner_review", "require_last_push_approval",
			"require_extra_approval_for_unattributed_changes":
			var b bool
			if isJSONNull(v) || json.Unmarshal(v, &b) != nil {
				return false, false
			}
			required = required || b
		case "required_reviewers":
			var reviewers []json.RawMessage
			if isJSONNull(v) || json.Unmarshal(v, &reviewers) != nil {
				return false, false
			}
			required = required || len(reviewers) > 0
		default:
			return false, false
		}
	}
	return required, true
}

// isJSONNull reports whether v is a JSON null, which unmarshals into a zero
// value without error and so must not be read as "no requirement".
func isJSONNull(v json.RawMessage) bool {
	return string(bytes.TrimSpace(v)) == "null"
}

// entityCollection describes how one collection is read.
type entityCollection struct {
	// field is the GraphQL connection field.
	field string
	// nodes is the node selection.
	nodes string
	// counted: the connection reports totalCount, which the last page must
	// match. GitHub caps some connections (pull request commits and
	// files) without reporting a next page.
	counted bool
	// args holds connection arguments other than the page window.
	args string
	// backward pages from the newest member to the oldest.
	backward bool
	// singlePage: changes to the collection do not advance the source
	// revision, so only a read that fits in one page (one GraphQL response)
	// is consistent. A longer read reports a limit after its first page.
	singlePage bool
	// extra selects a second connection, read in the same response. Unless
	// extraWitnesses is set, its members are merged with the page's, so the
	// read reports a limit, without members, unless both connections (and
	// any comments connection nested in the second one) fit in one page.
	extra string
	// extraWitnesses: the second connection's members are independent of
	// the page's, so a read that does not fit in one page keeps every member
	// it read as a witness, then reports a limit.
	extraWitnesses bool
	// text: the nodes select action text with entityTextSelection, gated by
	// the query's $text variable.
	text bool
}

// entityActorSelection selects an Actor with the fields entityActor maps.
const entityActorSelection = `{ __typename login ... on User { databaseId } ... on Bot { databaseId } }`

var entityCollections = map[entityacquire.Need]entityCollection{
	entityacquire.NeedLabels: {field: "labels", nodes: "name", counted: true},
	entityacquire.NeedAssignees: {field: "assignedActors", nodes: `__typename
		... on User { login databaseId }
		... on Bot { login databaseId }`},
	entityacquire.NeedChangedFiles: {field: "files", nodes: "path", counted: true},
	entityacquire.NeedCommits:      {field: "commits", nodes: "commit { oid }", counted: true},
	// GitHub does not advance an issue's or pull request's updatedAt when a
	// reaction is added or removed. Reaction.user is a User, so a bot or
	// deleted reactor is null and stays unresolved.
	entityacquire.NeedReactions: {field: "reactions", nodes: "id content createdAt user { __typename login databaseId }", counted: true, singlePage: true},
	// Label applications are read newest first, so the first event seen for
	// a label is its most recent one.
	entityacquire.NeedLabelApplications: {
		field: "timelineItems", args: "itemTypes: [LABELED_EVENT, UNLABELED_EVENT], ", backward: true,
		nodes: `__typename
			... on LabeledEvent { id createdAt label { name } actor ` + entityActorSelection + ` }
			... on UnlabeledEvent { id createdAt label { name } }`,
	},
	// A current approval is a user's latest opinionated review when it is an
	// approval: a later comment does not withdraw it, and a dismissed review
	// is no longer an approval. Review submissions are not shown to advance
	// updatedAt, so the read must fit in one page.
	entityacquire.NeedCurrentApprovals: {
		field: "latestOpinionatedReviews", counted: true, singlePage: true,
		nodes: "state submittedAt author " + entityActorSelection,
	},
	// Reviewers are the current review requests merged with each user's
	// latest submitted review standing.
	entityacquire.NeedReviewers: {
		field: "reviewRequests", counted: true, singlePage: true,
		nodes: `requestedReviewer {
			__typename
			... on User { login databaseId }
			... on Bot { login databaseId }
			... on Mannequin { login }
			... on Team { databaseId name }
		}`,
		extra: "latestReviews(first: $first) { totalCount pageInfo { hasNextPage } nodes { state submittedAt author " + entityActorSelection + " } }",
	},
	// Comments are an issue's comments, which are unthreaded. Comment edits
	// are not shown to advance updatedAt, so the read must fit in one page.
	entityacquire.NeedComments: {
		field: "comments", counted: true, singlePage: true, text: true,
		nodes: entityCommentNodes,
	},
	// Reviews are a pull request's submitted reviews: a pending review is not
	// an action. Review submissions are not shown to advance updatedAt, so the
	// read must fit in one page.
	entityacquire.NeedReviews: {
		field: "reviews", args: "states: [APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED], ",
		counted: true, singlePage: true, text: true,
		nodes: "id state submittedAt lastEditedAt author " + entityActorSelection + " editor " + entityActorSelection + " " + entityTextSelection,
	},
}

// entityTextSelection selects a comment's or review's raw text, only when
// action text is requested.
const entityTextSelection = "body @include(if: $text)"

// entityCommentNodes selects a comment's action members.
const entityCommentNodes = "id url createdAt lastEditedAt author " + entityActorSelection + " editor " + entityActorSelection + " " + entityTextSelection

// changeProposalCollections replaces entries of entityCollections for a pull
// request.
var changeProposalCollections = map[entityacquire.Need]entityCollection{
	// A pull request's comments are its unthreaded conversation comments and
	// the comments of its review threads, read in the same response. A
	// review-thread comment's state tells a pending review's draft, which is
	// not yet an action, from a submitted one. Comment edits are not shown to
	// advance updatedAt, so every connection must fit in one page.
	entityacquire.NeedComments: {
		field: "comments", counted: true, singlePage: true, extraWitnesses: true, text: true,
		nodes: entityCommentNodes,
		extra: "reviewThreads(first: $first) { totalCount pageInfo { hasNextPage } nodes { id comments(first: $first) { totalCount pageInfo { hasNextPage } nodes { state " + entityCommentNodes + " } } } }",
	},
}

// entityCollectionFor returns how need is read for an entity of kind.
func entityCollectionFor(need entityacquire.Need, kind normentity.Kind) (entityCollection, bool) {
	if kind == normentity.KindChangeProposal {
		if coll, ok := changeProposalCollections[need]; ok {
			return coll, true
		}
	}
	coll, ok := entityCollections[need]
	return coll, ok
}

// gqlEntityConn is one page of a collection connection.
type gqlEntityConn struct {
	TotalCount *int `json:"totalCount"`
	PageInfo   struct {
		HasNextPage     bool   `json:"hasNextPage"`
		EndCursor       string `json:"endCursor"`
		HasPreviousPage bool   `json:"hasPreviousPage"`
		StartCursor     string `json:"startCursor"`
	} `json:"pageInfo"`
	Nodes []gqlEntityNode `json:"nodes"`
}

// fitsOnePage reports whether a forward counted connection page holds the
// whole connection.
func (c *gqlEntityConn) fitsOnePage() bool {
	return !c.PageInfo.HasNextPage && c.TotalCount != nil && *c.TotalCount == len(c.Nodes)
}

// gqlReviewSubject is a requested reviewer: an actor or a team.
type gqlReviewSubject struct {
	gqlEntityActor
	Name string `json:"name"`
}

type gqlEntityNode struct {
	gqlEntityActor
	Name   string `json:"name"`
	Path   string `json:"path"`
	Commit *struct {
		OID string `json:"oid"`
	} `json:"commit"`
	ID        string          `json:"id"`
	Content   string          `json:"content"`
	CreatedAt string          `json:"createdAt"`
	User      *gqlEntityActor `json:"user"`
	Actor     *gqlEntityActor `json:"actor"`
	Label     *struct {
		Name string `json:"name"`
	} `json:"label"`
	State             string            `json:"state"`
	SubmittedAt       string            `json:"submittedAt"`
	Author            *gqlEntityActor   `json:"author"`
	RequestedReviewer *gqlReviewSubject `json:"requestedReviewer"`
	URL               string            `json:"url"`
	LastEditedAt      *string           `json:"lastEditedAt"`
	Editor            *gqlEntityActor   `json:"editor"`
	// Body is a comment's or review's raw text, which only the
	// content-safety filter may expose.
	Body *string `json:"body"`
	// Comments is a review thread's comments connection.
	Comments *gqlEntityConn `json:"comments"`
}

// ReadPage reads one page of one collection.
func (a *EntityAdapter) ReadPage(ctx context.Context, req entityacquire.PageRequest) (*entityacquire.Page, error) {
	if a.sourceID == "" {
		return nil, errors.New("github entity page read: base not read")
	}
	if req.Kind != a.kind {
		return nil, fmt.Errorf("github entity page read: kind %s does not match entity kind %s", req.Kind, a.kind)
	}
	if !req.Need.AppliesTo(a.kind) {
		return nil, fmt.Errorf("%w: github %s %s", entityacquire.ErrUnsupported, a.kind, req.Need)
	}
	if req.Need == entityacquire.NeedThreads && a.kind == normentity.KindWorkItem {
		// Issue comments are unthreaded, so an issue has no threads at any
		// revision (normalized-entity v1). No provider read is needed.
		return &entityacquire.Page{
			Members:  &normentity.Entity{Threads: normentity.List[normentity.Thread]{Known: []normentity.Thread{}}},
			Revision: a.revision,
		}, nil
	}
	coll, ok := entityCollectionFor(req.Need, a.kind)
	if !ok {
		return nil, fmt.Errorf("%w: github %s %s", entityacquire.ErrUnsupported, a.kind, req.Need)
	}
	if req.Cursor == entityLimitCursor {
		err, ok := a.capped[req.Need]
		if !ok {
			return nil, fmt.Errorf("github entity %s read: no provider limit pending", req.Need)
		}
		return nil, err
	}
	delete(a.capped, req.Need)
	typename, revField := "Issue", ""
	if a.kind == normentity.KindChangeProposal {
		typename, revField = "PullRequest", "headRefOid"
	}
	count := ""
	if coll.counted {
		count = "totalCount"
	}
	window, pageInfo := "first: $first, after: $cursor", "hasNextPage endCursor"
	if coll.backward {
		window, pageInfo = "last: $first, before: $cursor", "hasPreviousPage startCursor"
	}
	extra := ""
	if coll.extra != "" {
		extra = "extra: " + coll.extra
	}
	vars := map[string]any{
		"owner":  a.owner,
		"name":   a.repo,
		"number": a.number,
		"first":  entityPageSize,
	}
	textVar := ""
	if coll.text {
		// GraphQL rejects a declared variable the query does not use, so
		// $text is declared only for collections that select text.
		textVar = ", $text: Boolean!"
		vars["text"] = a.text
	}
	q := fmt.Sprintf(`query($owner: String!, $name: String!, $number: Int!, $first: Int!, $cursor: String%s) {
	repository(owner: $owner, name: $name) {
		issueOrPullRequest(number: $number) {
			__typename
			... on %s {
				id
				updatedAt
				%s
				conn: %s(%s%s) {
					%s
					pageInfo { %s }
					nodes { %s }
				}
				%s
			}
		}
	}
}`, textVar, typename, revField, coll.field, coll.args, window, count, pageInfo, coll.nodes, extra)
	var cursor any
	if req.Cursor != "" {
		cursor = req.Cursor
	}
	vars["cursor"] = cursor
	var out struct {
		Data struct {
			Repository *struct {
				IssueOrPullRequest *struct {
					Typename   string         `json:"__typename"`
					ID         string         `json:"id"`
					UpdatedAt  string         `json:"updatedAt"`
					HeadRefOid string         `json:"headRefOid"`
					Conn       *gqlEntityConn `json:"conn"`
					Extra      *gqlEntityConn `json:"extra"`
				} `json:"issueOrPullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	err := a.query(ctx, q, vars, &out)
	if err != nil {
		return nil, fmt.Errorf("github entity %s read: %w", req.Need, err)
	}
	r := out.Data.Repository
	if r == nil || r.IssueOrPullRequest == nil {
		return nil, fmt.Errorf("github entity %s read: %w", req.Need, forge.ErrNotFound)
	}
	g := r.IssueOrPullRequest
	if g.ID != a.sourceID {
		return nil, fmt.Errorf("github entity %s read: entity %q is not the base entity %q", req.Need, g.ID, a.sourceID)
	}
	if g.Conn == nil {
		return nil, fmt.Errorf("github entity %s read: no %s connection", req.Need, coll.field)
	}
	spanErr := fmt.Errorf("%w: github %s span more than one page, and changes to them do not advance the source revision", entityacquire.ErrLimit, req.Need)
	var extraNodes []gqlEntityNode
	extraPartial := false
	if coll.extra != "" {
		if g.Extra == nil {
			return nil, fmt.Errorf("github entity %s read: no second connection", req.Need)
		}
		fits := g.Conn.fitsOnePage() && g.Extra.fitsOnePage()
		for _, n := range g.Extra.Nodes {
			if n.Comments != nil && !n.Comments.fitsOnePage() {
				fits = false
			}
		}
		if !fits && !coll.extraWitnesses {
			// A member's standing depends on both connections, so no member
			// of a partial read is a sound witness.
			return nil, spanErr
		}
		extraNodes, extraPartial = g.Extra.Nodes, !fits
	}
	page := &entityacquire.Page{Revision: entityRevision(a.kind, g.UpdatedAt, g.HeadRefOid)}
	more, next := g.Conn.PageInfo.HasNextPage, g.Conn.PageInfo.EndCursor
	if coll.backward {
		more, next = g.Conn.PageInfo.HasPreviousPage, g.Conn.PageInfo.StartCursor
	}
	if more {
		if next == "" {
			return nil, fmt.Errorf("github entity %s read: next page without a cursor", req.Need)
		}
		page.Next = next
	}
	if req.Cursor == "" {
		a.seen[req.Need] = 0
		if req.Need == entityacquire.NeedLabelApplications {
			clear(a.labelEvents)
		}
	}
	page.Members, err = a.entityMembers(req.Need, g.Conn.Nodes, extraNodes)
	if err != nil {
		return nil, fmt.Errorf("github entity %s read: %w", req.Need, err)
	}

	a.seen[req.Need] += len(g.Conn.Nodes)
	if coll.counted && page.Next == "" {
		total := g.Conn.TotalCount
		if total == nil {
			return nil, fmt.Errorf("github entity %s read: no total count", req.Need)
		}
		if a.seen[req.Need] != *total {
			// Keep the members just read as witnesses: hand them back with a
			// continuation, and report the limit on the following read.
			a.capped[req.Need] = fmt.Errorf("%w: github returned %d of %d %s", entityacquire.ErrLimit, a.seen[req.Need], *total, req.Need)
			page.Next = entityLimitCursor
		}
	}
	if (coll.singlePage && page.Next != "" && page.Next != entityLimitCursor) || (extraPartial && page.Next != entityLimitCursor) {
		// Keep this page's members as witnesses; the rest of the read could
		// not be shown consistent with them.
		a.capped[req.Need] = spanErr
		page.Next = entityLimitCursor
	}
	return page, nil
}

// entityMembers builds the page fragment for need from the page's nodes and
// the nodes of its second connection, if any.
func (a *EntityAdapter) entityMembers(need entityacquire.Need, nodes, extra []gqlEntityNode) (*normentity.Entity, error) {
	frag := &normentity.Entity{}
	switch need {
	case entityacquire.NeedLabels:
		names := make([]string, 0, len(nodes))
		for _, n := range nodes {
			if n.Name == "" {
				return nil, errors.New("label without a name")
			}
			names = append(names, n.Name)
		}
		frag.Labels.Known = names
	case entityacquire.NeedAssignees:
		actors := make([]normentity.Actor, 0, len(nodes))
		for _, n := range nodes {
			actor := n.gqlEntityActor
			a, _ := entityActor(&actor).Value()
			actors = append(actors, a)
		}
		frag.Assignees.Known = actors
	case entityacquire.NeedChangedFiles:
		files := make([]normentity.ChangedFile, 0, len(nodes))
		for _, n := range nodes {
			if !safeRepoPath(n.Path) {
				return nil, fmt.Errorf("unsafe changed file path %q", n.Path)
			}
			// Patches are acquired separately and pass the content-safety
			// filter, which this adapter does not run.
			files = append(files, normentity.ChangedFile{Path: n.Path, Patch: normentity.Unknown[string](normentity.ReasonUnsupported)})
		}
		frag.ChangeProposal = normentity.Known(normentity.ChangeProposal{ChangedFiles: normentity.List[normentity.ChangedFile]{Known: files}})
	case entityacquire.NeedCommits:
		shas := make([]string, 0, len(nodes))
		for _, n := range nodes {
			if n.Commit == nil || n.Commit.OID == "" {
				return nil, errors.New("commit without an ID")
			}
			shas = append(shas, n.Commit.OID)
		}
		frag.ChangeProposal = normentity.Known(normentity.ChangeProposal{Commits: normentity.List[string]{Known: shas}})
	case entityacquire.NeedReactions:
		reactions := make([]normentity.Reaction, 0, len(nodes))
		for _, n := range nodes {
			if n.ID == "" {
				return nil, errors.New("reaction without an ID")
			}
			reactions = append(reactions, normentity.Reaction{
				ID:        n.ID,
				Content:   reactionContent(n.Content),
				Actor:     recordActor(n.User),
				CreatedAt: entityTimestamp(n.CreatedAt),
			})
		}
		frag.Reactions.Known = reactions
	case entityacquire.NeedLabelApplications:
		apps, err := a.labelApplications(nodes)
		if err != nil {
			return nil, err
		}
		frag.LabelApplications.Known = apps
	case entityacquire.NeedCurrentApprovals:
		approvals, err := currentApprovals(nodes)
		if err != nil {
			return nil, err
		}
		frag.CurrentApprovals.Known = approvals
	case entityacquire.NeedReviewers:
		reviewers, err := reviewers(nodes, extra)
		if err != nil {
			return nil, err
		}
		frag.Reviewers.Known = reviewers
	case entityacquire.NeedComments:
		comments, err := comments(nodes, extra, a.text)
		if err != nil {
			return nil, err
		}
		frag.Comments.Known = comments
	case entityacquire.NeedReviews:
		reviews, err := reviews(nodes, a.text)
		if err != nil {
			return nil, err
		}
		frag.Reviews.Known = reviews
	}
	return frag, nil
}

// textAction maps the shared members of a body, comment, or review record
// created at createdAt. The actor is the source-authenticated editor of the
// current revision when the record was edited, otherwise its author: an
// edited record never borrows its author's attribution. When withText is set
// the text is the record's filtered current text and the command is derived
// from it; otherwise both are unknown with reason not_loaded.
func textAction(n gqlEntityNode, createdAt string, withText bool) (normentity.TextAction, error) {
	if n.ID == "" {
		return normentity.TextAction{}, errors.New("record without an ID")
	}
	created, ok := entityTimestamp(createdAt).Value()
	if !ok {
		return normentity.TextAction{}, fmt.Errorf("record %q without a valid time", n.ID)
	}
	act := normentity.Action{
		ID:        n.ID,
		CreatedAt: created,
		RevisedAt: normentity.Known(created),
		Actor:     recordActor(n.Author),
		// The entity author is not read with comments or reviews.
		IsEntityAuthor: normentity.Unknown[bool](normentity.ReasonNotLoaded),
	}
	if n.LastEditedAt != nil {
		act.Actor = recordActor(n.Editor)
		revised, ok := entityTimestamp(*n.LastEditedAt).Value()
		switch {
		case !ok:
			act.RevisedAt = normentity.Unknown[normentity.Timestamp](normentity.ReasonFailed)
		case revised < created:
			// An edit before submission (a pending review's) is not a
			// revision time the contract can represent.
			act.RevisedAt = normentity.Unknown[normentity.Timestamp](normentity.ReasonUnsupported)
		default:
			act.RevisedAt = normentity.Known(revised)
		}
	}
	ta := normentity.TextAction{
		Action:  act,
		Text:    normentity.Unknown[string](normentity.ReasonNotLoaded),
		Command: normentity.Unknown[string](normentity.ReasonNotLoaded),
	}
	if withText {
		ta.Text = normentity.Unknown[string](normentity.ReasonFailed)
		if n.Body != nil {
			ta.Text = filteredText(*n.Body, security.MaxEntityTextBytes)
		}
		// An unknown text leaves the command unknown for the same reason.
		ta.Command = ta.Text
		if text, ok := ta.Text.Value(); ok {
			ta.Command = normentity.CommandToken(text)
		}
	}
	return ta, nil
}

// filteredText passes the complete raw source text through the content-safety
// pipeline. Only a complete filtered value within bound is known: a rejected
// source is unknown with reason failed, and an oversized one is unknown with
// reason partial, because only a bounded prefix could be represented.
func filteredText(raw string, bound int) normentity.Field[string] {
	switch r := security.FilterEntityText(raw, bound); r.Status {
	case security.TextAccepted:
		return normentity.Known(r.Text)
	case security.TextOversized:
		return normentity.Unknown[string](normentity.ReasonPartial)
	}
	return normentity.Unknown[string](normentity.ReasonFailed)
}

// entityTitle maps the filtered title. A known title is nonempty, so a title
// that is missing or filters to the empty string is unknown.
func entityTitle(raw *string) normentity.Field[string] {
	if raw == nil {
		return normentity.Unknown[string](normentity.ReasonFailed)
	}
	title := filteredText(*raw, security.MaxEntityTitleBytes)
	if v, ok := title.Value(); ok && v == "" {
		return normentity.Unknown[string](normentity.ReasonFailed)
	}
	return title
}

// entityBody maps the body action: the issue or pull request itself, created
// with the entity, with its source ID and its current editor's provenance.
func entityBody(g *gqlEntityBase, withText bool) normentity.Field[normentity.TextAction] {
	n := gqlEntityNode{Author: g.BodyAuthor, LastEditedAt: g.LastEditedAt, Editor: g.Editor, Body: g.Body}
	n.ID = g.ID
	ta, err := textAction(n, g.CreatedAt, withText)
	if err != nil {
		return normentity.Unknown[normentity.TextAction](normentity.ReasonFailed)
	}
	return normentity.Known(ta)
}

// compareActions orders actions by creation time, then ID in byte order.
func compareActions(x, y normentity.Action) int {
	if c := strings.Compare(string(x.CreatedAt), string(y.CreatedAt)); c != 0 {
		return c
	}
	return strings.Compare(x.ID, y.ID)
}

// comments maps unthreaded comments and the comments of review threads,
// sorted by creation time, then ID. A pending review's draft comment is not
// yet an action, so it is left out.
func comments(nodes, threads []gqlEntityNode, withText bool) ([]normentity.Comment, error) {
	out := make([]normentity.Comment, 0, len(nodes))
	add := func(n gqlEntityNode, threadID normentity.Field[string]) error {
		ta, err := textAction(n, n.CreatedAt, withText)
		if err != nil {
			return fmt.Errorf("comment: %w", err)
		}
		c := normentity.Comment{TextAction: ta, ThreadID: threadID, URL: normentity.Unknown[string](normentity.ReasonFailed)}
		if n.URL != "" {
			c.URL = normentity.Known(n.URL)
		}
		out = append(out, c)
		return nil
	}
	for _, n := range nodes {
		if err := add(n, normentity.Null[string]()); err != nil {
			return nil, err
		}
	}
	for _, t := range threads {
		if t.ID == "" || t.Comments == nil {
			return nil, errors.New("review thread without an ID or comments")
		}
		for _, n := range t.Comments.Nodes {
			switch n.State {
			case "SUBMITTED":
			case "PENDING":
				continue
			default:
				// An unknown state may be a draft or a submitted comment.
				return nil, fmt.Errorf("review-thread comment %q has unexpected state %q", n.ID, n.State)
			}
			if err := add(n, normentity.Known(t.ID)); err != nil {
				return nil, err
			}
		}
	}
	slices.SortStableFunc(out, func(x, y normentity.Comment) int { return compareActions(x.Action, y.Action) })
	return out, nil
}

// reviewStates maps a submitted GitHub review state to a review disposition.
var reviewStates = map[string]normentity.ReviewState{
	"APPROVED":          normentity.ReviewApproved,
	"CHANGES_REQUESTED": normentity.ReviewChangesRequested,
	"COMMENTED":         normentity.ReviewCommented,
	"DISMISSED":         normentity.ReviewDismissed,
}

// reviews maps a pull request's submitted reviews, created at submission and
// sorted by submission time, then ID. GitHub orders reviews by creation, which
// for a review drafted while pending precedes its submission.
func reviews(nodes []gqlEntityNode, withText bool) ([]normentity.Review, error) {
	out := make([]normentity.Review, 0, len(nodes))
	for _, n := range nodes {
		if n.State == "PENDING" {
			// The query selects submitted reviews only; a pending review is
			// not an action.
			return nil, errors.New("pending review among submitted reviews")
		}
		ta, err := textAction(n, n.SubmittedAt, withText)
		if err != nil {
			return nil, fmt.Errorf("review: %w", err)
		}
		state := normentity.Unknown[normentity.ReviewState](normentity.ReasonUnsupported)
		if st, ok := reviewStates[n.State]; ok {
			state = normentity.Known(st)
		}
		out = append(out, normentity.Review{TextAction: ta, ReviewState: state})
	}
	slices.SortStableFunc(out, func(x, y normentity.Review) int { return compareActions(x.Action, y.Action) })
	return out, nil
}

// currentApprovals returns the approvals among the latest opinionated review
// of each user, sorted by actor ID.
func currentApprovals(nodes []gqlEntityNode) ([]normentity.CurrentApproval, error) {
	approvals := make([]normentity.CurrentApproval, 0, len(nodes))
	ids := map[string]bool{}
	for _, n := range nodes {
		switch n.State {
		case "APPROVED":
		case "CHANGES_REQUESTED", "COMMENTED", "DISMISSED":
			continue
		default:
			// A pending review is not submitted, and an unknown state may
			// be an approval: either could hide the user's current one.
			return nil, fmt.Errorf("unexpected latest review state %q", n.State)
		}
		actor := recordActor(n.Author)
		if id, ok := actor.ID.Value(); ok {
			if ids[id] {
				return nil, fmt.Errorf("more than one current approval by actor %s", id)
			}
			ids[id] = true
		}
		approvals = append(approvals, normentity.CurrentApproval{
			Actor:      actor,
			ApprovedAt: entityTimestamp(n.SubmittedAt),
			// The entity author is not read with reviews.
			IsEntityAuthor: normentity.Unknown[bool](normentity.ReasonNotLoaded),
		})
	}
	slices.SortStableFunc(approvals, func(x, y normentity.CurrentApproval) int {
		return compareActorIDs(x.Actor, y.Actor)
	})
	return approvals, nil
}

// reviewerStates maps a submitted GitHub review state to a reviewer standing.
var reviewerStates = map[string]normentity.ReviewerState{
	"APPROVED":          normentity.ReviewerApproved,
	"CHANGES_REQUESTED": normentity.ReviewerChangesRequested,
	"COMMENTED":         normentity.ReviewerReviewed,
	"DISMISSED":         normentity.ReviewerDismissed,
}

// reviewers merges the current review requests with each user's latest
// submitted review, sorted by subject kind, then ID. A requested reviewer
// with no submitted review is unreviewed. One whose review was requested
// again after a submitted review has an unknown standing: the request does
// not withdraw the earlier review, and GitHub reports no combined state. A
// subject whose kind or ID is unresolved cannot be matched across the two
// connections, so its standing is unknown too.
func reviewers(requests, latest []gqlEntityNode) ([]normentity.Reviewer, error) {
	out := make([]normentity.Reviewer, 0, len(requests)+len(latest))
	// index maps a subject's kind and ID to its position in out.
	index := map[[2]string]int{}
	add := func(r normentity.Reviewer) error {
		kind, kok := r.Subject.Kind.Value()
		id, iok := r.Subject.ID.Value()
		if !kok || !iok {
			r.State = normentity.Unknown[normentity.ReviewerState](normentity.ReasonUnsupported)
			out = append(out, r)
			return nil
		}
		key := [2]string{string(kind), id}
		if _, dup := index[key]; dup {
			return fmt.Errorf("duplicate reviewer %s %s", kind, id)
		}
		index[key] = len(out)
		out = append(out, r)
		return nil
	}
	for _, n := range requests {
		s := n.RequestedReviewer
		var subject normentity.ReviewerSubject
		switch {
		case s == nil:
			// A deleted account or a reviewer GitHub does not report.
			subject.Actor = recordActor(nil)
		case s.Typename == "Team":
			if s.DatabaseID == nil || *s.DatabaseID <= 0 {
				return nil, errors.New("team reviewer without an ID")
			}
			subject.Actor = normentity.Actor{
				ID:   normentity.Known(strconv.FormatInt(*s.DatabaseID, 10)),
				Kind: normentity.Known(normentity.ActorTeam),
			}
			subject.Name = normentity.Unknown[string](normentity.ReasonUnsupported)
			if s.Name != "" {
				subject.Name = normentity.Known(s.Name)
			}
		default:
			subject.Actor = recordActor(&s.gqlEntityActor)
		}
		if err := add(normentity.Reviewer{Subject: subject, State: normentity.Known(normentity.ReviewerUnreviewed)}); err != nil {
			return nil, err
		}
	}
	requested := len(out)
	for _, n := range latest {
		if n.State == "PENDING" {
			// A pending review is not submitted, so it gives no standing.
			return nil, errors.New("pending review among latest submitted reviews")
		}
		state := normentity.Unknown[normentity.ReviewerState](normentity.ReasonUnsupported)
		if st, ok := reviewerStates[n.State]; ok {
			state = normentity.Known(st)
		}
		actor := recordActor(n.Author)
		kind, _ := actor.Kind.Value()
		id, _ := actor.ID.Value()
		// Only resolved subjects are indexed, so a match is resolved.
		if i, ok := index[[2]string{string(kind), id}]; ok && i < requested {
			out[i].State = normentity.Unknown[normentity.ReviewerState](normentity.ReasonUnsupported)
			continue
		}
		if err := add(normentity.Reviewer{Subject: normentity.ReviewerSubject{Actor: actor}, State: state}); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(out, func(x, y normentity.Reviewer) int {
		return compareSubjects(x.Subject.Actor, y.Subject.Actor)
	})
	return out, nil
}

// compareSubjects orders reviewer subjects by kind, then ID. Subjects whose
// kind or ID is unresolved follow, in their source order.
func compareSubjects(x, y normentity.Actor) int {
	xk, xkok := x.Kind.Value()
	yk, ykok := y.Kind.Value()
	_, xiok := x.ID.Value()
	_, yiok := y.ID.Value()
	xok, yok := xkok && xiok, ykok && yiok
	switch {
	case xok && yok && xk != yk:
		return strings.Compare(string(xk), string(yk))
	case xok && yok:
		return compareActorIDs(x, y)
	case xok:
		return -1
	case yok:
		return 1
	}
	return 0
}

// compareActorIDs orders actors by ID in byte order. Actors whose ID is
// unresolved follow, in their source order.
func compareActorIDs(x, y normentity.Actor) int {
	xid, xok := x.ID.Value()
	yid, yok := y.ID.Value()
	switch {
	case xok && yok:
		return strings.Compare(xid, yid)
	case xok:
		return -1
	case yok:
		return 1
	}
	return 0
}

// labelApplications returns the most recent application of each currently
// applied label among one page of label events. Pages are read newest first
// and GitHub orders a page's events oldest first, so the page is walked in
// reverse: the first event seen for a label is its most recent one. A label
// whose most recent event removed it is not currently applied.
func (a *EntityAdapter) labelApplications(nodes []gqlEntityNode) ([]normentity.LabelApplication, error) {
	apps := make([]normentity.LabelApplication, 0, len(nodes))
	for i := len(nodes) - 1; i >= 0; i-- {
		n := nodes[i]
		if n.Typename != "LabeledEvent" && n.Typename != "UnlabeledEvent" {
			return nil, fmt.Errorf("unexpected label event type %q", n.Typename)
		}
		if n.ID == "" || n.Label == nil || n.Label.Name == "" {
			// The event cannot be tied to a label, so the most recent
			// event of a current label may be unknown.
			return nil, errors.New("label event without an ID or label")
		}
		created, ok := entityTimestamp(n.CreatedAt).Value()
		if !ok {
			return nil, fmt.Errorf("label event %q without a valid time", n.ID)
		}
		name := n.Label.Name
		if a.labelEvents[name] {
			continue
		}
		a.labelEvents[name] = true
		if n.Typename == "UnlabeledEvent" {
			continue
		}
		apps = append(apps, normentity.LabelApplication{
			Action: normentity.Action{
				ID:        n.ID,
				CreatedAt: created,
				// A label application is never revised.
				RevisedAt: normentity.Known(created),
				Actor:     recordActor(n.Actor),
				// The entity author is not read with label events.
				IsEntityAuthor: normentity.Unknown[bool](normentity.ReasonNotLoaded),
			},
			Label: normentity.Known(name),
		})
	}
	return apps, nil
}

// reactionContents maps GitHub GraphQL reaction content to the REST names
// the normalized entity uses.
var reactionContents = map[string]string{
	"THUMBS_UP": "+1", "THUMBS_DOWN": "-1", "LAUGH": "laugh", "HOORAY": "hooray",
	"CONFUSED": "confused", "HEART": "heart", "ROCKET": "rocket", "EYES": "eyes",
}

func reactionContent(s string) normentity.Field[string] {
	if c, ok := reactionContents[s]; ok {
		return normentity.Known(c)
	}
	return normentity.Unknown[string](normentity.ReasonUnsupported)
}

// query runs one GraphQL query and decodes the response into out. A GitHub
// rate limit is reported as [entityacquire.ErrLimit].
func (a *EntityAdapter) query(ctx context.Context, q string, vars map[string]any, out any) error {
	resp, err := a.c.post(ctx, a.c.graphqlEndpoint(), map[string]any{"query": q, "variables": vars})
	if err != nil {
		if IsRateLimitError(err) {
			return fmt.Errorf("%w: %w", entityacquire.ErrLimit, err)
		}
		return err
	}
	var body struct {
		Errors []graphQLError `json:"errors"`
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	if len(body.Errors) > 0 {
		e := &body.Errors[0]
		if e.Type == "RATE_LIMITED" {
			return fmt.Errorf("%w: %w", entityacquire.ErrLimit, e)
		}
		return e
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// entityRevision is the source revision of a read: the entity's updatedAt,
// and for a pull request also its head commit, which a push changes.
func entityRevision(kind normentity.Kind, updatedAt, headOID string) string {
	if updatedAt == "" || (kind == normentity.KindChangeProposal && headOID == "") {
		return ""
	}
	if kind == normentity.KindChangeProposal {
		return updatedAt + "@" + headOID
	}
	return updatedAt
}

func entityKind(typename string) (normentity.Kind, error) {
	switch typename {
	case "Issue":
		return normentity.KindWorkItem, nil
	case "PullRequest":
		return normentity.KindChangeProposal, nil
	}
	return "", fmt.Errorf("unsupported entity type %q", typename)
}

func entityState(kind normentity.Kind, s string) normentity.Field[normentity.State] {
	switch {
	case s == "OPEN":
		return normentity.Known(normentity.StateOpen)
	case s == "CLOSED":
		return normentity.Known(normentity.StateClosed)
	case s == "MERGED" && kind == normentity.KindChangeProposal:
		return normentity.Known(normentity.StateMerged)
	}
	return normentity.Unknown[normentity.State](normentity.ReasonUnsupported)
}

// entityTimestamp converts a GitHub timestamp to the normalized form.
func entityTimestamp(s string) normentity.Field[normentity.Timestamp] {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return normentity.Unknown[normentity.Timestamp](normentity.ReasonFailed)
	}
	return normentity.Known(normentity.Timestamp(t.UTC().Format("2006-01-02T15:04:05.000000000Z")))
}

// entityActor maps a GitHub actor to the shared actor shape. Roles are left
// unknown: the authorized entity view resolves them.
func entityActor(g *gqlEntityActor) normentity.Field[normentity.Actor] {
	if g == nil {
		// A deleted account or an actor GitHub does not report.
		return normentity.Unknown[normentity.Actor](normentity.ReasonUnsupported)
	}
	a := normentity.Actor{
		ID:           normentity.Unknown[string](normentity.ReasonUnsupported),
		Login:        normentity.Null[string](),
		Kind:         normentity.Unknown[normentity.ActorKind](normentity.ReasonUnsupported),
		Role:         normentity.Unknown[normentity.Role](normentity.ReasonNotLoaded),
		RoleVerified: normentity.Unknown[bool](normentity.ReasonNotLoaded),
	}
	if g.Login != "" {
		a.Login = normentity.Known(g.Login)
	}
	switch g.Typename {
	case "User":
		a.Kind = normentity.Known(normentity.ActorHuman)
	case "Bot":
		a.Kind = normentity.Known(normentity.ActorBot)
		a.Role = normentity.Known(normentity.RoleNone)
		a.BotRole = normentity.Unknown[string](normentity.ReasonNotLoaded)
	default:
		return normentity.Known(a)
	}
	if g.DatabaseID != nil && *g.DatabaseID > 0 {
		a.ID = normentity.Known(strconv.FormatInt(*g.DatabaseID, 10))
	}
	return normentity.Known(a)
}

// recordActor maps the actor of a reaction or action record, which always
// carries an actor. An actor GitHub does not report has every attribute
// unresolved, so the authorized entity view cannot admit it.
func recordActor(g *gqlEntityActor) normentity.Actor {
	if a, ok := entityActor(g).Value(); ok {
		return a
	}
	return normentity.Actor{
		ID:           normentity.Unknown[string](normentity.ReasonUnsupported),
		Login:        normentity.Unknown[string](normentity.ReasonUnsupported),
		Kind:         normentity.Unknown[normentity.ActorKind](normentity.ReasonUnsupported),
		Role:         normentity.Unknown[normentity.Role](normentity.ReasonNotLoaded),
		RoleVerified: normentity.Unknown[bool](normentity.ReasonNotLoaded),
	}
}

func entityLifecycle(kind normentity.Kind, state normentity.Field[normentity.State], g *gqlEntityBase) normentity.Lifecycle {
	var l normentity.Lifecycle
	s, ok := state.Value()
	switch {
	case !ok:
		l.ClosedAt = normentity.Unknown[normentity.Timestamp](normentity.ReasonUnsupported)
		l.ClosedBy = normentity.Unknown[normentity.Actor](normentity.ReasonUnsupported)
	case s == normentity.StateOpen:
		l.ClosedAt, l.ClosedBy = normentity.Null[normentity.Timestamp](), normentity.Null[normentity.Actor]()
	default:
		l.ClosedAt = normentity.Unknown[normentity.Timestamp](normentity.ReasonFailed)
		if g.ClosedAt != nil {
			l.ClosedAt = entityTimestamp(*g.ClosedAt)
		}
		l.ClosedBy = entityCloser(l.ClosedAt, g.ClosedEvents)
	}
	if kind != normentity.KindChangeProposal {
		return l
	}
	switch {
	case !ok:
		l.MergedAt = normentity.Unknown[normentity.Timestamp](normentity.ReasonUnsupported)
		l.MergedBy = normentity.Unknown[normentity.Actor](normentity.ReasonUnsupported)
	case s != normentity.StateMerged:
		l.MergedAt, l.MergedBy = normentity.Null[normentity.Timestamp](), normentity.Null[normentity.Actor]()
	default:
		l.MergedAt = normentity.Unknown[normentity.Timestamp](normentity.ReasonFailed)
		if g.MergedAt != nil {
			l.MergedAt = entityTimestamp(*g.MergedAt)
		}
		l.MergedBy = entityActor(g.MergedBy)
	}
	return l
}

// entityCloser maps the actor of the entity's current close: the actor of
// its most recent ClosedEvent, read in the same response, when that event
// occurred at the entity's close time. Otherwise the event cannot be tied to
// the current close (there may be none, or the close time is unresolved), so
// the actor stays unknown rather than being inferred.
func entityCloser(closedAt normentity.Field[normentity.Timestamp], events *gqlClosedEvents) normentity.Field[normentity.Actor] {
	unresolved := normentity.Unknown[normentity.Actor](normentity.ReasonFailed)
	at, ok := closedAt.Value()
	if !ok || events == nil || len(events.Nodes) != 1 || events.Nodes[0].Typename != "ClosedEvent" {
		return unresolved
	}
	ev := events.Nodes[0]
	if t, ok := entityTimestamp(ev.CreatedAt).Value(); !ok || t != at {
		return unresolved
	}
	return entityActor(ev.Actor)
}

func entityWorkItem(g *gqlEntityBase) normentity.Field[normentity.WorkItem] {
	w := normentity.WorkItem{
		SourceStatus: normentity.Known(normentity.SourceStatus{
			Name:     normentity.Known(g.State),
			Category: normentity.Unknown[string](normentity.ReasonUnsupported),
		}),
		IssueType:   normentity.Unknown[normentity.IssueType](normentity.ReasonUnsupported),
		StateReason: normentity.Null[string](),
	}
	if g.State == "" {
		w.SourceStatus = normentity.Unknown[normentity.SourceStatus](normentity.ReasonFailed)
	}
	if g.StateReason != nil && *g.StateReason != "" {
		w.StateReason = normentity.Known(strings.ToLower(*g.StateReason))
	}
	return normentity.Known(w)
}

func entityChangeProposal(g *gqlEntityBase) normentity.Field[normentity.ChangeProposal] {
	if g.BaseRepository == nil || g.BaseRepository.NameWithOwner == "" || g.BaseRefName == "" || g.HeadRefName == "" || g.HeadRefOid == "" {
		return normentity.Unknown[normentity.ChangeProposal](normentity.ReasonFailed)
	}
	cp := normentity.ChangeProposal{
		BaseRepository: normentity.Known(strings.ToLower(g.BaseRepository.NameWithOwner)),
		HeadRepository: normentity.Null[string](),
		BaseRef:        normentity.Known(g.BaseRefName),
		HeadRef:        normentity.Known(g.HeadRefName),
		HeadSHA:        normentity.Known(g.HeadRefOid),
		IsFork:         normentity.Known(g.IsCrossRepository),
		Draft:          normentity.Known(g.IsDraft),
		// The approval gate needs review decisions and branch rules, which
		// ReadBase reads only for NeedApprovalGate.
		Approval: normentity.Unknown[normentity.Approval](normentity.ReasonNotLoaded),
	}
	if g.HeadRepository != nil {
		cp.HeadRepository = normentity.Known(strings.ToLower(g.HeadRepository.NameWithOwner))
	}
	return normentity.Known(cp)
}

// safeRepoPath reports whether p is a clean repository-relative path.
func safeRepoPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") {
		return false
	}
	if strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
