# Images

Fullsend agents run inside sandboxed container images managed by
[OpenShell](https://github.com/nvidia/openshell-community).  This directory
contains the Containerfiles and supporting scripts for those images, plus
the **runner image** — a host-side image bundling the fullsend CLI and its
run dependencies (see [Runner image](#runner-image) below).

## Image hierarchy

```
ghcr.io/nvidia/openshell-community/sandboxes/base  (upstream, multi-arch)
  └── ghcr.io/fullsend-ai/fullsend-sandbox          (base sandbox)
        └── ghcr.io/fullsend-ai/fullsend-code        (code agent)
```

| Image | Directory | Description |
|-------|-----------|-------------|
| `fullsend-sandbox` | [`images/sandbox/`](sandbox/) | Base sandbox with Claude Code, pi, Codex, ripgrep + fd (pi grep/find backends), jq, acli, gitleaks, tirith, pre-commit, and gitlint. |
| `fullsend-code` | [`images/code/`](code/) | Extends `fullsend-sandbox` with Go toolchain, build-essential + Kerberos headers, JDK + Maven, ruff, mypy, and scan-secrets wrapper. Used by the code-implementation agent. |

Both images are built for **linux/amd64** and **linux/arm64**.

## Runner image

`ghcr.io/fullsend-ai/fullsend-runner` ([`images/runner/`](runner/)) is **not
a sandbox image** — agents never run inside it. It packages the host side of
`fullsend run`: the fullsend CLI built from the tagged source, the pinned
OpenShell CLI, and every binary the CLI's pre-scripts, validation loop, and
post-scripts invoke on the machine running fullsend (`gh`, `gitleaks`,
`pre-commit`, `gitlint`, `python3` + `jsonschema` + `pyyaml`, Go, `git`, `jq`, `tar`).
It reproduces the environment the composite action assembles in CI so local
runs behave identically (#5183). It also carries the `gcloud` CLI — not a
fullsend dependency, but needed for the GCP credential bootstrap in the
local-run guide.

It is the only artifact that ships the ML prompt-injection scanner: its
`fullsend` binary is built `CGO_ENABLED=1 -tags ORT` and the image carries
the ProtectAI DeBERTa-v3 model plus the ONNX Runtime library (#6522). The
release tarballs stay `CGO_ENABLED=0` and untagged — a ~9 MB static CLI —
because the model is ~740 MB and belongs in an image, not a tarball.

Podman, the `openshell-gateway` service, and the sandbox supervisor image
stay on the host — the containerized CLI talks to the host gateway over the
network, and sandboxes still spawn on the host. See
[Running agents locally](../docs/guides/user/running-agents-locally.md) for
usage.

The runner image is built by `.github/workflows/runner-image.yml` on every
version tag (published alongside the release tarballs, tagged with the same
semver) and on changes to `images/runner/`. Unlike the sandbox images,
pushes to `main` do not move a `latest` tag — `latest` always points at the
newest release.

## Control image

`ghcr.io/fullsend-ai/fullsend-control` ([`images/control/`](control/)) is
the slim image the GitLab control jobs run: the poll jobs
(`.gitlab/ci/fullsend-poll.yml`) and the webhook dispatcher
(`.gitlab/ci/fullsend-dispatcher.yml`). Agent jobs keep the runner image.
Control jobs only call APIs, but runners that pull images cold (GitLab.com
shared runners, autoscaled self-managed runners) pulled the whole runner
image for every job, about two thirds of each poll job (#9527).

The image is UBI 10 minimal plus the runner image's `fullsend` binary
(copied from the runner image named by the `RUNNER_IMAGE` build argument,
so it is the same `-tags ORT` build at the same version), and `bash`,
`curl`, `jq`, CA certificates, `git`, `tar`, `gzip`, and `libstdc++`. It
has no ONNX Runtime library or model (control jobs never run
`fullsend scan`), Go toolchain, gcloud, OpenShell CLI, `gh`, gitleaks,
pre-commit, or Python. The scaffold renders the runner image for the control
jobs instead when a branch or commit SHA `gitlab.fullsend_ref` builds the
CLI from source, which needs Go, and when every control runner tag is also
an agent runner tag, because the sandbox runners' executor reads the
OpenShell version from every job image.

It shares the runner image's tags. Each platform build job builds it from
the runner image that job just built, and the `publish` job tags both
images' indexes together.
It must exist for a release before any scaffold that references it runs, so
it ships from the same workflow as the runner image.
GitLab runners pull it anonymously, so the package must be public. GHCR
creates a new package as private on its first push, so a `fullsend-ai` org
owner must make it public before the first release that references it
(release post-flight step B4 checks this).
To check a published image, run
`scripts/verify-published-images.sh --revision <sha> <image-ref>...`. It
pulls each reference anonymously for `linux/amd64` and `linux/arm64`, as
GitLab runners do, and fails if the image is missing or private, lacks an
architecture, or was not built from `<sha>`.
`images/control/smoke-test.sh <image> [version]` checks a built image: the
binary's shared libraries, the CLI version, the tools the control job
scripts call, that `install-fullsend-cli.sh` keeps the image's CLI instead
of downloading one, that none of the runner image's other tools are present,
and an uncompressed size budget.

## Tags and versioning

The CI workflow (`.github/workflows/sandbox-images.yml`) produces the
following tags depending on the trigger event:

| Tag | When produced | Purpose |
|-----|---------------|---------|
| `latest` | Push to `main` branch | Production tag. Harness configs and downstream consumers reference this. |
| `dev` | Any non-PR event (push to `main`, tag push, `workflow_dispatch`) | Pre-release tag for CI and local testing. PR builds use this as the base image fallback when no digest is available. |
| `<version>` (e.g. `1.2.3`) | Tag push matching `v*` | Immutable release tag extracted from the git tag via semver. |
| `<major>.<minor>` (e.g. `1.2`) | Tag push matching `v*` | Floating minor-version tag for consumers that want automatic patch updates. |
| `<commit-sha>` (e.g. `a1b2c3d`) | Every non-PR build | Immutable per-commit reference for debugging and rollback. |

On **pull requests**, images are built but **not pushed** — this validates
the Containerfile without publishing unreleased images.

### Tag lifecycle

`:latest` is added whenever the ref is the default branch (`main`),
regardless of trigger event.

```
  workflow_dispatch ──────► :dev  :sha  (+:latest if ref=main)
  push to main ───────────► :dev  :sha  :latest
  tag push (v*) ──────────► :dev  :sha  :X.Y.Z  :X.Y
  pull_request ───────────► (build only, no push)
  merge_group ────────────► base candidate :merge-queue-<run>-<attempt> only
```

## How images are built

Each image is built per platform on a native runner (`ubuntu-24.04` for
`linux/amd64`, `ubuntu-24.04-arm` for `linux/arm64`), then a merge job
publishes the multi-arch index. The jobs run in this order:

1. **`build-base`** builds `fullsend-sandbox` from `images/sandbox/Containerfile`,
   one leg per platform. On push/dispatch and merge-queue runs, each leg pushes
   its image by digest.

2. **`merge-base`** waits for both legs, publishes the multi-arch index under
   the release tags with `docker buildx imagetools create`, and outputs the
   index's immutable digest (`@sha256:...`) for the next job. It refuses to
   publish unless both platform digests are present.
   Merge-queue runs use a run-scoped `merge-queue-<run>-<attempt>` candidate tag
   instead of the normal release tags.

3. **`build-code`** builds `fullsend-code` from `images/code/Containerfile`,
   one leg per platform, passing the base image reference as
   `--build-arg BASE_IMAGE=<ref>`. On push/dispatch and merge-queue runs it uses
   the digest from `merge-base`. On PRs (where nothing was pushed), it falls back to the
   `:dev` tag on the registry. Each leg smoke-tests its own image.

4. **`merge-code`** publishes the `fullsend-code` index once both legs pass,
   except on PR and merge-queue runs. Merge-queue code builds and smoke tests
   consume the candidate base digest without publishing normal image tags.

`runner-image.yml` builds the runner and control images in one
`build-runner` job per platform. Each platform job smoke-tests the runner
image, builds the control image from it, smoke-tests the control image,
and pushes both images by digest. One `publish` job checks all four digests,
tags both indexes, and then pulls the release version and commit SHA tags
anonymously with `scripts/verify-published-images.sh`. A failed build leg
therefore tags neither image, and a missing or private package fails
the run. If the `publish` job itself fails, re-run it: the digests are kept
for 7 days and re-tagging is idempotent. Pull requests build and smoke-test
both images but push nothing.

No QEMU is involved, and nothing is pulled from Docker Hub:
[Docker Buildx](https://github.com/docker/setup-buildx-action) uses the
`docker-container` driver with a pinned BuildKit image from `mirror.gcr.io`
(the `docker` driver cannot push by digest), and the GitHub Actions cache
(`type=gha`, one scope per platform).

### PR build and the `:dev` fallback

PR builds do not push, so `merge-base` has no registry digest to output.
The `build-code` job needs a base image reference to build against.  It
falls back to `fullsend-sandbox:dev` — a multi-arch image that is always
kept current by non-PR builds.

This avoids a chicken-and-egg problem: if the fallback pointed to `:latest`
(which may be amd64-only before the multi-arch work lands), the arm64 build
leg would fail with `no match for platform in manifest`.

### Bootstrapping `:dev` for the first time

When adding multi-arch support to a repo that previously published
amd64-only images, the `:dev` tag does not yet exist on the registry.
Bootstrap it by triggering a manual `workflow_dispatch` run from the
feature branch:

```bash
gh workflow run sandbox-images.yml \
  --repo fullsend-ai/fullsend \
  --ref <feature-branch>
```

This builds and pushes `:dev` (and `:sha`) without touching `:latest`.
Subsequent PR builds on the feature branch can then resolve the `:dev`
base image for both platforms.

## Layer order

Each `RUN`/`COPY` step is one image layer. Changing a step rebuilds that
layer and every layer after it, and consumers then download each rebuilt
layer again, even when its files did not change. To keep that cost low,
the Containerfiles order their steps from least to most frequently
changed. Among steps that change about as often, the larger one goes first.
Each tool installs in its own step, so a bump of one tool does not rebuild
the tools before it.

| Image | Order (first to last) |
|-------|-----------------------|
| `fullsend-runner` | ProtectAI model, dnf base packages, gcloud, gh, gitleaks, Go, pip tools, ONNX Runtime, OpenShell CLI, `fullsend` binary |
| `fullsend-sandbox` | apt base packages, pip tools, gitleaks, acli, ripgrep + fd, tirith, Codex, OpenCode + SDK, pi, pi extensions, Claude Code |
| `fullsend-code` | CA bundle and git config, Go, lychee, gitsign, golangci-lint, uv, pinact, ruff + mypy, scan-secrets, gopls, pre-commit cache, ty |

The order follows how often each pin has been bumped (Claude Code and
OpenShell most often). When you add a step, put it after the steps that
change less often than it does.

The runner's ProtectAI model is one ~740 MB file, the largest layer, and
cannot be split across layers. Its pin rarely moves, so it is the first step
of the runtime stage, before the dnf packages: no tool bump rebuilds it. It
uses only the base image's own `curl`, `mkdir` and `sha256sum`, so
it does not depend on the dnf step.

Order cannot help with two cases. A base image digest bump rebuilds every
layer in that image. Any rebuild of `fullsend-sandbox` also rebuilds every
layer of `fullsend-code`, which is built `FROM` it.

## Layer compression

The images are published with zstd layers. gzip decompresses on one
thread, so pulling the gzip-layered runner image was limited by CPU rather
than bandwidth (#10215). The pushing image exporters in
`.github/workflows/runner-image.yml` and
`.github/workflows/sandbox-images.yml` set
`compression=zstd,force-compression=true,oci-mediatypes=true`.
`force-compression=true` makes BuildKit recompress layers it restores from
the gha cache, which are stored gzip, and zstd layers need OCI media types.

Because the images ship zstd layers (`application/vnd.oci.image.layer.v1.tar+zstd`),
every consumer that pulls them must support that media type. A runtime that
does not will fail the pull. Minimum versions:

| Consumer | zstd layers |
|----------|-------------|
| Podman, Buildah, Skopeo, CRI-O (containers/image + containers/storage) | Podman 4.0 or newer |
| Docker Engine | 23.0 or newer |
| containerd (for example Kubernetes nodes) | 1.5 or newer |

The fullsend consumers already meet these minimums. GitLab runner VMs from
[`hack/gitlab-runner-vm/`](../hack/gitlab-runner-vm/) run Fedora 43
(Podman 5.x), and GitHub-hosted `ubuntu-24.04` runners ship Podman 4.9 and
Docker Engine newer than 23.0. The control image is pulled by the GitLab
instance's general-purpose shared runners, which run the control jobs, so
their Docker Engine or containerd must meet the same minimums.

`zstd:chunked` layers are valid zstd streams with an extra file index.
Every runtime above can pull them, but it downloads each layer whole.
Fetching only the files that changed (a partial pull) needs Podman with
`enable_partial_images = "true"` under `[storage.options.pull_options]` in
`storage.conf`. BuildKit cannot write `zstd:chunked`, so it needs an
extra post-build step (for example `skopeo copy --dest-compress-format
zstd:chunked` or `podman push --compression-format zstd:chunked`).

## Supply chain security

Every binary downloaded during the build is **version-pinned** and
**SHA256-verified** per architecture:

| Tool | Pinning | Verification |
|------|---------|-------------|
| OpenShell base image | Manifest list digest (`@sha256:...`) | Immutable OCI content hash |
| ONNX Runtime (runner) | `ORT_VERSION` + `ORT_SHA256` of the `Microsoft.ML.OnnxRuntime` NuGet package (both arches in one `.nupkg`) | `sha256sum -c` |
| ProtectAI DeBERTa model (runner) | `PROTECTAI_MODEL_REV` + per-file SHA256 | `sha256sum -c` |
| libtokenizers (runner) | `TOKENIZERS_VERSION` + `TOKENIZERS_SHA256_{AMD64,ARM64}` | `sha256sum -c` |
| Gitleaks | `GITLEAKS_VERSION` + `GITLEAKS_SHA256_{AMD64,ARM64}` | `sha256sum -c` |
| ripgrep | `RIPGREP_VERSION` + `RIPGREP_SHA256_{AMD64,ARM64}` | `sha256sum -c` + version assertion |
| fd | `FD_VERSION` + `FD_SHA256_{AMD64,ARM64}` | `sha256sum -c` + version assertion |
| Tirith | `TIRITH_VERSION` + `TIRITH_SHA256_{AMD64,ARM64}` | `sha256sum -c` |
| Go toolchain | `GO_VERSION` + `GO_SHA256_{AMD64,ARM64}` | `sha256sum -c` |
| Claude Code | `CLAUDE_CODE_VERSION` ARG + npm version pin | npm registry integrity check |
| pi (opt-in runtime, #6464) | `PI_VERSION` ARG + npm version pin (`--ignore-scripts`; package ships `npm-shrinkwrap.json`) | npm registry integrity check |
| Codex (opt-in runtime, #6920) | `CODEX_VERSION` ARG + npm version pin; replaces the `@openai/codex` the OpenShell base image installs under the same npm prefix | npm registry integrity check + `codex --version` assertion against the pin |
| OpenCode and plugin SDK | `OPENCODE_VERSION` + `OPENCODE_SHA256_{AMD64,ARM64}`; SDK manifest and lockfile in `sandbox/opencode-sdk/` | Binary SHA256 + version assertion; SDK pin assertion and `npm ci --ignore-scripts` with locked dependency integrity hashes |
| pi-anthropic-vertex extension (#6464; fullsend-owned since #7019) | `PI_ANTHROPIC_VERTEX_VERSION` (git tag) + `PI_ANTHROPIC_VERTEX_SHA256` of the tag tarball; deps via `npm ci --omit=dev --omit=peer --ignore-scripts` from the vendored lockfile (25 packages: `google-auth-library` and its tree). The lockfile is not Renovate-managed here — run `npm audit --omit=dev --omit=peer` in the extension dir when reviewing a bump | `sha256sum -c` + npm registry integrity check |
| acli | `ACLI_VERSION` + `ACLI_SHA256_{AMD64,ARM64}` | `sha256sum -c` |
| pre-commit, gitlint, pyyaml | pip version pins | pip integrity check |
| UBI 10 base + go-toolset builder (runner), UBI 10 minimal base (control) | Manifest list digest (`@sha256:...`) | Immutable OCI content hash (anonymous pull, no subscription) |
| OpenShell CLI (runner) | `.github/scripts/openshell-version.sh` | `sha256sum -c` against release checksums file (integrity only — the checksums file is downloaded from the same release; baked-SHA verification possible in future if added to `openshell-version.sh`) |
| gh CLI (runner) | `GH_VERSION` + `GH_SHA256_{AMD64,ARM64}` | `sha256sum -c` |
| gcloud CLI (runner) | `GCLOUD_VERSION` + `GCLOUD_SHA256_{AMD64,ARM64}` | `sha256sum -c` |

GitHub Actions are pinned to full commit SHAs (not floating tags).

### Updating pinned versions

Each tool section in the Containerfile has an update comment with the
source URL for checksums.  When bumping a version:

1. Download the new release checksums from the URL in the comment.
2. Update both `*_SHA256_AMD64` and `*_SHA256_ARM64` ARGs (ONNX Runtime has a single `ORT_SHA256`: one NuGet package covers both arches).
3. The base image digest can be updated by running
   `podman manifest inspect <image>:<tag>` and extracting the index digest.

For OpenCode, change `OPENCODE_VERSION` in `images/sandbox/Containerfile`, then
run the coupled updater from the repository root:

```bash
bash scripts/renovate/update-opencode-checksums.sh
```

The updater refreshes the binary checksums, SDK manifest and lockfile, and
`openCodeHookRuntimeVersion` together. Review the changes before rebuilding.
The image build rejects mismatched SDK and binary pins; bootstrap also requires
the binary version to match the adapter. See the
[runtime upgrade guidance](../docs/contributing/runtime-implementation.md#pinned-runtime-binaries-in-the-sandbox-image)
for the checks to run before merging an upgrade.

OpenShell is partially automated: `OPENSHELL_VERSION` is tracked by a
Renovate customManager, and `OPENSHELL_SHA` (the commit SHA used by
`.github/scripts/install-openshell.sh` to pin the upstream installer on CI
host runners) is refreshed automatically by
`scripts/renovate/update-openshell-sha.sh` via `postUpgradeTasks` after each
version bump. The runner Containerfile's OpenShell install is independent —
it downloads the release tarball by version and verifies it with
`sha256sum -c` against the release checksums file (see the table above).
See `.github/scripts/openshell-version.sh` for the version/SHA source of
truth.

The Go toolchain is automated the same way: Renovate bumps `GO_VERSION` in
`images/code/Containerfile` and `images/runner/Containerfile`, and
`scripts/renovate/update-go-checksums.sh` (run via `postUpgradeTasks`)
refreshes `GO_SHA256_{AMD64,ARM64}` in both files from
<https://go.dev/dl/?mode=json&include=all>.

Most other checksum-pinned downloads are automated the same way (#9121).
A Renovate customManager bumps `<NAME>_VERSION`, and a matching
`scripts/renovate/update-*-checksum(s).sh` script (run via
`postUpgradeTasks`) downloads the new artifact for each arch. The script
computes its SHA256, checks it against the checksum the upstream publishes,
and only then rewrites the `<NAME>_SHA256*` ARGs. On a mismatch or a missing
asset it exits non-zero and leaves the Containerfile untouched. The scripts
share `scripts/renovate/lib-checksums.sh` and are tested by
`scripts/renovate/update-pin-checksums-test.sh`.

| Pin | Containerfile | Checked against |
|-----|---------------|-----------------|
| `PI_ANTHROPIC_VERTEX`, `PI_XAI_VERTEX`, `PI_INFERENCE_GATEWAY` | sandbox | SHA256 row in the GitHub release notes |
| `RIPGREP` | sandbox | release `.tar.gz.sha256` assets |
| `LYCHEE` | code | release `.tar.gz.sha256` assets |
| `GH`, `GITLEAKS` (sandbox + runner), `GITSIGN` | runner, sandbox, code | release checksums file |
| `FD`, `OPENCODE` | sandbox | sha256 digest GitHub records for each release asset (no upstream checksum file) |
| `ORT` | runner | SHA512 the NuGet catalog records for the `Microsoft.ML.OnnxRuntime` package (one `.nupkg` for both arches, so a single `ORT_SHA256`) |
| `GCLOUD` | runner | nothing — Google lists checksums only for the current release on its HTML install page, so the hash is computed from the HTTPS download |

These pins stay manual:

- `TOKENIZERS` (runner) must match the `github.com/daulet/tokenizers`
  version in `go.mod`. That module is indirect and moves with hugot, so an
  independent Renovate bump would split the two.
- `ACLI` (sandbox) is published only on `acli.atlassian.com`, which has no
  release index Renovate can query.
- `PROTECTAI_*` (runner) hashes pin model files at a fixed
  `PROTECTAI_MODEL_REV`.

## Local builds

Build for your native architecture:

```bash
podman build -t fullsend-sandbox:local \
  -f images/sandbox/Containerfile images/sandbox/

podman build -t fullsend-code:local \
  --build-arg BASE_IMAGE=fullsend-sandbox:local \
  -f images/code/Containerfile images/code/
```

The runner image builds from the repo root (it compiles the fullsend
binary from source):

```bash
podman build -t fullsend-runner:local \
  -f images/runner/Containerfile .
```

The control image copies its binary from a runner image, so build the
runner image first (or pass a published one), then check the result:

```bash
podman build -t fullsend-control:local \
  --build-arg RUNNER_IMAGE=fullsend-runner:local \
  -f images/control/Containerfile images/control/

images/control/smoke-test.sh fullsend-control:local
```

Build for a specific platform (requires QEMU registration):

```bash
podman build --platform linux/arm64 -t fullsend-sandbox:arm64 \
  -f images/sandbox/Containerfile images/sandbox/
```

## Extending the base image

Per-org images that need additional tools should extend `fullsend-sandbox`
or `fullsend-code`:

```dockerfile
FROM ghcr.io/fullsend-ai/fullsend-sandbox:latest
RUN apt-get update && apt-get install -y --no-install-recommends rustc && rm -rf /var/lib/apt/lists/*
```
