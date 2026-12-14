package runtime

import (
	"bufio"
	"encoding/json"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Pi --mode json event types and field paths are taken from earendil-works/pi
// v0.84.2: packages/coding-agent/docs/json.md, packages/ai/src/types.ts
// (Usage, AssistantMessage, StopReason), packages/coding-agent/src/modes/json-event.ts,
// and packages/coding-agent/src/core/agent-session.ts (AgentSessionEvent:
// agent_end.willRetry, auto_retry_*, agent_settled and the compaction_end
// fields are only defined there; json.md names compaction_* without a shape).
// Fixtures under testdata/pi/ are constructed to that schema (not a live capture);
// regenerate with testdata/pi/regen.sh when a recorded run is available.
// Re-verify after pi releases change the wire format (fast cadence: ~weekly
// minors; 0.84.0 changed message_update to delta-only).

// piEnvelope is the common shape of every NDJSON line from pi --mode json.
type piEnvelope struct {
	Type string `json:"type"`
}

// session header — first line; schema version is an int, id is the session UUID.
// There is no model field on the header (model lives on AssistantMessage).
type piSessionEvent struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
}

type piCost struct {
	Total float64 `json:"total"`
}

// piUsage matches packages/ai/src/types.ts Usage (camelCase).
type piUsage struct {
	Input      int    `json:"input"`
	Output     int    `json:"output"`
	CacheRead  int    `json:"cacheRead"`
	CacheWrite int    `json:"cacheWrite"`
	Reasoning  *int   `json:"reasoning"`
	Cost       piCost `json:"cost"`
}

func (u piUsage) reasoningTokens() int {
	if u.Reasoning == nil {
		return 0
	}
	return *u.Reasoning
}

// piWireMessage is the subset of UserMessage | AssistantMessage | ToolResultMessage
// that parsePiStream reads. Unknown roles are ignored.
type piWireMessage struct {
	Role         string  `json:"role"`
	Model        string  `json:"model"`
	Usage        piUsage `json:"usage"`
	StopReason   string  `json:"stopReason"`
	ErrorMessage string  `json:"errorMessage"`
}

type piMessageEvent struct {
	Message piWireMessage `json:"message"`
}

type piDeltaEvent struct {
	Type  string `json:"type"`
	Delta string `json:"delta"`
}

type piMessageUpdateEvent struct {
	AssistantMessageEvent piDeltaEvent `json:"assistantMessageEvent"`
}

// piToolExecutionStartEvent carries the tool arguments; the ToolUseEvent
// summary is built from them (like Claude's extractSafeContext) and, with
// the arguments and the time this line was read, held until the matching
// tool_execution_end.
type piToolExecutionStartEvent struct {
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
}

// piOversizedEndRe matches the start of a tool_execution_end line as pi writes
// it (agent-loop.ts emitToolExecutionEnd: type, toolCallId and toolName come
// before result), so the call's id survives in the prefix the parser keeps
// when the whole line exceeds streamBufSize.
var piOversizedEndRe = regexp.MustCompile(`^\{"type":"tool_execution_end","toolCallId":"([^"\\]{1,256})","toolName":"([^"\\]{1,256})"`)

// Pi writes type and messages first, then adds willRetry to the outer event.
var piAgentEndHeader = regexp.MustCompile(`^\s*\{\s*"type"\s*:\s*"agent_end"\s*,\s*"messages"\s*:\s*\[`)
var piNonAssistantMessage = regexp.MustCompile(`^\s*\{\s*"role"\s*:\s*"(user|toolResult|system|custom)"`)

// readPiAgentEnd retains the last assistant and the fields after messages
// (including willRetry). It reads one history entry at a time, so a long
// session does not require buffering the whole line. fragment starts after '['.
func readPiAgentEnd(br *bufio.Reader, fragment []byte) ([]byte, error) {
	const header = `{"type":"agent_end","messages":[`
	var message, lastAssistant, tail []byte
	var quoted, escaped, oversized bool
	depth := 0
	valid := true
	appendPart := func(part []byte) {
		n := min(len(part), streamBufSize-len(message))
		message = append(message, part[:n]...)
		oversized = oversized || n < len(part)
	}
	finishMessage := func() {
		if oversized {
			// An oversized non-assistant entry is skipped. An oversized
			// assistant is the latest outcome we cannot read, so drop any
			// earlier assistant and keep scanning for a later readable one.
			if !piNonAssistantMessage.Match(message) {
				lastAssistant = lastAssistant[:0]
			}
		} else {
			var msg piWireMessage
			if err := json.Unmarshal(message, &msg); err != nil {
				valid = false
			} else if msg.Role == "assistant" {
				lastAssistant = append(lastAssistant[:0], message...)
			}
		}
		message = message[:0]
		oversized = false
	}

	for more := true; ; {
		start := 0
		for i, b := range fragment {
			if !valid || tail != nil {
				break
			}
			switch {
			case escaped:
				escaped = false
			case quoted && b == '\\':
				escaped = true
			case b == '"':
				quoted = !quoted
			case quoted:
				continue
			case b == '{' || b == '[':
				depth++
			case depth == 0 && (b == ',' || b == ']'):
				appendPart(fragment[start:i])
				finishMessage()
				start = i + 1
				if b == ']' {
					tail = []byte{']'}
				}
			case b == '}' || b == ']':
				depth--
			}
		}
		if valid {
			if tail == nil {
				appendPart(fragment[start:])
			} else if len(tail)+len(fragment[start:]) <= streamBufSize {
				tail = append(tail, fragment[start:]...)
			} else {
				valid = false
			}
		}
		if !more {
			break
		}
		var err error
		fragment, more, err = br.ReadLine()
		if err != nil {
			return nil, err
		}
	}
	if !valid || tail == nil || len(lastAssistant) == 0 {
		return nil, nil
	}
	line := append([]byte(header), lastAssistant...)
	return append(line, tail...), nil
}

// piToolCall is what tool_execution_start leaves for the matching
// tool_execution_end.
type piToolCall struct {
	seq       int
	name      string
	context   string
	arguments string
	startedAt time.Time
}

type piToolExecutionEndEvent struct {
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Result     json.RawMessage `json:"result"`
	IsError    bool            `json:"isError"`
}

// piToolContext returns a redacted one-line summary of a pi tool call from
// its arguments. Tool and argument names are pi's (lowercase tools;
// packages/coding-agent/src/core/tools/*.ts schemas: bash.command,
// read/write/edit.path, ls.path, grep/find.pattern). Each argument is
// redacted before it is collapsed or capped — the secret patterns need the
// whole token, so a display cut landing mid-token would let the fragment
// through. Tools outside pi's built-in set (extension tools, ADR 0094)
// show their first string-valued argument among the conventional names
// path, file, pattern, query, command, so live progress is not blank for
// them; anything else yields "".
func piToolContext(toolName string, args json.RawMessage) string {
	if len(args) == 0 {
		return ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return ""
	}
	str := func(key string) string {
		var s string
		if raw, ok := fields[key]; ok && json.Unmarshal(raw, &s) == nil {
			return redactSummary(s)
		}
		return ""
	}
	capRunes := func(s string, n int) string {
		if utf8.RuneCountInString(s) > n {
			return string([]rune(s)[:n]) + "…"
		}
		return s
	}
	switch toolName {
	case "bash":
		if cmd := collapseCommand(str("command")); cmd != "" {
			return "$ " + cmd
		}
	case "read", "write", "edit", "ls":
		return capRunes(str("path"), maxPathDisplay)
	case "grep", "find":
		return capRunes(str("pattern"), maxPatternDisplay)
	default:
		for _, key := range []string{"path", "file", "pattern", "query", "command"} {
			if s := str(key); s != "" {
				if key == "path" || key == "file" {
					return capRunes(s, maxPathDisplay)
				}
				return capRunes(s, maxPatternDisplay)
			}
		}
	}
	return ""
}

type piAgentEndEvent struct {
	Messages  []piWireMessage `json:"messages"`
	WillRetry bool            `json:"willRetry"`
}

// piCompactionEndEvent reads the one compaction_end field the parser needs;
// willRetry=true means pi re-runs the interrupted turn.
type piCompactionEndEvent struct {
	WillRetry bool `json:"willRetry"`
}

// piAutoRetryStartEvent is AgentSession's auto_retry_start, emitted before a
// retryable failure is re-attempted.
type piAutoRetryStartEvent struct {
	Attempt      int    `json:"attempt"`
	MaxAttempts  int    `json:"maxAttempts"`
	DelayMs      int    `json:"delayMs"`
	ErrorMessage string `json:"errorMessage"`
}

func piLastAssistant(messages []piWireMessage) (piWireMessage, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			return messages[i], true
		}
	}
	return piWireMessage{}, false
}

// piSummaryMax bounds tool-result summaries so a large payload cannot flood
// the renderer. One-line titles from other runtimes are well under this.
const piSummaryMax = 1024

type piContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// piToolResult is the AgentToolResult shape on tool_execution_end.result
// (packages/agent/src/types.ts): text lives at content[].text, not top-level
// output/text/error/message keys.
type piToolResult struct {
	Content []piContentBlock `json:"content"`
}

// piTruncate caps s at n bytes, stepping back to a rune boundary so the cut
// never splits a valid rune. A rune is at most utf8.UTFMax bytes, so if no
// boundary is found within that distance the input was already invalid and
// the cut is made at n as-is rather than walking further back.
func piTruncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for back := 0; back < utf8.UTFMax; back++ {
		if n-back == 0 || utf8.RuneStart(s[n-back]) {
			return s[:n-back]
		}
	}
	return s[:n]
}

// piSummarize redacts before truncating: the secret patterns need the whole
// token, so a cut that lands mid-token would let the fragment through.
func piSummarize(s string) string {
	return piTruncate(redactSummary(s), piSummaryMax)
}

func piResultSummary(raw json.RawMessage) string {
	text, _ := piResultText(raw)
	return piSummarize(text)
}

// piContentText joins a result's text blocks and reports whether it skipped
// a block of another type.
func piContentText(blocks []piContentBlock) (text string, partial bool) {
	var b strings.Builder
	for _, c := range blocks {
		if c.Type != "" && c.Type != "text" {
			partial = true
			continue
		}
		if c.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(c.Text)
	}
	return b.String(), partial
}

// piResultText returns a tool_execution_end result as ToolResultEvent carries
// it: the raw text, unredacted and uncut, for the Level 3 content collector
// only. partial reports a skipped non-text block, as for Claude. An object
// with no content list is an empty result, as pi 1.5.0 treats it (content ??
// []; an untyped extension tool can return one). Anything else is dropped and
// partial set, also as for Claude, rather than kept as JSON, since the
// redactor is written for plain text and JSON escapes can hide a secret from
// it. With no text left, the collector keeps a part only for a failed call
// (see contentBytes).
func piResultText(raw json.RawMessage) (text string, partial bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, false
	}
	var res piToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", true
	}
	return piContentText(res.Content)
}

// piIsErrorStop reports whether a StopReason means the run failed. Pi's union
// (packages/ai/src/types.ts) is pending|stop|length|toolUse|error|aborted|
// deferred. "length" (max output tokens) is deliberately not an error at this
// level: pi may compact and continue a recoverable length stop on its own
// (agent-session.ts isRecoverableLength — handled here as a continued run),
// and when it does not, the truncated answer is still a finished run; the
// cutoff stays visible as ResultEvent.Subtype.
func piIsErrorStop(reason string) bool {
	return reason == "error" || reason == "aborted"
}

// ParsePiStream exposes parsePiStream to the cli package's redaction
// invariant test, which needs this parser in front of the Level 3 collector.
func ParsePiStream(r io.Reader, onEvent func(AgentEvent)) (sessionID string, err error) {
	return parsePiStream(r, onEvent)
}

// parsePiStream reads NDJSON from pi's --mode json output and emits
// normalized AgentEvent values via the onEvent callback. It returns the
// sessionID captured from the session header's `id` field. Exactly one
// ResultEvent is emitted per call — also when a read error is returned, in
// which case the result reports the stream as incomplete unless it had
// already settled — so callers must not treat a non-nil error as "no
// result was delivered".
//
// Pi's wire format (v0.84.2), re-checked at the pinned 0.85.0. Note where
// these shapes actually come from: json-event.js only projects
// message_update and passes everything else through, so its being
// byte-identical proves little on its own. The header comes from
// core/session-manager.js, which still emits the same literal with
// CURRENT_SESSION_VERSION = 3; the event types come from
// core/agent-session.js, which differs only in compaction/idle lifecycle
// and emits an unchanged set of type literals; modes/print-mode.js and
// modes/json-event.js, which serialize them, are byte-identical:
//   - Session header {type:session, version:3, id, timestamp, cwd} — no model.
//   - Streaming deltas arrive as message_update.assistantMessageEvent
//     (text_delta / thinking_delta). message_end.message is authoritative.
//   - Tool calls are tool_execution_start {toolCallId, toolName, args} and
//     tool_execution_end {toolCallId, toolName, result, isError}; pi emits
//     the end after its afterToolCall hooks (agent-loop.ts, confirmed on a
//     live pi 1.5.0 run), so result is what a tool_result hook left. This
//     parser holds both events until the end, because a failed call's
//     summary needs the result, and then emits a ToolUseEvent, carrying the
//     call's id and arguments and when its start was read, then a
//     ToolResultEvent with the result text. A call with no end when the
//     stream stops (a kill or timeout) gets its ToolUseEvent then, ahead of
//     the ResultEvent, with no ToolResultEvent, so the tracker closes it as
//     unanswered. The ToolUseEvent summary is the argument context captured
//     at start (command/path/pattern, as for Claude and OpenCode); on
//     isError the result text is appended so failures are diagnosable. A
//     successful call never surfaces its output: tools with no known
//     context (extension tools) get an empty summary. Result text stands
//     alone only when no start was seen for the call.
//   - Usage/cost on AssistantMessage are camelCase; cost is a nested object.
//   - agent_end is {messages, willRetry} — stopReason lives on the assistant
//     message, not on the agent_end envelope. willRetry=true is a retry
//     checkpoint. willRetry=false is not terminal either: AgentSession may
//     continue the same prompt after it (compact-and-retry on overflow or a
//     recoverable length stop, or follow-ups queued by agent_end extension
//     handlers), which shows up as another agent_start. agent_settled is the
//     end-of-prompt marker (agent-session.ts _runAgentPrompt), and pi runs
//     one prompt per positional message, so the result from the last
//     willRetry=false agent_end is held and the single ResultEvent is
//     emitted at EOF — unless the stream stopped inside a compaction
//     window (pi may have been about to retry: reported as incomplete).
//   - auto_retry_start {attempt, maxAttempts, delayMs, errorMessage} precedes
//     each automatic retry and maps directly onto RetryEvent.
//   - Built-in tool names are lowercase (read, bash, edit, write, grep, find,
//     ls — packages/coding-agent/src/core/tools/index.ts) — the hook adapter
//     translates to Claude-name vocabulary (#608).
//   - --mode json exits 0 on model error (stopReason: error/aborted only
//     maps to exit 1 in text mode) — ParseTranscriptFile must detect errors
//     from the stream, not the exit code.
func parsePiStream(r io.Reader, onEvent func(AgentEvent)) (sessionID string, err error) {
	return parsePiStreamLines(r, onEvent, nil)
}

// parsePiStreamLines is parsePiStream with a per-line liveness hook: onLine
// (nil ok) is called for every well-formed JSON line — including the
// lifecycle types that map to no AgentEvent, such as tool_execution_update,
// emitted continuously while a tool streams output — and for every fully
// consumed line too large to parse (> streamBufSize). Any stream activity is
// proof of life, so the stall watchdog counts lines, not just the sparser
// semantic events.
func parsePiStreamLines(r io.Reader, onEvent func(AgentEvent), onLine func()) (sessionID string, err error) {
	br := bufio.NewReaderSize(r, streamBufSize)

	var (
		numTurns        int
		totalCostUSD    float64
		totalInput      int
		totalOutput     int
		totalReasoning  int
		totalCacheRead  int
		totalCacheWrite int
		sawError        bool
		lastErrorMsg    string
		lastStopReason  string
		// Error state parked at the most recent checkpoint (retry or
		// continued run), so a stream that dies before the next attempt
		// produces anything can still report why. Consulted by the EOF
		// fallback only while no assistant message has arrived since.
		checkpointErrMsg string
		checkpointStop   string
		// Result built at the last willRetry=false agent_end. It is
		// discarded if the run continues, promoted to settledResult on
		// agent_settled, and whichever exists is emitted once at EOF — so a
		// later prompt in the same invocation (pi runs one prompt per
		// positional message) replaces it rather than being dropped.
		// priorFailed keeps an earlier prompt's failure sticky; it lives
		// outside the per-run error state because checkpoint() resets that.
		// compacting marks the result in-flight: pi is compacting after the
		// run and may still retry, so a stream that dies in that window must
		// not report it.
		pendingResult *ResultEvent
		settledResult *ResultEvent
		priorFailed   bool
		priorErrMsg   string
		compacting    bool
		sawAgentEnd   bool
		emittedInit   bool
		// A recovered end waits for Pi to confirm that the prompt settled.
		awaitingSettled bool
		// In-flight tool calls, keyed by toolCallId; an entry exists for
		// every start seen, even when the context is "".
		toolCalls   = map[string]piToolCall{}
		toolCallSeq int
	)

	emitInit := func(model string) {
		if emittedInit || model == "" {
			return
		}
		emittedInit = true
		onEvent(InitEvent{Model: model})
	}

	accumulateAssistant := func(msg piWireMessage) {
		if msg.Role != "assistant" {
			return
		}
		emitInit(msg.Model)
		numTurns++
		totalCostUSD += msg.Usage.Cost.Total
		totalInput += msg.Usage.Input
		totalOutput += msg.Usage.Output
		totalReasoning += msg.Usage.reasoningTokens()
		totalCacheRead += msg.Usage.CacheRead
		totalCacheWrite += msg.Usage.CacheWrite
		lastStopReason = msg.StopReason
		if msg.ErrorMessage != "" {
			lastErrorMsg = redactSummary(msg.ErrorMessage)
		}
		if piIsErrorStop(msg.StopReason) {
			sawError = true
			onEvent(ErrorEvent{
				ErrorType: msg.StopReason,
				Message:   lastErrorMsg,
			})
		}
		onEvent(TokensEvent{
			InputTokens:     msg.Usage.Input,
			OutputTokens:    msg.Usage.Output,
			ReasoningTokens: msg.Usage.reasoningTokens(),
			CacheRead:       msg.Usage.CacheRead,
			CacheWrite:      msg.Usage.CacheWrite,
		})
	}

	// checkpoint discards the failed attempt's error so a later successful
	// agent_end is not sticky-IsError, parking it for the EOF fallback.
	checkpoint := func(messages []piWireMessage) {
		checkpointErrMsg, checkpointStop = lastErrorMsg, lastStopReason
		if msg, ok := piLastAssistant(messages); ok {
			if msg.StopReason != "" {
				checkpointStop = msg.StopReason
			}
			if msg.ErrorMessage != "" {
				checkpointErrMsg = redactSummary(msg.ErrorMessage)
			}
		}
		sawError = false
		lastErrorMsg = ""
		lastStopReason = ""
	}

	buildResult := func(isErr bool, errMsg, subtype string) *ResultEvent {
		return &ResultEvent{
			NumTurns:                 numTurns,
			TotalCostUSD:             totalCostUSD,
			IsError:                  isErr,
			ErrorMessage:             errMsg,
			Subtype:                  subtype,
			InputTokens:              totalInput,
			OutputTokens:             totalOutput,
			ReasoningTokens:          totalReasoning,
			CacheCreationInputTokens: totalCacheWrite,
			CacheReadInputTokens:     totalCacheRead,
		}
	}

	// discardPending drops a result that turned out not to be final because
	// the run continues; the state it captured becomes the checkpoint.
	discardPending := func() {
		pendingResult = nil
		compacting = false
		sawAgentEnd = false
		awaitingSettled = false
		checkpoint(nil)
	}

	// endCall reports a finished call: its ToolUseEvent, then its
	// ToolResultEvent. oversized means the end line exceeded streamBufSize, so
	// only the id and name were recovered: the result is reported lost and
	// isError unknown, and the summary is the start's context alone.
	endCall := func(id, name string, result json.RawMessage, isError, oversized bool) {
		call, sawStart := toolCalls[id]
		delete(toolCalls, id)
		summary := call.context
		if !oversized && (isError || !sawStart) {
			if text := piResultSummary(result); text != "" {
				if summary != "" {
					summary = piTruncate(summary+": "+text, piSummaryMax)
				} else {
					summary = text
				}
			}
		}
		use := ToolUseEvent{
			Name:      name,
			Summary:   summary,
			Arguments: call.arguments,
			StartedAt: call.startedAt,
		}
		// With no start seen (its line was over streamBufSize) there is no
		// call to match: the id stays off, so the result reads as unmatched,
		// as on Claude, and the call still counts.
		if sawStart {
			use.ID = id
		}
		onEvent(use)
		if id == "" {
			return
		}
		if oversized {
			onEvent(ToolResultEvent{ID: id, Oversized: true})
			return
		}
		text, partial := piResultText(result)
		onEvent(ToolResultEvent{ID: id, Result: text, IsError: isError, Partial: partial})
	}

	// reportUnfinishedCalls emits a ToolUseEvent, in start order, for each call
	// whose tool_execution_end never came. No ToolResultEvent follows.
	reportUnfinishedCalls := func() {
		ids := make([]string, 0, len(toolCalls))
		for id := range toolCalls {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return toolCalls[ids[i]].seq < toolCalls[ids[j]].seq })
		for _, id := range ids {
			call := toolCalls[id]
			onEvent(ToolUseEvent{
				ID:        id,
				Name:      call.name,
				Summary:   call.context,
				Arguments: call.arguments,
				StartedAt: call.startedAt,
			})
			delete(toolCalls, id)
		}
	}

	// finish emits the stream's single ResultEvent. lost is true when the
	// stream ended with a read error rather than EOF: the process may still
	// have been running, so an unsettled result is not evidence of completion.
	finish := func(lost bool) {
		reportUnfinishedCalls()
		if compacting || ((lost || awaitingSettled) && pendingResult != nil) {
			// Pi may still have been retrying, or the recovered end never settled.
			discardPending()
		}
		switch {
		case pendingResult != nil:
			// Clean EOF after the terminal agent_end but before
			// agent_settled: pi exited, so treated as finished (a kill in
			// that window already fails the run by exit code; only a
			// stopReason of "length" could read as success here).
			onEvent(*pendingResult)
			return
		case sawAgentEnd && settledResult != nil:
			onEvent(*settledResult)
			return
		}

		// No terminal agent_end for the last run: the stream is incomplete.
		// --mode json exits 0 on model error, so a missing sentinel is not
		// evidence of success.
		errMsg, subtype := lastErrorMsg, lastStopReason
		if errMsg == "" && subtype == "" {
			// Nothing arrived after a checkpoint; its error is the best
			// explanation for the truncated stream.
			errMsg, subtype = checkpointErrMsg, checkpointStop
		}
		if errMsg == "" {
			errMsg = priorErrMsg
		}
		if subtype == "" || !piIsErrorStop(subtype) {
			subtype = "incomplete"
		}
		onEvent(*buildResult(true, errMsg, subtype))
	}

	for {
		line, isPrefix, err := br.ReadLine()
		recoveredEnd := false
		if isPrefix {
			if header := piAgentEndHeader.Find(line); header != nil {
				line, err = readPiAgentEnd(br, line[len(header):])
				isPrefix = false
				recoveredEnd = true
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			finish(true)
			return sessionID, err
		}
		// Other oversized lines are skipped. A tool_execution_end still
		// carries the call id in its prefix, so report that it was answered.
		if isPrefix {
			// Copied out now: the next ReadLine reuses the buffer line points into.
			var lostID, lostName string
			if m := piOversizedEndRe.FindSubmatch(line); m != nil {
				lostID, lostName = string(m[1]), string(m[2])
			}
			for isPrefix && err == nil {
				_, isPrefix, err = br.ReadLine()
			}
			// A fully consumed oversized line is excluded from semantic
			// parsing but is still stream activity: the runtime that wrote a
			// megabyte is alive, so it must feed the watchdog.
			if err == nil && onLine != nil {
				onLine()
			}
			if lostID != "" {
				endCall(lostID, lostName, nil, false, true)
			}
			continue
		}
		if len(line) == 0 {
			continue
		}

		var env piEnvelope
		if jsonErr := json.Unmarshal(line, &env); jsonErr != nil {
			continue
		}
		if onLine != nil {
			onLine()
		}

		switch env.Type {
		case "session":
			var evt piSessionEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				continue
			}
			if sessionID == "" && evt.ID != "" {
				sessionID = evt.ID
			}

		case "message_start":
			var evt piMessageEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				continue
			}
			if evt.Message.Role == "assistant" {
				emitInit(evt.Message.Model)
			}

		case "message_update":
			var evt piMessageUpdateEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				continue
			}
			switch evt.AssistantMessageEvent.Type {
			case "text_delta":
				onEvent(TextEvent{Text: evt.AssistantMessageEvent.Delta})
			case "thinking_delta":
				onEvent(ThinkingEvent{Text: evt.AssistantMessageEvent.Delta})
			}

		case "message_end":
			var evt piMessageEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				continue
			}
			accumulateAssistant(evt.Message)

		case "tool_execution_start":
			var evt piToolExecutionStartEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				continue
			}
			toolCallSeq++
			toolCalls[evt.ToolCallID] = piToolCall{
				seq:       toolCallSeq,
				name:      evt.ToolName,
				context:   piToolContext(evt.ToolName, evt.Args),
				arguments: string(evt.Args),
				startedAt: time.Now(),
			}

		case "tool_execution_end":
			var evt piToolExecutionEndEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				continue
			}
			endCall(evt.ToolCallID, evt.ToolName, evt.Result, evt.IsError, false)

		case "auto_retry_start":
			var evt piAutoRetryStartEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				continue
			}
			onEvent(RetryEvent{
				Attempt:    evt.Attempt,
				MaxRetries: evt.MaxAttempts,
				DelayMs:    evt.DelayMs,
				Error:      redactSummary(evt.ErrorMessage),
			})

		case "agent_start":
			// A run starting while a result is pending means AgentSession
			// continued the prompt after a willRetry=false agent_end
			// (compaction or a queued follow-up): that result was not final.
			// A run starting after agent_settled is the next prompt; its
			// own agent_end must arrive before the stream counts as
			// complete (an earlier failure stays sticky via priorFailed).
			if pendingResult != nil {
				discardPending()
			} else if settledResult != nil {
				sawAgentEnd = false
			}

		case "compaction_start":
			// Only a compaction that follows a terminal agent_end (pending
			// result present) can still change the outcome; compactions
			// with nothing pending — before the first prompt, after
			// agent_settled, manual /compact — are irrelevant here.
			if pendingResult != nil {
				compacting = true
			}

		case "compaction_end":
			// willRetry=true means pi re-runs the interrupted turn (an
			// agent_start follows); false means the parked result stands.
			// Clearing compacting unconditionally is safe: it is only ever
			// set while a result is pending, and a compaction_end with
			// nothing pending has nothing to release.
			compacting = false
			var evt piCompactionEndEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				continue
			}
			if pendingResult != nil && evt.WillRetry {
				discardPending()
			}

		case "agent_end":
			var evt piAgentEndEvent
			if err := json.Unmarshal(line, &evt); err != nil {
				continue
			}
			if evt.WillRetry {
				checkpoint(evt.Messages)
				continue
			}
			awaitingSettled = recoveredEnd
			sawAgentEnd = true
			if msg, ok := piLastAssistant(evt.Messages); ok {
				lastStopReason = msg.StopReason
				if msg.ErrorMessage != "" {
					lastErrorMsg = redactSummary(msg.ErrorMessage)
				}
				if piIsErrorStop(msg.StopReason) {
					sawError = true
				}
			}
			// numTurns == 0 means no assistant message_end preceded
			// agent_end. Treated as an error on the assumption pi never
			// emits agent_end without one; verified only against the
			// hand-authored fixtures, re-check once regen.sh has a live
			// capture.
			isErr := sawError || piIsErrorStop(lastStopReason) || numTurns == 0 || priorFailed
			errMsg := lastErrorMsg
			if errMsg == "" {
				errMsg = priorErrMsg
			}
			pendingResult = buildResult(isErr, errMsg, lastStopReason)

		case "agent_settled":
			if awaitingSettled {
				var settled struct {
					Aborted bool `json:"aborted"`
				}
				if json.Unmarshal(line, &settled) != nil {
					continue
				}
				if pendingResult != nil && settled.Aborted && !pendingResult.IsError {
					pendingResult.IsError = true
					pendingResult.Subtype = "aborted"
				}
				awaitingSettled = false
			}
			// Settled implies the post-run compaction, if any, is over.
			compacting = false
			if pendingResult != nil {
				if pendingResult.IsError {
					priorFailed = true
					if priorErrMsg == "" {
						priorErrMsg = pendingResult.ErrorMessage
					}
				}
				settledResult = pendingResult
				pendingResult = nil
			}

		case "turn_start", "turn_end", "tool_execution_update",
			"queue_update", "auto_retry_end":
			// Lifecycle / intermediate events — no AgentEvent mapping.

		default:
			// Known lifecycle types are listed above. Unknown types are skipped
			// (same as OpenCode). When parsePiStream is wired into the
			// exit-0-override, fail closed if the stream ended with no
			// recognized terminal event — a renamed error type must not
			// fail-open. Today the missing-agent_end fallback already marks
			// incomplete streams as IsError.
		}
	}

	finish(false)
	return sessionID, nil
}
