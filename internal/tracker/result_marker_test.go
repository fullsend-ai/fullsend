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

// isRunScopedMarkerForm accepts any run ID's scoped form of the base
// marker — and nothing else: Jira stores the marker a posting door chose
// verbatim, so a lookup by the base marker must still find a scoped copy
// (#10277).
func TestIsRunScopedMarkerForm(t *testing.T) {
	const base = "<!-- fullsend:review-agent -->"
	cases := []struct {
		candidate string
		want      bool
	}{
		{"<!-- fullsend:review-agent:123 -->", true},
		{"<!-- fullsend:review-agent:run-42 -->", true},
		{base, false},
		{"<!-- fullsend:review-agent:weird id -->", false},
		{"<!-- fullsend:review-agent: -->", false},
		{"<!-- fullsend:review-skip -->", false},
		{"<!-- fullsend:review-agent-extras:123 -->", false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, isRunScopedMarkerForm(tc.candidate, base), "candidate %q", tc.candidate)
	}
}
