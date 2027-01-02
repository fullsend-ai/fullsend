# Tracing Reference

Structured reference for fullsend's distributed tracing system: environment
variables, span hierarchy, attributes, and operational behavior. For
step-by-step setup, see [How To Emit Traces](../user/how-to-emit-traces.md).
For implementation details, see the
[Tracing Development Guide](../dev/tracing.md).

## Telemetry levels

| Level | What it produces | Configuration required |
|-------|-----------------|----------------------|
| 1 | `run-telemetry.jsonl` file in the run output directory | None |
| 2 | OTLP/HTTP export to a remote backend (metadata only) | `OTEL_EXPORTER_OTLP_*ENDPOINT` |
| 3 | Conversation content (assistant text, reasoning, tool calls and — on Claude, pi and codex runs — their arguments and results; on a retry that carries validation feedback, the prompt the runner composed) on `agent` spans | `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true` |

All levels produce metadata (timing, token counts, tool names, errors),
including up to one `execute_tool` span per id-bearing tool call under each
`agent` span (Claude Code, pi and codex; OpenCode emits no call ids),
capped at 1,024 per iteration, and — on mixed-model iterations — one
`usage <model>` child per `per_model_usage` entry.
Level 3 adds the agent's conversation content to spans — enabled by one
environment variable, exactly like Level 2's endpoint.

## Environment variables

### Endpoint configuration

| Variable | Purpose | Notes |
|----------|---------|-------|
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | Signal-specific endpoint URL | Takes precedence; used as-is, no `/v1/traces` appended |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Base endpoint URL | SDK appends `/v1/traces` automatically |

### Authentication

| Variable | Purpose | Notes |
|----------|---------|-------|
| `OTEL_EXPORTER_OTLP_TRACES_HEADERS` | Signal-specific headers | Takes precedence; `key=value` pairs separated by commas; values are URL-decoded. Must use `=` as the delimiter, not `:` |
| `OTEL_EXPORTER_OTLP_HEADERS` | Base headers | Same format as above |

::: warning Header syntax: `key=value`, not `key: value`
OpenTelemetry headers use comma-separated `key=value` pairs (e.g. `Authorization=Bearer%20<token>`), **not** HTTP header-line syntax (`Authorization: Bearer <token>`). Fullsend validates configured headers before creating the exporter. If an entry uses `:` instead of `=`, validation warns on stderr and skips remote OTLP export to prevent header corruption and credential leakage.
:::

### Private CA

| Variable | Purpose | Notes |
|----------|---------|-------|
| `OTEL_EXPORTER_OTLP_CERTIFICATE` | PEM file path for TLS root certificates | Points at a CA bundle for verifying the OTLP backend's certificate; no skip-verify option exists. In managed workflows the PEM file must be committed into the repository checkout (e.g. `.fullsend/otel-ca.pem`) because the runner has no other persistent filesystem; bring-your-own-workflow runs can use any local path |

### Resource attributes

| Variable | Purpose | Notes |
|----------|---------|-------|
| `OTEL_RESOURCE_ATTRIBUTES` | Static `k=v,k=v` trace tags | Merged into the OTel resource; `${{ github.* }}` expressions only evaluate in workflow YAML, not in Actions variables |

### Kill switches

| Variable | Value | Effect |
|----------|-------|--------|
| `OTEL_SDK_DISABLED` | `true` (case-insensitive) | Disables all telemetry output: OTLP export and the local file |

To disable only OTLP export without affecting the local file, unset the
endpoint variables:

```bash
unset OTEL_EXPORTER_OTLP_ENDPOINT
unset OTEL_EXPORTER_OTLP_TRACES_ENDPOINT
```

### Trace propagation

| Variable | Purpose | Notes |
|----------|---------|-------|
| `TRACEPARENT` | W3C Trace Context parent | When present, the root span becomes `SpanKindConsumer`; when the sampled flag is unset (`-00`), OTLP export is suppressed but the local file is still written |
| `TRACESTATE` | W3C Trace Context state | Propagated alongside `TRACEPARENT` |

### Content capture (Level 3)

Fullsend assembles Level 3 content from the normalized event stream the
console renders, redacts it through the security output pipeline, and
attaches it to the per-iteration `agent` span. The one input it records,
a retry's validation-feedback prompt, is composed by the runner — fixed
framing around the previous iteration's validation output — rather than
read from the stream, and goes through the same redaction. On both sides
of the pipeline — on the text as written, and again on what the pipeline
returns, since its normalization can join a value the stream split or
spelled in compatibility characters — the value of each sensitive runner
environment key (`env.runner`, or the deprecated `runner_env`), and of each
provider-only key the runner keeps out of it (`GH_WORKFLOW_TOKEN`), 8 bytes or
longer, is replaced with `[REDACTED:<key>]`, the marker validation
feedback uses. Each value replaced in a string counts one redaction per
pass, however often it occurs there; in an
assignment, an authorization header or a secret-named field the patterns
then mask the marker as well and count again. Not covered: a value split
or spelled that way which a pattern also recognises — in one of those
contexts, in a connection string, or by its own prefix — is masked by
that pattern, and shows what the pattern's mask shows. A tool call loses
its `summary` when redaction found a secret in its arguments, the dropped
members included, masked a URL's userinfo, query or fragment in them,
stripped an escape sequence or tag characters from them, or could not
judge them at all (invalid UTF-8 or the replacement character): the parser cut the summary out of them before anything scanned it,
so the secret could be there as a beginning. Where a call has a summary and no
arguments (every OpenCode call, and a codex `Agent` call), its parser has
already run the patterns over the summary and, for codex, cut it: a value
that straddles a cut stays in part, and one a pattern recognised stays as
that pattern's mask. The same holds for the result text the pi parser
appends to a failed call's summary, and for the error message the codex
parser makes a failed MCP call's summary. The agent runtime's own
content-logging variables (`OTEL_LOG_USER_PROMPTS`,
`OTEL_LOG_ASSISTANT_RESPONSES`, etc.) are never set.

| Variable | Values that enable capture | Values that keep it off |
|----------|---------------------------|-------------------------|
| `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` | `true`, `span_only`, `span_and_event` (case-insensitive) | unset, `false`, `NO_CONTENT`, `event_only`, anything unrecognized |

The variable name and accepted values follow the
[OpenTelemetry GenAI instrumentation convention](https://github.com/open-telemetry/opentelemetry-python-contrib/tree/main/instrumentation-genai).
Fullsend records content on span attributes only, so `event_only` stays
off. An unrecognized value disables capture; telemetry never fails a run.

**Captured:** assistant text, reasoning, tool calls (name, short summary
and `arguments`), and tool results — including any sub-agent activity,
unattributed — as the `gen_ai.output.messages` span attribute: a JSON
string following the
[GenAI output-messages schema](https://github.com/open-telemetry/semantic-conventions-genai/blob/371eb36a5258cfef7d80328755d5ef65251c2145/model/gen-ai/gen-ai-output-messages.json)
with a `finish_reason` of `stop` or `error`. The schema at that commit marks
`finish_reason` as deprecated and no longer requires it; fullsend still
emits it. Tool arguments, tool results, and the `id` that correlates a
result with its call, are captured
only when the runtime's stream provides them: Claude, pi and codex runs
do; OpenCode runs do not. Codex has no uniform input object, so its
parser gives each call the member of the tool it is renamed to: a
command as `Bash`'s `command`, a patched path as `Write`'s or `Edit`'s
`file_path`, a search as `WebSearch`'s `query` (not on the list below,
so not recorded); an MCP call's arguments pass through as the wire
carried them.
Codex tool results are what its `exec --json` stream reports: a
command's `aggregated_output` and an MCP call's text or error message. An MCP
call's `structured_content` is not recorded, since flattened to bare values it
would lose the field names the redactor recognises some secrets by. Codex
gives the model that value rather than the text, so the result is marked
`fullsend.truncated` unless its text is the same value as JSON, the copy
the MCP spec asks a server to send. A web
search's `results` are not recorded either: fullsend runs codex with web
search disabled, so no capture shows their shape. That stream carries a tool's
output from before any `PostToolUse` hook ran, and a codex hook can
block a result from the model but cannot rewrite it, so output a hook
withheld from the model is still recorded here, after the collector's
redaction, as the same output already is in codex's `output.jsonl` and
rollout artifacts.
`arguments` holds the members of the call's input that name what was
called, listed by tool, each redacted as text: `Bash` — `command`,
`description`, `timeout`; `Read` — `file_path`, `limit`, `offset`;
`Write` — `file_path`; `Edit` — `file_path`, `replace_all`;
`NotebookEdit` — `notebook_path`, `cell_id`, `cell_type`, `edit_mode`;
`Grep` — `pattern`, `path`, `glob`, `type`, `output_mode`, `context`,
`head_limit`, `multiline`, `-A`, `-B`, `-C`, `-i`, `-n`; `Glob` —
`pattern`, `path`; `WebFetch` — `url`; `Agent` — `description`, `model`,
`subagent_type`; `Skill` — `skill`. pi's tools have their own names:
`bash` — `command`, `timeout`; `read` — `path`, `offset`, `limit`; `write`
and `edit` — `path`; `grep` — `pattern`, `path`, `glob`, `ignoreCase`,
`literal`, `context`, `limit`; `find` — `pattern`, `path`, `limit`; `ls` —
`path`, `limit`; its `Agent` and `Task` — as `Agent` above. Nothing else of
the input is recorded: a file body, an edit, a prompt, a notebook source, a todo list,
any member whose value is an object or an array, and the whole input of
a tool not listed here (every `mcp__` tool among them) are dropped —
scanned first, so a secret in them still counts, but neither charged nor
marked, since the list is the policy and the markers mean loss. A Claude
call's `summary` is cut from its input separately — a `Bash` command or an
`Agent` prompt collapsed to one line and cut at 120 characters, a `Read`,
`Write` or `Edit` path at 200, a `Grep` or `Glob` pattern at 50 — so the
start of a prompt `arguments` drops can still appear there. A `Bash`
`command` is recorded whole, up to 8 KiB, so a heredoc or an inline
script records what it writes. A URL anywhere in the record — a
member, text, a result, a summary, the input message, a name — has
everything from its `://` (or the same with its colon or slashes escaped for a shell or JSON) to its last `@`
(userinfo — a password holding a `/` or a URL nested in another's path
included; an `@` in a path is masked with it, the host too) and
everything after its first `?` or `#` masked `***`, after the patterns
ran, and counted in `fullsend.content.sanitizations`; when the first `?`
or `#` comes before the last `@` — a password holding one, an `@` in the
query — everything after the separator is masked, and so it is after a
separator with any part percent-encoded, anywhere in the URL
(`https%3A%2F%2F…`, `https%3A//…`, `https:%2F%2F…`, encoded once or more),
since nothing decodes it, and when the last `@` follows one — a URL with
userinfo nested in another's path; behind a plain `://`, a percent-encoded
`@`, `?` or `#` (`%40`, `%3F`, `%23`, encoded once or more) reads as the
character it encodes. The URL runs to white space or to a
double quote that could close a JSON string — one followed by white
space, `,`, `:`, `}`, `]` or the end — so one inside JSON ends with its
string and the fields after it are kept; inside JSON escaped in another
string (`\"`) it runs on. Kept as well, under the named limit for a
secret no pattern matches: a token carried in the path itself, as a
webhook URL's is; in a URL holding a quote that ends it, what follows the
quote and userinfo whose `@` follows it. The kept
members are decoded, redacted one by one and encoded again, so key
order, spacing and escapes are not the stream's; a string a terminal
escape sequence or tag characters were
stripped from, or that holds invalid UTF-8 or the replacement character
a lossy decode leaves (U+FFFD), is masked whole, since the
stripping can leave most of a token, a later write would join the
halves of a value an invalid byte splits, and no pattern spans the
replacement character.

On a retry iteration under `validation_loop.feedback_mode: append`, the
prompt the runner composed — its fixed framing around the previous
iteration's validation output — is recorded as `gen_ai.input.messages`: one
`user` message with one text part, following the
[GenAI input-messages schema](https://github.com/open-telemetry/semantic-conventions-genai/blob/371eb36a5258cfef7d80328755d5ef65251c2145/model/gen-ai/gen-ai-input-messages.json).
The attribute is absent on the first iteration and on a retry without
feedback, which send the runtime's fixed default prompt.

**Not captured:** the rest of the model's input, and pre/post-script
content. The fixed default prompt is a constant that carries no task and
is left out by choice; the system prompt and per-request context the
runtime builds from the agent definition are not visible to fullsend,
which sees the runtime's stream, not its API requests.

**Redaction and size:** every part passes through security redaction
(runner environment values, Unicode normalization, secret masking, then
runner environment values again; a string the normalizer stripped an
escape sequence or tag characters from, or that holds invalid UTF-8 or
the replacement character, is masked whole) before reaching the span. What
that guarantees, and its four named limits, is stated in the
[developer guide](../dev/tracing.md) beside the test that checks it.
Content is bounded at 256 KiB per iteration — each tool result at 8 KiB,
each call's arguments at 8 KiB —
kept as an ordered suffix; overflow drops the oldest content first. Those
bounds count raw bytes, except that arguments count as the
re-encoded JSON described above, against their own bound and against the
total (as redacted text when the arguments were not one JSON object). That encoding writes `<`, `>` and `&` as six bytes each, so
arguments dense in those characters reach their bound at about a sixth of
that size on the stream. The exported JSON string is bounded as well, at
255,000 bytes, because encoding adds 8–10% at these bounds on real runs
and up to six times on escape-dense content — a record over that is trimmed again,
oldest first.
Truncation is marked via `fullsend.content.truncated` on the span and
`fullsend.truncated` on each cut part. A tool result over its bound keeps
its tail; arguments over theirs, or not a complete JSON object, are
dropped whole — a cut object is not JSON — and the marked `tool_call`
part keeps its `id`, name and summary — not the summary when redaction
found a secret in the arguments, masked a URL's userinfo, query or
fragment in them, stripped an escape sequence or tag characters from
them, or could not judge them at all. A member outside the recorded list (above) is
dropped without a mark, its listed members kept. A name that redacts to
nothing never had arguments: they are kept only under a tool's exact
name, plain words no scan touches. So
`fullsend.truncated` means different things by part type: on a tool
result, part of the response is kept; on a tool call, the arguments were
dropped whole. Read it together with the part's `type`. The input message is not cut at this stage:
the validation output inside it is cut to its first 2 KiB and last 8 KiB
when the prompt is composed (the prompt then says
`[truncated: N bytes omitted]` between them), and the two markers above
do not describe it. The recorded copy is the redacted one, so it can
differ from the prompt the agent received: compatibility characters are
folded, which can make it about eleven times longer, and its encoded size
counts toward the 255,000 bytes. A tool result whose stream line
exceeds the parser's 1 MiB bound is kept as an empty, marked
`tool_call_response` part — the call was answered, its content is lost and
its `is_error` unknown — provided the line shows the call id within its
first 1 MiB, where Claude Code, pi and codex normally write it (ahead of the
content; an id serialized after the content is not recovered, and that call
closes `unanswered`). Codex reports a call only at its end, so there the call
is named from its `item.started`, and one whose id is not recovered, or whose
`item.started` was not read, has no span. Two cases are absent rather than
truncated: any other stream line beyond 1 MiB is skipped whole by the parser,
and results whose content is entirely non-text (for example images), a pi result
with no content list, or a codex MCP result that holds only
`structured_content`, produce no part unless the call
failed. A result that mixed text with non-text blocks keeps
its text and is marked `fullsend.truncated`; a failed call with empty
output survives as a `tool_call_response` part carrying `is_error`. The SDK's span attribute length cap is
lifted while capture is on; an explicit
`OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT` still wins and will cut content
mid-JSON — fullsend warns on stderr at startup.

**Size limits:** none of these bounds is a measured backend limit. The
only acceptance proof is one 255,082-byte attribute, read back whole from
the pilot MLflow backend on 2026-08-20; nothing larger was ever sent, so
the backend's ceiling is unknown. The runner imposes nothing lower: the
SDK cap is lifted, the exporter is OTLP over HTTP with no message limit of
its own, and the file sink has none. The bounds stay because guessing
wrong is costly — a backend that refuses an oversized request refuses the
whole batch, up to 512 spans with their Level 1 metadata, and the exporter
does not retry a refusal. On three captured review runs (117–255 tool
calls per iteration and as many results, sub-agents included; 41–100 KB
of arguments, with the arguments of 0–3 calls over their bound) these
bounds evict 31–63% of tool results — 28–56% before arguments shared the
total. A 1 MiB total with the same per-part bounds evicts none
(records of 456–1,011 KB); raising only the per-result bound to 32 KiB
evicts 47–91%; keeping every result whole takes 1.1–2.3 MB. No run of an
agent that writes files was measured; a `Write` call carries the file
body as an argument. So the total
is the bound to raise first, once the size is proven on the target
backend: send attributes of increasing size and read each back whole
([#7415](https://github.com/fullsend-ai/fullsend/issues/7415)).

**Sinks:** content rides the span to both `run-telemetry.jsonl` and the
OTLP endpoint (when configured). Spans may contain proprietary source
code, PII, or credentials; the organization enabling capture is
responsible for its backend's access controls. For how MLflow displays
the content, see [Tracing with MLflow](../user/tracing-with-mlflow.md).

## Span hierarchy

A run produces this span tree. Span names match the `name` field in
`run-telemetry.jsonl`; exported spans and the local file are two views
of the same trace with identical span IDs.

```
run (root; Consumer when dispatched with TRACEPARENT, else Internal)
├── sandbox_create (gen_ai.operation.name=create_agent)
└── agent           (one per iteration; gen_ai.operation.name=invoke_agent)
    ├── execute_tool (one per id-bearing tool call; gen_ai.operation.name=execute_tool)
    └── usage <model> (mixed-model iterations only; one per PerModelUsage entry)
```

`execute_tool` spans are named `execute_tool <tool name>`. One starts when
the runtime reports a tool call (on Claude Code, when its arguments are
complete; on pi, when `tool_execution_start` was read; on codex, when
`item.started` was read) and ends when it
reports the result — both are runner-side times, which trail the
sandbox by the pipe latency and the parser's decode of the line, stamped after the
console renderer's output for the call (it prints nothing for a result) and
before that event's Level 3 content processing. Events are handled one at a
time, so with several calls open a time can still trail the processing of
an earlier event, such as another call's large result. The span approximates
execution rather than measuring it: both times trail the sandbox, and when
the start trails by more than the end (an earlier event was still being
processed when the call arrived) the span is shorter than the execution it
covers. A call with no result
by the end of the iteration is closed with `error.type=unanswered` (on codex,
a call that never got an `item.completed`, such as one cut off by a kill, has
no span); a
result whose stream line exceeded the parser's 1 MiB bound ends its span on
receipt, marked `fullsend.tool.result_oversized` with no status and no
`error.type` — the tool answered, and whether it failed was never decoded; a
result whose call was never reported (its stream line was skipped) is a
near-zero-duration span marked `fullsend.tool.unmatched`. Runtimes whose parsers
emit no call ids (OpenCode) produce no `execute_tool` spans, and neither
do server-side tools, whose result never arrives as a `tool_result`. Tool
names and call ids get the redaction span content gets (runner environment
and provider-only values, Unicode normalization, secret redaction, then
those values again): a name is redacted in place and
bounded to 256 bytes for the attribute and 128 for the span name; an id with
any finding is dropped from the span. At most 1,024 `execute_tool`
spans are recorded per iteration; calls past that are counted in
`fullsend.tool_spans.dropped` on the `agent` span. Tool content never rides
these spans — see Content capture.

### SpanKind

| Span | Kind | Condition |
|------|------|-----------|
| `run` | Consumer | Valid inbound `TRACEPARENT` (dispatched by an instrumented system) |
| `run` | Internal | No inbound `TRACEPARENT` (local/manual invocation) |
| `sandbox_create` | Internal | Always |
| `agent` | Internal | Always |
| `execute_tool` | Internal | Always |
| `usage <model>` | Internal | Mixed-model iterations only |

## Span attributes

### GenAI semantic convention attributes

These follow the [OTel GenAI semantic conventions](https://opentelemetry.io/docs/specs/semconv/gen-ai/)
and are recognized by LLM-aware backends for GenAI dashboards.

| Attribute | Example | Present on |
|-----------|---------|------------|
| `gen_ai.operation.name` | `invoke_agent` | `run`, `agent`, mixed-model `usage <model>` (`create_agent` on `sandbox_create`; `execute_tool` on `execute_tool`) |
| `gen_ai.agent.name` | `triage` | `run`, `agent` |
| `gen_ai.tool.name` | `Bash` | `execute_tool` (the runtime's tool name; absent when the call was never reported) |
| `gen_ai.tool.call.id` | `toolu_01…` | `execute_tool` (absent when the id carried a security finding — a tainted id is dropped, never substituted, so it cannot collide with another call's) |
| `gen_ai.system` / `gen_ai.provider.name` | `anthropic` / `anthropic-vertex` | `agent`, and each mixed-model `usage <model>` child (serving endpoint of the model used on this span — varies by runtime; `system` is the pre-v1.37 name — both keys are emitted with the same value so EM-001 and modern backends agree. Not the runtime name: `fullsend.runtime` is the harness.) |
| `gen_ai.request.model` | `claude-opus-4-6` | `agent` (parent resolved model); each mixed-model `usage <model>` child (that component's model id) |
| `gen_ai.usage.input_tokens` / `output_tokens` / `cache_*_input_tokens` | `109938` | `agent` on single-model runs (`input_tokens` includes the two cache counters, per the GenAI convention — see [Persisted token fields](#persisted-token-fields)); mixed-model iterations emit these on `usage <model>` children instead of the `agent` span (see [Per-model usage components](#per-model-usage-components)) |
| `gen_ai.usage.reasoning.output_tokens` | `4096` | `agent` (only when non-zero; a breakdown of `output_tokens` — see [Persisted token fields](#persisted-token-fields)). Never on `usage <model>` children: a mixed-model iteration keeps its count on the `agent` span (see [Per-model usage components](#per-model-usage-components)) |

Provider identity is the **serving endpoint**, not the model publisher and not the agent runtime. Claude Code reports `anthropic`. Pi reports the prefix of the resolved `provider/id` spec (`anthropic-vertex`, `xai-vertex`, `google-vertex`, `openai`, `anthropic`): a Claude model on Vertex is `anthropic-vertex` even though the publisher is Anthropic, because that is the catalog and credential path the run used. `fullsend.runtime` (`claude`, `pi`, …) stays a separate fullsend attribute. Fullsend does not emit `mlflow.*` attributes; backends that derive native cost fields do so from these portable GenAI keys.

When an iteration reports usage for more than one model, the parent `agent`
span keeps the parent serving-endpoint identity and the iteration's
`fullsend.cost_usd` rollup, and one `usage <model>` child is emitted per
`per_model_usage` entry. Each child carries that component's provider, model,
tokens, request count, and cost. See
[Per-model usage components](#per-model-usage-components).

> **Breaking change — Pi runtime:** `agent` spans from the Pi runtime used to
> report the literal string `pi` under `gen_ai.system`. They now report the
> resolved serving-endpoint provider under both `gen_ai.system` and the
> newly emitted `gen_ai.provider.name`
> (`anthropic-vertex`, `xai-vertex`, `google-vertex`, `openai`, `anthropic`).
> Downstream consumers that filtered or classified on
> `gen_ai.system == "pi"` will silently stop matching Pi-runtime spans and
> must switch to `fullsend.runtime == "pi"` to identify Pi-originated spans,
> or update their provider allowlist to include the resolved values above.

> **Breaking change — input tokens:** `gen_ai.usage.input_tokens` on
> `agent` spans used to be uncached input. It now includes the cache-read
> and cache-creation counts, as the GenAI convention defines it. Consumers
> that added the two cache attributes to it must stop doing so on spans
> that carry `fullsend.usage.input_includes_cache`. See
> [Persisted token fields](#persisted-token-fields).

> **Breaking change — Codex and OpenCode output tokens:** `agent` spans from
> the Codex and OpenCode runtimes used to report
> `gen_ai.usage.output_tokens` without reasoning tokens. They now include
> reasoning, and `gen_ai.usage.reasoning.output_tokens` is a breakdown of
> that count. Consumers that added reasoning to output for those runtimes
> must stop doing so on spans that carry the new key. Claude and pi spans
> already counted reasoning inside output and do not change. See
> [Persisted token fields](#persisted-token-fields).

> **Breaking change — mixed-model iterations:** `agent` spans for
> mixed-model iterations (more than one `per_model_usage` entry) no
> longer carry `gen_ai.usage.input_tokens` / `output_tokens` /
> `cache_creation.input_tokens` / `cache_read.input_tokens` or
> `fullsend.usage.input_includes_cache`. Those values move to the new
> `usage <model>` children, one per `per_model_usage` entry.
> Downstream consumers that summed `gen_ai.usage.*` directly off the `agent`
> span will silently see missing or zero token counts for mixed-model
> iterations going forward and must filter on `fullsend.usage.component`
> children instead. Single-model iterations are unaffected. See
> [Per-model usage components](#per-model-usage-components).

### Fullsend-specific attributes

| Attribute | Present on | Description |
|-----------|------------|-------------|
| `fullsend.runtime` | `agent`, mixed-model `usage <model>` | Harness identity (`claude`, `pi`, …), distinct from `gen_ai.system` (the serving endpoint) |
| `fullsend.usage.input_includes_cache` | `agent`, mixed-model `usage <model>` | Emitted with `gen_ai.usage.input_tokens`, always `true`. Marks that count as including the two cache counters. Spans written before that change carry the count without it (see [Persisted token fields](#persisted-token-fields)) |
| `fullsend.work_item_id` | `run` | Work item identity (e.g. `owner/repo#123`); primary cross-run correlation key |
| `fullsend.agent` | `run` | Agent name |
| `fullsend.cost_usd` | `run` (aggregated), `agent`, mixed-model `usage <model>` | Cost in USD, rounded to cents (see [Cost data contract](#cost-data-contract)). On mixed-model iterations the `agent` value is the iteration rollup and each `usage <model>` value is that component's share; do not sum both. When `fullsend.cost_status` is `not_reported`, as it always is on Codex, the value is `0` because no cost was reported, not because the run was free; for a Claude model with no price it is Claude Code's guess at the default model's rate (see [Per-model usage components](#per-model-usage-components)). |
| `fullsend.cost_status` | `run`, `agent`, mixed-model `usage <model>` | Whether the runtime reported the cost in `fullsend.cost_usd`: `reported`, or `not_reported` when it reported none (Codex, a Claude iteration stopped before its result, or a Claude, pi or OpenCode model with no price). `partial` means the runtime reported the cost of only some of the usage, and `fullsend.cost_usd` sums that part: on `run`, some iterations; on `agent` or `usage <model>`, some models or sub-agents. A `usage <model>` component carries its own entry's status, so a pi sub-agent whose model has no price is `not_reported` under a `partial` `agent` span. Absent on a `run` span with no iteration. See [Cost data contract](#cost-data-contract) |
| `fullsend.usage.rollup` | `agent` | Present (`true`) on mixed-model iterations: this span is the parent/root rollup, not a billable component. Absent on single-model runs. |
| `fullsend.usage.component` | `usage <model>` | Present (`true`) on each per-model usage child. Query this flag (not span name) to sum billable tokens/cost without the parent rollup. |
| `fullsend.usage.model_spec` | `usage <model>` | The `per_model_usage` key that produced this child (`anthropic-vertex/claude-sonnet-5`, `xai-vertex/xai/grok-4.6`, `unknown`). |
| `fullsend.usage.requests` | `usage <model>` | Inference episodes attributed to this model spec (one for the parent iteration, one per sub-agent call). |
| `fullsend.usage.dropped` | `agent` | Present when the iteration's `per_model_usage` breakdown had more distinct specs than the 1,024-spec usage-span cap allows: the number of specs refused a `usage <model>` component. Mirrors `fullsend.tool_spans.dropped` for the usage-component stream. |
| `fullsend.tool_calls` | `run` (aggregated), `agent` | Number of tool invocations |
| `fullsend.num_turns` | `run` | Total conversation turns across all iterations |
| `fullsend.iterations` | `run` | Number of agent iterations (validation loop included) |
| `fullsend.security_trace_id` | `run` | Security scanner trace correlation ID |
| `fullsend.harness.url` | `run` | Source URL the harness was fetched from; omitted for local-path harnesses |
| `fullsend.harness.path` | `run` | Local path of the resolved harness file; omitted when empty |
| `fullsend.harness.content_sha` | `run` | SHA-256 of the resolved harness file; absent when the file cannot be read |
| `fullsend.prescript.skipped` | `run` | Whether the pre-script signaled a skip |
| `fullsend.prescript.skip_reason` | `run` | Human-readable skip reason from the pre-script |
| `fullsend.transcript_error` | `agent` | Present (`true`) when the agent exited 0 but its transcript reported an error — the span's status is Error while `exit_code` keeps the raw process exit |
| `gen_ai.input.messages` | `agent` | Level 3 only, on a retry iteration that carries validation feedback: the prompt the runner composed, as a JSON string (see Content capture) |
| `gen_ai.output.messages` | `agent` | Level 3 only: the iteration's conversation content as a JSON string (see Content capture) |
| `fullsend.content.truncated` | `agent` | Level 3 only: present (`true`) when the size budget cut or dropped content, a tool call's arguments were dropped whole, or a kept tool result is a parser-side fragment or an oversized line's empty stand-in (`fullsend.truncated` on the part; no byte count for the last two) |
| `fullsend.content.dropped_bytes` | `agent` | Level 3 only: exact part bytes removed by the size budget — content, ids, arguments dropped whole (counted as re-encoded JSON when the bound drops them, or as redacted text when the arguments were not one JSON object; a member the recorded list leaves out is not counted), and the fixed footprint of an errored-empty or oversized stand-in part — otherwise in raw bytes, whichever bound made the cut; the bytes of a skipped oversized line were never decoded and are not counted |
| `fullsend.content.redactions` | `agent` | Level 3 only: number of known secrets matched while redacting content at assembly — the secret redactor's patterns and the runner-env literal pass — the input message included (and findings from parts the size budget later dropped) |
| `fullsend.content.sanitizations` | `agent` | Level 3 only: number of strings masked or rewritten for their shape rather than for a secret they matched — compatibility characters folded, invisible characters removed, an escape sequence or tag characters stripped or invalid UTF-8 or U+FFFD present (each such string is `***` whole, since it can hide a secret), a retry prompt altered upstream (`***` whole), a URL's userinfo, query or fragment masked |
| `fullsend.tool.unmatched` | `execute_tool` | Present (`true`) when a result arrived for a call the stream never reported; the span has near-zero duration |
| `fullsend.tool.result_oversized` | `execute_tool` | Present (`true`) when the result's stream line exceeded the parser's 1 MiB bound: the call was answered but nothing of the result was decoded, so the span has no status and no `error.type` |
| `fullsend.tool_spans.dropped` | `agent` | Present when the iteration hit the 1,024-span cap and at least one id-bearing call was refused a span: the number of `tool_use` events with a usable id that arrived past the cap, each counted once whatever its result later does; a result with no open span past the cap is not counted |

### Forge and CI attributes

Set on the root `run` span when they apply, and omitted (never empty) when
they do not. Names follow the OpenTelemetry
[VCS](https://opentelemetry.io/docs/specs/semconv/registry/attributes/vcs/)
and
[CICD](https://opentelemetry.io/docs/specs/semconv/registry/attributes/cicd/)
semantic conventions. Repository, change and refs come from the normalized
event, which GitHub and GitLab dispatch both deliver. Coverage still differs
by source:

- **GitHub:** pull request events and comments on pull requests carry
  `head_sha`, so runs about a change record its head revision.
- **GitLab:** the poller sets `head_sha` on every merge request event and on
  comments on merge requests, so runs about a change record its head revision.
  For a push to the source branch, it is the pushed head. For any other event,
  it is the merge request's current head commit. If the poller cannot read the
  merge request, `head_sha` is left unset and `vcs.ref.head.revision` is
  omitted. The `CI_MERGE_REQUEST_SOURCE_BRANCH_SHA` fallback applies only when
  fullsend runs inside your own merged-results pipeline; the agent pipelines
  the poller creates are not merge request pipelines, so it is unset there.
- **Jira:** `vcs.repository.url.full` is not recorded, since the work item's
  URL is on the Jira host. `vcs.provider.name` comes from the forge the run
  targets.

A run without a normalized event (for example a local run with no
`--event-file`) records only `vcs.provider.name`, the pipeline run, and a head
revision from the environment.

Inputs, in order of precedence:

- **Head revision:** the normalized event's
  `state.change_proposal.head_sha`, then `PR_HEAD_SHA`, then
  `pull_request.head.sha` in the event at `GITHUB_EVENT_PATH` (GitHub), or
  `CI_MERGE_REQUEST_SOURCE_BRANCH_SHA` (GitLab). Values that are not a 40- or
  64-character hex SHA are dropped.
- **Pipeline run:** on GitHub Actions (`GITHUB_ACTIONS=true`),
  `GITHUB_RUN_ID`, with the URL from `--run-url` or else
  `GITHUB_SERVER_URL/GITHUB_REPOSITORY/actions/runs/GITHUB_RUN_ID`. On GitLab
  CI (`GITLAB_CI=true`), `CI_PIPELINE_ID`, with the URL from `--run-url` or
  else `CI_PIPELINE_URL`.

| Attribute | Present on | Description |
|-----------|------------|-------------|
| `vcs.provider.name` | `run` | Code-hosting forge: `github` or `gitlab` |
| `vcs.repository.url.full` | `run` | Target repository URL (e.g. `https://github.com/owner/repo`), without credentials. Taken from the work item's URL up to the repository path, so a GitLab install served under a relative URL keeps its prefix |
| `vcs.change.id` | `run` | Pull request or merge request number, when the run is about one |
| `vcs.ref.head.name` | `run` | Head branch of that change |
| `vcs.ref.base.name` | `run` | Base branch of that change |
| `vcs.ref.head.revision` | `run` | Head commit SHA of that change. Never `GITHUB_SHA` or `CI_COMMIT_SHA`, which name a merge or base commit on pull request and merged-results pipelines |
| `cicd.pipeline.run.id` | `run` | CI run executing fullsend: `GITHUB_RUN_ID` on GitHub Actions, `CI_PIPELINE_ID` on GitLab CI. This can be a different repository or forge from the target |
| `cicd.pipeline.run.url.full` | `run` | URL of that CI run: `--run-url` when given, otherwise built from the CI environment |

### Common attributes

| Attribute | Present on | Description |
|-----------|------------|-------------|
| `exit_code` | `run`, `agent` | Process exit code |
| `iteration` | `agent` | 1-based iteration index |
| `error.type` | `execute_tool` | `tool_error` when the runtime flagged the result `is_error`; `unanswered` when the call had no result by the end of the iteration (the runtime was stopped, or an over-long result line showed no call id within its first 1 MiB) or the runtime reported the same call id again (the earlier open call is superseded); absent on success |

### Resource attributes

Set on every span via the OTel resource:

| Attribute | Value |
|-----------|-------|
| `service.name` | `fullsend` |
| `service.version` | CLI version string |

Additional resource attributes from `OTEL_RESOURCE_ATTRIBUTES` are merged in.

## Per-model usage components

An iteration with more than one model in its per-model usage already records
the breakdown in `metrics.json` (`per_model_usage`). The trace now exports the
same components so model/provider dashboards do not attribute every child to
the parent.

**When they appear.** One Internal child of that iteration's `agent` span per
`per_model_usage` entry, named `usage <model>`, only when the iteration has
**more than one** spec. A single-model run (including an Agent-enabled
iteration that dispatched nothing) and any runtime that leaves
`per_model_usage` unset keep today's `agent` span and emit no children.
Historical traces are not rewritten; `metrics.json` is unchanged. At most 1,024
children are emitted per iteration; a breakdown with more distinct specs than
that reports the overflow as `fullsend.usage.dropped` on the `agent` span
instead of emitting further children.

**What each child carries.** The serving-endpoint provider (`gen_ai.system` /
`gen_ai.provider.name`), the effective model id (`gen_ai.request.model`),
input/output/cache-creation/cache-read tokens (`gen_ai.usage.*`),
`fullsend.usage.requests`, `fullsend.usage.model_spec`, `fullsend.cost_usd`
(that component, rounded to cents), and `fullsend.runtime`. Token counts follow
the same rules as a single-model `agent` span: `gen_ai.usage.input_tokens`
includes the two cache counters and the child carries
`fullsend.usage.input_includes_cache=true`, and `gen_ai.usage.output_tokens`
includes that model's reasoning tokens on every runtime (Codex reports them
separately, so the child adds them back). Status is Ok: the
span reports consumed usage, not the agent's outcome. There is no prompt/output
content, no credentials, and no `mlflow.*` attributes. A record with no model
spec is keyed `unknown` (provider and model `unknown`) rather than dropped. Pi
keys carry their serving endpoint as a `provider/id` prefix. Claude and Codex
keys are model ids and inherit the iteration's serving endpoint, including
`gateway` when that route is selected. Claude reports no per-model request
count (`fullsend.usage.requests` is `0`). Codex reports no dollar cost, so
`fullsend.cost_usd` is `0` there and `fullsend.cost_status` is `not_reported`
(see below).

**How to query without double-counting.** The parent `agent` span is a rollup:
it keeps the parent identity and the iteration's `fullsend.cost_usd`, and is
marked `fullsend.usage.rollup=true`. It does **not** carry
`gen_ai.usage.input_tokens` / `output_tokens` / `cache_*_input_tokens` on
mixed-model iterations, because backends that auto-sum those keys (MLflow; ADR
0050, 2026-08-18) would otherwise add the rollup to the components.
The `gen_ai.usage.reasoning.output_tokens` breakdown is not split by model
and stays on the `agent` span (see below).

Billable tokens and cost live on the children
(`fullsend.usage.component=true`). Filter on that flag — not on span name —
when summing. Do not add the `agent` span's `fullsend.cost_usd` to the
children's — sum the children directly instead of using the `agent` span's
rollup as a stand-in for that sum (see the rounding caveat below). The root
`run` span's `fullsend.cost_usd` is the run total and is custom-namespaced, so
it is not auto-summed with GenAI usage. Across retry iterations, each `agent`
span (and its children, if mixed) covers that iteration only; the root remains
the run rollup. The [worked example](#worked-example) shows a null-safe filter
that reads single-model `agent` spans and mixed-model components together.

**Gaps to show as unknown.** A dashboard that reads the components should
show three cases as unknown, not as zero or as complete.

- **Cost that was not reported.** `fullsend.cost_status` is `not_reported`
  on a span whose runtime reported no cost, and `partial` on one where it
  reported only part of it. On a Codex run `fullsend.cost_usd` is `0`
  on the `run` span, every `agent` span and every component, and each is
  marked `not_reported`; so is a Claude iteration interrupted before its
  result, and a Claude, pi or OpenCode model with no price. Show such a cost as not reported rather than as free, and
  estimate it from the tokens if you need a figure.
  [Computing dollar cost from token telemetry](#computing-dollar-cost-from-token-telemetry)
  covers both cases.
- **Components left out by the cap.** When the `agent` span carries
  `fullsend.usage.dropped`, that many specs have no component, so the
  components cover only part of the iteration. `per_model_usage` in
  `metrics.json` has no such limit.
- **Reasoning by model.** Components carry no reasoning count. Their
  `gen_ai.usage.output_tokens` already includes reasoning, so output is
  complete, but the trace does not split reasoning by model (on Codex,
  `per_model_usage` in `metrics.json` does). The iteration's count stays
  on the `agent` span as `gen_ai.usage.reasoning.output_tokens` (absent when
  zero). On pi it counts only the parent's own reasoning, because the usage
  record written for each pi sub-agent has no reasoning count.

The worked example reads the last two from the `agent` span.

When no components were dropped by the 1,024-span cap, the sum of component
uncached input (`input_tokens` minus the two cache attributes), cache-creation,
and cache-read tokens equals that iteration's run totals — those are exact
integers, never rounded. Component `fullsend.cost_usd` values are each rounded
to cents independently, the same rounding the `agent` and root spans apply (see
[Rounding and precision by surface](#rounding-and-precision-by-surface)) — not
by rounding once after summing. Because of that, the sum of the children's
rounded costs can differ from the `agent` span's rounded rollup by up to a cent
per component: three components each costing $0.006 round individually to $0.01
(summing to $0.03), while the raw iteration total of $0.018 rounds to $0.02.
This is the same class of discrepancy as the agent-vs-root rounding caveat
below, one level down.

This is usage attribution, not the recursive sub-agent span expansion
[ADR 0050](../../ADRs/0050-distributed-tracing-instrumentation.md) deferred:
the children are near-zero-duration, carry no turns or content, and are keyed
by model spec rather than by `Agent`-tool call.

## Cost data contract

Fullsend does not calculate inference cost from token counts or maintain a
model-price table. Each runtime reports a USD cost value and fullsend
records it as-is. This section defines the source, aggregation, rounding,
and display behavior of that value across every output surface. To compute
a list-price dollar estimate from persisted token counts, see [Computing dollar cost from token telemetry](#computing-dollar-cost-from-token-telemetry).

### Runtime cost extraction

Each runtime extracts cost differently from its agent process:

| Runtime | Source | Extraction |
|---------|--------|------------|
| `claude` | Claude Code stream JSON | Reads `result.total_cost_usd` from the final result event — a single value covering the entire iteration |
| `pi` | Pi assistant message stream | Sums `usage.cost.total` across all assistant messages in the iteration |
| `codex` | Codex event stream | No cost field; records `0` |
| `opencode` | OpenCode step stream | Sums `step_finish.part.cost` across all step-finish events in the iteration |

Whether the runtime reported a cost is recorded apart from its value, as
`fullsend.cost_status` on spans and `cost_status` in `metrics.json`. Claude,
pi and OpenCode price usage on the client, from a model price list, so a
model with no price there, such as a custom or inference-gateway model, has
no cost. Claude marks such a model in its result event with a `costBasis` of
`unknown` and gives it a guess at the default model's rate, which fullsend
keeps as the cost; pi and OpenCode send a cost of `0` for it. They also
send `0` for a model their price list prices at `$0`, such as a free tier,
so that real `$0` reads as `not_reported` too: fullsend cannot tell the two
apart.
An iteration's cost is `reported` when Claude's result event carries
`total_cost_usd`, even if the value is `0`, and no model that used tokens
has a `costBasis` of `unknown`. On pi and OpenCode it is `reported` when it
is above `0`, or when a cost was sent and the iteration used no tokens, and
`not_reported` when it is `0` for tokens the model used. Codex is always
`not_reported`, and so is a Claude iteration that stops before its result
event, or whose crash result (`error_during_execution`) has a cost of `0`
and follows no result with a cost; such an iteration keeps the token counts
streamed before the crash. A crash result with a cost is read like any
other result. `reported` means the runtime sent a cost value; fullsend does
not check how the runtime priced it, so it is an estimate from that price
list, not a bill.
Each per-model entry has its own status: a Claude entry's comes from the
same result event as the iteration's and from its own `costBasis` (its cost
is `0` when that event has no `total_cost_usd`), and a pi sub-agent's from
its own process, so a `usage <model>` component can differ from its `agent`
span.
An iteration or entry is `partial` when the cost was reported for some of
its usage but not for other usage that used tokens: a Claude or pi model
with no price next to a priced one, a pi parent on a model with no price
and a priced sub-agent, or a pi or OpenCode fallback between a priced model
and one with no price. A Claude iteration whose crash result has a cost of
`0` after a result with a cost is `partial` too: it keeps that result's
totals, so the crashed segment's cost is missing. pi and OpenCode check each message or
step for this. A pi sub-agent's record is one sum from its own process, so
a fallback inside a sub-agent is not seen.
A record that used no tokens, such as a sub-agent whose first request
failed, does not count while another record in the iteration or entry used
tokens.
A cost that was not reported is `0`, except Claude Code's guess for a model
with no price. So a `not_reported` span or entry has a cost of `0` unless it
has such a Claude model, and a `partial` one covers the part that was
reported plus any such guess.

The runtime-reported value includes whatever the provider prices — input
tokens, output tokens, cache-creation tokens, cache-read tokens, and
reasoning tokens. Fullsend has no visibility into the provider's pricing
breakdown; it accepts the reported total.

Fullsend records token counts as telemetry attributes, with cache creation
and cache read as counters of their own. They are not inputs to any
fullsend-side cost calculation.

### Cross-iteration aggregation

When a run has multiple iterations (validation loop retries), the runner
sums raw costs:

```
run_total_cost_usd = sum(iteration.total_cost_usd for each completed iteration)
```

This sum is the single aggregate cost for the run, used by every
downstream surface. Its status, `cost_status` in `metrics.json` and
`fullsend.cost_status` on the root `run` span, is `reported` when every
iteration reported all of its cost, `not_reported` when none reported any,
and `partial` otherwise. An iteration that used no tokens or cost, such as
one that failed before the agent started, has no cost to miss and does not
count; when no iteration used any, the status is `reported` if one of them
reported a cost. A `partial` sum covers only the part that was reported.

### Rounding and precision by surface

The raw aggregate is a floating-point sum. Different output surfaces
apply different precision:

| Surface | Value | Precision | Example |
|---------|-------|-----------|---------|
| `metrics.json` `total_cost_usd` | Raw aggregate | Full float64 | `0.8234567` |
| `fullsend.cost_usd` on `agent` spans | Per-iteration | Rounded to cents: `round(value × 100) / 100` | `0.41` |
| `fullsend.cost_usd` on mixed-model `usage <model>` spans | That model spec's share of the iteration | Rounded to cents: `round(value × 100) / 100` | `0.20` |
| `fullsend.cost_usd` on the root `run` span | Aggregate | Rounded to cents: `round(value × 100) / 100` | `0.82` |
| Console (per-iteration) | Per-iteration | Four decimal places (`$%.4f`) | `$0.4117` |
| Status comment footer | Aggregate | Two decimal places (`$%.2f`) | `$0.82` |

The root span's rounded cost is computed by rounding the raw aggregate
sum. Because rounding happens after summing, the root span value can
differ from the sum of individually rounded agent-span values. For
example, two iterations at `$0.414` and `$0.415` round individually to
`$0.41` and `$0.42` (sum `$0.83`), but the aggregate `$0.829` rounds to
`$0.83` — or, with different fractional values, the aggregate may round
differently than the sum of parts.

### No pricing-table fallback

If a runtime does not report cost, fullsend records zero and marks it
`not_reported` (see [Runtime cost extraction](#runtime-cost-extraction)).
There is no fallback cost calculation from token counts. A missing runtime
cost propagates as `$0.00` on all surfaces; the cost status is what tells it
apart from a real `$0.00`. See
[Computing dollar cost from token telemetry](#computing-dollar-cost-from-token-telemetry)
for how to apply list-price rates to the persisted token fields.

### Distinction from backend-derived cost estimates

Tracing backends may display their own cost estimates alongside
`fullsend.cost_usd`. These are independent calculations:

- **MLflow** (3.12 and later) estimates cost from the span's token counts,
  including the cache-creation and cache-read counters. It prices them
  through litellm when the server has it installed and through MLflow's
  own model table otherwise. The result is still an estimate. It prices
  all of a span's usage at the rates of the single model the span names,
  and older MLflow and litellm versions handle the cache counters
  differently. See
  [Tracing with MLflow — Cost column caveat](../user/tracing-with-mlflow.md#cost-column-caveat).
- Other LLM-aware backends may apply similar token-based estimates.

The authoritative cost for a fullsend run is always `fullsend.cost_usd`
(on spans) or `total_cost_usd` (in `metrics.json`). Backend-derived
estimates are informational and may diverge.

## Computing dollar cost from token telemetry

Fullsend never converts token counts into dollars. A runtime-reported cost
is not necessarily your contracted charge. Codex reports no cost, so its
cost stays `0`. A Claude iteration interrupted before its terminal result
has no reported cost; pi and OpenCode can retain cost accumulated before
interruption. A cancelled run can still have a non-zero aggregate from
previous iterations. Zero reported cost does not mean zero usage.
`fullsend.cost_status` on each `agent` span says whether that iteration
reported a cost; `cost_status` in `metrics.json` says only whether all,
some or none did.

These are distinct gaps: Codex has no reported dollar cost even after a
successful run; Claude can lose the cost of an interrupted iteration. The
original [cancelled-run follow-up](https://github.com/fullsend-ai/fullsend/pull/7208#issuecomment-5633919519)
was closed in favor of pricing the persisted token counts at users' own
rates. This procedure covers both cases.

Use `run-telemetry.jsonl` as the primary source for a list-price estimate.
This is an estimate at the provider's published list price, not your
contracted rate: fullsend does not yet support configuring or calculating
a contracted rate. Its `agent` spans carry per-iteration token counts,
runtime, and model identity. `metrics.json` provides the run-level aggregate when span
telemetry is unavailable. Token counts survive interruption where the
runtime has reported them; tokens consumed after its last usage update
cannot be reconstructed from these artifacts. If telemetry is disabled or
the process dies before an `agent` span ends, the file may lack that span.

### Persisted token fields

| Kind | `agent` span attribute | `metrics.json` `token_usage` |
|------|------------------------|------------------------------|
| Total input (uncached + cache creation + cache read) | `gen_ai.usage.input_tokens` | — (sum `input`, `cache_creation`, and `cache_read`) |
| Uncached input | — (`input_tokens` minus the two cache attributes, on spans that carry `fullsend.usage.input_includes_cache`) | `input` |
| Output | `gen_ai.usage.output_tokens` (includes reasoning) | `output` (excludes reasoning on Codex and OpenCode) |
| Cache creation | `gen_ai.usage.cache_creation.input_tokens` | `cache_creation` |
| Cache read | `gen_ai.usage.cache_read.input_tokens` | `cache_read` |
| Reasoning | `gen_ai.usage.reasoning.output_tokens`, `gen_ai.usage.reasoning_tokens` (deprecated) | `reasoning` |

Fullsend emits the input, output and two cache attributes even when zero.
The reasoning attributes are omitted when zero; `metrics.json` always serializes
`token_usage.reasoning`, including `0`. Treat a missing reasoning attribute
on a fullsend `agent` span as zero recorded reasoning, not proof that the
provider consumed none.

> **Deprecated:** `gen_ai.usage.reasoning_tokens` is deprecated. Use
> `gen_ai.usage.reasoning.output_tokens` instead.
> Both keys carry the same value. Fullsend emits the deprecated key through
> the first release that has the new key, and a later release removes it;
> the removal is part of
> [#9386](https://github.com/fullsend-ai/fullsend/issues/9386). Fall back to
> the deprecated key only for `run-telemetry.jsonl` files written before
> the new key existed. While both keys are present, a backend that keeps
> unrecognized `gen_ai.usage.*` attributes as extra counters can count
> reasoning twice in its totals.

On `agent` spans, `gen_ai.usage.input_tokens` follows the
[GenAI semantic convention](https://github.com/open-telemetry/semantic-conventions/blob/v1.41.0/model/gen-ai/registry.yaml#L192-L214):
it includes cached tokens, so it is uncached input plus cache creation plus
cache read. `metrics.json` `token_usage.input` is uncached input only; cache
creation and cache read are separate counters there.

A span written with this rule also carries
`fullsend.usage.input_includes_cache` set to `true`. To price uncached
input from such a span, subtract both cache attributes from `input_tokens`.
A span that has `gen_ai.usage.input_tokens` but no marker was written by a
build that predates the change, and its `input_tokens` is uncached input.
Do not subtract the cache attributes there: the result is wrong and can be
negative. Test for the marker, not for `service.version`. A build from
source reports `dev` or a `git describe` string there, which is a bare
commit id on a shallow clone. The version therefore does not say which
rule a span follows.

On `agent` spans, `gen_ai.usage.output_tokens` includes reasoning tokens on
every runtime, and `gen_ai.usage.reasoning.output_tokens` is a breakdown of
that count. This follows the
[GenAI semantic convention](https://github.com/open-telemetry/semantic-conventions/blob/v1.41.0/model/gen-ai/registry.yaml#L221-L226).
Do not add reasoning to span output. The one exception is a span written
before the new key existed: it carries only the deprecated key, and on
Codex and OpenCode its output excludes reasoning, as in `metrics.json`.

`metrics.json` input is uncached input on all four runtimes, by different
routes. Claude Code and pi report input and the cache counters as separate
fields, and fullsend passes them through. Codex reports an input count
that includes the cached parts, and fullsend subtracts them. The pinned
OpenCode `1.19.1`
[subtracts the cache counters from input](https://github.com/anomalyco/opencode/blob/v1.19.1/packages/opencode/src/session/session.ts#L361-L370)
before fullsend reads it.

`metrics.json` keeps the output and reasoning counters as each parser
records them, so there the reasoning rule depends on the runtime:

- **Codex:** Fullsend subtracts reasoning from the wire output count.
  `token_usage.output` and `token_usage.reasoning` are disjoint, so add a
  reasoning term whenever recorded reasoning is non-zero, including
  interrupted runs. The `agent` span adds reasoning back into
  `gen_ai.usage.output_tokens`.
- **Claude:** Reasoning is a breakdown of output. Do not add it again.
  An interrupted iteration may lack the final reasoning count even when
  streamed output counts were captured.
- **pi:** The pinned pi `1.6.0`
  [usage schema](https://github.com/earendil-works/pi/blob/v1.6.0/packages/ai/src/types.ts#L467-L479)
  defines reasoning as a subset of output. Fullsend passes those fields
  through, so do not add reasoning again. Recheck the schema when pricing
  artifacts from a different pi version; sibling JSON fields and synthetic
  fixture totals alone do not establish whether counters overlap.
- **OpenCode:** The pinned OpenCode `1.19.1`
  [subtracts reasoning from output](https://github.com/anomalyco/opencode/blob/v1.19.1/packages/opencode/src/session/session.ts#L371-L372)
  before fullsend reads it, and fullsend passes its counters through. As
  with Codex, `token_usage.output` excludes reasoning, so add a reasoning
  term, and the `agent` span adds reasoning back into
  `gen_ai.usage.output_tokens`. Input and the cache counters are disjoint,
  as described above. Recheck when the pinned version changes.

Codex and pi synthesize final usage from counters observed before an
interruption. A completed turn or assistant message can report zero
reasoning; completion alone does not imply non-zero reasoning.

### Worked example

Extract the relevant attributes from each billable span in the local OTLP
JSONL file (see [Output file format](#output-file-format)): an `agent` span
on a single-model iteration, or each `usage <model>` component
(`fullsend.usage.component=true`) on a mixed-model one. The mixed-model
`agent` span is a rollup (`fullsend.usage.rollup=true`) with no
`gen_ai.usage.input_tokens` or cache attributes, so the filter skips it and
defaults any missing counter to zero rather than failing on `null`. A
component has no reasoning count of its own, so the filter reports its
`reasoning` as `null`, not `0`. The second query below reads the iteration's
count, and any dropped components, from the rollup. The filter normalizes two
fields, so old and new files read the same way. `input` is
uncached input: on a span that carries
`fullsend.usage.input_includes_cache` it is `gen_ai.usage.input_tokens`
minus the two cache attributes, and on an older span, which has no such
attribute, it is `gen_ai.usage.input_tokens` unchanged. `output` includes
reasoning: for a Codex or OpenCode span written before
`gen_ai.usage.reasoning.output_tokens` existed, the filter adds reasoning
back:

```bash
jq -c '
  .resourceSpans[]?.scopeSpans[]?.spans[]?
  | . as $span
  | (.attributes
     | map({key: .key, value: (.value.intValue // .value.doubleValue // .value.stringValue // .value.boolValue)})
     | from_entries) as $attrs
  | select($attrs["fullsend.usage.rollup"] != true
           and ($span.name == "agent" or $attrs["fullsend.usage.component"] == true))
  | $attrs
  | ((.["gen_ai.usage.cache_creation.input_tokens"] // 0) | tonumber) as $cache_creation
  | ((.["gen_ai.usage.cache_read.input_tokens"] // 0) | tonumber) as $cache_read
  | (.["fullsend.usage.input_includes_cache"] == true) as $input_includes_cache
  | (.["fullsend.usage.component"] == true) as $component
  | ((.["gen_ai.usage.reasoning.output_tokens"] // .["gen_ai.usage.reasoning_tokens"] // 0) | tonumber) as $reasoning
  | ((has("gen_ai.usage.reasoning.output_tokens") or $component) | not) as $before_new_key
  | (.["fullsend.runtime"] == "codex" or .["fullsend.runtime"] == "opencode") as $kept_reasoning_out
  | {
      runtime: .["fullsend.runtime"],
      model: .["gen_ai.request.model"],
      input: (((.["gen_ai.usage.input_tokens"] // 0) | tonumber)
              - (if $input_includes_cache then $cache_creation + $cache_read else 0 end)),
      output: (((.["gen_ai.usage.output_tokens"] // 0) | tonumber)
               + (if $before_new_key and $kept_reasoning_out then $reasoning else 0 end)),
      cache_creation: $cache_creation,
      cache_read: $cache_read,
      reasoning: (if $component then null else $reasoning end)
    }
' run-telemetry.jsonl
```

One extracted iteration could look like this (a projection of a span,
not the raw OTLP envelope; the span itself carries
`gen_ai.usage.input_tokens` = 751000):

```json
{
  "runtime": "codex",
  "model": "example-model",
  "input": 1000,
  "output": 700,
  "cache_creation": 150000,
  "cache_read": 600000,
  "reasoning": 200
}
```

Using hypothetical list-price rates of $2.00 / $10.00 / $2.50 / $0.20 per
million tokens (uncached input / output / cache creation / cache read):

```text
cost = 1000/1e6 * 2.00
     + 700/1e6 * 10.00
     + 150000/1e6 * 2.50
     + 600000/1e6 * 0.20
     = 0.002 + 0.007 + 0.375 + 0.120
     = $0.504
```

Reasoning has no term of its own, because `output` already includes it on
every runtime. If the provider prices reasoning differently from other
output, split output into `output - reasoning` and `reasoning` and price
each once. A component's `reasoning` is `null`, so make that split for the
whole iteration, with the rollup's count from the second query below. When
you price from `metrics.json` instead, add a reasoning term for Codex and
OpenCode, as described above.

Pricing only uncached input and output would give $0.009 and miss the
cache tokens that dominate this example. Substitute the rates and cache
retention tiers from your provider's published list prices; these numbers
are illustrative. The result is a list-price estimate and will differ from
your actual charge if you have a contracted rate.

Price each iteration at its model's rates, then sum the estimates. Do not
also charge the root `run` span or add `metrics.json` totals: that counts
the same usage twice. An iteration can include multiple models or providers
through fallback and sub-agents, so a single span's model label may not be
enough. Use the [per-model usage breakdown](../../cli/run.md#per-model-usage)
where available. Its `output_tokens` come from `metrics.json`, not from the
span: on Codex they exclude reasoning, so add that entry's
`reasoning_tokens` (omitted when zero; only Codex fills it). The matching
`usage <model>` span already includes that reasoning in its
`gen_ai.usage.output_tokens`. Missing attribution or usage makes the result
an estimate, not a complete billing record.

The first filter skips each mixed-model rollup. Read the rollups separately
to find the iteration's reasoning count and any components the cap dropped:

```bash
jq -c '
  .resourceSpans[]?.scopeSpans[]?.spans[]?
  | (.attributes
     | map({key: .key, value: (.value.intValue // .value.doubleValue // .value.stringValue // .value.boolValue)})
     | from_entries) as $attrs
  | select(.name == "agent" and $attrs["fullsend.usage.rollup"] == true)
  | {
      iteration: (($attrs["iteration"] // 0) | tonumber),
      reasoning: (($attrs["gen_ai.usage.reasoning.output_tokens"] // $attrs["gen_ai.usage.reasoning_tokens"] // 0) | tonumber),
      dropped_components: (($attrs["fullsend.usage.dropped"] // 0) | tonumber)
    }
' run-telemetry.jsonl
```

A non-zero `dropped_components` means that iteration's components are
incomplete, so an estimate built from them can be too low. Price that run
from `per_model_usage` in `metrics.json` instead, which has no 1,024 limit.
`reasoning` is the whole iteration's count, not any one component's (on pi,
only the parent's own reasoning).

## Output file format

`run-telemetry.jsonl` contains one JSON object per line. Each object is a
complete OTLP `TracesData` message with hex-encoded trace/span IDs (per
the OTLP JSON spec, not base64).

Non-finite float values (NaN, Infinity) are encoded as proto3 JSON strings
(`"NaN"`, `"Infinity"`, `"-Infinity"`).

The file is written synchronously per span. Spans are flushed to disk as
they complete; the file is the forensic record for crashed runs. Every
`execute_tool` span is one such line, so a tool-heavy iteration (a hundred
or more id-bearing calls — Claude Code, pi and codex) adds up to that many,
capped at 1,024.

## Cross-run trace correlation

Multi-agent pipelines (triage, code, review) propagate trace context via
the `TRACEPARENT` environment variable (W3C Trace Context).

When a workflow dispatches a child run:

```yaml
env:
  TRACEPARENT: ${{ steps.parent.outputs.traceparent }}
```

The child run's root span becomes part of the parent trace.

Inside a run, the runner also writes the per-iteration **agent** span as
`TRACEPARENT` into `.fullsend/iteration.env` so local runtimes (claude, pi,
codex) can attach their telemetry to that span. Host-side pre/post scripts
still receive the run-root value; the two parents share a trace ID but have
different span IDs. An inbound unsampled flag (`-00`) is preserved on both
paths.

For separate workflow runs on the same work item (e.g. triage, code, review
as independent GHA workflows), `TRACEPARENT` must be propagated manually.
GitHub webhooks do not support custom trace headers.

Within a single work item, `fullsend.work_item_id` on the root `run` span
is the correlation key for filtering related traces in a backend.

For durable work-item continuity, see
[ADR 0154](../../ADRs/0154-correlate-work-item-and-behaviour-scenario-traces.md)
and the [Trace Context Reference](../../reference/trace-context.md).

## Operational behavior

- **Export timing:** spans are exported live via the batch processor. On
  shutdown, the provider flushes remaining spans within a 5-second budget.
  A dead endpoint does not block the run.
- **Retry:** the exporter retries on transient failures (HTTP 503, etc.)
  with an initial interval of 250 ms and a max interval of 2 s. The
  5-second context deadline passed to `tp.Shutdown` bounds both retries
  and in-flight requests, so a persistently failing or hanging endpoint
  does not extend shutdown.
- **Crashed runs:** completed spans already flushed mid-run reach the
  backend; spans in the batch buffer are lost. The local file remains.
- **Sampling:** when `TRACEPARENT` has the sampled flag unset (`-00`),
  OTLP export is suppressed. The local file is still written.
- **Endpoint validation:** the CLI validates the endpoint before creating
  the OTLP exporter. An endpoint is invalid if it cannot be parsed as a
  URL, has no scheme, uses a scheme other than `http` or `https`, or has no
  host (e.g. `localhost:4318` instead of `http://localhost:4318`). When
  invalid, the CLI prints a warning to stderr and skips OTLP export; the
  local file exporter is unaffected. A valid signal-specific endpoint is not
  blocked by an invalid generic endpoint.
- **Private CAs:** `OTEL_EXPORTER_OTLP_CERTIFICATE` points at a PEM
  bundle. No skip-verify option exists.

## GHA workflow configuration

### Managed workflows

All agent stages (triage, code, review, fix, retro, prioritize, harness)
forward OTEL configuration. To enable export, set on the org (or repo)
that hosts the fullsend caller workflows:

| Name | Type | Required | Purpose |
|------|------|----------|---------|
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | Variable | Yes | Backend's full traces URL (e.g. `https://mlflow.example.com/v1/traces`). Alternatively, set `OTEL_EXPORTER_OTLP_ENDPOINT` (the base URL without a signal path); managed workflows forward both variants. |
| `OTEL_EXPORTER_OTLP_TRACES_HEADERS` | Secret | Yes | Complete header string, auth and routing included (e.g. `Authorization=Bearer%20<token>,x-mlflow-experiment-id=42`). |
| `OTEL_EXPORTER_OTLP_HEADERS` | Secret | No | Generic (non-signal-specific) OTLP headers. Same format as the traces variant. Useful when a single header set covers all signals. |
| `OTEL_EXPORTER_OTLP_CERTIFICATE` | Variable | No | Path to a PEM CA bundle for backends behind a private CA. Commit the bundle into the config repo (e.g. `.fullsend/otel-ca.pem`) and set the variable to that checkout-relative path. |
| `OTEL_RESOURCE_ATTRIBUTES` | Variable | No | Static `k=v,k=v` trace tags. The value is used verbatim; `${{ github.* }}` expressions evaluate only in workflow YAML, not in variables. |
| `OTEL_SDK_DISABLED` | Variable | No | Set to `true` to disable all telemetry, including the local file exporter. |
| `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` | Variable | No | Set to `true` to attach conversation content to `agent` spans (Level 3; see Content capture). |

Installations scaffolded before OTEL support was added must also forward the
secrets (add `OTEL_EXPORTER_OTLP_TRACES_HEADERS` and
`OTEL_EXPORTER_OTLP_HEADERS` under `secrets:`) until the scaffold is
re-synced, in the fullsend shim workflow's dispatch job.

`fullsend run` reads the OTLP header secrets for its own exporter but does not
pass them to host-side scripts unless the harness declares them under
[`env.runner`](../../reference/harness-reference.md#field-details).

### Bring your own workflow

Add the environment variables to any job that runs `fullsend run`:

```yaml
env:
  OTEL_EXPORTER_OTLP_ENDPOINT: "${{ vars.OTEL_EXPORTER_OTLP_ENDPOINT }}"
  OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: "${{ vars.OTEL_EXPORTER_OTLP_TRACES_ENDPOINT }}"
  OTEL_EXPORTER_OTLP_TRACES_HEADERS: "${{ secrets.OTEL_EXPORTER_OTLP_TRACES_HEADERS }}"
  OTEL_EXPORTER_OTLP_HEADERS: "${{ secrets.OTEL_EXPORTER_OTLP_HEADERS }}"
  OTEL_RESOURCE_ATTRIBUTES: "${{ vars.OTEL_RESOURCE_ATTRIBUTES }}"
  OTEL_SDK_DISABLED: "${{ vars.OTEL_SDK_DISABLED }}"
  OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT: "${{ vars.OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT }}"
  OTEL_EXPORTER_OTLP_CERTIFICATE: "${{ vars.OTEL_EXPORTER_OTLP_CERTIFICATE }}"
```

Any variable and secret names work here; the values reach the exporter
as-is. Consult your backend's documentation for the endpoint URL and
authentication mechanism.

## Eval measurements

After each managed agent run, `fullsend eval-measure` scores
`run-telemetry.jsonl` in the same job (fail-open). Scores land in
`eval-measurements.jsonl` beside telemetry when at least one new score is
produced (tool-agnostic artifact). When `OTEL_EXPORTER_OTLP_*` is set, those
scores also export as `gen_ai.evaluation.result` span events on the same
TraceID (fail-open; does not rewrite `run-telemetry.jsonl`).

Today's scorers (starting with EM-001) read the Level 1/2 **metadata**
contract of `run-telemetry.jsonl` — span tree and attributes, not prompt or
completion bodies. That foundation is intentional: fitness scores must trust
the trace before quality scores can. **Planned:** content-aware scorers that
consume Level 3 prompt/completion capture once Level 3 is implemented —
that is where the real quality signal lives. See
[Eval Measurements](./eval-measurements.md).

## Mint tracing

The token mint takes part in the same trace model. It records one server
span per request and child spans for each stage, then exports them over
OTLP/HTTP (JSON encoding) when a traces endpoint is configured.

**Availability:** tracing is configurable for the
[standalone mint](standalone-mint.md#tracing), for GCP Cloud Function
mints, and for Cloudflare Worker mints, durable and preview, through
`fullsend mint deploy --otlp-traces-endpoint` and `--otlp-headers-file`
(see [`mint deploy` tracing for GCP](../../cli/mint.md#tracing-gcp) and
[for Cloudflare](../../cli/mint.md#tracing)). On GCP the endpoint is
stamped into the generated function source and collector headers are
stored in a per-deploy Secret Manager secret
(`fullsend-mint-otlp-headers-<random>`) whose ID is stamped next to the
endpoint; the function reads it at cold start, and rotating the headers
stores a new secret and redeploys the function. On Cloudflare the endpoint is
compiled into the Worker WASM binary; collector headers are stored as
a Worker secret (`MINT_OTLP_HEADERS`, scoped to the version, for previews; a
per-deploy `MINT_OTLP_HEADERS_<random>` name for durable deploys). The
instrumentation is shared by all backends (it lives in
`internal/mintcore`). Behaviour-test preview mints export to the suite's
[job-scoped collector](../dev/behaviour-testing.md#job-scoped-trace-collection).

**Propagation:** the mint client (`internal/mintclient`) starts a
`fullsend.mint.token` client span when the caller's context has an active
span. It sends W3C `traceparent` and `tracestate` headers to the mint. No
headers are sent when no trace context is active. The mint extracts the
incoming context, so its server span becomes a child of the client span.
It also keeps the upstream sampling decision: an unsampled parent (`-00`)
produces no export. The mint returns a W3C `traceresponse` header that
identifies its server span. Client retries reuse the client span, so
each attempt shows up as a sibling server span, and the client span
records `fullsend.mint.attempts`.

**Spans:**

| Span | Kind | Stage recorded on failure |
|------|------|---------------------------|
| `POST /v1/token`, `GET /v1/status`, … | Server | (aggregated, see below) |
| `mint.oidc_verify` | Internal | `oidc_verification`, or `authorization` when the token verifies but enrollment or workflow-ref policy rejects it |
| `mint.status_auth` | Internal | `authentication` |
| `mint.authorize` | Internal | `authorization` |
| `mint.foreign_grant_fallback` | Internal | — (records `fullsend.mint.fallback_result`) |
| `mint.foreign_grant_check` | Internal | `foreign_grant` (records `fullsend.mint.foreign_grant_scope`, `repo` or `org`) |
| `mint.pem_access` | Internal | `pem_access` |
| `mint.github_app_auth` | Internal | `github_app_auth` |
| `mint.installation_lookup` | Internal | `installation_lookup` |
| `mint.create_installation_token` | Internal | `token_issuance` |
| `mint.bot_role_config` | Internal | `bot_role_config` (`POST /v1/bot-role`: invalid role App ID registration) |
| `mint.bot_role_credentials` | Internal | `bot_role_config`, `pem_access` or `github_app_auth`, only when the credential is required; an unavailable credential for the `/apps` lookup records `fullsend.bot_role.skip_reason` instead |
| `mint.bot_role_apps_token` | Internal | `token_issuance`, never recorded as a failure: when no installation token can be obtained for the `/apps` lookup (the App is not installed on the repo, or the token request fails) the span records `fullsend.bot_role.failure_step` and `skip_reason` and the lookup is anonymous |
| `mint.github_apps_lookup` | Internal | `github_apps_lookup` |

`POST /v1/bot-role` also reuses `mint.installation_lookup`. The
`mint.github_apps_lookup` and `mint.installation_lookup` spans of a bot-role
request record `fullsend.bot_role.attempts`, `upstream_class` (`ok`,
`not_found`, `transport`, `4xx`, `5xx`, `malformed_response`, `local`),
`upstream_status`, `rate_limit` (`none`, `primary`, `secondary`, `other`),
`retry_decision` (`succeeded`, `not_retryable`, `attempts_exhausted`,
`wait_exceeds_bound`, `wait_exceeds_deadline`, `context_done`,
`sleep_interrupted`), `wait_ms`, `wait_bound_ms` (the 5-second retry wait
bound) and `result` (`ok`, `no_match`, `credential_rejected`, `error`), and
carry one `attempt` event per try with the same per-attempt values. The
`/apps` span adds `apps_auth` (`installation_token` or `anonymous`). None of these
carry the actor login, App slug, repository, credentials or response bodies.

`GET /health` is not traced. Unknown routes are recorded as `other`, so
paths supplied by callers never reach the collector.

**Server span attributes:** `http.request.method`, `url.path`,
`http.response.status_code`, `fullsend.mint.outcome` (`success`,
`denied`, `rejected`, `error`), `fullsend.mint.failure_stage`,
`fullsend.mint.backend`, `fullsend.mint.deployment`, `fullsend.mint.role`,
`fullsend.mint.level`, `fullsend.mint.repo_count`,
`fullsend.mint.caller_org`, `fullsend.mint.source_repo`,
`fullsend.mint.workflow_ref`, `fullsend.mint.target_org`,
`fullsend.mint.cross_org`, and on success `fullsend.mint.app_id`,
`fullsend.mint.installation_id`, and `fullsend.mint.repository_selection`.
A 401 response also records `fullsend.mint.auth_failure_reason`, the
reason category the mint logs with the rejection: `missing_bearer`,
`malformed_token`, `issuer_mismatch`, `audience_mismatch`,
`token_expired`, `token_not_yet_valid` (`iat` in the future beyond the
clock skew), `key_fetch` (OIDC discovery or JWKS fetch failed, or
unknown `kid`), `signature_invalid`, `sts_exchange`, `not_enrolled`,
`workflow_ref_denied`, `status_validator_rejected`, or `unknown`. A
token missing a required claim, such as `repository_owner` or
`job_workflow_ref`, is `malformed_token`. The response body never
includes the category: `POST /v1/token` returns `"missing or invalid
Authorization header"` when the `Bearer` header is absent, and every
other 401 returns `"authentication failed"`.
The `mint.foreign_grant_check` span also records
`fullsend.mint.foreign_grant_scope` (`repo` or `org`). Server spans get error status only for 5xx responses. Stage spans get
error status plus an `exception` event when their stage fails.

**Resource attributes:** `service.name` (`fullsend-mint`),
`service.version`, `fullsend.mint.commit`, `fullsend.mint.backend`,
`fullsend.mint.deployment`.

**Security boundaries:** spans never carry OIDC JWTs, installation tokens,
PEM material, or collector authentication headers. Error text on spans is
capped at 256 bytes, and anything shaped like a JWT, GitHub token, bearer
credential, `Authorization` header value, URL userinfo, sensitive URL query
value, or PEM block is redacted. Failed GitHub installation-token
calls record only the HTTP status, never the response body. The mint
client records only the failure stage and a fixed error class (`timeout`,
`canceled`, `request_failed`, or `error`) on its span.

**Fail-open:** each request's spans are exported in one request bounded by
a 2-second timeout. Collector errors, non-2xx responses, and timeouts are
logged (without header values) and never change the mint response. The
standalone mint exports in the background after the response is returned;
serverless backends export before returning because they cannot run work
afterwards. OTLP export does not follow redirects, so collector
credentials and span payloads are never forwarded to another origin. On
the Cloudflare Worker the host fetch bridge uses `redirect: "manual"` for
export requests. A Worker export adds at most the 2-second export timeout
to the response. If the collector headers secret cannot be parsed, the
Worker logs a warning without header values and runs with tracing
disabled.

**Export budget:** an inbound `traceparent` sampled flag is honored only
within a local budget of 20 sampled requests per second; requests beyond it
are treated as unsampled. At most 4 exports run concurrently; additional
exports are dropped rather than queued.

The mint does not use the OpenTelemetry Go SDK. It uses a small built-in
exporter so the Cloudflare Worker WASM binary stays within its size
limit. See [Mintcore Architecture](../../contributing/mintcore.md#tracing).

## See also

- [How To Emit Traces](../user/how-to-emit-traces.md): step-by-step setup guide
- [Tracing Development Guide](../dev/tracing.md): implementation details for contributors
- [Eval Measurements](./eval-measurements.md): online scoring of wild-run traces
- [fullsend run — metrics.json](../../cli/run.md#metricsjson-fields): CLI reference for `total_cost_usd` and other output fields
