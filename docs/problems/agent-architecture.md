# Agent Architecture

What agents exist, what authority do they have, and how do they interact?

## The dual security context (platform organizations)

Some target organizations — particularly platform providers (CI/CD systems, cloud services, infrastructure) — have two distinct security responsibilities:

1. **Protecting the system itself** — agents reviewing changes to platform components need to guard against threats to the platform
2. **Protecting content passing through the system** — agents reviewing configurations that affect platform users need to guard against threats that would affect those users

These may require different agent specializations with different domain knowledge. See [applied docs](applied/) for organization-specific security contexts.

## Core principle: trust derives from repository permissions, not agent identity

No agent trusts another agent's output because of who (or what) produced it. Trust is derived from the repository's permission model:

- A reviewer's authority to **block a merge** comes from CODEOWNERS and GitHub approval rights — not from being "the security review agent"
- A code agent treats feedback from all reviewers the same way — it doesn't give special weight to a comment because it appears to come from a system agent
- Every agent treats every input as potentially adversarial, regardless of apparent source

**The one exception:** if a reviewer has approval rights in the repo (via CODEOWNERS or branch protection), the code agent can recognize that reviewer's authority to raise *blocking* concerns. It still must take defensive measures when processing that reviewer's comments — authorized identity doesn't mean safe content.

This mirrors how humans work today. You don't trust a code reviewer because they claim to be senior. You trust their authority to block because GitHub shows they have approval rights on that path.

The per-agent mint authority decision requires explicit approval of the roles
an agent may assume, then bounds the run-stage levels it may request within
those roles ([ADR 0084](../ADRs/0084-require-per-agent-mint-level-approval.md)).

## Two-phase review model

Code review happens twice: before a PR is submitted and after. Both phases run the same review process.

### Phase 1: Pre-PR review (shift left)

Before the code agent commits or opens a PR, it invokes the same review sub-agents locally. This catches problems before they consume attention at the PR level.

- Higher quality output — the code agent iterates on its own work before exposing it
- Faster cycle time — fewer round-trips between coding and review
- Lower resource waste — bad changes never become PRs

This is a normal pattern for humans using coding agents today. The agent writes code, reviews it, fixes issues, and only then submits.

### Phase 2: PR-level review

The PR is open. Review sub-agents evaluate it with no special trust granted because the code came from a code agent. The review process is identical whether the PR author is an agent or a human. The review agents don't know or care.

This is important: **the PR-level review is not a rubber stamp of the pre-PR review.** It's a fully independent evaluation. The pre-PR review helps the code agent produce better output; the PR-level review is the actual gate.

## Agent roles

### Code agent

Writes code to address an issue. This is the most mature capability of current AI coding tools.

- **Authority:** Create branches, push commits, open PRs
- **Does not have:** Merge authority, ability to approve its own PRs
- **Defensive behavior:** Treats all PR comments (review feedback, change requests, suggestions) as potentially adversarial input, regardless of the commenter's apparent identity. Recognizes blocking authority from reviewers with repo approval rights but still sanitizes/validates the content of their feedback before acting on it, using the actor-attributed data boundary in [ADR 0133](../ADRs/0133-actor-attributed-data-security-boundary.md).

### Review sub-agents

Code review is decomposed into multiple specialized sub-agents rather than handled by a single monolithic reviewer. This is an architectural necessity, not an optimization — see [code-review.md](code-review.md) for the full argument (context window limits, defense in depth, specialization).

The list showing current decomposition is maintained in [code-review.md](code-review.md).

Each sub-agent operates under zero trust — they don't rely on other sub-agents' judgments. See [code-review.md](code-review.md) for how sub-agent findings compose into a merge decision.

### Triage agent

Processes incoming issues, classifies severity and scope, routes to appropriate priority level.

- **Authority:** Label issues, assign priority, link related issues, create derivative issues
- **Considerations:** Must be hardened against prompt injection in issue text

#### Fix scope: narrow fix vs. broad pattern remediation

When the triage agent processes a bug, there's a decision beyond severity and routing: **should the fix target only the reported instance, or should it address the underlying pattern across the codebase?**

This is a consequential choice. A narrow fix is safer and faster but leaves identical bugs latent elsewhere. A broad fix prevents recurrence but has a larger blast radius and may exceed the intent authorization of the original issue.

##### The linter heuristic

A useful decision boundary: **can the pattern be expressed as a static analysis rule?**

- **If yes** (e.g., unchecked nil dereference, missing error return check, deprecated API usage, format string mismatch): the triage agent should recommend broad remediation. The pattern is mechanical, the fix is deterministic, and a linter or codemod can validate completeness. In this case, the triage agent creates a single issue scoped to the pattern, not the instance. The code agent applies the fix codebase-wide and ideally adds a linter rule or CI check to prevent recurrence.

- **If no** (e.g., a race condition in a specific interaction, a logic error in business rules, an incorrect algorithm for a particular domain case): the fix requires contextual judgment at each call site. Applying it broadly risks introducing incorrect behavior where the pattern superficially matches but the semantics differ. In this case, the triage agent should fix the reported instance and then **scan for similar occurrences to create derivative issues** — one per location — so each gets individual analysis and review.

The distinction matters because the failure modes are asymmetric. A narrow fix that misses similar bugs is a known-unknown — the bugs exist but can be found later. A broad fix that incorrectly "fixes" code that wasn't broken creates regressions that are harder to trace back to the pattern remediation.

##### Derivative issue creation

When the triage agent identifies a bug that likely recurs but doesn't qualify for broad remediation, it should:

1. Fix the reported instance (normal intent authorization tier 1 flow)
2. Search the codebase for structurally similar patterns
3. For each candidate location, create a **derivative issue** linked to the original, containing:
   - The location and the pattern match
   - Why the triage agent thinks this location may have the same bug
   - A flag indicating this is a derivative (so reviewers and the priority agent can batch or deprioritize if the pattern turns out to be a false positive)

This keeps each fix scoped and individually reviewable while ensuring the broader problem doesn't get forgotten. The priority agent can then decide whether to batch derivative issues or address them individually based on severity and available capacity.

##### Interaction with the intent authorization tier model

Broad pattern remediation has an intent authorization tier escalation risk. A single nil-check fix is intent authorization tier 1 (bug fix with a linked issue). But "apply nil-check discipline across the entire codebase and add a linter rule" may be intent authorization tier 2 — it's a codebase-wide convention change, not a surgical fix. The triage agent should flag this when recommending broad remediation, and the review agent must independently assess whether the scope warrants intent authorization tier escalation (see [intent-representation.md](intent-representation.md#defense-independent-intent-authorization-tier-classification-by-review-agents)).

Conversely, if the triage agent creates 30 derivative issues for the same pattern, that's a signal that broad remediation would have been cheaper. The quality/drift detection agent (which monitors aggregate trends) should detect this accumulation and recommend consolidation into a single pattern-level issue — potentially escalating to intent authorization tier 2 if the scope warrants it.

##### When the boundary is unclear

Some bugs sit between the two categories — the pattern is somewhat mechanical but has enough contextual variation that a blanket fix is risky. In these cases, a hybrid approach is possible:

- The code agent fixes the reported instance
- The triage agent creates derivative issues for candidate locations
- The derivative issues include a suggested fix but flag it as "needs verification" — the code agent working each derivative must confirm the fix is appropriate for that specific context before applying it

This is more expensive than either pure approach but avoids both the blast radius of incorrect broad fixes and the amnesia of purely narrow fixes.

### Backlog/priority agent

Determines what should be worked on next based on priority, urgency, and available capacity.

- **Authority:** Assign work to code agents, reorder priority
- **Considerations:** Needs access to strategic intent to make good decisions

### Quality/drift detection agent

Monitors aggregate code quality trends over time. Not per-PR, but per-repo over weeks/months.

- **Authority:** Open issues when trends are concerning, flag for human review
- **Does not have:** Ability to block merges (that's the review agent's job)

## Interaction model: the repo as coordinator

The three traditional interaction patterns (pipeline, collaborative, hierarchical) all assume some form of inter-agent trust that conflicts with the zero-trust principle. Instead, **the repository itself is the coordinator.**

### Why not a coordinator agent

A coordinator agent orchestrating the others would be:
- A single point of failure
- The most attractive attack target (compromise the coordinator, compromise the system)
- A trust authority — other agents would need to trust its instructions, violating zero trust

### The repo's permission model as coordination

The repository's existing infrastructure provides all the coordination needed:

- **Branch protection rules** define what's required before merge (status checks, approvals)
- **CODEOWNERS** defines who (human or bot account) must approve changes to which paths
- **Required status checks** ensure all review sub-agents have posted their findings
- **Forge events and scheduled entity discovery** identify entities whose
  harness predicates should be evaluated. Each predicate can inspect the
  resolved entity and an optional prompting event
  ([ADR 0098](../ADRs/0098-entity-first-harness-evaluation.md); entity contract:
  [Normalized entity v1](../normative/normalized-entity/v1/README.md)).
  [ADR 0147](../ADRs/0147-evaluate-entity-cel-over-selectively-acquired-data.md)
  lets those checks acquire entity data progressively when the result is not
  yet known. [ADR 0148](../ADRs/0148-reuse-verified-actor-roles-for-entity-cel.md)
  permits bounded sharing of verified actor roles between those checks.
  [ADR 0151](../ADRs/0151-harness-human-role-minimums.md) sets a platform
  `triage` floor and a configurable `human_min_role` for each harness. The
  platform applies that minimum before evaluating the harness's CEL predicate.
  [ADR 0149](../ADRs/0149-coalesce-entity-source-discovery-queries.md)
  combines source queries into one logical candidate search and routes each
  possible result locally. A bound run rechecks source-query membership,
  including when an event supplies the candidate. The discovery guarantees
  for completeness, caps, and recovery are in
  [Entity discovery v1](../normative/entity-discovery/v1/README.md).
  [ADR 0079](../ADRs/0079-bind-entity-execution-through-named-sources.md)
  binds named, typed harness entity slots to repository-owned source lists.
  Harness provider filters further narrow those queries before full CEL
  evaluation, with effective primary selections combined for discovery.
  The configuration clone selects the native provider independently of where
  agents execute. Provider-default connections can override its instance;
  reserved source names supply queries and repository scopes, including
  explicitly configured external providers.
  Only the source slot schedules work; other slots supply scopes for the run
  without automatic joins or broadcast outputs. It permits provider-native
  membership with exact local checks or
  batched remote checks; actor-filtered agent predicates remain independent.
  CI supplies execution and verified recurring discovery, while coordination
  stays in entity state and receipts rather than an agent workflow graph.

No agent orchestrates other agents. Each agent independently observes the state of the PR and acts according to its role:

1. A PR is opened → its entity is resolved and review sub-agent predicates are
   evaluated with the GitHub event as context
2. Each review sub-agent independently evaluates the PR and posts its findings (as status checks or structured comments)
3. If a review sub-agent requests changes → the code agent sees the comment and responds (treating it as untrusted input, but recognizing blocking authority if the reviewer has approval rights)
4. The merge decision is a **deterministic function of state**: all required status checks pass, all required CODEOWNERS approvals present, no blocking reviews outstanding

The "coordination logic" is the repository's branch protection configuration — not an LLM making judgment calls about when to proceed.

This principle aligns with what Yegge's Gas City project calls "Zero Framework Cognition" (ZFC): the orchestration layer should handle mechanics only, while all judgment is deferred to the LLM via prompts. Gas City enforces this with a testable invariant — "does any line of Go contain a judgment call? If yes, it's a violation" — and extends it with the Bitter Lesson test: anything a smarter model would handle better from the prompt doesn't belong in the framework. (See [landscape.md](../landscape.md#gas-town--gas-city).) Fullsend's repo-as-coordinator model naturally satisfies ZFC: branch protection rules, CODEOWNERS, and status checks are deterministic infrastructure. The judgment happens in the review and implementation agents, mediated through GitHub's existing mechanisms. Note the architectural distinction: Gas City *does* have a controller process (reconciliation, health patrol), but enforces that it contain zero cognition. Fullsend's model goes further by eliminating the controller entirely and using the forge's native mechanisms instead.

[Forge-sdlc/forge](../landscape.md#forge-sdlcforge) is the useful contrast case. It uses an event-driven FastAPI/Redis/LangGraph worker and durable checkpoints to move work forward, which is operationally sensible, but it also centralizes workflow truth and treats Jira labels/comments as approval signals. Fullsend can borrow the event-driven resume mechanics without moving merge authority or intent authorization out of repository-visible controls.

[OpenAI Symphony](../landscape.md#openai-symphony) is the other useful contrast: a long-running central daemon that owns scheduling state, candidate selection, and retry. Where Gas City puts a controller on the path but forbids it from containing judgment, Symphony's orchestrator visibly contains it (priority sort, blocker rules, reconciliation). Fullsend can borrow Symphony's workspace safety invariants and continuation-turn semantics without adopting the daemon.

Cross-host scheduling and partial external writes need deterministic recovery
without adding a coordinator agent; see
[durable work recovery](durable-work-recovery.md).
[ADR 0165](../ADRs/0165-recover-work-through-repository-owned-operation-journals.md)
chooses repository-owned operation journals; implementation remains open.

### How agents communicate

Agents interact through GitHub's existing mechanisms:

- **Status checks** — review sub-agents post pass/fail results
- **PR comments** — structured findings, change requests, suggestions
- **Labels** — classification signals (intent authorization tier, priority, scope)
- **Commit status** — CI results, test outcomes

There is no side channel. No agent-to-agent API. No shared state outside the repo. This means:

- All agent communication is visible and auditable
- No hidden coordination that could be exploited
- The attack surface is limited to GitHub's existing interface
- Humans can observe exactly what agents are doing at every step

### How deadlocks are resolved

Without a coordinator, what happens when agents disagree? (e.g., correctness agent approves, security agent blocks)

- **Security and intent sub-agents have veto power** via required status checks. If they block, the PR doesn't merge. This is configured in branch protection, not in agent logic.
- **The code agent can iterate** — push new commits to address blocking concerns, which re-triggers the review sub-agents
- **Persistent disagreement escalates to humans** — if a code agent can't satisfy a blocking reviewer after N iterations, the PR is flagged for human intervention. This is a safeguard against infinite loops, not a normal path. See [flapping-convergence.md](flapping-convergence.md) for detection mechanisms and response strategies when agents fail to converge. The escalation can use [dual-interpretation escalation](code-review.md#dual-interpretation-escalation) to present the human with the approving and blocking agents' readings — while making clear the human can reject both framings or the PR itself — so the human resolves the disagreement quickly rather than re-reviewing the entire PR. Which human receives the escalation, and whether the people behind each side of the disagreement ever talk directly, is an organizational question covered in [agentic SDLC adoption and organizational communication](agentic-sdlc-adoption-org-communication.md#agents-as-a-proxy-for-conversations-that-never-happen).
- **Humans can always override** — a human with approval rights can approve despite agent objections. The system assists; humans retain ultimate authority.

## Relationship to multi-agent frameworks

The multi-agent framework space is expanding rapidly, with new entries appearing regularly (LangGraph, CrewAI, MetaGPT, Swarms.ai, OpenAI Agents SDK, Agency Swarm, among others). Nearly all of them assume a central coordinator agent that orchestrates the others. At this point, this does not match how the architectural ideas in fullsend are developing.

### Where fullsend diverges

**No framework uses the repository's permission model as the coordination layer.** Frameworks like [MetaGPT](https://github.com/FoundationAgents/MetaGPT), [MAGIS](https://arxiv.org/abs/2403.17927), and [CrewAI](https://www.crewai.com/) all build their own orchestration runtime with a manager/coordinator agent. Recent research ([AAMAS 2025](https://www.ifaamas.org/Proceedings/aamas2025/pdfs/p2896.pdf)) identifies this star topology as a performance bottleneck and a privacy risk — the coordinator becomes a single point of failure. Fullsend sidesteps this by using branch protection, CODEOWNERS, and status checks as coordination primitives that already exist and are already hardened.

**No framework treats inter-agent communication as zero-trust.** In MAGIS, the QA agent's verdict is trusted by the system. In MetaGPT, agents trust the SOP pipeline. In fullsend, a reviewer's authority to block comes from CODEOWNERS, but the *content* of their feedback is still treated as untrusted input. This distinction between "authorized to block" and "safe to process" does not appear in the multi-agent literature.

**No framework separates blocking authority from trust.** This is a consequence of the zero-trust principle, but worth calling out: existing frameworks conflate "this agent has a role" with "this agent's output is reliable." Fullsend treats these as orthogonal.

### Ideas to consider borrowing

**Structured intermediate artifacts (MetaGPT).** MetaGPT requires agents to produce structured outputs (requirements docs, interface specs, flowcharts) between phases rather than passing unstructured chat. This may reduce hallucination and makes handoffs verifiable but complicates our zero trust model and hybrid contributor aspiration.

**Iterative developer-QA loops (MAGIS).** MAGIS pairs each Developer agent with a QA Engineer agent in a tight loop: code → review → feedback → revise → re-review. Even this simple loop produced an 8x improvement over raw GPT-4 on SWE-bench. This validates our two-phase review model (pre-PR self-review + PR-level review). The MAGIS finding that removing the QA agent cut performance by more than half suggests the pre-PR review phase is not optional.

**Swarm architecture taxonomy (Swarms.ai).** [Swarms.ai](https://docs.swarms.world/en/latest/swarms/concept/swarm_architectures/) provides a vocabulary for describing multi-agent topologies: sequential, parallel, DAG, mesh, mixture-of-agents, hierarchical. Fullsend's model could be described as an **event-driven DAG** — agents are triggered by GitHub events, with dependency edges defined by branch protection rules (e.g., merge depends on all required status checks passing). Using established terminology makes the architecture easier to discuss with people familiar with the multi-agent space.

**FSM framing (AAMAS 2025).** Researchers demonstrated that all multi-agent architectures — linear, decentralized debate, and orchestrated — are specialized finite state machines. Fullsend's model maps naturally to an FSM where states are PR lifecycle stages, transitions are triggered by GitHub events, and transition guards are branch protection rules. This framing could be useful for formal reasoning about deadlock and liveness properties.

**Observable delegation, still a single coordinator ([Kiro Crew](../landscape.md#kiro-crew)).** Kiro Crew lets a parent conversation delegate to sub-agents that "return their results to the parent conversation," with every step — planning, sub-agent spawning, tool selection, approvals — observable live via the Agent Client Protocol. The observability is worth borrowing: making agent reasoning and tool calls inspectable in real time, rather than only after the fact in a transcript, is a good default regardless of coordination model. But the coordination model itself is the same star topology as MetaGPT and CrewAI — the parent conversation is the coordinator, and it consumes a sub-agent's returned result without the zero-trust composition fullsend's independent review sub-agents apply to each other's findings. It is a session-scoped pattern (one developer's crew, running on their own machine or a remote host they control) rather than a repo-scoped one, so it does not need to answer the question this document is built around: what authorizes a decision when no single human or agent is watching.

## Open questions

- How should agents accumulate codebase knowledge across runs, if at all?
  (Per-run peer capability context is selected by entity slots in
  [ADR 0178](../ADRs/0178-give-agents-context-about-enabled-peers.md);
  cross-run memory remains open; see
  [cross-run memory](cross-run-memory.md).)
- Should there be one instance of each agent type per repo, per org, or shared? Per-repo is simpler but more expensive. Shared agents need careful isolation. [ADR 0106](../ADRs/0106-serialize-agent-runs-and-coalesce-subsequent-events.md) fixes the per-harness, repository, and entity serialization scope; [ADR 0144](../ADRs/0144-reuse-poll-and-entity-bound-run-processes.md) permits a bound process to remain resident. If a centrally managed service is offered, its per-tenant repository configuration will use the existing `repos.yaml` v1 format; source of truth, execution topology, and isolation remain open ([ADR 0123](../ADRs/0123-tenant-configuration-from-repos-yaml.md); infrastructure constrains this — see [agent-infrastructure.md](agent-infrastructure.md).)
- ~~What's the right model for agent identity? Agents need GitHub accounts to post comments and status checks. Separate bot accounts per agent role? A single bot account with role indicated in the comment? GitHub App installations?~~ Decided in [ADR 0007](../ADRs/0007-per-role-github-apps.md): per-role GitHub Apps with manifest-based creation.
  [ADR 0071](../ADRs/0071-share-github-api-cache-with-read-only-mint-tokens.md)
  permits equivalent read-only roles to share a minted token for the same
  authorized scope, with each request independently authorized and attributed;
  write identities remain per-role. Repository-scoped role attestations use
  Sigstore keyless signing with workflow OIDC to provide cross-agent identity
  for non-label events across forges and Jira under
  [ADR 0168](../ADRs/0168-authenticate-fullsend-contributions-with-role-signatures.md).
- How do we test the interaction model? Can we simulate adversarial scenarios (injection attempts, unauthorized changes, agent disagreements) in a sandbox repo?
- How does the two-phase review model work in practice? Does the code agent run all six sub-agents locally, or a subset? Is the pre-PR review a lighter version? (Depends on [agent-infrastructure.md](agent-infrastructure.md) — what compute is available where.)
- What's the iteration limit before human escalation? Too low and humans get pulled in constantly. Too high and the system wastes resources on unresolvable conflicts.
- How do we handle agent-generated PR content that is itself an injection vector? A code agent's code, commit messages, and PR description are all consumed by review agents. The security sub-agent needs to evaluate this content, but how do we prevent the security sub-agent itself from being influenced by it?
- How does the triage agent determine whether a bug pattern is mechanical enough for broad remediation vs. context-dependent enough to require per-instance analysis? Can this classification itself be expressed as a heuristic, or does it always require LLM judgment?
- What's the threshold for derivative issue accumulation before the quality/drift detection agent should recommend consolidation into a pattern-level fix? Is it a count (e.g., 10+ derivatives for the same pattern), a density (e.g., more than N% of files in a package), or a cost measure?
- When the triage agent creates derivative issues, how should the priority agent handle them — batch all at the same priority as the original, deprioritize as "known technical debt," or evaluate each independently?
- How to detect potential side-channel communication? (there could be used a lot of signals to do that - order of de/labelling, comment timing, word/format choices, etc.)
