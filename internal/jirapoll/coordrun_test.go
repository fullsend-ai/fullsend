package jirapoll

import (
	"context"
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
	return f
}

func (f *leaseFixture) check(t *testing.T) Lease {
	t.Helper()
	lease, err := CheckLease(context.Background(), f.mc, leaseTarget, "PROJ-1", agentTriage, f.now)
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
		{name: "no holds", setup: func(f *leaseFixture) { delete(f.mc.properties["PROJ-1"], holdsKey) },
			reason: "the poller holds no step on PROJ-1"},
		{name: "no triage step", setup: func(f *leaseFixture) {
			delete(f.mc.properties["PROJ-1"], holdsKey)
			setHold(f.mc, "PROJ-1", agentCode, f.request)
		}, reason: "the poller holds no triage step on PROJ-1"},
		{name: "no recorded run", setup: func(f *leaseFixture) {
			delete(f.mc.properties["PROJ-1"], holdsKey)
			setHold(f.mc, "PROJ-1", agentTriage, f.request)
		}, reason: "the poller recorded no triage run for PROJ-1"},
		{name: "the run was for another turn", setup: func(f *leaseFixture) {
			setHold(f.mc, "PROJ-1", runKey(agentTriage), f.leadAt.Add(-time.Minute))
		}, reason: "github.com/acme/platform no longer holds the lead of the triage step on PROJ-1"},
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
	lease, err := CheckLease(context.Background(), f.mc, target, "PROJ-1", agentTriage, f.now)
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
		{name: "holds unreadable", setup: func(f *leaseFixture) { f.mc.propertyGetErr[holdsKey] = boom }, want: "get holds property: jira api: 500"},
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
			lease, err := CheckLease(context.Background(), f.mc, target, "PROJ-1", agentTriage, f.now)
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
