package statuscomment

import (
	"regexp"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/marker"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// statusMarkerPrefix is the marker name shared by every status comment
// marker. It is used both to build the marker (see buildMarker) and to
// detect status comments (see statusMarkerOpener), so the two cannot drift.
// It is defined in tracker so the Jira tracker's legacy body check shares
// the same value without importing this package.
const statusMarkerPrefix = tracker.StatusMarkerPrefix

// statusMarkerOpener is the literal text that opens a live status marker.
// Detection matches on this rather than on the bare prefix, so agent text
// whose marker syntax was escaped by NeutralizeMarkers is not mistaken for
// a status comment.
const statusMarkerOpener = "<!-- " + statusMarkerPrefix

// markerOpenerRe matches the opener of any fullsend HTML comment marker,
// in any case and with any whitespace around the "fullsend" name.
var markerOpenerRe = regexp.MustCompile(`(?i)<(!--\s*fullsend\s*:)`)

// bodyStatusMarkerLineRe matches a body line that is exactly a live
// agent-status run marker — "<!-- fullsend:agent-status:<runID> -->"
// with the shared grammar's run-ID charset (marker.RunIDPattern) and the
// canonical " -->" closer. Together with lineOne it is the Go
// counterpart of nextwork's first-line parser (_AGENT_RUN_RE,
// skills/nextwork/scripts/nextwork.py): only such a line, as the body's
// first line, identifies a run's own status comment (#9335).
var bodyStatusMarkerLineRe = regexp.MustCompile(`^` + statusMarkerOpener + `(` + marker.RunIDPattern + `)` + marker.Closer + `$`)

// lineOne returns the body's first line.
func lineOne(body string) string {
	first, _, _ := strings.Cut(body, "\n")
	return first
}

// bodyIsStatusComment reports whether body is a run's own status comment
// read from its body: a live agent-status run marker as the body's
// complete first line (#9335). Every shape fullsend posts — start,
// completion, merged result — carries the marker at the very top of the
// body, and the CLI posting doors escape marker syntax copied into
// agent-written text (NeutralizeMarkers); but a comment posted around
// those doors — the agents repo's raw gh post scripts — can quote a live
// marker line anywhere below the first line, and reading markers
// anywhere in the body would let that quoted text bound a timeline scan
// as a phantom status comment of another run. This matches nextwork's
// first-line parser; the Jira leg reads the same identity from its
// comment property (Comment.StatusProp) instead.
func bodyIsStatusComment(body string) bool {
	return bodyStatusMarkerLineRe.MatchString(lineOne(body))
}

// bodyCarriesRunMarker is bodyIsStatusComment for one known run: the
// body's first line must be that run's exact marker, the position every
// posting shape writes it in and the Jira legacy body check
// (tracker's hasLegacyMarker) already required of pre-property
// comments.
func bodyCarriesRunMarker(body, marker string) bool {
	return lineOne(body) == marker
}

// runnerOpening returns the runner-controlled opening of a comment body:
// everything before the first blank line (nextwork's _runner_opening).
// Fullsend writes the terminal tag and the structured status header
// there for every comment shape it posts; anything beyond the opening
// is agent-written text.
func runnerOpening(body string) string {
	return strings.SplitN(body, "\n\n", 2)[0]
}

// terminalInRunnerOpening reports whether the terminal tag sits inside
// the runner-controlled opening of a status comment body, where every
// fullsend shape writes it beside the marker and the status header. A
// live tag quoted in agent text beyond the opening does not end a run,
// so an injected quote can supply no terminal record (#9335).
func terminalInRunnerOpening(body string) bool {
	return strings.Contains(runnerOpening(body), terminalTag)
}

// NeutralizeMarkers escapes the "<" of every fullsend marker opener
// ("<!--\s*fullsend\s*:", case-insensitive) in s as "&lt;". The text
// stays visible when rendered, but it no longer parses as a marker, so
// agent-written content cannot pose as one of the runner's own markers.
//
// Text that is already escaped contains no "<" at the opener, so the
// function is idempotent and repeated application does not grow s.
func NeutralizeMarkers(s string) string {
	return markerOpenerRe.ReplaceAllString(s, "&lt;$1")
}

// adfMarkerOpenerRe matches a fullsend marker opener in Markdown source
// whose "<" is written literally, backslash-escaped, or as a named or
// numeric character reference, and whose "!" and "-" may be
// backslash-escaped. Every one of those forms decodes to a literal
// "<!--" when the Markdown is converted to ADF. Group 1 captures the run
// of backslashes in front of the "<", group 2 the "<" itself and group 3
// the rest of the opener.
var adfMarkerOpenerRe = regexp.MustCompile(`(?i)(\\*)(<|&lt;|&#0*60;|&#x0*3c;)(\\?!(?:\\?-){2}\s*fullsend\s*:)`)

// NeutralizeMarkersADF is NeutralizeMarkers for Markdown that is stored
// as Jira ADF. NeutralizeMarkers' "&lt;" does not survive that path:
// Markdown-to-ADF decodes the reference into a literal "<" in the stored
// text, and ADF-to-Markdown writes that "<" back out unescaped, so the
// marker is live again when the comment is read back.
//
// This instead rewrites every opener whose "<" would decode to a literal
// "<" (see adfMarkerOpenerRe) as "\&lt;". The backslash-escaped
// ampersand is stored in ADF as the literal text "&lt;", and
// ADF-to-Markdown renders literal "&lt;" text as "\&lt;" again, so the
// neutralized form is a fixed point of the round trip. A reference that
// is already escaped ("\&lt;") is literal text, not a "<", and is left
// as is, so the function is idempotent.
func NeutralizeMarkersADF(s string) string {
	return adfMarkerOpenerRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := adfMarkerOpenerRe.FindStringSubmatch(m)
		slashes, opener, rest := sub[1], sub[2], sub[3]
		if opener != "<" && len(slashes)%2 == 1 {
			// The last backslash escapes the "&", so the reference
			// is literal text and the opener is already inert.
			return m
		}
		// An odd run ends in a backslash that escapes a literal "<";
		// drop it. The remaining pairs are literal backslashes.
		return slashes[:len(slashes)-len(slashes)%2] + `\&lt;` + rest
	})
}
