package tracker

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// RunScopedMarker splices the run ID in front of the marker's closing
// " -->", and keeps the plain marker whenever either side does not fit
// the form — the plain form is what older CLIs post and what the
// positional rules claim, so a run with no usable ID must keep posting
// it (#10277).
func TestRunScopedMarker(t *testing.T) {
	cases := []struct {
		marker string
		runID  string
		want   string
	}{
		{"<!-- fullsend:review-agent -->", "123", "<!-- fullsend:review-agent:123 -->"},
		{"<!-- fullsend:review-agent -->", "run-42", "<!-- fullsend:review-agent:run-42 -->"},
		{"<!-- fullsend:review-agent -->", "", "<!-- fullsend:review-agent -->"},
		{"<!-- fullsend:review-agent -->", "weird id", "<!-- fullsend:review-agent -->"},
		{"not an HTML marker", "123", "not an HTML marker"},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, RunScopedMarker(tc.marker, tc.runID), "marker %q runID %q", tc.marker, tc.runID)
	}
}

// UnscopeMarker splits a run-scoped marker into its plain base — and
// nothing else: Jira stores the marker a posting door chose verbatim, so
// a lookup must compare whole marker families, which starts from the base
// (#10277, #9335). RunScopeIn finds the scope a text carries, and
// ForeignRunScope reports a scope that belongs to another run.
func TestUnscopeMarkerAndRunScopeIn(t *testing.T) {
	const base = "<!-- fullsend:review-agent -->"
	cases := []struct {
		marker     string
		wantBase   string
		wantScoped bool
	}{
		{"<!-- fullsend:review-agent:123 -->", base, true},
		{"<!-- fullsend:review-agent:run-42 -->", base, true},
		{base, base, false},
		{"<!-- fullsend:review-agent:weird id -->", "<!-- fullsend:review-agent:weird id -->", false},
		{"<!-- fullsend:review-agent: -->", "<!-- fullsend:review-agent: -->", false},
		{"<!-- fullsend:review-skip -->", "<!-- fullsend:review-skip -->", false},
	}
	for _, tc := range cases {
		gotBase, gotScoped := UnscopeMarker(tc.marker)
		assert.Equal(t, tc.wantBase, gotBase, "marker %q", tc.marker)
		assert.Equal(t, tc.wantScoped, gotScoped, "marker %q", tc.marker)
	}

	// RunScopeIn reads the scope a text carries, or none for the plain form.
	scope, ok := RunScopeIn("noise "+RunScopedMarker(base, "run-7")+" trailing", base)
	assert.True(t, ok)
	assert.Equal(t, "run-7", scope)
	_, ok = RunScopeIn("a plain "+base+" body", base)
	assert.False(t, ok, "the plain base form carries no scope")
	_, ok = RunScopeIn("<!-- fullsend:review-agent-extras:123 -->", base)
	assert.False(t, ok, "a different marker that shares the stem never matches")

	// ForeignRunScope fires on another run's scoped form of any marker
	// the doors scope — built-in or custom — and on nothing else.
	assert.True(t, ForeignRunScope("<!-- fullsend:triage-agent:run-4056 -->\nbody", "run-42"))
	assert.True(t, ForeignRunScope("<!-- fullsend:custom-agent:run-A -->\nbody", "run-42"),
		"a custom agent's foreign scoped form is refused like a built-in's")
	assert.True(t, ForeignRunScope("<!-- fullsend:post_review:run-A -->\nbody", "run-42"),
		"an underscored marker name is door-accepted, so its foreign scoped form is refused too")
	assert.True(t, ForeignRunScope("<!-- fullsend:PostReview:run-A -->\nbody", "run-42"),
		"an uppercase marker name is door-accepted, so its foreign scoped form is refused too")
	assert.True(t, ForeignRunScope("<!-- fullsend:risk-assessment:run-R -->\nbody", "run-42"),
		"the risk assessment is door-scoped in CI, so another run never claims it")
	assert.False(t, ForeignRunScope("<!-- fullsend:triage-agent:run-42 -->\nbody", "run-42"))
	assert.False(t, ForeignRunScope("<!-- fullsend:triage-agent -->\nbody", "run-42"),
		"the plain marker keeps the legacy positional rule")
	assert.False(t, ForeignRunScope("<!-- fullsend:review-diff-hash:abc123 -->\nbody", "run-42"),
		"a content-payload marker never counts as a run scope")
	assert.False(t, ForeignRunScope("<!-- fullsend:review-findings-v2:abc123 -->\nbody", "run-42"),
		"a findings projection id is a content payload, not a run ID")
}

// RunMarkerBase derives the base of the separate hidden run marker a
// posting door writes beside a result marker (#9335, #10277): the name
// with a trailing "-agent" dropped and "-run" appended, "" for anything
// that is not a plain fullsend namespaced marker.
func TestRunMarkerBase(t *testing.T) {
	cases := []struct {
		marker string
		want   string
	}{
		{"<!-- fullsend:review-agent -->", "<!-- fullsend:review-run -->"},
		{"<!-- fullsend:triage-agent -->", "<!-- fullsend:triage-run -->"},
		{"<!-- fullsend:prioritize-agent -->", "<!-- fullsend:prioritize-run -->"},
		{"<!-- fullsend:risk-assessment -->", "<!-- fullsend:risk-assessment-run -->"},
		{"<!-- fullsend:my-agent -->", "<!-- fullsend:my-run -->"},
		{"<!-- fullsend:custom-thing -->", "<!-- fullsend:custom-thing-run -->"},
		{"<!-- fullsend:agent -->", "<!-- fullsend:agent-run -->"},
		{"<!-- fullsend:-agent -->", ""},
		{"<!-- fullsend:review-agent:42 -->", ""},
		{"<!-- test:agent -->", ""},
		{"<!-- myagent -->", ""},
		{"", ""},
		{"not a marker", ""},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, RunMarkerBase(tc.marker), "marker %q", tc.marker)
	}
}
