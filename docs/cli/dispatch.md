---
sidebar_label: fullsend dispatch
---

# fullsend dispatch

Evaluate harness CEL triggers for one forge event and print the dispatch matrix
(`--output-driver gha-matrix` or `json`). The dispatch workflow's
`Harness dispatch` job uses it.

`fullsend dispatch --print-config-schema` prints the supported configuration
schema number and exits without reading an event. The GitHub workflow uses
this check before generating a custom-agent matrix. If it cannot confirm
schema 5 or newer, it proceeds only when both configuration layers are known
to set no trigger modes. If `yq` cannot read a layer, the job reports the
file and the diagnostic and stops before publishing a matrix. The matrix
format stays unchanged.

## Usage

```bash
fullsend dispatch [flags]
```

## Routing a built-in agent

`--route <agent>` (`review`, `retro`, `triage`, `prioritize`, `code` or `fix`)
instead decides routing for that built-in agent and prints one JSON line.
`code` and `fix` have no CEL route, so `--route` only applies their
[`trigger_modes`](../guides/user/customizing-agents.md#turning-routes-on-or-off)
and otherwise returns `bash`:

```json
{"agent":"<agent>","decision":"run|skip|bash","reason":"…","config_schema":5,"harness":"config:<source>|agents@<sha>"}
```

`harness` is optional: it is omitted when the harness cannot be resolved or the
decision did not need it, as for `bash`.

The decision is one of:

- `skip` when the entry's `trigger_modes` turn off the mode that matches the
  event, even when no `agents[].trigger` is set. If the mode allows the event
  and the entry sets only `trigger_modes`, the existing Bash rules still
  decide whether a bot with an unregistered role or failed lookup can run.
- `run` or `skip` when the repository set `agents[].trigger` on the agent's
  entry
  ([Choosing when review runs](../guides/user/customizing-agents.md#choosing-when-review-runs),
  [Choosing when retro runs](../guides/user/customizing-agents.md#choosing-when-retro-runs),
  [Choosing when triage and prioritize run](../guides/user/customizing-agents.md#choosing-when-triage-and-prioritize-run)).
- `bash` to leave the decision to the workflow's built-in rules.

`config_schema` reports the configuration schema the CLI understands. When
the workflow detects modes or cannot read the configuration, it requires a
successful route decision with schema 5 or newer before starting the stage.
Older CLIs can ignore the modes or reject `--route code` and `--route fix`.
Upgrade the CLI and workflow together before setting
[trigger modes](repos.md#configuration-schema-of-a-pinned-ref).

Built-in agents resolve from a configured Forgejo instance when
`FULLSEND_FORGEJO_URL` is set, as in
[`fullsend run`](run.md#agent-definitions-from-a-forgejo-instance). The
dispatch workflow's `Route` job runs it.

## Bot actor role lookup

With `--input-driver gha-event`, a GitHub bot actor's registered fullsend role
is looked up first through the mint (a layered `mint_url`, else
`FULLSEND_MINT_URL`) with the job's Actions OIDC token, so the job needs
`id-token: write`
([ADR 0107](../ADRs/0107-bot-identity-resolution-for-dispatch-authorization.md)).
Label-added events skip the lookup, and an unregistered bot or a failed lookup
is denied (an empty matrix, or a `skip` decision) rather than failing the
command.

An absent config falls back to `FULLSEND_MINT_URL`, but a config that fails to
load or parse is a failed lookup, not a fallback.

## Forgejo events

`--input-driver forgejo-event` maps a Forgejo Actions event payload
(`FORGEJO_EVENT_PATH`, bound to `FORGEJO_SERVER_URL` and the repository). It is
the default when `FORGEJO_ACTIONS` or `GITEA_ACTIONS` is `true`, even when
`GITHUB_EVENT_PATH` is also set.

This changes the default for pipelines on Forgejo or Gitea runners that relied
on the implicit `gha-event` driver; pass `--input-driver gha-event` to restore
the previous behavior.

No Forgejo permission lookup is wired yet, so its events are denied by the
authorization gate
([Forgejo adapter notes](../normative/normalized-event/v1/README.md#forgejo-adapter-notes)).
