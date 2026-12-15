package jirapoll

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// transitionMatcher returns one record per agent for every event, carrying
// the event's transition, so a test can tell which event a record came from.
type transitionMatcher struct {
	agents []string
}

func (m transitionMatcher) Match(_ context.Context, event *normevent.Event) ([]DispatchRecord, error) {
	payload, err := json.Marshal(event.Transition)
	if err != nil {
		return nil, err
	}
	var records []DispatchRecord
	for _, agent := range m.agents {
		records = append(records, DispatchRecord{Agent: agent, Role: agent, SourceRepo: event.Repo, EventPayload: payload})
	}
	return records, nil
}

// A new issue's first poll yields a synthetic opened event and the
// label_changed event of its request label. Both match the same agent, and
// the cycle keeps one record: the label-added one, so the run still removes
// the request label.
func TestProcessIssue_CollapsesOpenedAndLabelAdded(t *testing.T) {
	logs := captureLog(t)
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleMembership = map[string]string{"user1": "Developers"}
	mc.changelog["PROJ-1"] = []jira.ChangelogEntry{{
		ID:      "100",
		Created: now.Add(-time.Minute).Format(jiraTimeLayout),
		Author:  jira.User{AccountID: "user1", AccountType: "atlassian"},
		Items:   []jira.ChangeItem{{Field: "labels", ToString: "ready-for-triage"}},
	}}
	p := newTestPoller(mc, transitionMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})
	issue := idleTestIssue(1, now.Add(-5*time.Minute), now)
	issue.Fields.Labels = []string{"ready-for-triage"}

	pc, err := p.processIssue(context.Background(), issue)
	if err != nil {
		t.Fatalf("processIssue() error: %v", err)
	}
	if pc.eventsSeen != 2 {
		t.Fatalf("saw %d events, want the opened and label_changed events", pc.eventsSeen)
	}
	if len(pc.records) != 1 {
		t.Fatalf("got %d records, want 1: %+v", len(pc.records), pc.records)
	}
	var tr normevent.Transition
	if err := json.Unmarshal(pc.records[0].EventPayload, &tr); err != nil {
		t.Fatal(err)
	}
	if tr.Kind != normevent.TransitionLabelChanged || tr.Label == nil || tr.Label.Action != "added" || tr.Label.Name != "ready-for-triage" {
		t.Errorf("kept the record of %+v, want the ready-for-triage label-added event", tr)
	}
	if !strings.Contains(logs.String(), "PROJ-1: collapsed duplicate dispatch records this cycle, one run per agent for an issue: triage (1)") {
		t.Errorf("log does not name the collapse:\n%s", logs.String())
	}
}

// rec builds an issueRecord for agent from an event of kind, with label
// action action, at t; tag goes in StatusNumber to tell records apart.
func rec(agent, kind, action string, t time.Time, tag string) issueRecord {
	return issueRecord{
		record:      DispatchRecord{Agent: agent, Role: agent, SourceRepo: "acme/platform", StatusNumber: tag},
		at:          t,
		eventType:   kind,
		labelAction: action,
	}
}

func tagsOf(records []issueRecord) []string {
	var tags []string
	for _, r := range records {
		tags = append(tags, r.record.StatusNumber)
	}
	return tags
}

func TestCollapseIssueRecords(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	t1, t2 := t0.Add(time.Minute), t0.Add(2*time.Minute)
	tests := []struct {
		name    string
		records []issueRecord
		want    []string
	}{
		{
			name: "label added survives a later edit",
			records: []issueRecord{
				rec("triage", "label_changed", "added", t0, "add"),
				rec("triage", "edited", "", t1, "edit"),
			},
			want: []string{"add"},
		},
		{
			name: "label added survives a later label removal",
			records: []issueRecord{
				rec("triage", "label_changed", "added", t0, "add"),
				rec("triage", "label_changed", "removed", t1, "remove"),
			},
			want: []string{"add"},
		},
		{
			name: "latest of the same kind survives when out of order",
			records: []issueRecord{
				rec("triage", "label_changed", "added", t1, "middle"),
				rec("triage", "label_changed", "added", t2, "latest"),
				rec("triage", "label_changed", "added", t0, "oldest"),
			},
			want: []string{"latest"},
		},
		{
			name: "later in the slice survives a tie",
			records: []issueRecord{
				rec("triage", "edited", "", t0, "first"),
				rec("triage", "edited", "", t0, "second"),
			},
			want: []string{"second"},
		},
		{
			name: "different agents are not collapsed",
			records: []issueRecord{
				rec("triage", "opened", "", t0, "triage"),
				rec("code", "label_changed", "added", t1, "code"),
			},
			want: []string{"triage", "code"},
		},
		{
			name: "different roles or source repositories are not collapsed",
			records: func() []issueRecord {
				a := rec("triage", "opened", "", t0, "a")
				b := rec("triage", "label_changed", "added", t1, "b")
				b.record.Role = "other"
				c := rec("triage", "edited", "", t2, "c")
				c.record.SourceRepo = "acme/other"
				return []issueRecord{a, b, c}
			}(),
			want: []string{"a", "b", "c"},
		},
		{
			name: "comment records are never collapsed",
			records: []issueRecord{
				rec("triage", "comment_added", "", t0, "c1"),
				rec("triage", "label_changed", "added", t1, "add"),
				rec("triage", "comment_added", "", t2, "c2"),
				rec("triage", "opened", "", t0, "open"),
			},
			want: []string{"c1", "add", "c2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tagsOf(collapseIssueRecords("PROJ-1", tt.records))
			if !slices.Equal(got, tt.want) {
				t.Errorf("kept %v, want %v", got, tt.want)
			}
		})
	}
}

// Records of different issues are collapsed separately: each issue keeps
// its own record for the same agent.
func TestRun_CollapseIsPerIssue(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleMembership = map[string]string{"user1": "Developers"}
	for n := 1; n <= 2; n++ {
		key := fmt.Sprintf("PROJ-%d", n)
		issue := idleTestIssue(n, now.Add(-5*time.Minute), now)
		issue.Fields.Labels = []string{"ready-for-triage"}
		mc.searchResult = append(mc.searchResult, issue)
		mc.changelog[key] = []jira.ChangelogEntry{{
			ID:      fmt.Sprintf("%d00", n),
			Created: now.Add(-time.Minute).Format(jiraTimeLayout),
			Author:  jira.User{AccountID: "user1", AccountType: "atlassian"},
			Items:   []jira.ChangeItem{{Field: "labels", ToString: "ready-for-triage"}},
		}}
	}
	p := newTestPoller(mc, transitionMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(p.dispatches) != 2 {
		t.Fatalf("got %d dispatches, want one per issue: %+v", len(p.dispatches), p.dispatches)
	}
}

// Collapsed records take none of the issue's room under the per-issue
// record cap: 82 comments with 3 records each (246) and 5 labels added at
// once with 3 records each (15, collapsed to 3) fit in 250, so no record is
// dropped.
func TestProcessIssue_CollapsedRecordsDoNotCountAgainstCap(t *testing.T) {
	logs := captureLog(t)
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleMembership = map[string]string{"u1": "Developers"}
	const comments = 82
	for i := range comments {
		mc.comments["PROJ-1"] = append(mc.comments["PROJ-1"], jira.Comment{
			ID:      fmt.Sprintf("%d", i),
			Body:    fmt.Sprintf("/fs-triage c%03d", i),
			Created: now.Add(-time.Duration(i+1) * time.Minute).Format(jiraTimeLayout),
			Author:  jira.User{AccountID: "u1", AccountType: "atlassian"},
		})
	}
	mc.changelog["PROJ-1"] = []jira.ChangelogEntry{{
		ID:      "100",
		Created: now.Add(-time.Minute).Format(jiraTimeLayout),
		Author:  jira.User{AccountID: "u1", AccountType: "atlassian"},
		Items:   []jira.ChangeItem{{Field: "labels", ToString: "a b c d e"}},
	}}
	p := newTestPoller(mc, commentMatcher{agents: 3}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})
	pc, err := p.processIssue(context.Background(), idleTestIssue(1, now.Add(-48*time.Hour), now))
	if err != nil {
		t.Fatalf("processIssue() error: %v", err)
	}
	if want := comments*3 + 3; len(pc.records) != want {
		t.Fatalf("kept %d records, want %d", len(pc.records), want)
	}
	if want := comments*3 + 15; want <= maxRecordsPerIssue {
		t.Fatalf("test setup: %d uncollapsed records would not reach the cap of %d", want, maxRecordsPerIssue)
	}
	if strings.Contains(logs.String(), "one issue contributes at most") {
		t.Errorf("the per-issue cap dropped records:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "agent-0 (4), agent-1 (4), agent-2 (4)") {
		t.Errorf("log does not name each collapsed agent:\n%s", logs.String())
	}
}
