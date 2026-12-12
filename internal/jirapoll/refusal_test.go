package jirapoll

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	if e.Transition.Label == nil || e.Transition.Label.Action != "added" {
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
// changed the label after a refused add, the poller removes nothing.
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
		{name: "the person adds it again", later: []jira.ChangelogEntry{removed("2", person, 2*time.Second), added("3", person, time.Second)}, want: "PROJ-123 ready-to-code"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			captureLog(t)
			mc := noMatchClient("thanks")
			mc.changelog["PROJ-123"] = append([]jira.ChangelogEntry{added("1", person, 3*time.Second)}, tt.later...)
			if err := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t).Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			if got := strings.Join(mc.removedLabels, ","); got != tt.want {
				t.Errorf("removed labels = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRun_RefusedLabelCheckedBeforeRemoval pins that the poller reads the
// issue and its changelog again just before it removes a refused label, and
// removes the label only while the issue is in a project it polls and the
// whole changelog shows the request as the label's last change. The order
// of the entries decides, also within one second: a change after the
// request, read in the cycle or made after the read, leaves the label as it
// is, and so do an issue moved to another project, a history cut short, a
// read that fails and a request without a changelog ID.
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
	request := added("1", person, 0)
	const notLast = `removing label "ready-to-code" from PROJ-123 failed: the request is not the label's last change`
	const notPolled = `removing label "ready-to-code" from PROJ-123 failed: the issue is not in a project this poll reads`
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
		{name: "unchanged", want: "PROJ-123 ready-to-code", wantLog: `so label "ready-to-code" is not on PROJ-123`},
		{name: "a bot adds it back after the read, in the same second", later: []jira.ChangelogEntry{removed("2", person, 0), added("3", self, 0)}, wantLog: notLast},
		{name: "a person adds it back after the read", later: []jira.ChangelogEntry{removed("2", person, time.Second), added("3", other, 2*time.Second)}, wantLog: notLast},
		{name: "a bot adds it back in the same second, before the read", read: []jira.ChangelogEntry{request, removed("2", person, 0), added("3", self, 0)}, wantLog: notLast},
		{name: "a bot adds it back later in the same second, before the read", read: []jira.ChangelogEntry{request, removed("2", person, 100*time.Millisecond), added("3", self, 200*time.Millisecond)}},
		{name: "fullsend removed it earlier in the same second", read: []jira.ChangelogEntry{removed("0", self, 0), request}, want: "PROJ-123 ready-to-code"},
		{name: "request without a changelog ID", read: []jira.ChangelogEntry{added("", person, 0)}, wantLog: notLast},
		{name: "history cut short by the page cap", cut: true, wantLog: "failed: the issue's history is too long to read in full"},
		{name: "second read fails", err: errors.New("boom"), wantLog: `removing label "ready-to-code" from PROJ-123 failed: boom`},
		{name: "the issue moved to a project this poll does not read", issue: func(i *jira.Issue) { i.Fields.Project = &jira.ProjectRef{Key: "OTHER"} }, wantLog: notPolled},
		{name: "Jira reports no project", issue: func(i *jira.Issue) { i.Fields.Project = nil }, wantLog: notPolled},
		{name: "reading the issue again fails", issueErr: errors.New("gone"), wantLog: `removing label "ready-to-code" from PROJ-123 failed: gone`},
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
			mc.recheckChangelog = func(string) ([]jira.ChangelogEntry, bool, error) {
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

// TestRun_RemovesRefusedLabelsAfterAllCommits pins that the removals wait
// for every checkpoint commit and that a Jira that hangs holds them back by
// at most RemoveLabelTimeout for each and RemoveLabelsTimeout for all of
// them, so a hanging removal holds back no commit and cannot run the poll
// job out of time before the dispatch records are saved. Once the shared
// bound runs out, the labels left are not sent to Jira.
func TestRun_RemovesRefusedLabelsAfterAllCommits(t *testing.T) {
	tests := []struct {
		name      string
		each, all time.Duration
		calls     int
		wantLogs  []string
	}{
		{
			name: "each removal bounded", each: 10 * time.Millisecond, all: 5 * time.Second, calls: 2,
			wantLogs: []string{
				`removing label "ready-to-code" from PROJ-123 failed: context deadline exceeded`,
				`removing label "ready-to-code" from PROJ-124 failed: context deadline exceeded`,
			},
		},
		{
			name: "all removals bounded together", each: 5 * time.Second, all: 300 * time.Millisecond, calls: 1,
			wantLogs: []string{
				`removing label "ready-to-code" from PROJ-123 failed: context deadline exceeded`,
				`label "ready-to-code" stays on PROJ-124: no time was left to remove it (context deadline exceeded)`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLog(t)
			mc := withLabelAdded(noMatchClient("thanks"), "ready-to-code")
			other := mc.searchResult[0]
			other.ID, other.Key = "10043", "PROJ-124"
			mc.searchResult = append(mc.searchResult, other)
			mc.comments["PROJ-124"] = mc.comments["PROJ-123"]
			mc.changelog["PROJ-124"] = mc.changelog["PROJ-123"]
			p := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t)
			p.opts.RemoveLabelTimeout, p.opts.RemoveLabelsTimeout = tt.each, tt.all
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
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("Run took %v, want the hanging removals cut off by the bound", took)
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
// stop RemoveLabelsTimeout after the cycle's reading budget at the latest,
// so commits that run past that point leave no time to remove a label: it
// stays on with a WARNING, and the poll step keeps the rest of the job's
// time for saving the dispatch records.
func TestRun_RefusedLabelRemovalsStopAfterReadingBudget(t *testing.T) {
	logs := captureLog(t)
	mc := withLabelAdded(noMatchClient("thanks"), "ready-to-code")
	p := refusalTestPoller(mc, &refusingMatcher{refused: []string{"code"}}, t)
	p.opts.CycleTimeLimit, p.opts.RemoveLabelsTimeout = 500*time.Millisecond, 50*time.Millisecond
	mc.setPropertyHook = func(_, propKey string) {
		if propKey == p.lastCheckKey() {
			time.Sleep(600 * time.Millisecond)
		}
	}
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(mc.removedLabels) != 0 {
		t.Errorf("removed labels = %q, want none", mc.removedLabels)
	}
	if want := `label "ready-to-code" stays on PROJ-123: no time was left to remove it`; !strings.Contains(logs.String(), want) {
		t.Errorf("log missing %q:\n%s", want, logs.String())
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
