package jirapoll

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// refusingMatcher is a stubMatcher that also reports refusals, as the CEL
// matcher does for a label add whose agents the actor may not start.
type refusingMatcher struct {
	stubMatcher
	refused []string
	err     error
	calls   int
}

func (m *refusingMatcher) RefusedAgents(e *normevent.Event) ([]string, error) {
	m.calls++
	// Like jiradispatch.Matcher, it answers only a person's label add.
	if e.Actor.Kind != normevent.ActorHuman || e.Transition.Label == nil || e.Transition.Label.Action != "added" {
		return nil, nil
	}
	return m.refused, m.err
}

func refusalTestPoller(mc *mockClient, m EventMatcher, t *testing.T) *Poller {
	// The poller reads an issue again before it removes a label, and
	// removes it only while the issue is in a project it polls.
	for _, issue := range mc.searchResult {
		issue.Fields.Project = &jira.ProjectRef{Key: "PROJ"}
		mc.issues[issue.Key] = &issue
	}
	return newTestPoller(mc, m, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
	})
}

// TestRun_RemovesRefusedLabelAfterCommit pins ADR 0096's answer to a
// refused label request: Run removes the label after it commits the
// issue's checkpoint, and not when that commit fails. A label that cannot
// be removed is a warning, and a label that starts an agent is not checked.
func TestRun_RemovesRefusedLabelAfterCommit(t *testing.T) {
	tests := []struct {
		name        string
		matcher     *refusingMatcher
		setup       func(*mockClient, *Poller)
		wantErr     bool
		wantRemoved []string
		wantLog     string
		wantCalls   int
	}{
		{
			name:        "refused label removed",
			matcher:     &refusingMatcher{refused: []string{"code"}},
			wantRemoved: []string{"PROJ-123 ready-to-code"},
			wantLog:     `WARNING: 557058:abc123def456 may not start code, so label "ready-to-code" is not on PROJ-123`,
			wantCalls:   1,
		},
		{
			name:    "checkpoint not committed",
			matcher: &refusingMatcher{refused: []string{"code"}},
			setup: func(mc *mockClient, p *Poller) {
				mc.propertySetErr[p.lastCheckKey()] = errors.New("write refused")
			},
			wantErr:   true,
			wantCalls: 1,
		},
		{
			name:    "removal fails",
			matcher: &refusingMatcher{refused: []string{"code"}},
			setup: func(mc *mockClient, _ *Poller) {
				mc.removeLabelErr = errors.New("boom")
			},
			wantRemoved: []string{"PROJ-123 ready-to-code"},
			wantLog:     `WARNING: 557058:abc123def456 may not start code, and removing label "ready-to-code" from PROJ-123 failed: boom`,
			wantCalls:   1,
		},
		{
			name:      "nothing refused",
			matcher:   &refusingMatcher{},
			wantCalls: 1,
		},
		{
			name:      "refusal check fails",
			matcher:   &refusingMatcher{refused: []string{"code"}, err: errors.New("bad event")},
			wantLog:   "for a refused request: bad event (the label stays on)",
			wantCalls: 1,
		},
		{
			name:    "another repo's account has a bot display name",
			matcher: &refusingMatcher{refused: []string{"code"}},
			setup: func(mc *mockClient, _ *Poller) {
				mc.changelog["PROJ-123"][0].Author = jira.User{
					AccountID: "frontend-account", AccountType: "atlassian", DisplayName: "Frontend Bot",
				}
			},
		},
		{
			name:    "label starts an agent",
			matcher: &refusingMatcher{stubMatcher: stubMatcher{agents: []string{"code"}}, refused: []string{"code"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			mc := withLabelAdded(noMatchClient("thanks"), "ready-to-code")
			p := refusalTestPoller(mc, tt.matcher, t)
			if tt.setup != nil {
				tt.setup(mc, p)
			}
			if err := p.Run(context.Background()); (err != nil) != tt.wantErr {
				t.Fatalf("Run() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got, want := strings.Join(mc.removedLabels, ","), strings.Join(tt.wantRemoved, ","); got != want {
				t.Errorf("removed labels = %q, want %q", got, want)
			}
			if tt.matcher.calls != tt.wantCalls {
				t.Errorf("RefusedAgents calls = %d, want %d", tt.matcher.calls, tt.wantCalls)
			}
			if tt.wantLog != "" && !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log missing %q:\n%s", tt.wantLog, logs.String())
			}
		})
	}
}

// TestRun_RefusedLabelChangedLaterStaysOn pins that only a label's last
// change is answered: when anyone, a bot or fullsend itself included,
// changed the label after a refused add in the changelog the cycle reads,
// the poller removes nothing and logs no refusal.
func TestRun_RefusedLabelChangedLaterStaysOn(t *testing.T) {
	at := time.Now().Truncate(time.Second)
	const person, self = "557058:abc123def456", "poller-service-account"
	added := func(id, author string, ago time.Duration) jira.ChangelogEntry {
		return authTestLabelAdded(id, author, "ready-to-code", at.Add(-ago))
	}
	removed := func(id, author string, ago time.Duration) jira.ChangelogEntry {
		e := added(id, author, ago)
		e.Items[0].FromString, e.Items[0].ToString = "ready-to-code", ""
		return e
	}
	tests := []struct {
		name  string
		later []jira.ChangelogEntry
		want  string
	}{
		{name: "nothing later", want: "PROJ-123 ready-to-code"},
		{name: "the person removes it", later: []jira.ChangelogEntry{removed("2", person, 2*time.Second)}},
		{name: "fullsend removed it in an earlier cycle", later: []jira.ChangelogEntry{removed("2", self, 2*time.Second)}},
		{name: "a bot adds it back", later: []jira.ChangelogEntry{removed("2", person, 2*time.Second), added("3", self, time.Second)}},
		{name: "a bot adds it back in the same second", later: []jira.ChangelogEntry{removed("2", person, 3*time.Second), added("3", self, 2500*time.Millisecond)}},
		{name: "the person adds it back in the same second", later: []jira.ChangelogEntry{removed("2", person, 2800*time.Millisecond), added("3", person, 2500*time.Millisecond)}, want: "PROJ-123 ready-to-code"},
		{name: "a bot adds it back at the same timestamp", later: []jira.ChangelogEntry{removed("2", person, 3*time.Second), added("3", self, 3*time.Second)}},
		{name: "the person adds it again", later: []jira.ChangelogEntry{removed("2", person, 2*time.Second), added("3", person, time.Second)}, want: "PROJ-123 ready-to-code"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			mc := noMatchClient("thanks")
			mc.changelog["PROJ-123"] = append([]jira.ChangelogEntry{added("1", person, 3*time.Second)}, tt.later...)
			if err := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t).Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			if got := strings.Join(mc.removedLabels, ","); got != tt.want {
				t.Errorf("removed labels = %q, want %q", got, tt.want)
			}
			if tt.want == "" && strings.Contains(logs.String(), "may not start") {
				t.Errorf("logged a refusal for a request a later change in the read replaced:\n%s", logs.String())
			}
		})
	}
}

// TestRun_RefusedLabelCheckedBeforeRemoval pins that the poller reads the
// issue and its changelog again just before it removes a refused label, and
// removes the label only while the issue is in a project it polls and the
// whole changelog shows the request as the label's last change. The order
// of the entries decides, also within one second: a change of the label
// after the request, read in the cycle or made after the read, leaves the
// label as it is, and so do an issue moved to another project, a history
// cut short, a read that fails and a request without a changelog ID. A
// change of another label does not count, and a label taken off after the
// request is reported as off.
func TestRun_RefusedLabelCheckedBeforeRemoval(t *testing.T) {
	at := time.Now().Truncate(time.Second)
	const person, self, other = "557058:abc123def456", "poller-service-account", "557058:fedcba654321"
	added := func(id, author string, after time.Duration) jira.ChangelogEntry {
		return authTestLabelAdded(id, author, "ready-to-code", at.Add(after))
	}
	removed := func(id, author string, after time.Duration) jira.ChangelogEntry {
		e := added(id, author, after)
		e.Items[0].FromString, e.Items[0].ToString = "ready-to-code", ""
		return e
	}
	otherLabel := added("2", other, time.Second)
	otherLabel.Items[0].FromString, otherLabel.Items[0].ToString = "ready-to-code", "ready-to-code triaged"
	request := added("1", person, 0)
	const isOff = `may not start code, so label "ready-to-code" is not on PROJ-123`
	const notLast = `label "ready-to-code" stays on PROJ-123: the request is not the label's last change`
	const notPolled = `label "ready-to-code" stays on PROJ-123: the issue is not in a project this poll reads`
	tests := []struct {
		name     string
		read     []jira.ChangelogEntry // the changelog the cycle reads; nil means the request alone
		later    []jira.ChangelogEntry // entries Jira records after the cycle read the changelog
		cut      bool                  // the page cap stops the second read
		err      error                 // the second read fails
		issue    func(*jira.Issue)     // changes the issue Jira returns when it is read again
		issueErr error                 // reading the issue again fails
		want     string
		wantLog  string
	}{
		{name: "unchanged", want: "PROJ-123 ready-to-code", wantLog: isOff},
		{name: "another label changes after the read", later: []jira.ChangelogEntry{otherLabel}, want: "PROJ-123 ready-to-code", wantLog: isOff},
		{name: "someone takes it off after the read", later: []jira.ChangelogEntry{removed("2", other, time.Second)}, wantLog: isOff},
		{name: "a bot adds it back after the read, in the same second", later: []jira.ChangelogEntry{removed("2", person, 0), added("3", self, 0)}, wantLog: notLast},
		{name: "a person adds it back after the read", later: []jira.ChangelogEntry{removed("2", person, time.Second), added("3", other, 2*time.Second)}, wantLog: notLast},
		{name: "another person adds it back at the same timestamp", read: []jira.ChangelogEntry{request, removed("2", person, 0), added("3", other, 0)}, want: "PROJ-123 ready-to-code", wantLog: other + " " + isOff},
		{name: "a bot adds it back later in the same second, before the read", read: []jira.ChangelogEntry{request, removed("2", person, 100*time.Millisecond), added("3", self, 200*time.Millisecond)}},
		{name: "fullsend removed it earlier in the same second", read: []jira.ChangelogEntry{removed("0", self, 0), request}, want: "PROJ-123 ready-to-code"},
		{name: "request without a changelog ID", read: []jira.ChangelogEntry{added("", person, 0)}, wantLog: notLast},
		{name: "history cut short by the page cap", cut: true, wantLog: `stays on PROJ-123: the issue's history is too long to read in full`},
		{name: "second read fails", err: errors.New("boom"), wantLog: `label "ready-to-code" stays on PROJ-123: boom`},
		{name: "the issue moved to a project this poll does not read", issue: func(i *jira.Issue) { i.Fields.Project = &jira.ProjectRef{Key: "OTHER"} }, wantLog: notPolled},
		{name: "Jira reports no project", issue: func(i *jira.Issue) { i.Fields.Project = nil }, wantLog: notPolled},
		{name: "reading the issue again fails", issueErr: errors.New("gone"), wantLog: `label "ready-to-code" stays on PROJ-123: gone`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			mc := noMatchClient("thanks")
			read := tt.read
			if read == nil {
				read = []jira.ChangelogEntry{request}
			}
			mc.changelog["PROJ-123"] = read
			mc.recheckChangelog = func(context.Context, string) ([]jira.ChangelogEntry, bool, error) {
				return slices.Concat(read, tt.later), !tt.cut, tt.err
			}
			p := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t)
			if tt.issue != nil {
				tt.issue(mc.issues["PROJ-123"])
			}
			mc.issueErr["PROJ-123"] = tt.issueErr
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			if got := strings.Join(mc.removedLabels, ","); got != tt.want {
				t.Errorf("removed labels = %q, want %q", got, tt.want)
			}
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log missing %q:\n%s", tt.wantLog, logs.String())
			}
		})
	}
}

// Run the whole subtest on the same clock, including the Jira timestamps
// in the fixtures, the checkpoint write and the poller's context deadlines.
func runWithFakeTime(t *testing.T, name string, test func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
}

// TestRun_RemovesRefusedLabelsAfterAllCommits pins that the removals wait
// for every checkpoint commit and that a Jira that hangs holds them back by
// at most RemoveLabelTimeout for each, the reads that check it included,
// and RemoveLabelsTimeout for all of them, so a hanging removal holds back
// no commit and cannot run the poll job out of time before the dispatch
// records are saved. Once the shared bound runs out, the labels left are
// not sent to Jira.
func TestRun_RemovesRefusedLabelsAfterAllCommits(t *testing.T) {
	tests := []struct {
		name         string
		each, all    time.Duration
		wantElapsed  time.Duration
		recheckHangs bool // the changelog read that checks the removal hangs, not the removal
		calls        int
		wantLogs     []string
	}{
		{
			name: "each removal bounded", each: time.Second, all: 5 * time.Second,
			wantElapsed: 2 * time.Second, calls: 2,
			wantLogs: []string{
				`removing label "ready-to-code" from PROJ-123 failed: context deadline exceeded`,
				`removing label "ready-to-code" from PROJ-124 failed: context deadline exceeded`,
			},
		},
		{
			name: "each check bounded", each: time.Second, all: 5 * time.Second,
			wantElapsed: 2 * time.Second, recheckHangs: true,
			wantLogs: []string{
				`label "ready-to-code" stays on PROJ-123: context deadline exceeded`,
				`label "ready-to-code" stays on PROJ-124: context deadline exceeded`,
			},
		},
		{
			name: "all removals bounded together", each: 5 * time.Second, all: time.Second,
			wantElapsed: time.Second, calls: 1,
			wantLogs: []string{
				`removing label "ready-to-code" from PROJ-123 failed: context deadline exceeded`,
				`label "ready-to-code" stays on PROJ-124: no time was left to remove it (context deadline exceeded)`,
			},
		},
	}
	for _, tt := range tests {
		runWithFakeTime(t, tt.name, func(t *testing.T) {
			logs := captureLog(t)
			mc := withLabelAdded(noMatchClient("thanks"), "ready-to-code")
			other := mc.searchResult[0]
			other.ID, other.Key = "10043", "PROJ-124"
			mc.searchResult = append(mc.searchResult, other)
			mc.comments["PROJ-124"] = mc.comments["PROJ-123"]
			mc.changelog["PROJ-124"] = mc.changelog["PROJ-123"]
			p := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t)
			p.opts.RemoveLabelTimeout, p.opts.RemoveLabelsTimeout = tt.each, tt.all
			if tt.recheckHangs {
				mc.recheckChangelog = func(ctx context.Context, _ string) ([]jira.ChangelogEntry, bool, error) {
					select {
					case <-ctx.Done():
						return nil, false, ctx.Err()
					case <-time.After(3 * time.Second):
						return nil, false, errors.New("the check was not cut off")
					}
				}
			}
			calls := 0
			mc.removeLabelHook = func(ctx context.Context) error {
				calls++
				if mc.properties["PROJ-124"][p.lastCheckKey()] == nil {
					t.Error("label removed before PROJ-124's checkpoint was committed")
				}
				<-ctx.Done()
				return ctx.Err()
			}
			start := time.Now()
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			if took := time.Since(start); took != tt.wantElapsed {
				t.Errorf("Run took %v, want %v", took, tt.wantElapsed)
			}
			if calls != tt.calls {
				t.Errorf("RemoveIssueLabel called %d times, want %d", calls, tt.calls)
			}
			for _, want := range tt.wantLogs {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("log missing %q:\n%s", want, logs.String())
				}
			}
		})
	}
}

// TestRun_RefusedLabelRemovalsStopAfterReadingBudget pins that the removals
// stop RemoveLabelsTimeout after the cycle's reading budget: commits that
// end within that time leave time to remove a label, and commits that run
// past it leave none, so the label stays on with a WARNING.
func TestRun_RefusedLabelRemovalsStopAfterReadingBudget(t *testing.T) {
	tests := []struct {
		name                string
		budget, all, commit time.Duration
		want, wantLog       string
	}{
		{name: "commits end within the time after the budget", budget: time.Second, all: 2 * time.Second, commit: 2 * time.Second, want: "PROJ-123 ready-to-code", wantLog: `so label "ready-to-code" is not on PROJ-123`},
		{name: "commits run past it", budget: time.Second, all: 2 * time.Second, commit: 4 * time.Second, wantLog: `label "ready-to-code" stays on PROJ-123: no time was left to remove it`},
	}
	for _, tt := range tests {
		runWithFakeTime(t, tt.name, func(t *testing.T) {
			logs := captureLog(t)
			mc := withLabelAdded(noMatchClient("thanks"), "ready-to-code")
			p := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t)
			p.opts.CycleTimeLimit, p.opts.RemoveLabelsTimeout = tt.budget, tt.all
			mc.setPropertyHook = func(_, propKey string) {
				if propKey == p.lastCheckKey() {
					time.Sleep(tt.commit)
				}
			}
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			if got := strings.Join(mc.removedLabels, ","); got != tt.want {
				t.Errorf("removed labels = %q, want %q", got, tt.want)
			}
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("log missing %q:\n%s", tt.wantLog, logs.String())
			}
		})
	}
}

// TestRun_RemovesEachRefusedLabelOfAnIssue pins that the last-change check
// is per label: Jira records fullsend's removal of one refused label as a
// labels change, and that change leaves the other refused label's request
// its last change, so both labels come off.
func TestRun_RemovesEachRefusedLabelOfAnIssue(t *testing.T) {
	at := time.Now().Truncate(time.Second)
	entry := func(id, from, to string, after time.Duration) jira.ChangelogEntry {
		e := authTestLabelAdded(id, "557058:abc123def456", "", at.Add(after))
		e.Items[0].FromString, e.Items[0].ToString = from, to
		return e
	}
	tests := []struct {
		name string
		read []jira.ChangelogEntry
	}{
		{name: "added one after the other", read: []jira.ChangelogEntry{entry("1", "", "ready-to-code", -2*time.Second), entry("2", "ready-to-code", "ready-to-code ready-for-review", -time.Second)}},
		{name: "added together", read: []jira.ChangelogEntry{entry("1", "", "ready-to-code ready-for-review", -time.Second)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captureLog(t)
			mc := noMatchClient("thanks")
			mc.changelog["PROJ-123"] = slices.Clone(tt.read)
			on := []string{"ready-to-code", "ready-for-review"}
			mc.removeLabelHook = func(context.Context) error {
				removed := strings.TrimPrefix(mc.removedLabels[len(mc.removedLabels)-1], "PROJ-123 ")
				left := slices.DeleteFunc(slices.Clone(on), func(l string) bool { return l == removed })
				mc.changelog["PROJ-123"] = append(mc.changelog["PROJ-123"], entry(fmt.Sprintf("r%d", len(mc.removedLabels)), strings.Join(on, " "), strings.Join(left, " "), 0))
				on = left
				return nil
			}
			if err := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t).Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			// Labels added together come off in either order.
			if got, want := slices.Sorted(slices.Values(mc.removedLabels)), []string{"PROJ-123 ready-for-review", "PROJ-123 ready-to-code"}; !slices.Equal(got, want) {
				t.Errorf("removed labels = %q, want %q", got, want)
			}
		})
	}
}

// labelRequestMatcher starts the code agent for a "go" label and refuses a
// "ready-to-code" label.
type labelRequestMatcher struct{}

func (labelRequestMatcher) Match(_ context.Context, e *normevent.Event) ([]DispatchRecord, error) {
	if e.Transition.Label != nil && e.Transition.Label.Action == "added" && e.Transition.Label.Name == "go" {
		return []DispatchRecord{{Agent: "code", Role: "code", SourceRepo: e.Repo, StatusRepo: e.Repo, StatusNumber: e.Entity.Key}}, nil
	}
	return nil, nil
}

func (labelRequestMatcher) RefusedAgents(e *normevent.Event) ([]string, error) {
	if e.Transition.Label != nil && e.Transition.Label.Action == "added" && e.Transition.Label.Name == "ready-to-code" {
		return []string{"code"}, nil
	}
	return nil, nil
}

// TestRun_RefusedLabelStaysWhenDispatchHoldsCheckpoint pins that with an
// output driver a refused label comes off only with its issue's
// checkpoint: a rejected record, or a stop on that issue or an earlier one,
// holds the checkpoint and so the label. An oversized record held for
// retry also holds the label. A permanently discarded record does not.
func TestRun_RefusedLabelStaysWhenDispatchHoldsCheckpoint(t *testing.T) {
	at := time.Now().Truncate(time.Second)
	const person = "557058:abc123def456"
	tests := []struct {
		name    string
		labels  [][]string // the labels added to PROJ-1, PROJ-2, ..., in order
		d       *recordingDispatcher
		wantErr error
		want    string
	}{
		{name: "rejected record", labels: [][]string{{"go", "ready-to-code"}}, d: &recordingDispatcher{failFor: map[string]bool{"PROJ-1": true}}, wantErr: errDispatchRejected},
		{name: "stop on an earlier issue", labels: [][]string{{"go", "ready-to-code"}, {"go", "ready-to-code"}, {"ready-to-code"}}, d: &recordingDispatcher{stopFor: map[string]bool{"PROJ-1": true}}, wantErr: ErrStopDispatch, want: "PROJ-3 ready-to-code"},
		{name: "oversized record held for retry", labels: [][]string{{"go", "ready-to-code"}}, d: &recordingDispatcher{refuseFor: map[string]bool{"PROJ-1": true}}, wantErr: dispatch.ErrTransportBudget},
		{
			name:   "oversized record permanently discarded",
			labels: [][]string{{"go", "ready-to-code"}},
			d: &recordingDispatcher{errFor: func(DispatchRecord) error {
				return errors.Join(ErrDiscardRecord, dispatch.ErrTransportBudget)
			}},
			want: "PROJ-1 ready-to-code",
		},
		{name: "dispatched", labels: [][]string{{"go", "ready-to-code"}}, d: &recordingDispatcher{}, want: "PROJ-1 ready-to-code"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captureLog(t)
			mc := newMockClient()
			mc.roleMembership = map[string]string{person: "Developers"}
			for i, labels := range tt.labels {
				issue := jira.Issue{
					ID:  fmt.Sprintf("1000%d", i+1),
					Key: fmt.Sprintf("PROJ-%d", i+1),
					Fields: jira.IssueFields{
						Reporter: jira.User{AccountID: "reporter-id"},
						Created:  at.Add(-48 * time.Hour).Format(jiraTimeLayout),
						Project:  &jira.ProjectRef{Key: "PROJ"},
					},
				}
				mc.searchResult = append(mc.searchResult, issue)
				mc.issues[issue.Key] = &issue
				for j, l := range labels {
					mc.changelog[issue.Key] = append(mc.changelog[issue.Key], authTestLabelAdded(fmt.Sprintf("%d%d", i+1, j+1), person, l, at.Add(time.Duration(j-3)*time.Second)))
				}
			}
			err := newTestPoller(mc, labelRequestMatcher{}, githubTargetOptions(tt.d)).Run(context.Background())
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Run() error = %v, want %v", err, tt.wantErr)
			}
			if got := strings.Join(mc.removedLabels, ","); got != tt.want {
				t.Errorf("removed labels = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRun_RefusedRequestAnsweredByNextCycle pins #10143's second point
// across two cycles: a cycle whose checkpoint commit fails removes nothing,
// and the next cycle reads the request again and removes the label.
func TestRun_RefusedRequestAnsweredByNextCycle(t *testing.T) {
	logs := captureLog(t)
	mc := withLabelAdded(noMatchClient("thanks"), "ready-to-code")
	first := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t)
	mc.propertySetErr[first.lastCheckKey()] = errors.New("write refused")
	if err := first.Run(context.Background()); err == nil {
		t.Fatal("first Run() error = nil, want the failed commit")
	}
	if len(mc.removedLabels) != 0 {
		t.Fatalf("first cycle removed %q, want nothing", mc.removedLabels)
	}
	delete(mc.propertySetErr, first.lastCheckKey())
	if err := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t).Run(context.Background()); err != nil {
		t.Fatalf("second Run() error: %v", err)
	}
	if got := strings.Join(mc.removedLabels, ","); got != "PROJ-123 ready-to-code" {
		t.Errorf("removed labels = %q, want the label removed by the second cycle", got)
	}
	if want := `may not start code, so label "ready-to-code" is not on PROJ-123`; !strings.Contains(logs.String(), want) {
		t.Errorf("log missing %q:\n%s", want, logs.String())
	}
}

// componentSearchClient models the two component filters in the multi-repo
// guide. Both issues start with the same request label. A removal in the
// first poll also changes what the second poll can find.
type componentSearchClient struct{ *mockClient }

func (c componentSearchClient) SearchIssues(ctx context.Context, jql string, limit int, properties ...string) ([]jira.Issue, error) {
	rows, err := c.mockClient.SearchIssues(ctx, jql, limit, properties...)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(issue jira.Issue) bool {
		component := issue.Fields.Components[0].Name
		outside := strings.Contains(jql, `component = `) && !strings.Contains(jql, `component = "`+component+`"`)
		return outside || slices.Contains(c.removedLabels, issue.Key+" ready-to-code")
	}), nil
}

func TestRun_RefusalWithSeparateComponentQueries(t *testing.T) {
	captureLog(t)
	client := componentSearchClient{newMockClient()}
	now := time.Now().Truncate(time.Second)
	for i, component := range []string{"Frontend", "Backend"} {
		issue := idleTestIssue(i+1, now.Add(-48*time.Hour), now.Add(-time.Minute))
		issue.Fields.Project = &jira.ProjectRef{Key: "PROJ"}
		issue.Fields.Components = []jira.Component{{Name: component}}
		issue.Fields.Labels = []string{"ready-to-code"}
		client.searchResult = append(client.searchResult, issue)
		client.issues[issue.Key] = &issue
		client.changelog[issue.Key] = []jira.ChangelogEntry{
			authTestLabelAdded("1", "requester", "ready-to-code", now.Add(-time.Minute)),
		}
	}

	d := &recordingDispatcher{}
	opts := githubTargetOptions(d)
	opts.TargetRepo = "acme/frontend"
	opts.JQL = `component = "Frontend" AND labels in ("ready-for-triage", "ready-to-code")`
	front := newTestPoller(client, &refusingMatcher{refused: []string{"code"}}, opts)
	if err := front.Run(t.Context()); err != nil {
		t.Fatalf("%s poll: %v", opts.TargetRepo, err)
	}
	if !slices.Equal(client.removedLabels, []string{"PROJ-1 ready-to-code"}) {
		t.Fatalf("frontend removed %v, want only PROJ-1 ready-to-code", client.removedLabels)
	}
	if got := lastCheckSet(t, front, "PROJ-1", "PROJ-2"); !got["PROJ-1"] || got["PROJ-2"] {
		t.Fatalf("frontend checkpoints = %v, want only PROJ-1", got)
	}

	opts.TargetRepo = "acme/backend"
	opts.JQL = `component = "Backend" AND labels in ("ready-for-triage", "ready-to-code")`
	back := newTestPoller(client, &stubMatcher{agents: []string{"code"}}, opts)
	if err := back.Run(t.Context()); err != nil {
		t.Fatalf("%s poll: %v", opts.TargetRepo, err)
	}
	if len(d.dispatched) != 1 || d.dispatched[0].SourceRepo != opts.TargetRepo ||
		d.dispatched[0].StatusNumber != client.issues["PROJ-2"].ID || d.dispatched[0].Agent != "code" {
		t.Fatalf("dispatches = %+v, want one backend code run for PROJ-2", d.dispatched)
	}
}
