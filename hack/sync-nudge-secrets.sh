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
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"

usage() {
  cat <<'EOF'
Usage:
  hack/sync-nudge-secrets.sh --org <org> --file <path/to/repos.json> [--self-repo <name>] [--bin <path>] [--dry-run]

Defaults:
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

main() {
  local org=""
  local file=""
  local self_repo="automation-runner"
  local bin=""
  local dry_run="false"
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --org) require_arg "$1" $#; org="$2"; shift 2 ;;
      --file) require_arg "$1" $#; file="$2"; shift 2 ;;
      --self-repo) require_arg "$1" $#; self_repo="$2"; shift 2 ;;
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
  [[ -f "${file}" ]] || die "missing repos config: ${file}"

  local abs_file
  abs_file="$(cd "$(dirname -- "${file}")" && pwd -P)/$(basename -- "${file}")"

  local token="${GITHUB_TOKEN:-}"
  if [[ -z "${token}" ]]; then
    token="$(gh auth token)"
  fi
  [[ -n "${token}" ]] || die "GITHUB_TOKEN is empty and gh auth token returned nothing"

  local out
  if [[ -n "${bin}" ]]; then
    out="$(GITHUB_TOKEN="${token}" "${bin}" runner-config list \
      "--file=${abs_file}" \
      "--self-repo=${self_repo}" \
      "--owner=${org}" \
      --source=org)"
  else
    out="$(cd "${REPO_ROOT}" && GITHUB_TOKEN="${token}" go run ./cmd/github-automation runner-config list \
      "--file=${abs_file}" \
      "--self-repo=${self_repo}" \
      "--owner=${org}" \
      --source=org)"
  fi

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

  local payload secret
  payload="$(jq -nc --argjson ids "${repo_ids}" '{selected_repository_ids: $ids}')"
  for secret in AUTOMATION_NUDGE_CLIENT_ID AUTOMATION_NUDGE_PRIVATE_KEY; do
    GH_TOKEN="${token}" gh api --method PUT "orgs/${org}/actions/secrets/${secret}/repositories" --input - <<<"${payload}"
  done
  printf 'updated=AUTOMATION_NUDGE_CLIENT_ID,AUTOMATION_NUDGE_PRIVATE_KEY\n'
}

main "$@"
