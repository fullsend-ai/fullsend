#!/usr/bin/env bash
# configure-podman-dns-test.sh — Tests for configure-podman-dns.sh. getent is
# stubbed on PATH; nothing outside a temp directory is read or written.
#
# Run from the repo root:
#   bash .github/scripts/configure-podman-dns-test.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
FAILURES=0
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

# check <label> <runner environment> <api.github.com address> <resolv.conf>
#       <expected dns_servers line, or empty for no file> [expected output]
check() {
  local dir out conf got=""
  dir="$(mktemp -d "${TMP}/case.XXXXXX")"
  mkdir "${dir}/bin"
  printf '#!/usr/bin/env bash\n%s\n' \
    "[[ -n '$3' ]] || exit 2; printf '%s STREAM api.github.com\n%s DGRAM\n' '$3' '$3'" > "${dir}/bin/getent"
  chmod +x "${dir}/bin/getent"
  printf '%b' "$4" > "${dir}/resolv.conf"
  if ! out="$(env -u XDG_CONFIG_HOME PATH="${dir}/bin:${PATH}" HOME="${dir}" RUNNER_ENVIRONMENT="$2" \
    RESOLV_CONF="${dir}/resolv.conf" bash "${SCRIPT_DIR}/configure-podman-dns.sh" 2>&1)"; then
    out="exit failure: ${out}"
  fi
  conf="${dir}/.config/containers/containers.conf.d/50-fullsend-dns.conf"
  [[ ! -f "${conf}" ]] || got="$(sed -n 2p "${conf}")"
  if [[ "${got}" == "$5" && "${out}" == *"${6:-}"* && "${out}" != "exit failure"* ]] \
    && [[ -n "${6:-}" || -z "${out}" ]]; then
    printf 'PASS: %s\n' "$1"
  else
    printf 'FAIL: %s (dns=%s): %s\n' "$1" "${got}" "${out}" >&2
    FAILURES=$((FAILURES + 1))
  fi
}

# As GitHub writes it on a runner with the egress proxy.
PROXY='# Written by repoint-resolv-conf\nnameserver 127.0.0.100\nnameserver 127.0.0.53\nnameserver 168.63.129.16\n'

check "proxy runner: containers get the first non-loopback nameserver" \
  github-hosted 127.0.0.2 "${PROXY}" 'dns_servers = ["168.63.129.16"]' '::notice::'
check "public answer: nothing changes" github-hosted 140.82.112.5 "${PROXY}" ''
check "failed lookup: nothing changes" github-hosted '' "${PROXY}" ''
check "self-hosted runner: nothing changes" self-hosted 127.0.0.2 "${PROXY}" ''
check "no other nameserver: warns" github-hosted 127.0.0.2 'nameserver 127.0.0.53\n' '' '::warning::'

[[ "${FAILURES}" -eq 0 ]] || exit 1
