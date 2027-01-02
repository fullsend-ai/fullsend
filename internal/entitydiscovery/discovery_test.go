package entitydiscovery

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeAdapter plans by recording its inputs; its plans emit scripted pages
// and report scripted partitions. Membership is looked up per candidate ID
// and selection harness.
type fakeAdapter struct {
	plans    []fakePlanCall
	pages    [][]Candidate
	parts    []PartitionReport
	member   map[string]map[string]Membership // candidate ID -> harness -> result
	planErr  error
	onPage   func(i int)
	executed int
	priority [][]string
	slots    map[string][]int64 // scope key -> slot of each execution
}

type fakePlanCall struct {
	scope Scope
	sels  []Selection
}

type fakePlan struct {
	a     *fakeAdapter
	scope Scope
	sels  []Selection
	ident string
}

func (a *fakeAdapter) Plan(scope Scope, sels []Selection) (Plan, error) {
	a.plans = append(a.plans, fakePlanCall{scope: scope, sels: sels})
	if a.planErr != nil {
		return nil, a.planErr
	}
	var parts []string
	for _, s := range sels {
		parts = append(parts, s.Harness+"="+s.SourceQuery+"&"+s.HarnessFilter)
	}
	return &fakePlan{a: a, scope: scope, sels: sels, ident: scope.Key() + "|" + strings.Join(parts, ",")}, nil
}

func (p *fakePlan) Identity() string    { return p.ident }
func (p *fakePlan) TimeDependent() bool { return false }

func (p *fakePlan) Execute(_ context.Context, opts ExecuteOptions, emit func([]Candidate) bool) ExecuteResult {
	p.a.executed++
	p.a.priority = append(p.a.priority, opts.Priority)
	if p.a.slots == nil {
		p.a.slots = map[string][]int64{}
	}
	p.a.slots[p.scope.Key()] = append(p.a.slots[p.scope.Key()], opts.Slot)
	for i, page := range p.a.pages {
		if p.a.onPage != nil {
			p.a.onPage(i)
		}
		if !emit(page) {
			break
		}
	}
	parts := p.a.parts
	if parts == nil {
		parts = []PartitionReport{{ID: "all", Outcome: OutcomeComplete}}
	}
	return ExecuteResult{Partitions: append([]PartitionReport(nil), parts...), FreshnessFirst: true, Backfill: []string{"bf"}}
}

func (p *fakePlan) Membership(c Candidate, i int) Membership {
	return p.a.member[c.ID][p.sels[i].Harness]
}

var (
	scopeA = Scope{Provider: "github", Endpoint: "github.com", Repository: "o/r", Kind: "change_proposal", CredentialScope: "cred-1"}
	scopeB = Scope{Provider: "github", Endpoint: "github.com", Repository: "o/r", Kind: "change_proposal", CredentialScope: "cred-2"}
)

func cand(id string, scope Scope) Candidate {
	return Candidate{ID: id, Scope: scope}
}

func fixedClock(t *time.Time) func() time.Time { return func() time.Time { return *t } }

func TestCombinedSearchOnePlanPerScope(t *testing.T) {
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA), cand("e2", scopeA)}, {cand("e1", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"review": MembershipMember, "code": MembershipMember}, "e2": {"review": MembershipNonMember, "code": MembershipUnknown}},
	}
	var handed []RoutedCandidate
	c := &Coordinator{
		Adapters: map[string]Adapter{"github": a},
		Selections: func() []Selection {
			return []Selection{
				{Harness: "review", Source: "native", Scope: scopeA, SourceQuery: "is:open"},
				{Harness: "code", Source: "native", Scope: scopeA, SourceQuery: "is:open", HarnessFilter: "draft:false"},
			}
		},
		Handoff: func(_ context.Context, rc RoutedCandidate) bool { handed = append(handed, rc); return true },
	}
	reports := c.Poll(context.Background())
	require.Len(t, reports, 1)
	assert.Equal(t, 1, a.executed, "one combined pass, never one per harness")
	require.NotEmpty(t, a.plans)
	assert.Len(t, a.plans[0].sels, 2, "both harness selections in one plan")
	r := reports[0]
	assert.Equal(t, OutcomeComplete, r.Outcome)
	assert.False(t, r.CompleteEmpty())
	assert.Equal(t, 2, r.Found, "duplicates removed by canonical identity")
	assert.Equal(t, 2, r.Routed)
	require.Len(t, handed, 2)
	assert.Equal(t, []Route{{Harness: "review", Source: "native", Membership: MembershipMember}, {Harness: "code", Source: "native", Membership: MembershipMember}}, handed[0].Routes)
	assert.Equal(t, []Route{{Harness: "code", Source: "native", Membership: MembershipUnknown}}, handed[1].Routes, "non-member not routed; unknown routed for the bound run to decide")
	assert.True(t, r.FreshnessFirst)
	assert.Equal(t, []string{"bf"}, r.Backfill)
}

func TestScopeIsolation(t *testing.T) {
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA), cand("e2", scopeB)}},
		member: map[string]map[string]Membership{"e1": {"h1": MembershipMember, "h2": MembershipMember}, "e2": {"h1": MembershipMember, "h2": MembershipMember}},
	}
	c := &Coordinator{
		Adapters: map[string]Adapter{"github": a},
		Selections: func() []Selection {
			return []Selection{{Harness: "h1", Scope: scopeA}, {Harness: "h2", Scope: scopeB}}
		},
	}
	reports := c.Poll(context.Background())
	require.Len(t, reports, 2, "different credential scopes plan separately")
	assert.Equal(t, 2, a.executed)
	for _, call := range a.plans {
		require.Len(t, call.sels, 1)
		assert.Equal(t, call.scope, call.sels[0].Scope)
	}
	for _, r := range reports {
		assert.Equal(t, 1, r.Found, "results never cross credential scopes")
		assert.Equal(t, 1, r.OutOfScope)
	}
}

func TestOutcomes(t *testing.T) {
	sels := func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} }
	cases := []struct {
		name     string
		a        *fakeAdapter
		adapters bool
		outcome  Outcome
		reason   Reason
		empty    bool
	}{
		{name: "DC-1 complete-empty", a: &fakeAdapter{}, adapters: true, outcome: OutcomeComplete, empty: true},
		{name: "DC-2 incomplete zero candidates", a: &fakeAdapter{parts: []PartitionReport{{ID: "p", Outcome: OutcomeIncomplete, Reason: ReasonUnprovenPages}}}, adapters: true, outcome: OutcomeIncomplete, reason: ReasonUnprovenPages},
		{name: "DC-6 capped", a: &fakeAdapter{parts: []PartitionReport{{ID: "p", Outcome: OutcomeComplete}, {ID: "q", Outcome: OutcomeIncomplete, Reason: ReasonCapped}}}, adapters: true, outcome: OutcomeIncomplete, reason: ReasonCapped},
		{name: "DC-15 rate limited", a: &fakeAdapter{parts: []PartitionReport{{ID: "p", Outcome: OutcomeIncomplete, Reason: ReasonRateLimited}}}, adapters: true, outcome: OutcomeIncomplete, reason: ReasonRateLimited},
		{name: "DC-3 failed", a: &fakeAdapter{parts: []PartitionReport{{ID: "p", Outcome: OutcomeIncomplete, Reason: ReasonBudget}, {ID: "q", Outcome: OutcomeFailed, Reason: ReasonProviderError}}}, adapters: true, outcome: OutcomeFailed, reason: ReasonProviderError},
		{name: "DC-4 unsupported plan", a: &fakeAdapter{planErr: fmt.Errorf("%w: operator", ErrUnsupported)}, adapters: true, outcome: OutcomeUnsupported, reason: ReasonUnsupportedQuery},
		{name: "plan error fails", a: &fakeAdapter{planErr: errors.New("boom")}, adapters: true, outcome: OutcomeFailed, reason: ReasonProviderError},
		{name: "no adapter", a: &fakeAdapter{}, adapters: false, outcome: OutcomeUnsupported, reason: ReasonNoAdapter},
		{name: "no partitions", a: &fakeAdapter{parts: []PartitionReport{}}, adapters: true, outcome: OutcomeIncomplete, reason: ReasonNoPartitions},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Coordinator{Adapters: map[string]Adapter{}, Selections: sels}
			if tc.adapters {
				c.Adapters["github"] = tc.a
			}
			if tc.name == "no partitions" {
				// An explicitly empty partition list is not exhaustive.
				tc.a.parts = []PartitionReport{}
			}
			reports := c.Poll(context.Background())
			require.Len(t, reports, 1)
			assert.Equal(t, tc.outcome, reports[0].Outcome)
			assert.Equal(t, tc.reason, reports[0].Reason)
			assert.Equal(t, tc.empty, reports[0].CompleteEmpty(), "only complete with zero candidates is complete-empty")
			if tc.outcome == OutcomeUnsupported {
				assert.Zero(t, tc.a.executed, "an unsupported plan issues no search")
			}
		})
	}
}

func TestAggregateUnsupportedPartition(t *testing.T) {
	o, r := Aggregate([]PartitionReport{{Outcome: OutcomeIncomplete, Reason: ReasonBudget}, {Outcome: OutcomeUnsupported, Reason: ReasonUnsupportedQuery}})
	assert.Equal(t, OutcomeUnsupported, o)
	assert.Equal(t, ReasonUnsupportedQuery, r)
	o, _ = Aggregate([]PartitionReport{{Outcome: OutcomeFailed}, {Outcome: OutcomeUnsupported}})
	assert.Equal(t, OutcomeFailed, o)
}

func TestEarlyRoutingBeforeLaterPages(t *testing.T) {
	var handed int
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}, {cand("e2", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}, "e2": {"h": MembershipMember}},
	}
	a.onPage = func(i int) {
		if i == 1 {
			assert.Equal(t, 1, handed, "page 1 candidate routed before page 2 is fetched")
		}
	}
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff:    func(context.Context, RoutedCandidate) bool { handed++; return true },
	}
	c.Poll(context.Background())
	assert.Equal(t, 2, handed)
}

func TestInterruptedPassStillHandsOffFoundCandidates(t *testing.T) {
	var handed []string
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}},
		parts:  []PartitionReport{{ID: "p", Outcome: OutcomeIncomplete, Reason: ReasonRateLimited}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}},
	}
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff:    func(_ context.Context, rc RoutedCandidate) bool { handed = append(handed, rc.ID); return true },
	}
	r := c.Poll(context.Background())[0]
	assert.Equal(t, OutcomeIncomplete, r.Outcome)
	assert.False(t, r.CompleteEmpty())
	assert.Equal(t, []string{"e1"}, handed, "an already-found candidate proceeds to its own checks")
}

func TestInMemoryRetryAndRestart(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	accept := false
	var handed []string
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA), cand("e2", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}, "e2": {"h": MembershipMember}},
	}
	retry := &RetryQueue{MaxAttempts: 3, BaseDelay: time.Minute, MaxDelay: 4 * time.Minute}
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff: func(_ context.Context, rc RoutedCandidate) bool {
			handed = append(handed, rc.ID)
			return accept
		},
		Now:        fixedClock(&now),
		Retry:      retry,
		RetryBatch: 1,
	}
	r := c.Poll(context.Background())[0]
	assert.Equal(t, 2, r.Unresolved)
	assert.Equal(t, 2, retry.Pending())

	// Not yet due: the next pass rediscovers both, with no retries.
	a.pages = nil
	handed = nil
	c.Poll(context.Background())
	assert.Empty(t, handed)

	// Due: oldest first, bounded by RetryBatch so retries cannot starve
	// the pass, which still runs.
	now = now.Add(time.Minute)
	executed := a.executed
	c.Poll(context.Background())
	assert.Equal(t, []string{"e1"}, handed)
	assert.Equal(t, executed+1, a.executed)

	// Exhaustion reports unresolved, never a non-match.
	for range 5 {
		now = now.Add(10 * time.Minute)
		c.Poll(context.Background())
	}
	assert.Zero(t, retry.Pending())
	ex := retry.Exhausted()
	require.Len(t, ex, 2)
	for _, it := range ex {
		require.NotNil(t, it.Candidate)
	}

	// Restart: a new process has no retry state and starts a fresh pass
	// that returns the candidate again while it still matches.
	accept = true
	handed = nil
	a.pages = [][]Candidate{{cand("e1", scopeA)}}
	fresh := &Coordinator{Adapters: c.Adapters, Selections: c.Selections, Handoff: c.Handoff, Now: c.Now, Retry: NewRetryQueue()}
	r = fresh.Poll(context.Background())[0]
	assert.Equal(t, []string{"e1"}, handed)
	assert.Equal(t, 0, r.Unresolved)
	assert.Zero(t, fresh.Retry.Pending())
}

func TestRetryResolvesOnSuccess(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	accept := false
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}},
	}
	retry := NewRetryQueue()
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff:    func(context.Context, RoutedCandidate) bool { return accept },
		Now:        fixedClock(&now),
		Retry:      retry,
	}
	c.Poll(context.Background())
	require.Equal(t, 1, retry.Pending())
	accept = true
	a.pages = nil
	now = now.Add(DefaultRetryBaseDelay)
	c.Poll(context.Background())
	assert.Zero(t, retry.Pending())

	// A retried candidate that no current selection can match stays
	// unresolved rather than becoming a non-match.
	accept = false
	a.pages = [][]Candidate{{cand("e1", scopeA)}}
	c.Poll(context.Background())
	require.Equal(t, 1, retry.Pending())
	a.pages = nil
	a.member["e1"]["h"] = MembershipNonMember
	now = now.Add(time.Hour)
	c.Poll(context.Background())
	assert.Equal(t, 1, retry.Pending()+len(retry.Exhausted()))
}

// A due unresolved candidate that the same Poll's discovery pass returns
// again is handed off once, with the fresh facts, and spends one retry
// attempt rather than two.
func TestRetryDoesNotDuplicateRediscoveredCandidate(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	fresh := cand("e1", scopeA)
	fresh.Number = 2
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}},
	}
	retry := NewRetryQueue()
	var handed []RoutedCandidate
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff: func(_ context.Context, rc RoutedCandidate) bool {
			handed = append(handed, rc)
			return false
		},
		Now:   fixedClock(&now),
		Retry: retry,
	}
	c.Poll(context.Background())
	require.Equal(t, 1, retry.Pending())

	// The retry is due, and discovery returns the candidate again.
	now = now.Add(time.Hour)
	a.pages = [][]Candidate{{fresh}}
	handed = nil
	c.Poll(context.Background())
	require.Len(t, handed, 1)
	assert.Equal(t, 2, handed[0].Number, "the fresh discovery facts are handed off")
	due := retry.Due(now.Add(100*time.Hour), 0, func(*RetryItem) bool { return true })
	require.Len(t, due, 1)
	assert.Equal(t, 2, due[0].Attempts, "one attempt for the first pass and one for this pass")
}

// An unresolved member that a later pass finds again as a non-member is
// handled with the fresh facts: the stale retained facts are not routed in
// the same pass, and the candidate stays unresolved rather than becoming a
// non-match.
func TestRetryRediscoveredNonMemberSupersedesRetainedFacts(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	fresh := cand("e1", scopeA)
	fresh.Number = 2
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}},
	}
	retry := NewRetryQueue()
	var handed []RoutedCandidate
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff: func(_ context.Context, rc RoutedCandidate) bool {
			handed = append(handed, rc)
			return false
		},
		Now:   fixedClock(&now),
		Retry: retry,
	}
	c.Poll(context.Background())
	require.Equal(t, 1, retry.Pending())

	// The retry is due, and the fresh facts prove the candidate a non-member.
	now = now.Add(time.Hour)
	a.pages = [][]Candidate{{fresh}}
	a.member["e1"]["h"] = MembershipNonMember
	handed = nil
	reports := c.Poll(context.Background())
	assert.Empty(t, handed, "the stale retained facts are not routed in the pass that proved a non-member")
	require.Len(t, reports, 1)
	assert.Equal(t, 1, reports[0].Unresolved, "the retained candidate is counted unresolved")
	assert.Zero(t, reports[0].Routed, "no handoff was attempted")
	due := retry.Due(now.Add(100*time.Hour), 0, func(*RetryItem) bool { return true })
	require.Len(t, due, 1, "the candidate stays unresolved")
	assert.Equal(t, 1, due[0].Attempts, "the pass spent no retry attempt")
	assert.Equal(t, 2, due[0].Candidate.Number, "the fresh facts supersede the retained ones")
}

// An older pending candidate that every pass finds again as a non-member
// keeps its overdue retry slot but is handled by discovery, so it must not
// occupy the retry batch: a newer due candidate that discovery does not
// return is still retried.
func TestRetryBatchSkipsRediscoveredCandidatesBeforeLimit(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	older := cand("older", scopeA)
	a := &fakeAdapter{
		pages: [][]Candidate{{older}},
		member: map[string]map[string]Membership{
			"older": {"h": MembershipMember},
			"newer": {"h": MembershipMember},
		},
	}
	retry := NewRetryQueue()
	var handed []string
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff: func(_ context.Context, rc RoutedCandidate) bool {
			handed = append(handed, rc.ID)
			return false
		},
		Now:        fixedClock(&now),
		Retry:      retry,
		RetryBatch: 1,
	}
	// The older candidate is deferred first, the newer one later.
	c.Poll(context.Background())
	now = now.Add(10 * time.Second)
	a.pages = [][]Candidate{{cand("newer", scopeA)}}
	c.Poll(context.Background())
	require.Equal(t, 2, retry.Pending())

	// Both are due. Discovery now returns only the older candidate, as a
	// non-member, on every pass; the newer one is absent.
	a.pages = [][]Candidate{{older}}
	a.member["older"]["h"] = MembershipNonMember
	now = now.Add(time.Hour)
	handed = nil
	c.Poll(context.Background())
	assert.Equal(t, []string{"newer"}, handed, "the newer due candidate is retried despite RetryBatch=1")
}

// An older candidate with no routes that is absent from discovery must not
// occupy the retry batch across polls: a newer due member that discovery does
// not return is still handed off.
func TestRetryBatchNoRouteCandidateDoesNotStarveNewer(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := &fakeAdapter{
		pages: [][]Candidate{{cand("older", scopeA)}},
		member: map[string]map[string]Membership{
			"older": {"h": MembershipMember},
			"newer": {"h": MembershipMember},
		},
	}
	retry := NewRetryQueue()
	var handed []string
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff: func(_ context.Context, rc RoutedCandidate) bool {
			handed = append(handed, rc.ID)
			return false
		},
		Now:        fixedClock(&now),
		Retry:      retry,
		RetryBatch: 1,
	}
	c.Poll(context.Background())
	now = now.Add(10 * time.Second)
	a.pages = [][]Candidate{{cand("newer", scopeA)}}
	c.Poll(context.Background())
	require.Equal(t, 2, retry.Pending())

	// Both are absent from discovery; the older one is now a non-member.
	a.pages = nil
	a.member["older"]["h"] = MembershipNonMember
	handed = nil
	now = now.Add(time.Hour)
	c.Poll(context.Background())
	assert.Equal(t, []string{"newer"}, handed, "the newer member is handed off despite RetryBatch=1")

	// Later polls keep skipping the older non-member without spending its
	// attempts, while the newer member is retried until it is exhausted.
	for range 3 {
		now = now.Add(time.Hour)
		c.Poll(context.Background())
	}
	for _, ex := range retry.Exhausted() {
		assert.NotContains(t, ex.Key, "older")
	}
	due := retry.Due(now.Add(100*time.Hour), 0, func(it *RetryItem) bool { return strings.Contains(it.Key, "older") })
	require.Len(t, due, 1)
	assert.Equal(t, 1, due[0].Attempts, "the no-route candidate spent no attempt")
}

// A candidate that discovery returns unresolved on every pass is not handed
// off again before its retry is due; the rediscovery refreshes its facts.
func TestRediscoveryHonorsBackoff(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}},
	}
	retry := &RetryQueue{BaseDelay: time.Minute, MaxDelay: time.Hour}
	var handed []RoutedCandidate
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff: func(_ context.Context, rc RoutedCandidate) bool {
			handed = append(handed, rc)
			return false
		},
		Now:   fixedClock(&now),
		Retry: retry,
	}
	c.Poll(context.Background())
	require.Len(t, handed, 1)

	// Less than BaseDelay later the candidate is found again with fresh
	// facts: no handoff, no attempt, but the facts are refreshed.
	fresh := cand("e1", scopeA)
	fresh.Number = 7
	a.pages = [][]Candidate{{fresh}}
	now = now.Add(DefaultRetryBaseDelay / 2)
	r := c.Poll(context.Background())[0]
	assert.Len(t, handed, 1, "no handoff before the retry is due")
	assert.Equal(t, 1, r.Found)
	assert.Zero(t, r.Routed)
	assert.Equal(t, 1, r.Unresolved, "the held candidate's handoff is still undecided")
	due := retry.Due(now.Add(100*time.Hour), 0, func(*RetryItem) bool { return true })
	require.Len(t, due, 1)
	assert.Equal(t, 1, due[0].Attempts)
	assert.Equal(t, 7, due[0].Candidate.Number, "the fresh facts replace the retained ones")

	// Once due, rediscovery hands it off again with the fresh facts.
	now = now.Add(DefaultRetryBaseDelay)
	c.Poll(context.Background())
	require.Len(t, handed, 2)
	assert.Equal(t, 7, handed[1].Number)
}

// An exhausted candidate that discovery keeps returning is not handed off
// again in the same process.
func TestRediscoveryAfterExhaustionDoesNotHandOff(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}},
	}
	retry := &RetryQueue{MaxAttempts: 2, BaseDelay: time.Minute, MaxDelay: time.Minute}
	calls := 0
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff: func(context.Context, RoutedCandidate) bool {
			calls++
			return false
		},
		Now:   fixedClock(&now),
		Retry: retry,
	}
	c.Poll(context.Background())
	now = now.Add(time.Hour)
	c.Poll(context.Background())
	require.Equal(t, 2, calls)
	require.Len(t, retry.Exhausted(), 1)

	fresh := cand("e1", scopeA)
	fresh.Number = 9
	a.pages = [][]Candidate{{fresh}}
	for range 3 {
		now = now.Add(time.Hour)
		r := c.Poll(context.Background())[0]
		assert.Equal(t, 1, r.Found, "the discovery is still counted")
		assert.Equal(t, 1, r.Unresolved, "the exhausted candidate stays unresolved")
		assert.Zero(t, r.Routed)
		assert.Zero(t, r.RetryRouted)
	}
	assert.Equal(t, 2, calls, "no handoff after exhaustion")
	ex := retry.Exhausted()
	require.Len(t, ex, 1)
	assert.Equal(t, 9, ex[0].Candidate.Number, "the facts are refreshed")
}

// A due candidate with no current routes spends no retry attempt, so
// repeated passes cannot exhaust it without a handoff attempt.
func TestRetryNoRoutesSpendsNoAttempt(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}},
	}
	retry := &RetryQueue{MaxAttempts: 2, BaseDelay: time.Minute, MaxDelay: time.Minute}
	calls := 0
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff: func(context.Context, RoutedCandidate) bool {
			calls++
			return false
		},
		Now:   fixedClock(&now),
		Retry: retry,
	}
	c.Poll(context.Background())
	require.Equal(t, 1, calls)

	a.pages = nil
	a.member["e1"]["h"] = MembershipNonMember
	for range 5 {
		now = now.Add(time.Hour)
		c.Poll(context.Background())
	}
	assert.Equal(t, 1, calls)
	assert.Empty(t, retry.Exhausted())
	due := retry.Due(now.Add(100*time.Hour), 0, func(*RetryItem) bool { return true })
	require.Len(t, due, 1)
	assert.Equal(t, 1, due[0].Attempts)

	// The candidate is still retried once a selection can match it again.
	a.member["e1"]["h"] = MembershipMember
	now = now.Add(time.Hour)
	c.Poll(context.Background())
	assert.Equal(t, 2, calls)
}

// A due retained candidate rediscovered with no routes is rescheduled
// without spending an attempt, so repeated rediscovery honors the backoff.
func TestRediscoveredNoRouteDueCandidateIsRescheduled(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}},
	}
	retry := &RetryQueue{BaseDelay: time.Minute, MaxDelay: time.Hour}
	calls := 0
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff: func(context.Context, RoutedCandidate) bool {
			calls++
			return false
		},
		Now:   fixedClock(&now),
		Retry: retry,
	}
	c.Poll(context.Background())
	require.Equal(t, 1, calls)

	// Due, and rediscovered as a non-member: no handoff, no attempt, and
	// the next attempt moves out by the backoff.
	a.member["e1"]["h"] = MembershipNonMember
	now = now.Add(2 * DefaultRetryBaseDelay)
	r := c.Poll(context.Background())[0]
	assert.Equal(t, 1, calls)
	assert.Equal(t, 1, r.Unresolved)
	items := retry.Due(now.Add(100*time.Hour), 0, func(*RetryItem) bool { return true })
	require.Len(t, items, 1)
	assert.Equal(t, 1, items[0].Attempts)
	assert.Equal(t, now.Add(DefaultRetryBaseDelay), items[0].NextAt)
	assert.Empty(t, retry.Due(now, 0, func(*RetryItem) bool { return true }), "no longer overdue")
}

func TestPartitionRetryPriority(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := &fakeAdapter{parts: []PartitionReport{{ID: "old", Outcome: OutcomeIncomplete, Reason: ReasonBudget}, {ID: "new", Outcome: OutcomeComplete}, {ID: "u", Outcome: OutcomeUnsupported}}}
	retry := NewRetryQueue()
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Now:        fixedClock(&now),
		Retry:      retry,
	}
	c.Poll(context.Background())
	now = now.Add(DefaultRetryBaseDelay)
	c.Poll(context.Background())
	require.Len(t, a.priority, 2)
	assert.Empty(t, a.priority[0])
	assert.Equal(t, []string{"old"}, a.priority[1])
	a.parts = []PartitionReport{{ID: "old", Outcome: OutcomeComplete}}
	now = now.Add(time.Hour)
	c.Poll(context.Background())
	assert.Zero(t, retry.Pending())
}

// A partition the pass did not reach, or whose retry is not yet due, spends
// no attempt: polls more frequent than the backoff cannot exhaust it.
func TestPartitionRetryUnvisitedSpendsNoAttempt(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := &fakeAdapter{parts: []PartitionReport{
		{ID: "tried", Outcome: OutcomeIncomplete, Reason: ReasonRateLimited},
		{ID: "skipped", Outcome: OutcomeIncomplete, Reason: ReasonBudget, NotReached: true},
	}}
	retry := &RetryQueue{MaxAttempts: 3, BaseDelay: time.Minute, MaxDelay: time.Hour}
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Now:        fixedClock(&now),
		Retry:      retry,
	}
	all := func(*RetryItem) bool { return true }
	for range 10 {
		c.Poll(context.Background())
		now = now.Add(time.Second)
	}
	assert.Empty(t, retry.Exhausted())
	items := retry.Due(now.Add(100*time.Hour), 0, all)
	require.Len(t, items, 1, "the unreached partition is not scheduled")
	assert.Contains(t, items[0].Partition, "tried")
	assert.Equal(t, 1, items[0].Attempts, "polls shorter than BaseDelay spend no further attempt")

	// A partition that was attempted once due spends an attempt again.
	now = now.Add(time.Minute)
	c.Poll(context.Background())
	items = retry.Due(now.Add(100*time.Hour), 0, all)
	require.Len(t, items, 1)
	assert.Equal(t, 2, items[0].Attempts)
}

func TestPlanChangeDuringPass(t *testing.T) {
	filter := "draft:false"
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}, {cand("e2", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}, "e2": {"h": MembershipMember}},
	}
	retry := NewRetryQueue()
	retry.Defer(RetryItem{Key: partitionKey(scopeA, "old", "p"), Scope: scopeA, PlanIdentity: "old", Partition: "p"}, time.Time{})
	a.onPage = func(i int) {
		if i == 1 && filter == "draft:false" {
			filter = "draft:true" // the harness filter changes mid-pass
		}
	}
	var handed []string
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA, HarnessFilter: filter}} },
		Retry:      retry,
		Handoff: func(_ context.Context, rc RoutedCandidate) bool {
			handed = append(handed, rc.ID+"@"+filter)
			return true
		},
	}
	reports := c.Poll(context.Background())
	require.Len(t, reports, 2)
	assert.Equal(t, []string{"e1@draft:false", "e1@draft:true", "e2@draft:true"}, handed, "the page received after the change is routed only under the new plan")
	old, fresh := reports[0], reports[1]
	assert.Equal(t, OutcomeIncomplete, old.Outcome)
	assert.Equal(t, ReasonPlanChanged, old.Reason)
	for _, p := range old.Partitions {
		assert.Equal(t, ReasonPlanChanged, p.Reason, "old coverage does not count toward the new plan")
	}
	assert.NotEqual(t, old.PlanIdentity, fresh.PlanIdentity)
	assert.Equal(t, OutcomeComplete, fresh.Outcome)
	assert.Equal(t, 2, fresh.Found, "the new plan's first pass covers its whole search space")
	assert.Zero(t, retry.Pending(), "partition retries of the old plan are discarded")
}

// A handoff that changes the enabled selections stops the page: the later
// candidates of the same page are not delivered through the old routes.
func TestPlanChangeDuringHandoffStopsPage(t *testing.T) {
	filter := "draft:false"
	a := &fakeAdapter{
		pages: [][]Candidate{{cand("e1", scopeA), cand("e2", scopeA), cand("e3", scopeA)}},
		member: map[string]map[string]Membership{
			"e1": {"h": MembershipMember}, "e2": {"h": MembershipMember}, "e3": {"h": MembershipMember},
		},
	}
	var handed []string
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA, HarnessFilter: filter}} },
		Handoff: func(_ context.Context, rc RoutedCandidate) bool {
			handed = append(handed, rc.ID+"@"+filter)
			filter = "draft:true" // the first handoff changes the harness filter
			return true
		},
	}
	reports := c.Poll(context.Background())
	require.Len(t, reports, 2)
	assert.Equal(t, []string{"e1@draft:false", "e1@draft:true", "e2@draft:true", "e3@draft:true"}, handed,
		"e2 and e3 are not delivered through the old selections")
	assert.Equal(t, ReasonPlanChanged, reports[0].Reason)
	assert.Equal(t, 1, reports[0].Routed)
	assert.Equal(t, OutcomeComplete, reports[1].Outcome)
	assert.Equal(t, 3, reports[1].Found)
}

// A retry handoff that changes the enabled selections stops the retry batch:
// the remaining due candidates are not routed through the old selections and
// the pass is reported incomplete with plan_changed.
func TestPlanChangeDuringRetryHandoffStopsBatch(t *testing.T) {
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	now := t0.Add(time.Hour)
	filter := "draft:false"
	a := &fakeAdapter{
		member: map[string]map[string]Membership{
			"r1": {"h": MembershipMember}, "r2": {"h": MembershipMember}, "r3": {"h": MembershipMember},
		},
	}
	retry := NewRetryQueue()
	for i, id := range []string{"r1", "r2", "r3"} {
		cc := cand(id, scopeA)
		retry.Defer(RetryItem{Key: candidateKey(scopeA, id), Scope: scopeA, Candidate: &cc}, t0.Add(time.Duration(i)*time.Second))
	}
	var handed []string
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA, HarnessFilter: filter}} },
		Retry:      retry,
		Now:        fixedClock(&now),
		Handoff: func(_ context.Context, rc RoutedCandidate) bool {
			handed = append(handed, rc.ID+"@"+filter)
			filter = "draft:true" // the first retry handoff changes the harness filter
			return true
		},
	}
	reports := c.Poll(context.Background())
	require.Len(t, reports, 2)
	assert.Equal(t, []string{"r1@draft:false", "r2@draft:true", "r3@draft:true"}, handed,
		"r2 and r3 are not retried through the old selections")
	assert.Equal(t, OutcomeIncomplete, reports[0].Outcome)
	assert.Equal(t, ReasonPlanChanged, reports[0].Reason)
	assert.Equal(t, 1, reports[0].RetryRouted)
	assert.Equal(t, OutcomeComplete, reports[1].Outcome)
	assert.Equal(t, 2, reports[1].RetryRouted)
	assert.NotEqual(t, reports[0].PlanIdentity, reports[1].PlanIdentity)
}

// A pass that finds no candidates still counts the due retries it routes
// and the ones whose handoff is again undecided.
func TestRetryOnlyPassCountsRetries(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := &fakeAdapter{
		pages:  [][]Candidate{{cand("e1", scopeA)}},
		member: map[string]map[string]Membership{"e1": {"h": MembershipMember}},
	}
	accept := false
	c := &Coordinator{
		Adapters:   map[string]Adapter{"github": a},
		Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} },
		Handoff:    func(context.Context, RoutedCandidate) bool { return accept },
		Now:        fixedClock(&now),
		Retry:      NewRetryQueue(),
	}
	first := c.Poll(context.Background())[0]
	assert.Equal(t, 1, first.Unresolved)
	assert.Zero(t, first.RetryRouted)

	// Due, and discovery no longer returns the candidate: only the retry runs.
	a.pages = nil
	now = now.Add(time.Hour)
	r := c.Poll(context.Background())[0]
	assert.Zero(t, r.Found)
	assert.Zero(t, r.Routed, "discovery routed nothing")
	assert.Equal(t, 1, r.RetryRouted)
	assert.Equal(t, 1, r.RetryUnresolved, "the retried handoff failed again")

	accept = true
	now = now.Add(time.Hour)
	r = c.Poll(context.Background())[0]
	assert.Equal(t, 1, r.RetryRouted)
	assert.Zero(t, r.RetryUnresolved)
}

func TestPlanChangeToNoSelections(t *testing.T) {
	enabled := true
	a := &fakeAdapter{pages: [][]Candidate{{cand("e1", scopeA)}}}
	a.onPage = func(int) { enabled = false }
	handed := 0
	c := &Coordinator{
		Adapters: map[string]Adapter{"github": a},
		Handoff:  func(context.Context, RoutedCandidate) bool { handed++; return true },
		Selections: func() []Selection {
			if !enabled {
				return nil
			}
			return []Selection{{Harness: "h", Scope: scopeA}}
		},
	}
	reports := c.Poll(context.Background())
	require.Len(t, reports, 1)
	assert.Equal(t, ReasonPlanChanged, reports[0].Reason)
	assert.Zero(t, handed, "a page received after its harness was disabled is not handed off")
}

func TestCancelledContextStopsPass(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	a := &fakeAdapter{pages: [][]Candidate{{cand("e1", scopeA)}, {cand("e2", scopeA)}}}
	a.onPage = func(i int) {
		if i == 0 {
			cancel()
		}
	}
	c := &Coordinator{Adapters: map[string]Adapter{"github": a}, Selections: func() []Selection { return []Selection{{Harness: "h", Scope: scopeA}} }}
	r := c.Poll(ctx)[0]
	assert.Equal(t, 1, r.Found)
}

func TestNoSelectionsNoReports(t *testing.T) {
	assert.Nil(t, (&Coordinator{}).Poll(context.Background()))
	c := &Coordinator{Selections: func() []Selection { return nil }}
	assert.Empty(t, c.Poll(context.Background()))
}

func TestSlotClockDerivedAndMonotonic(t *testing.T) {
	now := time.Unix(int64(DefaultSlotDuration/time.Second)*100, 0)
	c := &Coordinator{}
	assert.Equal(t, int64(100), c.slot(now))
	assert.Equal(t, int64(101), c.slot(now), "advances within a process")
	restarted := &Coordinator{SlotDuration: DefaultSlotDuration}
	assert.Equal(t, int64(100), restarted.slot(now), "a restart derives the slot from the clock")
}

// All scopes of one Poll share one rotation slot, so a scope's rotation does
// not depend on how many other scopes the Poll covers.
func TestSlotSharedAcrossScopesInPoll(t *testing.T) {
	scopeC := scopeA
	scopeC.CredentialScope = "cred-3"
	a := &fakeAdapter{}
	now := time.Unix(int64(DefaultSlotDuration/time.Second)*100, 0)
	c := &Coordinator{
		Adapters: map[string]Adapter{"github": a},
		Selections: func() []Selection {
			return []Selection{{Harness: "h1", Scope: scopeA}, {Harness: "h2", Scope: scopeB}, {Harness: "h3", Scope: scopeC}}
		},
		Now: fixedClock(&now),
	}
	for range 3 {
		c.Poll(context.Background())
	}
	for _, sc := range []Scope{scopeA, scopeB, scopeC} {
		assert.Equal(t, []int64{100, 101, 102}, a.slots[sc.Key()], "scope %s advances one slot per Poll", sc)
	}
}

// A positive slot duration below one second must not truncate to zero and
// divide by zero in Poll.
func TestSlotSubSecondDuration(t *testing.T) {
	a := &fakeAdapter{}
	now := time.Unix(1000, 0)
	c := &Coordinator{
		Adapters:     map[string]Adapter{"github": a},
		Selections:   func() []Selection { return []Selection{{Harness: "h1", Scope: scopeA}} },
		Now:          fixedClock(&now),
		SlotDuration: 500 * time.Millisecond,
	}
	require.NotPanics(t, func() { c.Poll(context.Background()) })
	assert.Equal(t, []int64{2000}, a.slots[scopeA.Key()], "slot index counts half-second slots")
}

func TestScopeAndMembershipStrings(t *testing.T) {
	assert.Equal(t, "github:github.com/o/r:change_proposal@cred-1", scopeA.String())
	assert.Equal(t, scopeA.Key(), Scope{Provider: "github", Endpoint: "GitHub.com", Repository: "O/R", Kind: "change_proposal", CredentialScope: "cred-1"}.Key())
	assert.Equal(t, "member", MembershipMember.String())
	assert.Equal(t, "non-member", MembershipNonMember.String())
	assert.Equal(t, "unknown", MembershipUnknown.String())
}

func TestRetryQueueBackoff(t *testing.T) {
	q := &RetryQueue{MaxAttempts: 10, BaseDelay: time.Second, MaxDelay: 5 * time.Second}
	now := time.Unix(0, 0)
	q.Defer(RetryItem{Key: "a"}, now)
	q.Defer(RetryItem{Key: "a"}, now)
	q.Defer(RetryItem{Key: "a"}, now)
	q.Defer(RetryItem{Key: "a"}, now)
	assert.Empty(t, q.Due(now.Add(4*time.Second), 0, nil))
	assert.Len(t, q.Due(now.Add(5*time.Second), 0, nil), 1, "backoff is capped at MaxDelay")
	q.Defer(RetryItem{Key: "b"}, now.Add(-time.Hour))
	due := q.Due(now.Add(time.Hour), 0, nil)
	require.Len(t, due, 2)
	assert.Equal(t, "b", due[0].Key, "oldest first")
	q.Drop(func(it *RetryItem) bool { return it.Key == "b" })
	assert.Equal(t, 1, q.Pending())
	q.Resolve("a")
	assert.Zero(t, q.Pending())
	d := (&RetryQueue{}).backoff(1)
	assert.Equal(t, DefaultRetryBaseDelay, d)
}
