package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loadPiFixture(t *testing.T, name string) *os.File {
	t.Helper()
	path := filepath.Join("testdata", "pi", name)
	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	return f
}

func collectPiEvents(t *testing.T, name string) ([]AgentEvent, string) {
	t.Helper()
	f := loadPiFixture(t, name)
	var events []AgentEvent
	sessionID, err := parsePiStream(f, func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)
	return events, sessionID
}

func TestParsePiStream_BasicRun(t *testing.T) {
	t.Parallel()

	events, sessionID := collectPiEvents(t, "basic_run.ndjson")

	assert.Equal(t, "ses_pi_abc123", sessionID)

	var inits []InitEvent
	var texts []TextEvent
	var tools []ToolUseEvent
	var tokens []TokensEvent
	var results []ResultEvent
	for _, evt := range events {
		switch e := evt.(type) {
		case InitEvent:
			inits = append(inits, e)
		case TextEvent:
			texts = append(texts, e)
		case ToolUseEvent:
			tools = append(tools, e)
		case TokensEvent:
			tokens = append(tokens, e)
		case ResultEvent:
			results = append(results, e)
		}
	}

	// Model comes from the assistant message, not the session header.
	require.Len(t, inits, 1)
	assert.Equal(t, "claude-sonnet-4-20250514", inits[0].Model)
	assert.Empty(t, inits[0].Version, "CLI version is not on the --mode json wire")

	require.Len(t, texts, 1)
	assert.Equal(t, "I'll list the files for you.", texts[0].Text)

	require.Len(t, tools, 1)
	assert.Equal(t, "bash", tools[0].Name)
	assert.Equal(t, "$ ls", tools[0].Summary, "summary comes from the call's arguments, not its output")

	require.Len(t, tokens, 1)
	assert.Equal(t, 100, tokens[0].InputTokens)
	assert.Equal(t, 50, tokens[0].OutputTokens)
	assert.Equal(t, 80, tokens[0].CacheRead)
	assert.Equal(t, 20, tokens[0].CacheWrite)

	require.Len(t, results, 1)
	assert.Equal(t, 1, results[0].NumTurns)
	assert.InDelta(t, 0.015, results[0].TotalCostUSD, 0.001)
	assert.False(t, results[0].IsError)
	assert.Equal(t, "stop", results[0].Subtype)
	assert.Equal(t, 100, results[0].InputTokens)
	assert.Equal(t, 50, results[0].OutputTokens)

	_, isResult := events[len(events)-1].(ResultEvent)
	assert.True(t, isResult, "ResultEvent should be the last event")
}

func TestParsePiStream_ErrorRun(t *testing.T) {
	t.Parallel()

	events, sessionID := collectPiEvents(t, "error_run.ndjson")

	assert.Equal(t, "ses_pi_err456", sessionID)

	var errEvents []ErrorEvent
	var tools []ToolUseEvent
	var results []ResultEvent
	for _, evt := range events {
		switch e := evt.(type) {
		case ErrorEvent:
			errEvents = append(errEvents, e)
		case ToolUseEvent:
			tools = append(tools, e)
		case ResultEvent:
			results = append(results, e)
		}
	}

	require.Len(t, tools, 1)
	assert.Equal(t, "edit", tools[0].Name)
	assert.Equal(t, "/nonexistent: file not found", tools[0].Summary,
		"failed tool keeps its argument context and appends the error text")

	require.Len(t, errEvents, 1)
	assert.Equal(t, "error", errEvents[0].ErrorType)
	assert.Equal(t, "quota exhausted", errEvents[0].Message)

	require.Len(t, results, 1)
	assert.True(t, results[0].IsError)
	assert.Equal(t, "quota exhausted", results[0].ErrorMessage)
	assert.Equal(t, "error", results[0].Subtype)
	assert.Equal(t, 1, results[0].NumTurns)
	assert.Equal(t, 50, results[0].InputTokens)
	assert.Equal(t, 10, results[0].OutputTokens)
	assert.Equal(t, 40, results[0].CacheReadInputTokens)
	assert.Equal(t, 5, results[0].CacheCreationInputTokens)
}

func TestParsePiStream_Reasoning(t *testing.T) {
	t.Parallel()

	events, _ := collectPiEvents(t, "reasoning_run.ndjson")

	var thinking []ThinkingEvent
	var texts []TextEvent
	var tokens []TokensEvent
	var results []ResultEvent
	for _, evt := range events {
		switch e := evt.(type) {
		case ThinkingEvent:
			thinking = append(thinking, e)
		case TextEvent:
			texts = append(texts, e)
		case TokensEvent:
			tokens = append(tokens, e)
		case ResultEvent:
			results = append(results, e)
		}
	}

	require.Len(t, thinking, 1)
	assert.Equal(t, "Let me think about the best approach...", thinking[0].Text)

	require.Len(t, texts, 1)
	assert.Equal(t, "Here is my answer.", texts[0].Text)

	require.Len(t, tokens, 1)
	assert.Equal(t, 50, tokens[0].ReasoningTokens, "reasoning tokens should be captured per-message")
	assert.Equal(t, 200, tokens[0].InputTokens)
	assert.Equal(t, 100, tokens[0].OutputTokens)

	require.Len(t, results, 1)
	assert.Equal(t, 50, results[0].ReasoningTokens, "reasoning tokens should appear in ResultEvent")
}

func TestParsePiStream_MultiStep(t *testing.T) {
	t.Parallel()

	events, _ := collectPiEvents(t, "multi_step.ndjson")

	var tokens []TokensEvent
	var results []ResultEvent
	for _, evt := range events {
		switch e := evt.(type) {
		case TokensEvent:
			tokens = append(tokens, e)
		case ResultEvent:
			results = append(results, e)
		}
	}

	require.Len(t, tokens, 2)
	assert.Equal(t, 100, tokens[0].InputTokens)
	assert.Equal(t, 30, tokens[0].OutputTokens)
	assert.Equal(t, 200, tokens[1].InputTokens)
	assert.Equal(t, 70, tokens[1].OutputTokens)

	require.Len(t, results, 1)
	assert.Equal(t, 2, results[0].NumTurns)
	assert.InDelta(t, 0.03, results[0].TotalCostUSD, 0.001)
	assert.Equal(t, 300, results[0].InputTokens)
	assert.Equal(t, 100, results[0].OutputTokens)
	assert.Equal(t, 240, results[0].CacheReadInputTokens)
	assert.Equal(t, 35, results[0].CacheCreationInputTokens)
	assert.False(t, results[0].IsError)
}

func TestParsePiStream_Malformed(t *testing.T) {
	t.Parallel()

	events, sessionID := collectPiEvents(t, "malformed.ndjson")

	assert.Equal(t, "ses_pi_mal", sessionID)

	var texts []TextEvent
	var results []ResultEvent
	for _, evt := range events {
		switch e := evt.(type) {
		case TextEvent:
			texts = append(texts, e)
		case ResultEvent:
			results = append(results, e)
		}
	}

	require.Len(t, texts, 1)
	assert.Equal(t, "valid line", texts[0].Text)

	require.Len(t, results, 1)
	assert.Equal(t, 1, results[0].NumTurns)
	assert.False(t, results[0].IsError)
}

func TestParsePiStream_Empty(t *testing.T) {
	t.Parallel()

	events, sessionID := collectPiEvents(t, "empty.ndjson")

	assert.Empty(t, sessionID)

	require.Len(t, events, 1)
	result, ok := events[0].(ResultEvent)
	require.True(t, ok)
	assert.True(t, result.IsError)
	assert.Equal(t, 0, result.NumTurns)
	assert.Equal(t, "incomplete", result.Subtype)
}

func TestParsePiStream_Truncated(t *testing.T) {
	t.Parallel()

	events, sessionID := collectPiEvents(t, "truncated.ndjson")

	assert.Equal(t, "ses_pi_trunc", sessionID)

	var results []ResultEvent
	for _, evt := range events {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	}

	require.Len(t, results, 1)
	assert.Equal(t, 1, results[0].NumTurns)
	assert.InDelta(t, 0.015, results[0].TotalCostUSD, 0.001)
	assert.True(t, results[0].IsError, "missing agent_end is incomplete, not success")
	assert.Equal(t, "incomplete", results[0].Subtype)
	assert.Equal(t, 100, results[0].InputTokens)
	assert.Equal(t, 50, results[0].OutputTokens)
	assert.Equal(t, 80, results[0].CacheReadInputTokens)
	assert.Equal(t, 20, results[0].CacheCreationInputTokens)
}

func TestParsePiStream_SessionID(t *testing.T) {
	t.Parallel()

	input := `{"type":"session","version":3,"id":"ses_first","timestamp":"2026-08-14T12:00:00.000Z","cwd":"/tmp"}
{"type":"message_update","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"totalTokens":15,"cost":{"total":0.01}},"assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"hello"}}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}],"willRetry":false}
`
	var events []AgentEvent
	sessionID, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)
	assert.Equal(t, "ses_first", sessionID)
	assert.Len(t, events, 4) // InitEvent + TextEvent + TokensEvent + ResultEvent
}

// TestParsePiStream_CostMissing: a stream where one message was priced and
// another used tokens for a cost of 0, such as after a fallback to a model
// with no price, is partial (#10006).
func TestParsePiStream_CostMissing(t *testing.T) {
	t.Parallel()

	msg := func(usage string) string {
		return `{"type":"message_end","message":{"role":"assistant","model":"m","usage":` + usage + `,"stopReason":"stop"}}` + "\n"
	}
	const agentEnd = `{"type":"agent_end","messages":[],"willRetry":false}` + "\n"
	priced := msg(`{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.25}}`)
	unpriced := msg(`{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0}}`)
	empty := msg(`{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"cost":{"total":0}}`)
	for _, tc := range []struct {
		name              string
		input             string
		reported, missing bool
	}{
		{"every message priced", priced + priced + agentEnd, true, false},
		{"a priced and an unpriced message", priced + unpriced + agentEnd, true, true},
		{"an unpriced and a priced message", unpriced + priced + agentEnd, true, true},
		{"a priced message and one that used no tokens", priced + empty + agentEnd, true, false},
		{"only unpriced messages", unpriced + unpriced + agentEnd, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var results []ResultEvent
			_, err := parsePiStream(strings.NewReader(tc.input), func(evt AgentEvent) {
				if r, ok := evt.(ResultEvent); ok {
					results = append(results, r)
				}
			})
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tc.reported, results[0].CostReported)
			assert.Equal(t, tc.missing, results[0].CostMissing)
		})
	}
}

// TestParsePiStream_CostReported: pi reports a cost when an assistant
// message's cost is above 0, or carries a cost object for no tokens. A cost
// of 0 for tokens the model used, as for a model with no price, no cost
// object, and no assistant message report none (#10006).
func TestParsePiStream_CostReported(t *testing.T) {
	t.Parallel()

	end := func(usage string) string {
		return `{"type":"message_end","message":{"role":"assistant","model":"m","usage":` + usage + `,"stopReason":"stop"}}` + "\n" +
			`{"type":"agent_end","messages":[],"willRetry":false}` + "\n"
	}
	for _, tc := range []struct {
		name     string
		input    string
		cost     float64
		reported bool
	}{
		{"a cost", end(`{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.25}}`), 0.25, true},
		{"a cost of 0 for no tokens", end(`{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"cost":{"total":0}}`), 0, true},
		// pi prices from its model list, so a model with no price there
		// gets 0 for tokens it did use, as does one priced at $0.
		{"a cost of 0 for tokens: an unpriced or a free model", end(`{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0}}`), 0, false},
		{"a cost of 0 for reasoning tokens only", end(`{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"reasoning":8,"cost":{"total":0}}`), 0, false},
		// Defensive: the pinned pi always sends a cost object.
		{"no cost object", end(`{"input":10,"output":5,"cacheRead":0,"cacheWrite":0}`), 0, false},
		{"no assistant message", `{"type":"agent_end","messages":[],"willRetry":false}` + "\n", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var results []ResultEvent
			_, err := parsePiStream(strings.NewReader(tc.input), func(evt AgentEvent) {
				if r, ok := evt.(ResultEvent); ok {
					results = append(results, r)
				}
			})
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tc.cost, results[0].TotalCostUSD)
			assert.Equal(t, tc.reported, results[0].CostReported)
		})
	}
}

func TestParsePiStream_ReadError(t *testing.T) {
	t.Parallel()

	valid := `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hi"}}` + "\n"
	r := io.MultiReader(
		strings.NewReader(valid),
		iotest.ErrReader(errors.New("pipe broken")),
	)
	var events []AgentEvent
	sid, err := parsePiStream(r, func(e AgentEvent) { events = append(events, e) })
	require.Error(t, err)
	assert.Empty(t, sid)
	assert.Contains(t, err.Error(), "pipe broken")
}

func TestParsePiStream_SecretRedaction(t *testing.T) {
	t.Parallel()

	ghToken := "ghp_" + strings.Repeat("x", 40)
	skToken := "sk-proj-" + strings.Repeat("y", 40)

	completedLine := fmt.Sprintf(
		`{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","result":"curl -H \"Authorization: Bearer %s\"","isError":false}`,
		ghToken,
	)
	errorLine := fmt.Sprintf(
		`{"type":"tool_execution_end","toolCallId":"c2","toolName":"bash","result":"request failed: token %s is expired","isError":true}`,
		skToken,
	)
	messageEnd := `{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}`
	agentEnd := `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}`

	input := completedLine + "\n" + errorLine + "\n" + messageEnd + "\n" + agentEnd + "\n"

	var events []AgentEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	var tools []ToolUseEvent
	for _, evt := range events {
		if e, ok := evt.(ToolUseEvent); ok {
			tools = append(tools, e)
		}
	}

	require.Len(t, tools, 2)
	assert.NotContains(t, tools[0].Summary, ghToken,
		"GitHub token should be redacted from completed tool summary")
	assert.NotContains(t, tools[1].Summary, skToken,
		"API key should be redacted from error tool summary")
}

func TestParsePiStream_ErrorStopReason(t *testing.T) {
	t.Parallel()

	// Assistant stopReason "error" must set IsError and ErrorMessage even
	// without a distinct error event — --mode json exits 0 on model error.
	input := `{"type":"session","version":3,"id":"ses_errsr","timestamp":"2026-08-14T12:00:00.000Z","cwd":"/tmp"}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"error","errorMessage":"model overloaded"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"error","errorMessage":"model overloaded"}],"willRetry":false}
`
	var events []AgentEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	var results []ResultEvent
	for _, evt := range events {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	}

	require.Len(t, results, 1)
	assert.True(t, results[0].IsError, "stopReason=error must set IsError=true")
	assert.Equal(t, "error", results[0].Subtype)
	assert.Equal(t, "model overloaded", results[0].ErrorMessage)
}

func TestParsePiStream_AbortedStopReason(t *testing.T) {
	t.Parallel()

	input := `{"type":"session","version":3,"id":"ses_abort","timestamp":"2026-08-14T12:00:00.000Z","cwd":"/tmp"}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"aborted","errorMessage":"request aborted"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"aborted","errorMessage":"request aborted"}],"willRetry":false}
`
	var events []AgentEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	var results []ResultEvent
	for _, evt := range events {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	}

	require.Len(t, results, 1)
	assert.True(t, results[0].IsError, "stopReason=aborted must set IsError=true")
	assert.Equal(t, "aborted", results[0].Subtype)
	assert.Equal(t, "request aborted", results[0].ErrorMessage)
}

func TestParsePiStream_OversizedLineSkipped(t *testing.T) {
	t.Parallel()

	huge := strings.Repeat("x", 1024*1024+100) + "\n"
	valid := `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"after"}}` + "\n"
	messageEnd := `{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.001}},"stopReason":"stop"}}` + "\n"
	agentEnd := `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}` + "\n"
	r := strings.NewReader(huge + valid + messageEnd + agentEnd)

	var events []AgentEvent
	_, err := parsePiStream(r, func(e AgentEvent) { events = append(events, e) })
	require.NoError(t, err)

	var texts []TextEvent
	for _, e := range events {
		if te, ok := e.(TextEvent); ok {
			texts = append(texts, te)
		}
	}
	require.Len(t, texts, 1)
	assert.Equal(t, "after", texts[0].Text)
}

func TestParsePiStream_OversizedAgentEnd(t *testing.T) {
	t.Parallel()

	const messageEnd = `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"input":10,"output":5,"cost":{"total":0.01}}}}`
	const settled = `{"type":"agent_settled","aborted":false}`
	readResult := func(t *testing.T, r io.Reader) (ResultEvent, error) {
		t.Helper()
		var results []ResultEvent
		_, err := parsePiStream(r, func(evt AgentEvent) {
			if result, ok := evt.(ResultEvent); ok {
				results = append(results, result)
			}
		})
		require.Len(t, results, 1)
		return results[0], err
	}
	parse := func(t *testing.T, lines ...string) ResultEvent {
		t.Helper()
		result, err := readResult(t, strings.NewReader(strings.Join(lines, "\n")))
		require.NoError(t, err)
		return result
	}
	end := func(history, stop string, retry bool) string {
		return fmt.Sprintf(`{"type":"agent_end","messages":[{"role":"user","content":"%s"},{"role":"assistant","stopReason":"%s"}],"willRetry":%t}`, history, stop, retry)
	}
	history := strings.Repeat("x", 2*streamBufSize)

	t.Run("settled run keeps its usage and stop reason", func(t *testing.T) {
		want := parse(t, messageEnd, end("short", "stop", false), settled)
		require.False(t, want.IsError)
		require.Equal(t, 1, want.NumTurns)
		require.Equal(t, 0.01, want.TotalCostUSD)
		assert.Equal(t, want, parse(t, messageEnd, end(history, "stop", false), settled))
	})
	t.Run("206 turns with a history larger than the buffer", func(t *testing.T) {
		const turns = 206
		content := strings.Repeat("some \"text\" with ] and }, inside it ", 180)
		msg := fmt.Sprintf(`{"role":"assistant","content":[{"type":"text","text":%q}],"stopReason":"stop","usage":{"input":10,"output":5,"cost":{"total":0.01}}}`, content)
		var events, messages []string
		for range turns {
			events = append(events, `{"type":"message_end","message":`+msg+`}`)
			messages = append(messages, msg)
		}
		terminal := `{"type":"agent_end","messages":[` + strings.Join(messages, ",") + `],"willRetry":false}`
		require.Greater(t, len(terminal), streamBufSize)
		got := parse(t, append(events, terminal, settled)...)
		assert.False(t, got.IsError)
		assert.Equal(t, "stop", got.Subtype)
		assert.Equal(t, turns, got.NumTurns)
		assert.Equal(t, 10*turns, got.InputTokens)
		assert.Equal(t, 5*turns, got.OutputTokens)
		assert.InDelta(t, 0.01*turns, got.TotalCostUSD, 0.000001)
	})
	t.Run("last assistant reports an error before a tool result", func(t *testing.T) {
		terminal := `{"type":"agent_end","messages":[{"role":"user","content":"` + history +
			`"},{"role":"assistant","stopReason":"error","errorMessage":"quota exhausted"},{"role":"toolResult"}],"willRetry":false}`
		got := parse(t, messageEnd, terminal, settled)
		assert.True(t, got.IsError)
		assert.Equal(t, "error", got.Subtype)
		assert.Equal(t, "quota exhausted", got.ErrorMessage)
	})
	t.Run("aborted settlement", func(t *testing.T) {
		got := parse(t, messageEnd, end(history, "stop", false), `{"type":"agent_settled","aborted":true}`)
		assert.True(t, got.IsError)
		assert.Equal(t, "aborted", got.Subtype)
	})
	t.Run("aborted settlement keeps a more specific error", func(t *testing.T) {
		got := parse(t, messageEnd, end(history, "error", false), `{"type":"agent_settled","aborted":true}`)
		assert.True(t, got.IsError)
		assert.Equal(t, "error", got.Subtype)
	})
	t.Run("earlier oversized assistant still recovers the final outcome", func(t *testing.T) {
		want := parse(t, messageEnd, `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}`, settled)
		earlier := `{"role":"assistant","content":"` + history + `","stopReason":"length"}`
		terminal := `{"type":"agent_end","messages":[` + earlier + `,{"role":"assistant","stopReason":"stop"}],"willRetry":false}`
		require.Greater(t, len(terminal), streamBufSize)
		assert.Equal(t, want, parse(t, messageEnd, terminal, settled))
	})
	t.Run("successful retry clears the failed attempt", func(t *testing.T) {
		got := parse(t, messageEnd, end(history, "error", true), `{"type":"agent_start"}`, messageEnd, end(history, "stop", false), settled)
		assert.False(t, got.IsError)
		assert.Equal(t, "stop", got.Subtype)
		assert.Equal(t, 2, got.NumTurns)
	})
	t.Run("unreadable assistant outcome stays incomplete", func(t *testing.T) {
		terminal := `{"type":"agent_end","messages":[{"role":"assistant","content":"` + history + `","stopReason":"error"}],"willRetry":false}`
		got := parse(t, messageEnd, terminal, settled)
		assert.True(t, got.IsError)
		assert.Equal(t, "incomplete", got.Subtype)
	})
	t.Run("unsettled stream stays incomplete", func(t *testing.T) {
		got := parse(t, messageEnd, end(history, "stop", false))
		assert.True(t, got.IsError)
		assert.Equal(t, "incomplete", got.Subtype)
	})
	t.Run("retry checkpoint does not complete the run", func(t *testing.T) {
		got := parse(t, messageEnd, end(history, "stop", true))
		assert.True(t, got.IsError)
		assert.Equal(t, "incomplete", got.Subtype)
	})
	t.Run("read error while draining the history", func(t *testing.T) {
		const prefix = `{"type":"agent_end","messages":[{"role":"user","content":"`
		broken := errors.New("lost Pi stream")
		reader := io.MultiReader(strings.NewReader(messageEnd+"\n"+prefix+strings.Repeat("x", streamBufSize-len(prefix))), iotest.ErrReader(broken))
		result, err := readResult(t, reader)
		require.ErrorIs(t, err, broken)
		assert.True(t, result.IsError)
		assert.Equal(t, "incomplete", result.Subtype)
	})
	t.Run("truncated history does not complete the run", func(t *testing.T) {
		got := parse(t, messageEnd, `{"type":"agent_end","messages":[{"role":"user","content":"`+history)
		assert.True(t, got.IsError)
		assert.Equal(t, "incomplete", got.Subtype)
	})
}

func TestParsePiStream_ToolExecutionStartAbsorbed(t *testing.T) {
	t.Parallel()

	input := `{"type":"session","version":3,"id":"ses_tc","timestamp":"2026-08-14T12:00:00.000Z","cwd":"/tmp"}
{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"echo hello"}}
{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","result":"hello\n","isError":false}
{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop"}],"willRetry":false}
`
	var events []AgentEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)

	var tools []ToolUseEvent
	for _, evt := range events {
		if e, ok := evt.(ToolUseEvent); ok {
			tools = append(tools, e)
		}
	}

	require.Len(t, tools, 1, "only tool_execution_end should emit ToolUseEvent")
	assert.Equal(t, "$ echo hello", tools[0].Summary, "summary is the command from tool_execution_start.args")
}

func TestPiToolContext(t *testing.T) {
	t.Parallel()

	cases := []struct {
		tool, args, want string
	}{
		{"bash", `{"command":"  ls  -la\n/tmp "}`, "$ ls -la /tmp"},
		{"read", `{"path":"/sandbox/workspace/repo/main.go","offset":1}`, "/sandbox/workspace/repo/main.go"},
		{"write", `{"path":"out.txt","content":"secret body"}`, "out.txt"},
		{"edit", `{"path":"a.go","edits":[]}`, "a.go"},
		{"ls", `{"path":"src"}`, "src"},
		{"grep", `{"pattern":"TODO","path":"."}`, "TODO"},
		{"find", `{"pattern":"**/*.go"}`, "**/*.go"},
		{"bash", `{"timeout":5}`, ""},
		// Extension tools: the first string argument among the conventional
		// names is shown so live progress is not blank for them.
		{"unknown_tool", `{"command":"x"}`, "x"},
		{"go_diag", `{"path":"pkg/a.go","verbose":true}`, "pkg/a.go"},
		{"fff_search", `{"limit":5,"query":"TODO"}`, "TODO"},
		{"fff_open", `{"file":"main.go","query":"ignored"}`, "main.go"},
		{"ext_tool", `{"pattern":"**/*.go"}`, "**/*.go"},
		{"ext_tool", `{"other":"x","count":1}`, ""},
		{"ext_tool", `{"path":123,"query":"q"}`, "q"},
		{"ext_tool", `{"query":"ghp_` + strings.Repeat("q", 40) + `"}`, "ghp_"},
		{"bash", `not json`, ""},
		{"bash", `{"command":"curl -H 'Authorization: Bearer ghp_` + strings.Repeat("q", 40) + `'"}`, "$ curl -H 'Authorization: Bearer "},
	}
	for _, tc := range cases {
		got := piToolContext(tc.tool, json.RawMessage(tc.args))
		if strings.HasSuffix(tc.want, "Bearer ") || tc.want == "ghp_" {
			assert.True(t, strings.HasPrefix(got, tc.want), "%s %s → %q", tc.tool, tc.args, got)
			assert.NotContains(t, got, "ghp_q", "token in tool args must be redacted")
			continue
		}
		assert.Equal(t, tc.want, got, "%s %s", tc.tool, tc.args)
	}

	long := strings.Repeat("p", maxPathDisplay+5)
	assert.Equal(t, strings.Repeat("p", maxPathDisplay)+"…", piToolContext("read", json.RawMessage(`{"path":"`+long+`"}`)))
	assert.Equal(t, strings.Repeat("p", maxPathDisplay)+"…", piToolContext("ext_tool", json.RawMessage(`{"path":"`+long+`"}`)), "extension path args get the path cap")
	longQ := strings.Repeat("q", maxPatternDisplay+5)
	assert.Equal(t, strings.Repeat("q", maxPatternDisplay)+"…", piToolContext("ext_tool", json.RawMessage(`{"query":"`+longQ+`"}`)), "other extension args get the pattern cap")
}

func TestPiToolContext_RedactsBeforeCapping(t *testing.T) {
	t.Parallel()

	// A token that starts inside the display cap but ends past it must be
	// redacted as a whole; cutting first would leave a usable prefix. These
	// forms have no "Authorization:"/"token=" wrapper, so only the prefix
	// pattern (which needs the full token) can catch them.
	token := "ghp_" + strings.Repeat("Q", 40)
	cmd := "cd /sandbox/workspace/repo && git clone --depth 1 --single-branch --branch main https://x-access-token:" + token + "@github.com/org/repo.git ../clone"
	got := piToolContext("bash", json.RawMessage(fmt.Sprintf(`{"command":%q}`, cmd)))
	assert.NotContains(t, got, "ghp_Q", "command: %q", got)
	assert.Contains(t, got, "x-access-token:ghp_", "redaction marker keeps the prefix for context")

	path := "/sandbox/workspace/" + strings.Repeat("d/", (maxPathDisplay-len("/sandbox/workspace/")-6)/2) + token
	got = piToolContext("read", json.RawMessage(fmt.Sprintf(`{"path":%q}`, path)))
	assert.NotContains(t, got, "ghp_Q", "path: %q", got)
	assert.LessOrEqual(t, utf8.RuneCountInString(got), maxPathDisplay+1)
}

func TestParsePiStream_UnknownToolNeverSurfacesOutput(t *testing.T) {
	t.Parallel()

	// An extension-registered tool's summary comes from its arguments (the
	// conventional path/file/pattern/query/command names). Its successful
	// output must not become the summary; its error text still may.
	input := `{"type":"tool_execution_start","toolCallId":"x1","toolName":"my_ext_tool","args":{"query":"q"}}
{"type":"tool_execution_end","toolCallId":"x1","toolName":"my_ext_tool","result":"BIG OUTPUT","isError":false}
{"type":"tool_execution_start","toolCallId":"x2","toolName":"my_ext_tool","args":{"query":"q"}}
{"type":"tool_execution_end","toolCallId":"x2","toolName":"my_ext_tool","result":"upstream 503","isError":true}
{"type":"tool_execution_end","toolCallId":"orphan","toolName":"my_ext_tool","result":"no start seen","isError":false}
{"type":"agent_end","messages":[],"willRetry":false}
`
	var tools []ToolUseEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ToolUseEvent); ok {
			tools = append(tools, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, tools, 3)
	assert.Equal(t, "q", tools[0].Summary, "successful extension tool: the query argument, never the output")
	assert.Equal(t, "q: upstream 503", tools[1].Summary)
	assert.Equal(t, "no start seen", tools[2].Summary, "end without a start falls back to result text")
}

func TestParsePiStream_ToolSummaryFromArgsNotOutput(t *testing.T) {
	t.Parallel()

	// A successful tool's (possibly huge or sensitive) output never reaches
	// the summary; a failed tool appends its result text for diagnosis.
	output := strings.Repeat("secret-looking-output ", 50)
	input := `{"type":"tool_execution_start","toolCallId":"ok","toolName":"read","args":{"path":"notes.txt"}}
{"type":"tool_execution_end","toolCallId":"ok","toolName":"read","result":{"content":[{"type":"text","text":` + fmt.Sprintf("%q", output) + `}]},"isError":false}
{"type":"tool_execution_start","toolCallId":"bad","toolName":"bash","args":{"command":"make"}}
{"type":"tool_execution_end","toolCallId":"bad","toolName":"bash","result":{"content":[{"type":"text","text":"make: *** No targets. Stop."}]},"isError":true}
{"type":"tool_execution_start","toolCallId":"interleaved-a","toolName":"grep","args":{"pattern":"alpha"}}
{"type":"tool_execution_start","toolCallId":"interleaved-b","toolName":"grep","args":{"pattern":"beta"}}
{"type":"tool_execution_end","toolCallId":"interleaved-b","toolName":"grep","result":"b","isError":false}
{"type":"tool_execution_end","toolCallId":"interleaved-a","toolName":"grep","result":"a","isError":false}
{"type":"agent_end","messages":[],"willRetry":false}
`
	var tools []ToolUseEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ToolUseEvent); ok {
			tools = append(tools, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, tools, 4)
	assert.Equal(t, "notes.txt", tools[0].Summary)
	assert.NotContains(t, tools[0].Summary, "secret-looking-output")
	assert.Equal(t, "$ make: make: *** No targets. Stop.", tools[1].Summary)
	assert.Equal(t, "beta", tools[2].Summary, "parallel tool calls are matched by toolCallId")
	assert.Equal(t, "alpha", tools[3].Summary)
}

func TestParsePiStream_ToolResultObjectSummary(t *testing.T) {
	t.Parallel()

	input := `{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","result":{"content":[{"type":"text","text":"ok from content"}]},"isError":false}
{"type":"tool_execution_end","toolCallId":"c2","toolName":"edit","result":{"content":[{"type":"text","text":"file not found"},{"type":"image","text":""}]},"isError":true}
{"type":"agent_end","messages":[],"willRetry":false}
`
	var tools []ToolUseEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ToolUseEvent); ok {
			tools = append(tools, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, tools, 2)
	assert.Equal(t, "ok from content", tools[0].Summary)
	assert.Equal(t, "file not found", tools[1].Summary)
}

func TestParsePiStream_AgentEndWillRetry(t *testing.T) {
	t.Parallel()

	// willRetry=true is a checkpoint, not the terminal result. A later
	// agent_end with willRetry=false should be the only ResultEvent.
	input := `{"type":"session","version":3,"id":"ses_retry","timestamp":"2026-08-14T12:00:00.000Z","cwd":"/tmp"}
{"type":"agent_end","messages":[],"willRetry":true}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"recovered"}}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"stop"}],"willRetry":false}
`
	var results []ResultEvent
	var texts []TextEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		switch e := evt.(type) {
		case ResultEvent:
			results = append(results, e)
		case TextEvent:
			texts = append(texts, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, texts, 1)
	require.Len(t, results, 1, "willRetry=true agent_end must not emit ResultEvent")
	assert.False(t, results[0].IsError)
	assert.Equal(t, 1, results[0].NumTurns)
	assert.Equal(t, "stop", results[0].Subtype)
}

func TestParsePiStream_RetryClearsStickyError(t *testing.T) {
	t.Parallel()

	input := `{"type":"session","version":3,"id":"ses_sticky","timestamp":"2026-08-14T12:00:00.000Z","cwd":"/tmp"}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"error","errorMessage":"model overloaded"}}
{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"model overloaded"}],"willRetry":true}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":12,"output":6,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.02}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"stop"}],"willRetry":false}
`
	var results []ResultEvent
	var errs []ErrorEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		switch e := evt.(type) {
		case ResultEvent:
			results = append(results, e)
		case ErrorEvent:
			errs = append(errs, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, errs, 1, "failed attempt still emits ErrorEvent")
	require.Len(t, results, 1)
	assert.False(t, results[0].IsError, "successful retry must not inherit sticky IsError")
	assert.Empty(t, results[0].ErrorMessage)
	assert.Equal(t, "stop", results[0].Subtype)
}

func TestParsePiStream_InitSkipsEmptyModel(t *testing.T) {
	t.Parallel()

	input := `{"type":"message_start","message":{"role":"assistant","model":"","stopReason":"pending"}}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"cost":{"total":0}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"stop"}],"willRetry":false}
`
	var inits []InitEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(InitEvent); ok {
			inits = append(inits, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, inits, 1)
	assert.Equal(t, "claude-sonnet-4-20250514", inits[0].Model)
}

func TestParsePiStream_InventedSchemaIsDropped(t *testing.T) {
	t.Parallel()

	// The previous fixture vocabulary (top-level text / tool_result /
	// snake_case stop_reason) is not pi's wire format. A real stream using
	// only those names must not produce TextEvent/ToolUseEvent/TokensEvent.
	input := `{"type":"session","session_id":"ses_fake","model":"claude-sonnet-4-20250514","version":"0.84.2"}
{"type":"text","session_id":"ses_fake","text":"should not appear"}
{"type":"tool_result","session_id":"ses_fake","tool":"bash","status":"completed","title":"$ ls"}
{"type":"message_end","session_id":"ses_fake","usage":{"input_tokens":10,"output_tokens":5},"cost":0.01}
{"type":"agent_end","session_id":"ses_fake","stop_reason":"end_turn"}
`
	var events []AgentEvent
	sessionID, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)
	assert.Empty(t, sessionID, "session id is `id`, not session_id")

	for _, evt := range events {
		switch evt.(type) {
		case TextEvent, ToolUseEvent, TokensEvent, InitEvent:
			t.Fatalf("invented schema must not produce %T", evt)
		}
	}
	require.Len(t, events, 1)
	result, ok := events[0].(ResultEvent)
	require.True(t, ok)
	assert.True(t, result.IsError)
	assert.Equal(t, 0, result.NumTurns)
}

func TestParsePiStream_ResultSummaryTruncated(t *testing.T) {
	t.Parallel()

	// Object with no content[] hits the raw-JSON fallback; it must be capped.
	huge := strings.Repeat("x", piSummaryMax+200)
	input := fmt.Sprintf(
		`{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","result":{"blob":%q},"isError":false}`+"\n"+
			`{"type":"agent_end","messages":[],"willRetry":false}`+"\n",
		huge,
	)
	var tools []ToolUseEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ToolUseEvent); ok {
			tools = append(tools, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, tools, 1)
	assert.LessOrEqual(t, len(tools[0].Summary), piSummaryMax)
	assert.NotContains(t, tools[0].Summary, strings.Repeat("x", piSummaryMax+1))
}

func TestParsePiStream_SecretStraddlesSummaryCap(t *testing.T) {
	t.Parallel()

	// The token starts 20 bytes before the cap. Truncating before redacting
	// would hand the redactor a fragment too short to match its pattern and
	// emit "ghp_" + 20 real characters.
	token := "ghp_" + strings.Repeat("A", 40)
	body := strings.Repeat("x", piSummaryMax-len("ghp_")-20) + token + " trailing"

	cases := map[string]string{
		"string":  fmt.Sprintf("%q", body),
		"content": fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, body),
		"raw":     fmt.Sprintf(`{"blob":%q}`, body),
	}
	for name, result := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			input := fmt.Sprintf(
				`{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","result":%s,"isError":false}`+"\n"+
					`{"type":"agent_end","messages":[],"willRetry":false}`+"\n",
				result,
			)
			var tools []ToolUseEvent
			_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
				if e, ok := evt.(ToolUseEvent); ok {
					tools = append(tools, e)
				}
			})
			require.NoError(t, err)
			require.Len(t, tools, 1)
			assert.LessOrEqual(t, len(tools[0].Summary), piSummaryMax)
			assert.NotContains(t, tools[0].Summary, "ghp_A",
				"partial token must not survive the summary cap")
		})
	}
}

func TestPiTruncate_RuneBoundary(t *testing.T) {
	t.Parallel()

	prefix := strings.Repeat("x", piSummaryMax-1)
	out := piTruncate(prefix+"日本", piSummaryMax)
	assert.True(t, utf8.ValidString(out))
	assert.Equal(t, prefix, out, "cut must step back to the rune boundary")

	assert.Equal(t, "ab", piTruncate("ab", 2))
	assert.Equal(t, "日", piTruncate("日本", 3))
	assert.Equal(t, "", piTruncate("日", 1))

	// Already-invalid input (a run of continuation bytes) has no boundary to
	// find; the walk-back is bounded so the cap, not an empty string, wins.
	junk := strings.Repeat("\x80", 8)
	assert.Equal(t, junk[:4], piTruncate(junk, 4))
}

func TestParsePiStream_RetryCheckpointErrorFromAgentEndOnly(t *testing.T) {
	t.Parallel()

	// The checkpoint's own messages[] is the only source of the error when
	// no message_end preceded it.
	input := `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"model overloaded"}],"willRetry":true}` + "\n"
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.True(t, results[0].IsError)
	assert.Equal(t, "error", results[0].Subtype)
	assert.Equal(t, "model overloaded", results[0].ErrorMessage)
}

func TestParsePiStream_AgentSettledReleasesResultOnce(t *testing.T) {
	t.Parallel()

	// agent_settled is the end-of-prompt marker; the result built at
	// agent_end is settled there and emitted exactly once at EOF, so
	// trailing lines after it do not produce a second ResultEvent.
	input := `{"type":"session","version":3,"id":"ses_settled","timestamp":"2026-08-14T12:00:00.000Z","cwd":"/tmp"}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"stop"}],"willRetry":false}
{"type":"agent_settled"}
{"type":"queue_update","steering":[],"followUp":[]}
`
	var events []AgentEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)
	var results []ResultEvent
	for _, evt := range events {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	}
	require.Len(t, results, 1)
	assert.False(t, results[0].IsError)
	assert.Equal(t, "stop", results[0].Subtype)
	_, last := events[len(events)-1].(ResultEvent)
	assert.True(t, last, "ResultEvent is released at agent_settled, after TokensEvent")
}

func TestParsePiStream_CompactionContinuesRun(t *testing.T) {
	t.Parallel()

	// Context overflow: pi emits agent_end{willRetry:false} (overflow is not
	// a retryable error), then compacts and continues the same prompt via a
	// fresh agent_start. Only the settled run may produce a ResultEvent, and
	// it must not inherit the overflow attempt's sticky error.
	input := `{"type":"session","version":3,"id":"ses_compact","timestamp":"2026-08-14T12:00:00.000Z","cwd":"/tmp"}
{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":100000,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.30}},"stopReason":"error","errorMessage":"context window exceeded"}}
{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"context window exceeded"}],"willRetry":false}
{"type":"compaction_start","reason":"overflow"}
{"type":"compaction_end","reason":"overflow","result":{},"aborted":false,"willRetry":true}
{"type":"agent_start"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"done"}}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":2000,"output":50,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.02}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"stop"}],"willRetry":false}
{"type":"agent_settled"}
`
	var results []ResultEvent
	var errs []ErrorEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		switch e := evt.(type) {
		case ResultEvent:
			results = append(results, e)
		case ErrorEvent:
			errs = append(errs, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, errs, 1, "overflow attempt still surfaces an ErrorEvent")
	require.Len(t, results, 1, "continued run must not emit two ResultEvents")
	assert.False(t, results[0].IsError)
	assert.Empty(t, results[0].ErrorMessage)
	assert.Equal(t, "stop", results[0].Subtype)
	assert.Equal(t, 2, results[0].NumTurns)
	assert.InDelta(t, 0.32, results[0].TotalCostUSD, 0.001)
}

func TestParsePiStream_ContinuedRunThenEOF(t *testing.T) {
	t.Parallel()

	// The run continued after agent_end but died before producing anything:
	// the discarded result must not leak out, and the overflow reason is
	// carried into the incomplete-stream fallback.
	input := `{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":100000,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.30}},"stopReason":"error","errorMessage":"context window exceeded"}}
{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"context window exceeded"}],"willRetry":false}
{"type":"compaction_start","reason":"overflow"}
{"type":"compaction_end","reason":"overflow","result":{},"aborted":false,"willRetry":true}
{"type":"agent_start"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"retrying"}}
`
	var events []AgentEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		events = append(events, evt)
	})
	require.NoError(t, err)
	var results []ResultEvent
	for _, evt := range events {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	}
	require.Len(t, results, 1)
	assert.True(t, results[0].IsError)
	assert.Equal(t, "error", results[0].Subtype)
	assert.Equal(t, "context window exceeded", results[0].ErrorMessage)
	_, last := events[len(events)-1].(ResultEvent)
	assert.True(t, last, "ResultEvent must come from the EOF fallback, after the continued run's TextEvent")
}

func TestParsePiStream_CompactionWithoutRetryThenSettled(t *testing.T) {
	t.Parallel()

	// Threshold/overflow compaction after a clean stop does not re-run the
	// turn: the parked result stands and is emitted at EOF.
	input := `{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"stop"}],"willRetry":false}
{"type":"compaction_start","reason":"threshold"}
{"type":"compaction_end","reason":"threshold","result":{},"aborted":false,"willRetry":false}
{"type":"agent_settled"}
`
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.False(t, results[0].IsError)
	assert.Equal(t, "stop", results[0].Subtype)
}

func TestParsePiStream_DiedDuringCompactionIsIncomplete(t *testing.T) {
	t.Parallel()

	// A recoverable "length" stop is compact-and-retried by pi. If the
	// stream dies inside the compaction window the parked result (which
	// would read as a clean length stop) must not be reported as finished.
	input := `{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"length"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"length"}],"willRetry":false}
{"type":"compaction_start","reason":"overflow"}
`
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.True(t, results[0].IsError)
	assert.Equal(t, "incomplete", results[0].Subtype)
}

func TestParsePiStream_ReadErrorStillEmitsResult(t *testing.T) {
	t.Parallel()

	run := `{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}` + "\n" +
		`{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"stop"}],"willRetry":false}` + "\n"

	// A lost stream (read error, not EOF) is not evidence that pi finished:
	// an unsettled result is reported incomplete, a settled one stands.
	cases := map[string]struct {
		input   string
		isError bool
		subtype string
	}{
		"before settled": {run, true, "incomplete"},
		"after settled":  {run + `{"type":"agent_settled"}` + "\n", false, "stop"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := io.MultiReader(
				strings.NewReader(tc.input),
				iotest.ErrReader(errors.New("pipe broken")),
			)
			var results []ResultEvent
			_, err := parsePiStream(r, func(evt AgentEvent) {
				if e, ok := evt.(ResultEvent); ok {
					results = append(results, e)
				}
			})
			require.Error(t, err)
			require.Len(t, results, 1, "a read error must still yield the stream's ResultEvent")
			assert.Equal(t, tc.isError, results[0].IsError)
			assert.Equal(t, tc.subtype, results[0].Subtype)
			assert.Equal(t, 1, results[0].NumTurns)
		})
	}
}

func TestParsePiStream_QueuedFollowUpContinuesRun(t *testing.T) {
	t.Parallel()

	// A follow-up queued by an agent_end extension handler continues the
	// prompt with a bare agent_start (no compaction events). The first
	// agent_end's result is discarded; the settled continuation is reported.
	input := `{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"error","errorMessage":"transient"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"m","stopReason":"error","errorMessage":"transient"}],"willRetry":false}
{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"m","stopReason":"stop"}],"willRetry":false}
{"type":"agent_settled"}
`
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.False(t, results[0].IsError)
	assert.Equal(t, "stop", results[0].Subtype)
	assert.Equal(t, 2, results[0].NumTurns)
}

func TestParsePiStream_MalformedCompactionEndDoesNotPoisonRun(t *testing.T) {
	t.Parallel()

	input := `{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"m","stopReason":"stop"}],"willRetry":false}
{"type":"compaction_start","reason":"threshold"}
{"type":"compaction_end","willRetry":"not-a-bool"}
{"type":"agent_settled"}
`
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.False(t, results[0].IsError, "an unparseable compaction_end must not leave the run marked as compacting")
}

func TestParsePiStream_MultiPromptLastRunWins(t *testing.T) {
	t.Parallel()

	// pi runs one prompt per positional message, each ending in
	// agent_settled. The stream yields a single ResultEvent covering all
	// runs; a failure in any run is sticky.
	run := func(stop, errMsg string) string {
		return `{"type":"agent_start"}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"` + stop + `","errorMessage":"` + errMsg + `"}}` + "\n" +
			`{"type":"agent_end","messages":[{"role":"assistant","model":"m","stopReason":"` + stop + `","errorMessage":"` + errMsg + `"}],"willRetry":false}` + "\n" +
			`{"type":"agent_settled"}` + "\n"
	}
	cases := map[string]struct {
		input   string
		isError bool
	}{
		"second fails": {run("stop", "") + run("error", "quota exhausted"), true},
		"first fails":  {run("error", "quota exhausted") + run("stop", ""), true},
		"both succeed": {run("stop", "") + run("stop", ""), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var results []ResultEvent
			_, err := parsePiStream(strings.NewReader(tc.input), func(evt AgentEvent) {
				if e, ok := evt.(ResultEvent); ok {
					results = append(results, e)
				}
			})
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tc.isError, results[0].IsError)
			assert.Equal(t, 2, results[0].NumTurns)
			if tc.isError {
				assert.Equal(t, "quota exhausted", results[0].ErrorMessage)
			}
		})
	}
}

func TestParsePiStream_EarlierPromptFailureSurvivesLaterRetry(t *testing.T) {
	t.Parallel()

	// Prompt 1 fails; prompt 2 hits a retryable error, retries (a checkpoint
	// resets the per-run error state) and recovers. The earlier failure
	// must still make the single result an error.
	input := `{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"error","errorMessage":"quota exhausted"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"m","stopReason":"error","errorMessage":"quota exhausted"}],"willRetry":false}
{"type":"agent_settled"}
{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"error","errorMessage":"overloaded"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"m","stopReason":"error","errorMessage":"overloaded"}],"willRetry":true}
{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":1000,"errorMessage":"overloaded"}
{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"m","stopReason":"stop"}],"willRetry":false}
{"type":"agent_settled"}
`
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.True(t, results[0].IsError, "prompt 1 failure must survive prompt 2's retry checkpoint")
	assert.Equal(t, "quota exhausted", results[0].ErrorMessage)
	assert.Equal(t, 3, results[0].NumTurns)
}

func TestParsePiStream_ReadErrorDuringSecondPrompt(t *testing.T) {
	t.Parallel()

	// Prompt 1 settled cleanly, prompt 2 started, then the stream was lost:
	// the settled result must not mask the unfinished prompt.
	valid := `{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"m","stopReason":"stop"}],"willRetry":false}
{"type":"agent_settled"}
{"type":"agent_start"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"second"}}
`
	r := io.MultiReader(strings.NewReader(valid), iotest.ErrReader(errors.New("pipe broken")))
	var results []ResultEvent
	_, err := parsePiStream(r, func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.Error(t, err)
	require.Len(t, results, 1)
	assert.True(t, results[0].IsError)
	assert.Equal(t, "incomplete", results[0].Subtype)
	assert.Equal(t, 1, results[0].NumTurns)
}

func TestParsePiStream_SecondPromptDiesBeforeAgentEnd(t *testing.T) {
	t.Parallel()

	input := `{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","model":"m","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"stop"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"m","stopReason":"stop"}],"willRetry":false}
{"type":"agent_settled"}
{"type":"agent_start"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"second"}}
`
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.True(t, results[0].IsError, "the settled first prompt must not mask an incomplete second prompt")
	assert.Equal(t, "incomplete", results[0].Subtype)
}

func TestParsePiStream_AutoRetryStartEmitsRetryEvent(t *testing.T) {
	t.Parallel()

	ghToken := "ghp_" + strings.Repeat("x", 40)
	input := fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"error","errorMessage":"overloaded"}}
{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"overloaded"}],"willRetry":true}
{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":2000,"errorMessage":"overloaded (token %s)"}
{"type":"agent_start"}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":12,"output":6,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.02}},"stopReason":"stop"}}
{"type":"auto_retry_end","success":true,"attempt":1}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"stop"}],"willRetry":false}
{"type":"agent_settled"}
`, ghToken)
	var retries []RetryEvent
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		switch e := evt.(type) {
		case RetryEvent:
			retries = append(retries, e)
		case ResultEvent:
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, retries, 1)
	assert.Equal(t, 1, retries[0].Attempt)
	assert.Equal(t, 3, retries[0].MaxRetries)
	assert.Equal(t, 2000, retries[0].DelayMs)
	assert.Contains(t, retries[0].Error, "overloaded")
	assert.NotContains(t, retries[0].Error, ghToken, "retry error text is redacted")
	require.Len(t, results, 1)
	assert.False(t, results[0].IsError)
}

func TestParsePiStream_RetryCheckpointThenEOF(t *testing.T) {
	t.Parallel()

	// Stream dies right after a willRetry checkpoint: the result must still
	// be an error and must carry the reason the runtime was retrying.
	input := `{"type":"session","version":3,"id":"ses_ckpt","timestamp":"2026-08-14T12:00:00.000Z","cwd":"/tmp"}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"error","errorMessage":"model overloaded"}}
{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"model overloaded"}],"willRetry":true}
`
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.True(t, results[0].IsError)
	assert.Equal(t, "error", results[0].Subtype)
	assert.Equal(t, "model overloaded", results[0].ErrorMessage)
	assert.Equal(t, 1, results[0].NumTurns)
}

func TestParsePiStream_RetryCheckpointSupersededThenEOF(t *testing.T) {
	t.Parallel()

	// Once any assistant message arrives after the checkpoint, the EOF
	// fallback reports that live state (here: a clean "stop" that never got
	// its agent_end → incomplete) rather than the parked checkpoint error.
	input := `{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"error","errorMessage":"model overloaded"}}
{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"model overloaded"}],"willRetry":true}
{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":12,"output":6,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.02}},"stopReason":"stop"}}
`
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.True(t, results[0].IsError)
	assert.Equal(t, "incomplete", results[0].Subtype)
	assert.Empty(t, results[0].ErrorMessage)
}

func TestParsePiStream_LengthStopReasonIsNotError(t *testing.T) {
	t.Parallel()

	// stopReason "length" (max output tokens) is a completed run; the cutoff
	// is surfaced via Subtype only.
	input := `{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4-20250514","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}},"stopReason":"length"}}
{"type":"agent_end","messages":[{"role":"assistant","model":"claude-sonnet-4-20250514","stopReason":"length"}],"willRetry":false}
`
	var results []ResultEvent
	_, err := parsePiStream(strings.NewReader(input), func(evt AgentEvent) {
		if e, ok := evt.(ResultEvent); ok {
			results = append(results, e)
		}
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.False(t, results[0].IsError)
	assert.Equal(t, "length", results[0].Subtype)
}

// tool_calls.ndjson is cut down from a live review run's output.jsonl (pi
// 1.5.0, fullsend run 41606947989): the wire shape is real, the texts are
// shortened, and every other line type is gone.
func TestParsePiStream_ToolCallsFromLiveCapture(t *testing.T) {
	before := time.Now()
	events, _ := collectPiEvents(t, "tool_calls.ndjson")

	var uses []ToolUseEvent
	var results []ToolResultEvent
	for _, evt := range events {
		switch e := evt.(type) {
		case ToolUseEvent:
			uses = append(uses, e)
		case ToolResultEvent:
			results = append(results, e)
		}
	}
	require.Len(t, uses, 4, "one use per call: fullsend.tool_calls counts these")
	require.Len(t, results, 4)
	for i, use := range uses {
		assert.NotEmpty(t, use.ID)
		assert.Equal(t, use.ID, results[i].ID, "a result follows its own call")
		assert.False(t, use.StartedAt.Before(before), "the start was read during this parse")
		assert.False(t, results[i].Partial)
		assert.NotEmpty(t, results[i].Result)
	}

	assert.Equal(t, "read", uses[0].Name)
	assert.JSONEq(t, `{"path":"/sandbox/pi-config/skills/pr-review/SKILL.md","offset":1,"limit":2000}`, uses[0].Arguments)
	assert.Equal(t, "/sandbox/pi-config/skills/pr-review/SKILL.md", uses[0].Summary)
	assert.Contains(t, results[0].Result, "name: pr-review")
	assert.NotContains(t, uses[0].Summary, "name: pr-review", "successful output stays out of the summary")
	assert.False(t, results[0].IsError)

	assert.Contains(t, uses[2].Summary, "Tirith [HIGH]", "a failure's text is appended to its summary")
	assert.True(t, results[2].IsError)
	assert.Contains(t, results[2].Result, "Tirith [HIGH]")

	assert.Equal(t, "Agent", uses[3].Name)
	assert.Contains(t, uses[3].Arguments, `"subagent_type":"intent-coherence"`)
	assert.Equal(t, "[]", results[3].Result)
}

func TestParsePiStream_ToolResultEdgeCases(t *testing.T) {
	parse := func(t *testing.T, stream string) (ToolUseEvent, []ToolResultEvent) {
		t.Helper()
		var use ToolUseEvent
		var results []ToolResultEvent
		_, err := parsePiStream(strings.NewReader(stream), func(evt AgentEvent) {
			switch e := evt.(type) {
			case ToolUseEvent:
				use = e
			case ToolResultEvent:
				results = append(results, e)
			}
		})
		require.NoError(t, err)
		return use, results
	}

	t.Run("no start seen", func(t *testing.T) {
		use, results := parse(t, `{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","result":"out","isError":false}`+"\n")
		assert.Equal(t, "bash", use.Name, "the call still counts")
		assert.Empty(t, use.ID, "no start to match, so the result reads as unmatched")
		assert.Empty(t, use.Arguments)
		assert.True(t, use.StartedAt.IsZero(), "the tracker falls back to its own receipt")
		require.Len(t, results, 1)
		assert.Equal(t, "c1", results[0].ID)
		assert.Equal(t, "out", results[0].Result)
	})

	t.Run("no call id yields a use but no result", func(t *testing.T) {
		use, results := parse(t, `{"type":"tool_execution_end","toolName":"bash","result":"out","isError":false}`+"\n")
		assert.Equal(t, "bash", use.Name)
		assert.Empty(t, use.ID)
		assert.Empty(t, results, "a result with no id could not correlate with anything")
	})

	t.Run("start and end of parallel calls interleave", func(t *testing.T) {
		var uses []ToolUseEvent
		_, err := parsePiStream(strings.NewReader(
			`{"type":"tool_execution_start","toolCallId":"a","toolName":"read","args":{"path":"/a"}}`+"\n"+
				`{"type":"tool_execution_start","toolCallId":"b","toolName":"read","args":{"path":"/b"}}`+"\n"+
				`{"type":"tool_execution_end","toolCallId":"b","toolName":"read","result":"","isError":false}`+"\n"+
				`{"type":"tool_execution_end","toolCallId":"a","toolName":"read","result":"","isError":false}`+"\n"),
			func(evt AgentEvent) {
				if e, ok := evt.(ToolUseEvent); ok {
					uses = append(uses, e)
				}
			})
		require.NoError(t, err)
		require.Len(t, uses, 2)
		assert.Equal(t, "b", uses[0].ID)
		assert.JSONEq(t, `{"path":"/b"}`, uses[0].Arguments)
		assert.Equal(t, "a", uses[1].ID)
		assert.JSONEq(t, `{"path":"/a"}`, uses[1].Arguments)
		assert.False(t, uses[1].StartedAt.After(uses[0].StartedAt), "a started first")
	})
}

func TestPiResultText(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		partial bool
	}{
		{"absent", ``, "", false},
		{"string", `"plain"`, "plain", false},
		{"text blocks joined", `{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`, "a\nb", false},
		{"untyped block counts as text", `{"content":[{"text":"a"}]}`, "a", false},
		{"image skipped and marked", `{"content":[{"type":"text","text":"a"},{"type":"image","data":"AAAA"}]}`, "a", true},
		{"only an image: no base64 in the text", `{"content":[{"type":"image","data":"AAAA"}]}`, "", true},
		{"empty content has nothing to skip", `{"content":[],"details":{"seq":1}}`, "", false},
		{"details never reach the text", `{"content":[{"type":"text","text":"a"}],"details":{"k":"hidden"}}`, "a", false},
		{"no content list is empty, not cut", `{"details":{"k":"hidden"}}`, "", false},
		{"null content is empty, not cut", `{"content":null}`, "", false},
		{"an unknown member never reaches the text", `{"output":"x"}`, "", false},
		{"an array is dropped and marked", `["x"]`, "", true},
		{"a number is dropped and marked", `1`, "", true},
		{"a content member of the wrong type is dropped and marked", `{"content":"x"}`, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, partial := piResultText(json.RawMessage(tt.raw))
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.partial, partial)
		})
	}
}

func TestParsePiStream_CutOffCallsReportedWhenStreamStops(t *testing.T) {
	stream := `{"type":"tool_execution_start","toolCallId":"a","toolName":"bash","args":{"command":"sleep 999"}}` + "\n" +
		`{"type":"tool_execution_start","toolCallId":"b","toolName":"read","args":{"path":"/done"}}` + "\n" +
		`{"type":"tool_execution_start","toolCallId":"c","toolName":"read","args":{"path":"/also-cut"}}` + "\n" +
		`{"type":"tool_execution_end","toolCallId":"b","toolName":"read","result":"ok","isError":false}` + "\n"

	collect := func(t *testing.T, r io.Reader) []AgentEvent {
		t.Helper()
		var events []AgentEvent
		_, _ = parsePiStream(r, func(evt AgentEvent) { events = append(events, evt) })
		return events
	}
	check := func(t *testing.T, events []AgentEvent) {
		t.Helper()
		var uses []ToolUseEvent
		var results []ToolResultEvent
		resultAt, lastUse := -1, -1
		for i, evt := range events {
			switch e := evt.(type) {
			case ToolUseEvent:
				uses = append(uses, e)
				lastUse = i
			case ToolResultEvent:
				results = append(results, e)
			case ResultEvent:
				resultAt = i
			}
		}
		require.Len(t, uses, 3)
		assert.Equal(t, "b", uses[0].ID, "the finished call is reported when it ends")
		assert.Equal(t, "a", uses[1].ID, "cut-off calls follow in start order")
		assert.Equal(t, "c", uses[2].ID)
		assert.Equal(t, "bash", uses[1].Name)
		assert.Equal(t, "$ sleep 999", uses[1].Summary)
		assert.JSONEq(t, `{"command":"sleep 999"}`, uses[1].Arguments)
		assert.False(t, uses[1].StartedAt.IsZero())
		require.Len(t, results, 1, "a cut-off call has no result, so the tracker closes it as unanswered")
		assert.Equal(t, "b", results[0].ID)
		require.GreaterOrEqual(t, resultAt, 0)
		assert.Greater(t, resultAt, lastUse, "the run's result stays last")
	}

	t.Run("EOF", func(t *testing.T) {
		check(t, collect(t, strings.NewReader(stream)))
	})
	t.Run("read error", func(t *testing.T) {
		check(t, collect(t, io.MultiReader(strings.NewReader(stream), iotest.ErrReader(errors.New("boom")))))
	})
}

func TestParsePiStream_OversizedEndLineAnswersTheCall(t *testing.T) {
	big := strings.Repeat("x", streamBufSize+10)
	start := `{"type":"tool_execution_start","toolCallId":"c1","toolName":"read","args":{"path":"/big"}}` + "\n"
	end := `{"type":"tool_execution_end","toolCallId":"c1","toolName":"read","result":{"content":[{"type":"text","text":"` + big + `"}]},"isError":false}` + "\n"
	parse := func(t *testing.T, stream string) ([]ToolUseEvent, []ToolResultEvent) {
		t.Helper()
		var uses []ToolUseEvent
		var results []ToolResultEvent
		_, err := parsePiStream(strings.NewReader(stream), func(evt AgentEvent) {
			switch e := evt.(type) {
			case ToolUseEvent:
				uses = append(uses, e)
			case ToolResultEvent:
				results = append(results, e)
			}
		})
		require.NoError(t, err)
		return uses, results
	}

	t.Run("id in the prefix", func(t *testing.T) {
		uses, results := parse(t, start+end)
		require.Len(t, uses, 1, "answered once, not again as unanswered when the stream stops")
		assert.Equal(t, "c1", uses[0].ID)
		assert.Equal(t, "read", uses[0].Name)
		assert.Equal(t, "/big", uses[0].Summary)
		require.Len(t, results, 1)
		assert.Equal(t, ToolResultEvent{ID: "c1", Oversized: true}, results[0])
	})

	t.Run("id not where pi writes it", func(t *testing.T) {
		moved := `{"type":"tool_execution_end","result":{"content":[{"type":"text","text":"` + big + `"}]},"toolCallId":"c1","toolName":"read","isError":false}` + "\n"
		uses, results := parse(t, start+moved)
		require.Len(t, uses, 1)
		assert.Equal(t, "c1", uses[0].ID, "still open, so reported when the stream stops")
		assert.Empty(t, results, "with no result it closes as unanswered")
	})
}
