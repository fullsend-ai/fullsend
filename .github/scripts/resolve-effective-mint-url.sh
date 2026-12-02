#!/usr/bin/env bash
# resolve-effective-mint-url.sh — Layered mint_url for GitHub dispatch workflows.
#
# Mirrors ConfigMintURLFromFile (overlay, then base) with FALLBACK_MINT_URL as
# the FULLSEND_MINT_URL snapshot when both files are silent. Stops short of the
# compiled default (https://mint.fullsend.sh), matching resolveMintURL in the CLI.
#
# Both config and fallback values allow HTTPS or loopback HTTP (localhost /
# 127.0.0.1), without userinfo, matching validateDeclaredMintURL.
#
# Requires: GITHUB_OUTPUT, FALLBACK_MINT_URL (may be empty). yq is required
# only when .fullsend/config.yaml or config.base.yaml is present.

set -euo pipefail

if [[ -z "${GITHUB_OUTPUT:-}" ]]; then
  echo "GITHUB_OUTPUT is required" >&2
  exit 1
fi

_effective="${FALLBACK_MINT_URL:-}"
_from_file=false
_overlay=".fullsend/config.yaml"
_base=".fullsend/config.base.yaml"

if [[ -f "${_overlay}" || -f "${_base}" ]]; then
  if ! command -v yq >/dev/null 2>&1; then
    echo "::error::yq is required to resolve mint_url from config" >&2
    exit 1
  fi
fi

# Never echoes the URL: rejected values may contain userinfo.
_validate_resolved_mint_url() {
  local url="$1"
  if [[ -z "${url}" ]]; then
    return 0
  fi
  if [[ "${url}" == *$'\n'* || "${url}" == *$'\r'* ]]; then
    echo "::error::mint_url must not contain CR or LF" >&2
    return 1
  fi

  local scheme rest authority host
  local invalid_url="::error::mint_url must be a valid HTTPS URL, or HTTP on localhost/127.0.0.1"
  # Reject characters and ports that net/url.Parse rejects before checking
  # the scheme. Keep this gate aligned with internal/urlutil.TestIsMintURL.
  if [[ "${url}" == *[[:cntrl:]]* ]]; then
    echo "${invalid_url}" >&2
    return 1
  fi
  if [[ "${url}" =~ ^([A-Za-z][A-Za-z0-9+.-]*)://(.*)$ ]]; then
    scheme="${BASH_REMATCH[1]}"
    rest="${BASH_REMATCH[2]}"
  else
    echo "${invalid_url}" >&2
    return 1
  fi
  authority="${rest%%[/?#]*}"
  if [[ -z "${authority}" ]]; then
    echo "${invalid_url}" >&2
    return 1
  fi
  if [[ "${authority}" == *@* ]]; then
    echo "::error::mint_url must not contain userinfo" >&2
    return 1
  fi
  if [[ "${authority}" == *[[:space:]]* ||
        ( "${authority}" != \[* && ! "${authority}" =~ ^[^:]+(:[0-9]*)?$ ) ||
        ( "${authority}" == \[* && ! "${authority}" =~ ^\[[^][]+\](:[0-9]*)?$ ) ]]; then
    echo "${invalid_url}" >&2
    return 1
  fi
  if [[ "${scheme}" == "https" ]]; then
    return 0
  fi
  if [[ "${scheme}" == "http" ]]; then
    host="${authority%%:*}"
    if [[ "${host}" == "localhost" || "${host}" == "127.0.0.1" ]]; then
      return 0
    fi
  fi
  echo "${invalid_url}" >&2
  return 1
}

_read_mint_url() {
  local file="$1"
  local value
  if ! value=$(yq -r '.mint_url // ""' "${file}"); then
    echo "::error::failed to read mint_url from ${file}" >&2
    exit 1
  fi
  if [[ -n "${value}" && "${value}" != "null" ]]; then
    printf '%s' "${value}"
  fi
}

if [[ -f "${_overlay}" ]]; then
  overlay=$(_read_mint_url "${_overlay}")
  if [[ -n "${overlay}" ]]; then
    _effective="${overlay}"
    _from_file=true
  elif [[ -f "${_base}" ]]; then
    base=$(_read_mint_url "${_base}")
    if [[ -n "${base}" ]]; then
      _effective="${base}"
      _from_file=true
    fi
  fi
elif [[ -f "${_base}" ]]; then
  base=$(_read_mint_url "${_base}")
  if [[ -n "${base}" ]]; then
    _effective="${base}"
    _from_file=true
  fi
fi

if ! _validate_resolved_mint_url "${_effective}"; then
  exit 1
fi

# File-sourced mint_url overrides the FULLSEND_MINT_URL snapshot; say so without
# echoing the URL or host (mint-token masks the endpoint in later steps).
if [[ "${_from_file}" == "true" && "${_effective}" != "${FALLBACK_MINT_URL:-}" ]]; then
  echo "::notice::mint_url from .fullsend config overrides FULLSEND_MINT_URL" >&2
fi

{
  printf 'mint_url=%s\n' "${_effective}"
} >>"${GITHUB_OUTPUT}"
