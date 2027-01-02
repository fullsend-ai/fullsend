package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func codexFixturePath(name string) string {
	return filepath.Join("testdata", "codex", name)
}

func readCodexFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(codexFixturePath(name))
	require.NoError(t, err)
	return data
}

// collectCodexEvents parses a fixture and returns every emitted event plus the
// thread id. parseCodexStream must not error on any fixture: a malformed or
// truncated line is data, not a read failure.
func collectCodexEvents(t *testing.T, name string) ([]AgentEvent, string) {
	t.Helper()
	f, err := os.Open(codexFixturePath(name))
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })

	var events []AgentEvent
	threadID, err := parseCodexStream(f, func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)
	return events, threadID
}

// codexEventsOfType filters the collected events down to one concrete type.
func codexEventsOfType[T AgentEvent](events []AgentEvent) []T {
	var out []T
	for _, evt := range events {
		if e, ok := evt.(T); ok {
			out = append(out, e)
		}
	}
	return out
}

func codexOnlyResult(t *testing.T, events []AgentEvent) ResultEvent {
	t.Helper()
	results := codexEventsOfType[ResultEvent](events)
	require.Len(t, results, 1, "exactly one ResultEvent per stream")
	return results[0]
}

// --- the live capture -------------------------------------------------------

func TestParseCodexStream_BasicRun(t *testing.T) {
	t.Parallel()

	events, threadID := collectCodexEvents(t, "basic_run.ndjson")

	// Asserted by shape, not value: regen.sh produces a new id every time
	// and re-capturing the fixture must not require editing this test.
	assert.Regexp(t, `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`,
		threadID, "thread.started carries a UUID/ULID-shaped thread id")

	// No InitEvent: the stream carries neither a model nor a CLI version.
	assert.Empty(t, codexEventsOfType[InitEvent](events),
		"codex exec --json has no model or version on the wire")

	thinking := codexEventsOfType[ThinkingEvent](events)
	require.Len(t, thinking, 1)
	assert.Contains(t, thinking[0].Text, "Planning sequential command execution")

	texts := codexEventsOfType[TextEvent](events)
	require.Len(t, texts, 2)
	assert.Contains(t, texts[0].Text, "hello.txt")
	assert.Equal(t, "Done.", texts[1].Text)

	// The capture has item.started *and* item.completed for both commands
	// and the file change; only the completions are reported.
	tools := codexEventsOfType[ToolUseEvent](events)
	require.Len(t, tools, 3)
	assert.Equal(t, "Bash", tools[0].Name)
	assert.Equal(t, "$ /bin/zsh -lc 'ls .'", tools[0].Summary,
		"a successful command shows the command, never its output")
	assert.Equal(t, "Write", tools[1].Name, "kind=add maps to Write")
	assert.Equal(t, "/sandbox/workspace/repo/hello.txt", tools[1].Summary)
	assert.Equal(t, "Bash", tools[2].Name)
	assert.Equal(t, "$ /bin/zsh -lc 'cat hello.txt'", tools[2].Summary)

	// codex nests its categories: input_tokens 78713 includes the 50048
	// cached tokens (this capture wrote nothing to the cache), and
	// output_tokens 322 includes the 51 reasoning tokens. The normalized
	// counters are disjoint, so the five sum to the 79035 tokens the thread
	// actually used rather than to 129134.
	tokens := codexEventsOfType[TokensEvent](events)
	require.Len(t, tokens, 1)
	assert.Equal(t, 28665, tokens[0].InputTokens, "78713 - 50048 - 0")
	assert.Equal(t, 271, tokens[0].OutputTokens, "322 - 51")
	assert.Equal(t, 51, tokens[0].ReasoningTokens)
	assert.Equal(t, 50048, tokens[0].CacheRead)
	assert.Equal(t, 0, tokens[0].CacheWrite)
	assert.Equal(t, 79035,
		tokens[0].InputTokens+tokens[0].OutputTokens+tokens[0].ReasoningTokens+
			tokens[0].CacheRead+tokens[0].CacheWrite,
		"the renderer sums all five, so they must not overlap")

	result := codexOnlyResult(t, events)
	assert.False(t, result.IsError)
	assert.Empty(t, result.Subtype)
	assert.Equal(t, 1, result.NumTurns)
	assert.Zero(t, result.TotalCostUSD, "codex reports no cost")
	assert.Equal(t, 28665, result.InputTokens)
	assert.Equal(t, 271, result.OutputTokens)
	assert.Equal(t, 51, result.ReasoningTokens)
	assert.Equal(t, 0, result.CacheCreationInputTokens)
	assert.Equal(t, 50048, result.CacheReadInputTokens)
}

// --- fixture table ----------------------------------------------------------

func TestParseCodexStream_Fixtures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		fixture     string
		threadID    string
		wantErr     bool
		subtype     string
		errContains string
		numTurns    int
		toolNames   []string
	}{
		{
			name:        "turn.failed is a failed run",
			fixture:     "turn_failed.ndjson",
			threadID:    "01a06300-0000-7000-8000-000000000001",
			wantErr:     true,
			subtype:     codexSubtypeFailed,
			errContains: "exceeded retry limit",
			numTurns:    1,
			toolNames:   []string{"Bash"},
		},
		{
			name:      "warnings and a top-level error before a completed turn are not failures",
			fixture:   "error_event.ndjson",
			threadID:  "01a06300-0000-7000-8000-000000000002",
			wantErr:   false,
			numTurns:  1,
			toolNames: nil,
		},
		{
			name:        "a top-level error with no terminal event is incomplete",
			fixture:     "critical_error_only.ndjson",
			threadID:    "01a06300-0000-7000-8000-000000000003",
			wantErr:     true,
			subtype:     codexSubtypeIncomplete,
			errContains: "401 Unauthorized",
			numTurns:    0,
		},
		{
			name:     "every tool item kind",
			fixture:  "mcp_and_file_change.ndjson",
			threadID: "01a06300-0000-7000-8000-000000000004",
			numTurns: 1,
			toolNames: []string{
				"Write", "Edit", "Edit", // add, update, delete
				"Edit",                   // the failed patch
				"mcp__github__get_issue", // succeeded
				"mcp__jira__search",      // errored
				"WebSearch",
				"Agent",
				"Bash", // declined
				"Bash", // completed
			},
		},
		{
			name:      "malformed and empty lines are skipped",
			fixture:   "malformed_line.ndjson",
			threadID:  "01a06300-0000-7000-8000-000000000006",
			numTurns:  1,
			toolNames: []string{"Bash"},
		},
		{
			name:      "a truncated stream yields what it has",
			fixture:   "truncated.ndjson",
			threadID:  "01a06300-0000-7000-8000-000000000007",
			wantErr:   true,
			subtype:   codexSubtypeIncomplete,
			numTurns:  0,
			toolNames: []string{"Bash"},
		},
		{
			name:      "a second turn that never finishes is not the first turn's success",
			fixture:   "second_turn_unfinished.ndjson",
			threadID:  "01a06300-0000-7000-8000-000000000008",
			wantErr:   true,
			subtype:   codexSubtypeIncomplete,
			numTurns:  1,
			toolNames: []string{"Bash"},
		},
		{
			name:      "unknown top-level and item types are skipped",
			fixture:   "unknown_types.ndjson",
			threadID:  "01a06300-0000-7000-8000-000000000005",
			numTurns:  1,
			toolNames: []string{"Bash"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			events, threadID := collectCodexEvents(t, tt.fixture)
			assert.Equal(t, tt.threadID, threadID)

			var names []string
			for _, tool := range codexEventsOfType[ToolUseEvent](events) {
				names = append(names, tool.Name)
			}
			assert.Equal(t, tt.toolNames, names)

			result := codexOnlyResult(t, events)
			assert.Equal(t, tt.wantErr, result.IsError)
			assert.Equal(t, tt.subtype, result.Subtype)
			assert.Equal(t, tt.numTurns, result.NumTurns)
			if tt.errContains != "" {
				assert.Contains(t, result.ErrorMessage, tt.errContains)
			}
		})
	}
}

// --- per-item mapping -------------------------------------------------------

func TestParseCodexStream_ToolSummaries(t *testing.T) {
	t.Parallel()

	events, _ := collectCodexEvents(t, "mcp_and_file_change.ndjson")
	tools := codexEventsOfType[ToolUseEvent](events)
	require.Len(t, tools, 10)

	assert.Equal(t, "/sandbox/workspace/repo/new.go", tools[0].Summary)
	assert.Equal(t, "/sandbox/workspace/repo/main.go", tools[1].Summary)
	assert.Equal(t, "/sandbox/workspace/repo/old.go", tools[2].Summary,
		"a delete is still an Edit of an existing path")
	assert.Equal(t, "/sandbox/workspace/repo/locked.go (failed)", tools[3].Summary)

	assert.Empty(t, tools[4].Summary, "a successful MCP call surfaces no payload")
	assert.Equal(t, "server not reachable", tools[5].Summary)

	assert.Equal(t, "codex exec json event schema", tools[6].Summary)
	assert.Equal(t, "spawn_agent (2 agent(s))", tools[7].Summary)

	assert.Equal(t, "$ rm -rf / (blocked)", tools[8].Summary,
		"a declined command was refused before it ran, not a failure")
	assert.Equal(t, "$ go test ./... -run TestCodex", tools[9].Summary,
		"multi-line commands are collapsed and successful output is not shown")

	// The reasoning item became a ThinkingEvent, the todo_list nothing.
	thinking := codexEventsOfType[ThinkingEvent](events)
	require.Len(t, thinking, 1)
	assert.Contains(t, thinking[0].Text, "Planning")
}

func TestParseCodexStream_FailedCommandShowsOutputTail(t *testing.T) {
	t.Parallel()

	events, _ := collectCodexEvents(t, "turn_failed.ndjson")
	tools := codexEventsOfType[ToolUseEvent](events)
	require.Len(t, tools, 1)
	assert.Equal(t, "Bash", tools[0].Name)
	assert.Contains(t, tools[0].Summary, "$ make build")
	assert.Contains(t, tools[0].Summary, "exit 1")
	assert.Contains(t, tools[0].Summary, "go: build failed",
		"a failed command surfaces its output so the failure is diagnosable")
}

func TestParseCodexStream_ErrorItemsAreNotFatal(t *testing.T) {
	t.Parallel()

	events, _ := collectCodexEvents(t, "error_event.ndjson")

	// The renderer prints every ErrorEvent as a failure line, so a run that
	// succeeded must emit none — neither the warning item nor the
	// non-terminal top-level error may paint it red.
	assert.Empty(t, codexEventsOfType[ErrorEvent](events),
		"a successful run emits no ErrorEvent")

	result := codexOnlyResult(t, events)
	assert.False(t, result.IsError, "turn.completed decides the verdict, not the errors before it")
	assert.Empty(t, result.ErrorMessage)

	// A failed run does emit one, so a real failure is still visible.
	failed, _ := collectCodexEvents(t, "turn_failed.ndjson")
	errs := codexEventsOfType[ErrorEvent](failed)
	require.Len(t, errs, 1)
	assert.Equal(t, codexSubtypeFailed, errs[0].ErrorType)
	assert.Contains(t, errs[0].Message, "exceeded retry limit")
}

func TestParseCodexStream_LastTerminalEventWins(t *testing.T) {
	t.Parallel()

	// Both directions of the documented rule: whichever terminal event
	// arrives last decides, because each describes its own turn.
	completedThenFailed := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":2,"reasoning_output_tokens":0}}`,
		`{"type":"turn.started"}`,
		`{"type":"turn.failed","error":{"message":"second turn failed"}}`,
	}, "\n")
	failedThenCompleted := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"turn.failed","error":{"message":"first turn failed"}}`,
		`{"type":"turn.started"}`,
		`{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":2,"reasoning_output_tokens":0}}`,
	}, "\n")

	collect := func(stream string) ResultEvent {
		var events []AgentEvent
		_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
			events = append(events, evt)
		})
		require.NoError(t, err)
		return codexOnlyResult(t, events)
	}

	first := collect(completedThenFailed)
	assert.True(t, first.IsError)
	assert.Equal(t, codexSubtypeFailed, first.Subtype)
	assert.Contains(t, first.ErrorMessage, "second turn failed")
	assert.Equal(t, 2, first.NumTurns, "a failed turn counts as a turn")

	second := collect(failedThenCompleted)
	assert.False(t, second.IsError, "the later completed turn stands")
	assert.Empty(t, second.Subtype)
	assert.Empty(t, second.ErrorMessage)
	assert.Equal(t, 2, second.NumTurns)
}

func TestParseCodexStream_SnapshotBaselineNeverDrops(t *testing.T) {
	t.Parallel()

	// A snapshot that reports less than the one before it must not lower the
	// baseline: if it did, the next increase would be measured from the
	// smaller value and counted twice. 500 -> 300 -> 500 is one thread that
	// used 500, not 700.
	snapshot := func(in int) string {
		return fmt.Sprintf(
			`{"type":"turn.completed","usage":{"input_tokens":%d,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":0,"reasoning_output_tokens":0}}`, in)
	}
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		snapshot(500),
		`{"type":"turn.started"}`,
		snapshot(300),
		`{"type":"turn.started"}`,
		snapshot(500),
	}, "\n")

	var events []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	tokens := codexEventsOfType[TokensEvent](events)
	require.Len(t, tokens, 3)
	assert.Equal(t, 500, tokens[0].InputTokens)
	assert.Equal(t, 0, tokens[1].InputTokens, "a smaller snapshot adds nothing")
	assert.Equal(t, 0, tokens[2].InputTokens, "and does not let the recovery be counted again")

	total := 0
	for _, tk := range tokens {
		total += tk.InputTokens
	}
	assert.Equal(t, 500, total, "the deltas sum to the thread's usage, not 700")

	result := codexOnlyResult(t, events)
	assert.Equal(t, 500, result.InputTokens, "the high-water mark, not the last snapshot")
}

func TestParseCodexStream_FailedFileChangeWithoutPaths(t *testing.T) {
	t.Parallel()

	// A patch that failed before it could name a file still happened.
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"item.completed","item":{"id":"i0","type":"file_change","changes":[],"status":"failed"}}`,
		`{"type":"item.completed","item":{"id":"i1","type":"file_change","changes":[],"status":"completed"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}`,
	}, "\n")

	var events []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	tools := codexEventsOfType[ToolUseEvent](events)
	require.Len(t, tools, 1, "only the failed one is reported; an empty successful patch is nothing")
	assert.Equal(t, "Edit", tools[0].Name)
	assert.Equal(t, "(failed)", tools[0].Summary)
}

func TestParseCodexStream_UsageIsCumulativeNotSummed(t *testing.T) {
	t.Parallel()

	// turn.completed carries the thread's running total (usage_from_last_total
	// in event_processor_with_jsonl_output.rs), so two turns must report the
	// second value, not their sum — while each TokensEvent shows the delta.
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":10,"cache_write_input_tokens":5,"output_tokens":20,"reasoning_output_tokens":2}}`,
		`{"type":"turn.completed","usage":{"input_tokens":250,"cached_input_tokens":40,"cache_write_input_tokens":5,"output_tokens":70,"reasoning_output_tokens":9}}`,
	}, "\n")

	var events []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	// Snapshots are nested as well as cumulative: turn 1 is
	// 100 - 10 - 5 = 85 uncached input and 20 - 2 = 18 non-reasoning output;
	// turn 2 is 250 - 40 - 5 = 205 and 70 - 9 = 61.
	tokens := codexEventsOfType[TokensEvent](events)
	require.Len(t, tokens, 2)
	assert.Equal(t, 85, tokens[0].InputTokens)
	assert.Equal(t, 120, tokens[1].InputTokens, "205 - 85: the second turn's delta")
	assert.Equal(t, 43, tokens[1].OutputTokens, "61 - 18")
	assert.Equal(t, 30, tokens[1].CacheRead)
	assert.Equal(t, 0, tokens[1].CacheWrite)

	result := codexOnlyResult(t, events)
	assert.Equal(t, 2, result.NumTurns)
	assert.Equal(t, 205, result.InputTokens, "cumulative, not summed")
	assert.Equal(t, 61, result.OutputTokens)
	assert.Equal(t, 9, result.ReasoningTokens)
	assert.Equal(t, 5, result.CacheCreationInputTokens)
	assert.Equal(t, 40, result.CacheReadInputTokens)
}

func TestParseCodexStream_TurnFailedFallsBackToCriticalError(t *testing.T) {
	t.Parallel()

	// The processor reuses last_critical_error when the failed turn carries no
	// error of its own; an empty message on the wire must not lose the reason.
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"error","message":"upstream connect error"}`,
		`{"type":"turn.failed","error":{"message":""}}`,
	}, "\n")

	var events []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	result := codexOnlyResult(t, events)
	assert.True(t, result.IsError)
	assert.Equal(t, codexSubtypeFailed, result.Subtype)
	assert.Equal(t, "upstream connect error", result.ErrorMessage)
}

func TestParseCodexStream_NoTerminalEventIsIncomplete(t *testing.T) {
	t.Parallel()

	// A stream that ends before the turn completes carries neither
	// turn.completed nor turn.failed, and codex exec can exit 0 when its
	// event stream closes that way, so the absence of a terminal event has to
	// fail the run on its own.
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"i0","type":"agent_message","text":"working"}}`,
	}, "\n")

	var events []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	result := codexOnlyResult(t, events)
	assert.True(t, result.IsError)
	assert.Equal(t, codexSubtypeIncomplete, result.Subtype)
	assert.Empty(t, result.ErrorMessage, "nothing explained the truncation")
}

func TestParseCodexStream_TurnStartedReopensTheVerdict(t *testing.T) {
	t.Parallel()

	// turn.completed decides the turn it ends, not the run: a turn that
	// starts afterwards and never finishes must reopen the verdict, or a
	// stream killed mid-second-turn reports the first turn's success.
	events, _ := collectCodexEvents(t, "second_turn_unfinished.ndjson")

	result := codexOnlyResult(t, events)
	assert.True(t, result.IsError)
	assert.Equal(t, codexSubtypeIncomplete, result.Subtype)
	assert.Equal(t, 1, result.NumTurns, "only the first turn completed")
	// Usage from the completed turn is still reported, normalized:
	// 800 - 200 cached - 100 cache-write.
	assert.Equal(t, 500, result.InputTokens)

	// A failed turn followed by a new turn is reopened the same way.
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"turn.failed","error":{"message":"first turn blew up"}}`,
		`{"type":"turn.started"}`,
	}, "\n")
	var reopened []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		reopened = append(reopened, evt)
	})
	require.NoError(t, err)
	got := codexOnlyResult(t, reopened)
	assert.True(t, got.IsError)
	assert.Equal(t, codexSubtypeIncomplete, got.Subtype,
		"the second turn never finished, so the run is incomplete rather than turn_failed")
	assert.Empty(t, got.ErrorMessage, "the first turn's message described that turn")
}

func TestParseCodexStream_ReadErrorStillEmitsResult(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("boom")
	reader := iotest.ErrReader(wantErr)

	var events []AgentEvent
	threadID, err := parseCodexStream(reader, func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.ErrorIs(t, err, wantErr)
	assert.Empty(t, threadID)

	result := codexOnlyResult(t, events)
	assert.True(t, result.IsError, "a lost stream is not a successful run")
	assert.Equal(t, codexSubtypeIncomplete, result.Subtype)
}

func TestParseCodexStream_ReportsNoCost(t *testing.T) {
	t.Parallel()

	stream := `{"type":"thread.started","thread_id":"t1"}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":5,"reasoning_output_tokens":0}}` + "\n"
	var events []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	result := codexOnlyResult(t, events)
	assert.Zero(t, result.TotalCostUSD)
	assert.False(t, result.CostReported, "codex reports tokens but no cost, so its 0 is not a real $0")

	var m RunMetrics
	applyCodexMetrics(&m, result)
	assert.False(t, m.CostReported)
}

func TestParseCodexStream_OverlongLineIsSkipped(t *testing.T) {
	t.Parallel()

	huge := `{"type":"item.completed","item":{"id":"i0","type":"agent_message","text":"` +
		strings.Repeat("x", streamBufSize+1024) + `"}}`
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		huge,
		`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"after"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}`,
	}, "\n")

	var events []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	texts := codexEventsOfType[TextEvent](events)
	require.Len(t, texts, 1, "the oversized line is dropped, the stream continues")
	assert.Equal(t, "after", texts[0].Text)
	assert.False(t, codexOnlyResult(t, events).IsError)
}

// codex keeps up to 1 MiB of a call's output (rust-v0.170.0), so one verbose
// call makes an item.completed line past streamBufSize. The call must still
// be counted and answered, from what its item.started carried.
func TestParseCodexStream_OversizedCompletedLineAnswersTheCall(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("x", streamBufSize)
	cmdStart := `{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"/bin/bash -lc 'cat big.log'","aggregated_output":"","exit_code":null,"status":"in_progress"}}`
	cmdEnd := `{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"/bin/bash -lc 'cat big.log'","aggregated_output":"` + big + `","exit_code":1,"status":"failed"}}`
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	parse := func(t *testing.T, stream string) []AgentEvent {
		t.Helper()
		var events []AgentEvent
		_, err := parseCodexStreamAt(strings.NewReader(stream), func(evt AgentEvent) {
			events = append(events, evt)
		}, func() time.Time { return t0 })
		require.NoError(t, err)
		return events
	}

	t.Run("command", func(t *testing.T) {
		t.Parallel()
		uses, results := codexToolPairs(t, parse(t, cmdStart+"\n"+cmdEnd+"\n"))
		require.Len(t, uses, 1)
		assert.Equal(t, "item_1", uses[0].ID)
		assert.Equal(t, "Bash", uses[0].Name)
		assert.Contains(t, uses[0].Summary, "cat big.log")
		assert.NotContains(t, uses[0].Summary, "failed", "the exit status was never decoded")
		assert.JSONEq(t, `{"command":"/bin/bash -lc 'cat big.log'"}`, uses[0].Arguments)
		assert.Equal(t, t0, uses[0].StartedAt)
		assert.Equal(t, []ToolResultEvent{{ID: "item_1", Oversized: true}}, results,
			"status lies past the prefix, so no verdict is reported")
	})

	t.Run("mcp call", func(t *testing.T) {
		t.Parallel()
		start := `{"type":"item.started","item":{"id":"item_2","type":"mcp_tool_call","server":"stub","tool":"dump","arguments":{"n":1},"result":null,"error":null,"status":"in_progress"}}`
		end := `{"type":"item.completed","item":{"id":"item_2","type":"mcp_tool_call","server":"stub","tool":"dump","arguments":{"n":1},"result":{"content":[{"type":"text","text":"` + big + `"}],"structured_content":null},"error":null,"status":"completed"}}`
		uses, results := codexToolPairs(t, parse(t, start+"\n"+end+"\n"))
		assert.Equal(t, []ToolUseEvent{{
			ID:        "item_2",
			Name:      codexMcpToolName("stub", "dump"),
			Arguments: `{"n":1}`,
			StartedAt: t0,
		}}, uses)
		assert.Equal(t, []ToolResultEvent{{ID: "item_2", Oversized: true}}, results)
	})

	t.Run("multi-path patch", func(t *testing.T) {
		t.Parallel()
		changes := `"changes":[{"path":"a.go","kind":"add"},{"path":"b.go","kind":"update"}]`
		start := `{"type":"item.started","item":{"id":"item_3","type":"file_change",` + changes + `,"status":"in_progress"}}`
		end := `{"type":"item.completed","item":{"id":"item_3","type":"file_change",` + changes + `,"pad":"` + big + `","status":"completed"}}`
		_, results := codexToolPairs(t, parse(t, start+"\n"+end+"\n"))
		assert.Equal(t, []ToolResultEvent{
			{ID: "item_3#0", Oversized: true},
			{ID: "item_3#1", Oversized: true},
		}, results)
	})

	t.Run("last line, no newline", func(t *testing.T) {
		t.Parallel()
		for name, end := range map[string]string{
			"short remainder":       cmdEnd,
			"exact buffer multiple": cmdEnd + strings.Repeat(" ", 2*streamBufSize-len(cmdEnd)),
		} {
			_, results := codexToolPairs(t, parse(t, cmdStart+"\n"+end))
			assert.Equal(t, []ToolResultEvent{{ID: "item_1", Oversized: true}}, results, name)
		}
	})

	t.Run("the stream carries on, and the call is reported once", func(t *testing.T) {
		t.Parallel()
		next := `{"type":"item.completed","item":{"id":"item_4","type":"command_execution","command":"ls","aggregated_output":"a\n","exit_code":0,"status":"completed"}}`
		_, results := codexToolPairs(t, parse(t, cmdStart+"\n"+cmdEnd+"\n"+cmdEnd+"\n"+next+"\n"))
		assert.Equal(t, []ToolResultEvent{
			{ID: "item_1", Oversized: true},
			{ID: "item_4", Result: "a\n"},
		}, results)
	})

	for name, stream := range map[string]string{
		"no item.started": cmdEnd,
		"another item's completed line": cmdStart + "\n" +
			`{"type":"item.completed","item":{"id":"item_9","type":"agent_message","text":"` + big + `"}}`,
		"an item.updated line": cmdStart + "\n" +
			strings.Replace(cmdEnd, "item.completed", "item.updated", 1),
		"id not where codex writes it": cmdStart + "\n" +
			strings.Replace(strings.Replace(cmdEnd, `"id":"item_1",`, "", 1), `"status":"failed"`, `"status":"failed","id":"item_1"`, 1),
	} {
		t.Run("skipped: "+name, func(t *testing.T) {
			t.Parallel()
			events := parse(t, stream+"\n")
			assert.Empty(t, codexEventsOfType[ToolUseEvent](events))
			assert.Empty(t, codexEventsOfType[ToolResultEvent](events))
			assert.Empty(t, codexEventsOfType[TextEvent](events))
		})
	}
}

// --- tool call ids, arguments and results (#7414) ---------------------------

// codexToolPairs collects the ToolUseEvent/ToolResultEvent stream of a parse
// and checks the pairing every call must have: a use with an id is followed at
// once by the result with the same id.
func codexToolPairs(t *testing.T, events []AgentEvent) ([]ToolUseEvent, []ToolResultEvent) {
	t.Helper()
	var uses []ToolUseEvent
	var results []ToolResultEvent
	for i, evt := range events {
		switch e := evt.(type) {
		case ToolUseEvent:
			uses = append(uses, e)
			if e.ID == "" {
				continue
			}
			require.Less(t, i+1, len(events), "call %q has no result", e.ID)
			res, ok := events[i+1].(ToolResultEvent)
			require.True(t, ok, "call %q is not followed by its result", e.ID)
			assert.Equal(t, e.ID, res.ID)
		case ToolResultEvent:
			results = append(results, e)
		}
	}
	return uses, results
}

// codexLiveCall is one call from a live capture with its result.
type codexLiveCall struct {
	use    ToolUseEvent
	result ToolResultEvent
}

// codexLiveCalls pairs each call in a live capture with its result by id and
// keys it by key(use): a test reads a call by what the capture prompt asked
// for, not by its item id, its position or the capturing host's shell
// wrapper, so a re-capture needs no edit to the test. Every call must have a
// non-empty id no other call has, an item.started read during this parse
// (at or after before), and a key no other call has.
func codexLiveCalls(t *testing.T, events []AgentEvent, before time.Time, key func(ToolUseEvent) string) map[string]codexLiveCall {
	t.Helper()
	uses, results := codexToolPairs(t, events)
	byID := make(map[string]ToolResultEvent, len(results))
	for _, r := range results {
		_, dup := byID[r.ID]
		require.False(t, dup, "call id %q is used twice", r.ID)
		byID[r.ID] = r
	}
	calls := make(map[string]codexLiveCall, len(uses))
	for _, u := range uses {
		require.NotEmpty(t, u.ID, "the item id is the call id")
		assert.False(t, u.StartedAt.Before(before),
			"call %q has an item.started, read during this parse", u.ID)
		r, ok := byID[u.ID]
		require.True(t, ok, "call %q has a result", u.ID)
		k := key(u)
		_, dup := calls[k]
		require.False(t, dup, "two calls read as %q", k)
		calls[k] = codexLiveCall{use: u, result: r}
	}
	return calls
}

// codexBasicRunKey names a basic_run.ndjson call by what the capture prompt
// asks for: the command it ends with, whatever shell wraps it on the
// capturing host, or the file it writes.
func codexBasicRunKey(t *testing.T) func(ToolUseEvent) string {
	return func(u ToolUseEvent) string {
		var args struct {
			Command  string `json:"command"`
			FilePath string `json:"file_path"`
		}
		require.NoError(t, json.Unmarshal([]byte(u.Arguments), &args), "call %q", u.ID)
		cmd := strings.TrimRight(args.Command, `'"`)
		for _, want := range []string{"ls .", "cat hello.txt"} {
			if strings.HasSuffix(cmd, want) {
				return u.Name + " " + want
			}
		}
		return u.Name + " " + args.FilePath
	}
}

func TestParseCodexStream_ToolCallsFromLiveCapture(t *testing.T) {
	t.Parallel()

	before := time.Now()
	events, _ := collectCodexEvents(t, "basic_run.ndjson")
	calls := codexLiveCalls(t, events, before, codexBasicRunKey(t))
	require.Len(t, calls, 3, "one use per call: fullsend.tool_calls counts these")
	for _, c := range calls {
		assert.False(t, c.result.IsError, c.use.ID)
		assert.False(t, c.result.Partial, c.use.ID)
	}

	ls, ok := calls["Bash ls ."]
	require.True(t, ok, "the capture lists the directory: %v", calls)
	assert.Equal(t, "raw.ndjson\n", ls.result.Result, "aggregated_output is the result")
	assert.NotContains(t, ls.use.Summary, "raw.ndjson", "successful output stays out of the summary")

	write, ok := calls["Write /sandbox/workspace/repo/hello.txt"]
	require.True(t, ok, "the capture writes hello.txt: %v", calls)
	assert.JSONEq(t, `{"file_path":"/sandbox/workspace/repo/hello.txt"}`, write.use.Arguments)
	assert.Empty(t, write.result.Result, "a file change carries no output: the result only closes the call")

	cat, ok := calls["Bash cat hello.txt"]
	require.True(t, ok, "the capture reads hello.txt back: %v", calls)
	assert.Equal(t, "hi\n", cat.result.Result)
}

func TestParseCodexStream_McpCallsFromLiveCapture(t *testing.T) {
	t.Parallel()

	before := time.Now()
	events, threadID := collectCodexEvents(t, "mcp_tool_call.ndjson")
	// Asserted by shape, as in TestParseCodexStream_BasicRun: a re-capture
	// brings a new thread id, and may bring other item ids and order, so
	// each call is read by its tool name.
	assert.Regexp(t, `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`, threadID)
	calls := codexLiveCalls(t, events, before, func(u ToolUseEvent) string { return u.Name })
	require.Len(t, calls, 3)
	for _, c := range calls {
		assert.False(t, c.result.Partial, c.use.Name)
	}
	lookup, fail, broken := calls["mcp__stub__lookup"], calls["mcp__stub__fail"], calls["mcp__stub__broken"]
	require.NotEmpty(t, lookup.use.ID, "the capture calls lookup: %v", calls)
	require.NotEmpty(t, fail.use.ID, "the capture calls fail: %v", calls)
	require.NotEmpty(t, broken.use.ID, "the capture calls broken: %v", calls)
	assert.JSONEq(t, `{"key":"alpha"}`, lookup.use.Arguments, "MCP arguments pass through as the wire carried them")
	assert.JSONEq(t, `{"key":"beta"}`, fail.use.Arguments)
	assert.JSONEq(t, `{"key":"gamma"}`, broken.use.Arguments)

	// Success: result.content text, no error.
	assert.Equal(t, "value for alpha: 42", lookup.result.Result)
	assert.False(t, lookup.result.IsError)
	assert.Empty(t, lookup.use.Summary, "a successful MCP call surfaces no payload")

	// A result the tool flagged isError: status failed, the text in result,
	// error null.
	assert.Equal(t, "backend unavailable for beta", fail.result.Result)
	assert.True(t, fail.result.IsError)
	assert.Equal(t, "failed", fail.use.Summary,
		"the tool's own text stays out of the summary, which is cut before full redaction")

	// A JSON-RPC error: result null, the message in error.
	assert.True(t, broken.result.IsError)
	assert.Contains(t, broken.result.Result, "handler crashed on gamma")
	assert.Contains(t, broken.use.Summary, "tool call failed for `stub/broken`")

	result := codexOnlyResult(t, events)
	assert.False(t, result.IsError, "failed tool calls do not fail the turn")
	assert.Equal(t, 1, result.NumTurns)
}

func TestParseCodexStream_ToolResultsForEveryItemKind(t *testing.T) {
	t.Parallel()

	events, _ := collectCodexEvents(t, "mcp_and_file_change.ndjson")
	uses, results := codexToolPairs(t, events)
	require.Len(t, uses, 10)
	require.Len(t, results, 10)

	type want struct {
		id, args, result string
		isError          bool
	}
	for i, w := range []want{
		{"item_1#0", `{"file_path":"/sandbox/workspace/repo/new.go"}`, "", false},
		{"item_1#1", `{"file_path":"/sandbox/workspace/repo/main.go"}`, "", false},
		{"item_1#2", `{"file_path":"/sandbox/workspace/repo/old.go"}`, "", false},
		{"item_2", `{"file_path":"/sandbox/workspace/repo/locked.go"}`, "", true},
		{"item_3", `{"number":6920}`, "issue body", false},
		{"item_4", `{}`, "server not reachable", true},
		{"item_5", `{"query":"codex exec json event schema"}`, "", false},
		{"item_6", "", "", false},
		{"item_8", `{"command":"rm -rf /"}`, "", true},
		{"item_9", `{"command":"go test ./...\n  -run TestCodex"}`, "ok\tgithub.com/fullsend-ai/fullsend/internal/runtime\t0.4s\n", false},
	} {
		assert.Equal(t, w.id, uses[i].ID, "call %d", i)
		if w.args == "" {
			assert.Empty(t, uses[i].Arguments, "call %s", w.id)
		} else {
			assert.JSONEq(t, w.args, uses[i].Arguments, "call %s", w.id)
		}
		assert.Equal(t, w.result, results[i].Result, "call %s", w.id)
		assert.Equal(t, w.isError, results[i].IsError, "call %s", w.id)
	}

	// The fan-out shares item_1's item.started; item_2 had none.
	assert.False(t, uses[0].StartedAt.IsZero())
	assert.Equal(t, uses[0].StartedAt, uses[2].StartedAt, "one patch, one start")
	assert.True(t, uses[3].StartedAt.IsZero(), "no item.started: the tracker falls back to its own receipt")
}

func TestParseCodexStream_ToolResultEdgeCases(t *testing.T) {
	t.Parallel()

	parse := func(t *testing.T, lines ...string) ([]ToolUseEvent, []ToolResultEvent) {
		t.Helper()
		var events []AgentEvent
		_, err := parseCodexStream(strings.NewReader(strings.Join(lines, "\n")+"\n"), func(evt AgentEvent) {
			events = append(events, evt)
		})
		require.NoError(t, err)
		return codexToolPairs(t, events)
	}

	t.Run("a non-zero exit on a completed command is a failed call", func(t *testing.T) {
		t.Parallel()
		_, results := parse(t, `{"type":"item.completed","item":{"id":"c1","type":"command_execution","command":"false","aggregated_output":"","exit_code":1,"status":"completed"}}`)
		require.Len(t, results, 1)
		assert.True(t, results[0].IsError)
	})

	t.Run("a failed command keeps its output as the result", func(t *testing.T) {
		t.Parallel()
		events, _ := collectCodexEvents(t, "turn_failed.ndjson")
		_, results := codexToolPairs(t, events)
		require.Len(t, results, 1)
		assert.True(t, results[0].IsError)
		assert.Equal(t, "go: build failed\nexit status 1\n", results[0].Result)
	})

	t.Run("an item with no id yields a use but no result", func(t *testing.T) {
		t.Parallel()
		uses, results := parse(t, `{"type":"item.completed","item":{"type":"command_execution","command":"ls","aggregated_output":"a\n","exit_code":0,"status":"completed"}}`)
		require.Len(t, uses, 1, "the call still counts")
		assert.Empty(t, uses[0].ID)
		assert.Empty(t, results, "a result with no id could not correlate with anything")
	})

	t.Run("a non-text MCP block marks the result partial", func(t *testing.T) {
		t.Parallel()
		_, results := parse(t, `{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"s","tool":"t","arguments":null,"result":{"content":[{"type":"text","text":"caption"},{"type":"image","data":"iVBOR","mimeType":"image/png"}],"structured_content":null},"error":null,"status":"completed"}}`)
		require.Len(t, results, 1)
		assert.Equal(t, "caption", results[0].Result)
		assert.True(t, results[0].Partial)
		assert.False(t, results[0].IsError)
	})

	t.Run("MCP structured_content is not recorded, only marked", func(t *testing.T) {
		t.Parallel()
		_, results := parse(t, `{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"s","tool":"t","arguments":null,"result":{"content":[],"structured_content":{"value":"42","key":"alpha","hits":3}},"error":null,"status":"completed"}}`)
		require.Len(t, results, 1)
		assert.Empty(t, results[0].Result, "a value without its key can hide a secret from the redactor")
		assert.True(t, results[0].Partial, "the result is not the whole of what codex sent")
		assert.False(t, results[0].IsError)
	})

	t.Run("an empty MCP structured_content still replaces the text", func(t *testing.T) {
		t.Parallel()
		// Codex sends the model any structured_content that is not null, {}
		// and {"k":null} included, in place of the text blocks.
		for _, tc := range []struct{ content, structured string }{
			{`[]`, `{}`},
			{`[{"type":"text","text":"real answer"}]`, `{}`},
			{`[{"type":"text","text":"real answer"}]`, `[]`},
			{`[{"type":"text","text":"real answer"}]`, `{"k":null}`},
		} {
			_, results := parse(t, `{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"s","tool":"t","arguments":null,"result":{"content":`+tc.content+`,"structured_content":`+tc.structured+`},"error":null,"status":"completed"}}`)
			require.Len(t, results, 1, tc.structured)
			assert.True(t, results[0].Partial, "the model saw %s, not the text", tc.structured)
		}
	})

	t.Run("a null MCP structured_content leaves the text whole", func(t *testing.T) {
		t.Parallel()
		_, results := parse(t, `{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"s","tool":"t","arguments":null,"result":{"content":[{"type":"text","text":"real answer"}],"structured_content":null},"error":null,"status":"completed"}}`)
		require.Len(t, results, 1)
		assert.Equal(t, "real answer", results[0].Result)
		assert.False(t, results[0].Partial)
	})

	t.Run("an empty MCP structured_content repeated by the text leaves it whole", func(t *testing.T) {
		t.Parallel()
		_, results := parse(t, `{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"s","tool":"t","arguments":null,"result":{"content":[{"type":"text","text":"{}"}],"structured_content":{}},"error":null,"status":"completed"}}`)
		require.Len(t, results, 1)
		assert.Equal(t, "{}", results[0].Result)
		assert.False(t, results[0].Partial)
	})

	t.Run("MCP structured_content beside a text block leaves the result whole", func(t *testing.T) {
		t.Parallel()
		_, results := parse(t, `{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"s","tool":"t","arguments":null,"result":{"content":[{"type":"text","text":"{\"key\":\"alpha\"}"}],"structured_content":{"key":"alpha"}},"error":null,"status":"completed"}}`)
		require.Len(t, results, 1)
		assert.Equal(t, `{"key":"alpha"}`, results[0].Result, "the text block the MCP spec asks servers to send alongside")
		assert.False(t, results[0].Partial)
	})

	t.Run("MCP structured_content that the text does not repeat marks the result partial", func(t *testing.T) {
		t.Parallel()
		for _, text := range []string{`done`, `{\"key\":\"beta\"}`, `{\"key\":\"alpha\",\"more\":1}`} {
			_, results := parse(t, `{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"s","tool":"t","arguments":null,"result":{"content":[{"type":"text","text":"`+text+`"}],"structured_content":{"key":"alpha"}},"error":null,"status":"completed"}}`)
			require.Len(t, results, 1, text)
			assert.True(t, results[0].Partial, "codex gave the model a value the record does not hold: %s", text)
		}
	})

	t.Run("web search results are not recorded, only marked", func(t *testing.T) {
		t.Parallel()
		_, results := parse(t, `{"type":"item.completed","item":{"id":"w1","type":"web_search","query":"q","action":{"type":"search","query":"q"},"results":[{"title":"First","url":"https://example.com/a"}]}}`)
		require.Len(t, results, 1)
		assert.Empty(t, results[0].Result, "no capture shows the shape of results")
		assert.True(t, results[0].Partial, "the result is not the whole of what codex sent")
		assert.False(t, results[0].IsError)
	})

	t.Run("an item codex completed while still in progress gets no result", func(t *testing.T) {
		t.Parallel()
		// What reconcile_unfinished_started_items writes when a turn ends
		// with the call still running.
		for _, item := range []string{
			`{"id":"c1","type":"command_execution","command":"sleep 60","aggregated_output":"","exit_code":null,"status":"in_progress"}`,
			`{"id":"c1","type":"mcp_tool_call","server":"s","tool":"t","arguments":{},"result":null,"error":null,"status":"in_progress"}`,
			`{"id":"c1","type":"file_change","changes":[{"path":"/a","kind":"add"},{"path":"/b","kind":"update"}],"status":"in_progress"}`,
			`{"id":"c1","type":"collab_tool_call","tool":"wait","sender_thread_id":"t0","receiver_thread_ids":["t1"],"agents_states":{},"status":"in_progress"}`,
		} {
			// Not parse: its pairing check is what this case breaks.
			var uses []ToolUseEvent
			var results []ToolResultEvent
			_, err := parseCodexStream(strings.NewReader(
				`{"type":"item.started","item":`+item+"}\n"+
					`{"type":"item.completed","item":`+item+"}\n"), func(evt AgentEvent) {
				switch e := evt.(type) {
				case ToolUseEvent:
					uses = append(uses, e)
				case ToolResultEvent:
					results = append(results, e)
				}
			})
			require.NoError(t, err)
			require.NotEmpty(t, uses, item)
			for _, u := range uses {
				assert.True(t, strings.HasPrefix(u.ID, "c1"), item)
				assert.False(t, u.StartedAt.IsZero(), item)
			}
			assert.Empty(t, results, "the tool never answered: %s", item)
		}
	})

	t.Run("an item reconciled at turn end with a finished snapshot keeps its result", func(t *testing.T) {
		t.Parallel()
		// reconcile_unfinished_started_items emits the snapshot's copy, so a
		// call that finished without its own item.completed arrives completed
		// just before turn.completed.
		uses, results := parse(t,
			`{"type":"item.started","item":{"id":"c1","type":"command_execution","command":"ls","aggregated_output":"","exit_code":null,"status":"in_progress"}}`,
			`{"type":"item.completed","item":{"id":"c1","type":"command_execution","command":"ls","aggregated_output":"a\n","exit_code":0,"status":"completed"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}`)
		require.Len(t, uses, 1)
		require.Len(t, results, 1)
		assert.Equal(t, "a\n", results[0].Result)
		assert.False(t, results[0].IsError)
	})

	t.Run("an item that never gets an item.completed is no call", func(t *testing.T) {
		t.Parallel()
		// Missing from the turn snapshot, or mapping to nothing there (an
		// interrupted collab_tool_call): codex writes no item.completed.
		uses, results := parse(t,
			`{"type":"item.started","item":{"id":"a1","type":"collab_tool_call","tool":"wait","sender_thread_id":"t0","receiver_thread_ids":["t1"],"agents_states":{},"status":"in_progress"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1}}`)
		assert.Empty(t, uses)
		assert.Empty(t, results)
	})

	t.Run("a web search without results closes with an empty result", func(t *testing.T) {
		t.Parallel()
		for _, results := range []string{``, `,"results":null`, `,"results":[]`} {
			_, got := parse(t, `{"type":"item.completed","item":{"id":"w1","type":"web_search","query":"q","action":{"type":"search","query":"q"}`+results+`}}`)
			require.Len(t, got, 1, "results%s", results)
			assert.Empty(t, got[0].Result, "results%s", results)
			assert.False(t, got[0].Partial, "results%s", results)
		}
	})

	t.Run("null MCP arguments are no arguments", func(t *testing.T) {
		t.Parallel()
		uses, _ := parse(t, `{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"s","tool":"t","arguments":null,"result":null,"error":null,"status":"completed"}}`)
		require.Len(t, uses, 1)
		assert.Empty(t, uses[0].Arguments)
	})

	t.Run("an MCP result in an unknown shape costs the output, not the call", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, result, text string
			isError            bool
		}{
			{"a string result", `"unexpected"`, "", false},
			{"content that is not an array", `{"content":"x"}`, "", false},
			{"a block that is not an object", `{"content":["x",{"type":"text","text":"ok"}]}`, "ok", false},
			{"a block whose text is not a string", `{"content":[{"type":"text","text":5},{"type":"text","text":"ok"}]}`, "ok", false},
			{"an unknown shape on a failed call", `["x"]`, "", true},
		} {
			status := "completed"
			if tc.isError {
				status = "failed"
			}
			uses, results := parse(t, `{"type":"item.completed","item":{"id":"m1","type":"mcp_tool_call","server":"s","tool":"t","arguments":{"k":"v"},"result":`+tc.result+`,"error":null,"status":"`+status+`"}}`)
			require.Len(t, uses, 1, tc.name)
			assert.Equal(t, "mcp__s__t", uses[0].Name, tc.name)
			assert.JSONEq(t, `{"k":"v"}`, uses[0].Arguments, tc.name)
			require.Len(t, results, 1, tc.name)
			assert.Equal(t, tc.text, results[0].Result, tc.name)
			assert.True(t, results[0].Partial, "%s: what was skipped marks the result partial", tc.name)
			assert.Equal(t, tc.isError, results[0].IsError, tc.name)
		}
	})

	t.Run("a web_search call carries its item id, not the search's raw id", func(t *testing.T) {
		t.Parallel()
		// codex writes the item's id first and the search's own id after it
		// (ThreadItem flattens WebSearchItem, which has an id field).
		for _, raw := range []string{`"ws_0a1b2c3d4e5f"`, `""`} {
			item := `{"id":"item_7","type":"web_search","id":` + raw + `,"query":"q","action":{"type":"search","query":"q"}}`
			var events []AgentEvent
			_, err := parseCodexStream(strings.NewReader(
				`{"type":"item.started","item":`+item+"}\n"+
					`{"type":"item.completed","item":`+item+"}\n"),
				func(evt AgentEvent) { events = append(events, evt) })
			require.NoError(t, err)
			uses, results := codexToolPairs(t, events)
			require.Len(t, uses, 1, "raw id %s", raw)
			assert.Equal(t, "item_7", uses[0].ID, "raw id %s", raw)
			assert.False(t, uses[0].StartedAt.IsZero(), "raw id %s: the item.started is matched by the item id", raw)
			require.Len(t, results, 1, "raw id %s", raw)
		}
	})

	t.Run("a failed patch that names no file still closes its call", func(t *testing.T) {
		t.Parallel()
		uses, results := parse(t, `{"type":"item.completed","item":{"id":"p1","type":"file_change","changes":[],"status":"failed"}}`)
		require.Len(t, uses, 1)
		assert.Equal(t, "p1", uses[0].ID)
		require.Len(t, results, 1)
		assert.True(t, results[0].IsError)
	})

	t.Run("a repeated item.started keeps the first instant", func(t *testing.T) {
		t.Parallel()
		started := `{"type":"item.started","item":{"id":"c1","type":"command_execution","command":"ls","aggregated_output":"","exit_code":null,"status":"in_progress"}}`
		stream := started + "\n" + started + "\n" +
			`{"type":"item.completed","item":{"id":"c1","type":"command_execution","command":"ls","aggregated_output":"","exit_code":0,"status":"completed"}}` + "\n"
		// Each reading of the clock is a second later than the last, so
		// the two item.started lines get different instants.
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		reads := 0
		now := func() time.Time {
			reads++
			return t0.Add(time.Duration(reads-1) * time.Second)
		}
		var events []AgentEvent
		_, err := parseCodexStreamAt(strings.NewReader(stream), func(evt AgentEvent) { events = append(events, evt) }, now)
		require.NoError(t, err)
		uses, _ := codexToolPairs(t, events)
		require.Len(t, uses, 1)
		assert.Equal(t, t0, uses[0].StartedAt,
			"the second item.started does not restamp the call")
	})
}

func TestCodexFirstID_TakesTheFirstTopLevelID(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ raw, want string }{
		{`{"id":"item_5","type":"web_search","id":"ws_1"}`, "item_5"},
		{`{"type":"command_execution","id":"item_2"}`, "item_2"},
		{`{"type":"x","nested":{"id":"inner"},"id":"item_3"}`, "item_3"},
		{`{"id":"","id":"ws_1"}`, ""},
		{`{"id":5}`, ""},
		{`{"type":"x"}`, ""},
		{`["item_1"]`, ""},
		{``, ""},
	} {
		assert.Equal(t, tc.want, codexFirstID(json.RawMessage(tc.raw)), tc.raw)
	}
}

func TestCodexHasValue_FindsAnyScalar(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, raw string
		want      bool
	}{
		{"absent", ``, false},
		{"null", `null`, false},
		{"empty containers", `[{}, [], null]`, false},
		{"a number alone", `[7]`, true},
		{"false", `{"ok":false}`, true},
		{"an empty string", `[""]`, true},
		{"nested", `{"a":[],"b":{"x":[null,"1"]}}`, true},
		{"not JSON", `{`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, codexHasValue(json.RawMessage(tc.raw)))
		})
	}
}

func TestCodexTextIsValue_ComparesAsJSON(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, text, raw string
		want            bool
	}{
		{"the same object", `{"a":1,"b":["x"]}`, `{"a":1,"b":["x"]}`, true},
		{"spacing and key order", "{ \"b\": [\"x\"],\n \"a\": 1 }", `{"a":1,"b":["x"]}`, true},
		{"a different value", `{"a":2}`, `{"a":1}`, false},
		{"an extra field", `{"a":1,"b":2}`, `{"a":1}`, false},
		{"1 and 1.0", `{"a":1.0}`, `{"a":1}`, false},
		{"plain text", `done`, `{"a":1}`, false},
		{"two values", `{"a":1}{"a":1}`, `{"a":1}`, false},
		{"a trailing ]", `{"a":1}]`, `{"a":1}`, false},
		{"a trailing }", `{}}`, `{}`, false},
		{"a trailing comma", `[1],`, `[1]`, false},
		{"trailing space", "{\"a\":1}\n ", `{"a":1}`, true},
		{"empty text", ``, `{"a":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, codexTextIsValue(tc.text, json.RawMessage(tc.raw)))
		})
	}
}

// --- redaction --------------------------------------------------------------

func TestCodexSummaries_RedactSecrets(t *testing.T) {
	t.Parallel()

	// A token in the command, in a failed command's output, and in a search
	// query must not reach the renderer or the CI annotations.
	token := "ghp_" + strings.Repeat("a", 36)
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"item.completed","item":{"id":"i0","type":"command_execution","command":"curl -H 'Authorization: Bearer ` + token +
			`' https://api.example","aggregated_output":"denied for ` + token + `","exit_code":22,"status":"failed"}}`,
		`{"type":"item.completed","item":{"id":"i1","type":"web_search","query":"` + token + `","action":{"type":"search"}}}`,
		`{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}`,
	}, "\n")

	var events []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	for _, tool := range codexEventsOfType[ToolUseEvent](events) {
		assert.NotContains(t, tool.Summary, token, "tool summary leaked a secret: %s", tool.Name)
	}
}

func TestCodexOutputTail(t *testing.T) {
	t.Parallel()

	assert.Empty(t, codexOutputTail(""))
	assert.Equal(t, "hello", codexOutputTail("  hello\n"))

	long := strings.Repeat("a", codexOutputTailMax) + "TAIL"
	got := codexOutputTail(long)
	assert.True(t, strings.HasPrefix(got, "…"), "the head is dropped, not the tail")
	assert.True(t, strings.HasSuffix(got, "TAIL"))

	assert.Equal(t, "(output too large to summarize)",
		codexOutputTail(strings.Repeat("z", codexOutputScanMax+1)),
		"an unbounded output is dropped rather than cut before redaction")
}

func TestCodexCommandSummary_Branches(t *testing.T) {
	t.Parallel()

	exit := func(n int) *int { return &n }

	tests := []struct {
		name string
		item codexCommandExecutionItem
		want string
	}{
		{
			name: "completed with a non-zero exit still reports it",
			item: codexCommandExecutionItem{
				Command: "grep -q needle file", AggregatedOutput: "", ExitCode: exit(1), Status: "completed",
			},
			want: "$ grep -q needle file (exit 1)",
		},
		{
			name: "failed without an exit code says so",
			item: codexCommandExecutionItem{
				Command: "timeout 1 sleep 5", AggregatedOutput: "killed\n", ExitCode: nil, Status: "failed",
			},
			want: "$ timeout 1 sleep 5 (failed: killed)",
		},
		{
			name: "failed with an exit code keeps the failure visible",
			item: codexCommandExecutionItem{
				Command: "make build", AggregatedOutput: "boom\n", ExitCode: exit(1), Status: "failed",
			},
			want: "$ make build (failed (exit 1): boom)",
		},
		{
			// A failed item that reports exit 0 must not read as a success.
			name: "failed with exit 0 still says failed",
			item: codexCommandExecutionItem{
				Command: "flaky", AggregatedOutput: "", ExitCode: exit(0), Status: "failed",
			},
			want: "$ flaky (failed (exit 0))",
		},
		{
			name: "an empty command still carries its outcome",
			item: codexCommandExecutionItem{Command: "", ExitCode: nil, Status: "declined"},
			want: "blocked",
		},
		{
			name: "an unrecognized status is passed through",
			item: codexCommandExecutionItem{Command: "ls", Status: "abandoned"},
			want: "$ ls (abandoned)",
		},
		{
			name: "a still-running item reports the command alone",
			item: codexCommandExecutionItem{Command: "ls", Status: "in_progress"},
			want: "$ ls",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, codexCommandSummary(tt.item))
		})
	}
}

func TestCodexSummaries_AreCapped(t *testing.T) {
	t.Parallel()

	longPath := "/sandbox/workspace/repo/" + strings.Repeat("d/", maxPathDisplay) + "f.go"
	capped := codexCapPath(longPath)
	assert.True(t, strings.HasSuffix(capped, "…"))
	assert.Equal(t, maxPathDisplay+1, len([]rune(capped)), "one ellipsis rune, as claude and pi use")

	longQuery := strings.Repeat("q", maxPatternDisplay+40)
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"item.completed","item":{"id":"i0","type":"web_search","query":"` + longQuery + `","action":{"type":"search"}}}`,
		`{"type":"item.completed","item":{"id":"i1","type":"mcp_tool_call","server":"jira","tool":"search","arguments":{},"result":null,"error":null,"status":"failed"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}`,
	}, "\n")

	var events []AgentEvent
	_, err := parseCodexStream(strings.NewReader(stream), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	tools := codexEventsOfType[ToolUseEvent](events)
	require.Len(t, tools, 2)
	assert.Equal(t, "WebSearch", tools[0].Name)
	assert.Equal(t, maxPatternDisplay+1, len([]rune(tools[0].Summary)))
	assert.True(t, strings.HasSuffix(tools[0].Summary, "…"))

	// A failed MCP call with no error object still reports the failure.
	assert.Equal(t, "mcp__jira__search", tools[1].Name)
	assert.Equal(t, "failed", tools[1].Summary)
}

func TestCodexMcpToolName(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "mcp__github__get_issue", codexMcpToolName("github", "get_issue"))
	assert.Equal(t, "mcp__github", codexMcpToolName("github", ""))
	assert.Equal(t, "mcp__search", codexMcpToolName("", "search"))
	assert.Equal(t, "mcp", codexMcpToolName("", ""))

	// Names come off the wire and reach CI annotations; they are redacted.
	token := "ghp_" + strings.Repeat("b", 36)
	assert.NotContains(t, codexMcpToolName(token, "search"), token)
}

func TestCodexFileChangeTool(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "Write", codexFileChangeTool("add"))
	assert.Equal(t, "Edit", codexFileChangeTool("update"))
	assert.Equal(t, "Edit", codexFileChangeTool("delete"))
	assert.Equal(t, "Edit", codexFileChangeTool("rename_someday"))
}

// --- metrics ----------------------------------------------------------------

func TestApplyCodexMetrics(t *testing.T) {
	t.Parallel()

	events, _ := collectCodexEvents(t, "basic_run.ndjson")

	var metrics RunMetrics
	for _, evt := range events {
		applyCodexMetrics(&metrics, evt)
	}

	assert.Equal(t, 1, metrics.NumTurns)
	assert.Equal(t, 28665, metrics.InputTokens)
	assert.Equal(t, 271, metrics.OutputTokens)
	assert.Equal(t, 51, metrics.ReasoningTokens)
	assert.Equal(t, 0, metrics.CacheCreationInputTokens)
	assert.Equal(t, 50048, metrics.CacheReadInputTokens)
	assert.Equal(t, int32(3), metrics.ToolCalls.Load())

	// Left for the runner: the stream carries neither.
	assert.Zero(t, metrics.TotalCostUSD)
	assert.Empty(t, metrics.Model)

	assert.NotPanics(t, func() { applyCodexMetrics(nil, ResultEvent{}) })
}

func TestApplyCodexMetrics_CountsEveryFileChange(t *testing.T) {
	t.Parallel()

	events, _ := collectCodexEvents(t, "mcp_and_file_change.ndjson")

	var metrics RunMetrics
	for _, evt := range events {
		applyCodexMetrics(&metrics, evt)
	}
	// One tool call per change in a file_change item, plus the MCP, search,
	// collab and command items.
	assert.Equal(t, int32(10), metrics.ToolCalls.Load())
}

// --- capture detection and verdict ------------------------------------------

func TestIsCodexStreamCapture(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"basic_run.ndjson", "turn_failed.ndjson", "error_event.ndjson",
		"critical_error_only.ndjson", "mcp_and_file_change.ndjson",
		"malformed_line.ndjson", "truncated.ndjson", "unknown_types.ndjson",
	} {
		assert.True(t, isCodexStreamCapture(readCodexFixture(t, name)), "fixture %s", name)
	}

	assert.False(t, isCodexStreamCapture(nil))
	assert.False(t, isCodexStreamCapture([]byte(`{"type":"session","id":"ses_1","version":3}`)),
		"a pi capture is not a codex capture")

	// codex's own rollout session files use underscored inner names inside
	// session_meta/response_item/event_msg envelopes, so they must not match.
	rollout := `{"timestamp":"2026-09-02T11:58:53Z","type":"session_meta","payload":{"id":"t1"}}` + "\n" +
		`{"timestamp":"2026-09-02T11:58:54Z","type":"event_msg","payload":{"type":"item_completed"}}`
	assert.False(t, isCodexStreamCapture([]byte(rollout)),
		"rollout transcripts must not be mistaken for a --json capture")

	// A real item.updated line is a codex capture even when its text quotes
	// another event name — the top-level type is what decides.
	quoted := `{"type":"item.updated","item":{"id":"i0","type":"agent_message","text":"the type is \"turn.completed\""}}`
	assert.True(t, isCodexStreamCapture([]byte(quoted)))

	// The same quoted text in a line that is not a codex event does not match,
	// which the old substring scan could not distinguish.
	assert.False(t, isCodexStreamCapture(
		[]byte(`{"type":"log","message":"the type is \"turn.completed\""}`)))

	// Detection is structural, so a codex event name nested under another
	// envelope's key is not a codex capture either.
	assert.False(t, isCodexStreamCapture([]byte(`{"payload":{"type":"turn.completed"},"type":"event_msg"}`)),
		"a nested type must not be mistaken for a top-level event")
	assert.False(t, isCodexStreamCapture([]byte(`{"type":"wrapper","inner":{"type":"thread.started"}}`)))

	// A top-level "error" alone is too generic to identify a codex stream.
	assert.False(t, isCodexStreamCapture([]byte(`{"type":"error","message":"something else entirely"}`)),
		"error is a plausible type in unrelated JSONL")
	assert.True(t, isCodexStreamCapture([]byte(
		`{"type":"error","message":"x"}`+"\n"+`{"type":"turn.failed","error":{"message":"y"}}`)),
		"an error line alongside a codex event still identifies the stream")

	// A leading malformed line does not hide the stream.
	assert.True(t, isCodexStreamCapture([]byte("garbage\n"+`{"type":"thread.started","thread_id":"t1"}`)))

	// A hand-reformatted capture with spaces after the colon still matches.
	assert.True(t, isCodexStreamCapture([]byte(`{"type": "turn.completed", "usage": {}}`)))
}

func TestCodexStreamVerdict(t *testing.T) {
	t.Parallel()

	tests := []struct {
		fixture     string
		wantErr     bool
		subtype     string
		errContains string
	}{
		{fixture: "basic_run.ndjson"},
		{fixture: "error_event.ndjson"},
		{fixture: "mcp_and_file_change.ndjson"},
		{fixture: "malformed_line.ndjson"},
		{fixture: "unknown_types.ndjson"},
		{fixture: "turn_failed.ndjson", wantErr: true, subtype: codexSubtypeFailed, errContains: "429"},
		{
			fixture: "critical_error_only.ndjson", wantErr: true,
			subtype: codexSubtypeIncomplete, errContains: "401 Unauthorized",
		},
		{fixture: "truncated.ndjson", wantErr: true, subtype: codexSubtypeIncomplete},
	}

	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			t.Parallel()

			te, ok := codexStreamVerdict(readCodexFixture(t, tt.fixture), tt.fixture)
			require.True(t, ok)
			assert.Equal(t, tt.fixture, te.Source)
			assert.Equal(t, tt.wantErr, te.IsError)
			assert.Equal(t, tt.subtype, te.Subtype)
			if tt.errContains != "" {
				assert.Contains(t, te.ErrorMessage, tt.errContains)
			}

			// The path form must agree with the bytes form.
			fromPath, okPath := parseCodexTranscriptFile(codexFixturePath(tt.fixture))
			require.True(t, okPath)
			assert.Equal(t, te, fromPath)
		})
	}
}

func TestCodexStreamVerdict_RejectsNonCaptures(t *testing.T) {
	t.Parallel()

	_, ok := codexStreamVerdict([]byte("not a capture\n"), "x.ndjson")
	assert.False(t, ok)

	_, ok = parseCodexTranscriptFile(filepath.Join("testdata", "codex", "does-not-exist.ndjson"))
	assert.False(t, ok, "a missing file is not a verdict")
}

func TestCodexStreamVerdict_BoundsTheErrorMessage(t *testing.T) {
	t.Parallel()

	// piSummarize caps the message inside the parser and truncateError caps it
	// again on the way out; a runaway error must not flood the annotation.
	long := strings.Repeat("e", maxTranscriptErrorLength*2)
	stream := `{"type":"thread.started","thread_id":"t1"}` + "\n" +
		`{"type":"turn.failed","error":{"message":"` + long + `"}}`

	te, ok := codexStreamVerdict([]byte(stream), "output.jsonl")
	require.True(t, ok)
	assert.True(t, te.IsError)
	assert.LessOrEqual(t, len(te.ErrorMessage), piSummaryMax)
}
