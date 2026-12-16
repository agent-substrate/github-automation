# Reusable Workflows

Reusable workflows live under `.github/workflows/`. Caller templates live under `examples/caller-workflows/`. See [docs/architecture.md](architecture.md) for the trust model and tradeoffs, and [docs/onboarding.md](onboarding.md) for the repo onboarding checklist.

## Architecture

- Target repositories run `pr-gate.yaml`, `retest.yaml`, and `label.yaml` locally with `GITHUB_TOKEN` (no extra secrets).
- Target repositories call `nudge.yaml` with explicit `secrets:` mapping (no `secrets: inherit`) for an org-scoped doorbell App (`substrate-nudge-bot`) that has only `actions: write` (plus mandatory `metadata: read`), webhooks disabled, and is installed exclusively on the org's `automation-runner` repository.
- `automation-runner` holds the `substrate-owners-bot` and `substrate-merge-bot` private keys in `main`-only environments (`owners-bot` and `merge-bot`, `deployment: false`). It calls `runner-reconcile.yaml` and `runner-sweep.yaml` on `workflow_dispatch`.
- Every dispatch input is treated as an untrusted hint and validated by `github-automation runner-config` against `repos.json` checked out from live `refs/heads/main`. `pr-hold`, `owners-check`, and `merge-queue` re-derive repository state from GitHub and mint single-repo installation tokens with explicit permission subsets.
- `runner-reconcile.yaml` and `runner-sweep.yaml` fix `hold_label` to `DO NOT MERGE`, `check_name` to `owners`, and the environment names to `owners-bot` and `merge-bot`. `owners_app_id` is passed once from `automation-runner`'s caller workflows.
- `nudge.yaml` dispatches `reconcile.yaml` on `main` for PR, review, comment, merge-group, and `OWNERS`-push events, and dispatches `sweep.yaml` (`since=0s`) on `schedule` when no daily sweep is active or ran within the last 20 hours.

## Pinning And Release Binary Verification

- Target repositories pin `nudge.yaml`, `pr-gate.yaml`, `retest.yaml`, and `label.yaml` to `@v1` so updating the `v1` tag rolls out caller changes without per-repo PRs. `pr-gate.yaml`, `retest.yaml`, and `label.yaml` build from source with `CGO_ENABLED=0 GOTOOLCHAIN=local go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w"`.
- Pair the `refs/tags/v*` tag protection ruleset in `github-automation` with a branch ruleset blocking `refs/heads/v*`, and enable Immutable Releases on `github-automation`.
- `release.yaml` runs only on `push` of tags matching `refs/tags/vX.Y.Z` (job-level `contents: write`, no cache) and publishes `github-automation-linux-amd64` with its `.sha256` file built with `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOTOOLCHAIN=local go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w"`.
- `automation-runner`'s `reconcile.yaml` and `sweep.yaml` pin `uses:` to a 40-character lowercase commit SHA together with `automation_repo`, `binary_tag`, `binary_sha256`, and `owners_app_id`.
- Runtime jobs in `runner-reconcile.yaml` and `runner-sweep.yaml` download `github-automation-linux-amd64` over HTTPS into a fresh directory under `RUNNER_TEMP`, check it is a regular non-symlink file matching `binary_sha256` with `sha256sum -c`, and `chmod 0500` it before running `runner-config` or minting any App token.
- `examples/caller-workflows/runner-verify.yaml` runs on pull requests and pushes to `automation-runner` `main`. It rejects duplicate YAML keys, unexpected files in `.github/workflows/`, and unexpected top-level keys, checks that `reconcile.yaml` and `sweep.yaml` declare only `workflow_dispatch`, checks `reconcile.yaml`'s exact pass-through `with:` inputs, checks `sweep.yaml`'s `workflow_dispatch.inputs.since` choice (`45m`/`4h`/`24h`/`0s`, default `45m`), `run-name`, `concurrency`, and `with.since`, enforces top-level `permissions: {}` with job-level `permissions: { actions: write }` only on `reconcile.yaml` (and none on `sweep.yaml`), checks `secrets: inherit`, checks matching `automation_repo` (default `agent-substrate/github-automation`), SHA, `binary_tag`, `binary_sha256`, and `owners_app_id` pins, matches the exact `refs/heads/main` and `github.run_attempt == 1` guard, resolves peeled `refs/tags/<binary_tag>` to the pinned SHA, verifies the pinned commit is on `refs/heads/main`, verifies the published release asset against `binary_sha256`, rebuilds the pinned commit with the same Go version and flags to confirm `binary_sha256`, and runs `runner-config validate --file=repos.json`.

## Releasing And Upgrading

`hack/release.sh` wraps the steps below (defaulting to `--repo agent-substrate/github-automation` and `--remote upstream`; `purge-runner-runs` and `bump-runner-pr` require `--runner-repo`). For a standard patch release (including routine Go version bumps), run the single-command shortcut after merging to `main`:

```bash
hack/release.sh rollout v0.1.0 <commit-sha> [--sync-verify]
```

`rollout` runs `tag`, `move-v1` (unless `--skip-move-v1`), and opens signed-off bump pull requests on `agent-substrate/automation-runner` and `agent-substrate-plugins/automation-runner` (or any explicit `--runner-repo` targets). The individual steps are:

1. **Tag a release in `github-automation`.** After the pull request merges to `main`, push an annotated `vX.Y.Z` tag pointing to a commit on remote `main` (requires admin bypass on `protect-release-tags`), wait for `release.yaml`, confirm the release is immutable (`isImmutable: true`), and verify `github-automation-linux-amd64.sha256` against the GitHub Release asset digest:

   ```bash
   hack/release.sh tag v0.1.0 <commit-sha>
   ```

   Published immutable releases and tags cannot be replaced. Ship fixes as a new patch tag (`vX.Y.(Z+1)`).

2. **Upgrade `automation-runner` (one pull request per org).** Needed whenever Go code, `runner-reconcile.yaml`, or `runner-sweep.yaml` changes. Pass `--sync-verify` as well when `examples/caller-workflows/runner-verify.yaml` changed:

   ```bash
   hack/release.sh bump-runner v0.1.0 --runner-dir /path/to/automation-runner [--sync-verify]
   ```

   The script updates `uses:` (the 40-character commit SHA peeled from `vX.Y.Z`), `binary_tag`, and `binary_sha256` across `.github/workflows/reconcile.yaml` and `.github/workflows/sweep.yaml` without committing or pushing. With `--sync-verify`, it fetches `examples/caller-workflows/runner-verify.yaml` from the release commit and rewrites `EXPECTED_AUTOMATION_REPO` when `--repo` differs from `agent-substrate/github-automation`. When a release also changes the caller workflow structure in `examples/caller-workflows/runner-reconcile.yaml` or `runner-sweep.yaml` (such as permissions, triggers, concurrency, or `run-name`) or the `repos.json` schema (such as switching to `"enrolled"`), sync those files in the same PR before running `bump-runner --sync-verify`. Inspect the diff, commit with `-s`, push a branch, and open a pull request. Merge once `verify` passes and an approver signs off. Every enrolled repository picks up the new version on the next run.

3. **Move `v1` for target repositories (no per-repo pull requests).** Needed whenever `nudge.yaml`, `pr-gate.yaml`, `retest.yaml`, or `label.yaml` changes. Verifies the commit is on remote `main` and force-updates the annotated `v1` tag with `--force-with-lease` against the current remote tag OID:

   ```bash
   hack/release.sh move-v1 <commit-sha>
   ```

   Target repositories in both `agent-substrate` and `agent-substrate-plugins` reference `@v1`, so moving `v1` rolls out to every `@v1`-pinned repository across both organizations simultaneously. Target repositories only need pull requests when a caller file's own `on:` triggers, `if:` filter, or required inputs change (such as adding a workflow to `ci_workflows`), or for a breaking `v2` tag. When changing the dispatch contract between `nudge.yaml` and `runner-reconcile.yaml`, roll out an additive release first, or update `automation-runner` and `v1` together.

4. **Purge superseded `automation-runner` runs after security fixes or offboarding.** Existing runs check `github.run_attempt == 1`, and deleting older completed runs removes any history predating a runner fix or removing a repository from `repos.json`:

   ```bash
   hack/release.sh purge-runner-runs --runner-repo agent-substrate/automation-runner
   ```

5. **Roll back if needed.** For `automation-runner`, revert the full bump pull request (including `verify.yaml`, caller templates, and `repos.json` if the release changed build flags, caller structure, or `repos.json` schema; `bump-runner` alone works only between releases with identical build flags and schema) and purge runs from the bad commit if it was a security regression. For target-repo callers, run `hack/release.sh move-v1 <previous-commit-sha>`.

## `automation-runner` Environments And `repos.json`

| Environment | Required secrets | Deployment branch policy |
|---|---|---|
| `owners-bot` | `OWNERS_BOT_CLIENT_ID`, `OWNERS_BOT_PRIVATE_KEY` | `main` only |
| `merge-bot` | `MERGE_BOT_CLIENT_ID`, `MERGE_BOT_PRIVATE_KEY` | `main` only |

- `github-automation` manages active public repositories only because `automation-runner` runs publicly with `permissions: {}`. Repository listing skips private, archived, and disabled repositories, and `owners-check` and `merge-queue` call `GET /repos/{owner}/{repo}` to reject private, inactive, and non-canonical (redirect or alias) names before reading pull requests.
- Keep `AUTOMATION_NUDGE_CLIENT_ID` and `AUTOMATION_NUDGE_PRIVATE_KEY` org secret visibility on `selected`, limited to active public repositories enrolled in `repos.json` (never `automation-runner`, `github-admin`, `github-automation`, unenrolled repositories, or private repositories). After adding or removing a repository in `repos.json`, sync both secrets from `repos.json` (requires `admin:org` or a token with org `Secrets: write`):

```bash
hack/sync-nudge-secrets.sh --org agent-substrate --file /path/to/automation-runner/repos.json --tag <vX.Y.Z> [--dry-run]
```

Use the `binary_tag` pinned in `<org>/automation-runner/.github/workflows/reconcile.yaml`. On non-linux/amd64 hosts, build from that pinned tag and pass `--bin <path>`, or run `github-admin audit --org-config config/orgs/<org>.yaml --fix --dry-run=false` from [`agent-substrate/github-admin`](https://github.com/agent-substrate/github-admin).

- `runner-config list --source=org` (used by `hack/sync-nudge-secrets.sh`) fails if any `enrolled` entry does not match an active public repository in the organization with exact casing, catching typos, archived leftovers, and renames before updating org secret visibility.
- `owners-bot` and `merge-bot` can stay installed on `All repositories` without per-repo install clicks, relying on `repos.json`'s explicit opt-in allowlist and strict `CODEOWNERS` and rulesets on the infrastructure repositories (`automation-runner`, `github-admin`, `github-automation`). Installing both Apps on `selected` repositories enforces the same boundary at GitHub's layer as well, at the cost of updating each App installation when onboarding or offboarding a repository.
- Protect `automation-runner` with `protect-main` (pull request, admin review/write control, required `verify` check), `block-extra-branches`, and `block-tags`.
- Both `reconcile.yaml` and `sweep.yaml` callers and every job inside `runner-reconcile.yaml` and `runner-sweep.yaml` require `github.ref == 'refs/heads/main' && github.run_attempt == 1` so an `actions: write` token cannot replay historical runs at stale `repos.json` or workflow commits. Delete superseded runs on `automation-runner` after offboarding a repository or shipping a runner security fix.
- `automation-runner` passes `secrets: inherit` to `runner-reconcile.yaml` and `runner-sweep.yaml` because GitHub disallows `environment:` on a caller's `uses:` job. Keep unrelated secrets out of `automation-runner`.
- `repos.json` is an explicit opt-in allowlist with org defaults and optional per-repository field overrides:

```json
{
  "default": {
    "branches": "main"
  },
  "enrolled": {
    "repo-template": {},
    "example-with-releases": {
      "branches": "main,release-*,!release-0.*,!release-1.0"
    }
  }
}
```

- `default` is required and defines the default values inherited by every entry in `enrolled`. It requires `branches` and accepts optional `default_branch` (default `main`), `auto_merge` (default `false`), `merge_method` (`SQUASH`, `MERGE`, or `REBASE`, default `SQUASH`), and `enqueue` (default `true`; setting `false` skips `merge-queue` and `dequeue-queued` jobs so `owners` checks can soak without `merge-bot` enqueuing or dequeuing PRs).
- `enrolled` is required and maps each enrolled bare repository name (`.git` suffixes rejected, case-insensitive duplicates rejected) to an override object. `{}` inherits every field from `default`; setting any field overrides only that field. Unlisted repositories are rejected on dispatch before minting any App token and are skipped by sweeps.
- The runner repository itself, `github-admin`, and `github-automation` are always reserved and rejected if listed in `enrolled`. Private repositories are refused unconditionally and must not be listed in a public `repos.json`.
- Dispatch and sweep matching require exact casing against keys in `enrolled`.
- `branches` uses comma-separated `path.Match` patterns with optional `!` exclusions (`*` does not cross `/`), validated by `ownerscheck.ValidateBranchPatterns`. Keep it aligned with the repository's `require-owners` ruleset. Unknown fields, explicit `null`, and blank strings are rejected.

## Additional Organizations

Other organizations such as `agent-substrate-plugins` reuse `agent-substrate/github-automation` directly without forking it:

- Create a separate org-admin-only `automation-runner` repository in that organization with the same rulesets, `owners-bot` and `merge-bot` environments, and workflows pinned to an `agent-substrate/github-automation` release commit.
- Create dedicated `owners-bot`, `merge-bot`, and `nudge-bot` GitHub Apps for that organization. Never share App private keys across organizations.
- Update the bot actor names in the organization's caller workflows and `repo-template` to match its own App slugs, and sync its `AUTOMATION_NUDGE_*` org secrets with `github-admin audit --org-config config/orgs/<org>.yaml --fix --dry-run=false` or `hack/sync-nudge-secrets.sh --org <org> --file <path/to/repos.json> --tag <vX.Y.Z>`.
- When upgrading, run `hack/release.sh bump-runner` (and `purge-runner-runs` when needed) once per organization's `automation-runner`.

## Triggers, Concurrency, And Sweeps

- Keep `automation-nudge.yaml` and `owners-review-trigger.yaml` aligned across the default branch and active `release-*` branches because `merge_group` loads from `merge_group.head_sha` and `pull_request_review` loads from `refs/pull/N/merge`. Repositories with managed `release-*` branches must also widen `push.branches` in `automation-nudge.yaml` to match their managed branch patterns so `OWNERS` pushes on release branches trigger sweeps. When enabling the `owners-review-trigger` `conclusion` filter in `automation-nudge.yaml`, deploy the updated `owners-review-trigger.yaml` to the default branch and all active `release-*` branches first so existing PRs do not complete as `skipped`.
- Dispatch modes are mutually exclusive: `reconcile` (`head_sha`), `merge-queue` (`head_sha`, or `pr` with `comment_id`), `merge-group` (`base_ref` and `merge_group_head`), and `sweep` (no target fields).
- On `pull_request_target` `synchronize`, `nudge.yaml` sends a second `reconcile` dispatch for `event.before` when it differs from `head.sha`, so each SHA serializes in its own concurrency group.
- `runner-reconcile.yaml` sets `concurrency` on `owners-check` (`owners-<key>`) and `merge-queue` (`mq-<key>`) with `cancel-in-progress: false`, and omits `concurrency` on `pr-hold` so rapid comments cannot cancel a pending `/hold`. On `mode: merge-queue` with `comment_id`, `pr-hold` runs first using `merge-bot` (`contents: read`, `issues: write`, `pull-requests: write`) even when `enqueue: false`; when `/hold` applies (or repeats) or `/hold cancel` removes `DO NOT MERGE`, `owners-check` and (when `enqueue: true`) `merge-queue` reconcile immediately under `owners-<repo>-<head_sha>` and `mq-<repo>-<head_sha>` so they serialize with head-SHA reconciles.
- `runner-sweep.yaml` mints a read-only `owners-bot` installation token (`metadata: read`) to list active repositories from `/installation/repositories`, selects only repositories explicitly enrolled in `repos.json` via `runner-config list`, resolves one `runner_sha` from `refs/heads/main`, validates `since` (`0s` or a positive integer duration in `s`, `m`, or `h` up to `24h`), and fans out `sweep` (`owners-check --sweep`, 20m timeout) and `dequeue-queued` (`merge-queue --sweep-queued`) in parallel per repository. `reconcile.yaml` in `sweep` mode (triggered by pushes touching `**/OWNERS`) runs `owners-check --sweep --since=0s` (20m timeout) followed by `merge-queue --sweep-queued`.
- `owners-check --sweep` first backfills active `AWAITING_CHECKS` merge-queue entries on managed branches that are missing an `owners` check after a 5-minute grace period (or stuck evaluating past 10 minutes) so a lost `merge_group` dispatch recovers at the next sweep. It then evaluates open PR head SHAs with bounded concurrency (2 workers) and singleflight `OWNERS` and ref caching, stopping early on secondary rate limits or if GitHub's `core` or `graphql` `X-RateLimit-Remaining` drops below `max(1000, 20% of X-RateLimit-Limit)` so large sweeps do not starve real-time `reconcile` runs.
- Sweeps never enqueue pull requests; they only refresh `owners` Check Runs (including stalled `merge_group` entries) and dequeue queued pull requests that are now held, draft, or unapproved.
- `examples/caller-workflows/runner-sweep.yaml` accepts only `workflow_dispatch` (`since` restricted to `45m`, `4h`, `24h`, or `0s`, `run-name: "sweep (${{ inputs.since }})"`, `concurrency: { group: sweep-${{ inputs.since }}, cancel-in-progress: false }`) so GitHub's 60-day public-repo `on: schedule` auto-disable never disables it and burst dispatches collapse without cancelling `reconcile.yaml` runs. Inside `runner-reconcile.yaml`, `resolve` (`permissions: { actions: read }`, zero secrets, skipped when `mode == "sweep"`) checks the age of the latest non-cancelled/non-skipped/non-startup_failure `sweep.yaml` run; when stale by 30-40 minutes (`45m`), 40m-3.5h (`4h`), 3.5h-22h (`24h`), or 22h+ (`0s`), the isolated zero-secret `sweep-fallback` job (`permissions: { actions: write }`, `concurrency: sweep-fallback`, `continue-on-error: true`, while `pr-hold`, `owners-check`, and `merge-queue` explicitly set `permissions: {}`) re-checks freshness and dispatches `sweep.yaml`. Daily full `0s` sweeps are driven by a separate `automation-sweep-nudge.yaml` (`17 7 * * *`) workflow across enrolled repositories (kept separate from `automation-nudge.yaml` so 60-day inactivity on a dormant repo only pauses its daily cron, not PR nudges), staggered per repo and deduplicated in `nudge.yaml` against active `display_title == "sweep (0s)"` runs, successful runs within 20 hours, or 2+ failed/timed-out runs within 2 hours (allowing one retry on a transient outage without a multi-repo storm).
- `retest`, `label`, and `pr-hold` omit `concurrency` so rapid comments do not drop intermediate runs.

## Shared Doorbell Tradeoffs

Any workflow able to read `AUTOMATION_NUDGE_PRIVATE_KEY` in an enrolled repository can act as `substrate-nudge-bot` (`actions: write` on `automation-runner`). It cannot mint `owners-bot` or `merge-bot` tokens, read secrets or variables, approve pull requests, forge Check Runs, or enqueue ineligible pull requests, because every write re-derives state from GitHub and `owners-check` skips publishing fail-closed failures until a target SHA is confirmed. It can still disrupt availability or run history on `automation-runner` by cancelling or deleting runs and logs, disabling workflows, self-approving fork PR runs on a public runner (which carry no secrets), or suspending/uninstalling the doorbell App installation. Monitor non-dispatch audit events for the doorbell App and alert on `sweep.yaml` run age.

## Public Repository Policy

Public repositories block `pull_request_target` by default with `startup_failure`. Add a repository Actions policy (`POST /repos/{owner}/{repo}/actions/policies`) scoped to `.github/workflows/automation-nudge.yaml` (and `.github/workflows/pr-gate.yaml` if used) covering `pull_request_target`, `merge_group`, `workflow_run`, `issue_comment`, and `push`. `automation-sweep-nudge.yaml` uses only `schedule` and does not need `pull_request_target`.

## Known Constraints

- Merge queues on branches covered by `owners-check` must use `SQUASH`. `merge_group` verification expects each queued commit to be a single-parent squash commit whose changed files are a subset of the PR's evaluated paths.
- `substrate-merge-bot` requires `contents: write` alongside `merge_queues: write`, `pull_requests: write`, `issues: write`, and `checks: read`; GitHub rejects `enqueuePullRequest` with `Resource not accessible by integration` under `contents: read`.
- If a push on any branch introduces invalid YAML in `.github/workflows/owners-review-trigger.yaml` (such as empty `steps: []`), GitHub can overwrite its registered `name` in `/actions/workflows` to its file path, preventing `automation-nudge.yaml`'s `workflow_run` trigger from matching until the file is updated on the default branch.
- `owners-check` skips publishing PR-head Check Runs when the target SHA matches any live `refs/heads/gh-readonly-queue/*` ref, and skips `merge_group` runs when `merge_group_head` is neither in `repository.mergeQueue(branch).entries` nor an active single-segment ref under `refs/heads/gh-readonly-queue/<base>/`.
