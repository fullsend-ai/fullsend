package poll

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/forge"
	"github.com/fullsend-ai/fullsend/internal/tracker"
)

// agentRunHarness drives slash-mode poll cycles for a /fs-review command on
// merge request !3, under a controllable clock.
type agentRunHarness struct {
	t     *testing.T
	mc    *mockClient
	p     *Poller
	start time.Time
	now   time.Time
}

const agentRunTestKey = "review:mr-3"

func newAgentRunHarness(t *testing.T) *agentRunHarness {
	t.Helper()
	start := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.setSlashState(persistedPollState{LastPollAtFast: start.Add(-10 * time.Minute).Format(time.RFC3339)})
	mc.mr[3] = &MergeRequest{
		IID: 3, State: "opened", SHA: "abc123",
		SourceProjectID: 7, TargetProjectID: 7,
		SourceBranch: "feat", TargetBranch: "main",
		Author:    UserRef{ID: 42, Username: "alice"},
		CreatedAt: start.Add(-time.Hour),
		UpdatedAt: start,
	}
	mc.projectPaths[7] = "group/project"
	mc.memberLevel[42] = 30
	mc.mrNotes[3] = []Note{{ID: 31, Body: "/fs-review", Author: UserRef{ID: 42, Username: "alice"}, CreatedAt: start.Add(-time.Minute)}}
	mc.events = []ProjectEvent{{
		ID:        1,
		Author:    UserRef{ID: 42, Username: "alice"},
		CreatedAt: start.Add(-time.Minute),
		Note:      EventNote{ID: 31, NoteableType: "MergeRequest", NoteableIID: 3, Body: "/fs-review"},
	}}
	h := &agentRunHarness{t: t, mc: mc, start: start, now: start}
	h.p = New(mc, &stubRouter{stages: []string{"review"}}, "group/project", withTestSecret(Options{
		Mode:        "slash",
		BotUserID:   100,
		PipelineRef: "main",
		GitLabURL:   "https://gitlab.example.com",
	}))
	h.p.now = func() time.Time { return h.now }
	return h
}

// run runs one poll cycle at start+at and fails the test on a cycle error.
func (h *agentRunHarness) run(at time.Duration) {
	h.t.Helper()
	if err := h.runErr(at); err != nil {
		h.t.Fatalf("Run at +%s: %v", at, err)
	}
}

func (h *agentRunHarness) runErr(at time.Duration) error {
	h.now = h.start.Add(at)
	return h.p.Run(context.Background())
}

// dispatchOriginal runs the first cycle, which dispatches review on !3 as
// pipeline 1, and stops rediscovering the command.
func (h *agentRunHarness) dispatchOriginal() {
	h.t.Helper()
	h.run(0)
	if got := len(h.mc.pipelineCalls); got != 1 {
		h.t.Fatalf("pipelines after the original dispatch = %d, want 1", got)
	}
	h.mc.events = nil
}

func (h *agentRunHarness) record() agentRunRecord {
	h.t.Helper()
	state, ok := h.mc.getSlashState()
	if !ok {
		h.t.Fatal("no slash state")
	}
	r, ok := state.AgentRunsFast[agentRunTestKey]
	if !ok {
		h.t.Fatalf("no agent-run record %s in %v", agentRunTestKey, state.AgentRunsFast)
	}
	return r
}

func (h *agentRunHarness) failBeforeScript(pipelineID int64) {
	started := h.now
	h.mc.pipelineJobs[pipelineID] = []PipelineJob{{ID: pipelineID * 10, Name: "fullsend review agent", Status: "failed", FailureReason: "runner_system_failure", StartedAt: &started}}
}

func (h *agentRunHarness) succeed(pipelineID int64) {
	started := h.now
	h.mc.pipelineJobs[pipelineID] = []PipelineJob{{ID: pipelineID * 10, Name: "fullsend review agent", Status: "success", StartedAt: &started}}
}

func (h *agentRunHarness) wantPipelines(n int) {
	h.t.Helper()
	if got := len(h.mc.pipelineCalls); got != n {
		h.t.Fatalf("pipelines = %d, want %d", got, n)
	}
}

func (h *agentRunHarness) wantNotes(n int) []string {
	h.t.Helper()
	notes := h.mc.postedMRNotes[3]
	if len(notes) != n {
		h.t.Fatalf("notes on !3 = %d (%q), want %d", len(notes), notes, n)
	}
	return notes
}

// A prepare-phase failure is retried twice with backoff, each failure posts a
// marked note, and the third failure posts an "exhausted" note with no
// further dispatch.
func TestAgentRuns_PrepareFailureRetriedTwiceThenExhausted(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	r := h.record()
	if r.PipelineID != 1 || r.SHA != "abc123" || r.Attempt != 0 || r.Done || len(r.Variables) == 0 {
		t.Fatalf("original record = %+v, want pipeline 1 at abc123 with its variables", r)
	}

	// Still running: nothing happens.
	h.run(time.Minute)
	h.wantPipelines(1)
	h.wantNotes(0)

	h.failBeforeScript(1)
	h.run(2 * time.Minute)
	h.wantPipelines(1)
	notes := h.wantNotes(1)
	if !strings.Contains(notes[0], "<!-- fullsend:agent-not-started:stage=review;sha=abc123;pipeline=1;attempt=0 -->") ||
		!strings.Contains(notes[0], "retry 1 of 2") || !strings.Contains(notes[0], "https://gitlab.example.com/-/pipelines/1") {
		t.Fatalf("first note = %q, want the attempt-0 marker, the pipeline link and retry 1 of 2", notes[0])
	}
	if r := h.record(); r.RetryAt != h.start.Add(12*time.Minute).Unix() {
		t.Fatalf("RetryAt = %d, want start+12m", r.RetryAt)
	}

	// Not due yet.
	h.run(5 * time.Minute)
	h.wantPipelines(1)

	h.run(13 * time.Minute)
	h.wantPipelines(2)
	if !maps.Equal(h.mc.pipelineCalls[1].Variables, h.mc.pipelineCalls[0].Variables) {
		t.Fatalf("retry variables = %v, want the original signed variables %v", h.mc.pipelineCalls[1].Variables, h.mc.pipelineCalls[0].Variables)
	}
	if r := h.record(); r.Attempt != 1 || r.PipelineID != 2 || r.RetryAt != 0 {
		t.Fatalf("record after retry 1 = %+v, want attempt 1 on pipeline 2", r)
	}

	h.failBeforeScript(2)
	h.run(14 * time.Minute)
	notes = h.wantNotes(2)
	if !strings.Contains(notes[1], "pipeline=2;attempt=1 -->") || !strings.Contains(notes[1], "retry 2 of 2") || !strings.Contains(notes[1], "30 minutes") {
		t.Fatalf("second note = %q, want attempt 1 and retry 2 of 2 in about 30 minutes", notes[1])
	}
	h.run(30 * time.Minute)
	h.wantPipelines(2)
	h.run(45 * time.Minute)
	h.wantPipelines(3)

	h.failBeforeScript(3)
	h.run(46 * time.Minute)
	notes = h.wantNotes(3)
	if !strings.Contains(notes[2], "pipeline=3;attempt=2 -->") || !strings.Contains(notes[2], "used up") || !strings.Contains(notes[2], "`/fs-review`") {
		t.Fatalf("exhausted note = %q, want attempt 2, used up, and /fs-review", notes[2])
	}
	if r := h.record(); !r.Done || r.Variables != nil {
		t.Fatalf("record after exhaustion = %+v, want done without variables", r)
	}

	h.run(3 * time.Hour)
	h.wantPipelines(3)
	h.wantNotes(3)
}

// A note that keeps failing holds the due retry instead of being dropped with
// the pipeline it names; it is posted once GitLab accepts it, and the retry
// follows.
func TestAgentRuns_FailedNoteHoldsRetry(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.mc.postedMRNoteErr = errors.New("gitlab unavailable")
	h.run(time.Minute)
	h.wantNotes(0)

	// The retry is due, but its note is still owed.
	h.run(13 * time.Minute)
	h.wantPipelines(1)
	h.wantNotes(0)
	if r := h.record(); !r.NotePending || r.Attempt != 0 || r.PipelineID != 1 {
		t.Fatalf("record = %+v, want the note still owed on pipeline 1", r)
	}

	h.mc.postedMRNoteErr = nil
	h.run(14 * time.Minute)
	notes := h.wantNotes(1)
	if !strings.Contains(notes[0], "pipeline=1;attempt=0 -->") {
		t.Fatalf("note = %q, want the attempt-0 note for the failed pipeline", notes[0])
	}
	h.wantPipelines(2)
	if r := h.record(); r.NotePending || r.Attempt != 1 || r.PipelineID != 2 {
		t.Fatalf("record = %+v, want the note delivered and retry 1 on pipeline 2", r)
	}

	// The replacement succeeds; the original failure was still reported.
	h.succeed(2)
	h.run(20 * time.Minute)
	h.wantNotes(1)
}

// A retry that succeeds stops further retries.
func TestAgentRuns_SuccessAfterRetryStops(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.run(time.Minute)
	h.run(12 * time.Minute)
	h.wantPipelines(2)

	h.succeed(2)
	h.run(20 * time.Minute)
	if r := h.record(); !r.Done || r.Attempt != 1 {
		t.Fatalf("record = %+v, want done after retry 1", r)
	}
	h.run(2 * time.Hour)
	h.wantPipelines(2)
	h.wantNotes(1)
}

// A job whose script ran and failed keeps the in-job handling: no retry and
// no note. A run-status note for the pipeline also proves the script ran.
func TestAgentRuns_ScriptFailureNotRetried(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(h *agentRunHarness)
	}{
		{"script failure", func(h *agentRunHarness) {
			started := h.now
			h.mc.pipelineJobs[1] = []PipelineJob{{ID: 10, Status: "failed", FailureReason: "script_failure", StartedAt: &started}}
		}},
		{"system failure after the status note", func(h *agentRunHarness) {
			h.failBeforeScript(1)
			h.mc.userBot[200] = true
			h.mc.mrNotes[3] = append(h.mc.mrNotes[3], Note{ID: 40, Body: "<!-- fullsend:agent-status:1 -->\n🤖 Review", Author: UserRef{ID: 200}, CreatedAt: h.now})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAgentRunHarness(t)
			h.dispatchOriginal()
			tc.setup(h)
			h.run(time.Minute)
			if r := h.record(); !r.Done {
				t.Fatalf("record = %+v, want done", r)
			}
			h.run(time.Hour)
			h.wantPipelines(1)
			h.wantNotes(0)
		})
	}
}

// A run-status marker typed by an ordinary user does not prove the script
// ran: the failure is still announced and retried.
func TestAgentRuns_ForgedStatusMarkerIgnored(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.mc.mrNotes[3] = append(h.mc.mrNotes[3], Note{ID: 40, Body: "<!-- fullsend:agent-status:1 -->", Author: UserRef{ID: 42, Username: "alice"}, CreatedAt: h.now})
	h.run(time.Minute)
	h.wantNotes(1)
	if r := h.record(); r.Done || r.RetryAt == 0 {
		t.Fatalf("record = %+v, want a retry scheduled", r)
	}
	h.run(12 * time.Minute)
	h.wantPipelines(2)
}

// A commenter whose username matches the project access token bot pattern
// but whom GitLab does not flag as a bot cannot post a run-status marker that
// resolves the run; a user GitLab flags as a bot can.
func TestAgentRuns_UsernamePatternIsNotAuthentication(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.mc.mrNotes[3] = append(h.mc.mrNotes[3], Note{ID: 40, Body: "<!-- fullsend:agent-status:1 -->", Author: UserRef{ID: 43, Username: "project_7_bot_deadbeef"}, CreatedAt: h.now})
	h.run(time.Minute)
	h.wantNotes(1)
	if r := h.record(); r.Done || r.RetryAt == 0 {
		t.Fatalf("record = %+v, want a retry scheduled", r)
	}
	h.run(12 * time.Minute)
	h.wantPipelines(2)

	// The same marker from a user GitLab flags as a bot does count.
	h2 := newAgentRunHarness(t)
	h2.dispatchOriginal()
	h2.failBeforeScript(1)
	h2.mc.userBot[43] = true
	h2.mc.mrNotes[3] = append(h2.mc.mrNotes[3], Note{ID: 40, Body: "<!-- fullsend:agent-status:1 -->", Author: UserRef{ID: 43, Username: "project_7_bot_deadbeef"}, CreatedAt: h2.now})
	h2.run(time.Minute)
	h2.wantNotes(0)
	if r := h2.record(); !r.Done {
		t.Fatalf("record = %+v, want done (script ran)", r)
	}
}

// The fix kill switch label set during the backoff stops the retry of a
// bot-triggered fix; a fix a human started with /fs-fix still retries.
func TestAgentRuns_FixKillSwitchStopsBotRetry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		bot       bool
		labels    []string
		wantRetry bool
	}{
		{"bot fix with label", true, []string{"fullsend-no-fix"}, false},
		{"bot fix with canonical label", true, []string{"fs:fix:no-fix"}, false},
		{"bot fix without label", true, []string{"other"}, true},
		{"human fix with label", false, []string{"fullsend-no-fix"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			mc := newMockClient()
			mc.mr[3] = &MergeRequest{IID: 3, State: "opened", SHA: "abc", Labels: tc.labels}
			p := New(mc, nil, "group/project", withTestSecret(Options{Mode: "events", PipelineRef: "main"}))
			r := agentRunRecord{
				Stage: "fix", IID: 3, MR: true, SHA: "abc", PipelineID: 1, BotTriggered: tc.bot,
				DispatchedAt: now.Add(-time.Hour).Unix(), RetryAt: now.Add(-time.Minute).Unix(),
				Variables: map[string]string{"STAGE": "fix"},
			}
			mc.pipelineJobs[1] = []PipelineJob{{ID: 10, Name: "fix", Status: "failed", FailureReason: "runner_system_failure", StartedAt: &now}}
			mc.setPollState(persistedPollState{AgentRunsFull: map[string]agentRunRecord{r.key(): r}})
			got, changed, err := p.retryAgentRun(context.Background(), r, now)
			if err != nil || !changed {
				t.Fatalf("retryAgentRun = %+v, %v, %v; want a change", got, changed, err)
			}
			if tc.wantRetry != (len(mc.pipelineCalls) == 1) || tc.wantRetry == got.Done {
				t.Fatalf("pipelines = %d, record = %+v; wantRetry = %v", len(mc.pipelineCalls), got, tc.wantRetry)
			}
		})
	}
}

func TestAgentRuns_ReviewPauseDuringBackoff(t *testing.T) {
	for _, tc := range []struct {
		name, eventType, action, label string
		legacy, wantRetry              bool
	}{
		{"open", "mr_event", "opened", "fs:review:pause", false, false},
		{"push", "mr_event", "synchronized", "fs:review:pause", false, false},
		{"before automatic_review marker", "mr_event", "opened", "fs:review:pause", true, true},
		{"manual", "mr_note", "", "fs:review:pause", false, true},
		{"near miss", "mr_event", "opened", "fs:review:pause-extra", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAgentRunHarness(t)
			h.mc.events = nil
			h.p.recordAgentRun("review", RoutableEvent{Type: tc.eventType, Action: tc.action, IID: 3, HeadSHA: "abc123"}, nil, 1, "", map[string]string{"STAGE": "review"})
			if tc.legacy {
				// Records persisted before the automatic_review marker decode
				// with its zero value, even for an MR open.
				for key, record := range h.p.newAgentRuns {
					record.AutomaticReview = false
					h.p.newAgentRuns[key] = record
				}
			}
			h.mc.setSlashState(persistedPollState{AgentRunsFast: h.p.newAgentRuns, LastPollAtFast: h.start.Format(time.RFC3339)})
			h.p.newAgentRuns = nil
			h.failBeforeScript(1)
			h.run(time.Minute)
			if r := h.record(); r.RetryAt == 0 {
				t.Fatalf("expected a pending retry, got %+v", r)
			}
			h.mc.mr[3].Labels = []string{"bug", tc.label}
			h.run(12 * time.Minute)
			if got := h.record(); (len(h.mc.pipelineCalls) == 1) != tc.wantRetry || got.Done == tc.wantRetry {
				t.Fatalf("pipelines = %d, record = %+v, wantRetry = %v", len(h.mc.pipelineCalls), got, tc.wantRetry)
			}
		})
	}
}

// A newer command from a commenter routing would reject does not cancel the
// pending retry.
func TestAgentRuns_UnauthorizedCommandKeepsRetry(t *testing.T) {
	h := newAgentRunHarness(t)
	h.mc.memberLevel[7] = 10 // Guest: below the triage role /fs-review needs
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.run(time.Minute)
	h.mc.mrNotes[3] = append(h.mc.mrNotes[3], Note{ID: 50, Body: "/fs-review", Author: UserRef{ID: 7, Username: "guest"}, CreatedAt: h.start.Add(5 * time.Minute)})
	h.run(12 * time.Minute)
	h.wantPipelines(2)
	if r := h.record(); r.Attempt != 1 || r.PipelineID != 2 {
		t.Fatalf("record = %+v, want retry 1 on pipeline 2", r)
	}
}

// A pipeline whose failed job is retried by hand during the backoff is not
// started again: a finished recovery resolves the record, and a job running
// again holds the retry until it ends.
func TestAgentRuns_ManualRecoveryDuringBackoff(t *testing.T) {
	t.Run("recovered", func(t *testing.T) {
		h := newAgentRunHarness(t)
		h.dispatchOriginal()
		h.failBeforeScript(1)
		h.run(time.Minute)
		h.succeed(1)
		h.run(12 * time.Minute)
		h.wantPipelines(1)
		if r := h.record(); !r.Done {
			t.Fatalf("record = %+v, want done", r)
		}
	})
	t.Run("running again", func(t *testing.T) {
		h := newAgentRunHarness(t)
		h.dispatchOriginal()
		h.failBeforeScript(1)
		h.run(time.Minute)
		h.mc.pipelineJobs[1] = []PipelineJob{{ID: 10, Name: "fullsend review agent", Status: "running"}}
		h.run(12 * time.Minute)
		h.wantPipelines(1)
		if r := h.record(); r.Done || r.RetryAt == 0 {
			t.Fatalf("record = %+v, want the retry held", r)
		}
		// The manual run fails before its script again: the retry goes ahead.
		h.failBeforeScript(1)
		h.run(13 * time.Minute)
		h.wantPipelines(2)
	})
	t.Run("status note", func(t *testing.T) {
		h := newAgentRunHarness(t)
		h.dispatchOriginal()
		h.failBeforeScript(1)
		h.run(time.Minute)
		h.mc.userBot[200] = true
		h.mc.mrNotes[3] = append(h.mc.mrNotes[3], Note{ID: 40, Body: "<!-- fullsend:agent-status:1 -->", Author: UserRef{ID: 200}, CreatedAt: h.start.Add(5 * time.Minute)})
		h.run(12 * time.Minute)
		h.wantPipelines(1)
		if r := h.record(); !r.Done {
			t.Fatalf("record = %+v, want done", r)
		}
	})
}

// A note that fails to post stays owed and is posted on a later cycle, also
// for the final "retries are used up" note of a resolved record.
func TestAgentRuns_FailedNoteRetriedNextCycle(t *testing.T) {
	t.Run("retry scheduled", func(t *testing.T) {
		h := newAgentRunHarness(t)
		h.dispatchOriginal()
		h.failBeforeScript(1)
		h.mc.postedMRNoteErr = errors.New("gitlab unavailable")
		h.run(time.Minute)
		h.wantNotes(0)
		if r := h.record(); !r.NotePending || r.RetryAt == 0 {
			t.Fatalf("record = %+v, want the retry scheduled and the note owed", r)
		}
		h.mc.postedMRNoteErr = nil
		h.run(2 * time.Minute)
		notes := h.wantNotes(1)
		if !strings.Contains(notes[0], "pipeline=1;attempt=0 -->") {
			t.Fatalf("note = %q, want the attempt-0 note", notes[0])
		}
		if r := h.record(); r.NotePending {
			t.Fatalf("record = %+v, want the note delivered", r)
		}
		h.run(3 * time.Minute)
		h.wantNotes(1)
	})
	t.Run("exhausted", func(t *testing.T) {
		h := newAgentRunHarness(t)
		h.dispatchOriginal()
		h.failBeforeScript(1)
		h.run(2 * time.Minute)
		h.run(13 * time.Minute)
		h.failBeforeScript(2)
		h.run(14 * time.Minute)
		h.run(45 * time.Minute)
		h.wantPipelines(3)
		h.failBeforeScript(3)
		h.mc.postedMRNoteErr = errors.New("gitlab unavailable")
		h.run(46 * time.Minute)
		h.wantNotes(2)
		if r := h.record(); !r.Done || !r.NotePending {
			t.Fatalf("record = %+v, want done with the note owed", r)
		}
		h.mc.postedMRNoteErr = nil
		h.run(47 * time.Minute)
		notes := h.wantNotes(3)
		if !strings.Contains(notes[2], "used up") {
			t.Fatalf("note = %q, want the exhausted note", notes[2])
		}
		if r := h.record(); !r.Done || r.NotePending {
			t.Fatalf("record = %+v, want done with the note delivered", r)
		}
		h.run(48 * time.Minute)
		h.wantNotes(3)
		h.wantPipelines(3)
	})
}

// A pending retry is dropped when the attempt is no longer current.
func TestAgentRuns_SupersededRetryNotDispatched(t *testing.T) {
	for _, tc := range []struct {
		name      string
		supersede func(h *agentRunHarness)
	}{
		{"new push", func(h *agentRunHarness) { h.mc.mr[3].SHA = "def456" }},
		{"merged", func(h *agentRunHarness) { h.mc.mr[3].State = "merged" }},
		{"deleted", func(h *agentRunHarness) { delete(h.mc.mr, 3) }},
		{"newer slash command", func(h *agentRunHarness) {
			h.mc.mrNotes[3] = append(h.mc.mrNotes[3], Note{ID: 50, Body: "/fs-review please", Author: UserRef{ID: 42}, CreatedAt: h.start.Add(5 * time.Minute)})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAgentRunHarness(t)
			h.dispatchOriginal()
			h.failBeforeScript(1)
			h.run(time.Minute)
			h.wantNotes(1)
			tc.supersede(h)
			h.run(12 * time.Minute)
			h.wantPipelines(1)
			if r := h.record(); !r.Done {
				t.Fatalf("record = %+v, want done (superseded)", r)
			}
		})
	}
}

// A failure found while the attempt is already superseded is not retried and
// not announced.
func TestAgentRuns_SupersededBeforeDetection(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.mc.mr[3].State = "closed"
	h.run(time.Minute)
	h.wantNotes(0)
	if r := h.record(); !r.Done {
		t.Fatalf("record = %+v, want done", r)
	}
}

// A newer dispatch of the same stage replaces the record, so its pending
// retry is never dispatched; the new dispatch inherits the retries spent at
// the same SHA.
func TestAgentRuns_NewerDispatchSupersedesPendingRetry(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.run(time.Minute)
	h.run(12 * time.Minute)
	h.wantPipelines(2)
	h.failBeforeScript(2)
	h.run(13 * time.Minute)
	h.wantNotes(2)

	// A human re-runs /fs-review in the cycle the second retry falls due.
	h.mc.events = []ProjectEvent{{
		ID:        2,
		Author:    UserRef{ID: 42, Username: "alice"},
		CreatedAt: h.start.Add(40 * time.Minute),
		Note:      EventNote{ID: 32, NoteableType: "MergeRequest", NoteableIID: 3, Body: "/fs-review"},
	}}
	h.run(44 * time.Minute)
	h.wantPipelines(3)
	r := h.record()
	if r.PipelineID != 3 || r.Attempt != 1 || r.RetryAt != 0 || r.DispatchedAt != h.start.Add(44*time.Minute).Unix() {
		t.Fatalf("record = %+v, want the new dispatch (pipeline 3) carrying 1 spent retry", r)
	}
}

// rejectedError is a forge response that refused a request without acting on it.
type rejectedError struct{}

func (rejectedError) Error() string               { return "gitlab api: 400 bad request" }
func (rejectedError) IsDefinitiveRejection() bool { return true }

// A re-dispatch the forge definitively rejected fails the cycle and keeps the
// retry due: nothing was created, so no retry is spent.
func TestAgentRuns_RedispatchFailureKeepsRetry(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.run(time.Minute)

	h.mc.pipelineErr = rejectedError{}
	h.mc.pipelineErrAfter = 1
	err := h.runErr(12 * time.Minute)
	if err == nil || !strings.Contains(err.Error(), "retry 1 of 2 for review on !3") {
		t.Fatalf("Run error = %v, want the failed retry", err)
	}
	if r := h.record(); r.Done || r.RetryAt == 0 || r.Attempt != 0 || r.ClaimedAt != 0 {
		t.Fatalf("record = %+v, want the retry still due and unclaimed", r)
	}

	h.mc.pipelineErr = nil
	h.run(17 * time.Minute)
	if r := h.record(); r.Attempt != 1 || r.PipelineID != 2 {
		t.Fatalf("record = %+v, want retry 1 on pipeline 2", r)
	}
}

// A re-dispatch that fails ambiguously (the forge created the pipeline but the
// caller got an error) keeps its claim instead of releasing it, so the same
// attempt is not retried again next cycle. The claim expires as a spent retry,
// and the retries stay capped at the maximum across repeated ambiguous failures.
func TestAgentRuns_AmbiguousRedispatchFailureSpendsRetry(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.run(time.Minute)

	h.mc.pipelineErr = errors.New("gitlab: connection reset")
	h.mc.pipelineErrAfter = 1
	h.mc.pipelineCreatedDespiteErr = true
	err := h.runErr(12 * time.Minute)
	if err == nil || !strings.Contains(err.Error(), "retry 1 of 2 for review on !3") {
		t.Fatalf("Run error = %v, want the failed retry", err)
	}
	if r := h.record(); r.Done || r.ClaimedAt == 0 || r.Attempt != 0 {
		t.Fatalf("record = %+v, want the retry claim kept", r)
	}

	// While the claim stands, no further pipeline is created.
	h.mc.pipelineErr = nil
	h.run(12*time.Minute + agentRunClaimTimeout - time.Second)
	h.wantPipelines(2)

	// The claim expires as a spent retry; the second retry then runs.
	h.run(12*time.Minute + agentRunClaimTimeout)
	if r := h.record(); r.ClaimedAt != 0 || r.Attempt != 1 || r.RetryAt == 0 {
		t.Fatalf("record = %+v, want 1 retry spent and the next due", r)
	}
	h.run(12*time.Minute + agentRunClaimTimeout + time.Minute)
	if r := h.record(); r.Attempt != 2 || r.RetryAt != 0 {
		t.Fatalf("record = %+v, want both retries spent", r)
	}
}

// Lookup failures change nothing and do not fail the cycle.
func TestAgentRuns_LookupFailuresRetriedNextCycle(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.mc.pipelineJobsErr[1] = errors.New("timeout")
	h.run(time.Minute)
	if r := h.record(); r.Done || r.RetryAt != 0 {
		t.Fatalf("record = %+v, want unchanged", r)
	}

	delete(h.mc.pipelineJobsErr, 1)
	h.failBeforeScript(1)
	h.mc.mrErr[3] = errors.New("timeout")
	h.run(2 * time.Minute)
	if r := h.record(); r.Done || r.RetryAt != 0 {
		t.Fatalf("record = %+v, want unchanged while the MR cannot be read", r)
	}
	h.wantNotes(0)

	delete(h.mc.mrErr, 3)
	h.run(3 * time.Minute)
	h.wantNotes(1)
	h.mc.mrErr[3] = errors.New("timeout")
	h.run(14 * time.Minute)
	h.wantPipelines(1)
	if r := h.record(); r.RetryAt == 0 {
		t.Fatalf("record = %+v, want the retry still pending", r)
	}
}

// An issue-targeted run with its retries already spent posts the exhausted
// note on the issue, once per marker.
func TestAgentRuns_IssueExhaustedNoteOnce(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.issue[5] = &Issue{IID: 5, State: "opened"}
	mc.pipelineJobs[9] = []PipelineJob{{ID: 90, Status: "failed", FailureReason: "stuck_or_timeout_failure"}}
	p := New(mc, nil, "group/project", withTestSecret(Options{Mode: "events", BotUserID: 100}))
	p.now = func() time.Time { return now }
	rec := agentRunRecord{Stage: "triage", IID: 5, PipelineID: 9, Attempt: 2, DispatchedAt: now.Add(-time.Hour).Unix(), Variables: map[string]string{"STAGE": "triage"}}
	known := map[string]agentRunRecord{rec.key(): rec}

	updates, errs := p.agentRunDeltas(context.Background(), known, true)
	if len(errs) != 0 {
		t.Fatalf("errors = %v", errs)
	}
	if got := updates["triage:issue-5"]; !got.Done {
		t.Fatalf("update = %+v, want done", got)
	}
	notes := mc.postedIssueNotes[5]
	if len(notes) != 1 || !strings.Contains(notes[0], "used up (2 of 2)") || !strings.Contains(notes[0], "`/fs-triage`") ||
		!strings.Contains(notes[0], "https://gitlab.com/group/project/-/pipelines/9") {
		t.Fatalf("issue notes = %q, want one exhausted note linking pipeline 9", notes)
	}
	if len(mc.pipelineCalls) != 0 {
		t.Fatalf("pipelines = %d, want none", len(mc.pipelineCalls))
	}

	// The note is already there: a repeat check does not post it again.
	mc.notes[5] = []Note{{ID: 1, Body: notes[0], Author: UserRef{ID: 100}}}
	if _, errs := p.agentRunDeltas(context.Background(), known, true); len(errs) != 0 {
		t.Fatalf("errors = %v", errs)
	}
	if len(mc.postedIssueNotes[5]) != 1 {
		t.Fatalf("issue notes = %q, want no duplicate", mc.postedIssueNotes[5])
	}
}

// The webhook driver records the pipelines it creates on its mode's branch.
func TestAgentRuns_WebhookDispatchRecorded(t *testing.T) {
	mc := newMockClient()
	webhookLabelAddFixture(mc)
	mc.setPollState(persistedPollState{LastPollAtFull: beforeRecent})
	payload := issuePayload(t, "update", alice.ID, 5, labelChange(nil, []string{compatLabel}))
	if err := newWebhookPoller(mc).RunWebhook(context.Background(), payload); err != nil {
		t.Fatalf("RunWebhook: %v", err)
	}
	state, _ := mc.getPollState()
	r, ok := state.AgentRunsFull["code:issue-5"]
	if !ok || r.PipelineID != 1 || r.MR || len(r.Variables) == 0 {
		t.Fatalf("records = %+v, want code on issue 5 at pipeline 1", state.AgentRunsFull)
	}
}

// An older poller's document (no agent-run entries) loads unchanged, and the
// records survive an older poller's rewrite, which re-signs unknown
// failed-key entries untouched, even when it unions a stale copy back in.
func TestAgentRuns_OlderPollerStateLoadsAndMerges(t *testing.T) {
	ctx := context.Background()
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: beforeRecent, FailedKeysFull: map[string]int{"note-9": 1}})
	p := New(mc, nil, "group/project", withTestSecret(Options{Mode: "events"}))

	state, err := p.loadPollState(ctx, "group", "project")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if state.AgentRunsFull != nil || state.FailedKeysFull["note-9"] != 1 {
		t.Fatalf("legacy state = %+v, want no records and its failed key", state)
	}

	now := time.Now().Unix()
	stale := agentRunRecord{Stage: "fix", IID: 3, MR: true, SHA: "abc", PipelineID: 1, DispatchedAt: now - 60, Variables: map[string]string{"STAGE": "fix"}}
	if err := p.persistWithCAS(ctx, "group", "project", persistDeltas{agentRuns: map[string]agentRunRecord{stale.key(): stale}}); err != nil {
		t.Fatalf("persist: %v", err)
	}
	newer := stale
	newer.RetryAt = now + 600
	if err := p.persistWithCAS(ctx, "group", "project", persistDeltas{agentRuns: map[string]agentRunRecord{newer.key(): newer}}); err != nil {
		t.Fatalf("persist: %v", err)
	}
	var staleWire string
	for k := range encodeAgentRunKeys(nil, map[string]agentRunRecord{stale.key(): stale}) {
		staleWire = k
	}

	oldPollerRewrite(t, mc, func(doc *persistedPollState) {
		doc.FailedKeysFull[staleWire] = 1
		doc.FailedKeysFull["note-10"] = 2
		doc.FailedKeysFull = pruneFailedKeys(doc.FailedKeysFull)
	})

	state, err = p.loadPollState(ctx, "group", "project")
	if err != nil {
		t.Fatalf("load after older rewrite: %v", err)
	}
	if got := state.AgentRunsFull[stale.key()]; got.RetryAt != newer.RetryAt {
		t.Fatalf("record = %+v, want the newer state", got)
	}
	if state.FailedKeysFull["note-9"] != 1 || state.FailedKeysFull["note-10"] != 2 || hasKeyPrefix(state.FailedKeysFull, agentRunKeyPrefix) {
		t.Fatalf("failed keys = %v, want the legacy counts without wire entries", state.FailedKeysFull)
	}
}

func TestClassifyPipelineJobs(t *testing.T) {
	started := time.Now()
	for _, tc := range []struct {
		name string
		jobs []PipelineJob
		want agentRunOutcome
	}{
		{"no jobs", nil, agentRunInFlight},
		{"running", []PipelineJob{{Status: "running", StartedAt: &started}}, agentRunInFlight},
		{"pending", []PipelineJob{{Status: "pending"}}, agentRunInFlight},
		{"success", []PipelineJob{{Status: "success", StartedAt: &started}}, agentRunCompleted},
		{"canceled", []PipelineJob{{Status: "canceled"}}, agentRunCompleted},
		{"script failure", []PipelineJob{{Status: "failed", FailureReason: "script_failure", StartedAt: &started}}, agentRunCompleted},
		{"runner system failure", []PipelineJob{{Status: "failed", FailureReason: "runner_system_failure", StartedAt: &started}}, agentRunNotStarted},
		{"unmet prerequisites", []PipelineJob{{Status: "failed", FailureReason: "unmet_prerequisites", StartedAt: &started}}, agentRunNotStarted},
		{"never picked up", []PipelineJob{{Status: "failed", FailureReason: "stuck_or_timeout_failure"}}, agentRunNotStarted},
		{"not started and still running", []PipelineJob{{Status: "failed", FailureReason: "runner_system_failure"}, {Status: "running"}}, agentRunInFlight},
		{"not started and script failure", []PipelineJob{{Status: "failed", FailureReason: "runner_system_failure"}, {Status: "failed", FailureReason: "script_failure", StartedAt: &started}}, agentRunCompleted},
	} {
		if got := classifyPipelineJobs(tc.jobs); got != tc.want {
			t.Errorf("%s: classifyPipelineJobs = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestIsStageCommand(t *testing.T) {
	for body, want := range map[string]bool{
		"/fs-fix":                  true,
		"  /fs-fix  ":              true,
		"/fs-fix address the nits": true,
		"/fs-fix\nmore":            true,
		"/fs-fix-stop":             false,
		"/fs-fixes":                false,
		"please /fs-fix":           false,
	} {
		if got := isStageCommand(body, "/fs-fix"); got != want {
			t.Errorf("isStageCommand(%q) = %v, want %v", body, got, want)
		}
	}
}

func TestAgentRunSuperseded(t *testing.T) {
	dispatched := time.Unix(1_800_000_000, 0)
	r := agentRunRecord{Stage: "fix", IID: 3, MR: true, SHA: "abc", DispatchedAt: dispatched.Unix()}
	open := agentRunTarget{State: "opened", SHA: "abc"}
	// Only user 42 may run the stage; user 7 is unauthorized.
	authorized := func(n Note) (bool, error) { return n.Author.ID == 42, nil }
	superseded := func(r agentRunRecord, tg agentRunTarget) string {
		t.Helper()
		got, err := agentRunSuperseded(r, tg, 100, authorized)
		if err != nil {
			t.Fatalf("agentRunSuperseded: %v", err)
		}
		return got
	}
	if got := superseded(r, open); got != "" {
		t.Errorf("open target: %q, want current", got)
	}
	issue := agentRunRecord{Stage: "triage", IID: 3, DispatchedAt: dispatched.Unix()}
	if got := superseded(issue, agentRunTarget{State: "closed"}); got != "the issue is closed" {
		t.Errorf("closed issue: %q", got)
	}
	if got := superseded(r, agentRunTarget{State: "opened", SHA: "def"}); !strings.Contains(got, "new head") {
		t.Errorf("new head: %q", got)
	}
	unknownHead := r
	unknownHead.SHA = ""
	if got := superseded(unknownHead, agentRunTarget{State: "opened", SHA: "def"}); got != "" {
		t.Errorf("unknown dispatch head: %q, want current", got)
	}
	botFix := r
	botFix.BotTriggered = true
	labeled := agentRunTarget{State: "opened", SHA: "abc", Labels: []string{"fullsend-no-fix"}}
	if got := superseded(botFix, labeled); !strings.Contains(got, "fullsend-no-fix") {
		t.Errorf("bot fix with kill-switch label: %q, want superseded", got)
	}
	canonicalStop := agentRunTarget{State: "opened", SHA: "abc", Labels: []string{"fs:fix:no-fix"}}
	if got := superseded(botFix, canonicalStop); !strings.Contains(got, "fs:fix:no-fix") {
		t.Errorf("bot fix with canonical kill-switch label: %q, want superseded", got)
	}
	if got := superseded(r, labeled); got != "" {
		t.Errorf("human fix with kill-switch label: %q, want current", got)
	}
	botReview := botFix
	botReview.Stage = "review"
	if got := superseded(botReview, labeled); got != "" {
		t.Errorf("bot review with kill-switch label: %q, want current", got)
	}
	notes := func(n ...Note) agentRunTarget { return agentRunTarget{State: "opened", SHA: "abc", Notes: n} }
	for _, tc := range []struct {
		name string
		note Note
		want bool
	}{
		{"triggering command", Note{Body: "/fs-fix", Author: UserRef{ID: 42}, CreatedAt: dispatched.Add(-time.Minute)}, false},
		{"within the grace", Note{Body: "/fs-fix", Author: UserRef{ID: 42}, CreatedAt: dispatched.Add(30 * time.Second)}, false},
		{"newer command", Note{Body: "/fs-fix", Author: UserRef{ID: 42}, CreatedAt: dispatched.Add(5 * time.Minute)}, true},
		{"newer command from an unauthorized user", Note{Body: "/fs-fix", Author: UserRef{ID: 7}, CreatedAt: dispatched.Add(5 * time.Minute)}, false},
		{"poller's own note", Note{Body: "/fs-fix", Author: UserRef{ID: 100}, CreatedAt: dispatched.Add(5 * time.Minute)}, false},
		{"other stage", Note{Body: "/fs-review", Author: UserRef{ID: 42}, CreatedAt: dispatched.Add(5 * time.Minute)}, false},
	} {
		if got := superseded(r, notes(tc.note)) != ""; got != tc.want {
			t.Errorf("%s: superseded = %v, want %v", tc.name, got, tc.want)
		}
	}

	failing := func(Note) (bool, error) { return false, errors.New("lookup failed") }
	_, err := agentRunSuperseded(r, notes(Note{Body: "/fs-fix", Author: UserRef{ID: 42}, CreatedAt: dispatched.Add(5 * time.Minute)}), 100, failing)
	if err == nil {
		t.Error("authorization lookup failure: want an error")
	}
}

func TestAgentRunScriptRan(t *testing.T) {
	marker := Note{Body: "<!-- fullsend:agent-status:5 -->\nrunning", Author: UserRef{ID: 9}}
	fromAgent := func(n Note) (bool, error) { return n.Author.ID == 9, nil }
	if ran, err := agentRunScriptRan([]Note{marker}, 5, fromAgent); err != nil || !ran {
		t.Errorf("agent's marker = %v, %v; want true", ran, err)
	}
	if ran, _ := agentRunScriptRan([]Note{marker}, 6, fromAgent); ran {
		t.Error("marker of another pipeline counted")
	}
	forged := marker
	forged.Author.ID = 42
	if ran, _ := agentRunScriptRan([]Note{forged}, 5, fromAgent); ran {
		t.Error("an ordinary user's marker counted")
	}
	_, err := agentRunScriptRan([]Note{marker}, 5, func(Note) (bool, error) { return false, errors.New("boom") })
	if err == nil {
		t.Error("lookup failure: want an error")
	}
}

// Of two copies of one attempt, the one with its note delivered is newer, so
// a stale writer cannot make the poller post the note again.
func TestNewerAgentRun_NoteDelivered(t *testing.T) {
	owed := agentRunRecord{Stage: "fix", IID: 3, MR: true, DispatchedAt: 10, RetryAt: 20, NotePending: true}
	delivered := owed
	delivered.NotePending = false
	if !newerAgentRun(owed, delivered) || newerAgentRun(delivered, owed) {
		t.Error("a delivered note must rank above an owed one")
	}
	exhaustedOwed := owed.finished()
	exhaustedOwed.NotePending = true
	if !newerAgentRun(owed, exhaustedOwed) || !newerAgentRun(exhaustedOwed, exhaustedOwed.finished()) {
		t.Error("done must rank above scheduled, and a delivered done above an owed one")
	}
}

func TestMergeAgentRuns(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	base := agentRunRecord{Stage: "review", IID: 3, MR: true, PipelineID: 1, DispatchedAt: now.Add(-time.Hour).Unix()}
	scheduled := base
	scheduled.RetryAt = now.Unix()
	done := base.finished()
	old := agentRunRecord{Stage: "fix", IID: 4, MR: true, PipelineID: 2, DispatchedAt: now.Add(-25 * time.Hour).Unix()}
	retried := base
	retried.Attempt, retried.PipelineID, retried.DispatchedAt = 1, 5, now.Unix()

	got := mergeAgentRuns(map[string]agentRunRecord{base.key(): done, old.key(): old}, map[string]agentRunRecord{base.key(): scheduled}, now)
	if len(got) != 1 || !got[base.key()].Done {
		t.Fatalf("merge = %+v, want the done record kept over a stale scheduled copy and the old record pruned", got)
	}
	got = mergeAgentRuns(got, map[string]agentRunRecord{base.key(): retried}, now)
	if got[base.key()].PipelineID != 5 {
		t.Fatalf("merge = %+v, want the later dispatch", got)
	}
	if got := mergeAgentRuns(map[string]agentRunRecord{old.key(): old}, nil, now); got != nil {
		t.Fatalf("merge = %+v, want nil once every record is pruned", got)
	}
}

// A writer that loaded its state before a retry ran persists a newer dispatch
// with a stale Attempt; the merge keeps the retries already spent (and a claimed
// retry) at the same SHA, so the per-SHA cap is not reset.
func TestMergeAgentRuns_KeepsSpentRetries(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	spent := agentRunRecord{Stage: "review", IID: 3, MR: true, SHA: "abc", PipelineID: 2, Attempt: 1, DispatchedAt: now.Add(-time.Minute).Unix()}
	stale := agentRunRecord{Stage: "review", IID: 3, MR: true, SHA: "abc", PipelineID: 3, Attempt: 0, DispatchedAt: now.Unix()}
	key := spent.key()

	got := mergeAgentRuns(map[string]agentRunRecord{key: spent}, map[string]agentRunRecord{key: stale}, now)
	if r := got[key]; r.PipelineID != 3 || r.Attempt != 1 {
		t.Errorf("merge = %+v, want the newer pipeline carrying the 1 retry already spent", r)
	}

	claimed := spent
	claimed.Attempt, claimed.RetryAt, claimed.ClaimedAt = 0, now.Add(-time.Minute).Unix(), now.Add(-time.Minute).Unix()
	got = mergeAgentRuns(map[string]agentRunRecord{key: claimed}, map[string]agentRunRecord{key: stale}, now)
	if r := got[key]; r.PipelineID != 3 || r.Attempt != 1 {
		t.Errorf("merge over a claimed retry = %+v, want the claimed retry counted as spent", r)
	}

	otherSHA := stale
	otherSHA.SHA = "def"
	got = mergeAgentRuns(map[string]agentRunRecord{key: spent}, map[string]agentRunRecord{key: otherSHA}, now)
	if r := got[key]; r.Attempt != 0 {
		t.Errorf("merge for a new SHA = %+v, want a fresh budget", r)
	}
}

// Two dispatches of one stage and target within the same second share
// DispatchedAt and Attempt; the later pipeline wins whichever is merged first.
func TestNewerAgentRun_PipelineIDOutranksDispatchTime(t *testing.T) {
	// The older pipeline's API response was delayed, so it carries the later
	// local dispatch time than the newer pipeline.
	older := agentRunRecord{Stage: "fix", IID: 3, MR: true, PipelineID: 10, DispatchedAt: 105}
	newer := older
	newer.PipelineID, newer.DispatchedAt = 11, 100
	if !newerAgentRun(older, newer) || newerAgentRun(newer, older) {
		t.Error("the higher pipeline ID must win despite an earlier dispatch time")
	}
	// Updates to the same pipeline are still ordered by dispatch time.
	redispatched := older
	redispatched.DispatchedAt = 110
	if !newerAgentRun(older, redispatched) || newerAgentRun(redispatched, older) {
		t.Error("the later dispatch time must win for the same pipeline")
	}
	key := newer.key()
	now := time.Unix(200, 0)
	for name, tc := range map[string]struct{ existing, add agentRunRecord }{
		"stale write over newer": {existing: newer, add: older},
		"newer write over stale": {existing: older, add: newer},
	} {
		got := mergeAgentRuns(map[string]agentRunRecord{key: tc.existing}, map[string]agentRunRecord{key: tc.add}, now)
		if r := got[key]; r.PipelineID != newer.PipelineID {
			t.Errorf("%s: merge = %+v, want pipeline %d", name, r, newer.PipelineID)
		}
	}
}

func TestNewerAgentRun_SameSecondDispatches(t *testing.T) {
	first := agentRunRecord{Stage: "fix", IID: 3, MR: true, PipelineID: 10, DispatchedAt: 100}
	second := first
	second.PipelineID = 11
	if !newerAgentRun(first, second) || newerAgentRun(second, first) {
		t.Error("the higher pipeline ID must be the later dispatch")
	}
	// A different pipeline outranks progress of the older one.
	done := first.finished()
	if !newerAgentRun(done, second) {
		t.Error("a later pipeline must replace a resolved record of the earlier one")
	}

	// A different pipeline outranks the attempt count: a retry (attempt 1) of
	// an older pipeline loses to a newer pipeline at a new SHA (attempt 0)
	// dispatched in the same second, in both merge directions.
	retry := first
	retry.SHA, retry.Attempt = "abc", 1
	newSHA := second
	newSHA.SHA, newSHA.Attempt = "def", 0
	if !newerAgentRun(retry, newSHA) || newerAgentRun(newSHA, retry) {
		t.Error("a newer pipeline with a lower attempt must win the same-second merge")
	}
	key := newSHA.key()
	now := time.Unix(200, 0)
	for name, tc := range map[string]struct{ existing, add agentRunRecord }{
		"stale write over newer": {existing: newSHA, add: retry},
		"newer write over stale": {existing: retry, add: newSHA},
	} {
		got := mergeAgentRuns(map[string]agentRunRecord{key: tc.existing}, map[string]agentRunRecord{key: tc.add}, now)
		if r := got[key]; r.PipelineID != newSHA.PipelineID || r.SHA != "def" || r.Attempt != 0 {
			t.Errorf("%s: merge = %+v, want the newer pipeline at the new SHA", name, r)
		}
	}
}

func TestInheritAgentRunRetries(t *testing.T) {
	known := map[string]agentRunRecord{"review:mr-3": {Stage: "review", IID: 3, MR: true, SHA: "abc", Attempt: 2}}
	same := agentRunRecord{Stage: "review", IID: 3, MR: true, SHA: "abc"}
	other := agentRunRecord{Stage: "review", IID: 3, MR: true, SHA: "def"}
	if got := inheritAgentRunRetries(known, map[string]agentRunRecord{same.key(): same}); got[same.key()].Attempt != 2 {
		t.Errorf("same SHA: attempt = %d, want 2", got[same.key()].Attempt)
	}
	if got := inheritAgentRunRetries(known, map[string]agentRunRecord{other.key(): other}); got[other.key()].Attempt != 0 {
		t.Errorf("new SHA: attempt = %d, want 0", got[other.key()].Attempt)
	}
	if got := inheritAgentRunRetries(known, nil); got != nil {
		t.Errorf("no fresh records: %v, want nil", got)
	}
}

func TestDecodeAgentRunKeys(t *testing.T) {
	r := agentRunRecord{Stage: "review", IID: 3, MR: true, PipelineID: 1, DispatchedAt: 100}
	newer := r
	newer.Attempt, newer.DispatchedAt = 1, 200
	failed := map[string]int{"note-1": 2, agentRunKeyPrefix + "!!not-base64": 1}
	maps.Copy(failed, encodeAgentRunKeys(nil, map[string]agentRunRecord{r.key(): r}))
	maps.Copy(failed, encodeAgentRunKeys(nil, map[string]agentRunRecord{r.key(): newer}))

	outFailed, runs := decodeAgentRunKeys(failed)
	if len(outFailed) != 1 || outFailed["note-1"] != 2 {
		t.Errorf("failed = %v, want only note-1", outFailed)
	}
	if len(runs) != 1 || runs[r.key()].Attempt != 1 {
		t.Errorf("runs = %+v, want the newer copy", runs)
	}
	if got := encodeAgentRunKeys(map[string]int{agentRunKeyPrefix + "x": 1}, nil); got != nil {
		t.Errorf("encode with no records = %v, want stale entries removed", got)
	}
	if f, runs := decodeAgentRunKeys(map[string]int{agentRunKeyPrefix + "x": 1}); f != nil || runs != nil {
		t.Errorf("decode of only a malformed entry = %v, %v; want nil, nil", f, runs)
	}
}

func TestAgentRunRecord_Helpers(t *testing.T) {
	mr := agentRunRecord{Stage: "fix", IID: 3, MR: true}
	issue := agentRunRecord{Stage: "triage", IID: 4}
	if mr.key() != "fix:mr-3" || mr.ref() != "!3" || issue.key() != "triage:issue-4" || issue.ref() != "#4" {
		t.Errorf("keys/refs = %s %s %s %s", mr.key(), mr.ref(), issue.key(), issue.ref())
	}
	if agentStatusMarkerOpener != tracker.StatusMarkerOpener {
		t.Errorf("agentStatusMarkerOpener = %q, want tracker.StatusMarkerOpener %q", agentStatusMarkerOpener, tracker.StatusMarkerOpener)
	}
}

// A due retry whose record lost its variables (never written that way, but
// defensive) is resolved instead of dispatching an empty pipeline; one whose
// target cannot be read waits.
func TestRetryAgentRun_EdgeCases(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.mr[3] = &MergeRequest{IID: 3, State: "opened"}
	p := New(mc, nil, "group/project", withTestSecret(Options{Mode: "events"}))
	r := agentRunRecord{Stage: "fix", IID: 3, MR: true, PipelineID: 1, DispatchedAt: now.Add(-time.Hour).Unix(), RetryAt: now.Add(-time.Minute).Unix()}

	got, changed, err := p.retryAgentRun(context.Background(), r, now)
	if err != nil || !changed || !got.Done || len(mc.pipelineCalls) != 0 {
		t.Fatalf("retry without variables = %+v, %v, %v; want resolved without a pipeline", got, changed, err)
	}

	mc.mrErr[3] = forge.ErrNotSupported
	got, changed, err = p.retryAgentRun(context.Background(), r, now)
	if err != nil || changed || got.Done {
		t.Fatalf("retry with unreadable MR = %+v, %v, %v; want unchanged", got, changed, err)
	}
}

// dueRetryHarness returns a harness whose review on !3 failed before its
// script ran and whose first retry is due at the returned time.
func dueRetryHarness(t *testing.T) (*agentRunHarness, time.Time) {
	t.Helper()
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	h.run(time.Minute)
	if r := h.record(); r.RetryAt == 0 {
		t.Fatalf("record = %+v, want a retry scheduled", r)
	}
	return h, h.start.Add(12 * time.Minute)
}

// Two pollers that load the same due retry and race to dispatch it create one
// pipeline: the retry is claimed in persisted state first, and only the
// claimant dispatches. The loser leaves the record to the claimant.
func TestAgentRuns_OverlappingPollersDispatchOnce(t *testing.T) {
	h, due := dueRetryHarness(t)
	h.now = due
	stale := h.record()

	second := New(h.mc, &stubRouter{stages: []string{"review"}}, "group/project", withTestSecret(Options{
		Mode: "slash", BotUserID: 100, PipelineRef: "main", GitLabURL: "https://gitlab.example.com",
	}))
	second.now = h.p.now

	got, changed, err := h.p.retryAgentRun(context.Background(), stale, due)
	if err != nil || !changed || got.Attempt != 1 || got.PipelineID != 2 || got.ClaimedAt != 0 {
		t.Fatalf("first retryAgentRun = %+v, %v, %v; want retry 1 on pipeline 2", got, changed, err)
	}
	if r := h.record(); r.ClaimedAt != due.Unix() || r.Attempt != 0 {
		t.Fatalf("persisted record = %+v, want the retry claimed", r)
	}

	got, changed, err = second.retryAgentRun(context.Background(), stale, due)
	if err != nil || changed || got.Attempt != 0 {
		t.Fatalf("second retryAgentRun = %+v, %v, %v; want no change", got, changed, err)
	}
	h.wantPipelines(2)
}

// A retry is not dispatched when a newer record (a webhook dispatch) replaced
// the one this cycle loaded: the claim compares against the persisted record.
func TestAgentRuns_RetryNotClaimedAfterNewerDispatchPersisted(t *testing.T) {
	h, due := dueRetryHarness(t)
	h.now = due
	stale := h.record()

	newer := stale
	newer.PipelineID = 9
	newer.DispatchedAt = due.Unix() - 30
	newer.RetryAt = 0
	newer.Variables = maps.Clone(stale.Variables)
	h.putAgentRun(newer)

	got, changed, err := h.p.retryAgentRun(context.Background(), stale, due)
	if err != nil || changed || got.PipelineID != stale.PipelineID {
		t.Fatalf("retryAgentRun = %+v, %v, %v; want no change", got, changed, err)
	}
	h.wantPipelines(1)
	if r := h.record(); r.PipelineID != 9 || r.ClaimedAt != 0 {
		t.Fatalf("persisted record = %+v, want the newer dispatch untouched", r)
	}
}

// A failed claim write (poll state unavailable) dispatches nothing and does
// not fail the cycle; the retry stays due.
func TestAgentRuns_ClaimFailureDispatchesNothing(t *testing.T) {
	h, due := dueRetryHarness(t)
	h.now = due
	r := h.record()
	h.p.opts.DispatchSecret = ""
	got, changed, err := h.p.retryAgentRun(context.Background(), r, due)
	if err != nil || changed || got.Attempt != 0 {
		t.Fatalf("retryAgentRun = %+v, %v, %v; want no change", got, changed, err)
	}
	h.wantPipelines(1)
}

// An interrupted claim stands until it expires, then counts as a spent retry:
// the stage is retried again while retries remain, and the record is resolved
// with its exhausted note owed once none do.
func TestAgentRuns_InterruptedClaimRecovered(t *testing.T) {
	h, due := dueRetryHarness(t)
	claim := func(attempt int) {
		r := h.record()
		r.Attempt = attempt
		r.ClaimedAt = due.Unix()
		h.putAgentRun(r)
	}

	claim(0)
	h.run(12*time.Minute + agentRunClaimTimeout - time.Second)
	h.wantPipelines(1)
	if r := h.record(); r.ClaimedAt == 0 {
		t.Fatalf("record = %+v, want the live claim kept", r)
	}

	h.run(12*time.Minute + agentRunClaimTimeout)
	if r := h.record(); r.ClaimedAt != 0 || r.Attempt != 1 || r.RetryAt == 0 || r.Done {
		t.Fatalf("record = %+v, want 1 retry spent and the next due", r)
	}
	h.run(12*time.Minute + agentRunClaimTimeout + time.Minute)
	h.wantPipelines(2)

	// The last retry's claim is interrupted: resolved, exhausted note owed.
	h.mc.pipelineJobs[2] = nil
	h.failBeforeScript(2)
	r := h.record()
	r.Attempt, r.RetryAt, r.ClaimedAt, r.Done = 1, due.Unix(), due.Unix(), false
	h.putAgentRun(r)
	h.run(12*time.Minute + agentRunClaimTimeout + 2*time.Minute)
	if r := h.record(); !r.Done || !r.NotePending {
		t.Fatalf("record = %+v, want done with the note owed", r)
	}
	h.run(12*time.Minute + agentRunClaimTimeout + 3*time.Minute)
	h.wantPipelines(2)
	notes := h.wantNotes(2)
	if !strings.Contains(notes[1], "used up") {
		t.Fatalf("note = %q, want the exhausted note", notes[1])
	}
	if r := h.record(); !r.Done || r.ClaimedAt != 0 || r.NotePending {
		t.Fatalf("record = %+v, want done with the note delivered", r)
	}
}

// An ordinary user who copies the poller's public note marker does not
// suppress the note; the poller's own note does.
func TestAgentRuns_CopiedNoteMarkerDoesNotSuppressNote(t *testing.T) {
	h := newAgentRunHarness(t)
	h.dispatchOriginal()
	h.failBeforeScript(1)
	r := h.record()
	h.mc.mrNotes[3] = append(h.mc.mrNotes[3], Note{ID: 50, Body: agentNotStartedMarker(r), Author: UserRef{ID: 42, Username: "alice"}, CreatedAt: h.now})
	h.run(time.Minute)
	h.wantNotes(1)

	if !h.p.noteAgentNotStarted(context.Background(), r, r, []Note{{ID: 51, Body: agentNotStartedMarker(r), Author: UserRef{ID: 100}}}) {
		t.Fatal("noteAgentNotStarted = false, want the poller's own note to count")
	}
	h.wantNotes(1)
}

func TestRecoverAgentRunClaim(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	live := agentRunRecord{Stage: "fix", IID: 1, MR: true, ClaimedAt: now.Unix() - 1, RetryAt: now.Unix()}
	if got, ok := recoverAgentRunClaim(live, now); ok || got.ClaimedAt == 0 {
		t.Fatalf("live claim = %+v, %v; want unchanged", got, ok)
	}
	stale := live
	stale.ClaimedAt = now.Add(-agentRunClaimTimeout).Unix()
	got, ok := recoverAgentRunClaim(stale, now)
	if !ok || got.ClaimedAt != 0 || got.Attempt != 1 || got.RetryAt != now.Unix() || got.Done {
		t.Fatalf("stale claim = %+v, %v; want a spent retry, due again", got, ok)
	}
	stale.Attempt = maxAgentRunRetries - 1
	got, ok = recoverAgentRunClaim(stale, now)
	if !ok || !got.Done || !got.NotePending || got.ClaimedAt != 0 || got.Attempt != maxAgentRunRetries {
		t.Fatalf("stale last claim = %+v, %v; want done with the note owed", got, ok)
	}
}

// putAgentRun overwrites the persisted record for r's key, through the poll
// state's signed CAS write (the mock ignores seeding once a branch has
// commits).
func (h *agentRunHarness) putAgentRun(r agentRunRecord) {
	h.t.Helper()
	ok, err := h.p.swapAgentRun(context.Background(), r.key(), func(agentRunRecord) bool { return true }, r)
	if err != nil || !ok {
		h.t.Fatalf("putAgentRun = %v, %v", ok, err)
	}
}
