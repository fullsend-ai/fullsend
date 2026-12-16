package tracker

import (
	"github.com/fullsend-ai/fullsend/internal/marker"
)

// The fullsend marker grammar — the "<!-- fullsend:" opener, the " -->"
// closer, the [a-zA-Z0-9_-] run-ID charset and the colon-scope rule —
// lives in internal/marker, the one source of truth every reader derives
// from (#9335): supersede's fold matchers and the statuscomment claim
// helpers import it too, so a copy cannot drift on where a colon is
// accepted. The helpers below are this package's stable surface over
// that grammar; their behavior is unchanged.

// RunScopedMarker returns the run-scoped form of an agent result marker:
// with runID "123", "<!-- fullsend:review-agent -->" becomes
// "<!-- fullsend:review-agent:123 -->". Two CI runs of the same bot can
// interleave their result comments (#10277); the run-scoped marker lets
// the run that posted a comment reclaim it as its own, where the plain
// marker cannot tell the runs apart.
//
// It returns m unchanged when runID is empty or falls outside
// [a-zA-Z0-9_-]+, or when m does not end in " -->": the plain
// legacy marker keeps its meaning under the positional rules, and a run
// with no usable ID must keep posting it so its comments stay claimable
// the way older comments are.
func RunScopedMarker(m, runID string) string {
	return marker.Scoped(m, runID)
}

// RunMarkerBase returns the base form of the separate hidden run marker
// that accompanies a result marker in the body a posting door writes:
// the marker's name with a trailing "-agent" dropped and "-run"
// appended — "<!-- fullsend:review-agent -->" has "<!-- fullsend:review-run -->",
// "<!-- fullsend:triage-agent -->" has "<!-- fullsend:triage-run -->", and
// "<!-- fullsend:risk-assessment -->" has "<!-- fullsend:risk-assessment-run -->".
// The plain result marker stays byte-for-byte beside it (#9335, #10277):
// exact-match readers outside this repo keep working, and the run
// marker's scope carries the run affinity the claim reads (see
// statuscomment.Notifier.claimsPreferredResultMarker). It returns ""
// for a marker outside the fullsend namespace, a name carrying a colon,
// or no name at all: a custom agent's own marker keeps its plain form
// alone, the legacy shape such markers always had.
func RunMarkerBase(m string) string {
	return marker.RunMarkerBase(m)
}

// RunScopeIn reports the run ID of the run-scoped form of base that s
// contains, and whether s contains one at all. A comment body (or a
// stored marker value) carrying "<!-- fullsend:triage-agent:42 -->"
// reports scope "42" against base "<!-- fullsend:triage-agent -->"; the
// plain base form carries no scope, so it reports ok=false — the caller
// applies the legacy positional rule to it (#9335). Only the scoped form
// of base itself matches: a different marker that happens to share
// base's stem never does, because the scope must directly follow the
// stem's own text.
func RunScopeIn(s, base string) (scope string, ok bool) {
	return marker.RunScopeIn(s, base)
}

// UnscopeMarker returns marker's plain base form and whether it carried
// a run scope: "<!-- fullsend:triage-agent:42 -->" has base
// "<!-- fullsend:triage-agent -->". The opener's own colon is never a
// boundary, and a name with no colon of its own (the plain markers) is
// never split.
func UnscopeMarker(m string) (string, bool) {
	return marker.Unscope(m)
}

// notRunScopedMarkerStems are the marker stems whose colon suffix is a
// content payload — a diff hash, a commit SHA, a findings projection
// id — never a CI run ID, so a foreign value in them does not tie the
// text to another run (#9335).
var notRunScopedMarkerStems = map[string]bool{
	"fullsend:review-diff-hash":   true,
	"fullsend:review-head":        true,
	"fullsend:review-findings-v1": true,
	"fullsend:review-findings-v2": true,
}

// ForeignRunScope reports whether s carries a run-scoped form of a
// fullsend marker whose run ID is not runID: the text was posted under
// another run, so it is not this run's to claim (#9335). The posting
// doors tie every fullsend-namespaced result they post to the posting
// run's CI run ID — a separate hidden run marker beside the
// byte-for-byte plain marker in the body (see RunMarkerBase), the
// run-scoped marker as the Jira property; a marker outside the
// fullsend namespace has no run marker and keeps its plain form alone,
// the legacy shape such markers always had — so the check is generic
// over stems: a run whose own marker the runner cannot name (a custom
// agent, or one whose marker fullsend does not name) still never
// rewrites another run's door-scoped result — an interleaved
// built-in's, another fullsend-namespaced custom agent's, or a review
// run's risk assessment. The plain marker form carries no scope and
// keeps the legacy positional rule; the content-payload stems above
// never count as a run scope. The escape guarantee holds only for
// door-posted comments: agent-written text has its marker syntax
// escaped by the posting doors (see statuscomment.NeutralizeMarkers),
// but a bot comment posted without a door — the agents' post scripts
// posting raw with gh — can carry a live injected scoped marker, so a
// scoped form in a bot comment is not proof a door wrote it.
func ForeignRunScope(s, runID string) bool {
	for _, m := range marker.ScopedMarkerRe.FindAllStringSubmatch(s, -1) {
		if m[2] != runID && !notRunScopedMarkerStems["fullsend:"+m[1]] {
			return true
		}
	}
	return false
}
