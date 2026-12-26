package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/entitydiscovery"
	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/normentity"
)

// discoveryAdapterVersion is part of every plan identity. Bump it when the
// way plans are built changes.
const discoveryAdapterVersion = "github-change-proposal-discovery/1"

// Discovery defaults.
const (
	// DefaultDiscoveryPageSize is the REST search page size (its maximum).
	DefaultDiscoveryPageSize = 100
	// DefaultDiscoveryLagMargin is the documented search-index lag margin:
	// the settled boundary is the pass start minus this margin.
	DefaultDiscoveryLagMargin = 5 * time.Minute
	// DefaultDiscoveryPartitionWidth is the creation-time width of one
	// backfill partition.
	DefaultDiscoveryPartitionWidth = 365 * 24 * time.Hour
	// DefaultDiscoveryRequests is the request budget of one pass. GitHub's
	// authenticated search rate limit is 30 requests per minute.
	DefaultDiscoveryRequests = 30
	// DefaultDiscoveryBackfillRequests is the part of the budget reserved
	// for backfill when the freshness frontier cannot reach the oldest
	// partition.
	DefaultDiscoveryBackfillRequests = 8
	// maxDiscoveryQueryDepth is the parenthesis nesting GitHub's advanced
	// issue search accepts. Deeper unions use the shared superset.
	maxDiscoveryQueryDepth = 5
	// maxDiscoveryQueryLength bounds a combined query; longer unions use
	// the shared superset within the trusted scope.
	maxDiscoveryQueryLength = 1024
	// maxBackfillSplit bounds the parts one subdivision level creates.
	maxBackfillSplit = 64
	// minBackfillVisit is the fewest requests a backfill visit needs to make
	// progress into a deep range: one request learns the range's match count
	// and subdivides it, one reads the chosen part. A visit with a single
	// request left can read only the oldest page of its range.
	minBackfillVisit = 2
	// maxBlindSplit bounds the parts one blind subdivision level creates: a
	// level taken without a request to learn the range's size.
	maxBlindSplit = 8
	// maxSearchResults is how many results of one query GitHub search makes
	// reachable by page number.
	maxSearchResults = 1000
	// maxSizeHints bounds the remembered range sizes; the record is
	// dropped when it fills.
	maxSizeHints = 4096
)

// defaultDiscoveryEpoch precedes every GitHub entity: partitions start
// open-ended before it.
var defaultDiscoveryEpoch = time.Date(2008, 1, 1, 0, 0, 0, 0, time.UTC)

// DiscoveryOptions configures a [DiscoveryAdapter].
type DiscoveryOptions struct {
	// Host is the canonical web host of the connection, for example
	// github.com. Scopes on another host are unsupported: the client's
	// credential is bound to this endpoint.
	Host string
	// CredentialScope identifies the discovery credential binding of the
	// client this adapter uses. The adapter plans only scopes whose
	// CredentialScope equals it, so results fetched with the client's token
	// are never attributed to another credential scope.
	CredentialScope string
	// AdvancedSearch records that the host's advanced issue search (Boolean
	// OR and parentheses) has been verified. Without it, a union that needs
	// Boolean operators is enumerated as the shared superset within the
	// trusted scope and checked per selection; Boolean text is never sent
	// to legacy search.
	AdvancedSearch bool
	// PageSize, LagMargin, PartitionWidth, and Epoch override the defaults.
	// A PageSize that does not divide the 1,000-result search cap is
	// rounded down to the nearest divisor, so the last page that fits
	// under the cap is always a whole page.
	PageSize       int
	LagMargin      time.Duration
	PartitionWidth time.Duration
	Epoch          time.Time
}

// DiscoveryAdapter is the GitHub change-proposal (pull request) adapter for
// combined entity-source discovery (ADR 0149, entity discovery v1). It
// implements [entitydiscovery.Adapter].
//
// Plan combines every effective selection in one discovery scope into one
// logical search, `repo:<owner>/<repo> is:pr (<sel1> OR <sel2> ...)`, with
// explicit grouping. When the union cannot be sent natively (legacy search
// mode with a disjunction, a created: qualifier that would conflict with the
// traversal bounds in legacy mode, or a query beyond the nesting or length
// limits) it enumerates the shared superset — the scope and kind guards
// only — and checks each selection locally. It never drops a condition or
// searches per harness.
//
// Execute runs one pass:
//
//  1. A freshness probe requests the most recently updated candidates
//     first and routes them before any other page is fetched. It never
//     establishes coverage.
//  2. Incomplete partitions held for in-memory retry are visited.
//  3. The main traversal walks the whole scope newest-created first with
//     keyset bounds over the immutable creation time (`created:<=K`,
//     inclusive, duplicates removed by canonical identity). Only the first
//     page of each request is read, so the 1,000-result search cap never
//     applies; the last request fits in one page. Partitions are fixed
//     creation-time windows, exhaustive by construction (open-ended at both
//     ends); a window is complete once the traversal has passed below it.
//  4. With the budget left, backfill visits windows beyond the frontier in
//     a rotation derived from the trusted clock slot. A window too large
//     for one visit is subdivided into equal time parts sized from the
//     provider's match count, and the part is chosen by the same slot, so
//     every part is traversed exhaustively within a bounded number of
//     passes. A visit that cannot afford to learn the size of a part
//     does not guess it: the rotation chooses how many further levels to
//     descend blind, a page among all the search cap reaches, and the sort
//     direction, so a new process for every pass still reaches every match.
//     As an optimisation only, the adapter also remembers in memory the
//     match counts it saw, so a later visit in the same process subdivides
//     a part beyond the cap without a sizing request; the memory never
//     marks a range complete.
//
// A partition is complete only with the end-of-results signal (no next
// link), incomplete_results false, a match count that fits the final page,
// a strictly progressing keyset, and the settled boundary recorded. A rate
// limit stops the pass with rate_limited; other provider errors fail the
// affected partitions.
type DiscoveryAdapter struct {
	c         *LiveClient
	host      string
	credScope string
	advanced  bool
	pageSize  int
	// splitDepth is how many blind subdivision levels isolate a range of
	// one second inside the widest range a window can have.
	splitDepth int
	lag        time.Duration
	width      time.Duration
	epoch      time.Time
	searchURL  string

	// sizeMu guards sizes, the in-memory record of the match counts last seen
	// for backfill ranges larger than one page (keyed by query and range). It
	// only lets a later visit that cannot afford a sizing request subdivide a
	// range beyond search's reach, or read the right pages of one within it.
	// It never marks a range complete and is lost on restart.
	sizeMu sync.Mutex
	sizes  map[string]int
}

var _ entitydiscovery.Adapter = (*DiscoveryAdapter)(nil)

// NewDiscoveryAdapter returns the GitHub change-proposal discovery adapter.
func NewDiscoveryAdapter(c *LiveClient, opts DiscoveryOptions) (*DiscoveryAdapter, error) {
	if c == nil {
		return nil, errors.New("github discovery adapter: no client")
	}
	host := strings.ToLower(strings.TrimSpace(opts.Host))
	if host == "" {
		return nil, errors.New("github discovery adapter: host is required")
	}
	credScope := strings.TrimSpace(opts.CredentialScope)
	if credScope == "" {
		return nil, errors.New("github discovery adapter: credential scope is required")
	}
	a := &DiscoveryAdapter{c: c, host: host, credScope: credScope, advanced: opts.AdvancedSearch, pageSize: opts.PageSize, lag: opts.LagMargin, width: opts.PartitionWidth, epoch: opts.Epoch, searchURL: "/search/issues"}
	if a.pageSize <= 0 || a.pageSize > DefaultDiscoveryPageSize {
		a.pageSize = DefaultDiscoveryPageSize
	}
	for maxSearchResults%a.pageSize != 0 {
		a.pageSize--
	}
	if a.lag <= 0 {
		a.lag = DefaultDiscoveryLagMargin
	}
	if a.width <= 0 {
		a.width = DefaultDiscoveryPartitionWidth
	}
	if a.epoch.IsZero() {
		a.epoch = defaultDiscoveryEpoch
	}
	// Subdivision stops only when a part cannot be split below one second,
	// so no range stays too dense to reach: the widest range is an
	// open-ended window, bounded by two widths plus the lag, or the span
	// from the working start of the window before the epoch to the epoch.
	widest := max(2*a.width+a.lag+2*time.Second, a.epoch.Sub(a.openStart()))
	for span := widest; span >= time.Second; span /= maxBlindSplit {
		a.splitDepth++
	}
	return a, nil
}

// openStart is the working lower bound of the open-ended window before the
// epoch. The epoch is configurable, so entities may predate it by more than
// one width; the bound is therefore the earlier of one width before the epoch
// and the default epoch, which precedes every GitHub entity, so no entity of
// the window lies below the range a split divides.
func (a *DiscoveryAdapter) openStart() time.Time {
	lo := a.epoch.Add(-a.width)
	if lo.After(defaultDiscoveryEpoch) {
		lo = defaultDiscoveryEpoch
	}
	return lo
}

// ghDiscoveryPlan is one combined plan.
type ghDiscoveryPlan struct {
	a     *DiscoveryAdapter
	scope entitydiscovery.Scope
	owner string
	repo  string
	exprs []ghExpr // per selection; nil means unrestricted
	// legacyAmbiguous marks selections whose source query or harness
	// filter repeats a user qualifier under legacy search, whose native
	// result is not reproduced locally. Their membership is unknown.
	legacyAmbiguous []bool
	base            string // scope and kind guards plus the native union, if any
	superset        bool
	identity        string
}

// ghOwnerRe and ghRepoRe are the GitHub identifier grammars for an owner and
// a repository name. The scope repository is interpolated into the search
// expression, so anything outside the grammar (whitespace, control
// characters, quotes, or search punctuation) is rejected.
var (
	ghOwnerRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	ghRepoRe  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// Plan builds the combined plan for scope. Only GitHub change proposals
// are supported; any other provider, kind, host, or an invalid query is
// reported as unsupported.
func (a *DiscoveryAdapter) Plan(scope entitydiscovery.Scope, selections []entitydiscovery.Selection) (entitydiscovery.Plan, error) {
	if scope.Provider != config.ConnectionKindGitHub {
		return nil, fmt.Errorf("%w: provider %q is not GitHub", entitydiscovery.ErrUnsupported, scope.Provider)
	}
	if scope.Kind != config.EntityKindChangeProposal {
		return nil, fmt.Errorf("%w: GitHub discovery supports the %s kind only, not %q", entitydiscovery.ErrUnsupported, config.EntityKindChangeProposal, scope.Kind)
	}
	if !strings.EqualFold(scope.Endpoint, a.host) {
		return nil, fmt.Errorf("%w: scope endpoint %q is not the adapter's host %q", entitydiscovery.ErrUnsupported, scope.Endpoint, a.host)
	}
	if scope.CredentialScope != a.credScope {
		return nil, fmt.Errorf("%w: scope credential scope %q is not the adapter's credential scope %q", entitydiscovery.ErrUnsupported, scope.CredentialScope, a.credScope)
	}
	owner, repo, ok := strings.Cut(scope.Repository, "/")
	if !ok || !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) {
		return nil, fmt.Errorf("%w: repository %q is not a canonical owner/repo path", entitydiscovery.ErrUnsupported, scope.Repository)
	}
	if len(selections) == 0 {
		return nil, fmt.Errorf("%w: no effective selections for %s", entitydiscovery.ErrUnsupported, scope)
	}
	p := &ghDiscoveryPlan{a: a, scope: scope, owner: strings.ToLower(owner), repo: strings.ToLower(repo), exprs: make([]ghExpr, len(selections)), legacyAmbiguous: make([]bool, len(selections))}
	idParts := []string{discoveryAdapterVersion, scope.Key(), fmt.Sprintf("advanced=%t", a.advanced), fmt.Sprintf("page=%d", a.pageSize), "width=" + a.width.String(), "epoch=" + a.epoch.UTC().Format(time.RFC3339), "lag=" + a.lag.String()}
	unrestricted := false
	var union ghOr
	seen := map[string]bool{}
	for i, s := range selections {
		if s.Scope.Key() != scope.Key() {
			return nil, fmt.Errorf("selection %q/%q belongs to scope %s, not %s", s.Harness, s.Source, s.Scope, scope)
		}
		src, err := parseGitHubQuery(s.SourceQuery, scope.Kind)
		if err != nil {
			return nil, fmt.Errorf("%w: source %q: %v", entitydiscovery.ErrUnsupported, s.Source, err)
		}
		filter, err := parseGitHubQuery(s.HarnessFilter, scope.Kind)
		if err != nil {
			return nil, fmt.Errorf("%w: harness %q filter: %v", entitydiscovery.ErrUnsupported, s.Harness, err)
		}
		var e ghExpr
		switch {
		case src == nil:
			e = filter
		case filter == nil:
			e = src
		default:
			e = ghAnd{src, filter}
		}
		p.exprs[i] = e
		// Checked on the source query and the harness filter separately:
		// the filter intersection is evaluated locally and is not a
		// repeated qualifier within one native query.
		p.legacyAmbiguous[i] = !a.advanced && (ghLegacyRepeatedUser(src) || ghLegacyRepeatedUser(filter))
		idParts = append(idParts, "sel="+s.Harness+"\x00"+s.Source+"\x00"+s.SourceQuery+"\x00"+s.HarnessFilter)
		if e == nil {
			unrestricted = true
			continue
		}
		key := serializeGH(e)
		if !seen[key] {
			seen[key] = true
			union = append(union, e)
		}
	}
	p.base = "repo:" + p.owner + "/" + p.repo + " is:pr"
	if !unrestricted && len(union) > 0 {
		var combined ghExpr = union
		if len(union) == 1 {
			combined = union[0]
		}
		native := a.advanced
		if !native {
			// Legacy search cannot interpret OR or parentheses, and its
			// handling of a second created: qualifier is not documented.
			native = !ghHasOr(combined) && !ghHasQualifier(combined, "created")
		}
		q := serializeGH(combined)
		full := p.base + " (" + q + ")"
		if !a.advanced {
			full = p.base + " " + q
		}
		if native && parenDepth(full) <= maxDiscoveryQueryDepth && len(full) <= maxDiscoveryQueryLength {
			p.base = full
		} else {
			p.superset = true
		}
	}
	// Selections are order-independent for identity.
	sort.Strings(idParts[7:])
	sum := sha256.Sum256([]byte(strings.Join(idParts, "\n")))
	p.identity = hex.EncodeToString(sum[:])
	return p, nil
}

// Identity implements [entitydiscovery.Plan].
func (p *ghDiscoveryPlan) Identity() string { return p.identity }

// TimeDependent implements [entitydiscovery.Plan]. The accepted GitHub
// subset rejects relative dates and viewer-relative values, so every date
// comparison is against a fixed instant and membership changes only when
// the entity changes.
func (p *ghDiscoveryPlan) TimeDependent() bool { return false }

// Membership implements [entitydiscovery.Plan] with GitHub's native
// semantics over the search result's provider-view facts. It returns
// unknown when the facts cannot prove the native result (for example base:
// and head: branch matches, app authors, or a date within the zone
// ambiguity window); the bound run then decides with current facts.
func (p *ghDiscoveryPlan) Membership(c entitydiscovery.Candidate, i int) entitydiscovery.Membership {
	if i < 0 || i >= len(p.exprs) || c.Scope.Key() != p.scope.Key() {
		return entitydiscovery.MembershipUnknown
	}
	f, ok := c.Facts.(*ghPRFacts)
	if !ok || f == nil {
		return entitydiscovery.MembershipUnknown
	}
	if p.legacyAmbiguous[i] {
		return entitydiscovery.MembershipUnknown
	}
	return evalGH(p.exprs[i], f).membership()
}

// ghWindow is one creation-time partition [lo, hi). A zero lo or hi is
// open-ended.
type ghWindow struct {
	id     string
	lo, hi time.Time
}

// windows returns the plan's partitions, oldest first: an open-ended
// window before the epoch, fixed-width windows, and an open-ended window
// through the present. They leave no gaps by construction.
func (p *ghDiscoveryPlan) windows(start time.Time) []ghWindow {
	ws := []ghWindow{{lo: time.Time{}, hi: p.a.epoch}}
	for lo := p.a.epoch; ; lo = lo.Add(p.a.width) {
		hi := lo.Add(p.a.width)
		if !hi.Before(start) {
			ws = append(ws, ghWindow{lo: lo})
			break
		}
		ws = append(ws, ghWindow{lo: lo, hi: hi})
	}
	for i := range ws {
		ws[i].id = windowID(ws[i].lo, ws[i].hi)
	}
	return ws
}

func windowID(lo, hi time.Time) string {
	f := func(t time.Time) string {
		if t.IsZero() {
			return "*"
		}
		return t.UTC().Format(time.RFC3339)
	}
	return "created:" + f(lo) + ".." + f(hi)
}

// ghPass is the state of one plan execution.
type ghPass struct {
	p    *ghDiscoveryPlan
	ctx  context.Context
	emit func([]entitydiscovery.Candidate) bool
	left int
	// floor is the request count a running traversal must leave unspent: its
	// first attempts and resends both stop there, so retries cannot eat into
	// the reserve held back for backfill.
	floor int
	// unsplittable is set while a visit samples a range too dense to
	// subdivide, so its report names that limit.
	unsplittable bool
	settled      time.Time
	stopped      bool
	stop         entitydiscovery.PartitionReport // outcome for partitions not reached after a stop
	results      map[string]entitydiscovery.PartitionReport
	extra        []entitydiscovery.PartitionReport
	backfill     []string
}

// errPassBudget is returned by a pass's retry guard when a request resend
// would exceed the pass's request allocation.
var errPassBudget = errors.New("github discovery: request budget exhausted by retries")

// chargeRetry is the pass's retry guard: the client calls it before each
// resend of a request, so every underlying HTTP attempt counts against the
// allocation, not only the first attempt of each search.
func (s *ghPass) chargeRetry(context.Context) error {
	if s.left <= max(s.floor, 0) {
		return errPassBudget
	}
	s.left--
	return nil
}

// ghSearchResponse is a REST search response.
type ghSearchResponse struct {
	// Pointer fields tell an absent or null value from a zero one: a missing
	// count or partial-results signal is no evidence of a complete result.
	TotalCount        *int           `json:"total_count"`
	IncompleteResults *bool          `json:"incomplete_results"`
	Items             []ghSearchItem `json:"items"`
}

// ghPage is one search response with its next-page signal.
type ghPage struct {
	total      int
	incomplete bool
	// unproven is set when the response omitted total_count or
	// incomplete_results, so neither the match count nor the provider's
	// partial-results signal was established.
	unproven bool
	next     bool
	items    []ghSearchItem
}

// search issues one search request and decodes its first page.
func (s *ghPass) search(q, sortKey, order string) (ghPage, error) {
	return s.searchPage(q, sortKey, order, 1)
}

// searchPage issues one search request for the 1-based result page and
// decodes it.
func (s *ghPass) searchPage(q, sortKey, order string, page int) (ghPage, error) {
	s.left--
	v := url.Values{}
	v.Set("q", q)
	v.Set("sort", sortKey)
	v.Set("order", order)
	v.Set("per_page", fmt.Sprint(s.p.a.pageSize))
	v.Set("page", fmt.Sprint(page))
	if s.p.a.advanced {
		v.Set("advanced_search", "true")
	}
	resp, err := s.p.a.c.get(s.ctx, s.p.a.searchURL+"?"+v.Encode())
	if err != nil {
		return ghPage{}, err
	}
	defer resp.Body.Close()
	var out ghSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return ghPage{}, fmt.Errorf("github discovery: decoding search response: %w", err)
	}
	pg := ghPage{next: hasNextLink(resp.Header), items: out.Items}
	if out.TotalCount == nil || out.IncompleteResults == nil {
		pg.unproven = true
	}
	if out.TotalCount != nil {
		pg.total = *out.TotalCount
	}
	if out.IncompleteResults != nil {
		pg.incomplete = *out.IncompleteResults
	}
	return pg, nil
}

// hasNextLink reports whether a Link header has rel="next".
func hasNextLink(h http.Header) bool {
	for _, link := range h.Values("Link") {
		for _, part := range strings.Split(link, ",") {
			if strings.Contains(part, `rel="next"`) {
				return true
			}
		}
	}
	return false
}

// classify turns a request error into a partition report and stops the
// pass for rate limits, interruptions, and provider errors.
func (s *ghPass) classify(id string, err error) entitydiscovery.PartitionReport {
	r := entitydiscovery.PartitionReport{ID: id, SettledBoundary: s.settled}
	var apiErr *APIError
	switch {
	case s.ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		r.Outcome, r.Reason, r.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonInterrupted, "pass interrupted"
		if IsRateLimitError(err) {
			r.Reason, r.Detail = entitydiscovery.ReasonRateLimited, "rate limited; backoff did not fit the remaining budget"
		}
	case errors.Is(err, errPassBudget):
		r.Outcome, r.Reason, r.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonBudget, "request budget exhausted by retries"
	case IsRateLimitError(err):
		r.Outcome, r.Reason, r.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonRateLimited, "rate limited after following provider backoff"
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity:
		r.Outcome, r.Reason, r.Detail = entitydiscovery.OutcomeFailed, entitydiscovery.ReasonQueryRejected, "search query rejected (HTTP 422)"
	default:
		r.Outcome, r.Reason = entitydiscovery.OutcomeFailed, entitydiscovery.ReasonProviderError
		r.Detail = "provider error"
		if errors.As(err, &apiErr) {
			r.Detail = fmt.Sprintf("provider error (HTTP %d)", apiErr.StatusCode)
		}
	}
	if errors.Is(err, errPassBudget) && s.ctx.Err() == nil {
		// A retry that hit the running traversal's allocation ends that
		// traversal only: the requests it left unspent (the backfill reserve)
		// remain available to later stages.
		return r
	}
	s.stopped = true
	s.stop = r
	s.stop.Detail = "not reached: " + r.Detail
	return r
}

// candidates converts search items into candidates. ok is false when an
// item cannot be identified, so the page cannot support coverage.
func (s *ghPass) candidates(items []ghSearchItem) ([]entitydiscovery.Candidate, bool) {
	out := make([]entitydiscovery.Candidate, 0, len(items))
	ok := true
	for _, it := range items {
		c, valid := s.candidate(it)
		if !valid {
			ok = false
			continue
		}
		out = append(out, c)
	}
	return out, ok
}

// candidate converts one search item. Its scope is the canonical scope the
// provider reported (host and repository), so the coordinator can verify
// it against the pass before routing.
func (s *ghPass) candidate(it ghSearchItem) (entitydiscovery.Candidate, bool) {
	if it.NodeID == "" || it.Number <= 0 || it.CreatedAt.IsZero() {
		return entitydiscovery.Candidate{}, false
	}
	u, err := url.Parse(it.HTMLURL)
	if err != nil || u.Host == "" {
		return entitydiscovery.Candidate{}, false
	}
	host := strings.ToLower(u.Host)
	repoPath := it.RepositoryURL
	if i := strings.Index(repoPath, "/repos/"); i >= 0 {
		repoPath = repoPath[i+len("/repos/"):]
	} else {
		return entitydiscovery.Candidate{}, false
	}
	kind := config.EntityKindChangeProposal
	if !it.isPullRequest() {
		kind = config.EntityKindWorkItem
	}
	id, err := normentity.NewID(string(normentity.SystemGitHub), host, kind, it.NodeID)
	if err != nil {
		return entitydiscovery.Candidate{}, false
	}
	scope := entitydiscovery.Scope{Provider: config.ConnectionKindGitHub, Endpoint: host, Repository: strings.ToLower(repoPath), Kind: kind, CredentialScope: s.p.scope.CredentialScope}
	return entitydiscovery.Candidate{ID: string(id), Scope: scope, Number: it.Number, CreatedAt: it.CreatedAt, UpdatedAt: it.UpdatedAt, Facts: it.facts()}, true
}

// deliver emits a page of candidates and reports whether the pass may
// continue. It emits empty pages too: the coordinator checks plan identity at
// every page boundary.
func (s *ghPass) deliver(cands []entitydiscovery.Candidate) bool {
	if !s.emit(cands) {
		s.stopped = true
		s.stop = entitydiscovery.PartitionReport{Outcome: entitydiscovery.OutcomeIncomplete, Reason: entitydiscovery.ReasonInterrupted, Detail: "not reached: pass stopped by the coordinator", SettledBoundary: s.settled}
		return false
	}
	return true
}

func createdRange(lo, hi time.Time) string {
	f := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }
	switch {
	case !lo.IsZero() && !hi.IsZero():
		return " created:" + f(lo) + ".." + f(hi)
	case !lo.IsZero():
		return " created:>=" + f(lo)
	case !hi.IsZero():
		return " created:<=" + f(hi)
	}
	return ""
}

// traversal is the result of one keyset traversal.
type traversal struct {
	report entitydiscovery.PartitionReport
	// covered, for a descending traversal that stopped early, is the
	// creation time above which (strictly) every entity was traversed.
	covered time.Time
	// total is the match count of the first response.
	total int
	// split is set when the first response showed the range is larger
	// than the visit's capacity and the caller asked to subdivide.
	split bool
}

// traverse walks [lo, hi) (zero is open-ended) with inclusive keyset
// bounds over the creation time, newest first when desc is set. It stops
// at budget requests. When capacity > 0 and the first response's match
// count exceeds it, it stops after the first page with split set.
func (s *ghPass) traverse(id string, lo, hi time.Time, desc bool, budget, capacity int) traversal {
	t := traversal{report: entitydiscovery.PartitionReport{ID: id, SettledBoundary: s.settled}}
	upper := time.Time{}
	if !hi.IsZero() {
		upper = hi.Add(-time.Second)
	}
	lower := lo
	order := "asc"
	if desc {
		order = "desc"
	}
	var bound time.Time
	// Every HTTP attempt of this traversal, including resends, is charged
	// against its allocation: it stops when s.left reaches the floor.
	floor := s.left - budget
	s.floor = floor
	defer func() { s.floor = 0 }()
	for first := true; ; first = false {
		if s.stopped {
			t.report = s.stop
			t.report.ID = id
			return t
		}
		if s.left <= max(floor, 0) {
			t.report.Outcome, t.report.Reason, t.report.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonBudget, "request budget exhausted"
			return t
		}
		qLo, qHi := lower, upper
		if !bound.IsZero() {
			if desc {
				qHi = bound
			} else {
				qLo = bound
			}
		}
		page, err := s.search(s.p.base+createdRange(qLo, qHi), "created", order)
		if err != nil {
			t.report = s.classify(id, err)
			return t
		}
		if first {
			t.total = page.total
		}
		cands, identified := s.candidates(page.items)
		if !s.deliver(cands) {
			t.report = s.stop
			t.report.ID = id
			return t
		}
		if page.incomplete || !identified {
			t.report.Outcome, t.report.Reason, t.report.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonPartialResults, "provider returned partial or unidentifiable results"
			return t
		}
		if page.unproven {
			t.report.Outcome, t.report.Reason, t.report.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonUnprovenPages, "response omitted total_count or incomplete_results"
			return t
		}
		if first && capacity > 0 && page.total > capacity {
			t.split = true
			t.report.Outcome, t.report.Reason, t.report.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonBudget, "range larger than one visit; subdivided"
			return t
		}
		if !monotonic(page.items, desc) {
			t.report.Outcome, t.report.Reason, t.report.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonUnprovenPages, "results were not ordered by creation time"
			return t
		}
		if !page.next {
			if page.total > len(page.items) {
				t.report.Outcome, t.report.Reason, t.report.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonUnprovenPages, "last page does not hold every reported match"
				return t
			}
			t.report.Outcome = entitydiscovery.OutcomeComplete
			return t
		}
		if len(page.items) == 0 {
			t.report.Outcome, t.report.Reason, t.report.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonUnprovenPages, "empty page with a next-page link"
			return t
		}
		last := page.items[len(page.items)-1].CreatedAt
		if !bound.IsZero() && last.Equal(bound) {
			t.report.Outcome, t.report.Reason, t.report.Detail = entitydiscovery.OutcomeIncomplete, entitydiscovery.ReasonSortKeyTies, "more entities share one creation time than one page holds"
			return t
		}
		bound = last
		t.covered = last
	}
}

// monotonic reports whether items are ordered by creation time.
func monotonic(items []ghSearchItem, desc bool) bool {
	for i := 1; i < len(items); i++ {
		a, b := items[i-1].CreatedAt, items[i].CreatedAt
		if (desc && b.After(a)) || (!desc && b.Before(a)) {
			return false
		}
	}
	return true
}

// Execute implements [entitydiscovery.Plan].
func (p *ghDiscoveryPlan) Execute(ctx context.Context, opts entitydiscovery.ExecuteOptions, emit func([]entitydiscovery.Candidate) bool) entitydiscovery.ExecuteResult {
	start := opts.Start
	if start.IsZero() {
		start = time.Now()
	}
	budget := opts.Budget.Requests
	if budget <= 0 {
		budget = DefaultDiscoveryRequests
	}
	reserve := opts.Budget.BackfillRequests
	if reserve <= 0 {
		reserve = DefaultDiscoveryBackfillRequests
	}
	// Keep enough reserve for one backfill visit that can subdivide, so every
	// accepted budget of at least four requests reaches deep ranges (DC-18).
	// A budget of three leaves backfill one request, which still rotates
	// through pages and subdivisions across passes; a budget below three
	// leaves it none, so only the freshness probe and the main traversal run.
	reserve = max(reserve, minBackfillVisit)
	reserve = min(reserve, budget/2)
	// Whether the budget can hold the reserve beside the freshness probe and a
	// main request is a property of the configured budget, decided before any
	// resend is charged: a probe that needed a resend must not hand the reserve
	// to the main traversal.
	reserveFits := budget-reserve-min(budget-1, 1) >= 1
	s := &ghPass{p: p, ctx: ctx, emit: emit, left: budget, settled: start.Add(-p.a.lag).UTC(), results: map[string]entitydiscovery.PartitionReport{}}
	// The client resends a request after timeouts, retryable server errors
	// and rate-limit waits; charge each resend to the pass allocation.
	s.ctx = forge.WithRetryGuard(ctx, s.chargeRetry)
	ws := p.windows(start)
	res := entitydiscovery.ExecuteResult{}

	// 1. Freshness probe: most recently updated first, routed before any
	// other page. Never coverage evidence.
	if s.left > 1 {
		page, err := s.search(p.base, "updated", "desc")
		if err != nil {
			s.classify("freshness-probe", err)
		} else {
			res.FreshnessFirst = true
			cands, _ := s.candidates(page.items)
			s.deliver(cands)
		}
	}

	// 2. In-memory retry of incomplete partitions of this plan.
	byID := map[string]ghWindow{}
	for _, w := range ws {
		byID[w.id] = w
	}
	prioritized := false
	for _, id := range opts.Priority {
		w, ok := byID[id]
		if !ok || s.left-reserve <= 0 {
			continue
		}
		if _, done := s.results[id]; done {
			continue
		}
		prioritized = true
		t := s.traverse(w.id, w.lo, w.hi, false, s.left-reserve, 0)
		s.results[w.id] = t.report
	}

	// 3. Main traversal, newest created first, over the whole scope.
	// The main traversal falls back to the reserved requests only when no
	// priority work ran and the configured budget is too small to hold a
	// reserve. Once retries have used the main allocation, it is skipped so
	// backfill keeps the reserve.
	mainBudget := s.left - reserve
	if mainBudget < 1 && !prioritized && !reserveFits {
		mainBudget = s.left
	}
	if !s.stopped && (mainBudget >= 1 || !prioritized) {
		t := s.traverse("main", time.Time{}, time.Time{}, true, mainBudget, 0)
		for _, w := range ws {
			if r, done := s.results[w.id]; done && r.Outcome == entitydiscovery.OutcomeComplete {
				continue
			}
			switch {
			case t.report.Outcome == entitydiscovery.OutcomeComplete:
				r := t.report
				r.ID = w.id
				s.results[w.id] = r
			case !t.covered.IsZero() && !w.lo.IsZero() && w.lo.After(t.covered):
				s.results[w.id] = entitydiscovery.PartitionReport{ID: w.id, Outcome: entitydiscovery.OutcomeComplete, SettledBoundary: s.settled}
			default:
				r := t.report
				r.ID = w.id
				if _, prior := s.results[w.id]; !prior {
					s.results[w.id] = r
				}
			}
		}
	}

	// 4. Backfill beyond the frontier, in a clock-derived rotation.
	if !s.stopped {
		s.backfillWindows(ws, opts.Slot)
	}

	for _, w := range ws {
		r, ok := s.results[w.id]
		if !ok {
			r = entitydiscovery.PartitionReport{ID: w.id, Outcome: entitydiscovery.OutcomeIncomplete, Reason: entitydiscovery.ReasonBudget, Detail: "not reached within the request budget", SettledBoundary: s.settled}
			if s.stopped {
				r = s.stop
				r.ID = w.id
			}
			r.NotReached = true
		}
		res.Partitions = append(res.Partitions, r)
	}
	res.Partitions = append(res.Partitions, s.extra...)
	res.Backfill = s.backfill
	return res
}

// backfillWindows spends the remaining budget on incomplete windows,
// starting at the rotation slot and moving to older windows.
func (s *ghPass) backfillWindows(ws []ghWindow, slot int64) {
	n := int64(len(ws))
	if n == 0 {
		return
	}
	startIdx := ((slot % n) + n) % n
	for k := int64(0); k < n && s.left > 0 && !s.stopped; k++ {
		idx := (startIdx - k + n) % n
		w := ws[idx]
		if r, ok := s.results[w.id]; ok && r.Outcome == entitydiscovery.OutcomeComplete {
			continue
		}
		// A visit that cannot subdivide only rereads the oldest page of its
		// window, so with too little budget left stop and let the rotation
		// start a later pass at a different window. A pass that has not
		// visited any window yet still spends what it has.
		if s.left < minBackfillVisit && len(s.backfill) > 0 {
			return
		}
		s.visitBackfill(w, slot/n)
	}
}

// visitBackfill traverses window w, subdividing it when the provider's
// match count exceeds what the remaining budget can traverse. rot selects
// the part at each level; it comes from the clock slot, so the choice is
// restart-independent and cycles through every part.
func (s *ghPass) visitBackfill(w ghWindow, rot int64) {
	lo, hi := w.lo, w.hi
	id := w.id
	budget := s.left
	for depth := 0; ; depth++ {
		// At least one match, so a page size of one still subdivides.
		capacity := max(1, (s.left-1)*s.p.a.pageSize/2)
		if depth >= s.p.a.splitDepth {
			capacity = 0
		}
		var t traversal
		known := s.sizeHint(id)
		if known > maxSearchResults && depth < s.p.a.splitDepth {
			// An earlier visit saw this range exceed what search can reach, so
			// it must be subdivided whatever the visit's request count:
			// subdivide without spending a request relearning its size.
			t = traversal{split: true, total: known}
			s.backfill = append(s.backfill, id)
			s.recordBackfill(w, id, entitydiscovery.PartitionReport{
				ID:              id,
				Outcome:         entitydiscovery.OutcomeIncomplete,
				Reason:          entitydiscovery.ReasonBudget,
				Detail:          "range larger than one visit; subdivided from its remembered size",
				SettledBoundary: s.settled,
			})
		} else {
			if s.left == 1 {
				// Last request, even of a visit's first level: read one page
				// of the range at a rotating offset rather than its oldest
				// page, which would be the same page on every pass.
				s.readLastRequest(w, id, lo, hi, depth, rot, known)
				return
			}
			t = s.traverse(id, lo, hi, false, s.left, capacity)
			t.report.Backfill = true
			s.backfill = append(s.backfill, id)
			s.learnSize(id, t.total)
			s.recordBackfill(w, id, t.report)
		}
		if !t.split || s.left <= 0 {
			return
		}
		pageSize := s.p.a.pageSize
		if t.total <= maxSearchResults {
			// Every match of the range is reachable by page number: read the
			// pages after the first (already delivered) from a rotating
			// offset, so a dense range is covered over successive passes
			// however its matches are distributed in time.
			pages := (t.total + pageSize - 1) / pageSize
			if pages > 1 {
				reads := min(s.left, pages-1)
				s.readOffsetPages(w, id, lo, hi, 2, 2+int(rot%int64(pages-1)), reads, "asc")
			}
			return
		}
		// Split into k equal time parts and choose part j by rotation.
		// Size the parts as if every level so far had spent one request, so a
		// level skipped from memory splits into the same parts (and part ids)
		// as the visit that learned it.
		perPart := max(1, (budget-depth-2)*pageSize/2)
		k := int64(min(maxBackfillSplit, (t.total+perPart-1)/perPart+1))
		// A range cannot be split into more parts than it has whole seconds.
		k = min(k, s.wholeSeconds(lo, hi))
		if k < 2 {
			s.sampleUnsplittable(w, id, lo, hi, depth, rot, t.total)
			return
		}
		j := rot % k
		rot /= k
		newLo, newHi, ok := s.splitRange(lo, hi, j, k)
		if !ok {
			s.sampleUnsplittable(w, id, lo, hi, depth, rot, t.total)
			return
		}
		lo, hi = newLo, newHi
		id = fmt.Sprintf("%s[%d/%d]", id, j+1, k)
	}
}

// sampleUnsplittable reads one page of a range that holds more matches than
// search can reach but cannot be subdivided further (it is narrower than two
// whole seconds), so the visit does not end without reading it. The sample is
// recorded as incomplete: matches beyond the search cap stay unreachable.
//
// This is a provider limit: GitHub search reaches only 1,000 results per
// query and orders by creation time at one-second resolution, so a single
// creation second holding more than 1,000 matches may leave some of them
// beyond both the ascending and the descending read (the two sorts need not
// reverse the order of entities that share a timestamp, so even fewer than
// 2,000 matches can be affected). No further partition key
// narrows the range, so the recurring-rediscovery guarantee does not hold for
// that second; the range is reported incomplete, never as covered.
func (s *ghPass) sampleUnsplittable(w ghWindow, id string, lo, hi time.Time, depth int, rot int64, known int) {
	if s.left <= 0 || s.stopped {
		return
	}
	s.unsplittable = true
	defer func() { s.unsplittable = false }()
	s.readLastRequest(w, id, lo, hi, depth, rot, known)
}

// splitBounds returns the concrete bounds a split of [lo, hi) divides, giving
// an open start or end of the range its working limit.
func (s *ghPass) splitBounds(lo, hi time.Time) (time.Time, time.Time) {
	if lo.IsZero() {
		lo = s.p.a.openStart()
	}
	if hi.IsZero() {
		hi = s.settled.Add(s.p.a.lag + time.Second)
	}
	return lo, hi
}

// wholeSeconds returns how many whole seconds [lo, hi) spans: the most parts
// it can be split into with each at least one second wide.
func (s *ghPass) wholeSeconds(lo, hi time.Time) int64 {
	splitLo, splitHi := s.splitBounds(lo, hi)
	return int64(splitHi.Sub(splitLo) / time.Second)
}

// splitRange returns part j of k equal time parts of [lo, hi), keeping the
// open start and end of an open-ended range. It reports false when a part
// would be narrower than one second.
func (s *ghPass) splitRange(lo, hi time.Time, j, k int64) (time.Time, time.Time, bool) {
	splitLo, splitHi := s.splitBounds(lo, hi)
	step := splitHi.Sub(splitLo) / time.Duration(k)
	step = step.Truncate(time.Second)
	if step < time.Second {
		return lo, hi, false
	}
	newLo := splitLo.Add(step * time.Duration(j))
	newHi := splitLo.Add(step * time.Duration(j+1))
	if j == 0 {
		newLo = lo // keep the open start
	}
	if j == k-1 {
		newHi = hi // keep the open end
	}
	return newLo, newHi, true
}

// readLastRequest spends the visit's last request on the range id of window
// w, [lo, hi), reached at the given split depth. With a remembered size it
// reads a rotating page of the range. Without one it cannot know how large
// the range is, so progress must not depend on a guess: the rotation chooses
// how many further levels to descend without a sizing request, then a page
// among every one the search cap makes reachable, then the sort direction,
// so successive passes of a fresh process reach every match of a dense range
// from either end and, through the deeper levels, ranges beyond the cap.
func (s *ghPass) readLastRequest(w ghWindow, id string, lo, hi time.Time, depth int, rot int64, known int) {
	pageSize := s.p.a.pageSize
	maxPages := maxSearchResults / pageSize
	if known > 0 && known <= maxSearchResults {
		pages := int64((known + pageSize - 1) / pageSize)
		s.finishLastRequest(w, id, s.readOffsetPages(w, id, lo, hi, 1, 1+int(rot%pages), 1, "asc"))
		return
	}
	// A remembered size beyond the search cap is not pageable in one
	// direction: it takes the unknown-size path, which rotates the sort
	// direction so both ends of the range are reached.
	levels := int64(s.p.a.splitDepth-depth) + 1
	extra := rot % levels
	rot /= levels
	for ; extra > 0; extra-- {
		// A range cannot be split into more parts than it has whole seconds,
		// so a range narrower than the blind fan-out is split into fewer.
		k := min(int64(maxBlindSplit), s.wholeSeconds(lo, hi))
		if k < 2 {
			break
		}
		j := rot % k
		rot /= k
		newLo, newHi, ok := s.splitRange(lo, hi, j, k)
		if !ok {
			break
		}
		lo, hi = newLo, newHi
		id = fmt.Sprintf("%s[%d/%d]", id, j+1, k)
	}
	page := 1 + int(rot%int64(maxPages))
	order := "asc"
	if (rot/int64(maxPages))%2 == 1 {
		order = "desc"
	}
	s.finishLastRequest(w, id, s.readOffsetPages(w, id, lo, hi, 1, page, 1, order))
}

// finishLastRequest records the range id that a visit's last request read:
// its id in the backfill list and, after a successful read, an incomplete
// report with the settled boundary, since a sampled page is not coverage
// evidence. A failed read was already recorded by readOffsetPages.
func (s *ghPass) finishLastRequest(w ghWindow, id string, ok bool) {
	s.backfill = append(s.backfill, id)
	if !ok {
		return
	}
	if s.stopped {
		// The coordinator stopped the pass while the sample was delivered:
		// record the stop reason, not an ordinary budget sample.
		rep := s.stop
		rep.ID = id
		s.recordBackfill(w, id, rep)
		return
	}
	detail := "sampled one page of the range within the request budget"
	if s.unsplittable {
		detail = "range holds more than search can reach and cannot be subdivided below one second; sampled one reachable page"
	}
	s.recordBackfill(w, id, entitydiscovery.PartitionReport{
		ID:              id,
		Outcome:         entitydiscovery.OutcomeIncomplete,
		Reason:          entitydiscovery.ReasonBudget,
		Detail:          detail,
		SettledBoundary: s.settled,
	})
}

// recordBackfill records a backfill visit's report for the range id of
// window w: on the window itself, or as an extra partition report plus, when
// the range is not complete, an incomplete finding on the containing window.
func (s *ghPass) recordBackfill(w ghWindow, id string, rep entitydiscovery.PartitionReport) {
	rep.Backfill = true
	if id == w.id {
		s.setBackfillResult(rep)
		return
	}
	s.extra = append(s.extra, rep)
	if rep.Outcome != entitydiscovery.OutcomeComplete {
		r := rep
		r.ID = w.id
		s.setBackfillResult(r)
	}
}

// sizeHint returns the remembered match count of a range, or 0.
func (s *ghPass) sizeHint(id string) int {
	a := s.p.a
	a.sizeMu.Lock()
	defer a.sizeMu.Unlock()
	return a.sizes[s.p.base+"\x00"+id]
}

// learnSize remembers or forgets a range's match count from a response. A
// total of 0 carries no information (the request may have failed), and a
// range of one page needs no hint.
func (s *ghPass) learnSize(id string, total int) {
	if total <= 0 {
		return
	}
	a := s.p.a
	key := s.p.base + "\x00" + id
	a.sizeMu.Lock()
	defer a.sizeMu.Unlock()
	if total <= a.pageSize {
		delete(a.sizes, key)
		return
	}
	if a.sizes == nil || len(a.sizes) >= maxSizeHints {
		a.sizes = map[string]int{}
	}
	a.sizes[key] = total
}

// readOffsetPages reads count consecutive result pages of the range id of
// window w, [lo, hi), in the creation order given (asc is oldest first),
// starting at the 1-based page number first, and routes their candidates. The
// page number wraps from the last reachable page back to floor, so a start
// near the end of the range still spends the whole allocation. It is not
// coverage evidence: the range stays incomplete. A failed request is recorded
// on the range and its window and reported as false.
func (s *ghPass) readOffsetPages(w ghWindow, id string, lo, hi time.Time, floor, first, count int, order string) bool {
	upper := time.Time{}
	if !hi.IsZero() {
		upper = hi.Add(-time.Second)
	}
	pageSize := s.p.a.pageSize
	top := maxSearchResults / pageSize
	n := first
	for i := 0; i < count && s.left > 0 && !s.stopped; i++ {
		if n > top {
			n = floor
		}
		if n > top || (i > 0 && n == first) {
			return true
		}
		page, err := s.searchPage(s.p.base+createdRange(lo, upper), "created", order, n)
		if err != nil {
			s.recordBackfill(w, id, s.classify(id, err))
			return false
		}
		s.learnSize(id, page.total)
		// Deliver every decoded page, including an empty one or one with an
		// unknown count: the coordinator checks plan identity at every page
		// boundary, and the total only decides whether to keep paging.
		cands, _ := s.candidates(page.items)
		if !s.deliver(cands) {
			return true
		}
		if page.total <= 0 {
			return true
		}
		top = min(top, (page.total+pageSize-1)/pageSize)
		n++
	}
	return true
}

// setBackfillResult records a backfill visit's report for its window,
// keeping a more specific earlier finding (for example sort-key ties seen
// by the main traversal) over a budget stop.
func (s *ghPass) setBackfillResult(r entitydiscovery.PartitionReport) {
	prior, ok := s.results[r.ID]
	if !ok || r.Outcome == entitydiscovery.OutcomeComplete || prior.Reason == entitydiscovery.ReasonBudget || r.Reason != entitydiscovery.ReasonBudget {
		s.results[r.ID] = r
	}
}
