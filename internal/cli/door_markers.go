package cli

import "github.com/fullsend-ai/fullsend/internal/tracker"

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
