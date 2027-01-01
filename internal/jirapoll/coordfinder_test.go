package jirapoll

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

// TestRunSharedJira_RepoFinderStep covers the repo-finder step of a code
// request with no target (ADR 0186 items 2, 5, 6 and 7), and how it and
// the triage step take turns, each from a fresh issue history.
func TestRunSharedJira_RepoFinderStep(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	request := at(30 * time.Minute)
	registered := labelAdd("90", coordSelf, request.Add(time.Minute), ownCandidate)
	otherRegistered := labelAdd("91", coordSelf, request.Add(2*time.Minute), label(coordCandidate, otherRepo))
	ownLeadAt := func(id string, t time.Time) jira.ChangelogEntry { return labelAdd(id, coordSelf, t, ownLead) }
	finderStop := "fs:repo-finder:needs-human"

	tests := []struct {
		name        string
		request     time.Time // the code request; request when zero
		log         []jira.ChangelogEntry
		labels      []string // beyond the code request and the labels log adds
		holdFinder  bool     // the repo-finder step is open since the request
		holds       map[string]time.Time
		vis         map[string]Visibility
		wantRun     bool      // repo-finder is dispatched
		wantFinder  time.Time // the stored repo-finder hold; zero for none
		wantCode    bool      // the code request stays held
		wantHolds   map[string]time.Time
		wantAdd     []string
		wantRemove  []string
		wantComment bool
		wantLog     string
	}{
		{name: "a code request with no target opens the step and registers", request: at(5 * time.Minute),
			wantFinder: at(5 * time.Minute), wantCode: true, wantAdd: []string{"PROJ-1 " + ownCandidate}},
		{name: "registered, registration closed: takes the lead", log: []jira.ChangelogEntry{registered}, holdFinder: true,
			wantFinder: request, wantCode: true, wantAdd: []string{"PROJ-1 " + ownLead}},
		{name: "registers too late to lead", wantFinder: request, wantCode: true, wantAdd: []string{"PROJ-1 " + ownCandidate}},
		{name: "this repository leads: runs repo-finder", log: []jira.ChangelogEntry{registered, ownLeadAt("200", at(10*time.Minute))}, holdFinder: true,
			wantRun: true, wantFinder: request, wantCode: true, wantHolds: map[string]time.Time{runKey(agentRepoFinder): at(10 * time.Minute)}},
		{name: "this turn's run was dispatched", log: []jira.ChangelogEntry{registered, ownLeadAt("200", at(10*time.Minute))}, holdFinder: true,
			holds: map[string]time.Time{runKey(agentRepoFinder): at(10 * time.Minute)}, wantFinder: request, wantCode: true},
		{name: "too little lease left for repo-finder: waits", request: at(50 * time.Minute), log: []jira.ChangelogEntry{registered, ownLeadAt("200", at(30*time.Minute))}, holdFinder: true,
			wantFinder: at(50 * time.Minute), wantCode: true, wantLog: "does not cover a run of up to 50m0s"},
		{name: "a public repository does not lead beside a candidate of unknown visibility", log: []jira.ChangelogEntry{registered, otherRegistered}, holdFinder: true,
			wantFinder: request, wantCode: true},
		{name: "a public repository leads beside public candidates", log: []jira.ChangelogEntry{registered, otherRegistered}, holdFinder: true,
			vis: map[string]Visibility{selfRepo: VisibilityPublic, otherRepo: VisibilityPublic}, wantFinder: request, wantCode: true, wantAdd: []string{"PROJ-1 " + ownLead}},
		{name: "a private repository leads beside private candidates", log: []jira.ChangelogEntry{registered, otherRegistered}, holdFinder: true,
			vis: map[string]Visibility{selfRepo: VisibilityPrivate, otherRepo: VisibilityPrivate}, wantFinder: request, wantCode: true, wantAdd: []string{"PROJ-1 " + ownLead}},
		{name: "no eligible lead within one lease stops it", request: at(2 * time.Hour),
			log:        []jira.ChangelogEntry{labelAdd("90", coordSelf, at(119*time.Minute), ownCandidate), labelAdd("91", coordSelf, at(118*time.Minute), label(coordCandidate, otherRepo))},
			holdFinder: true, wantFinder: at(2 * time.Hour), wantCode: true, wantAdd: []string{"PROJ-1 " + finderStop}, wantComment: true, wantLog: "no eligible repository took the lead within one lease"},
		{name: "the lead released: the step is done and code still waits", request: at(2 * time.Hour),
			log: []jira.ChangelogEntry{labelAdd("90", coordSelf, at(119*time.Minute), ownCandidate), ownLeadAt("200", at(90*time.Minute)),
				labelRemove("201", coordSelf, at(60*time.Minute), ownLead)},
			holdFinder: true, wantCode: true},
		{name: "needs-human stops the step", log: []jira.ChangelogEntry{registered, labelAdd("200", coordPerson, at(5*time.Minute), finderStop)}, holdFinder: true,
			wantCode: true},
		{name: "a target forced by a person ends the step", log: []jira.ChangelogEntry{registered, labelAdd("200", coordPerson, at(5*time.Minute), label(coordForceTarget, otherRepo))}, holdFinder: true,
			wantRemove: []string{"PROJ-1 " + ownCandidate}},
		{name: "a code request after a finished step opens a new step", request: at(2 * time.Hour),
			log: []jira.ChangelogEntry{labelAdd("90", coordSelf, at(119*time.Minute), ownCandidate), labelAdd("200", coordPerson, at(90*time.Minute), finderStop),
				labelRemove("201", coordPerson, at(80*time.Minute), codeRequest), labelAdd("202", coordPerson, at(30*time.Second), codeRequest)},
			labels: []string{finderStop}, holdFinder: true, wantFinder: at(30 * time.Second), wantCode: true},
		{name: "the triage step is open: the code request waits",
			log:   []jira.ChangelogEntry{labelAdd("80", coordPerson, at(40*time.Minute), triageRequest), registered},
			holds: map[string]time.Time{agentTriage: at(40 * time.Minute)}, wantCode: true,
			wantHolds: map[string]time.Time{agentTriage: at(40 * time.Minute)}, wantAdd: []string{"PROJ-1 " + ownLead},
			wantLog: "a code request with no target waits for the open triage step"},
		{name: "repo-finder starts when the triage step ends",
			log: []jira.ChangelogEntry{labelAdd("80", coordPerson, at(40*time.Minute), triageRequest), registered,
				labelAdd("200", coordPerson, at(5*time.Minute), "fs:triage:needs-human")},
			labels: []string{"fs:triage:needs-human"}, holds: map[string]time.Time{agentTriage: at(40 * time.Minute)},
			wantFinder: at(5 * time.Minute), wantCode: true},
		{name: "a triage request waits for the open repo-finder step",
			log: []jira.ChangelogEntry{registered, labelAdd("200", coordPerson, at(30*time.Second), triageRequest)}, holdFinder: true,
			wantFinder: request, wantCode: true, wantHolds: map[string]time.Time{agentTriage: at(30 * time.Second)}, wantAdd: []string{"PROJ-1 " + ownLead},
			wantLog: "a triage request waits for the open repo-finder step"},
		{name: "the waiting triage step starts when repo-finder ends",
			log: []jira.ChangelogEntry{registered, labelAdd("200", coordPerson, at(20*time.Minute), triageRequest),
				labelAdd("201", coordPerson, at(5*time.Minute), finderStop)},
			labels: []string{finderStop}, holdFinder: true, holds: map[string]time.Time{agentTriage: at(20 * time.Minute)}, wantCode: true,
			wantHolds: map[string]time.Time{agentTriage: at(20 * time.Minute), startKey(agentTriage): at(5 * time.Minute)}},
		{name: "a triage step that waited runs from its start",
			log: []jira.ChangelogEntry{labelAdd("80", coordPerson, at(2*time.Hour), triageRequest), registered,
				ownLeadAt("200", at(100*time.Minute)), labelRemove("201", coordSelf, at(90*time.Minute), ownLead)},
			holds: map[string]time.Time{agentTriage: at(2 * time.Hour), startKey(agentTriage): request}, wantCode: true,
			wantHolds: map[string]time.Time{agentTriage: at(2 * time.Hour), startKey(agentTriage): request}, wantAdd: []string{"PROJ-1 " + ownLead}},
		{name: "a triage request after repo-finder stopped needs no start",
			log:    []jira.ChangelogEntry{registered, labelAdd("200", coordPerson, at(5*time.Minute), finderStop), labelAdd("201", coordPerson, at(30*time.Second), triageRequest)},
			labels: []string{finderStop}, holdFinder: true, wantCode: true,
			wantHolds: map[string]time.Time{agentTriage: at(30 * time.Second), startKey(agentTriage): {}}},
		{name: "a triage step that waited ends and drops its start",
			log: []jira.ChangelogEntry{labelAdd("80", coordPerson, at(2*time.Hour), triageRequest), registered,
				labelAdd("200", coordPerson, at(5*time.Minute), "fs:triage:needs-human")},
			labels: []string{"fs:triage:needs-human"}, holds: map[string]time.Time{agentTriage: at(2 * time.Hour), startKey(agentTriage): request},
			wantFinder: at(5 * time.Minute), wantCode: true, wantHolds: map[string]time.Time{agentTriage: {}, startKey(agentTriage): {}}},
		{name: "a stale own lead is removed once and replaced", request: at(3 * time.Hour),
			log:        []jira.ChangelogEntry{labelAdd("90", coordSelf, at(179*time.Minute), ownCandidate), ownLeadAt("200", at(2*time.Hour))},
			holdFinder: true, wantFinder: at(3 * time.Hour), wantCode: true,
			wantAdd: []string{"PROJ-1 " + ownLead, "PROJ-1 retry:1"}, wantRemove: []string{"PROJ-1 " + ownLead}},
		{name: "targets set after a release: the waiting triage step starts at the release", request: at(2 * time.Hour),
			log: []jira.ChangelogEntry{labelAdd("90", coordSelf, at(119*time.Minute), ownCandidate), labelAdd("91", coordPerson, at(110*time.Minute), triageRequest),
				ownLeadAt("200", at(90*time.Minute)), labelAdd("201", coordSelf, at(61*time.Minute), label(coordTarget, otherRepo)),
				labelRemove("202", coordSelf, at(60*time.Minute), ownLead)},
			holdFinder: true, holds: map[string]time.Time{agentTriage: at(110 * time.Minute)},
			wantHolds: map[string]time.Time{agentTriage: at(110 * time.Minute), startKey(agentTriage): at(60 * time.Minute)}},
		{name: "a target forced after a failed turn: the waiting triage step starts when it ended", request: at(3 * time.Hour),
			log: []jira.ChangelogEntry{labelAdd("90", coordSelf, at(179*time.Minute), ownCandidate), labelAdd("91", coordPerson, at(175*time.Minute), triageRequest),
				ownLeadAt("200", at(160*time.Minute)), labelAdd("201", coordPerson, at(5*time.Minute), label(coordForceTarget, otherRepo))},
			holdFinder: true, holds: map[string]time.Time{agentTriage: at(175 * time.Minute)}, wantRemove: []string{"PROJ-1 " + ownLead},
			wantHolds: map[string]time.Time{agentTriage: at(175 * time.Minute), startKey(agentTriage): at(85 * time.Minute)}},
		{name: "a target forced while this repository leads with no run: it releases the lease",
			log:        []jira.ChangelogEntry{registered, ownLeadAt("200", at(10*time.Minute)), labelAdd("201", coordPerson, at(5*time.Minute), label(coordForceTarget, otherRepo))},
			holdFinder: true, wantFinder: request, wantRemove: []string{"PROJ-1 " + ownLead}},
		{name: "a target forced while this repository's run is under way: the step stays open",
			log:        []jira.ChangelogEntry{registered, ownLeadAt("200", at(10*time.Minute)), labelAdd("201", coordPerson, at(5*time.Minute), label(coordForceTarget, otherRepo))},
			holdFinder: true, holds: map[string]time.Time{runKey(agentRepoFinder): at(10 * time.Minute)}, wantFinder: request},
		{name: "a target forced while another repository leads: the step stays open",
			log: []jira.ChangelogEntry{registered, labelAdd("200", coordSelf, at(10*time.Minute), label(coordLead, otherRepo)),
				labelAdd("201", coordPerson, at(5*time.Minute), label(coordForceTarget, otherRepo))},
			holdFinder: true, wantFinder: request},
		{name: "a target forced while another repository leads: a stale own lead goes", request: at(3 * time.Hour),
			log: []jira.ChangelogEntry{labelAdd("90", coordSelf, at(179*time.Minute), ownCandidate), ownLeadAt("200", at(160*time.Minute)),
				labelAdd("201", coordSelf, at(10*time.Minute), label(coordLead, otherRepo)), labelAdd("202", coordPerson, at(5*time.Minute), label(coordForceTarget, otherRepo))},
			holdFinder: true, wantFinder: at(3 * time.Hour), wantRemove: []string{"PROJ-1 " + ownLead}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			req := tt.request
			if req.IsZero() {
				req = request
			}
			entries := append([]jira.ChangelogEntry{labelAdd("100", coordPerson, req, codeRequest)}, tt.log...)
			labels := []string{codeRequest}
			for _, e := range tt.log {
				if l := e.Items[0].ToString; l != "" && !slices.Contains(labels, l) && !strings.HasPrefix(l, "fs:") {
					labels = append(labels, l)
				}
				if l := e.Items[0].FromString; l != "" && l != codeRequest {
					labels = slices.DeleteFunc(labels, func(x string) bool { return x == l })
				}
			}
			labels = append(labels, tt.labels...)
			r := newTargetRun(t, true, labels, entries...)
			if tt.vis != nil {
				r.p.opts.RepoVisibility = newVisibilities(tt.vis).read
			}
			setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
			setCodeHold(r.mc, "PROJ-1", req)
			if tt.holdFinder {
				setHold(r.mc, "PROJ-1", agentRepoFinder, req)
			}
			for k, v := range tt.holds {
				setHold(r.mc, "PROJ-1", k, v)
			}
			r.run(t)

			var ran []DispatchRecord
			for _, d := range r.p.dispatches {
				if d.Agent == agentRepoFinder {
					ran = append(ran, d)
				}
			}
			if got := len(ran) == 1; got != tt.wantRun || len(ran) > 1 {
				t.Errorf("repo-finder dispatched %d times, want a run %v; dispatched %v; log:\n%s", len(ran), tt.wantRun, dispatchedAgents(r.p), logs.String())
			}
			if len(ran) == 1 && (ran[0].Role != repoFinderRole || ran[0].RunMinutes != repoFinderRunMinutes) {
				t.Errorf("repo-finder run = role %q, %d minutes; want role %q, %d minutes", ran[0].Role, ran[0].RunMinutes, repoFinderRole, repoFinderRunMinutes)
			}
			if slices.Contains(dispatchedAgents(r.p), agentCode) {
				t.Errorf("dispatched code with no target here: %v", dispatchedAgents(r.p))
			}
			holds := storedHolds(t, r.mc, "PROJ-1")
			if got, want := holds[agentRepoFinder], formatHold(tt.wantFinder); got != want {
				t.Errorf("repo-finder hold = %q, want %q", got, want)
			}
			if got := holds[agentCode] != ""; got != tt.wantCode {
				t.Errorf("code held = %v, want %v", got, tt.wantCode)
			}
			for k, v := range tt.wantHolds {
				if got, want := holds[k], formatHold(v); got != want {
					t.Errorf("hold %s = %q, want %q", k, got, want)
				}
			}
			if !slices.Equal(r.mc.addedLabels, tt.wantAdd) {
				t.Errorf("added %v, want %v", r.mc.addedLabels, tt.wantAdd)
			}
			if !slices.Equal(r.mc.removedLabels, tt.wantRemove) {
				t.Errorf("removed %v, want %v", r.mc.removedLabels, tt.wantRemove)
			}
			if got := len(r.mc.postedComments) == 1; got != tt.wantComment {
				t.Errorf("posted %d comments, want a comment %v", len(r.mc.postedComments), tt.wantComment)
			}
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log lacks %q:\n%s", tt.wantLog, logs.String())
			}
		})
	}
}

func TestServedRequest(t *testing.T) {
	now := time.Now()
	rec := func(d time.Duration) issueRecord { return issueRecord{at: now.Add(d)} }
	asked := []issueRecord{rec(-time.Hour), rec(-30 * time.Minute), rec(-time.Minute)}
	tests := []struct {
		name  string
		start time.Time
		want  time.Time
	}{
		{name: "the request the step started at", start: now.Add(-30 * time.Minute), want: now.Add(-30 * time.Minute)},
		{name: "the last request before a later start", start: now.Add(-10 * time.Minute), want: now.Add(-30 * time.Minute)},
		{name: "the first, for a start before every request", start: now.Add(-2 * time.Hour), want: now.Add(-time.Hour)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := servedRequest(asked, tt.start)
			if !ok || !got.at.Equal(tt.want) {
				t.Errorf("servedRequest = %v, %v; want %v", got.at, ok, tt.want)
			}
		})
	}
	if _, ok := servedRequest(nil, now); ok {
		t.Error("servedRequest(nil) reported a request")
	}
}

// A lead whose request the cycle could not read again dispatches nothing
// and records no run, so a later cycle that reads it runs it.
func TestDriveStep_LeadingWithoutRequest(t *testing.T) {
	logs := captureLog(t)
	now := time.Now()
	p := &Poller{selfRepoID: selfRepo}
	pc := &pendingCheckpoint{holds: requestHolds{}}
	v := stepView{state: stepLeading, leader: leadTurn{repo: selfRepo, addedAt: now.Add(-time.Minute)}}
	if got := p.driveStep(context.Background(), pc, jira.Issue{Key: "PROJ-1"}, &coordState{}, agentRepoFinder, now.Add(-time.Hour), v, nil, now); got != nil {
		t.Errorf("driveStep dispatched %v", got)
	}
	if _, ok := pc.holds[runKey(agentRepoFinder)]; ok {
		t.Error("driveStep recorded a run it did not dispatch")
	}
	if want := "its request of"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs.String())
	}
}

// A repo-finder step still open at the end of the backfill window stops
// for a person, and its code request is dropped.
func TestRunSharedJira_ExpiredRepoFinderHoldStops(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	old := now.Add(-30 * time.Hour)
	r := newTargetRun(t, true, []string{codeRequest, ownCandidate},
		labelAdd("90", coordSelf, old.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, old, codeRequest))
	r.p.opts.FirstPollBackfillWindow = 24 * time.Hour
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setCodeHold(r.mc, "PROJ-1", old)
	setHold(r.mc, "PROJ-1", agentRepoFinder, old)
	r.run(t)
	if !slices.Contains(r.mc.addedLabels, "PROJ-1 fs:repo-finder:needs-human") || len(r.mc.postedComments) != 1 {
		t.Errorf("added %v, posted %d comments; want needs-human with a comment", r.mc.addedLabels, len(r.mc.postedComments))
	}
	if holds := storedHolds(t, r.mc, "PROJ-1"); len(holds) != 0 {
		t.Errorf("holds = %v, want the expired step and request dropped", holds)
	}
	if want := []string{"PROJ-1 " + ownCandidate}; !slices.Equal(r.mc.removedLabels, want) {
		t.Errorf("removed %v, want %v", r.mc.removedLabels, want)
	}
}

// A lead turn whose repo-finder run the per-issue cap dropped records no
// run, so the next cycle dispatches it.
func TestRunSharedJira_CapDroppedRepoFinderRunIsNotRecorded(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-40 * time.Minute)
	r := newTargetRun(t, true, []string{codeRequest, ownCandidate, ownLead},
		labelAdd("90", coordSelf, request.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, request, codeRequest),
		labelAdd("200", coordSelf, now.Add(-10*time.Minute), ownLead))
	setCodeHold(r.mc, "PROJ-1", request)
	setHold(r.mc, "PROJ-1", agentRepoFinder, request)
	r.p.matcher = hugeCodeMatcher{}
	r.run(t)
	if len(r.p.dispatches) != 0 {
		t.Fatalf("dispatched %v; want the oversized record dropped", dispatchedAgents(r.p))
	}
	holds := storedHolds(t, r.mc, "PROJ-1")
	if _, ok := holds[runKey(agentRepoFinder)]; ok || holds[agentRepoFinder] != formatHold(request) {
		t.Errorf("holds = %v, want the step held and no run recorded", holds)
	}
}

// Only triage and code holds are requests the changelog replays; the
// other keys hold times no request was made at.
func TestIsRequestKey(t *testing.T) {
	for _, key := range holdKeys {
		want := key == agentTriage || key == agentCode
		if got := isRequestKey(key); got != want {
			t.Errorf("isRequestKey(%q) = %v, want %v", key, got, want)
		}
	}
}

// An invalid repository field blocks target:, so the repo-finder step ends
// and its code request waits for a person.
func TestRunSharedJira_InvalidFieldEndsRepoFinderStep(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-30 * time.Minute)
	r := newTargetRun(t, true, []string{codeRequest, ownCandidate},
		labelAdd("90", coordSelf, request.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, request, codeRequest))
	r.p.opts.RepositoryURLField = repoField
	r.mc.fieldValues = map[string]map[string]json.RawMessage{"PROJ-1": {repoField: json.RawMessage(`"not a url"`)}}
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setCodeHold(r.mc, "PROJ-1", request)
	setHold(r.mc, "PROJ-1", agentRepoFinder, request)
	r.run(t)
	holds := storedHolds(t, r.mc, "PROJ-1")
	if _, ok := holds[agentRepoFinder]; ok || holds[agentCode] != formatHold(request) {
		t.Errorf("holds = %v, want the step ended and the code request held", holds)
	}
	if len(r.mc.addedLabels) != 0 || len(r.p.dispatches) != 0 {
		t.Errorf("added %v, dispatched %v; want no lead taken and no run", r.mc.addedLabels, dispatchedAgents(r.p))
	}
}

// An expired repo-finder step ends when its hold expired, so a triage step
// that waited starts at the same moment in every candidate.
func TestRunSharedJira_ExpiredRepoFinderStartsTriageAtExpiry(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	old := now.Add(-30 * time.Hour)
	triageAt := now.Add(-29 * time.Hour)
	r := newTargetRun(t, true, []string{codeRequest, triageRequest, ownCandidate},
		labelAdd("90", coordSelf, old.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, old, codeRequest),
		labelAdd("101", coordPerson, triageAt, triageRequest),
		labelAdd("200", coordSelf, now.Add(-20*time.Hour), ownLead),
		labelRemove("201", coordSelf, now.Add(-19*time.Hour), ownLead))
	r.p.opts.FirstPollBackfillWindow = 48 * time.Hour
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setCodeHold(r.mc, "PROJ-1", old)
	setHold(r.mc, "PROJ-1", agentTriage, triageAt)
	finderStart := now.Add(-50 * time.Hour)
	setHold(r.mc, "PROJ-1", agentRepoFinder, finderStart)
	r.run(t)
	holds := storedHolds(t, r.mc, "PROJ-1")
	if got, want := holds[startKey(agentTriage)], formatHold(finderStart.Add(48*time.Hour)); got != want {
		t.Errorf("triage:start = %q, want the repo-finder hold's expiry %q; holds %v", got, want, holds)
	}
	if !slices.Contains(r.mc.addedLabels, "PROJ-1 fs:repo-finder:needs-human") {
		t.Errorf("added %v, want the expired step stopped", r.mc.addedLabels)
	}
	// Gated from its start, triage does not count repo-finder's released
	// turn as its own: it stays open and takes the lead.
	if holds[agentTriage] != formatHold(triageAt) || !slices.Contains(r.mc.addedLabels, "PROJ-1 "+ownLead) {
		t.Errorf("holds %v, added %v; want triage held and its lead taken", holds, r.mc.addedLabels)
	}
}

// Turning shared_jira on keeps a repository's checkpoint: a request it
// already handled before the switch is not replayed, and it registers for
// nothing; a request after the checkpoint is handled under the shared
// rules (ADR 0186, "Migration").
func TestRunSharedJira_EnablingKeepsTheCheckpoint(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	handled := now.Add(-50 * time.Minute)
	r := newTargetRun(t, false, []string{triageRequest}, labelAdd("100", coordPerson, handled, triageRequest))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Hour))
	r.run(t)
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"triage"}) {
		t.Fatalf("before the switch: dispatched %v, want triage", got)
	}
	checkpoint := storedLastCheckAt(t, r.mc, "PROJ-1")

	r.p.opts.SharedJira = true
	r.run(t)
	if len(r.p.dispatches) != 0 || len(r.mc.addedLabels) != 0 {
		t.Errorf("after the switch: dispatched %v, added %v; want the handled request left alone", dispatchedAgents(r.p), r.mc.addedLabels)
	}
	if got := storedLastCheckAt(t, r.mc, "PROJ-1"); got.Before(checkpoint) {
		t.Errorf("lastCheck = %v, want it kept at or after %v", got, checkpoint)
	}

	// Twenty minutes pass, and a person asks for triage again.
	shiftEntries(r.mc, "PROJ-1", -20*time.Minute)
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", storedLastCheckAt(t, r.mc, "PROJ-1").Add(-20*time.Minute))
	r.mc.changelog["PROJ-1"] = append(r.mc.changelog["PROJ-1"],
		labelRemove("101", coordPerson, now.Add(-3*time.Minute), triageRequest),
		labelAdd("102", coordPerson, now.Add(-2*time.Minute), triageRequest))
	r.run(t)
	if len(r.p.dispatches) != 0 || !slices.Equal(r.mc.addedLabels, []string{"PROJ-1 " + ownCandidate}) {
		t.Errorf("a new request: dispatched %v, added %v; want it registered, not triaged", dispatchedAgents(r.p), r.mc.addedLabels)
	}
}

// Steps open in the order of their requests (ADR 0186 item 2). A code
// request with no target that came before a triage request opens the
// repo-finder step first, whether this repository polled between the two
// requests or saw both in one cycle, so every candidate leads the same
// step; a triage request made at the same moment goes first.
func TestRunSharedJira_StepsOpenInRequestOrder(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-40 * time.Minute)
	for _, tt := range []struct {
		name     string
		between  bool          // this repository polled between the two requests
		triageAt time.Duration // after the code request
		want     string
	}{
		{name: "polled between the requests", between: true, triageAt: 5 * time.Minute, want: agentRepoFinder},
		{name: "both in one cycle", triageAt: 5 * time.Minute, want: agentRepoFinder},
		{name: "made at the same moment", want: agentTriage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newTargetRun(t, true, []string{codeRequest, ownCandidate, triageRequest, ownLead},
				labelAdd("1", coordPerson, request, codeRequest),
				labelAdd("2", coordSelf, request.Add(time.Minute), ownCandidate),
				labelAdd("3", coordPerson, request.Add(tt.triageAt), triageRequest),
				labelAdd("4", coordSelf, now.Add(-10*time.Minute), ownLead))
			if tt.between {
				setLastCheck(r.mc, "PROJ-1", "acme", "platform", request.Add(2*time.Minute))
				setCodeHold(r.mc, "PROJ-1", request)
				setHold(r.mc, "PROJ-1", agentRepoFinder, request)
			}
			r.run(t)
			if got := dispatchedAgents(r.p); !slices.Equal(got, []string{tt.want}) {
				t.Errorf("dispatched %v, want %s", got, tt.want)
			}
		})
	}
}
