package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fullsend-ai/fullsend/internal/config"
	"github.com/fullsend-ai/fullsend/internal/harness"
	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/ui"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestRuntimeModelEnv(t *testing.T) {
	t.Parallel()

	assert.Equal(t, envPiModel, runtimeModelEnv("pi"))
	assert.Equal(t, envCodexModel, runtimeModelEnv("codex"))

	// Runtimes without a knob get none. dummy-playback in particular could
	// never have one: a hyphen is not legal in an environment variable name.
	for _, name := range []string{"claude", "dummy", "dummy-playback", "opencode", ""} {
		assert.Empty(t, runtimeModelEnv(name), "runtime %q should have no model alias", name)
	}
}

func TestResolveRunOverrides_Precedence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		flags   runOverrideFlags
		env     map[string]string
		runtime string
		want    runOverrides
	}{
		{name: "nothing set", want: runOverrides{}},
		{
			name:  "flags beat env",
			flags: runOverrideFlags{runtime: "pi", model: "sonnet", effort: "low"},
			env:   map[string]string{envRuntime: "claude", envModel: "haiku", envEffort: "high", envPiModel: "x"},
			want: runOverrides{
				runtime: "pi", runtimeSource: sourceFlagRuntime,
				model: "sonnet", modelSource: sourceFlagModel,
				effort: "low", effortSource: sourceFlagEffort,
			},
		},
		{
			name: "env applies when flags absent",
			env:  map[string]string{envRuntime: " pi ", envModel: "google-vertex/gemini-2.5-flash", envEffort: "medium", envFallbackModels: "sonnet, haiku,"},
			want: runOverrides{
				runtime: "pi", runtimeSource: envRuntime,
				model: "google-vertex/gemini-2.5-flash", modelSource: envModel,
				effort: "medium", effortSource: envEffort,
				fallbackModels: []string{"sonnet", "haiku"}, fallbackSource: envFallbackModels,
			},
		},
		{
			name:    "FULLSEND_PI_MODEL is an alias on pi",
			env:     map[string]string{envPiModel: "claude-opus-4-8"},
			runtime: "pi",
			want:    runOverrides{model: "claude-opus-4-8", modelSource: envPiModel},
		},
		{
			name:    "FULLSEND_PI_MODEL is ignored on claude",
			env:     map[string]string{envPiModel: "claude-opus-4-8"},
			runtime: "claude",
			want:    runOverrides{},
		},
		{
			name: "FULLSEND_MODEL beats FULLSEND_PI_MODEL on pi",
			env:  map[string]string{envModel: "haiku", envPiModel: "opus", envRuntime: "pi"},
			want: runOverrides{runtime: "pi", runtimeSource: envRuntime, model: "haiku", modelSource: envModel},
		},
		{
			name: "runtime override gates the pi alias",
			env:  map[string]string{envPiModel: "opus", envRuntime: "pi"},
			// config said claude, env switches to pi: the alias applies.
			runtime: "claude",
			want:    runOverrides{runtime: "pi", runtimeSource: envRuntime, model: "opus", modelSource: envPiModel},
		},
		{
			name:    "FULLSEND_CODEX_MODEL is an alias on codex",
			env:     map[string]string{envCodexModel: "openai/gpt-5.6-luna"},
			runtime: "codex",
			want:    runOverrides{model: "openai/gpt-5.6-luna", modelSource: envCodexModel},
		},
		{
			name:    "FULLSEND_CODEX_MODEL is ignored on claude",
			env:     map[string]string{envCodexModel: "openai/gpt-5.6-luna"},
			runtime: "claude",
			want:    runOverrides{},
		},
		{
			name: "FULLSEND_MODEL beats FULLSEND_CODEX_MODEL on codex",
			env:  map[string]string{envModel: "openai/gpt-5.6-sol", envCodexModel: "openai/gpt-5.6-luna", envRuntime: "codex"},
			want: runOverrides{runtime: "codex", runtimeSource: envRuntime, model: "openai/gpt-5.6-sol", modelSource: envModel},
		},
		{
			name:  "--model beats FULLSEND_CODEX_MODEL on codex",
			flags: runOverrideFlags{model: "openai/gpt-5.6-sol"},
			env:   map[string]string{envCodexModel: "openai/gpt-5.6-luna", envRuntime: "codex"},
			want: runOverrides{
				runtime: "codex", runtimeSource: envRuntime,
				model: "openai/gpt-5.6-sol", modelSource: sourceFlagModel,
			},
		},
		{
			name:    "runtime override gates the codex alias",
			env:     map[string]string{envCodexModel: "openai/gpt-5.6-luna", envRuntime: "codex"},
			runtime: "claude",
			want: runOverrides{
				runtime: "codex", runtimeSource: envRuntime,
				model: "openai/gpt-5.6-luna", modelSource: envCodexModel,
			},
		},
		{
			name: "each runtime alias is scoped to its own runtime",
			env:  map[string]string{envPiModel: "opus", envCodexModel: "openai/gpt-5.6-luna"},
			// Both set; only the selected runtime's alias is read.
			runtime: "codex",
			want:    runOverrides{model: "openai/gpt-5.6-luna", modelSource: envCodexModel},
		},
		{
			name:    "the codex alias does not apply on pi",
			env:     map[string]string{envPiModel: "opus", envCodexModel: "openai/gpt-5.6-luna"},
			runtime: "pi",
			want:    runOverrides{model: "opus", modelSource: envPiModel},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveRunOverrides(tc.flags, envMap(tc.env), tc.runtime)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestResolveRunOverrides_InvalidRuntime(t *testing.T) {
	t.Parallel()
	_, err := resolveRunOverrides(runOverrideFlags{runtime: "nonexistent"}, envMap(nil), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--runtime flag")
	assert.Contains(t, err.Error(), `invalid runtime "nonexistent"`)

	_, err = resolveRunOverrides(runOverrideFlags{}, envMap(map[string]string{envRuntime: "nope"}), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), envRuntime)
}

func TestResolveBackend_OverrideWinsOverConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := dir + "/config.yaml"
	require.NoError(t, os.WriteFile(cfg, []byte("# fullsend per-repo configuration\nversion: \"1\"\nruntime: claude\n"), 0o644))

	backend, source, err := resolveBackend(runOverrides{}, cfg, "")
	require.NoError(t, err)
	assert.Equal(t, "claude", backend.Runtime.Name())
	assert.Equal(t, cfg, source)

	backend, source, err = resolveBackend(runOverrides{runtime: "pi", runtimeSource: sourceFlagRuntime}, cfg, "")
	require.NoError(t, err)
	assert.Equal(t, "pi", backend.Runtime.Name())
	assert.Equal(t, sourceFlagRuntime, source)
}

func TestResolveStallTimeout(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		env     string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset leaves the watchdog off", want: 0},
		{name: "explicit duration", env: "90s", want: 90 * time.Second},
		{name: "surrounding space is trimmed", env: " 2m ", want: 2 * time.Minute},
		{name: "zero disables the watchdog", env: "0", want: 0},
		{name: "malformed value is reported and leaves the watchdog off", env: "ten minutes", want: 0, wantErr: true},
		{name: "bare number is not a duration", env: "600", want: 0, wantErr: true},
		{name: "negative is rejected", env: "-1m", want: 0, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveStallTimeout(envMap(map[string]string{envStallTimeout: tc.env}))
			assert.Equal(t, tc.want, got)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), envStallTimeout)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestEffectiveStallTimeout: the watchdog is disabled (0, the value
// startStallWatchdog treats as "no watchdog") when the global deadline would
// reach the wedged run first — measured against the kill's worst case, one
// poll interval past the threshold, not against the threshold itself — and
// passes through untouched when it is clear of that.
func TestEffectiveStallTimeout(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		stall, run time.Duration
		want       time.Duration
	}{
		{name: "below the run timeout stays enabled", stall: 5 * time.Minute, run: 30 * time.Minute, want: 5 * time.Minute},
		{name: "equal to the run timeout is disabled", stall: 10 * time.Minute, run: 10 * time.Minute, want: 0},
		{name: "above the run timeout is disabled", stall: 31 * time.Minute, run: 30 * time.Minute, want: 0},
		{name: "explicitly disabled stays disabled", stall: 0, run: 30 * time.Minute, want: 0},
		{name: "15m vs the default run timeout stays enabled", stall: 15 * time.Minute, run: 30 * time.Minute, want: 15 * time.Minute},
		// The fleet's triage and prioritize harnesses run timeout_minutes: 10,
		// under a 15m stall timeout: the watchdog can never fire there.
		{name: "15m vs a 10m harness is disabled", stall: 15 * time.Minute, run: 10 * time.Minute, want: 0},
		// Detection latency, not the threshold, decides: 14m50s of silence is
		// noticed up to 30s later, by which time the 15m deadline has won.
		{name: "inside the detection interval is disabled", stall: 14*time.Minute + 50*time.Second, run: 15 * time.Minute, want: 0},
		{name: "clear of the detection interval stays enabled", stall: 14 * time.Minute, run: 15 * time.Minute, want: 14 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, effectiveStallTimeout(tc.stall, tc.run))
		})
	}
}

// TestRunStallTimeout: the decision runAgent makes per run — resolve the env,
// report a malformed value instead of silently running unguarded, and disarm
// out loud when the run's own timeout would always win the race.
func TestRunStallTimeout(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		env      string
		run      time.Duration
		runtime  string
		want     time.Duration
		contains []string
	}{
		{name: "unset leaves the watchdog off without complaining",
			run: 30 * time.Minute, want: 0},
		{name: "explicit value is armed silently",
			env: "90s", run: 30 * time.Minute, want: 90 * time.Second},
		{name: "zero disables without complaining",
			env: "0", run: 30 * time.Minute, want: 0},
		// want is a literal 0 on purpose: the warning says the watchdog is
		// off, which is only true while the default is.
		{name: "malformed value warns that the watchdog is off",
			env: "ten minutes", run: 30 * time.Minute, want: 0,
			contains: []string{"Stall watchdog:", envStallTimeout, "the watchdog is off for this run"}},
		{name: "a run timeout the watchdog cannot beat disarms it and says so",
			env: "20m", run: 10 * time.Minute, want: 0,
			contains: []string{"Stall watchdog inactive", "20m0s", "10m0s", "30s detection interval"}},
		{name: "a value below the sub-agent liveness floor is raised and says so",
			env: "30s", run: 30 * time.Minute, runtime: "pi", want: minStallTimeout,
			contains: []string{"Stall watchdog:", envStallTimeout, "1m0s floor", "pi sub-agent", "30s"}},
		{name: "another runtime gets the same floor without the pi reason",
			env: "30s", run: 30 * time.Minute, runtime: "claude", want: minStallTimeout,
			contains: []string{"Stall watchdog:", envStallTimeout, "1m0s floor", "the least stall timeout on any runtime"}},
		{name: "codex is floored above one silent poll",
			env: "2m", run: 30 * time.Minute, runtime: "codex", want: 6 * time.Minute,
			contains: []string{"Stall watchdog:", envStallTimeout, "6m0s floor", "codex poll", "5m0s"}},
		{name: "codex above its floor is armed silently",
			env: "10m", run: 30 * time.Minute, runtime: "codex", want: 10 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			got := runStallTimeout(envMap(map[string]string{envStallTimeout: tc.env}), tc.run, tc.runtime, ui.New(&out))
			assert.Equal(t, tc.want, got)
			if len(tc.contains) == 0 {
				assert.NotContains(t, out.String(), "Stall watchdog")
				return
			}
			for _, want := range tc.contains {
				assert.Contains(t, out.String(), want)
			}
		})
	}
}

// TestSubagentLivenessTick_MatchesThePiExtension: the stall floor is built on
// subagentLivenessTick, a copy of a constant in the pi Agent extension that no
// compiler ties to it. Read the JavaScript, so that a bump on either side
// alone fails here and not as a parent killed between ticks.
func TestSubagentLivenessTick_MatchesThePiExtension(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile(filepath.Join("..", "runtime", "pi_extension", "fullsend-agent.js"))
	require.NoError(t, err)
	m := regexp.MustCompile(`(?m)^const DEFAULT_LIVENESS_MS = ([0-9_]+);`).FindSubmatch(src)
	require.NotNil(t, m, "fullsend-agent.js no longer declares DEFAULT_LIVENESS_MS as a numeric constant")
	ms, err := strconv.Atoi(strings.ReplaceAll(string(m[1]), "_", ""))
	require.NoError(t, err)

	assert.Equal(t, time.Duration(ms)*time.Millisecond, subagentLivenessTick,
		"subagentLivenessTick must equal DEFAULT_LIVENESS_MS in fullsend-agent.js")
}

// TestNoteStalledRun: a stall verdict has to reach both the console and
// metrics.json, and nothing else may be mistaken for one — every failed
// iteration passes through here, and a mislabelled failure would report a
// merely broken agent as wedged.
func TestNoteStalledRun(t *testing.T) {
	t.Parallel()

	t.Run("a wrapped ErrStalled is recorded and announced", func(t *testing.T) {
		var out strings.Builder
		agg := aggregateMetrics{}
		err := fmt.Errorf("running agent (iteration 1): %w", agentruntime.ErrStalled)

		noteStalledRun(err, 15*time.Minute, &agg, ui.New(&out))

		assert.True(t, agg.Stalled)
		assert.Contains(t, out.String(), "no events for 15m0s")
		assert.Contains(t, out.String(), envStallTimeout)
	})

	t.Run("any other failure is left alone", func(t *testing.T) {
		var out strings.Builder
		agg := aggregateMetrics{}

		noteStalledRun(errors.New("exit status 1"), 15*time.Minute, &agg, ui.New(&out))

		assert.False(t, agg.Stalled)
		assert.NotContains(t, out.String(), "stalled")
	})
}

// TestIsPlainStall: runAgent validates a stalled iteration's output like a
// timed-out one, but codex joins a failed tamper or admission check to the
// stall, and that must still fail the run whatever validation says.
func TestIsPlainStall(t *testing.T) {
	t.Parallel()

	stall := fmt.Errorf("%w: no output for 15m0s", agentruntime.ErrStalled)
	check := errors.New("codex config.toml in /tmp/x no longer pins the run-scoped provider endpoint; refusing to run")
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"the sentinel":                    {agentruntime.ErrStalled, true},
		"a wrapped stall":                 {fmt.Errorf("running agent (iteration 1): %w", stall), true},
		"a join of stalls":                {errors.Join(stall, stall), true},
		"a check joined to the stall":     {errors.Join(check, stall), false},
		"the same, wrapped by runAgent":   {fmt.Errorf("running agent (iteration 1): %w", errors.Join(check, stall)), false},
		"two %w, one of them not a stall": {fmt.Errorf("%w; %w", stall, check), false},
		"any other failure":               {errors.New("exit status 1"), false},
		"no error":                        {nil, false},
	} {
		assert.Equal(t, tc.want, isPlainStall(tc.err), name)
	}
}

func TestAggregateMetrics_StalledOmittedWhenFalse(t *testing.T) {
	t.Parallel()
	clean, err := json.Marshal(aggregateMetrics{})
	require.NoError(t, err)
	assert.NotContains(t, string(clean), "stalled")

	stalled, err := json.Marshal(aggregateMetrics{Stalled: true})
	require.NoError(t, err)
	assert.Contains(t, string(stalled), `"stalled":true`)
}

func TestModelOverrideSource(t *testing.T) {
	t.Parallel()
	assert.Equal(t, sourceDefault, modelOverrideSource(runOverrides{}, ""))
	assert.Equal(t, sourceHarness, modelOverrideSource(runOverrides{}, "opus"))
	assert.Equal(t, envModel, modelOverrideSource(runOverrides{model: "haiku", modelSource: envModel}, "haiku"))
	assert.Equal(t, envPiModel, modelOverrideSource(runOverrides{model: "x", modelSource: envPiModel}, "x"))
}

func TestWithSource(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "opus", withSource("opus", ""))
	assert.Equal(t, "haiku (from FULLSEND_MODEL)", withSource("haiku", envModel))
}

func TestEmitRunInfoNotice(t *testing.T) {
	t.Parallel()
	info := runInfoFor(aggregateMetrics{Runtime: "pi", RequestedModel: "haiku", Model: "claude-haiku-4-5", TotalCostUSD: 0.42}, "medium")

	var out strings.Builder
	emitRunInfoNotice(&out, false, info)
	assert.Empty(t, out.String(), "no annotation outside CI")

	emitRunInfoNotice(&out, true, info)
	assert.Equal(t, "::notice::Runtime: pi · Model: haiku → claude-haiku-4-5 · Effort: medium · Cost: $0.42\n", out.String())

	out.Reset()
	emitRunInfoNotice(&out, true, runInfoFor(aggregateMetrics{}, ""))
	assert.Empty(t, out.String(), "nothing known, nothing emitted")
}

func TestResolveBackend_PerAgentRuntime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(`# fullsend per-repo configuration
version: "1"
runtime: pi
roles:
  - triage
  - coder
agents:
  - name: code
    runtime: claude
`), 0o644))

	// Without agent name: repo-wide runtime applies.
	backend, source, err := resolveBackend(runOverrides{}, cfg, "")
	require.NoError(t, err)
	assert.Equal(t, "pi", backend.Runtime.Name())
	assert.Equal(t, cfg, source)

	// The agents: entry decides for "code", and the source names it.
	backend, source, err = resolveBackend(runOverrides{}, cfg, "code")
	require.NoError(t, err)
	assert.Equal(t, "claude", backend.Runtime.Name())
	assert.Equal(t, cfg+" agents.code", source)

	// No entry for "triage": repo-wide applies.
	backend, _, err = resolveBackend(runOverrides{}, cfg, "triage")
	require.NoError(t, err)
	assert.Equal(t, "pi", backend.Runtime.Name())

	// Flag override still wins over the entry.
	backend, source, err = resolveBackend(runOverrides{runtime: "dummy", runtimeSource: sourceFlagRuntime}, cfg, "code")
	require.NoError(t, err)
	assert.Equal(t, "dummy", backend.Runtime.Name())
	assert.Equal(t, sourceFlagRuntime, source)
}

func TestResolveBackend_PerAgentRuntimeRejectsUnknown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(`# fullsend per-repo configuration
version: "1"
agents:
  - name: code
    runtime: nonexistent
`), 0o644))

	// `fullsend run` never calls Validate() on the config it loads, so the
	// per-agent runtime must be checked against ValidRuntimes here — an unknown
	// runtime cannot be activated through an agents: entry any more than
	// through the repo-wide key.
	_, _, err := resolveBackend(runOverrides{}, cfg, "code")
	require.Error(t, err)
	assert.ErrorIs(t, err, errResolvingRuntime)
	assert.Contains(t, err.Error(), "agents.code")
	assert.Contains(t, err.Error(), `invalid runtime "nonexistent"`)

	backend, _, err := resolveBackend(runOverrides{}, cfg, "triage")
	require.NoError(t, err)
	assert.Equal(t, "claude", backend.Runtime.Name(), "other agents unaffected")
}

func TestRunConfig_AgentSettings_LayeredAndValidated(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte(`# fullsend per-repo configuration
version: "1"
runtime: claude
agents:
  - name: triage
    runtime: pi
    model: opus
`), 0o644))
	cfg := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(`# fullsend per-repo configuration
version: "1"
agents:
  - name: Triage
    model: haiku
`), 0o644))

	rc, err := loadRunConfig(cfg)
	require.NoError(t, err)

	// Runtime selection reads the layered config (overlay over base, ADR
	// 0069): the base entry's runtime applies, labelled through the
	// effective config file.
	backend, source, err := rc.backend("triage")
	require.NoError(t, err)
	assert.Equal(t, "pi", backend.Runtime.Name())
	assert.Equal(t, cfg+" agents.triage", source)

	// Settings merge per field across layers; lookup is case-insensitive.
	entry, found, err := rc.agentSettings("triage")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "haiku", entry.Model, "overlay wins per field")
	assert.Equal(t, "pi", entry.Runtime, "base value inherited")

	// No entry: nothing to apply.
	_, found, err = rc.agentSettings("code")
	require.NoError(t, err)
	assert.False(t, found)
}

func TestRunConfig_AgentSettings_RejectsBadEntriesOnRunPath(t *testing.T) {
	t.Parallel()
	// `fullsend run` never calls Validate(); a mistyped entry must still
	// fail the run for every agent rather than silently no-op — in the
	// overlay and in config.base.yaml alike.
	for _, layout := range []struct{ name, base, overlay string }{
		{"overlay", "", "agents:\n  - name: coder\n    model: sonnet\n"},
		{"base with overlay", "agents:\n  - name: coder\n    model: sonnet\n", ""},
		{"base only", "agents:\n  - name: coder\n    model: sonnet\n", "<none>"},
		{"bad value", "", "agents:\n  - name: code\n    effort: turbo\n"},
	} {
		t.Run(layout.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if layout.base != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.base.yaml"), []byte("# fullsend per-repo configuration\nversion: \"1\"\n"+layout.base), 0o644))
			}
			if layout.overlay != "<none>" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("# fullsend per-repo configuration\nversion: \"1\"\n"+layout.overlay), 0o644))
			}
			rc, err := loadRunConfig(filepath.Join(dir, "config.yaml"))
			require.NoError(t, err)
			require.NotNil(t, rc.perRepo)
			_, _, err = rc.agentSettings("triage")
			require.Error(t, err)
			assert.Contains(t, err.Error(), rc.source)
			if layout.name == "bad value" {
				assert.Contains(t, err.Error(), `invalid effort "turbo"`)
			} else {
				assert.Contains(t, err.Error(), `did you mean "code"`)
			}
		})
	}
}

func TestLoadRunConfig_NestedAndBaseOnly(t *testing.T) {
	t.Parallel()
	// The config may live at the nested .fullsend/config.yaml, or as a
	// config.base.yaml without an overlay; runtime selection and agent
	// settings must both find it.
	for _, layout := range []struct {
		name string
		dir  func(string) string
		file string
	}{
		{"nested overlay", func(d string) string { return filepath.Join(d, ".fullsend") }, "config.yaml"},
		{"base only", func(d string) string { return d }, "config.base.yaml"},
		{"nested base only", func(d string) string { return filepath.Join(d, ".fullsend") }, "config.base.yaml"},
	} {
		t.Run(layout.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dir := layout.dir(root)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			path := filepath.Join(dir, layout.file)
			require.NoError(t, os.WriteFile(path, []byte(`# fullsend per-repo configuration
version: "1"
runtime: pi
agents:
  - name: code
    runtime: claude
    model: sonnet
`), 0o644))
			rc, err := loadRunConfig(filepath.Join(root, "config.yaml"))
			require.NoError(t, err)
			assert.Equal(t, path, rc.source)
			backend, source, err := rc.backend("code")
			require.NoError(t, err)
			assert.Equal(t, "claude", backend.Runtime.Name())
			assert.Equal(t, path+" agents.code", source)
			entry, found, err := rc.agentSettings("code")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, "sonnet", entry.Model)
		})
	}
	// Missing file: defaults, no settings, no error.
	none, err := loadRunConfig(filepath.Join(t.TempDir(), "config.yaml"))
	require.NoError(t, err)
	_, found, err := none.agentSettings("code")
	require.NoError(t, err)
	assert.False(t, found)
	backend, source, err := none.backend("code")
	require.NoError(t, err)
	assert.Equal(t, "claude", backend.Runtime.Name())
	assert.Equal(t, "default (config not found)", source)
}

func TestApplyAgentSettings(t *testing.T) {
	t.Parallel()
	const path = "/repo/.fullsend/config.yaml"

	h := &harness.Harness{Model: "opus"}
	o := runOverrides{}
	applyAgentSettings(h, &o, config.AgentEntry{Name: "triage", Model: "xai-vertex/xai/grok-4.6", Effort: "medium"}, "triage", path)
	assert.Equal(t, "xai-vertex/xai/grok-4.6", h.Model)
	assert.Equal(t, path+" agents.triage", o.modelSource)
	assert.Equal(t, "medium", h.Effort)
	assert.Equal(t, path+" agents.triage", o.effortSource)
	assert.Equal(t, path+" agents.triage", modelOverrideSource(o, h.Model))

	// Flag/env keep precedence; the caller applies o.model/o.effort next.
	h = &harness.Harness{Model: "opus", Effort: "high"}
	o = runOverrides{model: "sonnet", modelSource: sourceFlagModel, effort: "low", effortSource: envEffort}
	applyAgentSettings(h, &o, config.AgentEntry{Name: "code", Model: "haiku", Effort: "max"}, "code", path)
	assert.Equal(t, "opus", h.Model)
	assert.Equal(t, "high", h.Effort)
	assert.Equal(t, sourceFlagModel, o.modelSource)
	assert.Equal(t, envEffort, o.effortSource)

	// Runtime-only entry leaves model and effort alone.
	h = &harness.Harness{Model: "opus"}
	o = runOverrides{}
	applyAgentSettings(h, &o, config.AgentEntry{Name: "code", Runtime: "pi"}, "code", path)
	assert.Equal(t, "opus", h.Model)
	assert.Empty(t, o.modelSource)
	assert.Equal(t, sourceHarness, modelOverrideSource(o, h.Model))
}

func TestResolveBackend_ConfigReadErrorSurfaces(t *testing.T) {
	t.Parallel()
	// A config path that exists but cannot be read as a file (a directory)
	// is an error, not "config not found".
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "config.yaml"), 0o755))
	_, source, err := resolveBackend(runOverrides{}, filepath.Join(dir, "config.yaml"), "triage")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reading config.yaml for runtime selection")
	assert.Equal(t, filepath.Join(dir, "config.yaml"), source)

	// The flag path never touches the file.
	backend, source, err := resolveBackendFrom(runOverrides{runtime: "nope", runtimeSource: sourceFlagRuntime}, runConfig{}, "triage")
	require.Error(t, err)
	assert.Equal(t, sourceFlagRuntime, source)
	assert.Empty(t, backend.Runtime)
}

// TestAliasOverrideSource pins the metrics.json override_source shape when
// models.aliases remaps the effective model (#6882): the alias's own source
// stays first and the remap is a suffix, for every base modelOverrideSource
// can return.
func TestAliasOverrideSource(t *testing.T) {
	t.Parallel()
	const cfg = ".fullsend/config.yaml"
	for _, base := range []string{"--model flag", "FULLSEND_MODEL", cfg + " agents.code", sourceHarness, sourceDefault} {
		assert.Equal(t, base, aliasOverrideSource(base, false, cfg), "no remap leaves %q alone", base)
		assert.Equal(t, base+", remapped by "+cfg+" models.aliases", aliasOverrideSource(base, true, cfg), "remap suffixes %q", base)
	}
	// modelOverrideSource never yields "", so the suffix form is the only
	// remapped shape; the composition in runAgent has no other branch.
	assert.NotEmpty(t, modelOverrideSource(runOverrides{}, ""))
	assert.NotEmpty(t, modelOverrideSource(runOverrides{}, "sonnet"))
}
