package github

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/entitydiscovery"
)

func ptr[T any](v T) *T { return &v }

func baseFacts() *ghPRFacts {
	created := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	return &ghPRFacts{
		State: "open", Draft: ptr(false), Author: "Alice", AuthorSet: true, ClosedSet: true,
		Labels: &[]string{"Bug", "needs code"}, Assignees: &[]string{"bob"},
		MilestoneSet: true, Milestone: ptr("v1.0"),
		CreatedAt: created, UpdatedAt: created.Add(48 * time.Hour),
		MergedSet: true,
	}
}

func evalQuery(t *testing.T, q string, f *ghPRFacts) ghTri {
	t.Helper()
	e, err := parseGitHubQuery(q, "change_proposal")
	require.NoError(t, err, q)
	return evalGH(e, f)
}

func TestGitHubMembershipNativeSemantics(t *testing.T) {
	merged := baseFacts()
	merged.State, merged.MergedAt = "closed", ptr(time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC))
	merged.ClosedAt = merged.MergedAt
	noMeta := baseFacts()
	noMeta.Labels, noMeta.Assignees, noMeta.Milestone = &[]string{}, &[]string{}, nil
	unknownMeta := baseFacts()
	unknownMeta.Labels, unknownMeta.Assignees, unknownMeta.MilestoneSet, unknownMeta.MergedSet, unknownMeta.Draft, unknownMeta.State = nil, nil, false, false, nil, ""
	unknownMeta.Author, unknownMeta.AuthorSet, unknownMeta.ClosedSet = "", false, false
	unknownMeta.UpdatedAt = time.Time{}

	cases := []struct {
		q    string
		f    *ghPRFacts
		want ghTri
	}{
		{"", baseFacts(), triTrue},
		{"is:open", baseFacts(), triTrue},
		{"state:closed", baseFacts(), triFalse},
		{"is:pr is:open", baseFacts(), triTrue},
		{"type:pr", baseFacts(), triTrue},
		{"is:merged", merged, triTrue},
		{"is:unmerged", merged, triFalse},
		{"is:unmerged", baseFacts(), triTrue},
		{"label:bug", baseFacts(), triTrue}, // label names compare case-insensitively
		{`label:"needs code"`, baseFacts(), triTrue},
		{"label:wip,bug", baseFacts(), triTrue}, // comma list: alternatives
		{"label:wip label:bug", baseFacts(), triFalse},
		{"-label:bug", baseFacts(), triFalse},
		{"-label:wip", baseFacts(), triTrue},
		{"author:alice", baseFacts(), triTrue},
		{"author:app/dependabot", baseFacts(), triUnknown},
		{"assignee:BOB", baseFacts(), triTrue},
		{"-assignee:carol", baseFacts(), triTrue},
		{"milestone:v1.0", baseFacts(), triTrue},
		{`milestone:"V1.0"`, baseFacts(), triUnknown},
		{"milestone:v2", baseFacts(), triFalse},
		{"milestone:v2", noMeta, triFalse},
		{"no:label", noMeta, triTrue},
		{"no:assignee", noMeta, triTrue},
		{"no:milestone", noMeta, triTrue},
		{"no:label", baseFacts(), triFalse},
		{"draft:false", baseFacts(), triTrue},
		{"draft:true", baseFacts(), triFalse},
		{"base:main", baseFacts(), triUnknown},
		{"head:feature", baseFacts(), triUnknown},
		{"is:open OR base:main", baseFacts(), triTrue},
		{"is:closed OR base:main", baseFacts(), triUnknown},
		{"is:closed base:main", baseFacts(), triFalse},
		{"is:open (label:wip OR label:bug) -label:blocked", baseFacts(), triTrue},
		{"is:open AND (label:wip OR draft:true)", baseFacts(), triFalse},
		// Missing facts never read as absent.
		{"label:bug", unknownMeta, triUnknown},
		{"-label:bug", unknownMeta, triUnknown},
		{"no:label", unknownMeta, triUnknown},
		{"no:assignee", unknownMeta, triUnknown},
		{"no:milestone", unknownMeta, triUnknown},
		{"assignee:bob", unknownMeta, triUnknown},
		{"milestone:v1.0", unknownMeta, triUnknown},
		{"is:merged", unknownMeta, triUnknown},
		{"merged:>2026-01-01", unknownMeta, triUnknown},
		{"draft:true", unknownMeta, triUnknown},
		{"is:open", unknownMeta, triUnknown},
		{"author:alice", unknownMeta, triUnknown},
		{"-author:alice", unknownMeta, triUnknown},
		{"closed:>2026-01-01", unknownMeta, triUnknown},
		{"-closed:>2026-01-01", unknownMeta, triUnknown},
		{"updated:>2026-01-01", unknownMeta, triUnknown},
		// Dates.
		{"created:>=2026-03-01", baseFacts(), triTrue},
		{"created:<2026-03-01", baseFacts(), triFalse},
		{"created:2026-03-10", baseFacts(), triUnknown}, // within the zone ambiguity window
		{"created:2026-03-01..2026-03-31", baseFacts(), triTrue},
		{"created:*..2026-02-01", baseFacts(), triFalse},
		{"created:2026-04-01..*", baseFacts(), triFalse},
		{"created:>2026-03-10T11:00:00Z", baseFacts(), triTrue},
		{"created:<=2026-03-10T11:00:00Z", baseFacts(), triFalse},
		{"created:>2026-03-20", baseFacts(), triFalse},
		{"created:<=2026-03-20", baseFacts(), triTrue},
		{"created:2026-03-10T12:00:00Z", baseFacts(), triUnknown},
		{"updated:>2026-03-10", baseFacts(), triTrue},
		{"updated:>2026-03-11", baseFacts(), triUnknown},
		{"closed:>2026-01-01", baseFacts(), triFalse},
		{"-closed:>2026-01-01", baseFacts(), triUnknown},
		{"closed:>2026-03-01", merged, triTrue},
		{"merged:<2026-03-01", merged, triFalse},
	}
	for _, tc := range cases {
		t.Run(tc.q, func(t *testing.T) {
			assert.Equal(t, tc.want, evalQuery(t, tc.q, tc.f))
		})
	}
}

func TestGitHubDateHelpers(t *testing.T) {
	at := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	assert.Equal(t, triUnknown, evalGHDate("bogus", at))
	assert.Equal(t, triUnknown, evalGHDate(">bogus", at))
	assert.Equal(t, triUnknown, evalGHDate("bogus..2026-01-01", at))
	assert.Equal(t, triUnknown, evalGHDate("2026-01-01..bogus", at))
	assert.Equal(t, triTrue, evalGHDate("2026-01-01T00:00:00Z..2026-12-31T00:00:00Z", at))
	assert.Equal(t, triTrue, evalGHDate(">2026-03-01T00:00", at), "zone-less timestamps stay conservative but settle far from the boundary")
	assert.Equal(t, triUnknown, evalGHDate(">2026-03-10T05:00", at))
	assert.Equal(t, triTrue, evalGHDate(">=2026-03-10T11:00:00+00:00", at))
	assert.Equal(t, triTrue, evalGHDate("<2026-03-11T00:00:00+0100", at.Add(-24*time.Hour)))
	assert.Equal(t, triTrue, andTri(triTrue, triTrue))
	assert.Equal(t, triUnknown, andTri(triTrue, triUnknown))
	assert.Equal(t, triFalse, andTri(triUnknown, triFalse))
	assert.Equal(t, triUnknown, evalGHState("other", baseFacts()))
	assert.Equal(t, triUnknown, evalGHTerm(ghTerm{qual: "no", value: "project"}, baseFacts()))
	assert.Equal(t, triUnknown, triUnknown.not())
	assert.Equal(t, entitydiscovery.MembershipUnknown, triUnknown.membership())
	assert.Equal(t, triTrue, evalGH(nil, baseFacts()), "no restriction")
}

func TestGitHubQueryParseAndSerialize(t *testing.T) {
	cases := map[string]string{
		"is:open":                                "is:open",
		"is:open AND label:bug":                  "is:open label:bug",
		"is:open label:bug OR label:wip":         "(is:open label:bug) OR label:wip",
		"is:open (label:bug OR label:wip)":       "is:open (label:bug OR label:wip)",
		`label:"needs (code)" OR -label:blocked`: `label:"needs (code)" OR -label:blocked`,
	}
	for in, want := range cases {
		e, err := parseGitHubQuery(in, "change_proposal")
		require.NoError(t, err, in)
		assert.Equal(t, want, serializeGH(e), in)
	}
	e, err := parseGitHubQuery("", "change_proposal")
	require.NoError(t, err)
	assert.Nil(t, e)
	_, err = parseGitHubQuery("label:bug OR", "change_proposal")
	require.Error(t, err)
	assert.Equal(t, 2, parenDepth(`a ((b) "(((")`))
	assert.True(t, ghHasOr(ghAnd{ghTerm{raw: "a"}, ghOr{ghTerm{raw: "b"}, ghTerm{raw: "c"}}}))
	assert.False(t, ghHasOr(ghAnd{ghTerm{raw: "a"}}))
	assert.True(t, ghHasQualifier(ghOr{ghTerm{qual: "label"}, ghAnd{ghTerm{qual: "created"}}}, "created"))
	assert.Equal(t, "", serializeGH(nil))
}

func TestGitHubParserErrors(t *testing.T) {
	p := &ghParser{tokens: []string{"(", "label:a"}}
	_, err := p.or()
	require.Error(t, err)
	p = &ghParser{tokens: []string{")"}}
	_, err = p.or()
	require.Error(t, err)
	p = &ghParser{tokens: []string{"label:a", "OR", ")"}}
	_, err = p.or()
	require.Error(t, err)
	p = &ghParser{tokens: []string{"(", ")"}}
	_, err = p.unary()
	require.Error(t, err)
}

func TestGitHubSearchItemFacts(t *testing.T) {
	var it ghSearchItem
	require.NoError(t, json.Unmarshal([]byte(`{
		"node_id": "PR_1", "number": 1, "state": "closed", "draft": true,
		"user": {"login": "alice"}, "labels": [{"name": "bug"}], "assignees": [{"login": "bob"}],
		"milestone": {"title": "v1"}, "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-02T00:00:00Z",
		"closed_at": "2026-01-03T00:00:00Z", "pull_request": {"merged_at": "2026-01-03T00:00:00Z"}}`), &it))
	f := it.facts()
	assert.True(t, it.isPullRequest())
	assert.Equal(t, []string{"bug"}, *f.Labels)
	assert.Equal(t, []string{"bob"}, *f.Assignees)
	assert.Equal(t, "v1", *f.Milestone)
	assert.True(t, f.MergedSet)
	require.NotNil(t, f.MergedAt)

	var issue ghSearchItem
	require.NoError(t, json.Unmarshal([]byte(`{"node_id": "I_1", "milestone": null}`), &issue))
	fi := issue.facts()
	assert.False(t, issue.isPullRequest())
	assert.Nil(t, fi.Labels, "absent labels stay unknown")
	assert.True(t, fi.MilestoneSet)
	assert.Nil(t, fi.Milestone)
	assert.False(t, fi.MergedSet)
	assert.False(t, fi.AuthorSet, "an absent user is not a known author")
	assert.False(t, fi.ClosedSet, "an absent closed_at is not a known null")
	assert.Equal(t, triUnknown, evalQuery(t, "author:alice", fi))
	assert.Equal(t, triUnknown, evalQuery(t, "closed:>2026-01-01", fi))

	for name, body := range map[string]string{
		"null user":      `{"node_id": "P_1", "user": null, "closed_at": null}`,
		"no login":       `{"node_id": "P_1", "user": {}, "closed_at": null}`,
		"omitted fields": `{"node_id": "P_1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			var m ghSearchItem
			require.NoError(t, json.Unmarshal([]byte(body), &m))
			assert.False(t, m.facts().AuthorSet)
			assert.Equal(t, triUnknown, evalQuery(t, "author:alice", m.facts()))
			assert.Equal(t, triUnknown, evalQuery(t, "updated:>2026-01-01", m.facts()))
		})
	}

	var open ghSearchItem
	require.NoError(t, json.Unmarshal([]byte(`{"node_id": "P_2", "user": {"login": "Alice"}, "closed_at": null, "updated_at": "2026-01-02T00:00:00Z"}`), &open))
	fo := open.facts()
	assert.True(t, fo.AuthorSet)
	assert.True(t, fo.ClosedSet, "an explicit null closed_at proves the entity is not closed")
	assert.Nil(t, fo.ClosedAt)
	assert.Equal(t, triTrue, evalQuery(t, "author:alice", fo))
	assert.Equal(t, triFalse, evalQuery(t, "author:bob", fo))
	assert.Equal(t, triFalse, evalQuery(t, "closed:>2026-01-01", fo))
}

func TestGitHubPlanMembershipGuards(t *testing.T) {
	a := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{AdvancedSearch: true})
	p := mustPlan(t, a, sel("review", "is:open", ""))
	c := entitydiscovery.Candidate{Scope: discScope, Facts: baseFacts()}
	assert.Equal(t, entitydiscovery.MembershipMember, p.Membership(c, 0))
	assert.Equal(t, entitydiscovery.MembershipUnknown, p.Membership(c, 1), "out-of-range selection")
	other := c
	other.Scope.CredentialScope = "other"
	assert.Equal(t, entitydiscovery.MembershipUnknown, p.Membership(other, 0), "no facts cross credential scopes")
	noFacts := c
	noFacts.Facts = nil
	assert.Equal(t, entitydiscovery.MembershipUnknown, p.Membership(noFacts, 0))
	closed := baseFacts()
	closed.State = "closed"
	c.Facts = closed
	assert.Equal(t, entitydiscovery.MembershipNonMember, p.Membership(c, 0))
}

func TestGitHubPlanMembershipLegacyRepeatedUser(t *testing.T) {
	c := entitydiscovery.Candidate{Scope: discScope, Facts: baseFacts()} // authored by Alice
	legacy := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{})
	p := mustPlan(t, legacy,
		sel("repeated", "author:alice author:bob", ""),
		sel("filtered", "author:alice", "author:bob"),
		sel("single", "author:alice", "label:bug"),
		sel("negated", "-author:bob -author:carol", ""),
		sel("nested-author", "author:alice (label:bug author:bob)", ""),
		sel("nested-assignee", "assignee:alice (label:bug assignee:bob)", ""),
		sel("nested-filter", "author:alice", "(label:bug author:bob)"),
	)
	assert.Equal(t, entitydiscovery.MembershipUnknown, p.Membership(c, 0), "repeated author is alternatives under legacy search")
	assert.Equal(t, entitydiscovery.MembershipNonMember, p.Membership(c, 1), "source and filter intersect locally")
	assert.Equal(t, entitydiscovery.MembershipMember, p.Membership(c, 2))
	assert.Equal(t, entitydiscovery.MembershipMember, p.Membership(c, 3))
	assert.Equal(t, entitydiscovery.MembershipUnknown, p.Membership(c, 4), "nested conjunction repeats author")
	assert.Equal(t, entitydiscovery.MembershipUnknown, p.Membership(c, 5), "nested conjunction repeats assignee")
	assert.Equal(t, entitydiscovery.MembershipNonMember, p.Membership(c, 6), "source and filter intersect locally")

	advanced := newDiscoveryTest(t, &fakeSearch{}, DiscoveryOptions{AdvancedSearch: true})
	pa := mustPlan(t, advanced, sel("repeated", "author:alice author:bob", ""))
	assert.Equal(t, entitydiscovery.MembershipNonMember, pa.Membership(c, 0))
}

func TestHasNextLink(t *testing.T) {
	h := map[string][]string{"Link": {`<https://x/?page=2>; rel="next", <https://x/?page=5>; rel="last"`}}
	assert.True(t, hasNextLink(h))
	assert.False(t, hasNextLink(map[string][]string{"Link": {`<https://x/?page=1>; rel="prev"`}}))
	assert.False(t, hasNextLink(nil))
}
