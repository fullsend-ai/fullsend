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

const ownCandidate = "candidate:github.com/acme/platform"

// sharedRun is one issue, PROJ-1, polled by acme/platform with stubMatcher.
type sharedRun struct {
	mc *mockClient
	p  *Poller
}

func newSharedRun(t *testing.T, shared bool, agents []string, labels []string, log ...jira.ChangelogEntry) sharedRun {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	issue := authTestIssue("PROJ-1", now)
	issue.Fields.Labels = labels
	mc.searchResult = []jira.Issue{issue}
	mc.changelog["PROJ-1"] = log
	setLastCheck(mc, "PROJ-1", "acme", "platform", now.Add(-2*time.Hour))
	p := authTestPoller(mc, &stubMatcher{agents: agents}, Authorization{Configured: true})
	p.opts.SharedJira = shared
	return sharedRun{mc: mc, p: p}
}

func (r sharedRun) run(t *testing.T) {
	t.Helper()
	if err := r.p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
}

// TestRunSharedJira_RequestRegistersCandidate covers ADR 0186 item 2: a
// request for triage or code adds this repository's candidate: label.
func TestRunSharedJira_RequestRegistersCandidate(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	request := labelAdd("100", coordPerson, now.Add(-30*time.Minute), "ready-for-triage")
	tests := []struct {
		name   string
		shared bool
		agents []string
		want   []string
	}{
		{"triage request", true, []string{"triage"}, []string{"PROJ-1 " + ownCandidate}},
		{"code request", true, []string{"code"}, []string{"PROJ-1 " + ownCandidate}},
		{"another agent's request", true, []string{"review"}, nil},
		{"no agent matched", true, nil, nil},
		{"without shared_jira", false, []string{"triage"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newSharedRun(t, tt.shared, tt.agents, []string{"ready-for-triage"}, request)
			r.run(t)
			if !slices.Equal(r.mc.addedLabels, tt.want) {
				t.Errorf("added labels = %v, want %v", r.mc.addedLabels, tt.want)
			}
		})
	}
}

// TestRunSharedJira_RegistrationFailureHoldsTheIssue covers ADR 0186 item
// 2: the search for open steps finds an issue only by this repository's
// candidate: label, so a cycle that cannot add it sends none of the
// issue's records and leaves its lastCheck, and the next cycle takes the
// request once the label goes on.
func TestRunSharedJira_RegistrationFailureHoldsTheIssue(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	r := newSharedRun(t, true, []string{"triage"}, []string{"ready-for-triage"}, labelAdd("100", coordPerson, now.Add(-30*time.Minute), "ready-for-triage"))
	before := storedLastCheckAt(t, r.mc, "PROJ-1")
	r.mc.addLabelErr = errors.New("jira api: 403")
	if err := r.p.Run(context.Background()); err == nil {
		t.Fatal("Run() = nil, want the failure of the only issue to fail the cycle")
	}
	if !strings.Contains(logs.String(), "WARNING: PROJ-1: registering as a candidate with label "+ownCandidate+" failed: jira api: 403") {
		t.Errorf("no warning for the failed registration; log:\n%s", logs.String())
	}
	if len(r.p.dispatches) != 0 {
		t.Errorf("dispatched %d records, want none while the issue is not registered", len(r.p.dispatches))
	}
	if got := storedLastCheckAt(t, r.mc, "PROJ-1"); !got.Equal(before) {
		t.Errorf("lastCheck = %v, want it left at %v", got, before)
	}

	// Once the label goes on, the request is held for its step and
	// lastCheck moves on.
	r.mc.addLabelErr = nil
	r.mc.addedLabels = nil
	r.run(t)
	if !slices.Equal(r.mc.addedLabels, []string{"PROJ-1 " + ownCandidate}) {
		t.Errorf("next cycle: added %v, want the registration", r.mc.addedLabels)
	}
	if got := storedLastCheckAt(t, r.mc, "PROJ-1"); !got.After(now.Add(-30 * time.Minute)) {
		t.Errorf("lastCheck = %v, want past the request", got)
	}
}

// TestRunSharedJira_RegistrationIsNotBoundByTheLabelBudget covers the
// registration's own time limit: it is part of taking the issue, so the
// budget of the label writes after the commit does not apply to it.
func TestRunSharedJira_RegistrationIsNotBoundByTheLabelBudget(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newSharedRun(t, true, []string{"triage"}, []string{"ready-for-triage"}, labelAdd("100", coordPerson, now.Add(-30*time.Minute), "ready-for-triage"))
	r.p.opts.RemoveLabelsTimeout = time.Nanosecond
	r.run(t)
	if !slices.Equal(r.mc.addedLabels, []string{"PROJ-1 " + ownCandidate}) {
		t.Errorf("added %v, want the registration", r.mc.addedLabels)
	}
}

// TestRunSharedJira_OwnCandidateSearch covers ADR 0186 item 2: an issue
// with this repository's candidate: label is searched with no updated
// restriction and read even with nothing new since its lastCheck.
func TestRunSharedJira_OwnCandidateSearch(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for _, shared := range []bool{true, false} {
		mc := newMockClient()
		idle := authTestIssue("PROJ-1", now.Add(-48*time.Hour))
		idle.Fields.Labels = []string{ownCandidate}
		other := authTestIssue("PROJ-2", now.Add(-48*time.Hour))
		other.Fields.Labels = []string{"candidate:github.com/acme/other"}
		mc.searchResult = []jira.Issue{idle, other}
		mc.changelog["PROJ-1"] = []jira.ChangelogEntry{labelAdd("1", coordSelf, now.Add(-50*time.Hour), ownCandidate)}
		// lastCheck after updated: the activity filter would skip both.
		setLastCheck(mc, "PROJ-1", "acme", "platform", now.Add(-47*time.Hour))
		setLastCheck(mc, "PROJ-2", "acme", "platform", now.Add(-47*time.Hour))
		p := authTestPoller(mc, &stubMatcher{agents: []string{"triage"}}, Authorization{Configured: true})
		p.opts.SharedJira = shared
		if err := p.Run(context.Background()); err != nil {
			t.Fatalf("shared=%v: Run() error: %v", shared, err)
		}

		if !shared {
			if len(mc.queries) != 1 || mc.listCommentsCalls["PROJ-1"] != 0 {
				t.Errorf("not shared: queries %q, PROJ-1 read %d times; want one search and no read", mc.queries, mc.listCommentsCalls["PROJ-1"])
			}
			continue
		}
		if len(mc.queries) != 2 {
			t.Fatalf("shared: queries = %q, want two", mc.queries)
		}
		q := mc.queries[1]
		if !strings.Contains(q, `labels = "`+ownCandidate+`"`) || strings.Contains(q, "updated >=") || !strings.HasPrefix(q, `project = "PROJ" AND (`) {
			t.Errorf("shared: the candidate search is %q", q)
		}
		if mc.listCommentsCalls["PROJ-1"] != 1 {
			t.Errorf("shared: PROJ-1 read %d times, want once", mc.listCommentsCalls["PROJ-1"])
		}
		if mc.listCommentsCalls["PROJ-2"] != 0 {
			t.Errorf("shared: PROJ-2, another repository's candidate, was read")
		}
	}
}

func TestRunSharedJira_CandidateSearchFailureFailsCycle(t *testing.T) {
	r := newSharedRun(t, true, nil, nil)
	r.mc.searchErr = nil
	calls := 0
	r.p.client = &failingSecondSearch{mockClient: r.mc, calls: &calls}
	err := r.p.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "search issues labelled "+ownCandidate) {
		t.Errorf("Run() error = %v, want the candidate search's failure", err)
	}
}

// failingSecondSearch fails every search after the first.
type failingSecondSearch struct {
	*mockClient
	calls *int
}

func (c *failingSecondSearch) SearchIssues(ctx context.Context, jql string, limit int, properties ...string) ([]jira.Issue, error) {
	*c.calls++
	if *c.calls > 1 {
		return nil, errors.New("jira api: 500")
	}
	return c.mockClient.SearchIssues(ctx, jql, limit, properties...)
}

func TestRunSharedJira_TruncatedCandidateSearchWarns(t *testing.T) {
	logs := captureLog(t)
	r := newSharedRun(t, true, nil, nil)
	r.p.client = &truncatingSecondSearch{mockClient: r.mc}
	r.run(t)
	if !strings.Contains(logs.String(), "WARNING: the search for issues labelled "+ownCandidate+" stopped after 0 issues") {
		t.Errorf("no truncation warning; log:\n%s", logs.String())
	}
}

type truncatingSecondSearch struct {
	*mockClient
	calls int
}

func (c *truncatingSecondSearch) SearchIssues(ctx context.Context, jql string, limit int, properties ...string) ([]jira.Issue, error) {
	c.calls++
	if c.calls > 1 {
		return nil, jira.ErrSearchTruncated
	}
	return c.mockClient.SearchIssues(ctx, jql, limit, properties...)
}

// TestRunSharedJira_IncompleteChangelogFailsClosed: with shared_jira, an
// issue whose changelog Jira did not serve to its newest entry starts
// nothing and keeps its lastCheck.
func TestRunSharedJira_IncompleteChangelogFailsClosed(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	r := newSharedRun(t, true, []string{"triage"}, []string{"ready-for-triage"}, labelAdd("100", coordPerson, now.Add(-30*time.Minute), "ready-for-triage"))
	r.mc.recheckChangelog = func(_ context.Context, key string) ([]jira.ChangelogEntry, bool, error) {
		return r.mc.changelog[key], false, nil
	}
	before := storedLastCheckAt(t, r.mc, "PROJ-1")
	// The issue fails, so a cycle with nothing else to read fails too.
	if err := r.p.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "all 1 active issues failed") {
		t.Errorf("Run() error = %v, want the failed issue to fail the cycle", err)
	}
	if len(r.p.dispatches) != 0 || len(r.mc.addedLabels) != 0 {
		t.Errorf("dispatched %v and added %v from an incomplete changelog", r.p.dispatches, r.mc.addedLabels)
	}
	if after := storedLastCheckAt(t, r.mc, "PROJ-1"); !after.Equal(before) {
		t.Errorf("lastCheck moved from %v to %v", before, after)
	}
	if !strings.Contains(logs.String(), "WARNING: processing PROJ-1: its changelog could not be read to the newest entry") {
		t.Errorf("no warning; log:\n%s", logs.String())
	}
}

func TestRunSharedJira_WarnsOnLabelsWithTheWrongAuthor(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	tgt := "target:github.com/acme/platform"
	force := "force-target:github.com/acme/platform"
	r := newSharedRun(t, true, nil, []string{tgt, force},
		labelAdd("1", coordOther, now.Add(-40*time.Minute), tgt),
		labelAdd("2", coordBot, now.Add(-30*time.Minute), force))
	r.run(t)
	out := logs.String()
	for _, want := range []string{
		`WARNING: PROJ-1: label "` + tgt + `" was not added by this poller's Jira account, so it is ignored; repositories that share a Jira project must use one Jira account`,
		`WARNING: PROJ-1: label "` + force + `" was not added by a person, so it is ignored`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q; log:\n%s", want, out)
		}
	}
	for _, id := range []string{coordOther.AccountID, coordBot.AccountID} {
		if strings.Contains(out, id) {
			t.Errorf("a warning names account %s", id)
		}
	}
}

func TestRunSharedJira_NoIdentityStopsCycle(t *testing.T) {
	mc := newMockClient()
	p := newTestPoller(mc, &stubMatcher{}, Options{
		TargetRepo: "group/project", TargetForge: TargetForgeGitLab,
		JiraBaseURL: "https://acme.atlassian.net", JiraProjects: []string{"PROJ"},
		Dispatcher: &recordingDispatcher{}, SharedJira: true,
	})
	err := p.Run(context.Background())
	if err == nil || !strings.HasPrefix(err.Error(), "shared_jira: ") {
		t.Errorf("Run() error = %v, want a shared_jira identity error", err)
	}
	if len(mc.queries) != 0 {
		t.Errorf("searched %q before stopping", mc.queries)
	}
}

// TestRunSharedJira_RegisteredIssueFoundNextCycle runs two cycles: the
// first registers on the request, and the second finds the issue through
// its candidate: label alone, the label counting as the shared account's.
func TestRunSharedJira_RegisteredIssueFoundNextCycle(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	r := newSharedRun(t, true, []string{"triage"}, []string{"ready-for-triage"}, labelAdd("100", coordPerson, now.Add(-30*time.Minute), "ready-for-triage"))
	r.mc.applyLabelWrites = true
	r.mc.clock = func() time.Time { return now.Add(-20 * time.Minute) }
	r.run(t)
	if got := r.mc.searchResult[0].Fields.Labels; !slices.Contains(got, ownCandidate) {
		t.Fatalf("labels after the first cycle = %v", got)
	}

	r.mc.queries = nil
	r.run(t)
	if len(r.mc.queries) != 2 {
		t.Fatalf("second cycle queries = %q", r.mc.queries)
	}
	st := r.p.coordStateOf(r.mc.searchResult[0], r.mc.changelog["PROJ-1"], time.Time{})
	if _, ok := st.candidates["github.com/acme/platform"]; !ok || len(st.ignored) != 0 {
		t.Errorf("state after registration: candidates %v, ignored %v", st.candidates, st.ignored)
	}
	if strings.Contains(logs.String(), "so it is ignored") {
		t.Errorf("the poller's own label drew a warning; log:\n%s", logs.String())
	}
}

func TestRunSharedJira_AlreadyRegisteredWritesNothing(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	r := newSharedRun(t, true, []string{"triage"}, []string{"ready-for-triage", ownCandidate},
		labelAdd("90", coordSelf, now.Add(-50*time.Minute), ownCandidate),
		labelAdd("100", coordPerson, now.Add(-30*time.Minute), "ready-for-triage"))
	r.run(t)
	if slices.Contains(r.mc.addedLabels, "PROJ-1 "+ownCandidate) {
		t.Errorf("added %v though this repository is already a candidate", r.mc.addedLabels)
	}
}

// A wrong-author label warns once: when it is new since lastCheck, not on
// every later read.
func TestRunSharedJira_IgnoredLabelWarnsOnlyWhenNew(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	logs := captureLog(t)
	tgt := "target:github.com/acme/platform"
	r := newSharedRun(t, true, nil, []string{tgt}, labelAdd("1", coordOther, now.Add(-3*time.Hour), tgt))
	r.run(t)
	if strings.Contains(logs.String(), "so it is ignored") {
		t.Errorf("warned about a label added before lastCheck; log:\n%s", logs.String())
	}
}

func TestIsPerson(t *testing.T) {
	p := &Poller{selfAccountID: selfAccount}
	tests := []struct {
		name string
		u    jira.User
		want bool
	}{
		{"person", coordPerson, true},
		{"Data Center person with a name only", jira.User{Name: "jdoe"}, true},
		{"no author", jira.User{}, false},
		{"automation", coordBot, false},
		{"the shared account", coordSelf, false},
	}
	for _, tt := range tests {
		if got := p.isPerson(tt.u); got != tt.want {
			t.Errorf("%s: isPerson = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// Labels the issue was created with belong to its creator, never to the
// reporter, a field anyone who edits the issue can set.
func TestCoordStateOf_CreationLabelsBelongToTheCreator(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	force := "force-target:github.com/acme/platform"
	p := &Poller{selfAccountID: selfAccount}
	issue := authTestIssue("PROJ-1", now)
	issue.Fields.Labels = []string{force}
	issue.Fields.Reporter = coordPerson

	issue.Fields.Creator = coordBot
	if st := p.coordStateOf(issue, nil, now); len(st.forceTargets) != 0 {
		t.Errorf("an automation created the issue with %s set to a person's reporter, and it counted", force)
	}
	issue.Fields.Creator = jira.User{}
	if st := p.coordStateOf(issue, nil, now); len(st.forceTargets) != 0 {
		t.Error("with no creator the creation label counted")
	}
	issue.Fields.Creator = coordPerson
	if st := p.coordStateOf(issue, nil, now); len(st.forceTargets) != 1 {
		t.Error("a person created the issue with force-target: and it did not count")
	}
}

// A step that stops this cycle keeps its hold until the stop is in the
// changelog, but registers nothing; a registered repository keeps its
// candidate: label until the step ends.
func TestPlanCandidate_Stopping(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name       string
		registered bool
		holds      requestHolds
		want       []coordWrite
	}{
		{name: "a stopping step does not register", holds: requestHolds{agentTriage: now}},
		{name: "another held request still registers", holds: requestHolds{agentTriage: now, agentCode: now},
			want: []coordWrite{{kind: coordCandidate, add: true}}},
		{name: "a registered repository keeps its label", registered: true, holds: requestHolds{agentTriage: now}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Poller{selfRepoID: selfRepo}
			st := &coordState{candidates: map[string]time.Time{}}
			if tt.registered {
				st.candidates[selfRepo] = now
			}
			pc := &pendingCheckpoint{holds: tt.holds, stopping: map[string]bool{agentTriage: true}}
			p.planCandidate(pc, st, codeNone)
			if !slices.Equal(pc.coordWrites, tt.want) {
				t.Errorf("writes = %+v, want %+v", pc.coordWrites, tt.want)
			}
			if _, ok := pc.holds[agentTriage]; !ok {
				t.Error("planCandidate dropped the stopping step's hold")
			}
		})
	}
}
