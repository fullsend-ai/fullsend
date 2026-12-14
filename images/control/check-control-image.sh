#!/usr/bin/env bash
# check-control-image.sh — checks run INSIDE a built control image (#9527).
#
# Usage: check-control-image.sh <scaffold-scripts-dir>
#
#   <scaffold-scripts-dir>  the GitLab scaffold's .gitlab/ci/scripts
#                           directory (internal/scaffold/fullsend-repo-gitlab/
#                           .gitlab/ci/scripts in this repository)
#   EXPECTED_VERSION        optional; the version `fullsend --version` must
#                           report exactly (for example 1.2.3)
#
# images/control/smoke-test.sh runs this script in the image with no
# network. It checks that the control job scripts have what they need, that
# the fullsend binary starts without the ONNX Runtime library, that
# install-fullsend-cli.sh keeps the image's CLI instead of downloading one,
# and that the image has not grown the full runner image's tools.
#
# Reports every failed check, then exits 1 if any failed.

set -euo pipefail

scripts_dir="${1:?usage: check-control-image.sh <scaffold-scripts-dir>}"

failures=0
fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}
pass() {
  echo "ok: $*"
}

# --- Tools the control job scripts call ------------------------------------
for tool in bash curl jq git tar gzip grep sed tr sha256sum mktemp uname; do
  if command -v "${tool}" >/dev/null 2>&1; then
    pass "${tool} is installed"
  else
    fail "${tool} is missing"
  fi
done

# --- CA certificates ---------------------------------------------------------
# The same candidates trust-ci-server-ca.sh looks for.
ca_bundle=""
for candidate in \
  /etc/pki/tls/certs/ca-bundle.crt \
  /etc/ssl/certs/ca-certificates.crt \
  /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem \
  /etc/ssl/ca-bundle.pem \
  /etc/ssl/cert.pem
do
  if [ -r "${candidate}" ] && [ -f "${candidate}" ]; then
    ca_bundle="${candidate}"
    break
  fi
done
if [ -n "${ca_bundle}" ] && grep -q -- "-----BEGIN CERTIFICATE-----" "${ca_bundle}"; then
  pass "CA bundle ${ca_bundle}"
else
  fail "no system CA bundle with certificates found"
fi

# --- fullsend binary ---------------------------------------------------------
fullsend_bin="$(command -v fullsend 2>/dev/null || true)"
if [ -z "${fullsend_bin}" ]; then
  fail "fullsend is missing"
else
  # Shared libraries: none may be missing, and ONNX Runtime must not be a
  # link-time dependency (onnxruntime_go loads it only when `fullsend scan`
  # starts the ML scanner, which control jobs never run).
  if command -v ldd >/dev/null 2>&1; then
    libs="$(ldd "${fullsend_bin}" 2>&1 || true)"
  else
    loader="$(find /lib64 /lib -maxdepth 1 -name 'ld-linux*.so.*' 2>/dev/null | head -n 1 || true)"
    if [ -n "${loader}" ]; then
      libs="$("${loader}" --list "${fullsend_bin}" 2>&1 || true)"
    else
      libs="ldd and the dynamic loader are missing: not found"
    fi
  fi
  if printf '%s\n' "${libs}" | grep -q "not found"; then
    fail "fullsend has unresolved shared libraries:"$'\n'"${libs}"
  else
    pass "fullsend shared libraries resolve"
  fi
  if printf '%s\n' "${libs}" | grep -q "onnxruntime"; then
    fail "fullsend links ONNX Runtime at load time:"$'\n'"${libs}"
  fi

  version_line="$(fullsend --version 2>&1 || true)"
  case "${version_line}" in
    "fullsend version "?*)
      pass "${version_line}"
      ;;
    *)
      fail "fullsend --version did not report a version: ${version_line}"
      ;;
  esac
  if [ -n "${EXPECTED_VERSION:-}" ] && [ "${version_line}" != "fullsend version ${EXPECTED_VERSION}" ]; then
    fail "fullsend --version reports '${version_line}', want 'fullsend version ${EXPECTED_VERSION}'"
  fi

  if fullsend poll --help >/dev/null 2>&1; then
    pass "fullsend poll starts"
  else
    fail "fullsend poll --help failed"
  fi

  # install-fullsend-cli.sh must keep the image's CLI when it reports the
  # pinned release (#9251). Render the script for the image's own version,
  # as repos install would for that release, and run it with curl replaced
  # by a function that fails, so any download attempt fails the check.
  image_version="${version_line#fullsend version }"
  work="$(mktemp -d)"
  mkdir -p "${work}/.gitlab/ci/scripts"
  if [ -f "${scripts_dir}/install-fullsend-cli.sh" ] && [ -f "${scripts_dir}/trust-ci-server-ca.sh" ]; then
    cp "${scripts_dir}/trust-ci-server-ca.sh" "${work}/.gitlab/ci/scripts/"
    install_script="$(cat "${scripts_dir}/install-fullsend-cli.sh")"
    printf '%s\n' "${install_script//__FULLSEND_VERSION__/v${image_version}}" \
      > "${work}/.gitlab/ci/scripts/install-fullsend-cli.sh"
    if install_out="$(cd "${work}" && env -u CI_SERVER_TLS_CA_FILE CI_PROJECT_DIR="${work}" bash -c '
        curl() { echo "unexpected download: curl $*" >&2; return 1; }
        . "${CI_PROJECT_DIR}/.gitlab/ci/scripts/install-fullsend-cli.sh"
      ' 2>&1)" && printf '%s\n' "${install_out}" | grep -q "skipping download"; then
      pass "install-fullsend-cli.sh keeps the image's CLI"
    else
      fail "install-fullsend-cli.sh did not skip the download:"$'\n'"${install_out:-}"
    fi
  else
    fail "install-fullsend-cli.sh or trust-ci-server-ca.sh not found in ${scripts_dir}"
  fi
  rm -rf "${work}"
fi

# --- Not the full runner image ----------------------------------------------
# Control jobs must not start depending on the runner image's tools.
for tool in go gcloud openshell gh gitleaks pre-commit gitlint python3; do
  if command -v "${tool}" >/dev/null 2>&1; then
    fail "${tool} is installed; the control image carries only what control jobs use"
  fi
done
# Check each directory on its own: one `ls` over both globs exits nonzero
# when either is unmatched, which would hide a library found in the other.
for onnx_glob in "/usr/lib/libonnxruntime.so*" "/usr/lib64/libonnxruntime.so*"; do
  if compgen -G "${onnx_glob}" >/dev/null; then
    fail "the ONNX Runtime library is installed (${onnx_glob})"
  fi
done
if [ -e /opt/fullsend/models ]; then
  fail "the ML model directory /opt/fullsend/models exists"
fi

if [ "${failures}" -gt 0 ]; then
  echo "${failures} check(s) failed" >&2
  exit 1
fi
echo "all control image checks passed"
