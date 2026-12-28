# Codebase Context

How do agents acquire sufficient understanding of a codebase to operate effectively, and how should the org structure information to enable that?

## The context problem

An agent's starting context may include task details, harness instructions,
repository guidance files such as `AGENTS.md` or `CLAUDE.md`, and information
it discovers by inspecting the code. Which sources are available varies by
tool and task. Research from ETH Zürich (2026) found that auto-generated or
verbose context files hurt agent performance while increasing costs by 20%+.
Human-written, minimal files with specific non-obvious instructions showed
consistent improvements.

The implication: context files are high-leverage but dangerous. Every bad line multiplies across every task. The question isn't whether to have them, but what goes in them and what doesn't.

## A layered context model

Context comes from multiple levels. Each layer has different properties:

**Layer 1 — the code itself.** Type signatures, module structure, test names, inline comments. Agents discover this independently. Do NOT duplicate it in context files (the research finding: duplication hurts).

**Layer 2 — per-repo context (CLAUDE.md + BOOKMARKS.md).** Repo-specific non-obvious instructions: build quirks, testing procedures, design philosophy. Must be human-written, minimal, and focused on what agents cannot discover from the code. BOOKMARKS.md provides progressive disclosure — a curated index of references the agent loads on demand, keeping CLAUDE.md small.

**Layer 3 — org-level context (architecture documentation).** Cross-repo architectural decisions, service boundaries, API contracts, invariants. No single repo contains this information. An agent working on one service needs to know how it relates to other services, what ADRs constrain its design, what API conventions apply. This context lives in an architecture repo (or equivalent) and is consumed via structured metadata.

**Layer 4 — external references.** Upstream docs, standards (like Kubernetes API conventions), research. Managed via BOOKMARKS.md entries.

### Cross-agent harness context

Fullsend also has a static, cross-agent context source: harnesses may declare
peer guidance about their stable capabilities and limits, and fullsend selects
it using the recipient's effective entity slots. This guidance is distinct from
repository-specific instructions and current run outcomes
([ADR 0178](../ADRs/0178-give-agents-context-about-enabled-peers.md)).

## Per-repo context best practices

Based on the ETH research and practical experience:

- Keep CLAUDE.md under 60 lines, human-written, never auto-generated
- Only include what agents cannot discover from the codebase itself
- Use linters and CI for style enforcement, not prose instructions in CLAUDE.md
- Use [BOOKMARKS.md](https://github.com/ambient-code/workflows/blob/main/workflows/claude-md-generator/BEST_PRACTICES_CLAUDE.md) for progressive disclosure — references useful for some tasks but not all (internal docs like a release process, external standards like API conventions, design decisions). Each entry should include a description of what's in the target so agents can decide whether to load it. Keep it curated; if everything is bookmarked, the index loses its value.
- Prefer file:line pointers to pasted code snippets (snippets go stale)
- Don't list repository structure (agents can read the filesystem; listings drift)

## Architecture documentation as org-level context

Organizations that maintain a central architecture repo (or equivalent documentation) can make it effective org-level context for agents by following these patterns:

**1. Structured frontmatter on service/component docs.** Each doc should have machine-parseable metadata: scope, related services, related ADRs, key resources. Use YAML lists, not comma-separated strings (agents shouldn't need to string-parse). Enforce the schema in CI so it doesn't drift.

**2. Structured frontmatter on ADRs.** Add status, applies_to (list of repos/services), superseded_by, and topics as frontmatter. This makes ADRs grep-searchable without a separate index file. A quick-reference summary is an acceptable generated artifact but should not be the source of truth — the ADR frontmatter is.

**3. Minimal agent instruction files in the architecture repo.** Should contain only: what this repo is (1 sentence), how to find things (grep frontmatter), and core architectural constraints that are genuinely cross-cutting. No service listings (discoverable from frontmatter). No structure descriptions (discoverable from the filesystem).

**4. API standards as documented context.** Cross-repo API review processes need a documented rubric. This document lives in the architecture repo and is referenced from per-repo BOOKMARKS.md files. Agents reviewing API changes consult it the same way they consult ADRs.

Architecture documentation shouldn't try to be a comprehensive reference that agents load wholesale. It should be a structured, grep-friendly source that agents query selectively. Verbose context hurts; structured metadata helps.

See [applied docs](applied/) for organization-specific architecture repo configurations.

## Cross-repo context challenges

An agent modifying an API in one repo needs to know who consumes it. The architecture documentation's service frontmatter (related_services) provides discovery, but the consuming repo's tests are what actually catch breakage. These are complementary — structured metadata tells the agent *where* to look, integration tests tell it *whether* things broke.

Cross-repo API review processes (e.g., CODEOWNERS on API files across repos) provide human enforcement for cross-repo concerns that agents can't fully evaluate from a single repo. Multi-repo changes — an API schema change affecting multiple services — need context from both repos simultaneously, which pushes the limits of single-repo agent operation.

## Relationship to other problem areas

- **Architectural invariants** — structured frontmatter enables the enforcement mechanisms discussed there (Option B)
- **Agent drift** — poor context leads to drift; stale context is worse than no context
- **Code review** — review agents need cross-repo context for API changes and architectural compliance
- **Repo readiness** — context file quality is a readiness criterion
- **Agent-compatible code** — type safety and context are complementary: types provide structural context, CLAUDE.md provides intent context
- **Governance** — who maintains org-level context files is a governance concern

## Open questions

- How do we validate that CLAUDE.md files remain under 60 lines and don't accumulate cruft? Should there be CI enforcement or periodic human review?
- What's the right balance between CLAUDE.md (always-loaded) and BOOKMARKS.md (on-demand)? How do agents know to check BOOKMARKS.md for a given task?
- How do we handle context for repos that aren't pure services (e.g., shared libraries, test tooling, helper apps)? The service-oriented frontmatter may not fit.
- Can agents contribute to BOOKMARKS.md when they discover useful references, or should that always be human-curated?
- What's the context loading strategy for multi-repo changes? Does the agent load context from all affected repos at once, or does it switch context as it moves between repos?
