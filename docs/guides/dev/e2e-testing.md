# E2E Testing

Guide for running and debugging fullsend behaviour and playback tests locally and in CI.

Related ADRs: [0040](../../ADRs/0040-org-pool-for-parallel-e2e-tests.md) (org pool),
[0060](../../ADRs/0060-cross-org-mint-authorization-via-org-variables.md) (cross-org mint),
[0009](../../ADRs/0009-pull-request-target-in-shim-workflows.md) (pull_request_target security model for shims; e2e uses a separate gate pattern documented below).

Historical ADRs [0010](../../ADRs/0010-stored-session-for-e2e-browser-auth.md) (browser session) and
[0039](../../ADRs/0039-totp-automation-for-e2e-2fa.md) (2FA) are superseded for CI by cross-org mint
auth ([#2155](https://github.com/fullsend-ai/fullsend/issues/2155)); local runs no longer use
Playwright or stored sessions.

## Prerequisites

Before running e2e locally or in CI:

1. **Pool orgs** (`halfsend-01` … `halfsend-22`) provisioned per [Pool org provisioning](#pool-org-provisioning) below
2. **Mint** deployed with `e2e` role enrolled and the requesting repository `fullsend-ai/fullsend` enrolled in `PER_REPO_WIF_REPOS` (or the mint explicitly in public mode, `PER_REPO_WIF_REPOS=*`)
3. **CI only:** pool orgs with `FULLSEND_FOREIGN_E2E_REPOS` authorizing `fullsend-ai/fullsend`
4. **Local only:** `gh auth login` (or `GH_TOKEN` / `GITHUB_TOKEN`) with admin access on pool orgs

## Local runs

The default local environment is `dev`. Both suites deploy a temporary
Cloudflare preview mint; GitHub authentication alone is not sufficient.

1. Authenticate as an admin on the pool orgs (`gh auth login --web`, or export `GH_TOKEN`).
2. Load the following environment variables from your approved secret store
   before running either suite. Use test credentials, not production credentials;
   never commit them or paste them into logs.

   | Environment variables | Required values |
   |-----------------------|-----------------|
   | `TEST_FULLSEND_PEM`, `TEST_TRIAGE_PEM`, `TEST_CODER_PEM`, `TEST_REVIEW_PEM`, `TEST_RETRO_PEM`, `TEST_PRIORITIZE_PEM` | Private-key **contents**, not paths, for the installed test GitHub Apps. The driver materializes temporary PEM files for mint deployment and removes them afterward. |
   | `CLOUDFLARE_ACCOUNT_ID`, `CLOUDFLARE_API_TOKEN` | Test Cloudflare account and token authorized to deploy preview mint Workers. Locally use these names, not the CI secret names `TEST_CLOUDFLARE_*`. |
   | `E2E_GCP_PROJECT_ID` | Test inference project. Authenticate locally with GCP permissions to inspect/provision inference WIF for the pool repos; see [inference setup](behaviour-testing.md#repo-allocation-via-the-shared-slot-driver). |
   | `TEST_ACTOR_WRITE_PAT`, `TEST_ACTOR_TRIAGE_PAT`, `TEST_ACTOR_OUTSIDER_PAT` | Human-like test-actor PATs used by SCM steps. Playback uses the triage PAT to create its tracking issue. |

   The default app set is `fullsend-test`; the PEMs must match those installed
   Apps. Set `BEHAVIOUR_APP_SET` only when using a different test app set.
   Overriding `FULLSEND_MINT_URL` does **not** disable preview mint deployment.
   If no PEMs are loaded, initialization fails with
   `PEMDir is required (no PEMs materialized)`.

3. Run tests (uses `gh auth token`, `GH_TOKEN`, or `GITHUB_TOKEN`):

```bash
make behaviour-test   # Gherkin behaviour suite
make playback-test    # @playback scenarios on the dummy-playback runtime
```

The obsolete admin install/uninstall suite and `make e2e-test` target have
been removed. CI keeps both the regular behaviour and playback suites.
Pull requests run them on a GitHub emulator
([`behaviour-github-emulator.yml`](../../../.github/workflows/behaviour-github-emulator.yml)),
and `e2e.yml` runs them live in the merge queue and on push to `main`. A
user with write access can also run them live on a pull request with
`/ok-to-test <sha> live`.

To run playback manually, select **E2E Tests → Run workflow**, choose the branch,
and leave **Run the playback behaviour suite** enabled. From the CLI:

```bash
gh workflow run e2e.yml --repo fullsend-ai/fullsend \
  --ref YOUR_BRANCH -f run_playback=true
```

Manual runs use the dev org pool and run playback only. Normal CI runs both
suites, concurrently in dev and serialized against the single stage org.

Optional environment variables:

| Variable | Purpose |
|----------|---------|
| `GH_TOKEN` / `GITHUB_TOKEN` | Override token source for local runs |
| `FULLSEND_MINT_URL` | Override mint endpoint (default: hosted public mint, same as `fullsend github setup --mint-url`) |
| `E2E_LOCK_TIMEOUT` | Max wait for a free pool org (default 10m). Applies to suites that still take the exclusive org lock; the behaviour and playback suites lease slots and ignore it |
| `E2E_GCP_PROJECT_ID` | GCP project for inference setup (`github setup --inference-project`) |

Behaviour tests use the pool orgs (for `ENVIRONMENT=dev`) and install fullsend per-repo via `fullsend github setup`. When `ENVIRONMENT=stage`, the suite uses the `halfsend` org with a durable CF Worker mint instead of a pool org. See [behaviour-testing.md](behaviour-testing.md) and [behaviour-drivers.md](behaviour-drivers.md).

The behaviour and playback suites lease `(org, test-repo-NN)` slots across the
pool orgs (`halfsend-01` … `halfsend-22` for DEV, or `halfsend` for STAGE)
instead of locking a whole org; see
[behaviour-testing.md](behaviour-testing.md#repo-allocation-via-the-shared-slot-driver).
Other e2e tests still acquire an exclusive lock on one pool org — see
[ADR 0040](../../ADRs/0040-org-pool-for-parallel-e2e-tests.md).

The behaviour and playback suites use the CLI and auth helpers in `internal/e2etest/` (for example `TokenForOrg`); the lock helpers there serve the admin e2e tests.

## CI runs

In GitHub Actions, tests mint a cross-org installation token via the mint service:

1. Workflow requests a GHA OIDC token (`id-token: write`)
2. `mintclient.MintToken` POSTs to `{FULLSEND_MINT_URL or hosted default}/v1/token` with `{role: "e2e", level: "write", target_org: "<pool org>", repos: ["*"]}` (`repos: ["*"]` is required for installation-wide cross-org access; `level: "write"` requests full write permissions)
3. Mint verifies the caller against `FULLSEND_FOREIGN_E2E_REPOS` on the target org ([ADR 0060](../../ADRs/0060-cross-org-mint-authorization-via-org-variables.md))

Required repository secrets:

| Secret | Purpose |
|--------|---------|
| `E2E_GCP_WIF_PROVIDER` | GCP WIF provider (inference / auxiliary GCP access) |
| `E2E_GCP_SERVICE_ACCOUNT` | GCP service account for WIF |
| `E2E_GCP_PROJECT_ID` | GCP project ID for inference secrets (`github setup --inference-project`) |
| `TEST_CLOUDFLARE_ACCOUNT_ID` | Cloudflare account ID for CF mint behaviour-test deploys (mapped to env `CLOUDFLARE_ACCOUNT_ID` in the behaviour job) |
| `TEST_CLOUDFLARE_API_TOKEN` | Test-only Cloudflare API token for Wrangler against Worker `mint-test` (DEV) and `stage-mint` (STAGE) (mapped to env `CLOUDFLARE_API_TOKEN`; distinct from site-deploy `CLOUDFLARE_*`) |
| `TEST_CLOUDFLARE_TUNNEL_API_TOKEN` | Cloudflare API token for the per-run OpenBao [named tunnel](behaviour-testing.md#named-tunnel): Cloudflare Tunnel Edit on the account, DNS Edit and Zone Read on the test zone only (mapped to env `CLOUDFLARE_TUNNEL_API_TOKEN`). Set the repository variable `TEST_CLOUDFLARE_TUNNEL_ZONE` to the test zone (`test-fullsend.org`) |
| `TEST_ACTOR_WRITE_PAT` | Classic PAT for the write-level human-like test actor (`fstest-write`); exposed to the behaviour job under the same env name |
| `TEST_ACTOR_TRIAGE_PAT` | Classic PAT for the triage-level human-like test actor (`fstest-triage`); exposed to the behaviour job under the same env name |
| `TEST_ACTOR_OUTSIDER_PAT` | Classic PAT for the outsider (no org write) human-like test actor (`fstest-outsider`); exposed to the behaviour job under the same env name |

Secrets for the `e2e-org-pool` GitHub Environment (do **not** also add these
as repository secrets — every workflow could then read the org-admin token,
which is exactly what the Environment exists to prevent):

| Secret | Purpose |
|--------|---------|
| `TEST_BOTSEND_PAT` | Org-admin PAT for `botsend`; lives only in the `e2e-org-pool` GitHub Environment (restricted to `main`); used only by the *E2E Org Pool* workflow to run `e2e/org-pool/setup-org.sh` from `main` |

The actor PATs (`TEST_ACTOR_WRITE_PAT`, `TEST_ACTOR_TRIAGE_PAT`,
`TEST_ACTOR_OUTSIDER_PAT`) stay repository secrets only. The *E2E Org Pool*
workflow's environment job can still read repository secrets, so there is no
need to copy them into the Environment — and copying them would create two
copies that can drift apart on rotation.

Mint URL uses the hosted public endpoint by default (same as `fullsend github setup --mint-url`). Override with org/repo variable `FULLSEND_MINT_URL` if needed; no separate e2e secret.

### Behaviour test GitHub Environments

The behaviour job in `e2e.yml` binds to GitHub Environments `dev` (the merge queue, and a pull request after `/ok-to-test <sha> live`) and `stage` (push to `main`). It skips other pull request runs, `workflow_dispatch`, and other triggers. The job sets `ENVIRONMENT` to the same value for the suite (`dev` or `stage`). GitHub auto-creates those environments on first use.

The non-required `forgejo-behaviour` job uses the GitHub Environment `forgejo-stage` on pushes to `main` and `forgejo-dev` for authorized pull requests, the merge queue, and `/ok-to-test` runs for authorized fork pull requests. This separates mainline deployments in the Environments view; the job still sets `ENVIRONMENT=forgejo-dev` for every event because there is only one Forgejo driver target. It also sets `BEHAVIOUR_SCM=forgejo`, `BEHAVIOUR_CI=forgejoactions`, and `GODOG_TAGS=@forgejo`. The current job needs no GCP, Cloudflare, or actor credentials. `make behaviour-test` starts and tears down the managed Forgejo stack itself on the runner's Docker engine, so the job has no separate provisioning step (see [Managed forgejo-dev stack](behaviour-drivers.md#managed-forgejo-dev-stack)). GitHub creates each environment on first use. If future Forgejo-specific secrets are needed, configure them in both environments (or use appropriately scoped repository secrets) and add them to the artifact-redaction step before passing them to the test process.

The `stage` environment is restricted to `main` through
[`.github/safe-settings/settings.yml`](../../../.github/safe-settings/settings.yml)
(`deployment_branch_policy` on `stage`). Environments, their branch policies,
variables, and reviewers are managed total-state by the safe-settings workflow:
restrictions made in the GitHub UI are undone by the next run, so edit the
settings file instead.

### Cloudflare Worker mint BT credentials

The behaviour job wires `TEST_CLOUDFLARE_*` into Wrangler’s standard
`CLOUDFLARE_ACCOUNT_ID` / `CLOUDFLARE_API_TOKEN` env names so CF mint BT
(#5109) can upload versions of Worker **`mint-test`**. These test secrets must
**not** reuse the production site-deploy `CLOUDFLARE_ACCOUNT_ID` /
`CLOUDFLARE_API_TOKEN` used by `site-deploy.yml` (Worker `site`).

The mint deployment workflow also uses the existing production Cloudflare
account token to deploy mint Workers. This shared credential is intentional.
Cloudflare cannot scope Workers Scripts permissions to one Worker or hostname,
so a second token would not provide a narrower authorization boundary.

Prefer **`wrangler versions upload --name=mint-test --preview-alias=…`** so runs use preview URLs (`<alias>-mint-test.<subdomain>.workers.dev`) rather than inventing new Worker names or relying on the production `mint-test.…workers.dev` route (which may stay disabled). Cloudflare Account API tokens cannot currently attach Workers Scripts permissions under a Specified-Workers-only policy; operators use a dedicated Workers Edit token (for example `fullsend-ai/fullsend-mint-test`) that is separate from site-deploy credentials and intended only for this test path.

**STAGE environment:** The STAGE driver (`NewRepoPoolCFMintStage`) deploys a separate durable Worker **`stage-mint`** at `stage-mint.fullsend.sh` instead of using preview aliases on `mint-test`. The `TEST_CLOUDFLARE_API_TOKEN` must have permissions to manage the `stage-mint` Worker in addition to `mint-test`. If the Cloudflare account uses a Specified-Workers-only token policy, operators need a distinct Workers Edit token (for example `fullsend-ai/fullsend-stage-mint`) that covers the `stage-mint` Worker.

### Behaviour tests and per-repo mint enrollment

Behaviour tests install fullsend in **per-repo** mode (`fullsend github setup`). Triage workflows mint same-org `triage` tokens from vendored reusable workflows; that requires per-repo mint enrollment (`PER_REPO_WIF_REPOS`). The install driver does **not** run `mint enroll` — pool org behaviour repos must be enrolled once by a GCP admin on the hosted mint project.

Behaviour tests lease numbered `halfsend-NN/test-repo-01` … `test-repo-12` slots across the pool orgs via the shared slot driver; each claim **creates** the slot repo and installs into it, and the release deletes it (see [behaviour-testing.md](behaviour-testing.md#repo-allocation-via-the-shared-slot-driver)). Pre-provisioning numbered repos in the pool org is no longer required — mint enrollment for those names is still pre-provisioned so it is not on the critical path. Enroll base names only — do **not** enroll `*-fork` names (forks are ephemeral PR sources and mint against the enrolled base repo), nor the `*-mint-host` and `*-mint-unapproved` probe hosts of the [GitHub mint scope scenarios](behaviour-testing.md#github-mint-scope-scenarios) (the CF mint drivers list `*-mint-host` as a workflow host only, at deploy time). GitHub repositories need not exist yet — enroll is a mint allowlist / WIF-provider update only.

Inference (`E2E_GCP_PROJECT_ID`) and mint (`it-gcp-konflux-dev-fullsend` for the hosted mint) may be different GCP projects. The behaviour install driver resolves the repo-scoped WIF provider using CI credentials on the inference project and passes it to `github setup`. It runs `fullsend inference status <org>/test-repo-NN` first and runs `fullsend inference provision` only when the provider is not healthy, one provision at a time. The provider is cached per repo name for the rest of the run. `E2E_GCP_WIF_PROVIDER` authenticates the CI job itself; it is not written to pool org repos.

The CI service account needs inference-provision IAM on `E2E_GCP_PROJECT_ID`:

| IAM role | Purpose |
|----------|---------|
| `roles/iam.workloadIdentityPoolAdmin` | Create/update repo-scoped inference WIF providers |
| `roles/resourcemanager.projectIamAdmin` | Grant `roles/aiplatform.user` to repo WIF principals |

One-time enrollment for all pool orgs (idempotent). Enroll the
behaviour pool `test-repo-01` … `test-repo-12`, so parallel slot
claims never wait on mint enrollment. The singular `test-repo` is not
enrolled. Use the enrollment script, which runs the same
`mint enroll` calls per org. Set `REGION` to override the mint region
(default `us-central1`):

```bash
export GCP_PROJECT=<mint-project>
for i in $(seq -w 1 22); do
  e2e/org-pool/enroll.sh "${i}"
done
```

One-time enrollment for the STAGE org (`halfsend`). The STAGE driver uses the same repo pool pattern (`test-repo-01` … `test-repo-12`) within the `halfsend` org:

```bash
GCP_PROJECT=<mint-project> e2e/org-pool/enroll.sh halfsend
```

Re-run enrollment when adding a new pool org or after mint infrastructure changes that drop `PER_REPO_WIF_REPOS` entries. See [mint-administration.md](../infrastructure/mint-administration.md) for required operator IAM.

## Pool org provisioning

Each pool org must be provisioned before e2e can use it:

1. Org exists with `botsend` as owner
2. `test-repo` and `e2e-lock` repos (lock created at runtime)
3. Test actor permissions granted (see [Test actor permissions](#test-actor-permissions) below)
4. `mint-status` team exists with `fstest-write` as an active member (see [Mint status team](#mint-status-team) below)
5. The six `fullsend-test-*` role apps are installed for the test mint. The production `fullsend-ai-e2e` app is also installed with **Repository → Variables: Read and write** (`actions_variables`) and **Organization → Variables: Read and write** (`organization_actions_variables`); there is no test replacement for the `e2e` role.
6. `FULLSEND_FOREIGN_E2E_REPOS` includes `fullsend-ai/fullsend` with org-wide visibility (`visibility: all`)
7. Mint enrolled: requesting repository `fullsend-ai/fullsend` in `PER_REPO_WIF_REPOS` (or public mode), `e2e` in `ROLE_APP_IDS`, e2e app PEM enrolled. The pool org is a foreign target, so its access is governed by the `FULLSEND_FOREIGN_E2E_REPOS` grant and App installation above rather than by requesting-repository enrollment

Use the idempotent setup scripts in `e2e/org-pool/`. These steps are
operator work — org creation and app installs need an org-admin `gh`
session, and enrollment needs a GCP admin. Developers running behaviour
tests locally can assume the pool orgs are already provisioned.

1. Run the interactive script once per org to complete the manual steps
   (org creation, `botsend` ownership, test actor invitations, GitHub App
   installs). It requires `ORG_CONTACT_EMAIL`, the contact email for the
   org:

   ```bash
   ORG_CONTACT_EMAIL=<contact-email> e2e/org-pool/setup-manual.sh 07
   ```

2. Run the non-interactive script, which is safe to run in CI. Numeric
   arguments become `halfsend-NN`; a full org name (for example `halfsend`
   for STAGE) is used as-is:

   ```bash
   e2e/org-pool/setup-org.sh 07
   e2e/org-pool/setup-org.sh halfsend
   ```

   Pass `--dry-run` to verify state read-only and print planned changes
   without mutating anything:

   ```bash
   e2e/org-pool/setup-org.sh --dry-run 07
   ```

   If an actor invitation is still pending, the script accepts it when the
   actor PATs are exported:

   ```bash
   TEST_ACTOR_WRITE_PAT=<pat> TEST_ACTOR_TRIAGE_PAT=<pat> \
     e2e/org-pool/setup-org.sh 07
   ```

The dedicated *E2E Org Pool* workflow (`.github/workflows/e2e-org-pool.yml`)
keeps the STAGE org and every pool org configured. Runs that touch
GitHub — pushes to `main` (path-filtered to `e2e/org-pool/**`, the
workflow file, and `pkg/behaviourtest/drivers/install/slotpool.go`), manual
dispatches, and a weekly schedule — check out
`e2e/org-pool` from `main` — never from the PR head — and run
`setup-org.sh` for real with the org-admin `TEST_BOTSEND_PAT` secret plus
the actor PAT secrets, correcting drift. Pull requests never touch
GitHub: they run the stub-based `setup-org_test.sh` on the PR head, with
no secrets, so PR changes are exercised without exposing credentials.

`TEST_BOTSEND_PAT` lives in the `e2e-org-pool` GitHub Environment, which
must be restricted to the `main` branch, so pull-request runs can never
reach the org-admin token. The actor PATs are repository secrets (see
above) and are readable by the environment job without being copied into
the Environment. `TEST_BOTSEND_PAT` is a long-lived classic PAT
because the setup performs org-admin operations (creating teams,
assigning organization roles, writing actions variables, accepting
invitations) that the short-lived per-repo mint tokens cannot do; its
blast radius is `botsend`'s admin membership in the pool orgs.
`TEST_ACTOR_OUTSIDER_PAT` is deliberately not passed: the script only
verifies that the outsider has no org membership, using the admin token.

Because the push trigger is path-filtered, a pending actor invitation is
not necessarily accepted by the next run on `main`. Run `setup-org.sh`
locally with the actor PATs exported, or trigger the workflow manually,
within the 7-day invitation window.

Verify foreign authorization:

```bash
go run ./cmd/fullsend admin foreign list --org halfsend-01
# expect e2e → fullsend-ai/fullsend
```

Existing pool orgs (`halfsend-01` … `halfsend-22`) need a one-time operator pass: install the e2e app (if missing) and run:

```bash
go run ./cmd/fullsend admin foreign allow --org halfsend-NN --role e2e --caller fullsend-ai/fullsend
```

For repo-level grants (scoped to a specific target repo rather than the
entire org), add `--repo`:

```bash
go run ./cmd/fullsend admin foreign allow --org halfsend-NN --role e2e --caller fullsend-ai/fullsend --repo target-repo
go run ./cmd/fullsend admin foreign list --org halfsend-NN --repo target-repo
```

See [ADR 0083](../../ADRs/0083-repo-level-foreign-allow-list.md) for details
on repo-level foreign grants.

### Filler repositories for the API limit

An App installation's hourly API limit starts at 5,000 and goes up to 12,500.
[GitHub's docs](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api#primary-rate-limit-for-github-app-installations)
say that "installations that have more than 20 repositories receive another 50
requests per hour for each repository", and the same for each org user once
there are more than 20. It is not settled whether "each repository" means each
one over 20 (170 repositories reach the cap) or every one (150 do), so the
script defaults to 170. Slot repos exist only while leased, so a pool org with
only its permanent repos holds the e2e installation token to about 5,000 calls
an hour. Empty filler repositories raise the limit
([#9414](https://github.com/fullsend-ai/fullsend/issues/9414)).

**Risk.** This creates up to 170 empty repositories in each of 22 orgs (3,740 in
all) only to raise an API limit. GitHub's Terms of Service and Acceptable Use
Policies let GitHub decide at its discretion what counts as excessive API use or
bulk automated activity, and remove repositories or suspend apps for it.
Enforcement could suspend the e2e App or delete the filler repositories, which
would stop the DEV pool. The alternative GitHub documents is GitHub Enterprise
Cloud, where an App installation gets a flat 15,000 calls an hour. Record on
#9414 that the risk is accepted, or GitHub Support's answer, before step 5.

1. Authenticate `gh` as an owner of the pool orgs. GitHub's docs say a
   classic token also needs an admin scope to list an org's App
   installations. If the script's installation check fails, add it:

   ```bash
   gh auth refresh -h github.com -s admin:org
   ```

2. Check what the script would create:

   ```bash
   hack/pad-e2e-org-repos.sh 07
   ```

3. Create the filler repositories in one org:

   ```bash
   hack/pad-e2e-org-repos.sh --apply 07
   ```

4. Wait at least an hour after step 3, then find a DEV behaviour run
   that leased a slot in that org. GitHub does not say when it
   recalculates the limit, so an earlier run can still show the old one.
   Its `[driver] per-org quota counters` log lines show
   `remaining=<lowest>/<limit>` for each org. Compare the second number,
   the limit. The first is the lowest remaining count during the run, so
   it is lower after the run's own calls.
   - A limit of `12500`: continue.
   - A limit of `5000`: GitHub may not have recalculated it yet. Check
     a later run before going further.
   - Anything else: stop and report it on #9414.
5. Fill the remaining orgs:

   ```bash
   hack/pad-e2e-org-repos.sh --apply 01 02 03 04 05 06 08 09 10 11 12 13 14 15 16 17 18 19 20 21 22
   ```

   Each run creates at most 450 repositories (`--max`), so run it again
   each hour until every org reports nothing to do.

Before touching an org, the script checks that `fullsend-ai-e2e` is
installed there on **All repositories**, and stops otherwise: on selected
repositories the filler repositories would not count toward its limit. It
only accepts `halfsend` and `halfsend-NN` orgs.

The script counts every repository except slot repos (`test-repo-NN` and
names starting with it) toward `--target`. It creates the missing ones as
private, empty `quota-filler-NNN` repositories, one every 8 seconds
(`FILLER_PACE_SECONDS`), to stay under GitHub's content-creation limits.
Names that already exist are skipped. A rate-limit answer stops the run;
run it again later to continue. The slot driver and slot GC never touch
filler repositories. Do not delete them.

The default `--target` of 170 reaches the cap on either reading. 150 would be
enough if every repository counts, but a capped limit cannot show which reading
holds: leased slot repositories and org users also count, so an org with 150
permanent repositories can show 12,500 on either reading. A `--target` above 170
needs `--allow-large-target`, so a typo cannot create permanent repositories in
bulk.

Padding makes the slot allocator's listing longer. It lists each org's
repositories, 100 a page, on every claim pass, and a run waiting for a slot
repeats the pass every 15 seconds. While leased, each slot can also hold
repositories named after it (`test-repo-NN-` followed by `fork`, `mint-host`,
`mint-unapproved`, `url-harness-host` or `base-harness-host`). A padded org
lists in two pages, and in three once it holds 200 repositories, which takes 30
slot repositories at the default target. Leased slots can reach that when many
hold forks and probe hosts at once. Each extra page costs a waiting run about
240 calls an hour per org, against the 7,500 an hour that padding adds.

### Test actor permissions

Pool orgs grant three test actor accounts specific access levels for
e2e testing of permission-sensitive behaviour:

| Actor | Org membership | Organization role | Effective repo permission |
|-------|----------------|-------------------|---------------------------|
| `fstest-write` | member | all-repository write | write on every org repo |
| `fstest-triage` | member | all-repository triage | triage on every org repo |
| `fstest-outsider` | none | none | public read only |

Elevated access uses **organization-level all-repository roles**, not
per-repo collaborator grants or team membership. Direct collaborator
grants vanish when the behaviour suite deletes and recreates a pool repo
and re-adding them creates pending invitations. Org-level roles survive
that delete/recreate cycle and apply to any future `test-repo*` name,
including numbered pool slots that do not exist yet.

The behaviour suite verifies org membership once per org at ensure time.
It does **not** call `AddCollaborator`, and it does not re-verify the
all-repository role itself at runtime — that would require the e2e App
installation on every pool org to hold the `organization_custom_roles`
permission solely to call the organization-roles API. The all-repository
role is verified once, at setup time, by `e2e/org-pool/setup-org.sh`
(which runs with an org-admin `gh` session, not the e2e App). Missing
membership fails with a message to run `e2e/org-pool/setup-manual.sh` to
grant organization membership, then `e2e/org-pool/setup-org.sh` to assign
the all-repository role. The
outsider must remain outside the organization and must not receive an
all-repository role.

The setup scripts in `e2e/org-pool/` create or verify this
model idempotently on `halfsend-NN` and on the STAGE org `halfsend`.
`setup-manual.sh` invites the actors and accepts the invitations itself
when the actor PATs are exported. `setup-org.sh` accepts pending
invitations with the actor PATs; the *E2E Org Pool* workflow provides
them from the repository secrets `TEST_ACTOR_WRITE_PAT` and
`TEST_ACTOR_TRIAGE_PAT` on its runs (a path-matching push to `main`, a
manual dispatch, or the weekly schedule), so a pending invitation is
accepted by the next such run — or by a local run with the PATs exported
(pull-request runs never execute `setup-org.sh`; they run the stub-based
`setup-org_test.sh` instead, so invitations stay pending until one of
those runs accepts them). Whichever it is, it must happen within 7 days
of the invitation — GitHub expires pending org invitations after 7
days. It fails when an actor has no membership
at all.

Accounts and PATs are managed under
[#6024](https://github.com/fullsend-ai/fullsend/issues/6024). PATs are
stored as repository secrets `TEST_ACTOR_WRITE_PAT`,
`TEST_ACTOR_TRIAGE_PAT`, and `TEST_ACTOR_OUTSIDER_PAT` on
`fullsend-ai/fullsend`.

### Mint status team

GitHub user-token authentication on the test mint status endpoints
(`--status-auth=github`, see
[mint administration](../infrastructure/mint-administration.md)) allows
members of a GitHub team. Every pool org and the STAGE org has a team
with slug `mint-status`. Its only member is `fstest-write`, the account
behind `TEST_ACTOR_WRITE_PAT`. The membership is a plain `member` role in
a closed team.

| Organization | Status auth group |
|--------------|-------------------|
| `halfsend` (STAGE) | `halfsend/mint-status` |
| `halfsend-01` | `halfsend-01/mint-status` |
| `halfsend-02` | `halfsend-02/mint-status` |
| `halfsend-03` | `halfsend-03/mint-status` |
| `halfsend-04` | `halfsend-04/mint-status` |
| `halfsend-05` | `halfsend-05/mint-status` |
| `halfsend-06` | `halfsend-06/mint-status` |
| `halfsend-07` | `halfsend-07/mint-status` |
| `halfsend-08` | `halfsend-08/mint-status` |
| `halfsend-09` | `halfsend-09/mint-status` |
| `halfsend-10` | `halfsend-10/mint-status` |
| `halfsend-11` | `halfsend-11/mint-status` |
| `halfsend-12` | `halfsend-12/mint-status` |
| `halfsend-13` | `halfsend-13/mint-status` |
| `halfsend-14` | `halfsend-14/mint-status` |
| `halfsend-15` | `halfsend-15/mint-status` |
| `halfsend-16` | `halfsend-16/mint-status` |
| `halfsend-17` | `halfsend-17/mint-status` |
| `halfsend-18` | `halfsend-18/mint-status` |
| `halfsend-19` | `halfsend-19/mint-status` |
| `halfsend-20` | `halfsend-20/mint-status` |
| `halfsend-21` | `halfsend-21/mint-status` |
| `halfsend-22` | `halfsend-22/mint-status` |

The STAGE and numbered test mints take these values as
`--status-github-group=ORG/mint-status`. The behaviour suite's CF mint
drivers pass it, with `--status-auth=oidc,github`, on every mint
deploy. The DEV driver picks one pool org's team at random once per
job and uses it for every preview mint, so every numbered org needs
the team. The
[CLI mint status scenarios](behaviour-testing.md#cli-mint-status-scenarios)
run `fullsend mint status --mint-url` with the writer PAT against that
mint.

The setup script (`e2e/org-pool/setup-org.sh`) creates or verifies the
team after it confirms test actor org membership. It never pauses, so it
runs in CI:

- When the team is missing, the script creates it.
- On every run, the script removes the operator whose `gh` session it
  uses from the team, because GitHub adds a team's creator as a
  maintainer. Doing this on every run also cleans up after a run that
  stopped between creating the team and removing the creator.
- When `fstest-write` is not an active team member with the `member`
  role, the script adds it or sets it back to `member`. A maintainer
  could add others and widen the allowlist. The membership is active
  straight away because the earlier step made `fstest-write` an active
  org member. The step uses the operator's `gh` session, not the actor
  PAT.
- The script then checks the team slug and lists every team member and
  pending invitation. It stops with an error when anyone other than
  `fstest-write` is on the team.
- Any API error other than a "not found" 404 stops the script.

Re-running the script makes no changes when the team and membership
already exist, so it also restores them after an org is rebuilt. To roll
the team out to existing orgs, an org owner runs the script once per org:

```bash
for org in halfsend $(seq -w 1 22); do
  e2e/org-pool/setup-org.sh "${org}"
done
```

To check one org by hand:

```bash
gh api /orgs/halfsend-01/teams/mint-status --jq .slug
gh api /orgs/halfsend-01/teams/mint-status/memberships/fstest-write --jq .state
# expect: mint-status, then active
```

## Inference gateway test gateway

The inference gateway behaviour tests
([#8280](https://github.com/fullsend-ai/fullsend/issues/8280),
[ADR 0137](../../ADRs/0137-inference-gateway-credential-route.md)) call a
durable [agentgateway](https://github.com/agentgateway/agentgateway) v1.7.0
instance on Cloud Run in the E2E GCP project. The gateway accepts GitHub
Actions OIDC tokens from the pool repositories only.
`hack/setup-e2e-inference-gateway.sh` creates it, or adopts an existing one
with the same names, and keeps it in sync. The gateway also answers under
the path prefix `/e2e-prefix` (`PATH_PREFIX` in the script, #8303): a
`path-prefix` route with no policies of its own strips the prefix and hands
the request back to the same listener, so the prefixed URL gets the same
authentication, authorization and rate limits as the bare origin. The
api-key scenario uses the prefixed URL; the oidc scenarios use the bare
origin. The route went live from the #8303 pull request before it merged,
so until then a run of the script from `main` shows the `routes:` block as
a frozen-path difference. The scenarios are gated on
`@requires:capability:` tags.
[Wiring it into the behaviour tests](#wiring-it-into-the-behaviour-tests)
lists the capabilities CI declares and how to run the rest.

### Who runs it, and when

An E2E project admin runs the script from a workstation with `gcloud`
(authenticated), `skopeo`, `jq`, `curl` and `gh` (authenticated, to read
this repository's workflow runs for the
[busy check](#change-control)). Run it again after any of these
changes:

- **Pool change:** a new pool org (`DevPoolOrgCount` in
  `pkg/behaviourtest/drivers/install/slotpool.go`), or a different
  `DefaultPoolSize` (`pkg/behaviourtest/drivers/install/driver.go`).
  1. Edit `POOL_ORG_COUNT` or `POOL_REPO_COUNT` at the top of the script to
     match; `hack/setup-e2e-inference-gateway_test.sh` fails while they
     differ.
  2. For a new org, add its line to `POOL_ORG_IDS`, with the id from
     `gh api orgs/<org> --jq .id`. Only the highest-numbered org can be
     removed: lower the count, drop its line, and deploy before the org is
     deleted or renamed. Otherwise every run stops at the org id check.
  3. Run the script with `--dry-run`: the pool regex is a frozen part of the
     config, so it shows the diff and exits 4.
  4. Run it with `--allow-frozen-change`, outside a release window and with
     the maintainers told first.
- **agentgateway bump:** change `AGW_VERSION`, and `AGW_DIGEST` to the
  release's multi-arch index digest. The version in the config header is
  masked, so a bump passes the frozen-path diff and needs no
  `--allow-frozen-change`.
- **Model change:** edit `VERTEX_MODELS`, plus `vertex_params` for a
  model-as-a-service model.

The operator needs these roles on the project:

| IAM role | Purpose |
|----------|---------|
| `roles/serviceusage.serviceUsageViewer` | Check that the required APIs are enabled |
| `roles/run.admin` | Create and update the Cloud Run service and allow unauthenticated invocation |
| `roles/secretmanager.admin` | Create the config and stub key secrets, add versions, grant per-secret access |
| `roles/artifactregistry.admin` | Create the repository, copy the agentgateway image into it and read its digest |
| `roles/iam.serviceAccountAdmin` | Create the runtime service account |
| `roles/iam.serviceAccountUser` | Deploy the service as the runtime service account |
| `roles/resourcemanager.projectIamAdmin` | Read the project IAM policy on every run, and add or remove the `roles/aiplatform.user` grant |

### Check it, then run it

The project comes from `--project` or `E2E_GCP_PROJECT_ID`, and the region
defaults to `us-east5`. The durable gateway serves the Vertex models, so pass
`--with-vertex` on every run. A run with neither `--with-vertex` nor
`--without-vertex` stops rather than remove them.

1. Preview with `--dry-run`. It only reads, prints what it would change, and
   exits 3 if anything would change:

   ```bash
   hack/setup-e2e-inference-gateway.sh --project "$E2E_GCP_PROJECT_ID" --with-vertex --dry-run
   ```

   Output against the durable gateway, with the project ID, URL, revision and config hash replaced
   by example values. "No changes" means a real run would be a no-op:

   ```text
   ==> Dry run (read only) for the e2e inference gateway in project example-project (us-east5)

   ==> Checking required APIs...
       OK: required APIs are enabled

   ==> Change control...
       OK: config matches version 27, which the serving revision started with

   ==> Artifact Registry repository fullsend-e2e-gateway...
       OK: repository fullsend-e2e-gateway exists

   ==> agentgateway v1.7.0 image...
       upstream ghcr.io/agentgateway/agentgateway:v1.7.0 is sha256:60216aafb03d37f94e952ff3d51d2f630a65b10ecaebdc0a864882f92610c45b
       OK: us-east5-docker.pkg.dev/example-project/fullsend-e2e-gateway/agentgateway:v1.7.0 matches upstream

   ==> Service account fullsend-e2e-gateway@example-project.iam.gserviceaccount.com...
       OK: service account exists
       OK: service account has roles/aiplatform.user

   ==> Secrets...
       rendered config sha256 <sha256 of the rendered config>
       OK: secret fullsend-e2e-gateway-config is up to date
       OK: service account can read secret fullsend-e2e-gateway-config
       OK: secret fullsend-e2e-gateway-stub-upstream-key is up to date
       OK: service account can read secret fullsend-e2e-gateway-stub-upstream-key

   ==> Cloud Run service fullsend-e2e-gateway...
       OK: service is up to date
       OK: all traffic goes to the latest revision, with no tags

   ==> Verifying...
       service Ready condition: True, revision fullsend-e2e-gateway-00009-abc
       no token: GET /v1/models -> HTTP 401 text/plain
         body: authentication failed
       x-api-key only: GET /v1/models -> HTTP 401 text/plain
         body: authentication failed
       non-JWT bearer: GET /v1/models -> HTTP 401 text/plain
         body: authentication failed

   ==> No changes: everything was already in place.

   ==> Behaviour test settings (set the URL as a repository secret; it embeds
       the project number, so never commit it):

       E2E_INFERENCE_GATEWAY_URL=https://fullsend-e2e-gateway-abc123-ul.a.run.app
       E2E_INFERENCE_GATEWAY_AUDIENCE=fullsend-e2e-gateway

       A positive check needs a GitHub Actions OIDC token for a pool
       repository; the inference-gateway behaviour test covers it.
   ```

2. Apply the changes:

   ```bash
   hack/setup-e2e-inference-gateway.sh --project "$E2E_GCP_PROJECT_ID" --with-vertex
   ```

   Each step prints `OK:` for what is already in place and `CHANGED:` for
   what it did. A config change adds one config secret version and rolls one
   Cloud Run revision. The new version is live for any instance that reads
   the mounted file as soon as it is added; the new revision makes sure the
   gateway restarts on it. A serving revision older than the latest secret
   version is always rolled, which also finishes a rollout an earlier run
   left incomplete. Any other
   difference in the service's settings triggers a redeploy, and the script
   names the setting that differed. Traffic pinned to an older revision, or
   an older revision reachable through a tag, is moved back to the latest one.

   > **Not executed:** this real run has not happened yet. The durable
   > gateway was deployed by hand with the same names and settings, and the
   > dry run above shows the script adopts it unchanged.

The 401s must be `text/plain` from agentgateway, with the body
`authentication failed`. agentgateway v1.7.0 gives every jwtAuth and apiKey
authentication refusal that same body and writes the reason to its access log. An HTML 401 comes from
Cloud Run's invoker check, which means `--no-invoker-iam-check` is missing,
and the script fails. The probes need no token, so a positive check is left
to the behaviour test, which mints a GitHub Actions OIDC token for a pool
repository.

The api-key behaviour test ([ADR 0138](../../ADRs/0138-inference-gateway-api-key-credential-mode.md))
needs a gateway key for the `echo` model only. Pass its hash, never the key,
as `ECHO_KEY_HASH=sha256:<64 hex>` on every run; a run without it removes
the key. `REAL_KEY_HASH` does the same for a time-boxed key used in one local
run, and is left unset afterwards. That key may call one real model:
`claude-haiku-5-5` by default, or `gpt-oss-120b` with
`REAL_KEY_MODEL=gpt-oss-120b`. With a key, this test gateway serves both
modes, so its OIDC check is permissive: a request
with no credential passes authentication and each model then refuses it
with a 403. That is a test-gateway arrangement, not a recommendation. An
OIDC-only gateway keeps strict `jwtAuth`, and a gateway that does mix the
modes must have authorization rules that deny anonymous requests. The probe
therefore expects a 401 (`authentication failed`) for a
bearer that is neither a valid token nor a configured key, instead of the
three probes above.

### Change control

The `behaviour` job of `e2e.yml` calls this gateway on every run, and the
merge queue requires that job. A bad deploy, or a deploy in the middle of a
run, fails the queue. `release.yml` does not call the gateway, but the
script also waits for release runs, so nothing changes while a release is
cut. So a run that changes the gateway goes through three checks. A run that
changes nothing skips them and is still a no-op.

Every setup run, a no-op or `--dry-run` included, checks that each org in
`POOL_ORG_IDS` still has its pinned id on GitHub before it renders the
config. A different id or a failed lookup stops the run before any change.
`--print-config` and `--delete` skip the check.

1. **Frozen-path diff.** Before it changes anything, the script renders the
   new config and compares it with the live config: the config secret
   version that the revision getting the traffic started with. A revision
   pinned to a version number serves that version. The service mounts the
   secret's latest version, so otherwise that is the newest version
   created before the revision was, and the post-deploy check of the run
   that rolled the revision verified it. A version added later is a pending
   rollout: an instance that restarts may load it, so the script warns
   about it, but it is not the baseline. If the traffic is split across
   revisions, the script stops before it changes anything. The comparison
   masks only the changes that are allowed:
   - an exact-name list of extra repositories right after the pool rule,
     such as temporary repositories added to the live config by hand:
     `<pool rule> || jwt.repository in ["owner/name"]` in an allow rule, and
     `default(jwt.repository, "") in ["owner/name"]` in a rate-limit key.
     These match by name only, without the org id pin, so remove them when
     the run is done. A changed regex, org id or pool count stays visible;
   - the time-boxed `REAL_KEY_HASH` entry, when it may call exactly one
     real model, and its allow rule on that model;
   - the tokens-per-minute cap, only with `--allow-tpm-change`.

   Any other difference refuses the deploy with exit 4 and prints the masked
   diff. That covers the `echo` and `echo-denied` models, the pool regex, the
   `jwtAuth` and `apiKey` modes, the echo key hash, the requests-per-minute
   cap, the Vertex models, and the real key's rule on `echo` or
   `echo-denied`. To make such a change, pass
   `--allow-frozen-change`. Use it only outside a release window, and tell
   the maintainers first. `--dry-run` runs this check too.
2. **Busy check.** Before its first change of any kind, including a pending
   rollout, an image or IAM change and `--delete`, the script refuses with
   exit 6 while a `merge_group` run of `e2e.yml` or a `release.yml` run is
   not completed. It asks `fullsend-ai/fullsend` with `gh` for each
   unfinished status, so a run behind a page of completed runs still
   counts. A failed lookup also stops the run, because an unknown state is
   not an idle gateway. `--force-busy` skips the check. Use it only for an
   outage fix. `--dry-run` skips it, because it changes nothing.
3. **Post-deploy check.** After any new revision serves traffic, the script
   calls `claude-haiku-5-5`, `gemini-3.8-flash`, `gpt-oss-120b` and `echo`,
   each on `/v1/chat/completions`, `/v1/messages` and `/v1/responses`, with
   no credential. All 12 calls must return 403. Then one call with a wrong
   API key must return 401. On a gateway without `--with-vertex`, only `echo`
   is called. On a gateway without a key hash, the anonymous calls must
   return 401, because strict `jwtAuth` refuses them before any model does.
   If a call gets any other status, or the new revision has no URL to
   call, the script prints the config secret version that was serving
   before the run and the command that restores it, then exits 5. If the
   run removed the Vertex grant, the command grants it again first. If that version is disabled, the script stops before
   it changes anything: enable it, or roll a revision onto an enabled
   version, to choose a rollback baseline first.

Exit codes:

| Exit | Meaning |
|------|---------|
| 0 | Done, or nothing to do |
| 1 | An error, or a verification probe failed |
| 2 | `REAL_KEY_MODEL` names a model the real key may not call |
| 3 | `--dry-run` found pending changes |
| 4 | The config change touches a frozen part of the config |
| 5 | The post-deploy check failed. Roll back. |
| 6 | A merge queue or release run is using the gateway |

**Rolling back.** The post-deploy failure prints one command line, with the
values filled in. It copies the previous version into a new latest version,
then rolls a revision onto it:

```bash
gcloud secrets versions access <previous> --secret=fullsend-e2e-gateway-config --project="$E2E_GCP_PROJECT_ID" > fullsend-e2e-gateway-config-v<previous>.yaml \
  && gcloud secrets versions add fullsend-e2e-gateway-config --project="$E2E_GCP_PROJECT_ID" --data-file=fullsend-e2e-gateway-config-v<previous>.yaml \
  && gcloud run services update fullsend-e2e-gateway --project="$E2E_GCP_PROJECT_ID" --region=us-east5 \
       --update-secrets=/etc/agw-config/config.yaml=fullsend-e2e-gateway-config:latest,/etc/agw-upstream/key=fullsend-e2e-gateway-stub-upstream-key:latest
```

The restored config is the latest version again, so the service still
mounts `:latest` and the script sees no drift in the service settings. Fix
the change in the script before you re-run it. The next run compares the
fixed config with the restored version and goes through the three checks
again.

### What it manages

Every resource is named `fullsend-e2e-gateway*`. Those names are reserved for
this script: it adopts resources that already have them and touches nothing
else. What it creates carries the marker `purpose=fullsend-e2e-gateway`: a
label, or the description of the service account. Adopted resources keep
whatever they had.

| Resource | Name | Settings |
|----------|------|----------|
| Artifact Registry repository | `fullsend-e2e-gateway` | Holds `ghcr.io/agentgateway/agentgateway:v1.7.0`, copied unchanged with `skopeo copy --all --preserve-digests`. Every run checks that the upstream tag is the digest pinned in `AGW_DIGEST` and that the copy's digest matches upstream, and refuses to continue if either does not. |
| Service account | `fullsend-e2e-gateway@<project>.iam.gserviceaccount.com` | Runtime identity. With `--with-vertex`, it holds `roles/aiplatform.user`. |
| Secret | `fullsend-e2e-gateway-config` | The generated agentgateway config. |
| Secret | `fullsend-e2e-gateway-stub-upstream-key` | The stub upstream key, a fixed non-secret value: `e2e-stub-upstream-key`. |
| Cloud Run service | `fullsend-e2e-gateway` | `--allow-unauthenticated --no-invoker-iam-check`, 1 vCPU / 512 MiB, at most 1 instance, label `purpose=fullsend-e2e-gateway`. Deployed by the verified image digest; every run checks that the serving revision runs that image. Both secrets are mounted as files at `:latest`. |

The service account gets `roles/secretmanager.secretAccessor` on each secret,
not on the project.

The generated config (print it with `--print-config`):

- validates tokens with `jwtAuth`. The issuer is
  `https://token.actions.githubusercontent.com`, its JWKS is fetched from
  GitHub, and the only accepted audience is `fullsend-e2e-gateway`. The
  caller's token is never forwarded upstream; that is agentgateway's default.
  The mode depends on whether a key hash is set:
  - **No key hash:** `jwtAuth` runs in `strict` mode, and a request without
    a valid token gets a 401.
  - **`ECHO_KEY_HASH` or `REAL_KEY_HASH` set:** `jwtAuth` runs in `permissive` mode, followed by an
    `apiKey` policy in `optional` mode. A valid JWT is checked and
    stripped first, so it never reaches the key check. A bearer that is not
    a JWT goes on to the key check, and a wrong key gets a 401. Each key
    carries its own `allowedModels`: `[echo]` for the echo key, and the one
    model `REAL_KEY_MODEL` names for the real key. A request with no credential
    passes both checks, and each model's authorisation rules then deny it
    with a 403. The durable gateway has `ECHO_KEY_HASH` only, and no real
    key.

  This mixed setup exists so that one test gateway can serve both the
  `oidc` and `api-key` auth modes. Do not copy it to production. A
  production OIDC gateway should keep the strict `jwtAuth` recommended by
  [ADR 0137](../../ADRs/0137-inference-gateway-credential-route.md).
- authorises each model with one anchored regular expression on the
  calling repository's owner id and name,
  `(jwt.repository_owner_id + "/" + jwt.repository).matches("<regex>")`, and
  uses the same rule for the pool's rate-limit bucket. The script builds the
  regex from `POOL_ORG_IDS` and `POOL_REPO_COUNT`:
  `^(273231846/halfsend|286139071/halfsend-01|...|353053001/halfsend-22)/test-repo-(01|02|...|12)$`.
  That covers `test-repo-01` to `test-repo-12` in `halfsend-01` to
  `halfsend-22` and the STAGE org `halfsend`: 276 repositories.
  - Each org name is paired with its GitHub id. Ids are never reused, so an
    org re-created under a pool name, after a delete or a rename, is
    refused.
  - Each number is an explicit alternative, never `[0-9]{2}` or a range, so
    `halfsend-23` or `test-repo-13` is refused.
  - Each rule is about 600 bytes and grows by about 20 bytes per org; the
    whole config is about 8 KB. The script refuses a rendered config over
    Secret Manager's 65,536-byte limit for a secret version before it
    changes anything.
- admits a configured key's `apiKey.purpose` on each model that key may
  call.
- strips `x-api-key` from every request it sends upstream.
- caps each real model at 60 requests and 200,000 tokens per minute for
  each kind of caller: the pool shares one budget per model, each configured
  key has its own, and every other caller shares one separate budget. So no
  caller can use up the behaviour tests' budget, not even with requests the
  model refuses. `echo` and `echo-denied` allow pool and key callers 60
  requests a second; every other caller stays in its one shared bucket.
  Tokens are counted after each response, including cached input, so the
  token budget is a throttle rather than a hard ceiling: requests already in
  flight when it runs out still finish, and only later ones are refused. The
  budgets are held in the single instance and start again with each new
  revision. On the durable gateway, a refused request gets a 429 whose body
  is `rate limit exceeded`; the limit appears only in its
  `x-ratelimit-limit` and `retry-after` headers. During a flood of
  unauthenticated requests, a request with no credential can receive that
  429 instead of a 403. The script's tests check the rendered rules but do
  not evaluate them; the separation between callers was checked by sending
  requests to a running gateway as the pool, as a key, and without
  credentials.
- serves these models:

  | Model | Allowed for | Upstream |
  |-------|-------------|----------|
  | `claude-haiku-5-5`, `gemini-3.8-flash` (`--with-vertex` only) | The pool, plus the real key for `claude-haiku-5-5` when `REAL_KEY_HASH` is set and `REAL_KEY_MODEL` is left at its default | Vertex AI, location `global`, as the runtime service account |
  | `gpt-oss-120b` (`--with-vertex` only) | The pool, plus the real key when `REAL_KEY_HASH` is set and `REAL_KEY_MODEL=gpt-oss-120b` | The Vertex AI model-as-a-service model `openai/gpt-oss-120b-maas`, location `global`, as the runtime service account. It serves Responses clients such as Codex on `/v1/responses`, which the gateway translates to Chat Completions. Gemini 3 tool loops through Responses translation aren't supported on the test gateway, and the Claude models take no Responses requests. The gateway drops assistant messages that have neither content nor tool calls from requests to this model, because its chat template rejects them: a test-gateway requirement, not something fullsend needs from every gateway. |
  | `echo` | The pool, plus the echo key when `ECHO_KEY_HASH` is set | A header-echo listener in the same container. The gateway sends it the stub key. Its answer reports whether that key, and not the caller's credential, arrived, so the custody check can assert it. |
  | `echo-denied` | Only `fullsend-e2e-gateway-outside/not-a-pool-repo`, which is outside the pool | The same echo listener. A behaviour test calls it from a pool repository and expects 403. |
- turns off agentgateway's admin, stats and readiness listeners
  (`adminAddr`, `statsAddr` and `readinessAddr` set to `"off"`), which would
  otherwise bind ports 15000, 15020 and 15021. Nothing uses them: Cloud
  Run's startup probe is its default TCP check on port 8080, and nothing
  scrapes metrics.
- writes one access log line per request to Cloud Run Logging. The line
  carries `jwt.sub`, the GitHub OIDC subject, which names the calling
  repository and its ref or event, alongside `src.addr`, the method, host,
  path, status and duration. It records no header values and no request or
  response bodies.

### Wiring it into the behaviour tests

The gateway URL embeds the E2E project number, so it is never committed. This
script changes no workflow files; the wiring is:

1. Set two repository-level **secrets**, like the `E2E_GCP_*` secrets:
   - `E2E_INFERENCE_GATEWAY_URL`: the URL the script prints.
   - `E2E_INFERENCE_GATEWAY_TEST_KEY`: the plaintext of the echo-only key
     whose hash is passed as `ECHO_KEY_HASH`. The gateway authorises it for
     the `echo` model only, so it reaches no real model. The suite
     registers it for redaction. The `api-key` scenario sets it as the
     enrolled pool repository's `FULLSEND_INFERENCE_GATEWAY_API_KEY`
     secret for the scenario and deletes it afterwards, so the pool needs
     no standing key.

   `E2E_INFERENCE_GATEWAY_AUDIENCE` defaults to `fullsend-e2e-gateway` and
   needs setting only if it changes.
2. `e2e.yml` passes both secrets in the env of the `behaviour` job's "Run
   behaviour tests" step, next to the `E2E_GCP_*` secrets, and to the
   artifact redaction step. The gateway scenarios skip when these variables
   are unset. The `behaviour` job does not run on pull requests, so pull
   requests receive neither secret. In the merge queue the job runs the
   queued change's code with those secrets in its environment, so a change
   that reaches the merge queue can read both values, as it can already
   read the `E2E_GCP_*` secrets. The echo-only key scope limits what the
   key can call, not whether it can be read.

Of the gateway capabilities, CI declares only the ones that reach no real
model. They are part of the `BEHAVIOUR_CAPABILITIES` default in the
`Makefile`, which `make behaviour-test` and the `behaviour` job use. The
default also declares `runner-secret-overlay-guard`, which needs no gateway
but appears in the on-demand list below:

| Capability | Scenarios | Declared in CI |
|------------|-----------|----------------|
| `inference-gateway` | `features/runtime/inference-gateway.feature`: one dummy-runtime scenario covering the placeholder, credential custody on `echo`, egress scope and the `echo-denied` refusal | Yes |
| `inference-gateway-api-key` | `features/runtime/inference-gateway-api-key.feature` (dummy runtime, echo-only key) | Yes |
| `runner-secret-overlay-guard` | `features/dispatch/runner-secret-overlay-guard.feature`: the runner-secret overlay guard's allowed and refused scenarios (no gateway) | Yes |
| `runtime-pi-gateway` | `features/runtime/pi-gateway.feature` (pi through the gateway to a real model, `claude-haiku-5-5`) | No: costs a real model run |
| `runtime-codex-gateway` | `features/runtime/codex-gateway.feature` (codex through the gateway to a real model, `gpt-oss-120b`, on Responses) | No: costs a real model run |
| `runtime-claude-gateway` | `features/runtime/claude-gateway.feature` (Claude Code through the gateway to a real model, `claude-haiku-5-5`, in the `oidc` mode) | No: costs a real model run |
| `inference-gateway-reseed` | The token-rotation scenario in `features/runtime/inference-gateway.feature`, which also needs `inference-gateway` | No: holds the sandbox for a 330 s wait |

To run the undeclared scenarios on demand, set `E2E_INFERENCE_GATEWAY_URL`
and pass the full capability list. This replaces the `Makefile` default
rather than adding to it:

```bash
BEHAVIOUR_CAPABILITIES=runtime-pi,inference-gateway,inference-gateway-api-key,runner-secret-overlay-guard,runtime-pi-gateway,runtime-codex-gateway,runtime-claude-gateway,inference-gateway-reseed \
  make behaviour-test
```

To run them in CI, add them to the `BEHAVIOUR_CAPABILITIES` default in the
`Makefile` on a pull request. The behaviour job reads the `Makefile` from
the pull request.

### Removing it

```bash
hack/setup-e2e-inference-gateway.sh --project "$E2E_GCP_PROJECT_ID" --delete
```

`--delete` asks you to type the project ID (`--yes` skips the prompt). It
then removes the resources above, plus the `roles/aiplatform.user` grant. It
checks first and stops without deleting anything when:

- a resource lacks the `purpose=fullsend-e2e-gateway` marker, so the script may
  not have created it. The durable gateway was deployed by hand and adopted, so
  removing it needs `--include-unlabelled`.
- a service of that name runs in a region other than `--region`, or the
  service listing reports an unreachable region. The secrets and the service
  account are global, so a mistyped region must not remove them from under a
  running gateway.

> **Not executed:** `--delete` has not been run against the durable gateway,
> which stays up.

## CI authorization

Pull requests trigger e2e through
[`.github/workflows/e2e.yml`](../../../.github/workflows/e2e.yml) without
`pull_request_target`, which GitHub
[blocks by default](https://github.blog/changelog/2026-11-02-pull_request_target-blocked-by-default-december-2/)
on public repositories from 2026-12-02
([#9245](https://github.com/fullsend-ai/fullsend/issues/9245)).
Pull requests from any author, forks included, run the behaviour and playback
scenarios on the GitHub emulator
([`behaviour-github-emulator.yml`](../../../.github/workflows/behaviour-github-emulator.yml),
required check `behaviour-github-emulator`) with no authorization. The live `behaviour` and `playback` jobs in `e2e.yml`,
which use repository secrets, run in the merge queue and on push to
`main`; on a pull request they skip unless a maintainer asks for them with
`/ok-to-test <sha> live` (see
[Run the live suites on a pull request](#run-the-live-suites-on-a-pull-request)).
Otherwise the only `e2e.yml` suite that runs PR-head code on a pull request is
the optional `forgejo-behaviour` job. A **gate job** authorizes every PR run of
these suites first (see workflow comments for why it is a separate job).

| Path | Trigger | What runs |
|---|---|---|
| Same-repository PR | `pull_request` (opened, synchronize, reopened) | The gate authorizes the author, then `forgejo-behaviour` runs on the PR head; `behaviour` and `playback` skip |
| Fork PR | `pull_request` | Nothing from `e2e.yml`: fork `pull_request` runs get no secrets, so all suites are skipped |
| Fork PR after `/ok-to-test <sha>` | `issue_comment` | The gate authorizes the commenter and the sha the comment names, then `forgejo-behaviour` runs on that sha and reports a check named `forgejo-behaviour` on it |
| Any PR after `/ok-to-test <sha> live` | `issue_comment` | The same gate as `/ok-to-test <sha>`. On that sha, `forgejo-behaviour` runs as above, and the live `behaviour` and `playback` jobs run in the `dev` environment and report the non-required checks `behaviour-live` and `playback-live` |
| Merge queue, push to `main`, `workflow_dispatch` | unchanged | No gate; `behaviour` and `playback` run live |

A same-repository `pull_request` run takes `e2e.yml` from the PR merge ref, not
from `main`. That widens nothing: only users with write access can push a
branch to this repository.

### Who runs automatically

The gated `forgejo-behaviour` job runs without maintainer action for
**same-repository** PRs whose
author has **write access or higher** (`write`, `maintain`, or `admin` on the
base repo) or is an allowed trusted bot. The gate verifies this using the
collaborator permission API rather than `author_association`, ensuring
contributors with read or triage roles cannot trigger credentialed CI runs
automatically.

### Who needs `/ok-to-test`

`/ok-to-test` is needed only for the optional `forgejo-behaviour` suite, and
`/ok-to-test <sha> live` for an optional live run (see
[Run the live suites on a pull request](#run-the-live-suites-on-a-pull-request)). Every
PR, forks included, runs the required `behaviour-github-emulator` check
without it.

To run `forgejo-behaviour` on a PR from a fork, a user with write access (Write
role or above) reviews the latest push and comments **`/ok-to-test <sha>`** on
the PR, where `<sha>` is the commit you reviewed. This includes fork authors
who have write access themselves: fork `pull_request` runs get no secrets, so
the gate can no longer authorize them automatically. A user with write access
may comment `/ok-to-test <sha>` on their own fork PR.

`/ok-to-test` from anyone without write access (for example a triage-role
user) does not authorize the run. The `ok-to-test` label no longer starts e2e.

### One comment, one commit

`/ok-to-test <sha>` authorizes only the commit you name. Use the PR's latest
commit, the one you reviewed. You can copy it from the PR's **Commits** tab or
print it:

```bash
gh pr view 1234 --json headRefOid --jq .headRefOid
```

Put the command on the first line of the comment, for example
`/ok-to-test 3f2a9c1d4e5b6a7b8c9d0e1f2a3b4c5d6e7f8a9b`. Use the full
40-character sha: a short prefix is refused, because the author could prepare
another commit with the same prefix and push it after your review.

When the workflow runs, the gate reads the PR head. It runs
`forgejo-behaviour` only if the head is the commit you named. The job checks
out that sha, and the `forgejo-behaviour` check is reported on it. If the head is another
commit, for example because the author pushed after your review, nothing
runs. A bare `/ok-to-test` with no sha runs nothing either.

Any later push needs a new `/ok-to-test <sha>` from a user with write access
after reviewing the new changes.

### Run the live suites on a pull request

Pull requests run `behaviour` and `playback` on the GitHub emulator only. The
live suites otherwise first run in the merge queue, and a failure there drops
the entry and rebuilds every entry behind it. Ask for a live run before the PR
is enqueued when the change needs something only the live suites cover:

- the real-model scenarios (Claude, Codex, pi, OpenCode, the inference
  gateway), for example a PR that bumps a runtime or changes the gateway;
- the deployed mint and real App installations and permissions;
- anything else that only real GitHub shows.

A live run takes a `dev` pool org for up to 100 minutes, as a merge queue entry
does. Ask for one only when the PR needs it.

To ask, a user with write access reviews the latest push and comments, on the
first line:

```text
/ok-to-test <full 40-character sha> live
```

`live` is one lowercase word after the sha. It passes the same gate as
`/ok-to-test <sha>`: write access, the command on the first line, and a PR head
that is the named sha. It works on fork and same-repository PRs. Any other
word after the sha (`LIVE`, `live please`, or `live` before the sha) is
refused as `missing_sha`, and nothing runs.

When the gate authorizes the comment, these checks appear on the named sha.
Wait for them in the PR's **Checks** tab:

| Check | What runs |
|---|---|
| `forgejo-behaviour` | The Forgejo suite, as for `/ok-to-test <sha>` |
| `behaviour-live` | The live `behaviour` job, in the `dev` environment, with the same steps as the merge queue |
| `playback-live` | The live `playback` job, in the `dev` environment, with the same steps as the merge queue |

The live checks are **not required**, and they have their own names on
purpose. The PR's required `behaviour` and `playback` checks still report as
skipped, and the merge queue still runs them. A live run adds information
before the PR is enqueued; it never stands in for a required check or blocks
the merge.

The live jobs keep the behaviour relevance filter: on a PR with no
behaviour-relevant change, `behaviour-live` reports success without running
scenarios.

### Blocked runs

When the gate **runs** and denies authorization, a sticky PR comment (marker
`<!-- e2e-gate -->`) explains why and what to do. A fork PR without
`/ok-to-test <sha>` gets no comment: its `forgejo-behaviour` job is skipped.

The comment names a reason. What to do next:

| Reason | What to do next |
|---|---|
| `untrusted_commenter` | The person who commented `/ok-to-test` does not have write access (for example a Triage user). Do not repeat it yourself. Ask a reviewer on this PR, or a maintainer listed in [MAINTAINERS.md](../../../MAINTAINERS.md), to comment `/ok-to-test <sha>` after reviewing the latest push. |
| `stale_ok_to_test` | The comment named a commit that is not the PR head, usually because of a push after the review. A user with write access reviews the changes and comments `/ok-to-test <sha>` with the current head sha. |
| `missing_sha` | The comment did not name a commit on its first line (for example a bare `/ok-to-test`), or had a word after the sha other than a lowercase `live`. A user with write access comments `/ok-to-test <sha>`, or `/ok-to-test <sha> live` for the live suites, with the full sha of the commit they reviewed. The gate comment shows the current head; review it before naming it. |
| `error` | The GitHub API failed during the check. Re-run the workflow. |
| `unauthorized` | The author of a same-repository PR does not have write access. Ask a user with write access to review the PR and comment `/ok-to-test <sha>`. If you do have write access, the permission lookup may have failed: re-run the workflow first. |

Unresolved review threads and reviews that request changes are **not** gate
inputs: they only block merging, never e2e. To see which role you have, use
the "How to check" links in [LADDER.md](../../../LADDER.md).

## CI architecture

1. **PR open/sync** — **E2E Tests** runs on `pull_request`. For a
   same-repository PR the gate authorizes a write+ / trusted-bot author, then
   `forgejo-behaviour` runs. For a fork PR the gate and suites are skipped.
   `behaviour` and `playback` skip on every PR, which their required checks
   accept; the GitHub emulator workflow reports `behaviour-github-emulator`.
2. **`/ok-to-test <sha>` comment** — the **E2E ok-to-test** workflow runs on
   `issue_comment`. Its authorize job checks the commenter's permission and
   that the PR head is the named sha, then calls the same suite via `workflow_call` for
   that sha. Only the authorize/report job holds `checks: write` and
   `pull-requests: write`; it creates the `forgejo-behaviour` check run on the
   head sha and completes it from the suite result.
3. **`/ok-to-test <sha> live` comment** — the same workflow and gate. When
   the gate writes `live=true`, the authorize job also creates the
   `behaviour-live` and `playback-live` check runs on the head sha, passes
   `live` to the suite, and the report job completes both checks from the
   `behaviour` and `playback` results.
4. **Gate** — base checkout only; never checks out PR head. The hidden command
   `fullsend ci check-e2e-authorization` runs the policy in
   [`internal/e2eauth`](../../../internal/e2eauth/check.go). Fullsend CI still invokes
   [`scripts/check-e2e-authorization.sh`](../../../scripts/check-e2e-authorization.sh)
   until the gate action switches to the CLI
   ([#8371](https://github.com/fullsend-ai/fullsend/issues/8371) part 3). See
   [Gate job mitigation](../../contributing/ci-workflows.md#gate-job-mitigation).
5. **Behaviour / playback** — on a pull request only after
   `/ok-to-test <sha> live`; `contents: read` and `id-token: write` only;
   checkout the commit under test, authenticate to GCP via WIF, mint
   cross-org tokens per pool org, `make behaviour-test` (or
   `make playback-test` for the playback job)

Pushes to `main`, merge queue, and `workflow_dispatch` skip the gate and run e2e
directly.

## Test GitHub Apps

The `fullsend-test-*` apps are **test-only** GitHub Apps owned by `fullsend-ai`,
separate from the production `fullsend-ai-*` app set. They exist for temporary
and test mints, including the Cloudflare Worker mint BT chain. There is **no
`e2e` test app**. The `fix` role shares the coder test app and PEM (same as
production). Because no test role uses it, the bot-role lookup feature uses
the suite's own e2e App identity, discovered at runtime, as its unregistered
third-party bot (see
[GitHub bot-role lookup scenarios](behaviour-testing.md#github-bot-role-lookup-scenarios)).

Pool organizations intentionally do not keep the production agent apps
installed as baseline test infrastructure. The test mint uses the isolated
`fullsend-test-*` identities, which limits the blast radius of test credentials
and prevents ordinary behaviour runs from acting as production agents.

The two credential paths serve different callers. The behaviour-test suite in
this repository can point at the same hosted public mint used by
`fullsend-ai/fullsend`, while workflows running in an enrolled test repository
can point at that repository's dedicated per-run preview or durable stage mint.
With the appropriate mint URL, credentials, and target-organization App
installation/foreign-grant plumbing, a scenario can use either credential
set. A scenario that emulates a third-party production agent must have an
operator install the corresponding production app on the target organization
and grant any required cross-organization access. Ordinary tests use the
isolated test identities without permanently trusting production apps in every
test organization.

> **Warning:** Do **not** enroll these apps on the production community mint.
> They are strictly for test infrastructure.

### Role / app / secret inventory

| Role | App Slug | App ID | Repository Secret |
|------|----------|--------|-------------------|
| fullsend | `fullsend-test-fullsend` | `4312984` | `TEST_FULLSEND_PEM` |
| triage | `fullsend-test-triage` | `4312988` | `TEST_TRIAGE_PEM` |
| coder | `fullsend-test-coder` | `4312994` | `TEST_CODER_PEM` |
| review | `fullsend-test-review` | `4313005` | `TEST_REVIEW_PEM` |
| retro | `fullsend-test-retro` | `4313010` | `TEST_RETRO_PEM` |
| prioritize | `fullsend-test-prioritize` | `4313012` | `TEST_PRIORITIZE_PEM` |

PEM private keys are stored as repository secrets on `fullsend-ai/fullsend`.
The `fix` role reuses the coder app (`fullsend-test-coder`) and
`TEST_CODER_PEM`.

### Installation targets

All six test apps are installed with access to **all repositories** on
`halfsend-01` through `halfsend-22` and on `halfsend` (used by the STAGE driver).
The production `fullsend-ai-e2e` app is installed on the same organizations for
cross-org suite control and minting. The other production agent apps are not
required for the normal behaviour or playback suites and are intentionally not
installed there; a scenario that needs a production identity must arrange that
installation explicitly.

### App permission scopes

Each app is registered with the minimum explicit permissions its corresponding
role requires. Tokens minted for these apps are downscoped by the mint to the
canonical role permissions (see `internal/mintcore/github.go`).

`metadata:read` is implicitly granted to all GitHub App installations and is
not listed below. The canonical role permissions in `internal/mintcore/github.go`
include it for token downscoping completeness, but it is not an explicit
registration setting.

| Role | Permissions |
|------|-------------|
| fullsend | `actions:write`, `actions_variables:read`, `administration:write`, `checks:read`, `contents:write`, `issues:read`, `members:read`, `organization_projects:read`, `pull_requests:write`, `workflows:write` |
| triage | `contents:read`, `issues:write` |
| coder | `checks:read`, `contents:write`, `issues:write`, `packages:read`, `pull_requests:write` |
| fix | Reuses the coder app and PEM; the fix stage mints the `coder` role and therefore uses the coder permission set. |
| review | `checks:read`, `contents:write`, `issues:write`, `pull_requests:write`, `statuses:write` |
| retro | `actions:read`, `contents:read`, `issues:write`, `pull_requests:write` |
| prioritize | `contents:read`, `issues:write`, `organization_projects:write` |

The `fix` row is a hosted-mint dispatch alias: fix workflows mint the `coder`
role and reuse `fullsend-test-coder` and `TEST_CODER_PEM`; it is not a separate
App registration in that setup. Per-repo setup may still request the literal
`fix` role and create a role-specific App for that repository.

The review host requests `statuses:write` on a separate `status` token
limited to the calling repository. The regular `read` and `write` tokens
keep their existing permissions. An installation awaiting approval can
still run reviews, but it cannot publish the commit status.

### Operator notes

**Permission rollout for the coder App:** When adding a permission such as
`packages:read`, update the `fullsend-test-coder` App registration first. Then
have the installation owner for each existing pool org (`halfsend-01` through
`halfsend-22`) Accept the pending permission update. New pool-org installs
receive the permission during installation; existing installs may otherwise
continue using the mint's rollout warning path.

**Permission rollout for the review App:** The review role needs
`contents:write` to resolve review threads. Change **Contents** to
**Read and write** on the `fullsend-test-review` App registration, then have
each pool org's installation owner Accept the pending update. Until an
installation accepts, the mint keeps issuing review tokens with
`contents:read`, and review threads must be resolved by hand.

**PEM rotation:** Generate a new private key on the app's settings page
(`https://github.com/apps/<slug>/settings`), then update the corresponding
`TEST_*_PEM` repository secret on `fullsend-ai/fullsend`. If the app is
enrolled on a test mint, update the PEM secret there as well.

**Cloudflare test token rotation:** Create a new Account API token with Workers
Edit (or the Edit Cloudflare Workers template), store it as
`TEST_CLOUDFLARE_API_TOKEN`, and keep `TEST_CLOUDFLARE_ACCOUNT_ID` aligned with
the account that hosts Workers `mint-test` and `stage-mint`. The token must
cover both Workers. Do not put the new value into site-deploy
`CLOUDFLARE_API_TOKEN`.

**Installing on a new pool org:** Install each app via its public install
URL:

```bash
# Install the six fullsend-test-* apps from the inventory table above, plus
# the production fullsend-ai-e2e app required for cross-org suite control:
# https://github.com/apps/<slug>/installations/new
# Select the target pool org and grant access to "All repositories".
```

**Using App IDs in `ROLE_APP_IDS` for temporary mints:** When configuring a
temporary or test mint (e.g., the CF Worker mint), set `ROLE_APP_IDS` using
the App IDs from the inventory table:

```json
{
  "fullsend": "4312984",
  "triage": "4312988",
  "coder": "4312994",
  "review": "4313005",
  "retro": "4313010",
  "prioritize": "4313012"
}
```

Point the mint's PEM directory (or Secret Manager entries) at the
corresponding `TEST_*_PEM` keys.
