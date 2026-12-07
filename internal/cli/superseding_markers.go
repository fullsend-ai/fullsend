package cli

// supersedingResultMarkers are the agent result markers whose newest
// comment replaces the earlier ones on the thread. When a comment with one
// of them is posted, the poster's earlier comments with the same marker are
// minimized as outdated (#9957). The review result and review-skip note
// are posted by post-review and review-dedup; triage, prioritize and the
// risk assessment are posted by the agents' post scripts through
// post-comment or issues post-comment. Other markers (notices, custom
// agents) are left visible.
var supersedingResultMarkers = map[string]bool{
	reviewMarker:                         true,
	reviewSkipMarker:                     true,
	"<!-- fullsend:risk-assessment -->":  true,
	"<!-- fullsend:triage-agent -->":     true,
	"<!-- fullsend:prioritize-agent -->": true,
}
