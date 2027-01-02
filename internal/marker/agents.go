package marker

// ResultMarker registers one marked result a built-in agent's run posts
// through the runner's posting doors: which agent posts it, the marker
// itself, and whether the marker is the agent's own result.
type ResultMarker struct {
	// Agent is the name of the built-in agent whose run posts the
	// marker — the runner's agentName for the review, triage and
	// prioritize jobs.
	Agent string
	// Marker is the marker text, assembled from Opener and Closer so it
	// cannot drift from the grammar.
	Marker string
	// MergeTarget reports whether the marker is the agent's own result:
	// of the comments a run posts, only the one carrying it is the run's
	// merge target, which the runner sets as the status notifier's
	// preferred result marker (#9335). The extra marked comments the
	// same run posts — the review run's risk assessment and
	// unchanged-diff skip note — report false: they are never merge
	// targets.
	MergeTarget bool
}

// ReviewAgentStem is the review result marker without its closing
// " -->", opening with the grammar's opener so the review marker cannot
// drift from the rest of the family. A comment carries the review
// marker when its body matches the family pattern anchored at the
// marker's own closer: the plain marker the review door posts now, and
// any run's scoped form (#10277) — neither of which contains the other.
// The anchored match rejects a stem-extending marker
// (review-agent-extras), which the bare stem would select.
const ReviewAgentStem = Opener + "review-agent"

// ReviewAgent is the review agent's result marker — the review run's
// merge target — assembled from the grammar's closer so its delimiters
// cannot drift from the family it belongs to.
const ReviewAgent = ReviewAgentStem + Closer

// ReviewSkip marks the review run's unchanged-diff skip note. It is
// deliberately distinct from ReviewAgent: the prior-review fetchers
// (pre-fetch-prior-review.sh and the GitLab run-agent-job.sh) select
// the newest comment carrying ReviewAgent as the previous review, so a
// skip note posted with the review marker would be read as the prior
// review and hide the real review content the next re-review needs.
const ReviewSkip = Opener + "review-skip" + Closer

// RiskAssessment marks the review run's risk assessment comment, which
// the review agent's post script posts through the post-comment doors.
const RiskAssessment = Opener + "risk-assessment" + Closer

// ResultMarkers is the registry of the marked results the built-in
// agents' runs post through the runner's posting doors: the one place
// that says which agents own which markers. The markers are fullsend's
// contract with the agents repo — the agents own the post scripts, and
// the runner learns what they post here — so adding the next built-in
// agent is one entry in this table and no change in the CLI layer that
// reads it (#9335): the runner's preferred-result-marker lookup
// (AgentResultMarker, run.go) and the posting doors' superseded-result
// folding (Supersedes, issues.go and postcomment.go). Every marker in
// the registry supersedes: a newer comment carrying one replaces the
// earlier ones on the thread (#9957). Custom agents choose their own
// --marker (or none), which the runner cannot know; their runs keep the
// first-result rule, and timeline analysis refuses the candidates a
// run-scoped marker form ties to another run.
var ResultMarkers = []ResultMarker{
	{Agent: "review", Marker: ReviewAgent, MergeTarget: true},
	{Agent: "review", Marker: ReviewSkip},
	{Agent: "review", Marker: RiskAssessment},
	{Agent: "triage", Marker: Opener + "triage-agent" + Closer, MergeTarget: true},
	{Agent: "prioritize", Marker: Opener + "prioritize-agent" + Closer, MergeTarget: true},
}

// AgentResultMarker returns the result marker the named built-in
// agent's run posts — the run's merge target — or "" for a name the
// registry carries no merge-target row for (a custom agent, whose
// --marker the runner cannot know).
func AgentResultMarker(agentName string) string {
	for _, r := range ResultMarkers {
		if r.Agent == agentName && r.MergeTarget {
			return r.Marker
		}
	}
	return ""
}

// Supersedes reports whether marker is one of the built-in agents'
// marked results: a newer comment carrying one replaces the earlier
// ones on the thread, which the posting doors minimize as outdated
// (#9957). A marker the registry does not carry — notices, custom
// agents — is left visible.
func Supersedes(marker string) bool {
	for _, r := range ResultMarkers {
		if r.Marker == marker {
			return true
		}
	}
	return false
}
