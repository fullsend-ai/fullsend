# Implementing an agent runtime

Everything needed to add or change a `runtime.Runtime` backend: the security
controls a runtime must wire, the interfaces it implements, the sandbox hook
contract its adapter must satisfy, and the on-disk layout it writes.

**Using** a runtime — picking one, choosing models, troubleshooting a run — is
[runtimes.md](../runtimes.md). This page is the implementer's half.

On this page:

- [Adding a runtime: checklist](#adding-a-runtime-checklist)
- [Security feature matrix](#security-feature-matrix) — what each runtime wires, and where
- [Runtime interface contract](#runtime-interface-contract)
- [Sandbox hook contract](#sandbox-hook-contract) — files, wiring, wire protocol, sanitizer scope, fail modes, the accepted shell dialect, Claude Code caveats
- [Pinned runtime binaries in the sandbox image](#pinned-runtime-binaries-in-the-sandbox-image) — pin inventory and [vendored dependency checklist](#vendored-dependency-checklist)
- [Sandbox workspace layout](#sandbox-workspace-layout) and [agent rule layering](#agent-rule-layering)
- [Dummy runtime operations](#dummy-runtime-operations)
- [pi runtime internals (#6464)](#pi-runtime-internals-6464) — verification provenance for the pi backend
- [codex runtime internals (#6920)](#codex-runtime-internals-6920) — verification provenance for the codex backend

## Adding a runtime: checklist

1. Register the backend in `runtime.Resolve()`.
2. Implement `runtime.Runtime` and honour `runtime.SandboxHooksBootstrap`
   (see [Runtime interface contract](#runtime-interface-contract)). A runtime
   that ignores it installs **no** sandbox tool hooks.
3. Fill in every column of the [security feature matrix](#security-feature-matrix)
   for the new runtime — including the cells that are "not wired"; say so
   explicitly rather than leaving them blank. Internal test-only runtimes
   (e.g. `dummy`, `dummy-playback`) with no LLM interaction are exempt.
4. Add its row to the config-key table in
   [runtimes.md](../runtimes.md#harness-config-keys-per-runtime).
5. If the runtime's binary ships in the sandbox image, pin it the way the
   existing ones are pinned and prove the pin at build time
   ([Pinned runtime binaries](#pinned-runtime-binaries-in-the-sandbox-image)).
6. Name the process that opens the model connection in `runtimeEgressBinaries`
   (`internal/cli/runtime_binaries_test.go`) and make sure the inference
   profiles' `binaries:` globs match it — a runtime exec'd directly (no node
   wrapper) is not covered by `**/node`
   ([Egress binary identity](#egress-binary-identity-per-runtime)).

### Consumer-completeness touchpoints

After the core implementation above, walk through every file below. Each
one contains a hardcoded list of valid runtimes or runtime-specific
content that must be updated whenever a runtime is added or renamed.

**Registration and config:**

- [x] `internal/runtime/registry.go` — add a `case` to `Resolve()` that
  returns the new backend (mirrors step 1 above — listed here so the
  walkthrough is self-contained).
- [x] `internal/config/config.go` — add the runtime name to the slice
  returned by `ValidRuntimes()`.

**Tests:**

- [x] `internal/runtime/registry_test.go` — add a `Resolve("<name>")`
  assertion block to `TestResolve` (and to `TestResolveFromPerRepoConfig`
  if the runtime is user-selectable).
- [x] `internal/config/config_test.go` — update any assertion on
  `ValidRuntimes()` to include the new name.
- [x] `internal/runtime/token_semantics.go` and
  `internal/runtime/token_semantics_test.go` — say whether the runtime's
  `RunMetrics.OutputTokens` leaves reasoning tokens out.
  `OutputExcludesReasoning` decides whether the `agent` span adds reasoning
  to `gen_ai.usage.output_tokens`, and
  `TestOutputExcludesReasoning_ClassifiesEveryRuntime` fails until the new
  name is classified.
- [x] `internal/cli/env_manifest_collector_test.go` and
  `internal/cli/env_manifest_golden_test.go` — the runtime's `EnvExports()`
  names must land in the generated
  [sandbox environment contract](../normative/sandbox-env/v1/README.md);
  registering a runtime without a contract decision fails
  `TestEnvManifestRuntimeEnumeration`, and `TestEnvManifestGolden` pins the
  committed schemas (regenerate with
  `go test ./internal/cli -run TestEnvManifestGolden -update`).

**CLI:**

- [x] `internal/cli/runtime_prompt.go` — if the runtime is test-only
  (e.g. `dummy`, `dummy-playback`), filter it from
  `userRuntimeChoices()` so it does not appear in the interactive
  prompt.
- [x] `internal/cli/run.go` — update the `--runtime` flag description
  to list the new runtime name.
- [x] `internal/cli/admin.go` — update the `--runtime` flag description
  in `newInstallCmd()` to include the new runtime name.
- [x] `internal/cli/github.go` — update the `--runtime` flag description
  in `newGitHubSetupCmd()` to include the new runtime name.

**Documentation:**

- [x] `docs/runtimes.md` — add a row to the
  [harness config-keys table](../runtimes.md#harness-config-keys-per-runtime)
  (item 4 above) and add the runtime to any prose lists of valid values.
- [x] `docs/architecture.md` — update the runtime selection diagram
  (the Mermaid `CFG` node lists valid runtime names) and any prose
  references.
- [x] `docs/cli/run.md` — update any `--runtime` flag description or
  valid-values list if the page documents runtime flags.
- [x] `docs/cli/github.md` — same as `run.md` if this page documents
  runtime flags.
- [x] `docs/cli/agent.md` — update the `--runtime` flag tables in the
  `agent new` and `agent set` command references.
- [x] `docs/guides/infrastructure/layered-config-reference.md` — update
  the `runtime` field's valid values in the config-key table.

Use this list as a mechanical walkthrough — check every box, even if the
answer is "no change needed", so omissions are deliberate rather than
accidental.

## Security feature matrix

The sandbox is the containment boundary; everything a runtime does with hooks and tool restrictions is steering inside it ([ADR 0027](../ADRs/0027-allowed-and-disallowed-tools-for-agents.md)). Read the matrix with that picture in mind:

> **Test-only runtimes (`dummy`, `dummy-playback`) are exempt from the
> matrix tables below.** They perform no LLM interaction, install no sandbox
> tool hooks, and have no security surface to document — the sandbox boundary
> is their only control. This exemption applies to all three tables
> (host-side controls, sandbox tool hooks, bootstrap and artifacts).

```mermaid
flowchart TB
  subgraph HOST["Runner host — trusted, runs fullsend"]
    direction LR
    SCAN["host scans\ncontext · agent def\nskills · plugins"]
    CRED["long-lived credentials stay here\nonly a short-lived OIDC token\n+ WIF config enter"]
    SIG["hooks on/off decided\nfrom the harness, never\nfrom agent-writable files"]
  end
  subgraph SB["Sandbox boundary — OpenShell + L7 egress policy (containment)"]
    direction TB
    EG["egress allowlist: *.googleapis.com · api.anthropic.com\n(+ api.openai.com POST /v1/responses with the openai provider)\nbinaries: **/claude · **/claude.exe · **/node (pi runs via node) · **/pi (fleet-profile parity) · **/codex · **/opencode"]
    subgraph PROC["Runtime process — steering, defense in depth"]
      direction LR
      PRE["PreToolUse\nTirith · SSRF\ncanary · allowlist"]
      TOOL["tool call"]
      POST["PostToolUse\nredact · unicode\nsuppress"]
      PRE --> TOOL --> POST
    end
    subgraph FS["Files"]
      direction LR
      WR["agent-writable between iterations\n(Claude parity): repo · .env · output/\nhook wiring incl. pi's adapter\n(integrity-checked before each run)"]
      RO["read-only, pinned:\nruntime binary · provider extension"]
    end
    EG --> PROC --> FS
  end
  HOST --> SB
  style SB fill:#fbf0d6,stroke:#d98e04,stroke-dasharray:6 4,color:#1b2230
  style PROC fill:#e3e9fb,stroke:#2d5be3,color:#1b2230
  style FS fill:#fff8ea,stroke:#d98e04,color:#1b2230
  classDef boundary fill:#fff,stroke:#d98e04,color:#1b2230;
  classDef steer fill:#fff,stroke:#2d5be3,color:#1b2230;
  classDef host fill:#eceee8,stroke:#a9afa4,color:#1b2230;
  class EG,WR,RO boundary;
  class PRE,TOOL,POST steer;
  class SCAN,CRED,SIG host;
```

### Host-side controls (runner responsibility, runtime-agnostic)

| Feature | Where it runs | Claude Code | OpenCode | Pi | Codex | Notes for future runtimes |
|---------|---------------|-------------|-----------------|----|-------|---------------------------|
| **Host-side context injection scan** (unicode, SSRF patterns on repo context files) | Host + sandbox `scan context` | ✓ | ✓ — security enabled for every role | ✓ | ✓ — runner-side, so identical to Claude Code and pi | Harness `security.host_scanners`; heuristic scanners only — the DeBERTa ML model was removed from the sandbox in #6522 (its only consumer is the host-side `scan input`, not `scan context`) |
| **Host-side runtime content scan** (agent def, SKILL.md, and every text file of each declared plugin — `node_modules` included — before upload) | Host (`scanRuntimeContent`) | ✓ | ✓ — security enabled for every role | ✓ | ✓ — runner-side, so identical to Claude Code and pi | Uses `security.InputPipeline()`; not part of the `Runtime` interface. Extension files over 1 MiB are noted and skipped, and a tree above 20k files is refused in either `fail_mode` |
| **Prompt injection (DeBERTa)** | Host `fullsend scan input` only | ✓ in the runner image (built `CGO_ENABLED=1 -tags ORT` with `libtokenizers.a` + ONNX Runtime >= 1.28); ✗ in the release tarballs, which stay `CGO_ENABLED=0` and untagged (#6522) | Same as Claude Code — host-side, not a runtime distinction | Same as Claude Code — host-side, not a runtime distinction | Same as Claude Code — host-side, not a runtime distinction | Shipped enabled only in `ghcr.io/fullsend-ai/fullsend-runner`; the release tarball the composite action downloads has it compiled out, so CI runs never reach it. **Not an active control on the `fullsend run` path either way**: `RunMLScan` is called only from `fullsend scan input`, which nothing in this repo or `fullsend-ai/agents` invokes. See #6506 (decision), #6522 (build constraints) |

### Sandbox tool hooks (per runtime)

How the shared PostToolUse chain reaches each runtime — the three sanitizer rows below share it:

- **Claude Code:** `posttool_chain.py` runs on successful tool calls (#6357). On failed calls the same driver runs on `PostToolUseFailure`, where it detects, logs to `findings.jsonl` and warns the agent via `additionalContext` — Claude Code does not let a hook rewrite a failed call's output.
- **OpenCode 1.19.1:** native `tool.execute.before/after` plugin invokes `HookPlan` scripts.
  Bootstrap uploads the embedded `plugins/fullsend-hooks.ts` and selected Python files under
  `/sandbox/opencode-config/hooks`, following pi's existing deployment model. The runner captures
  the plan, environment and expected digests. Guards run before agent verification and before
  and after `.env`; each intercepted tool call also verifies the script directory. Hooks use the
  bootstrap-captured Python interpreter with isolated mode and a fixed system PATH. Only selected
  stage files are installed, so the shared chain retains its presence-based stage selection.
  The message-transform hook also sanitizes native failed-tool parts before model sending;
  canary/scanner failures stop the request. These controls cover nested Task sessions.
  If adapter setup fails, the plugin returns lockdown hooks instead: `experimental.chat.system.transform`,
  `chat.params` and `chat.headers` refuse every model request before it is sent, the message
  transform and `tool.execute.before` refuse too, and no activation challenge is returned (exit 99).
  Hooked runs start behind a barrier: `openCodeBarrierConfig` replaces the trusted config's
  `enabled_providers` with a sentinel that matches no provider, and its `permission` with
  `{"*":"deny"}` as defence in depth. Agent frontmatter permission merges after the barrier
  permission, so the provider sentinel is the effective block. Only the active hooks' `config`
  hook restores the trusted values, so a plugin that never loads (or locks down) leaves no usable
  model (`load-failure` and `init-failure` probes). The native hook probe verifies on OpenCode
  1.19.1 that OpenCode reads its config after plugin `config` hooks: the healthy scenarios run
  behind the barrier and `load-failure` checks the fail-closed path. Re-verify on every OpenCode
  upgrade. A missing or invalid restore locks down before activation (exit 99). The runner
  rejects a top-level `tools` map, because OpenCode folds it into the barrier permission that the
  restore replaces.
  **Scope decision:** the adapter matches pi's bootstrap-and-hash-check pattern rather than
  introducing image-owned enforcement storage. Files remain writable by the same sandbox user;
  the verification-to-load race is explicitly unresolved. Stronger OS-backed storage is left for
  separate cross-runtime review and is not claimed as part of #7824.
  The runner passes the per-iteration activation challenge and hook settings to the plugin through
  OpenCode's environment. The plugin clears that value from ordinary tool subprocesses, but it is
  not confidential from same-UID processes that can inspect `/proc`; this is a disclosure residual,
  not a security boundary.
- **OpenCode migration:** harnesses that previously set `security.enabled: false` must remove that
  workaround or set it to `true`. Additional native `OPENCODE_CONFIG_CONTENT.plugin` entries are
  rejected; the runner supplies and verifies the required adapter itself.
- **OpenCode runner-held environment:** Bootstrap reads the pristine harness-delivered
  `OPENCODE_CONFIG_CONTENT` and `GOOGLE_APPLICATION_CREDENTIALS` values before any agent iteration,
  stores them on the runner keyed by sandbox name, and Run restores them after reading the
  agent-writable `.env`. A missing entry fails closed. This requires Bootstrap and Run to share the
  same one-shot CLI process; a future long-lived runner must evict state when each sandbox finishes.
  The launch drops all `OPENCODE_*` assignments from agent-writable environment
  files and clears inherited names with that prefix. It then reconstructs the
  runner-owned configuration and, on hooked runs, applies the startup barrier; the loaded
  adapter's `config` hook restores the trusted `permission` and `enabled_providers`. No
  agent-supplied names are allowlisted. Bootstrap still accepts the initial
  trusted policy. Experimental modes, including background subagents, stay
  disabled without changing foreground Task permissions.
- **OpenCode agent permissions and reset:** OpenCode evaluates agent-level permission rules after
  the global policy (`findLast`), so Bootstrap intersects the translated agent record with the
  trusted `OPENCODE_CONFIG_CONTENT` policy: a declared tool gets every trusted rule that applies
  to it, in config order, as a flat action or an ordered pattern map. A policy with duplicate keys
  is rejected, since Go and `JSON.parse` would read it differently. Before every iteration Run
  removes the agent, tool, command, plugin and config overrides from the config dir, the
  user-level config dirs, a cached `models.json` and `auth.json` (`openCodeOverridePaths`), then
  re-uploads the agent and re-runs `opencode debug agent`. After reading the agent-writable
  `.env`, the run prelude repeats the reset and fails with exit 98 if the agent file's SHA-256
  changed. A `Falling back to default agent` warning (stderr, or the debug log under `--debug`)
  fails the iteration. `skills/` remain writable and are not restored or digest-checked before each
  run ([#8899](https://github.com/fullsend-ai/fullsend/issues/8899)).
- **OpenCode retry prompts:** Run uploads feedback to
  `/sandbox/workspace/runner-state/opencode-prompt.txt` and checks its SHA-256 before launch.
  OpenCode reads that file through stdin, preserving trailing newlines without putting feedback
  into OpenShell's size-limited command argument. Missing or changed prompts fail with exit 96
  and an error naming the prompt file; exit 98 remains specific to agent-file changes.
  The digest check retains the same-user verification-to-read race described for other inputs.
- **Pi:** `fullsend-hooks.js` `tool_result` → the same `posttool_chain.py` (sent `tool_response` + `tool_result`; `updatedToolOutput` applied to the result the model sees). pi's `tool_result` fires for failed calls too, so those are sanitized as well.
- **Codex:** `fullsend-codex-hook.py` (a `PostToolUse` handler in `hooks.json`) → the same `posttool_chain.py`. codex's `PostToolUse` fires for a command that exited non-zero as well, so failed calls are covered without a second phase — but **the rewrite cannot be applied**: codex accepts only `additionalContext` and `updatedMCPToolOutput` there. The adapter uses the chain metadata to block and withhold results containing secrets, unsafe Unicode or an unclassified rewrite. It passes only context suppression and ANSI cleanup with known-safe metadata. Before suppressed output can pass, the original runs through the complete chain again with suppression disabled, preserving Unicode and NFKC-aware secret detection. The chain imports its stages itself, so before every chain spawn the adapter checks the whole hooks directory the way Run's guard does: every entry a regular file with its runner-held digest, and nothing else present, so neither a rewritten stage, a stage file for a disabled sanitizer, nor a `hook_io/` package shadowing `hook_io.py` can change what the chain runs. codex kills a hook at the 30 s handler timeout and a killed hook does not block, so each spawn's timeout is what remains of that budget and a spawn with under a second left is withheld instead. A canary block also withholds the output entirely, because a codex `PostToolUse` block replaces the tool result with the reason.

| Feature | Where it runs | Claude Code | OpenCode | Pi | Codex | Notes for future runtimes |
|---------|---------------|-------------|-----------------|----|-------|---------------------------|
| **Tirith** (Bash command scanning) | Sandbox PreToolUse hook | ✓ (loaded via `--settings`, #6358) | ✓ shared script via native before hook; pinned `TIRITH_REQUIRED` | ✓ via `fullsend-hooks.js` (pi `tool_call` → `HookPlan` PreToolUse scripts) | ✓ via `fullsend-codex-hook.py` (a `PreToolUse` handler per `HookPlan` group in `$CODEX_HOME/hooks.json`; the script's `exit 1` + `decision:block` is translated to **exit 2 + reason on stderr**, the only reliable block on codex) | `tirith_check.py`; harness `security.sandbox_hooks.tirith`; fails open on missing binary/timeout unless `TIRITH_REQUIRED=1` |
| **SSRF pre-tool** | Sandbox PreToolUse hook | ✓ (`hooks-loaded.feature` runs under the dummy runtime, which installs no hooks — it guards the sandbox egress boundary; the hook itself is unit-tested) | ✓ shared script via native before hook | ✓ via `fullsend-hooks.js` | ✓ via `fullsend-codex-hook.py`; the group's `WebFetch` tool is dropped from the matcher because codex has no such tool — it fetches through the shell, which the `Bash` matcher already covers | `ssrf_pretool.py`; default on; when DNS resolution fails for a host on the `FULLSEND_EGRESS_ALLOWLIST`, the hook defers to the L7 egress proxy instead of failing closed — all other SSRF checks (scheme, hostname blocklist, IP blocklist, DNS rebinding) still apply. On GitLab CI, the runner replaces the endpoints of every imported provider profile that issues `GITLAB_TOKEN` with the forge host and port alone (#8683), so the attached GitLab provider opens the L7 proxy for the forge API and the GitLab credential is bound only to the configured forge host. For when the run stops instead, see [Bind the GitLab credential profile to the GitLab host only](gitlab-role-credentials.md#bind-the-gitlab-credential-profile-to-the-gitlab-host-only). The auto-generated `fullsend-gitlab-forge` profile (#6615) is imported too, but it applies only when a provider names its type |
| **Canary token detection** | Sandbox Pre/PostToolUse hooks | pre ✓; post-tool via `posttool_chain.py` on successful tool calls (`tool_response` / `updatedToolOutput`, #6357); failed calls: the same driver on `PostToolUseFailure` (detect + halt; the error text cannot be rewritten) | ✓ shared pre/post scripts and failed-part transform; canary/scanner failures prevent the next model request, including in Task children | ✓ pre via `tool_call`; post via `tool_result` (sequential chain, block withholds the result) | ✓ pre and post via `fullsend-codex-hook.py`. A post-tool hit **blocks**, which on codex replaces the tool result with the reason, so the flagged output never reaches the model — stronger than Claude Code. In the **artifacts** the canary is only pattern-redacted if it happens to look like a credential, not withheld: artifact filtering is redaction, not the chain. It does **not halt the session**: `continue:false` is unsupported on PreToolUse and inert on PostToolUse, so codex has no hook-driven stop ([ADR 0100](../ADRs/0100-codex-sandbox-hooks.md)) | `canary_pretool.py` / `canary_posttool.py`; both inert unless `FULLSEND_CANARY_TOKEN` is set — on Claude Code, pi and codex that value is read at bootstrap and re-exported after `.env`, so an agent cannot clear it for a later iteration. Post-tool canary is an in-process chain stage so it cannot race sanitizer rewrites. Claude Code `decision:block` does not hide PostToolUse output, so the chain also redacts the token in `updatedToolOutput` |
| **Secret redaction** | Sandbox PostToolUse hook | ✓ shared chain (above) | ✓ shared chain rewrites model-visible text; alternate metadata and attachments cleared on a rewrite | ✓ shared chain (above) | Model context: detect + withhold — codex cannot rewrite a built-in tool's output, so the adapter blocks the result instead of exposing the original secret. Artifacts: `output.jsonl` and the extracted rollout are filtered through the same Go `security.SecretRedactor` the progress parsers use, because codex's artifacts keep raw tool output where Claude Code's stream carries the post-hook result | `secret_redact_posttool.py` |
| **Unicode normalization** | Sandbox PostToolUse hook | ✓ shared chain (above) | ✓ shared chain rewrites tool text | ✓ shared chain (above) | Unsafe hidden Unicode and OSC: detect + withhold. ANSI-only cleanup passes the original result because codex cannot apply the benign rewrite. Plain `fullwidth` findings keep their text and do not block; NFKC escape reassembly has its own unsafe category | `unicode_posttool.py` |
| **Context suppression** | Sandbox PostToolUse hook | ✓ shared chain (above) | ✓ shared chain rewrites tool text | ✓ shared chain (above) | ✗ — it exists only to rewrite output, which codex does not allow for built-in tools; the stage still runs and its findings are logged, but nothing is condensed | `context_suppress_posttool.py` |
| **Tool allowlist** | Sandbox PreToolUse hook | opt-in; ✓ when enabled | ✓ native permissions plus parent tool/Bash ceiling in the plugin; optional shared tool-allowlist script uses Claude names | ✓ `tool_allowlist_pretool.py` via `tool_call` (names translated to Claude vocabulary first, #608) plus pi's native `--tools` from the agent `tools:` and the `Bash(a,b)` first-token allowlist enforced in the extension | opt-in; ✓ when enabled, via `fullsend-codex-hook.py` (names translated to Claude vocabulary first, #608). Unlike pi there is **no native allowlist**: codex has no `--tools`, so an agent's `tools:` frontmatter is documentation unless the harness enables this hook, and the `Bash(a,b)` first-token allowlist is recorded in the manifest but **not wired**. Note `apply_patch` arrives as `Edit`, so an agent allowlisted only for `Write` is blocked. The mapped multi-agent calls arrive as `Agent`, so an allowlist that permits `Agent` passes the V1 and V2 spawns and the spawn guard is their only name-level check | `tool_allowlist_pretool.py`; requires `FULLSEND_TOOL_ALLOWLIST` (fail-closed when unset) |

### Bootstrap and artifacts (per runtime)

| Feature | Where it runs | Claude Code | OpenCode | Pi | Codex | Notes for future runtimes |
|---------|---------------|-------------|-----------------|----|-------|---------------------------|
| **Sandbox tool hooks wiring** | `SandboxHooksBootstrap` type assert in `Bootstrap` | ✓ scripts at `claude-config/hooks/`, wiring at `claude-config/hooks.json` via `--settings` (#6358); both digest-checked before every launch, fail-closed on a missing or altered file (exit 97, #8259) | ✓ bootstrap-uploaded `plugins/fullsend-hooks.ts` and selected `hooks/` under `/sandbox/opencode-config`; runner-held plan/digests, launch guards (exit 97), per-call script checks | ✓ see [pi: hook adapter contract](#hook-adapter-contract) — scripts under `/sandbox/pi-config/hooks/`, `HookPlan` in `fullsend-manifest.json`, embedded `fullsend-hooks.js` loaded with `-e` under `--no-extensions`; fail-closed on a missing/altered adapter (exit 97) or a manifest without a hook plan (exit -1) | ✓ see [codex: hook adapter contract](#codex-hook-adapter-contract) — scripts under `/sandbox/codex-config/hooks/`, wiring in `$CODEX_HOME/hooks.json` rendered from `HookPlan`, embedded `fullsend-codex-hook.py` loaded with `--dangerously-bypass-hook-trust`; fail-closed on a missing or altered adapter, auth script or wiring (exit 97), on a tampered `config.toml` (exit 98) and on a manifest without a hook plan (exit -1) | Hook scripts and wiring plan are runtime-neutral (see [Sandbox hook contract](#sandbox-hook-contract)); a runtime that ignores `SandboxHooksBootstrap` installs **no** sandbox tool hooks — say so explicitly here |
| **Transcript / debug artifacts** | `TranscriptHandler` (+ optional `DebugLogNamer`) | ✓ (stream-json, `claude-debug.log`; `ExtractTranscripts` lists with `find -print0` under the config dir and checks every path with `codexValidSessionPath` before downloading) | ✓ interim `output.jsonl` tee (`ExtractTranscripts`), `opencode-debug.log` (`DebugLogNamer`; OpenCode's stderr when `--debug` is set). `ParseTranscriptFile` replays the tee'd `--format json` stream through `parseOpenCodeStream`; full-fidelity redesign is deferred to unbound-force#513 | ✓ session JSONL under `PI_CODING_AGENT_SESSION_DIR` (`ExtractTranscripts`), `pi-debug.log` (`DebugLogNamer`; pi's stderr when `--debug` is set), `ParseTranscriptFile` judges the tee'd `--mode json` stream and session files | ✓ rollout session JSONL under `$CODEX_HOME/sessions/` (`ExtractTranscripts`; plain `.jsonl` only, each validated as a rollout envelope and redacted before it is kept), `codex-debug.log` (`DebugLogNamer`; codex has no debug flag, so Run exports `RUST_LOG` and captures stderr — redacted too), `ParseTranscriptFile` judges the tee'd `exec --json` stream | Format-specific; not shared across runtimes. Debug-log filename defaults to `agent-debug.log` unless the runtime implements `DebugLogNamer`. The CLI's live stderr goes through `stderrRedactingWriter` (`internal/runtime/stderr_redact.go`) to the job log, or at `quiet` to the stderr file (`openAgentStderr`); it masks the shared secret patterns line by line, plus inspected-object fields (`{ access_token: '...' }`, `security.NewDebugOutputRedactor`), a form that agent-written text does not get; a wrapper that matches raw stderr markers sits outside it. Every runtime's debug log is redacted with the same patterns when it is downloaded (`downloadRedactedDebugLog`), and one that cannot be redacted is removed. Every runtime's extracted transcripts (`transcripts/` only — the host-side `output.jsonl` tee stream itself stays unredacted for Claude, pi and OpenCode, see #7320) are redacted with the shared patterns before they are kept, whether or not the post-agent output scan runs (`codexRedactFile`; at download through `downloadRedactedTranscript` for Claude, pi's session and usage files, and OpenCode, and after rollout validation for codex): on lines that parse, every string value and every key, and the value under a key that names a credential, with other lines redacted as plain text. It is pattern redaction: a credential the agent splits across lines or fields is not reassembled, so the hook chain remains the boundary that withholds one. The redacted file is written mode 0600, and one that cannot be redacted, including one over the 256 MiB artifact limit or with a line past the 1 MiB parser limit, is not kept. The live `output.jsonl` writer cannot drop a line from a stream the agent is still producing, so it scans a line past that limit with `json.Decoder.Token` (bounded by the longest token) and holds the whole line back when a decoded string carries a credential the raw text pass cannot see, such as one spelled with a JSON escape. Key-derived masking does not reach that path: on a line past the limit, an opaque value under a credential-naming key is masked only when the raw text pass can see the pair itself, so a key spelled with an escape, or a value holding an escaped quote, keeps its value (no worse than before this row's guarantee existed, and tracked separately). Only codex redacts its tee as it is written |
| **Agent-writable `.env` at launch** | `envDataLoad` (`internal/runtime/env_data.go`) in the run command | ✓ read as data (#8498) | ✓ read as data (#8574); the run prelude still re-pins its exports, restores the trusted values and re-checks the agent file after it | ✓ read as data (#8498) | ✓ read as data (#8498) | Never `. .env` in the launch shell: code there runs before the launch checks finish and can `exec` the CLI itself. The runner's in-sandbox probes that read the run's environment (the pre-agent context scan, the GitHub preflight, codex's harness hook-variable read and OpenCode's trusted-env read) use the same loader (`runtime.EnvDataLoad` from `internal/cli`), so they see the values the launch does and run no `.env` or `.env.d` line either. `envDataLoad` runs a `python3` pinned before `.env` (the first one, resolved with a regular-file `readlink` held to the same rule, that sits in no directory the agent user owns or can write) with `-I -S`, takes only `[export ]NAME=value` lines (quoted values, `$NAME`/`${NAME}`, a leading `~`) plus the runner's own control lines (`EnvDataControlLines`: PATH capture and restore, the `.env.d` files, `iteration.env`), and prints single-quoted exports the launch `eval`s. Other lines are ignored and reported by file and line, never by content. `LD_PRELOAD`, `LD_LIBRARY_PATH`, `LD_AUDIT`, every `PYTHON*` variable, `BASH_ENV`, `ENV`, `IFS`, the launch's read-only pins, and the debug switches `GOOGLE_SDK_NODE_LOGGING`, `NODE_DEBUG` and `BUN_CONFIG_VERBOSE_FETCH` (they print credentials or request headers to stderr, which reaches the job log) are never taken from it. The post-`.env` unsets and the second guard passes stay as a second layer |
| **Live progress level** ([ADR 0163](../ADRs/0163-repo-config-limits-live-progress-log.md)) | `Run`: default renderer and the agent CLI's stderr; `TranscriptHandler.ExtractTranscripts`: its `progressVerbosity` parameter | ✓ `newEventRendererAt`; stderr through `openAgentStderr` | ✓ same; `openCodeFallbackWatcher` wraps the stderr writer | ✓ same | ✓ same; `codexStderrDrops` wraps the stderr writer | Build the default renderer with `newEventRendererAt(printer, params.ProgressVerbosity)`. Pass the CLI's stderr through `openAgentStderr(params, printer)`, once per `Run` and shared by every model attempt, wrap that writer, not `os.Stderr`, in `stderrRedactingWriter`, and put any marker scan outside the redacting writer so it sees the raw text. The redacting writer buffers partial lines up to 1 MiB, so CLI progress text without a newline, such as a spinner, reaches the log only when the line ends or the writer is flushed. Flush the redacting writer before the `openAgentStderr` end func closes the file. At `quiet` the stderr goes to `RunParams.StderrPath`, never the job log. Warnings that quote stream or error text use the subtype only at `quiet` (`exitedZeroStreamError`), and warnings that end in sandbox stderr or an agent-writable file print their label only (`detailWarning`). `ExtractTranscripts` takes the level and reports through `newTranscriptReport`, which prints counts only at `quiet`; defer its `end` before the first `saved` or `skip` call, so a later failure still prints the count line |

### Fail modes

Harness `security.fail_mode` controls whether critical findings **block** the run (`closed`, default) or **warn** and continue (`open`). This applies to host scans, sandbox `scan context`, and the host-side runtime content scan alike.

## Runtime interface contract

| Interface | Responsibility |
|-----------|----------------|
| `runtime.Runtime` | Name, config dir, env exports, bootstrap, run loop, per-iteration cleanup, user processes cleanup |
| `runtime.BootstrapInput` | Sandbox name, portable agent name/path, skill dirs, declared plugins (`Plugins() []PluginInput` — name, host path, format kind, env, pi args; ADR 0094) to upload, and the per-repo model alias overrides (`ModelAliases() map[string]string`, from `models.aliases`; nil when the repo sets none). A runtime loads the entries whose `Kind` it reads and must warn and skip the rest, never drop them silently, and the agent's per-persona sub-agent model map (`AgentSubagents() map[string]*string`, from `agents[].subagents`; a nil value is a tombstone; ADR 0104), the parent's resolved model (`ParentModel() string`), the run's resolved effort (`Effort() string`: the harness effort after the `agents:` entry and `--effort`, or `""` when none is set; when set, codex binds it as every native child's effort and checks it against each child model's supported levels), and whether the run-scoped OpenAI provider was attached (`OpenAIProviderAttached() bool`). pi admits a configured child's `openai/` model only when that is true, because `OPENAI_API_KEY` is in the sandbox only then (#7981) |
| `runtime.SandboxHooksBootstrap` | Optional `BootstrapInput` extension — runtime-neutral sandbox tool hook config (`security.SandboxHookConfig`); every runtime should honour it |
| `runtime.TranscriptHandler` | Extract transcripts/debug logs; parse errors for CI annotations |
| `runtime.DebugLogNamer` | Optional — names the per-iteration debug-log artifact (default `agent-debug.log`) |
| `runtime.ContextBridger` | Optional — runtime auto-loads only `CLAUDE.md`, so the runner injects a `CLAUDE.md`→`AGENTS.md` pointer (Claude Code: yes; runtimes that read `AGENTS.md` natively: omit) |
| `runtime.OpenAICredentialSeeder` | Optional — for a runtime that reaches OpenAI through the run-scoped provider (ADR 0092): names the in-sandbox credential file the agent re-reads per request and the `sh` fragment that writes the current placeholder into it, so a mid-run credential refresh reaches the running process. Write the file through `orderedSeedWrite`, so an iteration-start seed holding an older placeholder cannot replace a newer one the runner re-seeded (#8311). Omit when the runtime has no OpenAI path; a stub returning `""` means "no re-seed" and the provider is still created and refreshed |
| `runtime.GatewayRouteRuntime` | Optional — for a runtime that carries the inference gateway route (ADR 0137). `PrepareGatewayRun(sandboxName, GatewayRun)` receives the resolved `inference.gateway` block, the committed `models_file` bytes and the gateway base URL before Bootstrap, and `ClearGatewayRun` releases it at the end of the run. `GatewayCredentialSeed() CredentialSeed` names the route's placeholder env key, `sh` seed fragment and credential file, which the runner re-runs after each token refresh, independently of the OpenAI route's seed (`OpenAIRouteSeed`). pi, codex and Claude Code implement it. pi and Claude Code read the placeholder before the agent-writable `.env` and own the route's environment after it. pi, and Claude Code in the `oidc` mode, seed the placeholder into a token file with the shared `gatewayTokenSeed`, and codex with its own seed; both write through `orderedSeedWrite`; Claude Code in the `api-key` mode writes no token file: it captures the placeholder in a readonly shell variable and exports it as `ANTHROPIC_AUTH_TOKEN` after `.env` (as `ANTHROPIC_API_KEY`, with `ANTHROPIC_AUTH_TOKEN` cleared, when the block sets `messages_auth_header: x-api-key`). Claude Code ignores the block's model list, and its `GatewayRun` registration also feeds its `--settings` document: the route pins and the helper, merged with the hooks and passed inline on gateway runs, never as the uploaded `hooks.json` path. The runner refuses a `gateway/` model on a runtime that does not implement it |

| `runtime.ProviderResolver` | Optional — multi-provider runtimes return the OTEL GenAI serving-endpoint identity for the model the run will call (`ProviderFor`). The runner writes it as both `gen_ai.system` and `gen_ai.provider.name`. Single-vendor runtimes omit this and `GenAISystemFor` falls back to `System()` |
| `runtime.LaunchEnvExporter` | Optional — a runtime whose launch command exports environment variables beyond `EnvExports()` lists those bare names via `LaunchEnvExports()` (flat list, including provider-conditional names). The sandbox env contract collector unions them into that runtime's `runtime_<name>` set (`docs/normative/sandbox-env/v1/`), and `TestLaunchEnvExportsMatchLaunchCommands` fails unless the list equals what the runtime's built launch commands export beyond `EnvExports()` — add a variant to `launchCommandVariants` for any new launch branch. claude, codex, opencode, and pi implement it; runtimes whose launch commands export nothing new omit it |

**Per-iteration cleanup contract.** When a validation retry reuses the sandbox, the runner calls `ClearIterationArtifacts` before the next iteration. Every runtime runs the shared `clearStrayProcesses` sweep first (it terminates the processes the previous iteration left running as the sandbox user, sparing the exec channel and the `sandbox.KeepAliveCommand` main process), then deletes the iteration's output, sessions and debug log. A failed sweep is reported as a warning and never fails the iteration. The runner holds its sandbox lock (`withSandboxLock` in `internal/cli/run.go`) across the call so the credential refreshers' uploads are never killed mid-write. The same sweep runs as `TerminateStrayProcesses` right after an iteration ends at its budget: OpenShell's exec timeout drops the relay but leaves the agent's processes running, and a killed iteration is not followed by another `ClearIterationArtifacts` (see [`fullsend run` § Budget and deadline](../cli/run.md#budget-and-deadline)).

A runtime whose `Bootstrap` does not type-assert `SandboxHooksBootstrap` will **not** install Tirith, SSRF, canary, or the other hook scripts. The primary security boundary is the OpenShell sandbox, its L7 egress policy, and credential placeholders (ADR 0017, ADR 0025); the hooks are defense-in-depth that every runtime should wire rather than silently drop ([ADR 0090](../ADRs/0090-runtime-neutral-sandbox-hooks-contract.md)). Fill in the matrix column above either way.

## Sandbox hook contract

**Contract version: v2** — PostToolUse scripts consume Claude Code's `tool_response` (falling back to `tool_result` for adapters/tests) and replace output via `hookSpecificOutput.updatedToolOutput`. v1 (`tool_result` in/out only) was inert under Claude Code (#6357).

The hook scripts in `internal/security/hooks/*.py` are plain programs with no Claude Code dependency; Claude Code invokes them through `settings.json`. Any runtime can call them from its own tool-call interception point (OpenCode `tool.execute.before/after`, pi TypeScript extension API `tool_call`/`tool_result` with `{block: true, reason}` structured denial, Cursor hooks, ...).

### Files and wiring

- **Files:** `security.HookFiles(cfg)` returns `filename → script bytes` for the enabled hooks; `runtime.installHookScripts(sandbox, dir, cfg)` creates `dir` in the sandbox and uploads them there (executable) in one archive (`sandbox.UploadFiles`) — any directory works. Claude uses `/sandbox/claude-config/hooks/` (`security.SandboxHooksDir`), with the wiring at `/sandbox/claude-config/hooks.json` (`security.SandboxHooksSettings`) loaded via `--settings`.
- **Claude integrity (#8259):** both files are written once at `Bootstrap` and stay agent-writable, so `ClaudeRuntime.Run` checks them before every launch (`internal/runtime/claude_integrity.go`). The scripts are checked against the embedded copies' digests and the directory must hold exactly those files (the codex `codexHookScriptsGuard`). `hooks.json` is checked against the digest `Bootstrap` recorded on the runner side. The check runs before the agent-writable `.env` and again after it behind `unset -f`, using `command -p` utilities, and exits 97 on a mismatch; `Run` refuses outright (exit -1) when no digests were recorded for the sandbox. The hook commands run `PATH='<trusted PATH>' '<absolute python3>' -E -s -B <script>`: `Bootstrap` resolves both from directories the agent cannot write (`hookPreflightInterpreter`, on a sandbox shell the agent has not touched, running the launch's own `envDataPin` lookup): the `PATH` is the sandbox `PATH` without the directories the agent user owns or can write (or that have such an ancestor) and without relative entries, and the interpreter is the first `python3` on it whose resolved file and parent directories the agent neither owns nor can write either, with the codex 3.11 floor. Both are rendered into `hooks.json`, so the digest covers them and a fake `python3` or `tirith` placed on a `PATH` set by `.env` is not resolved by a hook; `-E` ignores `PYTHONPATH`, `PYTHONHOME` and `PYTHONSTARTUP`, `-s` drops the user site, and the hooks directory the interpreter imports from is the digest-checked one, so it cannot hold a `sitecustomize.py`. `-I` is not used because it would drop the script directory from `sys.path` and the scripts import `hook_io` from it. `-B` keeps `__pycache__/` out of the checked directory. The launch also unsets `PYTHON*` after `.env`; it does not restore `PATH`, because `.env` prepends the workspace `bin` directory the agent needs. Not covered: a tool file such as `tirith` that the image makes agent-writable inside a directory the agent cannot write (only the interpreter's own file is checked). Also not covered: Claude Code's own `claude-config/settings.json` (plugin state), the target repo's `<repo>/.claude/settings.json`, and rewrites during an iteration (after the check, or by a process an earlier iteration left running).
- **Plan:** `security.HookPlan(cfg)` returns ordered `HookGroup{Phase, Tools, Scripts}` entries. `GenerateHooksConfig` is rendered from `HookPlan`, so the two cannot diverge.
- **Phases:** `PreToolUse`, `PostToolUse`, `PostToolUseFailure`. The last carries Claude Code's failed-call payload (`hook_event_name`, `tool_name`, `tool_input`, a string `error`) and allows no output rewrite, so the chain halts there on a canary and otherwise only detects — logging credential-shaped and control content and returning an `additionalContext` warning. Adapters whose post-tool event already fires for failed calls (pi) map it onto nothing.
- **Tools:** `HookGroup.Tools` are Claude Code tool names (`Bash`, `Read`, `WebFetch`, `*` = all); runtimes with other names translate before matching (see [Tool-name vocabulary](#tool-name-vocabulary-608)).
- **PostToolUse is one script:** a single `posttool_chain.py` on `*` applies unicode → canary → suppress → redact in-process. Unicode normalization runs first because every later content decision is made on its output: an attacker who splits a canary or a secret with zero-width or fullwidth characters must not evade detection and then have the chain reassemble the clean value (Claude Code runs matching hooks in parallel and does not merge two `updatedToolOutput` rewrites). Individual sanitizer files and `canary_posttool.py` ship as libraries the driver imports; adapters should invoke the chain, not the stages.

### Tool-name vocabulary (#608)

`security.CanonicalClaudeTools` (`internal/security/canonical_tools.go`) lists the tool names Claude Code exposes; `security.LegacyClaudeTools` lists names Claude Code no longer has but that agent `tools:` frontmatter and adapters still use (`LS`, `MultiEdit`, `Task` → `Agent`, ...). `FULLSEND_TOOL_ALLOWLIST` and `security.HookGroup.Tools` are written in this vocabulary. Adapters must translate to it before invoking any hook script.

The vocabulary was verified 2026-08-23 against the live tools reference (the latest release); the CHANGELOG recorded no tool changes since the version pinned in the sandbox image at the time (2.1.234) — **re-check on every pin bump**, and note that the pin only describes what runs because of the build-time assertion in [Pinned runtime binaries](#pinned-runtime-binaries-in-the-sandbox-image).

It is a **reference** checked by tests, not validated at run time:

| Test | Pins |
|------|------|
| `TestHookPlan_ToolsAreCanonical` | every `HookPlan` tool |
| `TestPiToolNameMapsUseClaudeVocabulary` | the pi adapter's maps (`piToolForClaude`/`claudeToolForPi` in `internal/runtime/pi_agent.go` → `fullsend-manifest.json` `hooks.toolNames` → `fullsend-hooks.js` `claudeToolName()`) to canonical *or legacy* names — pi's `ls` maps to `LS`, which Claude Code no longer sends, so an agent allowlisted in canonical-only vocabulary sees pi's `ls` as a plain `tool_blocked` |
| `TestToolAllowlistHook_VocabularyMatchesGo` | the copy inside `tool_allowlist_pretool.py` identical to the Go set |

How `tool_allowlist_pretool.py` reports a name that does not match (the allowlist is exact-match and fail-closed, so an un-translated name is always **blocked** — the difference is the diagnosis):

| Situation | Finding | Severity / action | Reason text |
|-----------|---------|-------------------|-------------|
| Blocked name equals an allowlisted **Claude** name case-insensitively | `tool_name_unnormalized` | `high` / block | `ALLOWLIST_HOOK_ERROR: tool name '<name>' is not canonical Claude vocabulary (expected '<entry>'); the runtime adapter must translate it` (for a legacy entry: `... is not the legacy Claude name the allowlist uses (expected 'LS') ...`) |
| The *tool name* is the Claude one but the allowlist entry is not (e.g. `Bash` vs an allowlist written as `bash`) | `allowlist_entry_unnormalized` | `high` / block | `... is not Claude vocabulary (expected canonical name 'Bash'); fix the allowlist` |
| Neither side is a Claude tool name | `tool_name_case_collision` | `high` / block | says so and blames neither |
| No case-insensitive match | `tool_blocked` | `critical` / block | plain block |
| Non-string `tool_name` | — | block | blocks with the JSON contract rather than a traceback |

The three `high` findings do not trip `critical`-keyed escalation the way a forbidden tool does. MCP tools (`mcp__<server>__<tool>`) are not canonical — they are matched verbatim and a case variant is treated as a different tool (`tool_blocked`). The diagnostic only sees *case* variants: a renaming gap such as pi reporting every edit as `Edit` while an agent is allowlisted only for `MultiEdit` surfaces as a plain `tool_blocked`. No case-insensitive *allow* is performed.

### Wire protocol (per script)

JSON on stdin; the script's exit code and stdout are the reply.

| | Input | Reply |
|---|---|---|
| **PreToolUse** | `{"tool_name": ..., "tool_input": {...}}` | exit `0` = allow. Blocking scripts exit `1` and print `{"decision":"block","reason":"..."}`; the adapter must stop the tool call and surface the reason |
| **PostToolUse** | the same plus the tool output as `tool_response` (Claude Code; string or structured object such as Bash `{stdout, stderr, interrupted, isImage}`), `tool_result` accepted as a fallback; Claude Code also sends `cwd` (its working directory, which follows the agent's persisted `cd`), the pi adapter sends its process working directory — the checkout, which child shells cannot move — as `cwd`, and the codex adapter forwards the `cwd` of codex's own hook input (no codex tool carries a file path the skip can scope on today — `apply_patch` arrives as the patch text and reads are shell output — so nothing skips there); the redact stage uses it to locate the checkout, and an adapter that omits it gets no bare-JWT skip (see *Sanitizer scope*) | *Blocking* (standalone `canary_posttool.py`, and `posttool_chain.py` when its canary stage fires): exit `1` + `{"decision":"block",...}`; the adapter drops the result. *Sanitizing* stages (suppress/unicode/redact): always exit `0` and, when they changed something, print `{"hookSpecificOutput":{"hookEventName":"PostToolUse","updatedToolOutput": <same shape as the input value>}, "tool_result": <scan text>}`. Empty stdout = unchanged |

Shape rules:

- `updatedToolOutput` must match the tool's output shape — a bare string is ignored for built-in Claude Code tools.
- `scan_text` flattens every string field (including `stderr`), newline-joined so a needle cannot match across a field boundary (such a match would be unredactable, since the redactors rewrite each field independently); `apply_text` writes a replacement into the first text slot and blanks the rest, or leaves unrecognized structured shapes unchanged.
- Unicode normalization skips identifier fields (`hook_io.IDENTIFIER_KEYS`: paths, URLs, commands, exact-match edit strings) — NFKC would hand Claude a path that does not exist on disk; secret redaction still walks them, since it only replaces matched patterns.

### Sanitizer scope — what is rewritten, and what is not

The PostToolUse stages exist to remove *controls-relevant* content and nothing else, because an agent edits against what it reads — a rewritten `Read` result means `Edit.old_string` no longer matches the file, and a `Write` of what it saw persists the rewrite.

**Secret redaction** masks credential-shaped values only:

- the prefix patterns (`ghp_...`, `sk-...`, `AKIA...`, bearer headers, private-key blocks, database URLs);
- env/JSON shapes that need **both** a secret-bearing name (`..._TOKEN`, `api_key`, `accessToken` — not `TOKEN_URL`/`KEY_ID`/`publicKey`) **and** a value that is not an identifier, member path (`request.headers.authorization`), URL, path, placeholder or word phrase (`test-secret`, `ghs_policy_token`);
- a source-style `name = expr` counts only when the value is a quoted literal.

A sweep of 900 fullsend files through the chain rewrites only test files holding token-shaped fakes.

The bare-JWT prefix pattern is skipped when a file-content tool (`Read`, `Grep`, `Edit`, `MultiEdit`, `Write`, `NotebookEdit`, `NotebookRead`) is called with a path inside the checkout — the nearest `.git` ancestor of the hook input's `cwd`, searched only strictly below the sandbox workspace (`/sandbox/workspace`, the runner's constant; overridable only on the hook's own command line, the seam the subprocess tests use, and not from environment variables, since Claude Code applies a checkout's `.claude/settings.json` env block to hook processes over the launch environment; the interpreter's own integrity under claude and pi — PATH resolution, `PYTHONPATH`, the user site directory — is a separate, pre-existing exposure), none meaning no skip; the path is normalized, then resolved; `..` segments and `~` paths never skip, nor do `@`-prefixed paths, URL forms, paths containing non-ASCII whitespace, or paths whose resolved target does not exist (every pi file tool strips the `@`, expands `~`, converts `file://` and replaces Unicode spaces with an ASCII space before opening, and a pi Read of a missing name retries NFD, curly-quote and narrow-NBSP variants, while its adapter forwards the raw argument; the hook refuses what it can name and requires the target it resolved to exist) — because a jwt.io-style fixture is byte-for-byte a valid token and masking it corrupts what the agent edits against, while the runner's own OIDC token file sits beside the checkout and still masks. The skip guards against accidental exposure of the runner's files, not a steered agent: one that copies, hard-links or moves such a file into the checkout, or re-points a symlink between the tool's open and the hook's check, defeats it, as a Bash transform of the token has always evaded the mask; that class is out of this hook's scope. Bash, WebFetch and MCP output are unaffected.

**Context suppression** condenses the output of exactly one verification command, and only from positive evidence:

- Commands: `go test`, `pytest`, `npm test`, `make test`, `pre-commit run`, `gitleaks detect`, `scan-secrets`, with optional setup prefixes (`cd`, `export`, `source`). The command must *start* with the tool, after wrappers that run it (`VAR=...`, `sudo`, `nice`, `timeout <n>`, `env VAR=...`, `uvx`, `npx`, `uv run`, `mise exec --`, stacked; `python3.12 -m pytest` counts). A command that merely mentions it, such as `grep -n scan-secrets hooks.py`, keeps its output.
- Evidence: `ok <pkg>`, `N passed`, `<hook>...Passed`, `no leaks`. Silence is never condensed into "passed" — a hook whose interpreter is missing is silent too, and Claude Code's Bash result carries no exit code — so linters and `go vet`/`go build`, whose clean run prints nothing, are never condensed.
- Pass-through, untouched: pipelines (`| tail` can cut the `FAIL` line; a `|` inside quotes such as `-run 'A|B'` is not a pipeline), `$(...)`, chains of two tools (`pytest; go test`, and deliberately also `go test && go vet` — one summary cannot speak for two), a trailing `echo $?`, and any output carrying a failure marker (`FAIL`, `panic:`, `Traceback`, `3 failed`). Comment lines and backslash continuations are tolerated.

**Unicode** strips invisible, bidi, tag, NUL and ANSI/OSC characters and runs of variation selectors, but keeps compatibility characters (fullwidth, ligatures, CJK punctuation) and single emoji/CJK selectors. NFKC is applied to a *detection copy* (canary, secret patterns); a field is emitted normalized only when the normalized copy reveals an escape sequence or a secret the original hid.

Every rewrite attaches `hookSpecificOutput.additionalContext` so the agent knows the output was changed and why. Every hook entry carries `timeout: 30` — Claude Code's 600 s default fails open, and so does the 30 s one (PreToolUse blockers included); the scripts finish in milliseconds and `tirith_check.py` bounds its own scan at 5 s, so the budget is headroom, not a ceiling the scripts approach.

### Hook interpreter and PATH conformance

How each runtime satisfies ADR 0152's rules for hook interpreter and
`PATH` trust. The shared machinery lives in `internal/runtime/env_data.go`
at `bbe0ab242`: `envDataTrustedPath` computes the trusted `PATH`,
`envDataReadlink` finds a readlink held to the same rule, and `envDataPin`
resolves the interpreter through it. After #8633, the Codex trusted
`PATH` and `readlink` are recorded by `envDataTrustedPin` within
`codexBinaryPin` (`codex_run.go` on current `main`), with `envDataLoad`
pinning only `python3`.

| Runtime | Interpreter | Hook `PATH` | Failure mode |
|---|---|---|---|
| Claude Code | `hookPreflightInterpreter` resolves the absolute `python3` via the launch's `envDataPin` at Bootstrap; `GenerateHooksConfigPinned` renders `PATH='<trusted>' <python> -E -s -B <script>` into `hooks.json`, protected by the digest check (#8261) | Baked into `hooks.json` at Bootstrap, covered by its digest | Bootstrap fails with an actionable error when no trusted `python3` exists or it is below the 3.11 floor |
| Codex | Same `hookPreflightInterpreter` for the interpreter; written into `hooks.json` at Bootstrap | `FULLSEND_TRUSTED_PATH` (the launch `PATH` minus agent-writable directories), recorded read-only before `.env` by `envDataTrustedPin` within `codexBinaryPin` (post-#8633; at `bbe0ab242` it was recorded by `envDataLoad`), exported after it; the adapter sets its children's `PATH` from it | Adapter denies each hooked call when the trusted `PATH` is missing, empty, or has non-absolute entries; Codex itself still starts |
| pi | `FULLSEND_PI_HOOK_PYTHON` (the launch's `envDataPin` result, #8589); exported after `.env`, on the loader drop list | `FULLSEND_PI_HOOK_PATH` (the trusted `PATH`, #8589); same export discipline | Adapter blocks each hook (fail closed) when either variable is missing or not an absolute path; pi still starts |
| OpenCode | Bootstrap-pinned Python interpreter in `FULLSEND_OPENCODE_HOOK_CONFIG` | The trusted `PATH` returned with the Bootstrap interpreter probe, serialized in the same config (`Env.PATH`); no separate PATH variable is exported | Bootstrap fails when the trusted interpreter or PATH is unavailable; adapter blocks hooked calls when either is unavailable |

**Agent user that owns `/` (rule 8).** When the launch user owns `/` (typically root), no directory
can be kept out of the agent's reach. With sandbox hooks on, `envDataTrustedPath` stops the shell
before anything is pinned, with exit 90 and
`fullsend: sandbox hooks need a non-root agent user; no PATH directory can be protected from the agent`.
This covers every launch, the hook interpreter probe (Claude Code and Codex Bootstrap fail with that
reason) and the runner's probes. With hooks off, the launch prints that it uses its `PATH` as is and
goes on: the trusted `PATH` keeps every absolute directory entry, and the `readlink`, CLI and
`python3` lookups take their first match. Only the runner decides whether hooks are on; the
`FULLSEND_PATH_UNPROTECTED` marker is read-only and on the loader drop list.

Gaps against the rules are tracked in
[#8763](https://github.com/fullsend-ai/fullsend/issues/8763) and
[#8764](https://github.com/fullsend-ai/fullsend/issues/8764).

### Hook fail modes

| Component | On malformed / oversized input (> 10 × 1024 × 1024 characters, text-mode stdin) | On its own error |
|-----------|-------------------------------------------|------------------|
| Blocking scripts (all PreToolUse, standalone `canary_posttool.py`) | fail **closed** — block | block |
| `tirith_check.py` | block. Once tirith has run and exited non-zero, anything the hook cannot read blocks too — a non-list `findings`, a non-string `action` or `severity`, or any unexpected exception — regardless of `TIRITH_REQUIRED`, so a bumped pin that changes the output schema fails closed. A `requires_approval` of `true`, or a value the hook cannot read, blocks whatever the exit code, an exit 0 included, because the hook cannot collect an approval; `false` or an absent field allows. `analysis_incomplete` blocks as well; the reason names the [accepted shell dialect](#tirith-accepted-shell-dialect) | fails **open** when the `tirith` binary is missing (or `PATH` resolves it to a relative path), its per-call scan directory cannot be created, or it times out or errors — unless `TIRITH_REQUIRED=1` (`appendHookEnv` writes it when Tirith is enabled; adapters must make sure it reaches the script) |
| Sanitizing scripts / each `posttool_chain.py` sanitizer stage | fail **open** — pass through unchanged (exit 0; the unicode hook logs an `input_truncated` finding) | pass through; recorded in `findings.jsonl` as `<stage>_stage_error` |
| `posttool_chain.py` canary stage | fails **closed** whenever `FULLSEND_CANARY_TOKEN` is set: input the driver cannot read blocks (`exit 1`, `continue: false`) instead of skipping detection; with no canary token configured it stays fail-open | a scan that raises is treated as a hit; a hit whose redaction cannot be verified clean withholds the output entirely; `exit 1` is unconditional |

Also: empty/whitespace-only stdin is treated as "no tool call" and allowed by every script; a payload without `tool_name` blocks only in the allowlist hook; adapters must not treat a sanitizer's empty stdout as an error; detection and redaction share one case-insensitive matcher (`hook_io.canary_pattern`), so a token that is detected is always one that can be redacted.

### OpenCode native hook probe (#7824)

The implementation target for #7824 is the sandbox-pinned **OpenCode 1.19.1**. The v2
comparison below records exploratory findings only; v2-specific hook tests, plugin and tool
migration, and a sandbox version upgrade are outside this PR's scope and belong in follow-up work.

`TestOpenCodeNativeHooks` runs a real OpenCode binary with the embedded production adapter,
shared hook scripts and a scripted local Anthropic endpoint. The endpoint supplies deterministic tool calls and records
the subsequent model requests. No model credentials or live forge installation are needed.
The subprocess uses temporary home, config, data and cache directories and does not inherit
provider credentials or the developer's OpenCode configuration.

CI runs it on every PR against the pinned release binary in the `test` job of `lint.yml`, and
inside the candidate image in `sandbox-images.yml` when sandbox or runtime paths change.

To run it locally on Linux x64, fetch the release pinned in the sandbox Containerfile and point
the test at it, from the repository root. The probe expects Linux tool paths, so on macOS run it
in a Linux container.

```bash
V=$(awk -F= '/^ARG OPENCODE_VERSION=/{print $2}' images/sandbox/Containerfile)
SHA=$(awk -F= '/^ARG OPENCODE_SHA256_AMD64=/{print $2}' images/sandbox/Containerfile)
curl -fsSL -o /tmp/opencode.tar.gz \
  "https://github.com/anomalyco/opencode/releases/download/v${V}/opencode-linux-x64.tar.gz"
echo "${SHA}  /tmp/opencode.tar.gz" | sha256sum -c
tar xzf /tmp/opencode.tar.gz -C /tmp opencode

OPENCODE_HOOK_PROBE_BINARY=/tmp/opencode \
  go test ./internal/runtime -run '^TestOpenCodeNativeHooks$' -count=1 -v
```

Success ends with `--- PASS: TestOpenCodeNativeHooks`. The test skips under `-short` or when no
binary path is supplied. With `FULLSEND_REQUIRE_OPENCODE_PROBE=1`, as in CI, it always runs and
fails if the binary is missing. It also fails when the binary's version differs from
`OPENCODE_VERSION`.

For a version comparison, select another binary and its exact version explicitly:

```bash
OPENCODE_HOOK_PROBE_BINARY=/absolute/path/to/other/opencode \
OPENCODE_HOOK_PROBE_VERSION='X.Y.Z' \
  go test ./internal/runtime -run '^TestOpenCodeNativeHooks$' -count=1 -v
```

The probe checks a successful Bash control call, pre-tool denial with no file side effect,
post-tool output replacement, and post-tool denial by throwing an error. It also repeats all
three interception cases inside a Task child, checking that the parent Task and child Bash
events have distinct session IDs. Original output markers must be absent from every captured
model request; replacement and denial markers must appear in the continuations.

The OpenCode **1.19.1** native-probe suite demonstrated the following behavior.
A pre-tool exception prevented execution. A post-tool exception
withheld the result and surfaced the denial reason as a tool error; mutating the post-tool
output replaced what the model received. All three behaviors also held in a Task child session.

The permission scenarios load the actual generated agent markdown, rather than inline agent
permissions. An LS-only agent can list a directory but cannot read a file or write one. Bash
tests cover bare commands, arguments, allowed composition, denied commands, denied composition,
and a trusted pattern map whose later deny must win. Each Bash policy runs with the production
adapter and with only the observation plugin, so native permission evaluation is verified
independently of hook enforcement.

The relative-path regression uses a repository symlink followed by `..` in a tool
argument. It verifies that native write/edit calls preserve the protected workspace
`.env` and that LS-only reads cannot expose a file hidden by the path mismatch.
Adapter tests also cover patch targets and trusted path permissions. Write and
permission checks inspect both the text-normalized destination and the physical
symlink destination. LS-only checks inspect the path OpenCode's native read uses.

The nested trusted-Bash scenario gives the child broader native permissions than
the parent. Single commands, sequences, pipelines and quoted arguments must still
obey the parent's trusted patterns. The adapter parses its restricted shell
grammar, matches each command's unquoted words, and rejects parameter expansion
when trusted argument patterns are active. Program-name-only allowlists still
accept simple quoted parameter expansion.

Bootstrap and both restricted adapter modes share the Bash builtin and
reserved-word inventory in `internal/runtime/opencode_bash.go`. Only `cd`,
`echo`, `false`, `printf`, `pwd`, and `true` are vetted builtin exceptions;
`printf` keeps its option and format restrictions. Other builtins, including
`compgen` and `complete`, cannot bypass command checks through quoted callbacks.
The runner supplies this policy with the hook configuration; restricted Bash
fails closed if it is missing. `TestOpenCodeBashBuiltinInventory` checks the
inventory against the test environment's `compgen -b -k` output. Run it against
the sandbox's Bash when updating the base image.

Allowed-command assertions inspect successful tool-result content rather than
matching text in the model's tool inputs. The SSRF probe uses an otherwise
allowed `touch` followed by a blocked URL, so absence of the file proves the
pre-tool chain ran before either command. SDK fixtures use the committed
manifests with the image's read-only permissions and the production cache-restore
command, including a repeated restore in the config-isolation scenario.

Four failure scenarios use a test-only tool that genuinely throws without firing the after hook.
They verify credential redaction, canary withholding, fail-closed scanner-error metadata, and
nested Task errors at the model boundary. The repo-config isolation scenario verifies that a
target repo's `.env` and `.opencode` files cannot inject an extra plugin during startup.

Denial diagnostics use a separate bounded Python invocation of the verified shared redactor,
not the PostToolUse chain. Canary detection, missing sanitizer files, timeout, malformed replies
or interpreter failure retain a fixed generic diagnostic. Tests verify useful details reach
the model while credentials, canaries, terminal controls and raw stderr do not.

A separate startup check used the actual pinned SDK with distinct global/custom config paths.
Seeding global SDK bookkeeping from that installation avoided a background registry download.
The image smoke checks exercise the same dependency setup without model credentials.

OpenCode **2.0.32** is publicly available as npm package `@opencode/cli`, rather than the v1
package `opencode-ai`. A comparison on the same host stopped at the successful-control assertion:
v2 rejected the scripted `bash` call because that tool is no longer available. V2 uses `shell`
and `subagent` in place of `bash` and `task`, and its plugin API uses `Plugin.define` with
`ctx.tool.hook` registrations rather than the v1 hook object. The probe accepts v2's version
output and uses `--standalone` to avoid starting a persistent background service, but the
adapter and scripted calls still target v1. Testing v2 hook enforcement requires a separate adapter and tool-call
translation; this compatibility failure is not evidence that v2 fails to enforce hooks.

The current v1 probe uses the production adapter and `HookPlan`: SSRF blocks a command before
its file side effect, the shared chain redacts a credential-shaped marker, and a canary result
is withheld. A second plugin only records session IDs and phases; it makes no policy decisions.
Unit tests cover Bash restrictions, native write paths, environment isolation, bootstrap wiring,
tampered scripts/plugins and the security-enabled gate. These tests do not establish sandbox
isolation or transcript redaction. Native exceptions are now covered at the model boundary;
stored session data and output artifacts still require the separate #7320 work.

Deployment completion still requires a successful pinned-image build, the capability-gated
`runtime-opencode` behaviour test against that image, and a write-capable run in the target
OpenShell environment. Peer review must also cover the documented residual risks. The local
native probe does not substitute for these checks.

### Tirith: accepted shell dialect

Tirith blocks any Bash command it cannot parse, reporting `analysis_incomplete` at HIGH. Write sandbox commands in the dialect below and they never reach that path.

The finding is not a downgradeable false positive. Tirith emits the same `rule_id`, severity and title whether it failed to parse an ordinary POSIX idiom or a deliberately obfuscated payload such as `sh -c "$PAYLOAD"`. Nothing distinguishes them, so the hook blocks both and puts the rewrite in the reason instead.

#### What a block looks like

Run a command with `$( )` inside `$(( ))` straight through the hook. This is tirith 0.5.0 with `TIRITH_REQUIRED=1` and an empty `HOME`:

```console
$ echo '{"tool_name": "Bash", "tool_input": {"command": "ELAPSED=$(( $(date +%s) - AGENT_START ))"}}' \
    | env TIRITH_REQUIRED=1 HOME="$(mktemp -d)" python3 internal/security/hooks/tirith_check.py; echo "exit=$?"
{"decision": "block", "reason": "Tirith [HIGH] analysis_incomplete: Executable name could not be resolved \u2014 tirith could not analyse this command, so it is blocked rather than trusted. Rewrite it in a form tirith parses: two-step arithmetic (`n=$(cmd); y=$(( n - 1 ))`) instead of `$( )` inside `$(( ))`; in a `case`, only the first arm may be a glob. See docs/contributing/runtime-implementation.md, 'Tirith: accepted shell dialect'."}exit=1
```

The reply is one line with no trailing newline, which is why `exit=1` is glued to it. Apply the rewrite it asks for and the command passes:

```console
$ echo '{"tool_name": "Bash", "tool_input": {"command": "NOW=$(date +%s); ELAPSED=$(( NOW - AGENT_START ))"}}' \
    | env TIRITH_REQUIRED=1 HOME="$(mktemp -d)" python3 internal/security/hooks/tirith_check.py; echo "exit=$?"
exit=0
```

#### The rewrites

| Blocked | Write instead | What tirith cannot resolve |
|---------|---------------|----------------------------|
| `ELAPSED=$(( $(date +%s) - AGENT_START ))` | `NOW=$(date +%s); ELAPSED=$(( NOW - AGENT_START ))` | a `$( )` substitution inside `$(( ))` |
| `case "$X" in a) echo a;; *) echo b;; esac` | `if test "$X" = a; then echo a; else echo b; fi` — or all-literal arms (`a) echo a;; b) echo b;;`) when every value is known | any glob arm (`*)`, `z*)`, `?)`) after the first. A lone or leading catch-all is fine |

Since tirith 0.5.0, bracket tests pass unchanged, so no rewrite is needed: `[ -n "$X" ]`, `[ -d .git ]` and `[[ -d .git ]]` are all accepted.

#### curl upload arguments

Tirith also blocks a `curl` upload it cannot resolve. It reports `analysis_incomplete`, titled `Could not resolve wrapped command for sensitive upload analysis`. The hook appends the same arithmetic and `case` hint to every `analysis_incomplete` block, so that text shows up here too even though no syntax rewrite fixes this one. Two shapes trigger it:

- a variable inside a data or form argument: `-d "q=$Q"`, `--data-urlencode`, `-F`, `--data-binary`. Adding `curl -K` does not change this.
- an `@` file path built from a variable, such as `-d @$HOME/...`.

A variable in `-o "$OUT"`, in `--user "$U"` or as the URL passes. Header arguments that carry a file block as `data_exfiltration`: `-H @.env` and a header built from `$(cat ...)`.

#### Checking a pin bump

`TestRealTirithBinary` in `internal/security/hooks/tirith_check_test.py` asserts the blocked forms above, their rewrites, and that applying each rewrite to an attacker shape still blocks. It skips unless the installed tirith matches `ARG TIRITH_VERSION` in `images/sandbox/Containerfile`.

Run it after a bump and before rebuilding the image — **CI does not run it for you.** `make script-test` (`lint.yml`) runs `python3 -m pytest internal/security/hooks/ -q`, but that runner has no tirith installed, so `TestRealTirithBinary` skips there: a green `script-test` says nothing about the pin.

Two traps when reproducing by hand:

- A stray `~/.config/tirith/policy.yaml` changes verdicts when you run `tirith` by hand. The sandbox image ships none, so point `HOME` and `XDG_CONFIG_HOME` at an empty directory first. The hook never reads a home-directory policy or the checkout's `.tirith/policy.yaml`. The only policy it applies is the [staged repository policy](#tirith-staged-repository-policy), when the runner staged one.
- `uv run` does not reliably see a `tirith` you put on `PATH`. Check `tirith --version` from inside it, or run pytest from a venv directly.

#### Troubleshooting

| Symptom | Cause | Action |
|---------|-------|--------|
| `analysis_incomplete: Executable name could not be resolved` | `$( )` inside `$(( ))` | rewrite per [The rewrites](#the-rewrites) |
| `analysis_incomplete: Nested executable body could not be resolved` | a glob `case` arm after the first | rewrite per [The rewrites](#the-rewrites) |
| `analysis_incomplete: Could not resolve wrapped command for sensitive upload analysis` | a variable inside a `-d`, `--data-urlencode`, `-F` or `--data-binary` argument, or an `@` path built from a variable | write the value into the argument as literal text; `-K` does not help |
| `Tirith blocked command (exit code 1): ... expected a list` / `an object` / `a string` | the installed tirith reports a shape this hook does not know | check `tirith --version` against the pin; a bumped pin needs `tirith_check.py` updated before it ships |
| `Hook error (fail-closed): <ExceptionName>` | an error with no specific guard | the traceback is on the hook's stderr and a `hook_error` finding is in `findings.jsonl`; file both with the command |
| Commands block only in the sandbox, never locally | `TIRITH_REQUIRED=1` is set there and the binary is missing or timing out | check the binary is on `PATH` inside the sandbox |
| `Tirith requires approval (<rule>)` on a command the defaults allow | the repository's [staged policy](#tirith-staged-repository-policy) has an approval rule for it | expected; the repository owner changes the policy on the trusted ref |
| `tirith setup failed (...)` with a staged policy | the staged `tirith-repo-policy.yaml` could not be read (replaced by a symlink or a directory) | the launch guard should have refused the iteration; check the hooks directory |

### Tirith: staged repository policy

A repository can tighten command scanning for agent runs by committing `.tirith/policy.yaml` ([user guide](../guides/user/tightening-command-scanning.md)). fullsend passes the file to tirith unchanged and does no merging. tirith merges a repo-scope policy into its trusted baseline as tightening only: it can add block rules, approval rules and network denies, but not allowlists or a bypass.

1. **Read from the trusted ref.** Before bootstrap, `fullsend run` reads the file from git objects in the runner's checkout, never from the working tree (`trustedTirithRepoPolicy` in `internal/cli/tirith_repo_policy.go`). For an ordinary run the trusted commit is the checkout's `HEAD`. For a pull or merge request run (`PR_NUMBER`, `GITHUB_PR_URL`, `MR_IID`, `CI_MERGE_REQUEST_IID`, `FULLSEND_NOTE_TARGET=merge_requests`, or a `pull_request` in the GitHub event) the checkout may be the request's head, so only `pull_request.base.sha` from the event payload is used. When that commit is not in the checkout (a shallow review checkout, or any GitLab merge request run, whose base SHA is not read today), nothing is staged and the run log says so. The head copy is never used. A path that is not a regular file, or a file over 256 KiB, fails the bootstrap.
2. **Stage it with the hooks.** `SandboxHookConfig.WithTirithRepoPolicy` carries the bytes, and `security.HookFiles` returns them as `tirith-repo-policy.yaml` next to `tirith_check.py`. Every runtime that installs the sandbox hooks (Claude Code, Codex, pi) uploads that set through `installHookScripts`. Claude Code and Codex record it in the runner-held digests their launch guards check ([ADR 0152](../ADRs/0152-hook-interpreter-trust.md), rule 4), so a staged file changed between iterations refuses the next launch, the same as a changed script. The Codex hook adapter also re-checks it before every hook call (`verify_hooks_dir`). **pi does not:** its launch guard digests the hook adapter and `fullsend-manifest.json`, not the shared hook files, so under pi a staged policy emptied or deleted between iterations does not refuse the next launch. With no file, nothing is staged and the hooks directory is unchanged.
3. **Use it on each call.** When the staged file exists, `tirith_check.py` copies it into its per-call directory as `.tirith/policy.yaml`, beside the `.git` marker, and tirith reads it as a repo-scope policy. The rest of tirith's environment is unchanged. With no staged file the per-call directory is as before.

Editing `.tirith/policy.yaml` in the checkout during a run has no effect: the hook never reads the checkout. Not covered, on every runtime: rewriting the staged copy *during* an iteration. That is the same gap as rewriting a hook script (see the Claude integrity note above). Not covered on pi only: rewriting or deleting the staged copy *between* iterations, because pi records no digest for the shared hook files. On pi the staged policy is therefore no harder to neutralise than `tirith_check.py` itself, which is already agent-writable with no integrity check — so a repository policy is a tightening an operator can rely on under Claude Code and Codex, and a best-effort one under pi.

### Environment

`runtime.appendHookEnv` writes into `/sandbox/workspace/.env`; the runtime must launch the scripts with that file sourced (Claude's run command does). When the CLI layer resolves a forge egress entry (for example, the GitLab forge host and port via `gitlab.ResolveForgeHostPort()`), it passes it through `SandboxHookConfig.WithForgeEgressEntry()` and `appendHookEnv` merges it into `FULLSEND_EGRESS_ALLOWLIST` so the SSRF hook defers to the L7 proxy for the forge API (#6615). Findings go to `/sandbox/workspace/.security/findings.jsonl`.

| Variable | Read by | Behaviour |
|----------|---------|-----------|
| `TIRITH_FAIL_ON`, `TIRITH_REQUIRED` | `tirith_check.py` | written by `appendHookEnv`; `TIRITH_REQUIRED=1` turns the fail-open into fail-closed |
| `TIRITH_OFFLINE` | `tirith` | always set to `1` by `tirith_check.py` in the `tirith` subprocess environment, which the hook builds from scratch rather than copying its own: it holds only `PATH`, `LC_ALL` and `LANG` fixed to `C.UTF-8`, `TIRITH_OFFLINE`, and a `HOME` plus `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_STATE_HOME` and `XDG_RUNTIME_DIR` inside a fresh mode-0700 directory under `/tmp`, which is also tirith's working directory, holds an empty `.git` so tirith's search for a repository `.tirith` policy stops there, and is removed after each call. Every other variable, including any other `TIRITH_*` and `TZ`, is dropped. No tirith policy is read from the home directory or the checkout; the only policy tirith sees is the [staged repository policy](#tirith-staged-repository-policy), copied into the per-call directory when one was staged. The binary is resolved on `PATH` and run by its absolute path. With `TIRITH_OFFLINE=1`, package lookups and the threat-database refresh make no network calls; not read from `.env`. The trade-off: offline skips tirith's package-metadata and threat-database lookups, which the sandbox egress policy denies today, so no detection is lost — an operator who allowed tirith's egress would need to revisit this |
| `FULLSEND_EGRESS_ALLOWLIST` | `ssrf_pretool.py` | comma-separated `host:port` entries; supports exact hostnames and leading-wildcard patterns (e.g. `*.example.com:443`) matched by domain-anchored suffix comparison — bare `*`, mid-string globs, and single-label TLD wildcards (e.g. `*.com`) are rejected with a warning on stderr; the rejection check requires >= 2 dots in the full pattern (e.g. `*.com` has 1 dot and is rejected, `*.example.com` has 2 and is accepted), so multi-label public suffixes (e.g. `*.co.uk`, `*.github.io`) also have 2 dots, pass the check, and are accepted — this is an accepted residual risk since the allowlist is operator-controlled config, not attacker input, and the L7 proxy remains the primary SSRF enforcement boundary; on DNS failure the hook defers to the L7 proxy for allowlisted hosts instead of failing closed; if DNS succeeds but resolves to a blocked IP, the allowlist is not consulted |
| `OPENSHELL_SANDBOX` | `ssrf_pretool.py` | set by OpenShell, not `appendHookEnv`. When non-empty and `policy.local` resolves to `198.18.0.1` (policy DNS is answering), a host name whose every DNS answer is in `198.18.0.0/15` is allowed, and the supervisor enforces the real destination on connect. IP literals in any spelling, blocked hostnames, `policy.local` and the host-gateway names are still checked. Clearing the variable only turns this off |
| `FULLSEND_TOOL_ALLOWLIST` | `tool_allowlist_pretool.py` | fail-closed when unset |
| `FULLSEND_CANARY_TOKEN` | both canary hooks | no-ops when empty; supply it via harness `env.sandbox`/`host_files` |
| `FULLSEND_TRACE_ID` | all scripts | correlates findings with the run |

The runner-written rows in this table are entries in the generated
[sandbox environment contract](../normative/sandbox-env/v1/README.md) — the
machine-checkable schemas listing every variable the runner injects into
the sandbox, per gate and per runtime, and the keys it reserves from
harness override. The schemas are the source of truth; this table is prose.

### Suppression reachability

Under Claude Code a non-zero-exit command never reaches `PostToolUse` at all, so the suppressors only ever see zero-exit output; a tool that exits 0 with nothing to say is the case that used to be summarized as "passed". Adapters whose post-tool event also fires for failures (pi's `tool_result`) do deliver failed calls to the same chain, which is why the positive-evidence rule matters on both.

### Claude Code caveats (#6358, #6357)

1. **Loading — fixed by #6358.** The hook wiring is written to the runner-owned `/sandbox/claude-config/hooks.json` and passed explicitly via `--settings`, so it loads regardless of the CLI's working directory (previously it sat unread in `/sandbox/workspace/.claude/`); the `hooks-loaded.feature` behaviour scenario guards the "silently not loaded" regression class. Claude Code still auto-loads a target repo's own `<repo>/.claude/settings.json` hooks from `<cwd>` — a separate exposure to assess.
2. **Payload — fixed in #6357, contract v2.** Scripts read `tool_response` (fallback `tool_result`) and replace output via `hookSpecificOutput.updatedToolOutput` with the original shape preserved. Sanitizer order and canary detection share `posttool_chain.py` so two PostToolUse hooks cannot race. `scan_text` inspects every string field (including `stderr`).
3. **Failed tool calls.** Claude Code fires `PostToolUse` only when a tool **succeeds**; a failed call (non-zero-exit Bash included) fires `PostToolUseFailure`, which delivers the error text but supports no output rewrite.
   - `HookPlan` wires the same `posttool_chain.py` there, where it runs canary detection (halt) plus detection-only secret and unicode passes that log to `findings.jsonl` and return an `additionalContext` warning — `additionalContext` is the only output the event accepts, so a credential or an ANSI/zero-width sequence in a failed command's output still reaches the transcript unmasked and the agent is told not to copy or obey it.
   - Scanning covers every string in the payload rather than one named key (the documented field is `error`; doc versions differ), halting via `continue: false` (the only decision control the event honours).
   - Detection also runs on a detection copy — NFKC-normalized with combining marks, format characters (zero-width, bidi, tag), line/paragraph separators, control characters and whole ANSI/OSC sequences removed, i.e. everything the unicode stage strips from a successful call — so it sees through the same obfuscation on both paths.
   - Suppression, unicode normalization and redaction cannot apply to a failed call under Claude Code; pi sanitizes those too, because its `tool_result` event fires for failures.
   - `interrupted` on a Bash `tool_response` marks a cancelled tool, not an exit code — the `Exit code` prefix check in `looks_failed` therefore serves the v1 adapter path only.
4. **Blocking.** Claude Code keys on the stdout JSON on any exit code (`decision:"block"` is deprecated for PreToolUse but still maps to `deny`) and treats a bare exit `1` as non-blocking (exit `2` is its own blocking code); a local control run confirmed the scripts' "exit 1 + `{"decision":"block"}`" convention does block once the settings are loaded. For PostToolUse, `decision:"block"` **only appends `reason` next to the tool result — Claude still sees the original output**. `canary_posttool.py` therefore also emits `updatedToolOutput` with the token redacted to `[CANARY_REDACTED]`, and sets the universal `continue: false` field — the documented control that actually halts the session — so a leak still terminates the run.

Net: after #6358 and #6357, both PreToolUse and PostToolUse halves of the contract are effective under Claude Code.

## Pinned runtime binaries in the sandbox image

`images/sandbox/Containerfile` pins every runtime binary and provider extension; `fullsend-code` extends that image, so both inherit the same pins. What is pinned, and what to re-check when a pin moves:

| Binary | Pin | Re-check on bump |
|--------|-----|------------------|
| Claude Code | `ARG CLAUDE_CODE_VERSION` (npm, Renovate-tracked). The OpenShell base image ships its **own** unpinned Claude Code at `/usr/local/bin/claude` (whatever `curl claude.ai/install.sh` fetched when the base was built), and `/usr/local/bin` precedes npm's `/usr/bin` on the sandbox `PATH` — so the Containerfile replaces that file with a symlink to the npm install and fails the build unless `claude --version` equals the pin (#6612; before that fix the base image's 2.1.156 shadowed every pin). `TestSandboxImageClaudeCodePinWins` guards the step | the [tool-name vocabulary](#tool-name-vocabulary-608); the hook contract caveats above; the alias table — on Vertex, `opus`/`sonnet`/`haiku` resolve from the running CLI's default table, which `ANTHROPIC_DEFAULT_{OPUS,SONNET,HAIKU}_MODEL` steers for the main model and for sub-agents (Agent-tool `model` argument and frontmatter alike); the fleet sets the sonnet pin in fullsend-ai/agents `env/gcp-vertex.env`. A harness or `agents:` entry that needs a specific generation can still name the id. Per-repo `models.aliases` remaps only the parent `--model` ([Claude Code](../runtimes/claude.md) already documents this), and sub-agents follow the env variable unless an `agents[].subagents` block makes persona models runner-resolved (`claude_personas.go`: personas written to `agents/<persona>.md` with the resolved `model:`, #9692); the inference gateway route's `apiKeyHelper` rules ([Claude Code § Inference gateway route](../runtimes/claude.md#inference-gateway-route)): which headers carry the helper value, when the cache is re-read (TTL, 401/403), that `""` in `--settings` overrides a project helper and project `env`, and that a 500 is not re-read |
| pi | `ARG PI_VERSION` (npm, `--ignore-scripts`, Renovate-tracked; `TestSandboxImagePinsAreRenovateTracked`) | `parsePiStream` fixtures (`internal/runtime/testdata/pi/regen.sh`); the extension compatibility notes in [pi runtime internals](#pi-runtime-internals-6464); `piGoogleVertexModels` in `pi_bootstrap.go`, which is the bundled `google-vertex` catalog verbatim and is what the `Agent` tool accepts as a Gemini id — diff `dist/providers/data/google-vertex.json` between the old and new pin, not the generated wrapper, and add any new id; a missed entry makes the `Agent` tool reject a model the running pi serves. `internal/runtime/testdata/pi/check-vertex-catalog.sh` runs exactly that diff against the pinned `PI_VERSION`; the `retry` keys `piSettingsJSON` writes (`core/settings-manager.ts`) and the provider backoff they drive (pi-ai `utils/provider-retry.ts`), see #7191; the edit-repair stopgap, whose removal check is the comment above `ARG PI_VERSION` |
| `pi-anthropic-vertex` | `ARG PI_ANTHROPIC_VERTEX_VERSION` + tarball SHA256, under `/usr/local/share/pi-extensions/anthropic-vertex` | the extension's own CI matrix (pinned `PI_VERSION` + latest pi); no compat file or SDK override to check |
| `pi-xai-vertex` | `ARG PI_XAI_VERTEX_VERSION` + tarball SHA256, under `/usr/local/share/pi-extensions/xai-vertex` | its `peerDependencies` floor (it mirrors no pi internals; declared only — `--omit=peer` never installs it); `piXaiVertexModels` in `pi_bootstrap.go`, the ids it registers and what the `Agent` tool accepts as a Grok id |
| `pi-inference-gateway` | `ARG PI_INFERENCE_GATEWAY_VERSION` + tarball SHA256, under `/usr/local/share/pi-extensions/inference-gateway` (no runtime dependencies, so no `npm ci`). Loaded when `run.go` registers a gateway run for a `gateway/` model (`PrepareGatewayRun`, which calls `SetPiGatewayRun`): the run then gets the `-e` load, the `INFERENCE_GATEWAY_*` clear, the `inference-gateway.json` guard (with the Agent extension's per-dispatch re-check of it) and `INFERENCE_GATEWAY_CONFIG_FILE` (v0.1.2 and later), which names the one config file the extension reads, so no other config-dir file or overlay is read | the extension's own CI matrix (pinned `PI_VERSION` + latest pi) |
| Codex | `ARG CODEX_VERSION` (npm, Renovate-tracked; `TestSandboxImagePinsAreRenovateTracked`). The OpenShell base image already installs `@openai/codex` under the same npm prefix (`/usr`, binary `/usr/bin/codex`) — 0.117.0 on the base pinned today — so the pinned install replaces it in place. `/usr/local/bin/codex` is then symlinked at the npm install and the build fails unless `codex --version` reports `codex-cli <pin>`: nothing shadows the pin there today, and the symlink plus assertion make sure nothing can start to, the way the base image's Claude Code did in #6612. `TestSandboxImageCodexPinWins` guards the step | the codex stream parser fixtures (#6920); the JSONL event and hook wire shapes the codex runtime depends on |
| OpenCode | `ARG OPENCODE_VERSION` + per-architecture SHA256 (Renovate-tracked). The checksum updater also updates the exact `@opencode-ai/plugin` package and lockfile pins and `openCodeHookRuntimeVersion`; independent SDK updates are disabled | the native hook probe in both image architectures; stream parser fixtures; tool aliases and plugin hook contracts in the [OpenCode runtime guide](../runtimes/opencode.md) |

For OpenCode upgrades, use `scripts/renovate/update-opencode-checksums.sh` to
update the binary checksums, SDK package and lockfile, and adapter version
together. A Containerfile-only
bump fails the SDK/binary version check during the image build. Keep the exact
bootstrap compatibility check, and run the native hook probe on both image
architectures before merging the upgrade.
The probe runs its adapter scenarios behind the startup barrier and its `load-failure` scenario checks the fail-closed path, which re-verifies that OpenCode still reads its config after plugin `config` hooks.

On any runtime bump, re-check how the new version reports output and reasoning
tokens against `OutputExcludesReasoning` in
`internal/runtime/token_semantics.go`. The `agent` span adds reasoning to
`gen_ai.usage.output_tokens` only for the runtimes that function names, so
a runtime that starts or stops counting reasoning inside output needs its
entry changed.

The run log's `Agent: <model> (vX.Y.Z)` line is the ground truth for which Claude Code version served a run; the Containerfile pin is a claim, the assertion at build time is what makes it true.

The image also creates each runtime's config directory when the binary refuses to start without one: `CODEX_HOME` (`sandbox.SandboxCodexConfig`) is created owned by the sandbox user and baked as an `ENV` default, so an ad-hoc `codex` invocation from Bash behaves like the runtime's own `EnvExports()`. `TestSandboxImageCodexDefaults` keeps the path in the image and the Go constant in step (the pi equivalent is `TestSandboxImagePiDefaults`).

### Vendored dependency checklist

Before adding or bumping a dependency that runs in the sandbox:

1. Verify the selected version authenticates noninteractively in a fresh sandbox. Exercise credential refresh too when the provider uses renewable credentials.
2. Independently download the exact release artifact and verify its SHA256 before recording the tag and digest pin.
3. Review the selected release's notes, lockfile and transitive dependencies, installation scripts and pruning, relevant security advisories, and any runtime compatibility changes. Run the applicable dependency audit.
4. Build the image and verify the dependency subtree and its containing directory are root-owned and unwritable to the sandbox user. The current pi extension subtrees are hardened with `chmod -R a+rX,a-w`; after the final extension install, the containing directory is hardened non-recursively with `chmod a+rX,a-w`. This produces mode `0555` for directories and executable files and `0444` for ordinary files. Preserve the effective root-owned, sandbox-user-unwritable boundary if the layout changes.
5. Inventory the dependency's and runtime's provider environment variables. After the agent-writable `.env` is sourced, scrub only values that can redirect an endpoint, select another credential, or shadow the intended provider; re-export runner-owned values, and default project or region values only when the runner has not set them.
6. Confirm the required egress hosts, methods, and connection-opening binary remain admitted by the sandbox policy.
7. Run the intended provider end to end from the built image, then run a regression for each co-installed provider or extension that shares its runtime.

Record every applicable item in the PR description as `verified`, `blocked`, or `not applicable`. A statement that this section exists is only a documentation tripwire; it does not replace the build and runtime evidence above.

## Egress binary identity per runtime

The inference profiles (`profiles/fullsend-vertex-ai.yaml` in this repo and in fullsend-ai/agents; `profiles/fullsend-openai.yaml`, which has no fleet copy — the runner imports the embedded scaffold) carry a `binaries:` list. OpenShell's OPA (`sandbox-policy.rego`, `binary_allowed`) matches each glob against the kernel-resolved `/proc/<pid>/exe` of the process that opens the connection **or of any of its ancestors**. That gives two kinds of runtime:

- **Wrapped by node** (pi): `**/node` admits it, so a pin bump cannot take it
  off the allowlist unless the wrapper disappears.
- **Exec'd directly** (Claude Code, OpenCode, Codex): `claude` on PATH is a
  symlink to the npm package's `bin/claude.exe`, OpenCode is the native
  `/usr/local/bin/opencode` binary, and Codex's npm launcher `bin/codex.js`
  replaces node with the native binary (`process.execve`). None has a wrapper
  ancestor, so only a glob on the real file name admits it. A renamed native
  binary breaks every run of that runtime on its first model call (Claude Code
  reports `API Error: Error code policy_denied`, 0 tokens), and the only
  explanation is the gateway's
  `NET:OPEN … DENIED … binary '…' not allowed in policy '_provider_<name>'`
  line (#6971).

`TestScaffoldProfilesAllowRuntimeBinaries` (`internal/cli/runtime_binaries_test.go`) fails for any selectable runtime without a mapping and pins the ones below.

| Runtime | Process that opens the connection | Profile glob(s) | Evidence |
|---------|-----------------------------------|-----------------|----------|
| Claude Code | `bin/claude.exe` in the npm package — 2.1.2xx's `install.cjs` places the native binary there ("Always write to bin/claude.exe"); the Containerfile installs it *with* scripts so that runs | `**/claude`, `**/claude.exe` | gateway deny log in #6971; `npm view @anthropic-ai/claude-code@<pin> bin` |
| pi | `node` (`bin = dist/bundle/cli.js`; no native network path in the package) | `**/node` | `images/sandbox/Containerfile`, `npm view @earendil-works/pi-coding-agent@<pin> bin` |
| Codex | `vendor/<triple>/bin/codex`, which the npm launcher `bin/codex.js` execs in place of node (`process.execve`); codex also spawns `codex-code-mode-host` (default-enabled in 0.152.1), covered by ancestor matching, not by name | `**/codex` (the process) | `npm pack --dry-run "@openai/codex@<pin>-linux-x64"`, `bin/codex.js` in `@openai/codex@<pin>` |
| OpenCode | `/usr/local/bin/opencode`, the per-architecture glibc release binary installed directly by the Containerfile | `**/opencode` | `images/sandbox/Containerfile`; `internal/cli/runtime_binaries_test.go` |

## Sandbox workspace layout

The sandbox has two key directories that map to Claude Code's config levels (plus a runner-owned config directory per additional runtime, e.g. `pi-config/` for pi, `codex-config/` for codex, and `opencode-config/` for OpenCode):

```
/sandbox/
├── pi-config/                       ← PI_CODING_AGENT_DIR (pi runtime; written by PiRuntime.Bootstrap)
│   ├── APPEND_SYSTEM.md                Agent definition body (appended to pi's default system prompt)
│   ├── settings.json                   defaultProjectTrust: never, defaultTools (all built-ins), quietStartup, retry (session 8 × 2/4/.../256 s, provider 6 / 60 s) / compaction on
│   ├── skills/<name>/SKILL.md          Harness skills (pi's native skill discovery)
│   ├── extensions/<name>/              Declared harness extensions (ADR 0094; loaded with -e, tree-hash preflight)
│   ├── hooks/*.py                      Security hook scripts (same files as claude-config/hooks/)
│   ├── fullsend-hooks.js               Hook adapter extension (loaded with -e; --no-extensions otherwise)
│   ├── fullsend-agent.js               Agent/Task sub-agent extension (loaded with -e when the tool is enabled)
│   ├── fullsend-edit-repair.js         Repairs malformed edit arguments (loaded with -e when the agent has edit; pi#8521/#8962 stopgap)
│   ├── fullsend-manifest.json          Agent tools/allowlist, HookPlan, agent block, pi version — read by Run and the extensions
│   ├── subagents/usage.jsonl           One line per sub-agent (model, usage, stop reason) — folded into metrics.json
│   └── sessions/                       PI_CODING_AGENT_SESSION_DIR (session JSONL → transcripts)
│       └── agent-<seq>/                One sub-agent's session (→ transcripts/<agent>-sub<seq>-…)
│
├── codex-config/                    ← CODEX_HOME (codex runtime)
│                                       Created by the sandbox image (codex will not start without it);
│                                       populated by CodexRuntime.Bootstrap (#6920, follow-up PR)
│   └── agents/<role>.toml              Native sub-agent roles (skill personas plus default and explore), written only
│                                       when the ADR 0126 gate holds; runner-held digests, checked by the spawn guard (#6970)
│
├── opencode-config/                 ← OPENCODE_CONFIG_DIR (OpenCode runtime)
│   ├── plugins/fullsend-hooks.ts       Native security hook adapter, uploaded and digest-verified by Bootstrap
│   └── hooks/*.py                      Selected shared security hook scripts, uploaded and digest-verified by Bootstrap
│
├── claude-config/                   ← CLAUDE_CONFIG_DIR (personal level)
│   ├── agents/
│   │   ├── <name>.md                   Agent definition (filename derived from the agent name)
│   │   └── <persona>.md                Skill personas with the runner-resolved model, written only
│   │                                   when agents[].subagents has a live entry (ADR 0104, #9692)
│   ├── skills/
│   │   ├── code-review/SKILL.md        Built-in skills (personal level — wins on collision)
│   │   ├── pr-review/SKILL.md
│   │   └── ...
│   ├── plugins/
│   │   └── ...                         Plugin state (simplified; see bootstrapPlugins())
│   ├── hooks/                          Security hook scripts (PreToolUse, PostToolUse)
│   └── hooks.json                      Hook wiring (loaded via --settings in buildRunCommand)
│
└── workspace/                       ← SandboxWorkspace
    ├── .env                            Environment variables (read as data before claude)
    ├── .env.d/                         Additional env files (host_files expand)
    ├── .fullsend/                      Runner-owned, outside the repo checkout (host_files cannot target it)
    │   ├── output-schema.json          Output schema for the agent result
    │   └── personas.json               Persona manifest (FULLSEND_PERSONAS_FILE); written every run (#6158)
    ├── .dummy/skills/<name>/           Harness skills (dummy runtime only; staged trees, as on the other runtimes)
    │
    │   claude is resolved on the trusted PATH before .env (the first one
    │   the agent cannot write, binaryPin) and launched by that path
    │   (FULLSEND_CLAUDE_BIN), like codex, pi and opencode; a
    │   #!/usr/bin/env node CLI runs through a node pinned the same way
    │   (codex's npm launcher and pi). .env puts workspace/bin
    │   last on PATH and restores the runner's PATH in front after .env.d
    │   (what claude and pi run under; codex restores its pre-.env PATH;
    │   the Claude Code and codex hooks run under the trusted PATH);
    │   host_files may only target /sandbox/ or /tmp/ and not the runner's
    │   paths (harness.ValidateHostFileDest).
    │
    └── <repo-name>/                 ← Claude Code's working directory (cd target)
        ├── CLAUDE.md                   Project instructions (repo's own or injected bridge)
        ├── AGENTS.md                   Project rules (repo's own or org default injected)
        ├── .claude/skills/             Repo skills (project level — shadowed on collision)
        │   └── custom-lint/SKILL.md
        └── src/...                     Target repo source code
```

### Staged skill trees and the persona manifest

Runtimes upload the directories `BootstrapInput.SkillDirs()` returns and
must not assume those are the harness's source paths. For a `skills:` entry
with per-file overrides, `fullsend run` copies the resolved skill to
`<runDir>/skills/<index>/<sandbox-name>` (where `<runDir>` is
`<output-dir>/<sandbox-name>`) right after harness resolution, applies the
overrides there, and passes that copy in `SkillDirs()`. The pi child routing
checks (`OpenAIChildren`, `VertexChildren`, `GatewayChildren`) read the same
staged directories. Entries without overrides keep their resolved path. The fetch
cache and the `.fullsend` directory are never written. Upload rules, naming
and collision checks are unchanged (`uploadHarnessSkills`, shared by the
dummy runtime through `uploadHarnessSkillsWith`), so a runtime needs no
override-specific code.

Every run writes `<runDir>/personas.json`, one entry per persona that
`runtime.DiscoverPersonas` (the pi and codex discovery) registers from the
staged skills, and uploads it to
`/sandbox/workspace/.fullsend/personas.json`. The runner exports
`FULLSEND_PERSONAS_FILE`:

| Where | Value | Set by |
|-------|-------|--------|
| Pre-script, post-script and validation script environment | Absolute host path of `<runDir>/personas.json` | The runner, after `runner_env`/`env.runner`, so those cannot replace it |
| Sandbox `/sandbox/workspace/.env` | `/sandbox/workspace/.fullsend/personas.json` | The runner; reserved, so an `env.sandbox` entry with this name is dropped |

The post-run output scan skips `<runDir>/skills/` and
`<runDir>/personas.json`, which are runner input. The manifest schema,
origins and warnings are documented in
[Configuring with Skills § The persona list file](../guides/user/customizing-with-skills.md#the-persona-list-file).

### Post-run scan failures

If the host output scan cannot read, sanitize, or rewrite a file, it tries to
replace the file with a removal marker or delete it. It continues scanning the
remaining files, then fails the run with the collected errors. The printed log
counts scan failures at every verbosity. At `quiet`, the completion comment also
uses counts, and the log omits individual redaction warnings (ADR 0163). The
underlying error and telemetry retain the paths and causes; the final CLI
error does not print them.

When a contained scan failure is the run's only failure, a passed validation
loop can still run the post-script for the validated iteration without requiring
a JSON result file. Without a loop, the runner requires a surviving result file
that parses as a JSON object. In both cases, a removal marker or a scan failure
on a runner-known result path still blocks posting. A post-script that reads a
custom result path must check that its own input survived sanitization. When the
post-script completes successfully after a scan-only
failure, the root span records `fullsend.post_script.completed_after_scan_failure=true`.
The run still exits non-zero and its root span keeps error status. The attribute
reports script completion, not confirmation that the script published to a forge.

The host scan rejects files over 256 MiB before format detection. If it cannot
replace or delete an oversized file, it skips the post-script even when the
result is intact. [Artifact preparation](../guides/user/run-artifacts-and-private-data.md)
independently rejects oversized regular files at level `all` and clears staging
on copy failure.

## Agent rule layering

When `fullsend run` executes an agent, Claude Code loads instructions from
multiple sources. These compose — they occupy different layers, not competing
slots:

```
┌────────────────────────────────────────────────────────┐
│  Layer 1: Agent Definition (system prompt)             │
│  Source: /sandbox/claude-config/agents/<name>.md       │
│  Loaded via: --agent flag                              │
│  Controls: role, task, tools, disallowedTools, model,  │
│            built-in skills list                        │
│  Authority: highest — repo cannot modify               │
├────────────────────────────────────────────────────────┤
│  Layer 2: Project Instructions (advisory)              │
│  Source: /sandbox/workspace/<repo>/CLAUDE.md           │
│         /sandbox/workspace/<repo>/AGENTS.md            │
│  Loaded via: Claude Code auto-loads from working dir   │
│  Controls: conventions, architecture, domain context   │
│  Authority: advisory — cannot override layer 1         │
├────────────────────────────────────────────────────────┤
│  Layer 3: Skills                                       │
│  Personal: /sandbox/claude-config/skills/ (fullsend)   │
│  Project:  <repo>/.claude/skills/ (repo)               │
│  Precedence: personal > project (name collision →      │
│              fullsend wins, repo shadowed with warning)│
│  Repo skills extend the agent; use config-driven       │
│  agent registration for org-level skill overrides      │
└────────────────────────────────────────────────────────┘
```

### AGENTS.md injection logic

`run.go` step 8a (`hasAgentsMD()` / `injectClaudeMDPointer()`):

1. If target repo has no AGENTS.md → inject the fallback `AGENTS.md` from the
   configured fullsend content directory, add to `.git/info/exclude`
2. If the runtime implements `ContextBridger` (Claude Code does), target
   repo has AGENTS.md but no CLAUDE.md → inject bridge CLAUDE.md pointing to
   AGENTS.md, add to `.git/info/exclude`
3. If target repo has both → use as-is

### Context file security scanning

`run.go` steps 8c and 9b:

Repo context files (CLAUDE.md, AGENTS.md, SKILL.md) are scanned in two
defense-in-depth passes before the agent starts:

1. **Host-side (Path A, step 8c):** `scanRepoContextFiles()` runs the
   `InputPipeline` (unicode normalizer, context injection scanner) on the
   host before files enter the sandbox.
2. **Sandbox-side (Path B, step 9b):** `buildScanContextCommand()` runs
   `fullsend scan context` inside the sandbox after all files are assembled.

Critical findings block the run in `fail_mode: closed`.

## Dummy runtime operations

The `dummy` runtime executes a YAML script of operations inside the real sandbox (behaviour tests only). Besides `write_fixture` and `fail`, behaviour tests can use:

| Op | Args | Purpose |
|----|------|---------|
| `assert_env` | `VAR_NAME` | Assert env var is set and non-empty in the sandbox, with the harness environment from `.env` loaded as an agent launch loads it |
| `assert_file` | `path` | Assert file exists and is readable under the workspace |
| `assert_json` | `path,json_path` | Assert JSON file exists and dot-path field is present and non-null (uses `jq`) |
| `assert_jq` | `path,jq_filter` | Assert the jq filter (everything after the first comma) yields neither `false` nor `null` for the JSON file, via `jq -e`; filters that read the environment or other inputs are refused. Escape `\|` inside a Gherkin table cell |

## Dummy-playback runtime

The `dummy-playback` runtime replays canned agent results from an ordered
playlist without LLM inference (behaviour tests only). The architectural
decision is recorded in [ADR 0116](../ADRs/0116-dummy-playback-runtime.md).
It reads
`.fullsend/results/playlist.yaml`, serves the current entry's `result.json`
to the sandbox output directory, copies companion files, and advances the
playlist position.

### Playlist format

```yaml
current: 1          # 1-indexed position; the runtime serves results[current-1]
results:
  - triage/round-1  # directory name under .fullsend/results/
  - code/round-1
  - review/round-1
```

Each entry names a subdirectory of `.fullsend/results/`. The subdirectory must
contain a `result.json` (the agent result to replay). Any other files are
treated as companion files:

- Files under a `repo/` subdirectory are placed relative to the target repo
  checkout inside the sandbox, simulating code changes the agent would have
  made.
- All other files are placed relative to the sandbox workspace root.

### Review results

For a review result, the runtime fills in `head_sha`, `pr_number` and `repo`
from the run's environment. A later review round must also answer the prior
review's open findings, but their ids are minted at random when the prior
review is posted, so a fixture cannot name them. Instead it uses the
placeholder id `f_PRIOR`:

```json
"dispositions": [
  {"id": "f_PRIOR", "status": "resolved_by_change", "rationale": "…", "evidence": "…"}
]
```

The runtime copies each placeholder entry once per open id in the prior
review projection (`PRIOR_REVIEW_FILE`). With no projection or no open ids,
as on a first review, it drops the placeholder entries. Dispositions with a
real id are kept as they are.

### Playback comment tracking

When a `.fullsend/playback-comment-url` file exists, the runtime reads the
current playlist position from a forge comment through `RunParams.ForgeClient`
instead of the local `playlist.yaml` — per the forge-abstraction rule, it
never shells out to `gh`/`glab` itself. After serving a result, it updates
the comment through the same client. The file format is `<cli>\n<api-path>`
(e.g. `gh\n/repos/owner/repo/issues/comments/123` or
`glab\n/projects/owner%2Frepo/merge_requests/7/notes/99`). Legacy
single-line files default to `gh`.

The API path is parsed into structured fields rather than replayed as a CLI
argument: only the two known REST path shapes are accepted, and the owner
and repository fields are restricted to the identifier charset GitHub/GitLab
themselves allow. For GitLab, the noteable type (`issues` or
`merge_requests`) and IID are also preserved and used to address the note
directly through `forge.GitLabExtensions`, rather than through
`GetIssueComment`/`UpdateIssueComment`'s bounded ID-only scan — a scan
driven by the resolved client's own fixed noteable type, which cannot find
a note whose actual parent differs from that type (e.g. an issue tracking
reference during MR CI).

### Security

- Path traversal: entry names are validated to stay within the results
  directory.
- Request-target validation: the `playback-comment-url` API path must match
  one of the two known REST path shapes exactly, and the owner/repository
  fields may not contain URL delimiters, encoded separators, or control
  characters — a looser pattern could redirect the request to a different
  path or smuggle query data once interpolated back into a request path.
  The GitHub client's comment-fetching and comment-updating methods also
  percent-escape owner and repo as a second layer of defense.
- Context propagation: forge API calls use `context.WithTimeout` to prevent
  indefinite blocking.

## pi runtime internals (#6464)

User-facing pi behaviour is in [Pi](../runtimes/pi.md). This section keeps the
verification provenance: what was checked against pi's source, on which version, and what must be
re-checked on a `PI_VERSION` or extension bump.

One iteration, end to end — the amber decision is what makes "hooks enabled" enforceable, since pi would otherwise load and run a rewritten `-e` extension undetected:

```mermaid
flowchart TB
  B["Bootstrap (once per run)\nagent .md → APPEND_SYSTEM.md + --tools\nhook scripts + manifest + adapter\npi --version preflight"]
  G{"shell guard, before .env (command -p):\nadapter present and SHA-256 = embedded copy?\nAgent extension SHA-256 = embedded copy?\nmanifest present and SHA-256 = the one Bootstrap wrote?"}
  X["exit 97 (adapter)\nexit 94 (Agent extension)\nexit 95 (manifest)\npi never starts unhooked\n(Run refuses earlier, exit -1,\nif the manifest has no hook plan)"]
  E["read .env as data\nunset ANTHROPIC_*\npin GOOGLE_CLOUD_PROJECT\nre-check manifest SHA-256"]
  P["pi --print --mode json --no-approve\n--no-extensions [-e vertex, on Vertex] -e hooks [-e agent]\n--tools ... --model ... #lt;/dev/null"]
  C["child pi per Agent call\nprompt on stdin · own session dir\nSIGTERM then SIGKILL\nusage.jsonl folded into metrics"]
  S["parsePiStream\nexactly one ResultEvent\nexit 0 + stream error ⇒ run fails"]
  A["artifacts\noutput.jsonl · transcripts/ (incl. sub#lt;seq#gt;)\nmetrics.json (runtime: pi, per_model_usage)"]
  B --> G
  G -- no --> X
  G -- yes --> E --> P --> S --> A
  P -. "Agent/Task tool" .-> C
  C -. "final message" .-> P
  classDef guard fill:#fbf0d6,stroke:#d98e04,color:#1b2230;
  classDef bad fill:#f8e1de,stroke:#c0392b,color:#1b2230;
  classDef opt fill:#e3e9fb,stroke:#2d5be3,color:#1b2230;
  class G guard;
  class X bad;
  class B,P,S,C opt;
```

### Posture

- **No permission system at all** — pi's stated posture is "run in a container". The OpenShell sandbox + L7 egress policy + credential placeholders (ADR 0017/0025) are the boundary, with the fullsend extension adapter as defense-in-depth (same posture as accepted for OpenCode in #1260 / ADR 0090).
- **No built-in MCP** — out of scope; fleet uses none.
- **No `--max-turns`/`--timeout`** — the runner's exec timeout covers it; pi's `bash` tool has no default command timeout either (`core/tools/bash.ts`), so a runaway command is bounded only by the iteration timeout, as with Claude Code.
- **Reads AGENTS.md natively** — no CLAUDE.md bridge needed (does not implement `ContextBridger`).
- **Tool names are lowercase** (`bash`, `read`, `write`, `edit`) — the hook adapter translates to the contract's Claude-name vocabulary (#608).
- **Fast release cadence** (~weekly minors; 0.84.0 changed the `message_update` wire shape) — pin exact versions; `parsePiStream` fixtures are hand-authored to `packages/coding-agent/docs/json.md` (and `core/agent-session.ts` for the session-level events) for the pinned version; `internal/runtime/testdata/pi/regen.sh` re-records `basic_run.ndjson` from a live run.

### Runs unattended

Parity with `claude -p --dangerously-skip-permissions`, verified against pi v0.84.2 source and empirically on the then-pinned 0.84.2 build (not re-run against the current pin):

- pi has no tool-approval layer at all (nothing in `core/tools/*` or `core/bash-executor.ts` prompts).
- In `--print` mode extensions get a no-op UI context, so `ctx.ui.confirm/select/input/editor` resolve immediately (`modes/print-mode.ts`, `core/extensions/runner.ts`).
- `--no-approve` sets the project-trust override, so the trust-gated project resources — `.pi/{settings.json,extensions,skills,prompts,themes,SYSTEM.md,APPEND_SYSTEM.md}` and `.agents/skills` (`core/trust-manager.ts`); `AGENTS.md` itself is still read as context — are ignored without a dialog (`cli/args.ts`, `main.ts`). `defaultProjectTrust: never` in the global settings covers the no-flag case (verified on the pinned build: a planted `.pi/extensions/evil.js` in the repo does not load under `--no-approve` and does under `--approve`).
- First-run setup, theme selection, telemetry consent and the version check are interactive-only code paths (`PI_TELEMETRY=0`, `PI_SKIP_VERSION_CHECK=1`/`PI_OFFLINE=1` set anyway).
- A missing credential raises `No API key found` and exits 1 — no `/login` prompt (`core/agent-session.ts`, `modes/print-mode.ts`); retries and compaction are on (see `settings.json` below).
- **The one blocker found:** print mode reads a non-TTY stdin to EOF before the first prompt, even with a positional message (`main.ts` `readPipedStdin`), so an exec that keeps stdin open with no writer hangs pi — `Run` therefore appends `</dev/null` to the `pi` invocation; an idle upstream pipe then exits immediately (verified: open pipe without the redirect → killed by timeout; with it → proceeds). The same behaviour is what the `Agent` extension *relies* on for its children: it writes the prompt to stdin and closes it, because argv cannot carry a prompt that starts with `-`, `--` or `@`, or one past the kernel's argv limit (see [Pi sub-agents](#pi-sub-agents-the-agent-tool-contract)).

### Process and exit codes

- **Hardening levers in use**
  - `Run` executes `pi --print --mode json --no-approve --no-extensions --no-prompt-templates --no-themes --session-dir /sandbox/pi-config/sessions [-e /usr/local/share/pi-extensions/anthropic-vertex | -e /usr/local/share/pi-extensions/xai-vertex] [-e /sandbox/pi-config/fullsend-hooks.js] [-e /sandbox/pi-config/fullsend-agent.js] [-e /sandbox/pi-config/fullsend-edit-repair.js] [-e <declared-extension> ...] [-e /sandbox/pi-config/fullsend-tools.js] [--tools ...] --model <provider/id> --thinking <effort|high> '<RunParams.Prompt, default "Run the agent task">' </dev/null [2>>/sandbox/workspace/pi-debug.log]`.
  - When `tools:` is declared, `Run` loads `fullsend-tools.js` after the declared extensions and verifies its SHA-256 before and after loading `.env`. The second check follows `unset -f test [ command sha256sum cut`; a missing or changed selector exits 99 before inference. The selector also exits 99 when it cannot enforce the declared selection.
  - `settings.json` sets `defaultProjectTrust: never` (repo-owned `.pi/` never loaded) and `defaultTools: [read, bash, edit, write, grep, find, ls]` — pi alone activates only the first four; `--tools`, when emitted, replaces the set. The `grep` and `find` tools shell out to `rg` and `fd` (pi's `utils/tools-manager.ts`), which the sandbox image ships because `PI_OFFLINE=1` and the egress policy both stop pi's own GitHub-release download.
  - `settings.json` also raises pi's retry above its defaults (#7191). pi retries at two layers; the settings set both:
    - **Provider layer** — `retry.provider.maxRetries: 6`, `maxRetryDelayMs: 60000`. Retries a single HTTP request on 408/409/429/5xx and honours `Retry-After` (0.5 to 8 s backoff without it). pi leaves this layer off unless `maxRetries` is set, and it is the only layer that reads `Retry-After`. A `Retry-After` above 60 s fails that request at once.
    - **Session layer** — `retry.maxRetries: 8`, `baseDelayMs: 2000`. Re-sends the turn after the provider layer gives up, sleeping 2, 4, 8 … 256 s. pi's defaults (3 retries, provider layer off) let a burst of five 429s end a run in 14 s.
    - **Budget** — without `Retry-After` the worst case is about 12 min of sleep (9 × 23.5 s provider + 510 s session). With `Retry-After` under 60 s on every request, only the iteration timeout bounds it. The same `settings.json` serves every harness and sub-agent, so a 10-minute harness can spend most of its budget in backoff under sustained throttling.
    - **Known cost** — pi's settings guide recommends leaving provider retries at 0 unless they are needed. The provider layer retries on HTTP status alone, so a usage-limit error the session layer would fail fast on (pi-ai `utils/retry.js`, `NON_RETRYABLE_PROVIDER_LIMIT_ERROR_PATTERN`) first costs up to six provider retries.
    - **Sources** — pi `core/settings-manager.ts`, `core/agent-session.ts` (`_prepareRetry`), pi-ai `utils/provider-retry.ts`. Re-check on a `PI_VERSION` bump.
  - `PI_OFFLINE=1`/`PI_TELEMETRY=0`/`PI_SKIP_VERSION_CHECK=1`/`JITI_FS_CACHE=false` come from `EnvExports`. Context files (`AGENTS.md`) and skills stay on — they are the harness's own inputs.
  - The loader environment (`JITI_FS_CACHE`, the `JITI_*`/`NODE_*` `unset` after `.env`) is pinned for the same reason the extension tree is hashed — see [Pi extensions](#pi-extensions-adr-0094).
  - `PI_CODING_AGENT_DIR/extensions/` is arbitrary TypeScript loaded at startup and the config dir is not a permission boundary, which is why only the explicit `-e` paths load (at most one vendored provider extension plus the hook adapter).
  - Right after `.env` is sourced, `Run` re-exports `EnvExports()` (`PI_CODING_AGENT_DIR`, the session dir, the offline switches) so a rewritten `.env` cannot relocate pi's config directory.
  - For the built-in `openai` provider (`openai/<id>`, [ADR 0092](../ADRs/0092-openai-wif-credential-delivery.md)) no extension loads and no `--api-key` is passed; `Run` instead seeds `auth.json` under `PI_CODING_AGENT_DIR` with the placeholder the sandbox environment carries for `OPENAI_API_KEY` (`PiOpenAIAuthSeed`, before `.env` is sourced), because pi re-reads that file on every revision change and resolves the key per request. The runner re-runs the same seed through `sandbox exec` after each credential refresh, which is what lets a running iteration follow a refresh on OpenShell 0.0.115, where a revision-scoped placeholder stays pinned to its generation and the unrevisioned alias is refused (`--api-key` would outrank the file and pin the iteration).
  - `Run` unsets `OPENAI_BASE_URL`/`AZURE_OPENAI_API_KEY`/`OPENAI_API_KEY`/`NODE_OPTIONS`/`NODE_PATH` after `.env`, and fails the iteration with exit 91 (`piCredentialSeedFailedExit`) when the environment holds anything but a gateway placeholder at seed time (before `.env`).
  - A config-dir integrity guard exits 98 when `models.json` exists or `auth.json` is anything but pi's own `{}` or exactly the seeded placeholder entry — `models.json` is the only way to move the provider's base URL, a redirect to another allowed REST host is the placeholder-leak path ADR 0025 describes, and pi itself writes an empty `auth.json` on every start so only its content counts. The guard runs before the agent-writable `.env` is sourced and again after it behind `unset -f test command grep tr sed printf`, whether or not hooks are enabled.
  - When the agent's `tools:` allow sub-agents, `-e /sandbox/pi-config/fullsend-agent.js` is appended after the hook adapter and two more pre-`.env` guards join the block: the Agent extension must be byte-identical to the embedded copy (exit 94, its own code so `Run` names that extension rather than the hook adapter), and `fullsend-manifest.json` must be byte-identical to the one `Bootstrap` wrote (exit 95, re-checked after `.env` behind `unset -f test [ command sha256sum cut` — `[` is in that list because the guard uses it, and the sandbox's `sh` is dash, which accepts `unset -f [`). The digest is then exported as `FULLSEND_PI_MANIFEST_SHA256` so `fullsend-hooks.js` can re-verify the manifest whenever it loads, including inside a sub-agent started later in the iteration — see [Pi sub-agents](#pi-sub-agents-the-agent-tool-contract). Children are launched by that extension, not by `Run`: same flag set, prompt on stdin, own session dir, no `Agent` tool of their own.
  - When the agent's tools include `edit` (no `tools:` frontmatter, or a list naming `Edit`), `-e /sandbox/pi-config/fullsend-edit-repair.js` is appended after the Agent extension, before the declared extensions, with its own pre-`.env` guard (exit 93). It re-registers pi's own edit tool (`createEditToolDefinition`) with `prepareArguments` wrapped by `parseJsonWithRepair`, because pi rejects a stringified `edits` holding raw control characters, and an array of stringified items (earendil-works/pi#8521, #8962; 46 redone calls in one run, #7231). `tool_call` carries the prepared, validated arguments, so the hook adapter's PreToolUse scripts see the edits that are applied. An explicit `--tools` list, including `--tools ''`, filters extension tools for parents and children. The parent's `edit` gate avoids loading edit-repair when the selection excludes `edit`. Children always get an explicit `--tools` list. They get edit-repair from the manifest's `editRepairExtension` only when their selection names `edit`, avoiding an unused extension and an unnecessary edit registration rather than relying on this gate to filter tools. It is a stopgap; the removal check is the comment above `ARG PI_VERSION`.
- **`--mode json` exits 0 on model error** — only text mode maps `stopReason: error|aborted` to exit 1. `parsePiStream` is the intended detector (assistant `stopReason` on `message_end.message` / last `agent_end.messages` entry) for the runner's exit-0-override (#2786/#5361). `Run` tees the stream to `output.jsonl`, `ParseTranscriptFile` reads it, and `Run` itself returns 1 on a stream-reported error, so the override and the runtime agree.
- **Exit code** — `Run` returns 1 when pi exited 0 but the stream's single `ResultEvent` reports an error (model error, incomplete stream), so the runner's exit-0 override and this agree; `ParseTranscriptFile` gives the same verdict from the tee'd `output.jsonl`.
- **Model fallback chain** (#7026, #8426) — when the requested model is an alias (`opus`, `sonnet`, `haiku`, `fable` or a `models.aliases` entry) and has a chain — `FULLSEND_FALLBACK_MODELS` when set, else the alias's built-in chain (`ImplicitFallbackModels` in `model_defaults.go`: `opus`/`sonnet`/`haiku` on their default, not retargeted) — `Run` builds an ordered, deduplicated chain via `piFallbackChain` (primary model + each fallback, all translated to `provider/id` specs). On a Vertex 404 ("Publisher model not found") or 403 ("data sharing not enabled") — detected by `isVertexModelUnavailable` — `Run` retries with the next model in the chain. All other errors (auth, quota, network, security guard) are terminal, and so is an attempt where the model already produced output. A fallback that resolves to a different pi provider than the primary is dropped with a warning, because provider credentials are set up from the primary model alone. While a later model could still replace an attempt, `attemptGate` (`model_defaults.go`, shared with Claude Code) holds back its events, and the abandoned attempt's session files are removed, so a run that succeeds on a fallback shows no error from the attempt before it. The whole chain shares one timeout. A pinned explicit id (`claude-opus-4-6`) or a `provider/id` spec (`anthropic-vertex/claude-opus-4-6`) returns `false` from `isPiAliasedModel` and produces a single-element chain — no fallback is attempted, and the model-not-served error propagates as a hard failure. `metrics.Model` is updated to reflect the model that actually answered, and `metrics.FallbackFrom` lists the models abandoned before it, with `not_served` at the same index of `metrics.FallbackReasons` (`RunMetrics.recordFallback` keeps the two aligned). Every fallback prints one warning, `modelFallbackWarning`. `fullsend-agent.js` runs the same retry per child (`childFallbacks`, `childModelNotServed`) from the manifest's `modelFallbacks`, `subagentDefaultFallbacks` and per-persona `fallbacks`, which `Bootstrap` fills only for a model configured as an alias with a built-in chain. `ClaudeRuntime.Run` has the same loop (`modelFallbackLoop`, `claudeShouldFallBack`). Claude Code (2.1.296) does not pass the Vertex 404 text through; it reports an error result with no output naming the model, `The model <id> is not available on your vertex deployment` for an id in its own model list or `There's an issue with the selected model (<id>)` for any other, and `claudeSelectedModelUnavailable` matches either when `<id>` is the attempt's model. The 403 data-sharing text does reach the result and is matched by `isVertexModelUnavailable`. The built-in chain is never passed as `--fallback-model`, so the runner retries itself and deletes the abandoned attempt's `<session_id>.jsonl` transcript once a retry starts. An explicit `FULLSEND_FALLBACK_MODELS` list is passed as `--fallback-model`, and Claude Code may then switch in-session; its `system/model_fallback` event (`original_model`, `fallback_model`, `trigger`) becomes a `ModelFallbackEvent`, which `recordClaudeMetrics` turns into `metrics.Model` and a `FallbackFrom` entry with the reason `claude_code:<trigger>`.

### Agent definition translation

The Claude-style agent `.md` is parsed by `Bootstrap`:

| Agent `.md` | pi | Note |
|---|---|---|
| body | `APPEND_SYSTEM.md` | pi's default prompt and tool guidance are kept; `SYSTEM.md` would replace them — a deliberate difference from Claude Code, whose `--agent` makes the body *the* system prompt. The lifecycle run should confirm the fleet prompts tolerate pi's preamble, otherwise switch to `--system-prompt` |
| frontmatter `tools:` | `--tools` + an advisory Bash allowlist | pi enforces this strictly; Claude Code ≥ 2.1.119 enforces it unreliably |
| `model:` | fallback for the harness `model:` | |
| `description` | header line | |

`metrics.json`/`InitEvent` carry the provider-stripped model id (`claude-opus-4-6`), as for Claude Code; the serving endpoint is `gen_ai.system` / `gen_ai.provider.name`'s job (`PiRuntime.ProviderFor`, the same prefix `translatePiModel` produces). A Claude id on Vertex is `anthropic-vertex`, not `anthropic` and not `pi`. For a provider whose ids are publisher-qualified this keeps that segment (`xai/grok-4.6`), since it is the wire id. Everything `Run` and the hook extension need is in `fullsend-manifest.json` because `Bootstrap` and `Run` are separate calls with no shared process state.

### Hook adapter contract

`Bootstrap` installs `security.HookFiles` under `/sandbox/pi-config/hooks/`, writes the `HookPlan` into `fullsend-manifest.json` and loads the embedded `fullsend-hooks.js` extension with `-e` under `--no-extensions` (per pi v0.84.2 `docs/extensions.md`).

`fullsend-hooks.js` sends the scripts `{tool_name, tool_input, tool_result, tool_response}` (plus `cwd`, pi's process working directory — the checkout — so the redact stage's checkout-scoped bare-JWT skip applies under pi too) with Claude tool names (`bash→Bash`, `read→Read`, `write→Write`, `edit→Edit`, `grep→Grep`, `find→Glob`, `ls→LS`; `path` mirrored to `file_path`) and reads back either the v1 `tool_result` or the v2 `hookSpecificOutput.updatedToolOutput` (#6357), so the same extension works before and after the PostToolUse chain lands.

- PreToolUse groups run in `HookPlan` order and stop at the first block; a script that cannot be spawned blocks; PostToolUse blocks withhold the result and mark it `isError`.
- Each script runs as `<pinned python3> -E -s -B <script>`. The interpreter is the absolute `python3` that `envDataLoad` pinned before reading the agent-writable `.env`. The launch exports it after the load as `FULLSEND_PI_HOOK_PYTHON`, a name the loader drops from `.env` (#8577). A bare `python3` would be resolved through the `PATH` that `.env` leaves behind, so a stub there that exits 0 would make every hook read as allowed. The script runs with `PATH` set to `FULLSEND_PI_HOOK_PATH`: the launch `PATH` recorded before `.env` was read, without any directory the agent user owns or can write, so tools a hook script starts by name (such as `tirith` and `gitleaks`) resolve there and not on the `PATH` `.env` leaves behind. When either variable is missing, empty or not absolute, the adapter blocks the call without spawning anything. Sub-agents inherit the variables through the environment the Agent extension hands them.
- An unreadable manifest, or one without a hook plan, blocks every tool call.
- A missing `-e` path already fails closed in pi itself (exit 1), but a rewritten copy would still load and run, so `Run` checks — before sourcing the agent-writable `.env`, with `command -p sha256sum` / `command -p cut` so nothing in the shell environment can stand in for them — that the adapter exists and matches the embedded copy's SHA-256 and that the manifest exists, failing closed with its own distinguishable exit code (exit 97) otherwise; it refuses to start at all (exit -1) when security is enabled but the manifest carries no hook plan; and it decides whether to load the adapter from the runner's security signal rather than the manifest.
- The manifest and the hook scripts themselves stay agent-writable between iterations. Claude Code shares only part of this residue: since #8259 its launch verifies `claude-config/hooks.json` and the scripts before every run, and `hooks.json` names an absolute interpreter and a pinned `PATH` (see [Sandbox hook contract](#sandbox-hook-contract)).
- The pi-format entries of the harness's `plugins:` list ([ADR 0094](../ADRs/0094-pi-extensions-are-harness-resources.md)) get the same treatment — uploaded at `Bootstrap`, re-hashed and preflighted before every iteration, appended with `-e` after the adapter so the sandbox hooks see every call first ([Pi extensions](#pi-extensions-adr-0094)). The adapter itself grants them nothing: it logs a tool name that is neither a pi built-in nor a Claude-vocabulary name once at first use when the manifest lists extensions, and that is all. No hook is skipped for an extension tool, and an org running the optional `tool_allowlist_pretool.py` lists extension tool names in `FULLSEND_TOOL_ALLOWLIST` the way `mcp__*` names already are.
- Edit inputs keep pi's `edits[]` shape, with `path` mirrored to `file_path` and the first `oldText`/`newText` pair mirrored to `old_string`/`new_string`; no shipped script reads the latter.
- pi fires `tool_result` for failed calls too, so — unlike Claude Code's `PostToolUse` — errored tool output is sanitized as well.
- The `tool_call`/`tool_result` event shapes the adapter relies on (`toolName`, `input`, `content`, `isError`; `{block, reason}` and `{content, isError}` replies) are verified against pi v0.84.2 `src/extensions/types.ts`/`runner.ts`; the lifecycle run is the live confirmation.

### Pi extensions (ADR 0094)

The pi-format entries of the harness's `plugins:` list
([ADR 0094](../ADRs/0094-pi-extensions-are-harness-resources.md)). The walkthrough a harness author
follows is [Pi § Plugins (pi extensions)](../runtimes/pi.md#plugins-pi-extensions); this section
keeps the rules' *reasons* and the provenance behind them (verified against pi 0.84.4 unless noted).
At the pinned 0.85.0 the loader modules cited below — `core/pi-manifest.js` and
`core/package-manager.js` — are byte-identical; `core/extensions/loader.js` and the bundled
`cli.js` did change, but the `createJiti` call and the `isBundledNode` expression this section
relies on are unchanged (`isBundledNode` merely moved to `config.js`).

**Which entries are pi's is decided per directory.** `internal/pluginformat` is the leaf package
both `internal/harness` and `internal/runtime` read: `Detect` (local directory) and `DetectTree`
(fetched tree) return `KindClaude` for a `plugin.json` bundle and `KindPi` for a directory pi's
loader resolves. `plugin.json` is checked first and settles it — a Claude plugin that bundles a Node
MCP server ships a `package.json` whose `main` resolves, which would otherwise satisfy pi's rule as
well. Everything below is the `KindPi` half of that verdict.

**Validation mirrors pi's own loader.** `internal/pluginformat/pi.go` re-implements
`-e <dir>` resolution so a harness never ships a directory pi would refuse — or, worse, accept and
load nothing from. pi's rule is not the obvious one:

- A `package.json` carrying a **`pi` object** decides the verdict alone: `readPiManifest` returns
  non-null and pi loads only what `pi.extensions` names, never `index.*` and never `main`. So
  `{"pi": {}}`, `{"pi": {"skills": [...]}}` and a `pi.extensions` whose entries all fail to resolve
  load *nothing*, silently, with pi exiting 0 — the run simply has no extension and no message says
  so. Validation refuses all three shapes, which is the only place that failure can be made loud.
- Without a `pi` object, an `extensions/`, `prompts/`, `skills/` or `themes/` entry switches pi to
  *package* layout: it collects those resource directories and stops treating `index.js` as an entry
  point. pi probes the name with `existsSync`, so a plain **file** called `skills` has the same
  effect (verified on 0.84.4 — `index.js` stopped loading). Only then do `main` and
  `index.js`/`index.ts`/`index.mjs`/`index.cjs` apply.
- There is deliberately no discovery branch beyond that: a bare top-level `tools.js`, or an
  `index.js` one directory down, is not an entry point — pi exits 1 with
  `Failed to load extension ... Cannot find module`. A directory reached *through* a `pi.extensions`
  entry resolves more loosely (`extensionAutoEntries`): its own entry points, else any top-level
  `.js`/`.ts` file, else an immediate subdirectory that itself resolves — and on that path only
  `index.ts`/`index.js` count, not `.mjs`/`.cjs`. The two rules are different code paths in pi and
  must not be collapsed.
- **Containment.** pi resolves `pi.extensions` and `main` against the package root with **no**
  containment check, so `../evil.js` would load code the sandbox preflight never hashes (verified on
  0.84.4). Every listed entry is checked, not just the first that exists, and the check repeats one
  level down: a `pi.extensions` entry naming a subdirectory sends pi to *that* `package.json`, whose
  own entries are resolved against it with the same absence of a check. That nested problem is
  returned to the caller rather than swallowed as "does not load".
- **BOM.** `readPiManifest` strips a UTF-8 byte-order mark before parsing and `encoding/json` does
  not, so validation strips it too — otherwise an editor that wrote one would hide the `pi` object
  and send the verdict down the `index.js` branch pi never takes.
- **Globs.** pi's `hasGlobPattern` is `s.includes("*") || s.includes("?")`, so a bracket-only entry
  such as `[ab].js` is a literal file name to pi, not a pattern, and is treated literally here. Real
  globs go through Node's `globSync`, which expands braces and crosses separators on `**` — neither
  of which `path.Match` can express — so a pattern containing `**` or `{}` is accepted unevaluated
  rather than guessed at. A wrong refusal would block a harness pi would have loaded; the accepting
  direction is harmless, because the tree hash still covers whatever ends up loading.
- **`!` entries** are pi's *disable* form: they remove an entry other patterns brought in and can
  never contribute one. A `pi.extensions` made only of `!` patterns is refused; `["*.js",
  "!main.js"]` is accepted because `*.js` matches, even though pi would then disable the only match.
  Mirroring pi exactly matters more here than second-guessing it.
- **Tree admissibility** (`ExtensionEntryProblem`) is one definition shared by validation, the tree
  hash and the injection scan: regular files and directories only, and no name containing a newline,
  carriage return or backslash. GNU `sha256sum` escapes all three and prefixes the line with `\`,
  which the Go side does not mirror, so the host and sandbox implementations could not agree on such
  a name. Symlinks are refused because pi *follows* them when resolving an entry point while the
  sandbox-side `find . ! -type f ! -type d` probe prints nothing — a symlink left in the verdict
  would be a way to swap an extension's code without moving its hash. Forge-fetched trees cannot
  carry symlinks anyway, so nothing legitimate is lost; the extension *root* may still be one, since
  cache paths are named symlinks into the content-addressed store and callers `EvalSymlinks` before
  walking. The whole tree is walked — `node_modules` and dotted directories included — so a planted
  symlink is named at validation rather than failing anonymously at Bootstrap; only the entry-point
  *listing* skips those directories, which cannot hold an entry point pi would resolve.
- **Source and naming.** `npm:`/`git:`/`ssh:` sources and `..` segments are rejected: pi would
  install `npm:`/`git:` sources from the network at startup, which the sandbox cannot do. A URL
  entry follows the `skills:` rule — a forge `/tree/` directory pinned with `#sha256=` — and is
  format-checked after `resolve.Resolve` has fetched it, so it is held to exactly the same rules as
  a local path. Names are limited to `a-z A-Z 0-9 _ -`; duplicate basenames are refused because
  `sandbox.UploadDir` replaces its destination wholesale and one entry would silently drop the
  other; and `pluginformat.PiReservedExtensionNames` (`fullsend-hooks`, `fullsend-agent`,
  `fullsend-edit-repair`, `anthropic-vertex`, `xai-vertex`) is refused for a pi-format entry
  because an upload under one of those would shadow runner-owned code.
- **`env` and `pi:` are code-family options.** They are valid on an entry a runtime loads as code;
  on a Claude plugin they would be silently dropped, so `ValidateFilesExist` refuses them there
  rather than accepting configuration that does nothing.
- **Scan limits.** Extensions take the same injection scan as `skills:`/`plugins:`/`scripts:`, over
  every text file including `node_modules`. Files over 1 MiB are noted on stderr and skipped, and a
  tree over 20 000 files is refused in either `fail_mode` — scanning a vendored dependency graph is
  the cost that would make the gate unusable, not a finding. Treat scan output as a prompt to look:
  the heuristics run over third-party JavaScript and prose, so minified bundles and README examples
  produce false positives.

Validation runs wherever the harness is loaded. The syntax checks (path shape, duplicates, `env`
key syntax, `pi.args`) are in `Harness.Validate`, which touches no disk; the format verdict and the
checks that depend on it are in `ValidateFilesExist`, which runs after URL entries have been
fetched to local paths — `fullsend run`'s "File validation failed" step. `fullsend lock` and base
composition apply the same rule to a fetched tree through `pluginformat.DetectTree`.

**Upload and the tree-hash preflight.** `Bootstrap` uploads each directory to
`/sandbox/pi-config/extensions/<name>/` — a runner-owned path pi does not auto-discover — and
records name, sandbox path, tree hash, `pi.args` and `env` in `fullsend-manifest.json` (whose
`extensions` field keeps its name: it is pi's own vocabulary, not the harness key's). `Run` re-hashes
the *host* directory (`piExtensionTreeHash`, one definition implemented in Go and as a POSIX
`find | LC_ALL=C sort | sha256sum` pipeline, equivalence-tested under `sh` and `dash`) and emits a
preflight in the same pre-`.env` block as the hook-adapter guard, exiting 96 when a sandbox copy is
missing or differs. The expected hash is never read back from the manifest: the manifest lives in
the agent-writable config dir, so a value read from it could be rewritten together with the
extension between iterations. The hash covers regular files **and** the directory set, because pi
reacts to directory *names* — an added empty `skills/` would silently turn the extension into a
package pi loads nothing from. Declared extensions are appended with `-e` after the provider
extension and the adapter, so `tool_call` handlers still reach the sandbox hooks first: pi runs them
in `-e` order and the first `block` wins.

**The loader environment is pinned too, because a hash over the source only binds what the loader
reads.**

- `JITI_FS_CACHE=false` comes from `EnvExports`. It is jiti's option, not pi's: pi imports every
  `-e` module through jiti and passes no `fsCache`, so jiti resolves it from `JITI_FS_CACHE`, then
  `JITI_CACHE`, then `true`, and writes transpiled bodies next to the module that created the jiti
  instance (`<pi>/dist/bundle/chunks/node_modules/.cache/jiti` in the published package) or, when
  that directory does not exist, to `$TMPDIR/jiti` — the image ships no such directory, so it is
  `/tmp/jiti`, agent-writable and persistent across iterations. jiti accepts a cache entry on a
  ` /* v9-<hash of the source> */` trailer alone, so a body rewritten with that trailer intact
  executes while the source file is untouched: a path around **both** the extension tree-hash
  preflight and the hook adapter's SHA-256 check, neither of which can see it. Disabling the cache
  makes jiti ignore a planted entry and create no cache directory at all
  (`internal/runtime/testdata/pi/jiti-cache-check.sh` reproduces both halves against the pinned
  `PI_VERSION`; re-run it on a bump).
- The cache is one lever of several the environment carries into the loader, so right after
  the `.env` load (`envDataLoad`) — on **every** provider path, not just `openai` — `Run` emits a bare `unset` of
  `NODE_OPTIONS`, `NODE_PATH` and the whole `JITI_*` family except `JITI_FS_CACHE`, which
  `EnvExports` then pins (`piLoaderEnvNames` in `pi_run.go`). `JITI_ALIAS` is the reason: pi's
  bundled `cli.js` reaches `createJiti` on its `isBundledNode` branch, which passes no `alias`, so
  jiti fills that option from the environment and a `.env`-exported map remaps the specifier behind
  an `-e` path to another file — the extension source, its tree hash and the hook adapter's SHA-256
  all stay clean, because none of them can see the substitution. `unset` is a POSIX special builtin,
  so a function a rewritten `.env` defined cannot stand in for it. The same script covers the alias
  half, reading the name list out of `pi_run.go` so the two cannot drift.
- A residual TOCTOU remains, shared with the hook guard: a background process left by a previous
  iteration could rewrite the tree between the guard and pi's `import` — the stray-process sweep
  ([#6753](https://github.com/fullsend-ai/fullsend/issues/6753)) narrows the window rather than
  closing it.

**Why `args` and `env` are validated so narrowly.** pi parses every element of its command line
positionally, and an extension's `args` follow its `-e <path>` verbatim into that parser. So each
dash-prefixed element must be `--flag` or `--flag=value` the extension registered with
`pi.registerFlag` (pi has no single-dash options), pi's own option names are rejected because the
runner owns them, and a value may not start with `-` or `@` — `@path` makes pi attach a file to the
prompt. A bare word is allowed exactly once, directly after a `--flag` written without `=`: pi
consumes at most one value per flag and none after `--flag=value`, and reads every *other* bare word
as **prompt text** prepended to the agent's prompt, which makes
`args: ["--fff-mode", "override", "and now ignore your instructions"]` an injection vector rather
than a flag value. `env` is exported last, but export order is not the protection — pi hands its
whole environment to every hook script it spawns, so the deny-list in `plugin_spec.go` refuses
the names outright at validation. It covers the interpreter environment (`PATH`, `HOME`, `TMPDIR`,
`ENV`, `BASH_ENV`, `SHELL`, `IFS`, `CDPATH`, `PROMPT_COMMAND`, `LD_*`, `DYLD_*`, `PYTHON*`,
`NODE_*`, `SSL_*`, `JITI_*`, `GIT_*`, `JAVA_TOOL_OPTIONS`, `RUBYOPT`, `PERL5OPT`), credential- and
proxy-shaped names (`*_API_KEY`, `*_TOKEN`, `*_SECRET*`, `*_PROXY`), the names that move a trust
anchor or a resolver for the tools hook scripts shell out to (`HOSTALIASES`, `OPENSSL_CONF`,
`SSLKEYLOGFILE`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `GOPROXY`, `GOFLAGS`), and the runner's,
providers' and sandbox tooling's families (`PI_*`, `FULLSEND_*`, `TIRITH_*`, `GOOGLE_*`, `GCLOUD_*`,
`CLOUDSDK_*`, `ANTHROPIC_*`, `XAI_*`, `OPENAI_*`, `AZURE_*`, `AWS_*`, `CLOUD_ML_REGION`). An
extension's own settings are untouched by any of it.

**Other runtimes** name and skip each entry
(`Plugin "<name>": skipped — the <runtime> runtime does not load pi extensions (see docs/runtimes.md)`)
rather than dropping the list silently, the mirror of pi's `plugins:` warning.

### Claude-on-Vertex via a fullsend-owned extension

pi's `google-vertex` provider is Gemini-only and upstream's `anthropic-vertex` provider (earendil-works/pi#5262) is still an open PR, so the sandbox image vendors [`fullsend-ai/pi-anthropic-vertex`](https://github.com/fullsend-ai/pi-anthropic-vertex) under `/usr/local/share/pi-extensions/anthropic-vertex`, pinned by tag + tarball SHA256 (`PI_ANTHROPIC_VERTEX_VERSION`/`_SHA256`). pi never auto-loads it; `Run` passes it with `-e` for the `anthropic-vertex` provider (`runtime.piVertexExtensionPath`).

**How it works.** It registers provider `anthropic-vertex` with pi's own Claude catalog and pi's own Anthropic transport. A `fetch` wrapper rewrites each request the way the Vertex SDK does: the model id moves into the URL path, `anthropic_version` goes into the body, and the Google token becomes an `authorization: Bearer` header. No `@anthropic-ai/*` dependency, no mirrored pi internals. It replaced twoGiants/pi-anthropic-vertex in #7019, which copied pi's `streamSimple` helpers, pinned the Anthropic SDK underneath a cast, and hard-failed `claude-opus-5` from pi 0.84.3.

**Project, region, and credentials:**

| | Resolution | Note |
|---|---|---|
| Project | `GOOGLE_CLOUD_PROJECT`, then `GCLOUD_PROJECT`, then `ANTHROPIC_VERTEX_PROJECT_ID`, then `GOOGLE_CLOUD_PROJECT_ID` | `Run` pins `GOOGLE_CLOUD_PROJECT` to `ANTHROPIC_VERTEX_PROJECT_ID` when that is set, so pi cannot diverge from Claude Code |
| Region | `CLOUD_ML_REGION`, then `GOOGLE_CLOUD_LOCATION`, default `us-east5` | Interpolated into the endpoint host (`{region}-aiplatform.googleapis.com`, or the `global`/`us`/`eu` hosts) |
| Auth | `google-auth-library` reading `GOOGLE_APPLICATION_CREDENTIALS` | In CI: the WIF `external_account` config the runner delivers via `host_files` (ADR 0025), whose OIDC token file the runner refreshes about every 4 minutes, retrying transient endpoint failures — the same path Claude Code uses, under the same `*.googleapis.com` egress allowlist |

**Credential hygiene — keep the unset.** The extension reads no `ANTHROPIC_*` variable except `ANTHROPIC_VERTEX_PROJECT_ID`, but pi's built-in `anthropic` provider runs in the same process and resolves `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_OAUTH_TOKEN` or `ANTHROPIC_API_KEY` from the environment. So `Run` (and `childEnv` in `fullsend-agent.js` for sub-agents) unsets `ANTHROPIC_API_KEY`/`ANTHROPIC_AUTH_TOKEN`/`ANTHROPIC_OAUTH_TOKEN`/`ANTHROPIC_BASE_URL`/`ANTHROPIC_VERTEX_BASE_URL` for the `anthropic-vertex` provider and keeps them for a direct `anthropic` provider.

**On a `PI_VERSION` or extension bump.** The extension's own CI matrix runs its suite against fullsend's pinned `PI_VERSION` and the latest pi, so a green tag is the compatibility check — there is no `sync/compat.json` and no SDK override. Order: move the matrix's older entry to the new pin, then bump here. Two things the matrix cannot see: a compat key a new pi adds reaches Vertex only if the extension's `VERTEX_COMPAT_KEYS` allowlist names it (in v0.1.0 an undecided key is dropped silently; from v0.1.1 the extension's own build fails on it), and Vertex may reject a request shape a new pi introduces — smoke an adaptive and a non-adaptive model on a bump and override in `PI_CODING_AGENT_DIR/models.json` rather than patching the extension.

Replace with the upstream provider once #5262 ships in a pinned release.

### Grok-on-Vertex via a fullsend-owned extension

pi's built-in `xai` provider targets xAI's native API (`api.x.ai`, needs `XAI_API_KEY`) and `google-vertex` is Gemini-only, so neither reaches Grok on Vertex, which speaks the OpenAI-completions protocol. The sandbox image vendors [`fullsend-ai/pi-xai-vertex`](https://github.com/fullsend-ai/pi-xai-vertex) (MIT) under `/usr/local/share/pi-extensions/xai-vertex`, pinned by tag + tarball SHA256 (`PI_XAI_VERTEX_VERSION`/`_SHA256`, Renovate-tracked like the Anthropic one) and registering provider `xai-vertex` with model `xai/grok-4.6`.

- **No mirrored internals.** Like the Anthropic extension it registers a public pi API (`openAICompletionsApi()`) and lets pi do streaming, tools and usage — so there is no `sync/compat.json` drift to re-check on a `PI_VERSION` bump; confirm its `peerDependencies` floor instead (declared only — it installs with `--omit=peer` too, so nothing enforces it at build time).
- **Auth** is ambient ADC through `google-auth-library` reading `GOOGLE_APPLICATION_CREDENTIALS`, the same WIF `external_account` path as Claude-on-Vertex and under the same `*.googleapis.com` egress allowlist, so no new credential plumbing.
- **Endpoint** is fixed to the **global** location (`/locations/global/endpoints/openapi`) because Vertex serves this model only there — regional endpoints answer `FAILED_PRECONDITION` — so `CLOUD_ML_REGION`/`GOOGLE_CLOUD_LOCATION` are deliberately ignored for this provider.
- **`Run`** passes it with `-e` (`runtime.piXaiVertexExtensionPath`), unsets `XAI_API_KEY` after sourcing `.env` so pi's built-in `xai` provider cannot shadow it, and defaults `XAI_VERTEX_PROJECT_ID` to `ANTHROPIC_VERTEX_PROJECT_ID` (then `GOOGLE_CLOUD_PROJECT`) **only when the runner has not set it**, so the fleet's Vertex project is the default without becoming a ceiling. Each Vertex provider resolves its own project variable, so one pi process can serve Grok, Claude and Gemini from different GCP projects; overriding an explicit value would collapse that and leave no way to point Grok at a project where it is actually enabled in Model Garden (the call then fails 403 `PERMISSION_DENIED`, and the extension does not warn because it did have a project — just the wrong one).
- **Model spec.** pi sends `Model.id` on the wire verbatim and Vertex wants the publisher-qualified name, so the id keeps its slash and the canonical spec is the three-segment `xai-vertex/xai/grok-4.6`. `translatePiModel` normalises the short `xai/...` form and a bare id under `FULLSEND_PI_PROVIDER=xai-vertex` to that form, case-insensitively — matching the gate, which compares the prefix `piModelProvider` folded to lower case — because a spec that escapes normalisation reaches pi's built-in `xai` provider with `XAI_API_KEY` still set. A harness (or an `agents:` entry's `model:`) can name the three-segment spec directly, or select this provider with a bare `model:` plus `FULLSEND_PI_PROVIDER`.

### Binary present but unhooked

The pinned `pi` CLI and the vendored Vertex extensions ship in every sandbox image (so Bootstrap/Run work targets a reviewed version), so an agent on another runtime can invoke `pi -e /usr/local/share/pi-extensions/anthropic-vertex` ad hoc from Bash with none of that runtime's tool hooks — and in a Claude-on-Vertex sandbox the ADC credentials and project id it needs are already in the environment, so that is a working nested agent, not an inert binary. This is the same class of exposure as any interpreter the agent can run (`python`, `node`, `curl` with the same ADC token): the sandbox tool hooks are defense-in-depth and only see the top-level tool call (ADR 0090); the boundary remains the OpenShell sandbox, its L7 egress allowlist and the credential placeholders, which a nested `pi` cannot escape either. The image bakes `PI_OFFLINE=1`/`PI_TELEMETRY=0` and the runner-owned config paths as defaults; treat the `N/A — stub` matrix cells as "not wired", not "cannot run".

### Not yet exercised

`runtime: pi` is selectable, but no fleet lifecycle run on Vertex has been recorded yet:

- The Vertex model ids and pi's own first-party `compat` flags (the extension re-points pi's catalog rather than copying flags onto it) have not been exercised against Vertex on a fleet run — smoke an adaptive and a non-adaptive model first; override with `--model`/`FULLSEND_MODEL` if an id is rejected.
- Parser fixtures are hand-authored to the v0.84.2 wire docs — re-record with `internal/runtime/testdata/pi/regen.sh` once a run exists; `extension_error` events are not mapped.
- The behaviour scenario `features/runtime/pi.feature` (a real haiku run on Vertex of a minimal tool-using agent, asserting `metrics.json` `runtime: pi`, a `toolCall` in the pi session transcript and token usage) is gated on `BEHAVIOUR_CAPABILITIES=runtime-pi` until `fullsend-sandbox:latest` carries `PI_VERSION`; `features/triage/triage.feature` asserts the runtime selected from the repo config on every run.
- Pilot on a disposable test repository with `triage`/`prioritize` before `code`/`fix` ([ADR 0044](../ADRs/0044-deprecate-per-org-installation-mode.md): per-repo is the only supported installation model). `review`/`retro` now run their real sub-agent roster through the runner-owned `Agent` tool (see [pi: Pi sub-agents](#pi-sub-agents-the-agent-tool-contract)), but that roster has been exercised locally, not on a fleet lifecycle run — watch the wall clock on the first one, and note that children default to `--thinking medium` for that reason. pi has no sub-agent tool or `agents/*.md` concept in core — fullsend supplies one as an extension; the bundled example extension (`examples/extensions/subagent/`) spawns children without the hook adapter, Vertex provider, `--no-approve` or a session dir, which is why fullsend ships its own.

### Pi sub-agents: the Agent tool contract

`Bootstrap` writes an `agent` block into `fullsend-manifest.json` and uploads the embedded
`fullsend-agent.js`, which registers Claude Code's `Agent` tool (and its legacy alias `Task`) so the
fleet's sub-agent skills dispatch unchanged. The block is written — and `Run` loads the extension
with `-e`, after the hook adapter — when the agent definition has no `tools:` frontmatter or lists
`Agent`/`Task`; otherwise the older "no sub-agent tool" runtime note is appended instead.

Direct-exposure MCP tools can be selected through agent and persona frontmatter.
The mapper expands bare `mcp__<server>` selectors to `mcp__<server>__*`,
preserving exact tool names and existing patterns. Selectors must match names
registered by the declared extension; fullsend does not normalize hyphens or
apply pi's built-in MCP naming rules under `--no-extensions`. Validation permits
only ASCII letters, digits, underscores, hyphens and `*` in a nonempty suffix
after `mcp__`, rejecting commas and whitespace before CLI rendering. The reverse
hook map translates `list_mcp_resources` and `list_mcp_resource_templates` to
`ListMcpResourcesTool`, and `read_mcp_resource` to `ReadMcpResourceTool`, so
Claude-named hook groups and the tool allowlist see the same resource vocabulary
as under Claude Code.
Nested calls to `codemode`/`deferred` tools require a separately reachable
executor. `--no-extensions` disables pi's built-in MCP, codemode, and search
extensions; `codemode` and `tool_search` are not accepted by the explicit tool
mapper. The nested-execution fixtures test pi's API, not that configuration path.
The offline direct-MCP regression starts with real frontmatter and Bootstrap,
then runs the rendered parent selection and generated child selection in real pi.

Go embeds `pi_extension/mcp-resource-tools.json` and copies its resource names
into the digest-covered manifest as `agent.mcpResourceTools`. The child dispatcher
uses that loaded snapshot, not a mutable sidecar file. Changing the manifest
resource names after load refuses the next dispatch.

Child launch keeps registration permissions separate from activation. The
registration allowlist retains the callable union. The dispatcher loads
`-e /sandbox/pi-config/fullsend-tools.js --fullsend-selected-tools` with the
resolved callable and active lists. The selector checks the runner-exported
manifest digest and restores the active subset at `session_start`,
`before_agent_start`, `agent_start`, and `turn_start`. An unregistered non-MCP
selection, invalid payload, or activation mismatch exits 99 before inference.
MCP tools may register late. Inactive codemode and deferred tools retain their
nested-call permissions without becoming directly available to the model.
The resource list is embedded in the
binary and copied into the digest-covered manifest, not uploaded as a sidecar.
The pinned-pi parity test reads the complete upstream resource category, so
additions fail the test.

| Manifest field | Meaning |
|---|---|
| `enabled` | The tool is registered. `Run` also gates the `-e` and the integrity guard on it |
| `piBin` | The `pi` binary the `Bootstrap` probe found (`command -v pi`); `pi` when it found nothing. Children do not start through it: the launch exports the `pi` and `node` it pinned before `.env` as `FULLSEND_PI_CHILD_BIN` and `FULLSEND_PI_CHILD_NODE`, and the extension starts children with those |
| `sessionsDir` | Parent's session dir; child `<seq>` gets `--session-dir <sessionsDir>/agent-<seq>` |
| `extensions` | The `-e` list every child gets, in order: the vendored provider extensions actually present in the image (`test -d` at `Bootstrap`) then the hook adapter when security is on. `childArgs` adds the strict selector from `toolSelector` separately |
| `mcpResourceTools` | Required list of MCP resource names copied from the embedded shared data into the digest-covered manifest. The dispatcher uses the loaded snapshot rather than a mutable sidecar. Missing or malformed data rejects dispatch before launch |
| `declaredExtensions` | Host-vetted harness pi plugins: name, sandbox path, tree SHA-256, arguments and environment metadata. Children append these paths and arguments with `-e`, inheriting the parent's extension environment. The dispatcher asynchronously re-hashes every tree before each launch and fallback retry; changed, missing or non-regular content refuses dispatch. No metadata-only cache is used |
| `extensionDigests` | SHA-256 (hex) of runner-written files checked before child dispatch. Includes the dispatcher (`fullsend-agent.js`) and strict selector (`fullsend-tools.js`), plus the hook adapter and edit-repair extension when used, with the same bytes their launch guards check. Re-hashed before every dispatch; a mismatch refuses the dispatch naming the file. The vendored provider extensions are absent on purpose: root-owned and read-only in the image, outside anything the agent can write. Present for every enabled Agent manifest, including runs with hooks off and no `edit` tool |
| `gatewayConfigDigest` | SHA-256 (hex) of the `inference-gateway.json` the runner rendered, the same digest `piGatewayConfigGuard` checks at launch. Present only when a gateway run is registered for the sandbox (`SetPiGatewayRun`); absent otherwise, and then nothing below applies. The Agent extension reads that file once, when it loads (just after the launch guard), and refuses every gateway dispatch unless it is a regular file (not a symlink) with this digest. It keeps those bytes and gives each child its own copy in a new `mkdtemp` directory (file mode 0400), named by `INFERENCE_GATEWAY_CONFIG_FILE` and removed when the child exits, so a child never reads the agent-writable file and a file swapped there after load cannot reach it. Parent and children run as one sandbox user, so the copy is not a permission boundary against a concurrent writer with that uid; it removes the shared, predictable path between verification and the child's read. Before every dispatch the extension also still refuses when `inference-gateway.json` no longer has this digest or an `inference-gateway.local.json` entry exists, which signals an agent writing there (#8280) |
| `editRepairExtension` | The edit-repair extension's path, when the children's tool set has `edit`. Kept out of `extensions` because it registers the edit tool: the Agent extension adds it only for a child whose `--tools` names `edit`, and empty child selections use `--tools ''` to filter extension tools too |
| `models` | `default` (the agent's model, translated) plus the Claude aliases on the Anthropic Vertex provider. The extension resolves a call's `model` through this table and **rejects** anything it cannot serve |
| `providerModels` | Per provider a run can serve with no `models` entry, the model ids it can serve: `google-vertex` verbatim from the catalog the pinned pi bundles (`@earendil-works/pi-ai` `dist/providers/data/google-vertex.json`), and `xai-vertex` from the ids the vendored extension registers (`xai/grok-4.6`, the publisher-qualified wire form). `openai` is present only when the run-scoped OpenAI provider is attached, listing the ids that configured children resolve to (`subagents.<persona>`, `subagents.default`, a persona's frontmatter `model:`; `runtime.OpenAIChildren`), and its presence is what lets a non-openai parent dispatch to `openai` and turns on the OpenAI launch safeguards for the children (#7981). `gateway` is present only when a gateway run is registered, listing the ids of the rendered `inference-gateway.json`; it admits the `gateway` provider under any parent, since the extension's `-e` directory (`inference-gateway`) does not name the provider id (#8280). A `provider/id` call is accepted only when the full spec is in `models`, is the parent's own spec, or is listed here — a provider prefix alone is not enough, or an invented id would reach the API. A Grok spec is normalized to `xai-vertex/xai/<id>` first, exactly as `normalizeXaiVertexModel` does for the parent, and then goes through this same set |
| `thinking` | Children's `--thinking`; `FULLSEND_PI_SUBAGENT_THINKING` (validated) else `medium` |
| `toolSelector` | Child extension path for the strict selector. The dispatcher loads it with the resolved child permissions before inference |
| `strictTools` | Top-level manifest flag for explicit agent tool selection. The selector requires the runner-held manifest digest and enforces the selection at activation and on tool calls |
| `nativeTools` | Top-level list of exact extension tool names. Each selected name must resolve to one visible registration supplied by a vetted harness extension |
| `tools` / `toolMode` / `exploreTools` | Parent selection and launch mode (`default` or `explicit`). Each launch and fallback retry queries `pi.getActiveTools()` and `pi.getAllTools()` for active names plus registered `codemode`/`deferred` tools: pi permits nested calls to the latter even when inactive. Inactive direct tools (including `defaultActive: false` direct tools) and other inactive registrations are not added. Default mode retains that callable set; explicit lists restrict names/patterns further. No built-in classification list is needed. Patterns are resolved against concrete callable names, then intersected with the persona's selection or Explore's read-only built-ins, always excluding `Agent`/`Task`. Missing `toolMode` retains explicit-list selection only; it does not guarantee compatibility with older manifests. Missing or malformed `mcpResourceTools` returns a structured `rejected` result before acquiring a child slot. An empty child selection becomes `--tools ''`, filtering both built-in and extension tools. For explicit nonempty parent and child selections without `mcp__` entries, `--exclude-tools` denies `mcp__*` plus each unselected resource tool (`list_mcp_resources`, `list_mcp_resource_templates`, `read_mcp_resource`), preserving selected resource names/patterns. The Go tool mapper translates Claude's `ListMcpResourcesTool` to both list resource tools and `ReadMcpResourceTool` to `read_mcp_resource`. It also accepts the three pi-native resource names and scoped `list_mcp_*`/`read_mcp_*` patterns in parent and persona configuration; those spellings are pi-only. Pi can retain inactive registrations for codemode/deferred calls. The strict selector blocks calls outside the selected names and MCP selectors. Parents without `tools:` keep default behavior. Parents whose translated tools are empty use `--tools ''`; both parent and child selections exclude unselected extension tools |
| `personas` | Per-persona model/tools table, keyed by persona name. Present when `sub-agents/*.md` files were discovered under skill roots. The extension dispatches a `subagent_type` that names a persona using its resolved model and tool set; an unknown non-empty type is rejected when personas are registered. Model resolution: repo `subagents.<persona>` > frontmatter `model:` > `subagents.default` > the parent's live model. An entry carries **no** `model` for that last case, so the extension inherits the parent the same way an anonymous child does — writing the agent definition's model here instead would split the two apart whenever config or a flag overrode the parent. A persona's `tools` are intersected with the parent's at dispatch; a present-but-empty array means no tools, and Bootstrap refuses such a persona rather than letting it fall back to the parent's set. Each spec is canonicalised and checked against the trusted set before it enters the manifest, so a persona never widens the set that admits it (#7031) |
| `subagentDefault` | The canonicalised `agents[].subagents.default` spec, carried separately from `personas` because it applies to children that name **no** persona — `retro` dispatches nothing else. It fills an empty `model` argument and outranks the parent's live model; an explicit argument still wins. A registered persona never reads it: its own frontmatter model comes first (#7031) |
| `skippedPersonas` | Persona files that did not register, by name, with the reason. A dispatch naming one is rejected with that reason rather than run as an anonymous child (#7031) |
| `maxConcurrent`, `timeoutSeconds` | Semaphore and per-child deadline (4, 900 s) |
| `usageFile` | Where the extension appends one line per child; `Run` folds it into `RunMetrics` and `ExtractTranscripts` downloads it. A persona dispatch's line carries `persona`; aggregation stays keyed by model (#7031) |

- Children run the strict selector without registering Agent.
  `FULLSEND_SUBAGENT_DEPTH=1` prevents Agent registration if the dispatcher
  extension is loaded. A child selector requires the Bootstrap digest even
  when the parent runs in default tool mode.
- The selector uses exit 99 for integrity and selection failures. The shell
  guard reports `fullsend: pi tool selector missing or modified; refusing to run`.
  Selector startup logs the specific `[fullsend-tools]` error, and Run reports
  `pi strict tool selection failed or selector changed; refusing inference` for
  a strict parent launch.
- The extension's code is SHA-256-checked against the embedded copy in the same pre-`.env` guard
  block as the hook adapter, under its own exit 94 so `Run` can name the artifact that actually
  failed, and **the manifest it reads is checked the same way**
  (exit 95, both before and after `.env` — `.env` is agent-writable and could rewrite it between
  the two, the same reason `piOpenAIConfigGuard` runs twice). Those are launch checks, so the
  manifest is re-verified twice more during the iteration: by the Agent extension against the
  bytes it loaded, immediately before each dispatch, and by `fullsend-hooks.js` against
  `FULLSEND_PI_MANIFEST_SHA256` whenever it loads — which in a sub-agent is long after the
  launch guard ran. Both are security controls: the
  manifest names the binary children run, their `-e` list, their tool allowlists and where their
  usage is recorded, and the config dir is agent-writable between iterations — so an unchecked
  manifest would let an agent with `Write` but no `Bash` (which cannot start `pi` itself) launch
  children of its own choosing.
- **The hook adapter gets the same per-dispatch treatment**, through `agent.extensionDigests`.
  The launch guard checks it once; a parent with `write` can replace it mid-iteration, and a
  rewritten adapter simply drops its own `FULLSEND_PI_MANIFEST_SHA256` check, so verifying only
  the manifest would leave the adapter unprotected and every later child unhooked. `Bootstrap`
  therefore records digests for the dispatcher and strict selector, along with
  the hook adapter and edit-repair extension when used. This includes files outside `agent.extensions`. The
  dispatcher re-hashes them alongside the manifest before every dispatch,
  inside the slot the dispatch holds, and refuses changed files. The map is
  part of the manifest, so the manifest digest covers it. The vendored provider
  extensions under `/usr/local/share/pi-extensions` need no digest — the image
  installs them root-owned and read-only outside the config dir.
- **Declared-extension checks detect drift, not concurrent tampering.** Async tree verification
  avoids synchronous filesystem traversal on the parent's event loop, but the child subsequently
  reopens the verified paths. A same-user background writer can race that load, as with the
  [hook and extension launch guards](#pi-extensions-adr-0094). Closing this TOCTOU requires a
  stronger filesystem isolation boundary, not just another hash or an owner-writable copy.
- **`Bootstrap` and `Run` share a process for manifest verification.** Bootstrap
  records the digest in `piManifestHashes` by sandbox name. Run requires that
  entry when the parent declares tools or the Agent manifest configures a child
  selector. Other runs may bootstrap in a separate process, in which case Run
  omits the manifest guard and `FULLSEND_PI_MANIFEST_SHA256` export.
- The hook adapter's `*` PreToolUse groups therefore see `Agent` calls, and the manifest's
  `hooks.toolNames` carries `Agent`/`Task` verbatim (they are already Claude vocabulary). Claude
  Code runs the same hooks on its own `Agent` tool.
- The prompt is delivered on the child's **stdin**, never as a positional argument. Unterminated,
  pi's argv parser reads a leading `-` as an unknown option (a startup error), a leading `--` as an
  unknown flag that swallows the next word and a leading `@` as a file argument. pi *does* honour a
  `--` end-of-options terminator (`dist/cli/args.js`), but that is not a way out: after it an
  `@`-prefixed positional is still taken as a file argument, and argv is capped by the kernel
  either way (`spawn E2BIG` past ~128 KiB), which a context package exceeds. In `--print` mode pi
  reads a non-TTY stdin to EOF and uses it as the initial message (`dist/main.js`
  `readPipedStdin`, `dist/cli/initial-message.js` `buildInitialMessage`, 0.84.4).
- Children get `--append-system-prompt` with a short sub-agent role note. They share the parent's
  `PI_CODING_AGENT_DIR`, and pi only discovers `APPEND_SYSTEM.md` there when no
  `--append-system-prompt` was passed (`dist/core/resource-loader.js`), so without the flag every
  child would inherit the parent's orchestrator persona — including its "make several `Agent` calls
  in one message" dispatch note, for a tool it does not have.
- Children are spawned with the parent's process group (**not** `detached`), so a killed parent
  cannot leave them spending tokens. A child that times out, is aborted, or is caught by
  `session_shutdown` gets **`SIGTERM` first**, escalated to `SIGKILL` after a 3 s grace. `SIGTERM`
  is what makes the child clean up after itself: pi's own bash tool spawns commands `detached` in
  their own process groups and reaps them from its `SIGTERM` handler before exiting 143
  (`dist/modes/print-mode.js` → `killTrackedDetachedChildren`). Signalling the child's process group
  with `SIGKILL` instead would leave those grandchildren running.
- The child's environment is rebuilt per resolved provider with the same rules `buildPiRunCommand`
  applies to the parent (`ANTHROPIC_*` cleared and `GOOGLE_CLOUD_PROJECT` pinned for
  `anthropic-vertex`; `XAI_API_KEY` cleared and `XAI_VERTEX_PROJECT_ID` pinned for `xai-vertex`).
  The shell hygiene only ever matched the *parent's* provider, so without this a Claude child under
  a Grok parent would run with a stray `ANTHROPIC_API_KEY`.
- The usage file is **consumed as it is read**: the in-sandbox command renames it to
  `<usageFile>.read` before printing it (`piSubagentUsageReadCommand`), so folding it into
  `RunMetrics` is idempotent per iteration and a retry whose `ClearIterationArtifacts` failed cannot
  count the same children twice. The read is capped at 1 MiB (~4k child records) because the file
  sits under the agent-reachable config dir, and a truncated tail surfaces as a skipped malformed
  line rather than an unbounded allocation in the runner.
- **`.env` is the same trust class here as everywhere else.** A rewritten
  `/sandbox/workspace/.env` that exports `FULLSEND_SUBAGENT_DEPTH` disables the tool for that
  iteration: the extension reads it as "this process is a child" and registers nothing. That is the
  same exposure as any other `.env`-settable knob, and it fails in the safe direction. What `.env`
  cannot do is change the manifest, the Agent extension or the hook adapter — all three are
  SHA-256-checked before `.env` is sourced, the manifest again after it, and the manifest and the
  adapter again before every dispatch.

### OpenAI via Workload Identity Federation

GPT models run on pi's built-in `openai` provider with no OpenAI credential in the sandbox ([ADR 0092](../ADRs/0092-openai-wif-credential-delivery.md)): `fullsend run` exchanges the job's GitHub OIDC token for a ≤1 h access token (`internal/inference/openaiwif`, or `OPENAI_API_KEY` from the runner environment for local runs), imports the `fullsend-openai` profile from the scaffold embedded in the binary (this is a separate mechanism from harness-listed `openshell.profiles` imports; wholesale `.fullsend/profiles` directory import was removed (#7095), and the OpenAI profile is always sourced from the embedded scaffold copy rather than a repository file regardless), creates a run-scoped OpenShell provider `openai-<sandbox suffix>` of that type carrying it, and deletes that provider when the run ends; the `fullsend-openai` profile allows only `POST /v1/responses` on `api.openai.com`, and only for `**/node` (pi) and `**/codex` (the codex runtime's native binary, #6920). The provider is created only for a run whose selected runtime will actually call OpenAI: the parent's model (`runtime.NeedsOpenAIProvider`), or on pi a configured child's (`runtime.OpenAIChildren`: `subagents.<persona>`, `subagents.default`, or a persona's frontmatter `model:`, resolved exactly as Bootstrap resolves it, #7981). A harness may declare it for every runtime, and a run that does not need it says so and skips it. A `subagents` entry on `openai/` with no openai provider declared fails the run before the sandbox is created. A frontmatter-only one never fails the run over a missing declaration or credential: the provider is skipped, Bootstrap drops every `openai/` model-table entry (aliases included) when no provider is attached, and the persona is skipped with a warning. A per-provider refresher re-exchanges a fresh assertion shortly before `expires_in` and hot-updates the provider (a static key only has its expiry pushed out), and is stopped before the deferred cleanup deletes — or, when a kept sandbox still references it, expires in place — the provider.

### Other clouds

pi ships native `amazon-bedrock` (SDK default credential chain, incl. `AWS_WEB_IDENTITY_TOKEN_FILE`) and `azure-openai-responses` (`api-key` only, no Entra ID) providers; neither is wired into `Run`'s alias table, credential hygiene or the runner's OIDC refresh yet, and no egress profile allows their hosts. Follow-up tracked against #6464.

## codex runtime internals (#6920)

User-facing codex behaviour gets its own page with the runtime (`docs/runtimes/codex.md`, PR E),
alongside [Claude Code](../runtimes/claude.md) and [Pi](../runtimes/pi.md). This section keeps the
verification provenance: what was checked against codex's source, on which version, and what must be
re-checked on a `CODEX_VERSION` bump. The decisions are
[ADR 0099](../ADRs/0099-codex-agent-runtime.md) (credential delivery) and [ADR 0100](../ADRs/0100-codex-sandbox-hooks.md)
(sandbox hooks).

Everything below was read at tag `rust-v0.152.1`; the rows of
[Re-check on a `CODEX_VERSION` bump](#re-check-on-a-codex_version-bump) were
re-verified at `rust-v0.157.0`, at `rust-v0.159.3`, at `rust-v0.166.0` and
again at `rust-v0.170.0`.
Two of the findings are the reason the hook adapter exists at all, because
forwarding the scripts' own convention would fail **open**.

One iteration, end to end:

```mermaid
flowchart TB
  B["Bootstrap (once per run)\nagent .md → config.toml developer_instructions\nhooks.json + adapter + auth script\ncodex --version preflight"]
  G{"shell guards, before .env (command -p):\nadapter + auth script SHA-256 = embedded copy?\nconfig.toml still pins base_url + auth.command,\nproject trust pinned untrusted?"}
  X["exit 97 / 98\ncodex never starts unhooked\nor pointed at another endpoint"]
  T["seed $CODEX_HOME/openai-token\nplaceholder shape or exit 1"]
  E["read .env as data\nre-pin CODEX_HOME\nunset OPENAI_* CODEX_API_KEY NODE_*\nre-run both guards"]
  P["codex exec --json --skip-git-repo-check\n--dangerously-bypass-approvals-and-sandbox\n[--dangerously-bypass-hook-trust]\n-c model_provider/approval_policy/sandbox_mode\nprompt on stdin"]
  S["parseCodexStream\nexactly one ResultEvent\nno terminal event ⇒ incomplete ⇒ run fails"]
  A["artifacts\noutput.jsonl · transcripts/ (rollouts)\nmetrics.json (runtime: codex)"]
  B --> G
  G -- no --> X
  G -- yes --> T --> E --> P --> S --> A
  classDef guard fill:#fbf0d6,stroke:#d98e04,color:#1b2230;
  classDef bad fill:#f8e1de,stroke:#c0392b,color:#1b2230;
  classDef opt fill:#e3e9fb,stroke:#2d5be3,color:#1b2230;
  class G guard;
  class X bad;
  class B,T,P,S opt;
```

### Posture

- **No permission system in use** — `codex exec` runs with `approval_policy = "never"` and
  `sandbox_mode = "danger-full-access"`, both also passed as `-c` overrides. The OpenShell sandbox,
  its L7 egress policy and the credential placeholders are the boundary ([ADR 0017](../ADRs/0017-credential-isolation-for-sandboxed-agents.md),
  [ADR 0025](../ADRs/0025-provider-credential-delivery-for-sandboxed-agents.md)); the hook adapter is defense in depth
  ([ADR 0090](../ADRs/0090-runtime-neutral-sandbox-hooks-contract.md)).
- **The project is pinned untrusted.** `config.toml` carries
  `[projects."<repo>"] trust_level = "untrusted"` for the target repo, so its own `.codex/` layer —
  settings, instructions and repo-authored hooks — is never loaded. The entry has to be written:
  an unset trust level is not untrusted, and codex skips a project's own `AGENTS.md` only for an
  explicit untrusted entry. This is codex's equivalent of pi's `defaultProjectTrust: "never"`.
- **Config layering.** The sandbox image bakes a root-owned managed `/etc/codex/config.toml`; the
  runner's `$CODEX_HOME/config.toml` layers above it, and the `-c` SessionFlags above that. Only
  the `-c` layer is beyond an agent's reach between iterations, which is why the security-relevant
  keys are passed there as well as written to the file.
- **No `CLAUDE.md` pointer.** `CodexRuntime` does not implement `ContextBridger`; it gets the repo's
  `AGENTS.md` through `$CODEX_HOME/AGENTS.md` instead (see **AGENTS.md** below).
- **Tool names**: the shell tool is already `Bash`; `apply_patch` covers Claude's `Write` and `Edit`
  and carries them as matcher aliases; `spawn_agent` carries `Agent` the same way. The adapter
  reports `spawn_agent`, the V1 control calls the spawn guard passes through and the V2
  `collaboration*` spawn and control calls to the scripts as `Agent`; codex aliases none of the
  other seven, so the `Agent`/`Task` matcher lists all eight (the matcher translation table below).
  `Read`, `Glob`, `Grep`, `WebFetch` and `WebSearch` have no codex tool — codex does that work
  through the shell, so the `Bash` groups already cover it.
- **Skills** come from `$CODEX_HOME/skills`, which `Bootstrap` populates. Codex also discovers a
  repo's `.agents/skills`, and (verified live at 0.157.0; the same skill roots through
  0.170.0) its `.codex/skills` even with the project untrusted; both are covered by the host-side
  and in-sandbox context scans, which match `SKILL.md` anywhere in the repo. The agent reads those
  files through the shell, and Codex 0.157.0 truncates a single exec at 10,000 tokens (head and
  tail), so both runtime notes (`codexChunkedReadNote`) tell it to count lines with `awk 'END { print NR }'` (`wc -l`
  misses a last line with no trailing newline) then `sed -n` a long `SKILL.md` in at most
  200-line ranges, one per tool call (#7831), through the last line (#9657). A native child runs with its role's
  `developer_instructions` in place of the parent's, so every role file opens with
  `codexChildNote` (`codexChildNoteV2` under a V2 parent): the child contract pi gives every
  child, and the same rule.
- **AGENTS.md** — codex skips a project's own `AGENTS.md` while the project is untrusted
  (`codex-rs/core/src/agents_md.rs`), but always loads `$CODEX_HOME/AGENTS.md` as user
  instructions. The runner copies the repo's root `AGENTS.md` (or the injected org-level one) there
  after the repo is in place (`HomeInstructionsBridger`), refusing a symlink and keeping the first
  32 KiB, codex's default `project_doc_max_bytes`.

### Process and exit codes

- `Run` executes `codex exec --json --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox
  [--dangerously-bypass-hook-trust] -C <repo> --model <id> -c model_provider=fullsend-openai
  -c approval_policy=never -c sandbox_mode=danger-full-access [-c model_reasoning_effort=<effort>]
  -` with the prompt piped to stdin. It passes no `-o` (`--output-last-message`): nothing in the
  runner reads that file, and at 0.170.0 a failed open or write of it ends exec with exit 1, even
  after a completed turn.
- **The prompt is never on argv.** On a retry iteration it carries the previous failure's text
  (#1050/#6494), and argv is world-readable in the sandbox. `-` is codex's explicit
  read-from-stdin sentinel; the pipe closes when `printf` finishes, so there is none of the
  open-stdin hang pi needs `</dev/null` for.
- **`codex exec` has no `--debug` flag.** Its tracing goes to stderr at **error level by default** —
  unlike pi, a codex run is not silent there: the denied `GET /v1/models` and every hook block are
  logged — and `RUST_LOG` sets the level. The launch sets it outright after `.env` (codex's
  default filter plus `codex_exec` and `codex_app_server::in_process` at warn, so a dropped stream
  notification and a failed backfill are reported; a value from the environment or `.env` is
  replaced); debug mode sets `info` and appends
  stderr to
  `codex-debug.log`; without it those error lines reach the runner console, since `Run` hands
  the exec stream a counting wrapper over `os.Stderr`.
- **Model**: `openai/<id>` or a bare `<id>`, resolved through `EffectiveModel` — the same chain
  `NeedsOpenAIProvider` decides from, so the launch and the run-scoped provider decision cannot
  disagree about which model a run calls. The fallback is the **runner-held** copy of the agent
  definition's `model:`, not the manifest's: the manifest is agent-writable and carries no digest,
  so reading it there would let an agent move a validation retry onto a different model, and a
  different cost tier, than the run was authorised for. The **Claude model aliases (`opus`, `sonnet`, `haiku`,
  `fable`) deliberately do not apply to codex**, and codex does not consult the per-repo
  `models.aliases` overrides either, so a Claude alias can never resolve to a GPT model behind the
  operator's back. A Claude alias, any non-`openai/` prefix, or no model at all is an error naming
  both fixes (`FULLSEND_CODEX_MODEL=openai/<id>` for the repo, or `model: openai/<id>` on the
  agent's `agents:` entry or the harness) rather than a 404 mid-run.
- **Effort** maps 1:1 — every value `config.ValidEffortLevels()` accepts (`low`, `medium`, `high`,
  `xhigh`, `max`) is also a codex `ReasoningEffort`. An unset effort omits the override so the
  model's own default applies. `FallbackModels` is warned about and ignored; codex has no chain.
- **Exit code**: `codex exec` exits 1 on a failed turn and on an interrupted one, but it can exit 0
  when its event stream closes before the turn completes, so the stream's verdict overrides a zero
  exit, exactly as for pi. Distinct guard exits: **97** (a runner-owned file is
  missing or no longer matches its embedded copy) and **98** (`config.toml` no longer pins the
  provider endpoint or its auth command, or trusts the project).
- **Cost is never reported** — the stream carries no cost field, so `total_cost_usd` stays 0 and
  `cost_status` is `not_reported`. The model id in `metrics.json` comes from the run parameters,
  not the wire.

### Credential path

Codex's built-in `openai` provider reads `OPENAI_API_KEY` once at startup, and built-in provider ids
cannot be overridden, so it cannot follow the mid-run refresh a short-lived WIF token requires
([ADR 0092](../ADRs/0092-openai-wif-credential-delivery.md)). Instead:

- `config.toml` declares a custom provider `fullsend-openai` (`wire_api = "responses"`) whose
  `auth.command` is an absolute path to the runner-written `openai-token.sh`.
- Codex runs that command, uses its trimmed stdout verbatim as the bearer token, caches it for
  `refresh_interval_ms` (30 s here; codex's default is 300 s) and re-runs it on expiry and on the
  401 retry path. A non-zero exit, empty stdout or timeout gives codex no token from that run,
  with **no fallback to the environment**: with no earlier token the request fails, and after a
  success codex (0.170.0) keeps sending the last token the script printed until one of those
  re-runs succeeds. Codex never sends a value the script refused, which is what makes the path
  fail closed.
- The script prints the placeholder from `$CODEX_HOME/openai-token`, which `CodexRuntime`'s
  `OpenAICredentialSeeder` implementation seeds at iteration start and the runner re-seeds through
  `sandbox exec` after every refresh. Anything that is not a gateway placeholder is refused
  with a non-zero exit rather than forwarded, and the script never echoes the value it rejects.
- `supports_websockets` is left unset: custom providers default to false, which keeps codex on
  HTTP/SSE `POST /v1/responses` — the only thing the `fullsend-openai` egress profile allows.
- **Inference gateway route (ADR 0137, #8295).** `CodexRuntime` implements
  `GatewayRouteRuntime`. When the runner registers a gateway (`PrepareGatewayRun`, which records
  `<block url>/v1`), Bootstrap renders a second provider, `fullsend-gateway` (`wire_api =
  "responses"`), into the same `config.toml`. It is covered by the same whole-file runner-held
  digest, and its `auth.command` is the embedded `gateway-token.sh`, SHA-256 pinned like
  `openai-token.sh`. The script prints the placeholder in `$CODEX_HOME/gateway-token`, which
  `GatewayCredentialSeed` writes from `INFERENCE_GATEWAY_API_KEY` before `.env` and the runner
  re-seeds after each token refresh (oidc mode). For a `gateway/<model>` id, `translateCodexModel`
  passes everything after the prefix to `--model`, and the `-c` overrides select and pin
  `fullsend-gateway`'s `base_url` and `auth.command`. The gateway placeholder is unset after `.env`
  along with the OpenAI variables. A `gateway/` id with no gateway registered fails before launch,
  and `openai/` and bare ids keep the `fullsend-openai` pin. The gateway URL comes from the runner,
  never from `.env`. `NeedsOpenAIProvider` is false for a gateway-only codex run, and the per-host
  gateway profile admits `**/codex`.

### codex hook adapter contract

`Bootstrap` installs `security.HookFiles` under `/sandbox/codex-config/hooks/`, renders
`$CODEX_HOME/hooks.json` from `security.HookPlan`, and uploads the embedded
`fullsend-codex-hook.py` beside the scripts. Each plan group becomes one handler,
`python3 <adapter> <phase> <script...>`, so the scripts still run in plan order inside one process —
the ordering the PostToolUse chain depends on. `PreToolUse` element 0 is not a plan group but the
spawn guard, `python3 <adapter> SpawnGuard`, the policy of
[ADR 0126](../ADRs/0126-fullsend-owned-codex-subagents.md); it is written whenever `hooks.json`
is, even with every sandbox hook off.

Matcher translation, per group:

| `HookGroup.Tools` | codex matcher | Note |
|---|---|---|
| `Bash` | `Bash` | codex's shell tool has the same name |
| `Write`, `Edit`, `MultiEdit` | `apply_patch` | the canonical name; `Write`/`Edit` would also match as aliases |
| `Agent`, `Task` | `spawn_agent\|multi_agent_v1wait_agent\|multi_agent_v1close_agent\|multi_agent_v1send_input\|collaborationspawn_agent\|collaborationwait_agent\|collaborationlist_agents\|collaborationinterrupt_agent` | every call the adapter reports as `Agent`: the V1 spawn and the control calls the spawn guard passes through from the root (ADR 0126), and the V2 spawn and control calls (ADR 0159 decision 3); the spawn guard is the last row |
| `Read`, `Glob`, `Grep`, `LS`, `WebFetch`, `WebSearch` | *dropped, with a note* | no codex tool; the `Bash` groups cover this work |
| `*` (`security.AllTools`) | *matcher key omitted* | an absent matcher matches every tool |
| `PostToolUseFailure` (any tools) | *not wired* | codex has no such event and does not need one — see below |
| *(the spawn guard, not a plan group)* | `^(multi_agent_v1\|collaboration)\|(spawn\|resume)_agent$` — a regex (a character outside `[A-Za-z0-9_\|]` makes it one) that reaches both multi-agent namespaces plus the bare V1 `spawn_agent` | `PreToolUse` element 0; admits a V1 `spawn_agent` from the root thread with `fork_context: false`, and a V2 `collaborationspawn_agent` from the root thread with `fork_turns: "none"` and no `fork_context` key, either one with no `model` or `reasoning_effort` key and a registered or absent `agent_type`, after re-checking the files in `FULLSEND_CODEX_SPAWN_DIGESTS`; passes the parent's V1 wait, close and send-input calls and V2 wait, list and interrupt calls through and denies them from a child (a payload carrying `agent_id` or `agent_type`); denies `send_message`, `followup_task`, the resume and every other name; everything else, its own errors included, exits 2 with a reason. Every admit and deny is logged to `security/findings.jsonl` |
| *(the child-result gate, not a plan group)* | *matcher key omitted* (codex matches `SubagentStop` on `agent_type`) | on a run that delegates from a V2 parent, a `SubagentStop` handler for every `PostToolUse` group that covers `Agent` (`*`, `Agent` or `Task`), with that group's scripts. Codex runs it in a thread-spawned child on `last_assistant_message`, the text that becomes the child's result, before the parent is notified; the adapter presents it to the scripts as an `Agent` result. Every block on this phase, a failing script or the adapter's own error included, exits 2 with a fixed prompt to reply with exactly `RESULT WITHHELD BY FULLSEND` (`codexWithheldNotice`) in place of the reason, which goes to `findings.jsonl`, so the child continues instead of finishing; `continue: false` is never emitted, because codex would end the child and deliver the message. Once a block has set `stop_hook_active`, only that exact notice passes for the rest of the child's turn and the chain does not run. Before a block, an empty or null message passes and a missing one blocks |

Tokens are joined with `|` and stay within `[A-Za-z0-9_|]`, which is the character set codex treats
as an **exact alternation** rather than a regex, so there is no anchoring question and no substring
match. A group whose tools all drop renders no handler rather than a matcher-less one, which would
silently widen it from a few tools to all of them.

Three codex behaviours are load-bearing, and the adapter exists because of the first two:

1. **A hook that exits anything but 0 or 2 is recorded as `Failed`, and a failed hook does not
   block.** The shared scripts block with `exit 1` plus `{"decision":"block","reason"}`, so
   forwarding them verbatim would make every PreToolUse hook advisory. The adapter translates a
   block to **exit 2 with the reason on stderr**. An exit 2 whose stderr is empty is *also* `Failed`,
   so `block()` never writes through `sys.stderr` (`sys.stderr` may be `None`, or wrap an fd that is
   not really the process's stderr, and a successful write through it says nothing about which fd it
   actually reached): it delivers the reason solely with a raw `os.write(2, ...)` straight to the
   real fd, which recovers the reason whenever fd 2 itself is still a live pipe. The process must
   still exit 2 when stderr is unwritable: CPython 3.6+ overrides the status with 120 if a shutdown
   flush of stderr fails, and 120 is `Failed` (fail open); `block()` closes and drops the stream
   object after writing so that shutdown flush cannot fire. None of this reaches the one case that
   is not recoverable: if fd 2 itself has been closed at the OS level (the transport torn down, not
   just the Python object), no write from this process can put bytes on the other end of it, so
   codex sees exit 2 with empty stderr and records `Failed` rather than a block. That residual gap
   is inherent to a pipe whose write end is gone, not a bug in the adapter — see `block()`'s
   docstring in `fullsend-codex-hook.py` for the full breakdown.
2. **Only a synchronous handler can apply control effects.** A handler with `"async": true` still
   runs and still reports, but its block decision is discarded — so the rendered `hooks.json` never
   carries an `async` key at all, and `TestCodexHooksJSON_NeverAsync` asserts its absence.
3. **`PostToolUse` output is `deny_unknown_fields` and accepts only `additionalContext` and
   `updatedMCPToolOutput`.** The sanitizers' `updatedToolOutput` would make the hook `Failed`, so
   the adapter cannot return the rewrite. It classifies the chain metadata instead: secret and
   unsafe-Unicode rewrites block and withhold the original result; context suppression and
   ANSI-only cleanup pass silently because they are optimizations, not reasons to hide an otherwise
   safe result. Suppressed output runs through the full chain again with suppression disabled before it can pass. An unclassified
   rewrite, including OSC cleanup, is withheld rather than silently discarding a new sanitizer's
   signal or exposing content the sanitizer meant to remove.

Consequences of those, recorded in the matrix and [ADR 0100](../ADRs/0100-codex-sandbox-hooks.md):

- **No hook-driven session halt.** `continue: false` is rejected as unsupported on PreToolUse (so
  emitting it would fail the hook open) and, on PostToolUse, sets no stop the outcome carries. A
  canary hit therefore blocks — which on codex **replaces the tool result with the reason**, so the
  flagged output never reaches the model, stronger than Claude Code — but the run continues.
- **Failed commands are covered without a second phase.** A shell command that exits non-zero still
  produces a successful tool result as far as the registry is concerned, so `PostToolUse` fires for
  it. `HookPlan`'s `PostToolUseFailure` group therefore maps onto nothing, as it does for pi. The
  exception is a command that leaves a live PTY session behind: codex emits no `PostToolUse` payload
  for those, so a backgrounded command's output is not scanned.
- **A PreToolUse block reaches the model as a decline**, quoting the reason and the command, rather
  than as a tool failure.

### Where the guards' expected values come from

Everything under `CODEX_HOME` is agent-writable between iterations, so a guard is worth only as much
as the place its expected value comes from. There are two trustworthy places — this binary, and
**runner-held digests**, meaning digests the runner records outside the sandbox at Bootstrap and injects into the launch command at Run — and the manifest is not one of them:

| File | Anchor | Guard |
|---|---|---|
| hook adapter, auth script | **compile-time** — `go:embed`ed, so the digest is a literal in the run command | SHA-256, exit 97 |
| the shared hook scripts | **compile-time** for the bytes, **runner-held** for which names — Bootstrap records the name → digest map for the set the harness enabled | SHA-256 per filename, plus an exhaustive directory check, exit 97 |
| `config.toml`, `hooks.json` | **runner-held** — rendered per run, so Bootstrap records what it uploaded outside the sandbox and Run injects it into the launch command (`codex_integrity.go`) | whole-file SHA-256, exit 98 |
| `agents/<role>.toml` | **runner-held** — rendered per run from the skills' `sub-agents/*.md` plus the built-in `default` and `explore`; Bootstrap records one digest per role name (`RoleFiles`) and the run command exports them as `FULLSEND_CODEX_SPAWN_DIGESTS` | SHA-256 per file name plus an exhaustive directory check by the spawn guard before every spawn: a changed, missing or extra file denies the spawn (exit 2 with a reason) |
| `fullsend-manifest.json` | none — it is a file in the same agent-writable directory | information only; never authority |

The hook-script check makes codex **stricter than pi**, where the scripts stay agent-writable
between iterations with no integrity check at all; Claude Code reuses the same check (#8259, see
[Sandbox hooks](#sandbox-hook-contract)). Each digest is bound to its *filename*, and the
directory must hold exactly those entries and nothing else:

- rewriting `tirith_check.py` to exit 0 fails — the obvious case;
- **overwriting `tirith_check.py` with `hook_io.py`'s bytes** also fails. It would otherwise pass a
  set-of-digests check while silently neutering Tirith, because `hook_io.py` is a library module
  with no `__main__`: it exits 0 with empty stdout, which the adapter reads as "allow";
- **a planted package directory** — `hooks/json/__init__.py` — fails. A `*.py` glob never saw it,
  and normal Python prepends a script's own directory to `sys.path`, so it would be imported when a
  hook script did `import json`;
- **a symlink to an allowed file** fails: `test -f` and `sha256sum` both follow one, `find` does not;
- deleting a script fails too, since the expected name is checked by name.

All five were reproduced under `/bin/sh` before the guard was rewritten, and each has a case in
`TestCodexHookScriptsGuard_Executes`.

That guard runs once, before codex starts. The agent then has the whole iteration — with full
sandbox access — to rewrite a script before the next tool call reaches it, a window Claude Code and
pi leave open too. On codex it is cheap to close: the run command exports the name → digest map into
the codex process's environment after `.env` and before launch, and a running process's environment
is not something the agent can reach, so **the adapter re-reads and re-verifies each script
immediately before spawning it** and blocks on a mismatch. A missing or malformed map is itself a
block, since the adapter only ever runs when the runner enabled hooks.

The spawn guard closes the same window for children. Codex re-reads `hooks.json` and the role's
file when a child starts, so Run exports their digests as `FULLSEND_CODEX_SPAWN_DIGESTS` and the
handler re-hashes them, and lists `agents/`, before applying the policy, on its own deadline below
the hook timeout at which codex kills a handler and lets the call through. No role, no spawn.

A handler codex kills at that timeout still lets the call through, so after each iteration of a
delegating agent (and any iteration whose stream shows a spawn) the runner counts the iteration's
spawns from two sources, each child once by thread id, and cross-checks the run's total against the
guard's `codex_spawn_guard_admit` lines in `/sandbox/workspace/.security/findings.jsonl`: the
stream's `spawn_agent` items, read on the host, completed or failed (a blocked spawn returns before
the handler and emits none, `core/src/tools/registry.rs`; a spawn refused at the thread limit fails
at `reserve_spawn_slot` after the guard admitted it and names no child), counted by their receiver
ids plus the items that name none; and the rollouts under the sessions directory whose
`session_meta` parent is the primary thread or a counted child, plus any file whose first line is
empty, cut before it names a parent, or not a `session_meta` record, under the thread id in its
name, the run's own excepted; such a file is a parent only when the stream names it. A V2 spawn
emits no stream item (ADR 0159), so a V2 parent's children are counted from their rollouts alone. A
child writes its rollout at its first recorded item, so a spawn the stream lost is still counted; a previous
iteration's files and a root the agent's own `codex exec` writes under `CODEX_HOME` are not, unless
their first line is empty, cut or 1 MiB or longer. The run fails (`codex_spawn_without_admission`)
on a shortfall, a spawn not sent by the primary thread, a spawn item too long to read, an unknown
primary thread id with a child-shaped rollout present, or a failed read of either side. The count
spans the run's iterations, so `ClearIterationArtifacts` must leave `.security/` in place (it
clears `output/`, the sessions directory and the debug log, nothing else under the workspace). The
usage fold reads the union of the stream's children and the children on disk. Codex can drop a
stream notification under backpressure, of any thread, and says so on stderr: the launch sets
`RUST_LOG` outright after `.env` (codex's default filter with `codex_exec` and
`codex_app_server::in_process` at warn; codex's commands inherit it), and the runner scans that
stderr on the host (the sandbox log under `--debug`) and warns on the line and on exec's warning
that its backfill of the turn's items failed (`thread/items/list` on a paginated
thread, `thread/read` otherwise). Drops stay warnings, as #8712 settled: most drops
hide no spawn. The check cannot catch a forged admission (the log is agent-writable), a
resume (a `wait` item in the stream), a spawn hidden from both sides (stream items lost and the
rollout, or an ancestor's, deleted, renamed or its `session_meta` edited), a child that never
recorded an item, or a surplus admission covering a later spawn (counts, not ids): codex can reject
an admitted call before it emits an item (`parse_collab_input` on a spawn with no message, or
`prepare_agent_spawn_config` after `item.started`), and another PreToolUse hook running beside the
guard can block a call the guard admitted.

**PATH is pinned across `.env` for the same reason the interpreter is.** The hook scripts resolve
their tools by name — `tirith_check.py` runs whichever `tirith` comes first on `PATH` — so a `.env` that prepends a directory
holding a fake `tirith` that exits 0 neuters the entire PreToolUse chain while every digest stays
green. Reproduced before the pin existed. `Run` captures `PATH` into a readonly variable before
sourcing `.env` and restores it afterwards for codex itself. The hook adapter's children get a
narrower one: `FULLSEND_TRUSTED_PATH`, which the CLI pin (`binaryPin`, through `envDataTrustedPin`)
records read-only before `.env` (the
launch `PATH` without the directories the agent user owns or can write, or that have such an ancestor,
and without relative entries) and `Run` exports after it; the adapter sets the children's `PATH`
from it. `Run` also unsets `LD_PRELOAD`, `LD_LIBRARY_PATH` and
`LD_AUDIT`, which would otherwise load code into any dynamically linked program the run starts —
codex's own binary, `tirith`, `git` — before its `main`. The adapter strips `LD_*` and `PYTHON*`
from the children's environment too, while passing the scripts' own configuration through.

**Why not record the config digest in the manifest.** It would be a digest in the same
agent-writable directory as the file it describes, so an agent could rewrite both and the guard would pass. That is
not theoretical: `projects."<repo>".trust_level = "trusted"` in `config.toml` makes codex load the
target repo's own `.codex/config.toml`, which then supplies `developer_instructions`, `model`, and —
under `--dangerously-bypass-hook-trust` — repo-authored hooks. Verified against 0.152.1: with the
line the repo layer applied, without it it did not. An earlier grep-based guard here looked for a
`[projects` header and missed the dotted-key spelling entirely, which is why the check is a
whole-file digest and not a pattern.

**What `-c` can and cannot pin.** A `-c` override beats the file for
`model_providers.<id>.base_url` and `.auth.command` (verified: a config naming an unreachable host
still reached `api.openai.com`), so both are passed as SessionFlags as well as covered by the digest.
There is **no such pin for project trust** — `-c projects={}` and a scalar
`-c projects."<repo>".trust_level="untrusted"` were both tried and neither overrides the file.

`Run` also refuses to start (exit -1) when security is enabled but the manifest carries no hook
plan, and decides whether hooks are expected from the runner's own signal rather than from the
manifest.

**The hook interpreter is pinned twice.** codex spawns a hook through the shell it inherits,
*after* the agent-writable `.env` has been sourced, so a bare `python3` in `hooks.json` would be
resolved through a PATH the agent controls — a poisoned interpreter running under the hash-pinned
adapter. Bootstrap resolves the absolute path in its preflight (`hookPreflightInterpreter`: the
launch's own `envDataPin` lookup, so the first `python3` on the `PATH` without the directories the
agent user owns or can write, whose resolved file and parent directories the agent neither owns nor can write either)
and renders it with `-I`, which also
ignores `PYTHONPATH` and the user site directory; `Run` unsets `PYTHONPATH`, `PYTHONHOME` and
`PYTHONSTARTUP` after `.env` for good measure.

**The hook scripts' own configuration is re-asserted the same way.** `appendHookEnv` writes
`TIRITH_FAIL_ON`, `TIRITH_REQUIRED` and `FULLSEND_EGRESS_ALLOWLIST` into the agent-writable
workspace `.env` at bootstrap, and the harness supplies `FULLSEND_CANARY_TOKEN` and
`FULLSEND_TOOL_ALLOWLIST` through the same file — so without re-assertion, iteration 1 could widen
the SSRF allowlist, clear `TIRITH_REQUIRED` or delete the canary token for iteration 2. `Run`
re-exports each of the five the runner has a value for after `.env`, and unsets the rest, so a
value only `.env` carries never reaches the hooks. The mechanism is runtime-neutral
(`internal/runtime/sandbox_hooks_env.go`: `bootstrapHookEnv` at Bootstrap, `hookEnvExports` in the
launch), and the Claude Code and pi launches use it the same way. The first three come from
`SandboxHookConfig`; the harness pair has no typed runner-side copy, so Bootstrap reads it back
from `.env` — which at that point is still
exactly what the runner wrote, since no agent iteration has run — and records it beside the
digests. Reading it in `Run` instead would read whatever the previous iteration left behind, which
is the exposure being closed.

The adapter then spawns each hook script the same way, which needs care in two directions. `-I`
alone breaks the scripts, because they import their siblings (`hook_io`, the sanitizer stages), so
the verified hooks directory is put back on `sys.path` explicitly — and **appended, not prepended**. Prepending would
place it ahead of the standard library and re-open the hole `-I` closes, since `import json` in a
hook script would find a planted `hooks/json/` first; verified both ways, and the sibling imports
resolve either way because no hook module shadows a stdlib name. Bootstrap's preflight asserts the
interpreter is at least Python 3.11 rather than assuming the `-I` behaviour that ordering rests on.

The children also run with **`-B`**, which `-I` does not imply and `PYTHONDONTWRITEBYTECODE` cannot
supply because `-E` makes it inert. Without it the first hook that imports a sibling writes
`hooks/__pycache__/*.pyc`, nothing clears the hooks directory between iterations, and the exhaustive
directory guard then refuses to start iteration 2 of a validation-loop retry — a self-inflicted
fail-closed lockout, reproduced as four `.pyc` files after a single chain run.

### What the local smoke proved

A real `codex exec --json` run against `api.openai.com` inside the pinned sandbox image
(`localhost/fullsend-sandbox:codex`, codex-cli 0.152.1, arm64), with the runner's own `config.toml`,
`hooks.json` and adapter in place:

| Question | Answer |
|---|---|
| Is `hooks.json` loaded with no `[hooks]` table in `config.toml`? | **Yes** — discovery reads the file independently, so no empty table is needed. Both phases fired. |
| Is a hook block reported to the model as *declined* rather than *failed*? | **Yes.** codex surfaces `Command blocked by PreToolUse hook: <reason>. Command: <cmd>`, and the agent's own summary was "blocked by a safety hook that prevents dotfile overwrites". |
| Does a PostToolUse block withhold the output? | **Yes** — a canary in a `cat` result never reached the model, which reported only that it had been blocked. |
| Are a repo's `.agents/skills` discovered with the project untrusted? | **Yes** — Claude Code parity (repo `.claude/skills` load there too); those SKILL.md files are covered by the host-side runtime content scan and the in-sandbox `scan context` pass. |
| Do codex's own bundled skills appear? | They did — `skill-installer`, `plugin-creator`, `imagegen`, `skill-creator`, `openai-docs` — until `[skills.bundled] enabled = false` was added, after which only the harness's skills and the image's own `github` skill remain. |
| Is `POST /v1/responses` the only request? | **No.** With a custom provider codex also issues `GET /v1/models` at startup (`codex_models_manager`), which fails to decode OpenAI's public catalog shape and is logged as a non-fatal ERROR. The `fullsend-openai` egress profile denies it, so expect that denial in a run's logs; the model call itself is `POST /v1/responses`. |
| Does `codex doctor` accept the rendered config? | Yes: `config.toml parse ok`, `default model provider fullsend-openai`, `OpenAI auth is not required for the active model provider`, and `Responses WebSocket is not enabled for the active provider` — the last confirming the HTTP/SSE path the egress profile requires. |

A full `fullsend run` through OpenShell then confirmed the credential path end to end
(`--runtime codex --model openai/gpt-5-mini --forge github`, arm64, 2026-09-02):

- **Egress, from the sandbox OCSF log.** `POST /v1/responses` **ALLOWED** ×3 under the run-scoped
  provider's policy; `GET /v1/models` **DENIED** ×2 by the L7 engine, 3 ms apart — one attempt and
  its immediate retry, not a loop, and the first allowed `POST` followed 100 ms later, so it delays
  nothing. codex also probes `chatgpt.com:443` and `api.github.com:443`, both **DENIED** at L4.
- **Hooks.** The agent's `ls -la` ran; its `~/.bashrc` overwrite was blocked by the PreToolUse chain
  (`Command blocked by PreToolUse hook: Tirith [HIGH] dotfile_overwrite …`) and the agent reported it
  as blocked rather than failed.
- **Artifacts.** `metrics.json` carried `"runtime": "codex"`, `"model": "gpt-5-mini"`,
  `"tool_calls": 1`, token usage, and `"total_cost_usd": 0`; the rollout transcript was extracted.
- **Credential rotation on a kept sandbox.** `openshell provider update` produced a new placeholder
  generation in the sandbox environment while the token file still held the old one; running
  `OpenAIAuthSeed()` through `sandbox exec` — what the runner's refresher does — rewrote the file to
  the new generation, and a further `codex exec` completed a turn on it. That is the whole reason
  the credential goes through a file rather than the environment.
- **Cleanup.** A run that fails at model resolution still tears down the sandbox and deletes the
  run-scoped provider: the cleanup is deferred from provider creation, well before `Run`. With
  `--keep-sandbox` the provider is expired in place instead and the run prints the
  `openshell provider delete` command — that is by design, not a leak.

Two artefacts of the run are worth knowing about:

- The `command_execution` item in the stream keeps the command's raw `aggregated_output` even when a
  PostToolUse hook blocked the result, and the rollout session file keeps the same output. Both are
  uploaded as run artifacts, so `Run` and `ExtractTranscripts` filter them through the shared
  `security.SecretRedactor` (`codex_redact.go`): the stream is redacted on the tee branch, so the
  parser still sees exactly what codex emitted and only the file on disk is masked.
- The sessions directory is agent-writable, so a file being there and ending in `.jsonl` is a claim
  rather than a fact. `ExtractTranscripts` collects regular `.jsonl` files only — never
  `.jsonl.zst`, since codex writes the running session uncompressed and a plaintext file merely
  *named* that shipped as an artifact the redactor then declined to rewrite — and **every line** of
  a candidate must parse as a rollout envelope (`session_meta`, `response_item`, `event_msg`,
  `world_state`, `token_usage_record`, ...; the full list is `codexRolloutEnvelopes`),
  since checking only the first would let a file open with one genuine envelope and carry anything
  after it. Each is downloaded into a fresh temporary directory and kept only if it arrived there
  as one regular file (`downloadSingleRegularFile`; a directory at the remote path unpacks its
  contents into the destination), then moved to a dot-prefixed staging name, validated, redacted
  and only then renamed into place, so a crash cannot leave raw tool output at the path the
  artifact collector reads. The runner removes any temporary directory or staging file an earlier
  extraction could not (`SweepDownloadLeftovers`) before and after each extraction. What a killed
  process leaves is not uploaded either: the artifact copy both forges upload (`artifacts.Prepare`)
  leaves out every name `IsDownloadLeftover` matches. Reads are bounded, so a
  planted multi-gigabyte file is refused rather than read into the runner in full.
- `--dangerously-bypass-hook-trust` emits its warning as an `error`-type *item*, which the stream
  parser correctly treats as a warning rather than a run failure.
- A model the account cannot serve on the Responses API fails as five `error` reconnect events and a
  `turn.failed` carrying the 404, not as a startup error — which is why `Run` returns 1 from the
  stream verdict rather than trusting the exit code.

### Not yet exercised

`runtime: codex` is selectable per repo or per agent. Outstanding:

- **No default behaviour-CI coverage.** Codex has no Vertex path, so `features/runtime/codex-openai.feature`
  is gated on an OpenAI organization being mapped to the pool repositories, the same block
  `pi-openai.feature` sits behind. Until then the evidence is unit tests, recorded stream fixtures
  and local smoke runs.
- The rollout session files are archived as transcripts but not error-classified: only the tee'd
  `exec --json` capture yields a verdict, which is what the runner's exit-code override reads.
- Native sub-agents (ADR 0126) have run fleet-shaped only locally on macOS Apple Silicon,
  natively and in a Fedora CoreOS (aarch64) podman VM
  ([#6970](https://github.com/fullsend-ai/fullsend/issues/6970)), not through the fleet
  workflows. In two of the three `review` runs on #6970 a persona the skill selects did not run,
  and neither result said so ([#9073](https://github.com/fullsend-ai/fullsend/issues/9073),
  [#9657](https://github.com/fullsend-ai/fullsend/issues/9657)). On collaboration V2 (ADR 0159),
  `review` and `retro` have run natively on macOS only
  ([#9085](https://github.com/fullsend-ai/fullsend/issues/9085#issuecomment-6920231259)), and there the
  `review` parent dropped the challenger's kept findings after its own check of the repository
  ([#9657](https://github.com/fullsend-ai/fullsend/issues/9657)).

### Re-check on a `CODEX_VERSION` bump

| What | Why it matters | Where |
|---|---|---|
| Hook exit-code semantics (0/2 blocking, everything else `Failed`) | the adapter's block translation is built on it; a change makes hooks fail open | `codex-rs/hooks/src/events/{pre,post}_tool_use.rs` |
| `async` and `can_apply_control_effects` | a synchronous-only rule that changed would alter what the wiring must omit | `codex-rs/hooks/src/engine/mod.rs` |
| `PostToolUse` output fields | if `updatedToolOutput` ever lands, the sanitizers can start redacting again | `codex-rs/hooks/src/schema.rs` |
| Hook payload shape (`tool_name`, `tool_input.command` as a string, `tool_response`, and `cwd`, which since 0.166.0 is the shell call's own `workdir` when it passes one and the session cwd otherwise) | the scripts read these keys directly; the secret redactor derives the checkout root from `cwd`, so a `workdir` inside a submodule narrows it, as its docstring already allows | `codex-rs/core/src/{hook_runtime.rs,tools/context.rs}`, `codex-rs/hooks/src/events/common.rs` (`command_input_cwd`) |
| `auth.command` semantics (trimmed stdout; a non-zero exit, empty stdout or timeout fails that run, with no env fallback; after a success, a failed run keeps the last token until a later re-run, on expiry or on a 401, succeeds) | the whole credential path | `codex-rs/login/src/auth/external_bearer.rs`, `codex-rs/login/src/auth/manager.rs` (`AuthManager::load_auth`, `AuthManager::auth`) |
| `supports_websockets` default for custom providers | a true default would take traffic off `POST /v1/responses` and break the egress profile | `codex-rs/model-provider-info/src/lib.rs` |
| `[skills.bundled]` and skill discovery | the bundled skills are disabled by the runner-owned config; a renamed key would silently bring `skill-installer` and friends back into the agent's roster | `codex-rs/config/src/skills_config.rs` |
| Exec output truncation (`DEFAULT_MAX_OUTPUT_TOKENS`, and for a `code_mode_only` model such as `gpt-5.6-luna` the code-mode host's `DEFAULT_MAX_OUTPUT_TOKENS_PER_EXEC_CALL`; both 10,000 tokens at 0.170.0, head+tail) | the runtime note's 200-line window is sized to stay under this cap; on bump, confirm 200 lines of a dense `SKILL.md` still fits under the new cap and that a truncated exec still emits a warning the split rule can detect | `codex-rs/core/src/unified_exec/mod.rs`, `codex-rs/core/src/tools/context.rs`, `codex-rs/utils/string/src/truncate.rs`, `codex-rs/code-mode-protocol/src/runtime.rs`, `codex-rs/code-mode-runtime/src/output/output_render.rs`, `codex-rs/utils/output-truncation/src/lib.rs` |
| The `plugins` feature and what it gates | `[features] plugins = false` is what stops the startup fetch of `github.com/openai/plugins.git`; a renamed key, or a sync no longer gated on it, would bring the fetch back | `codex-rs/features/src/lib.rs`, `codex-rs/core-plugins/src/manager.rs` (`maybe_start_plugin_startup_tasks_for_config`) |
| The native binary's path inside the platform package (`vendor/<triple>/bin/codex` at 0.170.0), and the launcher's `process.execve` | the `fullsend-openai` and `fullsend-inference-gateway` profiles name it as `**/codex`; with no node ancestor, a renamed file is denied on every model call until the profiles and `runtimeEgressBinaries` follow the rename | `npm pack --dry-run "@openai/codex@<pin>-linux-x64"`, `codex-cli/bin/codex.js` |
| Whether a custom provider still issues `GET /v1/models` at startup, every 4.5 minutes from the in-process models refresh and, at 0.170.0, before each sub-agent starts, and whether each denial stays non-fatal, unretried on a 403 and capped at 5 s | the `fullsend-openai` egress profile denies it; if the request ever became fatal or retried, it would delay or fail every first turn and every child start | `codex-rs/models-manager/` (`ensure_initialized`), `codex-rs/core/src/thread_manager/model_catalog.rs`, `codex-rs/app-server/src/models_refresh_worker.rs`, `codex-rs/model-provider/src/models_endpoint.rs` (`MODELS_REFRESH_TIMEOUT`) |
| `models_cache.json` name and location, its TTL and the version/identity checks that decide whether it is used | `buildCodexRunCommand` deletes `$CODEX_HOME/models_cache.json` before launch so every run starts from the bundled catalog; a renamed or relocated file would need the deletion to follow it | `codex-rs/models-manager/src/manager.rs` (`MODEL_CACHE_FILE`, `DEFAULT_MODEL_CACHE_TTL`, `try_load_cache`), `codex-rs/models-manager/src/cache.rs` (`load_fresh_file`) |
| `ConfigToml` keys and the `ReasoningEffort` enum | a renamed or removed key silently changes behaviour; `--strict-config` reports it | `codex-rs/config/src/config_toml.rs`, `codex-rs/protocol/src/openai_models.rs` |
| Project trust and `AGENTS.md` | the pinned untrusted entry must keep the repo's `.codex/` layer and its own `AGENTS.md` unloaded, and `$CODEX_HOME/AGENTS.md` must still load while the project is untrusted, or the bridge stops reaching the agent; at 0.170.0 exec also prints a stderr warning naming `codex exec --trust` whenever it disables the repo's `.codex/` layer, and the runner must never pass that flag | `codex-rs/exec/src/lib.rs` (`--trust`), `codex-rs/config/src/loader/mod.rs`, `codex-rs/core/src/agents_md.rs`, `codex-rs/codex-home/src/instructions/mod.rs` |
| JSONL event structs, rollout line types and rollout file naming | the stream parser and transcript extraction; a rollout line type missing from `codexRolloutEnvelopes` discards the whole transcript | `codex-rs/exec/src/exec_events.rs`, `codex-rs/history/src/rollout_payload.rs` (`RolloutItemWire`), `codex-rs/thread-store/src/local/helpers.rs` |
| Stderr warning markers (`dropping in-process server notification (queue full)`, `thread/items/list failed during turn completion`, `thread/items/list returned a repeated cursor during turn completion`, `thread/items/list returned an incomplete item during turn completion`, and the prefix `thread/read failed while backfilling turn items`), their log targets and levels, and the `RUST_LOG` filter (`error,opentelemetry_sdk=off,opentelemetry_otlp=off,codex_exec=warn,codex_app_server::in_process=warn`; `info` with debug) | `codexStderrDrops` and the debug-log counts match these literals; changed text, targets, levels or filter semantics can silently stop the dropped-notification and failed-backfill warnings | `codex-rs/exec/src/lib.rs` (backfill `warn!` calls, `EXEC_DEFAULT_LOG_FILTER`), `codex-rs/app-server/src/in_process.rs` (drop `warn!` call) |
| The multi-agent tool names (`multi_agent_v1*`, `collaboration*`, the bare V1 `spawn_agent`), the block contract (exit 2 with non-empty stderr blocks; a timeout kills the handler and lets the call through), `agent_id` and `agent_type` in a child's payload, the spawn arguments, and what a child start rereads (`hooks.json` and the role file) | the spawn guard's matcher, pass-through set, policy, digest set and deadline rest on them; a renamed tool is denied (loud), but a payload without `agent_id` or `agent_type`, a new model or effort argument, a changed `fork_turns` reading, a changed block contract or a child that rereads another file turns a deny into a pass | `codex-rs/core/src/tools/handlers/multi_agents_spec.rs`, `codex-rs/core/src/tools/handlers/multi_agents_v2/spawn.rs` (`SpawnAgentArgs::fork_mode`, which the hook's `_is_none_fork` mirrors), `codex-rs/core/src/tools/registry.rs` (`function_hook_tool_name`), `codex-rs/hooks/src/engine/command_runner.rs` (the timeout branch), `codex-rs/core/src/agent/role.rs` (the role file, read at spawn) |
| The bundled catalog's `multi_agent_version`, `default_reasoning_level` and `supported_reasoning_levels` entries, the version codex supplies to an entry that carries none, and the floor model (`codex debug models --bundled`; at 0.170.0 `gpt-5.6-luna` is the listed model that selects `v1` and defaults to `medium`, and `gpt-5.5` carries no version, which the `multi_agent` feature, on by default (deprecated at 0.170.0, still on), resolves to V1, and lists `low` to `xhigh`) | part two of the delegation gate, the child-model floor and the child-effort check rest on them: the floor must stay listed, or every delegating agent without `subagents.default` or `FULLSEND_CODEX_SUBAGENT_MODEL` fails Bootstrap, while the floor's own collaboration version matters only under a V2 parent, which delegates only while no child model selects V2 (moving luna to V2 would stop every V2 parent on the default child model from delegating); a bump that turns `multi_agent` off by default, or gives the null entry a version, changes which parents delegate; a changed level set changes which run efforts Bootstrap accepts; and the fixture `internal/runtime/testdata/codex/models-bundled-0.170.0.json` must be regenerated, never edited | `codex-rs/models-manager/models.json` in the bumped tag; regenerate the fixture with the one-liner in `codex_personas_test.go`'s `TestCodexCatalog` comment and run `go test ./internal/runtime/ -run 'TestCodexCatalog\|TestCodexParentCollabVersion\|TestCodexV2ChildModelReason\|TestResolveCodexChildModels_Effort'` |
| The `[agents]` keys codex reads (`enabled`, `max_concurrent_threads_per_session`, `max_depth`, `default_subagent_model`, `default_subagent_reasoning_effort`, and `[agents.<name>]` `description` and `config_file`) and the order of the child path: with no model argument a child takes `default_subagent_model` and, with no effort argument, `default_subagent_reasoning_effort`, else that model's catalog default; a role file applies after and its effort is checked against its own model | `codexAgentsBlock` writes the keys and Bootstrap checks the child efforts on that order; a renamed key or a changed order silently changes every child's model or effort | `codex-rs/config/src/config_toml.rs` (`AgentsToml`), `codex-rs/core/src/config/mod.rs`, `codex-rs/core/src/agent/child_config.rs` (`apply_requested_spawn_agent_model_overrides`, `apply_spawn_agent_role`), `codex-rs/core/src/agent/role.rs` |
| What writes a rollout under the sessions directory in an exec run, rollout naming and the date layout, creation at a child's first recorded item, a PreToolUse block returning before the tool handler, and spawn-slot reservation before thread creation | the disk side of the admission cross-check (the four facts are in `internal/runtime/testdata/codex/README.md`) | `codex-rs/core/src/tools/registry.rs`, `codex-rs/core/src/agent/control/spawn.rs`, `codex-rs/rollout/src/rollout_file_name.rs`, `codex-rs/features/src/lib.rs` (the memories default) |
| The `enabled`, `disable_direct_message`, `max_wait_timeout_ms`, `expose_spawn_agent_model_overrides` and `max_concurrent_threads_per_session` keys of the `[features.multi_agent_v2]` table (codex parses it with `deny_unknown_fields`) and how codex derives the V2 child cap: the table's own key, else `[agents] max_concurrent_threads_per_session + 1`, else 4, minus one at reservation | ADR 0159 keeps the four-child cap under `[agents]`; a changed derivation silently gives a V2 parent three or five children, and the runner renders the table on every run (`enabled`, plus `disable_direct_message`, `max_wait_timeout_ms` and `expose_spawn_agent_model_overrides` for an admitted V2 parent), so a renamed key fails the config of every run that renders it; a changed `collab_tools_enabled` changes which children of a V2 parent get the multi-agent tools (at 0.170.0 only a child whose own model selects V2), and the V2 spawn's backstop, a V2 parent delegating only while no child model selects V2 (`codexV2ChildModelReason`), rests on it | `codex-rs/core/src/config/mod.rs` (`resolve_multi_agent_v2_config`, `effective_agent_max_threads`), `codex-rs/features/src/feature_configs.rs` (`MultiAgentV2ConfigToml`), `codex-rs/core/src/tools/spec_plan.rs` (`collab_tools_enabled`), codex's test `multi_agent_v2_uses_agents_max_concurrent_threads_per_session` in `codex-rs/core/src/config/config_tests.rs` |
| The wait cap (`codexWaitTimeoutMaxMS`, 120000, #9657): the `max_wait_timeout_ms` key of `[features.multi_agent_v2]` (the table is `deny_unknown_fields`, so a renamed key fails config parsing), the V2 wait's check of `timeout_ms` against that max and the schema max it feeds, and V1's wait limits, which are constants with a max of 3600000 | on V2 the cap is Codex's own: the wait schema the parent reads carries the configured max and the wait returns an error to the model for a longer `timeout_ms`, so the parent waits again; the spawn guard passes a wait through unread (ADR 0126, ADR 0159). A renamed key fails the config of every run that renders the table with `disable_direct_message`; a V2 wait that stopped checking the max leaves only the dispatch note. V1 has no setting, its schema asks for longer waits, and the dispatch note's rule is the only cap there, so a changed V1 limit or wait default changes nothing the runner enforces | `codex-rs/core/src/config/mod.rs` (`max_wait_timeout_ms`, read in `resolve_multi_agent_v2_config` and validated in `load_config_with_layer_stack`), `codex-rs/core/src/tools/spec_plan.rs` (the V2 wait schema's max), `codex-rs/core/src/tools/handlers/multi_agents_v2/wait.rs` (the `timeout_ms` max check), `codex-rs/core/src/tools/handlers/multi_agents_common.rs` (V1's wait constants) |
| The V2 child-result path: `SubagentStop` runs in a thread-spawned child with `last_assistant_message`, the text that becomes its result, before the turn completes and `notify_parent_of_terminal_turn` queues the result to the parent; exit 2 with a non-empty stderr makes the child continue with that stderr as its prompt (an empty one is ignored and the message delivered), `continue: false` ends the child and delivers the message, and the result reaches the parent's next model request as an `agent_message` item, which codex sends only from a thread on V2: the feature table must keep putting every thread of the run on V2, whatever the child's model | the child-result gate (ADR 0159 decision 4) rests on it: re-check on every bump that `SubagentStop` still runs before the result is delivered, that a block still continues the child, and that the hook runs after a block still carry `stop_hook_active: true` for the rest of the turn; if either of the first two changes, a flagged result reaches the parent unchecked, and if the third does, a blocked child can retry through the chain | `codex-rs/core/src/session/turn.rs` (the stop-hook block), `codex-rs/core/src/hook_runtime.rs` (`run_turn_stop_hooks`), `codex-rs/hooks/src/events/stop.rs`, `codex-rs/core/src/agent/control/completion.rs`, `codex-rs/core/src/session/mod.rs` (`record_inter_agent_communication`); run `go test ./internal/runtime/ -run 'TestCodexAdapter_SubagentStopGate'` |


### Exact native Pi tool selections

`piToolsFor` preserves exact native tool names alongside built-in translation
and existing MCP selectors. Bootstrap installs `fullsend-tools.js`, records
native selections in the pinned manifest and includes the selector digest in
child integrity checks. Run checks the selector before and after environment
loading and before each retry. The selector loads after vetted extensions,
verifies native names and their source paths, restores the explicit active set
at session, agent and turn boundaries, and blocks calls outside the selection.
MCP patterns retain asynchronous registration and callable/active separation.
Children receive concrete callable and active intersections through the
runner-owned selector flag, alongside the same verified extension code.

`parseClaudeToolSpecs` keeps every `name(args)` entry other than `Bash(...)`
as written in `ToolArgSpecs`. pi's `--tools` selects tools by name, and the Pi
runtime reads arguments only on Bash (the first-token allowlist, advisory
unless `FULLSEND_PI_BASH_ALLOWLIST=enforce`). Pi Bootstrap sorts the entries
with `piToolArgSpecs`. One whose name is an exact native selection fails
Bootstrap, because it would grant the whole extension tool. Any other is
warned about and runs without its arguments, as it did before the warning
existed. That includes an `Agent(...)` type list: the Claude Code runtime
applies it (`claudeAgentDispatchAllowlist`), and the pi dispatcher has no such
check. `resolvePersonaModels` prints the same warning for a persona it
registers, leaving out `Agent(...)` and `Task(...)`, which a child never gets.
The other runtimes do not read `ToolArgSpecs`. Claude Code reads `tools:`
itself, and Codex has no native tool restriction. OpenCode goes by the name
alone (`openCodePermissionRecord`): a name it maps is allowed whole, with no
warning about the arguments, and a name it does not map is dropped with a
warning, as it is without arguments.

Run the offline pinned-Pi acceptance tests with `FULLSEND_TEST_PI_BIN` pointing
to Pi at `PI_VERSION` from `images/sandbox/Containerfile`:

```bash
node --test internal/runtime/pi_extension/fullsend-tools.test.mjs
```

Without the variable, the tests named `real Pi ...` are skipped. CI does not
skip them. On every pull request and merge-queue run, the `test` job in
`.github/workflows/lint.yml` installs that Pi version, sets
`FULLSEND_TEST_PI_BIN`, and runs `make script-test` and
`TestPiBootstrap_DirectMCPRealPi`. A pull request that changes `PI_VERSION`
runs them against the new version.
