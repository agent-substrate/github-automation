#!/usr/bin/env bash
# Copyright 2026 The Agent Substrate Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Syncs AUTOMATION_NUDGE_* org Actions secret selected repositories to match
# enrolled active public org repositories derived from automation-runner repos.json.
# Requires a verified immutable release binary (--tag) or an explicit local binary (--bin).
set -euo pipefail

DEFAULT_REPO="agent-substrate/github-automation"
TMPDIR_CLEANUP=""

cleanup() {
  if [[ -n "${TMPDIR_CLEANUP}" ]]; then
    rm -rf -- "${TMPDIR_CLEANUP}"
  fi
}
trap cleanup EXIT

usage() {
  cat <<'EOF'
Usage:
  hack/sync-nudge-secrets.sh --org <org> --file <path/to/repos.json> (--tag <vX.Y.Z> | --bin <path>) [--repo <owner/repo>] [--self-repo <name>] [--dry-run]

Defaults:
  --repo       agent-substrate/github-automation
  --self-repo  automation-runner
EOF
}

die() {
  >&2 printf 'error: %s\n' "$*"
  exit 1
}

require_arg() {
  [[ "$2" -ge 2 ]] || die "missing value for $1"
}

validate_name() {
  local label="$1"
  local val="$2"
  if [[ ! "${val}" =~ ^[A-Za-z0-9._-]+$ ]] || [[ "${val}" == "." ]] || [[ "${val}" == ".." ]]; then
    die "invalid ${label}: ${val}"
  fi
}

validate_repo() {
  local repo="$1"
  if [[ ! "${repo}" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || [[ "/${repo}/" == */./* ]] || [[ "/${repo}/" == */../* ]]; then
    die "invalid repository ${repo}: expected owner/repo"
  fi
}

validate_tag() {
  local tag="$1"
  if [[ ! "${tag}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    die "invalid tag ${tag}: expected vX.Y.Z"
  fi
}

download_verified_binary() {
  local repo="$1"
  local tag="$2"
  local os arch
  os="$(uname -s)"
  arch="$(uname -m)"
  if [[ "${os}" != "Linux" || "${arch}" != "x86_64" ]]; then
    die "prebuilt release binaries are linux/amd64 only; pass --bin <path> on ${os}/${arch}"
  fi

  local rel_json is_immutable api_digest
  rel_json="$(gh release view "${tag}" --repo "${repo}" --json isImmutable,assets)"
  is_immutable="$(jq -r '.isImmutable' <<<"${rel_json}")"
  if [[ "${is_immutable}" != "true" ]]; then
    die "release ${repo}@${tag} is not immutable (isImmutable=${is_immutable})"
  fi
  api_digest="$(jq -r '.assets[] | select(.name == "github-automation-linux-amd64") | .digest // empty' <<<"${rel_json}")"
  if [[ ! "${api_digest}" =~ ^sha256:([0-9a-f]{64})$ ]]; then
    die "release ${repo}@${tag} is missing a valid sha256 digest for github-automation-linux-amd64"
  fi
  api_digest="${api_digest#sha256:}"

  TMPDIR_CLEANUP="$(mktemp -d)"
  local bin_path="${TMPDIR_CLEANUP}/github-automation-linux-amd64"
  local sha_path="${TMPDIR_CLEANUP}/github-automation-linux-amd64.sha256"
  local base_url="https://github.com/${repo}/releases/download/${tag}"

  curl --proto '=https' --proto-redir '=https' --tlsv1.2 --connect-timeout 15 --max-time 60 -fsSL --retry 3 --retry-connrefused \
    -o "${sha_path}" "${base_url}/github-automation-linux-amd64.sha256"
  curl --proto '=https' --proto-redir '=https' --tlsv1.2 --connect-timeout 15 --max-time 60 -fsSL --retry 3 --retry-connrefused \
    -o "${bin_path}" "${base_url}/github-automation-linux-amd64"

  local line_count file_sha file_name
  line_count="$(grep -cve '^[[:space:]]*$' "${sha_path}" || true)"
  if [[ "${line_count}" -ne 1 ]]; then
    die "unexpected checksum file format for ${repo}@${tag}"
  fi
  file_sha="$(awk '{print $1}' "${sha_path}")"
  file_name="$(awk '{print $2}' "${sha_path}")"
  if [[ "${file_name}" != "github-automation-linux-amd64" ]] || [[ "${file_sha}" != "${api_digest}" ]]; then
    die "checksum file for ${repo}@${tag} (${file_sha} ${file_name}) does not match release digest (${api_digest})"
  fi

  if command -v sha256sum >/dev/null 2>&1; then
    (cd "${TMPDIR_CLEANUP}" && sha256sum -c github-automation-linux-amd64.sha256 >/dev/null)
  else
    die "sha256sum is required to verify release binary"
  fi

  chmod 0700 "${bin_path}"
  VERIFIED_BIN="${bin_path}"
}

VERIFIED_BIN=""

main() {
  local org=""
  local file=""
  local repo="${DEFAULT_REPO}"
  local self_repo="automation-runner"
  local tag=""
  local bin=""
  local dry_run="false"
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --org) require_arg "$1" $#; org="$2"; shift 2 ;;
      --file) require_arg "$1" $#; file="$2"; shift 2 ;;
      --repo) require_arg "$1" $#; repo="$2"; shift 2 ;;
      --self-repo) require_arg "$1" $#; self_repo="$2"; shift 2 ;;
      --tag) require_arg "$1" $#; tag="$2"; shift 2 ;;
      --bin) require_arg "$1" $#; bin="$2"; shift 2 ;;
      --dry-run) dry_run="true"; shift ;;
      -h|--help|help) usage; exit 0 ;;
      *) die "unknown flag: $1" ;;
    esac
  done
  [[ -n "${org}" ]] || die "--org is required"
  [[ -n "${file}" ]] || die "--file is required"
  validate_name "org" "${org}"
  validate_name "self-repo" "${self_repo}"
  validate_repo "${repo}"
  [[ -f "${file}" ]] || die "missing repos config: ${file}"

  if [[ -n "${tag}" && -n "${bin}" ]]; then
    die "pass only one of --tag or --bin"
  fi
  if [[ -z "${tag}" && -z "${bin}" ]]; then
    die "one of --tag <vX.Y.Z> or --bin <path> is required"
  fi

  if [[ -n "${tag}" ]]; then
    validate_tag "${tag}"
    download_verified_binary "${repo}" "${tag}"
    bin="${VERIFIED_BIN}"
  else
    [[ -f "${bin}" && -x "${bin}" ]] || die "--bin must be an executable regular file: ${bin}"
    bin="$(cd "$(dirname -- "${bin}")" && pwd -P)/$(basename -- "${bin}")"
  fi

  local abs_file
  abs_file="$(cd "$(dirname -- "${file}")" && pwd -P)/$(basename -- "${file}")"

  local token="${GITHUB_TOKEN:-}"
  if [[ -z "${token}" ]]; then
    token="$(gh auth token)"
  fi
  [[ -n "${token}" ]] || die "GITHUB_TOKEN is empty and gh auth token returned nothing"

  local out
  out="$(GITHUB_TOKEN="${token}" "${bin}" runner-config list \
    "--file=${abs_file}" \
    "--self-repo=${self_repo}" \
    "--owner=${org}" \
    --source=org)"

  local repos="" repo_ids="" line
  while IFS= read -r line; do
    case "${line}" in
      repos=*) repos="${line#repos=}" ;;
      repo_ids=*) repo_ids="${line#repo_ids=}" ;;
    esac
  done <<<"${out}"
  jq -e 'type == "array" and all(.[]; type == "string")' <<<"${repos}" >/dev/null || die "invalid repos output"
  jq -e 'type == "array" and all(.[]; (type == "number") and (. == floor) and (. > 0))' <<<"${repo_ids}" >/dev/null || die "invalid repo_ids output"
  jq -ne --argjson r "${repos}" --argjson ids "${repo_ids}" '($r | length) == ($ids | length)' >/dev/null || die "repos and repo_ids length mismatch"

  printf 'org=%s\nrepos=%s\nrepo_ids=%s\n' "${org}" "${repos}" "${repo_ids}"
  if [[ "${dry_run}" == "true" ]]; then
    printf 'dry_run=true\n'
    return 0
  fi

  local payload secret visibility
  payload="$(jq -nc --argjson ids "${repo_ids}" '{selected_repository_ids: $ids}')"
  for secret in AUTOMATION_NUDGE_CLIENT_ID AUTOMATION_NUDGE_PRIVATE_KEY; do
    visibility="$(GH_TOKEN="${token}" gh api "orgs/${org}/actions/secrets/${secret}" --jq '.visibility')"
    if [[ "${visibility}" != "selected" ]]; then
      die "org secret ${org}/${secret} has visibility ${visibility}, expected selected"
    fi
  done
  for secret in AUTOMATION_NUDGE_CLIENT_ID AUTOMATION_NUDGE_PRIVATE_KEY; do
    GH_TOKEN="${token}" gh api --method PUT "orgs/${org}/actions/secrets/${secret}/repositories" --input - <<<"${payload}"
  done
  printf 'updated=AUTOMATION_NUDGE_CLIENT_ID,AUTOMATION_NUDGE_PRIVATE_KEY\n'
}

main "$@"
