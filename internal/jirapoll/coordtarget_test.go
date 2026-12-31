package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

const (
	selfRepo      = "github.com/acme/platform"
	otherRepo     = "github.com/acme/other"
	repoField     = "customfield_10100"
	codeRequest   = "ready-to-code"
	reviewRequest = "ready-for-review"
	triageRequest = "ready-for-triage"
)

// requestMatcher routes the addition of a request label to its agent, as
// the shipped triggers do, and matches nothing else.
type requestMatcher map[string]string

func (m requestMatcher) Match(_ context.Context, ev *normevent.Event) ([]DispatchRecord, error) {
	l := ev.Transition.Label
	if l == nil || l.Action != "added" || m[l.Name] == "" {
		return nil, nil
	}
	agent := m[l.Name]
	return []DispatchRecord{{Agent: agent, Role: agent, SourceRepo: ev.Repo, EventType: ev.Source.RawType, StatusRepo: ev.Repo, EventPayload: json.RawMessage(`{"type":"jira"}`)}}, nil
}

var shippedRequests = requestMatcher{codeRequest: agentCode, triageRequest: agentTriage, reviewRequest: "review"}

// dispatchedAgents returns the agents of the cycle's dispatches, sorted.
func dispatchedAgents(p *Poller) []string {
	var out []string
	for _, d := range p.dispatches {
		out = append(out, d.Agent)
	}
	sort.Strings(out)
	return out
}

func newTargetRun(t *testing.T, shared bool, labels []string, log ...jira.ChangelogEntry) sharedRun {
	t.Helper()
	r := newSharedRun(t, shared, nil, labels, log...)
	r.p.matcher = shippedRequests
	return r
}

func label(kind, repo string) string { return kind + ":" + repo }

// labelRemove returns changelog entry id in which author removes label at t.
func labelRemove(id string, author jira.User, t time.Time, label string) jira.ChangelogEntry {
	return jira.ChangelogEntry{
		ID:      id,
		Created: t.Format(jiraTimeLayout),
		Author:  author,
		Items:   []jira.ChangeItem{{Field: "labels", FromString: label}},
	}
}

// TestRunSharedJira_CodeTargets covers ADR 0186 item 4: code runs only in
// target repositories, named by force-target:, else the repository field,
// else target:, and other agents are unaffected.
func TestRunSharedJira_CodeTargets(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	requestAt := now.Add(-30 * time.Minute)
	requests := []jira.ChangelogEntry{
		labelAdd("100", coordPerson, requestAt, codeRequest),
		labelAdd("101", coordPerson, requestAt, reviewRequest),
	}
	registered := labelAdd("90", coordSelf, now.Add(-40*time.Minute), ownCandidate)
	add := func(id string, by jira.User, l string) jira.ChangelogEntry {
		return labelAdd(id, by, now.Add(-10*time.Minute), l)
	}
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }

	tests := []struct {
		name       string
		shared     bool
		extra      []jira.ChangelogEntry
		field      json.RawMessage
		want       []string
		noTriage   bool     // the issue has only the code request, not the review request too
		held       bool     // the code request is held: codeHold is set to it
		wantAdd    []string // addedLabels
		wantRemove []string // removedLabels
		wantLog    string
	}{
		{name: "no target", shared: true, wantAdd: []string{"PROJ-1 " + ownCandidate}, want: []string{"review"}, held: true, wantLog: "PROJ-1: a code request waits for a target"},
		{name: "without shared_jira", shared: false, want: []string{"code", "review"}},
		{name: "force-target: names this repository", shared: true,
			extra: []jira.ChangelogEntry{add("200", coordPerson, label(coordForceTarget, selfRepo))}, want: []string{"code", "review"}},
		{name: "force-target: overrides target:", shared: true,
			extra: []jira.ChangelogEntry{add("200", coordPerson, label(coordForceTarget, otherRepo)), add("201", coordSelf, label(coordTarget, selfRepo))},
			want:  []string{"review"}, wantLog: "not a code target (targets from force-target:)"},
		{name: "force-target: by the shared account is ignored", shared: true, wantAdd: []string{"PROJ-1 " + ownCandidate},
			extra: []jira.ChangelogEntry{add("200", coordSelf, label(coordForceTarget, selfRepo))}, want: []string{"review"}, held: true},
		{name: "repository field names this repository", shared: true, field: raw(`"https://github.com/Acme/Platform.git"`), want: []string{"code", "review"}},
		{name: "repository field overrides target:", shared: true, field: raw(`"https://github.com/acme/other"`),
			extra: []jira.ChangelogEntry{add("201", coordSelf, label(coordTarget, selfRepo))}, want: []string{"review"}, wantLog: "(targets from repository field)"},
		{name: "force-target: overrides the repository field", shared: true, field: raw(`"https://github.com/acme/other"`),
			extra: []jira.ChangelogEntry{add("200", coordPerson, label(coordForceTarget, selfRepo))}, want: []string{"code", "review"}},
		{name: "invalid repository field holds code", shared: true, wantAdd: []string{"PROJ-1 " + ownCandidate}, field: raw(`"git@github.com:acme/platform"`),
			extra: []jira.ChangelogEntry{add("201", coordSelf, label(coordTarget, selfRepo))}, want: []string{"review"}, held: true,
			wantLog: "WARNING: repository field " + repoField + " of PROJ-1: invalid repository URL <withheld>: does not parse as a URL; code waits"},
		{name: "empty repository field falls back to target:", shared: true, field: raw(`null`),
			extra: []jira.ChangelogEntry{add("201", coordSelf, label(coordTarget, selfRepo))}, want: []string{"code", "review"}},
		{name: "target: names this repository", shared: true,
			extra: []jira.ChangelogEntry{add("201", coordSelf, label(coordTarget, selfRepo))}, want: []string{"code", "review"}},
		{name: "target: by another account is ignored", shared: true, wantAdd: []string{"PROJ-1 " + ownCandidate},
			extra: []jira.ChangelogEntry{add("201", coordOther, label(coordTarget, selfRepo))}, want: []string{"review"}, held: true},
		{name: "several targets", shared: true,
			extra: []jira.ChangelogEntry{add("201", coordSelf, label(coordTarget, otherRepo)), add("202", coordSelf, label(coordTarget, selfRepo))},
			want:  []string{"code", "review"}},
		{name: "registered, not a target: removes its candidate:", shared: true, noTriage: true,
			extra:      []jira.ChangelogEntry{registered, add("201", coordSelf, label(coordTarget, otherRepo))},
			wantRemove: []string{"PROJ-1 " + ownCandidate}},
		{name: "registered target removes its candidate: after the commit", shared: true, noTriage: true,
			extra: []jira.ChangelogEntry{registered, add("201", coordSelf, label(coordTarget, selfRepo))},
			want:  []string{"code"}, wantRemove: []string{"PROJ-1 " + ownCandidate}},
		{name: "registered, no target: takes the repo-finder lead", shared: true, noTriage: true,
			extra: []jira.ChangelogEntry{registered}, held: true, wantAdd: []string{"PROJ-1 " + ownLead}},
		{name: "a code request with no target registers", shared: true, noTriage: true, held: true,
			wantAdd: []string{"PROJ-1 " + ownCandidate}},
		{name: "a code request a target already serves does not register", shared: true, noTriage: true,
			extra: []jira.ChangelogEntry{add("201", coordSelf, label(coordTarget, selfRepo))}, want: []string{"code"}},
		{name: "a code request for another target does not register", shared: true, noTriage: true,
			extra: []jira.ChangelogEntry{add("201", coordSelf, label(coordTarget, otherRepo))}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			entries := slices.Clone(requests)
			if tt.noTriage {
				entries = entries[:1]
			}
			entries = append(entries, tt.extra...)
			var current []string
			for _, e := range entries {
				current = append(current, e.Items[0].ToString)
			}
			r := newTargetRun(t, tt.shared, current, entries...)
			if tt.field != nil {
				r.p.opts.RepositoryURLField = repoField
				r.mc.fieldValues = map[string]map[string]json.RawMessage{"PROJ-1": {repoField: tt.field}}
			}
			r.run(t)

			if got := dispatchedAgents(r.p); !slices.Equal(got, tt.want) {
				t.Errorf("dispatched %v, want %v; log:\n%s", got, tt.want, logs.String())
			}
			if got := storedLastCheckAt(t, r.mc, "PROJ-1"); !got.After(requestAt) {
				t.Errorf("lastCheck = %v, want it past the request at %v: a held request does not hold lastCheck", got, requestAt)
			}
			hold, stored := storedCodeHold(t, r.mc, "PROJ-1")
			if tt.held != hold.Equal(requestAt) || (!tt.held && stored) {
				t.Errorf("codeHold = %v (stored %v), want held at the request %v", hold, stored, tt.held)
			}
			if !slices.Equal(r.mc.addedLabels, tt.wantAdd) {
				t.Errorf("added labels = %v, want %v", r.mc.addedLabels, tt.wantAdd)
			}
			if !slices.Equal(r.mc.removedLabels, tt.wantRemove) {
				t.Errorf("removed labels = %v, want %v", r.mc.removedLabels, tt.wantRemove)
			}
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log lacks %q:\n%s", tt.wantLog, logs.String())
			}
			if tt.field == nil && len(r.mc.fieldReads) != 0 {
				t.Errorf("read the repository field with none configured: %v", r.mc.fieldReads)
			}
		})
	}
}

// Two code requests in one cycle are held from the first, so both are read
// again once targets are set.
func TestRunSharedJira_HoldsBeforeTheEarliestCodeRequest(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	first := now.Add(-40 * time.Minute)
	r := newTargetRun(t, true, []string{codeRequest},
		labelAdd("100", coordPerson, first, codeRequest),
		labelRemove("101", coordPerson, now.Add(-35*time.Minute), codeRequest),
		labelAdd("102", coordPerson, now.Add(-30*time.Minute), codeRequest))
	r.run(t)
	if got, _ := storedCodeHold(t, r.mc, "PROJ-1"); !got.Equal(first) {
		t.Errorf("codeHold = %v, want the first request at %v", got, first)
	}
}

// Only a code request reads the targets: an issue with no code request
// reads no repository field and holds nothing.
func TestRunSharedJira_NoCodeRequestReadsNoTargets(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newTargetRun(t, true, []string{reviewRequest}, labelAdd("101", coordPerson, now.Add(-30*time.Minute), reviewRequest))
	r.p.opts.RepositoryURLField = repoField
	r.run(t)
	if len(r.mc.fieldReads) != 0 {
		t.Errorf("read the repository field for a review request: %v", r.mc.fieldReads)
	}
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"review"}) {
		t.Errorf("dispatched %v", got)
	}
}

// A failed read of the repository field fails the issue: nothing is
// dispatched and its lastCheck stays, so the next cycle reads it again.
func TestRunSharedJira_RepositoryFieldReadFailureHoldsIssue(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	r := newTargetRun(t, true, []string{codeRequest}, labelAdd("100", coordPerson, now.Add(-30*time.Minute), codeRequest))
	r.p.opts.RepositoryURLField = repoField
	r.mc.fieldErr = errors.New("jira api: 500")
	before := storedLastCheckAt(t, r.mc, "PROJ-1")
	if err := r.p.Run(context.Background()); err == nil {
		t.Fatal("Run() succeeded; want the issue's failure to fail the cycle")
	}
	if len(r.p.dispatches) != 0 || !storedLastCheckAt(t, r.mc, "PROJ-1").Equal(before) {
		t.Errorf("dispatched %d records, lastCheck %v (was %v)", len(r.p.dispatches), storedLastCheckAt(t, r.mc, "PROJ-1"), before)
	}
	if want := "WARNING: processing PROJ-1: reading its code targets: read repository field " + repoField + " of PROJ-1: jira api: 500"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs.String())
	}
}

// TestRunSharedJira_SlowTargetStillActs covers ADR 0186 item 5: a target
// acts on the request's changelog addition, so it dispatches code after a
// faster target, or a person, already removed the request label.
func TestRunSharedJira_SlowTargetStillActs(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	tgt := label(coordTarget, selfRepo)
	r := newTargetRun(t, true, []string{tgt, label(coordTarget, otherRepo)},
		labelAdd("100", coordPerson, now.Add(-50*time.Minute), codeRequest),
		labelAdd("200", coordSelf, now.Add(-40*time.Minute), tgt),
		labelAdd("201", coordSelf, now.Add(-40*time.Minute), label(coordTarget, otherRepo)),
		labelRemove("300", coordOther, now.Add(-20*time.Minute), codeRequest))
	r.run(t)
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"code"}) {
		t.Errorf("dispatched %v, want code once", got)
	}
}

// TestRunSharedJira_HeldRequestDispatchesOnceTargeted runs three cycles:
// the first registers and holds the request, the second finds the issue
// through its candidate: label alone, replays the request once target:
// names this repository, then clears the hold and removes the candidate:
// label, and the third finds nothing left to do.
func TestRunSharedJira_HeldRequestDispatchesOnceTargeted(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	requestAt := now.Add(-50 * time.Minute)
	r := newTargetRun(t, true, []string{codeRequest}, labelAdd("100", coordPerson, requestAt, codeRequest))
	r.mc.applyLabelWrites = true
	r.mc.clock = func() time.Time { return now.Add(-45 * time.Minute) }
	r.run(t)
	if len(r.p.dispatches) != 0 || !slices.Contains(r.mc.searchResult[0].Fields.Labels, ownCandidate) {
		t.Fatalf("first cycle: dispatched %v, labels %v", dispatchedAgents(r.p), r.mc.searchResult[0].Fields.Labels)
	}
	if got, _ := storedCodeHold(t, r.mc, "PROJ-1"); !got.Equal(requestAt) {
		t.Fatalf("first cycle: codeHold = %v, want the request at %v", got, requestAt)
	}

	// The first cycle ran 40 minutes ago. Since then repo-finder's
	// post-script named this repository, and a person removed the request
	// label.
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-40*time.Minute))
	r.mc.clock = func() time.Time { return now.Add(-10 * time.Minute) }
	if err := r.mc.AddIssueLabel(context.Background(), "PROJ-1", label(coordTarget, selfRepo)); err != nil {
		t.Fatal(err)
	}
	r.mc.changelog["PROJ-1"] = append(r.mc.changelog["PROJ-1"], labelRemove("300", coordPerson, now.Add(-9*time.Minute), codeRequest))
	r.mc.searchResult[0].Fields.Labels = slices.DeleteFunc(r.mc.searchResult[0].Fields.Labels, func(l string) bool { return l == codeRequest })
	r.mc.addedLabels, r.mc.removedLabels = nil, nil
	r.run(t)
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"code"}) {
		t.Errorf("second cycle: dispatched %v, want code", got)
	}
	if !slices.Equal(r.mc.removedLabels, []string{"PROJ-1 " + ownCandidate}) {
		t.Errorf("second cycle: removed %v, want this repository's candidate:", r.mc.removedLabels)
	}
	if got, stored := storedCodeHold(t, r.mc, "PROJ-1"); stored {
		t.Errorf("second cycle: codeHold = %v, want it cleared", got)
	}

	r.mc.addedLabels, r.mc.removedLabels = nil, nil
	r.run(t)
	if len(r.p.dispatches) != 0 || len(r.mc.addedLabels) != 0 || len(r.mc.removedLabels) != 0 {
		t.Errorf("third cycle: dispatched %v, added %v, removed %v", dispatchedAgents(r.p), r.mc.addedLabels, r.mc.removedLabels)
	}
}

// TestRunSharedJira_FailedCommitKeepsCandidate covers the replay case: a
// target whose checkpoint write fails keeps its candidate: label, so the
// next cycle finds the issue and dispatches the same request again.
func TestRunSharedJira_FailedCommitKeepsCandidate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	tgt := label(coordTarget, selfRepo)
	r := newTargetRun(t, true, []string{codeRequest, ownCandidate, tgt},
		labelAdd("90", coordSelf, now.Add(-50*time.Minute), ownCandidate),
		labelAdd("100", coordPerson, now.Add(-45*time.Minute), codeRequest),
		labelAdd("200", coordSelf, now.Add(-40*time.Minute), tgt))
	r.mc.propertySetErr = map[string]error{lastCheckPropertyKey("acme", "platform"): errors.New("jira api: 503")}
	if err := r.p.Run(context.Background()); err == nil {
		t.Fatal("Run() succeeded; want the failed checkpoint write to fail the cycle")
	}
	if len(r.mc.removedLabels) != 0 {
		t.Errorf("removed %v though the checkpoint was not saved", r.mc.removedLabels)
	}

	r.mc.propertySetErr = nil
	r.run(t)
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"code"}) {
		t.Errorf("replay: dispatched %v, want the same code request again", got)
	}
	if !slices.Equal(r.mc.removedLabels, []string{"PROJ-1 " + ownCandidate}) {
		t.Errorf("replay: removed %v", r.mc.removedLabels)
	}
}

// TestRunSharedJira_ForceTargetRecovers covers the recovery ADR 0186 names
// for a lost request: a person re-adds the request with force-target:
// naming only the repository that lost it, and only that repository runs
// code.
func TestRunSharedJira_ForceTargetRecovers(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, tt := range []struct {
		repo string
		want []string
	}{{"platform", []string{"code"}}, {"other", nil}} {
		t.Run(tt.repo, func(t *testing.T) {
			force := label(coordForceTarget, selfRepo)
			log := []jira.ChangelogEntry{
				labelAdd("200", coordSelf, now.Add(-55*time.Minute), label(coordTarget, selfRepo)),
				labelAdd("201", coordSelf, now.Add(-55*time.Minute), label(coordTarget, otherRepo)),
				labelAdd("300", coordPerson, now.Add(-20*time.Minute), force),
				labelAdd("301", coordPerson, now.Add(-19*time.Minute), codeRequest),
			}
			r := newTargetRun(t, true, []string{codeRequest, force, label(coordTarget, selfRepo), label(coordTarget, otherRepo)}, log...)
			r.p.opts.TargetRepo = "acme/" + tt.repo
			setLastCheck(r.mc, "PROJ-1", "acme", tt.repo, now.Add(-time.Hour))
			r.run(t)
			if got := dispatchedAgents(r.p); !slices.Equal(got, tt.want) {
				t.Errorf("dispatched %v, want %v", got, tt.want)
			}
		})
	}
}

const holdsKey = "fullsend.poll.acme.platform.holds"

// storedHolds returns PROJ-n's stored request holds.
func storedHolds(t *testing.T, mc *mockClient, key string) map[string]string {
	t.Helper()
	raw, ok := mc.properties[key][holdsKey]
	if !ok {
		return nil
	}
	var holds map[string]string
	if err := json.Unmarshal(raw, &holds); err != nil {
		t.Fatalf("stored holds for %s: %v", key, err)
	}
	return holds
}

// storedCodeHold returns PROJ-n's stored code hold and whether one is set.
func storedCodeHold(t *testing.T, mc *mockClient, key string) (time.Time, bool) {
	t.Helper()
	ts, ok := storedHolds(t, mc, key)[agentCode]
	if !ok {
		return time.Time{}, false
	}
	got, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		t.Fatalf("stored code hold for %s: %v", key, err)
	}
	return got, true
}

// setHold stores a hold of agent on PROJ-n, beside the holds it has.
func setHold(mc *mockClient, key, agent string, t time.Time) {
	if mc.properties[key] == nil {
		mc.properties[key] = map[string]json.RawMessage{}
	}
	holds := map[string]string{}
	_ = json.Unmarshal(mc.properties[key][holdsKey], &holds)
	holds[agent] = t.UTC().Format(time.RFC3339Nano)
	raw, _ := json.Marshal(holds)
	mc.properties[key][holdsKey] = raw
}

func setCodeHold(mc *mockClient, key string, t time.Time) { setHold(mc, key, agentCode, t) }

// A held code request replays only the code request: a triage request that
// came after it, and was dispatched when it was new, is not dispatched
// again, and neither is a refusal noted again.
func TestRunSharedJira_HoldReplaysOnlyCode(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	requestAt := now.Add(-50 * time.Minute)
	r := newTargetRun(t, true, []string{codeRequest, reviewRequest, "unrouted"},
		labelAdd("100", coordPerson, requestAt, codeRequest),
		labelAdd("101", coordPerson, now.Add(-45*time.Minute), reviewRequest),
		labelAdd("102", coordPerson, now.Add(-44*time.Minute), "unrouted"))
	r.run(t)
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"review"}) {
		t.Fatalf("first cycle: dispatched %v, want review", got)
	}

	r.run(t)
	if len(r.p.dispatches) != 0 {
		t.Errorf("second cycle: dispatched %v, want nothing replayed but the held code request, which still has no target", dispatchedAgents(r.p))
	}
	if got, _ := storedCodeHold(t, r.mc, "PROJ-1"); !got.Equal(requestAt) {
		t.Errorf("second cycle: codeHold = %v, want it kept at %v", got, requestAt)
	}

	r.mc.changelog["PROJ-1"] = append(r.mc.changelog["PROJ-1"], labelAdd("200", coordSelf, now.Add(-5*time.Minute), label(coordTarget, selfRepo)))
	r.mc.searchResult[0].Fields.Labels = append(r.mc.searchResult[0].Fields.Labels, label(coordTarget, selfRepo))
	r.run(t)
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"code"}) {
		t.Errorf("third cycle: dispatched %v, want the held code request only", got)
	}
	if _, stored := storedCodeHold(t, r.mc, "PROJ-1"); stored {
		t.Error("third cycle: codeHold still set")
	}
}

// A cycle that cannot register takes nothing from the issue, so the code
// request is read again next cycle and dispatched once a target is set;
// the search still asks for the code hold.
func TestRunSharedJira_UnregisteredCodeRequestIsReadAgain(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newTargetRun(t, true, []string{codeRequest}, labelAdd("100", coordPerson, now.Add(-50*time.Minute), codeRequest))
	before := storedLastCheckAt(t, r.mc, "PROJ-1")
	r.mc.addLabelErr = errors.New("jira api: 403")
	if err := r.p.Run(context.Background()); err == nil {
		t.Fatal("Run() = nil, want the unregistered issue to fail the cycle")
	}
	if got := storedLastCheckAt(t, r.mc, "PROJ-1"); !got.Equal(before) {
		t.Errorf("lastCheck = %v, want it left at %v", got, before)
	}
	if !slices.Contains(r.mc.lastSearchProperties, holdsKey) {
		t.Errorf("search properties = %v, want the code hold", r.mc.lastSearchProperties)
	}

	r.mc.addLabelErr = nil
	r.mc.changelog["PROJ-1"] = append(r.mc.changelog["PROJ-1"], labelAdd("200", coordSelf, now.Add(-5*time.Minute), label(coordTarget, selfRepo)))
	r.mc.searchResult[0].Fields.Labels = []string{codeRequest, label(coordTarget, selfRepo)}
	r.run(t)
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"code"}) {
		t.Errorf("dispatched %v, want the request once targeted", got)
	}
}

// A new hold is saved before lastCheck moves past the request, so a failed
// write leaves both, and the next cycle reads the request again; a failed
// clear fails the cycle visibly and keeps the candidate: label.
func TestRunSharedJira_CodeHoldWriteOrder(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	key := holdsKey

	r := newTargetRun(t, true, []string{codeRequest}, labelAdd("100", coordPerson, now.Add(-50*time.Minute), codeRequest))
	before := storedLastCheckAt(t, r.mc, "PROJ-1")
	r.mc.propertySetErr = map[string]error{key: errors.New("jira api: 503")}
	if err := r.p.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "failed to commit lastCheck for 1 of 1 issues") {
		t.Fatalf("Run() = %v, want the failed hold write to fail the cycle", err)
	}
	if got := storedLastCheckAt(t, r.mc, "PROJ-1"); !got.Equal(before) {
		t.Errorf("lastCheck moved to %v without the hold saved", got)
	}

	tgt := label(coordTarget, selfRepo)
	r = newTargetRun(t, true, []string{codeRequest, ownCandidate, tgt},
		labelAdd("90", coordSelf, now.Add(-55*time.Minute), ownCandidate),
		labelAdd("100", coordPerson, now.Add(-50*time.Minute), codeRequest),
		labelAdd("200", coordSelf, now.Add(-5*time.Minute), tgt))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-10*time.Minute))
	setCodeHold(r.mc, "PROJ-1", now.Add(-50*time.Minute))
	r.mc.propertySetErr = map[string]error{key: errors.New("jira api: 503")}
	if err := r.p.Run(context.Background()); err == nil {
		t.Fatal("Run() succeeded; want the failed clear to fail the cycle")
	}
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"code"}) {
		t.Errorf("dispatched %v, want the held request", got)
	}
	if len(r.mc.removedLabels) != 0 {
		t.Errorf("removed %v though the hold was not cleared", r.mc.removedLabels)
	}
}

// Without shared_jira, holds left from when it was on are cleared with the
// issue's commit and hold nothing, so turning the setting on again replays
// no request they held (ADR 0186, Migration).
func TestRunSharedJira_HoldsClearedWithoutTheSetting(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newTargetRun(t, false, []string{codeRequest}, labelAdd("100", coordPerson, now.Add(-50*time.Minute), codeRequest))
	setCodeHold(r.mc, "PROJ-1", now.Add(-70*time.Minute))
	setHold(r.mc, "PROJ-1", agentTriage, now.Add(-60*time.Minute))
	r.run(t)
	if !slices.Contains(r.mc.lastSearchProperties, holdsKey) {
		t.Errorf("search properties = %v, want the holds key", r.mc.lastSearchProperties)
	}
	if holds := storedHolds(t, r.mc, "PROJ-1"); len(holds) != 0 {
		t.Errorf("holds = %v, want them cleared", holds)
	}
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"code"}) {
		t.Errorf("dispatched %v", got)
	}
}

func TestParseHolds(t *testing.T) {
	p := newTestPoller(newMockClient(), nil, Options{FirstPollBackfillWindow: 24 * time.Hour})
	now := time.Now().UTC().Truncate(time.Second)
	f := func(t time.Time) string { return t.Format(time.RFC3339Nano) }
	obj := func(m map[string]string) json.RawMessage { b, _ := json.Marshal(m); return b }
	tests := []struct {
		name          string
		raw           json.RawMessage
		holds, expire requestHolds
	}{
		{"unset", nil, requestHolds{}, requestHolds{}},
		{"cleared", obj(map[string]string{}), requestHolds{}, requestHolds{}},
		{"not an object", json.RawMessage(`"x"`), requestHolds{}, requestHolds{}},
		{"not a timestamp", obj(map[string]string{"code": "soon"}), requestHolds{}, requestHolds{}},
		{"in the future", obj(map[string]string{"code": f(now.Add(time.Hour))}), requestHolds{}, requestHolds{}},
		{"an agent that cannot be held", obj(map[string]string{"review": f(now.Add(-time.Hour))}), requestHolds{}, requestHolds{}},
		{"held requests", obj(map[string]string{"code": f(now.Add(-time.Hour)), "triage": f(now.Add(-2 * time.Hour))}),
			requestHolds{"code": now.Add(-time.Hour), "triage": now.Add(-2 * time.Hour)}, requestHolds{}},
		{"expired", obj(map[string]string{"triage": f(now.Add(-48 * time.Hour))}), requestHolds{}, requestHolds{"triage": now.Add(-48 * time.Hour)}},
	}
	for _, tt := range tests {
		holds, expired := p.parseHolds(tt.raw)
		if !equalHolds(holds, tt.holds) || !equalHolds(expired, tt.expire) {
			t.Errorf("%s: parseHolds = %v, %v; want %v, %v", tt.name, holds, expired, tt.holds, tt.expire)
		}
	}
}

// Issues with this repository's candidate: label come first, so a cycle
// that runs out of time reaches their open steps first.
func TestSearchCandidates_OwnCandidatesFirst(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	for _, key := range []string{"PROJ-1", "PROJ-2", "PROJ-3"} {
		issue := authTestIssue(key, now)
		if key == "PROJ-3" {
			issue.Fields.Labels = []string{ownCandidate}
		}
		mc.searchResult = append(mc.searchResult, issue)
	}
	p := authTestPoller(mc, nil, Authorization{Configured: true})
	p.opts.SharedJira = true
	p.selfRepoID = selfRepo
	issues, err := p.searchCandidates(context.Background(), "project = PROJ")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, issue := range issues {
		keys = append(keys, issue.Key)
	}
	if want := []string{"PROJ-3", "PROJ-1", "PROJ-2"}; !slices.Equal(keys, want) {
		t.Errorf("issues = %v, want %v", keys, want)
	}
}

// An issue read for its candidate: label still reaches the cycle's clamp
// report.
func TestFilterActive_CandidateStillReportsClamps(t *testing.T) {
	logs := captureLog(t)
	p := authTestPoller(newMockClient(), nil, Authorization{Configured: true})
	p.opts.SharedJira = true
	p.candidateKeys = map[string]bool{"PROJ-1": true}
	issue := authTestIssue("PROJ-1", time.Now())
	issue.Properties = map[string]json.RawMessage{p.lastCheckKey(): json.RawMessage(`"garbage"`)}
	if got := p.filterActive([]jira.Issue{issue}); len(got) != 1 {
		t.Fatalf("active = %d issues", len(got))
	}
	if !strings.Contains(logs.String(), "lastCheck not a timestamp, treated as unset: PROJ-1") {
		t.Errorf("no clamp report for the candidate issue; log:\n%s", logs.String())
	}
}

// A failed read of the code hold fails the issue, so a held request is
// never skipped silently.
func TestRunSharedJira_CodeHoldReadFailureFailsIssue(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	r := newTargetRun(t, true, []string{codeRequest}, labelAdd("100", coordPerson, now.Add(-50*time.Minute), codeRequest))
	r.mc.propertyGetErr = map[string]error{holdsKey: errors.New("jira api: 500")}
	if err := r.p.Run(context.Background()); err == nil {
		t.Fatal("Run() succeeded")
	}
	if want := "WARNING: processing PROJ-1: read holds for PROJ-1: get holds property: jira api: 500"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs.String())
	}
}

// A hold older than the backfill window expires: it is cleared with a
// WARNING and nothing is replayed.
func TestRunSharedJira_ExpiredCodeHold(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	old := now.Add(-30 * time.Hour)
	r := newTargetRun(t, true, []string{codeRequest, label(coordTarget, selfRepo)},
		labelAdd("100", coordPerson, old, codeRequest),
		labelAdd("200", coordSelf, now.Add(-5*time.Minute), label(coordTarget, selfRepo)))
	r.p.opts.FirstPollBackfillWindow = 24 * time.Hour
	setCodeHold(r.mc, "PROJ-1", old)
	r.run(t)
	if len(r.p.dispatches) != 0 {
		t.Errorf("dispatched %v from an expired hold", dispatchedAgents(r.p))
	}
	if _, stored := storedCodeHold(t, r.mc, "PROJ-1"); stored {
		t.Error("expired hold not cleared")
	}
	if !strings.Contains(logs.String(), "WARNING: PROJ-1: a code request held since") || !strings.Contains(logs.String(), "so it is dropped") {
		t.Errorf("no expiry warning; log:\n%s", logs.String())
	}
}

// A hold stays until gating decides about the request: a cycle that finds
// no event to replay, or nothing at all, keeps it.
func TestRunSharedJira_HoldKeptWithoutADecision(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	held := now.Add(-50 * time.Minute)
	r := newTargetRun(t, true, []string{"unrouted"}, labelAdd("300", coordPerson, now.Add(-5*time.Minute), "unrouted"))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-10*time.Minute))
	setCodeHold(r.mc, "PROJ-1", held)
	r.run(t)
	if got, _ := storedCodeHold(t, r.mc, "PROJ-1"); !got.Equal(held) {
		t.Errorf("codeHold = %v, want it kept at %v", got, held)
	}
}

// Only the held request's own change is replayed: a later label addition
// already handled is not matched again.
func TestRunSharedJira_ReplaysOnlyTheHeldChange(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	held := now.Add(-50 * time.Minute)
	m := &countingMatcher{inner: shippedRequests}
	r := newTargetRun(t, true, []string{codeRequest, triageRequest},
		labelAdd("100", coordPerson, held, codeRequest),
		labelAdd("101", coordPerson, now.Add(-40*time.Minute), triageRequest),
		labelAdd("102", coordPerson, now.Add(-39*time.Minute), "other"))
	r.p.matcher = m
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-30*time.Minute))
	setCodeHold(r.mc, "PROJ-1", held)
	r.run(t)
	if !slices.Equal(m.labels, []string{codeRequest}) {
		t.Errorf("matched %v, want only the held request", m.labels)
	}
}

type countingMatcher struct {
	inner  EventMatcher
	labels []string
}

func (m *countingMatcher) Match(ctx context.Context, ev *normevent.Event) ([]DispatchRecord, error) {
	if ev.Transition.Label != nil {
		m.labels = append(m.labels, ev.Transition.Label.Name)
	}
	return m.inner.Match(ctx, ev)
}

// openedCodeMatcher routes an issue opened with the code request label to
// code, as a trigger on state labels would.
type openedCodeMatcher struct{}

func (openedCodeMatcher) Match(_ context.Context, ev *normevent.Event) ([]DispatchRecord, error) {
	if ev.Transition.Kind == normevent.TransitionOpened && slices.Contains(ev.State.Labels, codeRequest) {
		return []DispatchRecord{{Agent: agentCode, Role: agentCode, SourceRepo: ev.Repo, StatusRepo: ev.Repo}}, nil
	}
	return nil, nil
}

// A code request that no label addition made cannot be replayed, so with
// no target it is dropped with a WARNING instead of held.
func TestRunSharedJira_OpenedCodeRequestIsNotHeld(t *testing.T) {
	logs := captureLog(t)
	r := newTargetRun(t, true, []string{codeRequest})
	r.p.matcher = openedCodeMatcher{}
	delete(r.mc.properties["PROJ-1"], lastCheckPropertyKey("acme", "platform")) // a first poll emits opened
	r.run(t)
	if !strings.Contains(logs.String(), "a code request that did not come from adding a label cannot wait for a target") {
		t.Errorf("no warning; log:\n%s", logs.String())
	}
	if _, stored := storedCodeHold(t, r.mc, "PROJ-1"); stored {
		t.Error("an opened code request was held")
	}
}

// A code record the per-issue cap drops is not acted on: the hold is set,
// and the candidate: label is kept.
func TestRunSharedJira_CappedCodeRecordStaysHeld(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	requestAt := now.Add(-50 * time.Minute)
	tgt := label(coordTarget, selfRepo)
	r := newTargetRun(t, true, []string{codeRequest, ownCandidate, tgt},
		labelAdd("90", coordSelf, now.Add(-55*time.Minute), ownCandidate),
		labelAdd("100", coordPerson, requestAt, codeRequest),
		labelAdd("200", coordSelf, now.Add(-5*time.Minute), tgt))
	r.p.matcher = hugeCodeMatcher{}
	r.run(t)
	if len(r.p.dispatches) != 0 {
		t.Fatalf("dispatched %v; want the oversized record dropped", dispatchedAgents(r.p))
	}
	if got, _ := storedCodeHold(t, r.mc, "PROJ-1"); !got.Equal(requestAt) {
		t.Errorf("codeHold = %v, want the dropped request held at %v", got, requestAt)
	}
	if len(r.mc.removedLabels) != 0 {
		t.Errorf("removed %v for a request not acted on", r.mc.removedLabels)
	}
}

// hugeCodeMatcher routes the code request to a record too large for the
// per-issue output limit.
type hugeCodeMatcher struct{}

func (hugeCodeMatcher) Match(ctx context.Context, ev *normevent.Event) ([]DispatchRecord, error) {
	records, err := shippedRequests.Match(ctx, ev)
	for i := range records {
		records[i].EventPayload = json.RawMessage(`"` + strings.Repeat("x", 1<<20) + `"`)
	}
	return records, err
}

// A candidate: label another account added last is removed and added
// again, so the shared account becomes its last author.
func TestRunSharedJira_ReclaimsCandidateLabel(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newTargetRun(t, true, []string{codeRequest, ownCandidate},
		labelAdd("90", coordOther, now.Add(-55*time.Minute), ownCandidate),
		labelAdd("100", coordPerson, now.Add(-50*time.Minute), codeRequest))
	r.run(t)
	if want := []string{"PROJ-1 " + ownCandidate}; !slices.Equal(r.mc.removedLabels, want) || !slices.Equal(r.mc.addedLabels, want) {
		t.Errorf("removed %v, added %v; want the label removed and added again", r.mc.removedLabels, r.mc.addedLabels)
	}
}

// A cycle that only clears the hold, with no new activity to move lastCheck,
// does not count as committed, so the after-commit candidate: removal waits.
func TestRunSharedJira_HoldOnlyCommitKeepsCandidate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	requestAt := now.Add(-50 * time.Minute)
	tgt := label(coordTarget, selfRepo)
	r := newTargetRun(t, true, []string{codeRequest, ownCandidate, tgt},
		labelAdd("90", coordSelf, now.Add(-55*time.Minute), ownCandidate),
		labelAdd("100", coordPerson, requestAt, codeRequest),
		labelAdd("200", coordSelf, now.Add(-20*time.Minute), tgt))
	r.mc.searchResult[0].Fields.Updated = now.Add(-20 * time.Minute).Format(jiraTimeLayout)
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-15*time.Minute))
	setCodeHold(r.mc, "PROJ-1", requestAt)
	r.run(t)
	if got := dispatchedAgents(r.p); !slices.Equal(got, []string{"code"}) {
		t.Fatalf("dispatched %v, want the held request", got)
	}
	if _, stored := storedCodeHold(t, r.mc, "PROJ-1"); stored {
		t.Error("hold not cleared")
	}
	if len(r.mc.removedLabels) != 0 {
		t.Errorf("removed %v though lastCheck did not move", r.mc.removedLabels)
	}
}

// Without shared_jira, an issue with holds but no new activity is still read,
// so its holds are cleared in the first cycle with the setting off.
func TestRunSharedJira_IdleHeldIssueClearedWithoutTheSetting(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newTargetRun(t, false, []string{codeRequest}, labelAdd("100", coordPerson, now.Add(-50*time.Minute), codeRequest))
	setLastCheck(r.mc, "PROJ-1", "acme", "platform", now.Add(-time.Minute))
	setCodeHold(r.mc, "PROJ-1", now.Add(-50*time.Minute))
	r.run(t)
	if holds := storedHolds(t, r.mc, "PROJ-1"); len(holds) != 0 {
		t.Errorf("holds = %v, want them cleared", holds)
	}
	if got := dispatchedAgents(r.p); len(got) != 0 {
		t.Errorf("dispatched %v, want the held request not replayed", got)
	}
}
