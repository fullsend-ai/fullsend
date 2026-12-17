package jirapoll

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge/gitlab"
)

// gitlabCycleOptions returns GitLab-target options for the cycleTestClient
// issues, dispatching through d.
func gitlabCycleOptions(d RecordDispatcher) Options {
	opts := gitlabTargetOptions(d)
	opts.TargetRepo = "acme/platform"
	return opts
}

// On the GitLab target, max_dispatches_per_cycle stops a cycle with issues
// waiting: with a limit of 3 and five active issues, only the first three
// issues' records are dispatched and committed, the other two are neither
// read nor committed, and the next cycle serves them.
func TestRunGitLabTarget_StopsAtTheRecordLimit(t *testing.T) {
	mc := cycleTestClient([]string{oneRecord}, []string{oneRecord}, []string{oneRecord}, []string{oneRecord}, []string{oneRecord})
	keys := []string{"PROJ-1", "PROJ-2", "PROJ-3", "PROJ-4", "PROJ-5"}

	logs := captureLog(t)
	d := &recordingDispatcher{}
	opts := gitlabCycleOptions(d)
	opts.MaxDispatchesPerCycle = 3
	p := newTestPoller(mc, cycleMatcher{}, opts)
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("cycle 1: Run() error: %v", err)
	}
	if got := strings.Join(statusNumbers(d.dispatched), ","); got != "10001,10002,10003" {
		t.Errorf("cycle 1 dispatched %s, want the first three issues", got)
	}
	if want := "the cycle holds 3 dispatch records, at its limit of 3; 2 active issue(s) wait for the next cycle"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs.String())
	}
	if mc.listCommentsCalls["PROJ-4"]+mc.listCommentsCalls["PROJ-5"] != 0 {
		t.Error("cycle 1 read an issue behind the limit")
	}
	set := lastCheckSet(t, p, keys...)
	for _, key := range keys {
		if want := key <= "PROJ-3"; set[key] != want {
			t.Errorf("cycle 1: %s lastCheck set = %v, want %v", key, set[key], want)
		}
	}

	d = &recordingDispatcher{}
	p = newTestPoller(mc, cycleMatcher{}, gitlabCycleOptions(d))
	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("cycle 2: Run() error: %v", err)
	}
	if got := strings.Join(statusNumbers(d.dispatched), ","); got != "10004,10005" {
		t.Errorf("cycle 2 dispatched %s, want the two issues that waited", got)
	}
	for key, ok := range lastCheckSet(t, p, keys...) {
		if !ok {
			t.Errorf("cycle 2: %s lastCheck not set", key)
		}
	}
}

func statusNumbers(records []DispatchRecord) []string {
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = r.StatusNumber
	}
	return out
}

// rateLimitedGitLab is a fake GitLab that creates the first accept
// pipelines and answers every later pipeline creation with 429 and
// Retry-After: 300, the most the GitLab client honours.
type rateLimitedGitLab struct {
	accept int

	mu       sync.Mutex
	requests int
	waits    []time.Duration // retry waits the client asked for
}

// counts returns the pipeline requests received and the waits asked for.
func (g *rateLimitedGitLab) counts() (int, []time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.requests, append([]time.Duration(nil), g.waits...)
}

func (g *rateLimitedGitLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/pipeline") {
		http.NotFound(w, r)
		return
	}
	g.mu.Lock()
	g.requests++
	n := g.requests
	g.mu.Unlock()
	if n > g.accept {
		w.Header().Set("Retry-After", "300")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintf(w, `{"id":%d,"web_url":"https://gitlab.example.com/acme/platform/-/pipelines/%d"}`, n, n)
}

// after stands in for the client's retry timer. It records the wait and
// never fires, as a 300-second wait would not within the test, so only
// the dispatch time limit can end it.
func (g *rateLimitedGitLab) after(d time.Duration) <-chan time.Time {
	g.mu.Lock()
	g.waits = append(g.waits, d)
	g.mu.Unlock()
	return make(chan time.Time)
}

// pipelineDispatcher creates a GitLab pipeline for each record with the
// real GitLab client, as the GitLab output driver does after its checks.
// It takes the dispatch deadline explicitly and applies it to the client
// as the GitLab output driver does.
type pipelineDispatcher struct {
	client         *gitlab.LiveClient
	jobToken       bool
	deadlinePassed chan struct{}
}

func (d pipelineDispatcher) Dispatch(ctx context.Context, record DispatchRecord) error {
	return d.DispatchBy(ctx, time.Time{}, record)
}

func (d pipelineDispatcher) DispatchBy(ctx context.Context, deadline time.Time, _ DispatchRecord) error {
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = gitlab.WithPipelineDispatchDeadline(ctx, deadline)
		defer cancel()
	}
	if d.deadlinePassed != nil {
		context.AfterFunc(ctx, func() { close(d.deadlinePassed) })
	}
	if d.jobToken {
		_, err := d.client.TriggerPipelineWithJobToken(ctx, "acme", "platform", "main", "test-job-token", nil)
		return err
	}
	_, err := d.client.CreatePipelineWithInputs(ctx, "acme", "platform", "main", nil)
	return err
}

// runRateLimitedCycle dispatches one record for each of 100 active issues
// to a fake GitLab that creates accept pipelines and then rate-limits, with
// the given dispatch time limit. It returns the poller, the fake, the
// cycle's error and log, and how long the cycle took.
func runRateLimitedCycle(t *testing.T, accept int, limit time.Duration) (*Poller, *rateLimitedGitLab, error, string, time.Duration) {
	t.Helper()
	labels := make([][]string, 100)
	for i := range labels {
		labels[i] = []string{oneRecord}
	}
	return runRateLimitedCycleWith(t, labels, accept, limit)
}

// runRateLimitedCycleWith is runRateLimitedCycle for the given labels
// of the active issues.
func runRateLimitedCycleWith(t *testing.T, labels [][]string, accept int, limit time.Duration) (*Poller, *rateLimitedGitLab, error, string, time.Duration) {
	t.Helper()
	mc := cycleTestClient(labels...)

	fake := &rateLimitedGitLab{accept: accept}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	client, err := gitlab.New("test-token", gitlab.WithBaseURL(srv.URL), gitlab.WithAfterFunc(fake.after))
	if err != nil {
		t.Fatalf("gitlab.New: %v", err)
	}

	logs := captureLog(t)
	opts := gitlabCycleOptions(pipelineDispatcher{client: client})
	opts.DispatchTimeLimit = limit
	p := newTestPoller(mc, cycleMatcher{}, opts)
	start := time.Now()
	runErr := p.Run(context.Background())
	return p, fake, runErr, logs.String(), time.Since(start)
}

func issueKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("PROJ-%d", i+1)
	}
	return keys
}

// A GitLab that rate-limits the poller cannot hold a cycle for long: the
// client would wait 300 seconds before each of its four retries of every
// record, but dispatching stops at the dispatch time limit. The issues
// dispatched before it are committed, the issue cut off and the issues
// behind it keep their lastCheck, and the log says why the cycle stopped.
func TestRunGitLabTarget_RateLimitedDispatchStopsAtTheTimeLimit(t *testing.T) {
	const limit = 2 * time.Second
	p, fake, err, logs, took := runRateLimitedCycle(t, 40, limit)

	if err != nil {
		t.Fatalf("Run() error = %v, want a clean cycle: what was dispatched is committed and the rest waits", err)
	}
	if took < limit || took > limit+30*time.Second {
		t.Errorf("the cycle took %s, want just over the %s dispatch time limit", took, limit)
	}
	requests, waits := fake.counts()
	if requests != 41 {
		t.Errorf("GitLab received %d pipeline requests, want 41: 40 created, then one rate-limited and no more", requests)
	}
	if len(waits) != 1 || waits[0] != 300*time.Second {
		t.Errorf("the client asked to wait %v, want one 300s wait for the Retry-After", waits)
	}
	if want := "WARNING: the 2s dispatch time limit was reached with the records of 60 issue(s) not dispatched; their lastCheck was not advanced, so they wait for the next cycle"; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
	keys := issueKeys(100)
	set := lastCheckSet(t, p, keys...)
	for i, key := range keys {
		if want := i < 40; set[key] != want {
			t.Errorf("%s lastCheck set = %v, want %v", key, set[key], want)
		}
	}
}

// A cycle that reaches the dispatch time limit before any issue's records
// were dispatched made no progress, so it fails, and no lastCheck advances.
func TestRunGitLabTarget_RateLimitedFromTheStartFails(t *testing.T) {
	const limit = 200 * time.Millisecond
	p, fake, err, _, took := runRateLimitedCycle(t, 0, limit)

	if err == nil || !strings.Contains(err.Error(), "the 200ms dispatch time limit was reached before any issue had all its records dispatched; the 100 issue(s) with records wait for the next cycle, which can repeat pipelines already created for them") {
		t.Fatalf("Run() error = %v, want the dispatch time limit failure", err)
	}
	if took > limit+30*time.Second {
		t.Errorf("the cycle took %s, want just over the %s dispatch time limit", took, limit)
	}
	if requests, _ := fake.counts(); requests != 1 {
		t.Errorf("GitLab received %d pipeline requests, want 1", requests)
	}
	for key, ok := range lastCheckSet(t, p, issueKeys(100)...) {
		if ok {
			t.Errorf("%s lastCheck advanced with none of its records dispatched", key)
		}
	}
}

// failThenBlockDispatcher fails its first record with failErr and holds
// every later record until its context ends, as a GitLab that stops
// answering would.
type failThenBlockDispatcher struct {
	failErr error
	calls   int
}

func (d *failThenBlockDispatcher) Dispatch(ctx context.Context, _ DispatchRecord) error {
	d.calls++
	if d.calls == 1 {
		return d.failErr
	}
	<-ctx.Done() // bounded by the test's dispatch time limit
	return ctx.Err()
}

// A cycle that makes no progress before the dispatch time limit still
// reports the cycle's other failures: an ordinary dispatch failure of an
// earlier issue stays in the error chain beside the time limit failure.
func TestRunGitLabTarget_NoProgressTimeLimitKeepsOtherFailures(t *testing.T) {
	mc := cycleTestClient([]string{oneRecord}, []string{oneRecord})
	d := &failThenBlockDispatcher{failErr: errors.New("pipeline refused")}
	opts := gitlabCycleOptions(d)
	opts.DispatchTimeLimit = 200 * time.Millisecond
	p := newTestPoller(mc, cycleMatcher{}, opts)

	err := p.Run(context.Background())
	if err == nil {
		t.Fatal("Run() error = nil, want a failed cycle")
	}
	for _, want := range []string{
		"failed to dispatch records for 1 issue(s)",
		"pipeline refused",
		"the 200ms dispatch time limit was reached before any issue had all its records dispatched; the 1 issue(s) with records wait for the next cycle, which can repeat pipelines already created for them",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Run() error lacks %q:\n%v", want, err)
		}
	}
	if !errors.Is(err, d.failErr) {
		t.Errorf("errors.Is(err, dispatch failure) = false, want the failure in the error chain: %v", err)
	}
	for key, ok := range lastCheckSet(t, p, "PROJ-1", "PROJ-2") {
		if ok {
			t.Errorf("%s lastCheck advanced, want it to wait for the next cycle", key)
		}
	}
}

// slowFirstDispatcher dispatches its first record only after the dispatch
// time limit has passed, as a request GitLab answers late, and fails any
// later record handed over with an ended context.
type slowFirstDispatcher struct {
	dispatched []DispatchRecord
}

func (d *slowFirstDispatcher) Dispatch(ctx context.Context, record DispatchRecord) error {
	if len(d.dispatched) == 0 {
		deadline, ok := ctx.Deadline()
		if !ok {
			return errors.New("the first record was handed over without the dispatch time limit")
		}
		// Bounded by the test's dispatch time limit.
		<-time.After(time.Until(deadline) + 10*time.Millisecond)
	} else if err := ctx.Err(); err != nil {
		return err
	}
	d.dispatched = append(d.dispatched, record)
	return nil
}

// An issue that has dispatched a record finishes when the dispatch time
// limit passes, so the next cycle does not repeat the records this one
// dispatched; the issues behind it wait.
func TestRunGitLabTarget_IssueInProgressFinishesAfterTheTimeLimit(t *testing.T) {
	mc := cycleTestClient([]string{"records=3,pad=0"}, []string{oneRecord})
	logs := captureLog(t)
	d := &slowFirstDispatcher{}
	opts := gitlabCycleOptions(d)
	opts.DispatchTimeLimit = 200 * time.Millisecond
	p := newTestPoller(mc, cycleMatcher{}, opts)

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if got := strings.Join(statusNumbers(d.dispatched), ","); got != "10001,10001,10001" {
		t.Errorf("dispatched %s, want all three of PROJ-1's records and none of PROJ-2's", got)
	}
	if want := "with the records of 1 issue(s) not dispatched"; !strings.Contains(logs.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, logs.String())
	}
	set := lastCheckSet(t, p, "PROJ-1", "PROJ-2")
	if !set["PROJ-1"] || set["PROJ-2"] {
		t.Errorf("lastCheck set = %v, want PROJ-1 advanced and PROJ-2 waiting", set)
	}
}

// The time limit also bounds an issue in progress: when the records after
// the first of an issue are rate-limited, the cycle ends at the hard limit
// of twice the dispatch time limit instead of waiting out each Retry-After.
// The issue keeps its lastCheck, so the next cycle retries it.
func TestRunGitLabTarget_RateLimitedIssueInProgressStopsAtTheHardLimit(t *testing.T) {
	const limit = 500 * time.Millisecond
	p, fake, err, logs, took := runRateLimitedCycleWith(t, [][]string{{"records=5,pad=0"}, {oneRecord}}, 1, limit)

	if want := "the 500ms dispatch time limit was reached before any issue had all its records dispatched; the 2 issue(s) with records wait for the next cycle, which can repeat pipelines already created for them"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Run() error = %v, want a failed cycle with %q: no issue was fully dispatched", err, want)
	}
	if took < 2*limit || took > 2*limit+30*time.Second {
		t.Errorf("the cycle took %s, want just over the hard limit of %s", took, 2*limit)
	}
	requests, waits := fake.counts()
	if requests != 2 {
		t.Errorf("GitLab received %d pipeline requests, want 2: one created, one rate-limited and no more", requests)
	}
	if len(waits) != 1 || waits[0] != 300*time.Second {
		t.Errorf("the client asked to wait %v, want one 300s wait for the Retry-After", waits)
	}
	if want := "with the records of 2 issue(s) not dispatched"; !strings.Contains(logs, want) {
		t.Errorf("log lacks %q:\n%s", want, logs)
	}
	for key, ok := range lastCheckSet(t, p, "PROJ-1", "PROJ-2") {
		if ok {
			t.Errorf("%s lastCheck advanced, want it to wait for the next cycle", key)
		}
	}
}

// A pipeline can already exist when the local dispatch budget runs out.
// Wait for that deadline on the server before acknowledging the create.
func TestRunGitLabTarget_InFlightCreateCommitsOnce(t *testing.T) {
	for _, job := range []bool{false, true} {
		t.Run(map[bool]string{false: "PAT", true: "job token"}[job], func(t *testing.T) {
			var requests atomic.Int32
			expired := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || strings.HasSuffix(r.URL.Path, "/trigger/pipeline") != job {
					t.Errorf("unexpected create: %s %s", r.Method, r.URL.Path)
				}
				if requests.Add(1) == 1 {
					select {
					case <-expired:
					case <-time.After(5 * time.Second):
						t.Error("dispatch deadline was not applied")
					}
				}
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"id":1,"web_url":"https://gitlab.example.com/pipelines/1"}`)
			}))
			defer srv.Close()
			client, err := gitlab.New("test-token", gitlab.WithBaseURL(srv.URL))
			if err != nil {
				t.Fatal(err)
			}
			mc := cycleTestClient([]string{oneRecord})
			opts := gitlabCycleOptions(pipelineDispatcher{client: client, jobToken: job, deadlinePassed: expired})
			opts.DispatchTimeLimit = 200 * time.Millisecond
			p := newTestPoller(mc, cycleMatcher{}, opts)
			if err := p.Run(context.Background()); err != nil {
				t.Fatalf("late acknowledgement: %v", err)
			}
			if !lastCheckSet(t, p, "PROJ-1")["PROJ-1"] {
				t.Fatal("the acknowledged pipeline did not advance lastCheck")
			}
			opts.Dispatcher = pipelineDispatcher{client: client, jobToken: job}
			if err := newTestPoller(mc, cycleMatcher{}, opts).Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("created %d pipelines across two cycles, want 1", got)
			}
		})
	}
}

// deadlineDispatcher records what Run hands a DeadlineDispatcher and fails
// call failAt (counted from 1) with err.
type deadlineDispatcher struct {
	contexts   []context.Context
	deadlines  []time.Time
	dispatched []DispatchRecord
	failAt     int
	err        error
}

func (d *deadlineDispatcher) Dispatch(context.Context, DispatchRecord) error {
	return errors.New("Dispatch called on a DeadlineDispatcher")
}

func (d *deadlineDispatcher) DispatchBy(ctx context.Context, deadline time.Time, record DispatchRecord) error {
	d.contexts = append(d.contexts, ctx)
	d.deadlines = append(d.deadlines, deadline)
	if len(d.deadlines) == d.failAt {
		return d.err
	}
	d.dispatched = append(d.dispatched, record)
	return nil
}

// On the GitLab target Run hands a DeadlineDispatcher the caller's context
// and each record's deadline explicitly: the dispatch time limit for an
// issue's first record, and twice it, from the same start, for the records
// of an issue in progress.
func TestRunGitLabTarget_DeadlineDispatcherGetsExplicitDeadlines(t *testing.T) {
	const limit = time.Minute
	mc := cycleTestClient([]string{"records=3,pad=0"}, []string{oneRecord})
	d := &deadlineDispatcher{}
	opts := gitlabCycleOptions(d)
	opts.DispatchTimeLimit = limit
	p := newTestPoller(mc, cycleMatcher{}, opts)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	before := time.Now()
	if err := p.Run(ctx); err != nil {
		t.Fatalf("Run() error: %v", err)
	}
	if len(d.deadlines) != 4 {
		t.Fatalf("DispatchBy called %d times, want 4", len(d.deadlines))
	}
	for i, got := range d.contexts {
		if got != ctx {
			t.Errorf("record %d received a context other than the caller's", i+1)
		}
	}
	first, hard := d.deadlines[0], d.deadlines[0].Add(limit)
	if first.Before(before.Add(limit)) || first.After(time.Now().Add(limit)) {
		t.Errorf("first deadline %s, want the %s dispatch time limit from the start of dispatching", first, limit)
	}
	if want := []time.Time{first, hard, hard, first}; !slices.EqualFunc(d.deadlines, want, time.Time.Equal) {
		t.Errorf("deadlines %v, want %v", d.deadlines, want)
	}
	for key, ok := range lastCheckSet(t, p, "PROJ-1", "PROJ-2") {
		if !ok {
			t.Errorf("%s lastCheck not set", key)
		}
	}
}

// A dispatcher that stops dispatching, as the GitLab output driver does when
// GitLab's pipeline creation limit would not reset before the deadline, ends
// the cycle's dispatching: the issue it stopped on and the issues behind it
// keep their lastCheck.
func TestRunGitLabTarget_DispatcherStopsTheCycle(t *testing.T) {
	mc := cycleTestClient([]string{oneRecord}, []string{oneRecord}, []string{oneRecord})
	limitErr := fmt.Errorf("%w: pipeline creation limit", ErrStopDispatch)
	d := &deadlineDispatcher{failAt: 2, err: limitErr}
	p := newTestPoller(mc, cycleMatcher{}, gitlabCycleOptions(d))

	err := p.Run(context.Background())
	if !errors.Is(err, ErrStopDispatch) {
		t.Fatalf("Run() error = %v, want ErrStopDispatch", err)
	}
	if len(d.deadlines) != 2 {
		t.Errorf("DispatchBy called %d times, want 2: nothing after the stop", len(d.deadlines))
	}
	got := lastCheckSet(t, p, "PROJ-1", "PROJ-2", "PROJ-3")
	if !got["PROJ-1"] || got["PROJ-2"] || got["PROJ-3"] {
		t.Errorf("lastCheck set = %v, want only PROJ-1 advanced", got)
	}
}
