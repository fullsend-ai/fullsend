# GitLab Runner VM

Provisions GitLab Runner VMs on OpenShift Virtualization or GCE (Google
Compute Engine) with a Podman custom executor and OpenShell gateway for
fullsend agent jobs.

These runners, and runner hubs built from them, are for **agent jobs
only**. Route agent jobs here with `gitlab.agent_runner_tags`. Do not
put `RUNNER_TAG` (default `fullsend-gitlab-runner`) in
`gitlab.control_runner_tags`. Control jobs (the poll jobs and the webhook
dispatcher) only call APIs, but the executor's prepare stage runs the full
sandbox setup for every job it receives: Podman storage prune, secret store
probe, runner image pull, and a per-job OpenShell gateway with image
provenance checks, which can need unauthenticated GitHub API lookups (cached
after the first successful check; see "When version resolution fails" below).
Control jobs on these runners therefore run slower, can fail, and hold job
slots that agent jobs from other projects wait for. Send control jobs to a
general-purpose shared runner or a separate lightweight control fleet. See
[Runner Configuration](../../docs/guides/getting-started/configuring-gitlab.md#runner-configuration).

## Architecture

Each runner VM runs:
- **gitlab-runner** (custom executor) — receives CI jobs from GitLab.
  The runner is a systemd *system* service running as the VM user, so it
  does not go through `pam_systemd` and does not inherit a login session.
  `setup.sh` enables lingering for that user and writes `XDG_RUNTIME_DIR`
  / `DBUS_SESSION_BUS_ADDRESS` into the gitlab-runner drop-in with the
  runner user's numeric UID (resolved at setup time — systemd `%U` on a
  system-scope unit expands to 0, not `User=`). `systemctl --user`
  (OpenShell gateway start/stop) can then reach the user bus.
  `executor/gateway.sh` also pins those variables itself, so a job still
  works if the unit environment is missing (#7453, #7696).
- **Podman** (rootless) — creates per-job containers. A user systemd
  timer (`fullsend-podman-prune.timer`) plus a prepare/cleanup hook
  reclaim unused images and stopped leftovers so the ~30 GiB root disk
  cannot fill with superseded job layers (#7663). In-flight `runner-*` /
  `openshell-*` containers are never stopped; the warm-cache runner and
  supervisor images listed in `~/.config/fullsend-gitlab-runner/keep-images`
  are never removed, and recently used runner and sandbox images are kept
  for the next job unless the disk is low (see [Disk / image prune](#disk--image-prune)).
- **OpenShell gateway** — started per job in `prepare.sh`, torn down in
  `cleanup.sh`. The VM does **not** keep a long-lived `systemd --user`
  gateway: that accumulated a stale profile registry, a baked-in OpenShell
  version, and leaked sandboxes (#7218). Each job recreates the gateway
  with an empty registry, matching GitHub Actions (fresh, version-matched
  install, throw the runner away). The ~6 GB image cache stays warm; only
  the CLI (~39 MB) and a version-skewed supervisor (~30 MB) are fetched
  when the job's pin differs from the host.

Job containers use `--network=host` to reach the gateway. An OCI
`createRuntime` hook injects the host CA trust bundle into every container
(Debian and RHEL-family layouts) so the OpenShell supervisor and sandboxed
processes can verify internal TLS endpoints. That hook is the **sandbox-host**
half of private-CA support; GitLab job containers separately consume
`CI_SERVER_TLS_CA_FILE` (see [Private CA (self-hosted GitLab)](../../docs/guides/getting-started/operations.md#private-ca-self-hosted-gitlab)).
The Kubernetes executor does not run this hook — do not treat a job-local
`CI_SERVER_TLS_CA_FILE` path as available on a remote sandbox host.
Gateway mTLS credentials are mounted read-only from the runner user's
OpenShell config. `prepare.sh` reaps leftover `openshell-*` / `openshell.managed`
containers from an abruptly-killed prior job before starting the new gateway.
It skips that reap when the prior job's `cleanup.sh` completed its teardown and
left the marker `~/.local/state/fullsend-gitlab-runner/openshell-gateway-clean`;
the marker is removed before any gateway starts.

This is a deployment variant of the container isolation model described in
ADR-0036. It uses a Podman custom executor instead of Docker/Kubernetes
executors but maintains equivalent container-level isolation for agent jobs.

See also:
- [ADR 0036: Agent Execution Sandbox](../../docs/ADRs/0036-agent-execution-sandbox.md)

## Quick start — OpenShift Virtualization

> **Requires:** `oc`, `virtctl` (client >= 1.5 — ships with OpenShift Virtualization >= 4.19),
> `python3`, and a local `ssh` binary (virtctl wraps it via ProxyCommand).

```bash
# 1. Create and provision a VM — group-scoped runner (recommended):
GL_TOKEN=glpat-xxx GROUP_ID=12345 \
  GITLAB_URL=https://gitlab.example.com \
  NAMESPACE=my-namespace \
  RUNNER_IMAGE=ghcr.io/org/runner:v1.2.3 \
  ./create-openshift-vm.sh

# Or project-scoped runner (for single-project deployments):
GL_TOKEN=glpat-xxx PROJECT_ID=12345 \
  GITLAB_URL=https://gitlab.example.com \
  NAMESPACE=my-namespace \
  RUNNER_IMAGE=ghcr.io/org/runner:v1.2.3 \
  ./create-openshift-vm.sh

# Or join an existing runner pool (runner-hub — multiple VMs, one registration):
RUNNER_TOKEN=glrt-xxx \
  GITLAB_URL=https://gitlab.example.com \
  NAMESPACE=my-namespace \
  RUNNER_IMAGE=ghcr.io/org/runner:v1.2.3 \
  ./create-openshift-vm.sh 05

# 2. Delete a VM (individual runner — drains, deregisters, deletes):
GL_TOKEN=glpat-xxx \
  GITLAB_URL=https://gitlab.example.com \
  NAMESPACE=my-namespace \
  ./delete-openshift-vm.sh fullsend-gitlab-runner-01

# Or delete a fleet VM (no GL_TOKEN — drains and deletes, does not deregister):
RUNNER_TOKEN=glrt-xxx NAMESPACE=my-namespace \
  ./delete-openshift-vm.sh fullsend-gitlab-runner-05

# Or skip the drain step and delete immediately:
GL_TOKEN=glpat-xxx \
  GITLAB_URL=https://gitlab.example.com \
  NAMESPACE=my-namespace \
  ./delete-openshift-vm.sh --no-drain fullsend-gitlab-runner-01

# 3. List VMs:
NAMESPACE=my-namespace ./delete-openshift-vm.sh --list

# 4. Finish a VM whose provisioning failed (same environment as the create):
RUNNER_TOKEN=glrt-xxx \
  GITLAB_URL=https://gitlab.example.com \
  NAMESPACE=my-namespace \
  RUNNER_IMAGE=ghcr.io/org/runner:v1.2.3 \
  ./create-openshift-vm.sh --resume 05
```

### Recovering from a failed provisioning run

The VM's cloud-init `bootcmd` makes the Fedora repos usable before cloud-init
installs packages: it switches `metalink=` to `baseurl=`, replaces the
`download.example` placeholder that recent Fedora cloud images ship, rewrites
the `dl.fedoraproject.org` base URLs from HTTP to HTTPS (some clusters block
HTTP egress), and disables the metalink-only OpenH264 repo. `setup.sh` applies
the same repair, including to repos already switched to an HTTP `baseurl=`. If
the base packages are still
missing after cloud-init, `create-openshift-vm.sh` sends the current `vm.yaml`
repair commands to the VM (so a VM created from an older template is fixed too)
and re-runs the package module once before running `setup.sh`, which then
verifies the service and that the runner is registered with `GITLAB_URL` (and
nowhere else). A reused runner config for a different GitLab, or with more
than one runner, is rejected and leaves `gitlab-runner` stopped.

If a run still fails after the VM exists, fix the cause and re-run with
`--resume NUMBER` and the same environment. It never creates a second VM, and
never creates a duplicate registration:

- `RUNNER_TOKEN` (shared pool): no registration is created; `setup.sh` is
  re-run with the pool token.
- `GL_TOKEN`: the runner registered for `NAMESPACE/vm-name` is reused if the VM
  holds its config (the config's runner ID must be that runner's, the VM's
  token must verify as that runner using the system ID in
  `/etc/gitlab-runner/.runner_system_id`, and GitLab must still report the
  requested scope, `RUNNER_ACCESS_LEVEL` and `RUNNER_TAG` for it, with
  `run_untagged` false and, for a project runner, locked to only the requested
  project — otherwise `--resume` refuses and stops a running `gitlab-runner`,
  as it also does when it cannot read the VM's runner config or look up the
  registration).
  The runner is found by its `NAMESPACE/vm-name` description, not by tag, so
  edited tags never cause a duplicate. If none is registered (a failed run
  deregisters the runner it created), a new one is registered and any stale
  config on the VM is replaced — but only when GitLab confirms the config's
  runner ID is gone. If several are registered, or one is registered but the VM never
  received its token, `--resume` refuses — delete the VM with
  `./delete-openshift-vm.sh` (which deregisters it) and create it again.

`--resume` is safe to repeat. Recreating the VM (delete, then create) remains
the compliance path for a VM that was configured and served jobs.

### VM CPU and memory

The VM must get its CPU explicitly. `cores` only sets how many vCPUs the
guest sees. The host CPU time it gets comes from the `virt-launcher` pod's
`compute` container. If `vm.yaml` set no CPU requests or limits, a namespace
LimitRange default would apply instead (for example `limits.cpu: 1`). A
4-vCPU guest would then get one core of host time and spend most of its CPU
time in steal, so image pulls, sandbox creation and agent work would run
several times slower than the VM size suggests.

`create-openshift-vm.sh` therefore always sets CPU requests and limits on the
VM, from `VM_CPU_CORES` (default 4), `VM_CPU_REQUEST` (default: half of `VM_CPU_CORES`, rounded up) and
`VM_CPU_LIMIT` (default: `VM_CPU_CORES`). It refuses a limit below the vCPU
count.

Guest memory comes from `VM_MEMORY_GIB` (default 14). 14 GiB is the tested
size. Do not lower it much: going below about 12 GiB risks swapping or OOM
kills during agent runs. A point-in-time snapshot on the hub showed guests
using only 1.1–4.2 GiB, but that understates the peak:

- Each OpenShell sandbox runs with a hard 4 GiB memory cap
  (`memory.max=4294967296`).
- The runner job container peaks around 2 GiB.
- The OS, Podman and the gateway need about 1 GiB.
- Extracting the 2.3 GB sandbox image needs page cache.

Several VMs used zram swap even at 14 GiB.

KubeVirt also adds overhead above the VM's memory limit on the `virt-launcher`
pod (a 15Gi VM limit became about 15.3 GiB). On a namespace whose LimitRange
caps pods at 16Gi, a `VM_MEMORY_GIB` of 15 or more is rejected.

A soft topology spread (`ScheduleAnyway`) prefers placing runner VMs on
different nodes. It still schedules them when there are fewer nodes than VMs.

Check what a running VM's pod actually got:

```bash
oc -n my-namespace get pod -l kubevirt.io=virt-launcher \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.nodeName}{"\t"}{.spec.containers[?(@.name=="compute")].resources.limits.cpu}{"\n"}{end}'
oc -n my-namespace adm top pod -l kubevirt.io=virt-launcher
```

A busy VM whose pod sits at exactly its CPU limit, with a limit below the
vCPU count, is throttled. Inside the guest, check the share of CPU time lost
to steal since boot (the 8th value on the `cpu` line of `/proc/stat`):

```bash
awk '/^cpu /{t=0; for (i=2; i<=9; i++) t+=$i; printf "steal: %.0f%%\n", 100*$9/t}' /proc/stat
```

These settings apply when a VM is created. `--resume` does not re-apply the
manifest, so an existing VM keeps its old resources until its
`spec.template.spec.domain.resources` is patched and the VM is restarted.

## Quick start — GCE (Google Compute Engine)

> **Requires:** `gcloud` CLI (authenticated), `python3`, `curl`.
> By default, VMs have no public IP — SSH access is tunneled via [IAP](https://cloud.google.com/iap/docs/using-tcp-forwarding)
> (Cloud IAP API must be enabled; operator needs `roles/iap.tunnelResourceAccessor`).
> The VPC subnet must have [Cloud NAT](https://cloud.google.com/nat/docs/overview)
> configured — without it, VMs created with `--no-address` cannot reach
> package mirrors or container registries and `dnf install` will fail.
> Set `GCP_USE_IAP=false` to create the VM with an external IP and SSH directly.
> VMs get a 30 GiB boot disk whose root filesystem is grown and verified
> during provisioning — see [GCE boot disk size and repair](#gce-boot-disk-size-and-repair).

```bash
# 1. Create and provision a VM — group-scoped runner (recommended):
GL_TOKEN=glpat-xxx GROUP_ID=12345 \
  GITLAB_URL=https://gitlab.example.com \
  GCP_PROJECT=my-gcp-project \
  RUNNER_IMAGE=ghcr.io/org/runner:v1.2.3 \
  ./create-gcp-vm.sh

# Or project-scoped runner (for single-project deployments):
GL_TOKEN=glpat-xxx PROJECT_ID=12345 \
  GITLAB_URL=https://gitlab.example.com \
  GCP_PROJECT=my-gcp-project \
  RUNNER_IMAGE=ghcr.io/org/runner:v1.2.3 \
  ./create-gcp-vm.sh

# Or join an existing runner pool (runner-hub — multiple VMs, one registration):
RUNNER_TOKEN=glrt-xxx \
  GITLAB_URL=https://gitlab.example.com \
  GCP_PROJECT=my-gcp-project \
  RUNNER_IMAGE=ghcr.io/org/runner:v1.2.3 \
  ./create-gcp-vm.sh 05

# 2. Delete a VM (individual runner — drains, deregisters, deletes):
GL_TOKEN=glpat-xxx \
  GITLAB_URL=https://gitlab.example.com \
  GCP_PROJECT=my-gcp-project \
  ./delete-gcp-vm.sh fullsend-gitlab-runner-01

# Or delete a fleet VM (no GL_TOKEN — drains and deletes, does not deregister):
RUNNER_TOKEN=glrt-xxx GCP_PROJECT=my-gcp-project \
  ./delete-gcp-vm.sh fullsend-gitlab-runner-05

# Or skip the drain step and delete immediately:
GL_TOKEN=glpat-xxx \
  GITLAB_URL=https://gitlab.example.com \
  GCP_PROJECT=my-gcp-project \
  ./delete-gcp-vm.sh --no-drain fullsend-gitlab-runner-01

# 3. List VMs:
GCP_PROJECT=my-gcp-project ./delete-gcp-vm.sh --list

# 4. Finish or repair an existing VM (same environment as the create):
RUNNER_TOKEN=glrt-xxx \
  GITLAB_URL=https://gitlab.example.com \
  GCP_PROJECT=my-gcp-project \
  RUNNER_IMAGE=ghcr.io/org/runner:v1.2.3 \
  ./create-gcp-vm.sh --resume 05
```

### Resuming or repairing a GCE runner

`create-gcp-vm.sh --resume NUMBER` re-runs provisioning on the existing VM
`fullsend-gitlab-runner-NUMBER` in `GCP_PROJECT` / `GCP_ZONE`. It finishes a
VM whose create failed part-way, or brings a working runner up to the
current provisioning. It reuses the steps and files of a fresh create:
package install, root filesystem growth, staging `hack/gitlab-runner-vm/`,
and `setup.sh`, followed by its verification.

**Inputs.** Pass the same environment as the create: `GITLAB_URL`,
`RUNNER_IMAGE`, `GCP_PROJECT`, `GCP_ZONE`, and either `RUNNER_TOKEN` or
`GL_TOKEN` with `PROJECT_ID` / `GROUP_ID`. `RUNNER_USER` is optional (see
below). `--resume` never creates or starts a VM: it refuses if the VM does
not exist or is not running.

**Service user.** `gcloud compute ssh` logs in as a per-operator account,
so the login user is not necessarily the account the runner runs as. The
script works out the existing service user from the gitlab-runner systemd
drop-in (`User=`) and the owner of `/etc/gitlab-runner`, then stages files
and runs `setup.sh` as that user. It uses `sudo -u` with that user's
`HOME`, `XDG_RUNTIME_DIR`, and user D-Bus, after enabling lingering. This
keeps rootless Podman storage, the executor paths and the workspace with
the same account. On a VM that was never configured, the service user is
`RUNNER_USER` if set, otherwise the login user. The script refuses if:

- `RUNNER_USER` names a different account from the existing service user,
  because it does not move a runner between accounts;
- the drop-in and `/etc/gitlab-runner` disagree about the service user;
- the service user is `root`;
- the service user has no passwordless `sudo`, which `setup.sh` needs.

**Disk.** If the boot disk is smaller than 30 GiB, it is resized to 30 GiB
online. A larger disk is never shrunk. Either way, `grow-root-fs.sh` then
grows the root filesystem to fill the disk and verifies it.

**Job interruption.** `setup.sh` stops gitlab-runner while it reconfigures
and restarts it at the end. A job running on the VM at that moment is
interrupted. Resume when the runner is idle, or pause it in GitLab and
wait for running jobs to finish first.

**Rerun semantics.** `--resume` is idempotent and safe to repeat. On a
healthy runner it changes nothing beyond restarting the service: setup
leaves an already-correct config untouched and the runner keeps its
registration, images and workspace data.

- With `RUNNER_TOKEN`, the shared token is re-applied. Nothing is
  registered or deregistered, so a shared fleet runner is never removed.
- With `GL_TOKEN`, the existing registration for this VM (described as
  `<GCP_PROJECT>/<vm-name>`) is reused when the VM's config already holds
  its token. A new runner is registered only if none exists for the VM. If
  that run fails, only the runner it just registered is deregistered. A
  stale config is replaced only when GitLab confirms its runner ID is gone;
  the old file is kept on the VM as
  `/etc/gitlab-runner/config.toml.stale-<timestamp>` (root-only) so settings
  you added by hand can be recovered.

`--resume` refuses rather than guessing when it finds:

- a config registered with a different GitLab instance;
- several runners registered for the VM;
- a config whose runner ID does not match this VM's registration;
- a config with a `[[runners]]` entry that has no positive integer `id`.

A runner token is verified from the VM over HTTPS before setup runs, so a
stale CA trust on the VM (for example after a GitLab CA rotation) also makes
`--resume` refuse; refresh the VM's CA certificates manually or recreate the
VM.

A runner that is registered in GitLab but whose token never reached the VM
cannot be recovered, because GitLab does not show the token again. For
that, and for any refusal, drain and delete the VM with
`./delete-gcp-vm.sh` (which deregisters an individual runner) and create it
again.

**Differences from OpenShift `--resume`.**

- The GCE script resizes an undersized boot disk and grows the root
  filesystem.
- It detects the service user instead of using a fixed `VM_USER`.
- It connects with `gcloud compute ssh` (through IAP unless
  `GCP_USE_IAP=false`) and installs packages with `dnf`, where OpenShift
  waits for and repairs cloud-init.
- It checks the GCE instance status first and refuses a VM that is not
  running (start it with `gcloud compute instances start`).

Recreating the VM (delete, then create) remains the compliance path for a
VM that was configured and served jobs.

## Upgrading an existing fleet

Runner VMs are provisioned once, so a VM keeps the provisioning of the
fullsend commit it was created from until it is recreated or `setup.sh` is
re-run on it (#10211). Re-running `setup.sh` converges an existing VM onto
the checked-out ref and keeps its registration:

- the executor scripts under `~/gitlab-runner-executor/`, plus a
  `fullsend-version` marker holding the fullsend commit they came from;
- the managed `config.toml` keys: the custom executor paths and the
  `[runners.custom]` timeouts `prepare_exec_timeout = 1200` and
  `cleanup_exec_timeout = 120`. These are minimums: a missing timeout is
  added and an integer below the managed value is raised, but a larger
  integer an administrator set on purpose is kept. The prepare timeout
  leaves room for the job image pull bound in `prepare.sh` plus the gateway
  work around it; a shorter stage timeout would have GitLab Runner kill
  `prepare.sh` first. VMs provisioned before the timeouts existed otherwise
  use gitlab-runner's 1 h default (see
  [Repairing stale executor paths](#repairing-stale-executor-paths));
- `os-update.sh`, its systemd units and the gitlab-runner hold drop-in
  (including the `ExecCondition=` drain fix from #9690);
- a `shutdown_timeout` left raised by an os-update drain that never finished.
  `setup.sh` restores the value `os-update.sh` saved before the drain, or
  removes the key if none was set. A `shutdown_timeout` with no saved
  original is yours and is left alone. With a saved original and no hold
  file (a stale drain), the saved original replaces whatever value is there
  now, so check `shutdown_timeout` in `/etc/gitlab-runner/config.toml` after
  the upgrade before removing anything. While the os-update hold file
  exists, or an `os-update.sh` run holds `/run/fullsend-os-update.lock`
  (including its wait for a busy runner before a drain), `setup.sh` leaves
  the value to `os-update.sh` and warns. Release
  the runner first (see
  [Daily Fedora package updates](#daily-fedora-package-updates)), then
  re-run;
- the SELinux labels on `~/builds` and `~/cache`, set once instead of `:z`
  per job (see [SELinux labels on the builds and cache
  trees](#selinux-labels-on-the-builds-and-cache-trees)).

Upgrade one VM at a time so the rest of the fleet keeps taking jobs:

1. **Pick the ref.** In your fullsend checkout, check out the commit or
   release tag to deploy (`git checkout <ref>`). Do not deploy from a
   checkout with local changes under `hack/gitlab-runner-vm/` unless you
   mean to. The recorded version then ends in `-dirty`.
2. **Drain.** `setup.sh` stops gitlab-runner while it reconfigures, which
   interrupts a running job. An empty `podman ps` listing does not show the
   VM is idle: a job in its prepare stage (image pull) has no `runner-*`
   container yet, and an idle runner can accept a job before `setup.sh`
   stops it. Drain this VM gracefully instead, so it stops taking jobs and
   finishes the ones it has. A runner with its own registration can also be
   paused in GitLab; for a pool that shares one registration
   (`RUNNER_TOKEN`), pausing in GitLab pauses every VM, so only drain on the
   VM. On the VM:

   1. Keep systemd from restarting the runner, then ask it to quit
      gracefully. This stops it taking new jobs and lets running jobs finish.
      The unit is installed as `/etc/systemd/system/gitlab-runner.service`,
      which takes precedence over `/run/systemd/system`, so
      `systemctl mask --runtime` would not hold. Use a runtime drop-in
      instead (drop-ins in `/run` are merged with the unit and are removed
      on reboot):

      ```bash
      sudo mkdir -p /run/systemd/system/gitlab-runner.service.d
      printf '[Service]\nRestart=no\n' | sudo tee /run/systemd/system/gitlab-runner.service.d/zz-drain.conf
      sudo systemctl daemon-reload
      sudo systemctl kill --kill-whom=main -s QUIT gitlab-runner
      ```

      `SIGQUIT` makes gitlab-runner stop taking jobs and wait for running
      jobs to finish with no time limit. `shutdown_timeout` only bounds a
      forced shutdown (`SIGTERM`/`SIGINT`, or a second signal), so do not
      send another signal while it drains.

   2. Wait until the service is down and no executor work is left. Both
      must hold, checked again after a minute:

      ```bash
      systemctl is-active gitlab-runner   # inactive or failed, not active/deactivating
      # as the runner user (systemctl show -p User gitlab-runner):
      podman ps --format '{{.Names}}'     # no runner-* or openshell-* container
      ```

      If the wait is longer than you accept, stop and do not continue to
      step 3: remove the drop-in as in the next step and retry later. A
      runner that is still draining then restarts once its jobs finish.
   3. Keep the drop-in in place until the checks above hold, then remove it
      so `setup.sh` can start the runner again:

      ```bash
      sudo rm /run/systemd/system/gitlab-runner.service.d/zz-drain.conf
      sudo systemctl daemon-reload
      ```

3. **Re-run setup from that ref.** Run
   `./create-gcp-vm.sh --resume NUMBER` or
   `./create-openshift-vm.sh --resume NUMBER` with the same environment as
   the create (see [Resuming or repairing a GCE runner](#resuming-or-repairing-a-gce-runner)).
   It copies the checked-out files onto the VM and runs `setup.sh`. It also
   passes the checkout's commit as `FULLSEND_COMMIT`. To run `setup.sh` by
   hand instead, copy the same files onto the VM and run it as the runner
   service user with the provision-time `GITLAB_URL` / `RUNNER_IMAGE` and
   `FULLSEND_COMMIT=<commit>`. Without `FULLSEND_COMMIT`, outside a git
   checkout, the version is recorded as `unknown`.
4. **Verify.** The resume exits non-zero if `setup.sh`'s own checks fail.
   Then confirm on the VM:

   ```bash
   cat ~/gitlab-runner-executor/fullsend-version   # the deployed commit
   grep -E '_exec_timeout|shutdown_timeout' /etc/gitlab-runner/config.toml
   systemctl cat gitlab-runner | grep ExecCondition
   ```

   Unpause the runner in GitLab if you paused it.

Every job's log then starts its prepare stage with
`fullsend executor version: <commit>` (`unknown` when the marker is missing
or not a commit id), so a VM that missed an upgrade shows up in job logs.

## OpenShell version per job

The host's OpenShell CLI, gateway, and supervisor image must match the
OpenShell CLI in the job's runner image. One VM can serve runner images from
Fullsend releases built on different OpenShell pins, in any order, without
re-provisioning between jobs.

**Supported images.** Official Fullsend runner images
(`ghcr.io/fullsend-ai/fullsend-runner`), referenced by release tag
(`X.Y.Z`), by digest, or by a moving tag (`dev`, `latest`, `X.Y`, a short
commit SHA), including a registry mirror that holds identical content. The
image's digest must be held by Fullsend's runner image repository (step 3
below), so an official image keeps working after its tags move. A
custom or rebuilt image is not supported, even if it copies an official
image's labels and `openshell --version` output: those are written by
whoever built the image, so the executor only accepts an image whose digest
Fullsend itself published (step 3 below). The VM keeps no list of supported
releases, so a newly published release needs no VM update.

**Which image a project runs.** The Fullsend GitLab scaffold renders the
runner image tag from the project's `gitlab.fullsend_ref`. A release pin
`vX.Y.Z` (the default) runs `fullsend-runner:X.Y.Z`, so the job's OpenShell
version changes only when the project upgrades `gitlab.fullsend_ref` and
re-runs `fullsend repos install`, which re-renders the tag. An unset ref with
a locally built CLI runs `latest` (moves with releases). A `main` or commit SHA
pin runs `dev`, which follows `main` and is not supported for production. See
[Runner image version](../../docs/guides/getting-started/configuring-gitlab.md#runner-image-version).
`RUNNER_IMAGE` (see [Environment variables](#environment-variables)) only
pre-pulls a warm cache; it does not choose the job image.

**How the version is selected.** `prepare.sh` pulls the job image, then
`ensure_job_openshell_gateway`:

1. Reads `org.opencontainers.image.revision` from the **already-pulled**
   image (`podman image inspect`); moving tags are never re-resolved.
2. Verifies that commit against GitHub: for a release image (tag `X.Y.Z`),
   Git tag `vX.Y.Z` must resolve to the same commit; for any other
   reference, the commit must be on `main` (fork commits are served under
   the parent repository's URLs, so this check is what ties the commit to
   Fullsend). Successful checks are cached under
   `~/.local/state/fullsend/` (release tags per version and commit for
   24 hours, commits on `main` indefinitely), so later jobs with the same
   image skip the unauthenticated, rate-limited GitHub API call. A tag that
   resolves to another commit is never cached.
3. Verifies that the pulled image is one Fullsend published for that
   commit: at least one of the digests podman recorded for the pulled image
   must be held by `ghcr.io/fullsend-ai/fullsend-runner` (only Fullsend's
   workflow can push there). The registry is asked for the manifest by
   digest, anonymously, never through a tag, so the answer does not change
   when `dev`, the 7-character commit tag, or a release tag later moves to
   another build. Without this check, an image could name any real commit,
   including one with an older OpenShell pin, and so steer the host to an
   older version. This check needs `ghcr.io` (token and manifest
   endpoints) during job preparation. A success is cached by the image's
   content digest (see "When version resolution fails" below), so only the
   first job that uses an image asks the registry; the commit checks in step 2
   still run on every job. A registry lookup that fails is reported as
   retryable, not as an untrusted image, and is never cached.
4. Reads `OPENSHELL_VERSION` and `OPENSHELL_SHA` from
   `.github/scripts/openshell-version.sh` at that exact commit.
5. Requires the image's own `openshell --version` (run hardened like the job
   container) to equal that pin. A match is required even when the host
   already has the version.
6. Requires the pin to be OpenShell 0.1.0 or newer. A pre-0.1 pin is refused
   before the host is touched (see below).
7. If the host version differs, tears down the old gateway, installs the
   pinned version from `install.sh` at `OPENSHELL_SHA` (never a release tag
   the job could influence), confirms the host now reports that version,
   and pulls the matching supervisor image. This works for both upgrades
   and downgrades. If it matches, the supervisor image is re-pinned to it.

The minimum supported OpenShell version is 0.1.0. Images that pin OpenShell
0.0.x (built before the 0.1 breaking change) are not supported: the executor
writes only the schema-v2 `gateway.toml` introduced in 0.1, and a 0.0.x
gateway rejects that file and does not start. The executor migrates forward
only, so it refuses such an image before any teardown or install, and the host
keeps its current OpenShell version and gateway config.

**When version resolution fails.** The job log shows one of these errors:

- `could not probe OpenShell version from job image` or `could not read an
  OpenShell version from job image`: the image has no usable `openshell`
  CLI. Use an official Fullsend runner image.
- `has no org.opencontainers.image.revision label`: the image was not built
  by the Fullsend runner image workflow. Use an official image.
- `is not an image Fullsend published for commit`: none of the image's
  digests is held by Fullsend's runner image repository (a custom or
  rebuilt image, or a copy that was not built by Fullsend's workflow). Use
  an official image by its release tag, `dev`, or digest.
- `Git tag vX.Y.Z resolves to ...` or `is not on fullsend-ai/fullsend@main`:
  the image's label does not match its release tag, or its commit is not on
  `main`. Use the release-tagged image, or an image built from `main`
  (a `:latest` image tagged from a commit outside `main` fails here too;
  use its `X.Y.Z` tag).
- `a lookup on GitHub or ghcr.io failed ... retry the job`, together with
  `could not resolve`, `could not compare`, `could not fetch`, `could not get
  a GHCR pull token`, `GHCR returned no pull token`, or `could not verify
  that job image`: the VM could not reach `api.github.com`,
  `raw.githubusercontent.com`, or `ghcr.io`
  (outage, rate limit, or egress policy). The preceding `GitHub request ...
  failed:` line gives the cause: curl's network error, the HTTP status, or
  `GitHub API rate limit exceeded` with `x-ratelimit-remaining` and the reset
  time. Network errors, HTTP 408/5xx answers, and rate limits that reset
  within 60 seconds, are retried before the job fails; the waits between
  attempts add up to at most 60 seconds. Retry the job; no VM change is needed.
  Verified release tags and commits on `main` are cached under
  `~/.local/state/fullsend/verified-release-tags` and
  `~/.local/state/fullsend/verified-revisions` to avoid repeat API calls.
  Images verified once (the GHCR digest lookup and the pin fetched at their
  commit) are cached by content digest under
  `~/.local/state/fullsend/verified-image-pins`, so a job that reuses an
  image skips those requests. Only successes are cached.
- `reports OpenShell X, but the Fullsend commit it was built from pins Y`:
  the image's CLI does not match its source commit. Rebuild the image.
- `pins OpenShell X, but this runner supports OpenShell 0.1.0 or newer`: the
  image pins an unsupported OpenShell 0.0.x release. Use a newer Fullsend
  runner image that pins OpenShell 0.1.0 or newer.
- `host OpenShell is ... after installing`: the installer exited
  successfully but the host did not switch versions. Inspect the install
  output in the job log.

No VM resume is needed when Fullsend publishes a release or bumps OpenShell.

## Environment variables

### Shared

| Variable | Required | Default | Description |
|---|---|---|---|
| `RUNNER_TOKEN` | yes (create)² | — | GitLab runner authentication token (`glrt-*`). In create mode, the VM joins an existing runner pool and `GL_TOKEN` / `PROJECT_ID` / `GROUP_ID` are not required. In delete mode, setting it selects fleet mode: the shared fleet runner is not deregistered and `GL_TOKEN` is not required |
| `GL_TOKEN` | yes (create²/delete³) | — | GitLab PAT (Owner role on the target group or project, scopes: `create_runner` + `manage_runner` + `api`). In create mode, required unless `RUNNER_TOKEN` is set. In delete mode, required unless `RUNNER_TOKEN` is set (fleet mode) — used to look up and deregister an individually-registered runner |
| `PROJECT_ID` | yes (create)¹ | — | GitLab project ID — registers a project-scoped runner (`locked=true`) |
| `GROUP_ID` | yes (create)¹ | — | GitLab group ID — registers a group-scoped runner (`locked=false`). Recommended for platform-service deployments |
| `GITLAB_URL` | yes (create/delete³) | — | GitLab instance URL. In delete mode, required only when `GL_TOKEN` is used to look up / deregister a runner (not required in fleet mode) |
| `RUNNER_IMAGE` | yes (create) | — | Image pre-pulled as a warm cache; jobs must still set `image:` in `.gitlab-ci.yml` |
| `RUNNER_TAG` | no | `fullsend-gitlab-runner` | Runner tag for job matching |
| `DRAIN_TIMEOUT_SEC` | no | `600` | Delete mode only: cap in seconds on draining in-flight jobs (SIGQUIT + wait for `runner-*` containers to exit) before deleting the VM. On cap overrun, the script warns and proceeds. See `--no-drain` to skip draining entirely |
| `RUNNER_ACCESS_LEVEL` | no | `not_protected` | `ref_protected` restricts the runner to protected branches and tags, so merge-request pipelines on unprotected source refs never match and sit `pending`. In project mode, `not_protected` means any job on any branch of the project can run; in group mode, any tag-matched job on any branch of any project invited into the group tree runs on this VM (see Security below) |
| `OPENSHELL_VERSION` | no | from `.github/scripts/openshell-version.sh` | OpenShell version installed at **VM provision** (Renovate-tracked). It is only the starting version: each job's `prepare.sh` switches the host to the version pinned by the job image's verified Fullsend source commit (see [OpenShell version per job](#openshell-version-per-job)). |
| `GITLAB_RUNNER_VERSION` | no | `19.2.1` | gitlab-runner version |
| `REGISTRATION_TOKEN` | setup only | — | GitLab runner registration token |
| `FULLSEND_COMMIT` | setup only | the git checkout `setup.sh` runs from, else `unknown` | Fullsend commit recorded in `~/gitlab-runner-executor/fullsend-version` and logged by `prepare.sh`. `create-*-vm.sh` sets it from its checkout (see [Upgrading an existing fleet](#upgrading-an-existing-fleet)) |

¹ Exactly one of `PROJECT_ID` or `GROUP_ID` must be set when registering a new runner with `GL_TOKEN` (mutually exclusive). Not required when `RUNNER_TOKEN` is set.
² Create mode: `RUNNER_TOKEN` joins an existing pool (and takes precedence if both are set). `GL_TOKEN` registers a new runner. One of the two is required.
³ Delete mode: `RUNNER_TOKEN` selects fleet mode (skip deregistration, `GL_TOKEN`/`GITLAB_URL` not required). Otherwise `GL_TOKEN` + `GITLAB_URL` are required so the script can look up and deregister an individually-registered runner — omitting them is not authorization to skip deregistration.

### OpenShift-specific

| Variable | Required | Default | Description |
|---|---|---|---|
| `NAMESPACE` | yes (create/delete) | — | OpenShift namespace |
| `VM_USER` | no | `fedora` | Cloud-image login user (`cloud-user` on RHEL/CentOS Stream images) |
| `SSH_PUBLIC_KEY` | no | contents of `~/.ssh/id_rsa.pub` or `id_ed25519.pub` | SSH public key contents (not a path) |
| `VM_CPU_CORES` | no | `4` | Guest vCPUs (see [VM CPU and memory](#vm-cpu-and-memory)) |
| `VM_CPU_REQUEST` | no | half of `VM_CPU_CORES`, rounded up (`2`) | CPU request for the VM's `virt-launcher` pod: whole cores (`2`) or millicores (`1500m`). Must not exceed `VM_CPU_LIMIT` |
| `VM_CPU_LIMIT` | no | `VM_CPU_CORES` | CPU limit for the VM's `virt-launcher` pod: whole cores or millicores. Must be at least `VM_CPU_CORES`. Set explicitly so a namespace LimitRange default cannot cap the guest at one core |
| `VM_MEMORY_GIB` | no | `14` | Guest memory in GiB. The pod requests this plus 512 MiB and is limited to this plus 1 GiB |
| `RUNNER_USER` | no | `VM_USER` | Delete mode only: Unix account gitlab-runner/podman run as on the VM (setup.sh's `RUNNER_USER`). Used to drain as the correct identity when it differs from `VM_USER` |

### GCE-specific

| Variable | Required | Default | Description |
|---|---|---|---|
| `GCP_PROJECT` | yes | — | GCP project ID |
| `GCP_ZONE` | no | `us-east1-b` | GCE zone |
| `GCP_MACHINE_TYPE` | no | `e2-standard-4` | GCE machine type (4 vCPU, 16 GB — closest to the 4 CPU / 14 GiB KubeVirt spec) |
| `GCP_NETWORK` | no | `gitlab-runners` | VPC network (must have IAP ingress and egress firewall rules) |
| `GCP_SUBNET` | no | — | VPC subnet (required for custom-mode VPCs; omit for auto-mode) |
| `GCP_USE_IAP` | no | `true` | Use IAP tunneling for SSH. Set to `false` to create the VM with an external IP and SSH directly. |
| `GCP_IMAGE_FAMILY` | no | `fedora-cloud-43-x86-64` | GCE image family |
| `GCP_IMAGE_PROJECT` | no | `fedora-cloud` | GCE image project |
| `RUNNER_USER` | no | unset | `create-gcp-vm.sh --resume`: service user for a VM that was never configured (default: the `gcloud compute ssh` login user). On a configured VM it must match the detected service user or resume refuses (see [Resuming or repairing a GCE runner](#resuming-or-repairing-a-gce-runner)). Delete mode: Unix account gitlab-runner/podman run as on the VM (setup.sh's `RUNNER_USER`, i.e. whichever identity ran `setup.sh`). Used to drain as the correct identity when `gcloud compute ssh` connects as someone else. GCE has no fixed login user equivalent to OpenShift's `VM_USER`, so unlike there this has no safe default — without it, the drain runs as the connecting identity and can under-report idle if that identity differs from the one gitlab-runner runs as |

## Files

- `create-openshift-vm.sh` — end-to-end VM creation on OpenShift + runner registration + setup
- `delete-openshift-vm.sh` — drain in-flight jobs, then OpenShift VM teardown + runner deregistration
- `virtctl-check-runner-vms-drained.sh` — print `✓` or `x` for each
  OpenShift runner VM
- `virtctl-diagnose-podman-secret-store.sh` — gather a diagnostic bundle for
  drained OpenShift runner VMs
- `virtctl-repair-podman-secret-store.sh` — repair one confirmed-broken
  Podman secret store on an OpenShift runner VM
- `create-gcp-vm.sh` — end-to-end VM creation on GCE + runner registration + setup
- `delete-gcp-vm.sh` — drain in-flight jobs, then GCE VM teardown + runner deregistration
- `setup.sh` — standalone VM configuration (called by create-openshift-vm.sh / create-gcp-vm.sh). Idempotent and safe to re-run in place as a debug convenience; recreation is the compliance path (see #7257). Re-running it on an already-provisioned VM also installs/refreshes the Podman prune timer and the daily package update timer, and converges the executor timeouts and a leftover drain `shutdown_timeout` (see [Upgrading an existing fleet](#upgrading-an-existing-fleet)).
- `setup_test.sh` — unit tests for setup.sh idempotency hygiene (backup, executor path and timeout reconciliation and verification, executor version marker, gateway seed skip, Fedora repo repair)
- `create-openshift-vm_test.sh` — end-to-end tests for create-openshift-vm.sh against stubbed `oc`/`virtctl`/GitLab API (shared-token path, cloud-init package repair, `--resume`)
- `create-gcp-vm_test.sh` — end-to-end tests for create-gcp-vm.sh against stubbed `gcloud`/GitLab API (fresh create, `--resume` disk growth, service-user detection, both registration modes)
- `podman-prune.sh` — reclaims unused rootless Podman containers and images, and abandoned image-pull staging directories; installed as a user systemd timer by setup.sh and invoked from prepare/cleanup
- `podman-prune_test.sh` — unit tests for the prune script (including abandoned-pull removal) and timer install
- `os-update.sh` — applies Fedora package updates within the installed
  release without interrupting jobs; installed as a daily system timer by
  setup.sh (see [Daily Fedora package updates](#daily-fedora-package-updates))
- `os-update_test.sh` — unit tests for the update script and timer install, and setup.sh's restore of a leftover drain `shutdown_timeout`
- `grow-root-fs.sh` — grows the root partition and Btrfs filesystem to fill the disk and verifies capacity; run by create-gcp-vm.sh and used to repair existing GCE runners (see [GCE boot disk size and repair](#gce-boot-disk-size-and-repair))
- `grow-root-fs_test.sh` — unit tests for grow-root-fs.sh (unexpanded, already-expanded, failed growth, unsupported layouts)
- `health-check.sh` — read-only health check for every OpenShift runner VM: VM state, the on-VM probe and, with a GitLab token, runner status and recent runner system failures (see [Monitoring runner health](#monitoring-runner-health))
- `health-probe.sh` — the read-only probe `health-check.sh` streams to each VM and runs with sudo
- `health-check_test.sh` / `health-probe_test.sh` — unit tests for both against stubbed `oc`/`virtctl`/GitLab API and stubbed system commands
- `gitlab-runner-version.sh` — central pin for the gitlab-runner version
- `vm.yaml` — KubeVirt VirtualMachine template (OpenShift only)
- `vm_test.sh` — tests that vm.yaml's `bootcmd` leaves Fedora repo files usable (HTTPS `baseurl=`) before cloud-init installs packages
- `executor/job_id.sh` — shared helper resolving the trusted job ID
- `executor/prepare.sh` — custom executor prepare stage (logs the recorded fullsend executor version, reaps leftover OpenShell containers, prunes unused images, starts a per-job gateway matched to the job image's OpenShell version, records per-phase timings)
- `executor/run.sh` — custom executor run stage
- `executor/cleanup.sh` — custom executor cleanup stage (stops the gateway, wipes `~/.local/state/openshell/{gateway,tls}`, reaps sandboxes, records a complete teardown so the next prepare can skip its reap, and logs the job's [phase timings](#executor-phase-timings))
- `executor/gateway.sh` — shared per-job gateway helpers sourced by prepare/cleanup

## Executor script layout

`install_executor` in [`setup.sh`](setup.sh) does not glob `executor/*.sh`;
it copies an explicit five-file allowlist — `job_id.sh`, `prepare.sh`,
`run.sh`, `cleanup.sh`, `gateway.sh` — into a flat `EXECUTOR_DIR`
(`~/gitlab-runner-executor`) when the VM is provisioned. `create-gcp-vm.sh`
and `create-openshift-vm.sh` independently hard-code the same five-file list
to stage and `chmod +x` the scripts on the VM. A script under `executor/`
that is not on all three lists (e.g. `gateway_test.sh`,
`prepare_validation_test.sh`) is never installed at all, regardless of what
paths it references — a new script must be added to all three lists first.

Once a script is on those lists, parent directories from the source tree are
**not** preserved when it lands in `EXECUTOR_DIR`, except those explicitly
seeded by `install_executor`. Today that exception is only
`.github/scripts/openshell-version.sh`. Any such script that needs a file
outside its own directory must either:

1. Reference only same-directory siblings (the path still works after
   flattening), or
2. Have `install_executor` explicitly copy the needed file into
   `EXECUTOR_DIR`, mirroring the `openshell-version.sh` precedent.

Guessing a `BASH_SOURCE`-relative path across the flattening boundary
silently fails at per-job runtime: `prepare.sh`/`cleanup.sh` source the
flattened copy, not the source-tree file. [`gateway.sh`](executor/gateway.sh)
is the current example of (2); `job_id.sh`, `prepare.sh`, `run.sh`, and
`cleanup.sh` only reference same-directory siblings.

`podman-prune.sh` is **not** an executor script. `setup.sh` installs it
to `~/.local/lib/fullsend/podman-prune.sh` and `prepare.sh`/`cleanup.sh`
invoke that path via `prune_unused_podman_storage` in `gateway.sh`. Do
not add it to the five-file executor allowlist.

## Repairing stale executor paths

`setup.sh` derives the custom executor's paths from the `HOME` of the user
running it: `prepare_exec`, `run_exec` and `cleanup_exec` under
`~/gitlab-runner-executor/`, and `builds_dir`/`cache_dir` under `~/builds`
and `~/cache`. If `/etc/gitlab-runner/config.toml` points them anywhere
else (for example at another account's home), every job fails in prepare
with `fork/exec .../prepare.sh: no such file or directory`.

The supported repair is to re-run `setup.sh` as the runner service user,
the account the runner should run as (`systemctl show -p User gitlab-runner`).
`setup.sh` also switches the service to whichever user runs it. Copy the
current `hack/gitlab-runner-vm/` files onto the VM and re-run `setup.sh`
with the same `GITLAB_URL` / `RUNNER_IMAGE` used at provision time. Do not
edit the TOML by hand or switch the executor back to `shell`. On an
existing custom-executor config, `patch_config` then:

- rewrites only those five managed keys when their values differ, after
  saving the previous file as `config.toml.bak`. The `[runners.custom]`
  timeouts (`prepare_exec_timeout`, `cleanup_exec_timeout`) are managed as
  minimums: added after their `*_exec` key when missing, raised when an
  integer below the managed value, rewritten when not an integer, and kept
  when a larger integer. Registration (`name`, `url`, `id`, `token`) and every other
  setting are left unchanged;
- leaves an already-correct config untouched (no write, no backup);
- fails without modifying anything if `config.toml` has more than one
  `[[runners]]` block, a managed path key is missing or duplicated, or a
  timeout is duplicated. Fix those by hand.

`verify` then checks the paths `config.toml` actually configures, not just
the scripts under `~/gitlab-runner-executor/`. The configured scripts must
be executable and the build/cache directories writable by the runner user,
or setup exits non-zero.

## Monitoring runner health

`health-check.sh` checks every runner VM without changing anything, so you
can run it on a schedule and fix a runner before users hit it. It supports
runners on OpenShift Virtualization. Run it from the repo root, with the
same `oc` login you use for the other scripts. It also needs GNU `timeout` and `base64` (coreutils) on
the machine that runs it, and stops with a configuration error if either is
missing:

```bash
NAMESPACE=my-ns hack/gitlab-runner-vm/health-check.sh

# Add GitLab's view of the runner. RUNNER_IDS is the shared runner's ID; leave
# it out when each VM has its own registration.
GL_TOKEN=glpat-xxx GITLAB_URL=https://gitlab.example.com RUNNER_IDS=42 \
  NAMESPACE=my-ns hack/gitlab-runner-vm/health-check.sh
```

GCE runners are not supported yet, and `GCP_PROJECT` is refused with a
configuration error. Connecting with `gcloud compute ssh` can add SSH keys to
project or instance metadata, which a scheduled read-only check must not do;
GCE support needs a connection that uses an existing key and a known host
key instead.

It prints one tab-separated line per check (`<target> <check> <status>
<detail>`), a summary on stderr, and exits `1` when any check is `FAIL`
(`WARN` and `SKIP` do not fail; `2` means a usage error). Alert on the exit
code; the `FAIL` lines say which VM and what to do.

| Check | Fails or warns when | Fix |
|---|---|---|
| `vm` | the VM is not running | start or recreate the VM |
| `probe` | the probe could not run over SSH | check `virtctl ssh` to the VM |
| `runner_user` | `gitlab-runner.service` has no `User=`, or names a user that does not exist (FAIL; the probe's other checks then skip) | re-run `setup.sh` |
| `gitlab_runner` | gitlab-runner is not active (FAIL), or is drained by an OS update that is no longer running or has held it longer than `FULLSEND_HEALTH_HOLD_MAX_SEC` (FAIL); a drain stalled because gitlab-runner restarted after it began, which an `os-update.sh` from before the restart fix allows, warns, as does an update in progress | [Daily Fedora package updates](#daily-fedora-package-updates) |
| `os_update` | an update unit failed or the timer is inactive (FAIL); the timer is not installed (WARN) | [Daily Fedora package updates](#daily-fedora-package-updates) |
| `podman_prune` | the prune timer is inactive or its last run failed (WARN) | [Disk / image prune](#disk--image-prune) |
| `disk` | free space on `/` is below `FULLSEND_HEALTH_DISK_WARN_GIB` (12, WARN) or `FULLSEND_HEALTH_DISK_FAIL_GIB` (5, FAIL) | [Disk / image prune](#disk--image-prune) |
| `podman` | rootless Podman does not work as the runner user | re-run `setup.sh` |
| `secret_store` | `secrets.json` or `filedriver/secretsdata.json` is empty, not valid JSON, not a JSON object, or not readable by the runner user (a bad read is retried twice first) | [Repairing the Podman secret store](#repairing-the-podman-secret-store) |
| `executor_paths` | `config.toml` is missing, has more than one runner, is not a custom executor, or points at scripts the runner user cannot execute | [Repairing stale executor paths](#repairing-stale-executor-paths) |
| `pull_tmp` | the runner user's abandoned Podman image pulls in `/var/tmp` (no file changed for an hour) use at least `FULLSEND_HEALTH_PULL_TMP_WARN_GIB` (2, WARN) | see [Abandoned image pulls](#abandoned-image-pulls) |
| `leftovers` | `runner-*`, `openshell-*` or `fs-*` containers exist while no job runs, or are older than `FULLSEND_HEALTH_LEFTOVER_MAX_SEC` (a day) while one does (WARN) | `systemctl --user start fullsend-podman-prune.service` as the runner user |
| `gitlab_verify` | `gitlab-runner verify` does not report the runner valid | check the registration in GitLab; recreate the VM if it was removed |
| `gitlab_status` | GitLab reports the runner offline or stale (FAIL), or paused or never contacted (WARN) | unpause it after maintenance, or check the VMs |
| `system_failures` | a job failed with `runner_system_failure` in the last `FULLSEND_HEALTH_JOB_WINDOW_MIN` minutes (60) | look at the linked job, then at that runner's `secret_store` and `executor_paths` |
| `control_jobs` | at least `FULLSEND_HEALTH_CONTROL_WARN` (1) jobs outside the `agent` stage (polls, the dispatcher and other control jobs) ran on the runner in the last `FULLSEND_HEALTH_CONTROL_WINDOW_MIN` minutes (60, WARN); the detail lists each project with its job count and kinds, busiest first. GitLab lists only jobs from projects `GL_TOKEN`'s user can see, so use a token that can see every project using the runner | ask the project to set `gitlab.control_runner_tags` to a general-purpose runner tag in `repos.yaml`, keep `gitlab.agent_runner_tags` on this runner, and re-run `fullsend repos install`; see [GitLab runner tag overlap](../../docs/cli/repos.md#gitlab-runner-tag-overlap) |

The probe never writes a Podman secret: it parses the two secret files
instead of running the create/rm probe `prepare.sh` uses, so it is safe to
run while jobs are running. It reads `config.toml` to find the executor
paths but never prints the runner token. `GL_TOKEN` needs the
`manage_runner` scope, which GitLab requires to read a runner (the
`api` + `manage_runner` token the create and delete scripts use works), and
access to the runner's projects: GitLab's runner jobs list does not include
a job's failure reason, so `health-check.sh` reads it from each recent failed
job (at most 20) and warns when it cannot. **Known limitation:** it reads
failed jobs back to those created `FULLSEND_HEALTH_JOB_MAX_RUN_MIN` (360)
minutes plus a day before the window. GitLab's one-day stuck timeout bounds
only the `pending` state, so a job that starts long after it was created
(held in `created` waiting on earlier stages, in `waiting_for_resource`, or a
manual or delayed job) can fail unseen; a broken runner also fails the jobs
created since, which the check does see. See the header of
[`health-check.sh`](health-check.sh) for every variable.

### Abandoned image pulls

Podman stages each image pull in a `container_images*` directory under
`/var/tmp`. When a pull is killed part-way, for example because the job
was cancelled during prepare, the directory stays behind: about 2 GiB for
the runner image. `podman-prune.sh` removes them once no file in them has
changed for `FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN` minutes (see
[Disk / image prune](#disk--image-prune)); Fedora's tmpfiles rule for them
(`R! /var/tmp/container_images*`) runs only at boot. So if `pull_tmp` finds
them, the prune is not removing them: the VM's `setup.sh` predates that
step (re-run it per [Upgrading an existing fleet](#upgrading-an-existing-fleet)),
or the prune timer is failing (see `podman_prune`).

`pull_tmp` looks in the directory the runner user's Podman reports as its
`ImageCopyTmpDir` (`/var/tmp` unless configured otherwise). It counts a
directory as abandoned when it belongs to the runner user, is a real
directory (not a symlink), and no file in it changed for an hour. The newest file decides, not the directory's own timestamp, because a
long download of one layer adds no new files but keeps writing the one it
downloads. To reclaim the space, run this as the runner user on the VM; it
applies the same test, and leaves alone any directory it cannot fully check:

```bash
for d in /var/tmp/container_images*; do
  [ -d "$d" ] && [ ! -L "$d" ] && [ -O "$d" ] || continue
  if ! recent=$(find "$d" -mmin -60 -print -quit); then
    echo "skipping $d: could not check it" >&2
    continue
  fi
  [ -z "$recent" ] && rm -rf -- "$d"
done
```

## SELinux labels on the builds and cache trees

`prepare.sh` bind-mounts `~/builds` and `~/cache` into the job container
without `:z`. With `:z`, podman walked and relabelled the whole tree on every
container start, about 2.2 s per job on a large builds tree (#10225).
SELinux stays enforcing. Instead, `setup.sh` labels both trees
`container_file_t:s0` once:

- `label_job_dirs` in [`setup.sh`](setup.sh) resolves each root with
  `realpath -m`, as `prepare.sh` does, so a `HOME` that is a symlink still
  labels the paths the container mounts. When `semanage` is installed
  (`policycoreutils-python-utils`), it adds a persistent file-context rule
  for the resolved path at level `s0` and runs `restorecon -RF`. Without `semanage`, it
  falls back to `chcon`. A full filesystem relabel undoes `chcon` labels, so
  re-run `setup.sh` after one.
- Job containers run with `--security-opt=label=level:s0`. Files they create
  inherit `container_file_t` at level `s0`, so the next job can read them.
  With the default per-container MCS level, they would carry that
  job's categories instead.
- The credentials mount (`:ro,z`) keeps `:z`. It is a small staging
  directory, so relabelling it per job is cheap.

Existing VMs converge when `setup.sh` is re-run per
[Upgrading an existing fleet](#upgrading-an-existing-fleet). That re-run
labels the trees and installs the `prepare.sh` without `:z`. The recursive
relabel resets files left by earlier jobs. To check a VM:

```bash
ls -dZ ~/builds ~/cache   # expect ...:container_file_t:s0
```

## Executor phase timings

GitLab reports everything from job pickup to cleanup as "running", so time
the executor spends on its own work looks like a slow job or a long queue
(#10220). The executor therefore logs how long each of its phases took.

`cleanup.sh` prints one summary line per job, and writes the same line to the
VM journal under the tag `fullsend-executor-timing`:

```text
fullsend-executor-timing job=4242 prune=0.4 pull=67.2 provenance=1.7 gateway=0.9 start=2.5 cleanup=13.1 image=ghcr.io/fullsend-ai/fullsend-runner:v1.2.3 cached=no
```

| Field | Meaning |
|---|---|
| `job` | GitLab job ID |
| `prune` | `prepare.sh`: Podman storage prune before the pull |
| `pull` | `prepare.sh`: `podman pull` of the job image, including a pull that failed or timed out |
| `provenance` | `prepare.sh`: reading the job image's OpenShell version and verifying the image's Fullsend source commit and pin (see [OpenShell version per job](#openshell-version-per-job)) |
| `gateway` | `prepare.sh`: installing OpenShell if the version differs, and starting the per-job gateway |
| `start` | `prepare.sh`: creating and starting the job container |
| `cleanup` | all of `cleanup.sh`, including the wait for the prune lock and the final prune |
| `image` | the job image (characters outside an image reference are replaced with `_`) |
| `cached` | `yes` if the job image was already in local storage before the pull. A moved tag can still fetch new layers. |

Durations are wall-clock seconds to one decimal. A phase that did not run,
because `prepare.sh` failed before it, is `-`. A failed provenance check counts
its whole duration as `provenance`.

`prepare.sh` saves its durations in
`~/.local/state/gitlab-runner/timing-<job id>`, and `cleanup.sh` reads them
back and removes the file. GitLab Runner shows `cleanup.sh` output only in
its own log (at debug level), not in the job log. So `prepare.sh` also prints
its phases to the job log as one `fullsend-executor-timing-prepare` line,
also when the pull or a later phase fails.

Both are best effort: a failed journal write or a missing timing file never
fails a job stage.

To read the lines on a VM, and to average each phase:

```bash
sudo journalctl -t fullsend-executor-timing --since today -o cat

sudo journalctl -t fullsend-executor-timing --since today -o cat \
  | awk '{ for (i = 2; i <= NF; i++) { split($i, kv, "=");
             if (kv[1] != "job" && kv[2] ~ /^[0-9.]+$/) { sum[kv[1]] += kv[2]; n[kv[1]]++ } } }
         END { for (k in sum) printf "%-10s avg=%.1fs n=%d\n", k, sum[k] / n[k], n[k] }'
```

To compare VMs in a hub, run the same command on each VM, or forward the
`fullsend-executor-timing` tag to your log collector.

## Disk / image prune

These VMs are long-lived. Without periodic reclaim, unused Podman images
accumulate until `podman pull` fails with `no space left on device`.
`setup.sh` therefore:

1. Writes `~/.config/fullsend-gitlab-runner/keep-images` with the
   pre-pulled `RUNNER_IMAGE` and OpenShell supervisor tag.
2. Installs `~/.local/lib/fullsend/podman-prune.sh` and a user systemd
   timer (`fullsend-podman-prune.timer`, hourly, Nice=19) that skips
   container and image pruning when a `runner-*`, `openshell-*`, or
   `openshell.managed` agent sandbox container (`fs-*`) is in-flight.
   Abandoned image pulls are still removed (see below).
3. Invokes the same helper from `prepare.sh` (before the job image pull)
   and `cleanup.sh` (after the job container is gone) so a busy runner
   still reclaims space between jobs. Both calls protect the job's own
   image (`CUSTOM_ENV_CI_JOB_IMAGE`) for that run.

### Recently used Fullsend images

Each runner image is about 2 GB and each sandbox image about 5 GB. Projects
usually pin a release runner image
(`ghcr.io/fullsend-ai/fullsend-runner:<version>`), and the OpenShell gateway
pulls the matching sandbox image by digest
(`ghcr.io/fullsend-ai/fullsend-sandbox@sha256:...` or
`ghcr.io/fullsend-ai/fullsend-code@sha256:...`). Neither is in the
keep-file. If the prune removed them after every job, the next job on the
VM would pull them again (#10202), and a sandbox image pull alone can take
longer than the sandbox ready timeout. So the prune keeps recently used
images from these three repositories:

- After the job image is pulled and its provenance is verified,
  `prepare.sh` records its last use in
  `~/.local/state/fullsend-gitlab-runner/image-last-used/<image ID>`.
- `cleanup.sh` records the last use of the job's sandbox images the same
  way. `fullsend run` has normally deleted its sandbox by then, so it reads
  them from Podman's event log: the create events, since the job started,
  of containers labeled `openshell.managed=true`. Any sandbox container
  still present is included too.
- Only images named `ghcr.io/fullsend-ai/fullsend-runner`,
  `ghcr.io/fullsend-ai/fullsend-sandbox` or `ghcr.io/fullsend-ai/fullsend-code`
  (by tag or digest) are recorded and kept. Only Fullsend's release
  workflows push to these repositories. You can add repositories you trust
  with `FULLSEND_PODMAN_RETAIN_EXTRA_REPOS` (see below).
- The prune keeps the `FULLSEND_PODMAN_RETAIN_MAX` most recently used of
  these images, runner and sandbox images counted together, as long as
  their last use is within `FULLSEND_PODMAN_RETAIN_HOURS`. Older last-use
  records are deleted.
- If free space on `/` is still below `FULLSEND_PODMAN_LOW_DISK_KIB` after
  the other images are removed, the prune removes kept images least
  recently used first. It checks free space again after each removal and
  stops once enough space is free. Keep-file images, and images a container
  is still using, are never removed.

A hub serving many projects on different releases can still pull often,
for example when more releases are in use than `FULLSEND_PODMAN_RETAIN_MAX`.
For such hubs, either pre-pull the releases in use and add them to the
keep-file, or put a pull-through registry mirror in front of `ghcr.io`.
Images pulled through a mirror under another name are not kept by the
retention rule. List them in the keep-file instead.

Some projects run their agents in their own sandbox image, for example a
`fullsend-code` derivative with extra toolchains published to a private
registry. By default the prune removes these after every job (#10364). To
keep them like Fullsend's own images, list their repositories in
`FULLSEND_PODMAN_RETAIN_EXTRA_REPOS`:

- The value is a whitespace- or comma-separated list of exact image
  repositories, such as `registry.example.com/team/image`. Each needs a
  registry host (with a dot or a port, or `localhost`) and a path, with no
  tag, digest or wildcard.
- The executor scripts record, and the prune keeps, `<repo>:<tag>` and
  `<repo>@<digest>` images from each listed repository.
  Matching is exact: `registry.example.com/team/image` does not match
  `registry.example.com/team/image-other` or `registry.example.com/team`.
- Listed repositories share `FULLSEND_PODMAN_RETAIN_MAX` and
  `FULLSEND_PODMAN_RETAIN_HOURS` with Fullsend's images, most recently used
  first, and low-disk eviction still removes the least recently used image
  first. The setting cannot raise disk use above those limits.
- If any entry is malformed, a warning is logged and the whole setting is
  ignored, so only Fullsend's images are kept. The job and the prune do not
  fail.
- An image referenced by a moving tag such as `:latest` is still checked
  against its registry when the gateway pulls it, but unchanged layers are
  not downloaded again.

Listing a repository is a trust decision. The executor does not check the
provenance of these images, so list only repositories you control or
trust. Set the same value for the timer and the `gitlab-runner` service
(see the table below).

`prepare.sh` also bounds the job image pull with
`FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS`, 900 (15 minutes) by default. A pull
that does not finish in time fails the prepare stage with GitLab's
system-failure code and logs `ERROR: image pull did not finish in <N>
seconds (FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS); retry the job`. Without the
bound, a stalled pull would hold the VM's only job slot until the job timed
out. A job with `retry: when: runner_system_failure` is retried, possibly
on another VM.

GitLab Runner kills `prepare.sh` when it runs past `prepare_exec_timeout`,
which would pre-empt the pull timeout and restart the pull from zero on the
next attempt. `setup.sh` therefore writes `prepare_exec_timeout = 1200`
(20 minutes) into the custom executor config, above the 900 s pull timeout
with headroom for the gateway work around the pull. If you raise
`FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS`, keep `prepare_exec_timeout` above it.

Existing VMs pick up the new value when you re-run `setup.sh`. On a config
that already uses the custom executor, `setup.sh` raises a
`prepare_exec_timeout` below 1200 to 1200, after saving the previous file as
`config.toml.bak`. It keeps a larger value you set, and it leaves an unset or
non-integer value alone. Restart the `gitlab-runner` service afterwards so
the runner reads the new value.

Each run also removes abandoned image-pull staging directories,
`container_images*` under Podman's image copy tmp dir (`/var/tmp` by
default). A pull killed part-way, for example when a job is cancelled
during prepare, leaves its directory behind: about 2 GiB for the runner
image. Fedora's tmpfiles rule for them (`R! /var/tmp/container_images*`)
runs only at boot, so on a VM that rarely reboots they fill the disk. The
prune removes only the runner user's directories in which no file changed
for `FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN` minutes, so a pull still
downloading is kept. Values below 30 are raised to 30, longer than both the
`prepare.sh` and the gateway pull timeouts, so a pull that has stalled
without writing is not mistaken for an abandoned one. This step runs even when a job is in flight, since the
age test, not the container state, is what keeps it safe.

### Configuration environment variables

`podman-prune.sh` supports the following configuration environment variables.
It runs in two environments: the hourly `fullsend-podman-prune.service` user
unit, and `prepare.sh` and `cleanup.sh` under the `gitlab-runner` service. To
apply an override to every run, set it in both, for example with a drop-in
for the user unit and in the `gitlab-runner` service's environment.

| Variable | Default | Description |
|---|---|---|
| `FULLSEND_PODMAN_LOW_DISK_KIB` | `10485760` (10 GiB) | Available disk space threshold on `/` in KiB. When free space drops below this threshold, the script bypasses the grace window and prunes stopped containers immediately with `until=0s`. Setting this to `0` or empty (`""`) disables low-disk checking; non-numeric values fall back cleanly to disabled. |
| `FULLSEND_PODMAN_PRUNE_UNTIL` | `30m` | Grace period duration filter passed to `podman container prune --filter until=<val>`. Reclaims containers stopped for longer than this duration during normal runs. |
| `FULLSEND_PODMAN_KEEP_IMAGES` | `~/.config/fullsend-gitlab-runner/keep-images` | Path to the file containing image references and digests protected from being removed during prune runs. |
| `FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN` | `60` | Minutes without a change to any file in a `container_images*` pull staging directory before the prune removes it as abandoned. Values below 30 are raised to 30. Must be a positive integer; any other value skips abandoned-pull removal for that run. |
| `FULLSEND_PODMAN_PULL_TMP_DIR` | (from `podman info`) | Directory that holds the pull staging directories. Defaults to Podman's `ImageCopyTmpDir`, then `/var/tmp`. Resolved with `realpath` before it is scanned. |
| `FULLSEND_PODMAN_PRUNE_EXTRA_KEEP` | (empty) | Space- or newline-separated list of additional image references or digests to protect from pruning for the current run (e.g. injected dynamically by `prepare.sh`). |
| `FULLSEND_PODMAN_RETAIN_HOURS` | `24` | Keep official runner and sandbox images used within this many hours (see [Recently used Fullsend images](#recently-used-fullsend-images)). `0` disables retention, and so does a non-numeric value. |
| `FULLSEND_PODMAN_RETAIN_MAX` | `4` | Keep at most this many recently used runner and sandbox images together, the most recently used first. `0` disables retention, and so does a non-numeric value. |
| `FULLSEND_PODMAN_RETAIN_EXTRA_REPOS` | (empty) | Whitespace- or comma-separated list of exact image repositories (for example `registry.example.com/team/image`) whose recently used images are recorded and kept like Fullsend's, within the same `FULLSEND_PODMAN_RETAIN_MAX` and `FULLSEND_PODMAN_RETAIN_HOURS`. A malformed entry makes the whole setting ignored, with a warning. These images are not provenance-checked, so list only repositories you control or trust (see [Recently used Fullsend images](#recently-used-fullsend-images)). Set the same value for the timer and the executor scripts. |
| `FULLSEND_PODMAN_IMAGE_LAST_USED_DIR` | `~/.local/state/fullsend-gitlab-runner/image-last-used` | Directory of last-use records, one file per image ID. `prepare.sh` writes them for runner images and `cleanup.sh` for the job's sandbox images; the prune reads and deletes them. Set the same value for the timer and the executor scripts. |

The pull timeout applies to `prepare.sh` only:

| Variable | Default | Description |
|---|---|---|
| `FULLSEND_PODMAN_PULL_TIMEOUT_SECONDS` | `900` (15 minutes) | Time limit for the job image pull. `0` disables the limit. A non-numeric value falls back to `900`. |

The hourly timer reads these variables from the environment of
`fullsend-podman-prune.service`. The prune calls from `prepare.sh` and
`cleanup.sh`, and the pull timeout, read them from the `gitlab-runner`
service environment, for example a systemd drop-in for that service.
CI/CD variables a job sets do not reach them.

To apply this to an already-provisioned VM, copy the updated
`hack/gitlab-runner-vm/` files onto the VM and re-run `setup.sh` with
the same `GITLAB_URL` / `RUNNER_IMAGE` used at provision time. The
install is idempotent. For an immediate reclaim without waiting for the
first timer tick:

```bash
systemctl --user start fullsend-podman-prune.service
```

## Repairing the Podman secret store

OpenShell stores sandbox secrets in `secrets/secrets.json` and
`secrets/filedriver/secretsdata.json` under the Podman storage root.
`prepare.sh` tests the store before pulling the job image. An empty or invalid
file causes sandbox jobs to fail during prepare with
`unexpected end of JSON input`; jobs that do not create a sandbox may still
pass. A broken `secrets.json` also breaks `podman secret ls`, while a broken
`secretsdata.json` can leave listing functional but prevent secret creation
(#9675).

### OpenShift

Before either repair path, let an active `fullsend-os-update.service` finish;
it can reboot the VM while the runner is held. If a failed update leaves the
runner held, follow the `--resume` instructions in
[Daily Fedora package updates](#daily-fedora-package-updates).

The `virtctl` scripts accept new VM host keys and store them separately from
your regular SSH keys at `$XDG_CACHE_HOME/fullsend/virtctl-runner-vm/known_hosts`
(or `$HOME/.cache/fullsend/virtctl-runner-vm/known_hosts` if
`XDG_CACHE_HOME` is unset). Each key is pinned per VM with
`HostKeyAlias=vm.<vm-name>.<namespace>`, not per forwarded address. If you
recreate a VM with the same name, remove that alias's old key before
connecting again:

```bash
VM_NAME=fullsend-gitlab-runner-01
NAMESPACE=my-namespace
known_hosts="${XDG_CACHE_HOME:-${HOME}/.cache}/fullsend/virtctl-runner-vm/known_hosts"
ssh-keygen -R "vm.${VM_NAME}.${NAMESPACE}" -f "${known_hosts}"
```

Pause the shared runner in GitLab and wait for assigned jobs to finish. Check
the pool, repeating after a minute until affected VMs show `✓`:

```bash
NAMESPACE=my-namespace ./virtctl-check-runner-vms-drained.sh
```

`✓` means the VM has no executor process or `runner-*` / `openshell-*`
container. `x` means it is busy or the remote check could not confirm it is
drained. `? (unexpected SSH response)` means SSH returned output without a
recognized drain marker. `? (host key changed ...)` means the VM's SSH host key
no longer matches the saved one; if the VM was recreated, run the printed
`ssh-keygen -R` command and check again. `? (SSH failed)` means the SSH command
failed before returning a drain result.

For an agent-review bundle, stop the target VM's runner service, then run:

```bash
NAMESPACE=my-namespace \
  ./virtctl-diagnose-podman-secret-store.sh fullsend-gitlab-runner-01
```

The bundle is written under `/tmp`; it includes file metadata and JSON status,
never secret-store contents. This collector leaves the service stopped.

Each VM gets a `FINDING` classification: `CORRUPT`, `DISK_FULL`,
`NOT_DRAINED`, `HEALTHY`, `SSH_FAILED`, or `REVIEW`. `DISK_FULL` is
`yes` when a root or GraphRoot space or inode check is full, `unknown` when a
check could not complete, and `no` only when every check succeeded. A store
is reported `HEALTHY` only when `DISK_FULL=no` and the probe passes; if any
capacity check is `unknown`, the finding is `REVIEW`.

Repair one affected VM with:

```bash
CONFIRM_RUNNER_PAUSED=yes \
  NAMESPACE=my-namespace \
  ./virtctl-repair-podman-secret-store.sh fullsend-gitlab-runner-01
```

The VM name may instead be set in `VM_NAME`; the argument takes precedence.

The script checks drain and disk state, stops `gitlab-runner`, and confirms
corruption before moving the files to timestamped `.broken-*` backups. It
tests the rebuilt store and restarts the service. Existing Podman secrets are
not available from the rebuilt store. A healthy store is left in place; a
failed post-repair check leaves the runner stopped.

Set `CONFIRM_RUNNER_PAUSED=yes` only after pausing the runner in GitLab; the
script cannot verify the pause state.

### GCE

The scripts above use `virtctl` and only target OpenShift VMs. For GCE, connect
as the runner service user after pausing the shared runner and waiting for
jobs to finish. Proceed only when `pgrep` finds no executor and Podman lists
no `runner-*` / `openshell-*` containers. Recheck after a minute, then stop
the service and check disk space. If the disk is full, free space first:

```bash
main_pid="$(systemctl show -p MainPID --value gitlab-runner)"
pgrep -P "${main_pid}" || echo "no executor stage running"
podman ps --format '{{.Names}}'
sudo systemctl stop gitlab-runner
df -h /
podman secret ls
printf x | podman secret create fullsend-secret-probe -
podman secret rm fullsend-secret-probe
```

If the probe succeeds, run `sudo systemctl start gitlab-runner` and stop here.
If it fails with `unexpected end of JSON input`, move both store files to
timestamped `.broken-*` backups, then verify the store and start the service:

```bash
secrets_dir="$(podman info --format '{{.Store.GraphRoot}}')/secrets"
stamp="$(date +%Y%m%d%H%M%S)"
for f in "${secrets_dir}/secrets.json" "${secrets_dir}/filedriver/secretsdata.json"; do
  [ -e "${f}" ] && mv "${f}" "${f}.broken-${stamp}"
done
podman secret ls
printf x | podman secret create fullsend-secret-probe -
podman secret rm fullsend-secret-probe
sudo systemctl start gitlab-runner
```

Keep the `.broken-*` backups on the VM until you know why they were emptied.

After all affected VMs are active, unpause the shared runner in GitLab.

## Daily Fedora package updates

Runner VMs get their packages at provisioning time. To keep them patched
between recreations, `setup.sh` installs
`/usr/local/libexec/fullsend/os-update.sh` and a system timer,
`fullsend-os-update.timer`, which runs once a day (#8963).

Recreation (drain, delete, create) is still the compliance path for
provisioning changes (#7257). The daily update only updates installed
packages within the VM's current Fedora release. It never passes
`--releasever` or runs `dnf system-upgrade`. A Fedora major-version upgrade
is a separate lifecycle change: recreate the VM from the newer image.

**Schedule.** Each VM gets a random time of day (UTC) across the full
24 hours, so the fleet does not drain at the same time. Runner jobs come
from around the world, so there is no quiet hour to target. The time is
picked on the first `setup.sh` run and saved in
`/var/lib/fullsend-gitlab-runner/os-update-time`. Later `setup.sh` runs and
reboots keep it. The timer has no `Persistent=`, so a run missed while the
VM was off is not made up at boot. To see a VM's time:

```bash
systemctl list-timers fullsend-os-update.timer
```

**Each run:**

1. Runs `dnf check-upgrade`. Exit `0` (no updates) leaves the runner alone.
   Any exit other than `0` or `100` is reported as an error (the unit fails)
   and also leaves the runner alone.
2. Exit `100` means updates are available. If a job is running (an executor
   stage running under gitlab-runner, or a running `runner-*` container),
   the script waits and checks again every 10 minutes. It does not drain
   while it waits. If the runner is still busy after 6 hours, the update is
   deferred to the next day's run.
3. When the runner is idle, it drains it the same way `drain_runner_vm` in
   `lib.sh` does: `shutdown_timeout` is raised, then gitlab-runner gets
   `SIGQUIT`, which stops it taking new jobs and lets any job that just
   started finish. It never uses `systemctl stop`. A hold file
   (`/var/lib/fullsend-gitlab-runner/os-update.hold`) together with the
   drop-in `gitlab-runner.service.d/os-update-hold.conf`
   (`ConditionPathExists=!<hold file>` and
   `ExecCondition=/usr/bin/test ! -e <hold file>`) keeps `Restart=always`
   from starting the runner again. systemd does not re-check unit conditions
   for an automatic restart, so `ExecCondition=` is what blocks it. If the
   runner comes back with a new process anyway, the script sends `SIGQUIT`
   to that process too. If the drain takes longer than 6 hours, the job is
   left running, the hold is removed, and the update is deferred. Starting
   the unit again does not cancel a graceful shutdown already under way, so
   `shutdown_timeout` is raised to the drain cap plus
   `FULLSEND_OS_UPDATE_JOB_MAX_SEC` (default 24 hours). Set it to at least
   your longest job timeout; a job that runs past it is killed.
4. Runs `dnf -y upgrade`, then `dnf needs-restarting -r`. If a reboot is
   needed, or the check cannot tell, the VM reboots while still drained. The
   hold file keeps gitlab-runner from starting at boot.
5. Before the runner takes jobs again, `os-update.sh` checks that rootless
   Podman works as the runner user and that `gitlab-runner verify` reports
   the runner as valid with GitLab. It then removes the hold and starts
   gitlab-runner. After a reboot, `fullsend-os-update-resume.service` runs
   this step. If the checks keep failing, the runner stays drained and the
   unit fails.

If gitlab-runner is not running when the timer fires (for example, an
operator stopped it), the script makes no changes.

Check the result of recent runs, or release a runner that was left drained
after fixing the cause:

```bash
journalctl -u fullsend-os-update.service -u fullsend-os-update-resume.service
sudo FULLSEND_RUNNER_USER="$(systemctl show -p User --value gitlab-runner)" \
  /usr/local/libexec/fullsend/os-update.sh --resume
```

To install the timer on an already-provisioned VM, copy the updated
`hack/gitlab-runner-vm/` files onto the VM and re-run `setup.sh`. Use the
same `GITLAB_URL` / `RUNNER_IMAGE` as at provision time.

## GCE boot disk size and repair

`create-gcp-vm.sh` creates a **30 GiB** `pd-balanced` boot disk, matching
the ~30 GiB guest disks of the OpenShift runners. A bigger virtual disk is
not enough on its own: the Fedora Cloud image's own first-boot growth was
observed not to run on GCE, leaving an ~8 GiB root Btrfs partition on a
20 GiB disk (#8163). After installing packages and before registering the
runner, `create-gcp-vm.sh` therefore streams
[`grow-root-fs.sh`](grow-root-fs.sh) to the VM and runs it as root. The
script:

1. Checks the layout first: `/` must be Btrfs on a single-device filesystem
   on a partition of a whole disk, and `/home` and `/var` must be on the
   same filesystem (Fedora Cloud subvolumes). Any other layout fails with
   `ERROR: ... no changes made` before any device is modified.
2. Installs `cloud-utils-growpart` / `btrfs-progs` with `dnf` if they are
   missing, then runs `growpart` on the root partition (`NOCHANGE` counts
   as success) and `btrfs filesystem resize <devid>:max /` for the
   filesystem's sole device.
3. Verifies capacity: the disk is at least `MIN_DISK_GIB` (30 when run by
   `create-gcp-vm.sh`), the root partition reaches the end of the disk, and
   the Btrfs device size matches the partition. If any check fails,
   provisioning stops and prints the cleanup hint. `create-gcp-vm.sh` also
   requires the script's `OK: root filesystem spans the disk` line in the
   SSH output, so a truncated stream cannot pass as success.

Expected usable capacity: roughly **27–28 GiB** for `/`, `/home`, and
`/var` together (they share one Btrfs filesystem) on a 30 GiB disk, about
17–18 GiB on a 20 GiB disk. The difference goes to the EFI and `/boot`
partitions (~2 GiB) and filesystem overhead. Check with:

```bash
lsblk -o NAME,SIZE,FSTYPE,MOUNTPOINTS
df -h / /home /var
```

### Repairing existing runners

The script is idempotent and grows the disk online. It does not recreate
the VM and leaves the runner registration, images, and workspace data in
place. `./create-gcp-vm.sh --resume NUMBER` performs both steps below
(see [Resuming or repairing a GCE runner](#resuming-or-repairing-a-gce-runner))
and also re-runs `setup.sh`. To grow only the disk, run it from the repo
root on your workstation (drop
`--tunnel-through-iap` for VMs with an external IP):

```bash
vm=fullsend-gitlab-runner-01

# Optional: grow the GCE disk to 30 GiB first. The boot disk is named after
# the VM; the resize is online and only increases size. Skip this step to
# just reclaim the unused space on a current 20 GiB disk.
gcloud compute disks resize "${vm}" --size=30GB \
  --project="${GCP_PROJECT}" --zone="${GCP_ZONE}"

# Grow the root partition and Btrfs filesystem, then verify. Set
# MIN_DISK_GIB to the disk size you expect (30 after the resize, 20 without).
gcloud compute ssh "${vm}" --project="${GCP_PROJECT}" --zone="${GCP_ZONE}" \
  --tunnel-through-iap \
  -- "sudo env MIN_DISK_GIB=30 bash -s" < hack/gitlab-runner-vm/grow-root-fs.sh
```

If you re-run the script on a runner that is already expanded, it changes
nothing and still runs the verification.

## Security notes

- By default (`GCP_USE_IAP=true`), GCE VMs are created with `--no-address`
  (no public IP) and SSH access is tunneled through IAP, which requires the
  operator to have `roles/iap.tunnelResourceAccessor` and authenticates via
  GCP IAM — mirroring the OpenShift model where SSH is tunneled through the
  K8s API server. When `GCP_USE_IAP=false`, the VM gets an external IP and
  SSH connects directly with trust-on-first-use host-key verification
  (`StrictHostKeyChecking=accept-new`) — the first connection accepts the key
  and subsequent connections within the same run reject changes.
  The script prints a command to remove the external IP afterward.
- GCE VMs are created with `--no-service-account --no-scopes`. The runner
  does not need a Compute Engine service account: operator `gcloud` runs on
  the workstation, and inference auth is GitLab OIDC → WIF. Attaching the
  default Compute SA (`roles/editor`) would expose a stealable OAuth token
  via the metadata server (`169.254.169.254`) to the orchestration container
  (`--network=host`, no L7 egress policy). Existing VMs created without these
  flags should have the SA removed (stop, set-service-account, start) or be
  recreated with `create-gcp-vm.sh`:

  ```bash
  gcloud compute instances stop "${vm}" --project="${GCP_PROJECT}" --zone="${GCP_ZONE}"
  gcloud compute instances set-service-account "${vm}" \
    --project="${GCP_PROJECT}" --zone="${GCP_ZONE}" \
    --no-service-account --no-scopes
  gcloud compute instances start "${vm}" --project="${GCP_PROJECT}" --zone="${GCP_ZONE}"
  ```

- The CA trust bootstrap uses trust-on-first-use (TOFU). For higher assurance,
  provide the CA bundle out-of-band before running setup.sh.
- The OCI CA-injection hook fires for all containers on the host. It only
  copies a CA bundle file and is scoped to the `createRuntime` stage.
- Job containers share the host network namespace (`--network=host`) to reach
  the OpenShell gateway. The gateway binds to `0.0.0.0` (required for the
  Podman compute driver — sandbox containers register via
  `host.containers.internal`). mTLS protects the endpoint. The gateway process
  itself is per-job: `prepare.sh` starts it against a wiped store, `cleanup.sh`
  stops it. A leftover from a killed job is reaped at the next prepare.
- Job containers receive read-only access to the runner's gateway mTLS
  credentials (`~/.config/openshell`). This is required for the fullsend
  agent inside job containers to authenticate to the gateway. Credential
  exposure depends on the runner scope:
  - **Project mode** (`PROJECT_ID`): the runner is scoped to one project by
    `runner_type=project_type` and `locked=true`, so only jobs from that
    project can access these credentials.
  - **Group mode** (`GROUP_ID`): the runner is scoped to the group by
    `runner_type=group_type`, so any project invited into the group tree can
    run tag-matched jobs on this VM and access the mounted gateway credentials.
    **This is a wider trust boundary than project mode** — credential access
    extends from a single project to every project in the group tree. For
    group-scoped runners, consider setting `RUNNER_ACCESS_LEVEL=ref_protected`
    as a compensating control to restrict jobs to protected branches and tags.
  In both modes, access is narrowed by `run_untagged=false` (only jobs tagged
  with the runner's tag are matched) and optionally by `ref_protected`
  (restricting to protected branches/tags). If job-scoped credential minting
  is added to the gateway, this mount should be replaced with short-lived
  per-job tokens.
