package cli

import "github.com/fullsend-ai/fullsend/internal/tracker"

// triageResultMarker and prioritizeResultMarker are the result markers
// the triage and prioritize agents' post scripts post through the
// issues post-comment door (the agents repo owns the scripts; the
// markers are fullsend's contract with them, so the runner names them
// here too — see agentResultMarker).
const (
	triageResultMarker     = "<!-- fullsend:triage-agent -->"
	prioritizeResultMarker = "<!-- fullsend:prioritize-agent -->"
)

// supersedingResultMarkers are the agent result markers whose newest
// comment replaces the earlier ones on the thread. When a comment with one
// of them is posted, the poster's earlier comments with the same marker are
// minimized as outdated (#9957). The review result and review-skip note
// are posted by post-review and review-dedup; triage, prioritize and the
// risk assessment are posted by the agents' post scripts through
// post-comment or issues post-comment. Other markers (notices, custom
// agents) are left visible.
var supersedingResultMarkers = map[string]bool{
	reviewMarker:                        true,
	reviewSkipMarker:                    true,
	"<!-- fullsend:risk-assessment -->": true,
	triageResultMarker:                  true,
	prioritizeResultMarker:              true,
}

// agentResultMarker maps the built-in agents to the result marker their
// post step posts, so the status notifier can set its preferred result
// marker for every agent whose marker fullsend names (#9335): of the
// comments such a run posts, only the one carrying its own marker is the
// run's merge target, and the claim on it is run-affine. Custom agents
// choose their own --marker (or none), which the runner cannot know;
// their runs keep the first-result rule, and timeline analysis refuses
// the candidates a run-scoped marker form ties to another run (see
// statuscomment.Notifier.claimsPreferredResultMarker and
// tracker.ForeignRunScope).
func agentResultMarker(agentName string) string {
	switch agentName {
	case "review":
		return reviewMarker
	case "triage":
		return triageResultMarker
	case "prioritize":
		return prioritizeResultMarker
	}
	return ""
}

// doorRunID returns the CI run ID a posting door scopes a result marker
// with: GITHUB_RUN_ID, then CI_PIPELINE_ID — the same sources the status
// notifier derives its run ID from, read in the same CI job, so the
// scoped marker on a result comment names the run whose completion
// merges into it (#9335). Empty outside CI: the door then posts the plain
// marker, which keeps the legacy positional rules for the run that posted
// it.
func doorRunID(getenv func(string) string) string {
	runID := getenv("GITHUB_RUN_ID")
	if runID == "" {
		runID = getenv("CI_PIPELINE_ID")
	}
	return runID
}

// scopedDoorMarker returns the run-scoped form of marker a posting door
// stores where one value is all it can write: the marker scoped with the
// CI run ID when one is set, the plain marker otherwise. That is the
// Jira comment entity property (#9335): the property lookups accept the
// plain base and every scoped form of it, and timeline analysis reads
// the scope as the claim's run affinity. The GitHub/GitLab body instead
// keeps the plain marker byte-for-byte with the run ID in a separate
// hidden marker beside it — see doorRunMarker, the review body's shape.
func scopedDoorMarker(marker string, getenv func(string) string) string {
	return tracker.RunScopedMarker(marker, doorRunID(getenv))
}

// doorRunMarker returns the separate hidden run marker a posting door
// writes beside a result marker in the body: the marker's run base
// (tracker.RunMarkerBase) scoped with the CI run ID —
// "<!-- fullsend:triage-agent -->" gets "<!-- fullsend:triage-run:<runID> -->"
// beside it, the shape the review body already has with
// "<!-- fullsend:review-run:<runID> -->" (#9335, #10277). The plain
// marker stays byte-for-byte on line 1, so every exact-match reader
// outside this repo keeps working, and the run marker's scope keeps the
// claim run-affine. It returns "" outside CI (the plain marker alone
// keeps the legacy positional rules) and for a marker with no run base.
func doorRunMarker(marker string, getenv func(string) string) string {
	runID := doorRunID(getenv)
	if runID == "" {
		return ""
	}
	return tracker.RunScopedMarker(tracker.RunMarkerBase(marker), runID)
}
