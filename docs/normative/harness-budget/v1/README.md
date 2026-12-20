# Harness budget v1

The **`max_cost_usd` contract** — the budget cap a harness places on one
`fullsend run`
([ADR 0097](../../../ADRs/0097-harness-max-cost-usd-budget-cap.md)).

This document is normative. The Go implementation lives in
[`internal/harness`](../../../../internal/harness/harness.go) (validation and
`base:` composition) and
[`internal/cli/run.go`](../../../../internal/cli/run.go) (enforcement and the
`metrics.json` marker).

## Field

```yaml
max_cost_usd: 5.00
```

Optional float. A budget in USD for one run, checked against the run's
aggregated `total_cost_usd` summed across `validation_loop` retries. The
budget is enforced against the runtime's self-reported cost — see
[Cost reporting](#cost-reporting).

## Validation

| Value | Behavior |
|-------|----------|
| absent | Unlimited (and inherits via `base:` — see below). |
| `0` | Unlimited, explicitly. |
| positive finite | The cap. |
| negative | Rejected at harness load. |
| `.nan`, `.inf`, `-.inf` | Rejected at harness load — either would silently disable the cap (NaN fails every comparison; no finite aggregate exceeds +Inf). |

## Inheritance

The field is **presence-aware** in `base:` composition: an absent field
inherits the base's value, while any explicit value — including `0` —
overrides it. A child can therefore disable an inherited cap with
`max_cost_usd: 0`. The field is top-level only; it cannot be overridden in
`forge.<platform>` blocks or `overlays:` entries (see the
[Harness Field Reference](../../../contributing/harness-fields.md)).

## Enforcement boundary

The cap is checked **between iterations**: once the aggregate cost has
**reached** the cap (`>=` — a budget that is exactly spent is spent), the run
loop refuses to start another iteration. The boundary is deliberate — it is
the runtime-agnostic layer. Cost arrives as a runtime-reported aggregate
(Claude Code reports it once, in the final result event of a completed
iteration) and not every runtime offers an in-flight budget control (pi has
none), so fullsend does not interrupt an iteration already in flight. When
every iteration reports its cost the cap is soft by at most one iteration;
iterations that report no cost widen the overshoot (see Cost reporting
below). Claude Code's native per-invocation
`--max-budget-usd` flag is not used today; it could complement this cap as a
tighter in-flight bound for that runtime.

A harness with no `validation_loop`, or with `max_iterations` of `1` or less,
runs one iteration and has no retry to stop, so the cap has no effect there;
`fullsend lint` and `fullsend run` warn about it (`max-cost-usd-without-retries`).

The `>=` comparison carries a relative tolerance of one part per billion — the
cap counts as reached once the aggregate is at least `cap × (1 − 1e-9)` —
because the aggregate is a float64 running sum, and costs that add up to
exactly the cap can land a rounding unit below it (`0.1 + 0.7` sums to
`0.7999999999999999`), which would leave an exactly-spent budget unspent. The
operator at the cap is still `>=`: a billionth of the cap ($0.000000005 on a
$5 cap) is not spend worth distinguishing, and it absorbs the float64 rounding
of millions of additions at any magnitude.

## Cost reporting

Enforcement depends entirely on the runtime's self-reported cost — fullsend
has no pricing table and accepts the reported total as-is (see the
[cost data contract](../../../guides/infrastructure/distributed-tracing.md#cost-data-contract)).
A runtime that reports zero or no cost under-counts the aggregate and
weakens the cap. Per-runtime coverage, per
[runtimes.md](../../../runtimes.md):

| Runtime | Cost reported | Effect on the cap |
|---|---|---|
| Claude Code | Only in a final result event | A crashed or killed iteration contributes $0 despite spending tokens |
| pi | Summed from provider-priced usage | An entry for an unpriced provider/model reports $0 |
| codex | None — codex sends no cost | The cap never trips; it is inert on this runtime |
| opencode | Summed from the `step_finish` events of the stream | A step that does not finish contributes $0 |

`fullsend run` emits a warning when a cap is set and a completed iteration
reports no cost, so an inert cap is at least visible in the run log. A
reported cost that is negative or not a finite number counts as unreported:
it adds $0 to the aggregate, and the run log says so. The iteration's
per-model costs in `metrics.json` (`per_model_usage`) are recorded as $0 with
it, so the breakdown never carries a cost the aggregate left out. A per-model
cost that is invalid on its own is recorded as $0 as well, and the aggregate
keeps the reported total.

Claude Code's `total_cost_usd` is a client-side estimate, computed from a
price table bundled with the installed version
([Track cost and usage](https://code.claude.com/docs/en/agent-sdk/cost-tracking)).
It can differ from the billed amount when prices change or when that version
does not recognize the model, which can happen for a model served through an
inference gateway (`gateway/<model>`). The cap is checked against the
estimate.

The trust runs in both directions. fullsend does not cross-check the reported
total, so an over-reporting runtime trips the cap before real spend reaches it
and suppresses retries the budget would have allowed; nothing in the run log
distinguishes that from a genuine overrun. One such report exists upstream:
[anthropics/claude-code#53371](https://github.com/anthropics/claude-code/issues/53371)
(`total_cost_usd` about 10x too high) was closed automatically as a duplicate
of [#51198](https://github.com/anthropics/claude-code/issues/51198), an Admin
`cost_report` API issue that was itself closed as not planned, so the report
has no upstream resolution. Whether the Claude Code version pinned in the
sandbox image is affected has not been verified.

## The `over_budget` marker

`metrics.json` records `over_budget: true` **if and only if** the cap
suppressed a retry that was otherwise due. The suppressed retry can follow a
failed validation *or* a failed repository extraction (which retries without
reaching validation). The marker is absent when the run ended for its own
reasons — validation passed, iterations exhausted, a single-iteration
harness, or a crash — even if the final iteration's cost crossed the cap on
the way out. An iteration the runner killed at `timeout_minutes` ends the run
before any retry is due ([ADR 0105](../../../ADRs/0105-timed-out-iteration-ends-the-run.md)),
so such a run is not marked either, whatever its cost.

The marker records why retries stopped. It implies nothing about the final
validation state: the post-loop validation sweep may still pass an earlier
completed iteration of a run marked `over_budget`. Read it as "do not blame
the model for stopping here", never as a success or failure signal.

`duration_seconds`, which the same change added to `metrics.json`, is an
observability field described in the
[run reference](../../../cli/run.md#metricsjson-fields). It is not part of
this contract.

## Version skew

An older CLI ignores `max_cost_usd` in a harness file (unknown fields are not
rejected there) and runs uncapped — prior behavior. The `harness:` block of an
`agents:` entry in `config.yaml`
([ADR 0162](../../../ADRs/0162-agent-entries-may-carry-harness-overrides.md))
is different: it rejects unknown fields, so an older CLI fails to load a
config that sets `max_cost_usd` there. Set the cap in that block only once
every repo that reads the config runs a CLI that has the field. An older
consumer of `metrics.json` never sees `over_budget` (it is omitted when
false) and is unaffected.

## Versioning

This is a living normative document under
[ADR 0015](../../../ADRs/0015-normative-specifications-directory.md).
Breaking changes require `docs/normative/harness-budget/v2/`.

| Change | v1 impact |
|--------|-----------|
| **Breaking** (requires v2): move the enforcement boundary from `>=` to `>` at the cap, weaken the `over_budget` if-and-only-if semantics, or redefine an explicit `0` away from "unlimited" | Harness authors and `metrics.json` consumers must migrate |
| **Non-breaking** (allowed in v1): clarify wording, add a reserved `metrics.json` key, tighten cost-reporting guidance without changing the enforcement boundary | Existing behavior is preserved |
