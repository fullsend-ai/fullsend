package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// ErrStalled reports that a run was terminated because its event stream went
// silent, not because it finished or hit the global timeout. Callers match it
// with errors.Is to separate "the agent was wedged" from "the agent failed",
// which otherwise look the same from the exit code.
var ErrStalled = errors.New("agent stalled")

// stallPollDivisor sets the watchdog poll interval as a fraction of the stall
// timeout, so detection lands within ~5% of the threshold at any setting.
// stallMaxPoll caps it for long timeouts (a 15m timeout polls every 30s).
const (
	stallPollDivisor = 20
	stallMaxPoll     = 30 * time.Second
	stallMinPoll     = time.Millisecond
)

// stallKillWait bounds how long stalledErr waits for the kill to return. The
// kill is stallKill, whose sweep exec asks for killStrayProcessesTimeout and
// whose local openshell client may run sandbox.ExecDeadlineSlack past that
// before it is killed. The wait has to outlast both, or ErrStalled could be
// reported while the sweep is still running; the last 5s is margin for the
// client to exit.
const stallKillWait = killStrayProcessesTimeout + sandbox.ExecDeadlineSlack + 5*time.Second

// StallDetectionLatency is how long after the silence threshold the watchdog
// can take to notice it: it polls, so a stall crossing the threshold right
// after a tick waits one full interval to be seen. Exported because the
// runner decides whether arming the watchdog is worth it at all, and that
// decision is about when the kill actually lands, not when the threshold is
// nominally crossed (internal/cli/run_overrides.go).
func StallDetectionLatency(timeout time.Duration) time.Duration {
	interval := timeout / stallPollDivisor
	if interval > stallMaxPoll {
		interval = stallMaxPoll
	}
	if interval < stallMinPoll {
		interval = stallMinPoll
	}
	return interval
}

// Watchdog lifecycle. stop() and the fire branch in watch() both attempt
// watchdogArmed -> {watchdogStopped,watchdogFired} via CompareAndSwap: exactly
// one wins, so a tick that loses the race to a concurrent stop() can never
// fire, and a stop() that loses the race to a firing tick can never suppress it.
const (
	watchdogArmed int32 = iota
	watchdogStopped
	watchdogFired
)

// stallWatchdog terminates a run whose runtime event stream has gone quiet.
//
// The runner's heartbeat reports elapsed wall-clock time whether or not the
// agent is alive, so a wedged process is indistinguishable from a thinking
// one until the global timeout expires — and gets billed for the difference.
// Every well-formed line the stream parser reads is proof of life: note()
// records it, half a timeout of silence logs a warning, and a full timeout of
// silence calls kill — stallKill at every runtime call site, which terminates
// the agent inside the sandbox and only then releases the local exec client.
// The watchdog owns no context of its own and never touches the caller's.
//
// A nil *stallWatchdog is a disabled watchdog: every method is a no-op, so
// call sites need no branch for a run with the watchdog off
// (FULLSEND_STALL_TIMEOUT unset or 0).
type stallWatchdog struct {
	timeout time.Duration
	kill    func()
	printer *ui.Printer
	warnW   io.Writer
	isCI    bool

	// start anchors lastEvent and every silence calculation to time.Since,
	// which is monotonic — unlike time.Now().UnixNano() reconstructed via
	// time.Unix, a wall-clock step (NTP, DST, manual) can't perturb it.
	start     time.Time
	lastEvent atomic.Int64 // time.Since(start) as of the most recent event
	state     atomic.Int32 // watchdogArmed | watchdogStopped | watchdogFired
	stopped   chan struct{}
	// killed is closed once kill has returned, so stalledErr can wait for
	// the in-sandbox sweep to finish (and its warning to print) before the
	// run reports ErrStalled.
	killed chan struct{}

	// mu serializes stop()'s disarm with warning emission. The select in
	// watch() can draw an already-queued tick even when stopped is closed,
	// and the CAS only protects the kill path — a bare state check before
	// warning would leave a check-then-warn window, so both the disarm and
	// the check+emit happen under this lock: no warning once stop() returns.
	// note() stays lock-free; warnIfStillSilent re-reads lastEvent under mu
	// instead, so an event that lands after the tick computed its silence
	// still suppresses the warning.
	mu sync.Mutex
}

// stallKill is the kill every streaming runtime hands the watchdog.
//
// cancel — the context cancel from sandbox.ExecStreamReader — SIGKILLs the
// local `openshell sandbox exec` client; it does not signal the agent, which
// would keep writing the workspace and spending tokens until something inside
// the sandbox stops it. OpenShell exposes no signal API, so the in-sandbox
// half is the stray-process sweep run over a second exec channel: it
// TERM->KILLs the sandbox user's processes, sparing only its own shell's
// ancestry and the keep-alive, which is exactly the wedged agent. The sweep
// runs first so the stream reaches EOF on its own; cancel then releases the
// client whatever the sweep did.
//
// The global-timeout path sweeps too: run.go runs the same sweep as
// TerminateStrayProcesses when an iteration ends at its budget, before
// extraction and regardless of --keep-sandbox (see docs/contributing/
// runtime-implementation.md). The stall path sweeps here, at the kill, so the
// agent stops spending at once and a runtime that reads the sandbox after
// Wait (codex's child rollouts) reads it swept. run.go treats a stalled
// iteration as timed out but skips its own sweep, since this one ran.
//
// Unlike ClearIterationArtifacts' sweep this one is not serialized against
// the credential refreshers' writes (internal/cli/run.go's sandboxMu is not
// reachable from here, and a kill path must not wait on a lock a wedged
// upload may hold). The one writer a kill can truncate is refreshOIDCToken's
// tar (reseedOpenAIAuth writes atomically), and that token lives five
// minutes with no refresher left running once the run ends — so a kept
// sandbox's file is dead either way. docs/cli/run.md tells operators to
// re-seed credentials before reusing a kept sandbox.
func stallKill(execFn sandboxExecFunc, sandboxName string, w io.Writer, cancel func()) func() {
	return func() {
		defer cancel()
		clearStrayProcesses(execFn, sandboxName, w, "the stalled iteration")
	}
}

// startStallWatchdog arms a watchdog that calls kill after timeout of event
// silence, counting from now. A non-positive timeout returns nil (disabled).
// The caller must call stop() when the event stream ends.
func startStallWatchdog(timeout time.Duration, printer *ui.Printer, kill func()) *stallWatchdog {
	return startStallWatchdogTo(os.Stderr, timeout, printer, kill)
}

// startStallWatchdogTo is startStallWatchdog with the CI-annotation writer
// injected, so tests can read the annotations back.
func startStallWatchdogTo(annotations io.Writer, timeout time.Duration, printer *ui.Printer, kill func()) *stallWatchdog {
	if timeout <= 0 || kill == nil {
		return nil
	}
	w := &stallWatchdog{
		timeout: timeout,
		kill:    kill,
		printer: printer,
		warnW:   annotations,
		isCI:    os.Getenv("GITHUB_ACTIONS") == "true",
		start:   time.Now(),
		stopped: make(chan struct{}),
		killed:  make(chan struct{}),
	}
	go w.watch()
	return w
}

// note records that an event arrived, ending any stall episode in progress.
func (w *stallWatchdog) note() {
	if w == nil {
		return
	}
	w.lastEvent.Store(int64(time.Since(w.start)))
}

// stop disarms the watchdog. Safe to call more than once, and safe after the
// watchdog has already fired — stalledErr keeps reporting the kill.
func (w *stallWatchdog) stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.state.CompareAndSwap(watchdogArmed, watchdogStopped) {
		close(w.stopped)
	}
	w.mu.Unlock()
}

// stalledErr returns a non-nil error wrapping ErrStalled when the watchdog
// killed the run, and nil otherwise. It returns only once the kill has
// finished (bounded by stallKillWait): the sweep's TERM ends the agent and the
// stream reaches EOF while its KILL pass may still be running, and both the
// caller's "the sandbox is swept, the artifacts are final" premise and the
// sweep's own warning, which an operator reusing a --keep-sandbox sandbox
// needs, depend on it having ended. A cancelled ctx ends the wait early: the
// runner is tearing the run down and extracts nothing from the sandbox.
func (w *stallWatchdog) stalledErr(ctx context.Context) error {
	if w == nil || w.state.Load() != watchdogFired {
		return nil
	}
	select {
	case <-w.killed:
	case <-ctx.Done():
	case <-time.After(stallKillWait):
	}
	return fmt.Errorf("%w: no runtime events for %s (FULLSEND_STALL_TIMEOUT)", ErrStalled, w.timeout)
}

func (w *stallWatchdog) watch() {
	ticker := time.NewTicker(StallDetectionLatency(w.timeout))
	defer ticker.Stop()

	// The lastEvent value a warning was already emitted for. Comparing
	// against it (rather than a bool) rearms the warning as soon as an event
	// arrives, so each stall episode warns exactly once. -1 is a sentinel:
	// lastEvent is always >= 0 (elapsed since start), so it can never collide
	// with "no warning issued yet" the way a zero-initialized value would.
	var warnedFor int64 = -1

	for {
		select {
		case <-w.stopped:
			return
		case <-ticker.C:
			last := w.lastEvent.Load()
			silence := time.Since(w.start) - time.Duration(last)
			switch {
			case silence >= w.timeout:
				if w.fireIfStillSilent(last) {
					return
				}
			case silence >= w.timeout/2 && warnedFor != last:
				warnedFor = last
				w.warnIfStillSilent(last)
			}
		}
	}
}

// fireIfStillSilent kills the run for the stall episode that began at last
// and reports whether the watchdog is done. It is not done only when an event
// arrived after the tick computed its silence: note() is not serialized with
// the tick, so last can be stale, and a run that has just resumed must not be
// killed for a silence that is already over. The next tick measures again.
// An event can still land after this check, and that one does not stop the
// kill: it arrives after a full timeout of silence, which is the condition.
func (w *stallWatchdog) fireIfStillSilent(last int64) bool {
	if w.lastEvent.Load() != last {
		return false
	}
	if w.state.CompareAndSwap(watchdogArmed, watchdogFired) {
		w.kill()
		close(w.killed)
	}
	return true
}

// warnIfStillSilent emits the half-timeout warning for the stall episode that
// began at last, unless the watchdog was stopped or an event arrived after
// the tick computed its silence — note() is not serialized with the tick, so
// last can be stale by the time the lock is held, and a warning right after
// activity resumed would be misleading.
func (w *stallWatchdog) warnIfStillSilent(last int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state.Load() != watchdogArmed || w.lastEvent.Load() != last {
		return
	}
	w.warn(fmt.Sprintf("no agent events for %s", w.timeout/2))
}

// warn surfaces a stall warning the way the event renderer surfaces tool
// progress: a GitHub workflow annotation in CI, plus the printer everywhere.
func (w *stallWatchdog) warn(msg string) {
	if w.isCI {
		fmt.Fprintf(w.warnW, "::warning::%s\n", msg)
	}
	if w.printer != nil {
		w.printer.StepWarn(msg)
	}
}
