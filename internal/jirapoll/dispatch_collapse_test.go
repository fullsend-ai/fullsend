package jirapoll

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
)

const jiraTimestampLayout = "2006-01-02T15:04:05.000-0700"

// seedNewLabeledIssue adds an issue created inside the first-poll backfill
// window (so its first poll emits a synthetic "opened" event) on which the
// human user1 added the ready-for-triage label, and on which an automation
// app account left a comment. Entries sit a minute in the past so the
// checkpoint's safety-margin clamp does not re-detect them next cycle.
func seedNewLabeledIssue(mc *mockClient, id, key string) {
	now := time.Now().Truncate(time.Second)
	mc.roleMembership = map[string]string{"user1": "Developers"}
	mc.searchResult = append(mc.searchResult, jira.Issue{
		ID:  id,
		Key: key,
		Fields: jira.IssueFields{
			Labels:   []string{"ready-for-triage"},
			Reporter: jira.User{AccountID: "user1", AccountType: "atlassian"},
			Created:  now.Add(-1 * time.Hour).Format(jiraTimestampLayout),
			Updated:  now.Add(-1 * time.Minute).Format(jiraTimestampLayout),
		},
	})
	mc.changelog[key] = []jira.ChangelogEntry{{
		ID:      "100" + id,
		Created: now.Add(-1 * time.Minute).Format(jiraTimestampLayout),
		Author:  jira.User{AccountID: "user1", AccountType: "atlassian"},
		Items: []jira.ChangeItem{{
			Field:    "labels",
			ToString: "ready-for-triage",
		}},
	}}
	mc.comments[key] = []jira.Comment{{
		ID:      "500" + id,
		Body:    "Automated update: issue linked.",
		Created: now.Add(-2 * time.Minute).Format(jiraTimestampLayout),
		Author:  jira.User{AccountID: "automation-app", AccountType: "app"},
	}}
}

// A new issue whose first poll produces both the synthetic "opened" event
// and the label change for ready-for-triage starts one triage pipeline, not
// one per event (issue #9930); the next cycle starts nothing.
func TestRun_CollapsesStateDrivenDispatchesPerIssue(t *testing.T) {
	mc := newMockClient()
	seedNewLabeledIssue(mc, "10042", "PROJ-123")
	d := &recordingDispatcher{}
	logs := captureLog(t)
	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, gitlabTargetOptions(d))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(d.dispatched) != 1 {
		t.Fatalf("dispatched %d records, want exactly 1: %+v", len(d.dispatched), d.dispatched)
	}
	if got := d.dispatched[0]; got.Agent != "triage" || got.EventType != "issue" {
		t.Errorf("dispatched %s from %q event, want triage from the first (opened, raw type issue) event", got.Agent, got.EventType)
	}
	if !strings.Contains(logs.String(), "collapsing duplicate triage dispatch for PROJ-123 from label_changed event") {
		t.Errorf("expected a log line naming the collapsed label_changed dispatch, got:\n%s", logs.String())
	}

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("second Run() error: %v", err)
	}
	if len(d.dispatched) != 1 {
		t.Errorf("second cycle dispatched %d more records, want none: %+v", len(d.dispatched)-1, d.dispatched[1:])
	}
}

// The collapse also applies to the dispatches file the GitHub target's
// downstream dispatch step reads.
func TestRun_CollapsesStateDrivenDispatchesInDispatchFile(t *testing.T) {
	mc := newMockClient()
	seedNewLabeledIssue(mc, "10042", "PROJ-123")
	outputPath := filepath.Join(t.TempDir(), "dispatches.json")
	p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:   "acme/platform",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		OutputPath:   outputPath,
	})

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var dispatches []DispatchRecord
	if err := json.Unmarshal(data, &dispatches); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(dispatches) != 1 {
		t.Errorf("wrote %d dispatch records, want exactly 1: %+v", len(dispatches), dispatches)
	}
}

// Collapsing is per agent and per issue: different agents on one issue,
// and the same agent on different issues, each keep their dispatch.
func TestRun_CollapseKeepsDistinctAgentsAndIssues(t *testing.T) {
	t.Run("different agents", func(t *testing.T) {
		mc := newMockClient()
		seedNewLabeledIssue(mc, "10042", "PROJ-123")
		d := &recordingDispatcher{}
		p := newTestPoller(mc, &stubMatcher{agents: []string{"triage", "code"}}, gitlabTargetOptions(d))
		if err := p.Run(context.Background()); err != nil {
			t.Fatalf("Run() error: %v", err)
		}
		var agents []string
		for _, r := range d.dispatched {
			agents = append(agents, r.Agent)
		}
		if strings.Join(agents, ",") != "triage,code" {
			t.Errorf("dispatched agents %v, want [triage code]", agents)
		}
	})

	t.Run("different issues", func(t *testing.T) {
		mc := newMockClient()
		seedNewLabeledIssue(mc, "10042", "PROJ-123")
		seedNewLabeledIssue(mc, "10043", "PROJ-124")
		d := &recordingDispatcher{}
		p := newTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, gitlabTargetOptions(d))
		if err := p.Run(context.Background()); err != nil {
			t.Fatalf("Run() error: %v", err)
		}
		issues := map[string]int{}
		for _, r := range d.dispatched {
			issues[r.StatusNumber]++
		}
		if len(d.dispatched) != 2 || issues["10042"] != 1 || issues["10043"] != 1 {
			t.Errorf("dispatched %+v, want one triage record per issue", d.dispatched)
		}
	})
}

// Comment records never collapse: each comment is an explicit request
// with its own author and instruction, so distinct instructions, a
// repeated comment, and a comment beside a state-driven dispatch for the
// same agent all dispatch.
func TestRun_CollapseKeepsCommentDispatches(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleMembership = map[string]string{"user1": "Developers"}
	mc.searchResult = []jira.Issue{{
		ID:  "10042",
		Key: "PROJ-123",
		Fields: jira.IssueFields{
			Labels:   []string{"ready-to-code"},
			Reporter: jira.User{AccountID: "reporter-id", AccountType: "atlassian"},
			Created:  now.Add(-48 * time.Hour).Format(jiraTimestampLayout),
		},
	}}
	author := jira.User{AccountID: "user1", AccountType: "atlassian"}
	mc.comments["PROJ-123"] = []jira.Comment{
		{ID: "50001", Body: "/fs-code use approach A", Created: now.Add(-6 * time.Minute).Format(jiraTimestampLayout), Author: author},
		{ID: "50002", Body: "/fs-code use approach B", Created: now.Add(-5 * time.Minute).Format(jiraTimestampLayout), Author: author},
		{ID: "50003", Body: "/fs-code use approach A", Created: now.Add(-4 * time.Minute).Format(jiraTimestampLayout), Author: author},
	}
	mc.changelog["PROJ-123"] = []jira.ChangelogEntry{
		{
			ID:      "100",
			Created: now.Add(-3 * time.Minute).Format(jiraTimestampLayout),
			Author:  author,
			Items:   []jira.ChangeItem{{Field: "labels", ToString: "ready-to-code"}},
		},
		{
			ID:      "101",
			Created: now.Add(-2 * time.Minute).Format(jiraTimestampLayout),
			Author:  author,
			Items:   []jira.ChangeItem{{Field: "labels", FromString: "ready-to-code", ToString: "ready-to-code bug"}},
		},
	}
	d := &recordingDispatcher{}
	p := newTestPoller(mc, &stubMatcher{agents: []string{"code"}}, gitlabTargetOptions(d))
	if err := p.advanceLastCheck(context.Background(), "PROJ-123", now.Add(-30*time.Minute)); err != nil {
		t.Fatalf("seed lastCheck: %v", err)
	}

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	var types []string
	for _, r := range d.dispatched {
		types = append(types, r.EventType)
	}
	// Every comment dispatches; the two label changes collapse into one.
	if strings.Join(types, ",") != "comment,comment,comment,changelog" {
		t.Errorf("dispatched event types %v, want [comment comment comment changelog]", types)
	}
}

func TestDispatchKey(t *testing.T) {
	opened := JiraEvent{Type: "opened", IssueKey: "PROJ-1"}
	label := JiraEvent{Type: "label_changed", IssueKey: "PROJ-1", ChangedLabel: "ready-for-triage", LabelAction: "added"}
	reopened := JiraEvent{Type: "reopened", IssueKey: "PROJ-1"}
	closed := JiraEvent{Type: "closed", IssueKey: "PROJ-1"}
	edited := JiraEvent{Type: "edited", IssueKey: "PROJ-1"}
	comment := JiraEvent{Type: "comment_added", IssueKey: "PROJ-1", CommentID: "1", CommentBody: "/fs-code do A"}

	key := func(agent string, event JiraEvent) string {
		t.Helper()
		k, ok := dispatchKey(agent, event)
		if !ok {
			t.Fatalf("dispatchKey(%q, %s event) is not collapsible, want collapsible", agent, event.Type)
		}
		return k
	}
	if key("triage", opened) != key("triage", label) {
		t.Error("opened and label-change events for the same agent do not share a key")
	}
	if key("triage", opened) == key("code", opened) {
		t.Error("different agents share a key")
	}
	for _, event := range []JiraEvent{comment, reopened, closed, edited} {
		if _, ok := dispatchKey("code", event); ok {
			t.Errorf("%s event is collapsible, want never collapsed", event.Type)
		}
	}
}
