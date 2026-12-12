package jirapoll

import (
	"context"
	"encoding/json"
	"errors"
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
type skipMatcher struct {
	skip, fail, twice map[string]bool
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
	if err == nil && m.twice[key] {
		code := records[0]
		code.Agent = "code"
		records = append([]DispatchRecord{code}, records...)
	}
	return records, err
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
	seedSlashCommandIssues(mc, "PROJ-1", "PROJ-2")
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

// TestRunGitHubTarget_CredentialHoldsIssue is the card's T1: an issue
// whose record holds a Jira credential is held whole and fails the run,
// naming the issue and the variable but not the value. It takes no room,
// so the issue behind it is still sent in a cycle limited to one record.
func TestRunGitHubTarget_CredentialHoldsIssue(t *testing.T) {
	mc := newMockClient()
	seedSlashCommandIssues(mc, "PROJ-1", "PROJ-2")
	mc.comments["PROJ-1"][0].Body = "/fs-triage the token is " + testJiraToken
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
			seedSlashCommandIssues(mc, "PROJ-1", "PROJ-2")
			mc.comments["PROJ-1"][0].Body = "/fs-triage " + testJiraToken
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
	seedSlashCommandIssues(mc, "PROJ-1", "PROJ-2")
	// Older than the checkpoint's 10-second safety margin, so a committed
	// lastCheck passes them and the second cycle does not read them again.
	for _, key := range []string{"PROJ-1", "PROJ-2"} {
		mc.comments[key][0].Created = time.Now().Add(-time.Minute).Format("2006-01-02T15:04:05.000-0700")
	}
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
	seedSlashCommandIssues(mc, "PROJ-1", "PROJ-2", "PROJ-3", "PROJ-4")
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

// TestRunGitHubTarget_BudgetRefusalFailsRun is D2: on GitHub a record over
// the transport budget advances its issue's lastCheck, as on GitLab
// (TestRunGitLabTarget_TransportBudgetRefusalAdvancesCheckpoint), but
// fails the run so the lost request is seen.
func TestRunGitHubTarget_BudgetRefusalFailsRun(t *testing.T) {
	mc := newMockClient()
	seedSlashCommandIssues(mc, "PROJ-1", "PROJ-2")
	d := &recordingDispatcher{refuseFor: map[string]bool{"PROJ-2": true}}
	p := newTestPoller(mc, skipMatcher{}, githubTargetOptions(d))

	err := p.Run(context.Background())
	if !errors.Is(err, dispatch.ErrTransportBudget) || !strings.Contains(err.Error(), "1 dispatch record(s) exceeded the transport budget") {
		t.Fatalf("Run() error = %v, want the refusal reported", err)
	}
	if got := lastCheckSet(t, p, "PROJ-1", "PROJ-2"); !got["PROJ-1"] || !got["PROJ-2"] {
		t.Errorf("lastCheck committed = %v, want both", got)
	}
}

// TestRunGitHubTarget_NothingToSendStaysGreen is the card's T3: a cycle
// without records makes no dispatch call and commits the checkpoint of an
// issue whose events matched no agent.
func TestRunGitHubTarget_NothingToSendStaysGreen(t *testing.T) {
	mc := newMockClient()
	seedSlashCommandIssues(mc, "PROJ-1")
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
	seedSlashCommandIssues(mc, "PROJ-1")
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

func TestCredentialIn(t *testing.T) {
	record := func(payload string) []DispatchRecord {
		return []DispatchRecord{{Agent: "triage", StatusNumber: "PROJ-1", EventPayload: []byte(payload)}}
	}
	creds := map[string]string{
		"B_TOKEN": "secret-b",
		"A_TOKEN": "secret-a",
		"EMPTY":   "",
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
	// can encode is screened however deep. (Go 1.26 encodes this one but
	// cannot decode it; Go 1.27 does not encode it, so it is not sendable.)
	deep := record(strings.Repeat("[", 10000) + `"secret-a"` + strings.Repeat("]", 10000))
	want := "A_TOKEN"
	if _, err := json.Marshal(deep[0]); err != nil {
		want = ""
	}
	if got := credentialIn(deep, creds); got != want {
		t.Errorf("credentialIn of a deep record = %q, want %q", got, want)
	}
}
