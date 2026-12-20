package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// syncBuf is a bytes.Buffer safe to read while the watchdog goroutine writes.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func countLines(s, substr string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

// The watchdog's own timer tests below run in a synctest bubble: the clock
// is fake, so a sleep takes no real time and ends exactly on its deadline,
// and a loaded machine cannot stretch one past a threshold the test sits
// under. synctest.Wait lets the poll goroutine finish the tick it is on
// before the test looks at what it did.

// TestStallWatchdog_EventsKeepItQuiet: a stream that keeps producing events is
// never killed, however long the run lasts.
func TestStallWatchdog_EventsKeepItQuiet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var kills atomic.Int32
		w := startStallWatchdogTo(io.Discard, 150*time.Millisecond, ui.New(io.Discard), func() { kills.Add(1) })
		require.NotNil(t, w)
		defer w.stop()

		// Three times the timeout, with an event well inside every window.
		deadline := time.Now().Add(450 * time.Millisecond)
		for time.Now().Before(deadline) {
			w.note()
			time.Sleep(15 * time.Millisecond)
		}
		synctest.Wait()

		assert.Zero(t, kills.Load(), "a stream that keeps emitting events must not be killed")
		assert.NoError(t, w.stalledErr(context.Background()))
	})
}

// TestStallWatchdog_SilenceKills: past the threshold the sandbox command is
// killed and the run fails with the distinct sentinel, not a generic error.
func TestStallWatchdog_SilenceKills(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 100 * time.Millisecond
		var kills atomic.Int32
		w := startStallWatchdogTo(io.Discard, timeout, ui.New(io.Discard), func() { kills.Add(1) })
		require.NotNil(t, w)
		defer w.stop()

		// The kill lands within one poll interval of the threshold.
		time.Sleep(timeout + StallDetectionLatency(timeout))
		synctest.Wait()
		require.Equal(t, int32(1), kills.Load(), "watchdog did not invoke the kill path after the stall timeout")

		err := w.stalledErr(context.Background())
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrStalled)
		assert.Contains(t, err.Error(), "no runtime events for 100ms")

		// The kill fires once, and stop() after the fact keeps the verdict.
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, int32(1), kills.Load(), "the watchdog must kill once, then stand down")
		w.stop()
		assert.ErrorIs(t, w.stalledErr(context.Background()), ErrStalled)
	})
}

// TestStallWatchdog_ZeroDisables: FULLSEND_STALL_TIMEOUT=0 means no watchdog,
// and every method stays safe on the nil that represents it.
func TestStallWatchdog_ZeroDisables(t *testing.T) {
	var kills atomic.Int32
	w := startStallWatchdogTo(io.Discard, 0, ui.New(io.Discard), func() { kills.Add(1) })
	require.Nil(t, w, "a zero timeout must disable the watchdog")

	w.note()
	w.stop()
	assert.NoError(t, w.stalledErr(context.Background()))

	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, kills.Load())
}

// TestStallWatchdog_WarnsOncePerStallEpisode: half a timeout of silence warns
// exactly once — not once per poll — and an event rearms the warning.
func TestStallWatchdog_WarnsOncePerStallEpisode(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")

	synctest.Test(t, func(t *testing.T) {
		var kills atomic.Int32
		annotations := &syncBuf{}
		w := startStallWatchdogTo(annotations, 500*time.Millisecond, ui.New(io.Discard), func() { kills.Add(1) })
		require.NotNil(t, w)
		defer w.stop()

		// Past the half-threshold (250ms), still short of the kill (500ms). The
		// poll runs every 25ms, so a per-poll warning would print several.
		time.Sleep(350 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, 1, countLines(annotations.String(), "::warning::"),
			"expected exactly one warning per stall episode, got: %q", annotations.String())
		assert.Contains(t, annotations.String(), "::warning::no agent events for 250ms")

		// An event ends the episode; the next silence warns again.
		w.note()
		time.Sleep(350 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, 2, countLines(annotations.String(), "::warning::"),
			"an event should rearm the warning for the next stall episode")
		assert.Zero(t, kills.Load(), "warning at half the threshold must not kill the run")
	})
}

// TestStallWatchdog_NoWarningAfterStop: once stop() returns, a queued tick
// must not emit a stall warning — the select can still draw ticker.C after
// stopped closes, and a completed run warning about inactivity is misleading.
func TestStallWatchdog_NoWarningAfterStop(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")

	synctest.Test(t, func(t *testing.T) {
		annotations := &syncBuf{}
		w := startStallWatchdogTo(annotations, 200*time.Millisecond, ui.New(io.Discard), func() {})
		require.NotNil(t, w)

		// Deep in the warn window (past 100ms, short of the 200ms kill), so ticks
		// queued around stop() would warn if the disarm didn't suppress them.
		time.Sleep(140 * time.Millisecond)
		synctest.Wait()
		w.stop()
		before := countLines(annotations.String(), "::warning::")
		require.Equal(t, 1, before, "the half-timeout warning must have fired before stop()")

		// Several more poll intervals: any warning emitted now is the race.
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, before, countLines(annotations.String(), "::warning::"),
			"a stopped watchdog must not emit new warnings, got: %q", annotations.String())

		// The queued tick itself, for an episode that has not warned yet:
		// drawn after stop(), it must find the watchdog disarmed.
		w.note()
		w.warnIfStillSilent(w.lastEvent.Load())
		assert.Equal(t, before, countLines(annotations.String(), "::warning::"),
			"a tick drawn after stop() must not warn, got: %q", annotations.String())
	})
}

// TestStallWatchdog_LateEventSuppressesWarning: note() is not serialized with
// the tick, so an event can land after the tick computed its silence but
// before the warning is emitted. The lastEvent re-check under mu must
// suppress that warning — a stall notice right after activity resumed is
// misleading. Driven through warnIfStillSilent directly because the race
// window in watch() cannot be hit deterministically.
func TestStallWatchdog_LateEventSuppressesWarning(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")

	annotations := &syncBuf{}
	// An hour-long timeout: the poll ticker contributes nothing during the
	// test, so the warn path is driven only by the direct calls below.
	w := startStallWatchdogTo(annotations, time.Hour, ui.New(io.Discard), func() {})
	require.NotNil(t, w)
	defer w.stop()

	// The tick read lastEvent == 0, then an event arrived before the warning
	// was emitted: the stale episode must stay silent.
	time.Sleep(2 * time.Millisecond) // note() must store a value distinct from 0
	w.note()
	w.warnIfStillSilent(0)
	assert.Empty(t, annotations.String(),
		"an event arriving after the silence calculation must suppress the warning")

	// The same call with the current lastEvent emits, proving the lastEvent
	// guard — not some other condition — is what suppressed it above.
	w.warnIfStillSilent(w.lastEvent.Load())
	assert.Equal(t, 1, countLines(annotations.String(), "::warning::"))
}

// TestStallWatchdog_LateEventSuppressesTheKill: the kill-path twin of the
// test above. An event that lands after the tick computed a full timeout of
// silence, but before the kill, ends the episode: the run is not killed and
// the watchdog keeps watching. Driven through fireIfStillSilent directly, on
// a watchdog with no poll goroutine, for the same reason.
func TestStallWatchdog_LateEventSuppressesTheKill(t *testing.T) {
	kills := 0
	w := &stallWatchdog{
		timeout: time.Hour,
		kill:    func() { kills++ },
		start:   time.Now(),
		stopped: make(chan struct{}),
		killed:  make(chan struct{}),
	}

	// The tick read lastEvent == 0, then an event arrived before the kill.
	time.Sleep(2 * time.Millisecond) // note() must store a value distinct from 0
	w.note()
	assert.False(t, w.fireIfStillSilent(0), "the watchdog must keep watching after a late event")
	assert.Zero(t, kills, "an event arriving after the silence calculation must suppress the kill")
	assert.NoError(t, w.stalledErr(context.Background()))

	// The same call with the current lastEvent kills, proving the lastEvent
	// guard is what suppressed it above.
	assert.True(t, w.fireIfStillSilent(w.lastEvent.Load()))
	assert.Equal(t, 1, kills)
	assert.ErrorIs(t, w.stalledErr(context.Background()), ErrStalled)
}

// TestParsePiStream_DiscardedLinesResetTheSilenceClock: pi lines with no
// AgentEvent mapping — tool_execution_update streams continuously while a
// tool runs — must still count as liveness, so an actively streaming tool is
// never killed as stalled. Garbage and blank lines must not count.
func TestParsePiStream_DiscardedLinesResetTheSilenceClock(t *testing.T) {
	w := startStallWatchdogTo(io.Discard, time.Hour, ui.New(io.Discard), func() {})
	require.NotNil(t, w)
	defer w.stop()

	var events []AgentEvent
	lines := 0
	onLine := func() { lines++; w.note() }

	time.Sleep(2 * time.Millisecond)
	input := `{"type":"tool_execution_update","toolCallId":"t1"}` + "\n" +
		`{"type":"turn_start"}` + "\n" +
		"not json\n" +
		"\n"
	_, err := parsePiStreamLines(strings.NewReader(input),
		func(e AgentEvent) { events = append(events, e) }, onLine)
	require.NoError(t, err)

	assert.Equal(t, 2, lines, "each well-formed line is liveness; garbage and blanks are not")
	assert.Positive(t, w.lastEvent.Load(),
		"a discarded lifecycle line must reset the watchdog's silence clock")
	// The lifecycle lines themselves emit nothing; the only event is the
	// EOF fallback result for the truncated stream.
	require.Len(t, events, 1)
	assert.IsType(t, ResultEvent{}, events[0])
}

// TestParseClaudeStream_ToolResultLinesResetTheSilenceClock: Claude Code
// `user` tool_result lines are stream activity and must feed the watchdog
// through the line hook, whatever AgentEvent they also map to.
func TestParseClaudeStream_ToolResultLinesResetTheSilenceClock(t *testing.T) {
	w := startStallWatchdogTo(io.Discard, time.Hour, ui.New(io.Discard), func() {})
	require.NotNil(t, w)
	defer w.stop()

	var events []AgentEvent
	lines := 0
	onLine := func() { lines++; w.note() }

	time.Sleep(2 * time.Millisecond)
	input := `{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]}}` + "\n"
	err := parseClaudeStreamLines(strings.NewReader(input),
		func(e AgentEvent) { events = append(events, e) }, onLine)
	require.NoError(t, err)

	assert.Equal(t, 1, lines)
	require.Len(t, events, 1)
	assert.IsType(t, ToolResultEvent{}, events[0])
	assert.Positive(t, w.lastEvent.Load(),
		"a tool_result line must reset the watchdog's silence clock")
}

// TestParsePiStream_OversizedLinesResetTheSilenceClock: a line exceeding
// streamBufSize is consumed without semantic parsing, but a runtime writing
// megabytes is alive — the drained line must still feed the watchdog.
func TestParsePiStream_OversizedLinesResetTheSilenceClock(t *testing.T) {
	w := startStallWatchdogTo(io.Discard, time.Hour, ui.New(io.Discard), func() {})
	require.NotNil(t, w)
	defer w.stop()

	var events []AgentEvent
	lines := 0
	onLine := func() { lines++; w.note() }

	time.Sleep(2 * time.Millisecond)
	input := `{"type":"big","pad":"` + strings.Repeat("a", streamBufSize+1) + `"}` + "\n"
	_, err := parsePiStreamLines(strings.NewReader(input),
		func(e AgentEvent) { events = append(events, e) }, onLine)
	require.NoError(t, err)

	assert.Equal(t, 1, lines, "a fully consumed oversized line must count as liveness")
	assert.Positive(t, w.lastEvent.Load(),
		"an oversized line must reset the watchdog's silence clock")
	// Semantic parsing still skips it; the only event is the EOF fallback
	// result for the truncated stream.
	require.Len(t, events, 1)
	assert.IsType(t, ResultEvent{}, events[0])
}

// TestParseClaudeStream_OversizedLinesResetTheSilenceClock: the Claude parser
// twin of the pi oversized-line liveness test.
func TestParseClaudeStream_OversizedLinesResetTheSilenceClock(t *testing.T) {
	w := startStallWatchdogTo(io.Discard, time.Hour, ui.New(io.Discard), func() {})
	require.NotNil(t, w)
	defer w.stop()

	var events []AgentEvent
	lines := 0
	onLine := func() { lines++; w.note() }

	time.Sleep(2 * time.Millisecond)
	input := `{"type":"big","pad":"` + strings.Repeat("a", streamBufSize+1) + `"}` + "\n"
	err := parseClaudeStreamLines(strings.NewReader(input),
		func(e AgentEvent) { events = append(events, e) }, onLine)
	require.NoError(t, err)

	assert.Equal(t, 1, lines, "a fully consumed oversized line must count as liveness")
	assert.Positive(t, w.lastEvent.Load(),
		"an oversized line must reset the watchdog's silence clock")
	assert.Empty(t, events, "oversized lines stay excluded from semantic parsing")
}

// TestStallWatchdog_NoAnnotationsOutsideCI keeps the workflow-command syntax
// out of local terminals, as the event renderer does.
func TestStallWatchdog_NoAnnotationsOutsideCI(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "")

	synctest.Test(t, func(t *testing.T) {
		const timeout = 100 * time.Millisecond
		annotations := &syncBuf{}
		console := &syncBuf{}
		w := startStallWatchdogTo(annotations, timeout, ui.New(console), func() {})
		require.NotNil(t, w)
		defer w.stop()

		// Past the half-threshold by one poll interval, short of the kill.
		time.Sleep(timeout/2 + StallDetectionLatency(timeout))
		synctest.Wait()
		assert.Contains(t, console.String(), "no agent events for 50ms",
			"the warning must still reach the printer outside CI")
		assert.Empty(t, annotations.String(), "no workflow annotations outside CI")
	})
}

// TestRuntimeRun_DoesNotRebindTheCallerContext guards the regression that
// reported every successful run as "cancelled": a body-scope
// `ctx, cancel := context.WithCancel(ctx)` rebinds the ctx an earlier-
// registered defer closed over, and defers run LIFO, so the cancel fires
// first and the status notifier reads ctx.Err() != nil. The stall watchdog
// must therefore kill through the cancel ExecStreamReader already returns —
// a context derived inside the sandbox package, owned by nobody else —
// rather than deriving anything from the caller's ctx.
//
// It reads the source because the failure is invisible at the package
// boundary: the run still works, only the reported status is wrong.
func TestRuntimeRun_DoesNotRebindTheCallerContext(t *testing.T) {
	// Body-scope (one-tab) rebinding of the ctx parameter. A derived context
	// on a NEW variable name is fine; only rebinding `ctx` is the hazard.
	rebind := regexp.MustCompile(`(?m)^\tctx(, [A-Za-z_][A-Za-z0-9_]*)? :?= context\.`)

	for _, file := range streamingRuntimeFiles(t) {
		src, err := os.ReadFile(file)
		require.NoError(t, err)

		assert.NotRegexp(t, rebind, string(src),
			"%s rebinds the caller's ctx at function-body scope; the watchdog must reuse the ExecStreamReader cancel instead", file)
		assert.Contains(t, string(src), "stallKill(sandbox.Exec, params.SandboxName, os.Stderr, cancel)",
			"%s must arm the watchdog on the sandbox command's own cancel, not on a context it derives", file)
	}
}

// streamingRuntimeFiles returns the runtime sources that drain a stream
// through sandbox.ExecStreamReader — the ones the watchdog applies to. It is
// derived from the call sites rather than listed, so a fourth streaming
// runtime cannot be added without the watchdog: that omission is exactly how
// codex shipped unguarded while claude and pi were covered.
func streamingRuntimeFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	var files []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, readErr := os.ReadFile(name)
		require.NoError(t, readErr)
		if strings.Contains(string(src), "sandbox.ExecStreamReader(") {
			files = append(files, name)
		}
	}
	require.ElementsMatch(t, []string{"claude.go", "pi_run.go", "codex_run.go", "opencode_run.go"}, files)
	return files
}

// TestStreamingRuntimesArmTheWatchdog is a source-shape guard, not a
// behavioural test: it pins the call-site substrings rather than
// exercising them, so renaming a helper or splitting one of these calls
// across lines fails it, and the assertion message names what to restore.
//
// It earns that cost by covering every streaming runtime at once. What the
// watchdog does end to end is proved behaviourally through the real Run
// path by TestClaudeRuntime_Run_StallSweepsTheSandboxOnce; this test is
// what says pi, codex and opencode still share that path — the omission that let
// codex ship unguarded while claude and pi were covered.
func TestStreamingRuntimesArmTheWatchdog(t *testing.T) {
	for _, file := range streamingRuntimeFiles(t) {
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		s := string(src)
		assert.Contains(t, s, "startStallWatchdog(params.StallTimeout, printer,", "%s must arm the watchdog", file)
		assert.Contains(t, s, ", stall.note)", "%s must feed the watchdog per stream line", file)
		assert.Contains(t, s, "stall.stalledErr(ctx)", "%s must report ErrStalled ahead of the Wait error", file)
	}
}

// TestStallWatchdog_StalledErrWaitsForTheSweep: the sweep's TERM ends the
// agent and the stream reaches EOF while the KILL pass can still be running,
// so a Run that returned ErrStalled at once would report before the sweep's
// own line ("Terminated N ..." or the could-not-terminate warning) and before
// the sandbox is final. stalledErr must wait for the kill to return.
func TestStallWatchdog_StalledErrWaitsForTheSweep(t *testing.T) {
	t.Parallel()

	sweeping := make(chan struct{})
	execFn := func(string, string, time.Duration) (string, string, int, error) {
		close(sweeping)
		time.Sleep(300 * time.Millisecond) // a slow KILL pass or gateway
		return "stray processes killed: 1\n", "", 0, nil
	}
	var out syncBuf
	w := startStallWatchdogTo(io.Discard, 50*time.Millisecond, ui.New(io.Discard),
		stallKill(execFn, "sb", &out, func() {}))
	require.NotNil(t, w)
	defer w.stop()

	<-sweeping
	require.Equal(t, int32(watchdogFired), w.state.Load())
	require.ErrorIs(t, w.stalledErr(context.Background()), ErrStalled)
	assert.Contains(t, out.String(), "Terminated 1 stray process(es) left running by the stalled iteration",
		"ErrStalled must not be reported before the sweep has finished and said so")
}

// TestStallWatchdog_StalledErrStopsWaitingOnCancel: a cancelled run is torn
// down without extraction, so stalledErr must not hold it for up to
// stallKillWait on a sweep that has not returned. On the fake clock any wait
// on the timer would show as elapsed time.
func TestStallWatchdog_StalledErrStopsWaitingOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 100 * time.Millisecond
		release := make(chan struct{})
		w := startStallWatchdogTo(io.Discard, timeout, ui.New(io.Discard), func() { <-release })
		require.NotNil(t, w)
		defer w.stop()

		time.Sleep(timeout + StallDetectionLatency(timeout))
		synctest.Wait()
		require.Equal(t, int32(watchdogFired), w.state.Load(), "the kill must be running")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		assert.ErrorIs(t, w.stalledErr(ctx), ErrStalled, "a cancelled run still reports the stall")
		assert.Zero(t, time.Since(start), "stalledErr must not wait for the kill once ctx is done")
		close(release)
	})
}

// TestStallKillWait_OutlastsTheSweepExec: the sweep exec can run for its own
// timeout plus the slack sandbox.ExecContext gives the local client. A wait
// shorter than that lets stalledErr return while the sweep is still running.
func TestStallKillWait_OutlastsTheSweepExec(t *testing.T) {
	t.Parallel()

	assert.Greater(t, stallKillWait, killStrayProcessesTimeout+sandbox.ExecDeadlineSlack)
}

// TestStallKill_TerminatesTheAgentThenReleasesTheClient: cancelling the exec
// only SIGKILLs the local openshell client, so the kill must sweep the
// sandbox first — otherwise the agent keeps writing the workspace and
// spending tokens until teardown, and indefinitely under --keep-sandbox.
func TestStallKill_TerminatesTheAgentThenReleasesTheClient(t *testing.T) {
	t.Parallel()

	var order []string
	var sandboxName string
	execFn := func(name, cmd string, _ time.Duration) (string, string, int, error) {
		sandboxName = name
		assert.Equal(t, killStrayProcessesScript(), cmd)
		order = append(order, "sweep")
		return "stray processes killed: 2\n", "", 0, nil
	}
	var out bytes.Buffer

	stallKill(execFn, "sb-1", &out, func() { order = append(order, "cancel") })()

	assert.Equal(t, []string{"sweep", "cancel"}, order,
		"the in-sandbox agent must be killed before the client is released")
	assert.Equal(t, "sb-1", sandboxName)
	assert.Contains(t, out.String(), "Terminated 2 stray process(es) left running by the stalled iteration")
}

// TestStallKill_ReleasesTheClientWhenTheSweepFails: a broken exec channel
// must not strand the run — the client cancel still has to happen, with the
// sweep failure reported rather than swallowed.
func TestStallKill_ReleasesTheClientWhenTheSweepFails(t *testing.T) {
	t.Parallel()

	cancelled := false
	execFn := func(string, string, time.Duration) (string, string, int, error) {
		return "", "", 0, errors.New("gateway unreachable")
	}
	var out bytes.Buffer

	stallKill(execFn, "sb-2", &out, func() { cancelled = true })()

	assert.True(t, cancelled, "cancel must run even when the sandbox sweep fails")
	assert.Contains(t, out.String(), "could not terminate stray sandbox processes from the stalled iteration")
	assert.Contains(t, out.String(), "gateway unreachable")
}

// TestStallKill_SanitizesTheSweepError: the sweep's stderr is written inside
// the sandbox, so the warning that quotes it must not let it forge a
// workflow command, start a log line of its own or colour the terminal.
// sanitizeOutput flattens those. It does not redact paths or secrets, so
// the test asserts neither.
func TestStallKill_SanitizesTheSweepError(t *testing.T) {
	t.Parallel()

	execFn := func(string, string, time.Duration) (string, string, int, error) {
		return "", "boom\n::error::forged\x1b[31m red", 1, nil
	}
	var out bytes.Buffer

	stallKill(execFn, "sb-4", &out, func() {})()

	got := out.String()
	assert.Contains(t, got, "could not terminate stray sandbox processes from the stalled iteration")
	assert.Contains(t, got, "forged", "the sweep's own message must still be reported")
	assert.NotContains(t, got, "::", "a workflow command marker must be broken up")
	assert.NotContains(t, got, "\x1b", "an escape sequence must be removed")
	assert.Equal(t, 1, strings.Count(got, "\n"), "the warning must stay on one line")
}

// TestStallKill_QuietWhenNothingWasRunning: a sweep that signalled nothing
// says nothing, so the stall verdict is not diluted by a "killed 0" line.
func TestStallKill_QuietWhenNothingWasRunning(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	stallKill(recordingExec(new([]string), "stray processes killed: 0\n", "", 0, nil), "sb-3", &out, func() {})()

	assert.Empty(t, out.String())
}

// TestClaudeRuntime_Run_StallSweepsTheSandboxOnce drives the real Run path —
// ExecStreamReader, the line hook, the watchdog goroutine, stallKill and the
// stalledErr verdict — against a fake openshell on PATH, the same stub shape
// claude_test.go already uses. The unit tests above cover each piece in
// isolation; this is the one that proves they compose: a stream that goes
// quiet ends with the sandbox swept exactly once and ErrStalled returned,
// not with a plain non-zero exit.
//
// The fake answers both exec channels. The agent channel writes one
// well-formed line (liveness, so the clock starts from a real event) and then
// goes silent under `exec sleep`, which puts the pid ExecStreamReader's
// cancel actually kills on the far end of the pipe; the sweep channel is
// recognised by the snippet's own output marker and logs each call.
func TestClaudeRuntime_Run_StallSweepsTheSandboxOnce(t *testing.T) {
	binDir := t.TempDir()
	sweepLog := filepath.Join(binDir, "sweeps.log")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do last=\"$a\"; done\n" +
		"case \"$last\" in\n" +
		"  *'stray processes killed'*)\n" +
		"    echo sweep >> " + sweepLog + "\n" +
		"    echo 'stray processes killed: 1'\n" +
		"    exit 0 ;;\n" +
		"esac\n" +
		"printf '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"s\"}\\n'\n" +
		"exec sleep 60\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var metrics RunMetrics
	_, err := ClaudeRuntime{}.Run(context.Background(), RunParams{
		SandboxName:   "sb-stall",
		AgentBaseName: "test-agent",
		RepoDir:       "/sandbox/workspace/repo",
		Timeout:       60 * time.Second,
		StallTimeout:  300 * time.Millisecond,
	}, ui.New(io.Discard), time.Now(), &metrics)

	require.ErrorIs(t, err, ErrStalled, "a stream that goes silent must fail as stalled, not as a plain exit")

	logged, readErr := os.ReadFile(sweepLog)
	require.NoError(t, readErr, "the stall kill must have swept the sandbox")
	assert.Equal(t, 1, countLines(string(logged), "sweep"), "the sandbox must be swept exactly once")
}

// slowStartStallTimeout is the stall timeout of the real-time tests whose fake
// must write a line before the watchdog fires: the watchdog arms when the
// fake starts, and a loaded machine can take seconds to start it. At 2s one
// run in five failed under load.
const slowStartStallTimeout = 5 * time.Second

// TestClaudeRuntime_Run_SilenceAfterTheResultIsNotAStall: after its turn
// Claude Code keeps a `claude -p` run open, writing nothing, while a
// background command the conversation started is still running. The same
// fake as above writes a result line and then stays silent for longer than
// the stall timeout before exiting 0: the run must end as the success it
// reported, with no sweep, not be killed as stalled. The timeout is seconds,
// not the 300ms of the test above, because here a fake that is slow to start
// on a loaded machine would be killed before its first line.
func TestClaudeRuntime_Run_SilenceAfterTheResultIsNotAStall(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out a real stall timeout (slowStartStallTimeout)")
	}
	binDir := t.TempDir()
	sweepLog := filepath.Join(binDir, "sweeps.log")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do last=\"$a\"; done\n" +
		"case \"$last\" in\n" +
		"  *'stray processes killed'*)\n" +
		"    echo sweep >> " + sweepLog + "\n" +
		"    echo 'stray processes killed: 1'\n" +
		"    exit 0 ;;\n" +
		"esac\n" +
		"printf '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"s\"}\\n'\n" +
		"printf '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"result\":\"done\"}\\n'\n" +
		fmt.Sprintf("sleep %d\n", int((slowStartStallTimeout+time.Second).Seconds()))
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var metrics RunMetrics
	exit, err := ClaudeRuntime{}.Run(context.Background(), RunParams{
		SandboxName:   "sb-bg-wait",
		AgentBaseName: "test-agent",
		RepoDir:       "/sandbox/workspace/repo",
		Timeout:       60 * time.Second,
		StallTimeout:  slowStartStallTimeout,
	}, ui.New(io.Discard), time.Now(), &metrics)

	require.NoError(t, err, "silence after the result is the background wait, not a stall")
	assert.Equal(t, 0, exit)
	assert.Equal(t, 1, metrics.NumTurns, "the result must have been read")
	assert.NoFileExists(t, sweepLog, "the watchdog must not sweep a run that already reported its result")
}

// TestClaudeRuntime_Run_FallbackAttemptHasItsOwnWatchdog is the Claude twin
// of TestPiRuntimeRun_StalledFallbackAttemptRecordsItsModel. The watchdog
// arms per attempt, and an attempt's result line stops it for good. The
// primary here is not served, so its result stops its watchdog; the
// fallback then writes one line and goes silent. With one watchdog armed in
// Run for all attempts, the fallback would run unwatched until the run
// timeout. The stall timeout is seconds so that a fake that is slow to
// start on a loaded machine is not killed before the primary has answered.
func TestClaudeRuntime_Run_FallbackAttemptHasItsOwnWatchdog(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out a real stall timeout (slowStartStallTimeout)")
	}
	binDir := t.TempDir()
	sweepLog := filepath.Join(binDir, "sweeps.log")
	notServed := filepath.Join(binDir, "not-served.ndjson")
	require.NoError(t, os.WriteFile(notServed, []byte(fmt.Sprintf(claudeModelNotAvailableStream, "claude-opus-5-5")), 0o644))
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *'stray processes killed'*)\n" +
		"    echo sweep >> " + sweepLog + "\n" +
		"    echo 'stray processes killed: 1'\n" +
		"    exit 0 ;;\n" +
		"  *\"--model 'claude-opus-5-5'\"*) cat " + notServed + "; exit 1 ;;\n" +
		"  *\"--model 'claude-opus-4-6'\"*)\n" +
		"    printf '{\"type\":\"system\",\"subtype\":\"init\",\"model\":\"claude-opus-4-6\",\"session_id\":\"s\"}\\n'\n" +
		"    exec sleep 60 ;;\n" +
		"esac\n" +
		"exit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "openshell"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var metrics RunMetrics
	_, err := ClaudeRuntime{}.Run(context.Background(), RunParams{
		SandboxName:   "sb-fallback-stall",
		AgentBaseName: "test-agent",
		RepoDir:       "/sandbox/workspace/repo",
		Model:         "opus",
		Timeout:       20 * time.Second,
		StallTimeout:  slowStartStallTimeout,
		OnEvent:       func(AgentEvent) {},
	}, ui.New(io.Discard), time.Now(), &metrics)

	require.ErrorIs(t, err, ErrStalled, "the fallback attempt's silent stream must fail as stalled")
	assert.Equal(t, []string{"claude-opus-5-5"}, metrics.FallbackFrom, "the run left the primary before it stalled")
	assert.Equal(t, "claude-opus-4-6", metrics.Model, "the stalled attempt's model is the run's model")

	logged, readErr := os.ReadFile(sweepLog)
	require.NoError(t, readErr, "the stall kill must have swept the sandbox")
	assert.Equal(t, 1, countLines(string(logged), "sweep"), "the sandbox must be swept exactly once")
}

// TestParseCodexStream_ProgressLinesResetTheSilenceClock: codex item.started
// and item.updated lines map to no AgentEvent, but they are well-formed
// stream lines, so they must feed the watchdog — the same rule as pi and
// Claude, that any stream activity is liveness. (Neither streams a command's
// output: item.updated carries a plan update, a todo_list item, and codex
// writes nothing between a command's item.started and item.completed. Its
// polls of a running command are invisible too, so a codex command is one
// silent stretch and one longer than the stall timeout is killed. The
// runner's codex floor keeps that timeout above one poll — see
// parseCodexStreamLines.)
func TestParseCodexStream_ProgressLinesResetTheSilenceClock(t *testing.T) {
	w := startStallWatchdogTo(io.Discard, time.Hour, ui.New(io.Discard), func() {})
	require.NotNil(t, w)
	defer w.stop()

	var events []AgentEvent
	lines := 0
	onLine := func() { lines++; w.note() }

	time.Sleep(2 * time.Millisecond)
	input := `{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"make test","status":"in_progress"}}` + "\n" +
		`{"type":"item.updated","item":{"id":"item_2","type":"todo_list","items":[{"text":"run tests","completed":false}]}}` + "\n" +
		"not json\n" +
		"\n"
	_, err := parseCodexStreamLines(strings.NewReader(input),
		func(e AgentEvent) { events = append(events, e) }, onLine)
	require.NoError(t, err)

	assert.Equal(t, 2, lines, "each well-formed line is liveness; garbage and blanks are not")
	assert.Positive(t, w.lastEvent.Load(),
		"a progress line must reset the watchdog's silence clock")
	// The progress lines emit nothing; the only event is the terminal
	// ResultEvent for a stream that carried no turn outcome.
	require.Len(t, events, 1)
	assert.IsType(t, ResultEvent{}, events[0])
}

// TestParseCodexStream_OversizedLinesResetTheSilenceClock: the codex twin of
// the pi and Claude oversized-line liveness tests.
func TestParseCodexStream_OversizedLinesResetTheSilenceClock(t *testing.T) {
	w := startStallWatchdogTo(io.Discard, time.Hour, ui.New(io.Discard), func() {})
	require.NotNil(t, w)
	defer w.stop()

	lines := 0
	time.Sleep(2 * time.Millisecond)
	input := `{"type":"big","pad":"` + strings.Repeat("a", streamBufSize+1) + `"}` + "\n"
	_, err := parseCodexStreamLines(strings.NewReader(input), func(AgentEvent) {},
		func() { lines++; w.note() })
	require.NoError(t, err)

	assert.Equal(t, 1, lines, "a fully consumed oversized line must count as liveness")
	assert.Positive(t, w.lastEvent.Load(),
		"an oversized line must reset the watchdog's silence clock")
}

// TestStallDetectionLatency_IsThePollInterval: the runner sizes its
// arm/disarm decision on this, so it must be the interval watch() actually
// ticks at — a fraction of the timeout, capped at 30s and floored at 1ms.
func TestStallDetectionLatency_IsThePollInterval(t *testing.T) {
	t.Parallel()

	assert.Equal(t, stallMaxPoll, StallDetectionLatency(15*time.Minute), "long timeouts are capped")
	assert.Equal(t, 15*time.Second, StallDetectionLatency(5*time.Minute), "below the cap it is timeout/20")
	assert.Equal(t, stallMinPoll, StallDetectionLatency(time.Nanosecond), "a tiny timeout still ticks")
}

func TestParseOpenCodeStream_LinesResetTheSilenceClock(t *testing.T) {
	w := startStallWatchdogTo(io.Discard, time.Hour, ui.New(io.Discard), func() {})
	require.NotNil(t, w)
	defer w.stop()

	lines := 0
	time.Sleep(2 * time.Millisecond)
	// A line of an unknown type maps to no AgentEvent, and an oversized line
	// is skipped: both are still the runtime writing, so both count.
	input := `{"type":"step_start","sessionID":"s"}` + "\n" +
		`{"type":"big","pad":"` + strings.Repeat("a", streamBufSize+1) + `"}` + "\n"
	_, _, err := parseOpenCodeStreamLines(strings.NewReader(input), func(AgentEvent) {},
		func() { lines++; w.note() })
	require.NoError(t, err)

	assert.Equal(t, 2, lines, "every well-formed and every fully consumed oversized line counts as liveness")
	assert.Positive(t, w.lastEvent.Load(), "a stream line must reset the watchdog's silence clock")
}
