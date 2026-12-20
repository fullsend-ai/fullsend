# Custom Poller Example

This guide shows how to create a custom poller in your own repository that invokes fullsend [harness](../../glossary.md#harness) agents directly, bypassing the standard GitHub event trigger flow.

## Use Case

Custom pollers are useful when you want to:
- Poll external systems (Jira, Linear, Slack, etc.) on a schedule
- Trigger [harness](../../glossary.md#harness) agents based on custom logic
- Reuse fullsend's [harness](../../glossary.md#harness) infrastructure without duplicating workflow code

## Example: Jira Polling Workflow

This example polls Jira for bugs and dispatches fullsend agents to process them:

```yaml
name: Fullsend Jira Poll

on:
  schedule:
    - cron: '*/30 * * * *'  # every 30 minutes
  workflow_dispatch:

permissions:
  actions: write
  contents: write
  id-token: write
  issues: write
  packages: read
  pull-requests: write

jobs:
  poll:
    runs-on: ubuntu-24.04
    # The jira-poll driver keeps no per-issue lock: two overlapping cycles
    # for one repository dispatch the same requests twice. This group runs
    # one cycle of this workflow at a time: a new run waits for the running
    # one, and GitHub keeps only the newest waiting run. A dropped waiting
    # run loses nothing, the next cycle reads the same checkpoints. Do not
    # poll the same repository from a second workflow.
    concurrency:
      group: ${{ github.workflow }}-poll
      cancel-in-progress: false
    outputs:
      matrix: ${{ steps.dispatch.outputs.matrix }}
    steps:
      - name: Checkout
        uses: actions/checkout@v4

      - name: Install fullsend CLI
        env:
          GH_TOKEN: ${{ github.token }}
        run: |
          gh release download --repo fullsend-ai/fullsend \
            -p 'fullsend_*_linux_amd64.tar.gz' -O - | tar xz
          sudo mv fullsend /usr/local/bin/

      - name: Poll Jira and build dispatch matrix
        id: dispatch
        env:
          GH_TOKEN: ${{ github.token }}
          FULLSEND_JIRA_TOKEN: ${{ secrets.FULLSEND_JIRA_TOKEN }}
          FULLSEND_JIRA_EMAIL: ${{ secrets.FULLSEND_JIRA_EMAIL }}
          FULLSEND_JIRA_CLIENT_ID: ${{ secrets.FULLSEND_JIRA_CLIENT_ID }}
          FULLSEND_JIRA_CLIENT_SECRET: ${{ secrets.FULLSEND_JIRA_CLIENT_SECRET }}
          TARGET_REPO: ${{ github.repository }}
        run: |
          # The Jira site, project, and query come from tracker.jira in
          # .fullsend/config.yaml (see the note below this workflow).
          fullsend poll \
            --input-driver jira-poll \
            --target-repo "${TARGET_REPO}" \
            --output dispatches.json \
            --fullsend-dir .fullsend

          # Build GitHub Actions matrix format
          if ! jq -e 'length > 0' dispatches.json > /dev/null 2>&1; then
            echo 'matrix={"include":[]}' >> "${GITHUB_OUTPUT}"
            exit 0
          fi
          MATRIX=$(jq -c '{include: .}' dispatches.json)
          DELIM="MATRIX_$(openssl rand -hex 8)"
          {
            echo "matrix<<${DELIM}"
            printf '%s' "${MATRIX}"
            echo
            echo "${DELIM}"
          } >> "${GITHUB_OUTPUT}"

  harness:
    needs: poll
    uses: fullsend-ai/fullsend/.github/workflows/reusable-dispatch.yml@main
    with:
      matrix: ${{ needs.poll.outputs.matrix }}
      mint_url: ${{ vars.FULLSEND_MINT_URL }}
      gcp_region: ${{ vars.FULLSEND_GCP_REGION }}
      jira_base_url: ${{ vars.JIRA_BASE_URL }}
    secrets:
      FULLSEND_GCP_WIF_PROVIDER: ${{ secrets.FULLSEND_GCP_WIF_PROVIDER }}
      FULLSEND_GCP_PROJECT_ID: ${{ secrets.FULLSEND_GCP_PROJECT_ID }}
      OTEL_EXPORTER_OTLP_TRACES_HEADERS: ${{ secrets.OTEL_EXPORTER_OTLP_TRACES_HEADERS }}
      OTEL_EXPORTER_OTLP_HEADERS: ${{ secrets.OTEL_EXPORTER_OTLP_HEADERS }}
      FULLSEND_JIRA_TOKEN: ${{ secrets.FULLSEND_JIRA_TOKEN }}
      FULLSEND_JIRA_EMAIL: ${{ secrets.FULLSEND_JIRA_EMAIL }}
      FULLSEND_JIRA_CLIENT_ID: ${{ secrets.FULLSEND_JIRA_CLIENT_ID }}
      FULLSEND_JIRA_CLIENT_SECRET: ${{ secrets.FULLSEND_JIRA_CLIENT_SECRET }}
```

The poller reads the Jira site, project, and query from `tracker.jira` in
`.fullsend/config.yaml`, and polls only when `poll.enabled` is `true`. It
always scopes the query to the project and to the issues that changed within
the backfill window (the last 24 hours by default), oldest change first:

```yaml
tracker:
  jira:
    base_url: https://myteam.atlassian.net
    project: MYPROJECT
    poll:
      enabled: true
      query: 'statusCategory != Done AND type = Bug'
```

See [Jira Integration § Custom JQL](jira-integration.md#custom-jql).

> **If the poll job receives a `jira` authorization list secret** (see
> [Keeping the lists out of the repository](jira-integration.md#keeping-the-lists-out-of-the-repository)),
> do not set the `matrix` output in that job, as this example does. GitHub
> drops a job output that contains the value of a secret the job has, and
> the matrix contains the ID of the account that acted. Set the output from
> a second job that receives no list secret. See
> [GitHub: Vault or another secret store](jira-integration.md#github-vault-or-another-secret-store).

## Matrix Format

The `matrix` input (a GitHub Actions [matrix strategy](https://docs.github.com/en/actions/writing-workflows/choosing-what-your-workflow-does/running-variations-of-jobs-in-a-workflow#using-a-matrix-strategy) that runs parallel jobs) must follow the format produced by `fullsend dispatch --output-driver gha-matrix`:

```json
{
  "include": [
    {
      "agent": "agent-name",
      "source_repo": "org/repo",
      "role": "harness",
      "event_payload": { ... },
      "status_repo": "org/repo",
      "status_number": "123"
    }
  ]
}
```

> **Note:** The `event_payload` field must be a structured JSON object matching the output of `fullsend dispatch --output-driver gha-matrix`, not an escaped JSON string literal.

## Prerequisites

Your external repository needs these variables and secrets configured:

**Variables:**
- `FULLSEND_MINT_URL` - Token mint service URL
- `FULLSEND_GCP_REGION` - GCP region for Vertex AI
- `OTEL_EXPORTER_OTLP_ENDPOINT` - [OpenTelemetry](../../glossary.md#otel-primary-facts) endpoint (optional)
- `JIRA_BASE_URL` - Jira instance URL for non-Jira runs that reference it. Jira-sourced runs ignore it and use `tracker.jira.base_url` from config (see [Jira connection variables in agent runs](jira-integration.md#jira-connection-variables-in-agent-runs))

**Secrets:**
- `FULLSEND_GCP_WIF_PROVIDER` - GCP Workload Identity Federation (WIF) provider
- `FULLSEND_GCP_PROJECT_ID` - GCP project ID
- `OTEL_EXPORTER_OTLP_TRACES_HEADERS` - [OTEL](../../glossary.md#otel-primary-facts) auth headers (optional)
- `FULLSEND_JIRA_TOKEN` - Scoped Jira API token for the Jira poller, status
  notifications, and Jira agents. For an Atlassian service account OAuth
  credential, set `FULLSEND_JIRA_CLIENT_ID` and `FULLSEND_JIRA_CLIENT_SECRET`
  instead; the two cannot be set together. The sandbox `jira` provider can
  mint tokens from the client credentials now, but the built-in triage and
  code agents still need the token until
  [fullsend-ai/agents#1926](https://github.com/fullsend-ai/agents/issues/1926).
- `FULLSEND_JIRA_EMAIL` - The bot account's email. Set it when the token
  belongs to a bot account (Basic auth); omit it for a service account's token
  (Bearer auth). Without it, a bot account's token fails with 401.

## How It Works

1. **Poll job** runs your custom logic to query an external system and builds a dispatch matrix
2. **Harness job** calls `reusable-dispatch.yml` with the pre-computed matrix
3. `reusable-dispatch.yml` skips the routing and dispatch steps (see [architecture.md](../../architecture.md) for the standard dispatch flow), directly invoking `harness-run` with your matrix
4. [Harness](../../glossary.md#harness) agents execute according to your matrix configuration

In this example, `fullsend poll` moves each Jira issue's `lastCheck` when it
writes `dispatches.json`, before the harness job runs, so a batch that does
not reach that job is lost. The managed Jira poll workflow instead sends each
record as a `workflow_dispatch` event, checked by the run it starts, and moves
an issue's `lastCheck` only after GitHub accepts the records it sends (see
[Scheduled workflow](jira-integration.md#scheduled-workflow)). A custom poller
keeps the matrix.

## Permissions

The top-level `permissions:` block grants the maximum permissions required by `reusable-dispatch.yml`. Even though you're only running harness agents via the pre-computed matrix, GitHub validates that the caller grants sufficient permissions for all jobs in the reusable workflow (including code and fix jobs that won't actually run).

Required permissions:
- `contents: write` - needed by code/fix agents
- `packages: read` - needed by code/fix agents
- `actions: write`, `id-token: write`, `issues: write`, `pull-requests: write` - needed by all agents

`id-token: write` lets GitHub Actions issue the job a short-lived [OpenID
Connect (OIDC) token](how-fullsend-authenticates.md). Fullsend uses this token
to identify the calling workflow during dispatch and to mint short-lived
[GitHub App installation tokens](../../glossary.md#installation-token) for
agents.
Grant it in the caller workflow or on the job that calls
`reusable-dispatch.yml`; the reusable workflow cannot add permissions that the
caller did not grant. Keep the OIDC token inside the job. Do not copy it into
workflow outputs, the dispatch matrix, or logs.

## Authorization

When using a pre-computed matrix, the `.fullsend/config.yaml` agent-enablement checks are bypassed. The token mint service acts as the authorization boundary (see [mint-administration.md](../infrastructure/mint-administration.md)) - ensure your mint service is properly configured to control which agents external callers can invoke.
