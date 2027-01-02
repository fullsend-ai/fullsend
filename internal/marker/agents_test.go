package marker

import (
	"strings"
	"testing"
)

// TestResultMarkers pins the registry's shape, which the CLI layer
// reads for its preferred-result-marker lookup and its superseded-
// result folding: every row is a well-formed fullsend marker built from
// the grammar, exactly one merge-target row exists per built-in agent,
// and every merge target carries a run marker base, so the run's claim
// on it can be run-affine (#9335).
func TestResultMarkers(t *testing.T) {
	mergeTargets := map[string]string{}
	for _, r := range ResultMarkers {
		if !strings.HasPrefix(r.Marker, Opener) || !strings.HasSuffix(r.Marker, Closer) {
			t.Errorf("%s: %q is not a fullsend marker built from the grammar", r.Agent, r.Marker)
		}
		if r.MergeTarget {
			if _, dup := mergeTargets[r.Agent]; dup {
				t.Errorf("%s: two merge-target rows in the registry (%q, %q)", r.Agent, mergeTargets[r.Agent], r.Marker)
			}
			mergeTargets[r.Agent] = r.Marker
			if base := RunMarkerBase(r.Marker); base == "" {
				t.Errorf("%q: a merge-target marker has no run marker base", r.Marker)
			}
		}
	}
	for agent, m := range mergeTargets {
		if got := AgentResultMarker(agent); got != m {
			t.Errorf("AgentResultMarker(%q) = %q, want the registry's merge-target row %q", agent, got, m)
		}
	}
}

// TestAgentResultMarker pins the agent-to-result-marker mapping the
// status notifier's preferred-marker wiring routes through: every
// built-in agent whose post step posts a marked result maps to that
// marker, and anything else maps to the empty string that keeps the
// first-result rule. A typo in the registry would pass every
// run-affinity test (they set markers directly) while dropping that
// agent's run-affine claim in production.
func TestAgentResultMarker(t *testing.T) {
	tests := []struct {
		agent string
		want  string
	}{
		{"review", "<!-- fullsend:review-agent -->"},
		{"triage", "<!-- fullsend:triage-agent -->"},
		{"prioritize", "<!-- fullsend:prioritize-agent -->"},
		{"my-agent", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := AgentResultMarker(tt.agent); got != tt.want {
			t.Errorf("AgentResultMarker(%q) = %q, want %q", tt.agent, got, tt.want)
		}
	}
}

// TestSupersedes pins the folding set the posting doors read: every
// marker in the registry supersedes its earlier copies (#9957), and a
// marker the registry does not carry — a custom agent's marker, the
// review notice — never folds anything.
func TestSupersedes(t *testing.T) {
	superseding := []string{
		"<!-- fullsend:review-agent -->",
		"<!-- fullsend:review-skip -->",
		"<!-- fullsend:risk-assessment -->",
		"<!-- fullsend:triage-agent -->",
		"<!-- fullsend:prioritize-agent -->",
	}
	for _, m := range superseding {
		if !Supersedes(m) {
			t.Errorf("Supersedes(%q) = false, want true", m)
		}
	}
	visible := []string{
		"<!-- fullsend:custom-agent -->",
		"<!-- fullsend:review-notice -->",
		"<!-- test:agent -->",
		"",
	}
	for _, m := range visible {
		if Supersedes(m) {
			t.Errorf("Supersedes(%q) = true, want false: a marker the registry does not carry never folds", m)
		}
	}
}
