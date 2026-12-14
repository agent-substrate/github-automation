# Reusable Workflows

Reusable workflows live under `.github/workflows/`. Caller templates live under `examples/caller-workflows/`. See [docs/architecture.md](architecture.md) for the trust model and tradeoffs, and [docs/onboarding.md](onboarding.md) for the repo onboarding checklist.

## Architecture

- Target repositories run `pr-gate.yaml` and `retest.yaml` locally with `GITHUB_TOKEN` (no extra secrets).
- Target repositories call `nudge.yaml` with explicit `secrets:` mapping (no `secrets: inherit`) for an org-scoped doorbell App (`substrate-nudge-bot`) that has only `actions: write` (plus mandatory `metadata: read`), webhooks disabled, and is installed exclusively on the org's `automation-runner` repository.
- `automation-runner` holds the `substrate-owners-bot` and `substrate-merge-bot` private keys in `main`-only environments (`owners-bot` and `merge-bot`, `deployment: false`). It calls `runner-reconcile.yaml` on `workflow_dispatch` and `runner-sweep.yaml` on schedule.
- Every dispatch input is treated as an untrusted hint and validated by `github-automation runner-config` against `repos.json` checked out from live `refs/heads/main`. Both `owners-check` and `merge-queue` re-derive repository state from GitHub and mint single-repo installation tokens with explicit permission subsets.
- `runner-reconcile.yaml` and `runner-sweep.yaml` fix `hold_label` to `DO NOT MERGE`, `check_name` to `owners`, and the environment names to `owners-bot` and `merge-bot`. `owners_app_id` is passed once from `automation-runner`'s caller workflows.
- `nudge.yaml` always dispatches `reconcile.yaml` on `main`.

## Pinning And Release Binary Verification

- Target repositories pin `nudge.yaml`, `pr-gate.yaml`, and `retest.yaml` to `@v1` so updating the `v1` tag rolls out caller changes without per-repo PRs. `pr-gate.yaml` and `retest.yaml` build from source with `CGO_ENABLED=0 GOTOOLCHAIN=local go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w"`.
- Pair the `refs/tags/v*` tag protection ruleset in `github-automation` with a branch ruleset blocking `refs/heads/v*`, and enable Immutable Releases on `github-automation`.
- `release.yaml` runs only on `push` of tags matching `refs/tags/vX.Y.Z` (job-level `contents: write`, no cache) and publishes `github-automation-linux-amd64` with its `.sha256` file built with `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOTOOLCHAIN=local go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w"`.
- `automation-runner`'s `reconcile.yaml` and `sweep.yaml` pin `uses:` to a 40-character lowercase commit SHA together with `automation_repo`, `binary_tag`, `binary_sha256`, and `owners_app_id`.
- Runtime jobs in `runner-reconcile.yaml` and `runner-sweep.yaml` download `github-automation-linux-amd64` over HTTPS into a fresh directory under `RUNNER_TEMP`, check it is a regular non-symlink file matching `binary_sha256` with `sha256sum -c`, and `chmod 0500` it before running `runner-config` or minting any App token.
- `examples/caller-workflows/runner-verify.yaml` runs on pull requests and pushes to `automation-runner` `main`. It rejects duplicate YAML keys and unexpected files in `.github/workflows/`, checks that `reconcile.yaml` and `sweep.yaml` declare only the expected `on:` triggers, set top-level `permissions: {}` with no job-level `permissions` and `secrets: inherit`, share matching `automation_repo` (default `agent-substrate/github-automation`), SHA, `binary_tag`, `binary_sha256`, and `owners_app_id` pins, match the exact `refs/heads/main` and `github.run_attempt == 1` guard, resolves peeled `refs/tags/<binary_tag>` to the pinned SHA, verifies the pinned commit is on `refs/heads/main`, verifies the published release asset against `binary_sha256`, rebuilds the pinned commit with the same Go version and flags to confirm `binary_sha256`, and runs `runner-config validate --file=repos.json`.

## Releasing And Upgrading

`hack/release.sh` wraps the four steps below (defaulting to `--repo agent-substrate/github-automation` and `--remote upstream`; `purge-runner-runs` requires `--runner-repo`).

1. **Tag a release in `github-automation`.** After the pull request merges to `main`, push an annotated `vX.Y.Z` tag pointing to a commit on remote `main` (requires admin bypass on `protect-release-tags`), wait for `release.yaml`, confirm the release is immutable (`isImmutable: true`), and verify `github-automation-linux-amd64.sha256` against the GitHub Release asset digest:

   ```bash
   hack/release.sh tag v0.1.0 <commit-sha>
   ```

   Published immutable releases and tags cannot be replaced. Ship fixes as a new patch tag (`vX.Y.(Z+1)`).

2. **Upgrade `automation-runner` (one pull request per org).** Needed whenever Go code, `runner-reconcile.yaml`, or `runner-sweep.yaml` changes. Pass `--sync-verify` as well when `examples/caller-workflows/runner-verify.yaml` changed:

   ```bash
   hack/release.sh bump-runner v0.1.0 --runner-dir /path/to/automation-runner [--sync-verify]
   ```

   The script updates `uses:` (the 40-character commit SHA peeled from `vX.Y.Z`), `binary_tag`, and `binary_sha256` across `.github/workflows/reconcile.yaml` and `.github/workflows/sweep.yaml` without committing or pushing. With `--sync-verify`, it fetches `examples/caller-workflows/runner-verify.yaml` from the release commit and rewrites `EXPECTED_AUTOMATION_REPO` when `--repo` differs from `agent-substrate/github-automation`. Inspect the diff, commit with `-s`, push a branch, and open a pull request. Merge once `verify` passes and an approver signs off. Every active non-excluded repository picks up the new version on the next run.

3. **Move `v1` for target repositories (no per-repo pull requests).** Needed whenever `nudge.yaml`, `pr-gate.yaml`, or `retest.yaml` changes. Verifies the commit is on remote `main` and force-updates the annotated `v1` tag with `--force-with-lease` against the current remote tag OID:

   ```bash
   hack/release.sh move-v1 <commit-sha>
   ```

   Target repositories in both `agent-substrate` and `agent-substrate-plugins` reference `@v1`, so moving `v1` rolls out to every `@v1`-pinned repository across both organizations simultaneously. Target repositories only need pull requests when a caller file's own `on:` triggers, `if:` filter, or required inputs change (such as adding a workflow to `ci_workflows`), or for a breaking `v2` tag. When changing the dispatch contract between `nudge.yaml` and `runner-reconcile.yaml`, roll out an additive release first, or update `automation-runner` and `v1` together.

4. **Purge superseded `automation-runner` runs after security fixes or opt-outs.** Existing runs check `github.run_attempt == 1`, and deleting older completed runs removes any history predating a runner fix or adding a repository to `exclude`:

   ```bash
   hack/release.sh purge-runner-runs --runner-repo agent-substrate/automation-runner
   ```

5. **Roll back if needed.** For `automation-runner`, revert the bump pull request (or re-run `bump-runner` with the previous `vX.Y.Z`) and purge runs from the bad commit if it was a security regression. For target-repo callers, run `hack/release.sh move-v1 <previous-commit-sha>`.

## `automation-runner` Environments And `repos.json`

| Environment | Required secrets | Deployment branch policy |
|---|---|---|
| `owners-bot` | `OWNERS_BOT_CLIENT_ID`, `OWNERS_BOT_PRIVATE_KEY` | `main` only |
| `merge-bot` | `MERGE_BOT_CLIENT_ID`, `MERGE_BOT_PRIVATE_KEY` | `main` only |

- `github-automation` manages active public repositories only because `automation-runner` runs publicly with `permissions: {}`. Repository listing skips private, archived, and disabled repositories, and `owners-check` and `merge-queue` call `GET /repos/{owner}/{repo}` to reject private, inactive, and non-canonical (redirect or alias) names before reading pull requests.
- Keep `AUTOMATION_NUDGE_CLIENT_ID` and `AUTOMATION_NUDGE_PRIVATE_KEY` org secret visibility on `selected`, excluding `automation-runner`, `github-admin`, `github-automation`, private repositories, and every repository in `exclude`. After changing `exclude` or adding a repository, sync both secrets from `repos.json` (requires `admin:org` or a token with org `Secrets: write`):

```bash
hack/sync-nudge-secrets.sh --org agent-substrate --file /path/to/automation-runner/repos.json [--dry-run]
```

- `runner-config list --source=org` (used by `hack/sync-nudge-secrets.sh`) fails if any `exclude` or `repos` entry does not match an active public repository in the organization, catching typos, archived leftovers, and renames before updating org secret visibility.
- Prefer installing `owners-bot` and `merge-bot` on the same `selected` set of public repositories (and keep any omitted active public repository in `exclude` so `hack/sync-nudge-secrets.sh` does not grant it `AUTOMATION_NUDGE_*`). Setting both installs to `All repositories` removes per-repo install clicks, but it also installs `owners-bot` and `merge-bot` on the three reserved infra repositories at GitHub's layer (leaving `automation-runner`'s own checks as the barrier), posts failing `owners` checks and runs `--sweep-queued` on active public repositories lacking a root `OWNERS` file, and allows an admin of an excluded repository to bypass name-based `exclude` on sweeps by renaming it.
- Protect `automation-runner` with `protect-main` (pull request, admin review/write control, required `verify` check), `block-extra-branches`, and `block-tags`.
- Both `reconcile.yaml` and `sweep.yaml` callers and every job inside `runner-reconcile.yaml` and `runner-sweep.yaml` require `github.ref == 'refs/heads/main' && github.run_attempt == 1` so an `actions: write` token cannot replay historical runs at stale `repos.json` or workflow commits. Delete superseded runs on `automation-runner` after opting out a repository or shipping a runner security fix.
- `automation-runner` passes `secrets: inherit` to `runner-reconcile.yaml` and `runner-sweep.yaml` because GitHub disallows `environment:` on a caller's `uses:` job. Keep unrelated secrets out of `automation-runner`.
- `repos.json` is default-in with opt-out and optional per-repository overrides:

```json
{
  "default": {
    "branches": "main"
  },
  "exclude": [
    "substrate"
  ],
  "repos": {
    "example-with-releases": {
      "branches": "main,release-*,!release-0.*,!release-1.0"
    }
  }
}
```

- `default` is required and applies to every non-excluded repository without an entry in `repos`.
- `exclude` is an optional list of bare repository names (`.git` suffixes rejected) matched case-insensitively on both dispatch and sweep. The runner repository itself, `github-admin`, and `github-automation` are always excluded and rejected if written in `exclude` or `repos`. Private repositories are excluded unconditionally and should not be listed in a public `repos.json`.
- `repos` is an optional map of bare repository name to full override object (case-insensitive duplicates and overlap with `exclude` are rejected). Dispatch matching requires exact casing against keys in `repos` so mixed-case inputs cannot fall back to `default`.
- Each `default` or `repos` object requires `branches` using comma-separated `path.Match` patterns with optional `!` exclusions (`*` does not cross `/`), validated by `ownerscheck.ValidateBranchPatterns`. Keep it aligned with the repository's `require-owners` ruleset.
- Optional fields are `default_branch` (default `main`), `auto_merge` (default `false`), and `merge_method` (`SQUASH`, `MERGE`, or `REBASE`, default `SQUASH`). Unknown fields, explicit `null`, and blank strings are rejected.

## Additional Organizations

Other organizations such as `agent-substrate-plugins` reuse `agent-substrate/github-automation` directly without forking it:

- Create a separate org-admin-only `automation-runner` repository in that organization with the same rulesets, `owners-bot` and `merge-bot` environments, and workflows pinned to an `agent-substrate/github-automation` release commit.
- Create dedicated `owners-bot`, `merge-bot`, and `nudge-bot` GitHub Apps for that organization. Never share App private keys across organizations.
- Update the bot actor names in the organization's caller workflows and `repo-template` to match its own App slugs, and sync its `AUTOMATION_NUDGE_*` org secrets with `hack/sync-nudge-secrets.sh --org <org> --file <path/to/repos.json>`.
- When upgrading, run `hack/release.sh bump-runner` (and `purge-runner-runs` when needed) once per organization's `automation-runner`.

## Triggers, Concurrency, And Sweeps

- Keep `automation-nudge.yaml` and `owners-review-trigger.yaml` aligned across the default branch and active `release-*` branches because `merge_group` loads from `merge_group.head_sha` and `pull_request_review` loads from `refs/pull/N/merge`. Repositories with managed `release-*` branches must also widen `push.branches` in `automation-nudge.yaml` to match their managed branch patterns so `OWNERS` pushes on release branches trigger sweeps. When enabling the `owners-review-trigger` `conclusion` filter in `automation-nudge.yaml`, deploy the updated `owners-review-trigger.yaml` to the default branch and all active `release-*` branches first so existing PRs do not complete as `skipped`.
- Dispatch modes are mutually exclusive: `reconcile` (`head_sha`), `merge-queue` (`head_sha`, or `pr` with `comment_id`), `merge-group` (`base_ref` and `merge_group_head`), and `sweep` (no target fields).
- On `pull_request_target` `synchronize`, `nudge.yaml` sends a second `reconcile` dispatch for `event.before` when it differs from `head.sha`, so each SHA serializes in its own concurrency group.
- `runner-reconcile.yaml` sets `concurrency` per job (`owners-<key>` and `mq-<key>`) with `cancel-in-progress: false`.
- `runner-sweep.yaml` mints a read-only `owners-bot` installation token (`metadata: read`) to list active repositories from `/installation/repositories`, filters out reserved and `exclude` entries via `runner-config list`, resolves one `runner_sha` from `refs/heads/main`, validates `since` (`0s` or a positive integer duration in `s`, `m`, or `h` up to `24h`), and fans out `sweep` (`owners-check --sweep`) and `dequeue-queued` (`merge-queue --sweep-queued`) in parallel per repository. `reconcile.yaml` in `sweep` mode (triggered by pushes touching `**/OWNERS`) runs `owners-check --sweep --since=0s` followed by `merge-queue --sweep-queued`.
- Sweeps never enqueue pull requests; they only refresh `owners` Check Runs and dequeue queued pull requests that are now held, draft, or unapproved.
- `examples/caller-workflows/runner-sweep.yaml` schedules incremental sweeps every 30 minutes (`45m`), a daily full sweep at `17 7 * * *` (`0s`), and restricts `workflow_dispatch` `since` to `45m` or `0s`.
- `retest` omits `concurrency` so rapid comments do not drop intermediate runs.

## Shared Doorbell Tradeoffs

Any workflow able to read `AUTOMATION_NUDGE_PRIVATE_KEY` in an enrolled repository can act as `substrate-nudge-bot` (`actions: write` on `automation-runner`). It cannot mint `owners-bot` or `merge-bot` tokens, read secrets or variables, approve pull requests, forge Check Runs, or enqueue ineligible pull requests, because every write re-derives state from GitHub and `owners-check` skips publishing fail-closed failures until a target SHA is confirmed. It can still disrupt availability or run history on `automation-runner` by cancelling or deleting runs and logs, disabling workflows, self-approving fork PR runs on a public runner (which carry no secrets), or suspending/uninstalling the doorbell App installation. Monitor non-dispatch audit events for the doorbell App and alert on scheduled sweep age (GitHub disables scheduled workflows on inactive public repositories after 60 days).

## Public Repository Policy

Public repositories block `pull_request_target` by default with `startup_failure`. Add a repository Actions policy (`POST /repos/{owner}/{repo}/actions/policies`) scoped to `.github/workflows/automation-nudge.yaml` and `.github/workflows/pr-gate.yaml` covering `pull_request_target`, `merge_group`, `workflow_run`, `issue_comment`, and `push`.

## Known Constraints

- Merge queues on branches covered by `owners-check` must use `SQUASH`. `merge_group` verification expects each queued commit to be a single-parent squash commit whose changed files are a subset of the PR's evaluated paths.
- `substrate-merge-bot` requires `contents: write` alongside `merge_queues: write`, `pull_requests: write`, `issues: write`, and `checks: read`; GitHub rejects `enqueuePullRequest` with `Resource not accessible by integration` under `contents: read`.
- If a push on any branch introduces invalid YAML in `.github/workflows/owners-review-trigger.yaml` (such as empty `steps: []`), GitHub can overwrite its registered `name` in `/actions/workflows` to its file path, preventing `automation-nudge.yaml`'s `workflow_run` trigger from matching until the file is updated on the default branch.
- `owners-check` skips publishing PR-head Check Runs when the target SHA matches any live `refs/heads/gh-readonly-queue/*` ref, and skips `merge_group` runs when `merge_group_head` is neither in `repository.mergeQueue(branch).entries` nor an active single-segment ref under `refs/heads/gh-readonly-queue/<base>/`.
