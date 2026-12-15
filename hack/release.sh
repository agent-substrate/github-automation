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

# Cuts immutable github-automation releases, moves the v1 caller tag,
# updates automation-runner workflow pins, and purges superseded runner runs.
set -euo pipefail

DEFAULT_REPO="agent-substrate/github-automation"
DEFAULT_REMOTE="upstream"
DEFAULT_RUNNER_REPOS=(
  "agent-substrate/automation-runner"
  "agent-substrate-plugins/automation-runner"
)

CLEANUP_DIRS=()
cleanup() {
  if [[ "${#CLEANUP_DIRS[@]}" -gt 0 ]]; then
    local d
    for d in "${CLEANUP_DIRS[@]}"; do
      [[ -n "${d}" ]] && rm -rf -- "${d}"
    done
  fi
}
trap cleanup EXIT

usage() {
  cat <<'EOF'
Usage:
  hack/release.sh tag <vX.Y.Z> <commit-sha> [--repo <owner/repo>] [--remote <name>]
  hack/release.sh move-v1 <commit-sha> [--repo <owner/repo>] [--remote <name>]
  hack/release.sh bump-runner <vX.Y.Z> --runner-dir <path> [--repo <owner/repo>] [--sync-verify]
  hack/release.sh bump-runner-pr <vX.Y.Z> --runner-repo <owner/repo> [--repo <owner/repo>] [--sync-verify]
  hack/release.sh rollout <vX.Y.Z> <commit-sha> [--repo <owner/repo>] [--remote <name>] [--runner-repo <owner/repo>...] [--sync-verify] [--skip-move-v1]
  hack/release.sh purge-runner-runs --runner-repo <owner/repo>

Defaults:
  --repo         agent-substrate/github-automation
  --remote       upstream
  --runner-repo  agent-substrate/automation-runner and agent-substrate-plugins/automation-runner
                 (for rollout with default --repo; required explicitly for non-default --repo)
EOF
}

die() {
  >&2 printf 'error: %s\n' "$*"
  exit 1
}

require_arg() {
  [[ "$2" -ge 2 ]] || die "missing value for $1"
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

validate_sha() {
  local sha="$1"
  if [[ ! "${sha}" =~ ^[0-9a-f]{40}$ ]]; then
    die "invalid commit SHA ${sha}: expected 40 lowercase hex characters"
  fi
}

verify_commit_on_main() {
  local repo="$1"
  local sha="$2"
  local cmp status merge_base
  cmp="$(gh api "repos/${repo}/compare/${sha}...refs/heads/main" --jq '[.status, .merge_base_commit.sha] | @tsv')"
  IFS=$'\t' read -r status merge_base <<<"${cmp}"
  if [[ ( "${status}" != "identical" && "${status}" != "ahead" ) || "${merge_base}" != "${sha}" ]]; then
    die "commit ${sha} is not on ${repo} main (status=${status}, merge_base=${merge_base})"
  fi
}

RELEASE_COMMIT=""
RELEASE_SHA256=""

fetch_verified_release() {
  local repo="$1"
  local tag="$2"
  local rel_json is_immutable api_digest sha_line file_sha file_name ref_json ref_type ref_sha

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

  sha_line="$(curl --proto '=https' --proto-redir '=https' --tlsv1.2 --connect-timeout 15 --max-time 60 -fsSL --retry 3 --retry-connrefused \
    "https://github.com/${repo}/releases/download/${tag}/github-automation-linux-amd64.sha256")"
  file_sha="$(awk '{print $1}' <<<"${sha_line}")"
  file_name="$(awk '{print $2}' <<<"${sha_line}")"
  if [[ "${file_name}" != "github-automation-linux-amd64" ]] || [[ "${file_sha}" != "${api_digest}" ]]; then
    die "checksum file for ${repo}@${tag} (${file_sha} ${file_name}) does not match release digest (${api_digest})"
  fi

  ref_json="$(gh api "repos/${repo}/git/ref/tags/${tag}")"
  ref_type="$(jq -r '.object.type' <<<"${ref_json}")"
  ref_sha="$(jq -r '.object.sha' <<<"${ref_json}")"
  while [[ "${ref_type}" == "tag" ]]; do
    validate_sha "${ref_sha}"
    ref_json="$(gh api "repos/${repo}/git/tags/${ref_sha}")"
    ref_type="$(jq -r '.object.type' <<<"${ref_json}")"
    ref_sha="$(jq -r '.object.sha' <<<"${ref_json}")"
  done
  if [[ "${ref_type}" != "commit" ]]; then
    die "tag ${repo}@${tag} resolved to ${ref_type}, expected commit"
  fi
  validate_sha "${ref_sha}"
  RELEASE_COMMIT="${ref_sha}"
  RELEASE_SHA256="${api_digest}"
}

cmd_tag() {
  local tag="${1:-}"
  local sha="${2:-}"
  [[ -n "${tag}" && -n "${sha}" ]] || { usage >&2; exit 1; }
  shift 2
  local repo="${DEFAULT_REPO}"
  local remote="${DEFAULT_REMOTE}"
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) require_arg "$1" $#; repo="$2"; shift 2 ;;
      --remote) require_arg "$1" $#; remote="$2"; shift 2 ;;
      *) die "unknown flag: $1" ;;
    esac
  done
  validate_tag "${tag}"
  validate_sha "${sha}"
  validate_repo "${repo}"
  git cat-file -e "${sha}^{commit}" 2>/dev/null || die "commit ${sha} not found locally; fetch ${remote} first"
  verify_commit_on_main "${repo}" "${sha}"

  git tag -a "${tag}" -m "${tag}" "${sha}"
  git push "${remote}" "refs/tags/${tag}"

  local attempt rel_json count
  printf 'waiting for %s release %s assets ...\n' "${repo}" "${tag}"
  for attempt in $(seq 1 60); do
    if rel_json="$(gh release view "${tag}" --repo "${repo}" --json assets 2>/dev/null)"; then
      count="$(jq '[.assets[] | select(.name == "github-automation-linux-amd64" or .name == "github-automation-linux-amd64.sha256")] | length' <<<"${rel_json}")"
      if [[ "${count}" -eq 2 ]]; then
        fetch_verified_release "${repo}" "${tag}"
        if [[ "${RELEASE_COMMIT}" != "${sha}" ]]; then
          die "remote tag ${tag} resolved to ${RELEASE_COMMIT}, expected ${sha}"
        fi
        printf 'tag=%s\ncommit=%s\nsha256=%s\nimmutable=true\n' "${tag}" "${RELEASE_COMMIT}" "${RELEASE_SHA256}"
        return 0
      fi
    fi
    sleep 3
  done
  die "timed out waiting for ${repo} release ${tag} (attempt ${attempt})"
}

cmd_move_v1() {
  local sha="${1:-}"
  [[ -n "${sha}" ]] || { usage >&2; exit 1; }
  shift
  local repo="${DEFAULT_REPO}"
  local remote="${DEFAULT_REMOTE}"
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) require_arg "$1" $#; repo="$2"; shift 2 ;;
      --remote) require_arg "$1" $#; remote="$2"; shift 2 ;;
      *) die "unknown flag: $1" ;;
    esac
  done
  validate_sha "${sha}"
  validate_repo "${repo}"
  git cat-file -e "${sha}^{commit}" 2>/dev/null || die "commit ${sha} not found locally; fetch ${remote} first"
  verify_commit_on_main "${repo}" "${sha}"

  local old_v1
  old_v1="$(gh api "repos/${repo}/git/ref/tags/v1" --jq .object.sha)"
  validate_sha "${old_v1}"
  git tag -fa v1 -m "v1" "${sha}"
  git push --force-with-lease="refs/tags/v1:${old_v1}" "${remote}" refs/tags/v1
}

rewrite_runner_workflow() {
  local file="$1"
  local uses_prefix="$2"
  local sha="$3"
  local tag="$4"
  local digest="$5"
  local tmp
  tmp="$(mktemp "${file}.XXXXXX")"
  if ! awk -v prefix="${uses_prefix}" -v sha="${sha}" -v tag="${tag}" -v digest="${digest}" '
    {
      if (index($0, "uses: " prefix "@") > 0) {
        pos = index($0, "@")
        print substr($0, 1, pos) sha " # " tag
        uses_n++
      } else if (index($0, "binary_tag:") > 0) {
        pos = index($0, "binary_tag:")
        print substr($0, 1, pos + 10) " " tag
        tag_n++
      } else if (index($0, "binary_sha256:") > 0) {
        pos = index($0, "binary_sha256:")
        print substr($0, 1, pos + 13) " \"" digest "\""
        sha_n++
      } else {
        print
      }
    }
    END {
      if (uses_n != 1 || tag_n != 1 || sha_n != 1) {
        exit 2
      }
    }
  ' "${file}" > "${tmp}"; then
    rm -f "${tmp}"
    die "failed to rewrite expected pin lines in ${file}"
  fi
  mv "${tmp}" "${file}"
}

sync_runner_verify() {
  local repo="$1"
  local sha="$2"
  local dest="$3"
  local raw_tmp out_tmp
  raw_tmp="$(mktemp "${dest}.XXXXXX")"
  if ! gh api -H 'Accept: application/vnd.github.raw+json' \
    "repos/${repo}/contents/examples/caller-workflows/runner-verify.yaml?ref=${sha}" > "${raw_tmp}"; then
    rm -f "${raw_tmp}"
    die "failed to fetch runner-verify.yaml from ${repo}@${sha}"
  fi
  if [[ "${repo}" == "${DEFAULT_REPO}" ]]; then
    mv "${raw_tmp}" "${dest}"
    return 0
  fi
  out_tmp="$(mktemp "${dest}.XXXXXX")"
  if ! awk -v want="EXPECTED_AUTOMATION_REPO: ${DEFAULT_REPO}" -v repl="EXPECTED_AUTOMATION_REPO: ${repo}" '
    {
      pos = index($0, want)
      if (pos > 0 && substr($0, pos) == want) {
        print substr($0, 1, pos - 1) repl
        n++
      } else {
        print
      }
    }
    END {
      if (n != 1) {
        exit 2
      }
    }
  ' "${raw_tmp}" > "${out_tmp}"; then
    rm -f "${raw_tmp}" "${out_tmp}"
    die "failed to set EXPECTED_AUTOMATION_REPO in ${dest}"
  fi
  rm -f "${raw_tmp}"
  mv "${out_tmp}" "${dest}"
}

cmd_bump_runner() {
  local tag="${1:-}"
  [[ -n "${tag}" ]] || { usage >&2; exit 1; }
  shift
  local repo="${DEFAULT_REPO}"
  local runner_dir=""
  local sync_verify="false"
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) require_arg "$1" $#; repo="$2"; shift 2 ;;
      --runner-dir) require_arg "$1" $#; runner_dir="$2"; shift 2 ;;
      --sync-verify) sync_verify="true"; shift ;;
      *) die "unknown flag: $1" ;;
    esac
  done
  validate_tag "${tag}"
  validate_repo "${repo}"
  [[ -n "${runner_dir}" ]] || die "--runner-dir is required"

  local reconcile="${runner_dir}/.github/workflows/reconcile.yaml"
  local sweep="${runner_dir}/.github/workflows/sweep.yaml"
  [[ -f "${reconcile}" ]] || die "missing ${reconcile}"
  [[ -f "${sweep}" ]] || die "missing ${sweep}"

  fetch_verified_release "${repo}" "${tag}"
  rewrite_runner_workflow "${reconcile}" "${repo}/.github/workflows/runner-reconcile.yaml" "${RELEASE_COMMIT}" "${tag}" "${RELEASE_SHA256}"
  rewrite_runner_workflow "${sweep}" "${repo}/.github/workflows/runner-sweep.yaml" "${RELEASE_COMMIT}" "${tag}" "${RELEASE_SHA256}"
  if [[ "${sync_verify}" == "true" ]]; then
    sync_runner_verify "${repo}" "${RELEASE_COMMIT}" "${runner_dir}/.github/workflows/verify.yaml"
  fi
  printf 'updated %s to %s (%s, sha256=%s)\n' "${runner_dir}" "${tag}" "${RELEASE_COMMIT}" "${RELEASE_SHA256}"
  printf 'review git -C %s diff, commit with -s, push a branch, and open a pull request.\n' "${runner_dir}"
}

open_runner_bump_pr() {
  local tag="$1"
  local repo="$2"
  local runner_repo="$3"
  local sync_verify="$4"

  local branch tmp_dir body_file
  branch="bump-${tag#v}"
  branch="${branch//./-}"
  tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/bump-runner.XXXXXX")"
  CLEANUP_DIRS+=("${tmp_dir}")
  body_file="${tmp_dir}/pr-body.md"

  git clone --quiet "https://github.com/${runner_repo}.git" "${tmp_dir}/repo"
  git -C "${tmp_dir}/repo" checkout --quiet -b "${branch}"
  if [[ "${sync_verify}" == "true" ]]; then
    cmd_bump_runner "${tag}" --repo "${repo}" --runner-dir "${tmp_dir}/repo" --sync-verify
  else
    cmd_bump_runner "${tag}" --repo "${repo}" --runner-dir "${tmp_dir}/repo"
  fi
  if [[ -z "$(git -C "${tmp_dir}/repo" status --porcelain)" ]]; then
    printf '%s is already at %s, skipping PR\n' "${runner_repo}" "${tag}"
    return 0
  fi
  git -C "${tmp_dir}/repo" add .github/workflows/reconcile.yaml .github/workflows/sweep.yaml
  if [[ "${sync_verify}" == "true" ]]; then
    git -C "${tmp_dir}/repo" add .github/workflows/verify.yaml
  fi
  git -C "${tmp_dir}/repo" commit -s -m "bump github-automation to ${tag}"
  git -C "${tmp_dir}/repo" push origin "HEAD:refs/heads/${branch}"
  cat > "${body_file}" <<EOF
Bumps \`${repo}\` workflow pins to immutable release \`${tag}\` (\`${RELEASE_COMMIT}\`, \`sha256:${RELEASE_SHA256}\`).
EOF
  gh pr create \
    --repo "${runner_repo}" \
    --base main \
    --head "${branch}" \
    --title "Bump github-automation to ${tag}" \
    --body-file "${body_file}"
}

cmd_bump_runner_pr() {
  local tag="${1:-}"
  [[ -n "${tag}" ]] || { usage >&2; exit 1; }
  shift
  local repo="${DEFAULT_REPO}"
  local runner_repo=""
  local sync_verify="false"
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) require_arg "$1" $#; repo="$2"; shift 2 ;;
      --runner-repo) require_arg "$1" $#; runner_repo="$2"; shift 2 ;;
      --sync-verify) sync_verify="true"; shift ;;
      *) die "unknown flag: $1" ;;
    esac
  done
  validate_tag "${tag}"
  validate_repo "${repo}"
  [[ -n "${runner_repo}" ]] || die "--runner-repo is required"
  validate_repo "${runner_repo}"
  fetch_verified_release "${repo}" "${tag}"
  open_runner_bump_pr "${tag}" "${repo}" "${runner_repo}" "${sync_verify}"
}

cmd_rollout() {
  local tag="${1:-}"
  local sha="${2:-}"
  [[ -n "${tag}" && -n "${sha}" ]] || { usage >&2; exit 1; }
  shift 2
  local repo="${DEFAULT_REPO}"
  local remote="${DEFAULT_REMOTE}"
  local sync_verify="false"
  local skip_move_v1="false"
  local runner_repos=()
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --repo) require_arg "$1" $#; repo="$2"; shift 2 ;;
      --remote) require_arg "$1" $#; remote="$2"; shift 2 ;;
      --runner-repo) require_arg "$1" $#; runner_repos+=("$2"); shift 2 ;;
      --sync-verify) sync_verify="true"; shift ;;
      --skip-move-v1) skip_move_v1="true"; shift ;;
      *) die "unknown flag: $1" ;;
    esac
  done
  validate_tag "${tag}"
  validate_sha "${sha}"
  validate_repo "${repo}"
  if [[ "${#runner_repos[@]}" -eq 0 ]]; then
    if [[ "${repo}" == "${DEFAULT_REPO}" ]]; then
      runner_repos=("${DEFAULT_RUNNER_REPOS[@]}")
    else
      die "--runner-repo is required when --repo differs from ${DEFAULT_REPO}"
    fi
  fi
  local r
  for r in "${runner_repos[@]}"; do
    validate_repo "${r}"
  done

  cmd_tag "${tag}" "${sha}" --repo "${repo}" --remote "${remote}"
  if [[ "${skip_move_v1}" != "true" ]]; then
    cmd_move_v1 "${sha}" --repo "${repo}" --remote "${remote}"
  fi
  for r in "${runner_repos[@]}"; do
    open_runner_bump_pr "${tag}" "${repo}" "${r}" "${sync_verify}"
  done
}

cmd_purge_runner_runs() {
  local runner_repo=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --runner-repo) require_arg "$1" $#; runner_repo="$2"; shift 2 ;;
      *) die "unknown flag: $1" ;;
    esac
  done
  [[ -n "${runner_repo}" ]] || die "--runner-repo is required"
  validate_repo "${runner_repo}"
  local head_sha count id
  head_sha="$(gh api "repos/${runner_repo}/git/ref/heads/main" --jq .object.sha)"
  validate_sha "${head_sha}"
  count=0
  while IFS= read -r id; do
    if [[ -n "${id}" ]]; then
      gh api --method DELETE "repos/${runner_repo}/actions/runs/${id}" >/dev/null
      count=$((count + 1))
    fi
  done < <(gh api --paginate "repos/${runner_repo}/actions/runs?per_page=100" \
    --jq ".workflow_runs[] | select(.status == \"completed\" and .head_sha != \"${head_sha}\") | .id")
  printf 'deleted %d completed runs on %s (kept %s)\n' "${count}" "${runner_repo}" "${head_sha}"
}

main() {
  local cmd="${1:-}"
  case "${cmd}" in
    tag) shift; cmd_tag "$@" ;;
    move-v1) shift; cmd_move_v1 "$@" ;;
    bump-runner) shift; cmd_bump_runner "$@" ;;
    bump-runner-pr) shift; cmd_bump_runner_pr "$@" ;;
    rollout) shift; cmd_rollout "$@" ;;
    purge-runner-runs) shift; cmd_purge_runner_runs "$@" ;;
    -h|--help|help) usage ;;
    *) usage >&2; exit 1 ;;
  esac
}

main "$@"
