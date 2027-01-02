package sticky

import (
	"context"
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/tracker"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// liveMarkerRe matches a fullsend marker opener that would still parse as
// a marker (case-insensitive, any whitespace).
var liveMarkerRe = regexp.MustCompile(`(?i)<!--\s*fullsend\s*:`)

// TestPost_NeutralizesMarkersInBody_AcrossRuns posts agent output that
// carries marker syntax four times. Every run must add its own comment,
// and in each comment the runner's own marker must be the only live
// marker, with exactly one copy, and agent-written marker text must come
// out inert.
func TestPost_NeutralizesMarkersInBody_AcrossRuns(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	printer := ui.New(io.Discard)
	cfg := Config{Marker: "<!-- fullsend:review-agent -->"}

	agentBody := func(run string) string {
		return "Run " + run + " <!-- fullsend:agent-status:999 --> " +
			"<!--  FullSend :triage-agent --> already &lt;!-- fullsend:x -->"
	}

	for i, run := range []string{"1", "2", "3", "4"} {
		_, err := Post(context.Background(), client, "o", "r", 1, agentBody(run), cfg, printer)
		require.NoError(t, err)

		comments := client.IssueComments["o/r/1"]
		require.Len(t, comments, i+1, "run %s must add a new comment", run)
		body := comments[i].Body

		assert.True(t, strings.HasPrefix(body, cfg.Marker+"\n"), "run %s: marker must be at the start", run)
		assert.Equal(t, 1, strings.Count(body, cfg.Marker), "run %s: exactly one runner marker", run)
		assert.Equal(t, 1, strings.Count(body, "fullsend:review-agent"),
			"run %s: no escaped copy of the runner's marker", run)
		assert.Len(t, liveMarkerRe.FindAllString(body, -1), 1, "run %s: only the runner's marker is live", run)
		assert.Equal(t, 1, strings.Count(body, "&lt;!-- fullsend:agent-status:999 -->"),
			"run %s: agent marker text is escaped once, not re-escaped", run)
		assert.NotContains(t, body, "&amp;lt;", "run %s: pre-escaped text must be unchanged", run)
		assert.NotContains(t, body, "&lt;&lt;", "run %s: escaping must not stack", run)
		assert.Contains(t, body, "Run "+run+" ")
	}

	// The comments cannot be confused with a sibling's comments.
	comments := client.IssueComments["o/r/1"]
	assert.Nil(t, FindMarkedComment(comments, "<!-- fullsend:agent-status:999 -->", "bot"))
	assert.Nil(t, FindMarkedComment(comments, "<!-- fullsend:triage-agent -->", "bot"))
	assert.NotNil(t, FindMarkedComment(comments, cfg.Marker, "bot"))
}

// trustedLineRe stands in for a caller's anchored trusted marker pattern.
var trustedLineRe = regexp.MustCompile(`^<!-- fullsend:review-findings-v2:[A-Za-z0-9+/]+={0,2} -->$`)

const trustedLine = "<!-- fullsend:review-findings-v2:eyJhIjoxfQ== -->"

// The review door's other two trusted leading lines (the diff-hash and
// head markers), and the anchored pattern that accepts any of the three,
// which the size-cap tests hand out as the caller's TrustedLeadingLine.
// They live here beside trustedLine/trustedLineRe so the marker
// vocabulary is defined once: a vocab change is one edit, not lockstep
// copies per test.
const hashLine = "<!-- fullsend:review-diff-hash:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef -->"

const headLine = "<!-- fullsend:review-head:0123456789abcdef0123456789abcdef01234567 -->"

var trustedLinesRe = regexp.MustCompile(`^(?:<!-- fullsend:review-findings-v2:[A-Za-z0-9+/]+={0,2} -->|<!-- fullsend:review-diff-hash:[0-9a-f]{64} -->|<!-- fullsend:review-head:[0-9a-fA-F]{40,64} -->)$`)

func TestNeutralizeBody_TrustedLeadingLine(t *testing.T) {
	cfg := Config{TrustedLeadingLine: trustedLineRe}
	escaped := "&lt;!-- fullsend:review-findings-v2:eyJhIjoxfQ== -->"

	tests := []struct {
		name string
		cfg  Config
		body string
		want string
	}{
		{
			name: "leading trusted line is kept and the rest escaped",
			cfg:  cfg,
			body: trustedLine + "\n\nText <!-- fullsend:agent-status:1 -->",
			want: trustedLine + "\n\nText &lt;!-- fullsend:agent-status:1 -->",
		},
		{
			name: "trusted line alone",
			cfg:  cfg,
			body: trustedLine,
			want: trustedLine,
		},
		{
			name: "duplicate after the leading line is escaped",
			cfg:  cfg,
			body: trustedLine + "\n" + trustedLine,
			want: trustedLine + "\n" + escaped,
		},
		{
			name: "trusted line mid-body is escaped",
			cfg:  cfg,
			body: "Text\n" + trustedLine,
			want: "Text\n" + escaped,
		},
		{
			name: "leading line with bad payload is escaped",
			cfg:  cfg,
			body: "<!-- fullsend:review-findings-v2:abc --> <!-- fullsend:x -->\nText",
			want: "&lt;!-- fullsend:review-findings-v2:abc --> &lt;!-- fullsend:x -->\nText",
		},
		{
			name: "leading line with trailing CR is escaped",
			cfg:  cfg,
			body: trustedLine + "\r\nText",
			want: escaped + "\r\nText",
		},
		{
			name: "no trusted pattern escapes everything",
			cfg:  Config{},
			body: trustedLine + "\nText",
			want: escaped + "\nText",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, neutralizeBody(tt.body, tt.cfg))
		})
	}
}

func TestNeutralizeBody_TrustedLeadingLines(t *testing.T) {
	second := "<!-- fullsend:review-diff-hash:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef -->"
	cfg := Config{TrustedLeadingLine: regexp.MustCompile(`^(?:<!-- fullsend:review-findings-v2:[A-Za-z0-9+/]+={0,2} -->|<!-- fullsend:review-diff-hash:[0-9a-f]{64} -->)$`), MaxTrustedLeadingLines: 2}
	body := trustedLine + "\n" + second + "\n\nReview <!-- fullsend:agent-status:1 -->"

	assert.Equal(t, trustedLine+"\n"+second+"\n\nReview &lt;!-- fullsend:agent-status:1 -->", neutralizeBody(body, cfg))
}

// A trusted leading line stays live in every posted comment; nothing is
// folded into history, so no earlier copy is ever re-escaped.
func TestPost_TrustedLeadingLine_AcrossRuns(t *testing.T) {
	client := forge.NewFakeClient()
	client.AuthenticatedUser = "bot"
	printer := ui.New(io.Discard)
	cfg := Config{Marker: "<!-- fullsend:review-agent -->", TrustedLeadingLine: trustedLineRe}
	body := trustedLine + "\n\nReview <!-- fullsend:triage-agent -->"

	for i := 1; i <= 3; i++ {
		_, err := Post(context.Background(), client, "o", "r", 1, body, cfg, printer)
		require.NoError(t, err)

		comments := client.IssueComments["o/r/1"]
		require.Len(t, comments, i)
		got := comments[i-1].Body

		assert.True(t, strings.HasPrefix(got, cfg.Marker+"\n"+trustedLine+"\n\nReview &lt;!-- fullsend:triage-agent -->"),
			"run %d: trusted line follows the runner marker unescaped", i)
		assert.Len(t, liveMarkerRe.FindAllString(got, -1), 2, "run %d: only the runner marker and trusted line are live", i)
		assert.Zero(t, strings.Count(got, "&lt;!-- fullsend:review-findings-v2:"),
			"run %d: the trusted line is never escaped", i)
	}
}

// The review body keeps the plain review marker byte-for-byte beside the
// run marker (#9335): every exact-match reader outside this repo — the
// fix agent's review lookup, the review evals, autonomy-analysis,
// GitLab .fullsend repos scaffolded before the run-scoped marker —
// keeps working, and the run marker carries the run affinity the
// completion's claim reads.
func TestPrepareBodyKeepsPlainMarkerBesideRunIDMarker(t *testing.T) {
	cfg := Config{
		Marker:      "<!-- fullsend:review-agent -->",
		RunIDMarker: "<!-- fullsend:review-run:9876543210 -->",
	}
	body, err := prepareBody("Review findings", cfg)
	require.NoError(t, err)
	assert.Equal(t,
		"<!-- fullsend:review-agent -->\n<!-- fullsend:review-run:9876543210 -->\nReview findings",
		body, "the plain marker stays byte-for-byte on line 1 and the run marker on line 2")

	// The agent body's own marker syntax stays escaped below both runner
	// markers, exactly as with no run marker.
	body, err = prepareBody("quoted &lt;!-- fullsend:review-agent -->", cfg)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(body, cfg.Marker+"\n"+cfg.RunIDMarker+"\nquoted"),
		"the run marker shifts nothing below it")

	// Without a run marker (outside CI) the body is exactly as before.
	plain, err := prepareBody("Review findings", Config{Marker: cfg.Marker})
	require.NoError(t, err)
	assert.Equal(t, "<!-- fullsend:review-agent -->\nReview findings", plain)

	// The trusted-line guard accounts for the run marker: a cap that
	// would cut the trusted line still refuses.
	trusted := "<!-- fullsend:review-findings-v2:abc -->"
	tcfg := Config{
		Marker:                 cfg.Marker,
		RunIDMarker:            cfg.RunIDMarker,
		TrustedLeadingLine:     regexp.MustCompile(`^<!-- fullsend:review-findings-v2:[a-z0-9]+ -->$`),
		MaxTrustedLeadingLines: 1,
		MaxSize:                len(cfg.Marker) + 1 + len(cfg.RunIDMarker) + 1 + len(trusted),
	}
	_, err = prepareBody(trusted+"\nReview findings", tcfg)
	require.Error(t, err, "the cap has no room for the trusted line after both runner markers")
}

// The plain-marker-beside-run-marker shape is every built-in agent's,
// not only the review body's (#9335, #10277): the posting doors keep
// the agent's plain result marker byte-for-byte on line 1 and write the
// run-scoped form of its run base (tracker.RunMarkerBase) on line 2, so
// exact-match readers outside this repo keep working on every agent's
// result while the run marker carries the run affinity.
func TestPrepareBodyKeepsPlainMarkerBesideRunIDMarkerEveryBuiltInAgent(t *testing.T) {
	cases := []struct {
		name   string
		marker string
	}{
		{"review", "<!-- fullsend:review-agent -->"},
		{"triage", "<!-- fullsend:triage-agent -->"},
		{"prioritize", "<!-- fullsend:prioritize-agent -->"},
		{"risk assessment", "<!-- fullsend:risk-assessment -->"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				Marker:      tc.marker,
				RunIDMarker: tracker.RunScopedMarker(tracker.RunMarkerBase(tc.marker), "run-1"),
			}
			body, err := prepareBody("Agent result", cfg)
			require.NoError(t, err)
			assert.Equal(t, tc.marker+"\n"+cfg.RunIDMarker+"\nAgent result", body,
				"the plain marker stays byte-for-byte on line 1 and the run marker on line 2")
		})
	}
}
