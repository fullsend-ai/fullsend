package tracker

import (
	"regexp"
	"strings"
)

// resultMarkerClose is the delimiter every fullsend HTML-comment marker
// ends with.
const resultMarkerClose = " -->"

// runIDRe is the run-ID charset accepted inside a marker's run scope —
// the same [a-zA-Z0-9_-]+ the status marker builder validates a run ID
// against, so a run can scope its result marker with the ID it already
// uses for its status marker.
var runIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// RunScopedMarker returns the run-scoped form of an agent result marker:
// with runID "123", "<!-- fullsend:review-agent -->" becomes
// "<!-- fullsend:review-agent:123 -->". Two CI runs of the same bot can
// interleave their result comments (#10277); the run-scoped marker lets
// the run that posted a comment reclaim it as its own, where the plain
// marker cannot tell the runs apart.
//
// It returns marker unchanged when runID is empty or falls outside
// [a-zA-Z0-9_-]+, or when marker does not end in " -->": the plain
// legacy marker keeps its meaning under the positional rules, and a run
// with no usable ID must keep posting it so its comments stay claimable
// the way older comments are.
func RunScopedMarker(marker, runID string) string {
	if runID == "" || !runIDRe.MatchString(runID) || !strings.HasSuffix(marker, resultMarkerClose) {
		return marker
	}
	return strings.TrimSuffix(marker, resultMarkerClose) + ":" + runID + resultMarkerClose
}

// isRunScopedMarkerForm reports whether candidate is the run-scoped form
// of base: base with ":<run ID>" spliced in before its closing " -->",
// for any run ID. Marker values are opaque to the tracker — the Jira
// sticky property stores whatever marker the posting door chose — so a
// lookup by the base marker must also accept a run-scoped copy of it
// (#10277).
func isRunScopedMarkerForm(candidate, base string) bool {
	if !strings.HasSuffix(candidate, resultMarkerClose) || !strings.HasSuffix(base, resultMarkerClose) {
		return false
	}
	scope, ok := strings.CutPrefix(strings.TrimSuffix(candidate, resultMarkerClose),
		strings.TrimSuffix(base, resultMarkerClose)+":")
	return ok && runIDRe.MatchString(scope)
}
