package jirapoll

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/jira"
	"github.com/fullsend-ai/fullsend/internal/normevent"
)

// Tests for ADR 0085, Decision item 3: the cycle and per-issue time limits
// on reading, and a cancellation by the caller, which is neither of them.
//
// The limits run on a fakeClock, not on the runner's clock. A test double
// that stands for a slow read moves the fake clock forward; nothing else
// does, so a stalled runner cannot make a limit pass for an issue that
// must be served.

// fakeClock stands in for the runner's clock in a cycle's time limits
// (Poller.withTimeout). Its time moves only when a test double calls
// advance or block.
type fakeClock struct {
	mu   sync.Mutex
	now  time.Time
	ctxs []*limitCtx
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Now()}
}

// install makes p take its time limits from c.
func (c *fakeClock) install(p *Poller) {
	p.withTimeout = c.withTimeout
}

// withTimeout is context.WithTimeout on the fake clock. Like it, a context
// never outlives its parent's deadline and ends when its parent ends.
func (c *fakeClock) withTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	c.mu.Lock()
	deadline := c.now.Add(d)
	if pd, ok := parent.Deadline(); ok && pd.Before(deadline) {
		deadline = pd
	}
	ctx := &limitCtx{Context: parent, deadline: deadline, done: make(chan struct{})}
	c.ctxs = append(c.ctxs, ctx)
	expired := !deadline.After(c.now)
	c.mu.Unlock()
	if expired {
		ctx.end(context.DeadlineExceeded)
	}
	stop := context.AfterFunc(parent, func() { ctx.end(parent.Err()) })
	return ctx, func() {
		stop()
		ctx.end(context.Canceled)
	}
}

// advance moves the fake clock forward by d, ending every context whose
// deadline it reaches.
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	t := c.now.Add(d)
	c.mu.Unlock()
	c.advanceTo(t)
}

func (c *fakeClock) advanceTo(t time.Time) {
	c.mu.Lock()
	if t.After(c.now) {
		c.now = t
	}
	var expired []*limitCtx
	for _, ctx := range c.ctxs {
		if !ctx.deadline.After(c.now) {
			expired = append(expired, ctx)
		}
	}
	c.mu.Unlock()
	for _, ctx := range expired {
		ctx.end(context.DeadlineExceeded)
	}
}

// block stands for a call that does not return until its context ends: the
// fake clock runs to ctx's deadline and block returns ctx's error. A ctx
// that has already ended, as when the caller cancelled the cycle, returns
// at once without moving the clock.
func (c *fakeClock) block(ctx context.Context) error {
	if ctx.Err() == nil {
		deadline, ok := ctx.Deadline()
		if !ok {
			panic("fakeClock.block: the context has no deadline, so the call would never return")
		}
		c.advanceTo(deadline)
	}
	<-ctx.Done()
	return ctx.Err()
}

// limitCtx is a context made by fakeClock.withTimeout. Its deadline passes
// when the fake clock reaches it.
type limitCtx struct {
	context.Context // the parent, which serves Value
	deadline        time.Time
	done            chan struct{}
	once            sync.Once
	mu              sync.Mutex
	err             error
}

func (c *limitCtx) Deadline() (time.Time, bool) { return c.deadline, true }

func (c *limitCtx) Done() <-chan struct{} { return c.done }

// Err reports a parent that has ended at once, rather than when the
// AfterFunc set by withTimeout gets to run, so a caller's cancellation is
// never mistaken for a time limit.
func (c *limitCtx) Err() error {
	if err := c.Context.Err(); err != nil {
		c.end(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *limitCtx) end(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

// slowClient blocks ListComments on the issues in slow until the call's
// context ends, like a Jira read that never returns, and fails a property
// write made with an ended context, so a commit that wrongly used the
// cycle's read context would fail.
type slowClient struct {
	*mockClient
	clock *fakeClock
	slow  map[string]bool
}

func (c slowClient) ListComments(ctx context.Context, key string) ([]jira.Comment, error) {
	if c.slow[key] {
		return nil, c.clock.block(ctx)
	}
	return c.mockClient.ListComments(ctx, key)
}

func (c slowClient) SetEntityProperty(ctx context.Context, issueKey, propKey string, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.mockClient.SetEntityProperty(ctx, issueKey, propKey, value)
}

// timeLimitPoller returns a poller over two issues, PROJ-1 then PROJ-2, each
// with a fresh triage comment, and the fake clock its time limits run on.
// The poller reads the issues in that order.
func timeLimitPoller(t *testing.T, mc *mockClient, slow map[string]bool, cycle, issue time.Duration) (*Poller, *fakeClock) {
	now := time.Now().Truncate(time.Second)
	if len(mc.searchResult) == 0 {
		for n := 1; n <= 2; n++ {
			mc.searchResult = append(mc.searchResult, idleTestIssue(n, now.Add(-48*time.Hour), now.Add(-time.Minute)))
			addTriageComment(mc, fmt.Sprintf("PROJ-%d", n), fmt.Sprintf("50%d", n), now.Add(-time.Minute))
		}
	}
	clock := newFakeClock()
	p := newTestPoller(slowClient{mc, clock, slow}, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:     "acme/platform",
		JiraBaseURL:    "https://acme.atlassian.net",
		JiraProjects:   []string{"PROJ"},
		OutputPath:     filepath.Join(t.TempDir(), "dispatches.json"),
		CycleTimeLimit: cycle,
		IssueTimeLimit: issue,
	})
	clock.install(p)
	return p, clock
}

// deadlineClient leaves the first read waiting for the poller's context.
type deadlineClient struct {
	*mockClient
}

func (c deadlineClient) ListComments(ctx context.Context, key string) ([]jira.Comment, error) {
	if key == "PROJ-1" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.mockClient.ListComments(ctx, key)
}

func TestRunDefaultReadTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cycleLimit  time.Duration
		issueLimit  time.Duration
		serveSecond bool
	}{
		{"issue limit", time.Second, 250 * time.Millisecond, true},
		{"cycle limit", 250 * time.Millisecond, time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				mc := newMockClient()
				mc.roleMembership = map[string]string{"dev-account": "Developers"}
				for n := 1; n <= 2; n++ {
					updated := now.Add(-time.Duration(3-n) * time.Minute)
					issue := idleTestIssue(n, now.Add(-48*time.Hour), updated)
					mc.searchResult = append(mc.searchResult, issue)
					mc.changelog[issue.Key] = []jira.ChangelogEntry{{
						ID:      fmt.Sprint(n),
						Created: updated.Format(jiraTimeLayout),
						Author:  jira.User{AccountID: "dev-account", AccountType: "atlassian"},
						Items:   []jira.ChangeItem{{Field: "labels", ToString: "ready-for-triage"}},
					}}
				}
				p := New(deadlineClient{mc}, &stubMatcher{agents: []string{"triage"}}, Options{
					TargetRepo:     "acme/platform",
					JiraBaseURL:    "https://acme.atlassian.net",
					JiraProjects:   []string{"PROJ"},
					OutputPath:     filepath.Join(t.TempDir(), "dispatches.json"),
					CycleTimeLimit: tc.cycleLimit,
					IssueTimeLimit: tc.issueLimit,
				})
				if err := p.Run(context.Background()); err != nil {
					t.Fatalf("Run() error: %v", err)
				}
				if got, want := time.Since(now), min(tc.cycleLimit, tc.issueLimit); got != want {
					t.Errorf("Run() took %v, want %v", got, want)
				}
				if !storedLastCheckAt(t, mc, "PROJ-1").IsZero() {
					t.Error("the first issue's lastCheck advanced")
				}
				var want []string
				if tc.serveSecond {
					want = []string{"10002"}
				}
				if got := dispatchedKeys(p); !slices.Equal(got, want) {
					t.Errorf("dispatched for %v, want %v", got, want)
				}
				if got := !storedLastCheckAt(t, mc, "PROJ-2").IsZero(); got != tc.serveSecond {
					t.Errorf("second issue's lastCheck advanced = %t, want %t", got, tc.serveSecond)
				}
			})
		})
	}
}

// An issue that takes longer than the per-issue limit is treated as a
// failed read: a WARNING names it, none of its records are taken, its
// lastCheck stays, and the next issue is served (ADR 0085, Decision
// item 3).
func TestRunIssueTimeLimit(t *testing.T) {
	logs := captureLog(t)
	mc := newMockClient()
	p, _ := timeLimitPoller(t, mc, map[string]bool{"PROJ-1": true}, time.Hour, 250*time.Millisecond)
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if got := dispatchedKeys(p); len(got) != 1 || got[0] != "10002" {
		t.Errorf("dispatched for %v, want PROJ-2 only", got)
	}
	if !storedLastCheckAt(t, mc, "PROJ-1").IsZero() {
		t.Error("the timed-out issue's lastCheck advanced")
	}
	if storedLastCheckAt(t, mc, "PROJ-2").IsZero() {
		t.Error("the served issue's lastCheck was not committed")
	}
	if want := "WARNING: reading PROJ-1 took longer than 250ms"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
}

// stalledRunner sleeps on the real clock before each comment read, like a
// runner that stalls mid-cycle.
type stalledRunner struct {
	JiraClient
	d time.Duration
}

func (c stalledRunner) ListComments(ctx context.Context, key string) ([]jira.Comment, error) {
	time.Sleep(c.d)
	return c.JiraClient.ListComments(ctx, key)
}

// Real time that passes while an issue is read does not count toward the
// time limits: a runner that stalls for longer than both limits still serves
// both issues, and no limit is reported.
func TestRunTimeLimitsIgnoreTheWallClock(t *testing.T) {
	logs := captureLog(t)
	mc := newMockClient()
	p, _ := timeLimitPoller(t, mc, nil, 20*time.Millisecond, 10*time.Millisecond)
	p.client = stalledRunner{p.client, 50 * time.Millisecond}
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if got := dispatchedKeys(p); !sameSet(got, []string{"10001", "10002"}) {
		t.Errorf("dispatched for %v, want PROJ-1 and PROJ-2", got)
	}
	for _, key := range []string{"PROJ-1", "PROJ-2"} {
		if storedLastCheckAt(t, mc, key).IsZero() {
			t.Errorf("the lastCheck of %s was not committed", key)
		}
	}
	if strings.Contains(logs.String(), "time limit") || strings.Contains(logs.String(), "took longer than") {
		t.Errorf("a stalled runner made a time limit pass:\n%s", logs)
	}
}

// slowMatcher matches the first event of the issue with ID slow and holds
// that issue's later events until the call's context ends, like a matcher
// that honours its context.
type slowMatcher struct {
	stubMatcher
	clock   *fakeClock
	slow    string
	failing string // entity ID whose events fail matching
	calls   int
}

func (m *slowMatcher) Match(ctx context.Context, event *normevent.Event) ([]DispatchRecord, error) {
	if fmt.Sprintf("%d", event.Entity.ID) == m.failing {
		return nil, errors.New("match failed")
	}
	if fmt.Sprintf("%d", event.Entity.ID) == m.slow {
		if m.calls++; m.calls > 1 {
			return nil, m.clock.block(ctx)
		}
	}
	return m.stubMatcher.Match(ctx, event)
}

// An issue that timed out stays out of the no-match warning. The warning
// says no agent matched the events of the issues it names, and the events a
// timed-out issue had left were never tried.
func TestRunTimedOutIssueStaysOutOfNoMatchWarning(t *testing.T) {
	annotations := captureAnnotations(t)
	mc := newMockClient()
	p, clock := timeLimitPoller(t, mc, nil, time.Hour, 250*time.Millisecond)
	// Label additions, not comments: a label change counts as a request
	// with or without ADR 0096, while a /fs- comment stops counting once
	// Jira comments start nothing. PROJ-1's first label is matched and
	// its second holds until the issue times out.
	now := time.Now().Truncate(time.Second)
	mc.comments = map[string][]jira.Comment{}
	addLabel := func(key, id, from, to string, at time.Time) {
		mc.changelog[key] = append(mc.changelog[key], jira.ChangelogEntry{
			ID:      id,
			Created: at.Format(jiraTimeLayout),
			Author:  jira.User{AccountID: "dev-account", AccountType: "atlassian"},
			Items:   []jira.ChangeItem{{Field: "labels", FromString: from, ToString: to}},
		})
	}
	addLabel("PROJ-1", "601", "", "ready-for-triage", now.Add(-2*time.Minute))
	addLabel("PROJ-1", "602", "ready-for-triage", "ready-for-triage needs-info", now.Add(-30*time.Second))
	addLabel("PROJ-2", "603", "", "ready-for-triage", now.Add(-time.Minute))
	p.matcher = &slowMatcher{clock: clock, slow: "10001"}
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	got := annotations.String()
	if want := "PROJ-2 (label_changed ready-for-triage added)"; !strings.Contains(got, want) {
		t.Errorf("warning lacks %q:\n%s", want, got)
	}
	if strings.Contains(got, "PROJ-1") {
		t.Errorf("warning names the timed-out issue:\n%s", got)
	}
	if want := "served 1 issue(s)"; !strings.Contains(got, want) {
		t.Errorf("warning counts an issue whose events were not all tried, want %q:\n%s", want, got)
	}
}

// The per-issue limit holds when it passes inside the matcher, where the
// failure does not reach Run as an error: an event whose match fails is
// dropped and the checkpoint advances past it. An issue that ran out of
// time after its first event contributes none of its records and keeps its
// lastCheck, so the next cycle serves all of its requests.
func TestRunIssueTimeLimitInsideTheMatcher(t *testing.T) {
	logs := captureLog(t)
	mc := newMockClient()
	p, clock := timeLimitPoller(t, mc, nil, time.Hour, 250*time.Millisecond)
	addTriageComment(mc, "PROJ-1", "503", time.Now().Truncate(time.Second).Add(-30*time.Second))
	p.matcher = &slowMatcher{stubMatcher: stubMatcher{agents: []string{"triage"}}, clock: clock, slow: "10001"}
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if got := dispatchedKeys(p); len(got) != 1 || got[0] != "10002" {
		t.Errorf("dispatched for %v, want PROJ-2 only", got)
	}
	if !storedLastCheckAt(t, mc, "PROJ-1").IsZero() {
		t.Error("the timed-out issue's lastCheck advanced")
	}
	if storedLastCheckAt(t, mc, "PROJ-2").IsZero() {
		t.Error("the served issue's lastCheck was not committed")
	}
	if want := "WARNING: reading PROJ-1 took longer than 250ms"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
}

// A discarded issue's events do not count toward the cycle's all-dropped
// guard. PROJ-1 matches one event and then runs out of time, so none of its
// records are taken; the one event of PROJ-2 fails matching. If PROJ-1's
// matched event still counted, the guard would not fire and PROJ-2's
// lastCheck would advance past a request that was never dispatched.
func TestRunTimedOutIssueDoesNotCountTowardAllDroppedGuard(t *testing.T) {
	mc := newMockClient()
	p, clock := timeLimitPoller(t, mc, nil, time.Hour, 250*time.Millisecond)
	addTriageComment(mc, "PROJ-1", "503", time.Now().Truncate(time.Second).Add(-30*time.Second))
	p.matcher = &slowMatcher{stubMatcher: stubMatcher{agents: []string{"triage"}}, clock: clock, slow: "10001", failing: "10002"}
	err := p.Run(context.Background())
	if want := "all 1 events this cycle were dropped before dispatch (0 failed normalized-event validation, 1 failed matching)"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Run() error = %v, want %q", err, want)
	}
	if got := dispatchedKeys(p); len(got) != 0 {
		t.Errorf("dispatched for %v, want nothing", got)
	}
	for _, key := range []string{"PROJ-1", "PROJ-2"} {
		if !storedLastCheckAt(t, mc, key).IsZero() {
			t.Errorf("the lastCheck of %s advanced", key)
		}
	}
}

// The cycle limit stops reading mid-issue: the cycle dispatches and commits
// what it finished and exits normally, and the cut-off issue's request is
// served by the next cycle.
func TestRunCycleTimeLimitLeavesRestForNextCycle(t *testing.T) {
	logs := captureLog(t)
	mc := newMockClient()
	p, _ := timeLimitPoller(t, mc, map[string]bool{"PROJ-2": true}, 500*time.Millisecond, time.Hour)
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	if got := dispatchedKeys(p); len(got) != 1 || got[0] != "10001" {
		t.Errorf("cycle 1 dispatched for %v, want PROJ-1 only", got)
	}
	if storedLastCheckAt(t, mc, "PROJ-1").IsZero() {
		t.Error("cycle 1 did not commit PROJ-1's lastCheck after the read limit passed")
	}
	if !storedLastCheckAt(t, mc, "PROJ-2").IsZero() {
		t.Error("cycle 1 advanced the cut-off issue's lastCheck")
	}
	if want := "WARNING: the 500ms cycle time limit cut off reading PROJ-2"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}

	p, _ = timeLimitPoller(t, mc, nil, time.Hour, time.Hour)
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("cycle 2: %v", err)
	}
	if got := dispatchedKeys(p); len(got) != 1 || got[0] != "10002" {
		t.Errorf("cycle 2 dispatched for %v, want the request cycle 1 left: PROJ-2", got)
	}
}

// slowSearchClient holds SearchIssues until the call's context ends. It then
// fails with the context's error or, when late is set, returns the rows,
// like a search whose last page arrives just after the time limit.
type slowSearchClient struct {
	*mockClient
	clock *fakeClock
	late  bool
}

func (c slowSearchClient) SearchIssues(ctx context.Context, jql string, limit int, properties ...string) ([]jira.Issue, error) {
	err := c.clock.block(ctx)
	if !c.late {
		return nil, err
	}
	return c.mockClient.SearchIssues(context.Background(), jql, limit, properties...)
}

// slowMyselfClient's authentication check does not answer until the call's
// context ends.
type slowMyselfClient struct {
	*mockClient
	clock *fakeClock
}

func (c slowMyselfClient) GetMyself(ctx context.Context) (*jira.User, error) {
	return nil, c.clock.block(ctx)
}

// Reaching the cycle time limit is not a failure by itself: the cycle exits
// normally, even when it finished no issue. A cycle in which every issue it
// read failed or timed out ends in an error, so a poller blocked by slow
// issues shows as a failed run (ADR 0085, Decision item 3). The
// authentication check is the exception: a check the limit cut off fails the
// run, as any failed check does.
func TestRunTimeLimitOutcomes(t *testing.T) {
	t.Run("the authentication check uses up the cycle limit: error", func(t *testing.T) {
		mc := newMockClient()
		timeLimitPoller(t, mc, nil, time.Hour, time.Hour) // fills mc with the two issues
		clock := newFakeClock()
		p := newTestPoller(slowMyselfClient{mc, clock}, &stubMatcher{agents: []string{"triage"}}, Options{
			TargetRepo:     "acme/platform",
			JiraBaseURL:    "https://acme.atlassian.net",
			JiraProjects:   []string{"PROJ"},
			OutputPath:     filepath.Join(t.TempDir(), "dispatches.json"),
			CycleTimeLimit: 50 * time.Millisecond,
		})
		clock.install(p)
		err := p.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "authentication preflight failed") {
			t.Fatalf("Run() error = %v, want the failed authentication check", err)
		}
		if mc.lastQuery != "" {
			t.Error("searched Jira after the authentication check failed")
		}
	})

	t.Run("the cycle limit cuts off the first issue: normal exit", func(t *testing.T) {
		logs := captureLog(t)
		mc := newMockClient()
		p, _ := timeLimitPoller(t, mc, map[string]bool{"PROJ-1": true}, 100*time.Millisecond, time.Hour)
		if err := p.Run(context.Background()); err != nil {
			t.Fatalf("Run() error: %v", err)
		}
		for _, want := range []string{"cycle time limit cut off reading PROJ-1", "1 active issue(s) not read"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("log lacks %q:\n%s", want, logs)
			}
		}
		if mc.listCommentsCalls["PROJ-2"] != 0 {
			t.Error("read PROJ-2 after the cycle limit")
		}
		if len(p.dispatches) != 0 || !storedLastCheckAt(t, mc, "PROJ-1").IsZero() {
			t.Errorf("dispatched %d and saved a lastCheck for an issue that was not finished", len(p.dispatches))
		}
	})

	t.Run("a slow issue, then the cycle limit: error", func(t *testing.T) {
		mc := newMockClient()
		p, _ := timeLimitPoller(t, mc, map[string]bool{"PROJ-1": true, "PROJ-2": true}, 550*time.Millisecond, 300*time.Millisecond)
		err := p.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "all 1 issues read before the 550ms cycle time limit failed or timed out; the other 1 active issues wait") {
			t.Fatalf("Run() error = %v, want the failure of a cycle blocked by a slow issue", err)
		}
	})

	t.Run("every issue over the per-issue limit: error", func(t *testing.T) {
		mc := newMockClient()
		p, _ := timeLimitPoller(t, mc, map[string]bool{"PROJ-1": true, "PROJ-2": true}, time.Hour, 20*time.Millisecond)
		err := p.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "all 2 active issues failed to process") {
			t.Fatalf("Run() error = %v, want the all-failed guard", err)
		}
	})

	for _, late := range []bool{false, true} {
		name := "the search fails at the cycle limit: normal exit"
		want := "cycle time limit was reached during the search; no issue was read this cycle"
		if late {
			name = "the search returns after the cycle limit: normal exit"
			want = "2 active issue(s) not read"
		}
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			mc := newMockClient()
			timeLimitPoller(t, mc, nil, time.Hour, time.Hour) // fills mc with the two issues
			out := filepath.Join(t.TempDir(), "dispatches.json")
			clock := newFakeClock()
			p := newTestPoller(slowSearchClient{mc, clock, late}, &stubMatcher{agents: []string{"triage"}}, Options{
				TargetRepo:     "acme/platform",
				JiraBaseURL:    "https://acme.atlassian.net",
				JiraProjects:   []string{"PROJ"},
				OutputPath:     out,
				CycleTimeLimit: 50 * time.Millisecond,
			})
			clock.install(p)
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("Run() error: %v", err)
			}
			if !strings.Contains(logs.String(), want) {
				t.Errorf("log lacks %q:\n%s", want, logs)
			}
			if mc.listCommentsCalls["PROJ-1"]+mc.listCommentsCalls["PROJ-2"] != 0 {
				t.Error("read an issue after the cycle limit")
			}
			if data, err := os.ReadFile(out); err != nil || string(data) != "[]\n" {
				t.Errorf("dispatch file = %q, %v; want an empty batch", data, err)
			}
		})
	}
}

// cancelOnRead cancels the caller's context when the read of an issue's
// comments begins, so a test ends the cycle mid-issue without a timer.
type cancelOnRead struct {
	JiraClient
	cancel context.CancelFunc
}

func (c cancelOnRead) ListComments(ctx context.Context, key string) ([]jira.Comment, error) {
	c.cancel()
	return c.JiraClient.ListComments(ctx, key)
}

// When the caller's context ends, the cycle stops with that error and does
// not blame a time limit of its own.
func TestRunCallerCancelIsNotATimeLimit(t *testing.T) {
	logs := captureLog(t)
	mc := newMockClient()
	p, _ := timeLimitPoller(t, mc, map[string]bool{"PROJ-1": true}, time.Hour, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.client = cancelOnRead{p.client, cancel}

	err := p.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want the caller's cancellation", err)
	}
	if strings.Contains(logs.String(), "time limit") || strings.Contains(logs.String(), "took longer than") {
		t.Errorf("a cancelled cycle logged a time limit:\n%s", logs)
	}
	if mc.listCommentsCalls["PROJ-2"] != 0 {
		t.Error("read PROJ-2 after the cycle was cancelled")
	}
}

// A job cancelled before the authentication check or the search returns is
// reported as interrupted, like one cancelled mid-issue, and not as a failed
// check or search.
func TestRunCallerCancelBeforeTheIssues(t *testing.T) {
	for name, client := range map[string]func(*mockClient, *fakeClock) JiraClient{
		"during the authentication check": func(mc *mockClient, clock *fakeClock) JiraClient { return slowMyselfClient{mc, clock} },
		"during the search":               func(mc *mockClient, clock *fakeClock) JiraClient { return slowSearchClient{mc, clock, false} },
	} {
		t.Run(name, func(t *testing.T) {
			mc := newMockClient()
			timeLimitPoller(t, mc, nil, time.Hour, time.Hour) // fills mc with the two issues
			clock := newFakeClock()
			p := newTestPoller(client(mc, clock), &stubMatcher{agents: []string{"triage"}}, Options{
				TargetRepo:   "acme/platform",
				JiraBaseURL:  "https://acme.atlassian.net",
				JiraProjects: []string{"PROJ"},
				OutputPath:   filepath.Join(t.TempDir(), "dispatches.json"),
			})
			clock.install(p)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := p.Run(ctx)
			if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "poll cycle interrupted") {
				t.Fatalf("Run() error = %v, want the interrupted cycle", err)
			}
		})
	}
}

// deafClient's ListComments does not notice its context for the issues in
// deaf: it returns after d on the fake clock, with the context's error.
type deafClient struct {
	*mockClient
	clock *fakeClock
	deaf  map[string]bool
	d     time.Duration
}

func (c deafClient) ListComments(ctx context.Context, key string) ([]jira.Comment, error) {
	if c.deaf[key] {
		c.clock.advance(c.d)
		return nil, ctx.Err()
	}
	return c.mockClient.ListComments(ctx, key)
}

// An issue that ran past its own limit is a failed read even when it comes
// back only after the cycle limit has passed too. Its deadline came first,
// so the cycle limit did not cut it off, and a cycle with no other issue
// fails.
func TestRunIssueTimeLimitComesFirst(t *testing.T) {
	logs := captureLog(t)
	mc := newMockClient()
	timeLimitPoller(t, mc, nil, time.Hour, time.Hour) // fills mc with the two issues
	mc.searchResult = mc.searchResult[:1]
	clock := newFakeClock()
	p := newTestPoller(deafClient{mc, clock, map[string]bool{"PROJ-1": true}, 500 * time.Millisecond}, &stubMatcher{agents: []string{"triage"}}, Options{
		TargetRepo:     "acme/platform",
		JiraBaseURL:    "https://acme.atlassian.net",
		JiraProjects:   []string{"PROJ"},
		OutputPath:     filepath.Join(t.TempDir(), "dispatches.json"),
		CycleTimeLimit: 400 * time.Millisecond,
		IssueTimeLimit: 20 * time.Millisecond,
	})
	clock.install(p)
	err := p.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "failed to process") {
		t.Fatalf("Run() error = %v, want the cycle to fail for its one slow issue", err)
	}
	if want := "WARNING: reading PROJ-1 took longer than 20ms"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
	if strings.Contains(logs.String(), "cycle time limit cut off") {
		t.Errorf("the issue was reported as cut off by the cycle limit:\n%s", logs)
	}
}
