package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

func TestEvalStep(t *testing.T) {
	request := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
	open := request.Add(registrationWindow) // registration closes
	turn := func(repo string, addedAfterOpen time.Duration, removedAfterAdd time.Duration, bySelf bool) leadTurn {
		t := leadTurn{repo: repo, addedAt: open.Add(addedAfterOpen)}
		if removedAfterAdd > 0 {
			t.removedAt, t.removedBySelf = t.addedAt.Add(removedAfterAdd), bySelf
		}
		return t
	}
	failedTurns := func(n int) []leadTurn {
		var out []leadTurn
		for i := range n {
			out = append(out, turn(otherRepo, time.Duration(i)*(leaseDuration+time.Minute), 0, false))
		}
		return out
	}
	tests := []struct {
		name       string
		leads      []leadTurn
		needsHuman map[string][]time.Time
		now        time.Time
		want       stepState
		wantFailed int
		overdue    bool
		ended      time.Time // checked when set
	}{
		{name: "registration open", now: request.Add(5 * time.Minute), want: stepRegistering},
		{name: "free once registration closes", now: open, want: stepFree},
		{name: "this repository leads", leads: []leadTurn{turn(selfRepo, time.Minute, 0, false)}, now: open.Add(10 * time.Minute), want: stepLeading},
		{name: "another repository leads", leads: []leadTurn{turn(otherRepo, time.Minute, 0, false)}, now: open.Add(10 * time.Minute), want: stepOtherLeads},
		{name: "the earliest lead wins", leads: []leadTurn{turn(otherRepo, time.Minute, 0, false), turn(selfRepo, 2*time.Minute, 0, false)}, now: open.Add(10 * time.Minute), want: stepOtherLeads},
		{name: "a lead before registration closed counts for nothing", leads: []leadTurn{turn(otherRepo, -time.Minute, 0, false)}, now: open.Add(10 * time.Minute), want: stepFree},
		{name: "a release finishes the step", leads: []leadTurn{turn(otherRepo, time.Minute, 20*time.Minute, true)}, now: open.Add(30 * time.Minute), want: stepDone},
		{name: "a removal by someone else is a failed turn", leads: []leadTurn{turn(otherRepo, time.Minute, 20*time.Minute, false)}, now: open.Add(30 * time.Minute), want: stepFree, wantFailed: 1},
		{name: "an expired lease is a failed turn", leads: []leadTurn{turn(otherRepo, time.Minute, 0, false)}, now: open.Add(leaseDuration + 2*time.Minute), want: stepFree, wantFailed: 1},
		{name: "a removal after the lease is no release", leads: []leadTurn{turn(otherRepo, time.Minute, leaseDuration+time.Minute, true)}, now: open.Add(2 * leaseDuration), want: stepFree, wantFailed: 1},
		{name: "a lead added during a live lease never leads", leads: []leadTurn{turn(otherRepo, time.Minute, 0, false), turn(selfRepo, 10*time.Minute, 0, false)}, now: open.Add(leaseDuration + 5*time.Minute), want: stepFree, wantFailed: 1},
		{name: "the next lease after a failed one", leads: []leadTurn{turn(otherRepo, 0, 0, false), turn(selfRepo, leaseDuration+time.Minute, 0, false)}, now: open.Add(leaseDuration + 5*time.Minute), want: stepLeading, wantFailed: 1},
		{name: "a release after a failed turn", leads: []leadTurn{turn(otherRepo, 0, 0, false), turn(selfRepo, leaseDuration+time.Minute, 5*time.Minute, true)}, now: open.Add(leaseDuration + 10*time.Minute), want: stepDone, wantFailed: 1},
		{name: "four failed turns", leads: failedTurns(4), now: open.Add(4 * (leaseDuration + time.Minute)), want: stepFree, wantFailed: 4},
		{name: "five failed turns", leads: failedTurns(5), now: open.Add(6 * (leaseDuration + time.Minute)), want: stepExhausted, wantFailed: 5},
		{name: "needs-human after the request stops it", needsHuman: map[string][]time.Time{agentTriage: {request.Add(time.Minute)}}, now: open, want: stepStopped},
		{name: "needs-human before the request does not", needsHuman: map[string][]time.Time{agentTriage: {request.Add(-time.Minute)}}, now: open, want: stepFree},
		{name: "another agent's needs-human does not", needsHuman: map[string][]time.Time{agentCode: {request.Add(time.Minute)}}, now: open, want: stepFree},
		{name: "the first needs-human after the request is the stop", needsHuman: map[string][]time.Time{agentTriage: {request.Add(-time.Minute), request.Add(time.Minute), request.Add(5 * time.Minute)}}, now: open, want: stepStopped, ended: request.Add(time.Minute)},
		{name: "overdue: no lead for a lease after registration", now: open.Add(leaseDuration), want: stepFree, overdue: true},
		{name: "overdue: no lead for a lease after the last one", leads: []leadTurn{turn(otherRepo, 0, 0, false)}, now: open.Add(2 * leaseDuration), want: stepFree, wantFailed: 1, overdue: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &coordState{leads: tt.leads, needsHuman: tt.needsHuman}
			v := evalStep(st, agentTriage, request, tt.now, selfRepo)
			if v.state != tt.want || v.failed != tt.wantFailed || v.overdue != tt.overdue {
				t.Errorf("evalStep = state %d, failed %d, overdue %v; want %d, %d, %v", v.state, v.failed, v.overdue, tt.want, tt.wantFailed, tt.overdue)
			}
			if !tt.ended.IsZero() && !v.ended.Equal(tt.ended) {
				t.Errorf("evalStep ended = %v, want %v", v.ended, tt.ended)
			}
			if v.state == stepExhausted && v.reason == "" {
				t.Error("an exhausted step gives no reason")
			}
		})
	}
}

func TestParseNeedsHumanLabel(t *testing.T) {
	for label, want := range map[string]string{
		"fs:triage:needs-human":      "triage",
		"FS:Repo-Finder:Needs-Human": "repo-finder",
		"fs::needs-human":            "",
		"fs:triage:needs-humans":     "",
		"triage:needs-human":         "",
		"fs:a b:needs-human":         "",
	} {
		got, ok := parseNeedsHumanLabel(label)
		if got != want || ok != (want != "") {
			t.Errorf("parseNeedsHumanLabel(%q) = %q, %v; want %q", label, got, ok, want)
		}
	}
	if got := needsHumanLabel(agentTriage); got != "fs:triage:needs-human" {
		t.Errorf("needsHumanLabel = %q", got)
	}
}

// triageRun is PROJ-1, polled by acme/platform with the shipped request
// triggers, with label writes applied to the issue at clock.
type triageRun struct {
	sharedRun
	at time.Time // the mock's clock
}

func newTriageRun(t *testing.T, labels []string, log ...jira.ChangelogEntry) *triageRun {
	t.Helper()
	r := &triageRun{sharedRun: newTargetRun(t, true, labels, log...), at: time.Now()}
	r.mc.applyLabelWrites = true
	r.mc.clock = func() time.Time { return r.at }
	return r
}

// cycle runs a poll cycle with the mock's clock at now and returns the
// agents dispatched.
func (r *triageRun) cycle(t *testing.T) []string {
	t.Helper()
	r.at = time.Now()
	r.mc.addedLabels, r.mc.removedLabels, r.mc.postedComments = nil, nil, nil
	r.run(t)
	return dispatchedAgents(r.p)
}

func (r *triageRun) labels() []string { return r.mc.searchResult[0].Fields.Labels }

const ownLead = "lead:" + selfRepo

// A triage request waits for registration; then a registered candidate
// adds its lead: label, and once it finds that label the earliest live
// lease it runs triage, once for the turn.
func TestRunSharedJira_TriageRunsInTheLead(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-5 * time.Minute)
	r := newTriageRun(t, []string{triageRequest}, labelAdd("100", coordPerson, request, triageRequest))

	if got := r.cycle(t); len(got) != 0 {
		t.Fatalf("registration open: dispatched %v", got)
	}
	if !slices.Contains(r.labels(), ownCandidate) || slices.Contains(r.labels(), ownLead) {
		t.Fatalf("registration open: labels %v, want candidate: and no lead:", r.labels())
	}
	if holds := storedHolds(t, r.mc, "PROJ-1"); holds[agentTriage] == "" {
		t.Fatalf("triage request not held: %v", holds)
	}

	// Registration closes. The candidate: label was added at the request's
	// time in this timeline, so move the request back.
	shiftEntries(r.mc, "PROJ-1", -registrationWindow)
	setHold(r.mc, "PROJ-1", agentTriage, request.Add(-registrationWindow))
	if got := r.cycle(t); len(got) != 0 {
		t.Fatalf("taking the lead: dispatched %v, want nothing until the lead: label is seen", got)
	}
	if !slices.Contains(r.labels(), ownLead) {
		t.Fatalf("taking the lead: labels %v, want lead:", r.labels())
	}
	if got := r.cycle(t); !slices.Equal(got, []string{"triage"}) {
		t.Fatalf("leading: dispatched %v, want triage", got)
	}
	// The run carries its turn, to confirm before it writes.
	turn, ok := ParseRunTurn(r.p.dispatches[0].EventPayload, agentTriage)
	if run, _ := time.Parse(time.RFC3339Nano, storedHolds(t, r.mc, "PROJ-1")[runKey(agentTriage)]); !ok || !turn.LeadAt.Equal(run) || !turn.Request.Equal(request.Add(-registrationWindow)) {
		t.Errorf("dispatched turn = %+v, %v; want the request and the recorded run %v", turn, ok, run)
	}
	if got := r.cycle(t); len(got) != 0 {
		t.Errorf("lease live: dispatched %v again", got)
	}
	if holds := storedHolds(t, r.mc, "PROJ-1"); holds[agentTriage] == "" || holds[runKey(agentTriage)] == "" {
		t.Errorf("holds = %v, want the open step's request and its turn's run", holds)
	}
}

// shiftEntries moves every changelog entry of key by d.
func shiftEntries(mc *mockClient, key string, d time.Duration) {
	for i, e := range mc.changelog[key] {
		at, err := parseJiraTimestamp(e.Created)
		if err == nil {
			mc.changelog[key][i].Created = at.Add(d).Format(jiraTimeLayout)
		}
	}
}

// TestRunSharedJira_TriageStep covers the states of a triage step a cycle
// can find, each from a fresh issue history.
func TestRunSharedJira_TriageStep(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-3 * time.Hour)
	open := request.Add(registrationWindow)
	registered := labelAdd("90", coordSelf, request.Add(time.Minute), ownCandidate)
	otherLead := "lead:" + otherRepo
	lead := func(id, l string, at time.Time) jira.ChangelogEntry { return labelAdd(id, coordSelf, at, l) }
	release := func(id, l string, at time.Time) jira.ChangelogEntry { return labelRemove(id, coordSelf, at, l) }
	failed := func(n int) []jira.ChangelogEntry {
		var out []jira.ChangelogEntry
		for i := range n {
			at := open.Add(time.Duration(i) * (leaseDuration/3 + time.Minute))
			out = append(out, lead("3"+string(rune('0'+i)), otherLead, at), labelRemove("4"+string(rune('0'+i)), coordOther, at.Add(time.Minute), otherLead))
		}
		return out
	}
	tests := []struct {
		name        string
		log         []jira.ChangelogEntry
		labels      []string // beyond the request and candidate:
		timeout     int
		writeErr    error
		removeErr   error
		ran         time.Time // a stored run of an earlier turn
		wantRun     time.Time // the stored run after the cycle
		want        []string
		wantHeld    bool
		wantAdd     []string
		wantRemove  []string
		wantComment bool
		wantLog     string
		comments    []jira.Comment // already on the issue
		commentErr  error
	}{
		{name: "free and registered: takes the lead", log: []jira.ChangelogEntry{registered}, wantHeld: true, wantAdd: []string{"PROJ-1 " + ownLead}},
		{name: "free, not registered, overdue: stops", wantHeld: true, wantAdd: []string{"PROJ-1 fs:triage:needs-human"}, wantComment: true, wantLog: "no eligible repository took the lead"},
		{name: "another repository leads", log: []jira.ChangelogEntry{registered, lead("200", otherLead, now.Add(-10*time.Minute))}, labels: []string{otherLead}, wantHeld: true},
		{name: "a challenger withdraws", log: []jira.ChangelogEntry{registered, lead("200", otherLead, now.Add(-10*time.Minute)), lead("201", ownLead, now.Add(-9*time.Minute))},
			labels: []string{otherLead, ownLead}, wantHeld: true, wantRemove: []string{"PROJ-1 " + ownLead}},
		{name: "this repository leads: runs triage", log: []jira.ChangelogEntry{registered, lead("200", ownLead, now.Add(-10*time.Minute))}, labels: []string{ownLead},
			want: []string{"triage"}, wantHeld: true, wantRun: now.Add(-10 * time.Minute)},
		{name: "this turn's run was dispatched", log: []jira.ChangelogEntry{registered, lead("200", ownLead, now.Add(-10*time.Minute))}, labels: []string{ownLead},
			ran: now.Add(-10 * time.Minute), wantHeld: true, wantRun: now.Add(-10 * time.Minute)},
		{name: "a run from an earlier turn: runs again", log: []jira.ChangelogEntry{registered, lead("200", ownLead, now.Add(-10*time.Minute))}, labels: []string{ownLead},
			ran: now.Add(-2 * time.Hour), want: []string{"triage"}, wantHeld: true, wantRun: now.Add(-10 * time.Minute)},
		{name: "too little lease left: waits", log: []jira.ChangelogEntry{registered, lead("200", ownLead, now.Add(-70*time.Minute))}, labels: []string{ownLead},
			timeout: 10, wantHeld: true, wantLog: "does not cover a run of up to 20m0s"},
		{name: "released: the step is done", log: []jira.ChangelogEntry{registered, lead("200", otherLead, now.Add(-30*time.Minute)), release("201", otherLead, now.Add(-20*time.Minute))},
			wantRemove: []string{"PROJ-1 " + ownCandidate}},
		{name: "a stale own lead is replaced", log: []jira.ChangelogEntry{registered, lead("200", ownLead, now.Add(-2*time.Hour))}, labels: []string{ownLead},
			wantHeld: true, wantAdd: []string{"PROJ-1 " + ownLead, "PROJ-1 retry:1"}, wantRemove: []string{"PROJ-1 " + ownLead}},
		{name: "the lead write fails", log: []jira.ChangelogEntry{registered}, writeErr: errors.New("jira api: 403"), wantHeld: true,
			wantAdd: []string{"PROJ-1 " + ownLead}, wantLog: "WARNING: adding label " + ownLead + " on PROJ-1 failed: jira api: 403"},
		{name: "five failed turns stop it", log: append([]jira.ChangelogEntry{registered}, failed(5)...),
			wantHeld: true, wantAdd: []string{"PROJ-1 fs:triage:needs-human"}, wantComment: true, wantLog: "5 lead turns failed"},
		{name: "a run longer than the lease stops it", log: []jira.ChangelogEntry{registered}, timeout: 70,
			wantHeld: true, wantAdd: []string{"PROJ-1 fs:triage:needs-human"}, wantComment: true, wantLog: "can take up to 1h20m0s, longer than the 1h15m0s lead lease"},
		{name: "a recorded stop ends the step", log: append(append([]jira.ChangelogEntry{registered}, failed(5)...), labelAdd("600", coordSelf, now.Add(-time.Minute), "fs:triage:needs-human")),
			labels: []string{"fs:triage:needs-human"}, wantRemove: []string{"PROJ-1 " + ownCandidate}},
		{name: "a step explained already is not explained again", log: append([]jira.ChangelogEntry{registered}, failed(5)...),
			comments: []jira.Comment{stopComment(coordSelf, request)}, wantHeld: true, wantAdd: []string{"PROJ-1 fs:triage:needs-human"}},
		{name: "another step's explanation does not count", log: append([]jira.ChangelogEntry{registered}, failed(5)...),
			comments: []jira.Comment{stopComment(coordSelf, request.Add(-time.Hour)), stopComment(coordPerson, request)}, wantHeld: true, wantAdd: []string{"PROJ-1 fs:triage:needs-human"}, wantComment: true},
		{name: "the stop comment fails: no label", log: append([]jira.ChangelogEntry{registered}, failed(5)...),
			commentErr: errors.New("jira api: 500"), wantHeld: true, wantComment: true, wantLog: "fs:triage:needs-human is not added, and the stop is made again next cycle"},
		{name: "a run within the lease takes the lead", log: []jira.ChangelogEntry{registered}, timeout: 65, wantHeld: true, wantAdd: []string{"PROJ-1 " + ownLead}},
		{name: "a later turn replaces the retry: label", log: append(append([]jira.ChangelogEntry{registered}, failed(2)...), labelAdd("500", coordSelf, open.Add(time.Hour), "retry:1")),
			labels: []string{"retry:1"}, wantHeld: true,
			wantAdd: []string{"PROJ-1 " + ownLead, "PROJ-1 retry:2"}, wantRemove: []string{"PROJ-1 retry:1"}},
		{name: "a stale own lead that cannot be removed", log: []jira.ChangelogEntry{registered, lead("200", ownLead, now.Add(-2*time.Hour))}, labels: []string{ownLead},
			removeErr: errors.New("jira api: 403"), wantHeld: true, wantAdd: []string{"PROJ-1 " + ownLead, "PROJ-1 retry:1"}, wantRemove: []string{"PROJ-1 " + ownLead},
			wantLog: "WARNING: removing label " + ownLead + " on PROJ-1 failed"},
		{name: "needs-human by a person stops it", log: []jira.ChangelogEntry{registered, labelAdd("200", coordPerson, now.Add(-time.Hour), "fs:triage:needs-human")},
			labels: []string{"fs:triage:needs-human"}, wantRemove: []string{"PROJ-1 " + ownCandidate}},
		{name: "needs-human from an earlier step: stopped again", log: append([]jira.ChangelogEntry{registered, labelAdd("199", coordPerson, request.Add(-time.Hour), "fs:triage:needs-human")}, failed(5)...),
			labels: []string{"fs:triage:needs-human"}, wantHeld: true, wantAdd: []string{"PROJ-1 fs:triage:needs-human"}, wantRemove: []string{"PROJ-1 fs:triage:needs-human"}, wantComment: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			entries := append([]jira.ChangelogEntry{labelAdd("100", coordPerson, request, triageRequest)}, tt.log...)
			labels := []string{triageRequest}
			if slices.ContainsFunc(tt.log, func(e jira.ChangelogEntry) bool { return e.ID == registered.ID }) {
				labels = append(labels, ownCandidate)
			}
			labels = append(labels, tt.labels...)
			r := newTargetRun(t, true, labels, entries...)
			r.p.matcher = timeoutMatcher{inner: shippedRequests, minutes: tt.timeout}
			r.mc.addLabelErr = tt.writeErr
			r.mc.removeLabelErr = tt.removeErr
			r.mc.comments["PROJ-1"] = tt.comments
			r.mc.createCommentErr = tt.commentErr
			setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
			setHold(r.mc, "PROJ-1", agentTriage, request)
			if !tt.ran.IsZero() {
				setHold(r.mc, "PROJ-1", runKey(agentTriage), tt.ran)
			}
			r.run(t)

			if got := dispatchedAgents(r.p); !slices.Equal(got, tt.want) {
				t.Errorf("dispatched %v, want %v; log:\n%s", got, tt.want, logs.String())
			}
			if held := storedHolds(t, r.mc, "PROJ-1")[agentTriage] != ""; held != tt.wantHeld {
				t.Errorf("triage held = %v, want %v", held, tt.wantHeld)
			}
			if !slices.Equal(r.mc.addedLabels, tt.wantAdd) {
				t.Errorf("added %v, want %v", r.mc.addedLabels, tt.wantAdd)
			}
			if got, want := storedHolds(t, r.mc, "PROJ-1")[runKey(agentTriage)], formatHold(tt.wantRun); got != want {
				t.Errorf("stored run = %q, want %q", got, want)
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

// timeoutMatcher sets each record's harness timeout.
type timeoutMatcher struct {
	inner   EventMatcher
	minutes int
}

func (m timeoutMatcher) Match(ctx context.Context, ev *normevent.Event) ([]DispatchRecord, error) {
	records, err := m.inner.Match(ctx, ev)
	for i := range records {
		records[i].RunMinutes = m.minutes
	}
	return records, err
}

// stopComment returns a comment by author that explains the stop of the
// triage step opened at step.
func stopComment(author jira.User, step time.Time) jira.Comment {
	value, _ := json.Marshal(stopMark{Agent: agentTriage, Step: step.UTC().Format(time.RFC3339Nano)})
	return jira.Comment{ID: "c-old", Author: author, Body: "stopped", Properties: []jira.CommentProperty{{Key: stopProperty, Value: value}}}
}

// A triage step still open at the end of the backfill window stops for a
// person.
func TestRunSharedJira_ExpiredTriageHoldStops(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	old := now.Add(-30 * time.Hour)
	r := newTargetRun(t, true, []string{triageRequest, ownCandidate},
		labelAdd("90", coordSelf, old.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, old, triageRequest))
	r.p.opts.FirstPollBackfillWindow = 24 * time.Hour
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, old)
	r.run(t)
	if !slices.Contains(r.mc.addedLabels, "PROJ-1 fs:triage:needs-human") || len(r.mc.postedComments) != 1 {
		t.Errorf("added %v, posted %d comments; want needs-human with a comment", r.mc.addedLabels, len(r.mc.postedComments))
	}
	if c := r.mc.postedComments; len(c) == 1 && !strings.Contains(c[0].body, "backfill window") {
		t.Errorf("comment = %q", c[0].body)
	}
	if _, held := storedHolds(t, r.mc, "PROJ-1")[agentTriage]; held {
		t.Error("expired triage hold kept")
	}
}

// A triage request after a finished step opens a new step, which waits
// for registration again.
func TestRunSharedJira_NewTriageRequestAfterDone(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	first := now.Add(-3 * time.Hour)
	otherLead := "lead:" + otherRepo
	r := newTargetRun(t, true, []string{triageRequest, ownCandidate},
		labelAdd("90", coordSelf, first.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, first, triageRequest),
		labelAdd("200", coordSelf, first.Add(20*time.Minute), otherLead),
		labelRemove("201", coordSelf, first.Add(30*time.Minute), otherLead),
		labelAdd("300", coordPerson, now.Add(-2*time.Minute), triageRequest))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-5*time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, first)
	r.run(t)
	if len(r.p.dispatches) != 0 {
		t.Errorf("dispatched %v during the new step's registration", dispatchedAgents(r.p))
	}
	if got := storedHolds(t, r.mc, "PROJ-1")[agentTriage]; got != now.Add(-2*time.Minute).UTC().Format(time.RFC3339Nano) {
		t.Errorf("triage hold = %q, want the new request", got)
	}
	if len(r.mc.removedLabels) != 0 {
		t.Errorf("removed %v though a new step is open", r.mc.removedLabels)
	}
}

// openedTriageMatcher routes a person's opened and edited events to
// triage, as the shipped triage trigger does.
type openedTriageMatcher struct{}

func (openedTriageMatcher) Match(_ context.Context, ev *normevent.Event) ([]DispatchRecord, error) {
	if ev.Transition.Kind == normevent.TransitionOpened || ev.Transition.Kind == normevent.TransitionEdited {
		return []DispatchRecord{{Agent: agentTriage, Role: agentTriage, SourceRepo: ev.Repo, StatusRepo: ev.Repo, EventType: string(ev.Transition.Kind), EventPayload: json.RawMessage(`{}`)}}, nil
	}
	return nil, nil
}

// A triage request made by opening the issue, or by editing it, is held and
// replayed: the opened event is produced again for a hold at the issue's
// creation, and the edit's own changelog entry is read again.
func TestRunSharedJira_TriageReplaysOpenedAndEdited(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, tt := range []struct {
		name  string
		log   []jira.ChangelogEntry
		held  func(created time.Time) time.Time
		event string
	}{
		{"opened", nil, func(created time.Time) time.Time { return created }, "opened"},
		{"edited", []jira.ChangelogEntry{{ID: "150", Created: now.Add(-50 * time.Minute).Format(jiraTimeLayout), Author: coordPerson,
			Items: []jira.ChangeItem{{Field: "description", FromString: "a", ToString: "b"}}}},
			func(time.Time) time.Time { return now.Add(-50 * time.Minute) }, "edited"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log := append([]jira.ChangelogEntry{
				labelAdd("90", coordSelf, now.Add(-58*time.Minute), ownCandidate),
				labelAdd("91", coordSelf, now.Add(-10*time.Minute), ownLead),
			}, tt.log...)
			r := newTargetRun(t, true, []string{ownCandidate, ownLead}, log...)
			r.p.matcher = openedTriageMatcher{}
			created := now.Add(-time.Hour)
			setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
			setHold(r.mc, "PROJ-1", agentTriage, tt.held(created))
			r.run(t)
			if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"triage"}) {
				t.Fatalf("dispatched %v, want the held triage request", got)
			}
			if got := r.p.dispatches[0].EventType; got != tt.event {
				t.Errorf("dispatched a %s event, want %s", got, tt.event)
			}
		})
	}
}

// Without shared_jira, triage runs on its request at once, as today.
func TestRunSharedJira_TriageWithoutTheSetting(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newTargetRun(t, false, []string{triageRequest}, labelAdd("100", coordPerson, now.Add(-2*time.Minute), triageRequest))
	r.run(t)
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"triage"}) {
		t.Errorf("dispatched %v", got)
	}
	if len(r.mc.addedLabels) != 0 || storedHolds(t, r.mc, "PROJ-1") != nil {
		t.Errorf("added %v, holds %v", r.mc.addedLabels, storedHolds(t, r.mc, "PROJ-1"))
	}
}

// A comment that cannot be posted only warns.
func TestRunSharedJira_StopCommentFailureWarns(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	old := now.Add(-30 * time.Hour)
	r := newTargetRun(t, true, []string{triageRequest}, labelAdd("100", coordPerson, old, triageRequest))
	r.p.opts.FirstPollBackfillWindow = 24 * time.Hour
	r.mc.createCommentErr = errors.New("jira api: 500")
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, old)
	r.run(t)
	if !strings.Contains(logs.String(), "WARNING: commenting on PROJ-1 failed: jira api: 500") {
		t.Errorf("log:\n%s", logs.String())
	}
}

// formatHold returns t as a stored hold, "" for zero.
func formatHold(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// Run refuses shared_jira with a backfill window shorter than a day.
func TestRunSharedJira_NeedsADayOfBackfill(t *testing.T) {
	r := newTargetRun(t, true, nil)
	r.p.opts.FirstPollBackfillWindow = 6 * time.Hour
	if err := r.p.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "shared_jira needs a backfill window of at least 24h0m0s") {
		t.Errorf("Run() = %v", err)
	}
}

// A stop whose label write failed is made again in the next cycle, without
// explaining the step a second time; the step ends once the stop is in the
// changelog.
func TestRunSharedJira_FailedStopLabelIsRetried(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-10 * time.Hour)
	otherLead := "lead:" + otherRepo
	log := []jira.ChangelogEntry{
		labelAdd("90", coordSelf, request.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, request, triageRequest),
	}
	open := request.Add(registrationWindow)
	for i := range 5 {
		at := open.Add(time.Duration(i) * (leaseDuration/3 + time.Minute))
		log = append(log, labelAdd(fmt.Sprint(300+i), coordSelf, at, otherLead), labelRemove(fmt.Sprint(400+i), coordOther, at.Add(time.Minute), otherLead))
	}
	r := newTriageRun(t, []string{triageRequest, ownCandidate}, log...)
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, request)
	r.mc.addLabelErr = errors.New("jira api: 500")
	r.cycle(t)
	if len(r.mc.postedComments) != 1 || slices.Contains(r.labels(), "fs:triage:needs-human") {
		t.Fatalf("posted %d comments, labels %v; want the comment and no label", len(r.mc.postedComments), r.labels())
	}
	r.mc.addLabelErr = nil
	r.cycle(t)
	if len(r.mc.postedComments) != 0 || !slices.Contains(r.labels(), "fs:triage:needs-human") {
		t.Errorf("posted %d comments, labels %v; want only the label", len(r.mc.postedComments), r.labels())
	}
	r.cycle(t)
	if _, held := storedHolds(t, r.mc, "PROJ-1")[agentTriage]; held {
		t.Error("the step is still held after its stop was recorded")
	}
}

// A step that ends while this repository's lease is live keeps the lease,
// so the run in progress can finish and release it.
func TestRunSharedJira_EndedStepKeepsALiveOwnLease(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	old := now.Add(-30 * time.Hour)
	r := newTargetRun(t, true, []string{triageRequest, ownCandidate, ownLead},
		labelAdd("90", coordSelf, old.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, old, triageRequest),
		labelAdd("200", coordSelf, now.Add(-10*time.Minute), ownLead))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, old)
	r.run(t)
	if slices.Contains(r.mc.removedLabels, "PROJ-1 "+ownLead) {
		t.Errorf("removed %v: the live lease went with the step", r.mc.removedLabels)
	}
}

// After a stop that a hold's expiry caused, this cycle's request opens no
// new step: it belongs to the stopped one.
func TestRunSharedJira_ExpiryOpensNoNewStep(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	old := now.Add(-30 * time.Hour)
	r := newTargetRun(t, true, []string{triageRequest},
		labelAdd("100", coordPerson, old, triageRequest),
		labelAdd("101", coordPerson, now.Add(-2*time.Minute), triageRequest))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-5*time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, old)
	setHold(r.mc, "PROJ-1", runKey(agentTriage), now.Add(-3*time.Hour))
	r.run(t)
	if holds := storedHolds(t, r.mc, "PROJ-1"); len(holds) != 0 {
		t.Errorf("holds = %v, want the stopped step's request and run released", holds)
	}
	if len(r.p.dispatches) != 0 {
		t.Errorf("dispatched %v; this cycle's request belongs to the stopped step", dispatchedAgents(r.p))
	}
}

// A registered-nowhere poller stops a step nobody took for a whole lease.
func TestRunSharedJira_OverdueStepStops(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-2 * time.Hour)
	r := newTargetRun(t, true, []string{triageRequest}, labelAdd("100", coordPerson, request, triageRequest))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, request)
	r.run(t)
	if !slices.Contains(r.mc.addedLabels, "PROJ-1 fs:triage:needs-human") {
		t.Errorf("added %v, want needs-human", r.mc.addedLabels)
	}
}

// An unregistered poller registers and waits while the step is not yet
// overdue.
func TestRunSharedJira_UnregisteredWaits(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-30 * time.Minute)
	r := newTargetRun(t, true, []string{triageRequest}, labelAdd("100", coordPerson, request, triageRequest))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, request)
	r.run(t)
	if !slices.Equal(r.mc.addedLabels, []string{"PROJ-1 " + ownCandidate}) || len(r.p.dispatches) != 0 {
		t.Errorf("added %v, dispatched %v; want only the registration", r.mc.addedLabels, dispatchedAgents(r.p))
	}
	if storedHolds(t, r.mc, "PROJ-1")[agentTriage] == "" {
		t.Error("request not held")
	}
}

// commitIssue saves holds that gain or change a key before lastCheck, so a
// failed write cannot lose a request whose hold moved later, and saves
// holds that only shrink after lastCheck.
func TestCommitIssue_HoldsOrder(t *testing.T) {
	t1 := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	t2 := t1.Add(time.Hour)
	lastCheck := "fullsend.poll.acme.platform.lastCheck"
	tests := []struct {
		name          string
		was, next     requestHolds
		wantLastCheck bool
	}{
		{name: "a hold moved later", was: requestHolds{agentTriage: t1}, next: requestHolds{agentTriage: t2}},
		{name: "a new run", was: requestHolds{agentTriage: t1}, next: requestHolds{agentTriage: t1, runKey(agentTriage): t2}},
		{name: "a run of a later turn", was: requestHolds{agentTriage: t1, runKey(agentTriage): t1}, next: requestHolds{agentTriage: t1, runKey(agentTriage): t2}},
		{name: "a new hold", was: requestHolds{}, next: requestHolds{agentCode: t1}},
		{name: "holds that only shrink", was: requestHolds{agentTriage: t1, runKey(agentTriage): t2}, next: requestHolds{agentTriage: t1}, wantLastCheck: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mc := newMockClient()
			mc.propertySetErr[holdsKey] = errors.New("jira api: 500")
			p := &Poller{client: mc, opts: Options{TargetRepo: "acme/platform"}}
			err := p.commitIssue(context.Background(), pendingCheckpoint{issueKey: "PROJ-1", t: t2, holdsWas: tt.was, holds: tt.next})
			if err == nil || !strings.Contains(err.Error(), "save holds") {
				t.Errorf("commitIssue() = %v, want the holds write error", err)
			}
			if _, wrote := mc.properties["PROJ-1"][lastCheck]; wrote != tt.wantLastCheck {
				t.Errorf("lastCheck written = %v, want %v", wrote, tt.wantLastCheck)
			}
		})
	}
}

// A new step does not inherit the run recorded for the step before it.
func TestRunSharedJira_NewStepDropsTheOldRun(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	first := now.Add(-3 * time.Hour)
	otherLead := "lead:" + otherRepo
	r := newTargetRun(t, true, []string{triageRequest, ownCandidate},
		labelAdd("90", coordSelf, first.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, first, triageRequest),
		labelAdd("200", coordSelf, first.Add(20*time.Minute), otherLead),
		labelRemove("201", coordSelf, first.Add(30*time.Minute), otherLead),
		labelAdd("300", coordPerson, now.Add(-2*time.Minute), triageRequest))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-5*time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, first)
	setHold(r.mc, "PROJ-1", runKey(agentTriage), first.Add(20*time.Minute))
	r.run(t)
	holds := storedHolds(t, r.mc, "PROJ-1")
	if _, ok := holds[runKey(agentTriage)]; ok || holds[agentTriage] != formatHold(now.Add(-2*time.Minute)) {
		t.Errorf("holds = %v, want only the new request", holds)
	}
}

// A lead turn whose triage run the per-issue cap dropped records no run, so
// the next cycle dispatches it.
func TestRunSharedJira_CapDroppedTriageRunIsNotRecorded(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-40 * time.Minute)
	r := newTargetRun(t, true, []string{triageRequest, ownCandidate, ownLead},
		labelAdd("90", coordSelf, request.Add(time.Minute), ownCandidate),
		labelAdd("100", coordPerson, request, triageRequest),
		labelAdd("200", coordSelf, now.Add(-10*time.Minute), ownLead))
	setHold(r.mc, "PROJ-1", agentTriage, request)
	r.p.matcher = hugeCodeMatcher{}
	r.run(t)
	if len(r.p.dispatches) != 0 {
		t.Fatalf("dispatched %v; want the oversized record dropped", dispatchedAgents(r.p))
	}
	holds := storedHolds(t, r.mc, "PROJ-1")
	if _, ok := holds[runKey(agentTriage)]; ok || holds[agentTriage] != formatHold(request) {
		t.Errorf("holds = %v, want the request held and no run recorded", holds)
	}
}

// An issue whose commit failed gets no coordination writes beyond its
// candidate: registration, which comes before the commit (ADR 0186 item 1).
func TestRunSharedJira_FailedCommitWritesNoLabels(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newTargetRun(t, true, []string{triageRequest}, labelAdd("100", coordPerson, now.Add(-5*time.Minute), triageRequest))
	r.mc.propertySetErr["fullsend.poll.acme.platform.lastCheck"] = errors.New("jira api: 500")
	if err := r.p.Run(context.Background()); err == nil {
		t.Fatal("Run() = nil, want the failed commit reported")
	}
	if !slices.Equal(r.mc.addedLabels, []string{"PROJ-1 candidate:github.com/acme/platform"}) || len(r.mc.removedLabels) != 0 {
		t.Errorf("added %v, removed %v for an issue whose commit failed; want only the registration", r.mc.addedLabels, r.mc.removedLabels)
	}
}

// A record without a run budget is taken to need the default one.
func TestRunNeeds(t *testing.T) {
	if got, want := runNeeds(DispatchRecord{}), time.Duration(unknownRunMinutes)*time.Minute+runSetupMargin; got != want {
		t.Errorf("runNeeds(no budget) = %s, want %s", got, want)
	}
	if got, want := runNeeds(DispatchRecord{RunMinutes: 20}), 30*time.Minute; got != want {
		t.Errorf("runNeeds(20m) = %s, want %s", got, want)
	}
}

// A recorded run with no step held, as an edited property can leave, does
// not carry into the step a new request opens.
func TestRunSharedJira_StrayRunIsDropped(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := now.Add(-5 * time.Minute)
	r := newTargetRun(t, true, []string{triageRequest}, labelAdd("100", coordPerson, request, triageRequest))
	setHold(r.mc, "PROJ-1", runKey(agentTriage), now.Add(-time.Hour))
	r.run(t)
	holds := storedHolds(t, r.mc, "PROJ-1")
	if _, ok := holds[runKey(agentTriage)]; ok || holds[agentTriage] != formatHold(request) {
		t.Errorf("holds = %v, want only the new request", holds)
	}
}

// A stop whose comments cannot be listed, or that has no time left, posts
// nothing and writes no label, so the next cycle makes it again.
func TestPostStopComments_Blocked(t *testing.T) {
	r := newTargetRun(t, true, nil)
	pc := pendingCheckpoint{issueKey: "PROJ-1"}
	r.p.stopStep(&pc, jira.Issue{Key: "PROJ-1"}, nil, agentTriage, time.Now(), "a reason")
	r.mc.commentErr["PROJ-1"] = errors.New("jira api: 500")
	logs := captureLog(t)
	if got := r.p.postStopComments(context.Background(), pc); !got["fs:triage:needs-human"] || len(r.mc.postedComments) != 0 {
		t.Errorf("blocked %v, posted %d", got, len(r.mc.postedComments))
	}
	if !strings.Contains(logs.String(), "listing the comments of PROJ-1 to explain a stop failed") {
		t.Errorf("log: %s", logs.String())
	}
	delete(r.mc.commentErr, "PROJ-1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := r.p.postStopComments(ctx, pc); !got["fs:triage:needs-human"] || len(r.mc.postedComments) != 0 {
		t.Errorf("no time left: blocked %v, posted %d", got, len(r.mc.postedComments))
	}
}
