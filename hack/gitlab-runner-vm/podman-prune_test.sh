#!/usr/bin/env bash
# podman-prune_test.sh — Tests for podman-prune.sh (in-flight skip, keep-list,
# dangling vs tagged vs digest-only removal) and for setup.sh installing the
# timer.
#
# Run from the repo root:
#   bash hack/gitlab-runner-vm/podman-prune_test.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PRUNE="${SCRIPT_DIR}/podman-prune.sh"
SETUP="${SCRIPT_DIR}/setup.sh"
CREATE_GCP="${SCRIPT_DIR}/create-gcp-vm.sh"
CREATE_OCP="${SCRIPT_DIR}/create-openshift-vm.sh"
FAILURES=0

pass() { echo "ok       $*"; }
fail() {
  echo "FAIL     $*" >&2
  FAILURES=$((FAILURES + 1))
}

FAKE_HOME=$(mktemp -d)
SHIM_DIR=$(mktemp -d)
trap 'rm -rf "${FAKE_HOME}" "${SHIM_DIR}"' EXIT
export HOME="${FAKE_HOME}"
export PATH="${SHIM_DIR}:${PATH}"

PODMAN_LOG="${SHIM_DIR}/podman.log"
PS_A_FILE="${SHIM_DIR}/ps-a.txt"
IMAGES_FILE="${SHIM_DIR}/images.txt"
# `podman images` output for the digest-only pass ('{{.Tag}}|<RepoDigests>,').
DIGEST_IMAGES_FILE="${SHIM_DIR}/images-digests.txt"
# Refs the stub's `podman rmi` refuses (image in use by a container).
IN_USE_FILE="${SHIM_DIR}/in-use.txt"
# "<ref> <image id>" lines answered by the stub's `podman image inspect`.
IMAGE_IDS_FILE="${SHIM_DIR}/image-ids.txt"
# Free KiB the df stub reports; a successful rmi sets it to DF_FREED_KIB
# when that is set (simulating the space the removal frees).
DF_FREE_FILE="${SHIM_DIR}/df-free.txt"
KEEP_FILE="${FAKE_HOME}/.config/fullsend-gitlab-runner/keep-images"
LAST_USED_DIR="${FAKE_HOME}/.local/state/fullsend-gitlab-runner/image-last-used"
export PODMAN_LOG PS_A_FILE IMAGES_FILE DIGEST_IMAGES_FILE IN_USE_FILE \
  IMAGE_IDS_FILE DF_FREE_FILE

mkdir -p "${FAKE_HOME}/.config/fullsend-gitlab-runner"
# Image-pull staging dir for the abandoned-pull cases. Exported for the whole
# suite, so every invocation of the prune (run_prune or a direct
# `bash "${PRUNE}"`) scans this directory and never the real /var/tmp. Only
# the podman-info discovery case unsets it, and points PULL_TMP_INFO here.
PULL_TMP_DIR="${FAKE_HOME}/pull-tmp"
mkdir -p "${PULL_TMP_DIR}"
export FULLSEND_PODMAN_PULL_TMP_DIR="${PULL_TMP_DIR}"

write_podman_stub() {
  cat > "${SHIM_DIR}/podman" <<'STUB'
#!/bin/sh
echo "$@" >> "${PODMAN_LOG}"
# First non-option argument is the podman command.
cmd=""
for a in "$@"; do
  case "$a" in
    -*) ;;
    *)
      if [ -z "$cmd" ]; then cmd="$a"; fi
      ;;
  esac
done
case "$cmd" in
  ps)
    cat "${PS_A_FILE}"
    exit 0
    ;;
  images)
    case "$*" in
      *RepoDigests*) cat "${DIGEST_IMAGES_FILE}" ;;
      *) cat "${IMAGES_FILE}" ;;
    esac
    exit 0
    ;;
  rmi)
    # Without -f, podman refuses to remove an image a container uses.
    for a in "$@"; do last="$a"; done
    if grep -Fxq -- "$last" "${IN_USE_FILE}"; then
      echo "Error: image used by container" >&2
      exit 2
    fi
    if [ -n "${DF_FREED_KIB:-}" ]; then
      echo "${DF_FREED_KIB}" > "${DF_FREE_FILE}"
    fi
    # A removed ref no longer maps to an image ID (`image exists` then fails).
    awk -v r="$last" '$1 != r' "${IMAGE_IDS_FILE}" > "${IMAGE_IDS_FILE}.new" 2>/dev/null \
      && mv "${IMAGE_IDS_FILE}.new" "${IMAGE_IDS_FILE}"
    exit 0
    ;;
  image)
    if [ "$2" = exists ]; then
      # An image exists when some ref in the id file maps to the given ID.
      for a in "$@"; do last="$a"; done
      awk -v i="$last" '{sub(/^sha256:/, "", $2)} $2 == i {f=1} END {exit !f}' \
        "${IMAGE_IDS_FILE}" 2>/dev/null
      exit $?
    fi
    if [ "$2" = inspect ]; then
      for a in "$@"; do last="$a"; done
      case "$*" in
        *RepoTags*)
          # Every name of the given image ID, one per line.
          awk -v i="$last" '{id=$2; sub(/^sha256:/, "", id)} id == i {print $1}' \
            "${IMAGE_IDS_FILE}" 2>/dev/null
          exit 0
          ;;
      esac
      id=$(awk -v r="$last" '$1 == r {print $2}' "${IMAGE_IDS_FILE}" 2>/dev/null)
      if [ -z "$id" ]; then
        echo "Error: $last: image not known" >&2
        exit 125
      fi
      echo "$id"
    fi
    exit 0
    ;;
  container)
    exit 0
    ;;
  info)
    printf '%s\n' "${PULL_TMP_INFO:-}"
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
STUB
  chmod +x "${SHIM_DIR}/podman"
}

reset_prune_fixtures() {
  : > "${PODMAN_LOG}"
  : > "${PS_A_FILE}"
  : > "${IMAGES_FILE}"
  : > "${DIGEST_IMAGES_FILE}"
  : > "${IN_USE_FILE}"
  : > "${IMAGE_IDS_FILE}"
  rm -rf "${LAST_USED_DIR:?}"
  cat > "${KEEP_FILE}" <<'KEEP'
# warm cache
ghcr.io/fullsend-ai/fullsend-runner:v1
ghcr.io/nvidia/openshell/supervisor:0.1.1
KEEP
}

run_prune() {
  RUN_PRUNE_RC=0
  RUN_PRUNE_OUT=$(
    FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" \
    FULLSEND_PODMAN_LOW_DISK_KIB="${FULLSEND_PODMAN_LOW_DISK_KIB-0}" \
    bash "${PRUNE}"
  ) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
}

logged() {
  grep -Fq "$1" "${PODMAN_LOG}"
}

echo "== static contracts =="
if grep -Eq 'Idempotent: safe to re-run' "${PRUNE}"; then
  pass "podman-prune.sh carries an idempotency contract comment"
else
  fail "podman-prune.sh missing idempotency contract comment"
fi

if grep -Eq 'podman (stop|rm -f|rmi -f|system prune)' "${PRUNE}"; then
  fail "podman-prune.sh must not stop containers or force-remove images"
else
  pass "podman-prune.sh never stops containers or force-removes images"
fi

if grep -Fq 'install_podman_prune' "${SETUP}" \
  && grep -Fq 'fullsend-podman-prune.timer' "${SETUP}"; then
  pass "setup.sh installs fullsend-podman-prune.timer"
else
  fail "setup.sh missing install_podman_prune / fullsend-podman-prune.timer"
fi

if grep -Fq 'enable --now fullsend-podman-prune.timer' "${SETUP}"; then
  pass "setup.sh enables the prune timer"
else
  fail "setup.sh does not enable --now fullsend-podman-prune.timer"
fi

if grep -Fq 'keep-images' "${SETUP}"; then
  pass "setup.sh writes a prune keep-images file"
else
  fail "setup.sh does not write the prune keep-images file"
fi

if grep -Fq 'podman-prune.sh' "${CREATE_GCP}" \
  && grep -Fq 'podman-prune.sh' "${CREATE_OCP}"; then
  pass "both create scripts copy and checksum podman-prune.sh"
else
  fail "create scripts missing podman-prune.sh in copy/checksum lists"
fi

PREPARE="${SCRIPT_DIR}/executor/prepare.sh"
CLEANUP="${SCRIPT_DIR}/executor/cleanup.sh"
GATEWAY="${SCRIPT_DIR}/executor/gateway.sh"
if grep -Fq 'prune_unused_podman_storage' "${GATEWAY}" \
  && grep -Fq 'prune_unused_podman_storage' "${PREPARE}" \
  && grep -Fq 'prune_unused_podman_storage' "${CLEANUP}"; then
  pass "prepare.sh and cleanup.sh call prune_unused_podman_storage"
else
  fail "prepare.sh/cleanup.sh/gateway.sh missing prune_unused_podman_storage"
fi

if grep -Fq 'acquire_podman_prune_lock' "${GATEWAY}" \
  && grep -Fq 'release_podman_prune_lock' "${GATEWAY}" \
  && grep -Fq 'acquire_podman_prune_lock' "${PREPARE}" \
  && grep -Fq 'release_podman_prune_lock' "${PREPARE}"; then
  pass "prepare.sh serializes prune+pull+create via gateway.sh's lock helpers"
else
  fail "prepare.sh/gateway.sh missing acquire_podman_prune_lock/release_podman_prune_lock"
fi

if grep -Fq 'TimeoutStartSec=infinity' "${SETUP}"; then
  pass "fullsend-podman-prune.service does not inherit the systemd manager's default start timeout"
else
  fail "fullsend-podman-prune.service missing TimeoutStartSec=infinity"
fi

echo "== in-flight skip =="
write_podman_stub
reset_prune_fixtures
printf 'runner-42|running\n' > "${PS_A_FILE}"
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "in-flight running container should skip with rc=0 (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif logged 'container prune' || logged 'image prune' || logged 'rmi'; then
  fail "in-flight running container still pruned: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'skipping prune: in-flight job container runner-42'; then
  pass "running runner-* container skips prune"
else
  fail "running runner-* did not report skip: ${RUN_PRUNE_OUT}"
fi

reset_prune_fixtures
printf 'openshell-abc|running\n' > "${PS_A_FILE}"
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "in-flight openshell container should skip with rc=0 (rc=${RUN_PRUNE_RC})"
elif logged 'container prune' || logged 'rmi'; then
  fail "in-flight openshell container still pruned: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'openshell-abc'; then
  pass "running openshell-* container skips prune"
else
  fail "running openshell-* did not report skip: ${RUN_PRUNE_OUT}"
fi

reset_prune_fixtures
printf 'fs-agent-42|running|openshell.managed=true\n' > "${PS_A_FILE}"
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "in-flight fs-* container should skip with rc=0 (rc=${RUN_PRUNE_RC})"
elif logged 'container prune' || logged 'rmi'; then
  fail "in-flight fs-* container still pruned: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'fs-agent-42'; then
  pass "running fs-* container skips prune"
else
  fail "running fs-* did not report skip: ${RUN_PRUNE_OUT}"
fi

reset_prune_fixtures
printf 'fs-agent-43|created|openshell.managed=true\n' > "${PS_A_FILE}"
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "created fs-* should skip with rc=0 (rc=${RUN_PRUNE_RC})"
elif logged 'container prune' || logged 'rmi'; then
  fail "created fs-* still pruned (would race prepare.sh): $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'fs-agent-43 (created)'; then
  pass "created fs-* container skips prune (prepare.sh create→start race)"
else
  fail "created fs-* did not report skip: ${RUN_PRUNE_OUT}"
fi

reset_prune_fixtures
printf 'fs-other|running\n' > "${PS_A_FILE}"
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "unrelated fs-* container should not fail (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'skipping prune'; then
  fail "unrelated fs-* container without openshell.managed=true skipped prune: ${RUN_PRUNE_OUT}"
elif logged 'container prune'; then
  pass "unrelated running fs-* container without openshell.managed=true does not skip prune"
else
  fail "unrelated fs-* container without openshell.managed=true path did not prune: $(tr '\n' '|' < "${PODMAN_LOG}")"
fi

reset_prune_fixtures
printf 'runner-7|created\n' > "${PS_A_FILE}"
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "created runner-* should skip with rc=0 (rc=${RUN_PRUNE_RC})"
elif logged 'container prune' || logged 'rmi'; then
  fail "created runner-* still pruned (would race prepare.sh): $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'runner-7 (created)'; then
  pass "created runner-* container skips prune (prepare.sh create→start race)"
else
  fail "created runner-* did not report skip: ${RUN_PRUNE_OUT}"
fi

echo "== idle prune =="
reset_prune_fixtures
printf 'runner-9|exited\n' > "${PS_A_FILE}"
cat > "${IMAGES_FILE}" <<'IMAGES'
ghcr.io/fullsend-ai/fullsend-runner:v1
ghcr.io/fullsend-ai/fullsend-runner:old
<none>:<none>
ghcr.io/nvidia/openshell/supervisor:0.1.1
ghcr.io/nvidia/openshell/supervisor:0.0.116
IMAGES
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "idle prune should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! logged 'container prune -f --filter until=30m'; then
  fail "idle prune did not prune old stopped containers: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged 'image prune -f'; then
  fail "idle prune did not prune dangling images: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged 'rmi -- ghcr.io/fullsend-ai/fullsend-runner:old'; then
  fail "idle prune did not rmi superseded tagged image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged 'rmi -- ghcr.io/nvidia/openshell/supervisor:0.0.116'; then
  fail "idle prune did not rmi the pre-0.1 supervisor: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged 'rmi -- ghcr.io/fullsend-ai/fullsend-runner:v1' \
  || logged 'rmi -- ghcr.io/nvidia/openshell/supervisor:0.1.1'; then
  fail "idle prune removed a keep-list image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged 'rmi -- <none>:<none>' || logged 'rmi -- sha256:ccc'; then
  fail "idle prune rmi'd a dangling image (image prune should handle those)"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'keeping ghcr.io/fullsend-ai/fullsend-runner:v1' \
  && printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'removing unused image ghcr.io/fullsend-ai/fullsend-runner:old'; then
  pass "idle prune removes superseded images and preserves the warm cache"
else
  fail "idle prune output mismatch: ${RUN_PRUNE_OUT}"
fi

echo "== digest-only images =="
# Pulled by digest: no tag, a RepoDigests entry, not dangling (issue #9681).
reset_prune_fixtures
: > "${PS_A_FILE}"
printf 'registry.example.com/pinned@sha256:2222\n' >> "${KEEP_FILE}"
cat > "${IMAGES_FILE}" <<'IMAGES'
ghcr.io/fullsend-ai/fullsend-runner:v1
ghcr.io/fullsend-ai/fullsend-runner:old
registry.example.com/inuse:<none>
registry.example.com/unused:<none>
registry.example.com/pinned:<none>
<none>:<none>
IMAGES
cat > "${DIGEST_IMAGES_FILE}" <<'IMAGES'
v1|ghcr.io/fullsend-ai/fullsend-runner@sha256:aaaa,
old|ghcr.io/fullsend-ai/fullsend-runner@sha256:bbbb,
<none>|registry.example.com/inuse@sha256:3333,
<none>|registry.example.com/unused@sha256:1111,mirror.example.com/unused@sha256:1111,
<none>|registry.example.com/pinned@sha256:2222,
<none>|
IMAGES
printf 'registry.example.com/inuse@sha256:3333\n' > "${IN_USE_FILE}"
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "digest-only prune should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! logged 'rmi -- registry.example.com/unused@sha256:1111' \
  || ! logged 'rmi -- mirror.example.com/unused@sha256:1111'; then
  fail "unused digest-only image not removed by each digest ref: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'removing unused digest-only image registry.example.com/unused@sha256:1111'; then
  pass "unused digest-only image (no tag, RepoDigests, not dangling) is removed"
else
  fail "digest-only prune output mismatch: ${RUN_PRUNE_OUT}"
fi

if logged 'rmi -- registry.example.com/pinned@sha256:2222'; then
  fail "digest-only image pinned in the keep-file was removed: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'keeping registry.example.com/pinned@sha256:2222'; then
  pass "keep-file entry pinned by digest protects a digest-only image"
else
  fail "digest-pinned keep entry output mismatch: ${RUN_PRUNE_OUT}"
fi

if logged 'rmi -f' || logged 'rmi --force'; then
  fail "digest-only prune force-removed an image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged 'rmi -- registry.example.com/inuse@sha256:3333' \
  && logged 'rmi -- registry.example.com/unused@sha256:1111'; then
  pass "in-use digest-only image is left to rmi without -f and the run continues"
else
  fail "in-use digest-only image path mismatch: $(tr '\n' '|' < "${PODMAN_LOG}")"
fi

if ! logged 'rmi -- ghcr.io/fullsend-ai/fullsend-runner:old'; then
  fail "tagged unused image no longer removed: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged 'rmi -- ghcr.io/fullsend-ai/fullsend-runner@sha256' \
  || logged 'rmi -- <none>' || logged 'rmi -- ,' || grep -Eq '^rmi --$' "${PODMAN_LOG}"; then
  fail "digest-only pass touched a tagged or dangling image: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "digest-only pass leaves tagged and dangling images to their own passes"
fi

reset_prune_fixtures
: > "${PS_A_FILE}"
cat > "${DIGEST_IMAGES_FILE}" <<'IMAGES'
<none>|mirror.example.com/job@sha256:4444,
IMAGES
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(
  FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" \
  FULLSEND_PODMAN_PRUNE_EXTRA_KEEP="registry.example.com/job:1.0@sha256:4444" \
  bash "${PRUNE}"
) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "digest extra keep-ref run should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif logged 'rmi'; then
  fail "digest-pinned extra keep-ref did not protect the image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'keeping mirror.example.com/job@sha256:4444'; then
  pass "FULLSEND_PODMAN_PRUNE_EXTRA_KEEP pinned by digest protects a digest-only image"
else
  fail "digest extra keep-ref output mismatch: ${RUN_PRUNE_OUT}"
fi

echo "== missing keep-file =="
reset_prune_fixtures
rm -f "${KEEP_FILE}"
: > "${PS_A_FILE}"
cat > "${IMAGES_FILE}" <<'IMAGES'
ghcr.io/fullsend-ai/fullsend-runner:v1
IMAGES
cat > "${DIGEST_IMAGES_FILE}" <<'IMAGES'
<none>|registry.example.com/unused@sha256:1111,
IMAGES
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "missing keep-file should still dangling-prune (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif logged 'rmi'; then
  fail "missing keep-file still rmi'd tagged images: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged 'image prune -f' \
  && printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'keep-file'; then
  pass "missing keep-file skips tagged rmi and still prunes dangling images"
else
  fail "missing keep-file path mismatch: ${RUN_PRUNE_OUT} log=$(tr '\n' '|' < "${PODMAN_LOG}")"
fi

echo "== extra keep-ref protects the job's own image =="
reset_prune_fixtures
: > "${PS_A_FILE}"
cat > "${IMAGES_FILE}" <<'IMAGES'
ghcr.io/fullsend-ai/fullsend-runner:v1
registry.example.com/job:latest
ghcr.io/nvidia/openshell/supervisor:0.1.1
IMAGES
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(
  FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" \
  FULLSEND_PODMAN_PRUNE_EXTRA_KEEP="registry.example.com/job:latest" \
  bash "${PRUNE}"
) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "extra keep-ref run should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif logged 'rmi -- registry.example.com/job:latest'; then
  fail "extra keep-ref did not protect the job's own image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'keeping registry.example.com/job:latest'; then
  pass "FULLSEND_PODMAN_PRUNE_EXTRA_KEEP protects a ref not in the keep-file"
else
  fail "extra keep-ref output mismatch: ${RUN_PRUNE_OUT}"
fi

echo "== unrelated running container does not skip =="
reset_prune_fixtures
printf 'buildkit|running\n' > "${PS_A_FILE}"
cat > "${IMAGES_FILE}" <<'IMAGES'
ghcr.io/fullsend-ai/fullsend-runner:old
IMAGES
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "unrelated container should not skip (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'skipping prune'; then
  fail "unrelated container skipped prune: ${RUN_PRUNE_OUT}"
elif logged 'container prune -f --filter until=30m'; then
  pass "unrelated running container does not skip prune"
else
  fail "unrelated container path did not prune: $(tr '\n' '|' < "${PODMAN_LOG}")"
fi

echo "== low-disk emergency reclamation =="
reset_prune_fixtures
printf 'runner-9|exited\n' > "${PS_A_FILE}"
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(
  FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" \
  FULLSEND_PODMAN_LOW_DISK_KIB=999999999999 \
  bash "${PRUNE}"
) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "low-disk prune should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! logged 'container prune -f --filter until=0s'; then
  fail "low-disk prune did not bypass CONTAINER_UNTIL window (until=0s): $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'low disk space on /'; then
  fail "low-disk prune did not log warning message: ${RUN_PRUNE_OUT}"
else
  pass "low disk space bypasses CONTAINER_UNTIL grace window with until=0s"
fi

reset_prune_fixtures
printf 'runner-9|exited\n' > "${PS_A_FILE}"
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(
  FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" \
  FULLSEND_PODMAN_LOW_DISK_KIB=0 \
  bash "${PRUNE}"
) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "disabled low-disk threshold should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! logged 'container prune -f --filter until=30m'; then
  fail "disabled low-disk threshold did not retain 30m window: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'low disk space on /'; then
  fail "disabled low-disk threshold should not log low disk warning: ${RUN_PRUNE_OUT}"
else
  pass "FULLSEND_PODMAN_LOW_DISK_KIB=0 disables low-disk bypass (retains until=30m)"
fi

reset_prune_fixtures
printf 'runner-9|exited\n' > "${PS_A_FILE}"
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(
  FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" \
  FULLSEND_PODMAN_LOW_DISK_KIB=invalid \
  bash "${PRUNE}"
) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "non-numeric low-disk threshold should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! logged 'container prune -f --filter until=30m'; then
  fail "non-numeric low-disk threshold did not retain 30m window: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'low disk space on /'; then
  fail "non-numeric low-disk threshold should not log low disk warning: ${RUN_PRUNE_OUT}"
else
  pass "non-numeric FULLSEND_PODMAN_LOW_DISK_KIB safely falls back (retains until=30m)"
fi

reset_prune_fixtures
printf 'runner-9|exited\n' > "${PS_A_FILE}"
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(
  FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" \
  FULLSEND_PODMAN_LOW_DISK_KIB="" \
  bash "${PRUNE}"
) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "empty low-disk threshold should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! logged 'container prune -f --filter until=30m'; then
  fail "empty low-disk threshold did not retain 30m window: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'low disk space on /'; then
  fail "empty low-disk threshold should not log low disk warning: ${RUN_PRUNE_OUT}"
else
  pass "FULLSEND_PODMAN_LOW_DISK_KIB=\"\" disables low-disk bypass (retains until=30m)"
fi

echo "== lock held by prepare.sh skips the timer's run =="
reset_prune_fixtures
: > "${PS_A_FILE}"
LOCK_DIR="${FAKE_HOME}/.local/state/fullsend-gitlab-runner"
mkdir -p "${LOCK_DIR}"
LOCK_FILE="${LOCK_DIR}/podman-prune.lock"
(
  exec 9>"${LOCK_FILE}"
  flock -x 9
  sleep 2
) &
HOLDER_PID=$!
sleep 0.3
run_prune
wait "${HOLDER_PID}"
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "run held by another lock holder should skip with rc=0 (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif logged 'container prune' || logged 'image prune' || logged 'rmi'; then
  fail "prune ran while another process held the lock: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'skipping prune: lock held'; then
  pass "a lock held by another process (e.g. prepare.sh) skips the timer's run"
else
  fail "held-lock run did not report skip: ${RUN_PRUNE_OUT}"
fi

echo "== FULLSEND_PODMAN_PRUNE_LOCK_HELD trusts an already-serialized caller =="
reset_prune_fixtures
printf 'runner-9|exited\n' > "${PS_A_FILE}"
cat > "${IMAGES_FILE}" <<'IMAGES'
ghcr.io/fullsend-ai/fullsend-runner:old
IMAGES
(
  exec 9>"${LOCK_FILE}"
  flock -x 9
  sleep 2
) &
HOLDER_PID=$!
sleep 0.3
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(
  FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" \
  FULLSEND_PODMAN_PRUNE_LOCK_HELD=1 \
  bash "${PRUNE}"
) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
wait "${HOLDER_PID}"
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "FULLSEND_PODMAN_PRUNE_LOCK_HELD run should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! logged 'image prune -f'; then
  fail "FULLSEND_PODMAN_PRUNE_LOCK_HELD still skipped instead of trusting the caller: ${RUN_PRUNE_OUT}"
else
  pass "FULLSEND_PODMAN_PRUNE_LOCK_HELD bypasses the self-lock for a caller that already holds it"
fi

echo "== recently used runner images are retained (#10202) =="
ID_NEW=$(printf 'a%.0s' $(seq 1 64))
ID_MID=$(printf 'b%.0s' $(seq 1 64))
ID_OLD=$(printf 'c%.0s' $(seq 1 64))
ID_STALE=$(printf 'd%.0s' $(seq 1 64))
ID_OTHER=$(printf 'e%.0s' $(seq 1 64))
ID_DIGEST=$(printf 'f%.0s' $(seq 1 64))
ID_ORPHAN=$(printf '1%.0s' $(seq 1 64))
RUNNER="ghcr.io/fullsend-ai/fullsend-runner"

# mark_used <image id> <touch -d date>: a last-use marker as prepare.sh writes.
mark_used() {
  mkdir -p "${LAST_USED_DIR}"
  touch -d "$2" "${LAST_USED_DIR}/$1"
}

drop_marker() {
  rm -f -- "${LAST_USED_DIR:?}/${1:?}"
}

# run_prune_env <VAR=value>...: run_prune with extra environment.
run_prune_env() {
  RUN_PRUNE_RC=0
  RUN_PRUNE_OUT=$(
    env FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" \
      FULLSEND_PODMAN_LOW_DISK_KIB=0 "$@" bash "${PRUNE}"
  ) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
}

retention_fixture() {
  reset_prune_fixtures
  : > "${PS_A_FILE}"
  cat > "${IMAGES_FILE}" <<IMAGES
${RUNNER}:v1
${RUNNER}:0.58.0
${RUNNER}:0.57.1
${RUNNER}:0.56.1
${RUNNER}:0.55.0
registry.example.com/other:1
ghcr.io/nvidia/openshell/supervisor:0.1.1
IMAGES
  cat > "${IMAGE_IDS_FILE}" <<IDS
${RUNNER}:0.58.0 ${ID_NEW}
${RUNNER}:0.57.1 ${ID_MID}
${RUNNER}:0.56.1 ${ID_OLD}
${RUNNER}:0.55.0 ${ID_STALE}
registry.example.com/other:1 sha256:${ID_OTHER}
IDS
  mark_used "${ID_NEW}" '10 minutes ago'
  mark_used "${ID_MID}" '1 hour ago'
  mark_used "${ID_OLD}" '2 hours ago'
  mark_used "${ID_STALE}" '2 days ago'
  mark_used "${ID_OTHER}" '5 minutes ago'
}

retention_fixture
run_prune_env
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "retention prune should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif logged "rmi -- ${RUNNER}:0.58.0" || logged "rmi -- ${RUNNER}:0.57.1" \
  || logged "rmi -- ${RUNNER}:0.56.1"; then
  fail "a runner image used within the window was removed: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq "keeping recently used ${RUNNER}:0.58.0"; then
  fail "retention prune did not report the kept image: ${RUN_PRUNE_OUT}"
else
  pass "official runner images used within the window survive the prune"
fi
if ! logged "rmi -- ${RUNNER}:0.55.0"; then
  fail "a runner image last used outside the window was kept: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif [ -e "${LAST_USED_DIR}/${ID_STALE}" ]; then
  fail "the marker of an image outside the window was not dropped"
elif [ ! -e "${LAST_USED_DIR}/${ID_NEW}" ]; then
  fail "the marker of a retained image was dropped"
else
  pass "a runner image used outside the window is removed and its marker dropped"
fi
if ! logged 'rmi -- registry.example.com/other:1'; then
  fail "a recently used non-Fullsend image was retained: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged 'rmi -- ghcr.io/fullsend-ai/fullsend-runner:v1' \
  || logged 'rmi -- ghcr.io/nvidia/openshell/supervisor:0.1.1'; then
  fail "retention prune removed a keep-file image: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "only official runner images are retained; keep-file images still kept"
fi

retention_fixture
# prepare.sh records only official runner images.
drop_marker "${ID_OTHER}"
run_prune_env FULLSEND_PODMAN_RETAIN_MAX=2
if logged "rmi -- ${RUNNER}:0.58.0" || logged "rmi -- ${RUNNER}:0.57.1"; then
  fail "RETAIN_MAX=2 removed one of the 2 most recently used images: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged "rmi -- ${RUNNER}:0.56.1"; then
  fail "RETAIN_MAX=2 kept a third image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif [ -e "${LAST_USED_DIR}/${ID_OLD}" ]; then
  fail "RETAIN_MAX=2 kept the marker of an image beyond the cap"
else
  pass "FULLSEND_PODMAN_RETAIN_MAX keeps only the N most recently used images"
fi

retention_fixture
# A marker newer than every cached image whose image no longer exists locally
# (removed externally) must not take a retention slot.
drop_marker "${ID_OTHER}"
mark_used "${ID_ORPHAN}" '1 minute ago'
run_prune_env FULLSEND_PODMAN_RETAIN_MAX=2
if logged "rmi -- ${RUNNER}:0.58.0" || logged "rmi -- ${RUNNER}:0.57.1"; then
  fail "an orphan marker displaced a cached image from retention: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged "rmi -- ${RUNNER}:0.56.1"; then
  fail "RETAIN_MAX=2 with an orphan marker kept a third image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif [ -e "${LAST_USED_DIR}/${ID_ORPHAN}" ]; then
  fail "the marker of a missing image was not dropped"
else
  pass "a marker for a missing image takes no retention slot and is dropped"
fi

retention_fixture
run_prune_env FULLSEND_PODMAN_RETAIN_HOURS=0
if logged "rmi -- ${RUNNER}:0.58.0" && logged "rmi -- ${RUNNER}:0.57.1" \
  && printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'retention disabled'; then
  pass "FULLSEND_PODMAN_RETAIN_HOURS=0 disables retention"
else
  fail "RETAIN_HOURS=0 did not disable retention: ${RUN_PRUNE_OUT}"
fi

reset_prune_fixtures
: > "${PS_A_FILE}"
cat > "${DIGEST_IMAGES_FILE}" <<IMAGES
<none>|${RUNNER}@sha256:9999,mirror.example.com/runner@sha256:9999,
<none>|${RUNNER}@sha256:8888,
IMAGES
cat > "${IMAGE_IDS_FILE}" <<IDS
${RUNNER}@sha256:9999 ${ID_DIGEST}
${RUNNER}@sha256:8888 ${ID_STALE}
IDS
mark_used "${ID_DIGEST}" '10 minutes ago'
run_prune_env
if logged "rmi -- ${RUNNER}@sha256:9999" || logged 'rmi -- mirror.example.com/runner@sha256:9999'; then
  fail "a recently used digest-only runner image was removed: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged "rmi -- ${RUNNER}@sha256:8888"; then
  fail "an unmarked digest-only runner image was kept: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "a recently used digest-only runner image is retained; others are removed"
fi

echo "== recently used sandbox images are retained with runner images =="
SANDBOX="ghcr.io/fullsend-ai/fullsend-sandbox"
CODE="ghcr.io/fullsend-ai/fullsend-code"
ID_SBX=$(printf '2%.0s' $(seq 1 64))
ID_CODE=$(printf '3%.0s' $(seq 1 64))
ID_SBX_OLD=$(printf '4%.0s' $(seq 1 64))
ID_FOREIGN=$(printf '5%.0s' $(seq 1 64))

# sandbox_fixture: one recent runner image and sandbox images pulled by
# digest (the gateway pulls them that way), as cleanup.sh records them.
sandbox_fixture() {
  reset_prune_fixtures
  rm -rf "${LAST_USED_DIR}"
  : > "${PS_A_FILE}"
  cat > "${IMAGES_FILE}" <<IMAGES
${RUNNER}:v1
${RUNNER}:0.59.0
ghcr.io/nvidia/openshell/supervisor:0.1.1
IMAGES
  cat > "${DIGEST_IMAGES_FILE}" <<IMAGES
<none>|${SANDBOX}@sha256:sbx,
<none>|${CODE}@sha256:code,
<none>|${SANDBOX}@sha256:oldsbx,
<none>|registry.example.com/sandbox@sha256:foreign,
IMAGES
  cat > "${IMAGE_IDS_FILE}" <<IDS
${RUNNER}:0.59.0 ${ID_NEW}
${SANDBOX}@sha256:sbx ${ID_SBX}
${CODE}@sha256:code ${ID_CODE}
${SANDBOX}@sha256:oldsbx ${ID_SBX_OLD}
registry.example.com/sandbox@sha256:foreign ${ID_FOREIGN}
IDS
  mark_used "${ID_NEW}" '30 minutes ago'
  mark_used "${ID_SBX}" '10 minutes ago'
  mark_used "${ID_CODE}" '20 minutes ago'
  mark_used "${ID_FOREIGN}" '5 minutes ago'
}

sandbox_fixture
run_prune_env
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "sandbox retention prune should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif logged "rmi -- ${SANDBOX}@sha256:sbx" || logged "rmi -- ${CODE}@sha256:code" \
  || logged "rmi -- ${RUNNER}:0.59.0"; then
  fail "a recently used runner or sandbox image was removed: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq "keeping recently used ${SANDBOX}@sha256:sbx"; then
  fail "the kept sandbox image was not reported: ${RUN_PRUNE_OUT}"
else
  pass "recently used fullsend-sandbox and fullsend-code images survive the prune"
fi
if ! logged "rmi -- ${SANDBOX}@sha256:oldsbx"; then
  fail "a sandbox image with no recorded use was kept: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged 'rmi -- registry.example.com/sandbox@sha256:foreign'; then
  fail "a recently used image outside Fullsend's repositories was retained: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "unrecorded sandbox images and non-Fullsend images are still removed"
fi

# One limit for all kinds: with RETAIN_MAX=2 the two most recent win,
# whichever repository they come from.
sandbox_fixture
drop_marker "${ID_FOREIGN}"
run_prune_env FULLSEND_PODMAN_RETAIN_MAX=2
if logged "rmi -- ${SANDBOX}@sha256:sbx" || logged "rmi -- ${CODE}@sha256:code"; then
  fail "RETAIN_MAX=2 removed one of the 2 most recently used images: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged "rmi -- ${RUNNER}:0.59.0"; then
  fail "RETAIN_MAX=2 kept a third image (the runner image): $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "runner and sandbox images share FULLSEND_PODMAN_RETAIN_MAX, most recent first"
fi

echo "== low disk evicts retained images least recently used first =="
cat > "${SHIM_DIR}/df" <<'DF'
#!/bin/sh
echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
echo "/dev/root 31457280 0 $(cat "${DF_FREE_FILE}") 50% /"
DF
chmod +x "${SHIM_DIR}/df"

low_disk_fixture() {
  retention_fixture
  drop_marker "${ID_STALE}"
  drop_marker "${ID_OTHER}"
  cat > "${IMAGES_FILE}" <<IMAGES
${RUNNER}:v1
${RUNNER}:0.58.0
${RUNNER}:0.57.1
${RUNNER}:0.56.1
ghcr.io/nvidia/openshell/supervisor:0.1.1
IMAGES
  echo 100 > "${DF_FREE_FILE}"
}

low_disk_fixture
# The first removal frees enough space: only the least recently used goes.
run_prune_env FULLSEND_PODMAN_LOW_DISK_KIB=1000 DF_FREED_KIB=5000
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "low-disk eviction should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! logged "rmi -- ${RUNNER}:0.56.1"; then
  fail "low disk did not evict the least recently used image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged "rmi -- ${RUNNER}:0.58.0" || logged "rmi -- ${RUNNER}:0.57.1"; then
  fail "low disk evicted more than needed once space was freed: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif [ -e "${LAST_USED_DIR}/${ID_OLD}" ]; then
  fail "the evicted image's marker was not dropped"
else
  pass "low disk evicts the least recently used image and stops once space is free"
fi

low_disk_fixture
printf '%s\n' "${RUNNER}:0.57.1" > "${IN_USE_FILE}"
# Space never recovers: every retained image is tried, oldest first.
run_prune_env FULLSEND_PODMAN_LOW_DISK_KIB=1000
order=$(grep "^rmi -- ${RUNNER}:" "${PODMAN_LOG}" | sed 's/.*fullsend-runner://' | tr '\n' ' ')
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "persistent low-disk eviction should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif [ "${order}" != "0.56.1 0.57.1 0.58.0 " ]; then
  fail "persistent low disk did not evict oldest first (got: ${order}): $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged 'rmi -f' || logged 'rmi -- ghcr.io/fullsend-ai/fullsend-runner:v1' \
  || logged 'rmi -- ghcr.io/nvidia/openshell/supervisor:0.1.1'; then
  fail "low-disk eviction forced removal or touched a keep-file image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif [ ! -e "${LAST_USED_DIR}/${ID_MID}" ]; then
  fail "an image that survived rmi (in use) lost its last-use marker"
elif [ -e "${LAST_USED_DIR}/${ID_OLD}" ] || [ -e "${LAST_USED_DIR}/${ID_NEW}" ]; then
  fail "the marker of an evicted image was not dropped"
else
  pass "persistent low disk evicts retained images oldest first, never keep-file images, never with -f"
fi

echo "== FULLSEND_PODMAN_RETAIN_EXTRA_REPOS images are retained within the same limits (#10364) =="
EXTRA_REPO="registry.example.com/team/image"
ID_EXTRA_TAG=$(printf '6%.0s' $(seq 1 64))
ID_EXTRA_DIGEST=$(printf '7%.0s' $(seq 1 64))
ID_EXTRA_SIBLING=$(printf '8%.0s' $(seq 1 64))

# extra_fixture: a recent runner image and fullsend-code image, and a
# project's own sandbox image by moving tag and by digest, plus a sibling
# repository's image. All but the sibling have a recent marker, as
# cleanup.sh records them.
extra_fixture() {
  reset_prune_fixtures
  : > "${PS_A_FILE}"
  cat > "${IMAGES_FILE}" <<IMAGES
${RUNNER}:v1
${RUNNER}:0.59.0
${EXTRA_REPO}:latest
${EXTRA_REPO}-other:latest
ghcr.io/nvidia/openshell/supervisor:0.1.1
IMAGES
  cat > "${DIGEST_IMAGES_FILE}" <<IMAGES
<none>|${CODE}@sha256:code,
<none>|${EXTRA_REPO}@sha256:extra,
IMAGES
  cat > "${IMAGE_IDS_FILE}" <<IDS
${RUNNER}:0.59.0 ${ID_NEW}
${CODE}@sha256:code ${ID_CODE}
${EXTRA_REPO}:latest ${ID_EXTRA_TAG}
${EXTRA_REPO}@sha256:extra ${ID_EXTRA_DIGEST}
${EXTRA_REPO}-other:latest ${ID_EXTRA_SIBLING}
IDS
  mark_used "${ID_EXTRA_TAG}" '10 minutes ago'
  mark_used "${ID_NEW}" '20 minutes ago'
  mark_used "${ID_CODE}" '30 minutes ago'
  mark_used "${ID_EXTRA_DIGEST}" '40 minutes ago'
}

extra_fixture
# A marker for the sibling too (with room for it under the cap), so only the
# repository match decides whether it is kept.
mark_used "${ID_EXTRA_SIBLING}" '5 minutes ago'
run_prune_env FULLSEND_PODMAN_RETAIN_EXTRA_REPOS="other.example.com/x/y,${EXTRA_REPO}" \
  FULLSEND_PODMAN_RETAIN_MAX=10
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "extra-repository retention prune should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif logged "rmi -- ${EXTRA_REPO}:latest" || logged "rmi -- ${EXTRA_REPO}@sha256:extra" \
  || logged "rmi -- ${RUNNER}:0.59.0" || logged "rmi -- ${CODE}@sha256:code"; then
  fail "a recently used extra-repository or Fullsend image was removed: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq "keeping recently used ${EXTRA_REPO}:latest" \
  || ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq "also retaining recently used images from FULLSEND_PODMAN_RETAIN_EXTRA_REPOS: other.example.com/x/y ${EXTRA_REPO}"; then
  fail "the extra repositories or the kept image were not reported: ${RUN_PRUNE_OUT}"
else
  pass "recently used images from an extra repository survive the prune, by tag and by digest"
fi
if ! logged "rmi -- ${EXTRA_REPO}-other:latest"; then
  fail "a recently used image from a sibling of an extra repository was retained: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "an extra repository matches exactly: a sibling repository's image is removed"
fi

extra_fixture
run_prune_env FULLSEND_PODMAN_RETAIN_EXTRA_REPOS="${EXTRA_REPO}" FULLSEND_PODMAN_RETAIN_MAX=2
if logged "rmi -- ${EXTRA_REPO}:latest" || logged "rmi -- ${RUNNER}:0.59.0"; then
  fail "RETAIN_MAX=2 removed one of the 2 most recently used images: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged "rmi -- ${CODE}@sha256:code" || ! logged "rmi -- ${EXTRA_REPO}@sha256:extra"; then
  fail "RETAIN_MAX=2 kept more than 2 images across extra and Fullsend repositories: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "extra-repository and Fullsend images share FULLSEND_PODMAN_RETAIN_MAX, most recent first"
fi

extra_fixture
# The extra repository's digest image is the least recently used: low disk
# space evicts it first and stops once space is free. No sibling image: its
# ordinary removal would free the stub's space before eviction starts.
grep -Fvx "${EXTRA_REPO}-other:latest" "${IMAGES_FILE}" > "${IMAGES_FILE}.new"
mv "${IMAGES_FILE}.new" "${IMAGES_FILE}"
echo 100 > "${DF_FREE_FILE}"
run_prune_env FULLSEND_PODMAN_RETAIN_EXTRA_REPOS="${EXTRA_REPO}" \
  FULLSEND_PODMAN_LOW_DISK_KIB=1000 DF_FREED_KIB=5000
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "low-disk eviction with extra repositories should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! logged "rmi -- ${EXTRA_REPO}@sha256:extra"; then
  fail "low disk did not evict the least recently used extra-repository image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged "rmi -- ${EXTRA_REPO}:latest" || logged "rmi -- ${RUNNER}:0.59.0" \
  || logged "rmi -- ${CODE}@sha256:code"; then
  fail "low disk evicted more than the least recently used image: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "low disk evicts an extra-repository image when it is the least recently used"
fi

extra_fixture
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(
  env FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" FULLSEND_PODMAN_LOW_DISK_KIB=0 \
    FULLSEND_PODMAN_RETAIN_EXTRA_REPOS="${EXTRA_REPO} ${EXTRA_REPO}:latest" \
    bash "${PRUNE}" 2>&1
) && RUN_PRUNE_RC=0 || RUN_PRUNE_RC=$?
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "a malformed FULLSEND_PODMAN_RETAIN_EXTRA_REPOS failed the prune (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq "FULLSEND_PODMAN_RETAIN_EXTRA_REPOS entry '${EXTRA_REPO}:latest'"; then
  fail "a malformed FULLSEND_PODMAN_RETAIN_EXTRA_REPOS was not reported: ${RUN_PRUNE_OUT}"
elif ! logged "rmi -- ${EXTRA_REPO}:latest" || ! logged "rmi -- ${EXTRA_REPO}@sha256:extra"; then
  fail "a malformed setting still retained extra-repository images: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif logged "rmi -- ${RUNNER}:0.59.0" || logged "rmi -- ${CODE}@sha256:code"; then
  fail "a malformed setting stopped Fullsend images being retained: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "a malformed FULLSEND_PODMAN_RETAIN_EXTRA_REPOS is ignored with a warning; only Fullsend images are retained"
fi
# A marker for an extra-repository image must not take a retention slot once
# the repository is no longer listed (here: RETAIN_MAX=1, the custom image is
# the most recently used and cannot be removed because a keep-file lists it).
extra_fixture
echo "${EXTRA_REPO}:latest" >> "${KEEP_FILE}"
run_prune_env FULLSEND_PODMAN_RETAIN_MAX=1
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "prune after removing the extra repository setting should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif logged "rmi -- ${RUNNER}:0.59.0"; then
  fail "a delisted extra-repository image took the only retention slot from a Fullsend image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif [ -e "${LAST_USED_DIR}/${ID_EXTRA_TAG}" ]; then
  fail "the marker of an image outside the retained repositories was kept"
else
  pass "an image of a delisted extra repository does not take a FULLSEND_PODMAN_RETAIN_MAX slot"
fi
rm -f "${SHIM_DIR:?}/df"

echo "== cleanup.sh keeps the job's own image =="
EXECUTOR_DIR="${SCRIPT_DIR}/executor"
printf '#!/bin/sh\nexit 0\n' > "${SHIM_DIR}/systemctl"
printf '#!/bin/sh\nexit 0\n' > "${SHIM_DIR}/openshell"
chmod +x "${SHIM_DIR}/systemctl" "${SHIM_DIR}/openshell"
mkdir -p "${FAKE_HOME}/.local/lib/fullsend"
cp "${PRUNE}" "${FAKE_HOME}/.local/lib/fullsend/podman-prune.sh"
chmod +x "${FAKE_HOME}/.local/lib/fullsend/podman-prune.sh"
printf '{"id": 77, "token": "x"}\n' > "${SHIM_DIR}/job-response.json"
reset_prune_fixtures
: > "${PS_A_FILE}"
cat > "${IMAGES_FILE}" <<IMAGES
${RUNNER}:v1
${RUNNER}:0.58.0
${RUNNER}:0.57.1
IMAGES
CLEANUP_RC=0
CLEANUP_OUT=$(
  JOB_RESPONSE_FILE="${SHIM_DIR}/job-response.json" \
  CUSTOM_ENV_CI_JOB_IMAGE="${RUNNER}:0.58.0" \
  FULLSEND_PODMAN_LOW_DISK_KIB=0 \
  bash "${EXECUTOR_DIR}/cleanup.sh" 2>&1
) || CLEANUP_RC=$?
if [ "${CLEANUP_RC}" -ne 0 ]; then
  fail "cleanup.sh should succeed (rc=${CLEANUP_RC}): ${CLEANUP_OUT}"
elif ! logged 'image prune -f'; then
  fail "cleanup.sh did not run the prune: ${CLEANUP_OUT}"
elif logged "rmi -- ${RUNNER}:0.58.0"; then
  fail "cleanup.sh removed the job's own image: $(tr '\n' '|' < "${PODMAN_LOG}")"
elif ! logged "rmi -- ${RUNNER}:0.57.1"; then
  fail "cleanup.sh no longer prunes other unused images: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "cleanup.sh protects the job's own image and still prunes others"
fi
rm -f "${FAKE_HOME:?}/.local/lib/fullsend/podman-prune.sh" "${SHIM_DIR:?}/systemctl" "${SHIM_DIR:?}/openshell"

echo "== abandoned image pulls =="
# make_pull <name> <age: old|fresh-file> — a staging dir with one layer
# file. "old" backdates everything; "fresh-file" backdates the directories
# but leaves the layer file just written, as during a long download.
make_pull() {
  local dir="${PULL_TMP_DIR}/$1"
  mkdir -p "${dir}/layers"
  printf 'layer' > "${dir}/layers/blob"
  touch -t 202001010000 "${dir}/layers" "${dir}"
  if [ "$2" = "old" ]; then
    touch -t 202001010000 "${dir}/layers/blob"
  fi
}

write_podman_stub
reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
make_pull container_images_storage111 old
make_pull container_images_storage222 fresh-file
make_pull unrelated-dir old
run_prune
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "abandoned-pull run should succeed (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif [ -e "${PULL_TMP_DIR}/container_images_storage111" ]; then
  fail "abandoned pull dir was not removed: ${RUN_PRUNE_OUT}"
elif [ ! -e "${PULL_TMP_DIR}/container_images_storage222" ]; then
  fail "pull dir with a recently written layer was removed (pull in progress)"
elif [ ! -e "${PULL_TMP_DIR}/unrelated-dir" ]; then
  fail "a directory not named container_images* was removed"
else
  pass "removes abandoned pulls, keeps a pull still writing and unrelated dirs"
fi
if printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq "keeping ${PULL_TMP_DIR}/container_images_storage222"; then
  pass "logs why a pull in progress is kept"
else
  fail "no keep log for the pull in progress: ${RUN_PRUNE_OUT}"
fi

# A configured directory containing .. is scanned and removed under the
# path it resolves to, and the resolution is logged.
reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
make_pull container_images_storage555 old
mkdir -p "${PULL_TMP_DIR}/sub"
run_prune_env FULLSEND_PODMAN_PULL_TMP_DIR="${PULL_TMP_DIR}/sub/.."
resolved_pull_tmp=$(realpath -e -- "${PULL_TMP_DIR}")
if [ -e "${PULL_TMP_DIR}/container_images_storage555" ]; then
  fail "abandoned pull under a .. path was not removed: ${RUN_PRUNE_OUT}"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq "removing abandoned image pull ${resolved_pull_tmp}/container_images_storage555"; then
  fail "removal was not logged under the resolved path ${resolved_pull_tmp}: ${RUN_PRUNE_OUT}"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq "resolves to ${resolved_pull_tmp}"; then
  fail "the resolution of a .. path was not logged: ${RUN_PRUNE_OUT}"
else
  pass "a configured pull directory with .. is resolved before scanning, and logged"
fi
rmdir "${PULL_TMP_DIR}/sub"

reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
make_pull container_images_storage333 old
printf 'runner-42|running\n' > "${PS_A_FILE}"
run_prune
if [ -e "${PULL_TMP_DIR}/container_images_storage333" ]; then
  fail "abandoned pull was kept while a job was in flight: ${RUN_PRUNE_OUT}"
elif logged 'container prune' || logged 'rmi'; then
  fail "in-flight job still ran container/image prune: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "an in-flight job still gets abandoned pulls removed, but skips the rest"
fi

reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
OUTSIDE=$(mktemp -d)
make_pull keep-target old
mv "${PULL_TMP_DIR}/keep-target" "${OUTSIDE}/target"
ln -s "${OUTSIDE}/target" "${PULL_TMP_DIR}/container_images_storage444"
run_prune
if [ ! -e "${OUTSIDE}/target/layers/blob" ]; then
  fail "a symlink named container_images* led prune to remove its target"
else
  pass "a symlink named container_images* is not followed"
fi
rm -rf "${OUTSIDE}"

reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
make_pull container_images_storage555 old
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" FULLSEND_PODMAN_LOW_DISK_KIB=0 \
  FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN=soon \
  bash "${PRUNE}") || RUN_PRUNE_RC=$?
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "invalid max age should not fail the prune (rc=${RUN_PRUNE_RC})"
elif [ ! -e "${PULL_TMP_DIR}/container_images_storage555" ]; then
  fail "invalid max age still removed a pull dir"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'must be a positive integer'; then
  fail "invalid max age not reported: ${RUN_PRUNE_OUT}"
else
  pass "an invalid max age skips abandoned-pull removal and says why"
fi

# Empty is invalid too: the default applies only when the variable is unset.
reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
make_pull container_images_storage556 old
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" FULLSEND_PODMAN_LOW_DISK_KIB=0 \
  FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN='' \
  bash "${PRUNE}") || RUN_PRUNE_RC=$?
if [ ! -e "${PULL_TMP_DIR}/container_images_storage556" ]; then
  fail "an empty max age fell back to the default and removed a pull dir"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'must be a positive integer (got: )'; then
  fail "an empty max age was not reported: ${RUN_PRUNE_OUT}"
else
  pass "an empty max age skips abandoned-pull removal, like any invalid value"
fi

# A direct invocation, with no per-call override, still uses the exported
# fixture directory: the suite must never fall back to the real /var/tmp.
reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
make_pull container_images_storage888 old
FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" FULLSEND_PODMAN_LOW_DISK_KIB=0 bash "${PRUNE}" > /dev/null 2>&1 || true
if [ -e "${PULL_TMP_DIR}/container_images_storage888" ]; then
  fail "a direct prune invocation did not use the exported fixture dir"
else
  pass "a direct prune invocation scans the fixture dir, never the real /var/tmp"
fi

# A find that fails while checking a directory must keep it: its empty
# answer may hide a recent file. The shim fails only for that directory and
# hands every other call to the real find.
reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
make_pull container_images_storage777 old
REAL_FIND=$(command -v find)
cat > "${SHIM_DIR}/find" <<STUB
#!/bin/sh
case "\$1" in
  */container_images_storage777) echo "find: permission denied" >&2; exit 1 ;;
esac
exec "${REAL_FIND}" "\$@"
STUB
chmod +x "${SHIM_DIR}/find"
run_prune
rm -f "${SHIM_DIR}/find"
if [ ! -e "${PULL_TMP_DIR}/container_images_storage777" ]; then
  fail "a pull dir find could not check was removed: ${RUN_PRUNE_OUT}"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'could not check it for recent changes'; then
  fail "a find failure was not reported: ${RUN_PRUNE_OUT}"
else
  pass "a pull dir find cannot fully check is kept, and the run says why"
fi

# An age below the floor is raised to it: a pull silent for 5 minutes (a
# stall, not abandonment) survives FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN=1.
reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
mkdir -p "${PULL_TMP_DIR}/container_images_storage999/layers"
printf 'layer' > "${PULL_TMP_DIR}/container_images_storage999/layers/blob"
touch -d '5 minutes ago' "${PULL_TMP_DIR}/container_images_storage999/layers/blob" \
  "${PULL_TMP_DIR}/container_images_storage999/layers" "${PULL_TMP_DIR}/container_images_storage999"
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" FULLSEND_PODMAN_LOW_DISK_KIB=0 \
  FULLSEND_PODMAN_PULL_TMP_MAX_AGE_MIN=1 \
  bash "${PRUNE}") || RUN_PRUNE_RC=$?
if [ ! -e "${PULL_TMP_DIR}/container_images_storage999" ]; then
  fail "a pull silent for 5 minutes was removed with a 1-minute max age: ${RUN_PRUNE_OUT}"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq 'is below 30'; then
  fail "raising a too-short max age was not reported: ${RUN_PRUNE_OUT}"
else
  pass "a max age below 30 minutes is raised to 30, so a stalled pull is kept"
fi

# A staging root that cannot be listed is reported, and the prune goes on.
reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
REAL_FIND=$(command -v find)
cat > "${SHIM_DIR}/find" <<STUB
#!/bin/sh
if [ "\$1" = "${PULL_TMP_DIR}" ]; then echo "find: '${PULL_TMP_DIR}': Permission denied" >&2; exit 1; fi
exec "${REAL_FIND}" "\$@"
STUB
chmod +x "${SHIM_DIR}/find"
run_prune
rm -f "${SHIM_DIR}/find"
if [ "${RUN_PRUNE_RC}" -ne 0 ]; then
  fail "a failed staging scan failed the prune (rc=${RUN_PRUNE_RC}): ${RUN_PRUNE_OUT}"
elif ! printf '%s' "${RUN_PRUNE_OUT}" | grep -Fq "could not fully list ${PULL_TMP_DIR}"; then
  fail "a failed staging scan was not reported: ${RUN_PRUNE_OUT}"
elif ! logged 'image prune'; then
  fail "a failed staging scan stopped the image prune: $(tr '\n' '|' < "${PODMAN_LOG}")"
else
  pass "a staging root that cannot be listed is reported, and the prune continues"
fi

# Without the override the directory comes from podman info's
# ImageCopyTmpDir (the stub answers with PULL_TMP_INFO).
reset_prune_fixtures
rm -rf "${PULL_TMP_DIR:?}"/*
make_pull container_images_storage666 old
RUN_PRUNE_RC=0
RUN_PRUNE_OUT=$(env -u FULLSEND_PODMAN_PULL_TMP_DIR PULL_TMP_INFO="${PULL_TMP_DIR}" \
  FULLSEND_PODMAN_KEEP_IMAGES="${KEEP_FILE}" FULLSEND_PODMAN_LOW_DISK_KIB=0 \
  bash "${PRUNE}") || RUN_PRUNE_RC=$?
if [ -e "${PULL_TMP_DIR}/container_images_storage666" ]; then
  fail "pull dir under podman info's ImageCopyTmpDir was not removed: ${RUN_PRUNE_OUT}"
else
  pass "finds the staging dir through podman info's ImageCopyTmpDir"
fi

echo "== install_podman_prune =="
# Reuse setup_test.sh's pattern: source setup.sh and call the function with
# stubbed user_systemctl (systemctl --user).
SYSTEMCTL_LOG="${SHIM_DIR}/systemctl.log"
printf '#!/bin/sh\necho "$@" >> "%s"\nexit 0\n' "${SYSTEMCTL_LOG}" > "${SHIM_DIR}/systemctl"
chmod +x "${SHIM_DIR}/systemctl"
: > "${SYSTEMCTL_LOG}"

INSTALL_RC=0
RUNNER_IMAGE="ghcr.io/fullsend-ai/fullsend-runner:v1"
export RUNNER_IMAGE
INSTALL_OUT=$(
  # shellcheck source=setup.sh
  source "${SETUP}"
  install_podman_prune
) && INSTALL_RC=0 || INSTALL_RC=$?

INSTALLED_SCRIPT="${FAKE_HOME}/.local/lib/fullsend/podman-prune.sh"
INSTALLED_KEEP="${FAKE_HOME}/.config/fullsend-gitlab-runner/keep-images"
INSTALLED_SERVICE="${FAKE_HOME}/.config/systemd/user/fullsend-podman-prune.service"
INSTALLED_TIMER="${FAKE_HOME}/.config/systemd/user/fullsend-podman-prune.timer"

if [ "${INSTALL_RC}" -ne 0 ]; then
  fail "install_podman_prune should succeed (rc=${INSTALL_RC}): ${INSTALL_OUT}"
elif [ ! -x "${INSTALLED_SCRIPT}" ]; then
  fail "install_podman_prune did not install an executable prune script"
elif [ ! -f "${INSTALLED_SERVICE}" ] || [ ! -f "${INSTALLED_TIMER}" ]; then
  fail "install_podman_prune did not write systemd user units"
elif ! grep -Fq 'ghcr.io/fullsend-ai/fullsend-runner:v1' "${INSTALLED_KEEP}" \
  || ! grep -Fq 'ghcr.io/nvidia/openshell/supervisor:' "${INSTALLED_KEEP}"; then
  fail "keep-images missing runner or supervisor image"
elif ! grep -Fq 'enable --now fullsend-podman-prune.timer' "${SYSTEMCTL_LOG}"; then
  fail "install_podman_prune did not enable the timer: $(tr '\n' '|' < "${SYSTEMCTL_LOG}")"
elif ! grep -Fq 'WantedBy=timers.target' "${INSTALLED_TIMER}"; then
  fail "prune timer unit missing WantedBy=timers.target"
elif ! grep -Fq 'ExecStart=%h/.local/lib/fullsend/podman-prune.sh' "${INSTALLED_SERVICE}"; then
  fail "prune service ExecStart does not point at the installed script"
else
  pass "install_podman_prune writes script, keep-list, units, and enables the timer"
fi

# Re-run converges (overwrites units, re-enables).
: > "${SYSTEMCTL_LOG}"
INSTALL2_RC=0
RUNNER_IMAGE="ghcr.io/fullsend-ai/fullsend-runner:v2"
INSTALL2_OUT=$(
  # shellcheck source=setup.sh
  source "${SETUP}"
  install_podman_prune
) && INSTALL2_RC=0 || INSTALL2_RC=$?
if [ "${INSTALL2_RC}" -ne 0 ]; then
  fail "re-run of install_podman_prune should succeed (rc=${INSTALL2_RC}): ${INSTALL2_OUT}"
elif ! grep -Fq 'ghcr.io/fullsend-ai/fullsend-runner:v2' "${INSTALLED_KEEP}"; then
  fail "re-run did not refresh keep-images to the current RUNNER_IMAGE"
elif ! grep -Fq 'enable --now fullsend-podman-prune.timer' "${SYSTEMCTL_LOG}"; then
  fail "re-run did not re-enable the timer"
else
  pass "re-run of install_podman_prune refreshes keep-images and re-enables the timer"
fi

if [ "${FAILURES}" -ne 0 ]; then
  echo "${FAILURES} case(s) failed" >&2
  exit 1
fi
echo "all cases passed"
