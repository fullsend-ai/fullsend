// Package entitydiscovery coordinates combined entity-source discovery for
// `fullsend poll` (ADR 0149, docs/normative/entity-discovery/v1).
//
// For each discovery scope — provider, tenant (endpoint), repository or
// project, entity kind, and effective credential scope — the [Coordinator]
// asks the provider [Adapter] for one combined [Plan] that enumerates the
// logical union of every enabled effective selection in that scope. It never
// runs a separate search per harness. As pages arrive it verifies each
// candidate's canonical scope, removes duplicates by canonical entity
// identity, checks each effective selection's membership with the plan's
// provider-native check, and routes the candidate to every harness whose
// selection is a member or whose membership is still unknown (the bound run
// rechecks current membership before any sandbox starts).
//
// Every pass reports exactly one [Outcome] per scope. Only a complete pass
// with zero candidates is complete-empty; an incomplete, failed, or
// unsupported pass never is, even when it found nothing. Discovery produces
// candidates only: absence from a pass, a proven non-member routing check,
// or an exhausted retry is never recorded as a non-match.
//
// Retry state lives in memory for the life of the process ([RetryQueue]).
// There is no durable checkpoint, watermark, or candidate inventory: a new
// process starts a fresh pass over the whole plan, and the adapter's
// clock-derived backfill rotation gives older candidates recurring chances.
//
// The coordinator alone does not enable entity-driven execution; the
// Activation section of the entity discovery v1 contract lists the other
// gates. CLI composition is tracked separately (#9588).
package entitydiscovery

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Outcome is the result of one pass or one partition.
type Outcome string

// Pass and partition outcomes (entity discovery v1, Pass outcomes).
const (
	// OutcomeComplete: every partition has coverage evidence.
	OutcomeComplete Outcome = "complete"
	// OutcomeIncomplete: the pass stopped before every partition had
	// coverage evidence. Candidates already found may still be processed.
	OutcomeIncomplete Outcome = "incomplete"
	// OutcomeFailed: a provider or host error prevented trustworthy results
	// for at least one partition.
	OutcomeFailed Outcome = "failed"
	// OutcomeUnsupported: the adapter cannot build a conforming plan. No
	// candidates come from such a plan.
	OutcomeUnsupported Outcome = "unsupported"
)

// Reason explains a non-complete outcome.
type Reason string

// Reason codes.
const (
	ReasonCapped           Reason = "capped"
	ReasonRateLimited      Reason = "rate_limited"
	ReasonBudget           Reason = "budget"
	ReasonPlanChanged      Reason = "plan_changed"
	ReasonUnprovenPages    Reason = "unproven_pages"
	ReasonPartialResults   Reason = "partial_results"
	ReasonSortKeyTies      Reason = "sort_key_ties"
	ReasonInterrupted      Reason = "interrupted"
	ReasonProviderError    Reason = "provider_error"
	ReasonQueryRejected    Reason = "query_rejected"
	ReasonUnsupportedQuery Reason = "unsupported_query"
	ReasonNoAdapter        Reason = "no_adapter"
	ReasonNoPartitions     Reason = "no_partitions"
)

// ErrUnsupported marks a scope, kind, provider version, or combined
// selection an adapter cannot plan. The coordinator reports it as
// [OutcomeUnsupported]; it never falls back to an unrestricted search, drops
// a selection, or searches per harness.
var ErrUnsupported = errors.New("unsupported entity discovery plan")

// Scope is a discovery scope: the ADR 0149 tuple of provider, tenant,
// repository or project, entity kind, and effective credential scope.
type Scope struct {
	// Provider is the connection kind, for example "github".
	Provider string
	// Endpoint is the canonical provider host (tenant), for example
	// "github.com".
	Endpoint string
	// Repository is the canonical repository path or project key.
	Repository string
	// Kind is the normalized entity kind, for example "change_proposal".
	Kind string
	// CredentialScope identifies the provisioned discovery credential
	// binding. Results never cross credential scopes.
	CredentialScope string
}

// Key returns the scope's canonical comparison key. Hosts and repository
// paths compare case-insensitively.
func (s Scope) Key() string {
	return strings.Join([]string{s.Provider, strings.ToLower(s.Endpoint), strings.ToLower(s.Repository), s.Kind, s.CredentialScope}, "\x00")
}

// String renders the scope for reports and diagnostics. It contains no
// credential material: CredentialScope is an identifier, not a secret.
func (s Scope) String() string {
	return fmt.Sprintf("%s:%s/%s:%s@%s", s.Provider, strings.ToLower(s.Endpoint), strings.ToLower(s.Repository), s.Kind, s.CredentialScope)
}

// Selection is one enabled primary-source binding's effective selection:
// the trusted source scope, the source query, and the harness filter for
// the source's provider.
type Selection struct {
	// Harness names the harness (agent) the selection routes to.
	Harness string
	// Source names the entity source.
	Source string
	// Scope is the selection's discovery scope.
	Scope Scope
	// SourceQuery is the entity source's provider query.
	SourceQuery string
	// HarnessFilter is the harness entity_filters.source query for the
	// provider; empty adds no restriction.
	HarnessFilter string
}

// Candidate is one entity a pass returned. It is never an execution
// decision.
type Candidate struct {
	// ID is the canonical entity identity (normentity.ID).
	ID string
	// Scope is the canonical scope the provider reported for the entity.
	// The coordinator drops candidates whose scope differs from the pass.
	Scope Scope
	// Number is the provider's display number, for diagnostics.
	Number int
	// CreatedAt and UpdatedAt are the provider-view timestamps.
	CreatedAt time.Time
	UpdatedAt time.Time
	// Facts carries the provider-specific facts the plan's membership
	// check reads. It is opaque to the coordinator.
	Facts any
}

// Membership is the result of checking one candidate against one
// effective selection.
type Membership int

// Membership results. The zero value is unknown, so an unset result never
// reads as a non-member.
const (
	MembershipUnknown Membership = iota
	MembershipMember
	MembershipNonMember
)

func (m Membership) String() string {
	switch m {
	case MembershipMember:
		return "member"
	case MembershipNonMember:
		return "non-member"
	}
	return "unknown"
}

// PartitionReport is one partition's outcome in a pass.
type PartitionReport struct {
	// ID names the partition, including its bounds.
	ID string
	// Outcome and Reason are the partition outcome and the reason code for
	// a non-complete outcome.
	Outcome Outcome
	Reason  Reason
	// Detail is a short human-readable explanation. It never contains
	// credentials or entity content.
	Detail string
	// SettledBoundary is the latest time for which the partition treats
	// the provider's search view as up to date.
	SettledBoundary time.Time
	// FreshnessOrdered reports whether the partition was traversed in
	// most-recently-updated-first order. A partition that cannot be ordered
	// by update time reports false; every coverage rule still applies.
	FreshnessOrdered bool
	// Backfill marks a partition visited for older-candidate backfill.
	Backfill bool
	// NotReached marks a partition the pass never visited, for example
	// because the request budget ran out first. It was not attempted, so it
	// does not count as a failed attempt toward its retry limit.
	NotReached bool
}

// Budget bounds the provider requests of one pass.
type Budget struct {
	// Requests is the maximum number of provider requests per pass; zero
	// uses the adapter default.
	Requests int
	// BackfillRequests is the part of Requests reserved for partitions
	// beyond the freshness frontier when the plan cannot complete; zero
	// uses the adapter default. An adapter may raise it to the minimum it
	// needs to subdivide and traverse a deep range.
	BackfillRequests int
}

// ExecuteOptions configures one execution of a plan.
type ExecuteOptions struct {
	// Budget bounds the pass.
	Budget Budget
	// Start is the pass start time from a trusted clock.
	Start time.Time
	// Slot is the backfill rotation slot. It is derived from a trusted
	// clock, so the rotation does not depend only on state a restart loses.
	Slot int64
	// Priority lists partitions to visit first: incomplete partitions of
	// the same plan held for in-memory retry.
	Priority []string
}

// ExecuteResult is what one plan execution reports.
type ExecuteResult struct {
	// Partitions reports every partition of the plan, plus any
	// sub-partitions visited for backfill.
	Partitions []PartitionReport
	// FreshnessFirst reports whether the pass requested the most recently
	// updated candidates first.
	FreshnessFirst bool
	// Backfill lists the partitions visited for backfill.
	Backfill []string
}

// Plan is one combined search plan for one discovery scope.
type Plan interface {
	// Identity changes whenever any plan-identity input changes: an
	// effective selection, the trusted scope, the endpoint or credential
	// scope, detected provider behavior, or the adapter version.
	Identity() string
	// TimeDependent reports whether any effective selection can change
	// membership with time alone.
	TimeDependent() bool
	// Execute runs one pass. It calls emit with each page of candidates as
	// the page arrives; emit returning false stops the pass, and the
	// unfinished partitions report incomplete.
	Execute(ctx context.Context, opts ExecuteOptions, emit func([]Candidate) bool) ExecuteResult
	// Membership checks the candidate against the plan's selection with
	// index i (the order the selections were passed to Adapter.Plan) using
	// native provider semantics. It returns unknown whenever the candidate's
	// facts cannot prove the native result.
	Membership(c Candidate, i int) Membership
}

// Adapter builds plans for one provider.
type Adapter interface {
	// Plan builds one combined plan for every selection in scope. Every
	// selection's Scope equals scope. An unsupported scope, kind, or
	// selection returns an error wrapping ErrUnsupported.
	Plan(scope Scope, selections []Selection) (Plan, error)
}

// Route is one harness a candidate is routed to.
type Route struct {
	Harness string
	Source  string
	// Membership is member, or unknown when the facts available to
	// discovery cannot prove it; the bound run decides then.
	Membership Membership
}

// RoutedCandidate is a candidate with the harnesses it is routed to.
type RoutedCandidate struct {
	Candidate
	Routes []Route
}

// PassReport is the host-side report of one pass for one discovery scope.
// It contains no credentials, tokens, or entity content beyond canonical
// identities.
type PassReport struct {
	Scope        Scope
	PlanIdentity string
	Outcome      Outcome
	Reason       Reason
	Detail       string
	Partitions   []PartitionReport
	// TimeDependent and FreshnessFirst report the plan's flags.
	TimeDependent  bool
	FreshnessFirst bool
	// Backfill lists the partitions visited for backfill.
	Backfill []string
	// Found counts distinct in-scope candidates; Routed those routed to at
	// least one harness; Unresolved those whose handoff is not yet decided.
	Found      int
	Routed     int
	Unresolved int
	// RetryRouted counts due retry-queue candidates routed to at least one
	// harness by this pass's retry step; RetryUnresolved those among them
	// whose handoff is again not decided. They are separate from Routed and
	// Unresolved, which count only candidates the pass's discovery found.
	RetryRouted     int
	RetryUnresolved int
	// OutOfScope counts results dropped because their canonical scope did
	// not match the pass.
	OutOfScope int
}

// CompleteEmpty reports whether the pass is complete-empty: complete with
// zero candidates. No other outcome is complete-empty.
func (r PassReport) CompleteEmpty() bool {
	return r.Outcome == OutcomeComplete && r.Found == 0
}

// Aggregate returns the pass outcome for partition outcomes: failed if any
// partition failed, otherwise incomplete if any partition is not complete,
// otherwise complete. A plan with no partitions cannot show exhaustive
// coverage and is incomplete.
func Aggregate(parts []PartitionReport) (Outcome, Reason) {
	if len(parts) == 0 {
		return OutcomeIncomplete, ReasonNoPartitions
	}
	outcome, reason := OutcomeComplete, Reason("")
	for _, p := range parts {
		switch p.Outcome {
		case OutcomeComplete:
		case OutcomeFailed:
			if outcome != OutcomeFailed {
				outcome, reason = OutcomeFailed, p.Reason
			}
		case OutcomeUnsupported:
			if outcome == OutcomeComplete || outcome == OutcomeIncomplete {
				outcome, reason = OutcomeUnsupported, p.Reason
			}
		default:
			if outcome == OutcomeComplete {
				outcome, reason = OutcomeIncomplete, p.Reason
			}
		}
	}
	return outcome, reason
}

// Default coordinator settings.
const (
	DefaultSlotDuration = 15 * time.Minute
	DefaultRetryBatch   = 10
	// maxReplans bounds the fresh passes started in one Poll after plan
	// changes, so a configuration that changes on every page cannot loop.
	maxReplans = 3
)

// Coordinator runs combined discovery passes. It is not safe for
// concurrent use.
type Coordinator struct {
	// Adapters maps a provider (connection kind) to its adapter. A scope
	// whose provider has no adapter reports unsupported.
	Adapters map[string]Adapter
	// Selections returns the current enabled effective selections. It is
	// consulted at the start of every Poll and between pages, so a plan
	// change during a pass is detected and replanned.
	Selections func() []Selection
	// Handoff delivers a routed candidate to the bound-run admission path.
	// It returns true when the handoff is decided; false keeps the
	// candidate unresolved for in-memory retry. A nil Handoff accepts every
	// candidate.
	Handoff func(context.Context, RoutedCandidate) bool
	// Budget bounds each pass.
	Budget Budget
	// Now is the trusted clock; nil uses time.Now.
	Now func() time.Time
	// SlotDuration is the backfill rotation slot length. Set it to the
	// recurring poll interval; zero uses DefaultSlotDuration.
	SlotDuration time.Duration
	// Retry holds unresolved candidates and incomplete partitions for
	// in-memory retry. Nil disables retry.
	Retry *RetryQueue
	// RetryBatch bounds the candidate retries processed per scope in one
	// Poll, so retries cannot starve new passes; zero uses
	// DefaultRetryBatch.
	RetryBatch int

	lastSlot int64
	slotSet  bool
}

func (c *Coordinator) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// slot returns the backfill rotation slot: the trusted clock's slot index,
// advanced by at least one per Poll within this process. Poll computes it once
// and every scope shares it, so a scope's rotation does not depend on how many
// other scopes the Poll covers.
func (c *Coordinator) slot(now time.Time) int64 {
	d := c.SlotDuration
	if d <= 0 {
		d = DefaultSlotDuration
	}
	s := now.UnixNano() / int64(d)
	if c.slotSet && s <= c.lastSlot {
		s = c.lastSlot + 1
	}
	c.lastSlot, c.slotSet = s, true
	return s
}

// GroupByScope groups selections by discovery scope, in a deterministic
// order. Selections of one scope keep their relative order.
func GroupByScope(selections []Selection) [][]Selection {
	groups := map[string][]Selection{}
	var keys []string
	for _, s := range selections {
		k := s.Scope.Key()
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], s)
	}
	sort.Strings(keys)
	out := make([][]Selection, 0, len(keys))
	for _, k := range keys {
		out = append(out, groups[k])
	}
	return out
}

// Poll runs one discovery cycle: for each discovery scope it retries due
// unresolved candidates (bounded by RetryBatch) and runs one pass of the
// scope's combined plan. It returns one report per pass, including the
// interrupted pass and the fresh pass after a plan change.
func (c *Coordinator) Poll(ctx context.Context) []PassReport {
	if c.Selections == nil {
		return nil
	}
	groups := GroupByScope(c.Selections())
	if len(groups) == 0 {
		return nil
	}
	slot := c.slot(c.now())
	var reports []PassReport
	for _, group := range groups {
		reports = append(reports, c.pollScope(ctx, group[0].Scope, group, slot)...)
	}
	return reports
}

func (c *Coordinator) pollScope(ctx context.Context, scope Scope, sels []Selection, slot int64) []PassReport {
	var reports []PassReport
	for range maxReplans + 1 {
		report, next, changed := c.runPass(ctx, scope, sels, slot)
		reports = append(reports, report)
		if !changed {
			return reports
		}
		sels = next
		if len(sels) == 0 {
			return reports
		}
	}
	return reports
}

// unsupportedReport returns the report for a scope that cannot be planned.
func unsupportedReport(scope Scope, reason Reason, detail string) PassReport {
	return PassReport{Scope: scope, Outcome: OutcomeUnsupported, Reason: reason, Detail: detail}
}

// currentSelections returns the current selections of scope.
func (c *Coordinator) currentSelections(scope Scope) []Selection {
	var out []Selection
	for _, s := range c.Selections() {
		if s.Scope.Key() == scope.Key() {
			out = append(out, s)
		}
	}
	return out
}

// runPass runs one pass of scope's plan. When the plan identity changes
// during the pass it stops, reports the pass incomplete with the reason
// plan_changed, and returns the new selections with changed set. slot is the
// Poll's backfill rotation slot.
func (c *Coordinator) runPass(ctx context.Context, scope Scope, sels []Selection, slot int64) (PassReport, []Selection, bool) {
	adapter, ok := c.Adapters[scope.Provider]
	if !ok || adapter == nil {
		return unsupportedReport(scope, ReasonNoAdapter, fmt.Sprintf("no discovery adapter for provider %q", scope.Provider)), nil, false
	}
	plan, err := adapter.Plan(scope, sels)
	if err != nil {
		if errors.Is(err, ErrUnsupported) {
			return unsupportedReport(scope, ReasonUnsupportedQuery, err.Error()), nil, false
		}
		return PassReport{Scope: scope, Outcome: OutcomeFailed, Reason: ReasonProviderError, Detail: err.Error()}, nil, false
	}
	identity := plan.Identity()
	report := PassReport{Scope: scope, PlanIdentity: identity, TimeDependent: plan.TimeDependent()}
	now := c.now()

	seen := map[string]bool{}
	var changed bool
	var next []Selection
	// planChanged reports whether the current selections of scope no longer
	// produce the pass's plan identity, and returns them.
	planChanged := func() ([]Selection, bool) {
		cur := c.currentSelections(scope)
		p, err := adapter.Plan(scope, cur)
		return cur, err != nil || p.Identity() != identity
	}
	emit := func(page []Candidate) bool {
		// Check the plan before routing the page: a page received after a
		// harness was disabled or a binding or filter changed must not reach
		// the old routes. The fresh pass finds its candidates again. The
		// adapter calls emit for every page, empty ones included, so a change
		// is seen at each page boundary.
		if cur, ch := planChanged(); ch {
			changed, next = true, cur
			return false
		}
		for _, cand := range page {
			if cand.Scope.Key() != scope.Key() {
				report.OutOfScope++
				continue
			}
			if cand.ID == "" || seen[cand.ID] {
				continue
			}
			seen[cand.ID] = true
			report.Found++
			c.routeAndHandoff(ctx, scope, plan, sels, cand, now, &report)
			// A handoff can change the enabled selections: recheck before
			// the next candidate so the rest of the page is not routed
			// through the old selections. The fresh pass finds the
			// remaining candidates again.
			if cur, ch := planChanged(); ch {
				changed, next = true, cur
				return false
			}
		}
		return ctx.Err() == nil
	}
	res := plan.Execute(ctx, ExecuteOptions{
		Budget:   c.Budget,
		Start:    now,
		Slot:     slot,
		Priority: c.duePartitions(scope, identity, now),
	}, emit)
	report.FreshnessFirst = res.FreshnessFirst
	report.Backfill = res.Backfill
	report.Partitions = res.Partitions
	if !changed {
		// A change after the last page boundary must not let the old plan's
		// coverage stand.
		next, changed = planChanged()
	}
	if !changed {
		// Retry after discovery so a due candidate that the pass found again
		// is handled once, with its fresh facts, instead of also being
		// routed with the stale retained ones (which would also spend two
		// retry attempts in one pass). A changed plan skips retries: the
		// fresh pass of the new plan runs them with the new selections. A
		// retry handoff can itself change the plan, which stops the batch.
		next, changed = c.retryCandidates(ctx, scope, plan, sels, now, seen, &report, planChanged)
	}
	if changed {
		// Coverage claims from the old plan do not count toward the new
		// plan: report every partition incomplete.
		for i := range report.Partitions {
			report.Partitions[i].Outcome = OutcomeIncomplete
			report.Partitions[i].Reason = ReasonPlanChanged
		}
		report.Outcome, report.Reason = OutcomeIncomplete, ReasonPlanChanged
		report.Detail = "plan identity changed during the pass; a fresh pass of the new plan follows"
		c.dropPartitionRetries(scope)
		return report, next, true
	}
	report.Outcome, report.Reason = Aggregate(report.Partitions)
	c.recordPartitionRetries(scope, identity, report.Partitions, now)
	return report, nil, false
}

// route checks the candidate against every selection and returns the
// harnesses whose selection is a member or unknown. A proven non-member is
// not routed to that harness in this pass; it is never recorded.
func route(plan Plan, sels []Selection, cand Candidate) []Route {
	var routes []Route
	seen := map[string]bool{}
	for i, s := range sels {
		m := plan.Membership(cand, i)
		if m == MembershipNonMember {
			continue
		}
		key := s.Harness + "\x00" + s.Source
		if seen[key] {
			continue
		}
		seen[key] = true
		routes = append(routes, Route{Harness: s.Harness, Source: s.Source, Membership: m})
	}
	return routes
}

// routeAndHandoff routes cand and hands it off; an undecided handoff
// becomes an unresolved candidate held for in-memory retry. It reports
// whether the candidate was handed off, that is, routed to any selection.
// A candidate that is pending and not yet due, or that exhausted its
// retries, is not handed off again: its fresh facts replace the retained
// ones and the retry schedule decides when it is attempted.
// A candidate with no current routes is not handed off, but its fresh facts
// supersede any retained retry facts; it stays unresolved, never a recorded
// non-match.
func (c *Coordinator) routeAndHandoff(ctx context.Context, scope Scope, plan Plan, sels []Selection, cand Candidate, now time.Time, report *PassReport) bool {
	if c.Retry != nil && c.Retry.Held(candidateKey(scope, cand.ID), now) {
		// The candidate is pending and not yet due, or exhausted its
		// retries in this process: rediscovery refreshes its facts but does
		// not attempt another handoff ahead of the backoff schedule.
		c.Retry.Refresh(candidateKey(scope, cand.ID), cand)
		// Its handoff is still undecided: count it unresolved, without a
		// route or a retry attempt.
		report.Unresolved++
		return false
	}
	routes := route(plan, sels, cand)
	if len(routes) == 0 {
		// A retained retry item stays unresolved: count it as the held
		// branch does, so the report does not depend on the backoff clock.
		if c.Retry != nil && c.Retry.Refresh(candidateKey(scope, cand.ID), cand) {
			// The item is due (a pending one not yet due returned above), and
			// rediscovery keeps it out of retryCandidates: reschedule it
			// here, without spending an attempt, so the no-route backoff
			// holds as it does for a retry-batch candidate.
			c.Retry.Reschedule(candidateKey(scope, cand.ID), now)
			report.Unresolved++
		}
		return false
	}
	report.Routed++
	if c.handoff(ctx, RoutedCandidate{Candidate: cand, Routes: routes}) {
		if c.Retry != nil {
			c.Retry.Resolve(candidateKey(scope, cand.ID))
		}
		return true
	}
	report.Unresolved++
	if c.Retry != nil {
		cc := cand
		c.Retry.Defer(RetryItem{Key: candidateKey(scope, cand.ID), Scope: scope, Candidate: &cc}, now)
	}
	return true
}

func (c *Coordinator) handoff(ctx context.Context, rc RoutedCandidate) bool {
	if c.Handoff == nil {
		return true
	}
	return c.Handoff(ctx, rc)
}

// retryCandidates retries due unresolved candidates of scope, oldest first,
// routing them with the current plan's selections. A candidate in seen was
// found again by this pass's discovery and already handled with fresher
// facts, whether or not it routed to any selection, so it is not retried
// again with the stale retained ones. After each handoff it calls
// planChanged; when the plan identity changed it stops the batch, so the
// remaining due candidates are not routed through the old selections, and
// returns the current selections with changed set.
func (c *Coordinator) retryCandidates(ctx context.Context, scope Scope, plan Plan, sels []Selection, now time.Time, seen map[string]bool, report *PassReport, planChanged func() ([]Selection, bool)) ([]Selection, bool) {
	if c.Retry == nil {
		return nil, false
	}
	limit := c.RetryBatch
	if limit <= 0 {
		limit = DefaultRetryBatch
	}
	// Candidates in seen are excluded inside the predicate, so rediscovered
	// candidates cannot occupy the batch. Every due candidate is considered
	// and the batch limit counts only handoffs: a candidate with no routes
	// is rescheduled without using a batch slot, so an older non-member
	// cannot starve newer due candidates that have routes.
	due := c.Retry.Due(now, 0, func(it *RetryItem) bool {
		return it.Candidate != nil && it.Scope.Key() == scope.Key() && !seen[it.Candidate.ID]
	})
	handoffs := 0
	for _, it := range due {
		if ctx.Err() != nil {
			return nil, false
		}
		if handoffs >= limit {
			break
		}
		cand := *it.Candidate
		routes := route(plan, sels, cand)
		if len(routes) == 0 {
			// No current selection can match on the known facts; the
			// candidate stays unresolved until a later pass finds it. No
			// handoff was attempted, so no retry attempt is spent.
			c.Retry.Reschedule(it.Key, now)
			continue
		}
		handoffs++
		report.RetryRouted++
		if c.handoff(ctx, RoutedCandidate{Candidate: cand, Routes: routes}) {
			c.Retry.Resolve(it.Key)
		} else {
			report.RetryUnresolved++
			c.Retry.Defer(it, now)
		}
		// A handoff can change the enabled selections: recheck before the
		// next due candidate. The fresh pass retries the rest.
		if cur, ch := planChanged(); ch {
			return cur, true
		}
	}
	return nil, false
}

func candidateKey(scope Scope, id string) string {
	return "candidate\x00" + scope.Key() + "\x00" + id
}

func partitionKey(scope Scope, identity, partition string) string {
	return "partition\x00" + scope.Key() + "\x00" + identity + "\x00" + partition
}

// duePartitions returns the incomplete partitions of the current plan due
// for retry, oldest first.
func (c *Coordinator) duePartitions(scope Scope, identity string, now time.Time) []string {
	if c.Retry == nil {
		return nil
	}
	due := c.Retry.Due(now, 0, func(it *RetryItem) bool {
		return it.Partition != "" && it.Scope.Key() == scope.Key() && it.PlanIdentity == identity
	})
	out := make([]string, 0, len(due))
	for _, it := range due {
		out = append(out, it.Partition)
	}
	return out
}

// recordPartitionRetries defers every attempted, non-complete partition for
// retry and resolves the complete ones. A partition the pass did not reach,
// or whose pending retry is not yet due, keeps its existing schedule: it
// spends no attempt, so polls more frequent than the backoff cannot exhaust
// its retries. Exhausting a partition's retries never makes it complete.
func (c *Coordinator) recordPartitionRetries(scope Scope, identity string, parts []PartitionReport, now time.Time) {
	if c.Retry == nil {
		return
	}
	for _, p := range parts {
		key := partitionKey(scope, identity, p.ID)
		if p.Outcome == OutcomeComplete {
			c.Retry.Resolve(key)
			continue
		}
		if p.Outcome == OutcomeUnsupported || p.NotReached || c.Retry.Held(key, now) {
			continue
		}
		c.Retry.Defer(RetryItem{Key: key, Scope: scope, PlanIdentity: identity, Partition: p.ID}, now)
	}
}

// dropPartitionRetries discards partition retries of scope: they belong to
// a plan that no longer applies. Candidate retries stay; they are
// candidates only and are routed with the new plan.
func (c *Coordinator) dropPartitionRetries(scope Scope) {
	if c.Retry == nil {
		return
	}
	c.Retry.Drop(func(it *RetryItem) bool {
		return it.Partition != "" && it.Scope.Key() == scope.Key()
	})
}
