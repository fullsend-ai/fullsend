package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	agentruntime "github.com/fullsend-ai/fullsend/internal/runtime"
	"github.com/fullsend-ai/fullsend/internal/telemetry"
)

// toolSpanFixture opens an agent span on a recording provider and returns
// a tracker parented under it, the recorder, and the agent span.
func toolSpanFixture(t *testing.T) (*toolSpanTracker, *tracetest.SpanRecorder, trace.Span) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	tracer := tp.Tracer("test")
	agentCtx, agentSpan := tracer.Start(context.Background(), "agent")
	return newToolSpanTracker(tracer, agentCtx), rec, agentSpan
}

// endedToolSpans returns every ended span except the agent span, in end
// order.
func endedToolSpans(rec *tracetest.SpanRecorder) []tracetest.SpanStub {
	var out []tracetest.SpanStub
	for _, s := range rec.Ended() {
		if s.Name() != "agent" {
			out = append(out, tracetest.SpanStubFromReadOnlySpan(s))
		}
	}
	return out
}

func toolSpanAttrs(s tracetest.SpanStub) map[attribute.Key]attribute.Value {
	out := map[attribute.Key]attribute.Value{}
	for _, kv := range s.Attributes {
		out[kv.Key] = kv.Value
	}
	return out
}

func TestToolSpanTracker_PairEmitsExecuteToolChild(t *testing.T) {
	tr, rec, agentSpan := toolSpanFixture(t)

	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash", Summary: "ls"})
	require.Empty(t, rec.Ended(), "the span stays open until its result arrives")

	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_01", Result: "ok"})
	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	s := spans[0]
	assert.Equal(t, "execute_tool Bash", s.Name)
	assert.Equal(t, agentSpan.SpanContext().SpanID(), s.Parent.SpanID(),
		"execute_tool must be a child of the iteration's agent span")
	assert.Equal(t, trace.SpanKindInternal, s.SpanKind)
	assert.False(t, s.EndTime.Before(s.StartTime))

	attrs := toolSpanAttrs(s)
	assert.Equal(t, "execute_tool", attrs["gen_ai.operation.name"].AsString())
	assert.Equal(t, "Bash", attrs["gen_ai.tool.name"].AsString())
	assert.Equal(t, "toolu_01", attrs["gen_ai.tool.call.id"].AsString())
	assert.NotContains(t, attrs, attribute.Key("error.type"), "success carries no error.type")
	assert.NotContains(t, attrs, attribute.Key("fullsend.tool.unmatched"))
	assert.Equal(t, codes.Ok, s.Status.Code)
	assert.Empty(t, tr.open, "an answered call must not stay open (Finish would re-end it, and the map would grow per call)")
}

func TestToolSpanTracker_ReplacesRunnerEnvValuesInNamesAndDropsIDs(t *testing.T) {
	const runnerValue, workflowValue = "runner-only-opaque-value", "workflow-only-opaque-value"
	t.Setenv(workflowTokenEnv, workflowValue)
	tr, rec, _ := toolSpanFixture(t)
	tr.runnerEnv = map[string]string{"PUSH_TOKEN": runnerValue}

	for _, value := range []string{runnerValue, workflowValue} {
		tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_" + value, Name: "mcp__x__" + value})
		tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_" + value, Result: "ok"})
	}

	spans := endedToolSpans(rec)
	require.Len(t, spans, 2)
	assert.Equal(t, "execute_tool mcp__x__[REDACTED:PUSH_TOKEN]", spans[0].Name)
	assert.Equal(t, "execute_tool mcp__x__[REDACTED:"+workflowTokenEnv+"]", spans[1].Name)
	for _, span := range spans {
		for _, kv := range span.Attributes {
			assert.NotContains(t, kv.Value.Emit(), runnerValue, string(kv.Key))
			assert.NotContains(t, kv.Value.Emit(), workflowValue, string(kv.Key))
		}
	}
}

// Arguments are content and ride the gated message record; tool spans are
// emitted with the gate off, so nothing of a call's arguments may reach one.
func TestToolSpanTracker_ArgumentsStayOffTheSpan(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)

	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_01", Name: "Bash", Arguments: `{"command":"cat argument-text"}`})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_01", Result: "ok"})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.Len(t, spans[0].Attributes, 3, "operation name, tool name and call id")
	for _, kv := range spans[0].Attributes {
		assert.NotContains(t, kv.Value.Emit(), "argument-text", string(kv.Key))
	}
}

func TestToolSpanTracker_ErrorResultSetsErrorTypeAndStatus(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)

	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_02", Name: "Edit"})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_02", Result: "no such file", IsError: true})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.Equal(t, "tool_error", toolSpanAttrs(spans[0])["error.type"].AsString())
	assert.Equal(t, codes.Error, spans[0].Status.Code)
	assert.NotEmpty(t, spans[0].Status.Description)
	assert.Empty(t, spans[0].Events, "the wire carries no error text, so no exception event")
}

func TestToolSpanTracker_UnansweredCallEndsAtFinish(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)

	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_03", Name: "Bash"})
	require.Empty(t, rec.Ended())

	tr.Finish()
	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.Equal(t, "unanswered", toolSpanAttrs(spans[0])["error.type"].AsString())
	assert.Equal(t, codes.Error, spans[0].Status.Code)

	tr.Finish()
	assert.Len(t, endedToolSpans(rec), 1, "Finish is idempotent")
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_03"})
	assert.Len(t, endedToolSpans(rec), 2, "a result after Finish is an orphan, never a second end")
}

func TestToolSpanTracker_OrphanResultIsMarkedUnmatched(t *testing.T) {
	tr, rec, agentSpan := toolSpanFixture(t)

	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_04", Result: "late"})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	s := spans[0]
	assert.Equal(t, "execute_tool", s.Name, "no tool_use was seen, so no name is known")
	assert.Equal(t, agentSpan.SpanContext().SpanID(), s.Parent.SpanID())
	attrs := toolSpanAttrs(s)
	assert.True(t, attrs["fullsend.tool.unmatched"].AsBool())
	assert.Equal(t, "toolu_04", attrs["gen_ai.tool.call.id"].AsString())
	assert.NotContains(t, attrs, attribute.Key("gen_ai.tool.name"))
	assert.Equal(t, codes.Ok, s.Status.Code)

	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_05", IsError: true})
	spans = endedToolSpans(rec)
	require.Len(t, spans, 2)
	assert.Equal(t, "tool_error", toolSpanAttrs(spans[1])["error.type"].AsString())
	assert.Equal(t, codes.Error, spans[1].Status.Code)
}

func TestToolSpanTracker_OversizedResultEndsSpanMarkedNotErrored(t *testing.T) {
	// The parser dropped the result's line, not the tool: the call was
	// answered, so it must not read as unanswered or as a tool failure,
	// and is_error was never seen, so it must not read as a success.
	tr, rec, _ := toolSpanFixture(t)

	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_big", Name: "Read"})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_big", Oversized: true})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1, "the span ends when the oversized result is received, not at Finish")
	attrs := toolSpanAttrs(spans[0])
	assert.Equal(t, "execute_tool Read", spans[0].Name)
	assert.True(t, attrs["fullsend.tool.result_oversized"].AsBool())
	assert.NotContains(t, attrs, attribute.Key("error.type"))
	assert.Equal(t, codes.Unset, spans[0].Status.Code, "the outcome is unknown: neither Ok nor Error")
	assert.NotContains(t, attrs, attribute.Key("fullsend.tool.unmatched"))
	assert.Empty(t, tr.open)

	tr.Finish()
	assert.Len(t, endedToolSpans(rec), 1, "Finish has nothing left to end as unanswered")

	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_ok", Name: "Read"})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_ok", Result: "fine"})
	assert.NotContains(t, toolSpanAttrs(endedToolSpans(rec)[1]), attribute.Key("fullsend.tool.result_oversized"),
		"a decoded result never carries the marker")
}

func TestToolSpanTracker_OversizedOrphanResultCarriesBothMarkers(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)

	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_lost", Oversized: true})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	attrs := toolSpanAttrs(spans[0])
	assert.True(t, attrs["fullsend.tool.unmatched"].AsBool())
	assert.True(t, attrs["fullsend.tool.result_oversized"].AsBool())
	assert.NotContains(t, attrs, attribute.Key("error.type"))
	assert.Equal(t, codes.Unset, spans[0].Status.Code)
}

func TestToolSpanTracker_StartIsStampedBeforeTheNameScan(t *testing.T) {
	// The name is sanitized at full length before it is bounded, and its
	// length is the stream's to set; that scan must not sit ahead of the
	// start stamp. A ratio, not an absolute time, so load cannot flake it.
	tr, rec, _ := toolSpanFixture(t)
	entry := time.Now()
	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_big", Name: strings.Repeat("a", 512<<10)})
	handled := time.Since(entry)
	require.Len(t, rec.Started(), 2)
	lag := rec.Started()[1].StartTime().Sub(entry)
	assert.Less(t, lag, handled/10, "the span start must not trail the tracker's entry by the name scan")
}

func TestToolSpanTracker_EventsWithoutIDProduceNoSpan(t *testing.T) {
	// A call the wire left without an id (a pi end with no start, a codex
	// item with no id) gets no span; neither does a stray id-less result.
	tr, rec, _ := toolSpanFixture(t)

	tr.Handle(agentruntime.ToolUseEvent{Name: "bash", Summary: "ls"})
	tr.Handle(agentruntime.ToolResultEvent{Result: "stray"})
	tr.Finish()

	assert.Empty(t, endedToolSpans(rec))
}

func TestToolSpanTracker_MalformedIDProducesNoSpan(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)
	long := strings.Repeat("i", maxToolIDBytes+1)

	tr.Handle(agentruntime.ToolUseEvent{ID: long, Name: "Bash"})
	tr.Handle(agentruntime.ToolResultEvent{ID: long})
	tr.Finish()

	assert.Empty(t, endedToolSpans(rec), "an id beyond the bound is malformed: no span, not a truncated one")
}

func TestToolSpanTracker_NameIsBoundedAndRepaired(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)
	name := strings.Repeat("n", telemetry.MaxSpanAttrValueLen*2) + "\xff"

	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_06", Name: name})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_06"})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	s := spans[0]
	attr := toolSpanAttrs(s)["gen_ai.tool.name"].AsString()
	assert.LessOrEqual(t, len(attr), maxToolNameBytes)
	assert.True(t, utf8.ValidString(attr))
	assert.True(t, strings.HasPrefix(s.Name, "execute_tool "))
	assert.LessOrEqual(t, len(s.Name), len("execute_tool ")+maxToolSpanNameBytes)
	assert.True(t, utf8.ValidString(s.Name))
}

func TestToolSpanTracker_DuplicateIDSupersedesOpenCall(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)

	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_07", Name: "Read"})
	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_07", Name: "Read"})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_07"})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 2)
	assert.Equal(t, "unanswered", toolSpanAttrs(spans[0])["error.type"].AsString(),
		"the earlier open call is closed as unanswered when its id is reused")
	assert.Equal(t, codes.Ok, spans[1].Status.Code)
	tr.Finish()
	assert.Len(t, endedToolSpans(rec), 2)
}

func TestToolSpanTracker_CapsSpansPerIteration(t *testing.T) {
	// An agent-controlled burst of calls must not fill the OTLP batch queue
	// and evict the agent span that follows; past the cap nothing is
	// tracked or started, and the overflow is reported.
	tr, rec, _ := toolSpanFixture(t)
	for i := 0; i < maxToolSpansPerIteration+5; i++ {
		tr.Handle(agentruntime.ToolUseEvent{ID: fmt.Sprintf("toolu_%05d", i), Name: "Bash"})
	}
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_orphan"})

	dropped := tr.Finish()
	assert.Equal(t, 5, dropped, "five calls past the cap; the result with no open span past the cap is not charged")
	assert.Len(t, endedToolSpans(rec), maxToolSpansPerIteration)
	assert.Equal(t, 5, tr.Finish(), "the count is stable across calls")
	assert.Equal(t, 0, newToolSpanTracker(nil, context.Background()).Finish())
}

func TestToolSpanTracker_DroppedCountsEachCallOnce(t *testing.T) {
	// A call rejected past the cap is one dropped call, however many events
	// it produces: its later result must not be counted a second time as an
	// orphan. Past the cap a result with no open span is not charged
	// either: its call may already have been counted, and telling that
	// apart from an orphan would need a set of rejected ids of
	// agent-controlled size.
	tr, rec, _ := toolSpanFixture(t)
	const extra = 7
	for i := 0; i < maxToolSpansPerIteration+extra; i++ {
		id := fmt.Sprintf("toolu_%05d", i)
		tr.Handle(agentruntime.ToolUseEvent{ID: id, Name: "Bash"})
		tr.Handle(agentruntime.ToolResultEvent{ID: id})
	}
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_orphan"})

	assert.Equal(t, extra, tr.Finish(), "seven rejected calls, each once; the result with no open span past the cap is not charged")
	assert.Len(t, endedToolSpans(rec), maxToolSpansPerIteration)
}

func TestToolSpanTracker_OrphanResultsCountTowardTheCap(t *testing.T) {
	// An unmatched result under the cap gets a span and spends one slot,
	// so a burst of results with no open span cannot exceed the cap either.
	tr, rec, _ := toolSpanFixture(t)
	for i := 0; i < maxToolSpansPerIteration-1; i++ {
		tr.Handle(agentruntime.ToolUseEvent{ID: fmt.Sprintf("toolu_%05d", i), Name: "Bash"})
	}
	for i := 0; i < 3; i++ {
		tr.Handle(agentruntime.ToolResultEvent{ID: fmt.Sprintf("orphan_%d", i)})
	}

	assert.Equal(t, 0, tr.Finish(), "results with no open span past the cap are not charged")
	assert.Len(t, endedToolSpans(rec), maxToolSpansPerIteration, "one orphan fits, two do not")
}

func TestToolSpanTracker_OversizedOrphanResultsCountTowardTheCap(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)
	for i := 0; i < maxToolSpansPerIteration-1; i++ {
		tr.Handle(agentruntime.ToolUseEvent{ID: fmt.Sprintf("toolu_%05d", i), Name: "Bash"})
	}
	for i := 0; i < 3; i++ {
		tr.Handle(agentruntime.ToolResultEvent{ID: fmt.Sprintf("orphan_%d", i), Oversized: true})
	}
	assert.Equal(t, 0, tr.Finish())
	assert.Len(t, endedToolSpans(rec), maxToolSpansPerIteration, "one oversized orphan fits, two do not")
}

func TestToolSpanTracker_NameIsRedactedAndBounded(t *testing.T) {
	// The name is stream-derived and lands on a Level 1 span the output
	// scan exempts, so it is redacted like the console summary and bounded
	// far below the SDK cap.
	tr, rec, _ := toolSpanFixture(t)
	secret := "ghp_" + strings.Repeat("A1b2C3d4", 5)
	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_09", Name: "mcp__vault__" + secret})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_09"})
	long := strings.Repeat("n", maxToolNameBytes*3)
	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_10", Name: long})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_10"})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 2)
	name := toolSpanAttrs(spans[0])["gen_ai.tool.name"].AsString()
	assert.NotContains(t, name, secret)
	assert.NotContains(t, spans[0].Name, secret)
	assert.True(t, strings.HasPrefix(name, "mcp__vault__"), "the non-secret part survives")
	assert.LessOrEqual(t, len(toolSpanAttrs(spans[1])["gen_ai.tool.name"].AsString()), maxToolNameBytes)
}

func TestToolSpanTracker_NameGoesThroughTheOutputSanitizer(t *testing.T) {
	// The name lands on a Level 1 span in the telemetry file the output
	// scan exempts, so it must get the same treatment as span content:
	// Unicode normalization (escapes, NUL, zero-width and bidi overrides)
	// and then secret redaction — not the secret pass alone.
	tr, rec, _ := toolSpanFixture(t)
	// (A name with a terminal escape sequence is masked whole instead:
	// TestToolSpanTracker_ANameTheNormalizerStrippedIsMaskedWhole.)
	cases := map[string]string{
		"toolu_12": "Bash\u200b\u202eevil",
		"toolu_13": "Bash\x00nul",
	}
	for id, name := range cases {
		tr.Handle(agentruntime.ToolUseEvent{ID: id, Name: name})
		tr.Handle(agentruntime.ToolResultEvent{ID: id})
	}
	spans := endedToolSpans(rec)
	require.Len(t, spans, 2)
	for _, s := range spans {
		name := toolSpanAttrs(s)["gen_ai.tool.name"].AsString()
		for _, bad := range []string{"\u200b", "\u202e", "\x00"} {
			assert.NotContains(t, name, bad, "attribute must be normalized")
			assert.NotContains(t, s.Name, bad, "span name must be normalized")
		}
		assert.True(t, strings.HasPrefix(name, "Bash"), "the visible part survives: %q", name)
	}

	// A name that sanitizes to nothing shows nothing: no attribute, and the
	// bare operation as the span name — never the unsanitized bytes.
	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_14", Name: "\u200b\u202e"})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_14"})
	spans = endedToolSpans(rec)
	require.Len(t, spans, 3)
	assert.Equal(t, "execute_tool", spans[2].Name)
	assert.NotContains(t, toolSpanAttrs(spans[2]), attribute.Key("gen_ai.tool.name"))
}

func TestToolSpanTracker_ANameTheNormalizerStrippedIsMaskedWhole(t *testing.T) {
	// A colour code ends at the next letter, so stripping ESC [ g takes the
	// g of ghp_ and leaves a body no pattern matches, and a title code's
	// payload is text no pattern sees. Such a name is masked whole
	// (redactText), with no scan of the text as written to second-guess it.
	// The token is not in the runner env, so only a pattern could have
	// caught it.
	token := "ghp_" + strings.Repeat("r", 36)
	tr, rec, _ := toolSpanFixture(t)
	for id, name := range map[string]string{
		"toolu_15": "\x1b[" + token,
		"toolu_16": "Bash\x1b]" + token + "\x07",
		"toolu_17": "\x1b[" + token + " " + token, // one finding either way: no count can tell
	} {
		tr.Handle(agentruntime.ToolUseEvent{ID: id, Name: name})
		tr.Handle(agentruntime.ToolResultEvent{ID: id})
	}
	spans := endedToolSpans(rec)
	require.Len(t, spans, 3)
	for _, s := range spans {
		assert.NotContains(t, s.Name, token[4:])
		assert.Equal(t, "***", toolSpanAttrs(s)["gen_ai.tool.name"].AsString())
	}
}

func TestToolSpanTracker_AnInvalidByteInsideASecretIsMaskedWhole(t *testing.T) {
	// An invalid byte inside a token keeps every pattern from matching it,
	// and ToValidUTF8 on the way to the span would then join the halves
	// (an oversized result's id reaches the tracker as raw line bytes).
	// redactText masks such a string whole; safeID drops the id.
	token := "ghp_a" + "\xff" + strings.Repeat("r", 35)
	tr, rec, _ := toolSpanFixture(t)
	tr.Handle(agentruntime.ToolUseEvent{ID: token, Name: token})
	tr.Handle(agentruntime.ToolResultEvent{ID: token})
	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.NotContains(t, spans[0].Name, "rrrrrrrrrrrr")
	attrs := toolSpanAttrs(spans[0])
	assert.Equal(t, "***", attrs["gen_ai.tool.name"].AsString())
	assert.NotContains(t, attrs, attribute.Key("gen_ai.tool.call.id"))
}

func TestRecordToolSpanOverflow_MarksAgentSpanOnlyWhenDropped(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	_, clean := tp.Tracer("test").Start(context.Background(), "agent")
	recordToolSpanOverflow(clean, 0)
	clean.End()
	_, over := tp.Tracer("test").Start(context.Background(), "agent")
	recordToolSpanOverflow(over, 3)
	over.End()

	ended := rec.Ended()
	require.Len(t, ended, 2)
	assert.NotContains(t, toolSpanAttrs(tracetest.SpanStubFromReadOnlySpan(ended[0])), attribute.Key("fullsend.tool_spans.dropped"))
	assert.Equal(t, int64(3), toolSpanAttrs(tracetest.SpanStubFromReadOnlySpan(ended[1]))["fullsend.tool_spans.dropped"].AsInt64())
}

func TestToolSpanTracker_NilIsInert(t *testing.T) {
	var tr *toolSpanTracker
	assert.NotPanics(t, func() {
		tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_08", Name: "Bash"})
		tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_08"})
		tr.Finish()
	})
}

// spanHooks is a span processor that reports span starts and ends as they
// happen, so a test can observe what else had run by then.
type spanHooks struct{ onStart, onEnd func(name string) }

func (h spanHooks) OnStart(_ context.Context, s sdktrace.ReadWriteSpan) { h.onStart(s.Name()) }
func (h spanHooks) OnEnd(s sdktrace.ReadOnlySpan)                       { h.onEnd(s.Name()) }
func (spanHooks) Shutdown(context.Context) error                        { return nil }
func (spanHooks) ForceFlush(context.Context) error                      { return nil }

func TestIterationEventHandler_RendersThenTracksThenCollects(t *testing.T) {
	// The tracker stamps a span's start and end when it handles the event,
	// so it runs before the collector — whose redaction pass scales with
	// the result's size — and after the renderer, which always goes first.
	c := newContentCollector(4096)
	partsAtStart, partsAtEnd := -1, -1
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanHooks{
		onStart: func(name string) {
			if name != "agent" {
				partsAtStart = len(c.parts)
			}
		},
		onEnd: func(string) { partsAtEnd = len(c.parts) },
	}))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	tracer := tp.Tracer("test")
	agentCtx, _ := tracer.Start(context.Background(), "agent")
	tr := newToolSpanTracker(tracer, agentCtx)

	var rendered []agentruntime.AgentEvent
	var spansAtRender, openAtRender []int
	handler := iterationEventHandler(func(e agentruntime.AgentEvent) {
		rendered = append(rendered, e)
		spansAtRender = append(spansAtRender, tr.created)
		openAtRender = append(openAtRender, len(tr.open))
	}, c, tr)
	require.NotNil(t, handler)

	handler(agentruntime.ToolUseEvent{ID: "toolu_09", Name: "Bash", Summary: "ls"})
	handler(agentruntime.ToolResultEvent{ID: "toolu_09", Result: "ok"})

	assert.Len(t, rendered, 2, "the console renderer sees every event")
	assert.Equal(t, 0, spansAtRender[0], "the renderer runs before the tracker opens the call's span")
	assert.Equal(t, 1, openAtRender[1], "and before the tracker ends it on the result")
	assert.Equal(t, 0, partsAtStart, "the span starts before the collector takes the tool_use")
	assert.Equal(t, 1, partsAtEnd, "the span ends before the collector takes the result")
	assert.Contains(t, c.Result("stop").OutputMessages, `"tool_call_response"`, "the collector still receives every event")
	assert.Empty(t, tr.open, "the tracker receives every event")
}

func TestIterationEventHandler_NilCollectorAndTrackerStillRender(t *testing.T) {
	// Tool spans are Level 1 metadata, so OnEvent is always set; supplying
	// it replaces the runtime's default renderer, which must therefore be
	// called here whatever else is off.
	var rendered []agentruntime.AgentEvent
	handler := iterationEventHandler(func(e agentruntime.AgentEvent) { rendered = append(rendered, e) }, nil, nil)
	require.NotNil(t, handler)
	handler(agentruntime.TextEvent{Text: "hello"})
	handler(agentruntime.ToolUseEvent{ID: "toolu_10", Name: "Bash"})
	assert.Len(t, rendered, 2)
}

func TestToolSpans_EndToEndFileSink(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT", "")
	t.Setenv("OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT", "")
	t.Setenv(telemetry.ContentCaptureEnvVar, "")

	dir := t.TempDir()
	tracer, cleanup := telemetry.Setup(dir, "test")
	agentCtx, agentSpan := tracer.Start(context.Background(), "agent")
	tr := newToolSpanTracker(tracer, agentCtx)
	tr.Handle(agentruntime.ToolUseEvent{ID: "toolu_11", Name: "Grep", Summary: "TODO"})
	tr.Handle(agentruntime.ToolResultEvent{ID: "toolu_11", Result: "3 hits"})
	tr.Finish()
	agentSpan.End()
	cleanup(context.Background())

	raw, err := os.ReadFile(filepath.Join(dir, telemetry.TelemetryFile))
	require.NoError(t, err)
	content := string(raw)
	assert.Equal(t, 1, strings.Count(content, `"execute_tool Grep"`))
	parent, err := json.Marshal(agentSpan.SpanContext().SpanID().String())
	require.NoError(t, err)
	assert.Contains(t, content, `"parentSpanId":`+string(parent),
		"the execute_tool span must be parented under the agent span in the file sink")
	assert.NotContains(t, content, "3 hits", "tool spans carry no content, gate off or on")
}

func TestToolSpanTracker_IDIsScannedBeforeItBecomesAnAttribute(t *testing.T) {
	// The id is stream-derived like the name and lands on a Level 1 span
	// the output scan exempts, so it gets the collector's redactID rule:
	// any finding drops the attribute (never a substituted id, which could
	// collide) while the raw id still keys use/result correlation.
	tr, rec, _ := toolSpanFixture(t)
	tainted := "toolu_ghp_" + strings.Repeat("A1b2C3d4", 5)
	tr.Handle(agentruntime.ToolUseEvent{ID: tainted, Name: "Bash"})
	tr.Handle(agentruntime.ToolResultEvent{ID: tainted, Result: "ok"})
	tr.Handle(agentruntime.ToolResultEvent{ID: "orphan_ghp_" + strings.Repeat("A1b2C3d4", 5)})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 2, "the tainted pair still correlates into one span, plus the orphan")
	for _, s := range spans {
		attrs := toolSpanAttrs(s)
		assert.NotContains(t, attrs, attribute.Key("gen_ai.tool.call.id"), "a finding drops the id attribute")
		assert.NotContains(t, s.Name+attrs["gen_ai.tool.name"].AsString(), "ghp_")
	}
	assert.Equal(t, codes.Ok, spans[0].Status.Code)
	assert.True(t, toolSpanAttrs(spans[1])["fullsend.tool.unmatched"].AsBool())
	assert.Empty(t, tr.open)
}

func TestToolSpanTracker_RawIDKeysCorrelationEvenWhenMasksCollide(t *testing.T) {
	// Two distinct tainted ids mask to the same token. Keying the open-call
	// map by the masked form would make the second call supersede the first;
	// keying by the raw id keeps both pairs correlated.
	tr, rec, _ := toolSpanFixture(t)
	a := "toolu_ghp_" + strings.Repeat("A1b2C3d4", 5)
	b := "toolu_ghp_" + strings.Repeat("Z9y8X7w6", 5)
	tr.Handle(agentruntime.ToolUseEvent{ID: a, Name: "Bash"})
	tr.Handle(agentruntime.ToolUseEvent{ID: b, Name: "Read"})
	tr.Handle(agentruntime.ToolResultEvent{ID: a})
	tr.Handle(agentruntime.ToolResultEvent{ID: b})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 2)
	for _, s := range spans {
		assert.Equal(t, codes.Ok, s.Status.Code)
		assert.NotContains(t, toolSpanAttrs(s), attribute.Key("error.type"))
		assert.NotContains(t, toolSpanAttrs(s), attribute.Key("gen_ai.tool.call.id"))
	}
	assert.Empty(t, tr.open)
}

func TestToolSpanTracker_StartedAtSetsSpanStart(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)
	started := time.Now().Add(-time.Minute)
	tr.Handle(agentruntime.ToolUseEvent{ID: "c1", Name: "bash", StartedAt: started})
	tr.Handle(agentruntime.ToolResultEvent{ID: "c1"})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.True(t, spans[0].StartTime.Equal(started), "the span covers the call, not the moment it was reported")
	assert.GreaterOrEqual(t, spans[0].EndTime.Sub(spans[0].StartTime), time.Minute)
}

func TestToolSpanTracker_ZeroStartedAtUsesReceipt(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)
	before := time.Now()
	tr.Handle(agentruntime.ToolUseEvent{ID: "c1", Name: "Bash"})
	tr.Handle(agentruntime.ToolResultEvent{ID: "c1"})

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.False(t, spans[0].StartTime.Before(before))
}

func TestToolSpanTracker_PiEndWithNoStartIsUnmatched(t *testing.T) {
	// The real parser in front of the tracker: an end whose start line was
	// skipped must not read as a normal call to EM-002.
	tr, rec, _ := toolSpanFixture(t)
	wire := `{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","result":"out","isError":false}` + "\n"
	_, err := agentruntime.ParsePiStream(strings.NewReader(wire), tr.Handle)
	require.NoError(t, err)

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.Contains(t, spans[0].Attributes, attribute.Bool("fullsend.tool.unmatched", true))
}

func TestToolSpanTracker_PiStartAndEndIsANormalSpan(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)
	wire := `{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"ls"}}` + "\n" +
		`{"type":"tool_execution_end","toolCallId":"c1","toolName":"bash","result":"out","isError":false}` + "\n"
	_, err := agentruntime.ParsePiStream(strings.NewReader(wire), tr.Handle)
	require.NoError(t, err)

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.Equal(t, "execute_tool bash", spans[0].Name)
	assert.NotContains(t, spans[0].Attributes, attribute.Bool("fullsend.tool.unmatched", true))
}

func TestToolSpanTracker_PiCutOffCallIsUnanswered(t *testing.T) {
	// The real parser in front of the tracker: a start with no end must close
	// as unanswered, spanning from when the start was read.
	tr, rec, _ := toolSpanFixture(t)
	before := time.Now()
	wire := `{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"sleep 999"}}` + "\n"
	_, err := agentruntime.ParsePiStream(strings.NewReader(wire), tr.Handle)
	require.NoError(t, err)
	assert.Empty(t, endedToolSpans(rec), "still open until Finish")
	tr.Finish()

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.Equal(t, "execute_tool bash", spans[0].Name)
	assert.Contains(t, spans[0].Attributes, attribute.String("error.type", "unanswered"))
	assert.False(t, spans[0].StartTime.Before(before))
}

// parseCodexFixture runs a codex exec --json fixture through the real parser
// into the tracker.
func parseCodexFixture(t *testing.T, tr *toolSpanTracker, name string) {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "runtime", "testdata", "codex", name))
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	_, err = agentruntime.ParseCodexStream(f, tr.Handle)
	require.NoError(t, err)
}

func TestToolSpanTracker_CodexLiveCaptureHasNoUnansweredCall(t *testing.T) {
	// The live codex capture through the real parser: one execute_tool span
	// per call, each closed by its own result. The spans are compared as a
	// set, not in order, so a re-capture in which the model orders the
	// calls differently needs no edit here.
	tr, rec, _ := toolSpanFixture(t)
	parseCodexFixture(t, tr, "basic_run.ndjson")
	assert.Zero(t, tr.Finish())

	var names []string
	ids := map[string]bool{}
	for _, s := range endedToolSpans(rec) {
		names = append(names, s.Name)
		attrs := toolSpanAttrs(s)
		id := attrs[attribute.Key("gen_ai.tool.call.id")].AsString()
		assert.NotEmpty(t, id, s.Name)
		assert.False(t, ids[id], "call id %q has one span", id)
		ids[id] = true
		assert.NotContains(t, attrs, attribute.Key("error.type"), s.Name)
		assert.NotContains(t, attrs, attribute.Key("fullsend.tool.unmatched"), s.Name)
		assert.Equal(t, codes.Ok, s.Status.Code, s.Name)
	}
	assert.ElementsMatch(t, []string{"execute_tool Bash", "execute_tool Write", "execute_tool Bash"}, names,
		"the capture's two commands and its file write")
}

func TestToolSpanTracker_CodexEveryItemKind(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)
	parseCodexFixture(t, tr, "mcp_and_file_change.ndjson")
	assert.Zero(t, tr.Finish())

	failed := map[string]bool{}
	var ids []string
	for _, s := range endedToolSpans(rec) {
		attrs := toolSpanAttrs(s)
		id := attrs[attribute.Key("gen_ai.tool.call.id")].AsString()
		ids = append(ids, id)
		if v, ok := attrs[attribute.Key("error.type")]; ok {
			assert.Equal(t, "tool_error", v.AsString(), "no call in the fixture is unanswered")
			failed[id] = true
		}
	}
	assert.ElementsMatch(t, []string{
		"item_1#0", "item_1#1", "item_1#2", "item_2", "item_3",
		"item_4", "item_5", "item_6", "item_8", "item_9",
	}, ids, "one span per call, each file of a patch its own")
	assert.Equal(t, map[string]bool{"item_2": true, "item_4": true, "item_8": true}, failed,
		"the failed patch, the errored MCP call and the declined command")
}

func TestToolSpanTracker_CodexSpanCoversTheCall(t *testing.T) {
	// The real parser in front of the tracker. A call whose item.started was
	// read starts its span at that instant, which the parser stamps on
	// ToolUseEvent.StartedAt; one without (item_2) starts when the call is
	// reported. The stream is read in microseconds, so before each result
	// reaches the tracker the test waits for the clock to pass the call's
	// start: a span that ended where it started would then show.
	tr, rec, _ := toolSpanFixture(t)
	f, err := os.Open(filepath.Join("..", "runtime", "testdata", "codex", "mcp_and_file_change.ndjson"))
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })

	type window struct{ startedAt, before, after time.Time }
	calls := map[string]window{}
	_, err = agentruntime.ParseCodexStream(f, func(evt agentruntime.AgentEvent) {
		switch e := evt.(type) {
		case agentruntime.ToolUseEvent:
			w := window{startedAt: e.StartedAt, before: time.Now()}
			tr.Handle(evt)
			w.after = time.Now()
			calls[e.ID] = w
			return
		case agentruntime.ToolResultEvent:
			for w := calls[e.ID]; !time.Now().After(w.after); {
			}
		}
		tr.Handle(evt)
	})
	require.NoError(t, err)
	assert.Zero(t, tr.Finish())

	spans := map[string]tracetest.SpanStub{}
	for _, s := range endedToolSpans(rec) {
		spans[toolSpanAttrs(s)[attribute.Key("gen_ai.tool.call.id")].AsString()] = s
	}
	for _, id := range []string{"item_1#0", "item_1#1", "item_1#2", "item_3"} {
		require.Contains(t, spans, id)
		w := calls[id]
		require.False(t, w.startedAt.IsZero(), "%s: the parser read its item.started", id)
		assert.True(t, spans[id].StartTime.Equal(w.startedAt), "%s: the span starts at item.started", id)
		assert.Positive(t, spans[id].EndTime.Sub(spans[id].StartTime), id)
	}

	require.Contains(t, spans, "item_2")
	w := calls["item_2"]
	require.True(t, w.startedAt.IsZero(), "item_2 has no item.started")
	start := spans["item_2"].StartTime
	assert.False(t, start.Before(w.before) || start.After(w.after),
		"with no item.started, the span starts when the call is reported")
	assert.Positive(t, spans["item_2"].EndTime.Sub(start))
}

func TestToolSpanTracker_CodexUnfinishedItemEndsUnanswered(t *testing.T) {
	// At turn end codex completes every item that started without
	// completing, still in_progress (reconcile_unfinished_started_items):
	// the call never finished, so its span is not Ok.
	tr, rec, _ := toolSpanFixture(t)
	item := `{"id":"item_1","type":"command_execution","command":"sleep 60","aggregated_output":"","exit_code":null,"status":"in_progress"}`
	wire := `{"type":"item.started","item":` + item + "}\n" +
		`{"type":"item.completed","item":` + item + "}\n" +
		`{"type":"turn.failed","error":{"message":"stopped"}}` + "\n"
	_, err := agentruntime.ParseCodexStream(strings.NewReader(wire), tr.Handle)
	require.NoError(t, err)
	assert.Zero(t, tr.Finish())

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.Equal(t, "unanswered", toolSpanAttrs(spans[0])[attribute.Key("error.type")].AsString())
	assert.Equal(t, codes.Error, spans[0].Status.Code)
}

func TestToolSpanTracker_CodexOversizedEndIsAnsweredNotDropped(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)
	big := strings.Repeat("x", 1024*1024)
	wire := `{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"cat big.log","aggregated_output":"","exit_code":null,"status":"in_progress"}}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"cat big.log","aggregated_output":"` + big + `","exit_code":0,"status":"completed"}}` + "\n"
	_, err := agentruntime.ParseCodexStream(strings.NewReader(wire), tr.Handle)
	require.NoError(t, err)
	assert.Zero(t, tr.Finish())

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.Equal(t, "execute_tool Bash", spans[0].Name)
	assert.Contains(t, spans[0].Attributes, attribute.Bool("fullsend.tool.result_oversized", true))
	assert.NotContains(t, toolSpanAttrs(spans[0]), attribute.Key("error.type"))
	assert.Equal(t, codes.Unset, spans[0].Status.Code)
}

func TestToolSpanTracker_PiOversizedEndIsAnsweredNotUnanswered(t *testing.T) {
	tr, rec, _ := toolSpanFixture(t)
	big := strings.Repeat("x", 1024*1024+10)
	wire := `{"type":"tool_execution_start","toolCallId":"c1","toolName":"read","args":{"path":"/big"}}` + "\n" +
		`{"type":"tool_execution_end","toolCallId":"c1","toolName":"read","result":{"content":[{"type":"text","text":"` + big + `"}]},"isError":false}` + "\n"
	_, err := agentruntime.ParsePiStream(strings.NewReader(wire), tr.Handle)
	require.NoError(t, err)
	tr.Finish()

	spans := endedToolSpans(rec)
	require.Len(t, spans, 1)
	assert.Contains(t, spans[0].Attributes, attribute.Bool("fullsend.tool.result_oversized", true))
	assert.NotContains(t, spans[0].Attributes, attribute.String("error.type", "unanswered"))
}
