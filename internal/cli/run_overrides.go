package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/fullsend-ai/fullsend/internal/config"
	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

// Runtime-neutral override environment variables. They are overrides of the
// same values the config file and the harness carry; the CLI resolves them
// once (flag > env > config/harness > default), prints the source, records it
// in metrics.json, and hands the result to the runtime — runtimes never read
// these themselves (#6526).
const (
	envRuntime        = "FULLSEND_RUNTIME"
	envModel          = "FULLSEND_MODEL"
	envEffort         = "FULLSEND_EFFORT"
	envFallbackModels = "FULLSEND_FALLBACK_MODELS"
	envStallTimeout   = "FULLSEND_STALL_TIMEOUT"
	// envPiModel is the pre-#6526 pi-only model override, kept as an alias of
	// FULLSEND_MODEL for pi runs. FULLSEND_PI_PROVIDER stays pi-only (it is
	// the provider prefix for bare ids, not a model choice).
	envPiModel = "FULLSEND_PI_MODEL"
	// envCodexModel is the same idea for codex (#6920). Codex serves OpenAI
	// models only and needs one named (the runtime enforces which ids it
	// accepts), while fleet harnesses say `model: opus` — so a repo moving
	// to codex needs one place to name a model for every agent without
	// editing each harness.
	envCodexModel = "FULLSEND_CODEX_MODEL"

	sourceFlagRuntime = "--runtime flag"
	sourceFlagModel   = "--model flag"
	sourceFlagEffort  = "--effort flag"
	sourceHarness     = "harness"
	sourceDefault     = "default"
)

// runOverrideFlags are the per-run override flags of `fullsend run`.
type runOverrideFlags struct {
	runtime string
	model   string
	effort  string
}

// runOverrides is the resolved per-run override set. Empty *Source fields
// mean "not overridden" — the config file (runtime) or the composed harness
// (model, effort) stays in charge.
type runOverrides struct {
	runtime       string
	runtimeSource string

	model       string
	modelSource string

	effort       string
	effortSource string

	fallbackModels []string
	fallbackSource string
}

// runtimeModelEnv returns the runtime-scoped model override variable for a
// runtime, or "" when it has none. Only runtimes that actually need one are
// listed: a knob is user-visible surface, and inventing FULLSEND_<NAME>_MODEL
// for every runtime would both document variables nobody asked for and
// produce an unusable name for dummy-playback (a hyphen cannot appear in an
// environment variable name). FULLSEND_MODEL is the runtime-neutral override
// and outranks all of these.
func runtimeModelEnv(runtimeName string) string {
	switch runtimeName {
	case "pi":
		return envPiModel
	case "codex":
		return envCodexModel
	}
	return ""
}

// resolveRunOverrides applies the precedence flag > env for each override.
// runtimeName is the runtime that will run (after the runtime override, if
// any) and gates only the runtime-scoped model aliases (runtimeModelEnv).
func resolveRunOverrides(flags runOverrideFlags, getenv func(string) string, runtimeName string) (runOverrides, error) {
	var o runOverrides
	env := func(name string) string { return strings.TrimSpace(getenv(name)) }

	switch {
	case strings.TrimSpace(flags.runtime) != "":
		o.runtime, o.runtimeSource = strings.TrimSpace(flags.runtime), sourceFlagRuntime
	case env(envRuntime) != "":
		o.runtime, o.runtimeSource = env(envRuntime), envRuntime
	}
	if o.runtime != "" {
		if err := validateRuntimeName(o.runtime); err != nil {
			return runOverrides{}, fmt.Errorf("%s: %w", o.runtimeSource, err)
		}
		runtimeName = o.runtime
	}

	runtimeEnv := runtimeModelEnv(runtimeName)
	switch {
	case strings.TrimSpace(flags.model) != "":
		o.model, o.modelSource = strings.TrimSpace(flags.model), sourceFlagModel
	case env(envModel) != "":
		o.model, o.modelSource = env(envModel), envModel
	case runtimeEnv != "" && env(runtimeEnv) != "":
		o.model, o.modelSource = env(runtimeEnv), runtimeEnv
	}

	switch {
	case strings.TrimSpace(flags.effort) != "":
		o.effort, o.effortSource = strings.TrimSpace(flags.effort), sourceFlagEffort
	case env(envEffort) != "":
		o.effort, o.effortSource = env(envEffort), envEffort
	}

	if v := env(envFallbackModels); v != "" {
		for _, m := range strings.Split(v, ",") {
			if m = strings.TrimSpace(m); m != "" {
				o.fallbackModels = append(o.fallbackModels, m)
			}
		}
		if len(o.fallbackModels) > 0 {
			o.fallbackSource = envFallbackModels
		}
	}
	return o, nil
}

// defaultStallTimeout is the stall timeout of a run that does not set
// FULLSEND_STALL_TIMEOUT. It is 0: the watchdog is off unless a repo opts in.
// No value is backed yet by measured inter-line gaps from real output.jsonl
// artifacts, and a timeout that is too short kills a healthy run, so a
// default that kills waits for that measurement.
//
// What a repo choosing a value has to cover is the longest silent stretch of
// a healthy run. Streaming tool output counts as liveness (every well-formed
// stream line resets the clock), so only genuinely silent stretches matter.
// On Claude a quiet foreground command is bounded by Claude Code's bash
// ceiling: BASH_MAX_TIMEOUT_MS defaults to 600000ms and the model can request
// the whole ceiling for a test suite, so a value above 10m clears it. That
// ceiling does not bound Claude's own silent stretches: without
// --include-partial-messages a long thinking block or a large Write tool_use
// arrives as one line once generated, and those are not measured.
// Nothing bounds the other runtimes the same way: pi's bash tool has no
// default timeout and writes a tool_execution_update only when output
// arrives, codex writes nothing while a command runs (parseCodexStreamLines),
// and opencode writes a tool line only when the call ends. A quiet pi, codex
// or opencode command longer than the stall timeout is killed as stalled.
//
// The bash ceiling bounds a foreground Claude command only. After its turn
// Claude Code waits, silent and with no such bound, on a background command
// the conversation started, so the Claude runtime stops the watchdog at the
// result (runAttempt in internal/runtime/claude.go) and the run timeout
// bounds that wait.
const defaultStallTimeout time.Duration = 0

// subagentLivenessTick mirrors DEFAULT_LIVENESS_MS in
// internal/runtime/pi_extension/fullsend-agent.js: while a pi sub-agent runs,
// the Agent tool feeds the parent stream a progress line only this often, so
// a parent waiting on a healthy child is silent for up to one tick (plus the
// setInterval delay before the first tick). Keep the two in sync on a bump.
const subagentLivenessTick = 30 * time.Second

// minStallTimeout floors a non-zero FULLSEND_STALL_TIMEOUT. At or below one
// liveness tick a parent waiting on a healthy child would be killed as
// stalled between ticks; two ticks give the margin (first-tick delay + the
// gap to the next). 0 (the watchdog is off) is left untouched.
//
// It is a var only so that the test that drives a stalled run through
// runAgent can lower it and not wait a minute; nothing else assigns it.
var minStallTimeout = 2 * subagentLivenessTick

// codexPollSilence mirrors codex's DEFAULT_MAX_BACKGROUND_TERMINAL_TIMEOUT_MS
// (codex-rs/core/src/unified_exec/mod.rs, 300000 at rust-v0.170.0): an empty
// write_stdin poll of a running command waits up to this long, and the exec
// JSONL processor writes no line for it (its catch-all arm), so one poll is
// that much silence on its own. Codex runs are floored at this plus
// minStallTimeout. Re-check it on a CODEX_VERSION bump.
const codexPollSilence = 5 * time.Minute

// stallTimeoutFloor is the least non-zero stall timeout runtimeName can run
// under without a healthy run reading as silence, and why. minStallTimeout is
// sized for pi's sub-agent tick but applies to every runtime, so only pi is
// given that reason.
func stallTimeoutFloor(runtimeName string) (time.Duration, string) {
	switch runtimeName {
	case "codex":
		return codexPollSilence + minStallTimeout, fmt.Sprintf("a codex poll of a running command writes nothing for up to %s", codexPollSilence)
	case "pi":
		return minStallTimeout, fmt.Sprintf("a pi sub-agent feeds the watchdog only every %s", subagentLivenessTick)
	}
	return minStallTimeout, "the least stall timeout on any runtime"
}

// resolveStallTimeout returns the event-inactivity timeout for the run:
// FULLSEND_STALL_TIMEOUT when it parses as a non-negative Go duration ("0"
// disables the watchdog), the default (off) when it is unset. A malformed
// value returns the default plus an error, so the caller can say that the
// run has no watchdog instead of silently running without the one the repo
// thinks it configured.
func resolveStallTimeout(getenv func(string) string) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(envStallTimeout))
	if raw == "" {
		return defaultStallTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return defaultStallTimeout, fmt.Errorf("%s=%q is not a duration (e.g. 10m, 0 to disable): %w", envStallTimeout, raw, err)
	}
	if d < 0 {
		return defaultStallTimeout, fmt.Errorf("%s=%q must not be negative (0 disables the watchdog)", envStallTimeout, raw)
	}
	return d, nil
}

// effectiveStallTimeout disables the watchdog (returns 0) when it could never
// fire: sandbox.ExecStreamReader wraps the command in the global run
// timeout's context, so a stall the global deadline reaches first is never
// reported as one. The comparison is against the kill's worst case, not the
// threshold — the watchdog polls, so a stall crossing the threshold right
// after a tick is noticed one interval later (StallDetectionLatency), and a
// value just under the run timeout would otherwise be reported as armed while
// usually losing the race anyway. Clear of that, the configured value stands
// unchanged — no clamping or deriving, existing configs keep their behavior.
func effectiveStallTimeout(stall, run time.Duration) time.Duration {
	if stall+agentruntime.StallDetectionLatency(stall) >= run {
		return 0
	}
	return stall
}

// runStallTimeout is the whole stall-timeout decision for one run: resolve
// FULLSEND_STALL_TIMEOUT, report a malformed value rather than silently
// running without the watchdog it configured, and disarm — saying so — when
// the run's own timeout would always win the race. Zero means no watchdog.
func runStallTimeout(getenv func(string) string, run time.Duration, runtimeName string, printer *ui.Printer) time.Duration {
	stall, err := resolveStallTimeout(getenv)
	if err != nil {
		// resolveStallTimeout returned the default, which is off.
		printer.StepWarn(fmt.Sprintf("Stall watchdog: %v; the watchdog is off for this run", err))
	}
	if floor, why := stallTimeoutFloor(runtimeName); stall > 0 && stall < floor {
		// Below the floor a healthy run can be silent for longer than the
		// timeout (a pi parent waiting on a child between liveness ticks, a
		// codex poll), so it would be killed as stalled. Raise it and say so.
		printer.StepWarn(fmt.Sprintf(
			"Stall watchdog: FULLSEND_STALL_TIMEOUT (%s) is below the %s floor (%s); using %s",
			stall, floor, why, floor))
		stall = floor
	}
	if effective := effectiveStallTimeout(stall, run); effective != stall {
		// The watchdog could never fire — the global deadline always wins the
		// race. Say so instead of arming one that silently protects nothing.
		printer.StepInfo(fmt.Sprintf(
			"Stall watchdog inactive: FULLSEND_STALL_TIMEOUT (%s) is not below the run timeout (timeout_minutes, %s) by more than the %s detection interval",
			stall, run, agentruntime.StallDetectionLatency(stall)))
		return effective
	}
	return stall
}

// validateRuntimeName mirrors the config validation so a flag/env override
// cannot select a runtime the config file could not.
func validateRuntimeName(name string) error {
	for _, v := range config.ValidRuntimes() {
		if name == v {
			return nil
		}
	}
	return fmt.Errorf("invalid runtime %q: must be one of %s", name, strings.Join(config.ValidRuntimes(), ", "))
}

// resolveBackend returns the runtime backend for the run and a human-readable
// source: the override (flag/env) when set, else the config file path (or the
// built-in default when no config exists). When agentName is non-empty and
// no flag/env override is set, the agents: entry's runtime from the
// config file takes precedence over the repo-wide runtime: key.
func resolveBackend(o runOverrides, configPath, agentName string) (agentruntime.Backend, string, error) {
	rc, err := loadRunConfig(configPath)
	if err != nil {
		return agentruntime.Backend{}, rc.source, err
	}
	return resolveBackendFrom(o, rc, agentName)
}

// resolveBackendFrom is resolveBackend over an already loaded config, so a
// run loads config.yaml once for runtime selection and agent settings.
func resolveBackendFrom(o runOverrides, rc runConfig, agentName string) (agentruntime.Backend, string, error) {
	if o.runtime == "" {
		return rc.backend(agentName)
	}
	backend, err := agentruntime.Resolve(o.runtime)
	if err != nil {
		return agentruntime.Backend{}, o.runtimeSource, fmt.Errorf("%w: %w", errResolvingRuntime, err)
	}
	return backend, o.runtimeSource, nil
}

// modelOverrideSource is the metrics.json override_source value for the
// effective model: the override source when one applied, "harness" when the
// composed harness/agent supplied the model, "default" otherwise.
func modelOverrideSource(o runOverrides, effectiveModel string) string {
	if o.modelSource != "" {
		return o.modelSource
	}
	if effectiveModel != "" {
		return sourceHarness
	}
	return sourceDefault
}

// aliasOverrideSource appends the models.aliases remap to an
// override_source value when the effective model was an alias with a
// per-repo entry (#6882): "<base>, remapped by <config path>
// models.aliases". base is never empty — modelOverrideSource returns
// "harness" or "default" when no override applied — so the remap is
// always a suffix, never the whole value.
func aliasOverrideSource(base string, remapped bool, configSource string) string {
	if !remapped {
		return base
	}
	return base + ", remapped by " + configSource + " models.aliases"
}
