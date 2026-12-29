#!/usr/bin/env bash
# Keep sandboxes away from the hosted runner's own egress proxy.
#
# Some GitHub-hosted runners put a local resolver first in /etc/resolv.conf
# (nameserver 127.0.0.100) that answers api.github.com with 127.0.0.2, where a
# proxy listens on the host (actions/runner-images#15583). OpenShell's sandbox
# supervisor takes that first nameserver and correctly refuses a loopback
# answer (policy_dns_no_valid_address), so every sandbox on that runner fails
# the GitHub pre-flight, however often it is retried or replaced.
#
# On those runners only, give Podman containers the runner's own non-loopback
# nameserver, as the image already does for rootful Docker in
# /etc/docker/daemon.json. The host's resolv.conf and the OpenShell policy stay
# as they are.
#
# action.yml runs this for its local sandbox host. The emulator's
# sandbox-host.sh must not: its sandboxes need the VM's local resolver for
# *.ghemu.localhost.
#
# Usage: configure-podman-dns.sh   (before podman.socket is started)
set -euo pipefail

resolv_conf="${RESOLV_CONF:-/etc/resolv.conf}" # overridden by the test

# A self-hosted runner keeps its Podman config between jobs, and a loopback
# answer there may be the admin's choice.
[[ "${RUNNER_ENVIRONMENT:-}" == "github-hosted" ]] || exit 0

address="$(getent ahostsv4 api.github.com | awk 'NR == 1 { print $1 }' || true)"
[[ "${address}" == 127.* ]] || exit 0

nameserver="$(awk '$1 == "nameserver" && $2 ~ /^[0-9.]+$/ && $2 !~ /^127\./ { print $2; exit }' "${resolv_conf}")"
if [[ -z "${nameserver}" ]]; then
  echo "::warning::api.github.com resolves to ${address} on this runner and ${resolv_conf} names no other nameserver; sandboxes will not reach the GitHub API"
  exit 0
fi

conf_dir="${XDG_CONFIG_HOME:-${HOME}/.config}/containers/containers.conf.d"
mkdir -p "${conf_dir}"
printf '[containers]\ndns_servers = ["%s"]\n' "${nameserver}" > "${conf_dir}/50-fullsend-dns.conf"
echo "::notice::api.github.com resolves to the runner's egress proxy (${address}); Podman containers use nameserver ${nameserver} instead"
