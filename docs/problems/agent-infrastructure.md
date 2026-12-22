# Agent Infrastructure

Where do agents run, what resources do they get, and do we adopt a 3rd party solution, use existing internal systems, or build our own?

This document explores the infrastructure layer that executes agents and provides them with the compute, tooling, and isolation they need to do their work. It is distinct from [agent-architecture.md](agent-architecture.md) (which defines *what* agents do and how they coordinate via the repo) and [governance.md](governance.md) (which defines *who* controls policy). Here we focus on *where* and *how* agents execute.

## Why this matters

Agents need:

- **Compute** — to run models, run tools (clones, linters, tests), and process context
- **Isolation** — so one compromised or buggy agent doesn't affect others; see [security-threat-model.md](security-threat-model.md) (agent-to-agent injection, lateral movement)
- **Resources** — access to repos, CI artifacts, intent sources, and possibly internal APIs in a controlled way
- **Observability** — logs, traces, and auditability so we can attribute actions and debug failures

The choice of platform affects cost, lock-in, compliance, integration with existing organizational systems, and how we scale (per-repo vs shared agents — see agent-architecture open questions).

## The three directions

### Adopt a 3rd party solution

Use a commercial or open-source platform that provides agent runtime, orchestration, and often model access (e.g. Cursor-like workflows, CodeRabbit-style review infrastructure, or generic agent platforms).

**Pros:** Faster to value, maintained by vendors, often includes model orchestration and tooling out of the box.

**Cons:** Vendor lock-in, data residency and compliance constraints, may not align with our zero-trust and repo-as-coordinator model, cost at scale, and we may still need to integrate with internal systems (GitHub, policy repos, internal APIs).

**Open questions:**

- Which vendors support our constraints (no coordinator agent, status-check–driven coordination, CODEOWNERS as authority)?
- What data leaves our boundary, and is that acceptable for the organization?
- Can we run their stack in our environment (e.g. self-hosted) or is it only SaaS?

### Use existing internal solutions

Leverage infrastructure the organization already runs — e.g. CI runners, internal Kubernetes, shared platforms — and run agents as workloads on that infrastructure.

**Pros:** No new vendor, data stays internal, consistent with existing operational and security practices, possible reuse of identity and secrets management.

**Cons:** Internal platforms may not be designed for long-running or bursty agent workloads; we may need to add isolation, scaling, and tooling; ownership and SLOs may be unclear.

Private execution infrastructure does not itself restrict the audience of
console logs, artifacts or forge writes. See
[Private Context in Public Agent Workflows](private-context-public-workflows.md)
for the separate output boundary when an agent uses protected external data.

**Open questions:**

- What internal platforms exist that could host agent workloads (e.g. OpenShift, internal CI, shared Kube)?
- What would we need to add (sandboxing, resource limits, agent-specific tooling)?
- Who operates and pays for the capacity?

### Build our own

Design and operate dedicated agent infrastructure: runner pool, sandboxing, tool access, and integration with GitHub and policy repos.

**Pros:** Full control over security model, isolation, and integration; no vendor lock-in; can align exactly with repo-as-coordinator and zero-trust principles.

**Cons:** High build and operational cost; we own reliability, scaling, and upgrades; may duplicate what vendors or internal platforms already provide.

**Open questions:**

- What is the minimum viable agent runtime (e.g. “run one review agent in a container with repo access and status-check API”)?
- How does it integrate with the organization's existing CI/CD infrastructure?
- Can we iterate with a thin custom layer on top of internal or 3rd party compute and only “build our own” where we must?

## Challenges in headless and cluster-hosted runtimes

Agents are often discussed as if they run on a developer workstation: fast local builds, an interactive shell, and a stable working tree. In practice, many organizations will run them on **shared CI runners, Kubernetes, or other ephemeral, network-only environments**. That shift surfaces tensions that are easy to underestimate when prototyping locally.

- **Privilege versus validation** — Code agents may need to build container images, run integration tests, or reproduce fixtures that mirror CI. That pressure leads toward Docker-in-Docker, nested builders, or highly capable pods. Granting **`privileged`-equivalent or host-level access** to a workload whose behavior is driven by an LLM greatly expands blast radius; the overlap with [security-threat-model.md](security-threat-model.md) is direct. The design problem is how to validate changes **without** making the agent runtime a root-equivalent attack surface.

- **Monolithic runner images** — Putting every compiler, SDK, and linter into a single “agent runner” image minimizes per-job setup, but it produces **large images, slow provisioning, a wide dependency footprint, and painful upgrade cycles**. It also fights stack heterogeneity: real orgs use many languages and build systems (see [applied/konflux-ci](applied/konflux-ci/README.md) for one example). Finer-grained patterns — dedicated tool or task images, hermetic layers, or on-demand tooling — trade pull and scheduling latency against maintainability and security review surface.

- **CI feedback latency** — Keeping agents out of **local** execution for policy or isolation reasons often leaves only **asynchronous** CI (webhooks, queued pipeline runs). That weakens the tight edit–test–fix loop models assume on a laptop. The gap between “patch pushed” and “signal returned” affects whether an agent can clear syntax and unit failures within a single session; [repo-readiness.md](repo-readiness.md) covers CI maturity and reliable signals more broadly.

- **Workspace and context continuity** — Ephemeral jobs reset filesystem state between runs or stages. Carrying **in-progress repo state, partial edits, and task context** across those boundaries requires explicit design: shared volumes (for example PVCs in Kubernetes), artifact handoff between steps, branches or WIP commits, or external systems (issues, design docs). Without a deliberate handoff story, every run starts cold and context-window limits bite harder.

- **Compute held open for human latency** — A long-lived pod that **blocks on PR approval, architecture sign-off, or escalation** consumes cluster quota and cost while idle. That misaligns with typical “always-on service” defaults. Better fits include **event-driven** scheduling (wake on comment or approval), aggressive scale-to-zero, or separating **planning** from **execution** so capacity is not reserved across human response times; see [human-factors.md](human-factors.md) and [autonomy-spectrum.md](autonomy-spectrum.md). For shorter gaps between work cycles, [ADR 0144](../ADRs/0144-reuse-poll-and-entity-bound-run-processes.md) bounds host-process reuse and releases idle CI capacity without keeping an agent sandbox alive. Its repeated entity checks may share verified actor-role results only within [ADR 0148](../ADRs/0148-reuse-verified-actor-roles-for-entity-cel.md)'s bounded lifetime.
  Each harness reapplies its effective `human_min_role` to a reused role verdict
  under [ADR 0151](../ADRs/0151-harness-human-role-minimums.md).

[Forge-sdlc/forge](../landscape.md#forge-sdlcforge) demonstrates one practical pause/resume pattern: LangGraph checkpoints workflow state, then later Jira or GitHub webhooks resume the graph while implementation work happens in ephemeral Podman containers. That separation is directionally useful for fullsend, even though Forge's sandbox is a productivity boundary rather than the stricter credential and egress isolation boundary fullsend needs.

[OpenAI Symphony](../landscape.md#openai-symphony)'s optional SSH worker extension is another concrete answer to remote execution: the orchestrator stays central, each run is pinned to one host that becomes part of the run identity, and failover happens only on startup failure. It is a daemon-plus-remote-workers pattern rather than Kubernetes Jobs; useful as a scheduling data point, not as a containment story — Symphony's isolation is cwd discipline, with OS-level hardening recommended rather than required.

## Ambient Code Platform (ACP)

[Ambient Code Platform](https://github.com/ambient-code/platform) is a Kubernetes-native stack (API, operator, runner pods) for agentic sessions—aligned in spirit with “ambient,” CR-driven agent workloads on a cluster.

**Fit for fullsend (discussion notes):** For the **reliability, security, and scale** problems we care about most, ACP’s relevance is **limited** on its own. The points below are working notes for comparison against [security-threat-model.md](security-threat-model.md) and the isolation goals in this document—not a final product verdict.

- **Extra control plane** — Agent execution depends on an **additional controller** (operator) on top of baseline cluster operations. That adds components to run, upgrade, and troubleshoot when we already care about operational simplicity and blast radius.
- **UI- and chat-centric design** — The architecture appears oriented toward **interactive sessions and a web UI**, not first-class **automation from SCM or issue-tracker events** (webhooks, PR lifecycle, ticket transitions). For event-driven, repo-coordinated agents, that center of gravity is a poor fit unless we add substantial glue.
- **Parallel CR surface vs existing pipeline stacks** — ACP introduces its **own custom resources** and operator workflow. That **complicates integration** with established Kubernetes CI patterns—e.g. **Tekton** `PipelineRun` / `TaskRun`—where we would rather compose agent steps next to builds and tests instead of maintaining a second orchestration vocabulary.
- **Shared workspace** — **Multiple agents can occupy the same workspace**, which weakens separation between sessions. Untrusted content from one run can more easily influence another (cross-session **prompt injection** and lateral narrative control). That cuts against strong per-agent boundaries called out in the threat model (agent-to-agent trust and isolation).
- **Plain Pod execution** — Agents run as **ordinary Pods**, which makes **heavier or privileged workflows** awkward without further design—e.g. **building container images** (nested builds, dedicated builders, or image build policies) usually need more than a standard agent Pod out of the box.

ACP may still be useful for **narrow experiments** where those constraints are acceptable; it does not, by itself, deliver the isolation depth, supply-chain posture, or “agent as first-class workload with the right capabilities” that we are trying to reach here.

## Hybrid and incremental options

- **Thin orchestration layer** — We build a small layer that triggers agents, gathers results, and posts status checks; the actual compute is 3rd party or internal. This keeps coordination logic in our control while deferring platform choice.
- **Phase by phase** — Start with a 3rd party or internal option for early experiments (e.g. review agents only); decide later whether to replace or extend with custom infrastructure as autonomy expands.
- **By agent type** — Triage and review agents might run on one platform (e.g. event-driven, short-lived); code agents that need more tooling and longer runs might need a different environment.
- **Layered skill resolution** — Forge's `skills/default` plus `skills/{project}` fallback is a simple precedent for repo or project-specific harness instructions without duplicating every default. Fullsend's version would need clearer ownership, provenance, and policy controls, but the resolver shape is worth borrowing.

## Kubernetes SIG Agent Sandbox

[Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox) ([project site](https://agent-sandbox.sigs.k8s.io)) is a Kubernetes SIG project for managing **isolated, stateful, singleton** workloads — a natural fit when an agent runtime should behave like one durable pod per user or session (for example a long-running interactive environment).

Whether a workload is “short” or “long” in wall-clock time is not the whole story. The more useful distinction for fullsend is **what the project optimizes for** versus what we need for repo-scoped automation:

- **Stateful singleton semantics** — The project centers on controller-level lifecycle and scheduling patterns aligned with **persistent, one-at-a-time** workloads, not on replacing ephemeral CI-style jobs.
- **Isolation as a separate concern** — Strong execution isolation (for example microVM-class boundaries) is largely **deferred to complementary mechanisms** such as [Kata Containers](https://katacontainers.io/), rather than being the main deliverable of the Agent Sandbox controller itself.
- **Pipeline composition** — The project’s **Custom Resources** and controller lifecycle are a distinct orchestration surface. That extra CR layer makes it **difficult to integrate** Agent Sandbox cleanly into workflows already expressed in [Tekton](https://tekton.dev/)–style pipelines **triggered from SCM events** (for example pull requests or pushes), where agent work would more naturally appear as short-lived `Task` runs alongside build and test steps.
- **Observability** — The SIG project does **not** currently provide observability features that map to what we need; per-run attribution, auditability, and agent-action telemetry would still have to come from **other** stack choices.

Many fullsend scenarios skew toward **ephemeral, task-scoped** execution (triage an issue, prepare a PR, run a review) where **isolation and observability** are first-class requirements for each run. That overlap in vocabulary (“sandbox”) does not guarantee overlap in requirements: Agent Sandbox is a relevant data point for organizations standardizing **long-lived, Kubernetes-hosted** agent sessions; it is less directly aimed at **event-driven, short-lived** agent jobs unless we compose it with **separate** isolation, telemetry, and pipeline integration layers.

## Relationship to other problem areas

- **Agent architecture** — Instance topology (per-repo vs shared) and “local vs remote” for pre-PR review depend on what infrastructure we have. Infrastructure enables or constrains those choices.
- **Security threat model** — Isolation and “separate execution environments” are implemented by this layer. Supply chain (what base images and dependencies the runtime uses) also lives here.
- **Governance** — Policy may be applied at runtime by agents reading from a policy repo; infrastructure determines where that runtime runs and how it accesses policy.
- **Repo readiness** — Repos need reliable CI and signals; agent infrastructure may consume or depend on the same CI (e.g. for “run tests” or “run linters”) and should not conflict with it. Headless runtimes amplify **feedback latency** and **workspace handoff** costs when CI is the only execution path.

Restarting workers also needs durable ownership and reconciliation of external
effects; see [durable work recovery](durable-work-recovery.md).
[ADR 0165](../ADRs/0165-recover-work-through-repository-owned-operation-journals.md)
chooses repository-owned journals and short-lived reconcilers; backend
implementation and operational acceptance remain open.

## Open questions

- How can agents and separate processes avoid repeatedly spending GitHub API
  quota on the same entities? (Shared HTTP caching through ghproxy and
  permission-equivalent read-only mint tokens decided in
  [ADR 0071](../ADRs/0071-share-github-api-cache-with-read-only-mint-tokens.md);
  deployment ownership and cache storage remain implementation work.)
- What is the right level of isolation per agent (process, container, microVM,
  separate cluster)? (Repository boundaries for Kubernetes execution are decided
  in [ADR 0037](../ADRs/0037-kubernetes-repository-security-boundaries.md): one
  namespace per repository, with the mint deriving its expected name from the
  requested repository URL and checking it against the verified service account
  token using a full SHA-256 digest, without per-repository mint enrollment;
  per-agent containment remains a separate requirement.)
- How do we provide agents with “resources to do their work” (clone, tools,
  APIs) without over-privileging them or creating a single high-value target?
  Credential access is decided in [ADR 0017](../ADRs/0017-credential-isolation-for-sandboxed-agents.md),
  with [ADR 0092](../ADRs/0092-openai-wif-credential-delivery.md) as the first
  inference credential delivered entirely through a gateway provider and
  [ADR 0137](../ADRs/0137-inference-gateway-credential-route.md) routing
  inference through an LLM gateway that accepts the job's OIDC token so the
  forge stores no reusable provider key. [ADR 0138](../ADRs/0138-inference-gateway-api-key-credential-mode.md)
  adds an opt-in API-key mode for gateways that cannot trust forge OIDC, at the
  cost of a long-lived secret. Tool access restrictions are decided in
  [ADR 0027](../ADRs/0027-allowed-and-disallowed-tools-for-agents.md), and
  cross-org public GitHub Packages access in
  [ADR 0114](../ADRs/0114-github-packages-via-host-bound-workflow-token-provider.md).
  User-managed secrets for host-side scripts on GitHub are decided in
  [ADR 0136](../ADRs/0136-runner-secrets-through-one-stored-secret.md), with
  source selection for selected runner secrets in
  [ADR 0155](../ADRs/0155-configure-vault-backed-runner-secrets.md). The
  runner's sandbox environment — its injected env vars, per-runtime values,
  and keys reserved from harness override — is published as a generated,
  machine-checkable contract in
  [ADR 0146](../ADRs/0146-sandbox-environment-contract-manifest.md). Jira
  access for bot and Atlassian-managed service accounts uses the separate API
  URL decided in
  [ADR 0156](../ADRs/0156-separate-jira-api-url-from-site-url.md). Other
  agent resource access remains open.
- Do we need a dedicated “agent runner” image or environment with a known, auditable tool set?
- ~~How do we preserve end-to-end traceability for event-driven agent dispatch in GitHub Actions?~~ Decided in [ADR 0041](../ADRs/0041-synchronous-workflow-call-event-dispatch.md) (synchronous `workflow_call` dispatch for the event path).
- How do CI wiring and recurring discovery support entity-bound resident runs
  without introducing a separate agent coordinator? The design direction is
  decided in [ADR 0079](../ADRs/0079-bind-entity-execution-through-named-sources.md):
  shared binding/admission in fullsend, execution in CI, and verified discovery
  readiness under ADR 0144. Required contracts, adapters, and rollout remain open.
- How do we compare 3rd party vs internal vs build-our-own on concrete criteria: cost, time to first agent, compliance, and alignment with our security and coordination model?
- Who in the org would own and operate agent infrastructure, and how does that align with existing platform or CI ownership? [ADR 0123](../ADRs/0123-tenant-configuration-from-repos-yaml.md) establishes the existing `repos.yaml` v1 format for tenant configuration in a possible centralized offering; the source of truth, service, operational ownership, and infrastructure remain open.
- For cluster-hosted agents, how do we preserve an acceptable inner loop (fast local or sandboxed tests) without granting dangerous privilege, and how do we avoid paying for idle capacity while work waits on humans? (The poll/run process lifecycle and bound-run idle exit are decided in [ADR 0144](../ADRs/0144-reuse-poll-and-entity-bound-run-processes.md); capacity policy and the inner loop remain open.)
- For Kubernetes-hosted agents, how do upstream lifecycle controllers (for example [SIG Agent Sandbox](https://github.com/kubernetes-sigs/agent-sandbox)) fit alongside ephemeral task runners, and what stack (isolation runtime, telemetry, policy) must wrap them to meet our threat model?
