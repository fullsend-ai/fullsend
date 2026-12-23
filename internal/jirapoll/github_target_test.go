package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/dispatch"
	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// The tests in this file run the poller with an output driver on a GitHub
// target, as `fullsend poll --dispatch-workflow` does: the records are
// sent from the poll itself, and an issue's lastCheck commits only once
// all of its records were sent.

const testJiraToken = "fake-jira-token-for-the-screen"

func githubTargetOptions(d RecordDispatcher) Options {
	return Options{
		TargetRepo:   "acme/widgets",
		JiraBaseURL:  "https://acme.atlassian.net",
		JiraProjects: []string{"PROJ"},
		Dispatcher:   d,
		Credentials: map[string]string{
			"FULLSEND_JIRA_TOKEN": " " + testJiraToken + "\n",
			"FULLSEND_JIRA_EMAIL": "",
		},
	}
}

// skipMatcher embeds each event in its record as the CEL matcher does,
// except that the events of the issues in skip match no agent, those in
// fail fail to match, and those in twice give a code and a triage record.
// With pad, each record also carries that many bytes of padding, as a
// record with a long label list would.
type skipMatcher struct {
	skip, fail, twice map[string]bool
	pad               int
}

func (m skipMatcher) Match(ctx context.Context, event *normevent.Event) ([]DispatchRecord, error) {
	key := event.Entity.Key
	if m.skip[key] {
		return nil, nil
	}
	if m.fail[key] {
		return nil, errors.New("match failed")
	}
	records, err := embeddingMatcher{}.Match(ctx, event)
	if err == nil && m.pad > 0 {
		records[0].TriggerSource = strings.Repeat("x", m.pad)
	}
	if err == nil && m.twice[key] {
		code := records[0]
		code.Agent = "code"
		records = append([]DispatchRecord{code}, records...)
	}
	return records, err
}

// addLabelAdds gives each of keys n more label adds, each its own event.
func addLabelAdds(mc *mockClient, n int, keys ...string) {
	for _, key := range keys {
		first := mc.changelog[key][0]
		for i := range n {
			c := first
			c.ID = fmt.Sprintf("%s%d", first.ID, i)
			c.Items = []jira.ChangeItem{{Field: "labels", ToString: fmt.Sprintf("%s-%d", first.Items[0].ToString, i)}}
			mc.changelog[key] = append(mc.changelog[key], c)
		}
	}
}

// setLabelAdded changes the label of key's seeded label add.
func setLabelAdded(mc *mockClient, key, label string) {
	mc.changelog[key][0].Items[0].ToString = label
}

// ageLabelAdds makes the seeded label add of each of keys a minute old.
func ageLabelAdds(mc *mockClient, keys ...string) {
	for _, key := range keys {
		mc.changelog[key][0].Created = time.Now().Add(-time.Minute).Format("2006-01-02T15:04:05.000-0700")
	}
}

func sentKeys(records []DispatchRecord) []string {
	var keys []string
	for _, r := range records {
		keys = append(keys, r.StatusNumber)
	}
	return keys
}

// lastCheckSet reports which of keys have a committed lastCheck.
func lastCheckSet(t *testing.T, p *Poller, keys ...string) map[string]bool {
	t.Helper()
	set := map[string]bool{}
	for _, key := range keys {
		lc, err := p.readLastCheck(context.Background(), key)
		if err != nil {
			t.Fatalf("read lastCheck of %s: %v", key, err)
		}
		set[key] = !lc.IsZero()
	}
	return set
}

func TestRunGitHubTarget_DispatchesAndCommitsCheckpoints(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2")
	d := &recordingDispatcher{}
	p := newTestPoller(mc, skipMatcher{}, githubTargetOptions(d))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-1", "PROJ-2"}) {
		t.Fatalf("dispatched %v, want PROJ-1 and PROJ-2", got)
	}
	if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); !got["PROJ-1"] || !got["PROJ-2"] {
		t.Errorf("lastCheck committed = %v, want both", got)
	}
}

type contextRecordingDispatcher struct {
	recordingDispatcher
	contexts []context.Context
}

func (d *contextRecordingDispatcher) Dispatch(ctx context.Context, record DispatchRecord) error {
	d.contexts = append(d.contexts, ctx)
	return d.recordingDispatcher.Dispatch(ctx, record)
}

func TestRunGitHubTarget_DispatchUsesCallerContext(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1")
	d := &contextRecordingDispatcher{}
	opts := githubTargetOptions(d)
	opts.TargetForge = TargetForgeGitHub
	opts.DispatchTimeLimit = time.Second
	p := New(mc, skipMatcher{twice: map[string]bool{"PROJ-1": true}}, opts)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := p.Run(ctx); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-1", "PROJ-1"}) {
		t.Fatalf("dispatched %v, want two records for PROJ-1", got)
	}
	for i, got := range d.contexts {
		if got != ctx {
			t.Errorf("dispatch %d received a context other than the caller's", i+1)
		}
	}
	if !lastCheckSet(t, p, "PROJ-1")["PROJ-1"] {
		t.Error("lastCheck was not committed after both records dispatched")
	}
}

// TestRunGitHubTarget_CredentialHoldsIssue is the card's T1: an issue
// whose record holds a Jira credential is held whole and fails the run,
// naming the issue and the variable but not the value. It takes no room,
// so the issue behind it is still sent in a cycle limited to one record.
func TestRunGitHubTarget_CredentialHoldsIssue(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2")
	setLabelAdded(mc, "PROJ-1", testJiraToken)
	d := &recordingDispatcher{}
	opts := githubTargetOptions(d)
	opts.MaxDispatchesPerCycle = 1
	p := newTestPoller(mc, skipMatcher{}, opts)

	err := p.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "PROJ-1 (FULLSEND_JIRA_TOKEN)") {
		t.Fatalf("Run() error = %v, want the held issue and the variable named", err)
	}
	if strings.Contains(err.Error(), testJiraToken) {
		t.Errorf("Run() error contains the credential value: %v", err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-2"}) {
		t.Fatalf("dispatched %v, want only PROJ-2", got)
	}
	if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); got["PROJ-1"] || !got["PROJ-2"] {
		t.Errorf("lastCheck committed = %v, want PROJ-2 only", got)
	}
}

// TestRunGitHubTarget_CredentialHoldBesideFailedIssue verifies a held
// issue is named in the run's error when the only other issue failed to
// process (the error is the hold alone) or had every event dropped (the
// hold is joined to the guard's message, which does not count the held
// issue). Neither lastCheck advances.
func TestRunGitHubTarget_CredentialHoldBesideFailedIssue(t *testing.T) {
	for name, setup := range map[string]func(*mockClient, *skipMatcher){
		"comments unavailable": func(mc *mockClient, _ *skipMatcher) { mc.commentErr["PROJ-2"] = errors.New("comments unavailable") },
		"validation fails":     func(mc *mockClient, _ *skipMatcher) { mc.searchResult[1].ID = "not-a-number" },
		"match fails":          func(_ *mockClient, m *skipMatcher) { m.fail = map[string]bool{"PROJ-2": true} },
	} {
		t.Run(name, func(t *testing.T) {
			mc := newMockClient()
			seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2")
			setLabelAdded(mc, "PROJ-1", testJiraToken)
			var m skipMatcher
			setup(mc, &m)
			d := &recordingDispatcher{}
			p := newTestPoller(mc, m, githubTargetOptions(d))

			err := p.Run(context.Background())
			if err == nil || !strings.Contains(err.Error(), "PROJ-1 (FULLSEND_JIRA_TOKEN)") {
				t.Fatalf("Run() error = %v, want the held issue named", err)
			}
			if len(d.dispatched) != 0 {
				t.Errorf("dispatched %v, want nothing", sentKeys(d.dispatched))
			}
			if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); got["PROJ-1"] || got["PROJ-2"] {
				t.Errorf("lastCheck committed = %v, want neither", got)
			}
		})
	}
}

// TestRunGitHubTarget_FailedDispatchRetriedNextCycle is the card's T4: a
// dispatch that fails after a good poll sends none of that issue's later
// records, keeps its lastCheck and fails the run, and the next cycle sends
// all of the issue's records again.
func TestRunGitHubTarget_FailedDispatchRetriedNextCycle(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2")
	// Older than the checkpoint's 10-second safety margin, so a committed
	// lastCheck passes them and the second cycle does not read them again.
	ageLabelAdds(mc, "PROJ-1", "PROJ-2")
	d := &recordingDispatcher{failFor: map[string]bool{"PROJ-2": true}}
	p := newTestPoller(mc, skipMatcher{twice: map[string]bool{"PROJ-2": true}}, githubTargetOptions(d))

	if err := p.Run(context.Background()); !errors.Is(err, errDispatchRejected) {
		t.Fatalf("first Run() error = %v, want the dispatch failure", err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-1", "PROJ-2"}) {
		t.Fatalf("first cycle tried %v, want PROJ-1 and only the first record of PROJ-2", got)
	}
	if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); !got["PROJ-1"] || got["PROJ-2"] {
		t.Fatalf("lastCheck committed = %v, want PROJ-1 only", got)
	}

	d.failFor = nil
	d.dispatched = nil
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("second Run() error: %v", err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-2", "PROJ-2"}) {
		t.Errorf("second cycle dispatched %v, want both PROJ-2 records and PROJ-1 not", got)
	}
	if got := lastCheckSet(t, p, "PROJ-2"); !got["PROJ-2"] {
		t.Errorf("PROJ-2 lastCheck not committed after the retry")
	}
}

// TestRunGitHubTarget_StopKeepsLaterCheckpoints verifies a failure that
// wraps ErrStopDispatch ends the sending: the failed issue and every later
// issue with records keep their lastCheck, while an issue with nothing to
// send still commits its checkpoint.
func TestRunGitHubTarget_StopKeepsLaterCheckpoints(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2", "PROJ-3", "PROJ-4")
	d := &recordingDispatcher{stopFor: map[string]bool{"PROJ-2": true}}
	p := newTestPoller(mc, skipMatcher{skip: map[string]bool{"PROJ-4": true}}, githubTargetOptions(d))

	err := p.Run(context.Background())
	if !errors.Is(err, ErrStopDispatch) || !strings.Contains(err.Error(), "for 2 issue(s)") {
		t.Fatalf("Run() error = %v, want the stop, counting PROJ-2 and PROJ-3", err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-1", "PROJ-2"}) {
		t.Fatalf("dispatched %v, want PROJ-1 and PROJ-2 only", got)
	}
	want := map[string]bool{"PROJ-1": true, "PROJ-2": false, "PROJ-3": false, "PROJ-4": true}
	if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2", "PROJ-3", "PROJ-4"); !maps.Equal(got, want) {
		t.Errorf("lastCheck committed = %v, want %v", got, want)
	}
}

// budgetCheckingDispatcher keeps budget checks separate from dispatch
// attempts, so a test can distinguish holding an issue from sending it.
type budgetCheckingDispatcher struct {
	*recordingDispatcher
	check func(DispatchRecord) error
}

func (d budgetCheckingDispatcher) CheckRecordBudget(record DispatchRecord) error {
	return d.check(record)
}

func TestRunGitHubTarget_BudgetCheckHoldsWholeIssue(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2")
	logs := captureLog(t)
	d := budgetCheckingDispatcher{
		recordingDispatcher: &recordingDispatcher{},
		check: func(r DispatchRecord) error {
			if r.StatusNumber == "PROJ-1" && r.Agent == "triage" {
				return fmt.Errorf("its inputs take 65536 bytes: %w", dispatch.ErrTransportBudget)
			}
			return nil
		},
	}
	opts := githubTargetOptions(d)
	opts.MaxDispatchesPerCycle = 1
	p := newTestPoller(mc, skipMatcher{twice: map[string]bool{"PROJ-1": true}}, opts)
	old := json.RawMessage(`"` + time.Now().Add(-time.Hour).Format(time.RFC3339Nano) + `"`)
	mc.properties["PROJ-1"] = map[string]json.RawMessage{p.lastCheckKey(): old}

	err := p.Run(context.Background())
	if !errors.Is(err, dispatch.ErrTransportBudget) ||
		!strings.Contains(err.Error(), "PROJ-1") || !strings.Contains(err.Error(), "65536 bytes") {
		t.Fatalf("Run() error = %v, want the issue and size of the refusal", err)
	}
	if !strings.Contains(logs.String(), "lastCheck was not advanced") {
		t.Errorf("log = %q, want the held checkpoint reported", logs.String())
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-2"}) {
		t.Errorf("dispatched %v, want PROJ-2 only even with a one-record cycle", got)
	}
	if got := mc.properties["PROJ-1"][p.lastCheckKey()]; string(got) != string(old) {
		t.Errorf("held lastCheck = %s, want %s unchanged", got, old)
	}
	if got := lastCheckSet(t, p, "PROJ-2"); !got["PROJ-2"] {
		t.Error("healthy issue's lastCheck was not committed")
	}
}

// A budget refusal at send time still holds the GitHub issue and stops
// sending its remaining records, even without a local checker.
func TestRunGitHubTarget_AllIssuesHeldByBudget(t *testing.T) {
	for _, failedRead := range []bool{false, true} {
		name := "both issues held"
		if failedRead {
			name = "one issue held beside a read error"
		}
		t.Run(name, func(t *testing.T) {
			mc := newMockClient()
			seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2")
			if failedRead {
				mc.commentErr["PROJ-2"] = errors.New("comments unavailable")
			}
			d := budgetCheckingDispatcher{
				recordingDispatcher: &recordingDispatcher{},
				check:               func(DispatchRecord) error { return dispatch.ErrTransportBudget },
			}
			p := newTestPoller(mc, skipMatcher{}, githubTargetOptions(d))

			err := p.Run(context.Background())
			if !errors.Is(err, dispatch.ErrTransportBudget) || !strings.Contains(err.Error(), "holding PROJ-1") {
				t.Fatalf("Run() error = %v, want a budget refusal naming PROJ-1", err)
			}
			if !failedRead && !strings.Contains(err.Error(), "holding PROJ-2") {
				t.Errorf("Run() error = %v, want it to name PROJ-2 as well", err)
			}
			if len(d.dispatched) != 0 {
				t.Fatalf("attempted dispatches = %v, want none", sentKeys(d.dispatched))
			}
			if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); got["PROJ-1"] || got["PROJ-2"] {
				t.Errorf("lastCheck advanced for a held issue: %v", got)
			}
		})
	}
}

func TestRunGitHubTarget_BudgetRefusalFailsRun(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2")
	d := &recordingDispatcher{refuseFor: map[string]bool{"PROJ-1": true}}
	p := newTestPoller(mc, skipMatcher{twice: map[string]bool{"PROJ-1": true}}, githubTargetOptions(d))

	err := p.Run(context.Background())
	if !errors.Is(err, dispatch.ErrTransportBudget) {
		t.Fatalf("Run() error = %v, want the refusal reported", err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-1", "PROJ-2"}) {
		t.Errorf("attempted %v, want first record of PROJ-1 and then PROJ-2", got)
	}
	if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); got["PROJ-1"] || !got["PROJ-2"] {
		t.Errorf("lastCheck committed = %v, want only PROJ-2", got)
	}
}

// TestRunGitHubTarget_DispatchSkipsMatrixLimit pins that with a dispatch
// workflow no matrix holds the records, so the dispatch file's 768 KB
// limit does not apply: two issues whose records each exceed it are sent
// whole, in one cycle.
func TestRunGitHubTarget_DispatchSkipsMatrixLimit(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2")
	addLabelAdds(mc, 7, "PROJ-1", "PROJ-2")
	d := &recordingDispatcher{maxBytes: 65535}
	p := newTestPoller(mc, perLabelMatcher{skipMatcher{pad: 50 * 1024}}, githubTargetOptions(d))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(d.dispatched) != 16 {
		t.Fatalf("dispatched %d records, want all 16", len(d.dispatched))
	}
	if size := matrixOutputSize(d.dispatched[:8]); size <= maxMatrixOutputBytes {
		t.Fatalf("one issue's records take %d bytes of matrix output, want more than the %d limit", size, maxMatrixOutputBytes)
	}
	if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); !got["PROJ-1"] || !got["PROJ-2"] {
		t.Errorf("lastCheck committed = %v, want both", got)
	}
}

// TestRunGitHubTarget_OversizedRecordFailsRun is D2 with a real record: a
// 400 KB record, which the dispatch file's matrix limit would drop behind a
// green run, reaches the dispatcher, is refused for GitHub's input limit
// and fails the run.
func TestRunGitHubTarget_OversizedRecordFailsRun(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1")
	d := &recordingDispatcher{maxBytes: 65535}
	p := newTestPoller(mc, skipMatcher{pad: 400 * 1024}, githubTargetOptions(d))

	err := p.Run(context.Background())
	if !errors.Is(err, dispatch.ErrTransportBudget) {
		t.Fatalf("Run() error = %v, want the refusal", err)
	}
	if len(d.dispatched) != 1 || recordOutputSize(d.dispatched[0]) <= maxMatrixOutputBytes {
		t.Fatalf("dispatched %d records, want the one the matrix limit would drop", len(d.dispatched))
	}
	if got := lastCheckSet(t, p, "PROJ-1"); got["PROJ-1"] {
		t.Error("PROJ-1 lastCheck advanced even though no GitHub run was started")
	}
}

// refuseCode refuses the code record of each issue for the transport
// budget.
func refuseCode(r DispatchRecord) error {
	if r.Agent == "code" {
		return fmt.Errorf("dispatch code for %s: %w", r.StatusNumber, dispatch.ErrTransportBudget)
	}
	return nil
}

// TestRunGitHubTarget_JoinedFaults pins the run's error when faults of
// different kinds meet in one cycle: each stays visible to errors.Is
// through the join, and each issue's lastCheck follows its own fault.
func TestRunGitHubTarget_JoinedFaults(t *testing.T) {
	tests := map[string]struct {
		dispatch  *recordingDispatcher
		token     bool // PROJ-1's label add holds the Jira token
		writeErr  bool // every lastCheck write fails
		want      []error
		text      string
		committed map[string]bool
	}{
		"refusal and a stop": {
			dispatch:  &recordingDispatcher{refuseFor: map[string]bool{"PROJ-1": true}, stopFor: map[string]bool{"PROJ-2": true}},
			want:      []error{dispatch.ErrTransportBudget, ErrStopDispatch},
			committed: map[string]bool{"PROJ-1": false, "PROJ-2": false, "PROJ-3": false},
		},
		"cycle stop takes precedence over discard": {
			dispatch: &recordingDispatcher{errFor: func(DispatchRecord) error {
				return errors.Join(ErrDiscardRecord, ErrStopDispatch, dispatch.ErrTransportBudget)
			}},
			want:      []error{dispatch.ErrTransportBudget, ErrStopDispatch},
			committed: map[string]bool{"PROJ-1": false, "PROJ-2": false, "PROJ-3": false},
		},
		"refusal beside another failed issue": {
			dispatch:  &recordingDispatcher{refuseFor: map[string]bool{"PROJ-1": true}, failFor: map[string]bool{"PROJ-2": true}},
			want:      []error{dispatch.ErrTransportBudget, errDispatchRejected},
			committed: map[string]bool{"PROJ-1": false, "PROJ-2": false, "PROJ-3": true},
		},
		"hold and a stop": {
			dispatch:  &recordingDispatcher{stopFor: map[string]bool{"PROJ-2": true}},
			token:     true,
			want:      []error{ErrStopDispatch},
			text:      "PROJ-1 (FULLSEND_JIRA_TOKEN)",
			committed: map[string]bool{"PROJ-1": false, "PROJ-2": false, "PROJ-3": false},
		},
		"refusal and a failed write": {
			dispatch:  &recordingDispatcher{refuseFor: map[string]bool{"PROJ-2": true}},
			writeErr:  true,
			want:      []error{dispatch.ErrTransportBudget},
			text:      "failed to commit lastCheck for 2 of 2 issues",
			committed: map[string]bool{"PROJ-1": false, "PROJ-2": false, "PROJ-3": false},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mc := newMockClient()
			seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2", "PROJ-3")
			if tc.token {
				setLabelAdded(mc, "PROJ-1", testJiraToken)
			}
			p := newTestPoller(mc, skipMatcher{}, githubTargetOptions(tc.dispatch))
			if tc.writeErr {
				mc.propertySetErr[p.lastCheckKey()] = errors.New("property write refused")
			}

			err := p.Run(context.Background())
			for _, want := range tc.want {
				if !errors.Is(err, want) {
					t.Errorf("Run() error = %v, want it to wrap %v", err, want)
				}
			}
			if tc.text != "" && (err == nil || !strings.Contains(err.Error(), tc.text)) {
				t.Errorf("Run() error = %v, want %q in it", err, tc.text)
			}
			if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2", "PROJ-3"); !maps.Equal(got, tc.committed) {
				t.Errorf("lastCheck committed = %v, want %v", got, tc.committed)
			}
		})
	}
}

// TestRunGitHubTarget_SendTimeRefusalRetried verifies that a send-time
// refusal holds the checkpoint until the issue's records can be sent.
func TestRunGitHubTarget_SendTimeRefusalRetried(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1")
	// Older than the checkpoint's 10-second safety margin, so a committed
	// lastCheck passes it and a later cycle does not read it again.
	ageLabelAdds(mc, "PROJ-1")
	d := &recordingDispatcher{errFor: refuseCode}
	p := newTestPoller(mc, skipMatcher{twice: map[string]bool{"PROJ-1": true}}, githubTargetOptions(d))

	err := p.Run(context.Background())
	if !errors.Is(err, dispatch.ErrTransportBudget) || len(d.dispatched) != 1 {
		t.Fatalf("first Run(): %v with %d attempted records, want one refusal", err, len(d.dispatched))
	}
	if got := lastCheckSet(t, p, "PROJ-1"); got["PROJ-1"] {
		t.Fatal("PROJ-1 lastCheck committed behind a refused record")
	}

	d.errFor, d.dispatched = nil, nil
	err = p.Run(context.Background())
	if err != nil {
		t.Fatalf("second Run() error = %v, want success after the refusal is resolved", err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-1", "PROJ-1"}) {
		t.Fatalf("second cycle tried %v, want both PROJ-1 records again", got)
	}
	if got := lastCheckSet(t, p, "PROJ-1"); !got["PROJ-1"] {
		t.Fatal("PROJ-1 lastCheck not committed once both records were sent")
	}

	d.dispatched = nil
	if err := p.Run(context.Background()); err != nil || len(d.dispatched) != 0 {
		t.Errorf("third Run() = %v with %d records, want nothing: the request was sent", err, len(d.dispatched))
	}
}

// TestRunGitHubTarget_NothingToSendStaysGreen is the card's T3: a cycle
// without records makes no dispatch call and commits the checkpoint of an
// issue whose events matched no agent.
func TestRunGitHubTarget_NothingToSendStaysGreen(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1")
	d := &recordingDispatcher{}
	p := newTestPoller(mc, skipMatcher{skip: map[string]bool{"PROJ-1": true}}, githubTargetOptions(d))

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(d.dispatched) != 0 {
		t.Errorf("dispatched %v, want nothing", sentKeys(d.dispatched))
	}
	if got := lastCheckSet(t, p, "PROJ-1"); !got["PROJ-1"] {
		t.Errorf("PROJ-1 lastCheck not committed")
	}

	empty := newMockClient()
	empty.searchResult = []jira.Issue{}
	if err := newTestPoller(empty, skipMatcher{}, githubTargetOptions(d)).Run(context.Background()); err != nil {
		t.Fatalf("Run() with no issues error: %v", err)
	}
	if len(d.dispatched) != 0 {
		t.Errorf("dispatched %v with no issues", sentKeys(d.dispatched))
	}
}

// TestRunGitHubTarget_CheckpointWriteFailure verifies a lastCheck that
// cannot be written fails the run after the records were sent, so the
// next cycle sends them again rather than losing them.
func TestRunGitHubTarget_CheckpointWriteFailure(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1")
	d := &recordingDispatcher{}
	p := newTestPoller(mc, skipMatcher{}, githubTargetOptions(d))
	mc.propertySetErr[p.lastCheckKey()] = errors.New("property write refused")

	err := p.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "failed to commit lastCheck for 1 of 1 issues") {
		t.Fatalf("Run() error = %v, want the checkpoint failure", err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-1"}) {
		t.Errorf("dispatched %v, want PROJ-1", got)
	}
}

func TestCredentialIn_FindsValuesInRecords(t *testing.T) {
	record := func(payload string) []DispatchRecord {
		return []DispatchRecord{{Agent: "triage", StatusNumber: "PROJ-1", EventPayload: []byte(payload)}}
	}
	creds := map[string]string{
		"B_TOKEN": "secret-b",
		"A_TOKEN": "secret-a",
		"EMPTY":   "",
		"DIGITS":  "5550123",
		"SPACES":  "  \n",
		"PADDED":  "  secret-p\n",
		"LT":      "tok<en", // json.Marshal writes the < as \u003c
	}
	tests := []struct {
		name    string
		records []DispatchRecord
		want    string
	}{
		{"none", record(`{"body":"nothing here"}`), ""},
		{"nested value", record(`{"a":[{"b":"x secret-b y"}]}`), "B_TOKEN"},
		{"object key", record(`{"secret-a":1}`), "A_TOKEN"},
		{"escaped in JSON", record(`{"b":"x tok<en y"}`), "LT"},
		{"number beyond float64", record(`{"n":1e400,"b":"x tok<en y"}`), "LT"},
		{"value of digits in a number", record(`{"n":95550123}`), "DIGITS"},
		{"repeated key", record(`{"b":"secret-a","b":"x"}`), "A_TOKEN"},
		{"first name in order", record(`{"b":"secret-b secret-a"}`), "A_TOKEN"},
		{"trimmed value", record(`{"b":"secret-p"}`), "PADDED"},
		{"top-level field", []DispatchRecord{{Agent: "secret-b", EventPayload: []byte(`{}`)}}, "B_TOKEN"},
		{"second record", append(record(`{}`), DispatchRecord{StatusNumber: "secret-a", EventPayload: []byte(`{}`)}), "A_TOKEN"},
		{"no records", nil, ""},
		{"unencodable payload", record(`{"b":"secret-a"`), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := credentialIn(tc.records, creds); got != tc.want {
				t.Errorf("credentialIn = %q, want %q", got, tc.want)
			}
		})
	}
	if got := credentialIn(record(`{"b":"anything"}`), nil); got != "" {
		t.Errorf("credentialIn with no credentials = %q, want none", got)
	}

	// The screen has no nesting limit of its own: a record the dispatcher
	// can encode is screened however deep. Go 1.26 encodes this record but
	// cannot decode it, so a decoded copy would miss the value. Go 1.27
	// does not encode it, so it is never sent; the "unencodable payload"
	// case above covers that side.
	t.Run("deep record", func(t *testing.T) {
		deep := record(strings.Repeat("[", 10000) + `"secret-a"` + strings.Repeat("]", 10000))
		if _, err := json.Marshal(deep[0]); err != nil {
			t.Skipf("this Go does not encode a record this deep, so it is never sent: %v", err)
		}
		if got := credentialIn(deep, creds); got != "A_TOKEN" {
			t.Errorf("credentialIn of a deep record = %q, want A_TOKEN", got)
		}
	})
}

func TestRunGitHubTarget_CommentOnlyIssueCannotMaskFailedLabelMatch(t *testing.T) {
	mc := newMockClient()
	seedTriageLabelIssues(mc, "PROJ-1", "PROJ-2")
	delete(mc.changelog, "PROJ-2")
	mc.comments["PROJ-2"] = []jira.Comment{{
		ID: "23", Author: jira.User{AccountID: "dev-account", AccountType: "atlassian"},
		Body: "checking in", Created: time.Now().Add(-time.Minute).Format(jiraTimeLayout),
	}}
	d := &recordingDispatcher{}
	p := newTestPoller(mc, skipMatcher{fail: map[string]bool{"PROJ-1": true}}, githubTargetOptions(d))
	err := p.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "all 1 events this cycle were dropped before dispatch (0 failed normalized-event validation, 1 failed matching)") {
		t.Fatalf("Run() error = %v, want failure for the only label add", err)
	}
	if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); got["PROJ-1"] || got["PROJ-2"] || len(d.dispatched) != 0 {
		t.Fatalf("checkpoints %v, dispatches %d, want none", got, len(d.dispatched))
	}
	p.matcher = skipMatcher{}
	if err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sentKeys(d.dispatched); !slices.Equal(got, []string{"PROJ-1"}) {
		t.Fatalf("retry sent %v, want only PROJ-1", got)
	}
	if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); !got["PROJ-1"] || !got["PROJ-2"] {
		t.Fatalf("retry checkpoints %v, want both", got)
	}
}
