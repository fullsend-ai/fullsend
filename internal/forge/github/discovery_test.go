package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/entitydiscovery"
)

// fakePR is one pull request in the fake search index.
type fakePR struct {
	number  int
	created time.Time
	updated time.Time
	labels  []string
}

// fakeSearch serves GET /search/issues over its PRs. It applies only the
// creation-time range the adapter appends, plus sort, order and page size,
// and records every query.
type fakeSearch struct {
	mu      sync.Mutex
	t       *testing.T
	prs     []fakePR
	queries []string
	params  []map[string]string
	// hooks
	before     func(n int)        // runs before request n (0-based) is served
	status     func(n int) int    // non-200 status for request n
	incomplete func(n int) bool   // incomplete_results for request n
	total      func(n, t int) int // overrides total_count
	nextAlways func(n int) bool   // forces a next link
	empty      func(n int) bool   // returns no items
	mangle     func(n int, it map[string]any)
	drop       func(n int) []string // top-level response fields to omit
	// reach, when positive, models GitHub search's cap: a page that ends
	// beyond the first reach results is rejected with HTTP 422.
	reach int
}

var createdRe = regexp.MustCompile(`created:(\S+)$`)

func ts(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

func (f *fakeSearch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path != "/search/issues" {
		http.NotFound(w, r)
		return
	}
	n := len(f.queries)
	q := r.URL.Query()
	f.queries = append(f.queries, q.Get("q"))
	f.params = append(f.params, map[string]string{"sort": q.Get("sort"), "order": q.Get("order"), "advanced_search": q.Get("advanced_search"), "per_page": q.Get("per_page"), "page": q.Get("page")})
	if f.before != nil {
		f.before(n)
	}
	if f.status != nil {
		if code := f.status(n); code != 0 {
			if code == http.StatusForbidden {
				w.Header().Set("Retry-After", "1")
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
			return
		}
	}
	lo, hi := time.Time{}, time.Time{}
	if m := createdRe.FindStringSubmatch(q.Get("q")); m != nil {
		v := m[1]
		// ServeHTTP runs on the httptest server's goroutines, so it asserts
		// rather than requires and returns early on failure.
		var parseErr error
		parse := func(s string) time.Time {
			tm, err := time.Parse(time.RFC3339, s)
			if err != nil {
				parseErr = err
			}
			return tm
		}
		switch {
		case strings.HasPrefix(v, ">="):
			lo = parse(v[2:])
		case strings.HasPrefix(v, "<="):
			hi = parse(v[2:])
		default:
			a, b, ok := strings.Cut(v, "..")
			if !assert.True(f.t, ok, v) {
				http.Error(w, "bad created range", http.StatusBadRequest)
				return
			}
			lo, hi = parse(a), parse(b)
		}
		if !assert.NoError(f.t, parseErr) {
			http.Error(w, "bad created range", http.StatusBadRequest)
			return
		}
	}
	var matched []fakePR
	for _, pr := range f.prs {
		if !lo.IsZero() && pr.created.Before(lo) {
			continue
		}
		if !hi.IsZero() && pr.created.After(hi) {
			continue
		}
		matched = append(matched, pr)
	}
	sortKey, desc := q.Get("sort"), q.Get("order") == "desc"
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := matched[i].created, matched[j].created
		if sortKey == "updated" {
			a, b = matched[i].updated, matched[j].updated
		}
		if desc {
			return a.After(b)
		}
		return a.Before(b)
	})
	per, _ := strconv.Atoi(q.Get("per_page"))
	pageNo, _ := strconv.Atoi(q.Get("page"))
	pageNo = max(pageNo, 1)
	if f.reach > 0 && pageNo*per > f.reach {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"Cannot access beyond the first 1000 results"}`))
		return
	}
	rest := matched[min((pageNo-1)*per, len(matched)):]
	page := rest
	if len(page) > per {
		page = page[:per]
	}
	if f.empty != nil && f.empty(n) {
		page = nil
	}
	if len(rest) > per || (f.nextAlways != nil && f.nextAlways(n)) {
		w.Header().Set("Link", `<https://api.github.com/search/issues?page=2>; rel="next", <https://api.github.com/search/issues?page=9>; rel="last"`)
	}
	items := make([]map[string]any, 0, len(page))
	for _, pr := range page {
		labels := make([]map[string]any, 0, len(pr.labels))
		for _, l := range pr.labels {
			labels = append(labels, map[string]any{"name": l})
		}
		it := map[string]any{
			"node_id": fmt.Sprintf("PR_%d", pr.number), "number": pr.number,
			"html_url":       fmt.Sprintf("https://github.com/o/r/pull/%d", pr.number),
			"repository_url": "https://api.github.com/repos/o/r",
			"state":          "open", "draft": false, "user": map[string]any{"login": "alice"},
			"labels": labels, "assignees": []any{}, "milestone": nil,
			"created_at": ts(pr.created), "updated_at": ts(pr.updated), "closed_at": nil,
			"pull_request": map[string]any{"merged_at": nil},
		}
		if f.mangle != nil {
			f.mangle(n, it)
		}
		items = append(items, it)
	}
	total := len(matched)
	if f.total != nil {
		total = f.total(n, total)
	}
	inc := f.incomplete != nil && f.incomplete(n)
	body := map[string]any{"total_count": total, "incomplete_results": inc, "items": items}
	if f.drop != nil {
		for _, k := range f.drop(n) {
			delete(body, k)
		}
	}
	_ = json.NewEncoder(w).Encode(body)
}

var (
	discStart = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	discEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	discScope = entitydiscovery.Scope{Provider: "github", Endpoint: "github.com", Repository: "o/r", Kind: "change_proposal", CredentialScope: "app-1"}
)

func newDiscoveryTest(t *testing.T, f *fakeSearch, opts DiscoveryOptions) *DiscoveryAdapter {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := New("test-token").WithBaseURL(srv.URL)
	c.afterFunc = noWaitAfter
	if opts.Host == "" {
		opts.Host = "github.com"
	}
	if opts.CredentialScope == "" {
		opts.CredentialScope = discScope.CredentialScope
	}
	if opts.Epoch.IsZero() {
		opts.Epoch = discEpoch
	}
	if opts.PartitionWidth == 0 {
		opts.PartitionWidth = 90 * 24 * time.Hour
	}
	if opts.PageSize == 0 {
		opts.PageSize = 10
	}
	a, err := NewDiscoveryAdapter(c, opts)
	require.NoError(t, err)
	return a
}

func sel(harness, query, filter string) entitydiscovery.Selection {
	return entitydiscovery.Selection{Harness: harness, Source: "native", Scope: discScope, SourceQuery: query, HarnessFilter: filter}
}

func mustPlan(t *testing.T, a *DiscoveryAdapter, sels ...entitydiscovery.Selection) *ghDiscoveryPlan {
	t.Helper()
	p, err := a.Plan(discScope, sels)
	require.NoError(t, err)
	return p.(*ghDiscoveryPlan)
}

// prs returns n PRs created one hour apart, oldest first, from start.
func prs(n int, start time.Time) []fakePR {
	out := make([]fakePR, n)
	for i := range out {
		c := start.Add(time.Duration(i) * time.Hour)
		out[i] = fakePR{number: i + 1, created: c, updated: c.Add(time.Duration(n-i) * time.Minute)}
	}
	return out
}

type collected struct {
	pages [][]entitydiscovery.Candidate
	ids   map[string]bool
}

func (c *collected) emit(page []entitydiscovery.Candidate) bool {
	if c.ids == nil {
		c.ids = map[string]bool{}
	}
	c.pages = append(c.pages, page)
	for _, x := range page {
		c.ids[x.ID] = true
	}
	return true
}

func outcomes(res entitydiscovery.ExecuteResult) map[string]entitydiscovery.PartitionReport {
	out := map[string]entitydiscovery.PartitionReport{}
	for _, p := range res.Partitions {
		out[p.ID] = p
	}
	return out
}

func passOutcome(res entitydiscovery.ExecuteResult) (entitydiscovery.Outcome, entitydiscovery.Reason) {
	return entitydiscovery.Aggregate(res.Partitions)
}

func TestDiscoveryPlanCombinesSelections(t *testing.T) {
	a := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a,
		sel("review", "is:open label:bug", ""),
		sel("code", "is:open label:bug", "draft:false"),
		sel("triage", "is:open label:bug", ""), // equivalent expression deduplicated
	)
	assert.Equal(t, "repo:o/r is:pr ((is:open label:bug) OR (is:open label:bug draft:false))", p.base)
	assert.False(t, p.superset)
	assert.False(t, p.TimeDependent())

	unrestricted := mustPlan(t, a, sel("review", "is:open", ""), sel("code", "", ""))
	assert.Equal(t, "repo:o/r is:pr", unrestricted.base, "an unrestricted selection makes the union the scope")

	grouped := mustPlan(t, a, sel("review", "is:open (label:a OR label:b)", "-label:wip"))
	assert.Equal(t, "repo:o/r is:pr (is:open (label:a OR label:b) -label:wip)", grouped.base)
}

func TestDiscoveryPlanLegacySearchUsesSuperset(t *testing.T) {
	a := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{})
	p := mustPlan(t, a, sel("review", "is:open", ""), sel("code", "label:bug", ""))
	assert.True(t, p.superset, "legacy search cannot interpret OR; enumerate the shared superset")
	assert.Equal(t, "repo:o/r is:pr", p.base)

	single := mustPlan(t, a, sel("review", "is:open -label:wip", ""))
	assert.False(t, single.superset)
	assert.Equal(t, "repo:o/r is:pr is:open -label:wip", single.base)

	created := mustPlan(t, a, sel("review", "created:>2025-01-01", ""))
	assert.True(t, created.superset)
}

func TestDiscoveryPlanLimitsUseSuperset(t *testing.T) {
	a := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{AdvancedSearch: true})
	deep := mustPlan(t, a, sel("h", "(((((label:a OR label:b) label:c) OR label:d) label:e) OR label:f) label:g", ""))
	assert.True(t, deep.superset)
	long := mustPlan(t, a, sel("h", "label:"+strings.Repeat("x", 1100), ""))
	assert.True(t, long.superset)
}

func TestDiscoveryPlanUnsupported(t *testing.T) {
	a := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{AdvancedSearch: true})
	cases := map[string]struct {
		scope entitydiscovery.Scope
		sels  []entitydiscovery.Selection
	}{
		"work item kind":     {scope: entitydiscovery.Scope{Provider: "github", Endpoint: "github.com", Repository: "o/r", Kind: "work_item"}},
		"other provider":     {scope: entitydiscovery.Scope{Provider: "gitlab", Endpoint: "github.com", Repository: "o/r", Kind: "change_proposal"}},
		"other host":         {scope: entitydiscovery.Scope{Provider: "github", Endpoint: "ghe.example.com", Repository: "o/r", Kind: "change_proposal"}},
		"bad repository":     {scope: entitydiscovery.Scope{Provider: "github", Endpoint: "github.com", Repository: "o", Kind: "change_proposal"}},
		"no selections":      {scope: discScope},
		"unsupported term":   {scope: discScope, sels: []entitydiscovery.Selection{sel("h", "review:approved", "")}},
		"embedded scope":     {scope: discScope, sels: []entitydiscovery.Selection{sel("h", "repo:other/x", "")}},
		"bad harness filter": {scope: discScope, sels: []entitydiscovery.Selection{sel("h", "is:open", "NOT label:x")}},
		"kind mismatch":      {scope: discScope, sels: []entitydiscovery.Selection{sel("h", "is:issue", "")}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sels := tc.sels
			if sels == nil && name != "no selections" {
				s := sel("h", "", "")
				s.Scope = tc.scope
				sels = []entitydiscovery.Selection{s}
			}
			_, err := a.Plan(tc.scope, sels)
			require.ErrorIs(t, err, entitydiscovery.ErrUnsupported)
		})
	}
	other := sel("h", "", "")
	other.Scope.CredentialScope = "other"
	_, err := a.Plan(discScope, []entitydiscovery.Selection{other})
	require.Error(t, err)
	assert.NotErrorIs(t, err, entitydiscovery.ErrUnsupported)
}

func TestDiscoveryPlanIdentity(t *testing.T) {
	a := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{AdvancedSearch: true})
	base := mustPlan(t, a, sel("review", "is:open", ""), sel("code", "label:bug", "")).Identity()
	assert.Equal(t, base, mustPlan(t, a, sel("code", "label:bug", ""), sel("review", "is:open", "")).Identity(), "selection order does not matter")
	assert.NotEqual(t, base, mustPlan(t, a, sel("review", "is:open", ""), sel("code", "label:bug", "draft:false")).Identity(), "harness filter change")
	assert.NotEqual(t, base, mustPlan(t, a, sel("review", "is:open", "")).Identity(), "enabled harness change")

	cred := discScope
	cred.CredentialScope = "app-2"
	s1, s2 := sel("review", "is:open", ""), sel("code", "label:bug", "")
	s1.Scope, s2.Scope = cred, cred
	a2 := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{AdvancedSearch: true, CredentialScope: "app-2"})
	p, err := a2.Plan(cred, []entitydiscovery.Selection{s1, s2})
	require.NoError(t, err)
	assert.NotEqual(t, base, p.Identity(), "credential scope change")

	legacy := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{})
	assert.NotEqual(t, base, mustPlan(t, legacy, sel("review", "is:open", ""), sel("code", "label:bug", "")).Identity(), "detected search mode change")
}

func TestNewDiscoveryAdapterValidates(t *testing.T) {
	_, err := NewDiscoveryAdapter(nil, DiscoveryOptions{Host: "github.com"})
	require.Error(t, err)
	_, err = NewDiscoveryAdapter(New("t"), DiscoveryOptions{})
	require.Error(t, err)
	_, err = NewDiscoveryAdapter(New("t"), DiscoveryOptions{Host: "github.com"})
	require.Error(t, err, "a credential scope binding is required")
	a, err := NewDiscoveryAdapter(New("t"), DiscoveryOptions{Host: "GitHub.com", CredentialScope: "app-1", PageSize: 500})
	require.NoError(t, err)
	assert.Equal(t, "github.com", a.host)
	assert.Equal(t, DefaultDiscoveryPageSize, a.pageSize)
	assert.Equal(t, DefaultDiscoveryLagMargin, a.lag)
	assert.Equal(t, defaultDiscoveryEpoch, a.epoch)
}

// DC-1.
func TestDiscoveryCompleteEmpty(t *testing.T) {
	f := &fakeSearch{}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "is:open", ""))
	var c collected
	res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart}, c.emit)
	o, _ := passOutcome(res)
	assert.Equal(t, entitydiscovery.OutcomeComplete, o)
	assert.Empty(t, c.ids)
	for _, part := range res.Partitions {
		assert.Equal(t, discStart.Add(-DefaultDiscoveryLagMargin), part.SettledBoundary)
	}
	require.Len(t, f.queries, 2)
	assert.Equal(t, "updated", f.params[0]["sort"], "freshness probe first")
	assert.Equal(t, "true", f.params[0]["advanced_search"])
	assert.True(t, res.FreshnessFirst)
	ws := p.windows(discStart)
	assert.Len(t, res.Partitions, len(ws))
	assert.True(t, ws[0].lo.IsZero(), "partitions start open-ended")
	assert.True(t, ws[len(ws)-1].hi.IsZero(), "partitions end open-ended")
	for i := 1; i < len(ws); i++ {
		assert.Equal(t, ws[i-1].hi, ws[i].lo, "no gaps between partitions")
	}
}

// DC-13 and DC-7: keyset traversal over many pages; freshness-first probe
// routes the most recently updated first; set equality with the traversal.
func TestDiscoveryKeysetTraversalAndFreshness(t *testing.T) {
	f := &fakeSearch{prs: prs(35, discEpoch.Add(24*time.Hour))}
	// Entity 1 (oldest updated last in fixture) gets most recent update.
	f.prs[0].updated = discStart.Add(-time.Minute)
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "is:open", ""))
	var c collected
	res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart}, c.emit)
	o, r := passOutcome(res)
	assert.Equal(t, entitydiscovery.OutcomeComplete, o, r)
	assert.Len(t, c.ids, 35)
	require.NotEmpty(t, c.pages)
	assert.Equal(t, 1, c.pages[0][0].Number, "most recently updated candidate routed first")
	for _, q := range f.queries[1:] {
		assert.Contains(t, q, "repo:o/r is:pr (is:open)")
	}
	assert.Equal(t, "created", f.params[1]["sort"])
	assert.Equal(t, "desc", f.params[1]["order"])
	assert.Contains(t, f.queries[2], "created:<=", "keyset bound, not offset pagination")
}

// DC-7: an entity before the traversal position is removed after the first
// page; no entity that matched throughout is skipped.
func TestDiscoveryRemovalDoesNotSkip(t *testing.T) {
	f := &fakeSearch{prs: prs(4, discEpoch.Add(24*time.Hour))}
	f.before = func(n int) {
		if n == 2 { // after the probe and the first traversal page
			f.prs = f.prs[:3] // newest (traversed first) entity 4 removed
		}
	}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 2})
	p := mustPlan(t, a, sel("review", "", ""))
	var c collected
	res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart}, c.emit)
	o, _ := passOutcome(res)
	assert.Equal(t, entitydiscovery.OutcomeComplete, o)
	for n := 1; n <= 3; n++ {
		assert.True(t, c.ids[fmt.Sprintf("fullsend:entity:v1:github:github.com:change_proposal:PR_%d", n)], "entity %d skipped", n)
	}
}

// DC-8.
func TestDiscoverySortKeyTies(t *testing.T) {
	same := discEpoch.Add(48 * time.Hour)
	var list []fakePR
	for i := range 5 {
		list = append(list, fakePR{number: i + 1, created: same, updated: same})
	}
	f := &fakeSearch{prs: list}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 2})
	p := mustPlan(t, a, sel("review", "", ""))
	var c collected
	res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Budget: entitydiscovery.Budget{Requests: 6, BackfillRequests: 1}}, c.emit)
	o, _ := passOutcome(res)
	assert.Equal(t, entitydiscovery.OutcomeIncomplete, o)
	found := false
	for _, part := range res.Partitions {
		if part.Reason == entitydiscovery.ReasonSortKeyTies {
			found = true
		}
	}
	assert.True(t, found, "tied keys beyond one page are reported, not skipped")

	// Ties that fit in one page are re-requested by the inclusive bound.
	f2 := &fakeSearch{prs: append(prs(2, same.Add(-2*time.Hour)), fakePR{number: 9, created: same, updated: same}, fakePR{number: 10, created: same, updated: same})}
	a2 := newDiscoveryTest(t, f2, DiscoveryOptions{AdvancedSearch: true, PageSize: 3})
	var c2 collected
	res2 := mustPlan(t, a2, sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart}, c2.emit)
	o2, _ := passOutcome(res2)
	assert.Equal(t, entitydiscovery.OutcomeComplete, o2)
	assert.Len(t, c2.ids, 4)
}

func TestDiscoveryUnprovenPagesAndPartialResults(t *testing.T) {
	cases := map[string]struct {
		f      *fakeSearch
		reason entitydiscovery.Reason
	}{
		"DC-2 empty page with next link": {f: &fakeSearch{nextAlways: func(n int) bool { return n == 1 }, empty: func(n int) bool { return n == 1 }}, reason: entitydiscovery.ReasonUnprovenPages},
		"DC-2 last page while more match": {f: &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour)), total: func(n, t int) int {
			if n == 1 {
				return 1500
			}
			return t
		}}, reason: entitydiscovery.ReasonUnprovenPages},
		"incomplete_results": {f: &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour)), incomplete: func(n int) bool { return n == 1 }}, reason: entitydiscovery.ReasonPartialResults},
		"missing total_count": {f: &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour)), drop: func(n int) []string {
			return []string{"total_count"}
		}}, reason: entitydiscovery.ReasonUnprovenPages},
		"missing incomplete_results": {f: &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour)), drop: func(n int) []string {
			return []string{"incomplete_results"}
		}}, reason: entitydiscovery.ReasonUnprovenPages},
		"unidentifiable item": {f: &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour)), mangle: func(n int, it map[string]any) {
			if n == 1 {
				it["node_id"] = ""
			}
		}}, reason: entitydiscovery.ReasonPartialResults},
		"unordered results": {f: &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour)), mangle: func(n int, it map[string]any) {
			if n == 1 && it["number"] == 2 {
				it["created_at"] = ts(discStart)
			}
		}}, reason: entitydiscovery.ReasonUnprovenPages},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := newDiscoveryTest(t, tc.f, DiscoveryOptions{AdvancedSearch: true})
			p := mustPlan(t, a, sel("review", "", ""))
			var c collected
			res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Budget: entitydiscovery.Budget{Requests: 2}}, c.emit)
			o, _ := passOutcome(res)
			assert.Equal(t, entitydiscovery.OutcomeIncomplete, o, "never complete-empty")
			var reasons []entitydiscovery.Reason
			for _, part := range res.Partitions {
				reasons = append(reasons, part.Reason)
			}
			assert.Contains(t, reasons, tc.reason)
		})
	}
}

// DC-15 and DC-3.
func TestDiscoveryProviderErrors(t *testing.T) {
	cases := map[string]struct {
		status  int
		at      int
		outcome entitydiscovery.Outcome
		reason  entitydiscovery.Reason
	}{
		"rate limited mid-pass": {status: http.StatusTooManyRequests, at: 1, outcome: entitydiscovery.OutcomeIncomplete, reason: entitydiscovery.ReasonRateLimited},
		"rate limited probe":    {status: http.StatusForbidden, at: 0, outcome: entitydiscovery.OutcomeIncomplete, reason: entitydiscovery.ReasonRateLimited},
		"auth failure":          {status: http.StatusUnauthorized, at: 1, outcome: entitydiscovery.OutcomeFailed, reason: entitydiscovery.ReasonProviderError},
		"query rejected":        {status: http.StatusUnprocessableEntity, at: 1, outcome: entitydiscovery.OutcomeFailed, reason: entitydiscovery.ReasonQueryRejected},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour))}
			f.status = func(n int) int {
				if n >= tc.at {
					return tc.status
				}
				return 0
			}
			a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
			var c collected
			res := mustPlan(t, a, sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart}, c.emit)
			o, r := passOutcome(res)
			assert.Equal(t, tc.outcome, o)
			assert.Equal(t, tc.reason, r)
			if tc.at == 1 {
				assert.Len(t, c.ids, 3, "candidates found before the interruption may still be processed")
				assert.False(t, res.FreshnessFirst == false)
			}
			if tc.reason == entitydiscovery.ReasonRateLimited {
				assert.Greater(t, len(f.queries), tc.at+1, "provider backoff was followed before giving up")
			}
		})
	}
}

// Budget.Requests bounds the HTTP requests of a pass, including the client's
// resends after transient errors.
func TestDiscoveryRetriesChargedToBudget(t *testing.T) {
	const budget = 4
	f := &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour))}
	f.status = func(int) int { return http.StatusServiceUnavailable }
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	var c collected
	res := mustPlan(t, a, sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Budget: entitydiscovery.Budget{Requests: budget}}, c.emit)
	assert.LessOrEqual(t, len(f.queries), budget, "every HTTP attempt counts against the pass budget")
	o, r := passOutcome(res)
	assert.Equal(t, entitydiscovery.OutcomeIncomplete, o)
	assert.Equal(t, entitydiscovery.ReasonBudget, r)
}

func TestDiscoveryCancelledContext(t *testing.T) {
	f := &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour))}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := mustPlan(t, a, sel("review", "", "")).Execute(ctx, entitydiscovery.ExecuteOptions{Start: discStart}, (&collected{}).emit)
	o, r := passOutcome(res)
	assert.Equal(t, entitydiscovery.OutcomeIncomplete, o)
	assert.Equal(t, entitydiscovery.ReasonInterrupted, r)
}

func TestDiscoveryEmitStops(t *testing.T) {
	f := &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour))}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	res := mustPlan(t, a, sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart}, func([]entitydiscovery.Candidate) bool { return false })
	o, r := passOutcome(res)
	assert.Equal(t, entitydiscovery.OutcomeIncomplete, o)
	assert.Equal(t, entitydiscovery.ReasonInterrupted, r)
	assert.Len(t, f.queries, 1, "no request after the coordinator stops the pass")
}

// DC-6: a budget-limited pass reports traversed windows complete and the
// rest incomplete; it is never complete-empty.
func TestDiscoveryBudgetFrontier(t *testing.T) {
	f := &fakeSearch{prs: prs(100, discEpoch.Add(24*time.Hour))}
	// Push the newest entities into the open-ended window.
	for i := 80; i < 100; i++ {
		f.prs[i].created = discStart.Add(-time.Duration(100-i) * time.Hour)
		f.prs[i].updated = f.prs[i].created
	}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "", ""))
	res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Budget: entitydiscovery.Budget{Requests: 6, BackfillRequests: 2}}, (&collected{}).emit)
	o, _ := passOutcome(res)
	assert.Equal(t, entitydiscovery.OutcomeIncomplete, o)
	got := outcomes(res)
	ws := p.windows(discStart)
	assert.Equal(t, entitydiscovery.OutcomeComplete, got[ws[len(ws)-1].id].Outcome, "the newest window was traversed")
	assert.Equal(t, entitydiscovery.OutcomeIncomplete, got[ws[1].id].Outcome, "the large old window is beyond the frontier")
	assert.Equal(t, entitydiscovery.ReasonBudget, got[ws[1].id].Reason)
	assert.NotEmpty(t, res.Backfill)
}

// DC-18: in a scope too large for one pass, with a new process (fresh
// plan) for every pass, every window is visited within a bounded number of
// passes and a candidate deep inside a large old window is rediscovered.
func TestDiscoveryBackfillRotationReachesDeepCandidates(t *testing.T) {
	// 120 old entities spread across the first window, 40 recent ones.
	old := prs(120, discEpoch.Add(time.Hour))
	for i := range old {
		old[i].created = discEpoch.Add(time.Duration(i) * 18 * time.Hour)
		old[i].updated = old[i].created
	}
	recent := prs(40, discStart.Add(-60*time.Hour))
	for i := range recent {
		recent[i].number += 1000
	}
	f := &fakeSearch{prs: append(old, recent...)}
	deep := "fullsend:entity:v1:github:github.com:change_proposal:PR_60"
	var visited = map[string]bool{}
	foundDeep := -1
	for pass := range 40 {
		a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
		p := mustPlan(t, a, sel("review", "", ""))
		var c collected
		res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: int64(pass), Budget: entitydiscovery.Budget{Requests: 12, BackfillRequests: 6}}, c.emit)
		for _, id := range res.Backfill {
			visited[strings.SplitN(id, "[", 2)[0]] = true
		}
		for _, part := range res.Partitions {
			if part.Outcome == entitydiscovery.OutcomeComplete {
				visited[part.ID] = true // covered without needing backfill
			}
		}
		for _, part := range res.Partitions {
			if part.Backfill {
				assert.False(t, part.SettledBoundary.IsZero())
			}
		}
		if c.ids[deep] && foundDeep < 0 {
			foundDeep = pass
		}
	}
	p := mustPlan(t, newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{AdvancedSearch: true}), sel("review", "", ""))
	for _, w := range p.windows(discStart)[:len(p.windows(discStart))-1] {
		assert.True(t, visited[w.id], "window %s never covered or visited for backfill", w.id)
	}
	assert.GreaterOrEqual(t, foundDeep, 0, "deep candidate never rediscovered")
}

// DC-18 with the smallest accepted backfill allocation: one reserved request
// still leaves enough budget for a backfill visit to subdivide, so a
// candidate beyond both traversal frontiers is rediscovered.
func TestDiscoveryBackfillMinimalBudgetReachesDeepCandidates(t *testing.T) {
	old := prs(120, discEpoch.Add(time.Hour))
	for i := range old {
		old[i].created = discEpoch.Add(time.Duration(i) * 18 * time.Hour)
		old[i].updated = old[i].created
	}
	recent := prs(40, discStart.Add(-60*time.Hour))
	for i := range recent {
		recent[i].number += 1000
	}
	f := &fakeSearch{prs: append(old, recent...)}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	deep := "fullsend:entity:v1:github:github.com:change_proposal:PR_60"
	for pass := range 400 {
		p := mustPlan(t, a, sel("review", "", ""))
		var c collected
		p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: int64(pass), Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 1}}, c.emit)
		if c.ids[deep] {
			return
		}
	}
	t.Fatal("deep candidate never rediscovered with Requests=5 and BackfillRequests=1")
}

// DC-18 with candidates concentrated in one small part of one window: with
// the smallest accepted backfill allocation each visit can learn one level of
// the range, so the rotation must also reach small ranges without requests to
// learn their ancestors. Every candidate, including those in the middle of
// the dense cluster, is eventually rediscovered.
func TestDiscoveryBackfillDenseClusterEventuallyDiscovered(t *testing.T) {
	epoch := discStart.Add(-12 * time.Hour)
	// 25 distinct creation times, five seconds apart (more than one page of
	// 10), all inside one first-level part of one window.
	var all []fakePR
	add := func(n int, created time.Time) {
		all = append(all, fakePR{number: n, created: created, updated: created})
	}
	for i := range 25 {
		add(100+i, epoch.Add(time.Hour+time.Duration(i)*5*time.Second))
	}
	for i := range 5 {
		add(200+i, epoch.Add(time.Duration(i+1)*20*time.Minute))
	}
	for i := range 25 {
		add(300+i, discStart.Add(-3*time.Hour+time.Duration(i)*5*time.Minute))
	}
	f := &fakeSearch{prs: all}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true, Epoch: epoch, PartitionWidth: 4 * time.Hour})
	want := map[string]bool{}
	for _, pr := range all {
		want[fmt.Sprintf("fullsend:entity:v1:github:github.com:change_proposal:PR_%d", pr.number)] = true
	}
	seen := map[string]bool{}
	for pass := range 3000 {
		p := mustPlan(t, a, sel("review", "", ""))
		var c collected
		p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: int64(pass), Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 1}}, c.emit)
		for id := range c.ids {
			seen[id] = true
		}
		if len(seen) >= len(want) {
			return
		}
	}
	var missing []string
	for id := range want {
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	t.Fatalf("%d of %d candidates never rediscovered: %v", len(missing), len(want), missing)
}

// DC-18 with more than 1,000 old matches concentrated in one subdivision of
// one window, newer matches that fill the main traversal, and the smallest
// accepted backfill allocation. A visit cannot afford to size every level, so
// the dense part is learned from earlier visits and subdivided until every
// candidate is rediscovered, without ever requesting beyond search's cap.
func TestDiscoveryBackfillDenseBeyondSearchCapEventuallyDiscovered(t *testing.T) {
	var all []fakePR
	// 1,001 old matches, 12 seconds apart: more than search can reach in one
	// query, inside one first-level part of the window, and spanning two of
	// its sub-parts.
	for i := range 1001 {
		c := discEpoch.Add(150*time.Minute + time.Duration(i)*12*time.Second)
		all = append(all, fakePR{number: 10000 + i, created: c, updated: c})
	}
	// Newer matches that fill the freshness probe and the two-request main
	// traversal (the keyset's inclusive bound rereads one per page), so only
	// backfill can reach the old ones.
	for i := range 199 {
		c := discStart.Add(-time.Duration(i+1) * time.Hour)
		all = append(all, fakePR{number: 20000 + i, created: c, updated: c})
	}
	f := &fakeSearch{prs: all, reach: maxSearchResults}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 100, PartitionWidth: 400 * 24 * time.Hour})
	seen := map[string]bool{}
	// Slots that keep selecting the first part of the open-ended window at the
	// first level, so the visits differ only in the choices below it. The
	// choice at each level is the next base-64 digit of slot/windows.
	n := len(mustPlan(t, a, sel("review", "", "")).windows(discStart))
	for pass := range 10 * maxBackfillSplit {
		slot := int64(pass*maxBackfillSplit*n + n - 1)
		p := mustPlan(t, a, sel("review", "", ""))
		var c collected
		p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: slot, Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 1}}, c.emit)
		for id := range c.ids {
			seen[id] = true
		}
		if len(seen) == len(all) {
			return
		}
	}
	t.Fatalf("%d of %d candidates rediscovered", len(seen), len(all))
}

// DC-18 requires a new process for every pass: with a fresh adapter per pass
// no remembered size survives, so progress through the dense range beyond
// search's cap must come from the clock-derived rotation alone.
func TestDiscoveryBackfillDenseBeyondSearchCapFreshProcessPerPass(t *testing.T) {
	var all []fakePR
	for i := range 1001 {
		c := discEpoch.Add(150*time.Minute + time.Duration(i)*12*time.Second)
		all = append(all, fakePR{number: 10000 + i, created: c, updated: c})
	}
	for i := range 199 {
		c := discStart.Add(-time.Duration(i+1) * time.Hour)
		all = append(all, fakePR{number: 20000 + i, created: c, updated: c})
	}
	f := &fakeSearch{prs: all, reach: maxSearchResults}
	seen := map[string]bool{}
	n := len(mustPlan(t, newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 100, PartitionWidth: 400 * 24 * time.Hour}), sel("review", "", "")).windows(discStart))
	for pass := range 10 * maxBackfillSplit {
		// A new adapter, as a new process would build.
		a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 100, PartitionWidth: 400 * 24 * time.Hour})
		slot := int64(pass*maxBackfillSplit*n + n - 1)
		p := mustPlan(t, a, sel("review", "", ""))
		var c collected
		p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: slot, Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 1}}, c.emit)
		for id := range c.ids {
			seen[id] = true
		}
		if len(seen) == len(all) {
			return
		}
	}
	t.Fatalf("%d of %d candidates rediscovered", len(seen), len(all))
}

// A failed offset-page request is recorded on its partition and window, so
// the pass reports the failure or the rate limit instead of an ordinary
// budget stop.
func TestDiscoveryBackfillOffsetPageErrors(t *testing.T) {
	cases := map[string]struct {
		status  int
		outcome entitydiscovery.Outcome
		reason  entitydiscovery.Reason
	}{
		"auth failure": {status: http.StatusUnauthorized, outcome: entitydiscovery.OutcomeFailed, reason: entitydiscovery.ReasonProviderError},
		"rate limited": {status: http.StatusTooManyRequests, outcome: entitydiscovery.OutcomeIncomplete, reason: entitydiscovery.ReasonRateLimited},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			old := prs(120, discEpoch.Add(time.Hour))
			for i := range old {
				old[i].created = discEpoch.Add(time.Duration(i) * 18 * time.Hour)
				old[i].updated = old[i].created
			}
			recent := prs(40, discStart.Add(-60*time.Hour))
			for i := range recent {
				recent[i].number += 1000
			}
			f := &fakeSearch{prs: append(old, recent...)}
			f.status = func(n int) int {
				if f.params[n]["page"] != "1" {
					return tc.status
				}
				return 0
			}
			a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
			p := mustPlan(t, a, sel("review", "", ""))
			res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Budget: entitydiscovery.Budget{Requests: 24, BackfillRequests: 12}}, (&collected{}).emit)
			require.NotEmpty(t, f.params)
			var offset bool
			for _, pr := range f.params {
				offset = offset || pr["page"] != "1"
			}
			require.True(t, offset, "the pass requested an offset page")
			o, r := passOutcome(res)
			assert.Equal(t, tc.outcome, o)
			assert.Equal(t, tc.reason, r)
		})
	}
}

// Credential isolation: an adapter is bound to one credential scope and
// plans no other, so results fetched with its token never carry another
// scope's label.
func TestDiscoveryCredentialScopeBinding(t *testing.T) {
	f := &fakeSearch{prs: prs(2, discEpoch.Add(time.Hour))}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	other := discScope
	other.CredentialScope = "app-2"
	s := sel("review", "", "")
	s.Scope = other
	_, err := a.Plan(other, []entitydiscovery.Selection{s})
	require.ErrorIs(t, err, entitydiscovery.ErrUnsupported)
	assert.Empty(t, f.queries)

	handed := map[string]bool{}
	c := &entitydiscovery.Coordinator{
		Adapters:   map[string]entitydiscovery.Adapter{"github": a},
		Selections: func() []entitydiscovery.Selection { return []entitydiscovery.Selection{sel("review", "", ""), s} },
		Handoff: func(_ context.Context, rc entitydiscovery.RoutedCandidate) bool {
			handed[rc.Scope.CredentialScope] = true
			return true
		},
		Now: func() time.Time { return discStart },
	}
	reports := c.Poll(context.Background())
	require.Len(t, reports, 2)
	byCred := map[string]entitydiscovery.PassReport{}
	for _, r := range reports {
		byCred[r.Scope.CredentialScope] = r
	}
	assert.Equal(t, entitydiscovery.OutcomeComplete, byCred["app-1"].Outcome)
	assert.Equal(t, entitydiscovery.OutcomeUnsupported, byCred["app-2"].Outcome)
	assert.Equal(t, map[string]bool{"app-1": true}, handed, "nothing is handed off under the unbound credential scope")
}

// A selection change served with an empty search response is still seen at
// the page boundary, so the old plan's coverage is not accepted.
func TestDiscoveryEmptyPageDetectsPlanChange(t *testing.T) {
	var changed atomic.Bool
	f := &fakeSearch{
		before: func(n int) {
			if n == 0 {
				changed.Store(true)
			}
		},
	}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	c := &entitydiscovery.Coordinator{
		Adapters: map[string]entitydiscovery.Adapter{"github": a},
		Selections: func() []entitydiscovery.Selection {
			if changed.Load() {
				return []entitydiscovery.Selection{sel("review", "is:open", "")}
			}
			return []entitydiscovery.Selection{sel("review", "", "")}
		},
		Now: func() time.Time { return discStart },
	}
	reports := c.Poll(context.Background())
	require.Len(t, reports, 2)
	assert.Equal(t, entitydiscovery.OutcomeIncomplete, reports[0].Outcome)
	assert.Equal(t, entitydiscovery.ReasonPlanChanged, reports[0].Reason)
	assert.False(t, reports[0].CompleteEmpty())
	assert.Equal(t, entitydiscovery.OutcomeComplete, reports[1].Outcome)
	assert.NotEqual(t, reports[0].PlanIdentity, reports[1].PlanIdentity)
}

func TestDiscoveryPriorityPartitions(t *testing.T) {
	f := &fakeSearch{prs: prs(5, discEpoch.Add(time.Hour))}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "", ""))
	ws := p.windows(discStart)
	res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Priority: []string{ws[1].id, "unknown", ws[1].id}}, (&collected{}).emit)
	assert.Contains(t, f.queries[1], "created:"+ts(ws[1].lo)+".."+ts(ws[1].hi.Add(-time.Second)), "retried partition visited before the main traversal")
	o, _ := passOutcome(res)
	assert.Equal(t, entitydiscovery.OutcomeComplete, o)
}

func TestDiscoveryCoordinatorEndToEnd(t *testing.T) {
	f := &fakeSearch{prs: prs(3, discEpoch.Add(time.Hour))}
	f.prs[0].labels = []string{"Bug"}
	f.prs[1].labels = []string{"wip"}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	routes := map[int][]string{}
	c := &entitydiscovery.Coordinator{
		Adapters: map[string]entitydiscovery.Adapter{"github": a},
		Selections: func() []entitydiscovery.Selection {
			return []entitydiscovery.Selection{sel("review", "is:open", "label:bug"), sel("code", "is:open", "-label:wip")}
		},
		Handoff: func(_ context.Context, rc entitydiscovery.RoutedCandidate) bool {
			for _, r := range rc.Routes {
				routes[rc.Number] = append(routes[rc.Number], r.Harness)
			}
			return true
		},
		Now: func() time.Time { return discStart },
	}
	reports := c.Poll(context.Background())
	require.Len(t, reports, 1)
	assert.Equal(t, entitydiscovery.OutcomeComplete, reports[0].Outcome)
	assert.Equal(t, 3, reports[0].Found)
	assert.Equal(t, map[int][]string{1: {"review", "code"}, 3: {"code"}}, routes)
	for _, q := range f.queries {
		assert.Contains(t, q, "((is:open label:bug) OR (is:open -label:wip))", "one combined search for both harnesses")
	}
}

// freshAdapters builds a new adapter over the fake index for every call, as a
// new process for every pass would, without a new server each time.
func freshAdapters(t *testing.T, f *fakeSearch, opts DiscoveryOptions) func() *DiscoveryAdapter {
	t.Helper()
	first := newDiscoveryTest(t, f, opts)
	return func() *DiscoveryAdapter {
		a, err := NewDiscoveryAdapter(first.c, DiscoveryOptions{Host: first.host, CredentialScope: first.credScope, AdvancedSearch: first.advanced, PageSize: first.pageSize, PartitionWidth: first.width, Epoch: first.epoch})
		require.NoError(t, err)
		return a
	}
}

// The search cap makes only whole pages reachable, so a page size that does
// not divide it is rounded down to a divisor that does.
func TestNewDiscoveryAdapterPageSizeDividesSearchCap(t *testing.T) {
	for in, want := range map[int]int{1: 1, 99: 50, 3: 2, 100: 100, 40: 40, 0: 100, 101: 100} {
		a, err := NewDiscoveryAdapter(New("t"), DiscoveryOptions{Host: "github.com", CredentialScope: "app-1", PageSize: in})
		require.NoError(t, err)
		assert.Equal(t, want, a.pageSize, "PageSize %d", in)
		assert.Zero(t, maxSearchResults%a.pageSize)
	}
}

// A page size that does not divide the cap (here 99) would leave a final
// partial page that search rejects; the rounded size reaches every match of
// a range through the cap-limited pages in both directions.
func TestDiscoveryBackfillNonDivisorPageSize(t *testing.T) {
	var all []fakePR
	// 1,001 old matches, 12 seconds apart.
	for i := range 1001 {
		c := discEpoch.Add(150*time.Minute + time.Duration(i)*12*time.Second)
		all = append(all, fakePR{number: 10000 + i, created: c, updated: c})
	}
	// Newer matches that fill the freshness probe and main traversal of the
	// rounded page size of 50.
	for i := range 99 {
		c := discStart.Add(-time.Duration(i+1) * time.Hour)
		all = append(all, fakePR{number: 20000 + i, created: c, updated: c})
	}
	f := &fakeSearch{prs: all, reach: maxSearchResults}
	next := freshAdapters(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 99, PartitionWidth: 400 * 24 * time.Hour})
	assert.Equal(t, 50, next().pageSize)
	seen := map[string]bool{}
	n := len(mustPlan(t, next(), sel("review", "", "")).windows(discStart))
	for pass := range 10 * maxBackfillSplit {
		slot := int64(pass*maxBackfillSplit*n + n - 1)
		var c collected
		mustPlan(t, next(), sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: slot, Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 1}}, c.emit)
		for id := range c.ids {
			seen[id] = true
		}
		if len(seen) == len(all) {
			return
		}
	}
	t.Fatalf("%d of %d candidates rediscovered", len(seen), len(all))
}

// DC-18 with a request budget of three, which leaves backfill a single
// request, and a new process for every pass: the visit cannot learn the size
// of the window or subdivide it, so the rotation alone must move the read off
// the window's oldest page.
func TestDiscoveryBackfillSingleRequestBudgetFreshProcess(t *testing.T) {
	old := prs(120, discEpoch.Add(time.Hour))
	for i := range old {
		old[i].created = discEpoch.Add(time.Duration(i) * 18 * time.Hour)
		old[i].updated = old[i].created
	}
	recent := prs(40, discStart.Add(-60*time.Hour))
	for i := range recent {
		recent[i].number += 1000
	}
	f := &fakeSearch{prs: append(old, recent...)}
	next := freshAdapters(t, f, DiscoveryOptions{AdvancedSearch: true})
	deep := "fullsend:entity:v1:github:github.com:change_proposal:PR_60"
	for pass := range 2000 {
		var c collected
		res := mustPlan(t, next(), sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: int64(pass), Budget: entitydiscovery.Budget{Requests: 3, BackfillRequests: 1}}, c.emit)
		assert.NotEmpty(t, res.Backfill, "pass %d spent its backfill request", pass)
		if c.ids[deep] {
			return
		}
	}
	t.Fatal("deep candidate never rediscovered with Requests=3 and BackfillRequests=1")
}

// DC-18 for a range too dense for the search cap even after the first
// subdivision levels: 3,100 matches (three per second) inside one part that
// a four-level blind subdivision would leave at over 1,000 matches. Rotating
// pages in both directions reaches only a range's first and last 1,000, so
// the middle matches are found only if the blind descent goes deeper. With
// fresh adapters (no remembered size) and slots that keep choosing the first
// part at every level, the digit of the fourth blind level and the page
// rotation are enumerated.
func TestDiscoveryBackfillDenseDeepestSubdivisionFreshProcess(t *testing.T) {
	width := 400 * 24 * time.Hour
	var all []fakePR
	// The first part of the first window starts at the working start of the
	// open-ended window before the epoch.
	start := defaultDiscoveryEpoch
	for i := range 3100 {
		c := start.Add(time.Duration(i/3) * time.Second)
		all = append(all, fakePR{number: 10000 + i, created: c, updated: c})
	}
	for i := range 199 {
		c := discStart.Add(-time.Duration(i+1) * time.Hour)
		all = append(all, fakePR{number: 20000 + i, created: c, updated: c})
	}
	f := &fakeSearch{prs: all, reach: maxSearchResults}
	next := freshAdapters(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 100, PartitionWidth: width})
	levels := int64(next().splitDepth) // blind levels at depth 1, plus one
	seen := map[string]bool{}
	// The open-ended window spans from 2008, so the range of 3,100 matches
	// is isolated after five blind levels, not four.
	const extra = 5
	digitStep := int64(1) << (3 * (extra - 1)) // 8^(extra-1)
	rotationStep := digitStep * 8
	for digit := range int64(8) {
		for rotation := range int64(20) { // 10 pages, two directions
			tail := extra + levels*(digit*digitStep+rotationStep*rotation)
			slot := tail * maxBackfillSplit * int64(len(mustPlan(t, next(), sel("review", "", "")).windows(discStart)))
			var c collected
			mustPlan(t, next(), sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: slot, Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 1}}, c.emit)
			for id := range c.ids {
				seen[id] = true
			}
		}
	}
	assert.Equal(t, len(all), len(seen), "every candidate of the dense range is rediscovered")
}

// A repository name that could alter the search query is rejected at planning
// time, while ordinary owner/repo names are accepted.
func TestDiscoveryPlanRejectsUnsafeRepository(t *testing.T) {
	a := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{AdvancedSearch: true})
	for name, repository := range map[string]string{
		"newline in repo":     "o/r\nis:issue",
		"carriage return":     "o/r\ris:issue",
		"newline in owner":    "o\n/r",
		"control character":   "o/r\x00",
		"quote in repo":       `o/r"`,
		"quote in owner":      `"o/r`,
		"parenthesis":         "o/(r)",
		"colon":               "o/r:x",
		"boolean punctuation": "o/r OR x",
		"tab":                 "o/r\tx",
		"extra slash":         "o/r/x",
		"empty owner":         "/r",
		"empty repo":          "o/",
		"unicode line break":  "o/r\u2028x",
		"comma":               "o,p/r",
		"owner dot":           "o.p/r",
		"owner with plus":     "o+p/r",
		"repo with star":      "o/r*",
		"repo with backslash": "o/r\\x",
	} {
		t.Run(name, func(t *testing.T) {
			scope := discScope
			scope.Repository = repository
			s := sel("h", "", "")
			s.Scope = scope
			_, err := a.Plan(scope, []entitydiscovery.Selection{s})
			require.ErrorIs(t, err, entitydiscovery.ErrUnsupported)
		})
	}
	for _, repository := range []string{"o/r", "my-org/my_repo.go", "O_1/.github"} {
		scope := discScope
		scope.Repository = repository
		s := sel("h", "", "")
		s.Scope = scope
		_, err := a.Plan(scope, []entitydiscovery.Selection{s})
		require.NoError(t, err, repository)
	}
}

// An offset page is delivered even when it is empty or the response omitted
// total_count, so the coordinator sees every page boundary.
func TestDiscoveryReadOffsetPagesDeliversEveryPage(t *testing.T) {
	cases := map[string]*fakeSearch{
		"empty page":       {prs: prs(400, discEpoch.Add(time.Hour)), empty: func(int) bool { return true }, total: func(int, int) int { return 0 }},
		"no total_count":   {prs: prs(400, discEpoch.Add(time.Hour)), drop: func(int) []string { return []string{"total_count"} }},
		"empty with total": {prs: prs(400, discEpoch.Add(time.Hour)), empty: func(int) bool { return true }},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
			p := mustPlan(t, a, sel("review", "", ""))
			var c collected
			s := &ghPass{p: p, ctx: context.Background(), emit: c.emit, left: 10, settled: discStart, results: map[string]entitydiscovery.PartitionReport{}}
			require.True(t, s.readOffsetPages(ghWindow{id: "w"}, "w", time.Time{}, time.Time{}, 1, 2, 1, "asc"))
			require.Len(t, c.pages, 1, "the page is delivered")
			if name == "no total_count" {
				assert.Len(t, c.pages[0], 10, "the items of a page without a count are delivered")
			}
		})
	}
}

// A rotating offset near the last reachable page wraps to the first page
// instead of spending less than the allocation.
func TestDiscoveryReadOffsetPagesWraps(t *testing.T) {
	f := &fakeSearch{prs: prs(400, discEpoch.Add(time.Hour))}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "", ""))
	var c collected
	s := &ghPass{p: p, ctx: context.Background(), emit: c.emit, left: 10, settled: discStart, results: map[string]entitydiscovery.PartitionReport{}}
	w := ghWindow{id: "w"}
	require.True(t, s.readOffsetPages(w, "w", time.Time{}, time.Time{}, 1, 40, 4, "asc"))
	var pages []string
	for _, pr := range f.params {
		pages = append(pages, pr["page"])
	}
	// 400 matches of 10 per page: page 40 is the last, so the rotation wraps.
	assert.Equal(t, []string{"40", "1", "2", "3"}, pages)
	assert.Equal(t, 6, s.left)
}

// A fresh process with no remembered size descends into a range narrower than
// the blind fan-out using as many parts as it has whole seconds, so a dense
// range of a few seconds is not left to its first and last 1,000 matches.
func TestDiscoveryBackfillBlindDescentNarrowRange(t *testing.T) {
	f := &fakeSearch{prs: prs(50, discEpoch.Add(time.Hour))}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "", ""))
	var c collected
	s := &ghPass{p: p, ctx: context.Background(), emit: c.emit, left: 1, settled: discStart, results: map[string]entitydiscovery.PartitionReport{}}
	lo := discEpoch.Add(time.Hour)
	hi := lo.Add(7 * time.Second)
	w := ghWindow{id: windowID(lo, hi), lo: lo, hi: hi}
	// A rotation of one descends one blind level, into the first part.
	s.readLastRequest(w, w.id, lo, hi, 0, 1, 0)
	require.Equal(t, []string{w.id + "[1/7]"}, s.backfill, "a 7-second range is split into 7 parts, not abandoned at the fan-out of 8")
	require.Len(t, f.queries, 1)
	assert.Contains(t, f.queries[0], "created:"+ts(lo)+".."+ts(lo))
}

// A visit's last request records the range it actually read: the final
// subpartition id appears in Backfill with an incomplete report and its
// settled boundary.
func TestDiscoveryBackfillLastRequestRecordsVisitedRange(t *testing.T) {
	old := prs(120, discEpoch.Add(time.Hour))
	for i := range old {
		old[i].created = discEpoch.Add(time.Duration(i) * 18 * time.Hour)
		old[i].updated = old[i].created
	}
	recent := prs(40, discStart.Add(-60*time.Hour))
	for i := range recent {
		recent[i].number += 1000
	}
	f := &fakeSearch{prs: append(old, recent...)}
	next := freshAdapters(t, f, DiscoveryOptions{AdvancedSearch: true})
	for pass := range 200 {
		res := mustPlan(t, next(), sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: int64(pass), Budget: entitydiscovery.Budget{Requests: 3, BackfillRequests: 1}}, (&collected{}).emit)
		require.NotEmpty(t, res.Backfill, "pass %d", pass)
		reports := outcomes(res)
		for _, id := range res.Backfill {
			r, ok := reports[id]
			require.True(t, ok, "pass %d: backfill id %q has a report", pass, id)
			assert.True(t, r.Backfill, "pass %d: %q", pass, id)
			assert.Equal(t, entitydiscovery.OutcomeIncomplete, r.Outcome, "pass %d: %q", pass, id)
			assert.False(t, r.SettledBoundary.IsZero(), "pass %d: %q", pass, id)
		}
	}
}

// A range narrower than the largest fan-out but holding more than the search
// cap is split into fewer, one-second-or-wider parts instead of abandoned: a
// reused adapter, which remembers the range's size, keeps descending into it.
func TestDiscoveryBackfillDenseShortRangeReusedAdapter(t *testing.T) {
	width := 400 * 24 * time.Hour
	// A pass time that makes the third subdivision level of the open-ended
	// window about 33 seconds wide, below the largest fan-out of 64.
	start := discEpoch.Add(100 * 24 * time.Hour)
	var all []fakePR
	// 1,500 matches, 50 per second, in the 30 seconds from the window start.
	for i := range 1500 {
		c := discEpoch.Add(time.Duration(i/50) * time.Second)
		all = append(all, fakePR{number: 10000 + i, created: c, updated: c})
	}
	for i := range 199 {
		c := start.Add(-time.Duration(i+1) * time.Hour)
		all = append(all, fakePR{number: 20000 + i, created: c, updated: c})
	}
	f := &fakeSearch{prs: all, reach: maxSearchResults}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 100, PartitionWidth: width})
	n := len(mustPlan(t, a, sel("review", "", "")).windows(start))
	// A slot that selects the first part at every level.
	slot := int64(n - 1)
	for range 100 {
		res := mustPlan(t, a, sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: start, Slot: slot, Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 1}}, (&collected{}).emit)
		for _, id := range res.Backfill {
			// The 32-second range splits into 32 one-second parts, not 64.
			if strings.HasSuffix(id, "/32]") {
				return
			}
		}
	}
	t.Fatal("the dense 32-second range was never subdivided into one-second parts")
}

// Resends of the main traversal's requests are charged against its
// allocation, so a search that needed a retry cannot spend the backfill
// reserve: backfill still runs while transient errors persist.
func TestDiscoveryRetriesDoNotSpendBackfillReserve(t *testing.T) {
	f := &fakeSearch{prs: prs(25, discEpoch.Add(time.Hour))}
	// The probe succeeds; every later first attempt fails once and its
	// resend succeeds.
	f.status = func(n int) int {
		if n >= 1 && n%2 == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	res := mustPlan(t, a, sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 2}}, (&collected{}).emit)
	assert.LessOrEqual(t, len(f.queries), 5, "every HTTP attempt counts against the pass budget")
	assert.NotEmpty(t, res.Backfill, "the backfill reserve survives the main traversal's retries")
}

// A retry rejected at the main traversal's allocation ends that traversal
// only: the reserved requests still go to backfill.
func TestDiscoveryRetryRejectedAtAllocationKeepsBackfill(t *testing.T) {
	f := &fakeSearch{prs: prs(25, discEpoch.Add(time.Hour))}
	// The probe succeeds; the main traversal's first attempt fails and its
	// resend is rejected because only the reserve would remain.
	f.status = func(n int) int {
		if n == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	res := mustPlan(t, a, sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Budget: entitydiscovery.Budget{Requests: 4, BackfillRequests: 2}}, (&collected{}).emit)
	assert.LessOrEqual(t, len(f.queries), 4)
	assert.NotEmpty(t, res.Backfill, "backfill runs although the main traversal's retry was rejected")
}

// Priority retries that use the main allocation do not push the main
// traversal into the backfill reserve.
func TestDiscoveryPriorityRetriesKeepBackfillReserve(t *testing.T) {
	f := &fakeSearch{prs: prs(25, discEpoch.Add(time.Hour))}
	// The probe succeeds; the priority partition's attempt and resend fail,
	// and the next resend is rejected at its allocation.
	f.status = func(n int) int {
		if n == 1 || n == 2 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "", ""))
	ws := p.windows(discStart)
	res := p.Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Priority: []string{ws[1].id}, Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 2}}, (&collected{}).emit)
	assert.LessOrEqual(t, len(f.queries), 5)
	assert.NotEmpty(t, res.Backfill, "the main traversal did not consume the backfill reserve")
}

// A range that holds more than search can reach but cannot be subdivided
// below one second still gets a sampled page, reported as incomplete.
func TestDiscoveryBackfillUnsplittableRangeIsSampled(t *testing.T) {
	lo := discEpoch.Add(time.Hour)
	hi := lo.Add(time.Second)
	var all []fakePR
	for i := range 1500 {
		all = append(all, fakePR{number: i + 1, created: lo, updated: lo})
	}
	f := &fakeSearch{prs: all, reach: maxSearchResults}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "", ""))
	w := ghWindow{id: windowID(lo, hi), lo: lo, hi: hi}
	// A remembered size beyond the cap sends the visit straight to
	// subdivision, which a one-second range cannot take.
	var c collected
	s := &ghPass{p: p, ctx: context.Background(), emit: c.emit, left: 3, settled: discStart, results: map[string]entitydiscovery.PartitionReport{}}
	s.learnSize(w.id, 1500)
	s.visitBackfill(w, 0)
	require.Len(t, f.queries, 1, "one reachable page is read")
	assert.NotEmpty(t, c.ids)
	r := s.results[w.id]
	assert.Equal(t, entitydiscovery.OutcomeIncomplete, r.Outcome)
	assert.Contains(t, r.Detail, "cannot be subdivided")
	for id, rep := range s.results {
		assert.NotEqual(t, entitydiscovery.OutcomeComplete, rep.Outcome, "the sample must not claim coverage of %q", id)
	}
}

// The open-ended window before a configured epoch is divided over a range
// that starts before every entity, so an entity far older than one width
// before the epoch lies inside exactly one part of any split.
func TestDiscoveryOpenWindowSplitCoversEntitiesBeforeEpoch(t *testing.T) {
	f := &fakeSearch{}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	assert.Equal(t, defaultDiscoveryEpoch, a.openStart())
	p := mustPlan(t, a, sel("review", "", ""))
	s := &ghPass{p: p, ctx: context.Background(), emit: (&collected{}).emit, left: 3, settled: discStart, results: map[string]entitydiscovery.PartitionReport{}}
	old := time.Date(2012, 6, 1, 0, 0, 0, 0, time.UTC)
	const k = int64(maxBackfillSplit)
	found := 0
	for j := range k {
		lo, hi, ok := s.splitRange(time.Time{}, discEpoch, j, k)
		require.True(t, ok)
		if (lo.IsZero() || !old.Before(lo)) && old.Before(hi) {
			found++
		}
	}
	assert.Equal(t, 1, found)
	_, hi0, _ := s.splitRange(time.Time{}, discEpoch, 0, k)
	assert.True(t, hi0.Before(discEpoch.Add(-a.width)), "the first part is narrow, not stretched over the open start")
}

// A last-request sample whose emit callback stops the pass reports the stop,
// not an ordinary budget sample.
func TestDiscoveryBackfillLastRequestEmitStops(t *testing.T) {
	f := &fakeSearch{prs: prs(50, discEpoch.Add(time.Hour))}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "", ""))
	s := &ghPass{p: p, ctx: context.Background(), emit: func([]entitydiscovery.Candidate) bool { return false }, left: 1, settled: discStart, results: map[string]entitydiscovery.PartitionReport{}}
	lo := discEpoch.Add(time.Hour)
	hi := lo.Add(100 * time.Hour)
	w := ghWindow{id: windowID(lo, hi), lo: lo, hi: hi}
	s.readLastRequest(w, w.id, lo, hi, 0, 0, 0)
	r := s.results[w.id]
	assert.Equal(t, entitydiscovery.OutcomeIncomplete, r.Outcome)
	assert.Equal(t, entitydiscovery.ReasonInterrupted, r.Reason)
	assert.True(t, r.Backfill)
}

// A probe whose first attempt fails is charged its resend, so with a tight
// budget the backfill reserve survives instead of passing to the main
// traversal.
func TestDiscoveryProbeRetryKeepsBackfillReserve(t *testing.T) {
	f := &fakeSearch{prs: prs(25, discEpoch.Add(time.Hour))}
	// Only the probe's first attempt fails; its resend succeeds.
	f.status = func(n int) int {
		if n == 0 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true})
	res := mustPlan(t, a, sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Budget: entitydiscovery.Budget{Requests: 4, BackfillRequests: 2}}, (&collected{}).emit)
	assert.LessOrEqual(t, len(f.queries), 4)
	require.GreaterOrEqual(t, len(f.queries), 3, "the probe, its resend and backfill ran")
	assert.NotEmpty(t, res.Backfill, "the reserve was not spent by the main traversal")
}

// Every id in Backfill has a PartitionReport even when a reused adapter
// remembers a nested range larger than search can reach and skips its sizing
// request.
func TestDiscoveryBackfillSubsetOfPartitionsReusedAdapter(t *testing.T) {
	var all []fakePR
	for i := range 1001 {
		c := discEpoch.Add(150*time.Minute + time.Duration(i)*12*time.Second)
		all = append(all, fakePR{number: 10000 + i, created: c, updated: c})
	}
	for i := range 199 {
		c := discStart.Add(-time.Duration(i+1) * time.Hour)
		all = append(all, fakePR{number: 20000 + i, created: c, updated: c})
	}
	f := &fakeSearch{prs: all, reach: maxSearchResults}
	a := newDiscoveryTest(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 100, PartitionWidth: 400 * 24 * time.Hour})
	n := len(mustPlan(t, a, sel("review", "", "")).windows(discStart))
	for pass := range 10 * maxBackfillSplit {
		slot := int64(pass*maxBackfillSplit*n + n - 1)
		res := mustPlan(t, a, sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: slot, Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 1}}, (&collected{}).emit)
		reports := outcomes(res)
		for _, id := range res.Backfill {
			r, ok := reports[id]
			require.True(t, ok, "pass %d: backfill id %q has a report", pass, id)
			assert.True(t, r.Backfill, "pass %d: %q", pass, id)
		}
	}
}

// A page size of one with exactly two backfill requests left still subdivides:
// a fresh process per pass reaches the middle candidates of an old window.
func TestDiscoveryBackfillPageSizeOneFreshProcess(t *testing.T) {
	var all []fakePR
	for i := range 20 {
		c := discEpoch.Add(150*time.Minute + time.Duration(i)*time.Hour)
		all = append(all, fakePR{number: 10000 + i, created: c, updated: c})
	}
	for i := range 5 {
		c := discStart.Add(-time.Duration(i+1) * time.Hour)
		all = append(all, fakePR{number: 20000 + i, created: c, updated: c})
	}
	f := &fakeSearch{prs: all, reach: maxSearchResults}
	next := freshAdapters(t, f, DiscoveryOptions{AdvancedSearch: true, PageSize: 1, PartitionWidth: 400 * 24 * time.Hour})
	n := len(mustPlan(t, next(), sel("review", "", "")).windows(discStart))
	seen := map[string]bool{}
	for pass := range 40 * maxBackfillSplit {
		slot := int64(pass*n + n - 1)
		var c collected
		mustPlan(t, next(), sel("review", "", "")).Execute(context.Background(), entitydiscovery.ExecuteOptions{Start: discStart, Slot: slot, Budget: entitydiscovery.Budget{Requests: 5, BackfillRequests: 2}}, c.emit)
		for id := range c.ids {
			seen[id] = true
		}
		if len(seen) == len(all) {
			return
		}
	}
	t.Fatalf("%d of %d candidates rediscovered", len(seen), len(all))
}
