// Package marker is the single source of truth for the fullsend
// HTML-comment marker grammar: the "<!-- fullsend:" opener, the " -->"
// closer, the [a-zA-Z0-9_-] run-ID charset a marker's scope accepts, and
// the colon-scope rule that splits a run-scoped marker
// ("<!-- fullsend:review-agent:123 -->") from its plain base
// ("<!-- fullsend:review-agent -->"). The readers that used to
// re-implement it — tracker's result-marker helpers, supersede's fold
// matchers and statuscomment's claim helpers — all derive from these
// definitions, so one copy cannot drift from the others on where a colon
// is accepted (#9335, #10277).
package marker

import (
	"regexp"
	"strings"
	"sync"
)

// Opener is the literal text every fullsend namespaced marker opens with.
const Opener = "<!-- fullsend:"

// Closer is the delimiter every fullsend HTML-comment marker ends with.
const Closer = " -->"

// RunIDPattern is the run-ID charset a marker's scope accepts, as a regex
// fragment: the same [a-zA-Z0-9_-]+ the posting doors splice in (#10277),
// so a run can scope its result marker with the ID it already uses for
// its status marker.
const RunIDPattern = `[a-zA-Z0-9_-]+`

// runIDRe is RunIDPattern anchored to a whole value.
var runIDRe = regexp.MustCompile(`^` + RunIDPattern + `$`)

// ValidRunID reports whether runID is a bare run ID the grammar accepts
// ([a-zA-Z0-9_-]+).
func ValidRunID(runID string) bool {
	return runIDRe.MatchString(runID)
}

// Scoped returns the run-scoped form of m for runID: with runID "123",
// "<!-- fullsend:review-agent -->" becomes
// "<!-- fullsend:review-agent:123 -->". Two CI runs of the same bot can
// interleave their result comments (#10277); the run-scoped marker lets
// the run that posted a comment reclaim it as its own, where the plain
// marker cannot tell the runs apart.
//
// It returns m unchanged when runID is empty or falls outside
// [a-zA-Z0-9_-]+, or when m does not end in Closer: the plain legacy
// marker keeps its meaning under the positional rules, and a run with no
// usable ID must keep posting it so its comments stay claimable the way
// older comments are.
func Scoped(m, runID string) string {
	if runID == "" || !ValidRunID(runID) || !strings.HasSuffix(m, Closer) {
		return m
	}
	return strings.TrimSuffix(m, Closer) + ":" + runID + Closer
}

// Unscope splits a run-scoped marker into its plain base form and reports
// whether it carried a run scope: "<!-- fullsend:review-agent:123 -->" has
// base "<!-- fullsend:review-agent -->". The scope is stripped at the last
// colon of the marker's name — the part between Opener and Closer — and
// only when the name before that colon contains no colon and what follows
// the colon is a bare run ID; the opener's own colon is never a boundary,
// and a name with no colon of its own (the plain markers) is never split.
func Unscope(m string) (base string, scoped bool) {
	if !strings.HasPrefix(m, Opener) || !strings.HasSuffix(m, Closer) {
		return m, false
	}
	name := m[len(Opener) : len(m)-len(Closer)]
	colon := strings.LastIndex(name, ":")
	if colon <= 0 || strings.Contains(name[:colon], ":") || !ValidRunID(name[colon+1:]) {
		return m, false
	}
	return Opener + name[:colon] + Closer, true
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
	if !strings.HasSuffix(base, Closer) {
		return "", false
	}
	stem := strings.TrimSuffix(base, Closer)
	for at := 0; at < len(s); {
		i := strings.Index(s[at:], stem)
		if i < 0 {
			return "", false
		}
		rest := s[at+i+len(stem):]
		scope, done := strings.CutPrefix(rest, ":")
		if done {
			end := strings.Index(scope, Closer)
			if end >= 0 && ValidRunID(scope[:end]) {
				return scope[:end], true
			}
		}
		at += i + len(stem)
	}
	return "", false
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
	if !strings.HasPrefix(m, Opener) || !strings.HasSuffix(m, Closer) {
		return ""
	}
	name := m[len(Opener) : len(m)-len(Closer)]
	if name == "" || strings.Contains(name, ":") {
		return ""
	}
	name = strings.TrimSuffix(name, "-agent")
	if name == "" {
		return ""
	}
	return Opener + name + "-run" + Closer
}

// ScopedMarkerRe matches the run-scoped form of a fullsend marker
// anywhere in a text: "<!-- fullsend:<stem>:<scope> -->" with the scope
// in the run-ID grammar. The stem accepts every name a posting door
// accepts for a custom --marker — the doors reject only an empty
// --marker, and the built-ins are all lowercase-hyphen while a custom
// agent may pick "post_review", an uppercase name or "my.agent" — so
// the stem deliberately matches anything but the colon that separates
// it from the scope and the whitespace and markup delimiters that end
// the comment. A name this class excludes (one with whitespace, say)
// still posts, but its scoped form matches nothing here, so it gets no
// run-affinity protection. The stem names no segment of its own, so
// the scope is the part a posting door appended (#9335).
var ScopedMarkerRe = regexp.MustCompile(
	regexp.QuoteMeta(Opener) + `([^:\s>]+):(` + RunIDPattern + `)` + regexp.QuoteMeta(Closer))

// ScopedFamilyRe returns a line-anchored matcher for every run-scoped
// form of base — "<!-- fullsend:review-agent:<any run ID> -->" for the
// plain review marker — so a fold or a lookup reaches the whole marker
// family, exactly and only that family: a stem-extending marker such as
// "<!-- fullsend:review-agent-extras -->" matches neither the colon the
// scope requires nor base's own text. The compiled pattern is memoized
// per base the way ScopedMarkerRe is compiled once at package level: a
// fold may scan hundreds of comments per invocation, and each comment
// would otherwise pay the compile. A sync.Map suits the read-heavy,
// write-once-per-base shape and is safe under the -race suite.
func ScopedFamilyRe(base string) *regexp.Regexp {
	if cached, ok := scopedFamilyRes.Load(base); ok {
		return cached.(*regexp.Regexp)
	}
	compiled := regexp.MustCompile(
		`(?m)^` + regexp.QuoteMeta(strings.TrimSuffix(base, Closer)) + ":" + RunIDPattern + regexp.QuoteMeta(Closer))
	actual, _ := scopedFamilyRes.LoadOrStore(base, compiled)
	return actual.(*regexp.Regexp)
}

// scopedFamilyRes caches the compiled family pattern per base marker.
var scopedFamilyRes sync.Map
