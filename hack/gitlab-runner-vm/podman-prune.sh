#!/usr/bin/env bash
# Prune unused rootless Podman containers and images on a GitLab runner VM.
#
# Long-lived runners accumulate superseded job images until the root
# filesystem fills (issue #7663). This script is the ExecStart of the
# systemd --user timer installed by setup.sh.
#
# Safety:
# - Never stops or force-removes a running container.
# - Skips container and image pruning when a job-related container is
#   in-flight (running, created, paused, restarting) so we cannot race
#   prepare.sh's create→start window or contend with an active job.
#   Abandoned image-pull removal (below) still runs. A run that finds the
#   prune lock held (see below) skips everything, that removal included;
#   prepare.sh and cleanup.sh run this script inside the lock, so their
#   runs remove abandoned pulls then.
# - Does not pass -f to podman rmi, so an image that becomes in-use
#   between listing and removal is left alone.
# - Tagged images listed in the keep-file (the warm cache setup.sh
#   pre-pulled) are never removed. FULLSEND_PODMAN_PRUNE_EXTRA_KEEP, when
#   set, protects one additional ref for that invocation only (gateway.sh's
#   prune_unused_podman_storage uses this to protect the job's own image
#   during prepare.sh's pre-pull prune).
# - Images named only by digest (pulled as repo@sha256:..., so neither
#   tagged nor dangling) are removed too (issue #9681). A keep-file or
#   extra-keep entry pinned to the same digest (repo@sha256:... or
#   repo:tag@sha256:...) protects them.
# - Official Fullsend images that a job used recently are kept too (issue
#   #10202): the runner image (ghcr.io/fullsend-ai/fullsend-runner), whose
#   last use prepare.sh records, and the sandbox images
#   (ghcr.io/fullsend-ai/fullsend-sandbox and fullsend-code), whose last use
#   cleanup.sh records from the job's sandbox containers and their create events
#   (record_image_last_used and record_sandbox_images_last_used in
#   gateway.sh). This script keeps the FULLSEND_PODMAN_RETAIN_MAX most
#   recently used of them, of any of the three kinds, that were used within
#   FULLSEND_PODMAN_RETAIN_HOURS. Without this, each job's runner image
#   (~2 GB) and sandbox image (~5 GB) were removed when the job ended and
#   re-pulled by the next job, which could push sandbox creation past its
#   ready timeout. While free space on / stays below LOW_DISK_THRESHOLD_KIB
#   after the other passes, retained images are removed least recently used
#   first, so the disk-exhaustion protection of #7663 still holds.
#   FULLSEND_PODMAN_RETAIN_EXTRA_REPOS lists further image repositories the
#   operator trusts (a project's own sandbox image, say) whose recently used
#   images are recorded and retained the same way, within the same limits
#   (issue #10364).
# - Serializes against prepare.sh's own reclaim-then-pull-then-create window
#   via a well-known flock (see acquire_podman_prune_lock in gateway.sh):
#   this timer-driven run skips entirely, the same as the in-flight skip
#   below, when prepare.sh already holds the lock (review on #7669).
# - Removes abandoned image-pull staging directories
#   (<image copy tmp dir>/container_images*, ~2 GiB for the runner image).
#   A pull killed part-way, for example when a job is cancelled during
#   prepare, leaves its directory behind, and Fedora's tmpfiles rule for
#   them (R! /var/tmp/container_images*) runs only at boot. Only this
#   user's directories in which no file changed for
#   FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN minutes (at least 30, longer than
#   any pull timeout) are removed, so a pull still downloading or stalled is
#   left alone, and so is one find cannot fully check.
#   This runs before the in-flight skip:
#   the age test, not the container state, keeps it safe, and a busy runner
#   almost always has a job in flight.
#
# Idempotent: safe to re-run; a clean host is a no-op.
set -euo pipefail

KEEP_FILE="${FULLSEND_PODMAN_KEEP_IMAGES:-${HOME}/.config/fullsend-gitlab-runner/keep-images}"
# Must match gateway.sh's PODMAN_PRUNE_LOCK_FILE default.
LOCK_FILE="${FULLSEND_PODMAN_PRUNE_LOCK_FILE:-${HOME}/.local/state/fullsend-gitlab-runner/podman-prune.lock}"
# Stopped leftovers older than this may be reaped. prepare.sh's create→start
# window is milliseconds; 30m is well above that and still reclaims images
# held by killed-job containers that cleanup.sh never saw.
CONTAINER_UNTIL="${FULLSEND_PODMAN_PRUNE_UNTIL:-30m}"
# When free space on / falls below this threshold, bypass the CONTAINER_UNTIL
# grace window to reclaim stopped containers and unreferenced images immediately.
LOW_DISK_THRESHOLD_KIB="${FULLSEND_PODMAN_LOW_DISK_KIB-10485760}" # 10 GiB
# Last-use markers, one file per image ID, touched by prepare.sh after a
# verified pull. Must match gateway.sh's IMAGE_LAST_USED_DIR default.
LAST_USED_DIR="${FULLSEND_PODMAN_IMAGE_LAST_USED_DIR:-${HOME}/.local/state/fullsend-gitlab-runner/image-last-used}"
# Keep official Fullsend images used within this many hours, at most
# RETAIN_MAX of them (the most recently used, runner and sandbox images
# counted together). 0 in either disables retention.
RETAIN_HOURS="${FULLSEND_PODMAN_RETAIN_HOURS-24}"
RETAIN_MAX="${FULLSEND_PODMAN_RETAIN_MAX-4}"
# Only images from Fullsend's own repositories, and from the repositories the
# operator lists in FULLSEND_PODMAN_RETAIN_EXTRA_REPOS (added below), are
# retained, so an image from anywhere else cannot hold disk space between
# jobs. Must match gateway.sh's FULLSEND_RETAINED_IMAGE_REPOS;
# gateway_test.sh fails if they differ.
RETAIN_REPOS=(
  "ghcr.io/fullsend-ai/fullsend-runner"
  "ghcr.io/fullsend-ai/fullsend-sandbox"
  "ghcr.io/fullsend-ai/fullsend-code"
)

# Image IDs to retain, most recently used first, and the same IDs as a set.
RETAINED_IDS=()
declare -A RETAINED=()
# "id|ref" for each image name this run kept only because of retention: the
# names removed if low disk space forces an eviction.
RETAINED_REFS=()
# Set by is_retained_ref to the image ID of the ref it matched.
RETAINED_REF_ID=""
# A pull staging directory in which no file changed for this many minutes
# is abandoned. A pull in progress keeps writing the layer it downloads.
# Default only when unset (like the other knobs here): an empty value is
# invalid and skips abandoned-pull removal, as documented.
PULL_TMP_MAX_AGE_MIN="${FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN-60}"
# Lower ages are raised to this. A pull the gateway runs does not hold the
# prune lock, and one that stalls writes nothing; 30 minutes is longer than
# prepare.sh's pull timeout (15 minutes) and the gateway's (10 minutes), so
# a pull that has written nothing for that long is dead, not paused.
PULL_TMP_MIN_AGE_MIN=30

log() { echo "==> $*"; }

# Parse FULLSEND_PODMAN_RETAIN_EXTRA_REPOS ($1): image repositories the
# operator trusts, whose recently used images are recorded and retained like
# Fullsend's own (#10364), for example a project's own sandbox image. Prints
# one repository per line. Entries are separated by whitespace or commas and
# must be plain, fully qualified repositories: a registry host (with a dot or
# a port, or localhost), then a path, with no tag, digest or wildcard. A
# malformed entry makes the whole setting ignored, with a warning on stderr,
# so a typo cannot widen the allowlist and never fails the caller. Must be
# identical in gateway.sh and podman-prune.sh; gateway_test.sh fails if they
# differ.
parse_retain_extra_repos() {
  local value="${1:-}" entry host
  local host_re='[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?'
  local path_re='[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*'
  local -a entries=() repos=()
  IFS=$' \t\n,' read -r -d '' -a entries <<< "${value}" || true
  for entry in "${entries[@]}"; do
    [ -n "${entry}" ] || continue
    host="${entry%%/*}"
    if ! [[ "${entry}" =~ ^${host_re}(\.${host_re})*(:[0-9]+)?(/${path_re})+$ ]] \
      || ! [[ "${host}" == *.* || "${host}" == *:* || "${host}" == localhost ]]; then
      echo "WARN: FULLSEND_PODMAN_RETAIN_EXTRA_REPOS entry '${entry}' is not an image repository such as registry.example.com/team/image; ignoring the setting" >&2
      return 0
    fi
    repos+=("${entry}")
  done
  [ "${#repos[@]}" -eq 0 ] || printf '%s\n' "${repos[@]}"
}

# True when free space on / is below LOW_DISK_THRESHOLD_KIB. Sets FREE_KIB.
# A threshold of 0, empty or non-numeric disables the check.
FREE_KIB=""
low_disk() {
  [ -n "${LOW_DISK_THRESHOLD_KIB}" ] && [ "${LOW_DISK_THRESHOLD_KIB}" -gt 0 ] 2>/dev/null || return 1
  FREE_KIB=$(df -Pk / 2>/dev/null | awk 'NR==2 {print $4}' || true)
  [ -n "${FREE_KIB}" ] && [ "${FREE_KIB}" -lt "${LOW_DISK_THRESHOLD_KIB}" ] 2>/dev/null
}

# True when ref ($1) names an image in one of RETAIN_REPOS (exact match).
ref_in_retain_repos() {
  local ref="$1" repo
  for repo in "${RETAIN_REPOS[@]}"; do
    case "${ref}" in
      "${repo}:"* | "${repo}@"*) return 0 ;;
    esac
  done
  return 1
}

# True when image ID ($1) has a tag or digest name in one of RETAIN_REPOS.
image_in_retain_repos() {
  local ref
  while IFS= read -r ref; do
    [ -n "${ref}" ] || continue
    ref_in_retain_repos "${ref}" && return 0
  done < <(podman image inspect \
    --format '{{range .RepoTags}}{{.}}{{"\n"}}{{end}}{{range .RepoDigests}}{{.}}{{"\n"}}{{end}}' \
    -- "$1" 2>/dev/null || true)
  return 1
}

# Fill RETAINED_IDS/RETAINED from the last-use markers: the RETAIN_MAX most
# recently used image IDs whose marker is newer than RETAIN_HOURS, whose
# image is still present locally, and which has a name in RETAIN_REPOS. A
# marker for a missing image (removed externally, or a moving tag re-pulled
# and the old image pruned) or for an image outside the current RETAIN_REPOS
# (an extra repository removed from, or ignored in,
# FULLSEND_PODMAN_RETAIN_EXTRA_REPOS) is skipped so it cannot take a
# retention slot from a cached image; it is not in RETAINED, so
# forget_unretained_markers drops it.
load_retained_images() {
  local mtime name
  if ! [[ "${RETAIN_HOURS}" =~ ^[0-9]+$ && "${RETAIN_MAX}" =~ ^[0-9]+$ ]] \
    || [ "$((10#${RETAIN_HOURS}))" -eq 0 ] || [ "$((10#${RETAIN_MAX}))" -eq 0 ]; then
    log "recently used image retention disabled (FULLSEND_PODMAN_RETAIN_HOURS=${RETAIN_HOURS}, FULLSEND_PODMAN_RETAIN_MAX=${RETAIN_MAX})"
    return 0
  fi
  [ -d "${LAST_USED_DIR}" ] || return 0
  while read -r mtime name; do
    [ -n "${mtime}" ] || continue
    [[ "${name}" =~ ^[0-9a-f]{64}$ ]] || continue
    podman image exists -- "${name}" >/dev/null 2>&1 || continue
    image_in_retain_repos "${name}" || continue
    [ "${#RETAINED_IDS[@]}" -lt "$((10#${RETAIN_MAX}))" ] || break
    RETAINED_IDS+=("${name}")
    RETAINED["${name}"]=1
  done < <(find "${LAST_USED_DIR}" -maxdepth 1 -type f \
    -mmin "-$((10#${RETAIN_HOURS} * 60))" -printf '%T@ %f\n' 2>/dev/null | sort -rn)
}

# True when ref names an image in one of RETAIN_REPOS whose ID is retained.
is_retained_ref() {
  local ref="$1" id
  [ "${#RETAINED_IDS[@]}" -gt 0 ] || return 1
  ref_in_retain_repos "${ref}" || return 1
  id=$(podman image inspect --format '{{.Id}}' -- "${ref}" 2>/dev/null) || return 1
  id="${id#sha256:}"
  [[ "${id}" =~ ^[0-9a-f]{64}$ ]] || return 1
  [ -n "${RETAINED[${id}]:-}" ] || return 1
  RETAINED_REF_ID="${id}"
}

# True when a runner-* / openshell-* / fs-* container is not already stopped.
# Created-but-not-started counts as in-flight: prepare.sh writes the
# container then starts it, and container prune would delete it in between.
job_in_flight() {
  local name state labels
  while IFS='|' read -r name state labels; do
    [ -n "${name}" ] || continue
    case "${name}" in
      runner-*|openshell-*) ;;
      fs-*)
        case "${labels:-}" in
          *openshell.managed=true*|*openshell.managed:true*) ;;
          *) continue ;;
        esac
        ;;
      *) continue ;;
    esac
    state=$(printf '%s' "${state}" | tr '[:upper:]' '[:lower:]')
    case "${state}" in
      exited|stopped|dead) ;;
      *)
        log "skipping prune: in-flight job container ${name} (${state})"
        return 0
        ;;
    esac
  done < <(podman ps -a --format '{{.Names}}|{{.State}}|{{.Labels}}' 2>/dev/null || true)
  return 1
}

is_keep_ref() {
  local ref="$1" line
  # A caller-supplied extra ref (e.g. prepare.sh protecting the job's own
  # image for its pre-pull invocation) is checked before the persistent
  # keep-file so it applies even on a call with a valid but non-matching
  # keep-file.
  if [ -n "${FULLSEND_PODMAN_PRUNE_EXTRA_KEEP:-}" ] && [ "${ref}" = "${FULLSEND_PODMAN_PRUNE_EXTRA_KEEP}" ]; then
    return 0
  fi
  [ -f "${KEEP_FILE}" ] || return 1
  while IFS= read -r line || [ -n "${line}" ]; do
    case "${line}" in
      ''|\#*) continue ;;
    esac
    if [ "${line}" = "${ref}" ]; then
      return 0
    fi
  done < "${KEEP_FILE}"
  return 1
}

# Remove tagged images that are not in the keep-file. Dangling images are
# handled by `podman image prune`; images in use fail rmi without -f.
prune_unused_tagged_images() {
  local ref
  if [ ! -f "${KEEP_FILE}" ]; then
    log "keep-file ${KEEP_FILE} missing — skipping tagged-image removal"
    return 0
  fi
  while IFS= read -r ref; do
    [ -n "${ref}" ] || continue
    case "${ref}" in
      *'<none>') continue ;;
    esac
    if is_keep_ref "${ref}"; then
      log "keeping ${ref}"
      continue
    fi
    if is_retained_ref "${ref}"; then
      log "keeping recently used ${ref}"
      RETAINED_REFS+=("${RETAINED_REF_ID}|${ref}")
      continue
    fi
    log "removing unused image ${ref}"
    podman rmi -- "${ref}" 2>/dev/null || true
  done < <(podman images --format '{{.Repository}}:{{.Tag}}' 2>/dev/null || true)
}

# True when a keep-file or extra-keep entry is pinned to the digest of ref
# (repo@sha256:...). The digest identifies the image content, so an entry
# such as repo@sha256:... or repo:tag@sha256:... protects the image whatever
# repository name it was pulled under.
is_keep_digest_ref() {
  local ref="$1" digest line
  digest="${ref##*@}"
  [ -n "${digest}" ] && [ "${digest}" != "${ref}" ] || return 1
  case "${FULLSEND_PODMAN_PRUNE_EXTRA_KEEP:-}" in
    *"@${digest}") return 0 ;;
  esac
  [ -f "${KEEP_FILE}" ] || return 1
  while IFS= read -r line || [ -n "${line}" ]; do
    case "${line}" in
      ''|\#*) continue ;;
      *"@${digest}") return 0 ;;
    esac
  done < "${KEEP_FILE}"
  return 1
}

# Remove unused images that have no tag but are still named by digest
# (e.g. pulled as repo@sha256:...). They are not dangling, so `podman image
# prune` keeps them, and the tagged pass skips their <none> tag (issue
# #9681). `podman images` shows a <none> tag only when an image has no
# tagged name, and a dangling image has no RepoDigests, so a <none> row
# with digests is exactly a digest-only image. Each repo@digest name is
# removed without -f: the image goes with its last name, and an image in
# use by a container fails rmi and stays.
prune_unused_digest_only_images() {
  local tag digests ref kept
  local -a refs
  if [ ! -f "${KEEP_FILE}" ]; then
    log "keep-file ${KEEP_FILE} missing — skipping digest-only image removal"
    return 0
  fi
  while IFS='|' read -r tag digests; do
    [ "${tag}" = '<none>' ] || continue
    [ -n "${digests}" ] || continue
    IFS=',' read -r -a refs <<< "${digests}"
    kept=""
    for ref in "${refs[@]}"; do
      [ -n "${ref}" ] || continue
      if is_keep_digest_ref "${ref}"; then
        kept="${ref}"
        break
      fi
    done
    if [ -n "${kept}" ]; then
      log "keeping ${kept}"
      continue
    fi
    for ref in "${refs[@]}"; do
      [ -n "${ref}" ] || continue
      if is_retained_ref "${ref}"; then
        kept="${ref}"
        break
      fi
    done
    if [ -n "${kept}" ]; then
      log "keeping recently used ${kept}"
      # Record every name: the image goes only with its last name.
      for ref in "${refs[@]}"; do
        [ -n "${ref}" ] || continue
        RETAINED_REFS+=("${RETAINED_REF_ID}|${ref}")
      done
      continue
    fi
    for ref in "${refs[@]}"; do
      [ -n "${ref}" ] || continue
      log "removing unused digest-only image ${ref}"
      podman rmi -- "${ref}" 2>/dev/null || true
    done
  done < <(podman images --format '{{.Tag}}|{{range .RepoDigests}}{{.}},{{end}}' 2>/dev/null || true)
}

# While free space on / is still low after the other passes, remove retained
# images least recently used first, re-checking after each, so retention
# never holds disk space the runner needs (#7663). Without -f, an image in
# use stays. The marker of an image that is gone is dropped.
evict_retained_images_if_low_disk() {
  local i id entry evicted
  [ "${#RETAINED_REFS[@]}" -gt 0 ] || return 0
  for ((i = ${#RETAINED_IDS[@]} - 1; i >= 0; i--)); do
    low_disk || return 0
    id="${RETAINED_IDS[i]}"
    evicted=0
    for entry in "${RETAINED_REFS[@]}"; do
      [ "${entry%%|*}" = "${id}" ] || continue
      log "low disk space on / (${FREE_KIB} KiB < ${LOW_DISK_THRESHOLD_KIB} KiB) — removing least recently used image ${entry#*|}"
      podman rmi -- "${entry#*|}" 2>/dev/null || true
      evicted=1
    done
    # Drop the marker only once the image is really gone: an image pinned by
    # a container survives rmi (no -f) and keeps its retention eligibility.
    if [ "${evicted}" -eq 1 ] && ! podman image exists -- "${id}" >/dev/null 2>&1; then
      rm -f -- "${LAST_USED_DIR:?}/${id}"
    fi
  done
}

# Drop last-use markers that no longer retain anything (older than the
# window, beyond RETAIN_MAX, or retention disabled) so they cannot pile up.
forget_unretained_markers() {
  local f name
  [ -d "${LAST_USED_DIR}" ] || return 0
  for f in "${LAST_USED_DIR}"/*; do
    [ -f "${f}" ] || continue
    name="${f##*/}"
    [[ "${name}" =~ ^[0-9a-f]{64}$ ]] || continue
    [ -n "${RETAINED[${name}]:-}" ] || rm -f -- "${f}"
  done
}

# Remove this user's abandoned pull staging directories under Podman's image
# copy tmp dir (podman info's ImageCopyTmpDir, /var/tmp by default;
# FULLSEND_PODMAN_PULL_TMP_DIR overrides it). A directory counts as
# abandoned only when no file anywhere in it changed in the last
# PULL_TMP_MAX_AGE_MIN minutes.
prune_abandoned_pulls() {
  local tmp_dir dir recent find_rc list_file err_file list_rc
  if ! [[ "${PULL_TMP_MAX_AGE_MIN}" =~ ^[1-9][0-9]*$ ]]; then
    log "FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN must be a positive integer (got: ${PULL_TMP_MAX_AGE_MIN}) — skipping abandoned-pull removal"
    return 0
  fi
  if [ "$((10#${PULL_TMP_MAX_AGE_MIN}))" -lt "${PULL_TMP_MIN_AGE_MIN}" ]; then
    log "FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN=${PULL_TMP_MAX_AGE_MIN} is below ${PULL_TMP_MIN_AGE_MIN} — using ${PULL_TMP_MIN_AGE_MIN} so a stalled pull is not removed"
    PULL_TMP_MAX_AGE_MIN="${PULL_TMP_MIN_AGE_MIN}"
  fi
  # FULLSEND_PODMAN_PULL_TMP_DIR comes only from the runner user's own
  # environment (the timer unit, or the executor hooks' shell), the same
  # trust as any other setting here.
  tmp_dir="${FULLSEND_PODMAN_PULL_TMP_DIR:-}"
  if [ -z "${tmp_dir}" ]; then
    # Discarding stderr is safe: a failed `podman info` leaves tmp_dir
    # empty, which falls back to /var/tmp just below.
    tmp_dir=$(podman info --format '{{.Store.ImageCopyTmpDir}}' 2>/dev/null || true)
  fi
  tmp_dir="${tmp_dir:-/var/tmp}"
  [ -d "${tmp_dir}" ] || return 0
  # Scan and remove under the resolved path, so a value with .. or a
  # symlink in it is logged as the directory it really names.
  local resolved
  if ! resolved=$(realpath -e -- "${tmp_dir}" 2>&1); then
    log "could not resolve ${tmp_dir} (${resolved}) — skipping abandoned-pull removal"
    return 0
  fi
  if [ "${resolved}" != "${tmp_dir}" ]; then
    log "abandoned-pull directory ${tmp_dir} resolves to ${resolved}"
  fi
  tmp_dir="${resolved}"
  # List the candidates into a file first, so a scan that fails (an
  # unreadable staging root, say) is reported instead of looking like a scan
  # that found nothing. Entries listed before the failure are still checked.
  list_file=$(mktemp) || return 0
  err_file=$(mktemp) || { rm -f "${list_file}"; return 0; }
  list_rc=0
  find "${tmp_dir}" -mindepth 1 -maxdepth 1 -type d -name 'container_images*' \
    -user "$(id -u)" -print0 >"${list_file}" 2>"${err_file}" || list_rc=$?
  if [ "${list_rc}" -ne 0 ]; then
    log "could not fully list ${tmp_dir} for abandoned pulls (find exit ${list_rc}): $(head -c 200 "${err_file}" | tr '\n' ' ')"
  fi
  while IFS= read -r -d '' dir; do
    # A find that fails part-way (an unreadable subdirectory, say) may have
    # missed a recent file, so its empty answer proves nothing: keep the
    # directory rather than treat it as abandoned. Its stderr is discarded
    # because that failure is acted on through find_rc, not its message.
    find_rc=0
    recent=$(find "${dir}" -mmin "-${PULL_TMP_MAX_AGE_MIN}" -print -quit 2>/dev/null) || find_rc=$?
    if [ "${find_rc}" -ne 0 ]; then
      log "keeping ${dir}: could not check it for recent changes (find exit ${find_rc})"
      continue
    fi
    if [ -n "${recent}" ]; then
      log "keeping ${dir}: changed in the last ${PULL_TMP_MAX_AGE_MIN}m (pull in progress?)"
      continue
    fi
    log "removing abandoned image pull ${dir}"
    rm -rf -- "${dir}" || log "could not fully remove ${dir}"
  done <"${list_file}"
  rm -f "${list_file}" "${err_file}"
}

if ! command -v podman >/dev/null 2>&1; then
  echo "ERROR: podman not found in PATH" >&2
  exit 1
fi

# FULLSEND_PODMAN_PRUNE_LOCK_HELD means a caller (prepare.sh, via
# gateway.sh's acquire_podman_prune_lock) already serialized this
# invocation as part of its own critical section — trust it rather than
# also flocking here, which a child process doing independently would see
# as unavailable (the caller holds it) and skip a prune the caller wants to
# run. Anyone else (in practice, only the hourly timer's direct ExecStart)
# takes the lock itself, non-blocking, and skips the whole run if another
# holder (prepare.sh or cleanup.sh's own prune) already has it.
if [ -z "${FULLSEND_PODMAN_PRUNE_LOCK_HELD:-}" ]; then
  mkdir -p "$(dirname "${LOCK_FILE}")"
  exec {PODMAN_PRUNE_OWN_LOCK_FD}>"${LOCK_FILE}"
  if ! flock -n "${PODMAN_PRUNE_OWN_LOCK_FD}"; then
    log "skipping prune: lock held by another prune/prepare run"
    exit 0
  fi
fi

log "removing abandoned image pulls (no change in ${PULL_TMP_MAX_AGE_MIN}m)"
prune_abandoned_pulls

if job_in_flight; then
  exit 0
fi

if low_disk; then
  log "low disk space on / (${FREE_KIB} KiB < ${LOW_DISK_THRESHOLD_KIB} KiB) — bypassing ${CONTAINER_UNTIL} grace window for aggressive reclamation"
  CONTAINER_UNTIL="0s"
fi

log "pruning stopped containers older than ${CONTAINER_UNTIL}"
podman container prune -f --filter "until=${CONTAINER_UNTIL}" || true

log "pruning dangling images"
podman image prune -f || true

# Repositories the operator trusts on top of Fullsend's own (#10364). They
# share RETAIN_MAX, RETAIN_HOURS and low-disk eviction with the built-in
# ones. A malformed setting is ignored with a warning (see
# parse_retain_extra_repos), so only Fullsend's images are retained then.
mapfile -t RETAIN_EXTRA_REPOS < <(parse_retain_extra_repos "${FULLSEND_PODMAN_RETAIN_EXTRA_REPOS:-}")
if [ "${#RETAIN_EXTRA_REPOS[@]}" -gt 0 ]; then
  log "also retaining recently used images from FULLSEND_PODMAN_RETAIN_EXTRA_REPOS: ${RETAIN_EXTRA_REPOS[*]}"
  RETAIN_REPOS+=("${RETAIN_EXTRA_REPOS[@]}")
fi

# After the dangling prune, so a marker whose image was just removed (an old
# image whose moving tag was re-pulled) no longer counts as present.
load_retained_images

log "pruning unused tagged images (preserving keep-file and recently used Fullsend images)"
prune_unused_tagged_images

log "pruning unused digest-only images (preserving keep-file and recently used Fullsend images)"
prune_unused_digest_only_images

evict_retained_images_if_low_disk
forget_unretained_markers

log "podman prune complete"
