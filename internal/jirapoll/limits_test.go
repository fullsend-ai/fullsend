package jirapoll

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// The matrix output is measured as the compact JSON the managed workflow
// builds, at two bytes for each byte of its UTF-8 text.
func TestMatrixOutputSize_CompactJSON(t *testing.T) {
	counted := func(s string) int { return 2 * len(s) }

	if got, want := matrixOutputSize(nil), counted(`{"include":[]}`); got != want {
		t.Errorf("empty matrix = %d, want %d", got, want)
	}

	records := []DispatchRecord{
		{Agent: "triage", Role: "triage", SourceRepo: "acme/platform", EventType: "comment", EventPayload: json.RawMessage(`{"body":"héllo 語 😀"}`), StatusRepo: "acme/platform", StatusNumber: "7"},
		{Agent: "code", TriggerSource: "label", EventPayload: json.RawMessage(`{ "body" : "a\u003cb" }`)},
	}
	// é is two bytes of UTF-8, 語 three and 😀 four. The second payload is
	// compacted, and its escaped < keeps its six characters.
	want := counted(`{"include":[` +
		`{"agent":"triage","role":"triage","source_repo":"acme/platform","event_type":"comment","event_payload":{"body":"héllo 語 😀"},"status_repo":"acme/platform","status_number":"7"},` +
		`{"agent":"code","role":"","source_repo":"","event_type":"","event_payload":{"body":"a\u003cb"},"trigger_source":"label","status_repo":"","status_number":""}` +
		`]}`)
	if got := matrixOutputSize(records); got != want {
		t.Errorf("matrixOutputSize() = %d, want %d", got, want)
	}

	// jq writes U+007F as \u007f: six bytes where Go wrote one.
	plain := recordOutputSize(DispatchRecord{EventPayload: json.RawMessage(`{"body":"ab"}`)})
	withDEL := recordOutputSize(DispatchRecord{EventPayload: json.RawMessage("{\"body\":\"a\x7fb\"}")})
	if got, want := withDEL-plain, counted(`\u007f`); got != want {
		t.Errorf("a U+007F adds %d, want %d", got, want)
	}

	if got := recordOutputSize(DispatchRecord{EventPayload: json.RawMessage(`{`)}); got != 0 {
		t.Errorf("a record that cannot be encoded = %d, want 0", got)
	}
}

// The count is never below the size of the matrix jq builds from the same
// records, whatever characters a comment holds, and is exact for text that
// Go and jq write alike.
func TestMatrixOutputSize_IsNotBelowJq(t *testing.T) {
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("jq is not installed")
	}

	var ascii strings.Builder
	for c := rune(0); c < 0x80; c++ {
		ascii.WriteRune(c)
	}
	bodies := map[string]string{
		"plain text":            "/fs-triage please look at this",
		"every ASCII code":      ascii.String(),
		"U+007F":                strings.Repeat("\x7f", 100),
		"HTML characters":       strings.Repeat("<>&", 100),
		"line separators":       strings.Repeat("\u2028\u2029", 100),
		"two-byte characters":   strings.Repeat("é", 100),
		"three-byte characters": strings.Repeat("語", 100),
		"four-byte characters":  strings.Repeat("😀", 100),
		"invalid UTF-8":         strings.Repeat("\xff", 100),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]string{"body": body})
			if err != nil {
				t.Fatal(err)
			}
			records := []DispatchRecord{
				{Agent: "triage", EventPayload: payload, StatusNumber: "7"},
				{Agent: "code", EventPayload: payload, StatusNumber: "8"},
			}
			file, err := json.Marshal(records)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(jq, "-cj", "{include: .}")
			cmd.Stdin = bytes.NewReader(file)
			matrix, err := cmd.Output()
			if err != nil {
				t.Fatalf("jq: %v", err)
			}

			got, min := matrixOutputSize(records), 2*len(matrix)
			if got < min {
				t.Errorf("matrixOutputSize() = %d, below the %d GitHub counts for jq's output", got, min)
			}
			if name == "plain text" && got != min {
				t.Errorf("matrixOutputSize() = %d, want exactly %d for plain text", got, min)
			}
		})
	}
}

// labelMatcher produces agents records per event. Each record carries the
// added label, so a test can tell which events' records were kept, and pad
// extra characters, or padFor[label] for the labels padFor names.
type labelMatcher struct {
	agents int
	pad    int
	padFor map[string]int
}

func (m labelMatcher) Match(_ context.Context, event *normevent.Event) ([]DispatchRecord, error) {
	label := ""
	if event.Transition.Label != nil {
		label = event.Transition.Label.Name
	}
	pad, ok := m.padFor[label]
	if !ok {
		pad = m.pad
	}
	payload, err := json.Marshal(map[string]string{"label": label, "pad": strings.Repeat("x", pad)})
	if err != nil {
		return nil, err
	}
	records := make([]DispatchRecord, m.agents)
	for i := range records {
		records[i] = DispatchRecord{Agent: fmt.Sprintf("agent-%d", i), EventPayload: payload}
	}
	return records, nil
}

// perLabelMatcher gives each label a distinct agent in tests that count
// records or check their order. Otherwise the per-issue collapse would
// combine the records before the limit under test was applied.
type perLabelMatcher struct{ EventMatcher }

func (m perLabelMatcher) Match(ctx context.Context, event *normevent.Event) ([]DispatchRecord, error) {
	records, err := m.EventMatcher.Match(ctx, event)
	if err == nil && event.Transition.Label != nil {
		for i := range records {
			records[i].Agent += "-" + event.Transition.Label.Name
		}
	}
	return records, err
}

// limitsTestIssue processes an issue with n label adds, listed newest
// first: label c000 is the newest and the last one the oldest.
func limitsTestIssue(t *testing.T, targetForge string, n int, matcher EventMatcher) (pendingCheckpoint, string) {
	t.Helper()
	logs := captureLog(t)
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	for i := range n {
		mc.changelog["PROJ-123"] = append(mc.changelog["PROJ-123"],
			labelAdd(fmt.Sprintf("%d", i), jira.User{AccountID: "u1", AccountType: "atlassian"}, now.Add(-time.Duration(i+1)*time.Minute), fmt.Sprintf("c%03d", i)))
	}
	mc.roleMembership = map[string]string{"u1": "Developers"}

	p := newTestPoller(mc, perLabelMatcher{matcher}, Options{
		TargetRepo:   "acme/platform",
		TargetForge:  targetForge,
		GitLabURL:    "https://gitlab.example.com",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
	})
	pc, err := p.processIssue(context.Background(), idleTestIssue(123, now.Add(-48*time.Hour), now))
	if err != nil {
		t.Fatalf("processIssue() error: %v", err)
	}
	if pc.t.IsZero() {
		t.Error("the checkpoint does not advance")
	}
	return pc, logs.String()
}

// labelsOf returns the added label each record carries.
func labelsOf(t *testing.T, records []DispatchRecord) []string {
	t.Helper()
	labels := make([]string, len(records))
	for i, record := range records {
		var payload struct {
			Label string `json:"label"`
		}
		if err := json.Unmarshal(record.EventPayload, &payload); err != nil {
			t.Fatalf("record %d payload: %v", i, err)
		}
		labels[i] = payload.Label
	}
	return labels
}

// One issue contributes at most 250 records on both targets: the oldest are
// kept in the order they were produced, the rest dropped with a WARNING
// that names the issue, and the checkpoint advances (ADR 0085, Decision
// item 3).
func TestProcessIssue_KeepsOldest250Records(t *testing.T) {
	for _, targetForge := range []string{TargetForgeGitHub, TargetForgeGitLab} {
		t.Run(targetForge, func(t *testing.T) {
			// 90 label adds with 3 records each: 270 records.
			pc, logs := limitsTestIssue(t, targetForge, 90, labelMatcher{agents: 3})

			if len(pc.records) != maxRecordsPerIssue {
				t.Fatalf("kept %d records, want %d", len(pc.records), maxRecordsPerIssue)
			}
			labels := labelsOf(t, pc.records)
			// The 83 oldest label adds (c007 to c089) take 249 places and
			// c006 gets one. The listing order, newest first, is kept.
			if labels[0] != "c006" || labels[1] != "c007" || labels[249] != "c089" {
				t.Errorf("kept %q, %q ... %q; want one record of c006, then c007 to c089", labels[0], labels[1], labels[249])
			}
			for _, label := range labels {
				if label < "c006" {
					t.Fatalf("kept a record of %q, one of the newest label adds", label)
				}
			}
			if want := "WARNING: PROJ-123 produced 270 dispatch records this cycle"; !strings.Contains(logs, want) {
				t.Errorf("log lacks %q:\n%s", want, logs)
			}
			if want := "the oldest 250 are kept and 20 dropped"; !strings.Contains(logs, want) {
				t.Errorf("log lacks %q:\n%s", want, logs)
			}
		})
	}
}

// On the GitHub target one issue also contributes at most 768 KB of matrix
// output; GitLab has no batch output, so the size limit does not apply
// there.
func TestProcessIssue_KeepsOldestRecordsWithinSizeLimit(t *testing.T) {
	// 10 records of about 200 KB each: 100,000 padding characters at two
	// bytes each.
	matcher := labelMatcher{agents: 1, pad: 100_000}

	t.Run("github", func(t *testing.T) {
		pc, logs := limitsTestIssue(t, TargetForgeGitHub, 10, matcher)

		if len(pc.records) != 3 {
			t.Fatalf("kept %d records, want 3 of about 200 KB each", len(pc.records))
		}
		size := matrixOutputSize(pc.records)
		if size > maxMatrixOutputBytes {
			t.Errorf("kept %d bytes, over the %d limit", size, maxMatrixOutputBytes)
		}
		if next := size + 2 + recordOutputSize(pc.records[0]); next <= maxMatrixOutputBytes {
			t.Errorf("one more record would make %d bytes, within the %d limit, yet it was dropped", next, maxMatrixOutputBytes)
		}
		if got, want := strings.Join(labelsOf(t, pc.records), ","), "c007,c008,c009"; got != want {
			t.Errorf("kept %s, want the three oldest label adds in listing order: %s", got, want)
		}
		if want := "one issue contributes at most 250 records and 768 KB of GitHub job output, so the oldest 3 are kept and 7 dropped"; !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	})

	// A record that is over the limit on its own is dropped too: dispatching
	// it would lose the whole batch.
	t.Run("github, one record over the limit", func(t *testing.T) {
		pc, logs := limitsTestIssue(t, TargetForgeGitHub, 1, labelMatcher{agents: 1, pad: 400_000})

		if len(pc.records) != 0 {
			t.Errorf("kept %d records, want 0", len(pc.records))
		}
		if want := "the oldest 0 are kept and 1 dropped"; !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	})

	// The oldest records are kept up to the first one that does not fit. A
	// newer record after it is dropped even when it is small enough to fit,
	// so a newer record never goes out while an older one is dropped.
	t.Run("github, a small newer record after one that does not fit", func(t *testing.T) {
		// c002, the oldest, and c001 are about 400 KB each (200,000 padding
		// characters at two bytes each), so c001 does not fit after c002.
		// c000, the newest, is small.
		pc, logs := limitsTestIssue(t, TargetForgeGitHub, 3, labelMatcher{agents: 1, padFor: map[string]int{
			"c001": 200_000,
			"c002": 200_000,
		}})

		if got, want := strings.Join(labelsOf(t, pc.records), ","), "c002"; got != want {
			t.Fatalf("kept %s, want only the oldest label add, %s", got, want)
		}
		if room := maxMatrixOutputBytes - matrixOutputSize(pc.records) - 2; room < 10_000 {
			t.Errorf("%d bytes left after the kept record; c000's small record would not fit either, so this case tests nothing", room)
		}
		if want := "the oldest 1 are kept and 2 dropped"; !strings.Contains(logs, want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	})

	t.Run("gitlab", func(t *testing.T) {
		pc, logs := limitsTestIssue(t, TargetForgeGitLab, 10, matcher)

		if len(pc.records) != 10 {
			t.Errorf("kept %d records, want all 10: the size limit is for GitHub only", len(pc.records))
		}
		if strings.Contains(logs, "dispatch records this cycle") {
			t.Errorf("logged a limit that was not reached:\n%s", logs)
		}
	})
}

// Records within the limits keep the order they were produced in.
func TestProcessIssue_WithinLimitsKeepsOrder(t *testing.T) {
	pc, logs := limitsTestIssue(t, TargetForgeGitHub, 3, labelMatcher{agents: 1})

	if got, want := strings.Join(labelsOf(t, pc.records), ","), "c000,c001,c002"; got != want {
		t.Errorf("records = %s, want the listing order %s", got, want)
	}
	if strings.Contains(logs, "dispatch records this cycle") {
		t.Errorf("logged a limit that was not reached:\n%s", logs)
	}
}

// cycleMatcher produces what each added label asks for with a name of the
// form "records=N,pad=M": N records, each padded with M characters. A label
// named "fail" fails the match.
type cycleMatcher struct{}

func (cycleMatcher) Match(_ context.Context, event *normevent.Event) ([]DispatchRecord, error) {
	if event.Transition.Label == nil {
		return nil, nil
	}
	label := event.Transition.Label.Name
	if label == "fail" {
		return nil, fmt.Errorf("no route")
	}
	var n, pad int
	if _, err := fmt.Sscanf(label, "records=%d,pad=%d", &n, &pad); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(map[string]string{"pad": strings.Repeat("x", pad)})
	if err != nil {
		return nil, err
	}
	records := make([]DispatchRecord, n)
	for i := range records {
		records[i] = DispatchRecord{Agent: fmt.Sprintf("agent-%d", i), StatusNumber: fmt.Sprintf("%d", event.Entity.ID), EventPayload: payload}
	}
	return records, nil
}

// cycleTestClient returns a client whose search lists one issue per entry of
// labels, PROJ-1 first, each with those label adds.
func cycleTestClient(labels ...[]string) *mockClient {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.roleMembership = map[string]string{"dev-account": "Developers"}
	for i, issueLabels := range labels {
		key := fmt.Sprintf("PROJ-%d", i+1)
		mc.searchResult = append(mc.searchResult, idleTestIssue(i+1, now.Add(-48*time.Hour), now.Add(-time.Minute)))
		for j, label := range issueLabels {
			mc.changelog[key] = append(mc.changelog[key],
				labelAdd(fmt.Sprintf("%d%02d", i+1, j), jira.User{AccountID: "dev-account", AccountType: "atlassian"}, now.Add(-time.Minute), label))
		}
	}
	return mc
}

// runCycleWithLimit runs one cycle on mc with the given record limit and
// returns the issue ID of each dispatched record and the cycle's log.
func runCycleWithLimit(t *testing.T, mc *mockClient, targetForge string, limit int) ([]string, string) {
	t.Helper()
	logs := captureLog(t)
	p := newTestPoller(mc, cycleMatcher{}, Options{
		TargetRepo:            "acme/platform",
		TargetForge:           targetForge,
		GitLabURL:             "https://gitlab.example.com",
		JiraBaseURL:           "https://acme.atlassian.net",
		JiraProjects:          []string{"PROJ"},
		OutputPath:            filepath.Join(t.TempDir(), "dispatches.json"),
		MaxDispatchesPerCycle: limit,
	})
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	return dispatchedKeys(p), logs.String()
}

const oneRecord = "records=1,pad=0"

// The active issues are served in the search's order, with no random pick
// and no limit of five issues (ADR 0085, Decision item 3).
func TestRun_ServesActiveIssuesInSearchOrder(t *testing.T) {
	labels := make([][]string, 8)
	for i := range labels {
		labels[i] = []string{oneRecord}
	}
	served, logs := runCycleWithLimit(t, cycleTestClient(labels...), TargetForgeGitHub, 0)

	if got, want := strings.Join(served, ","), "10001,10002,10003,10004,10005,10006,10007,10008"; got != want {
		t.Errorf("served %s, want all eight in search order: %s", got, want)
	}
	if want := "poll complete: 8 candidates, 8 active, 8 served, 8 dispatches"; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
}

// A cycle stops reading issues once it holds max_dispatches_per_cycle
// records; the issues behind wait, unread, for the next cycle.
func TestRun_StopsAtTheRecordLimit(t *testing.T) {
	mc := cycleTestClient([]string{oneRecord}, []string{oneRecord}, []string{oneRecord}, []string{oneRecord}, []string{oneRecord})

	served, logs := runCycleWithLimit(t, mc, TargetForgeGitHub, 3)
	if got := strings.Join(served, ","); got != "10001,10002,10003" {
		t.Errorf("cycle 1 served %s, want the first three", got)
	}
	if want := "the cycle holds 3 dispatch records, at its limit of 3; 2 active issue(s) wait for the next cycle"; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
	if mc.listCommentsCalls["PROJ-4"]+mc.listCommentsCalls["PROJ-5"]+mc.propertySetCalls["PROJ-4"]+mc.propertySetCalls["PROJ-5"] != 0 {
		t.Error("cycle 1 read or wrote an issue behind the limit")
	}

	served, _ = runCycleWithLimit(t, mc, TargetForgeGitHub, 3)
	if got := strings.Join(served, ","); got != "10004,10005" {
		t.Errorf("cycle 2 served %s, want the two that waited", got)
	}
}

// All of an issue's records go out in the same cycle. An issue that does
// not fit in the room left waits, and the cycle does not skip ahead to a
// smaller issue behind it. Its events are not counted in the cycle it sat
// out.
func TestRun_IssueThatDoesNotFitWaits(t *testing.T) {
	mc := cycleTestClient(
		[]string{"records=2,pad=0"},
		[]string{"records=2,pad=0", "fail"},
		[]string{oneRecord},
	)

	served, logs := runCycleWithLimit(t, mc, TargetForgeGitHub, 3)
	if got := strings.Join(served, ","); got != "10001,10001" {
		t.Errorf("cycle 1 served %s, want only PROJ-1's two records", got)
	}
	if want := "the cycle holds 2 dispatch records and the 2 of PROJ-2 do not fit in the room left (limit: 3 records and 768 KB of GitHub job output); it and the 1 active issue(s) behind it wait for the next cycle"; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
	if !storedLastCheckAt(t, mc, "PROJ-2").IsZero() {
		t.Error("cycle 1 advanced the lastCheck of the issue that did not fit")
	}
	if mc.listCommentsCalls["PROJ-3"] != 0 {
		t.Error("cycle 1 skipped ahead to PROJ-3")
	}
	if strings.Contains(logs, "because matching them failed") {
		t.Errorf("cycle 1 counted the events of an issue it did not take:\n%s", logs)
	}

	served, logs = runCycleWithLimit(t, mc, TargetForgeGitHub, 3)
	if got := strings.Join(served, ","); got != "10002,10002,10003" {
		t.Errorf("cycle 2 served %s, want PROJ-2's two records and then PROJ-3", got)
	}
	if want := "dropped 1 of 3 events this cycle because matching them failed"; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
}

// An issue with more records than the limit is taken when the cycle holds
// none, so it is dispatched alone and does not hold back the issues behind
// it.
func TestRun_IssueOverTheLimitGoesAlone(t *testing.T) {
	mc := cycleTestClient(
		[]string{oneRecord},
		[]string{"records=3,pad=0"},
		[]string{oneRecord},
	)

	for cycle, want := range []string{"10001", "10002,10002,10002", "10003"} {
		served, _ := runCycleWithLimit(t, mc, TargetForgeGitHub, 2)
		if got := strings.Join(served, ","); got != want {
			t.Errorf("cycle %d served %s, want %s", cycle+1, got, want)
		}
	}
}

// On the GitHub target a cycle also stops before the issue whose records
// would take the matrix output past 768 KB. GitLab has no batch output, so
// the size limit does not apply there.
func TestRun_StopsBeforeTheSizeLimit(t *testing.T) {
	// Five issues with one record of about 200 KB each.
	big := []string{"records=1,pad=100000"}

	served, logs := runCycleWithLimit(t, cycleTestClient(big, big, big, big, big), TargetForgeGitHub, 0)
	if got := strings.Join(served, ","); got != "10001,10002,10003" {
		t.Errorf("GitHub served %s, want the three issues that fit in 768 KB", got)
	}
	if want := "the 1 of PROJ-4 do not fit in the room left"; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}

	served, _ = runCycleWithLimit(t, cycleTestClient(big, big, big, big, big), TargetForgeGitLab, 0)
	if got := strings.Join(served, ","); got != "10001,10002,10003,10004,10005" {
		t.Errorf("GitLab served %s, want all five", got)
	}
}
