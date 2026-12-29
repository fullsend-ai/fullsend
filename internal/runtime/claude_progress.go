package runtime

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/fullsend-ai/fullsend/internal/ui"
)

const (
	maxCommandDisplay = 120
	maxPatternDisplay = 50
	maxPathDisplay    = 200
	maxToolInputSize  = 1 << 20 // 1MB cap for accumulated tool input JSON
	tokenThreshold    = 5000
)

// streamEvent represents a single NDJSON event from Claude Code's stream-json output.
type streamEvent struct {
	Type string `json:"type"`
}

// streamEventWrapper wraps the nested event structure from stream-json.
type streamEventWrapper struct {
	Type  string          `json:"type"`
	Event json.RawMessage `json:"event"`
}

type innerEvent struct {
	Type         string          `json:"type"`
	ContentBlock json.RawMessage `json:"content_block"`
	Delta        json.RawMessage `json:"delta"`
	Error        json.RawMessage `json:"error"`
}

type contentBlock struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

type delta struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Thinking    string `json:"thinking"`
	PartialJSON string `json:"partial_json"`
}

type streamError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// assistantMessage contains tool_use blocks from complete assistant messages.
// Claude Code's stream-json nests the content array (and model) under "message";
// a top-level content key is accepted as a defensive fallback (no observed
// version emits it).
type assistantMessage struct {
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
	Message struct {
		Content json.RawMessage `json:"content"`
		Model   string          `json:"model"`
		Usage   struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// usedTokens reports whether the message's usage counts any tokens. A
// message with none, such as a synthetic one Claude Code writes itself,
// is not model work.
func (m assistantMessage) usedTokens() bool {
	u := m.Message.Usage
	return u.InputTokens+u.OutputTokens+u.CacheCreationInputTokens+u.CacheReadInputTokens > 0
}

// userMessage contains tool_result blocks from user messages. Claude
// Code's stream-json nests the content array under "message"; a
// top-level content key is accepted as a defensive fallback (no observed
// version emits it).
type userMessage struct {
	Type    string          `json:"type"`
	Content json.RawMessage `json:"content"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// userContentItem is one content block within a user message. Only
// tool_result blocks are consumed; the block's content arrives either as
// a plain string or as an array of text blocks.
type userContentItem struct {
	Type      string          `json:"type"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// systemEvent is Claude Code's initial "system"/"init" event, which carries the
// resolved model name. The result event does not include the model.
type systemEvent struct {
	Type              string `json:"type"`
	Subtype           string `json:"subtype"`
	Model             string `json:"model"`
	ClaudeCodeVersion string `json:"claude_code_version"`
	SessionID         string `json:"session_id"`
	Attempt           int    `json:"attempt"`
	MaxRetries        int    `json:"max_retries"`
	RetryDelayMs      int    `json:"retry_delay_ms"`
	Error             string `json:"error"`
	// OriginalModel, FallbackModel and Trigger are set on a
	// "model_fallback" event.
	OriginalModel string `json:"original_model"`
	FallbackModel string `json:"fallback_model"`
	Trigger       string `json:"trigger"`
	// PluginErrors stays raw so a malformed value cannot fail decoding of
	// the whole init event; decodePluginErrors reads it entry by entry.
	PluginErrors json.RawMessage `json:"plugin_errors"`
}

// claudePluginError is one entry of the init event's plugin_errors. path is
// only present on --plugin-dir load failures from Claude Code 2.1.283 on.
type claudePluginError struct {
	Plugin  string `json:"plugin"`
	Type    string `json:"type"`
	Message string `json:"message"`
	Path    string `json:"path"`
}

// decodePluginErrors converts the init event's plugin_errors into events.
// It is tolerant: a value that is not an array yields nothing, and an entry
// that does not decode, or names neither a plugin, a path nor a message, is
// skipped without affecting the others.
func decodePluginErrors(raw json.RawMessage) []PluginErrorEvent {
	if len(raw) == 0 {
		return nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil
	}
	var out []PluginErrorEvent
	for _, entry := range entries {
		var pe claudePluginError
		if err := json.Unmarshal(entry, &pe); err != nil {
			continue
		}
		if pe.Plugin == "" && pe.Path == "" && pe.Message == "" {
			continue
		}
		out = append(out, PluginErrorEvent{
			Plugin:  pe.Plugin,
			Type:    pe.Type,
			Path:    pe.Path,
			Message: pe.Message,
		})
	}
	return out
}

type contentItem struct {
	Type     string          `json:"type"`
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	Input    json.RawMessage `json:"input"`
}

// resultEvent represents a result NDJSON event from Claude Code's stream-json
// output, containing execution metrics. A session writes one per segment: one
// for the prompt, and one more each time a background task's completion
// resumes it after its final answer. NumTurns covers that segment only;
// TotalCostUSD and ModelUsage are running totals for the session. Usage is per
// segment, and for the top-level loop only, in Claude Code 2.1.306, the image
// pin (seen in the agents nightly streams); 2.1.334 derives it from
// modelUsage, a running total. Either way it is kept last-wins, never summed.
// TotalCostUSD is nil when the result has no total_cost_usd, so a missing
// cost is not read as $0.
type resultEvent struct {
	Type         string   `json:"type"`
	Subtype      string   `json:"subtype"`
	IsError      bool     `json:"is_error"`
	Result       string   `json:"result"`
	NumTurns     int      `json:"num_turns"`
	TotalCostUSD *float64 `json:"total_cost_usd"`
	Usage        struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	} `json:"usage"`
	// ModelUsage is keyed by model id and, unlike Usage on 2.1.306
	// (top-level loop only), includes sub-agent activity. Like
	// TotalCostUSD it is a running total for the session, not a
	// per-result delta.
	ModelUsage map[string]claudeModelUsage `json:"modelUsage"`
}

// claudeCrashSubtype is the subtype of the result a crashed Claude Code
// process writes before it exits. Its usage, total_cost_usd and modelUsage
// may be zeroed, so the totals are those of what arrived before it.
const claudeCrashSubtype = "error_during_execution"

// claudeZeroedCrash reports whether re is a crash result with no cost: no
// total_cost_usd or a total of 0. Its usage and modelUsage may be zeroed
// too, so none of it is read. A crash result with a cost, Claude Code's
// guess for a model with no price included, is read as usual.
func claudeZeroedCrash(re resultEvent) bool {
	return re.Subtype == claudeCrashSubtype && (re.TotalCostUSD == nil || *re.TotalCostUSD == 0)
}

// claudeCostBasisUnknown is the costBasis of a modelUsage entry whose model
// matched no price table, so its costUSD is Claude Code's guess at the
// default model's rate, not a price for the model.
const claudeCostBasisUnknown = "unknown"

// claudeModelUsage is one model's entry in the result event's modelUsage
// map. Fields fullsend does not record (provider, ...) are not decoded.
type claudeModelUsage struct {
	InputTokens              int     `json:"inputTokens"`
	OutputTokens             int     `json:"outputTokens"`
	CacheReadInputTokens     int     `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int     `json:"cacheCreationInputTokens"`
	ThinkingTokens           int     `json:"thinkingTokens"`
	CostUSD                  float64 `json:"costUSD"`
	// CostBasis says which price table priced the model's latest request:
	// "list", "managed" (a modelPricing table), or "unknown" when none
	// matched the model id. Claude Code sends it from 2.1.246; without it
	// the cost counts as priced.
	CostBasis string `json:"costBasis"`
}

// newClaudeResultEvent converts a decoded result event into a ResultEvent.
// When modelUsage is present and non-empty, the token totals are its sum
// (whole tree, sub-agents included) and PerModelUsage carries one entry per
// model; ReasoningTokens is likewise the sum of thinkingTokens across entries.
// Otherwise the parent-only usage block and the parser's reasoningTokens are
// used as before. Requests is left zero: the result event has no counterpart for it.
// The cost counts as reported only when the result carries total_cost_usd;
// without it each model's cost is 0 too. A crash result's total of 0 is
// not a cost: it may be zeroed. A model whose costBasis is unknown had no
// price, so its cost is not reported for the tokens it used. Its costUSD, a
// guess at the default model's rate, is kept, so the values are Claude
// Code's. The iteration's status merges the models' the way ModelUsage.Add
// does.
func newClaudeResultEvent(re resultEvent, reasoningTokens int) ResultEvent {
	res := ResultEvent{
		NumTurns:                 re.NumTurns,
		IsError:                  re.IsError,
		ErrorMessage:             re.Result,
		Subtype:                  re.Subtype,
		InputTokens:              re.Usage.InputTokens,
		OutputTokens:             re.Usage.OutputTokens,
		ReasoningTokens:          reasoningTokens,
		CacheCreationInputTokens: re.Usage.CacheCreationInputTokens,
		CacheReadInputTokens:     re.Usage.CacheReadInputTokens,
	}
	if re.TotalCostUSD != nil && !claudeZeroedCrash(re) {
		res.TotalCostUSD, res.CostReported = *re.TotalCostUSD, true
	}
	if len(re.ModelUsage) == 0 {
		return res
	}
	res.InputTokens, res.OutputTokens = 0, 0
	res.CacheCreationInputTokens, res.CacheReadInputTokens = 0, 0
	res.ReasoningTokens = 0
	res.PerModelUsage = make(map[string]ModelUsage, len(re.ModelUsage))
	var all ModelUsage
	for model, u := range re.ModelUsage {
		res.InputTokens += u.InputTokens
		res.OutputTokens += u.OutputTokens
		res.CacheCreationInputTokens += u.CacheCreationInputTokens
		res.CacheReadInputTokens += u.CacheReadInputTokens
		res.ReasoningTokens += u.ThinkingTokens
		// Each model's costUSD comes in the same result as total_cost_usd,
		// so it is reported when that is, unless the model had no price
		// for the tokens it used. Its costUSD is then Claude Code's guess
		// at the default model's rate. It is kept, so the entries still sum
		// to the total, and only the status says it is not a price. Without
		// total_cost_usd each model's cost is 0, like the iteration's.
		entry := ModelUsage{
			InputTokens:              u.InputTokens,
			OutputTokens:             u.OutputTokens,
			CacheCreationInputTokens: u.CacheCreationInputTokens,
			CacheReadInputTokens:     u.CacheReadInputTokens,
			CostUSD:                  u.CostUSD,
		}
		entry.CostReported = res.CostReported &&
			(u.CostBasis != claudeCostBasisUnknown || !entry.used())
		if !res.CostReported {
			entry.CostUSD = 0
		}
		res.PerModelUsage[model] = entry
		all.Add(entry)
	}
	if res.CostReported {
		res.CostReported, res.CostMissing = all.CostReported, all.CostMissing
	}
	return res
}

// parseClaudeStream reads NDJSON from Claude Code's stream-json output and
// emits normalized AgentEvent values via the onEvent callback. It processes
// system events, stream_event deltas (thinking, text, tool input JSON),
// result events, errors, and assistant message fallback.
func parseClaudeStream(r io.Reader, onEvent func(AgentEvent)) error {
	br := bufio.NewReaderSize(r, streamBufSize)

	var (
		seenStreamEvent bool
		// Single-slot: correct only because buildRunCommand never passes
		// --include-partial-messages, so no stream_event blocks interleave;
		// interleaved events would need keying by index.
		currentToolName string
		currentToolID   string
		toolInputJSON   strings.Builder
		// per-message token tracking for throttled TokensEvent
		totalInput       int
		totalOutput      int
		msgReasoning     int // per-message thinking tokens (reset on message_start)
		totalCacheRead   int
		totalCacheWrite  int
		lastEmittedTotal int
		// cumulative token tracking across all API calls so cancelled
		// runs retain the best-effort total instead of zeros (#6905).
		cumulativeInput      int
		cumulativeOutput     int
		cumulativeCacheRead  int
		cumulativeCacheWrite int
		seenResult           bool
		// workAfterResult is set by model work after the last result that
		// carries usage, and cleared by the next such result.
		workAfterResult bool
		totalReasoning  int // accumulated thinking tokens across all messages (for ResultEvent)
		totalTurns      int // num_turns summed across result events (for ResultEvent)
	)

	// Emit a final cumulative TokensEvent when the stream ends without
	// a ResultEvent that carries usage (a cancelled or killed run, or only
	// a zeroed crash result) and the cumulative total exceeds the last
	// emitted snapshot. The deferred call covers every exit path: EOF,
	// read error, and normal return. When a result was seen, its totals
	// stand, but model work after it (a segment cancelled before its own
	// result) is reported as missing from them.
	defer func() {
		if seenResult {
			if workAfterResult {
				onEvent(UnreportedSegmentEvent{})
			}
			return
		}
		finalInput := cumulativeInput + totalInput
		finalOutput := cumulativeOutput + totalOutput
		finalCacheRead := cumulativeCacheRead + totalCacheRead
		finalCacheWrite := cumulativeCacheWrite + totalCacheWrite
		total := finalInput + finalOutput + finalCacheRead + finalCacheWrite
		if total > lastEmittedTotal {
			onEvent(TokensEvent{
				InputTokens:  finalInput,
				OutputTokens: finalOutput,
				CacheRead:    finalCacheRead,
				CacheWrite:   finalCacheWrite,
			})
		}
	}()

	for {
		line, isPrefix, err := br.ReadLine()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if isPrefix {
			// A line beyond streamBufSize is never decoded: the stream is
			// written inside the sandbox, and the bound keeps one line from
			// growing the runner's memory without limit. The skip is whole,
			// but for a tool_result line it is not silent — the retained
			// prefix carries the call id, so the result is reported as
			// answered with its content lost (ToolResultEvent.Oversized).
			// Text alone can trip the bound, not only base64 image blocks:
			// Claude Code can repeat a result in a trailing tool_use_result
			// key (close to half the line on the largest captured ones), so
			// about half a MiB of output is enough. Raising the bound means
			// raising streamBufSize, which every stream parser shares.
			lostID := oversizedToolResultID(line)
			for isPrefix && err == nil {
				_, isPrefix, err = br.ReadLine()
			}
			if lostID != "" {
				onEvent(ToolResultEvent{ID: lostID, Oversized: true})
			}
			continue
		}
		if len(line) == 0 {
			continue
		}

		var evt streamEvent
		if jsonErr := json.Unmarshal(line, &evt); jsonErr != nil {
			continue
		}

		switch evt.Type {
		case "system":
			var se systemEvent
			if err := json.Unmarshal(line, &se); err != nil {
				continue
			}
			switch se.Subtype {
			case "task_started", "task_progress", "task_updated", "task_notification":
				for _, progress := range decodeClaudeTaskProgress(line, se.Subtype) {
					onEvent(progress)
				}
			case "hook_started", "hook_progress", "hook_response", "task_summary",
				"informational", "notification", "status", "session_state_changed",
				"permission_denied", "background_tasks_changed":
				if progress, ok := decodeClaudeStatusProgress(line, se.Subtype); ok {
					onEvent(progress)
				}
			case "init":
				onEvent(InitEvent{
					Model:     se.Model,
					Version:   se.ClaudeCodeVersion,
					SessionID: se.SessionID,
				})
				for _, pe := range decodePluginErrors(se.PluginErrors) {
					onEvent(pe)
				}
			case "model_fallback":
				// Claude Code moved to the next --fallback-model entry
				// within the session (2.1.296 does so on a Vertex 404 as
				// "trigger":"last_resort"); the init event still names
				// the model that failed.
				onEvent(ModelFallbackEvent{From: se.OriginalModel, To: se.FallbackModel, Trigger: se.Trigger})
			case "api_retry":
				onEvent(RetryEvent{
					Attempt:    se.Attempt,
					MaxRetries: se.MaxRetries,
					DelayMs:    se.RetryDelayMs,
					Error:      se.Error,
				})
			}

		case "rate_limit_event":
			if progress, ok := decodeClaudeRateLimit(line); ok {
				onEvent(progress)
			}

		case "stream_event":
			seenStreamEvent = true
			var wrapper streamEventWrapper
			if err := json.Unmarshal(line, &wrapper); err != nil {
				continue
			}
			var inner innerEvent
			if err := json.Unmarshal(wrapper.Event, &inner); err != nil {
				continue
			}

			switch inner.Type {
			case "content_block_start":
				var cb contentBlock
				if err := json.Unmarshal(inner.ContentBlock, &cb); err != nil {
					continue
				}
				if cb.Type == "tool_use" || cb.Type == "server_tool_use" {
					currentToolName = cb.Name
					// A server-side tool's result arrives inside the assistant
					// message, never as a user tool_result, so an id could never
					// be matched: leave it empty.
					currentToolID = ""
					if cb.Type == "tool_use" {
						currentToolID = cb.ID
					}
					toolInputJSON.Reset()
				}

			case "content_block_delta":
				var d delta
				if err := json.Unmarshal(inner.Delta, &d); err != nil {
					continue
				}
				switch d.Type {
				case "text_delta":
					onEvent(TextEvent{Text: d.Text})
				case "thinking_delta":
					onEvent(ThinkingEvent{Text: d.Thinking})
				case "input_json_delta":
					// Cut the delta that crosses the cap: the input is
					// incomplete past it either way, and Arguments
					// carries whatever accumulated.
					if room := maxToolInputSize - toolInputJSON.Len(); room > 0 {
						toolInputJSON.WriteString(d.PartialJSON[:min(room, len(d.PartialJSON))])
					}
				}

			case "content_block_stop":
				if currentToolName != "" {
					onEvent(ToolUseEvent{
						ID:        currentToolID,
						Name:      currentToolName,
						Summary:   extractSafeContext(currentToolName, json.RawMessage(toolInputJSON.String())),
						Arguments: toolInputJSON.String(),
					})
					currentToolName = ""
					currentToolID = ""
					toolInputJSON.Reset()
				}

			case "error":
				var se streamError
				if err := json.Unmarshal(inner.Error, &se); err != nil {
					continue
				}
				onEvent(ErrorEvent{
					ErrorType: se.Type,
					Message:   se.Message,
				})

			case "message_start":
				var msg struct {
					Message struct {
						Usage struct {
							InputTokens              int `json:"input_tokens"`
							CacheReadInputTokens     int `json:"cache_read_input_tokens"`
							CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
						} `json:"usage"`
					} `json:"message"`
				}
				if err := json.Unmarshal(wrapper.Event, &msg); err == nil {
					// A model request started after the last result.
					workAfterResult = workAfterResult || seenResult
					// Fold the previous message's final tokens into the
					// cumulative counters before resetting for the new message.
					cumulativeInput += totalInput
					cumulativeOutput += totalOutput
					cumulativeCacheRead += totalCacheRead
					cumulativeCacheWrite += totalCacheWrite

					totalInput = msg.Message.Usage.InputTokens
					totalOutput = 0
					msgReasoning = 0
					totalCacheRead = msg.Message.Usage.CacheReadInputTokens
					totalCacheWrite = msg.Message.Usage.CacheCreationInputTokens
				}

			case "message_delta":
				var md struct {
					Usage struct {
						OutputTokens        int `json:"output_tokens"`
						OutputTokensDetails struct {
							ThinkingTokens int `json:"thinking_tokens"`
						} `json:"output_tokens_details"`
					} `json:"usage"`
				}
				if err := json.Unmarshal(wrapper.Event, &md); err == nil && md.Usage.OutputTokens > 0 {
					totalOutput = md.Usage.OutputTokens
					msgReasoning = md.Usage.OutputTokensDetails.ThinkingTokens
					totalReasoning += msgReasoning
					total := cumulativeInput + totalInput + cumulativeOutput + totalOutput +
						msgReasoning + cumulativeCacheRead + totalCacheRead + cumulativeCacheWrite + totalCacheWrite
					if total-lastEmittedTotal >= tokenThreshold {
						lastEmittedTotal = total
						onEvent(TokensEvent{
							InputTokens:     cumulativeInput + totalInput,
							OutputTokens:    cumulativeOutput + totalOutput,
							ReasoningTokens: msgReasoning,
							CacheRead:       cumulativeCacheRead + totalCacheRead,
							CacheWrite:      cumulativeCacheWrite + totalCacheWrite,
						})
					}
				}
			}

		case "result":
			var re resultEvent
			if err := json.Unmarshal(line, &re); err != nil {
				continue
			}
			// A zeroed crash result carries no usage, so the stream's own
			// counts are still emitted at the end.
			if !claudeZeroedCrash(re) {
				seenResult = true
				workAfterResult = false
			}
			// num_turns counts one segment's turns (see resultEvent), so
			// each ResultEvent carries the stream's turns so far, like the
			// running totals beside it.
			totalTurns += re.NumTurns
			re.NumTurns = totalTurns
			onEvent(newClaudeResultEvent(re, totalReasoning))

		case "assistant":
			var msg assistantMessage
			if err := json.Unmarshal(line, &msg); err != nil {
				continue
			}
			// A model response after the last result: no result covers
			// it yet.
			if seenResult && msg.usedTokens() {
				workAfterResult = true
			}
			if seenStreamEvent {
				// When stream_events are active, the assistant message
				// is a duplicate — skip it to avoid double-counting.
				continue
			}

			// Emit InitEvent from assistant message model as fallback.
			if msg.Message.Model != "" {
				onEvent(InitEvent{Model: msg.Message.Model})
			}

			// Real Claude Code output nests content under "message";
			// the top-level "content" is a defensive fallback.
			content := msg.Message.Content
			if len(content) == 0 {
				content = msg.Content
			}

			var items []contentItem
			if err := json.Unmarshal(content, &items); err != nil {
				continue
			}

			for _, item := range items {
				switch item.Type {
				case "thinking":
					if item.Thinking != "" {
						onEvent(ThinkingEvent{Text: item.Thinking})
					}
				case "text":
					if item.Text != "" {
						onEvent(TextEvent{Text: item.Text})
					}
				case "tool_use":
					onEvent(ToolUseEvent{
						ID:        item.ID,
						Name:      item.Name,
						Summary:   extractSafeContext(item.Name, item.Input),
						Arguments: string(item.Input),
					})
				}
			}

		case "user":
			var msg userMessage
			if err := json.Unmarshal(line, &msg); err != nil {
				continue
			}
			content := msg.Message.Content
			if len(content) == 0 {
				content = msg.Content
			}
			var items []userContentItem
			if err := json.Unmarshal(content, &items); err != nil {
				continue
			}
			for _, item := range items {
				if item.Type != "tool_result" {
					continue
				}
				text, partial := toolResultText(item.Content)
				onEvent(ToolResultEvent{
					ID:      item.ToolUseID,
					Result:  text,
					IsError: item.IsError,
					Partial: partial,
				})
			}
		}
	}
}

// toolUseIDKey opens a tool_result block's id as Claude Code serializes
// it. The leading quote keeps parent_tool_use_id out, and an id copied
// into a JSON string cannot match: its quotes are escaped there.
var toolUseIDKey = []byte(`"tool_use_id":"`)

// toolUseIDValueRe matches the id that follows toolUseIDKey: 1 to 256
// bytes with no escape, closed by its quote — so an id the prefix
// boundary cut short never matches.
var toolUseIDValueRe = regexp.MustCompile(`^([^"\\]{1,256})"`)

// oversizedToolResultID salvages the call id from the retained prefix of
// an over-long stream line, or returns "" when the line is not a user
// line or its first id is unusable. Only the line's first id is ever
// considered: one result per user line is the shape Claude Code writes,
// and answering a later block's call on the strength of a line that was
// never decoded would end a span whose result may still be on its way.
// An id serialized after the content lies beyond the prefix and is not
// recovered; that call stays unanswered. The result is a copy — the
// prefix dies at the next read.
func oversizedToolResultID(prefix []byte) string {
	if !bytes.HasPrefix(prefix, []byte(`{"type":"user"`)) {
		return ""
	}
	i := bytes.Index(prefix, toolUseIDKey)
	if i < 0 {
		return ""
	}
	m := toolUseIDValueRe.FindSubmatch(prefix[i+len(toolUseIDKey):])
	if m == nil {
		return ""
	}
	return string(m[1])
}

// toolResultText flattens a tool_result block's content. The wire
// carries it either as a plain JSON string or as an array of content
// blocks, of which only text blocks contribute; they are joined with
// newlines. partial reports that non-text blocks (or undecodable
// content) were skipped — the returned text is a fragment of what the
// wire carried.
func toolResultText(raw json.RawMessage) (text string, partial bool) {
	if len(raw) == 0 {
		// An absent content key carried nothing to skip.
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", true
	}
	var texts []string
	for _, b := range blocks {
		if b.Type == "text" {
			texts = append(texts, b.Text)
		} else {
			partial = true
		}
	}
	return strings.Join(texts, "\n"), partial
}

// progressParser reads NDJSON from Claude Code's stream-json output and emits
// progress updates via the printer. It is a thin wrapper around parseClaudeStream
// that creates an EventRenderer and populates RunMetrics. Only tests call it,
// and it renders at the full progress level; ClaudeRuntime.Run builds its own
// renderer at RunParams.ProgressVerbosity (ADR 0163).
func progressParser(r io.Reader, printer *ui.Printer, metrics *RunMetrics) error {
	renderer := NewEventRenderer(printer)
	return parseClaudeStream(r, func(evt AgentEvent) {
		recordClaudeMetrics(metrics, evt)
		renderer.Handle(evt)
	})
}

// recordClaudeMetrics folds one event from parseClaudeStream into metrics.
// It is shared by progressParser and ClaudeRuntime.Run so both record the
// same values.
func recordClaudeMetrics(metrics *RunMetrics, evt AgentEvent) {
	switch e := evt.(type) {
	case InitEvent:
		if metrics.Model == "" {
			metrics.Model = e.Model
		}
	case ModelFallbackEvent:
		if e.To != "" {
			metrics.Model = e.To
		}
		metrics.recordFallback(e.From, claudeCodeFallbackReason(e.Trigger))
	case TokensEvent:
		// Capture cumulative token usage from the stream so cancelled
		// runs (no ResultEvent) retain non-zero telemetry (#6905).
		metrics.InputTokens = e.InputTokens
		metrics.OutputTokens = e.OutputTokens
		metrics.CacheReadInputTokens = e.CacheRead
		metrics.CacheCreationInputTokens = e.CacheWrite
	case ResultEvent:
		if e.Subtype == claudeCrashSubtype && e.TotalCostUSD == 0 {
			// A crash result with no cost may carry zeroed usage (see
			// claudeZeroedCrash), so the totals stay those of what arrived
			// before it, and parseClaudeStream still emits the stream's
			// token counts when no result came before it. The crashed
			// segment's cost is missing: partial after a result that
			// reported a cost, not reported without one.
			metrics.NumTurns = e.NumTurns
			metrics.CostMissing = metrics.CostReported
			return
		}
		// Authoritative totals from the result event overwrite the
		// incremental snapshot. They are session running totals (NumTurns
		// is made one by parseClaudeStream; the token counts are when the
		// result carries modelUsage, and the last segment's without it on
		// Claude Code 2.1.306; see resultEvent), so a later result (a session
		// resumed by a background task, or a steered or retried run)
		// replaces an earlier one — PerModelUsage included, which is
		// assigned rather than merged so nothing is counted twice.
		metrics.NumTurns = e.NumTurns
		metrics.TotalCostUSD = e.TotalCostUSD
		metrics.CostReported = e.CostReported
		metrics.CostMissing = e.CostMissing
		metrics.InputTokens = e.InputTokens
		metrics.OutputTokens = e.OutputTokens
		metrics.ReasoningTokens = e.ReasoningTokens
		metrics.CacheCreationInputTokens = e.CacheCreationInputTokens
		metrics.CacheReadInputTokens = e.CacheReadInputTokens
		metrics.PerModelUsage = e.PerModelUsage
	case UnreportedSegmentEvent:
		// The stream ended with model work after its last result, so that
		// result's totals stand without it: partial when it reported a
		// cost, like a zeroed crash after one.
		metrics.CostMissing = metrics.CostReported
	case ToolUseEvent:
		metrics.ToolCalls.Add(1)
	}
}

// extractSafeContext returns a safe, non-secret string for progress display.
// The result is run through SecretRedactor to scrub tokens, keys, and
// credentials before anything reaches the terminal or CI annotations.
func extractSafeContext(toolName string, input json.RawMessage) string {
	raw := extractRawContext(toolName, input)
	if raw == "" {
		return ""
	}
	if result := progressRedactor.Scan(raw); result.Sanitized != "" {
		return result.Sanitized
	}
	return raw
}

func extractRawContext(toolName string, input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(input, &fields); err != nil {
		return ""
	}

	switch toolName {
	case "Bash":
		raw, ok := fields["command"]
		if !ok {
			return ""
		}
		var cmd string
		if err := json.Unmarshal(raw, &cmd); err != nil {
			return ""
		}
		return collapseCommand(cmd)

	case "Read", "Write", "Edit":
		raw, ok := fields["file_path"]
		if !ok {
			return ""
		}
		var path string
		if err := json.Unmarshal(raw, &path); err != nil {
			return ""
		}
		if utf8.RuneCountInString(path) > maxPathDisplay {
			runes := []rune(path)
			return string(runes[:maxPathDisplay]) + "…"
		}
		return path

	case "Agent":
		raw, ok := fields["prompt"]
		if !ok {
			return ""
		}
		var prompt string
		if err := json.Unmarshal(raw, &prompt); err != nil {
			return ""
		}
		return collapseCommand(prompt)

	case "Grep", "Glob":
		raw, ok := fields["pattern"]
		if !ok {
			return ""
		}
		var pattern string
		if err := json.Unmarshal(raw, &pattern); err != nil {
			return ""
		}
		if utf8.RuneCountInString(pattern) > maxPatternDisplay {
			runes := []rune(pattern)
			return string(runes[:maxPatternDisplay]) + "…"
		}
		return pattern
	}

	return ""
}

// collapseCommand collapses a multi-line shell command to a single line
// and truncates it for display.
func collapseCommand(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	// Collapse newlines and runs of whitespace into single spaces.
	fields := strings.Fields(cmd)
	collapsed := strings.Join(fields, " ")
	if utf8.RuneCountInString(collapsed) > maxCommandDisplay {
		runes := []rune(collapsed)
		return string(runes[:maxCommandDisplay]) + "…"
	}
	return collapsed
}
