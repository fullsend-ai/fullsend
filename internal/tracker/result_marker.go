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
	if !strings.HasSuffix(base, resultMarkerClose) {
		return "", false
	}
	stem := strings.TrimSuffix(base, resultMarkerClose)
	for at := 0; at < len(s); {
		i := strings.Index(s[at:], stem)
		if i < 0 {
			return "", false
		}
		rest := s[at+i+len(stem):]
		scope, done := strings.CutPrefix(rest, ":")
		if done {
			end := strings.Index(scope, resultMarkerClose)
			if end >= 0 && runIDRe.MatchString(scope[:end]) {
				return scope[:end], true
			}
		}
		at += i + len(stem)
	}
	return "", false
}

// UnscopeMarker returns marker's plain base form and whether it carried
// a run scope: "<!-- fullsend:triage-agent:42 -->" has base
// "<!-- fullsend:triage-agent -->". The opener's own colon is never a
// boundary, and a name with no colon of its own (the plain markers) is
// never split.
func UnscopeMarker(marker string) (string, bool) {
	const opener = "<!-- fullsend:"
	if !strings.HasPrefix(marker, opener) || !strings.HasSuffix(marker, resultMarkerClose) {
		return marker, false
	}
	name := marker[len(opener) : len(marker)-len(resultMarkerClose)]
	colon := strings.LastIndex(name, ":")
	if colon <= 0 || strings.Contains(name[:colon], ":") || !runIDRe.MatchString(name[colon+1:]) {
		return marker, false
	}
	return opener + name[:colon] + resultMarkerClose, true
}

// runScopedMarkerRe matches the run-scoped form of a fullsend marker
// anywhere in a text: "<!-- fullsend:<stem>:<scope> -->" with the scope
// in the run-ID grammar. The stem accepts every name a posting door
// accepts for a custom --marker — the doors validate only the form
// (opener, colon-free name, " -->" closer), not a character set, and the
// built-ins are all lowercase-hyphen while a custom agent may pick
// "post_review" or an uppercase name — so the stem carries the same
// [A-Za-z0-9_-] grammar as the run ID, minus the colon the opener
// already contributes. The stem names no segment of its own, so the
// scope is the part a posting door appended (#9335).
var runScopedMarkerRe = regexp.MustCompile(`<!-- fullsend:([A-Za-z0-9_-]+):([A-Za-z0-9_-]+) -->`)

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
// doors scope EVERY marker they post with the posting run's CI run ID,
// so the check is generic over stems: a run whose own marker the runner
// cannot name (a custom agent, or one whose marker fullsend does not
// name) still never rewrites another run's door-scoped result — an
// interleaved built-in's, another custom agent's, or a review run's
// risk assessment. The plain marker form carries no scope and keeps the
// legacy positional rule; the content-payload stems above never count
// as a run scope. Agent-written text has its marker syntax escaped by
// the posting doors (see statuscomment.NeutralizeMarkers), so a live
// scoped marker in a bot comment is one a door wrote.
func ForeignRunScope(s, runID string) bool {
	for _, m := range runScopedMarkerRe.FindAllStringSubmatch(s, -1) {
		if m[2] != runID && !notRunScopedMarkerStems["fullsend:"+m[1]] {
			return true
		}
	}
	return false
}
