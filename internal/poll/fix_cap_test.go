package poll

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fixCommits returns n fix-agent commits followed by other commits.
func fixCommits(n int, others ...string) []Commit {
	var commits []Commit
	for range n {
		commits = append(commits, Commit{ID: "fix", AuthorName: fixAgentCommitAuthor})
	}
	for _, author := range others {
		commits = append(commits, Commit{ID: "other", AuthorName: author})
	}
	return commits
}

func TestFixBudgetFromLabels(t *testing.T) {
	tests := []struct {
		name   string
		labels []string
		want   int
	}{
		{name: "no labels", want: 0},
		{name: "unrelated labels", labels: []string{"bug", "fullsend-fix"}, want: 0},
		{name: "valid budget", labels: []string{"fullsend-fix-budget/2"}, want: 2},
		{name: "smallest wins", labels: []string{"fullsend-fix-budget/3", "fullsend-fix-budget/1"}, want: 1},
		{name: "not lower than cap", labels: []string{"fullsend-fix-budget/5", "fullsend-fix-budget/9"}, want: 0},
		{name: "zero", labels: []string{"fullsend-fix-budget/0"}, want: 0},
		{name: "leading zero", labels: []string{"fullsend-fix-budget/02"}, want: 0},
		{name: "not a number", labels: []string{"fullsend-fix-budget/x", "fullsend-fix-budget/-1", "fullsend-fix-budget/"}, want: 0},
		{name: "oversized", labels: []string{"fullsend-fix-budget/1234567890"}, want: 0},
		// ADR 0103 canonical spelling: same grammar, same gate.
		{name: "canonical valid budget", labels: []string{"fs:fix:budget/2"}, want: 2},
		{name: "canonical smallest wins", labels: []string{"fs:fix:budget/3", "fs:fix:budget/1"}, want: 1},
		{name: "canonical not lower than cap", labels: []string{"fs:fix:budget/5", "fs:fix:budget/9"}, want: 0},
		{name: "canonical zero", labels: []string{"fs:fix:budget/0"}, want: 0},
		{name: "canonical leading zero", labels: []string{"fs:fix:budget/02"}, want: 0},
		{name: "canonical not a number", labels: []string{"fs:fix:budget/x", "fs:fix:budget/-1", "fs:fix:budget/"}, want: 0},
		{name: "canonical oversized", labels: []string{"fs:fix:budget/1234567890"}, want: 0},
		{name: "smallest wins across spellings, canonical lower", labels: []string{"fullsend-fix-budget/4", "fs:fix:budget/1"}, want: 1},
		{name: "smallest wins across spellings, legacy lower", labels: []string{"fs:fix:budget/4", "fullsend-fix-budget/1"}, want: 1},
		{name: "unrelated fs namespace is not a budget", labels: []string{"fs:fix:no-fix", "fs:other:budget/1"}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fixBudgetFromLabels(tt.labels, 5); got != tt.want {
				t.Errorf("fixBudgetFromLabels(%v, 5) = %d, want %d", tt.labels, got, tt.want)
			}
		})
	}
}

func TestCountFixCommits(t *testing.T) {
	if got := countFixCommits(fixCommits(2, "alice", "fullsend-code")); got != 2 {
		t.Errorf("count = %d, want 2", got)
	}
	// run-agent-job.sh reads at most 500 commits; fix commits past them
	// are not counted there, so they are not counted here either.
	commits := append(fixCommits(0, make([]string, fixCommitScanLimit)...), fixCommits(3)...)
	if got := countFixCommits(commits); got != 0 {
		t.Errorf("count past the scan limit = %d, want 0", got)
	}
}

func TestFixBotCap(t *testing.T) {
	for _, tt := range []struct{ opt, want int }{{0, DefaultFixBotIterationCap}, {-1, 0}, {8, 8}} {
		p := newTestPoller(newMockClient(), Options{FixBotIterationCap: tt.opt})
		if got := p.fixBotCap(); got != tt.want {
			t.Errorf("fixBotCap with option %d = %d, want %d", tt.opt, got, tt.want)
		}
	}
}

// TestDispatch_FixBotIterationCap covers the pre-dispatch bot iteration
// cap: a bot-triggered fix on an MR whose fix-agent commits reach the cap
// launches no pipeline and posts one cap note; anything the job would let
// through, or that cannot be decided, still dispatches.
func TestDispatch_FixBotIterationCap(t *testing.T) {
	const pollerID = 1
	botEvent := RoutableEvent{Type: "mr_note", IID: 7, UpdatedAt: time.Now(), NoteBody: markerBody, NoteID: 70, IsBot: true}
	humanEvent := RoutableEvent{Type: "mr_note", IID: 7, UpdatedAt: time.Now(), NoteBody: "/fs-fix", NoteID: 71, NoteAuthorID: 42}

	tests := []struct {
		name         string
		event        RoutableEvent
		opts         Options
		commits      []Commit
		commitsErr   error
		notes        []Note
		notesErr     error
		postErr      error
		wantPipeline bool
		wantNotes    int
		wantNoCommit bool // the commit list is not read at all
	}{
		{name: "bot at cap skips and notes", event: botEvent, commits: fixCommits(5, "alice"), wantNotes: 1},
		{name: "bot past cap skips", event: botEvent, commits: fixCommits(11), wantNotes: 1},
		{name: "bot below cap dispatches", event: botEvent, commits: fixCommits(4, "alice"), wantPipeline: true},
		{name: "human at bot cap dispatches", event: humanEvent, commits: fixCommits(5), wantPipeline: true, wantNoCommit: true},
		{name: "commit lookup error fails open", event: botEvent, commitsErr: errors.New("boom"), wantPipeline: true},
		{name: "disabled cap dispatches", event: botEvent, opts: Options{FixBotIterationCap: -1}, commits: fixCommits(9), wantPipeline: true, wantNoCommit: true},
		{name: "custom cap", event: botEvent, opts: Options{FixBotIterationCap: 8}, commits: fixCommits(5), wantPipeline: true},
		{
			name:      "budget label lowers the cap",
			event:     func() RoutableEvent { e := botEvent; e.Labels = []string{"fullsend-fix-budget/2"}; return e }(),
			commits:   fixCommits(2),
			wantNotes: 1,
		},
		{
			name:    "existing cap note is not repeated",
			event:   botEvent,
			commits: fixCommits(5),
			notes:   []Note{{ID: 1, Body: fixCapReachedNote(5, 5), Author: UserRef{ID: pollerID}}},
		},
		{
			name:      "spoofed cap note from another author does not suppress it",
			event:     botEvent,
			commits:   fixCommits(5),
			notes:     []Note{{ID: 1, Body: fixCapReachedMarker, Author: alice}},
			wantNotes: 1,
		},
		{name: "notes lookup error skips the note", event: botEvent, commits: fixCommits(5), notesErr: errors.New("boom")},
		{name: "note post error still skips dispatch", event: botEvent, commits: fixCommits(5), postErr: errors.New("boom")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mc := newMockClient()
			mc.mrCommits = map[int][]Commit{7: tt.commits}
			mc.mrCommitsErr = map[int]error{7: tt.commitsErr}
			mc.mrNotes[7] = tt.notes
			mc.mrNoteErr[7] = tt.notesErr
			mc.postedMRNoteErr = tt.postErr
			p := newTestPoller(mc, tt.opts)
			p.botUserID = pollerID

			if err := p.dispatch(context.Background(), "owner", "repo", fixStage, tt.event, nil); err != nil {
				t.Fatalf("dispatch: %v", err)
			}
			if got := mc.pipelineCounter == 1; got != tt.wantPipeline {
				t.Errorf("pipeline created = %v (count %d), want %v", got, mc.pipelineCounter, tt.wantPipeline)
			}
			if got := len(mc.postedMRNotes[7]); got != tt.wantNotes {
				t.Fatalf("posted notes = %d (%v), want %d", got, mc.postedMRNotes[7], tt.wantNotes)
			}
			if tt.wantNotes == 1 && !strings.Contains(mc.postedMRNotes[7][0], fixCapReachedMarker) {
				t.Errorf("posted note %q lacks the cap marker", mc.postedMRNotes[7][0])
			}
			if tt.wantNoCommit && mc.mrCommitCalls != 0 {
				t.Errorf("commit list read %d time(s), want none", mc.mrCommitCalls)
			}
			if !tt.wantPipeline && len(p.dispatches) != 0 {
				t.Errorf("dispatch records = %+v, want none", p.dispatches)
			}
		})
	}
}

// TestDispatch_FixBotIterationCapAnalystWithoutBotFlag covers an Analyst
// note whose raw IsBot flag is false (the GitLab Notes API omits
// author.bot): the registered Analyst is still recognized by ID, so the cap
// applies.
func TestDispatch_FixBotIterationCapAnalystWithoutBotFlag(t *testing.T) {
	mc := newMockClient()
	mc.mrCommits = map[int][]Commit{7: fixCommits(5)}
	p := newTestPoller(mc, Options{})
	p.botUserID = distinctPoller.ID
	p.analystUserID = distinctAnalyst.ID
	event := RoutableEvent{Type: "mr_note", IID: 7, UpdatedAt: time.Now(), NoteBody: markerBody, NoteID: 70, NoteAuthorID: distinctAnalyst.ID}
	if err := p.dispatch(context.Background(), "owner", "repo", fixStage, event, nil); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if mc.pipelineCounter != 0 || len(mc.postedMRNotes[7]) != 1 {
		t.Errorf("pipelines = %d, notes = %d; want 0 and 1", mc.pipelineCounter, len(mc.postedMRNotes[7]))
	}
}

// TestDispatch_FixBotIterationCapOnlyGatesFix confirms the cap check never
// touches other stages.
func TestDispatch_FixBotIterationCapOnlyGatesFix(t *testing.T) {
	mc := newMockClient()
	mc.mrCommits = map[int][]Commit{7: fixCommits(9)}
	p := newTestPoller(mc, Options{})
	event := RoutableEvent{Type: "mr_event", Action: "synchronized", IID: 7, UpdatedAt: time.Now(), IsBot: true}
	if err := p.dispatch(context.Background(), "owner", "repo", "review", event, nil); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if mc.pipelineCounter != 1 || mc.mrCommitCalls != 0 {
		t.Errorf("pipelines = %d, commit reads = %d; want 1 and 0", mc.pipelineCounter, mc.mrCommitCalls)
	}
}

// TestRun_FixBotIterationCapRecordsEventHandled is the cron-poll path: a
// capped changes-requested marker creates no fix pipeline, posts one cap
// note, and is recorded as handled, so the next cycle neither replays it
// nor repeats the note.
func TestRun_FixBotIterationCapRecordsEventHandled(t *testing.T) {
	// The second case is the real Notes API shape: no author.bot flag, so
	// the Analyst is recognized by ID only.
	unflagged := distinctAnalyst
	unflagged.Bot = false
	for name, author := range map[string]UserRef{"analyst flagged bot": distinctAnalyst, "analyst without bot flag": unflagged} {
		t.Run(name, func(t *testing.T) { testRunFixBotIterationCap(t, author) })
	}
}

func testRunFixBotIterationCap(t *testing.T, analyst UserRef) {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	mc := newMockClient()
	mc.setPollState(persistedPollState{LastPollAtFull: now.Add(-20 * time.Minute).Format(time.RFC3339)})
	mc.projectPaths[7] = "group/project"
	// fullsend-fix is the bot-fix opt-in label: without it the #7421 gate
	// stops the Analyst marker before the cap is consulted, so the MR opts
	// in to keep this test about the cap. The MR author (alice) is a
	// Developer so the gate's access half passes too.
	mc.memberLevel[alice.ID] = 30
	mc.mrs = []MergeRequest{{
		IID: 3, State: "opened", Labels: []string{"bug", "fullsend-fix"},
		SourceProjectID: 7, TargetProjectID: 7,
		SourceBranch: "feat", TargetBranch: "main",
		Author:    alice,
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now,
	}}
	mc.mrNotes[3] = []Note{{ID: 31, Body: markerBody, Author: analyst, CreatedAt: now}}
	mc.mrCommits = map[int][]Commit{3: fixCommits(5)}

	opts := withTestSecret(Options{Mode: "events", BotUserID: distinctPoller.ID, AnalystUserID: distinctAnalyst.ID})
	for cycle := 1; cycle <= 2; cycle++ {
		if err := New(mc, fixRouter(), "group/project", opts).Run(context.Background()); err != nil {
			t.Fatalf("cycle %d Run: %v", cycle, err)
		}
		if calls := fixStageCalls(mc); len(calls) != 0 {
			t.Fatalf("cycle %d: fix dispatches = %d, want 0", cycle, len(calls))
		}
		if got := len(mc.postedMRNotes[3]); got != 1 {
			t.Fatalf("cycle %d: posted notes = %d (%v), want 1", cycle, got, mc.postedMRNotes[3])
		}
	}
}

// TestRunWebhook_FixBotIterationCapSkipsDispatch is the webhook dispatcher
// path through the same gate.
func TestRunWebhook_FixBotIterationCapSkipsDispatch(t *testing.T) {
	unflagged := distinctAnalyst
	unflagged.Bot = false
	for name, author := range map[string]UserRef{"analyst flagged bot": distinctAnalyst, "analyst without bot flag": unflagged} {
		t.Run(name, func(t *testing.T) { testRunWebhookFixBotIterationCap(t, author) })
	}
}

func testRunWebhookFixBotIterationCap(t *testing.T, analyst UserRef) {
	t.Helper()
	mc := newMockClient()
	// The fullsend-fix opt-in label lets the Analyst marker through the
	// #7421 gate so this test still reaches the cap check, and the MR
	// author (alice) is a Developer so the access half passes too.
	mr := sameProjectMR(3, "opened")
	mr.Labels = append(mr.Labels, "fullsend-fix")
	mc.mr[3] = mr
	mc.projectPaths[7] = "group/project"
	mc.memberLevel[alice.ID] = 30
	mc.mrNotes[3] = []Note{{ID: 21, Body: markerBody, Author: analyst, CreatedAt: recent}}
	mc.mrCommits = map[int][]Commit{3: fixCommits(5)}

	p := New(mc, fixRouter(), "group/project", Options{
		BotUserID:      distinctPoller.ID,
		AnalystUserID:  distinctAnalyst.ID,
		GitLabURL:      "https://gitlab.example.com",
		PipelineRef:    "main",
		DispatchSecret: testDispatchSecret,
	})
	p.now = func() time.Time { return webhookTestNow }
	if err := p.RunWebhook(context.Background(), notePayload(t, "MergeRequest", distinctAnalyst.ID, 21, 3)); err != nil {
		t.Fatalf("RunWebhook: %v", err)
	}
	if calls := fixStageCalls(mc); len(calls) != 0 {
		t.Fatalf("fix dispatches = %d, want 0", len(calls))
	}
	if got := len(mc.postedMRNotes[3]); got != 1 {
		t.Fatalf("posted notes = %d (%v), want 1", got, mc.postedMRNotes[3])
	}
}
