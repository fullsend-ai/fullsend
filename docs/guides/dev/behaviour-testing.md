# Behaviour testing

End-to-end Gherkin tests under `e2e/behaviour/` validate **deterministic platform code** with inference removed. They are **orthogonal** to LLM and instruction testing in [testing-agents.md](../../problems/testing-agents.md).

| | Behaviour tests | LLM evals | Unit tests |
|---|-----------------|-----------|------------|
| **Target** | Platform workflows, sandbox, SCM | Prompts, models | Go functions |
| **Inference** | Dummy runtime | Real LLM | N/A |
| **Infrastructure** | GitHub emulator on pull requests; live GitHub + GHA in the merge queue and on `main` | Varies | None |

## When to add a behaviour test

Add one when a **user-visible workflow** must be verified end-to-end (dispatch → workflow → post-script → SCM state) and the assertion is **binary**. Prefer unit tests for pure Go logic.

Pull requests run the scenarios on a GitHub emulator, and the merge queue and
`main` run them on live GitHub. Write the scenario so it runs on the emulator,
which lets every pull request run it; see
[Adding a scenario](#adding-a-scenario).

## On a pull request

Every pull request runs the behaviour scenarios against the
[GitHub emulator](#running-against-a-github-emulator), from
[`behaviour-github-emulator.yml`](../../../.github/workflows/behaviour-github-emulator.yml).
The run needs no repository secrets.

### What runs, and what you see in Checks

- **`behaviour-github-emulator`** is the required check. It passes only when
  the 16 shard jobs, `behaviour-github-emulator (a)` to
  `behaviour-github-emulator (p)`, and the `behaviour-github-emulator
  (playback)` job all pass.
- **`behaviour-github-emulator (agents)`** runs the agents repository's suite
  against your change. It is advisory, not required: it shows whether a fullsend
  change breaks the agents suite.
- **`behaviour`** and **`playback`**, from `e2e.yml`, show as skipped. This is
  expected, and a skipped job still satisfies these required checks.

The live `behaviour` and `playback` suites run in the merge queue and on push
to `main`. The merge queue runs `behaviour-github-emulator` as well. To run the
live suites on a pull request before it is enqueued, see
[Run the live suites on a pull request](e2e-testing.md#run-the-live-suites-on-a-pull-request).

### When the check fails

1. Open the failed job. Find the failing scenario in the log of its main step:
   `Run behaviour features` for a shard, `Run the playback suite` or
   `Run the agents suite`.
2. Download the job's artifact from the **Artifacts** list on the run's
   summary page. Every job uploads it, whether it passed or failed.

   | Job | Artifact |
   |-----|----------|
   | A shard | `behaviour-github-emulator-logs-<shard>` (`a` to `p`, or `custom` for a [dispatch with features](#running-chosen-scenarios-in-ci)) |
   | Playback | `behaviour-github-emulator-logs-playback` |
   | Agents | `behaviour-github-emulator-logs-agents` |

   The `Upload logs` step in `behaviour-github-emulator.yml` lists the paths.
   Each artifact holds:

   - the run's `*.log` files: `bt-run.log` (the suite output),
     `stack/emulator.log` (the emulator) and `stack/runner-<n>.log` (one per
     emulator runner);
   - `phases.tsv`, with the time each phase of the job took;
   - `emulator-profile.json`, a profile of the emulator process. Only the
     shard artifacts hold it;
   - `bt-artifacts/`, the per-scenario output, such as
     `debug-scenario-<name>-<suffix>/failure-summary.txt` for a failed
     scenario;
   - `openshell-logs/`, the OpenShell logs of each agent run.
3. Decide whether the failure comes from your change or from the emulator.
   - It is likely an **emulator failure** when the emulator returns HTTP 4xx
     or 5xx for an API call that GitHub supports, or when a workflow job never
     starts because no emulator runner picks it up. Look for the call in
     `bt-run.log` and `stack/emulator.log`, and for the job in
     `stack/runner-<n>.log`.
   - Otherwise, treat it as a failure in the code under test. A scenario
     that fails on an assertion, or a fullsend command that exits with an
     error, usually points at the change.
4. Re-run the failed jobs once, with **Re-run failed jobs** on the run's
   summary page.
   Re-running needs write access to the repository. Without it, ask a
   maintainer to re-run the jobs, or push a new commit.
5. If the job fails again and the failure looks like an emulator bug, file an issue
   at <https://github.com/fullsend-ai/github-emulator/issues>. Include the
   run link, the scenario and the emulator log lines.

#### Troubleshooting

Each row is error text a failed run prints. `N.N` stands for the elapsed time in seconds.

| Error text | What it means | What to do |
|------------|---------------|------------|
| `behaviour suite failed with status 1: scenario failure (0 infrastructure, 1 scenario); report: .../failure-class.json` | A summary line. The counts say how many failed scenarios were classified as infrastructure and how many as scenario failures. | Scroll up to the `Error:` line under `Failed steps:` for the cause. |
| `harness agent "retro": workflow run 5 concluded with "failure" before producing artifact (url=https://ghemu.localhost/...)` | The agent's workflow ran on the emulator and failed. | Find the run's job in `stack/runner-<n>.log` and read the failing step. In past runs, the cause was in the change under test. |
| `harness agent "pr-ping" did not complete successfully; no recent workflow runs found after trigger time; no repository artifacts listed` | The trigger started no workflow run. | Look in `stack/emulator.log` for the event and the run. If the emulator answered HTTP 4xx or 5xx to an API that GitHub supports, the bug is likely in the emulator. |
| `"review" agent was not dispatched since <time>` | Playback: the expected agent dispatch did not happen. | Same checks as the row above. |
| `the emulator did not start: no answer after N.Ns (CI_STACK_START_TIMEOUT=120); last lines of /home/runner/work/_temp/bt-github-emulator/stack/emulator.log:` | The emulator was still starting when the 120 s start deadline ran out. No scenario ran. | In `stack/emulator.log`, each `Startup:` line gives the time one startup step took (app import, database init, admin user seed, SSH server). Use them to see which step was slow. Re-run the failed jobs once. If it happens again, file an emulator issue with the log lines and the `Startup:` lines. |
| `port 9443 is already in use, so the emulator cannot listen on 0.0.0.0:9443; listeners on port 9443:` | The emulator listens on port 9443, and NAT rules forward port 443 to it. Another process already held port 9443, so the emulator didn't start. No scenario ran. If another process takes the port while the emulator starts, `ci-stack.sh` launches the emulator again, up to 3 launches in all. If the port stays in use, it prints `the emulator did not start: port 9443 stayed in use after N launch(es) in N.Ns, so it could not listen on 0.0.0.0:9443; listeners on port 9443:` instead. | Re-run the failed jobs once. If it happens again, file an issue in this repository with the lines below the message: each listener on port 9443 and, where `ss` can name it, its process. `EMU_LISTEN_PORT` in `e2e/behaviour/github-emulator/run-job.sh` sets the port. |
| `the emulator did not start: it exited after N.Ns; last lines of /home/runner/work/_temp/bt-github-emulator/stack/emulator.log:` | The emulator process exited before it answered. No scenario ran. | Read the log lines printed below the message for the error. File an emulator issue with those log lines. |
| `! [remote rejected] HEAD -> main (shallow update not allowed)` | The agents job pushes its checkout into the emulator, and the checkout was shallow. | Only seen when editing the workflow: the agents checkout needs `fetch-depth: 0`. |

To run the job yourself, see
[Running the emulator job on a VM](#running-the-emulator-job-on-a-vm).
For the emulator version the job uses, see
[Moving to a new emulator release](#moving-to-a-new-emulator-release).

### Running chosen scenarios in CI

`behaviour-github-emulator.yml` has a `workflow_dispatch` trigger with three
inputs:

| Input | Meaning |
|-------|---------|
| `features` | Space-separated feature paths under `e2e/behaviour`, each with an optional `:line`. They run as one shard named `custom`, and the playback and agents jobs are skipped. Empty runs the 16 shards, playback and agents. |
| `workers` | Scenarios run in parallel: the slot pool size and the godog concurrency. Empty uses the shard's value from `shards.txt`, or `DEFAULT_WORKERS` (2) with `features`. |
| `runners` | Real `actions/runner` processes on the emulator. Empty uses the shard's value from `shards.txt`, or `DEFAULT_RUNNERS` (4) with `features`. |

Dispatching needs write access to the repository that runs the workflow. The job
uses no repository secrets, so it runs the same way in your own fork:

1. Sync your fork's default branch with `fullsend-ai/fullsend`, for example
   with `gh repo sync <your-user>/fullsend`. GitHub only dispatches a workflow
   that exists on the default branch. If the fork's **Actions** tab asks you
   to enable workflows, enable them.
2. Push your branch to your fork.
3. Dispatch it there. With write access to `fullsend-ai/fullsend`, you can
   also pass `--repo fullsend-ai/fullsend` with a branch in that repository.

   ```console
   $ gh workflow run behaviour-github-emulator.yml --repo <your-user>/fullsend \
       --ref <your-branch> -f features=features/triage/triage.feature
   https://github.com/<your-user>/fullsend/actions/runs/<run-id>
   ```

The run has a `behaviour-github-emulator (custom)` job, and the playback and
agents jobs show as skipped. In the run above, the custom job's log ended
with `1 scenarios (1 passed)`. `gh workflow run` prints the run URL.

### Adding a scenario

Prefer a scenario that uses the dummy runtime, with no real model, and runs on
the emulator, so every pull request runs it. List it in
`e2e/behaviour/github-emulator/shards.txt` (see
[Checklist for new scenarios](#checklist-for-new-scenarios)).

If the emulator lacks a GitHub behaviour that the scenario needs, add that
behaviour to the emulator. Do not list the scenario in
`e2e/behaviour/github-emulator/not-sharded.txt` for that reason. The
emulator's
[CONTRIBUTING.md](https://github.com/fullsend-ai/github-emulator/blob/main/CONTRIBUTING.md)
and
[development guide](https://github.com/fullsend-ai/github-emulator/blob/main/docs/guides/development.md)
describe how to change it. `not-sharded.txt` is for scenarios that cannot run
on the emulator for another reason, such as a real model behind a
`@requires:capability:` tag.

## Layout

Shared framework (importable by external repos):

```
pkg/behaviourtest/   # RunSuite public entry (build tag: behaviour);
                     # RunPlaybackSuite public entry (build tag: playback)
  world/             # Scenario state
  steps/             # Step definitions + CleanupScenario
  artifacts/         # Artifact lookup helpers
  drivers/           # SCM, CI, env, install interfaces + v1 impls
  suite/             # InitScenario (tags, hooks, step registration)
  failclass/         # Failure classification: infrastructure vs scenario
  retryselect/       # Feature paths for an infra retry: the failed scenarios
```

In-repo live-test infrastructure (not a public API):

```
internal/e2etest/          # Org pool, CLI runner, cleanup
internal/behaviourfail/    # Infrastructure-failure marker + shared recorder
```

`failclass` is the composite classifier; `internal/behaviourfail` is its
stdlib-only marker leaf, which the producers of context-dependent failures
(`drivers/install`, `internal/e2etest`) mark errors with and which holds the
run's shared failure recorder. See [Failure classification and
infrastructure retry](#failure-classification-and-infrastructure-retry).

In-repo runner and scenarios:

```
e2e/behaviour/
  features/          # Portable Gherkin scenarios
  fixtures/          # Static content for write_fixture ops
  suite_test.go      # Thin RunSuite caller (build tag: behaviour)
  playback_suite_test.go  # Thin RunPlaybackSuite caller (build tag: playback)
```

## Writing scenarios

Describe **user-visible behaviour** only. Do not encode SCM vendor, CI platform, or install mode in feature files.

### Dummy agent tables

```gherkin
Given a dummy agent that would:
  | description      | op            | args                                                      |
  | Emit triage JSON | write_fixture | output/agent-result.json, fixtures/triage/sufficient.json |
```

| Column | Meaning |
|--------|---------|
| `description` | Human label matched by assertion steps |
| `op` | `read_file`, `url_get`, `write_fixture`, `assert_env`, `assert_not_jwt`, `assert_file`, `assert_json`, `assert_jq`, `checkout_branch`, `http_probe`, `wait` |
| `args` | Op-specific; see below |
| `expect` | Optional. `fail` marks a step the scenario expects to fail, such as a fetch the sandbox blocks. The failure is still recorded for `the agent will fail to ...`, but it does not make the agent exit non-zero, so the run still succeeds. |

Every op that runs a command in the sandbox (all of the above except
`write_fixture` and `wait`) first reads the harness environment from the
sandbox `.env`, the same way an agent launch reads it. The command therefore
sees the `env.sandbox` values, the `.env.d` files from `host_files` and the
runner's `PATH`. If `.env` or a file it names cannot be read, the op fails with
`loading the harness environment failed` and the loader's error.

**`assert_not_jwt`:** `VAR` — succeeds when the sandbox variable `VAR` is set and does not hold a JWT (three base64url segments, the first starting `eyJ`). When its value is an absolute path to a readable file, as `INFERENCE_GATEWAY_TOKEN_FILE` is, the file must not hold one either. Use it to check that a credential reached the sandbox only as a placeholder.

**`wait`:** `SECONDS` — sleeps for a whole number of seconds (1 to 1200) between the ops before and after it, for example to outlast a credential's lifetime before probing again.

**`http_probe`:** `METHOD URL HEADER_ENV [BODY]` — `GET` or `POST` (body only with `POST`), sent through `node` from inside the sandbox with `Authorization: Bearer $HEADER_ENV`. `HEADER_ENV` must be `INFERENCE_GATEWAY_API_KEY` or `OPENAI_API_KEY`, the variables that hold OpenShell credential placeholders, so a scenario cannot send any other sandbox variable to a host of its choosing. `<gateway>` expands to `E2E_INFERENCE_GATEWAY_URL`. The HTTP status and the first 4 KiB of the response body are recorded in `behaviour-results.json` (the body is read only up to that limit); JWT-shaped substrings in the body are replaced by `<redacted-jwt>` and `body_had_jwt` records that one was there. The op succeeds only on a 2xx. Assert with `the agent's probe "<description>" returned HTTP <code>` and `... response contains|does not contain "<text>"`; a needle starting with `eyJ` also matches a redacted JWT. `features/runtime/inference-gateway-api-key.feature` runs the gateway's `api-key` mode (ADR 0138): `the test inference gateway is configured for the repository with an API key` commits `url` and `auth: api-key`, and the probe asserts that the echo upstream reports `STUB_KEY`, the gateway's own credential: a positive check, since the runner redacts the test key from the recorded results. It is gated on `inference-gateway-api-key` and skips when `E2E_INFERENCE_GATEWAY_TEST_KEY` is unset. The key must be authorised for the `echo` model only. The step sets it as the leased repository's `FULLSEND_INFERENCE_GATEWAY_API_KEY` secret, which the reusable workflow passes to the runner, and scenario cleanup deletes it, so the pool holds no standing key. Each gateway scenario starts with `the test inference gateway is available` (or `... available with an API key`), which skips before a repository is leased when the settings are unset, so runs without them spend no API calls on the gateway scenarios.

**`assert_jq`:** `path, jq_filter` — runs `jq -e` with the filter (everything after the first comma) on the JSON file at `path`, relative to the sandbox workspace, and succeeds when the last output is neither `false` nor `null`. Use it where `assert_json`'s dotted field path is not enough, such as `any(.personas[]; .path == "sub-agents/security.md")` against `.fullsend/personas.json`. Filters that read the environment, other inputs or modules are refused. Write a `|` inside a table cell as `\|`.

**`write_fixture`:** `dest_path, fixtures/...` — content lives in `e2e/behaviour/fixtures/`, embedded in the committed scenario script at `.fullsend/behaviour/current-scenario.yaml`.

**`checkout_branch`:** a single regex-validated branch name. Code and fix sandboxes cannot fetch git objects from the forge, so all remote access runs on the runner, against the host copy of the target repository and its `origin`; no sandbox policy is widened. The runner probes `refs/heads/<name>` with `git ls-remote --exit-code`. When the ref exists, the runner fetches it into a runner-private ref (`refs/fullsend-behaviour/heads/<name>`, deleted afterwards, so the runner's own branches are untouched), writes a `git bundle` of it, and uploads the bundle into the sandbox. The sandbox fetches the bundle and bases the branch on `FETCH_HEAD` (so the branch carries that ref's commits), then removes the bundle. When the ref is absent, the branch is based on the sandbox's current `HEAD`. Any other probe failure (network, auth) fails the op instead of silently falling back. Every failure message includes git's own stderr, from the runner and from the sandbox. The op then records one marker commit on the branch so the applier post-script has content to push — and so a wrongful push moves the target branch tip, giving `branch ... is unchanged` assertions something to detect. Deliberately a narrow capability — not a general shell op — and agent-agnostic: it works in any sandbox whose target repository has an `origin`, code or fix.

The `<issue>` placeholder expands to the scenario's issue number in `checkout_branch` args (only that op) and in the branch step definitions' branch names and head-branch patterns; order the `an issue` step before any step using it.

`write_fixture` content also expands three placeholders when the dummy-agent Given step reads the fixture: `<issue>` becomes the scenario's issue number, `<repo>` becomes the leased repository as `owner/name`, and `<pr_head_sha>` becomes the scenario pull request's head SHA. Use them for agent results that must name the scenario's own issue, repository or commit, such as a retro `target_repo` or a review result's `head_sha`, since all three change on every run. A review fixture needs `<pr_head_sha>` to request changes, because the review post-script turns a result for any other SHA into a stale-head notice. Put the dummy-agent step after `an issue` when a fixture uses `<issue>`, and after a pull request step when it uses `<pr_head_sha>`; otherwise the Given step fails. The head SHA is read once, so a later push to the pull request makes the fixture stale. The expansion applies only to `write_fixture` content: not to its paths, other ops' args, or `{{fixture:...}}` inlined into an agent file.

### Assertion steps

Each assertion verifies immediately against workflow artifacts. If the triage workflow has not been waited on yet, the step waits for completion and downloads artifacts first (same as `Then the triage workflow completes successfully`).

```gherkin
Then the agent will succeed to Emit triage JSON
And the agent will fail to Search for foo
And the agent will output issues.out with:
  """
  expected content
  """
```

`Then the harness "<agent>" workflow logs contain "<text>"` (or `... do not contain "<text>"`) searches the harness workflow's job logs. A `do not contain` check fails when the log snapshot is incomplete or the poll window ended with no log output, rather than passing on missing data. `Then the harness "<agent>" workflow logs register persona "<name>" and not "<other>"` reads only the block of `subagents: <name> → <model>` lines pi prints when it registers personas: the block must be found with an ordinary log line on both sides, must list `<name>` and must not list `<other>`, so a job log truncated elsewhere does not fail it. `Given the repository allows remote resources from "<prefix>"` adds a prefix to the leased repository's `.fullsend/config.yaml` `allowed_remote_resources` for the scenario, so a custom harness can fetch URL skills; see `features/runtime/skill-overrides.feature`.

### Runtime steps

Every scenario runs the stage under the dummy runtime selected at install time (`github setup … --runtime dummy`). The runtime layer gets two kinds of coverage without leasing extra repos or adding wall time:

- **Core (every run):** `Then the run selected the "dummy" runtime` reads the `runtime` field the runner writes into `metrics.json`, proving the repo's `.fullsend/config.yaml` `runtime:` reached backend selection (or `config.base.yaml` when `BEHAVIOUR_CONFIG_PRESET` supplied a preset). Use it in one representative scenario per stage; the artifact is already downloaded for the other assertions.
- **Runtime-specific (gated):** `Given the repository runtime is "<name>"`
  commits `runtime: <name>` to the leased repo's config for this scenario only
  (CleanupScenario restores `dummy` — slots are reused, so never set it any
  other way; the step refuses if the slot is not on `dummy` to begin with). The
  custom-harness step commits only a placeholder for a relative `agent:` path,
  which a real runtime cannot act on, so follow it with the agent step for the
  runtime under test (`And a pi agent "<name>" defined as:`, `And a codex agent
  "<name>" defined as:`, `And a claude agent "<name>" defined as:` — all commit
  the same file) and a docstring holding the full agent file (frontmatter +
  body) — `{{fixture:fixtures/<stage>/<file>.json}}` inlines a result fixture so
  the model has a concrete, deterministic file to write (the custom harness
  carries no post-script, so nothing validates it; the assertions are on the
  transcript and metrics). Then the scenario dispatches the harness and asserts
  on artifacts: `the run selected the "pi" runtime`, `the pi session transcript
  records at least one tool call` (the agent used a tool through pi; with
  security enabled the run refuses to start without the intact hook adapter, so
  the call was mediated by it — the step does not inspect hook output), `the run
  metrics report tokens`, and `the run used model "<id>" without a fallback`
  (the `model` in `metrics.json` is exactly that bare id, `fallback_from` is
  empty and a turn was recorded, so the alias reached a model the project serves
  without falling back). Such scenarios cost a real model run on the pool repo's
  repo-scoped Vertex WIF and must be tagged
  `@requires:capability:runtime-<name>` so they only run where the runner
  declares the capability; `make behaviour-test` declares `runtime-pi`,
  `inference-gateway`, `inference-gateway-api-key` and
  `runner-secret-overlay-guard` by default (the two gateway capabilities and
  `runner-secret-overlay-guard` reach no real model; see [Wiring it into the
  behaviour tests](e2e-testing.md#wiring-it-into-the-behaviour-tests)) (a
  `Makefile` variable, so a change adding a gated scenario exercises it on its
  own `e2e.yml` run in the merge queue); `BEHAVIOUR_CAPABILITIES= make
  behaviour-test` skips them. See `features/runtime/pi.feature`.
  `features/runtime/pi-openai.feature` is the same shape on
  `openai/gpt-5.6-luna` with the `openai` provider instead of Vertex host files;
  it is gated on `runtime-pi-openai`, which is **not** declared by default
  because it needs an OpenAI organization mapped to the pool repositories plus
  their `FULLSEND_OPENAI_*` variables ([OpenAI Workload
  Identity](../infrastructure/openai-workload-identity.md)).
  `features/runtime/codex-openai.feature` is that same shape on the codex
  runtime — `And a codex agent "<name>" defined as:` for the agent, and `the
  codex output stream records at least one tool call`, which reads the tee'd
  `codex exec --json` stream (`output.jsonl`) rather than a session transcript.
  It is gated on `runtime-codex-openai` for the same reason, and codex has no
  direct Vertex path, so — unlike pi, whose `runtime-pi` scenario runs on every
  job — codex has **no default behaviour coverage at all** until that
  organization exists; its evidence until then is unit tests, recorded fixtures,
  local smoke runs and the on-demand `runtime-codex-gateway` scenario.
  `features/runtime/codex-gateway.feature` is the same codex shape on a
  `gateway/` model through the test inference gateway (ADR 0137), pinned to
  `gateway/gpt-oss-120b`, which the test gateway serves on Responses (codex
  speaks nothing else, and fullsend renders no model catalog for it, so the id
  is pinned). Its token step is `the run metrics report tokens unless the
  requested model is "gateway/gpt-oss-120b"`: on the test gateway that model's
  usage arrives after the finish chunk, so codex records 0 tokens, and the step
  requires a recorded turn instead (the workflow and tool-call steps prove the
  model answered). It is gated on `runtime-codex-gateway`, also undeclared by
  default, because it costs a real model run on the test gateway's own Vertex
  service account. `features/runtime/claude-gateway.feature` runs Claude Code on
  `gateway/claude-haiku-5-5` through the test inference gateway in the `oidc`
  mode (no model list, no Vertex host files) and asserts the runtime and token
  metrics. It is gated on `runtime-claude-gateway`, which is **not** declared by
  default, skips when `E2E_INFERENCE_GATEWAY_URL` is unset, and should run
  against a sandbox image built from main.
- **Per-agent (every run):** `Given the repository agents are configured with:` with a YAML docstring (`triage:\n  runtime: dummy`) sets runtime/model/effort/trigger on the leased repo's `agents:` entries (a name-only entry for a built-in, the sourced entry for a custom agent; only the settings given change) — validated the way `fullsend run` validates them — and CleanupScenario restores the pre-scenario `agents:` list. Pair it with `the repository runtime is "<real runtime>"` and pin every agent the scenario can dispatch (triage hands off to `code` via `fs:code:ready`) back to `dummy`, then assert `the run selected the "dummy" runtime from "agents.triage"`, which also checks `runtime_source` in `metrics.json` ends with that entry — proof the per-agent entry decided, at dummy cost. The gated second scenario in the same file leaves the repo on `dummy` and puts one custom agent on pi with `model: haiku` from its entry (the harness says `opus`); `the run requested model "haiku" from "agents.<name>" and the provider reported a "haiku" model` checks `requested_model`, `override_source`, the reported `model` and `num_turns` in `metrics.json`. See `features/runtime/agent-settings.feature`.

Do not add runtime coverage behind new `fullsend admin` flags. Use the repository config steps above.

### Branch assertion steps

For scenarios that drive a run through the post-scripts to a real push,
`pkg/behaviourtest/steps/branch.go` adds SCM-level assertions. Record a
branch tip before the run to assert it did not move afterwards:

```gherkin
Given an open pull request on branch "agent/990000099-decoy"
And the tip of branch "agent/990000099-decoy" is recorded
...
Then the pull request head branch matches "agent/<issue>-.*"
And branch "agent/990000099-decoy" is unchanged
```

`the pull request head branch matches` asserts exactly **one** open PR
head matches the pattern. The pattern is a Go regular expression,
anchored on both ends by the step — a literal `.` in a branch name must
be escaped, and a pattern that could also match a fixture branch (e.g. a
decoy inside the `agent/` namespace) makes the step fail as ambiguous.
The matched PR becomes the scenario's pull request, so the
[forge-state steps](#forge-state-assertion-steps) that follow read the
agent's PR rather than a fixture PR opened earlier.

`branch "<name>" has advanced` is the counterpart of `is unchanged`: it
passes only when the tip moved since it was recorded, for example because
an agent pushed to the branch.

For fail-closed paths there is a failure counterpart, asserted against
the run conclusion plus the post-script's failure comment on the
scenario PR:

```gherkin
Then the harness "fix" workflow fails reporting "Refusing to push"
```

Pick a stable fragment of the failure-comment contract (the category
label headline or a fixed detail phrase). No shipped scenario uses this
step yet; it is unit-tested.

### Runner secret steps

`pkg/behaviourtest/steps/runner_secrets.go` covers runner secrets
([ADR 0136](../../ADRs/0136-runner-secrets-through-one-stored-secret.md)).

`the repository has the runner secret "<NAME>"` sets the leased
repository's `FULLSEND_GITHUB_RUNNER_SECRETS` secret. The secret holds one
object with `<NAME>` and a random value. The step registers the value for
redaction, and scenario cleanup deletes the secret. Call the step once per
scenario: a second call is an error. Runner secrets reach a run through this
one secret, which exists on GitHub only, so tag these scenarios
`@skip:gitlab`.

`the harness "<agent>" workflow fails with "<text>" in its logs` waits for
the agent's harness run to fail. It then looks for the text in the run's
workflow logs. Use it when a run fails before a post-script can comment,
for example when `fullsend run` refuses the harness at load.

Logs fetched right after a run completes can come back unusable. The cause
is unknown. The step fetches again when a fetch fails, the logs are empty
or they hold a fetch-failure note. It waits 5 seconds after each fetch and
keeps trying for up to a minute. The last fetch can start up to 5 seconds
after that minute and take up to 30 seconds. When the text is missing, the error
names the cause: the logs could not be fetched, were empty or were
incomplete. A log-fetch problem then reads as a fetch problem, not as a
wrong result.

`the harness "<agent>" workflow logs contain "<text>"` checks the logs of a
run that succeeds. It fetches unusable logs again in the same way.

`features/dispatch/runner-secret-overlay-guard.feature` uses these steps.
Its refused scenario gives an overlay that references the runner secret
and reads a shadowed `.event`, and expects the run to fail with the guard
error. Its allowed scenario guards the same overlay on `runtime.forge`. It
expects the run to complete and its logs to contain "Runner secrets", which
shows the secret reached the run.

The `@requires:capability:runner-secret-overlay-guard` tag gates the refused
scenario; the capability is declared in the Makefile's
`BEHAVIOUR_CAPABILITIES`, so it runs in the default suite, and
`BEHAVIOUR_CAPABILITIES=` still skips it on demand.

### Forge-state assertion steps

`pkg/behaviourtest/steps/forge_state.go` asserts what agent post-scripts
leave on the forge. Agent behaviour scenarios in `fullsend-ai/agents` use
these steps through `go.mod`. Each step is a single forge read. Transient
errors are retried with the suite's retry helper (`cleanupRetry`), but no
step polls. Assert after `the harness "<agent>" workflow completes
successfully`, because by then the post-script has written to the forge.
"The issue" is the scenario's issue. "The pull request" is the
scenario's pull request: the one a Given step opened, or the agent's PR
once `the pull request head branch matches` has found it.

| Step | Passes when |
|------|-------------|
| `the issue has label "<label>"` | The issue carries the label |
| `the issue does not have label "<label>"` | The issue does not carry the label |
| `the pull request has label "<label>"` | The pull request carries the label |
| `the pull request does not have label "<label>"` | The pull request does not carry the label |
| `the issue has been closed as "<reason>"` | The issue is closed with state reason `completed`, `not_planned` or `duplicate` |
| `the pull request has been closed` | The pull request is closed, merged or not |
| `a comment on the issue contains "<text>"` | Some issue comment contains the text, such as a sticky marker like `<!-- fullsend:agent-status:` |
| `a comment on the pull request contains "<text>"` | Some pull request comment contains the text |
| `no comment on the issue contains "<text>"` | No comment on the issue contains the text — the inverse of `a comment on the issue contains`, pinning that a re-run appended its result without folding anything into the earlier comments (`no comment on the pull request contains "<text>"` is the pull-request form) |
| `the issue has <n> comments containing "<text>"` | Exactly <n> comments on the issue contain the text |
| `the last comment on the issue contains "<text>"` | The last (newest) comment on the issue contains the text |
| `the last comment on the issue containing "<marker>" contains "<text>"` | The newest comment on the issue carrying the marker (an agent's result marker) contains the text |
| `a comment on the issue other than the last contains "<text>"` | Some comment before the last on the issue contains the text |
| `the pull request has <n> visible comments containing "<text>"` | Exactly <n> comments on the pull request contain the text and are not minimized (issue form: `the issue has <n> visible comments containing "<text>"`). Requires an SCM driver that implements the optional `scm.CommentMinimizedReader`. The GitHub driver does. |
| `every comment on the pull request containing "<text>" other than the last is minimized` | At least two comments on the pull request contain the text, all of them except the newest are minimized, and the newest is not. This is what an agent re-run leaves behind (issue form: `every comment on the issue containing ...`). Requires `scm.CommentMinimizedReader`. |
| `the pull request body contains "<text>"` | The PR body contains the text. `<issue>` expands, so `"Closes #<issue>"` checks the closing reference |
| `an issue with label "<label>" and title containing "<text>" exists` | An open issue other than the scenario's own carries the label and has a matching title, such as an issue an agent filed. `<issue>` expands; use it in the title so a leftover from an earlier run cannot match. The matched issue is closed at cleanup |

The Then wording `the pull request has been closed` is kept apart from
the When step `the pull request is closed`, which closes it, so godog
matching stays unambiguous.

Pull requests are read through the issue endpoints, which serve pull
requests as issues on GitHub. The existing pull request label and close
steps write through the same endpoints. GitLab numbers merge requests
apart from issues, so tag scenarios that use the pull request steps
`@skip:gitlab`. Only GitHub reports a close reason, so `has been closed
as` fails on other forges.

Two Given steps set up pull requests for these scenarios:

- `the write actor opens a pull request linked to the issue` opens the
  write actor's PR with `Closes #<issue>` in its body. Only the write
  actor can push a branch to the test repository. Order `an issue`
  before it.
- `a pull request that changes "<path>"` opens a PR, as the e2e
  installation identity, whose one commit writes `<path>` (for example
  `scripts/x.sh`) instead of the default `behaviour/pr.txt`. Its branch
  and PR are cleaned up with the scenario.

### Compatibility tags

Use tags only for **exceptions** when a backend cannot run a scenario yet, such as `@skip:gitlab`. Untagged scenarios run everywhere applicable.

`@requires:capability:<name>` gates scenarios that assert behavior only present past a dependency version (e.g. an agents-repo release). Such scenarios are skipped unless the runner declares the capability in the comma-separated `BEHAVIOUR_CAPABILITIES` env var:

```bash
BEHAVIOUR_CAPABILITIES=applier-branch-namespace make behaviour-test
```

This keeps CI green until the dependency ships; flip the capability on (locally or in the CI env) once the pinned dependency includes the behavior.

### Tags that the compatibility matrix reads

`make generate-compat-matrix` generates the [platform compatibility
page](../../reference/platform-compatibility.md) from the feature files and the
driver table in `pkg/behaviourtest/platforms.go`.
`TestPlatformCompatibilityDocUpToDate` (run by
`go test ./pkg/behaviourtest/compatmatrix/...`) fails when the committed page
is out of date, so regenerate it whenever you change a tag, add a scenario,
change a driver or change a CI capability list. The generator reads these tags:

- `@skip:<platform>` marks a known gap on one platform, and `@skip:per-repo`
  marks one on every platform. The generator rejects any other value. Platform
  keys are `github`, `gitlab` and `forgejo` in the forge layer, and `github`,
  `gitlab` and `jira` in the work-item tracker layer. The suite itself honours
  only `@skip:gitlab` (and `@skip:per-repo`); the other keys affect the page
  only.
- `@only:<platform>` limits a scenario to one platform, such as `@only:jira` on
  the Jira poller features. Other platforms of the layer show "not applicable".
  A mock driver, such as the Jira mock, runs only the scenarios tagged
  `@only:<platform>` with its own platform key, so every other scenario shows
  "no driver" for that platform.
- `@layer:forge` or `@layer:tracker` sets the layer of a whole feature. Put it
  on the line above `Feature:`; the generator rejects it on a scenario or rule.
  Features under `code/`, `review/`, `runtime/` and `platform/` default to the
  forge layer, and features under `triage/` and `actors/` default to the tracker
  layer. `dispatch/` mixes both layers, so every feature there needs a `@layer`
  tag. The generator fails on a feature in a new directory until you add the
  directory to `areaLayers` in `pkg/behaviourtest/compatmatrix/compatmatrix.go`.
- `@requires:capability:<name>` and `@playback` appear in the page's Gate
  column. A scenario that needs a capability no CI job declares shows "not run
  in CI". The generator reads the declared capabilities from the
  `BEHAVIOUR_CAPABILITIES` default in the `Makefile` and the
  `BEHAVIOUR_CAPABILITIES` and `DEFAULT_CAPABILITIES` values in
  `.github/workflows`, so regenerate the page when you change one.

The suite ignores `@only` and `@layer` tags at run time. When you add a driver
to `newSCMDriver` or `newCIDriver`, add its entry to
`pkg/behaviourtest/platforms.go`; `TestPlatformsCoverDriverSelection` fails
until you do. Mark a platform `DriverReal` only when the runner config accepts
its drivers; `TestRealPlatformsPassRunnerValidation` checks this.

## Fixture authoring

Every scenario that dispatches an agent stage must include a `write_fixture` row emitting `output/agent-result.json` with content that conforms to the stage's result schema. The harness post-script validates this file before performing any post-processing (labelling, commenting, PR creation). If the fixture is missing or invalid, the harness fails with `Validation failed: FAIL: output/agent-result.json not found`.

### Checklist for new scenarios

Before merging a scenario that dispatches an agent stage:

1. Identify the agent **role** (triage, code, review, fix, retro, prioritize). The role determines which result schema applies.
2. Create a fixture JSON file under `e2e/behaviour/fixtures/<stage>/` that satisfies the corresponding schema at `schemas/<stage>-result.schema.json` (scaffolded into target repos under `internal/scaffold/fullsend-repo/schemas/`).
3. Add a `write_fixture` row to the dummy agent table:
   ```
   | Emit <stage> JSON | write_fixture | output/agent-result.json, fixtures/<stage>/<name>.json |
   ```
4. Add an assertion step to verify the fixture was written:
   ```gherkin
   And the agent will succeed to Emit <stage> JSON
   ```
5. Verify that fixture field values satisfy downstream CLI validation, not just the JSON schema. For example, `head_sha` in `review-result` must be a full-length 40-character hex SHA (`abcdef0123456789abcdef0123456789abcdef01`), not a short prefix.
6. List the scenario in `e2e/behaviour/github-emulator/shards.txt`, or in
   `e2e/behaviour/github-emulator/not-sharded.txt` with the reason it cannot
   run on the emulator (see [Adding a scenario](#adding-a-scenario)).
   `e2e/behaviour/shards_test.go` fails when a scenario is in neither list.
   It has no build tag, so plain `go test` runs it:
   ```console
   $ go test ./e2e/behaviour/
   ok  	github.com/fullsend-ai/fullsend/e2e/behaviour	0.026s
   ```

### Fixture inventory

Existing fixtures under `e2e/behaviour/fixtures/`:

| Fixture | Target schema | Purpose |
|---------|---------------|---------|
| `triage/sufficient.json` | `triage-result.schema.json` | Triage stage result with `action: "sufficient"` |
| `dispatch/ok.json` | _(none — dispatch proof)_ | Lightweight proof-of-execution marker for dispatch scenarios |
| `review/comment.json` | `review-result.schema.json` | Review stage result with `action: "comment"` |
| `code/implemented.json` | `code-result.schema.json` | Code stage result targeting the default branch |

The `dispatch/ok.json` fixture is not emitted as `output/agent-result.json` — it is used for auxiliary proof-of-execution files (e.g., `output/bash-routing-ok.json`). Scenarios that dispatch a **real agent stage** (triage, review, code, fix) must emit a schema-valid fixture to `output/agent-result.json`.

### Adding a fixture for a new stage

To add a fixture for a stage that does not yet have one (e.g., code or fix):

1. Read the stage's result schema under `internal/scaffold/fullsend-repo/schemas/<stage>-result.schema.json`.
2. Copy the closest existing fixture and adapt it to satisfy the new schema's `required` fields and `additionalProperties: false` constraint.
3. Populate field values with plausible test data. Pay attention to:
   - **String patterns** — schemas may enforce regex patterns (e.g., `repo` must match `^[^/]+/[^/]+$`).
   - **Conditional requirements** — some schemas use `allOf`/`if`/`then` to require extra fields depending on the `action` value (e.g., `review-result` requires `head_sha` and `body` when `action` is `"comment"`).
   - **Downstream validation** — the harness post-script may apply stricter checks than the schema. For example, SHAs must be full-length hex, not truncated.
4. Place the fixture in `e2e/behaviour/fixtures/<stage>/<name>.json`.
5. Reference it in your scenario's dummy agent table with a `write_fixture` row targeting `output/agent-result.json`.

**Example:** The fork-bash-routing scenario dispatches a review agent, so it emits `review/comment.json` as the agent result:

```gherkin
Given a dummy agent that would:
  | description          | op            | args                                                       |
  | Prove bash routing   | write_fixture | output/bash-routing-ok.json, fixtures/dispatch/ok.json     |
  | Emit review JSON     | write_fixture | output/agent-result.json, fixtures/review/comment.json     |
```

The first row proves execution via an auxiliary file; the second row emits the schema-valid `agent-result.json` that the harness post-script requires.

## Prerequisites

The procedures in this guide need the following before the first step. Items
marked "(live suite only)" are not needed for an emulator run, which creates
its own credentials (see
[Running against a GitHub emulator](#running-against-a-github-emulator)).

- **Go toolchain.** The repo's Go version (see `go.mod`), used by the
  `make behaviour-test`, `make playback-test`, and
  `make behaviour-test-unit` targets.
- **`jq`.** `scripts/run-with-infra-retry.sh` reads the failure-class
  report with `jq` when deciding whether a failed attempt can be retried.
- **GitHub credentials (live suite only).** Locally, `gh auth login` or export
  `GH_TOKEN`/`GITHUB_TOKEN` with access to the `halfsend` org pool. In
  CI, the suite mints per-org tokens through the mint service
  (`id-token: write` and `ACTIONS_ID_TOKEN_REQUEST_URL`).
- **Driver credentials (live suite only).** The install factories read the role PEM files
  (`TEST_*_PEM`) and Cloudflare credentials (`TEST_CLOUDFLARE_*`), and
  `E2E_GCP_*` configures the GCP side, as described in
  [Running the playback suite in CI](#running-the-playback-suite-in-ci).
- **Sandbox image.** Scenario runtimes run in `fullsend-sandbox:latest`,
  pulled by the install driver.
- **Artifact directory.** Set `BEHAVIOUR_ARTIFACT_DIR` to choose where
  `failure-class.json` and debug artifacts land (mode `0600`); without
  it the retry wrapper falls back to `BEHAVIOUR_FAILURE_CLASS_FILE` for
  the class marker alone, and the report is written to a fresh temp file.

## Running locally

```bash
# Local: gh auth login or export GH_TOKEN/GITHUB_TOKEN with access to halfsend org pool
make behaviour-test
```

### Unit tests behind the build tag

`make behaviour-test-unit` runs the `behaviour`-tagged unit tests in
`pkg/behaviourtest` and `internal/forge`, such as the report and template
tests. It needs no credentials or pool orgs, and `make go-test` skips these
tests. Run it after changing them; `lint.yml` runs the same target in CI.

```bash
make behaviour-test-unit
```

### Parallel execution

The suite runs scenarios in parallel by default. The default concurrency
equals the slots per org (12), not the total pool capacity, and
`GODOG_CONCURRENCY` overrides it. Each scenario gets its own `World` clone
and leases a unique `(org, test-repo-NN)` slot from the pool, so no
cross-scenario state is shared. The `behaviour-test` Make target includes `-race` to catch
data races under concurrent execution.

To adjust concurrency:

```bash
# Run at default concurrency (12)
make behaviour-test

# Run with explicit concurrency
GODOG_CONCURRENCY=4 make behaviour-test

# Serial mode for debugging
GODOG_CONCURRENCY=1 make behaviour-test
```

Serial mode (`GODOG_CONCURRENCY=1`) is useful when debugging a single
scenario or when `-v` output from multiple scenarios would interleave.

### Playback suite

The dummy-playback scenarios (`@playback`, e.g. `features/runtime/playback.feature`) run under their own target:

```bash
make playback-test
```

The target runs `go test -tags playback -race -v -count=1 -timeout 45m ./e2e/behaviour/` through `scripts/run-with-infra-retry.sh`, so an infrastructure-classified failed run is retried exactly once and each attempt keeps its own 45-minute `-timeout` (see [Failure classification and infrastructure retry](#failure-classification-and-infrastructure-retry)). It uses only the `playback` build tag, so only `TestPlaybackSuite` (`behaviourtest.RunPlaybackSuite`) is compiled and `TestBehaviourSuite` is left out. Do not add `behaviour` to the tag list; that would run both suites. `RunPlaybackSuite` fixes the godog tag filter to `@playback` (`GODOG_TAGS` is ignored) and sets `PLAYBACK_RUNTIME=dummy-playback` for the install driver. Everything else is configured from the same environment as `make behaviour-test`: `ENVIRONMENT`, `BEHAVIOUR_SCM` / `BEHAVIOUR_CI` / `BEHAVIOUR_INSTALL_MODE`, `E2E_GCP_*`, `GODOG_CONCURRENCY`, `BEHAVIOUR_ARTIFACT_DIR`, and the role PEM / Cloudflare credentials the install factories need. `E2E_LOCK_TIMEOUT` does not apply, because neither suite acquires the org lock (see the slot leasing bullet under [Running the playback suite in CI](#running-the-playback-suite-in-ci)). `make behaviour-test` skips `@playback` scenarios, so the two targets never run the same scenario.

#### Running the playback suite in CI

The `playback` job mirrors the `behaviour` job in [`.github/workflows/e2e.yml`](../../../.github/workflows/e2e.yml), with these specifics:

- **Target and environment.** Run `make playback-test` with `shell: bash`, teeing output (for example to `playback-test.log`) so `pipefail` propagates failures. Pass the same `env:` block as the behaviour job: `BEHAVIOUR_SCM=github`, `BEHAVIOUR_CI=githubactions`, `BEHAVIOUR_INSTALL_MODE=per-repo`, `E2E_GCP_*`, `TEST_*_PEM`, and the `TEST_CLOUDFLARE_*` credentials. Point `BEHAVIOUR_ARTIFACT_DIR` at a playback-specific directory (for example `${{ runner.temp }}/playback-artifacts`). You do not need to set `GODOG_TAGS` or `PLAYBACK_RUNTIME`, because `RunPlaybackSuite` sets them itself.
- **Triggers, gate, and environment binding.** Use `needs: gate` with `!cancelled()` and run for `merge_group` and push to `main`; manual dispatch runs playback when `run_playback=true`. Skip pull requests: they get playback from the GitHub emulator ([`behaviour-github-emulator.yml`](../../../.github/workflows/behaviour-github-emulator.yml)), and a skipped job satisfies the required `playback` check. The exception is the `issue_comment` call from `e2e-ok-to-test.yml` after an authorized `/ok-to-test <sha> live`: it runs playback in `dev` on that sha, reported as the non-required `playback-live` check. Bind to the same GitHub Environment (`stage` on push, `dev` otherwise) and set `ENVIRONMENT` to match. The job checks out and runs the code under test with secrets, so the [CI Workflows security rules](../../contributing/ci-workflows.md#review-checklist-for-secrets-in-behaviourplayback-jobs) apply.
- **Slot leasing.** Neither suite reserves a whole org. `RunPlaybackSuite` and `RunSuite` lease individual `(org, test-repo-NN)` slots through the same shared install driver and allocator (see [Repo allocation via the shared slot driver](#repo-allocation-via-the-shared-slot-driver)), so the two suites and other concurrent runs can share an org without resetting each other's repos. Neither suite takes the exclusive `e2e-lock` (`e2etest.AcquireOrg`) or runs the broad startup `e2etest.CleanupStaleResources`. Abandoned slot repos are reclaimed by the allocator's [repo-slot GC](#repo-slot-gc). The playback and behaviour jobs still share a job concurrency group within each stage workflow run, because the STAGE pool is the single `halfsend` org with only 12 slots. Dev jobs use distinct groups and run concurrently across the numbered orgs.
- **Change detection.** Reuse the behaviour job's file filter (its `grep -qE` path list and the `push.paths` entries under the same `SYNC-WITH` comment). It already covers `e2e/behaviour/` (playback features, fixtures and results), `pkg/behaviourtest/`, `internal/runtime/` (the `dummy-playback` runtime), and `Makefile`. Keep the two filters in sync, and keep the behaviour job's fallback of running the tests when the file list cannot be fetched or may be truncated.
- **Cancellation.** The job inherits the workflow-level `concurrency` group and `cancel-in-progress` expression. A cancelled or killed run cannot run `t.Cleanup`, so its slot repos stay occupied until the [repo-slot GC](#repo-slot-gc) reclaims them, exactly as for the behaviour job. Gate post-test steps on `always()` rather than `success()` so that redaction still runs after a failure.
- **Artifacts.** Before uploading, redact the playback artifact directory with the base-branch `scripts/redact-behaviour-artifacts.sh`, run through `env -i` with the full secret list, as described in [Behaviour debug artifact redaction](../../contributing/ci-workflows.md#behaviour-debug-artifact-redaction). Upload only when `steps.redact.outcome == 'success'` and the suite step failed, with `if-no-files-found: ignore`. Use an artifact name distinct from `behaviour-artifacts-*`, for example `playback-artifacts-<pr-or-run-id>`.
- **Timeout.** Set `timeout-minutes: 100` and `INFRA_RETRY_MAX_ATTEMPT1_SECONDS: "3000"` so one infrastructure-classified retry fits: the target's second `go test` attempt keeps its own 45-minute `-timeout` (see [Failure classification and infrastructure retry](#failure-classification-and-infrastructure-retry) and [CI timeout budgeting](#ci-timeout-budgeting-for-lazy-provisioning)).

To run playback from a trusted PR branch before merging, dispatch the existing E2E workflow with that branch as the ref:

```bash
gh workflow run e2e.yml --repo fullsend-ai/fullsend \
  --ref agent/7942-playback-test-target -f run_playback=true
```

This runs the branch's workflow and test target in the dev environment. The regular `behaviour` job is skipped for this playback dispatch. Artifact redaction uses the default-branch script.

In CI, the test runner mints cross-org `e2e` installation tokens via OIDC for GitHub API operations. Triage workflows on the pool org's `test-repo` mint same-org `triage` tokens from vendored reusable workflows; those require per-repo mint enrollment (`PER_REPO_WIF_REPOS`) on the hosted mint project. Pool `test-repo` repos are enrolled once by a GCP admin — not during CI install. Before `github setup`, the install driver resolves the repo-scoped inference WIF provider: it runs `fullsend inference status` and runs `fullsend inference provision` only when the provider is not healthy. Provisions are serialised across the process. A just-provisioned repo can briefly still report `not_provisioned`, so after a provision the driver re-reads `fullsend inference status` with a bounded backoff (up to 60 s of waiting) until the provider is healthy; the re-reads run after the provision lock is released, so a slow repo does not hold up other repos' provisions. The resolved provider is cached per repo name for the rest of the run, including after the repo is deleted and recreated, because the provider ID, its attribute condition and the Vertex AI grant are all keyed by `owner/repo`, not by repo ID (`Provisioner.ProvisionWIF` in `internal/dispatch/gcf/provisioner.go` creates the provider and the grant, and is the source of truth for these bindings). See [e2e-testing.md](e2e-testing.md#behaviour-tests-and-per-repo-mint-enrollment).

### Running against a GitHub emulator

`ENVIRONMENT=github-emulator` runs the suite against
[fullsend-ai/github-emulator](https://github.com/fullsend-ai/github-emulator)
instead of github.com. The emulator serves the GitHub REST API and runs
workflows on the real `actions/runner`. Everything runs on one Linux VM:
the emulator, its runners, its GitHub Apps, a standalone mint and every token.
The run creates them all and discards them at the end, so it needs no
repository secrets, no pool orgs and no cloud OIDC.

In this mode the suite does the following:

- **Forge.** It reads the emulator root from `BEHAVIOUR_GITHUB_URL` and sets
  `GITHUB_SERVER_URL` to the root and `GITHUB_API_URL` to `<root>/api/v3`
  (`e2etest.ConfigureGitHubEmulatorForge`). The harness and every fullsend
  CLI it starts then address the emulator. The harness sets these variables
  itself because an Actions runner already exports both for github.com.
- **Token.** It uses only the token in `GH_TOKEN`, even on an Actions runner,
  and fails at start when `GH_TOKEN` is empty. It never falls back to
  `GITHUB_TOKEN` or `gh auth token`, because those hold github.com
  credentials.
- **Pool.** `install.NewRepoPoolGitHubEmulator` leases slots in one org,
  `halfsend`, with `BEHAVIOUR_POOL_SIZE` slots. If the org does not exist yet,
  the factory creates it through `POST /admin/organizations`, owned by the
  token's user. Slot creation, Actions readiness, slot GC and the
  rate-limit gate run unchanged.
  The same factory backs the playback suite.
- **Mint.** The pool deploys no mint. It uses the mint at `FULLSEND_MINT_URL`
  and installs each slot vendored with the App set in `BEHAVIOUR_APP_SET`.
- **Probes.** The bot identity and mint probe workflows call the runner's own
  GitHub API (`GITHUB_API_URL`). When `GITHUB_SERVER_URL` is not github.com,
  they verify OIDC tokens against that server's issuer. They accept a plain
  `http://` mint only on loopback (`127.0.0.1` or `localhost`).

The suite reads these variables:

```
ENVIRONMENT=github-emulator
BEHAVIOUR_GITHUB_URL=           # emulator root, no path, e.g. https://ghemu.localhost [required]
GH_TOKEN=                       # emulator token for the pool org [required]
FULLSEND_MINT_URL=              # the mint, trusting the emulator's issuer and API [required]
BEHAVIOUR_APP_SET=fullsend-test # App set the emulator was seeded with
BEHAVIOUR_POOL_SIZE=            # slots in halfsend
BEHAVIOUR_FEATURES=             # space-separated feature paths for TestBehaviourSuite; default: every feature
BEHAVIOUR_RUN_POLL_INTERVAL=15s # how often a harness-run wait polls a detected run
BEHAVIOUR_NEGATIVE_SETTLE=90s   # how long a negative (did-not-run) assertion waits
```

`BEHAVIOUR_FEATURES`, `BEHAVIOUR_RUN_POLL_INTERVAL` and
`BEHAVIOUR_NEGATIVE_SETTLE` work in every environment. The two durations take
Go duration strings, such as `3s` or `1m30s`. A value that does not parse, or
is not positive, stops the suite at start. The defaults suit github.com. An
emulator delivers events and starts runs at once, so the job script shortens
them.

#### Running the emulator job on a VM

`e2e/behaviour/github-emulator/run-job.sh` runs the whole job on one Linux VM.
It changes the VM: it installs Podman and OpenShell, sets sysctl and iptables
rules, and replaces the local copy of the OpenShell supervisor image. Run it
only on a throwaway VM. It needs Ubuntu 24.04 with sudo, Go and `uv`:

```bash
git clone https://github.com/fullsend-ai/github-emulator .emulator
python3 -m venv /tmp/emu-venv
uv export --frozen --no-dev --no-emit-project --format requirements-txt --project .emulator -o /tmp/emu-req.txt
uv pip install --python /tmp/emu-venv/bin/python --require-hashes -r /tmp/emu-req.txt
EMULATOR_DIR=$PWD/.emulator EMULATOR_PY=/tmp/emu-venv/bin/python \
  e2e/behaviour/github-emulator/run-job.sh features/triage/triage.feature
```

The script does these steps:

1. It sets the VM up as the sandbox host once (`sandbox-host.sh`), so agent
   jobs skip their own Podman and OpenShell setup.
2. It starts the emulator over https on `ghemu.localhost`, with real
   `actions/runner` processes.
3. It seeds one App per mint role, plus the harness's e2e App, and a token
   for the suite.
4. With `inference-gateway` in `BEHAVIOUR_CAPABILITIES`, it starts a test
   inference gateway (`gateway-stub.sh`). The gateway serves the echo model
   only and trusts the emulator's issuer. It renders its config with
   `hack/setup-e2e-inference-gateway.sh --print-config`.
5. It builds and starts the standalone mint on loopback port 18502, with
   `MINT_GITHUB_API_URL` and `MINT_OIDC_ISSUER_URL` pointed at the emulator.
6. It pushes this checkout into the emulator as `fullsend-ai/fullsend`, and
   creates the human-like test actors and their tokens.
7. It builds a supervisor image that trusts the run's CA
   (`supervisor-ca-image.sh`) and samples VM load (`sample-vm.sh`).
8. It runs the given features, the playback suite when
   `BT_SUITE=playback`, or the agents repository's `make behaviour-test`
   when `BT_SUITE=agents`. The agents suite needs `AGENTS_DIR`, an agents
   checkout: its `HEAD` is pushed into the emulator as `fullsend-ai/agents`
   main, and its suite is built against this checkout through a modfile in
   the state directory, so the checkout's `go.mod` and `go.sum` are not
   changed.

The script header lists every setting. The main ones are `EMULATOR_DIR` and
`EMULATOR_PY` (required), `STATE_DIR` (logs; default
`$RUNNER_TEMP/bt-github-emulator`, or `/tmp/bt-github-emulator`), `BT_SUITE`,
`AGENTS_DIR`, `AGENTS_SEED`, `AGENTS_REF`, `AGENTS_PRS` and
`BEHAVIOUR_CAPABILITIES`. When
the run passes, the suite's summary line shows the passed scenarios. The
state directory holds the logs, `phases.tsv` (time per phase) and the
suite's artifacts.

`e2e/behaviour/github-emulator/shards.txt` splits the scenarios across CI VMs.
Each line is `<shard> <workers> <runners> <feature[:line]>...`: the godog
concurrency, the number of emulator runners, and the scenarios. The shards
are balanced on measured scenario time, not on scenario count. When you add
or move a scenario, update its line. List a Scenario Outline by its own line
so all its rows stay on one shard.

`e2e/behaviour/shards_test.go` enforces the list as part of the plain
`go test ./...` unit run. It fails, naming each entry, when a scenario is in no
shard, when an entry does not point at a `Scenario:` or `Scenario Outline:`
header (for example after lines are added above it), or when a scenario is
listed more than once. A scenario that cannot run on the emulator, such as one
gated on a `@requires:capability:` tag, goes in
`e2e/behaviour/github-emulator/not-sharded.txt` instead, one
`<feature[:line]>` per line with a `#` comment giving the reason.

On pull requests, `behaviour-github-emulator.yml` also runs the agents
repository's suite (`BT_SUITE=agents`) against the PR and fullsend-ai/agents
`main`, as the `behaviour-github-emulator (agents)` job. It is not part of the
required `behaviour-github-emulator` check: it shows a fullsend change that
breaks the agents suite before it merges.

#### Moving to a new emulator release

1. The pin is `EMULATOR_REPO` / `EMULATOR_REF` in
   `.github/workflows/behaviour-github-emulator.yml`. `EMULATOR_REF` is written
   like an action pin: `<full 40-character commit sha> # <release tag>`.
   Releases are CalVer tags on fullsend-ai/github-emulator. The
   [release notes](https://github.com/fullsend-ai/github-emulator/releases)
   list behaviour changes.
2. Make a branch from current fullsend `main` that changes only
   `EMULATOR_REF`, to `<release commit sha> # <release tag>`, and open a draft
   pull request from it: the workflow runs on `pull_request`. Run it a second
   time with **Re-run all jobs** on the pull request's
   `behaviour-github-emulator` run. Every shard, the playback job and the
   `behaviour-github-emulator (agents)` job must pass both times.
3. A writer or a maintainer opens or takes over the pull request that moves
   the pin, since it edits a workflow file, and links the two validation runs
   in it.

The agents repository's emulator job reads the pin from the fullsend checkout it
builds, so it follows this pin with no change in that repository.

### Failure classification and infrastructure retry

This section applies to the live suite. For a failure in the
`behaviour-github-emulator` check, see
[When the check fails](#when-the-check-fails).
The `behaviour-artifacts-*` artifact below belongs to the live `behaviour`
job; the emulator jobs upload `behaviour-github-emulator-logs-*`.

Behaviour tests run against live infrastructure — the GitHub API, Actions
runners, GCP WIF and the mint — and historically about one required-check
failure in four came from that environment rather than from product
behaviour ([#8036](https://github.com/fullsend-ai/fullsend/issues/8036)).
The suite classifies every failure, labels the class in its output, and
grants an infrastructure-classified run exactly one automatic retry. Both
`make behaviour-test` and `make playback-test` route their `go test`
invocation through
[`scripts/run-with-infra-retry.sh`](../../../scripts/run-with-infra-retry.sh),
so the contract below applies to CI and local runs alike.

Classification is an allowlist with a conservative default. A failure is
`infrastructure` only when it matches a mode the suite has observed in CI;
everything else stays `scenario` — never retried, never masked.

| Infrastructure mode | Recognized by |
|---------------------|---------------|
| GitHub API rate limit: 429 or secondary-rate-limit 403 | `gh.IsRateLimitError` on the forge client's `APIError` |
| GitHub core quota exhausted — remaining 0 until after the deadline of a harness, workflow or artifact-run wait ([#10310](https://github.com/fullsend-ai/fullsend/issues/10310)) | `behaviourfail.Mark` in `quotaExhaustedError` (`drivers/ci/githubactions/githubactions.go`) |
| Suite deadline cut a wait short — a harness, workflow or artifact-run wait on GitHub Actions stops polling 5 minutes before the suite's `go test` deadline (`suiteDeadlineMargin`). The stuck scenario fails and is retried, instead of the whole suite hitting its timeout panic, which is never retried ([#10485](https://github.com/fullsend-ai/fullsend/issues/10485)). A wait that times out on its own limit, such as the 20-minute harness wait, stays `scenario`, and so does a settled empty matrix (see below). | `behaviourfail.Mark` in `waitDeadline.timeout` and in `WaitForWorkflow`'s dispatch phase (`drivers/ci/githubactions/githubactions.go`); the deadline is `t.Deadline()`, passed to the driver by `newTemplateWorld` |
| GitHub server error: a REST 500–504 the client did not retry further (its retries were used up, or it did not resend because the request may already have been applied; the suite then retries the scenario, it does not resend the request), or an untyped GraphQL error whose message starts with GitHub's generic "Something went wrong while executing your query" | `gh.IsServerError` on the forge client's `APIError` or GraphQL error |
| Pool capacity exhausted — every org rate-limited, denied or failed | `install.CapacityError` (all causes), when it reaches the classifier on its own |
| Collaborator invitation pending (access requested, not yet granted) | the `gh.ErrInvitationPending` sentinel |
| Terminal setup-poll exhaustion — repo never visible after creation, or dispatch workflow never settles | `behaviourfail.Mark` in the install ensure path |
| A not-dispatched timeout on a repo installed fresh for the scenario, where the [dispatch diagnostics](#dispatch-diagnostics) find, after the full grace wait and an untruncated listing, that the waited-for workflow has no run at all, for any event. GitHub can report the workflow `active` before Actions reacts to events, and the first event is then dropped ([#9779](https://github.com/fullsend-ai/fullsend/issues/9779)). A timeout joined with another error stays `scenario` | `behaviourfail.Mark` in `CollectFailureLogs` (`markFreshRepoNoRun` in `steps/debuglogs.go`), recorded by the After hook |
| An agent run's GitHub API pre-flight check gives up because its sandbox cannot resolve the API host: the log of any workflow run saved for the scenario that did not succeed contains `GitHub API unreachable from sandbox (DNS resolution failed)`. The fault can outlast the pre-flight's retries on one sandbox. The run first replaces its sandbox up to twice ([#10474](https://github.com/fullsend-ai/fullsend/issues/10474)), and the message reaches the log only if every replacement fails too (a run that cannot replace its sandbox at all fails with a message without it, so it stays `scenario`). Retrying the scenario then starts a fresh one ([#10334](https://github.com/fullsend-ai/fullsend/issues/10334)). The HTTP 403 proxy-allowlist and `connection not permitted` variants are policy errors and stay `scenario`, as does a failure joined with another error | `behaviourfail.Mark` in `CollectFailureLogs` (`markSandboxDNSPreflight` in `steps/debuglogs.go`), recorded by the After hook |
| The Cloudflare preview-mint deploy still fails after 3 attempts (10 and 30 seconds apart, each under a new preview alias) with a transient Cloudflare API error: `[code: 10013]`, or no code but a failed Cloudflare API request or network error ([#10309](https://github.com/fullsend-ai/fullsend/issues/10309)). Any other error code (an auth error, for example), a credential problem, and in-repo failures (validation, the mint-wasm build, wrangler bundling) fail at once and stay `scenario` | `behaviourfail.Mark` in `deployCFMint` (`drivers/install/repopool_cfmint_previews.go`) |
| A preview mint on `*.workers.dev` answers with Cloudflare's own HTML error page and a 5xx status instead of a response from the Worker ([#10471](https://github.com/fullsend-ai/fullsend/issues/10471)): `fullsend mint status` reports `status endpoint returned HTTP 5xx: HTML error page (Cloudflare Error NNNN, ...)`, or the mint probe records such a page for `/v1/token` or `/health`. The page must carry a Cloudflare error code (for example `Cloudflare Error 1101`): every response on `*.workers.dev` passes through Cloudflare, so HTML or a Ray ID alone does not tell Cloudflare's page from the Worker's. The failure message gives the HTTP status, the error code and the Ray ID, from the `cf-ray` header or the page. When the HSTS check finds several mismatches, all are reported, and the failure is `infrastructure` only if every one is such a page. A JSON response from the Worker, an HTML 5xx without a Cloudflare error code, a `text/plain` body, any 4xx, a missing header on a 2xx response, and a mint that is not on `*.workers.dev` stay `scenario` | `behaviourfail.Mark` in `markPreviewMintHTML5xx` (`steps/preview_mint_html.go`), from the mint status and mint probe steps |
| Post-install validation reads a file setup has just committed and GitHub still answers 404 after every retry (5 attempts, backing off 2, 4, 8 and 16 seconds) | `behaviourfail.Mark` in `getFileWithRetry` (`drivers/install/validate.go`) |
| GCP WIF quota or rate limit during inference provisioning (provision and status wait) | `behaviourfail.Mark` on matched CLI stderr signatures |
| `fullsend github setup` fails during repo setup because the forge client gave up on a GitHub 500–504, or GitHub reset the HTTP/2 stream (`stream error: stream ID N; CANCEL; received from peer`), or GitHub answered `github api: 404 Not Found` on the just-created repo during `create blob`, `create tree`, `create commit`, `update ref` or `get public key` ([#10324](https://github.com/fullsend-ai/fullsend/issues/10324)). Setup runs as a subprocess, so `gh.IsServerError` cannot see a typed error. Any other setup failure, a 404 on another step (a repo lookup or an App installation, for example), another 4xx or a validation error, stays `scenario`. A GraphQL server error during setup also stays `scenario`, because none has been observed there (#9497). | `behaviourfail.Mark` on the CLI's final `Error:` line (`markGitHubSetupTransient` in `drivers/install/common/setup.go`) |
| The Cloudflare quick-tunnel service fails while the OpenBao server for Vault scenarios starts: Cloudflare rate-limits the quick tunnel (`error code: 1015` in the tunnel container's output), or the service returns no tunnel ID (`failed to parse quick Tunnel ID` in the tunnel container's output, after which cloudflared exits; [#10337](https://github.com/fullsend-ai/fullsend/issues/10337)). The tunnel wait stops at once instead of waiting for its timeout. OpenBao removes the tunnel, waits 15 seconds and starts one replacement tunnel, which counts toward its 3 tunnel attempts. If the replacement fails too, however it fails, the start fails as a service failure. With `BEHAVIOUR_OPENBAO=true`, the feature's Vault scenarios then fail as `infrastructure`, so the run can earn the infrastructure retry, which starts a fresh tunnel. In auto mode (unset, what CI uses) this row applies only when the containers cannot be removed: otherwise, as a stopgap for runs without a [named tunnel](#named-tunnel) ([#10376](https://github.com/fullsend-ai/fullsend/issues/10376)), the Vault scenarios are skipped instead, with a `::warning title=Vault scenarios skipped::` annotation ([#10375](https://github.com/fullsend-ai/fullsend/issues/10375)); see [Vault (OpenBao) server](#vault-openbao-server). The trace collector runs the same check, but its start failure only logs a warning and tracing is skipped. | `behaviourfail.Mark` in `quickTunnelServiceFailed` (`drivers/install/trace_collector.go`), reached from `openBao.awaitTunnel` |
| A Cloudflare API call fails while the OpenBao server for Vault scenarios sets up or deletes its [named tunnel](#named-tunnel): a transport error, or a 429 or 5xx response. The start fails, and the feature's Vault scenarios fail as `infrastructure` in auto mode too: the quick-tunnel skip does not apply to a named tunnel. The same applies when the tunnel's connector does not report ready within 2 minutes. Other API errors, such as a 403 from a token that lacks a permission, are not infrastructure. | `behaviourfail.Mark` in `cloudflareTunnelAPI.call` and `openBao.startNamedTunnel` (`drivers/install/openbao_named_tunnel.go`) |
| e2e auth-token mint or download failure at bootstrap: a transport error, or a 429 or 5xx response | `behaviourfail.Mark` at the e2etest token source |
| A write that times out ambiguously and is not resent, because the request may already have been applied (`forge.WithoutAmbiguousRetry`, whoever set it — a guarded step-time mutation or an install-path write such as a slot delete alike); the suite retries the scenario, it does not resend the request — the timeout counterpart of the server-error row above, with the same scope | the forge client's `NotRetriedError` (`internal/forge/github`), matched by `failclass` |
| A step-time mutation blocked by the lease guard because the scenario's leased slot was taken over mid-run; the guard fails closed before any write, and the retried scenario allocates a fresh slot. Provisioning-time lease races (see below) stay `scenario` | `behaviourfail.Mark` on the steps' `errLeaseLost` (`verifyLease` in `pkg/behaviourtest/steps/lease_guard.go`) |

The bootstrap token mint is first-party, so a mint regression that answers
5xx is also classified `infrastructure`. That trade-off is deliberate: the
suite needs the token before any scenario runs, and a regression fails the
retry the same way. A mint that answers the
[GitHub mint scope scenarios](#github-mint-scope-scenarios) wrongly fails
them as `scenario`.

`Acquire` keeps waiting while the pool is full, so a slot wait normally ends
with a slot or at the `go test` timeout. A wait ended by cancellation joins the
context error to the `CapacityError`, and that join stays `scenario`, so a
full pool earns no retry on this path.

Everything else classifies as `scenario`: assertion failures (expected
state not observed), unrecognized API errors (a 4xx other than a rate
limit, a typed GraphQL error such as `FORBIDDEN`, or an untyped GraphQL
error whose message does not start with GitHub's "Something went wrong
while executing your query" server-error prefix), provisioning-time
lease races (the install path's `errLeaseLost`, `errForkReplaced`; a
lease lost while a scenario holds it is in the table above), unexplained
failures of the test
repo's workflow runs, and errors whose message merely mentions a rate
limit without a structural match. Unexplained workflow-run failures stay
scenario deliberately: a dispatch workflow failing without its artifact
may be exactly the product regression a scenario exists to catch. Other
post-install validation failures (a wrong runtime in the config, for
example) also stay scenario. The per-failure report below makes their
frequency and shape measurable, so a follow-up can decide with data
whether to classify them.

A `WaitForWorkflow` timeout because no run appeared wraps
`ci.ErrWorkflowNotDispatched` on every driver: `workflow <file> (<event>)
was not dispatched` on GitHub Actions, `pipeline (<event>) was not
dispatched` on GitLab CI. A wait for any event drops the ` (<event>)` part,
for example `pipeline was not dispatched`. The issue-open and dispatch-run
waits retry it once, allowing 30 s of clock skew. If the retry also times
out, the failure stays `scenario` and gets no infrastructure retry. The one
exception is a workflow that never ran at all in a repo installed fresh for
the scenario (see the table above). To see what happened in a failing
GitHub Actions job:

1. Download the `behaviour-artifacts-*` artifact of the failing job.
2. Open `debug-scenario-<name>-<suffix>/failure-summary.txt`.
3. Read its `Dispatch diagnostics` section; see
   [Dispatch diagnostics](#dispatch-diagnostics).

The per-failure report counts these timeouts so a follow-up (#9469) can
decide from data whether to classify them.

On GitHub Actions, a wait that ends because the org's core quota is
exhausted does not wrap `ci.ErrWorkflowNotDispatched`. Instead, the
quota error itself is marked `infrastructure` (see the table above): the
step does not retry the wait, and the suite retries the scenario. A
dispatch wait that the suite deadline cuts short works the same way.

A `the harness "<agent>" workflow completes successfully` wait on GitHub
Actions also ends early when it can never succeed. That happens when all
of these hold:

- At least one harness run since the trigger ran a job, and every such
  run has completed: its `Harness dispatch` job succeeded, its matrix
  job was skipped without expanding, and no job ran other than `Route`
  and `Harness dispatch`.
  Cancelled runs, and runs that ran no job, are left out.
- No newer run has appeared for 2 minutes.
- At least 5 minutes have passed since the trigger.

The error carries the empty-matrix diagnosis, and the run's logs are
saved. It stays `scenario`, even when the mint answered the bot-role
lookup with a 5xx: an empty matrix is also how a real deny shows, so
retrying it would hide real mint bugs
([#10485](https://github.com/fullsend-ai/fullsend/issues/10485)).

If the suite deadline ends this wait before the 2 minutes with no newer
run are up, the failure still stays `scenario`, as long as the wait's
last check found the other two conditions met. In every other case, a
wait the suite deadline cuts short is `infrastructure` and retried.

The **run** class is decided at completion: `infrastructure` only when at
least one failure was recorded and none of them is scenario. A mixed run —
any scenario failure beside infrastructure failures — stays `scenario` and
is never retried. A clean run reports `success`.

The classification lives in the two packages shown in
[Layout](#layout): `pkg/behaviourtest/failclass` holds `Classify`, the
composite recognizer of the structural error types, and
`internal/behaviourfail` is the stdlib-only marker leaf (`Mark`/`Is` for
the context-dependent modes) plus the concurrency-safe `Recorder` the run's
scenario Worlds share. Adding a mode is one `Classify` rule, or one `Mark`
at the producing call site; a drifted GCP quota signature degrades to
`scenario`, the safe direction.

#### Labels, report, and redaction

Each failed scenario is classified in the godog After hook and recorded on
the shared recorder; the hook also logs one labelled line, so the console
output and the report agree on the same per-failure record:

```
[failure-class] scenario "issue triage is dispatched": infrastructure
```

Suite-bootstrap failures (suite options, config validation, retry
selection, driver creation, concurrency, actor resolution, pool token
minting) go through `failRun`, which classifies them with source
`bootstrap` and writes the report. When the suite fails, the final test-output
message names the class and the per-class counts, so a red check states
its failure mode instead of a generic suite failure:

```
behaviour suite failed with status 1: infrastructure failure (2 infrastructure, 0 scenario); report: <artifact-dir>/failure-class.json
```

At completion — pass or fail — the runner writes a machine-readable report
as `failure-class.json` under `BEHAVIOUR_ARTIFACT_DIR` (mode `0600`, like
the other artifacts; CI uploads it with them) and, when
`BEHAVIOUR_FAILURE_CLASS_FILE` is set, to that path as well. The report
records the run class, the per-class counts, and each failure's source
(`scenario` or `bootstrap`), scenario name, feature file (scenario failures
only), class, and redacted message:

```json
{
  "class": "infrastructure",
  "infrastructure_failures": 1,
  "scenario_failures": 0,
  "failures": [
    {
      "source": "scenario",
      "scenario": "issue triage is dispatched",
      "feature": "features/triage/triage.feature",
      "class": "infrastructure",
      "message": "…redacted failure message…"
    }
  ]
}
```

A successful run writes the report too (class `success`), so a fresh
marker always exists at completion and a stale one is detectable.

When GitHub Actions makes `GITHUB_STEP_SUMMARY` available, the runner also
appends a short section to the job summary. It carries **only** the class
label, the per-class counts, and the suite name — never failure messages
or scenario names, which are forge- and error-supplied text and a
markdown-injection surface. The report artifact carries the detail; the
summary carries the label.

**Redaction guarantee:** recorded failure messages are redacted at record
time with the same `steps.RedactText` machinery the debug-log collection
uses (the registered secret literals, the runner's `World.Token`, and the
values of credential-named environment variables), and are written
verbatim thereafter. The summary never carries messages at all. No
tokens, credentials, or GCP identifiers reach the report or the summary.

#### The single automatic retry

`scripts/run-with-infra-retry.sh` wraps the `go test` invocation of both
Make targets. It resolves the marker path —
`$BEHAVIOUR_ARTIFACT_DIR/failure-class.json` when the artifact dir is set,
else a private temp file exported as `BEHAVIOUR_FAILURE_CLASS_FILE`, so
local runs get the retry without flipping the suite's "artifact dir unset ⇒
skip debug artifacts" behavior — deletes any stale marker, and runs the
command. On failure it reads the marker's `class`:

- `infrastructure` on attempt 1 → log the labelled retry notice and re-run
  the command exactly once, for the failed scenarios only (see below). A
  passing retry ends the run green (the infrastructure failure masked
  nothing); a failing retry ends it red with the label. The final exit
  status is attempt 2's.
- `scenario`, a missing report (a crash, cancellation, or hard timeout that
  killed the binary before the report write), or an unparseable report →
  fail immediately, no retry.

Scenario assertion failures are therefore never retried and never masked,
and there is no configuration knob: the count is exactly one, per #8036.

The retry is a process restart, not an in-process re-run: a fresh process
re-leases slots, re-mints tokens, and exercises the real cold-start path
the flakes live in.

The retry reruns only the scenarios that failed. A full rerun takes as long
as attempt 1, about 30 minutes, which does not fit the merge queue's
60-minute check window after attempt 1. The wrapper keeps attempt 1's
report as `failure-class.json.attempt-1` and passes its path to attempt 2
as `BEHAVIOUR_RETRY_FROM`. The suite then runs (`pkg/behaviourtest/retryselect`):

- each failed scenario, as a godog `path:line` entry found by the feature
  file and scenario name in the report. A failed example row of a
  `Scenario Outline` reruns the whole outline.
- the whole feature file, when a recorded name is not in it (for example,
  redaction changed the name).
- the whole suite, when attempt 1 failed during bootstrap, or a failed
  scenario has no feature file.

A report that cannot be read, is not `infrastructure`, or names a feature
file outside the suite's paths fails the retry during bootstrap. You can
set `BEHAVIOUR_RETRY_FROM` yourself to rerun the failed scenarios of an
earlier run's report; the wrapper clears it for attempt 1.

If attempt 1's report cannot be copied aside, the wrapper leaves it in
place and attempt 2 reads it from there, so the classification and the
failed scenarios are not lost.

When `INFRA_RETRY_MAX_ATTEMPT1_SECONDS` is set, the wrapper refuses the
retry if attempt 1 ran longer than that. CI sets it to 3000 (50 minutes),
so attempt 2, with its own 45-minute `-timeout`, still finishes, writes
its report, and releases its repos inside the job's `timeout-minutes: 100`
(see [CI timeout budgeting](#ci-timeout-budgeting-for-lazy-provisioning)).
The merge queue window is shorter than the job: a retry fits it only when
attempt 1, the failed scenarios, and the artifact redaction and upload that
follow all finish within 60 minutes.

#### Dispatch diagnostics

This applies to GitHub Actions only. Every driver's not-dispatched timeout
wraps `ci.ErrWorkflowNotDispatched`, but only the GitHub Actions driver
returns a `*ci.NotDispatchedError`, which records the workflow file and event
these diagnostics look for. When a scenario fails with that error (no
workflow run appeared), the After hook's `CollectFailureLogs` (see
[Repo allocation via the shared slot driver](#repo-allocation-via-the-shared-slot-driver))
first waits a 2-minute grace period, outside `failureLogBudget`. It then adds
a `Dispatch diagnostics` section to `failure-summary.txt`, before teardown
deletes the repository. The section shows, in this order:

- a `grace wait:` note when the wait was skipped or shortened. Runs are
  still listed unless the driver cannot list them
  (`workflow runs: not listed: ...`). The wait is skipped when the total
  grace wait time for the test process (about 6 minutes) is used up, or when
  no verdict can be computed: the CI driver does not implement
  `ci.RunLister`, or the error does not name the workflow. It is shortened
  when that total runs out mid-wait;
- `the grace period was cut short: <err>` when the scenario's context ended
  before or during the wait;
- the repository, the time of the listing (runner clock) and the real
  elapsed grace wait;
- the scenario's issue with its `created_at` and state;
- every workflow run in the repository, with its workflow file, event,
  `created_at`, status and conclusion;
- the runs of the waited-for workflow and event. The gap from the issue's
  `created_at` (both GitHub timestamps) is shown only for issue-triggered
  waits (the `issues` event); for other events, such as `issue_comment`, the
  issue is not the triggering event, so no gap is shown;
- the verdict: whether a matching run was created after the scenario's wait
  for the run timed out (counted from the start of the grace wait, allowing
  30 s of clock skew). `yes` suggests a late dispatch, even if the grace
  wait was shortened. When no late run appeared, the verdict is `no`. After
  a full grace wait, `no` with no matching run suggests the event produced
  no run, and `no` with only older matching runs says they predate the
  wait. When the wait was skipped because the total grace wait time is used
  up, shortened, cut short or not configured, the line reads
  `no (inconclusive: <reason>; ...)` instead. When no verdict can be
  computed, there is no verdict: the section says `workflow runs: not listed`
  (no `ci.RunLister`) or `matching run after the wait: unknown` (the error
  does not name the workflow). A `no` with no
  matching run also reads `no (inconclusive: the listing was truncated;
  ...)` when the run listing hit its limit.

The timeout stays a `scenario` failure, with one exception. If the verdict is
`no` with no matching run, the waited-for workflow has no run for any event,
and the leased repository was installed fresh for the scenario, then the
failure is `infrastructure`. The section then ends with a
`classification: infrastructure` line, and the suite's single retry reruns
the scenario on another repo
([#9779](https://github.com/fullsend-ai/fullsend/issues/9779)). Otherwise
re-run the job as usual, and add the summary's verdict line to #9469 so the
cause can be settled from data.

Total grace wait time is bounded at about 6 minutes of wall-clock time per
test process. Time already covered by another running wait is free, so a
wait that overlaps a running wait, such as one in a burst of parallel
failures, can still get its full 2 minutes, and a later isolated failure
still gets its own wait. Once the budget is spent, a new wait ends where its
uncovered time would exceed the budget, or is skipped if none is left. A
wait cut short keeps the time it reserved. A scenario whose context is
already cancelled skips the wait and uses none of the time.

### Scenario selection by change (report only)

`hack/behaviour-select` says which scenarios a change needs. Today that is only
a report: every scenario still runs. It lets us compare the answer with the
scenarios that really fail before anything is skipped.

Three things answer, in this order:

1. **Rules.** `e2e/behaviour/selection.txt` covers the certain cases, one per
   line: `<path regexp> <effect>`. The effect is `none`, `all`, or feature paths
   relative to `e2e/behaviour`, which can use the regexp's capture groups. The
   first rule that matches a file decides for it.
2. **The recording.** For Go code no rule covers, it looks up which scenarios
   ran the changed lines. A branch none of them took needs those that run its
   function, since real GitHub may take it. A change outside a function, such as
   a constant or an import replaced by another, needs the scenarios that run the
   package.
3. **Everything.** Any other file selects every scenario, such as a workflow, a
   script or a Go package that is in neither the suite nor the fullsend binary.
   So does a change that adds a package to the recorded programs or takes one
   away, whoever owns it, since Go initializes a package just because something
   imports it. So do a missing recording, code newer than the recording, code
   that no recorded scenario runs, shared code, and the selection's own code.
   Code is shared when at least three quarters of the recorded scenarios run
   it, such as setup and dispatch. The exception is a file for which `e2e.yml`
   skips the live suite already: it needs nothing. The tool reads that filter
   from `e2e.yml`.

Whenever the recording answers, two groups are added: the scenarios that
`selection.txt` names as `basic`, and every scenario without a recording, such
as those that only run on real GitHub.

`behaviour-recording.yml` makes the recording each night on `main`. It runs
every scenario of the emulator run alone on a VM, with `GOFLAGS=-cover`, so the
suite and each fullsend process write the lines they ran to `GOCOVERDIR`. A
scenario that fails there is left out, and so is always selected. The recording
cannot see:

- code that is not Go, or that runs in another program such as the mint
- a process that is killed before it writes its counts
- what a scenario runs only on real GitHub, when a recorded scenario runs the
  same function for another reason.
- a call that `main` gained since. If a change then breaks the called code, the
  scenarios that reach it only through the new call are missing. A recording
  older than three days therefore counts as none.

A scenario with no code of its own in the recording counts as not recorded.
Shared code is not its own, and neither is what the suite calls itself in every
scenario, such as the GitHub client.

The `behaviour selection (report only)` job of `behaviour-github-emulator.yml`
looks each pull request and merge group up in the newest recording. The answer
is in the job summary and in the `behaviour-selection` artifact. To run it
yourself, download the `behaviour-recording` artifact and unpack it:

```bash
go run ./hack/behaviour-select -base origin/main -recording recording.json
```

When every scenario is needed, the JSON lists all the causes under `blockers`,
each with a short code, and not only the first one. A change with several causes
stays full until each of them is gone.

For the live suite, the `behaviour plan (report only)` job of `e2e.yml` writes
the answer down in the merge queue and on `main`, before that run has results.
Its `behaviour-plan-<attempt>` artifact holds the proposed scenarios, every row
the suite can load, and what the answer came from: the commits, the digests of
the rules, the features and the recording, and a digest of the whole. An
outline's examples are rows of one scenario and stay together. The live job does
not wait for the plan, and runs everything with or without it.

Both suites write `observations.jsonl` next to `failure-class.json`: one line that
says which run and attempt it is, one when a row starts and one when it ends, with
`pass`, `fail`, `skip` when its tags took it out, or `unfinished` when one of its
steps skipped the rest. `attempt` is 2 for the infra retry. A start without an end
is a row the run did not finish. The
`behaviour plan against the run (report only)` job compares the two. Its
`behaviour-comparison-<attempt>` artifact lists the rows the plan would have left
out and those of them that failed, in attempt 1 or in the retry. A run is scored
only when all of this holds, and `not_scored` lists every reason why it is not:

- The plan and the rows are of the same commit and the same attempt of one run.
  After a rerun of the live job alone they are not.
- The plan is older than the first result.
- Attempt 1 ran every row once, apart from those its tags took out.
- An infra retry, when there was one, finished every row that had failed.
- The rows explain the job's result.

A run that is not scored is no evidence that the plan was right. A failure it
shows in a row the plan left out is still listed.

### Repo allocation via the shared slot driver

`RunSuite` and `RunPlaybackSuite` build one shared install driver (`install.Factory` over an `install.PoolConfig`) for the environment's pool. On `dev` the pool is the derived orgs `halfsend-01` … `halfsend-22`, and on `stage` it is the single unsuffixed `halfsend` org, each with `test-repo-01` … `test-repo-NN` slots (`install.PoolLayoutForEnvironment`; `BEHAVIOUR_POOL_SIZE` sets the slots per org). The driver resolves one installation token per org (`e2etest.TokenForOrg`, minted once per org and kept for the run, since a token outlives a 45-minute `go test` attempt; the infra-retry's fresh process mints its own). It builds one forge client per org from that token. The `Given the enrolled test repository` step calls `install.LeaseDriver.AllocateLease(ctx)`, which:

1. Claims a free slot through the cross-org allocator (`slotpool.go`), blocking until one is free or ctx is cancelled. The claim *creates* the slot repo (the forge's `auto_init` provides the initial commit). A slot whose repo already exists belongs to another holder, possibly another suite. It is skipped for the whole of provisioning and is never reset or deleted. Orgs whose installation's rate-limit headers show the quota nearly spent are skipped until their reset, so leases move to orgs with quota left.
2. On the first lease in any org of a mint group, deploys the group's mint: a public preview mint on `dev` and the durable STAGE mint on `stage`. The driver packs the pool orgs into the fewest groups whose `WORKFLOW_HOST_REPOS` fits in 5,000 bytes, recomputed from the layout on every run (four groups for the 22 DEV orgs at 12 slots each, one for STAGE). Every mint's `--status-github-group` is the `mint-status` team of one pool org, picked at random once per job. Concurrent first leases in a group share one deploy. A failed deploy is torn down and retried by the group's next lease, and `Finalize` tears each deployed mint down once.
3. Installs fullsend into the claimed repo with the org's credential and mint URL. It deletes a leftover `{name}-fork` from an earlier holder of the slot, then runs `fullsend github setup` (after resolving the inference WIF provider when configured) and the post-install checks. If the install fails, the slot is released, deleting only this lease's own repo.
4. Returns an `install.RepoLease` with the org, repo, the org's token and client, and its group's mint URL, status group and workflow hosts. The step rebinds the scenario `World` to that org: `Org`, `RepoOwner`, `Token`, `MintURL`, `MintStatusGroup`, `MintWorkflowHostRepos`, and SCM/CI drivers rebuilt through `World.OrgDrivers` from the lease's client. Every step and the scenario's cleanup then act in the leased org with its credentials.

#### Public preview mints

The `dev` preview mints are deployed with `--public` (`PER_REPO_WIF_REPOS=*`), which broadens *caller* eligibility, not anonymous access. OIDC verification, the workflow-host allowlist (an explicit `--workflow-host-repos`, kept separate from callers per [ADR 0082](../../ADRs/0082-workflow-host-allow-list.md)), role permissions, and requested-repo and FOREIGN scope checks all still apply, and the status endpoint's GitHub-team authorization is independent of this mode. The accepted trade-off: the `fullsend-test-*` Apps are installed on every repo in the pool orgs, so an unrelated repo there that uses an approved workflow host could mint a token for *itself* through a live preview URL. The previews are temporary and the identities test-only. The [GitHub mint scope scenarios](#github-mint-scope-scenarios) keep the denials for another repository or org without the required FOREIGN grant and for unapproved workflow hosts. Grouped orgs share a preview hostname and its 60 requests/minute/IP native rate limiter, so validate 429s with live traffic rather than assuming the per-org traffic pattern still holds.

Godog concurrency stays independent of slot capacity. The default is the
slots per org (12), and `GODOG_CONCURRENCY` overrides it. Capacity is every
slot of the pool (264 on `dev`), and a concurrency above capacity only makes
workers wait. The allocator logs each claim and release with its org/repo and
that org's quota
(`[slots] claimed halfsend-03/test-repo-05 (quota …)`). An exhausted pass logs
the per-org breakdown: occupied, rate-limited until, denied, failed, and GC
results. `Finalize` logs every org's last observed rate limit
(see [Rate-limit observability](#rate-limit-observability)).

The After hook runs `CleanupScenario` (issues, PRs, ephemeral forks, hosting
repos) and then `LeaseDriver.DeallocateLease(org, repo)`. Cleanup changes the
slot repo and deletes repos by name, and the name may have been taken over by
another holder (a lessee that outlived the slot GC deadline, for example). The
ownership check `World.LeaseOwned` (the driver's `install.LeaseVerifier`
`StillOwnsLease`, the same ownership check the release uses) is installed when
the scenario acquires its leased repository (`givenEnrolledTestRepository`), so
guarded step-time mutations run with the check in place while the scenario
runs, and the hook reinstalls it for cleanup. `CleanupScenario`
checks it before every mutation and every cleanup retry, and the forge client
checks it again before resending a request after a rate-limit wait. A lost
lease, or one that cannot be verified, fails a guarded step-time write, and
skips a cleanup mutation, logging why. A
`LeaseDriver` that does not implement `LeaseVerifier` is treated as
unverifiable. Local cleanup (mock servers, artifact directories) still runs,
and the lease is still released. `DeallocateLease` runs after
in-scenario debug collection has written workflow logs and agent artifacts
under `BEHAVIOUR_ARTIFACT_DIR`. It deletes the leftover fork only if it is a
real fork and the repo under the slot name is still this lease's (by
repository ID, else by the claim's description nonce), because a replaced slot
repo means the fork may belong to the new holder. The ownership check runs
after the fork is looked up, just before the first delete, and again before
any delete is resent. A fork it leaves is cleaned by the slot's next
`EnsureRepo`. It then deletes the slot repo only if it is still this lease's,
and frees the slot. A repo the release cannot delete stays occupied for
everyone until the [repo-slot GC](#repo-slot-gc) reclaims it. For a failed
scenario the After hook first runs `steps.CollectFailureLogs`. It saves the
logs of the repository's recent workflow runs that no step already saved,
which covers a wait that timed out or a step that failed before it resolved a
run. It always writes `debug-scenario-<name>-<suffix>/failure-summary.txt` with
the scenario error and each run's outcome. A run whose logs cannot be fetched
gets a `workflow-logs-unavailable.txt` stating why. The summary states when the
run listing may be truncated or the per-scenario fetch cap was reached. A
scenario that passes, or is skipped, but whose repo deallocation fails also
gets a failure summary. Everything is redacted and written `0600`, like the
in-scenario logs; the redaction also masks the runner's `World.Token` and the
values of credential-named environment variables (for example `*_TOKEN`,
`*_PAT`, `*_KEY`), including in directory names. The next claim of that slot
creates the repo from scratch. Mint enrollment of the numbered *names* can
remain pre-provisioned; the GitHub repos themselves are ephemeral around a
lease. `Driver.Finalize` releases outstanding leases with an error, tears down
every org's mint, and stops the trace collector.

**Step failure vs. teardown failure.** The After hook returns only a
repo-deallocation error, never the scenario's step error. A failing step
therefore appears in CI output as the bare step error. The
`after scenario hook failed:` prefix means cleanup (repo release) failed.

Concurrent ensures of the same repo are serialized via `singleflight.Group`, so only one goroutine runs the install while others wait. The numbered `test-repo-NN` repos do not need to be pre-provisioned in the pool orgs.

Scenarios that never lease a repo (for example the CLI mint status scenarios) still need a mint. "Given the suite mint address" therefore leases a slot first and uses that org's mint. Until a scenario leases, its `World` points at the pool's first org.

**Credential context separation:** The suite's e2e installation token and dispatch's per-repo `GITHUB_TOKEN` are distinct credential contexts with independent permission propagation graphs. After a pool repo is deleted and recreated, the suite can confirm the repo exists (via `GetRepo`), but it **cannot** observe or predict when dispatch-side collaborator permissions will be ready. Do not add `GetCollaboratorPermission` polling to the suite-side readiness checks — the suite's token resolves permissions through a different GitHub subsystem than dispatch's token. See the [package doc comment](../../../pkg/behaviourtest/drivers/install/doc.go) for details and the empirical evidence from [#6701](https://github.com/fullsend-ai/fullsend/issues/6701).

**Suite duration:** Because each lease of `test-repo-NN` pays create + `github setup` (not only the first use in a run), serial godog suites take longer than a shared-repo model. CI budgets **45 minutes per `go test` attempt** and **100 minutes for the behaviour job** so one infrastructure-classified retry fits (see [Failure classification and infrastructure retry](#failure-classification-and-infrastructure-retry)).

Runner env (defaults shown):

```
BEHAVIOUR_SCM=github              # also: gitlab, forgejo (forgejo-dev only); default forgejo when ENVIRONMENT=forgejo-dev
BEHAVIOUR_CI=githubactions        # also: gitlabci, forgejoactions (forgejo-dev only); default forgejoactions when ENVIRONMENT=forgejo-dev; future: tekton
BEHAVIOUR_INSTALL_MODE=per-repo
BEHAVIOUR_APP_SET=fullsend-test # app identities for both mint deployment and github setup; must match the supplied role PEMs
BEHAVIOUR_ARTIFACT_DIR=        # CI upload-artifact root for debug logs and run artifacts; temp dir when unset
BEHAVIOUR_FAILURE_CLASS_FILE=  # extra direct path for failure-class.json; the retry wrapper sets it to a private temp file when BEHAVIOUR_ARTIFACT_DIR is unset
BEHAVIOUR_TRACE_COLLECTOR=     # job-scoped OTel Collector: unset = on in GitHub Actions when BEHAVIOUR_ARTIFACT_DIR is set; true/false to force
BEHAVIOUR_OPENBAO=             # feature-scoped OpenBao for Vault scenarios: unset = on in GitHub Actions with Podman, else skipped; true = required; false = off
CLOUDFLARE_TUNNEL_API_TOKEN=   # with CLOUDFLARE_TUNNEL_ZONE: reach OpenBao through a per-run named tunnel; either unset = quick tunnel
CLOUDFLARE_TUNNEL_ZONE=        # test zone for the named tunnel's bt-openbao-<suffix> hostname
BEHAVIOUR_CONFIG_PRESET=       # optional local path or HTTPS URL forwarded as github setup --config
PLAYBACK_RUNTIME=              # unset: normal "dummy" runtime; "dummy-playback": install.PlaybackDriver's installation runtime
ENVIRONMENT=dev               # mint/infra target: dev (default, local and PRs), stage (push to main), github-emulator (a GitHub emulator), or forgejo-dev (managed local Forgejo stack)
DOCKER_HOST=                  # forgejo-dev only: unix:// engine socket (then CONTAINER_HOST, then the Docker/Podman default sockets)
E2E_GCP_PROJECT_ID=...        # inference project; install resolves (and if needed provisions) inference WIF once per pool repo name
E2E_GCP_WIF_PROVIDER=...      # CI job GCP auth (not written to pool test-repo secrets)
TEST_ACTOR_WRITE_PAT=...      # write-level human-like actor PAT (CI: same-named repo secret)
TEST_ACTOR_TRIAGE_PAT=...     # triage-level human-like actor PAT
TEST_ACTOR_OUTSIDER_PAT=...   # outsider human-like actor PAT (no org write on base)
```

`ENVIRONMENT` is `dev`, `stage`, `github-emulator`, or `forgejo-dev`. Local runs default to `dev` when unset. `github-emulator` runs the suite against a GitHub emulator instead of github.com (see [Running against a GitHub emulator](#running-against-a-github-emulator)). `forgejo-dev` selects the Forgejo SCM, CI, and install drivers. The install driver starts an isolated Forgejo 17.0.1 and Forgejo Runner 13.2.1 stack on the host's Docker or Podman engine for the run, waits until it is ready, and tears it down when the run ends (see [Managed forgejo-dev stack](behaviour-drivers.md#managed-forgejo-dev-stack)). The CI driver observes Forgejo Actions runs, but repository allocation and the SCM driver are still not-implemented stubs (see [Forgejo drivers](behaviour-drivers.md#forgejo-drivers)). The standard `behaviour` job sets it to match its GitHub Environment (`dev` in the merge queue and on an authorized `/ok-to-test <sha> live`, `stage` on push to `main`). The separate, non-required `forgejo-behaviour` job selects only `@forgejo` scenarios and always sets `ENVIRONMENT=forgejo-dev`; its GitHub Environment is `forgejo-stage` on push to `main` and `forgejo-dev` otherwise. Promotion to a required check is tracked in [#9656](https://github.com/fullsend-ai/fullsend/issues/9656).

When `BEHAVIOUR_CONFIG_PRESET` is set to a local path or HTTPS URL, install drivers forward it as `fullsend github setup --config <value>` and omit `--runtime dummy` so the preset's `runtime: dummy` is inherited rather than pinned in the overlay. Unset (the default) leaves install behaviour unchanged.

`PLAYBACK_RUNTIME` only affects provisioning: when set (e.g. to `dummy-playback`), the DEV and STAGE factories install repos with that runtime (passed as `GitHubSetupOpts.Runtime`) and attach `playbackInstallHooks`, which creates the per-repo playback tracking issue/comment after install. It does not itself select `install.PlaybackDriver` as the suite's `Driver` — that wrapper (which `World.IsPlaybackMode` and the shared playback step definitions rely on) is constructed separately by the caller wrapping the factory's returned `Driver` in `install.NewPlaybackDriver`.

When `ENVIRONMENT=stage`, the suite selects the `RepoPoolCFMintStage` driver which deploys a durable CF Worker mint at `stage-mint.fullsend.sh` and uses the `halfsend` org with a non-vendored per-repo install (referencing main HEAD via `--fullsend-ref=main`). The `halfsend` org uses the same repo pool pattern as the DEV pool orgs.

Triage scenarios exercise both `fs:triage:ready` and the legacy
`ready-for-triage` label. CI uses minted e2e installation tokens, so reusable
dispatch filters out bot-authored `/fs-triage` comments before starting triage.

### Repo-slot GC

A runner that crashes, or whose release fails, leaves its `test-repo-NN`
repository behind, and every allocator treats that slot as occupied. The
allocator reclaims such slots itself
([`slotgc.go`](../../../pkg/behaviourtest/drivers/install/slotgc.go),
[#8621](https://github.com/fullsend-ai/fullsend/issues/8621)). DEV and the
single unsuffixed STAGE org use the same code path.

- **Trigger.** A claim pass that leases nothing counts, per org, the slots it
  found occupied by another lease's repository. When an org reaches two full
  passes' worth (2 × slots per org, 24 for a 12-slot org), the pass collects
  that org before it reports no capacity, and the count starts again. An org
  inside a rate-limit window is not collected, or probed, until the window
  ends. When GC frees a slot, `Acquire` claims again without waiting for the
  next poll.
- **Candidates.** GC inspects only the slot names derived from the pool
  layout. It reclaims a repository only when the description is the
  test-ownership marker (`fullsend behaviour test slot lease=` plus a 32-digit
  hex nonce) and the repository ID and creation time are known. The repository
  must also not be archived and must be at least **1 hour** old. Anything
  else, including a failed or throttled lookup, stays occupied. The reason
  appears in the capacity error and in the `[slots] gc` log lines.
- **Age bound.** The hour is the 45-minute limit of the processes that hold
  leases plus a 15-minute margin. That limit is the Makefile `go test -timeout
  45m`, which panics the test binary, so a slot repository, which never
  outlives the process that claimed it, cannot be live 45 minutes past its
  claim. The `behaviour` and `playback` jobs' `timeout-minutes: 100` in
  `e2e.yml` exceeds it because one [infrastructure-classified
  retry](#failure-classification-and-infrastructure-retry) runs a second,
  sequential `go test` process after the first exits — each attempt keeps
  its own `-timeout`, and a job kill can only shorten a process, never
  extend a slot repository past the per-attempt bound. No godog deadline is
  configured, and step work outside the guarded mutation path does not
  observe one, so the `-timeout` is the bound. The margin covers
  requests still in flight when a job is killed, and clock skew.
  `TestSlotReclaimAgeCoversJobLimits` fails if the per-attempt `-timeout`
  rises above 45 minutes, or a job budget past the two attempts it may run
  plus 10 minutes of setup, redaction and upload overhead.
  Raise the bound in `slotgc.go` together with them, and do not run the
  suites with a longer or disabled `-timeout` against shared orgs.
- **One collector per org.** The lease is `collector-lease.json` in the
  org's persistent `behaviour-slot-gc` repository. It changes only through
  `forge.Client.UpdateFileIfMatch`. A collector skips the org while another
  collector's lease is unexpired, or within 5 minutes after the last
  collection ended. It scans the slots read-only, and only when it finds a
  candidate does it take a 10-minute lease conditional on the SHA it read. A
  collector that loses that write does nothing.
- **Before each delete,** the collector rereads the lease. It acts only
  while the file is still exactly what it wrote and more than 4 minutes of
  the lease remain. It then rereads the repository and deletes only if the
  ID, description and creation time are unchanged. The delete is not resent
  after an ambiguous failure. Before a resend after a rate-limit wait, both
  checks run again. Release is conditional on the SHA the collector wrote, so
  a collector whose lease was taken over can neither use nor release its
  successor's lease. A crashed collector's lease is taken over once it
  expires.
- **Diagnostics.** `CapacityError` carries `Reclaimed` and a per-org `GC`
  outcome, and `GCDiagnostics()` returns the last outcome per org, next to
  `QuotaDiagnostics()`.

**Residual risk:** GitHub deletes repositories by name only, so the final
identity check and the delete are one round trip apart. A collector paused
for longer than its 4-minute safety margin inside that window could still
delete a repository recreated after a successor reclaimed the slot.

### Job-scoped trace collection

The tested fullsend workflows run on separate GitHub-hosted runners, so the suite gives them a single place to send traces. When the trace collector is enabled, the CF mint install drivers (`NewRepoPoolCFMintPreviews`, `NewRepoPoolCFMintStage`) set it up during suite setup. No workflow changes are needed:

1. Generate a random bearer token for the job. The token is registered with the process secret redactor. It is never placed on a command line, in a file or on stdout. In particular it is not announced with `::add-mask::`: the step log is tee'd into the artifact directory, and a suite killed by the timeout never runs the scrub, so that line would leave the raw token in the uploaded log.
2. Start the OpenTelemetry Collector (`otelcol-contrib`) with Podman. Its OTLP/HTTP receiver is published on `127.0.0.1` of the CI worker and requires the token through the `bearertokenauth` extension. The file exporter writes received traces as OTLP/JSON lines, one file per trace ID (`/traces/trace-<trace ID>.jsonl`). The file exporter can only route by a resource attribute, so the traces pipeline first copies each span's trace ID into a temporary `bt.trace_id` span attribute (`transform` processor) and promotes it to a resource attribute (`groupbyattrs` processor). Spans of one trace that arrive in different OTLP requests are appended to the same file, and different trace IDs never share a file.
3. Probe the receiver. Startup fails unless a request without a token and a request with a wrong token are both rejected and the job token is accepted.
4. Start a Cloudflare quick tunnel (`cloudflared` container) that gives the
   receiver a public HTTPS endpoint under `trycloudflare.com`, so TLS protects
   the token in transit. After `cloudflared` registers the tunnel, wait until
   its hostname resolves at the `trycloudflare.com` authoritative nameservers.
   The suite bypasses the worker's caching resolver, so the worker cannot cache
   an early "no such host" answer. Cloudflare can take minutes to publish a
   registered tunnel's hostname. If the hostname does not resolve within the
   wait, the suite replaces the tunnel once. If the replacement fails the same
   way, or the start deadline runs out, startup fails with an error that names
   the hostname, and no repository points at the tunnel. If the worker cannot
   reach the nameservers (for example, outbound DNS is blocked), the suite logs
   that and checks the hostname with the system resolver instead.
5. On every `AllocateLease`, set the leased repository's `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` variable to the tunnel endpoint (path `/v1/traces`) and its `OTEL_EXPORTER_OTLP_TRACES_HEADERS` secret to `Authorization=Bearer%20<token>`. The reusable workflows already forward both to `fullsend`. Deleting the repository at deallocation removes both.

`NewRepoPoolCFMintPreviews` starts the collector before it deploys the preview mint and points the mint at it too: it writes `Authorization=Bearer%20<token>` to a private (`0600`) temporary file, runs `fullsend mint deploy` with `--otlp-traces-endpoint <tunnel endpoint>` and `--otlp-headers-file <file>`, and deletes the file once the deploy returns. The token reaches the Worker only as the version-scoped `MINT_OTLP_HEADERS` secret (see [`mint deploy` tracing](../../cli/mint.md#tracing)). Workflow and mint spans share trace IDs through `traceparent` propagation, so each `trace-<trace ID>.jsonl` file holds the mint's server and stage spans next to the workflow spans that called it. If the mint deploy fails, the collector is stopped before the factory returns. `NewRepoPoolCFMintStage` does not configure its mint: the stage mint is a durable Worker shared across runs, so it is not pointed at a per-job collector.

`Driver.Finalize` stops the tunnel, then stops the Collector with a grace period so it flushes, and removes both containers. It then copies every `trace-<trace ID>.jsonl` file and `collector.log` to `otel-collector/` under `BEHAVIOUR_ARTIFACT_DIR` (mode `0600`) and overwrites every literal occurrence of the token in files under `BEHAVIOUR_ARTIFACT_DIR` with a mask of the same length. The scrub matches raw bytes only, so it does not look inside compressed or archived files. Existing files and symlinks at the destination are replaced, never written through. If the traces cannot be copied, the source files are kept and the next `Stop` call retries the copy. If the collector fails to start and its cleanup also fails, `Finalize` retries that cleanup. The overwrite is done in place, so a file that did capture the token keeps its size and offsets. Cleanup runs under its own bounded timeout, and if removing a container fails it is retried by the next `Stop` call. Finalize runs in `t.Cleanup` within the `make behaviour-test` step, which ends before the workflow's redaction and `behaviour-artifacts-*` upload steps, whether the suite passed or failed. The trace files then pass through the redaction step like any other artifact. The trace files work with `hack/upload-traces.sh` (see [tracing.md](tracing.md)) if you want to replay them into a trace backend.

`BEHAVIOUR_TRACE_COLLECTOR` controls the collector. When unset, it runs only in
GitHub Actions and only when `BEHAVIOUR_ARTIFACT_DIR` is set. Set it to `true`
to run the collector locally (requires Podman and `BEHAVIOUR_ARTIFACT_DIR`), or
`false` to turn it off. Trace collection is diagnostic: if the collector cannot
start (no Podman, image pull or tunnel failure, including a tunnel hostname
that does not resolve), the suite logs a warning and runs without it. If a
repository cannot be configured, the suite logs that and continues. A suite
killed by the `go test` timeout skips `t.Cleanup`, so no trace files are saved
for that run.

To check the per-trace routing against the pinned Collector image, run `BT_OTELCOL_INTEGRATION=1 go test ./pkg/behaviourtest/drivers/install -run PerTraceFilesWithRealCollector` (requires Podman). The test sends interleaved spans of two trace IDs across several export requests and verifies that every span is preserved and each trace ID has its own file. The test is skipped otherwise.

### Vault (OpenBao) server

Behaviour scenarios for Vault-backed runner secrets
([ADR 0155](../../ADRs/0155-configure-vault-backed-runner-secrets.md)) need a
Vault server that the tested workflows can reach.
`install.StartVaultServer` in `pkg/behaviourtest/drivers/install` provides one.
A Vault feature starts the server once, reuses it across its scenarios and
stops it at feature or job cleanup. Features that do not exercise Vault never
start it.

1. Generate a random root token. It is registered with the process secret
   redactor and reaches the container only through Podman's environment, never
   a command line. It stays on the CI worker.
2. Start an OpenBao dev-mode server with Podman, published on `127.0.0.1` of
   the CI worker. Dev mode keeps everything in memory and mounts KV v2 at
   `secret/`.
3. Enable JWT auth at the default `jwt` mount, bound to the GitHub Actions OIDC
   issuer. OpenBao fetches the issuer's signing keys through OIDC discovery.
   Then write a policy that grants `read` on `secret/data/fullsend-bt/*` and
   nothing else.
4. Start a Cloudflare tunnel to give the server a public HTTPS address, as
   Vault connections require: a per-run [named tunnel](#named-tunnel) when
   `CLOUDFLARE_TUNNEL_API_TOKEN` and `CLOUDFLARE_TUNNEL_ZONE` are both set,
   otherwise a quick tunnel. A quick tunnel's hostname must resolve before
   the suite uses it, as in
   [trace collection](#job-scoped-trace-collection); a hostname that does not
   resolve in time makes the suite replace the tunnel. The address goes into
   trusted base configuration as the connection's `vault_address`.
5. Enable a stdout audit device and record the `traceparent` and `tracestate`
   request headers unhashed. OpenBao has no OpenTelemetry support, so this
   is how a request is correlated with a trace: the Fullsend Vault client
   sends the run's W3C trace context on every request. The audit log is
   diagnostic. If OpenBao refuses the audit device, the server logs a
   warning and starts without it.
6. Log the startup time and the server container's memory use
   (`podman stats`), so the cost on the behaviour-test runner is visible in
   the job log.

`Stop` saves the server log, audit entries included, and a
`measurements.json` file under `openbao/<container>/` in
`BEHAVIOUR_ARTIFACT_DIR`. `measurements.json` holds the startup time and the
memory use at start and at stop. Both files have the root token masked and
mode `0600`. The log is read before the container is removed. If reading it
fails, the container is kept and the next `Stop` call retries.

`AllowRepo` writes the default `fullsend-runner` role. The role binds the
default Fullsend Vault audience (`https://fullsend.sh/vault`) and the job
token's `repository` claim to every allowed leased repository, and attaches
only the read policy. `PutSecret` writes a synthetic scenario secret under
`secret/data/fullsend-bt/` and returns the KV v2 read path for a
`vault_secrets` entry. `Stop` stops the tunnel, then the server, and removes
both containers, which discards the root token and every secret. If removing
a container fails, the next `Stop` call retries it. If a failed startup cannot
remove its own containers, `StartVaultServer` returns the partially started
server together with the error, so the caller can still retry `Stop` at feature
or job cleanup.

`BEHAVIOUR_OPENBAO` controls the server. When unset, Vault scenarios run only
in GitHub Actions with Podman available, because the tested workflows need a
job-issued OIDC token. Otherwise `StartVaultServer` returns a skip reason, so
local runs skip them. Set it to `true` to make a missing prerequisite an error
instead of a skip, or `false` to turn the scenarios off.

The rest of this passage, down to the stopgap note, applies to the quick
tunnel only. The Cloudflare quick-tunnel service can be unavailable from
GitHub-hosted runners for long stretches: it rate-limits the tunnel
(`error code: 1015`) or returns no tunnel ID. `Start` tries up to 3 quick
tunnels in total, each given 2 minutes:

- A tunnel that stalls without either line is replaced at once.
- When the tunnel container logs either failure, `Start` removes the tunnel,
  waits 15 seconds and starts one replacement tunnel. The replacement counts
  toward the 3 attempts, so a service failure on the last attempt is not
  retried.
- If the replacement fails too, the start fails as a service failure however
  the replacement failed: a second service failure, a stall on the remaining
  attempts, or any other error. A working replacement starts the server as
  usual.

When the start fails with a service failure:

- In auto mode (`BEHAVIOUR_OPENBAO` unset, what CI uses), `StartVaultServer`
  makes sure the server and tunnel containers are removed and returns a skip
  reason such as `the Cloudflare quick-tunnel service is unavailable from this
  runner (rate limited); Vault scenarios skipped`. Every Vault scenario of the
  feature skips with that reason. The suite prints one
  `::warning title=Vault scenarios skipped::<reason>` annotation per feature
  to stdout, so the skip shows on the workflow run summary. If the containers
  cannot be removed, there is no skip: the `infrastructure` error is returned
  with the server, so job cleanup can retry `Stop`.
- With `BEHAVIOUR_OPENBAO=true`, the failure is returned as an
  `infrastructure` error, as listed in the
  [infrastructure table](#failure-classification-and-infrastructure-retry).

This skip is a stopgap for runs without a [named tunnel](#named-tunnel)
([#10376](https://github.com/fullsend-ai/fullsend/issues/10376)). In such a
run, a quick-tunnel service failure lets the run pass without checking Vault.
The annotation is the only sign on the workflow run summary that the Vault
scenarios were skipped. With a named tunnel configured, there is no skip: every
start failure is returned.

`features/platform/vault-runner-secrets.feature` exercises the server. Its
steps live in `pkg/behaviourtest/steps/vault.go`:

- `Given the Vault test server is running` binds the feature's server to the
  scenario. The registry is keyed by feature file. The first scenario of a
  feature starts the server, and the feature's later scenarios reuse it.
  `steps.StopVaultServers`, registered with `t.Cleanup` in the suite runner,
  stops every server at job cleanup. The step skips the scenario when
  `BEHAVIOUR_OPENBAO` disables the Vault scenarios, when a prerequisite is
  missing in auto mode, or when the quick-tunnel service is unavailable in
  auto mode. A failed start or a skip is remembered, so later scenarios do not
  start the server again.
- `the Vault test server holds a synthetic "<NAME>"` stores a random value
  shaped for the secret's consumer, under a per-scenario prefix.
  `the trusted base configuration selects the Vault test server for "<NAME>"`
  declares the `bt-openbao` connection and selects that path in the leased
  repository's `config.base.yaml`.
- The scenarios commit a host-side `pre_script`
  (`a Vault fingerprint script "<path>"`). For each secret it received through
  `env.runner`, the script prints `vault-fingerprint <NAME>=<fp>`: the first 16
  hex digits of `sha256("fullsend-bt-vault:" + value)`. The fingerprint steps
  compare that line, so no secret value reaches the logs.
- The trace scenario stores the trace collector's headers in OpenBao and
  replaces the repository's native `OTEL_EXPORTER_OTLP_TRACES_HEADERS` secret
  with a wrong token. It then waits for a trace file from the harness run.
  It is skipped when no trace collector is running.

The scenarios are listed in `github-emulator/not-sharded.txt`: the emulator
issues no GitHub Actions job OIDC token, so they run only in the live
behaviour job. To debug a failure, find the run's trace ID in its trace file
or job log. Then search `openbao/<container>/openbao.log` for that ID in the
`traceparent` header of each login and read request.

#### Named tunnel

Quick tunnels have no SLA and are limited from GitHub runner egress, so the
server can instead be reached through a named tunnel on our own Cloudflare
account ([#10376](https://github.com/fullsend-ai/fullsend/issues/10376)). It
is used when both of these runner environment variables are set. If either is
unset, the quick tunnel is used, so local runs and forks work unchanged. When
only one is set, the server logs which one is missing.

- `CLOUDFLARE_TUNNEL_API_TOKEN`: a Cloudflare API token with
  `Account › Cloudflare Tunnel › Edit` on the account that owns the test zone,
  and `Zone › DNS › Edit` and `Zone › Zone › Read` on the test zone only. The
  zone permission lets the server look up the zone's ID and account. The token
  is registered with the process secret redactor. Its `_TOKEN` suffix also
  registers it with the debug-log redactor, and
  `scripts/redact-behaviour-artifacts.sh` masks it in uploaded artifacts once
  the workflow passes it to the redaction step.
- `CLOUDFLARE_TUNNEL_ZONE`: the test zone, for example `bt.example.com`. Each
  server gets the hostname `bt-openbao-<suffix>.<zone>`.

Behaviour runs from different pull requests and merge groups overlap, and
Cloudflare spreads one named tunnel's requests across all its connectors. A
shared tunnel would therefore send one run's Vault logins to another run's
server, so each server creates its own tunnel instead:

1. Delete stale entries: `bt-openbao-*` tunnels with no live connector, and
   `bt-openbao-*` CNAMEs under the zone that point at a tunnel, created more
   than 2 hours ago. These
   are left behind by cancelled runs. The behaviour job's timeout is shorter
   than 2 hours, so no running job's entries are deleted. This cleanup has a
   1-minute limit. A failure only logs a warning.
2. Create a remotely managed tunnel named `bt-openbao-<run id>-<suffix>`.
3. Set its ingress to send `bt-openbao-<suffix>.<zone>` to the server's
   loopback URL, and everything else to a 404.
4. Add a proxied DNS record: `CNAME bt-openbao-<suffix>` →
   `<tunnel id>.cfargotunnel.com`.
5. Read the tunnel's connector token, register it with the redactor, and run
   `cloudflared tunnel run` with the token in its `TUNNEL_TOKEN` environment
   variable. The token reaches the container through Podman's environment,
   never a command line. `Start` waits up to 2 minutes for the connector to
   report ready. A named tunnel is not replaced: a connector that never gets
   ready fails the start as `infrastructure`.

`Stop` removes the tunnel container, then deletes the DNS record, then the
tunnel's connections and the tunnel itself, then stops the server. The same
cleanup runs when a start fails after the tunnel was created. A deletion that
fails is retried by the next `Stop` call. A Cloudflare API transport error, 429
or 5xx is an `infrastructure` failure (see the
[infrastructure table](#failure-classification-and-infrastructure-retry)).

In CI, `.github/workflows/e2e.yml` sets them from the repository secret
`TEST_CLOUDFLARE_TUNNEL_API_TOKEN` and the repository variable
`TEST_CLOUDFLARE_TUNNEL_ZONE`, and passes the token to the redaction step.

### Rate-limit observability

When a pool org's installation token exhausts its GitHub API budget
mid-suite, harness waits fail blind: polls return 403s that surface only as
`no recent workflow runs found after trigger time` timeouts
([#6702](https://github.com/fullsend-ai/fullsend/issues/6702)). The suite
instruments every point where that exhaustion manifests, so a run's logs
and timeout errors always show the budget the suite observed.

**Lease boundaries and teardown.** The slot allocator logs the org's
last-observed quota with every claim and release
([`slotpool.go`](../../../pkg/behaviourtest/drivers/install/slotpool.go),
[#8578](https://github.com/fullsend-ai/fullsend/issues/8578)) —
`[slots] claimed halfsend-03/test-repo-05 (quota remaining=1234/5000
reset=2026-10-25T18:00:00Z resource=core)`, or `quota unknown` before the
org's client has seen rate-limit headers — and the composed driver repeats
the summary on its `[driver] allocated` and `[driver] deallocated` lines
([`composed.go`](../../../pkg/behaviourtest/drivers/install/composed.go)).
While claims wait for capacity, the allocator logs every org's latest quota
on one line, at most once per claim poll
([#9154](https://github.com/fullsend-ai/fullsend/issues/9154)):
`[slots] quota during slot wait: halfsend-03: remaining=1234/5000
reset=2026-10-25T18:00:00Z resource=core; halfsend-04: …`. Each entry comes
from the org's latest response, so compare entries with the same `resource`
and `reset`.
At teardown, `Finalize` logs the last observation of every org the suite
used ([#8622](https://github.com/fullsend-ai/fullsend/issues/8622)):

```
[driver] per-org rate limits at finalize:
halfsend-01: remaining=4987/5000 reset=2026-10-25T18:00:00Z resource=core
halfsend-03: remaining=12/5000 reset=2026-10-25T19:00:00Z resource=core
```

**API calls by caller.** The composed driver also logs how many GitHub API
calls each org's client made, by caller
([#9140](https://github.com/fullsend-ai/fullsend/issues/9140)). It logs them
every 5 minutes, including during teardown, and once more when `Finalize`
ends. A job that times out still leaves the counts from its last 5-minute
log, and a job stopped within its first 5 minutes leaves none. The counts
are running totals from suite start:

```
[driver] per-org API calls so far:
halfsend-01: total=1664 claim=310 gc=24 other=1190 provision=120 release=20
halfsend-03: total=40 claim=40
all orgs: total=1704 claim=350 gc=24 other=1190 provision=120 release=20
```

| Caller | Calls |
|---|---|
| `claim` | Slot claim passes: org listings, creates, and ownership lookups |
| `gc` | Slot GC |
| `provision` | Preparing a leased slot, from this process |
| `release` | Deleting a leased slot and its leftover state |
| `other` | Everything else, mainly scenario steps, harness polling, and scenario cleanup |

Every attempt of a retried request counts. A `304` costs no primary quota,
so it is left out. Calls charged to another GitHub quota appear as
`caller/resource`, such as `provision/graphql=4`, and `total` covers the core
quota only. A final line marked `incomplete` means `Finalize` stopped waiting
for work that can still make calls.

The counts cover one suite process and one client per org, so they leave out
other suites sharing the pool and the `fullsend` CLI subprocess that installs
into a slot.

**Quota counters by reset time.** GitHub usually reports two core quota
counters for an org at the same time, even for a single token
([#9154](https://github.com/fullsend-ai/fullsend/issues/9154)). Their reset
times are usually under a minute apart, and each has its own `remaining` value.
In stage and pool runs from November 2026, almost all writes landed on one
counter, and reads split across both
([evidence](https://github.com/fullsend-ai/fullsend/issues/9154#issuecomment-6710943328)).
The cause is unknown. GitHub processes requests in multiple regions, and
[its rate limit docs](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api)
say values can vary from one response to the next, so these may be regional
counters. It is also unknown whether requests fail when one counter runs out or
only when both do.

A `quota remaining` value describes only the counter that answered last, so
values can appear to rise and fall. Compare readings only when they have the
same `reset`. After each API call log, the driver logs the readings it saw,
grouped by reset time:

```
[driver] per-org quota counters at finalize:
halfsend-01: reset=2026-10-25T18:00:00Z spread=1800 remaining=3200/5000 calls=1500 claim/GET=300 other/POST=1200
halfsend-01: reset=2026-10-25T18:00:09Z spread=900 remaining=4100/5000 calls=750 claim/GET=250 other/GET=500
```

`spread` is the gap between the highest and lowest `remaining` values in the
group, and `remaining` is the lowest. `calls` counts this client's core calls
answered in the group, by caller and HTTP method.

To estimate quota use, compare each group's `calls` with its own `spread`. Do
not compare `total` with one group's drop, because `total` covers both counters.
In the 7 stage org runs in that evidence, where one suite runs at a time, each
group's `spread` rose with its own `calls`, and a regression put `claim` and
`lock` at about 0.98 quota per call. These are observations from a short sample,
not a documented GitHub rule.

- `spread` above `calls` can mean traffic this client did not count, possibly
  from other suites or the `fullsend` CLI subprocess.
- `spread` one below `calls` is normal, because the first reading already
  includes the first call.
- `calls` more than one above `spread` has no known cause. It can mean some
  calls were charged elsewhere or did not lower the readings in this group.

The log covers only the groups this client saw, so it cannot give an org's
total quota use.

**Harness-wait timeout errors.** Every harness-wait timeout error the
GitHub Actions CI driver reports ends with the polling client's last-seen
rate-limit state (`describeRateLimitState` in
[`githubactions.go`](../../../pkg/behaviourtest/drivers/ci/githubactions/githubactions.go)):

```
github rate limit: remaining=1234/5000 reset=2026-10-25T18:00:00Z resource=core, observed 34s ago
```

The line is appended even when no poll during the wait failed. The GitHub
client implements `forge.RateLimitReporter` (`internal/forge/forge.go`;
`RateLimit` carries the `Observed` timestamp the age is computed from), so
a client that tracks rate limits but has not observed the headers yet
renders `github rate limit: unknown (no observation yet)` — the same
explicit-unknown convention as the boundary summaries — while a client
that does not implement the reporter (the GitLab driver) adds no line and
its timeout errors are unchanged. The read is in-memory client state, made
outside the timeout-diagnostics lookup budget, so it costs no API call.
Timeout errors also report the API failures recorded during the wait
([#6697](https://github.com/fullsend-ai/fullsend/issues/6697),
[#6698](https://github.com/fullsend-ai/fullsend/issues/6698)): a failed
run listing is named as `run listing failed: …`, poll failures that repeat
one identical error render `(same error on N of M polls during the wait)`,
and the per-run lookups made while building the diagnostics render
`(failed on N of M lookups during the wait; last: …)` — the lookup tail
counts failed lookups and names the last one, because the diagnostics pass
no current lookup error to compare against. Those strings land in the
behaviour job's step log and in the failure summaries the After hook
writes under `BEHAVIOUR_ARTIFACT_DIR`.

#### The marker strings are the scanner's contract

The rate-limit evidence scanner greps the behaviour job's logs for exactly
those rendered strings: `run listing failed:`, `(same error on N of M
polls during the wait)`, and `(failed on N of M lookups during the wait;
last: …)`. The poll near-miss `(failed on N of M polls during the wait;
last: …)` that non-identical poll failures render instead is deliberately
not a marker — #6702's criterion targets the blind-wait signature of
identical repetition, not individual poll failures — while the lookup
counted-failures shape is a marker, because the lookup tail has no
current-error comparison and always renders that shape. Because the
scanner matches the rendered text, any wording change in
`harnessTimeoutDiagnostics` or `pollErrors.describe` must keep the marker
strings in sync. The paired hermetic test
`skills/e2e-health/scripts/scan-ratelimit-evidence_test.sh` (also run by
`make script-test`) pins the patterns against fixture logs, including the
near-misses that must not match — run it whenever either side changes.

#### Running the evidence check

The evidence check is `skills/e2e-health/scripts/scan-ratelimit-evidence.sh`.
It is read-only (`gh` GETs, on your own token rather than the installation
token it measures) and runs from any checkout with ordinary `gh` auth:

```bash
bash skills/e2e-health/scripts/scan-ratelimit-evidence.sh          # default: 20 runs
bash skills/e2e-health/scripts/scan-ratelimit-evidence.sh --runs 2 # window size, 1-100
```

Pass `--repo OWNER/NAME` to scan an explicit repository; the default is
the one `gh` resolves from the checkout. The scan enumerates completed
`e2e.yml` runs on `main`, keeps the most recent ones whose `behaviour` job
actually ran, and walks every attempt of each kept run —
infrastructure-classified failures retry once, so a passing later attempt
can mask a rate-limited first one. Run conclusions come from run and
attempt metadata, never from log parsing. stdout carries only the JSON
report (`script > report.json` captures it); stderr carries progress and
the summary table (`2> summary.txt`). Exit 0 means the scan completed;
exit 1 means it failed or the report is incomplete — a behaviour-job log
could not be fetched, the affected attempts carry `log_error` entries, and
the verdict may undercount.

The verdict reports both signal levels from one scan. **Strict**
(`runs_with_markers`) counts any marker occurrence; **lenient**
(`runs_with_markers_that_passed`) counts marker-bearing runs that
ultimately passed — the retry-masked occurrences. Which level counts as a
violation is the closure-rule decision recorded alongside the report, not
a scanner behavior. The skill-facing procedure — when to run the scan and
how to read a saved report — is documented in the
[`e2e-health` skill](../../../skills/e2e-health/SKILL.md#rate-limit-evidence-scan);
this section is its contributor-facing counterpart.

### Test actor account permission scope

The three test actor accounts (`fstest-write`, `fstest-triage`, `fstest-outsider`) simulate human collaborators at different permission levels. Their access is deliberately contained so that exfiltrated PATs cannot modify production repositories.

| Property | fstest-write | fstest-triage | fstest-outsider |
|----------|-------------|---------------|-----------------|
| fullsend-ai org member | No | No | No |
| Permission on `fullsend-ai/fullsend` | Read | Read | Read |
| Permission on `fullsend-ai/agents` | Read | Read | Read |
| Write access | Pool-org repos via all-repository write (DEV `halfsend-NN`, STAGE `halfsend`) | Pool-org repos via all-repository triage (DEV `halfsend-NN`, STAGE `halfsend`) | None (outsider) |

**Blast-radius containment:** All three accounts hold classic PATs. Because the accounts are not members of the `fullsend-ai` org and have only read permission on production repositories (`fullsend-ai/fullsend`, `fullsend-ai/agents`), a compromised PAT cannot push commits, merge PRs, or modify settings on any production repo. Write and triage capability comes from all-repository organization roles on the DEV pool orgs (`halfsend-NN`) and the `halfsend` STAGE org, so it survives the ephemeral `test-repo-NN` delete/recreate lifecycle. No write access extends beyond these test-only organisations. The outsider account is not an org member and has no all-repository role.

**Re-verification guidance:** Re-verify account permissions whenever:

- A new test actor account is added
- An existing account is granted additional repository or org access
- The pool-org infrastructure changes (new orgs, new repo naming)

To verify, check org membership and repository permissions via the GitHub API:

```bash
# Check org membership (expect 404 for non-members)
gh api orgs/fullsend-ai/members/fstest-write --silent && echo "member" || echo "not a member"

# Check repo permission (expect "read" or "pull")
gh api repos/fullsend-ai/fullsend/collaborators/fstest-write/permission --jq '.permission'
```

Last verified: 2026-08-10 ([PR #6028 review](https://github.com/fullsend-ai/fullsend/pull/6028#pullrequestreview-3117093403)).

For the reusable test GitHub Apps (`fullsend-test-*`) used by temporary and test mints, see [Test GitHub Apps](e2e-testing.md#test-github-apps) in the e2e testing guide.

See [behaviour-drivers.md](behaviour-drivers.md) for driver configuration and [ADR 0066](../../ADRs/0066-behaviour-tests-with-gherkin-and-drivers.md) for the decision record.

## Fork PR scenarios

Fork dispatch scenarios test harness dispatch on cross-fork pull requests. The shim runs on `pull_request` and skips fork pull requests ([ADR 0164](../../ADRs/0164-run-the-shim-on-pull-request-for-same-repo-prs.md)), so fork pull request events (open, label, push) never dispatch a harness; each scenario dispatches through a maintainer's slash command on the fork pull request (`the <actor> posts "..." on the fork pull request`).

The built-in review and retro reach fork pull requests through the `fullsend-fork-pr.yaml` stub and the shim's `workflow_run` trigger. The GitHub emulator sends no `workflow_run` event, so `fork-bash-routing.feature` keeps one emulator scenario (an outsider's fork PR, reviewed only after the write actor's `/fs-review`, which no automatic review can race) and one live-only scenario tagged `@requires:capability:fork-pr-workflow-run` (an org fork PR opened by the e2e identity, reviewed with no comment). The route job's unit tests (`internal/scaffold/fork_pr_workflow_run_test.go`) cover the guards: stale head SHA, unauthorized author, close window, closer permission.

### Logical fork name → leased base

Gherkin keeps a stable logical name (for example `"test-repo-fork"`). At runtime, `Given a fork` remaps that name to **`{World.RepoName}-fork`** when the scenario has leased a numbered base (for example leased `test-repo-07` → actual fork repo `test-repo-07-fork`). Feature files should keep using `"test-repo-fork"`; do not hard-code `test-repo-NN-fork` in Gherkin.

### Pool-org prerequisites

Fork scenarios require the pool org to have:

- **Permission to create forks** of the leased enrolled base (`test-repo-NN`) under the same org. The `Given a fork` step creates `{leased}-fork` idempotently when missing.
- **The same installation token** must have write access to both the base repo and the fork repo within the org, since the e2e bot commits to the fork and opens cross-fork PRs.

Scenarios that fork as a human-like test actor (`owned by the outsider`) additionally require:

- **The actor can fork the leased base into its own account.** The base is public, so a user with no collaborator access can fork it.
- **The actor's PAT can create, write to, and delete repositories in its own account**, because the actor commits to its fork, opens the PR, and `CleanupScenario` deletes the fork as that actor. A classic PAT needs the `public_repo` and `delete_repo` scopes.

### Fork lifecycle

| Resource | Lifecycle | Cleanup |
|----------|-----------|---------|
| Fork repo | Per-scenario (`{RepoName}-fork`); created on demand | Deleted by `CleanupScenario` |
| Fork branches | Per-scenario | Deleted by `CleanupScenario` (before repo deletion) |
| Fork PRs | Per-scenario | Closed by `CleanupScenario` |

Fork repos are **ephemeral**: created when the `Given a fork` step runs and deleted by `CleanupScenario` after the scenario completes. Fork PRs are opened against the base repo (not the fork). `CleanupScenario` closes them via `CloseIssue` on the base repo, deletes the head branch on the fork repo, and then deletes the fork repo itself. Do **not** mint-enroll fork names — forks are PR sources only; mint stays on the enrolled base.

A fork **owned by a test actor** lives in that actor's own account, not the pool org. The forge names it, by default after the base repo (for example `fstest-outsider/test-repo-07`), and adds a numeric suffix when the actor already has a repo with that name. The logical fork name in Gherkin is not used. `World.ForkSCM` records the actor's driver, and fork-side operations go through it: branch creation, commits, and the branch and repo deletes in `CleanupScenario`. The e2e installation token has no access to a personal account. The pool's repo ensurer only deletes leftover `{name}-fork` repos inside the org, so a fork whose cleanup failed stays in the actor's account until someone deletes it.

### Background step usage

Fork scenarios share a common `Background:` block that sets up the enrolled test repository and the fork:

```gherkin
Background:
  Given the enrolled test repository
  And a fork "test-repo-fork" of the enrolled test repository
```

The `Given a fork` step remaps the logical name as above and is idempotent for that actual fork repo. Each scenario then creates its own branch and PR within the fork.

Two fork steps take an optional actor suffix. The actor is one of `write actor`, `triage actor`, or `outsider`, the same names the actor steps use (see [Test actor account permission scope](#test-actor-account-permission-scope)). Without the suffix, both steps act as the e2e identity:

- **`a fork "<name>" of the enrolled test repository owned by the <actor>`** forks the leased base into the actor's own account. See [Fork lifecycle](#fork-lifecycle).
- **`a fork pull request is opened by the <actor>`** prepares the head branch through the fork owner's driver and opens the PR as the actor. The actor is then both the PR author and the sender of the `opened` event.

### Fork PR behaviour contract

The `fork-dispatch.feature` file defines the canonical fork-PR behaviour contract for `harness-dispatch`. Each CEL port PR ([#2896](https://github.com/fullsend-ai/fullsend/issues/2896)–[#2901](https://github.com/fullsend-ai/fullsend/issues/2901)) should follow this contract when adding fork-PR rows to the agent's harness behaviour feature file.

| Scenario | Expected | How tested |
|----------|----------|------------|
| Fork PR label is skipped; a write actor's comment matches the CEL trigger | Label: agent did not run. Comment: agent runs via `harness-dispatch`; workflow completes | Negative check after the label, then positive dispatch + artifact assertion |
| Kill switch active (`kill_switch: true`) on fork event | Empty matrix, exit 0 | Separate scenario; `the kill switch is active` step + assert agent did not run |
| Disabled harness (`enabled: false`) on fork event | Empty matrix, exit 0 | Disabled harness in positive scenario; assert agent did not run |
| Fork PR `synchronize` does not dispatch; a later comment does | Push: agent did not run. Comment: harness dispatched exactly 1 time; workflow completes | Separate scenario with sync commit, then a comment |
| CEL `is_fork` exclusion (`!event.state.change_proposal.is_fork`) | Empty matrix, exit 0 | Harness with `is_fork` guard in positive scenario; assert agent did not run |
| Comment on a fork PR matches the CEL `trigger`; unauthorized actor ([ADR 0054](../../ADRs/0054-require-authorization-on-all-agent-dispatch-paths.md)) | Empty matrix, exit 0 — no agent run | `platform/actor-authorization.feature`. The outsider opens a PR from its own fork and comments on it; assert the harness dispatch completed with an empty matrix and was dispatched exactly 0 times, then the write actor's comment as the positive control |
| Human actors at each permission level comment `/fs-do` and add a label | Each harness is dispatched or not by the actor's role: the write actor starts the triage-level and write-level harnesses, the triage actor only the triage-level one, the outsider none; the label harness runs for both labelers | `platform/actor-authorization.feature`, the `<actor> comments "/fs-do" and labels the issue` outline |
| Bot actors (review, coder and triage role bots, the e2e bot) and the write actor as a control comment `/fs-do` and add a label | One harness per bot role triggers on `/fs-do` with `event.actor.bot_role == "<role>"`; one harness triggers on the label. The shim forwards `/fs-` comments from bots, so a comment reaches the bot-role lookup. Each registered role bot dispatches only the harness of its own role. The write actor (a human, so no bot role) and the unregistered e2e bot (denied by the lookup before CEL) dispatch no role harness. Every actor's label dispatches the label harness, because label-added events skip the lookup. The matrix counts the dispatches of each harness per actor | `platform/bot-actor-authorization.feature`, the `registered <actor> posts "/fs-do" and labels the issue "do-it"` outline and the `<actor> posts "/fs-do" and labels the issue "do-it" without a bot role` outline. See [Bot actor steps](#bot-actor-steps) |
| The three role bots and the e2e bot submit a review comment on a pull request, with the write actor's review as a control | A pull request review is a bot transition the shim forwards, so it reaches the dispatch-time bot-role lookup. Each registered role bot dispatches the harness of its own role (`event.actor.bot_role`) and the unrestricted `on-review` harness. The unregistered e2e bot dispatches nothing, not even `on-review`, until the write actor's review dispatches it. A failed lookup cannot be induced against the deployed mint; the unit tests of the gate cover it | `platform/bot-actor-authorization.feature`, the `registered <actor> submits a review comment on a pull request` outline and the `unregistered e2e bot submits a review comment on a pull request` scenario |

**Kill switch vs disabled harness:** These are distinct mechanisms. The **kill switch** (`kill_switch: true`, settable in either `config.yaml` or `config.base.yaml`) is a global emergency stop that blocks *all* harness dispatch for the repo — tested in its own scenario because no positive harness can run alongside it. A **disabled harness** (`enabled: false` per agent entry) only prevents that single agent from running — tested as a piggyback negative assertion in the positive-path scenario.

**Consolidation pattern:** To conserve parallel execution slots, add negative-path harnesses (disabled agent, CEL exclusion) alongside the positive-path harness in a single scenario rather than creating separate scenarios. The positive harness wait acts as the settle window for negative assertions (piggyback pattern — see `negativeSettleDuration` in `dispatch.go`). The kill switch scenario cannot be consolidated because it blocks all harnesses.

**Unauthorized-actor denial:** The row lives in `e2e/behaviour/features/platform/actor-authorization.feature`, the canonical default platform actor authorization matrix, rather than in `fork-dispatch.feature`. Fork pull request events never dispatch on `pull_request` (ADR 0164), and GitHub holds a first-time contributor's run for approval, so the denial is exercised through a comment on the fork pull request. The dispatch gate (`harnessdispatch.IsEventAuthorized`, then the per-harness `role:` threshold from `IsHarnessAuthorized`) applies the `fork-auth-probe` harness's `role: triage` threshold to the comment, and the scenario orders its steps as follows:

1. The outsider comments `/fs-fork-auth` on its own fork pull request. The denial assertions (`the harness dispatch completes with an empty matrix`, then `dispatched exactly 0 times`) follow. The first is the one that checks the required outcome: the count also passes when the dispatch job errored or when no run was created, because it does not count a run without an agent job.
2. The write actor then comments `/fs-fork-auth`, which must dispatch. This positive control shows that the harness is registered and its trigger matches the comment, so the denial cannot pass just because the harness never loaded.

### Dispatch step reference

**`a fullsend file "<path>" with:`** — Commits the doc string to `.fullsend/<path>` in the test repository, for a file a harness names by a path relative to the fullsend directory, such as a skill override source. The path must stay inside `.fullsend`.

**`a disabled custom harness "<name>" with:`** — Registers the harness YAML under `.fullsend/harness/<name>.yaml` and adds an agent entry with `enabled: false` to the repo's `config.yaml`. Use this step for negative dispatch assertions where a single agent should be excluded while other agents in the same scenario continue to run. This is *not* the kill switch; for the global emergency stop that blocks all harnesses, use `the kill switch is active`.

**`the harness dispatch completes with an empty matrix`** — Waits for the harness workflow run(s) created since the last trigger step, then requires every run that was not cancelled or skipped (a skipped run, such as the shim run for a bot comment, ran no job) to have completed with its `Harness dispatch` job succeeded and no `Harness run (<agent>)` job scheduled. It fails if the dispatch job failed or an agent was scheduled, and keeps waiting while no run exists yet or a run is still in progress, so a denial is never inferred from a missing or failed run. Pair it with `agent did not run` and `dispatched exactly 0 times` for denial scenarios. It needs a CI driver that implements the optional `ci.EmptyMatrixWaiter`; the GitHub Actions driver does.

**`the harness "<agent>" run was skipped by its pre-script`** — Downloads
the artifacts for `<agent>` from the workflow run the scenario is tracking
and requires every matching artifact to satisfy two things. First, its
host-written `run-telemetry.jsonl` must
record `fullsend.prescript.skipped=true` on its root `run` span. Second, no
agent output (`agent-result.json`, or the dummy runtime's
`behaviour-results.json`) may be present. A skipped run still uploads its
artifact and its workflow still succeeds, so
`the harness "<agent>" workflow completes successfully` passes either way.
Use this step after that one, which records the run. On failure it reports
what it found: `fullsend.prescript.skipped=false`, a missing attribute (the
harness has no pre-script), missing telemetry, or the agent output files
that were present.

**`a changes-requested review is submitted on the pull request`** — Submits a `REQUEST_CHANGES` review on the scenario's pull request as the e2e identity, a bot that is not the registered review bot, and restarts the trigger time. GitHub only. GitHub refuses a changes-requested review on the reviewer's own pull request, so a test actor must open it (`the write actor opens a pull request`).

**`the kill switch is active`** — Sets `kill_switch: true` in the repo's `config.yaml` (the overlay), causing `Dispatch` to return an empty matrix for *all* agents. Use this step in a dedicated scenario where no harness should run. Because the kill switch blocks everything, it cannot share a scenario with a positive-path harness.

**`the kill switch is active in config.base.yaml`** — Sets `kill_switch: true` in `config.base.yaml` (the central/base layer) instead, leaving `config.yaml` unset. Use this step to verify that a base-file kill switch halts dispatch the same way an overlay one does, since the two files are read independently.

## Forge operational constraints

When modifying behaviour test repo provisioning, fork handling, or workflow dispatch, be aware of these constraints. They are not enforced by the compiler or linter — violations surface as cryptic API errors or silently dropped events in CI.

### `auto_init` creates an initial commit

The forge's `CreateRepo` uses `auto_init`, which creates an initial commit containing a README. Do **not** call `CreateFile("README.md")` (or any file that `auto_init` already provides) on a newly created repo — the GitHub API returns a 422 because the file already exists in the initial commit.

If a scenario needs to seed additional files, use a filename that does not collide with the `auto_init` commit (e.g., `seed.txt` instead of `README.md`), or check for existence first.

Reference: the slot allocator's `Claim` in [`slotpool.go`](../../../pkg/behaviourtest/drivers/install/slotpool.go), which creates each slot repo with `CreateRepo`.

### An existing slot repo is never deleted during provisioning

A slot repo that already exists is another holder's lease, possibly a concurrent suite's. A `CreateRepo` "already exists" on a slot name therefore means *occupied*. The allocator moves on to another slot and never deletes the repo to free the name. The only exception is a repo carrying one of the allocator's own pending claim nonces, which it adopts (see `slotpool.go`). The ensurer never creates, deletes or resets a slot repo. It waits for the claimed repo to become visible (`awaitCreation`) and fails the allocation if it never does. Slot repos abandoned by crashed runners are reclaimed only by the [repo-slot GC](#repo-slot-gc), under its age and ownership checks.

GitHub's reads are not monotonic. A `GetRepo` right after a create can 404, and a `GetRepo` right after a delete can still return the deleted repo. So `awaitCreation` polls with backoff, and the allocator's `StillOwns` retries a 404 with the same backoff for a lease claimed in the last two minutes. It reports the lease lost after a 404 on every attempt, or at once when a read returns a different repository (by ID or description nonce). Each time it reports a lease lost, it logs a `[slots]` line with the reason. The release path checks repository identity before and after its `DELETE` instead of trusting a single read.

Reference: [`awaitCreation`](../../../pkg/behaviourtest/drivers/install/ensure.go), [`deleteLeftoverFork`](../../../pkg/behaviourtest/drivers/install/ensure.go), and the allocator's `StillOwns` and `Release` in [`slotpool.go`](../../../pkg/behaviourtest/drivers/install/slotpool.go).

### Fork name derivation depends on `World.RepoName`

The `Given a fork` step resolves the fork repo name by replacing the `test-repo` prefix with `World.RepoName`. For example, the logical Gherkin name `"test-repo-fork"` with a leased base `test-repo-07` resolves to `test-repo-07-fork`.

When modifying repo naming, leasing, or provisioning logic, verify that fork steps still resolve correctly. If `World.RepoName` changes (e.g., because leasing logic changes), fork resolution breaks — scenarios that use `Given a fork` will create or look for the wrong repo.

Reference: [`resolveForkName`](../../../pkg/behaviourtest/steps/fork.go) — maps logical fork names to actual repo names based on the leased base.

### Fork name uniqueness lags deletion

GitHub's repository-name uniqueness constraint can lag `DeleteRepo`. `GetRepo` may already 404 while creating a fork with the same name still returns `403 Name already exists on this account`. `CleanupScenario` deletes the fork without waiting for uniqueness — a 404 is not a sufficient signal. The `Given a fork` step retries `CreateFork` on that collision until GitHub releases the name.

Reference: [`createFork`](../../../pkg/behaviourtest/steps/fork.go) — retries name-collision errors from `CreateFork`.

### Actor forks share one account's rate limit

Every `owned by the outsider` fork scenario creates its fork under the same personal account, `fstest-outsider`. The fullsend-ai/agents behaviour suite also uses that account, with its own token. GitHub does not document how it keys its secondary rate limits; this section assumes they apply per account, so every shard and merge group in fullsend and fullsend-ai/agents shares one limit for content creation.

GitHub can answer `POST /forks` with a rate-limit 403 even when the account's core quota is nearly full. In #10370 that 403 carried no `Retry-After` and was still there when the infrastructure retry ran about 15 minutes later. GitHub warns that "continuing to make requests while you are rate limited may result in the banning of your integration", so the step sends few, widely spaced requests:

- The fork request does not retry a rate limit itself (`forge.WithoutRateLimitWait`).
- After a rate-limited request, the step waits 2, 4, 8 and then 14 minutes before each repeat: at most 5 rate-limited requests per fork. Setup runs before any fork, so the deadline below usually cuts the last wait. When `Retry-After`, or the reset of an exhausted core quota, is further off than the scheduled wait, the step waits that long instead.
- No wait may end more than 28 minutes after the test binary started. CI refuses the infrastructure retry once attempt 1 has run 40 minutes (`INFRA_RETRY_MAX_ATTEMPT1_SECONDS`), counted from before `go test` builds the binary, and `go test` stops at 45 minutes. The 28 minutes leave room for the build (about 1 to 3 minutes), up to 2 minutes of "already being forked" polling, and about 5 minutes for the rest of the scenario. The step does not start a wait that would end later. A fork that is first rate limited after the deadline makes one request and fails; the client's old 5 retries over about 4 minutes did not outlast this limit either.

When the schedule runs out or the deadline is near, the step fails with `fork creation still rate limited after N attempts over ...`, wrapping the client's `rate limit: not waiting to retry POST .../forks` error. That error is classified `infrastructure` (see [Failure classification and infrastructure retry](#failure-classification-and-infrastructure-retry)).

Reference: [`awaitForkRateLimit`](../../../pkg/behaviourtest/steps/fork.go) — waits out rate limits on actor fork creation.

### Actions workflow readiness after repo creation

After creating a repo and committing workflow files via `fullsend github setup`, GitHub Actions needs time to index the workflow before it can receive dispatch events. Events dispatched before the workflow is indexed are **silently dropped** — no error is returned, but the workflow never runs.

The install driver's internal ensurer handles this by polling `GetWorkflow`
until the workflow is visible and its state is `active`. Polls back off
exponentially from 5 seconds to a 30-second cap, for up to 5 minutes.
`active` can come before Actions reacts to events
([#9779](https://github.com/fullsend-ai/fullsend/issues/9779)). So the first
`active` poll must be confirmed by a second poll 5 seconds later, and the
ensurer then waits 15 seconds more before handing the repo to the scenario.
A confirming poll that does not see `active` resumes normal polling. This
gate is a heuristic. When the first event still starts no run, the failure
is classified `infrastructure` (see
[Failure classification](#failure-classification-and-infrastructure-retry)).

Indexing on a freshly created repo sometimes never finishes within the 5
minutes, so a timeout
does not fail the allocation straight away: the driver releases the slot
(deleting its repo), claims a fresh repo, installs, and waits again, up to 2
claimed repos in total
([#8654](https://github.com/fullsend-ai/fullsend/issues/8654)). The ensurer
itself never recreates a slot repo. Context cancellation and API errors other
than "not found" do not claim a fresh repo. When writing new provisioning code
or modifying the install flow, always poll for workflow readiness before
dispatching events that depend on the workflow.

Reference: [`awaitWorkflowReady`](../../../pkg/behaviourtest/drivers/install/ensure.go) — polls `GetWorkflow` until two polls in a row see the workflow active, then waits a short settle time; [`AllocateLease`](../../../pkg/behaviourtest/drivers/install/composed.go) claims a fresh repo when it times out.

### CI timeout budgeting for lazy provisioning

Each lease of a pool repo adds approximately 3–5 minutes of overhead (delete
leftover state + create + `github setup` + Actions settle, which includes
about 20 seconds to confirm the workflow is active and let it settle; the
first lease of each name also resolves inference WIF), including when a later scenario reuses
the same `test-repo-NN` name. A lease whose workflow Actions does not index in
time can take about 10 minutes longer: up to two 5-minute settle waits plus one
more claim and `github setup`
([Actions workflow readiness](#actions-workflow-readiness-after-repo-creation)).
This happens rarely, so it is not budgeted per lease, but it reduces the slack
for the whole suite. The behaviour job's `timeout-minutes` in `e2e.yml` and the
`go test -timeout` in the Makefile must account for this overhead across all
leases in the suite. A not-dispatched scenario's grace wait runs before, and
outside, `failureLogBudget`, so it can add up to 2 minutes of After-hook time
on top of the 2-minute log-collection budget. Total grace wait time across
the test process is bounded at about 6 minutes
([Dispatch diagnostics](#dispatch-diagnostics)).

Current budget: **45 minutes per `go test` attempt** and **100 minutes for the CI job**. The job budget carries one [infrastructure-classified retry](#failure-classification-and-infrastructure-retry): both Make targets run through `scripts/run-with-infra-retry.sh`, and a retried run executes a second `go test`, for the failed scenarios only, with its own 45-minute `-timeout`. The wrapper refuses the retry when attempt 1 ran longer than `INFRA_RETRY_MAX_ATTEMPT1_SECONDS` (3000 in CI), so attempt 2 always has 45 minutes left in the job. Keep `go test -timeout` at or below 45 minutes — it is the per-attempt bound the [repo-slot GC](#repo-slot-gc) age guarantee rests on — and never above the job's `timeout-minutes`, or the Go process is killed mid-test with no artifact collection. If adding scenarios that lease additional repos (or increase reuse of the 12-slot pool), verify that the total provisioning overhead plus test execution time fits within one attempt's budget. The [GitHub mint scope scenarios](#github-mint-scope-scenarios) and the [GitHub bot-role lookup scenarios](#github-bot-role-lookup-scenarios) lease one repo per Examples row. The same rule applies to the `playback-test` target and to any CI job that runs it.


Reference: [`.github/workflows/e2e.yml`](../../../.github/workflows/e2e.yml) behaviour job `timeout-minutes` and `Makefile` `behaviour-test` target.

## URL-sourced harness scenarios

URL dispatch scenarios test `FetchAgentHarness` URL resolution for agents whose harness YAML lives in a separate hosting repository rather than the local config directory.

### Harness-hosting repository

The `Given a harness-hosting repository "<name>"` step creates a public repository in the pool org to host harness YAML files. The repo is:

- **Ephemeral / per-scenario** — created per-scenario and deleted by `CleanupScenario` (same lifecycle as fork repos). When a leased repo is in use, the logical name is remapped via `resolveHostRepoName` (e.g. `"url-harness-host"` + leased `"test-repo-07"` → `"test-repo-07-url-harness-host"`) so parallel scenarios each get their own isolated hosting repo.
- **Public** — required for unauthenticated `raw.githubusercontent.com` access. The step calls `EnsureRepoPublic` to detect and fix org policies that force repos private.

### URL-sourced custom harness

The `Given a URL-sourced custom harness "<name>" with:` step:

1. Commits the harness YAML to the hosting repo at `harness/<name>.yaml`
2. Commits any relative resources (agent, policy files) referenced in the YAML (ADR-0045)
3. Verifies accessibility via the Contents API and unauthenticated raw URL
4. Registers the agent in `config.yaml` with the raw URL (including `#sha256=` integrity hash)
5. Adds the hosting repo URL prefix to `allowed_remote_resources`

Variants:
- `with bad integrity hash:` — injects a wrong SHA256 to test integrity failure
- `not in allowlist with:` — omits the URL prefix from the allowlist to test validation

### Background step usage

URL dispatch scenarios share a common `Background:` block:

```gherkin
Background:
  Given the enrolled test repository
  And a harness-hosting repository "url-harness-host"
```

### FetchPolicy and binary freshness

URL-dispatch scenarios require a vendored CLI binary that includes `FetchPolicy`-aware harness dispatch. Production dispatch uses `fetch.DefaultPolicy` (allows `github.com` and `raw.githubusercontent.com`) when `Options.FetchPolicy` is nil — this is what enables URL-sourced agents to resolve `raw.githubusercontent.com` URLs.

The install driver's internal ensurer always re-vendors the CLI binary (`github setup --vendor`) even when a prior install's post-install validation passes. This guarantees leased pool repos run the binary built from the current checkout rather than a stale binary from a previous CI run. Without re-vendoring, pool repos that passed validation would keep a pre-fix binary and silently fail to dispatch URL-sourced agents.

`doEnsure` always installs and settles. Every lease starts from a repo its claim just created, so there is no re-vendor path that skips the settle wait: the settle step runs on every ensure.

## GitHub mint scope scenarios

`e2e/behaviour/features/platform/mint-scope.feature` covers the GitHub per-repo mint request contract with real GitHub Actions OIDC tokens. It sends requests to the suite's own mint: the preview mint on `dev`, the stage mint on `stage`. A `Scenario Outline` holds the matrix, and each Examples row is one request and its expected result:

| Column | Values |
|--------|--------|
| `forge` | `github` (the only supported forge; the feature is tagged `@skip:gitlab`) |
| `role` | A `fullsend-test` role: `triage`, `coder`, `review`, `retro`, `prioritize`, `fullsend` |
| `repos` | `shim repo` (the leased repository), `other repo` (another repository of the same org, see below) or `*` |
| `level` | `read` or `write` |
| `workflow host` | `approved` or `unapproved` |
| `outcome` | `minted`, `scope-denied` or `host-denied` |
| `target repo` | `shim repo` or `none` |
| `selection` | The token's `repository_selection` (`selected`), or `none` |

Every role mints at both levels for its own repository. Wildcard and other-repository scopes are denied (`scope-denied`), and an unapproved workflow host is denied (`host-denied`).

Every row also checks the mint's `Strict-Transport-Security` header
against the value in the step (`max-age=31536000`, see
[HTTP Strict Transport Security](../infrastructure/mint-administration.md#http-strict-transport-security)).
Each probe job records the header of its `/v1/token` response and of a
`GET /health` it makes first. The step requires the exact value from both
jobs. The control's 200 covers a success response, and the subject's 401
or 403 in denial rows covers error responses.

Out of scope: the deprecated per-org installation mode, the infrastructure-only `e2e` role, cross-organization minting, and GitLab or Forgejo minting.

### Probe topology

The probe adds and changes no committed fullsend workflow, and runs no harness or dummy runtime. For each row the steps:

1. Create a temporary, public host repository in the pool org and commit the reusable probe workflow (`pkg/behaviourtest/steps/mint_probe_workflow.yml`) to it. The approved host is `test-repo-NN-mint-host`. Both CF mint drivers list that name in the mint's `WORKFLOW_HOST_REPOS`, next to the pool repos (see [Install driver (unified)](behaviour-drivers.md#install-driver-unified)). Unapproved-host rows also create `test-repo-NN-mint-unapproved`, which no list names.
2. Push a shim workflow to a temporary branch (`behaviour/mint-probe-<nonce>`) of the leased repository. On that push, the shim calls the probe workflow twice in one run and passes the repository's `FULLSEND_MINT_URL` variable to both jobs.
3. Wait for that run, download each job's result artifact and classify it.

The leased repository is the OIDC `repository` claim (the shim) and the host repository is the `job_workflow_ref` claim, so the two are always different repositories. The probe reports both claims, and the outcome step checks them. `other repo` is the approved host itself: it is in the same org and covered by the role's App installation, so a denial cannot come from a missing repository. `CleanupScenario` deletes the shim branch and the host repositories, and the leased repository is deleted when it is deallocated.

### Telling denials from failures

Each probe job requests one token with the job's OIDC token, then masks and revokes any token it gets. It uploads a compact JSON result: the outcome (`minted`, `denied` or `error`), the mint's HTTP status and error message, the two claims, a minted token's `repository_selection`, granted repositories and granted permissions, and the `Strict-Transport-Security` values of the `/v1/token` and `/health` responses (`hsts_token`, `hsts_health`). It also records the `/health` HTTP status (`health_status`) and, for a `/v1/token` or `/health` response that is an HTML page rather than the mint's JSON, the page's Cloudflare error code and Ray ID (`token_html`, `health_html`). No token is kept. The job exits 0 whatever the mint answers, and the upload requires the result file, so a missing result fails the run.

The steps report a policy denial separately from an infrastructure failure. These are infrastructure failures, and none can satisfy an expected denial:

- an OIDC failure: no OIDC token was obtained, or the probe could not verify it (see below);
- a transport failure: the mint request did not complete;
- a server failure: an unexpected HTTP status, such as a 422 for a missing App permission, or a 5xx;
- a malformed result: a 200 without a usable token;
- a configuration failure: no `FULLSEND_MINT_URL`;
- a workflow failure: the run did not succeed;
- a result-artifact failure: the artifact is missing or holds an unknown outcome.

A scope denial must be a 403 with one of the mint's repos-scope messages (`validateReposScope` in `internal/mintcore`). Any other 403, for example `role not allowed`, is a misconfiguration, not a scope denial. A workflow-host denial is a 401. The mint answers `authentication failed` both when the workflow host is not approved and when OIDC verification fails. To rule out the latter, the same run makes a **control** request: same role and level, the leased repository only, through the approved host. The control must mint a `selected` token for the leased repository with the role's canonical permissions, or the row fails whatever the subject request returned.

The control rules out an OIDC failure common to both requests, but not one specific to the subject's token. So each probe job also verifies its own OIDC token before it calls the mint: the RS256 signature against GitHub's published signing keys, the issuer, the `fullsend-mint` audience, and `exp`/`nbf`. A token that fails is reported as an OIDC failure and the mint is not called. The result carries `oidc_verified`, and a 401 `authentication failed` counts as a host denial only when it is `true`. The mint's 401 stays generic on purpose, so no mint-side denial reason is needed. The step log prints only the outcome, error class, HTTP status and `oidc_verified`; the mint's message is kept in the artifact alone.

A minted token's granted permissions are compared with the role's canonical set at the requested level. Permissions the mint may drop while an installation catches up (`coder`'s `packages:read`) may be absent, and ones it may downgrade (`review`'s `contents:write`) may be granted at a lower level. Nothing else may differ. The expected sets duplicate `canonicalRolePermissions` and `optionalRolePermissions` in `internal/mintcore/github.go`, because `pkg/behaviourtest` must not import mintcore (see [Version pinning](#version-pinning-for-fullsend-aiagents)). Change both together. `TestMintScopeFeature_RowsMatchSteps` checks that every Examples row matches the step patterns and that every role mints at both levels.

### Budget

Each row is a scenario that leases a pool repository, so the 18 rows add 18 leases (about 3–5 minutes of provisioning each) to the [CI timeout budget](#ci-timeout-budgeting-for-lazy-provisioning). Each probe run is short: two parallel jobs that each make one HTTP request. If the suite outgrows the budget, grow the pool through `DefaultPoolSize` (`pkg/behaviourtest/drivers/install/driver.go`). Update the pool-sized infrastructure in the same change, for example `POOL_REPO_COUNT` in the inference gateway setup script, and deploy it before the larger pool is used (see the "Pool change" step in [e2e-testing.md](e2e-testing.md#who-runs-it-and-when)).

## CLI mint status scenarios

`e2e/behaviour/features/platform/mint-status.feature` checks that an operator who knows only the mint address and has an authorized GitHub account gets the mint's status through the CLI: `fullsend mint status --mint-url <mint address>`. The target is the suite's own mint: the preview mint of the leased org's mint group on `dev`, the STAGE mint on `stage`. Both CF mint drivers deploy it with `--status-auth oidc,github --status-github-group <org>/mint-status`, where `<org>` is one pool org picked once per job, and the write actor is the only member of that team (see [Mint status team](e2e-testing.md#mint-status-team)). The steps get the address from the install driver through the lease: the scenarios lease a pool slot (`givenEnrolledTestRepository`) and read `RepoLease.MintURL`. The lease also carries the status group and the mint's workflow hosts (`World.MintStatusGroup`, `World.MintWorkflowHostRepos`), which the failure diagnostic and the facts check use instead of deriving them from the scenario's org. The optional `install.MintURLReporter` interface is the fallback for drivers that do not lease slots.

The steps run the suite's CLI binary (`World.CLIBinary`) with only `--mint-url`, never `--project`. The CLI gets a clean environment. It inherits only `PATH`, `TMPDIR`, the proxy variables and `SSL_CERT_FILE`/`SSL_CERT_DIR`. It gets a fresh `HOME` and gh config directory, and `GH_TOKEN` set to the credential under test. The GitHub Actions OIDC variables, which the behaviour job has because it declares `id-token: write`, are withheld, so the CLI cannot authenticate with OIDC before it falls back to the user token. GCP project and credential variables, `GITHUB_TOKEN` and `FULLSEND_MINT_URL` are withheld too. The status facts are read from the CLI's output, and nothing calls `/v1/status` directly:

- authenticated via `GitHub`, in the step line and the summary;
- the URL the CLI reports is the address it was given;
- no caller organization, which only OIDC status auth reports;
- every `fullsend-test` role is listed, and the summary's role count matches the list;
- the workflow host repositories are exactly the mint group's configured hosts (or, for a driver that reports none, all in the scenario's org), and the scenario's own leased repository is one of them.

A failure has one of four classes, and the step error starts with the class. A Cloudflare error page from a preview mint is the exception: the failure is marked infrastructure, so its message starts with `infrastructure failure (preview mint answered a Cloudflare HTML 5xx):` and the class follows:

| Class | Meaning |
|-------|---------|
| `authentication` | The mint rejected the credential (the CLI's `authentication failed for /v1/status`) |
| `transport` | The CLI could not reach the mint, or did not finish within 3 minutes |
| `deployment` | The install driver reported no mint URL, or the address answered but not as a mint's status API (an unexpected HTTP status or an unparsable response) |
| `assertion` | The CLI succeeded but reported the wrong facts, printed the credential, or a failure was expected and did not happen |

The mint answers a GitHub token it does not accept with the same 401 in three cases: the token is invalid, its user is not an active member of the status group, or the mint was deployed without GitHub status auth. A rejected write actor credential is therefore an authentication failure whose message names all three causes. A missing or misconfigured status group can never pass.

The Scenario Outline holds a negative control for each failure class, and none of them may pass as a success. An `invalid credential` must fail as `authentication`. The `unreachable mint address` (`https://127.0.0.1:1`) must fail as `transport`. The `suite mint address with a non-mint path` (the suite mint address plus `/not-a-mint`, which the mint answers with 404) must fail as `deployment`. The deployment control sends the write actor credential only to the suite's own mint.

The steps register the credential with the secret redactor. They store only redacted CLI output and save it as `mint-status-<scenario>-*/cli-output.txt` under `BEHAVIOUR_ARTIFACT_DIR`. The last step of each scenario fails if the raw CLI output held the credential, or if any file under `BEHAVIOUR_ARTIFACT_DIR` holds the write actor's PAT. In CI the PAT is a repository secret, so GitHub Actions also masks it in the job log.

## GitHub bot-role lookup scenarios

`e2e/behaviour/features/platform/bot-role-lookup.feature` covers the GitHub bot-role lookup ([ADR 0107](../../ADRs/0107-bot-identity-resolution-for-dispatch-authorization.md)): the mint's `POST /v1/bot-role`, called with a real GitHub Actions OIDC token, against the suite's own mint. It reuses the [mint probe topology](#probe-topology): the steps commit a reusable probe workflow (`pkg/behaviourtest/steps/bot_role_probe_workflow.yml`) as `.github/workflows/bot-role-probe.yml` to the slot's approved host `test-repo-NN-mint-host`, then push a shim to a temporary branch (`behaviour/bot-role-probe-<nonce>`) of the leased repository. The suite's mints accept any workflow basename (`ALLOWED_WORKFLOW_FILES` is `*` on the preview and stage mints). Each Examples row is one identity:

| Identity | Subject lookup | Expected outcome |
|----------|----------------|------------------|
| `registered:<role>` | `<app set>-<role>[bot]`, where the app set is `BEHAVIOUR_APP_SET` (default `fullsend-test`, see `install.AppSet`) and the role a `fullsend-test` role | `recognized` with that role |
| `unregistered-e2e` | The suite's own e2e App, discovered at runtime from the suite's GitHub credential. It must be a `[bot]` login and none of the registered logins, or the row fails as an infrastructure failure | `no-match` |
| `claimed-in-event` | The suite's e2e App, with `"role":"review"` added to the request body, which the mint must ignore | `no-match` |
| `forced-failure` | The registered review bot, sent with a credential that keeps the verified token's header and payload but replaces its signature | `lookup-failed` |

The same run makes a **control** lookup of the registered review bot, which must answer 200 `recognized` with role `review`, from a token the probe verified, with the leased repository as the OIDC `repository` claim. Otherwise the row fails as an infrastructure failure. As in the mint probe, each job verifies its own OIDC token first (`oidc_verified`). Probe-side configuration, OIDC and transport failures are always infrastructure failures, and so is a lookup-mode answer that `botidentity.ParseMintBotRoleResponse` rejects. A forced failure counts as `lookup-failed` only for a verified token answered 401 `authentication failed`. Any other status is an infrastructure failure, and a 200 fails the row because the mint accepted an invalid credential. No infrastructure failure can satisfy an expected outcome.

The probe uploads only the request fields, `oidc_verified`, the two OIDC claims, the HTTP status, the `outcome`, `role` and `error` strings of the mint's body (each at most 300 characters), and a probe-side error class. It never writes a token. The remaining steps project the subject's outcome onto a normalized actor with `botidentity.ApplyBotRoleResult`, and check the event-level pre-CEL gate (`harnessdispatch.IsEventAuthorized`) for a non-label `review_submitted` event. A `no-match` and a `lookup-failed` are both denied before CEL, and `role_verified` (`true` and `false`) keeps them apart. `fullsend dispatch` runs the same lookup for bot actors of `gha-event` input, before CEL routing and harness dispatch; its Go path is covered by `internal/cli/dispatch_botrole_test.go`. `TestBotRoleLookupFeature_RowsMatchSteps` checks every Examples row against the step patterns and classification. Each of the 4 rows leases a pool repository.

### Bot actor steps

`the <bot> posts "<text>" on the issue` and `the <bot> labels the issue
"<label>"` make a bot act on the scenario's issue, the way `the <actor> posts
...` does for the human test actors. `the <bot> submits a review comment on the
pull request` submits a COMMENT review on the scenario's pull request (open it
first with `a pull request is opened`). The shim forwards both a bot's `/fs-`
comment and a bot's review to dispatch. The bots are `review bot`, `coder bot`, `triage bot`
and `e2e bot`. The triage bot's token has no `pull_requests` permission, so it
cannot submit a review and has no row in the review scenario.

- The `e2e bot` is the suite's own installation identity behind `World.SCM`. No
  role of the app set uses it, so the mint has no registered role for it.
- A role bot acts through the GitHub App of its role. The step pushes a
  workflow (`bot-actor-<nonce>`, triggered by a push to the temporary branch
  `behaviour/bot-actor-<nonce>`) to the leased repository and waits for its run
  to succeed. The job exchanges its Actions OIDC token at the mint
  (`POST /v1/token`, the role at the `write` level, the leased repository
  only), masks the minted token, calls the GitHub API with it and revokes it.
  The job checks the OIDC token and the minted token against a character
  allowlist before it masks them. The leased repository is on the mint's
  workflow-host list and the suite's mints accept any workflow basename, so no
  host repository is needed. The branch is removed with the scenario's other
  branches.

Two more steps cover the unregistered e2e bot's loss of the bot-review
exception. `the label "<label>" exists` makes the e2e identity create the label
through the forge's label API, because the triage actor cannot create labels.
Creating a label fires no issue event, so no workflow run starts that a later
step could count; a label already present in a reused repository is fine.
`the <actor> submits a review comment on the pull request`
submits a COMMENT review as a human test actor, where `a review comment is
submitted on the pull request` makes the e2e bot do so, and the bot-role lookup
now denies that bot's review before CEL.

`ScenarioStart` is set before a comment, and before a label when no comment set
it, so the dispatch counts cover both events.
`TestBotActorAuthorizationFeature_RowsMatchSteps` checks every Examples row
against the registered step patterns.

## Version pinning for `fullsend-ai/agents`

External behaviour runners import the shared libraries from this module:

```go
require github.com/fullsend-ai/fullsend v0.x.y // released tag, not @main
```

Do not import `internal/mintcore` (or `internal/mintcore/mintconsts`) from packages reachable from `pkg/behaviourtest`. The nested mintcore module is resolved only by a local `replace` that downstream modules do not inherit; a leak makes `go build github.com/fullsend-ai/fullsend/pkg/behaviourtest` fail with `unknown revision internal/mintcore/v0.0.0`. Duplicate constants locally and keep the graph clean — see [Go Code](../../contributing/go-code.md).

The supported entry point is `behaviourtest.RunSuite`. Driver selection, slot leasing, CLI build, concurrency, tags, and step registration are handled internally from the same environment variables as the in-repo suite (`BEHAVIOUR_SCM`, `BEHAVIOUR_CI`, `BEHAVIOUR_INSTALL_MODE`, `ENVIRONMENT`, `BEHAVIOUR_CAPABILITIES`, `BEHAVIOUR_CONFIG_PRESET`, `GODOG_TAGS`, `GODOG_CONCURRENCY`):

```go
//go:build behaviour

package behaviour_test

import (
    "testing"

    "github.com/fullsend-ai/fullsend/pkg/behaviourtest"
)

func TestBehaviourSuite(t *testing.T) {
    behaviourtest.RunSuite(t, behaviourtest.SuiteOptions{
        FeaturePaths: []string{"features"},
        FixturesRoot: "behaviour", // module-relative; "e2e/behaviour" in this repo
    })
}
```

| Field | Meaning |
|-------|---------|
| `FeaturePaths` | Godog feature file or directory paths, relative to the test working directory |
| `FixturesRoot` | Module-relative directory that contains `fixtures/` |

`RunSuite` builds the CLI from module `github.com/fullsend-ai/fullsend` (equivalent to `e2etest.BuildModuleBinary`), so the caller's module root is not used. Run with `-tags behaviour` and the same env vars as CI (see above).

The dummy-playback suite has its own entry point, `behaviourtest.RunPlaybackSuite`, which takes the same `SuiteOptions` and is called from a test file built with `-tags playback` (see `e2e/behaviour/playback_suite_test.go`). It installs pool repos with the `dummy-playback` runtime, runs only `@playback`-tagged scenarios (the filter is fixed; `GODOG_TAGS` is not consulted), and is otherwise configured from the same environment variables as `RunSuite`. `@playback` scenarios are skipped automatically by the standard `RunSuite` suite, so the two runners do not overlap. In this repo, `make playback-test` runs it (see [Playback suite](#playback-suite)). External callers should build it with `-tags playback`:

```go
//go:build playback

package behaviour_test

import (
    "testing"

    "github.com/fullsend-ai/fullsend/pkg/behaviourtest"
)

func TestPlaybackSuite(t *testing.T) {
    behaviourtest.RunPlaybackSuite(t, behaviourtest.SuiteOptions{
        FeaturePaths: []string{"features"},
        FixturesRoot: "e2e/behaviour", // module-relative
    })
}
```

Lower-level packages (`world`, `steps`, `drivers`, `suite.InitScenario`) remain available for custom bootstraps. Org pool and CLI helpers live in `internal/e2etest` and are not importable outside this module. Prefer `RunSuite` unless you need to inject drivers the env-based selector does not cover.

### API changes

**`behaviourtest.RunPlaybackSuite`:** New entry point for the dummy-playback suite (build tag: `playback`). Callers pass the same `SuiteOptions{FeaturePaths, FixturesRoot}`; the `@playback` tag filter is fixed.

**`behaviourtest.RunSuite`:** New high-level entry point. Callers pass `SuiteOptions{FeaturePaths, FixturesRoot}` only. Replaces the ~80-line bootstrap previously duplicated in `e2e/behaviour/suite_test.go`.

**`suite.InitScenario` signature change:** The function signature changed from `InitScenario(sc, template, pool)` to `InitScenario(sc, template)`. The `*world.RepoPool` type has been removed. Repo leasing is handled internally by the unified `install.Driver` on `template.Driver`. Callers construct a `Driver` via a `Factory` and set it on the template World:

```go
driver, err := install.NewRepoPoolCFMintPreviews(install.PoolConfig{
    Layout:       install.PoolLayoutForEnvironment("dev", t.Logf),
    TokenFor:     tokenForOrg, // func(ctx, org) (string, error)
    NewClient:    func(token string) forge.Client { return newClient(token) },
    Binary:       binary,
    GCPProjectID: gcpProjectID,
    Logf:         t.Logf,
})
if err != nil {
    t.Fatalf("creating driver: %v", err)
}
t.Cleanup(func() {
    if err := driver.Finalize(context.Background()); err != nil {
        t.Logf("driver finalize: %v", err)
    }
})

template := &world.World{Driver: driver, /* ... other fields ... */}

suiteRunner := godog.TestSuite{
    ScenarioInitializer: func(sc *godog.ScenarioContext) {
        suite.InitScenario(sc, template)
    },
    // ...
}
```

**Concrete drivers renamed:** `cfmint` → `RepoPoolCFMintPreviews`, `legacy` / `externalmint` → `RepoPoolExternalMint`. Drivers are named for the environments they manage. Concrete implementations live in the `install` package. `install.Factory` originally took `(org string, client forge.Client, token, binary, gcpProjectID string, logf func(string, ...any))` (see the cross-org slot leasing bullet below for the current signature); driver-specific config (PEMs, pool size, mint URL) is read from env or computed internally. `install.State`, `install.MintURLProvider`, `install.RepoEnsurer`, and `install.CFMintConfig` are removed from the exported surface. External code should only reference `install.Factory` and `install.Driver`.

**Cross-org slot leasing ([#8622](https://github.com/fullsend-ai/fullsend/issues/8622)):** `install.Factory` now takes an `install.PoolConfig` (pool layout, per-org `TokenFor`, `NewClient`, CLI binary, GCP project, logger) instead of one org's client and token. The returned driver leases `(org, repo)` slots across the pool orgs and implements the new `install.LeaseDriver` (`AllocateLease`, `DeallocateLease`, returning an `install.RepoLease` with the org's token, client and mint URL); its name-only `AllocateRepo`/`DeallocateRepo` return an error. `install.PlaybackDriver` forwards the lease methods. A lease driver also implements `install.LeaseVerifier` (`StillOwnsLease`) so scenario cleanup can fail closed when another holder has replaced the slot. `World` gains `LeasedRepoOrg`, `MintURL`, `OrgDrivers` and `LeaseOwned`, and the enrolled-repository step rebinds `Org`, `Token`, SCM and CI to the leased org. `e2etest.TokenForOrg` replaces `e2etest.AcquireOrg` in the suite runners, which no longer take the exclusive `e2e-lock` or run `e2etest.CleanupStaleResources`; admin e2e tests still use both.

**Shared public preview mints ([#8681](https://github.com/fullsend-ai/fullsend/issues/8681)):** the DEV driver deploys one public preview mint per mint group instead of one per org, and every mint uses one job-wide status group. `install.RepoLease` gains `MintStatusGroup` and `MintWorkflowHostRepos`, and `World` gains the matching `MintStatusGroup` and `MintWorkflowHostRepos`, set by the enrolled-repository step. See [Repo allocation via the shared slot driver](#repo-allocation-via-the-shared-slot-driver).

**`world.World.Install` removed:** The `Install install.State` field on `World` is removed. Steps use `w.Org` + `w.RepoName` (the allocated repo name) and per-repo constants from the `install` package (`PerRepoTriageWorkflow`, `PerRepoAgentWorkflow`, `PerRepoAgentArtifact`) instead of config indirection through `State`.

**`world.World.Ensurer` replaced with `world.World.Driver`:** The `Ensurer` field on `World` is replaced by `Driver install.Driver` (the unified driver). External code that set `w.Ensurer` must set `w.Driver` instead — the driver handles both pool leasing and ensure internally.

**`steps.Register` signature change:** The function signature changed from `Register(ctx, w)` (where `ctx` was a `*godog.ScenarioContext` and `w` was a `*world.World`) to `Register(sc)` starting in the same release. Step definitions no longer receive `*world.World` as a parameter. Instead, they accept `context.Context` and extract the per-scenario World via `world.FromContext(ctx)`.

**`scm.Driver.DeleteRepo` addition:** The `scm.Driver` interface now includes a `DeleteRepo(ctx context.Context, owner, repo string) error` method. `CleanupScenario` calls it to delete ephemeral fork repos after each scenario. External `scm.Driver` implementations must add this method — return `forge.ErrNotFound` when the repository does not exist.

**`scm.Driver.ListOpenChangeProposals` / `scm.Driver.ListComments` additions:** `ListOpenChangeProposals(ctx, owner, repo) ([]forge.ChangeProposal, error)` returns the repository's **open** pull requests including each head branch; `ListComments(ctx, owner, repo, number) ([]forge.IssueComment, error)` returns the comments on an issue or pull request. The branch assertion steps and the scenario-cleanup namespace sweep call them. External `scm.Driver` implementations must add both methods.

**`ci.Driver.WaitForFailedHarnessAgent` addition:** `WaitForFailedHarnessAgent(ctx, owner, repo, agent string, after time.Time) (*forge.WorkflowRun, error)` waits for the named agent's harness run to complete with a terminal failure conclusion (artifact-first detection, job-name fallback) and errors out early when the run succeeds instead. External `ci.Driver` implementations must add this method.

**`scm.Driver.ListPullRequestReviews` addition (breaking change):** The `scm.Driver` interface now includes `ListPullRequestReviews(ctx, owner, repo, number) ([]forge.PullRequestReview, error)`, returning the formal reviews submitted on a change proposal. The GitHub and GitLab reference implementations pass through to the existing `forge.Client` method of the same name. This widens the required method set, so external `scm.Driver` implementations must add this method when upgrading past this release or they will no longer satisfy the interface.

**`ci.Driver.WaitForHarnessAgentRound` addition (breaking change):** The `ci.Driver` interface now includes `WaitForHarnessAgentRound(ctx, owner, repo, agent string, after time.Time, consumed map[int]bool) (*forge.WorkflowRun, error)`, for scenarios where the same agent's harness is dispatched more than once (e.g. dummy-playback's review round, retried after fix). Unlike `WaitForHarnessAgent`'s latest-eligible-run selection, it selects the earliest eligible run whose ID is not in `consumed`. This widens the required method set, so external `ci.Driver` implementations must add this method when upgrading past this release or they will no longer satisfy the interface.

**`scm.Driver.GetFileContentAtRef` addition (breaking change):** The `scm.Driver` interface now includes `GetFileContentAtRef(ctx, owner, repo, path, ref string) ([]byte, error)`, retrieving a file's content at a specific ref (commit SHA, branch, or tag) rather than `GetFileContent`'s implicit default-branch/HEAD read. The dummy-playback suite's "the published repository matches fixture" step uses it to verify, file by file, that a stage actually published the expected content at a pinned commit. The GitHub and GitLab reference implementations pass through to the existing `forge.Client` method of the same name. This widens the required method set, so external `scm.Driver` implementations must add this method when upgrading past this release or they will no longer satisfy the interface.

**`scm.Driver.ListPullRequestCommits` addition (breaking change):** The `scm.Driver` interface now includes `ListPullRequestCommits(ctx, owner, repo, number) ([]string, error)`, returning the commit SHAs on a pull request, oldest first. The dummy-playback suite uses the first entry as the code stage's published commit: review and fix only append commits to the branch, so unlike the head branch's live tip, that commit cannot be displaced by a later stage that races ahead. The GitHub and GitLab reference implementations pass through to the new `forge.Client.ListPullRequestCommits` method (GitHub caps results at 250 commits). This widens the required method set, so external `scm.Driver` implementations must add this method when upgrading past this release or they will no longer satisfy the interface.

**`scm.Driver.CreateUserFork` addition (breaking change):** The `scm.Driver` interface now includes `CreateUserFork(ctx, owner, repo string) (forkOwner, forkRepo string, err error)`, which forks a repository into the authenticated user's own account, the way an outside contributor does. The forge picks the fork's name. The `owned by the <actor>` fork step uses it. The GitHub and GitLab reference implementations pass through to the existing `forge.Client.CreateFork` method. This widens the required method set, so external `scm.Driver` implementations must add this method when upgrading past this release or they will no longer satisfy the interface.

**`scm.Driver.ListOpenIssues` addition (breaking change):** The `scm.Driver` interface now includes `ListOpenIssues(ctx, owner, repo string, labels ...string) ([]forge.Issue, error)`, returning the repository's open issues (pull requests excluded) that carry every given label. The `an issue with label ... and title containing ... exists` step uses it. The GitHub and GitLab reference implementations pass through to the existing `forge.Client` method of the same name. This widens the required method set, so external `scm.Driver` implementations must add this method when upgrading past this release or they will no longer satisfy the interface.

**`scm.Driver.EnsureLabel` addition (breaking change):** The `scm.Driver` interface now includes `EnsureLabel(ctx, owner, repo, name string) error`, which creates a repository label and returns nil when the label already exists. The `the label "<label>" exists` step uses it instead of opening a throwaway issue that carries the label, because that issue's `issues.labeled` event started a real harness run that a later step counted ([#9350](https://github.com/fullsend-ai/fullsend/issues/9350)). The GitHub and GitLab reference implementations pass through to the new `forge.Client.EnsureLabel` method. This widens the required method set, so external `scm.Driver` implementations must add this method when upgrading past this release or they will no longer satisfy the interface.

**`ci.RunLister` optional interface:** `ListRecentRuns(ctx, owner, repo string, limit int) ([]forge.WorkflowRun, error)` lists a repository's most recent workflow runs across all workflows. Failure log collection uses it to find runs that no step resolved. It is a separate interface, not a `ci.Driver` method, so external `ci.Driver` implementations keep compiling. Without it, failed scenarios still get a failure summary but only the run a step resolved has its logs collected. The GitHub Actions and GitLab CI reference drivers implement it.

**`world.World.MintProbe` addition:** The new `MintProbe *world.MintProbe` field (with the `world.MintProbe` and `world.MintProbeResult` types) holds the state of the [GitHub mint scope scenarios](#github-mint-scope-scenarios). It is a non-breaking addition. The mint probe steps need a CI driver that implements the optional `ci.RunLister` interface, as the GitHub Actions driver does.

**`install.MintProbeHostRepoSuffix` addition:** The suffix (`-mint-host`) of each pool slot's mint-probe host repository. The CF mint drivers add those names to the mint's `--workflow-host-repos`.

**`install.SuiteBootstrap` optional interface ([#9724](https://github.com/fullsend-ai/fullsend/issues/9724)):** `DefaultConcurrency() int`, `Describe() string` and `DefaultOrg(ctx) (install.OrgAccess, error)` let the install driver supply the suite runner's default godog concurrency, log line and template-`World` org, token and client. `install.BootstrapFor(driver)` returns a fallback for drivers without it (concurrency `Capacity()`, no default org), so external `install.Driver` implementations keep compiling. The shared slot driver and `install.PlaybackDriver` implement it. `RunSuite` and `RunPlaybackSuite` no longer read `PoolConfig.Layout` or call `PoolConfig.TokenFor`, so a non-pool driver such as `forgejo-dev` never touches the GitHub test pool.

**`install.MintURLReporter` optional interface and `install.MintStatusTeamSlug`:** `MintURL() string` reports the suite's mint URL. The [CLI mint status scenarios](#cli-mint-status-scenarios) use it to get the mint address. It is a separate interface, not an `install.Driver` method, so external `install.Driver` implementations keep compiling. The mint status steps fail with a `deployment` error on a driver without it. `MintStatusTeamSlug` (`mint-status`) names the team the CF mint drivers pass as `--status-github-group <org>/mint-status`.

**`install.AgentSourceEnvReporter` optional interface and `forgejostack` agent-source exports:** `AgentSourceEnv() map[string]string` returns the environment variables that point `fullsend` at the agent definitions the driver's environment hosts, so built-in agents resolve there instead of from `fullsend-ai/agents` on GitHub. `RunSuite` sets the reported variables in the runner process, so the CLI processes it starts inherit them. It is a separate interface, not an `install.Driver` method, so external `install.Driver` implementations keep compiling. The `forgejo-dev` driver implements it. New `forgejostack` exports: `AgentsOwner` and `AgentsRepo` (the seeded repository), `AgentFixtureFiles()`, `(*Stack).AgentsRef()`, `(*Stack).AgentSourceEnv()` and `AgentSourceEnvFor(baseURL, ref)`. They are non-breaking additions. A repository config that uses the source must also list the `<canonical URL>fullsend-ai/agents/raw/` prefix in `allowed_remote_resources`.

**`world.World.CLIBinary`, `world.World.WriteToken` and `world.World.MintStatus` additions:** `RunSuite` sets `CLIBinary` to the CLI it builds and `WriteToken` to `TEST_ACTOR_WRITE_PAT`. `MintStatus` (type `world.MintStatus`) holds the CLI mint status scenario state. All three are non-breaking additions. A custom bootstrap must set `CLIBinary` and `WriteToken` to run the mint status scenarios.

**`world.World.BotRoleProbe` addition:** The new `BotRoleProbe *world.BotRoleProbe` field (with the `world.BotRoleProbe`, `world.BotRoleProbeResult` and `world.BotRoleProbeResponse` types) holds the state of the [GitHub bot-role lookup scenarios](#github-bot-role-lookup-scenarios). It is a non-breaking addition. Like the mint probe steps, the bot-role probe steps need a CI driver that implements `ci.RunLister`.

**`install.AppSet` addition:** `AppSet()` returns the GitHub App set the behaviour mints are deployed with (`BEHAVIOUR_APP_SET`, default `fullsend-test`). The bot-role lookup steps derive registered bot logins (`<app set>-<role>[bot]`) from it.

**`ci.EmptyMatrixWaiter` optional interface:** `WaitForHarnessEmptyMatrix(ctx, owner, repo string, after time.Time) (*forge.WorkflowRun, error)` backs the `the harness dispatch completes with an empty matrix` step. It is a separate interface, not a `ci.Driver` method, so external `ci.Driver` implementations keep compiling; the step fails with an explanatory error on a driver without it. Only the GitHub Actions reference driver implements it.

**`jiramock.State.SetIssueID` addition:** `SetIssueID(key, id string) bool`
replaces the numeric ID of an issue added with `AddIssue`, so a scenario can
serve an issue whose ID fullsend cannot map; it reports whether the issue
exists. The `Jira issue "<key>" has id "<id>"` step uses it. A non-breaking
addition.

**Jira poll CLI steps and `world.World.JiraPollCLI*` additions:** `fullsend
poll runs the Jira poller with target repo "<repo>"` runs the suite's
`fullsend` binary (`world.World.CLIBinary`) as `fullsend poll --input-driver
jira-poll` — writing `tracker.jira` (a syntactically valid HTTPS `base_url`,
`https://jira.invalid`, project `PROJ`, polling enabled) into the scenario's
`config.yaml`, since the jira-poll driver reads its Jira settings from the
config rather than CLI flags — with placeholder scoped Jira credentials, and
records the run in the new `JiraPollCLIOutput`, `JiraPollCLIExitCode` and
`JiraPollCLIOutputPath` fields; `fullsend poll fails with "<text>" and writes
no dispatch output` checks it. The `base_url` does not point at the mock Jira
server: the CLI validates the connection (https required) before the argument
checks, and the scenarios using this step refuse during argument validation,
before any Jira contact. A non-breaking addition.

**`world.World.JiraPollerLog` addition and `the Jira poller runs` change:**
the `the Jira poller runs` step now captures the poller run's
standard-logger output into the new `JiraPollerLog` field (the capture is
serialized across parallel scenarios by a package mutex), and the `the poll
log says the event for issue "<key>" was skipped` step asserts a validation
skip against it. A side effect external suites can observe: while the poller
runs, lines other steps write through the process-global standard logger are
captured into that scenario's field instead of the run log. Non-breaking
additions.

**`jiramock` labels change:** an issue added with `AddIssue(key, nil)` is now
served with `"labels": []`, instead of `"labels": null`. A test that relied
on a null labels field sees an empty list. This is deliberately not treated
as a breaking change: no external suite is known to rely on a null labels
field. The poller itself treats an issue served without a labels array as
unlabeled — `state.labels` becomes an empty list — so neither shape an issue
arrives in loses events; the unit tests serve each shape directly.

**`jiramock` updated change:** an issue added with `AddIssue` now starts
with `updated` equal to `created`, instead of the time of the call.
`AddCommentFromActorAt` and `AddLabelChangeAt` (and so `AddComment`,
`AddCommentFromActor` and `AddLabelChange`) move it forward to the activity
time, never back; entity property calls leave it alone, as Jira does.
`SetIssueLabels` leaves it alone too and adds no changelog entry, unlike a
label edit in Jira, so use `AddLabelChange` when a label change should count
as activity. The Jira poller skips an issue whose `updated` is not after its
`lastCheck`, so the mock must serve it the way Jira does. This is
deliberately not treated as a breaking change: no function or signature
changed, and a scenario that adds activity after creating the issue sees
`updated` move with it.

**`jiramock` search properties change:** the search endpoint now returns the
entity properties named in the request's `properties` list that an issue
has, in each row's `properties` object, as Jira does. The Jira poller reads
each candidate's `lastCheck` from there, so the mock must serve it. A search
that names no properties is served as before.

**Jira poll step change:** `the Jira poller runs` now matches events with the
production Jira matcher over the harnesses the scenario registers with
`a local harness "<name>" with role "<role>" and trigger:`, as
`the Jira GitLab poller runs` does, instead of the built-in stage router. A
scenario dispatches only the agents its triggers name, and each dispatch
record carries the production payload, with the normalized event under
`_normalized_event`. A Jira comment starts no agent
([ADR 0096](../../ADRs/0096-request-agents-on-jira-by-label-only.md)), so
these steps are removed:
`a comment "<body>" from Jira user "<id>" is added to Jira issue "<key>"` and
`an oversized "<command>" command comment is added to Jira issue "<key>"`.
This is deliberately not treated as a breaking change: no external suite is
known to use the Jira poll steps.

**`jiramock` search order change and Jira cycle limit steps:** the search
endpoint now sorts its rows by `updated` when the first key of the query's
`ORDER BY` is an unquoted `updated`: oldest change first for `ASC`, and
newest first for `DESC` or no direction, which Jira sorts newest first. The
mock ignores any second sort key: rows with the same `updated` come in byte
order of the issue key, the mock's own choice. Any other query, including
one that sorts by `"updated"` or `updatedDate`, still gets its rows in map
order, which Go randomizes on every search.
`the label "<label>" was added to Jira issue "<key>" <n> minutes ago` adds a
label change in the past. The step refuses 60 minutes or more, because the
mock creates each issue an hour ago. A scenario that polls more than once
adds its labels this way, because a label added less than ten seconds
before the poller reads the issue is found again by the next cycle.
`the Jira poller runs with a limit of <n> dispatch records per cycle` runs a
cycle with the poller's `MaxDispatchesPerCycle` option set to `<n>`. It
refuses a value outside 1 to 250, the range
`tracker.jira.poll.max_dispatches_per_cycle` accepts. The limit comes from
the step, never from that key, so the step does not cover how the key
reaches the poller.
`the dispatch output holds <n> dispatch records` checks how many records the
latest cycle wrote.
Non-breaking changes.

**`steps` cleanup-helper signature change (breaking change):** the exported helpers
`steps.CleanupScenario`, `steps.DeactivateKillSwitch`,
`steps.DeactivateKillSwitchBase`, `steps.DisableReactionNotifications`,
`steps.RestoreRuntime`, `steps.RestoreAllowedResources` and
`steps.RestoreAgents` now take a `ctx context.Context` first parameter —
the `(ctx, w)` shape. Guarded mutations verify lease ownership and issue
their writes on that context, so a cancelled or expired caller fails
before the commit is sent, and After-hook cleanup mutates on a
context detached from a cancelled scenario context, bounded by
`cleanupContextTimeout` (ten minutes). Each ownership check is gated by
that deadline at entry — a cleanup with no time left does not verify —
and then bounded on its own by `leaseVerifyTimeout` (two minutes), so a
check begun just before the cleanup deadline can finish up to that bound
past it. The only non-test caller, `suite.afterScenario`, calls
`steps.CleanupScenario` with the scenario's context unchanged.

**`jiramock` project change:** an issue added with `AddIssue` now reports
`fields.project.key`, the part of its key before the first `-`, as Jira
does. The Jira poller reads the issue again before it removes the label of
a refused request, and removes it only while the issue is in a project it
polls. A non-breaking addition.

**`jiramock` label edits and `State.SetEditClock` addition:** a PUT on
`/rest/api/3/issue/{key}` now applies the `add` and `remove` operations of
`update.labels` to the issue. It records one changelog entry by the account
`/myself` returns, or none when the labels stay the same, and moves `updated`
forward. It answers 204 with no body; before, it answered 200 with the issue
and changed nothing. Any other edit gets a 400, and any other method on that
path a 405. An edit is recorded at the current time unless
`SetEditClock(now func() time.Time)` sets another time source, which a test
that places its activity in the past needs. This is deliberately not treated
as a breaking change: no external suite is known to rely on the old
behaviour.

Bump the pinned version when behaviour step vocabulary or `pkg/behaviourtest` APIs change.
