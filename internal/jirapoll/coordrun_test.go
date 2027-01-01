package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

var leaseTarget = RunTarget{Forge: TargetForgeGitHub, Repo: "acme/platform"}

// leaseFixture is an issue whose triage step this repository leads: the
// request came 40 minutes ago and the poller recorded the run of the lead
// turn it took 20 minutes ago.
type leaseFixture struct {
	mc      *mockClient
	now     time.Time
	request time.Time
	leadAt  time.Time
	turn    RunTurn // the turn the run was dispatched for
}

func newLeaseFixture(t *testing.T) *leaseFixture {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	f := &leaseFixture{mc: newMockClient(), now: now, request: now.Add(-40 * time.Minute), leadAt: now.Add(-20 * time.Minute)}
	f.mc.myselfUser = &coordSelf
	f.mc.issues["PROJ-1"] = &jira.Issue{Key: "PROJ-1", Fields: jira.IssueFields{
		Created: now.Add(-time.Hour).Format(jiraTimeLayout),
		Labels:  []string{triageRequest, label(coordLead, selfRepo)},
	}}
	f.mc.changelog["PROJ-1"] = []jira.ChangelogEntry{
		labelAdd("100", coordPerson, f.request, triageRequest),
		labelAdd("101", coordSelf, f.leadAt, label(coordLead, selfRepo)),
	}
	setHold(f.mc, "PROJ-1", agentTriage, f.request)
	setHold(f.mc, "PROJ-1", runKey(agentTriage), f.leadAt)
	f.turn = RunTurn{Request: f.request, LeadAt: f.leadAt}
	return f
}

// byDispatchTime makes the run know its turn only by when its dispatch was
// created, as a GitLab pipeline does.
func (f *leaseFixture) byDispatchTime() { f.turn = RunTurn{DispatchedAt: f.leadAt.Add(time.Minute)} }

func (f *leaseFixture) check(t *testing.T) Lease {
	t.Helper()
	lease, err := CheckLease(context.Background(), f.mc, leaseTarget, "PROJ-1", agentTriage, f.turn, f.now)
	if err != nil {
		t.Fatalf("CheckLease() error = %v", err)
	}
	return lease
}

// The run's lease holds while its lead turn is the live lease, and its
// release removes the run's lead: label.
func TestCheckLease_HeldAndReleased(t *testing.T) {
	f := newLeaseFixture(t)
	lease := f.check(t)
	if !lease.Held || lease.Reason != "" {
		t.Fatalf("lease = %+v, want held", lease)
	}
	if err := lease.Release(context.Background(), f.mc); err != nil {
		t.Fatalf("Release() = %v", err)
	}
	if want := []string{"PROJ-1 " + label(coordLead, selfRepo)}; !slices.Equal(f.mc.removedLabels, want) {
		t.Errorf("removed %v, want %v", f.mc.removedLabels, want)
	}
}

// A run whose lease cannot be confirmed must not write: each case reads as
// not held, with the reason.
func TestCheckLease_NotHeld(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(f *leaseFixture)
		reason string
	}{
		{name: "the dispatch names no turn", setup: func(f *leaseFixture) { f.turn = RunTurn{} },
			reason: "the run's dispatch names no lead turn of the triage step on PROJ-1"},
		{name: "the run was for another turn", setup: func(f *leaseFixture) { f.turn.LeadAt = f.leadAt.Add(-time.Minute) },
			reason: "github.com/acme/platform no longer holds the lead of the triage step on PROJ-1"},
		{name: "the run was for an earlier turn of the same repository", setup: func(f *leaseFixture) {
			// The run of a turn whose lease ran out starts late, after the
			// same repository took the lead again.
			old := f.leadAt.Add(-leaseDuration - time.Minute)
			f.request = old.Add(-registrationWindow - time.Minute)
			f.mc.changelog["PROJ-1"] = []jira.ChangelogEntry{
				labelAdd("100", coordPerson, f.request, triageRequest),
				labelAdd("101", coordSelf, old, label(coordLead, selfRepo)),
				labelRemove("102", coordOther, old.Add(leaseDuration), label(coordLead, selfRepo)),
				labelAdd("103", coordSelf, f.leadAt, label(coordLead, selfRepo)),
			}
			f.turn = RunTurn{Request: f.request, LeadAt: old}
		}, reason: "no longer holds the lead"},
		{name: "no holds", setup: func(f *leaseFixture) {
			f.byDispatchTime()
			delete(f.mc.properties["PROJ-1"], holdsKey)
		}, reason: "the poller holds no step on PROJ-1"},
		{name: "no triage step", setup: func(f *leaseFixture) {
			f.byDispatchTime()
			delete(f.mc.properties["PROJ-1"], holdsKey)
			setHold(f.mc, "PROJ-1", agentCode, f.request)
		}, reason: "the poller holds no triage step on PROJ-1"},
		{name: "no recorded run", setup: func(f *leaseFixture) {
			f.byDispatchTime()
			delete(f.mc.properties["PROJ-1"], holdsKey)
			setHold(f.mc, "PROJ-1", agentTriage, f.request)
		}, reason: "the poller recorded no triage run for PROJ-1"},
		{name: "the recorded run was for another turn", setup: func(f *leaseFixture) {
			f.byDispatchTime()
			setHold(f.mc, "PROJ-1", runKey(agentTriage), f.leadAt.Add(-time.Minute))
		}, reason: "github.com/acme/platform no longer holds the lead of the triage step on PROJ-1"},
		{name: "dispatched before the recorded turn", setup: func(f *leaseFixture) {
			f.turn = RunTurn{DispatchedAt: f.leadAt.Add(-dispatchClockSkew - time.Minute)}
		}, reason: "before the triage lead turn of github.com/acme/platform on PROJ-1 began"},
		{name: "another repository leads", setup: func(f *leaseFixture) {
			f.mc.changelog["PROJ-1"] = slices.Insert(f.mc.changelog["PROJ-1"], 1,
				labelAdd("99", coordSelf, f.leadAt.Add(-time.Minute), label(coordLead, otherRepo)))
		}, reason: "no longer holds the lead"},
		{name: "the lead was added by another account", setup: func(f *leaseFixture) {
			f.mc.changelog["PROJ-1"][1].Author = coordOther
		}, reason: "if the run's Jira account is not the poller's"},
		{name: "the lead was removed", setup: func(f *leaseFixture) {
			f.mc.changelog["PROJ-1"] = append(f.mc.changelog["PROJ-1"], labelRemove("102", coordPerson, f.now.Add(-time.Minute), label(coordLead, selfRepo)))
			f.mc.issues["PROJ-1"].Fields.Labels = []string{triageRequest}
		}, reason: "no longer holds the lead"},
		{name: "the lease ends too soon", setup: func(f *leaseFixture) {
			f.now = f.leadAt.Add(leaseDuration - postScriptMargin + time.Second)
		}, reason: "the lead lease of github.com/acme/platform on PROJ-1 ends in 4m59s, too soon for the run's writes"},
		{name: "incomplete changelog", setup: func(f *leaseFixture) {
			f.mc.recheckChangelog = func(context.Context, string) ([]jira.ChangelogEntry, bool, error) {
				return f.mc.changelog["PROJ-1"], false, nil
			}
		}, reason: "the changelog of PROJ-1 could not be read to its end"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			tt.setup(f)
			lease := f.check(t)
			if lease.Held || !strings.Contains(lease.Reason, tt.reason) {
				t.Errorf("lease = %+v, want not held because %q", lease, tt.reason)
			}
			if err := lease.Release(context.Background(), f.mc); err == nil || len(f.mc.removedLabels) != 0 {
				t.Errorf("Release() = %v, removed %v; want refused", err, f.mc.removedLabels)
			}
		})
	}
}

// The run does not know the poller's backfill window, so a hold older than
// a day still names the step.
func TestCheckLease_OldHoldStillNamesTheStep(t *testing.T) {
	f := newLeaseFixture(t)
	f.byDispatchTime()
	f.request = f.now.Add(-30 * time.Hour)
	f.mc.changelog["PROJ-1"][0] = labelAdd("100", coordPerson, f.request, triageRequest)
	setHold(f.mc, "PROJ-1", agentTriage, f.request)
	if lease := f.check(t); !lease.Held {
		t.Errorf("lease = %+v, want held", lease)
	}
}

// A GitLab run reads the holds and lead: label of its GitLab identity.
func TestCheckLease_GitLab(t *testing.T) {
	f := newLeaseFixture(t)
	target := RunTarget{Forge: TargetForgeGitLab, Repo: "group/sub/proj", GitLabURL: "https://GitLab.example.com/"}
	gitlabKey := (&Poller{opts: target.options()}).holdsKey()
	if gitlabKey != "fullsend.poll.gitlab.gitlab%2Eexample%2Ecom.group/sub.proj.holds" {
		t.Fatalf("holds key %q", gitlabKey)
	}
	const id = "gitlab.example.com/group/sub/proj"
	f.mc.properties["PROJ-1"][gitlabKey] = f.mc.properties["PROJ-1"][holdsKey]
	delete(f.mc.properties["PROJ-1"], holdsKey)
	f.mc.changelog["PROJ-1"][1] = labelAdd("101", coordSelf, f.leadAt, label(coordLead, id))
	f.mc.issues["PROJ-1"].Fields.Labels = []string{triageRequest, label(coordLead, id)}
	f.byDispatchTime()
	lease, err := CheckLease(context.Background(), f.mc, target, "PROJ-1", agentTriage, f.turn, f.now)
	if err != nil || !lease.Held {
		t.Fatalf("CheckLease() = %+v, %v; want held", lease, err)
	}
	if err := lease.Release(context.Background(), f.mc); err != nil || !slices.Equal(f.mc.removedLabels, []string{"PROJ-1 lead:" + id}) {
		t.Errorf("Release() = %v, removed %v", err, f.mc.removedLabels)
	}
}

// A lease that cannot be read at all is an error.
func TestCheckLease_Errors(t *testing.T) {
	boom := errors.New("jira api: 500")
	tests := []struct {
		name   string
		target RunTarget
		setup  func(f *leaseFixture)
		want   string
	}{
		{name: "no repository identity", target: RunTarget{Forge: TargetForgeGitLab, Repo: "group/proj"}, want: "gives no valid coordination identity"},
		{name: "holds unreadable", setup: func(f *leaseFixture) {
			f.byDispatchTime()
			f.mc.propertyGetErr[holdsKey] = boom
		}, want: "get holds property: jira api: 500"},
		{name: "account unreadable", setup: func(f *leaseFixture) { f.mc.myselfErr = boom }, want: "get the Jira account: jira api: 500"},
		{name: "no account", setup: func(f *leaseFixture) { f.mc.myselfUser = nil }, want: "the Jira account has no account ID"},
		{name: "account without an ID", setup: func(f *leaseFixture) { f.mc.myselfUser = &jira.User{} }, want: "the Jira account has no account ID"},
		{name: "issue unreadable", setup: func(f *leaseFixture) { f.mc.issueErr["PROJ-1"] = boom }, want: "get issue PROJ-1: jira api: 500"},
		{name: "no issue", setup: func(f *leaseFixture) { delete(f.mc.issues, "PROJ-1") }, want: "get issue PROJ-1: no issue returned"},
		{name: "changelog unreadable", setup: func(f *leaseFixture) {
			f.mc.recheckChangelog = func(context.Context, string) ([]jira.ChangelogEntry, bool, error) { return nil, false, boom }
		}, want: "list changelog of PROJ-1: jira api: 500"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			if tt.setup != nil {
				tt.setup(f)
			}
			target := leaseTarget
			if tt.target.Forge != "" {
				target = tt.target
			}
			lease, err := CheckLease(context.Background(), f.mc, target, "PROJ-1", agentTriage, f.turn, f.now)
			if err == nil || !strings.Contains(err.Error(), tt.want) || lease.Held {
				t.Errorf("CheckLease() = %+v, %v; want error %q", lease, err, tt.want)
			}
		})
	}
}

// A release that Jira refuses returns its error.
func TestLeaseRelease_Error(t *testing.T) {
	f := newLeaseFixture(t)
	lease := f.check(t)
	f.mc.removeLabelErr = errors.New("jira api: 500")
	if err := lease.Release(context.Background(), f.mc); err == nil || err.Error() != "jira api: 500" {
		t.Errorf("Release() = %v", err)
	}
}

// A run that confirmed its lease does not release a newer turn: once its
// own lease ran out and the same repository took the lead again, Release
// refuses and removes nothing.
func TestLeaseRelease_RefusesANewerTurn(t *testing.T) {
	f := newLeaseFixture(t)
	lease := f.check(t)
	f.mc.changelog["PROJ-1"] = append(f.mc.changelog["PROJ-1"],
		labelRemove("102", coordPerson, f.now.Add(-time.Second), label(coordLead, selfRepo)),
		labelAdd("103", coordSelf, f.now, label(coordLead, selfRepo)))
	err := lease.Release(context.Background(), f.mc)
	if err == nil || !strings.Contains(err.Error(), "the lead lease ended before its release") || len(f.mc.removedLabels) != 0 {
		t.Errorf("Release() = %v, removed %v; want refused", err, f.mc.removedLabels)
	}
	f = newLeaseFixture(t)
	lease = f.check(t)
	f.mc.myselfErr = errors.New("jira api: 500")
	if err := lease.Release(context.Background(), f.mc); err == nil || !strings.Contains(err.Error(), "confirm the lead lease again") {
		t.Errorf("Release() = %v, want the re-check error", err)
	}
}

// The poller names a run's lead turn in its event payload, and the run reads
// it back for its own agent only.
func TestRunTurnPayload(t *testing.T) {
	request := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	leadAt := request.Add(20 * time.Minute)
	payload, err := withRunTurn(json.RawMessage(`{"type":"jira","_normalized_event":{"a":1}}`), agentTriage, request, leadAt)
	if err != nil {
		t.Fatalf("withRunTurn() = %v", err)
	}
	if !strings.Contains(string(payload), `"_normalized_event":{"a":1}`) {
		t.Errorf("payload %s lost its members", payload)
	}
	got, ok := ParseRunTurn(payload, agentTriage)
	if !ok || !got.Request.Equal(request) || !got.LeadAt.Equal(leadAt) {
		t.Errorf("ParseRunTurn() = %+v, %v", got, ok)
	}
	if _, ok := ParseRunTurn(payload, "repo-finder"); ok {
		t.Error("ParseRunTurn() named a turn for another agent")
	}
	for _, bad := range []string{`{}`, `not json`, `{"_coordination":{"agent":"triage","request":"x","lead_at":"2026-12-01T10:20:00Z"}}`, `{"_coordination":{"agent":"triage","request":"2026-12-01T10:00:00Z","lead_at":"x"}}`} {
		if _, ok := ParseRunTurn([]byte(bad), agentTriage); ok {
			t.Errorf("ParseRunTurn(%s) named a turn", bad)
		}
	}
	for _, bad := range []string{`[]`, `null`, `oops`} {
		if _, err := withRunTurn(json.RawMessage(bad), agentTriage, request, leadAt); err == nil {
			t.Errorf("withRunTurn(%s) succeeded", bad)
		}
	}
}

// Stop explains the stop first, then records it for this step and removes
// the run's lead: label; it refuses when the turn is no longer held.
func TestLeaseStop(t *testing.T) {
	f := newLeaseFixture(t)
	lease := f.check(t)
	if err := lease.Stop(context.Background(), f.mc, "a reason"); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if len(f.mc.postedComments) != 1 || !strings.Contains(f.mc.postedComments[0].body, "a reason") {
		t.Fatalf("posted %+v", f.mc.postedComments)
	}
	var mark stopMark
	if err := json.Unmarshal(f.mc.postedComments[0].properties[0].Value, &mark); err != nil || mark.Agent != agentTriage || mark.Step != formatHold(f.request) {
		t.Errorf("stop mark = %+v, %v", mark, err)
	}
	if !slices.Equal(f.mc.addedLabels, []string{"PROJ-1 fs:triage:needs-human"}) ||
		!slices.Equal(f.mc.removedLabels, []string{"PROJ-1 fs:triage:needs-human", "PROJ-1 " + label(coordLead, selfRepo)}) {
		t.Errorf("added %v, removed %v", f.mc.addedLabels, f.mc.removedLabels)
	}

	for _, tt := range []struct {
		name  string
		setup func(f *leaseFixture)
		want  string
	}{
		{"comment fails", func(f *leaseFixture) { f.mc.createCommentErr = errors.New("boom") }, "explain the stop: boom"},
		{"label fails", func(f *leaseFixture) { f.mc.addLabelErr = errors.New("boom") }, "add fs:triage:needs-human: boom"},
		{"remove fails", func(f *leaseFixture) { f.mc.removeLabelErr = errors.New("boom") }, "remove an earlier fs:triage:needs-human: boom"},
		{"re-check fails", func(f *leaseFixture) { f.mc.myselfErr = errors.New("boom") }, "confirm the lead lease again"},
		{"turn lost", func(f *leaseFixture) {
			f.mc.changelog["PROJ-1"] = append(f.mc.changelog["PROJ-1"], labelRemove("102", coordPerson, f.now.Add(-time.Second), label(coordLead, selfRepo)))
		}, "the lead lease ended before the stop"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			lease := f.check(t)
			tt.setup(f)
			if err := lease.Stop(context.Background(), f.mc, "r"); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Stop() = %v, want %q", err, tt.want)
			}
		})
	}
	if err := (Lease{}).Stop(context.Background(), newMockClient(), "r"); err == nil {
		t.Error("Stop() of a lease not held succeeded")
	}
}

// A step's candidates are those the shared account registered before its
// registration closed.
func TestStepCandidates(t *testing.T) {
	f := newLeaseFixture(t)
	f.mc.changelog["PROJ-1"] = append(f.mc.changelog["PROJ-1"],
		labelAdd("110", coordSelf, f.request.Add(time.Minute), label(coordCandidate, selfRepo)),
		labelAdd("111", coordSelf, f.request.Add(2*time.Minute), label(coordCandidate, otherRepo)),
		labelAdd("112", coordOther, f.request.Add(3*time.Minute), label(coordCandidate, "github.com/acme/foreign")),
		labelAdd("113", coordSelf, f.request.Add(registrationWindow+time.Minute), label(coordCandidate, "github.com/acme/late")))
	f.mc.issues["PROJ-1"].Fields.Labels = append(f.mc.issues["PROJ-1"].Fields.Labels,
		label(coordCandidate, selfRepo), label(coordCandidate, otherRepo), label(coordCandidate, "github.com/acme/foreign"), label(coordCandidate, "github.com/acme/late"))
	got, err := StepCandidates(context.Background(), f.mc, leaseTarget, "PROJ-1", agentTriage, time.Time{})
	if err != nil {
		t.Fatalf("StepCandidates() error = %v", err)
	}
	if want := []string{otherRepo, selfRepo}; !slices.Equal(got, want) {
		t.Errorf("StepCandidates() = %v, want %v", got, want)
	}
}

// A repo-finder step reads from its own hold keys: the run checks its lease
// and reads its candidates there, and triage's keys do not stand in.
func TestRepoFinderStepHolds(t *testing.T) {
	f := newLeaseFixture(t)
	delete(f.mc.properties["PROJ-1"], holdsKey)
	setHold(f.mc, "PROJ-1", agentRepoFinder, f.request)
	setHold(f.mc, "PROJ-1", runKey(agentRepoFinder), f.leadAt)
	f.mc.changelog["PROJ-1"] = append(f.mc.changelog["PROJ-1"],
		labelAdd("110", coordSelf, f.request.Add(time.Minute), label(coordCandidate, selfRepo)))
	f.mc.issues["PROJ-1"].Fields.Labels = append(f.mc.issues["PROJ-1"].Fields.Labels, label(coordCandidate, selfRepo))
	lease, err := CheckLease(context.Background(), f.mc, leaseTarget, "PROJ-1", agentRepoFinder, RunTurn{Request: f.request, LeadAt: f.leadAt}, f.now)
	if err != nil || !lease.Held {
		t.Fatalf("CheckLease(repo-finder) = %+v, %v; want held", lease, err)
	}
	got, err := StepCandidates(context.Background(), f.mc, leaseTarget, "PROJ-1", agentRepoFinder, time.Time{})
	if err != nil || !slices.Equal(got, []string{selfRepo}) {
		t.Errorf("StepCandidates(repo-finder) = %v, %v", got, err)
	}
	f.byDispatchTime()
	if lease := f.check(t); lease.Held {
		t.Errorf("triage lease = %+v, want not held under repo-finder's keys", lease)
	}
}

func TestStepCandidates_Errors(t *testing.T) {
	boom := errors.New("jira api: 500")
	tests := []struct {
		name  string
		setup func(f *leaseFixture)
		want  string
	}{
		{name: "no holds", setup: func(f *leaseFixture) { delete(f.mc.properties["PROJ-1"], holdsKey) }, want: "the poller holds no step on PROJ-1"},
		{name: "no step", setup: func(f *leaseFixture) {
			delete(f.mc.properties["PROJ-1"], holdsKey)
			setHold(f.mc, "PROJ-1", agentCode, f.request)
		}, want: "the poller holds no triage step on PROJ-1"},
		{name: "holds unreadable", setup: func(f *leaseFixture) { f.mc.propertyGetErr[holdsKey] = boom }, want: "get holds property"},
		{name: "account unreadable", setup: func(f *leaseFixture) { f.mc.myselfErr = boom }, want: "get the Jira account"},
		{name: "no account", setup: func(f *leaseFixture) { f.mc.myselfUser = nil }, want: "no account ID"},
		{name: "issue unreadable", setup: func(f *leaseFixture) { f.mc.issueErr["PROJ-1"] = boom }, want: "get issue PROJ-1"},
		{name: "no issue", setup: func(f *leaseFixture) { delete(f.mc.issues, "PROJ-1") }, want: "no issue returned"},
		{name: "changelog unreadable", setup: func(f *leaseFixture) {
			f.mc.recheckChangelog = func(context.Context, string) ([]jira.ChangelogEntry, bool, error) { return nil, false, boom }
		}, want: "list changelog"},
		{name: "incomplete changelog", setup: func(f *leaseFixture) {
			f.mc.recheckChangelog = func(context.Context, string) ([]jira.ChangelogEntry, bool, error) { return nil, false, nil }
		}, want: "could not be read to its end"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLeaseFixture(t)
			tt.setup(f)
			if _, err := StepCandidates(context.Background(), f.mc, leaseTarget, "PROJ-1", agentTriage, time.Time{}); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("StepCandidates() = %v, want %q", err, tt.want)
			}
		})
	}
}

// An old hold still names the step's request.
func TestStepCandidates_OldHold(t *testing.T) {
	f := newLeaseFixture(t)
	old := f.now.Add(-30 * time.Hour)
	setHold(f.mc, "PROJ-1", agentTriage, old)
	f.mc.changelog["PROJ-1"] = append(f.mc.changelog["PROJ-1"], labelAdd("110", coordSelf, old.Add(time.Minute), label(coordCandidate, selfRepo)))
	f.mc.issues["PROJ-1"].Fields.Labels = append(f.mc.issues["PROJ-1"].Fields.Labels, label(coordCandidate, selfRepo))
	if got, err := StepCandidates(context.Background(), f.mc, leaseTarget, "PROJ-1", agentTriage, time.Time{}); err != nil || !slices.Equal(got, []string{selfRepo}) {
		t.Errorf("StepCandidates() = %v, %v", got, err)
	}
}

func TestExportedLabelHelpers(t *testing.T) {
	if id, err := RepositoryIdentity(leaseTarget); err != nil || id != selfRepo {
		t.Errorf("RepositoryIdentity() = %q, %v", id, err)
	}
	if !ValidRepositoryIdentity(selfRepo) || ValidRepositoryIdentity("acme") {
		t.Error("ValidRepositoryIdentity misjudged")
	}
	if l, err := TargetLabel(selfRepo); err != nil || l != "target:"+selfRepo {
		t.Errorf("TargetLabel() = %q, %v", l, err)
	}
	if got := NeedsHumanLabel("repo-finder"); got != "fs:repo-finder:needs-human" {
		t.Errorf("NeedsHumanLabel() = %q", got)
	}
	if !IsReservedLabel("Lead:github.com/acme/app") || !IsReservedLabel("force-target:x") || IsReservedLabel("fs:repo-finder:needs-human") {
		t.Error("IsReservedLabel misjudged")
	}
}

// A step named by its request reads no holds, and ConfirmTurn asks for no
// margin.
func TestStepCandidates_ByRequest(t *testing.T) {
	f := newLeaseFixture(t)
	delete(f.mc.properties["PROJ-1"], holdsKey)
	f.mc.changelog["PROJ-1"] = append(f.mc.changelog["PROJ-1"], labelAdd("110", coordSelf, f.request.Add(time.Minute), label(coordCandidate, selfRepo)))
	f.mc.issues["PROJ-1"].Fields.Labels = append(f.mc.issues["PROJ-1"].Fields.Labels, label(coordCandidate, selfRepo))
	if got, err := StepCandidates(context.Background(), f.mc, leaseTarget, "PROJ-1", agentTriage, f.request); err != nil || !slices.Equal(got, []string{selfRepo}) {
		t.Errorf("StepCandidates() = %v, %v", got, err)
	}
	late := f.leadAt.Add(leaseDuration - time.Minute)
	if lease, err := ConfirmTurn(context.Background(), f.mc, leaseTarget, "PROJ-1", agentTriage, f.turn, late); err != nil || !lease.Held {
		t.Errorf("ConfirmTurn() a minute before the lease ends = %+v, %v; want held", lease, err)
	}
}

// A triage step that waited for the repo-finder step starts when that step
// ended (triage:start): the repo-finder lead turn before it belongs to the
// other step, and does not end the triage step's lease.
func TestCheckLease_WaitedStepStart(t *testing.T) {
	f := newLeaseFixture(t)
	f.request = f.now.Add(-3 * time.Hour)
	finderLead := label(coordLead, selfRepo)
	f.mc.changelog["PROJ-1"] = []jira.ChangelogEntry{
		labelAdd("100", coordPerson, f.request, triageRequest),
		labelAdd("101", coordSelf, f.now.Add(-100*time.Minute), finderLead),
		labelRemove("102", coordSelf, f.now.Add(-90*time.Minute), finderLead),
		labelAdd("103", coordSelf, f.leadAt, finderLead),
	}
	setHold(f.mc, "PROJ-1", agentTriage, f.request)
	f.byDispatchTime() // the step's start comes from the holds
	if lease := f.check(t); lease.Held {
		t.Fatalf("without triage:start: lease = %+v, want the released repo-finder turn to end the step", lease)
	}
	setHold(f.mc, "PROJ-1", startKey(agentTriage), f.now.Add(-40*time.Minute))
	if lease := f.check(t); !lease.Held {
		t.Errorf("with triage:start: lease = %+v, want held", lease)
	}
	// A run whose dispatch names its turn carries the step's start.
	f.turn = RunTurn{Request: f.now.Add(-40 * time.Minute), LeadAt: f.leadAt}
	if lease := f.check(t); !lease.Held {
		t.Errorf("turn from the dispatch: lease = %+v, want held", lease)
	}
}
